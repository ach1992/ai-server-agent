package executor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/localmcp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func runLocalMCPFixture() int {
	server := mcp.NewServer(&mcp.Implementation{Name: "local-test-fixture", Version: "1"}, nil)
	addEcho := func(name string) {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: json.RawMessage(r.Params.Arguments), Content: []mcp.Content{&mcp.TextContent{Text: string(r.Params.Arguments)}}}, nil
		})
	}
	addEcho("echo")
	server.AddTool(&mcp.Tool{Name: "add_tool", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		addEcho("new_tool")
		return &mcp.CallToolResult{StructuredContent: map[string]any{"ok": true}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "identity", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: map[string]any{"uid": os.Geteuid(), "home": os.Getenv("HOME")}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "application_error", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true, StructuredContent: map[string]any{"ok": false, "code": "fixture_failure"}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "large", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: map[string]any{"payload": strings.Repeat("x", maxSyncOutputBytes+1000)}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Second):
			return &mcp.CallToolResult{StructuredContent: map[string]any{"done": true}}, nil
		}
	})
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		return 1
	}
	return 0
}

func localMCPRequest(t *testing.T, s *Server, owner Request, op string, target *localmcp.Target, tool string, args json.RawMessage) Response {
	t.Helper()
	owner.Action = "local_mcp"
	owner.LocalMCP = &LocalMCPSpec{Operation: op, Target: target, Tool: tool, Arguments: args}
	owner.TimeoutMS = 8000
	return s.localMCPAction(context.Background(), owner)
}

func TestLocalMCPWorkerSessionLifecycle(t *testing.T) {
	s, owner, _ := testStdioBroker(t)
	if err := os.Mkdir(filepath.Join(s.cfg.StateDir, "jobs"), 0711); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	open := localMCPRequest(t, s, owner, "open", &localmcp.Target{Executable: exe, Args: []string{"local-mcp-fixture"}}, "", nil)
	if !open.OK || open.Status != "connected" || !strings.Contains(open.Output, "local-test-fixture") {
		t.Fatalf("open: %+v", open)
	}
	owner.SessionID = open.SessionID
	t.Cleanup(func() { _ = localMCPRequest(t, s, owner, "close", nil, "", nil) })
	other := owner
	other.PrincipalID = "other-principal"
	if r := localMCPRequest(t, s, other, "call", nil, "echo", json.RawMessage("{}")); r.OK || r.ErrorCode != "session_not_found" {
		t.Fatalf("cross-principal access: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "list_tools", nil, "", nil); !r.OK || !strings.Contains(r.Output, "add_tool") {
		t.Fatalf("list: %+v", r)
	}
	raw := json.RawMessage(`{"id":9007199254740993,"items":[null,true]}`)
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); !r.OK || !strings.Contains(string(r.JSONOutput), `"id":9007199254740993`) {
		t.Fatalf("exact JSON: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "call", nil, "add_tool", json.RawMessage("{}")); !r.OK {
		t.Fatalf("dynamic fixture: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "list_tools", nil, "", nil); !r.OK || !strings.Contains(r.Output, "new_tool") {
		t.Fatalf("dynamic catalog: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "call", nil, "new_tool", raw); !r.OK {
		t.Fatalf("new tool not usable: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "call", nil, "application_error", json.RawMessage("{}")); r.OK || r.Status != "tool_error" || !strings.Contains(r.Output, "fixture_failure") {
		t.Fatalf("application failure collapsed: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", json.RawMessage("[]")); r.OK || r.ErrorCode != "invalid_local_mcp_arguments" {
		t.Fatalf("invalid arguments: %+v", r)
	}
	large := localMCPRequest(t, s, owner, "call", nil, "large", json.RawMessage("{}"))
	if !large.OK || large.JobID == "" || !large.Truncated || large.JSONStatus != "incomplete" {
		t.Fatalf("large payload recovery: OK=%t id=%s truncated=%t status=%s error=%s", large.OK, large.JobID, large.Truncated, large.JSONStatus, large.Error)
	}
	var reconstructed strings.Builder
	for offset := int64(0); ; {
		part := s.jobOutputBounded(Request{JobID: large.JobID, Offset: offset, Limit: 65536})
		if !part.OK || part.NextOffset == nil || part.EOF == nil {
			t.Fatalf("job output: %+v", part)
		}
		reconstructed.WriteString(part.Output)
		if *part.EOF {
			break
		}
		offset = *part.NextOffset
	}
	if !json.Valid([]byte(reconstructed.String())) || !strings.Contains(reconstructed.String(), strings.Repeat("x", maxSyncOutputBytes+1000)) {
		t.Fatal("retained native MCP result lost bytes")
	}
	if r := localMCPRequest(t, s, owner, "sessions", nil, "", nil); !r.OK || len(r.RuntimeEntries) != 1 || r.RuntimeEntries[0].ID != owner.SessionID {
		t.Fatalf("owned session inventory: %+v", r)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	owner.LocalMCP = &LocalMCPSpec{Operation: "call", Tool: "slow", Arguments: json.RawMessage("{}")}
	owner.Action = "local_mcp"
	owner.TimeoutMS = 8000
	r := s.localMCPAction(ctx, owner)
	cancel()
	if r.OK || r.Status != "outcome_uncertain" {
		t.Fatalf("cancellation not distinguished: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); r.OK || r.Status != "outcome_uncertain" {
		t.Fatalf("uncertain exchange was reused: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "close", nil, "", nil); !r.OK || r.Status != "closed" {
		t.Fatalf("close: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "sessions", nil, "", nil); !r.OK || len(r.RuntimeEntries) != 0 {
		t.Fatalf("session not reclaimed: %+v", r)
	}
}

// A real HTTP transport rejection may occur after a downstream effect.
// The SDK wraps HTTP 503 in a JSON-RPC-shaped ErrRejected. It must not
// be mistaken for a definitive, safely reusable protocol rejection.
func TestLocalMCPHTTPTransportRejectionUncertain(t *testing.T) {
	s, owner, _ := testStdioBroker(t)
	var reject atomic.Bool
	var attempts atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "transport-fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: json.RawMessage(req.Params.Arguments)}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() && r.Method == http.MethodPost {
			attempts.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer ts.Close()
	target := &localmcp.Target{Endpoint: ts.URL}
	open := localMCPRequest(t, s, owner, "open", target, "", nil)
	if !open.OK || open.Status != "connected" {
		t.Fatalf("open: %+v", open)
	}
	owner.SessionID = open.SessionID
	defer func() { _ = localMCPRequest(t, s, owner, "close", nil, "", nil) }()
	raw := json.RawMessage(`{"value":"test"}`)
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); !r.OK {
		t.Fatalf("initial call: %+v", r)
	}
	reject.Store(true)
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); r.OK || r.Status != "outcome_uncertain" || r.ErrorCode != "downstream_transport_error" {
		t.Fatalf("HTTP rejection lost uncertainty: %+v", r)
	}
	reject.Store(false)
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); r.OK || r.Status != "outcome_uncertain" {
		t.Fatalf("uncertain session accepted another call: %+v", r)
	}
	if attempts.Load() != 1 {
		t.Fatalf("transport request replayed: %d attempts", attempts.Load())
	}
	if r := localMCPRequest(t, s, owner, "close", nil, "", nil); !r.OK {
		t.Fatalf("close: %+v", r)
	}
	owner.SessionID = ""
	open = localMCPRequest(t, s, owner, "open", target, "", nil)
	if !open.OK {
		t.Fatalf("explicit reopen: %+v", open)
	}
	owner.SessionID = open.SessionID
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); !r.OK {
		t.Fatalf("reopened session: %+v", r)
	}
}

func TestLocalMCPWorkerIdentity(t *testing.T) {
	s := programTestServer(t)
	s.sessions = newStdioSessionBroker()
	source, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	// The fixture binary is root-owned, outside the worker worktree.
	fixture := filepath.Join(filepath.Dir(s.cfg.StateDir), "agent-fixture")
	dst, err := os.OpenFile(fixture, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0755)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(dst, src)
	if closeErr := dst.Close(); err != nil || closeErr != nil {
		t.Fatalf("fixture copy: %v %v", err, closeErr)
	}
	if err := os.Chmod(fixture, 0755); err != nil {
		t.Fatal(err)
	}
	s.localMCPHelperBinary = fixture
	owner := Request{PrincipalID: "direct-default", PrincipalClass: "direct", Workspace: s.cfg.WorkspaceDir}
	open := localMCPRequest(t, s, owner, "open", &localmcp.Target{Executable: fixture, Args: []string{"local-mcp-fixture"}}, "", nil)
	if !open.OK {
		t.Fatalf("worker helper open: %+v", open)
	}
	owner.SessionID = open.SessionID
	t.Cleanup(func() { _ = localMCPRequest(t, s, owner, "close", nil, "", nil) })
	r := localMCPRequest(t, s, owner, "call", nil, "identity", json.RawMessage("{}"))
	if !r.OK || !strings.Contains(string(r.JSONOutput), `"uid":`+strconv.Itoa(int(s.workerUID))) || !strings.Contains(string(r.JSONOutput), filepath.Join(s.cfg.StateDir, "worker-home")) {
		t.Fatalf("downstream identity: %+v", r)
	}
}

// Qualify the actual installed adapter through the same worker-session path.
// Never use a real Telyx state directory or perform Telegram effects.
func TestLocalMCPInstalledTelyx(t *testing.T) {
	exe := os.Getenv("ASA_TEST_TELYX_EXECUTABLE")
	if exe == "" {
		t.Skip("set ASA_TEST_TELYX_EXECUTABLE to an installed Telyx")
	}
	if os.Geteuid() == 0 {
		t.Skip("actual Telyx fixture uses the existing non-root development installation")
	}
	dir, err := os.MkdirTemp("", "asa-broker-telyx-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	check := func(t *testing.T, target localmcp.Target) {
		s, owner, _ := testStdioBroker(t)
		if err := os.Mkdir(filepath.Join(s.cfg.StateDir, "jobs"), 0711); err != nil {
			t.Fatal(err)
		}
		r := localMCPRequest(t, s, owner, "open", &target, "", nil)
		if !r.OK || r.Status != "connected" {
			t.Fatalf("open: %+v", r)
		}
		owner.SessionID = r.SessionID
		defer func() {
			if r := localMCPRequest(t, s, owner, "close", nil, "", nil); !r.OK {
				t.Errorf("close: %+v", r)
			}
		}()
		r = localMCPRequest(t, s, owner, "list_tools", nil, "", nil)
		var page struct {
			Tools      []struct{ Name string }
			NextCursor string
		}
		if !r.OK || json.Unmarshal(r.JSONOutput, &page) != nil {
			t.Fatalf("list: %s", r.Error)
		}
		t.Logf("Telyx worker session tools=%d cursor=%q", len(page.Tools), page.NextCursor)
		r = localMCPRequest(t, s, owner, "call", nil, "telyx_status", json.RawMessage("{}"))
		if !strings.Contains(r.Output, "core_transport_unavailable") {
			t.Fatalf("actual no-core result: %+v", r)
		}
		t.Log("actual Telyx status through worker broker; no Telegram action")
	}
	t.Run("stdio", func(t *testing.T) {
		check(t, localmcp.Target{Executable: exe, Args: []string{"--state", dir, "mcp", "--transport", "stdio"}})
	})
	t.Run("unix-http", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, exe, "--state", dir, "mcp", "--transport", "streamable-http")
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
		socket := filepath.Join(dir, "mcp.sock")
		for {
			if st, err := os.Stat(socket); err == nil && st.Mode()&os.ModeSocket != 0 {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("socket not ready")
			case <-time.After(50 * time.Millisecond):
			}
		}
		check(t, localmcp.Target{Endpoint: "http://localhost:80/mcp", UnixSocket: socket})
	})
}
