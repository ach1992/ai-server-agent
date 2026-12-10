package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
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
	"unicode/utf8"

	"github.com/ach1992/ai-server-agent/internal/config"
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
	server.AddTool(&mcp.Tool{Name: "add_large_catalog", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for i := 0; i < 362; i++ {
			server.AddTool(&mcp.Tool{Name: "catalog_" + strconv.Itoa(i), Description: strings.Repeat("fixture contract ", 142), InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{StructuredContent: map[string]any{"ok": true}}, nil
			})
		}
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
	for _, name := range []string{"overspool", "large_tool_error"} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			n := maxSyncOutputBytes + 8192
			if name == "overspool" {
				n = 8 << 20
			}
			if err := os.WriteFile("local-mcp-"+name+"-executed", []byte("once"), 0600); err != nil {
				return nil, err
			}
			return &mcp.CallToolResult{IsError: name == "large_tool_error", StructuredContent: map[string]any{"payload": strings.Repeat("x", n)}}, nil
		})
	}
	server.AddTool(&mcp.Tool{Name: "diagnostic", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, _ = io.WriteString(os.Stderr, "fixture dependency warning; token=fixture-diagnostic-value\n")
		return &mcp.CallToolResult{StructuredContent: map[string]any{"ok": true}}, nil
	})
	server.AddTool(&mcp.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := os.WriteFile("local-mcp-slow-started", []byte("started"), 0600); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = os.WriteFile("local-mcp-slow-canceled", []byte("canceled"), 0600)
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

func recoverLocalMCPJSON(t *testing.T, s *Server, r Response) []byte {
	t.Helper()
	if len(r.JSONOutput) > 0 {
		return r.JSONOutput
	}
	if r.JobID == "" {
		t.Fatalf("missing recovery ID: %s", r.Error)
	}
	var raw []byte
	for offset := int64(0); ; {
		page := s.jobOutputBounded(Request{JobID: r.JobID, Offset: offset, Limit: 16384})
		if !page.OK || page.NextOffset == nil || page.EOF == nil {
			t.Fatalf("invalid recovery page: offset=%d ok=%t error=%q", offset, page.OK, page.Error)
		}
		switch page.OutputEncoding {
		case "utf-8":
			raw = append(raw, page.Output...)
		case "base64":
			b, err := base64.StdEncoding.DecodeString(page.Output)
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, b...)
		default:
			t.Fatalf("unexpected output encoding %q", page.OutputEncoding)
		}
		if *page.EOF {
			break
		}
		if *page.NextOffset <= offset {
			t.Fatal("recovery did not advance")
		}
		offset = *page.NextOffset
	}
	if !json.Valid(raw) || int64(len(raw)) != r.BytesSeen {
		t.Fatalf("retained JSON incomplete: recovered=%d declared=%d", len(raw), r.BytesSeen)
	}
	return raw
}

func TestLocalMCPLargeCatalogCompactRecovery(t *testing.T) {
	s, owner, _ := testStdioBroker(t)
	if err := os.Mkdir(filepath.Join(s.cfg.StateDir, "jobs"), 0711); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	open := localMCPRequest(t, s, owner, "open", &localmcp.Target{Executable: exe, Args: []string{"local-mcp-fixture"}}, "", nil)
	if !open.OK {
		t.Fatalf("open: %s", open.Error)
	}
	owner.SessionID = open.SessionID
	defer localMCPRequest(t, s, owner, "close", nil, "", nil)
	if r := localMCPRequest(t, s, owner, "call", nil, "add_large_catalog", json.RawMessage("{}")); !r.OK {
		t.Fatalf("populate: %s", r.Error)
	}
	r := localMCPRequest(t, s, owner, "list_tools", nil, "", nil)
	wire, err := json.Marshal(r)
	if err != nil || !r.OK || r.JobID == "" || !r.Truncated || r.BytesSeen < 700000 || len(wire) > s.cfg.EffectiveRuntime().TextFallbackBytes || r.BytesReturned != 0 {
		t.Fatalf("large catalog not compact: ok=%t bytes=%d wire=%d id=%q returned=%d error=%s", r.OK, r.BytesSeen, len(wire), r.JobID, r.BytesReturned, r.Error)
	}
	var catalog struct {
		Tools      []struct{ Name string }
		NextCursor string
	}
	if err := json.Unmarshal(recoverLocalMCPJSON(t, s, r), &catalog); err != nil || len(catalog.Tools) < 362 {
		t.Fatalf("catalog recovery: %v tools=%d", err, len(catalog.Tools))
	}
	status := s.jobStatus(Request{JobID: r.JobID})
	if !status.OK || status.Status != "artifact_available" || status.ExitCode != -1 {
		t.Fatalf("catalog became process evidence: %+v", status)
	}
	r2 := localMCPRequest(t, s, owner, "call", nil, "catalog_361", json.RawMessage("{}"))
	if !r2.OK || !strings.Contains(r2.Output, "ok") {
		t.Fatalf("session reuse: %+v", r2)
	}
	t.Logf("LOCAL_MCP_CATALOG_RECOVERY_PASS tools=%d raw=%d envelope=%d", len(catalog.Tools), r.BytesSeen, len(wire))
}

func waitLocalMCPMarker(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("downstream marker not observed: %s", filepath.Base(path))
}

func TestLocalMCPWorkerSessionLifecycle(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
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
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	owner.LocalMCP = &LocalMCPSpec{Operation: "call", Tool: "slow", Arguments: json.RawMessage("{}")}
	owner.Action = "local_mcp"
	owner.TimeoutMS = 8000
	result := make(chan Response, 1)
	go func() { result <- s.localMCPAction(ctx, owner) }()
	waitLocalMCPMarker(t, filepath.Join(workspace, "local-mcp-slow-started"))
	cancel()
	var r Response
	select {
	case r = <-result:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream cancellation did not return")
	}
	if r.OK || r.Status != "outcome_uncertain" {
		t.Fatalf("cancellation not distinguished: %+v", r)
	}
	// A real cooperative stdio server must see the SDK's cancellation
	// before explicit close (which could otherwise hide the missing signal).
	waitLocalMCPMarker(t, filepath.Join(workspace, "local-mcp-slow-canceled"))
	if r := localMCPRequest(t, s, owner, "call", nil, "echo", raw); r.OK || r.Status != "outcome_uncertain" {
		t.Fatalf("uncertain exchange was reused: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "status", nil, "", nil); !r.OK || r.Status != "outcome_uncertain" || r.LocalMCPIdentity == nil ||
		r.LocalMCPIdentity.Transport != "stdio" || r.LocalMCPIdentity.ServerName != "local-test-fixture" {
		t.Fatalf("uncertain session lost identity: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "close", nil, "", nil); !r.OK || r.Status != "closed" {
		t.Fatalf("close: %+v", r)
	}
	if r := localMCPRequest(t, s, owner, "sessions", nil, "", nil); !r.OK || len(r.RuntimeEntries) != 0 {
		t.Fatalf("session not reclaimed: %+v", r)
	}
}

// Exercise actual handshakes on all supported transports, not configured
// labels. The inventory is owner/workspace scoped and retains no raw target.
func TestLocalMCPSessionInventoryIdentity(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	handler := func(name string) http.Handler {
		server := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1"}, nil)
		return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	}
	tcp := httptest.NewServer(handler("tcp-fixture"))
	defer tcp.Close()
	dir, err := os.MkdirTemp("", "asa-local-identity-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "private-fixture.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	longName := "uds-fixture token=fixture-name-private " + strings.Repeat("界", 150)
	unixServer := &http.Server{Handler: handler(longName)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = unixServer.Serve(listener)
	}()
	defer func() { _ = unixServer.Close(); <-done }()
	fixtures := []struct {
		target          localmcp.Target
		transport, name string
	}{
		{localmcp.Target{Executable: exe, Args: []string{"local-mcp-fixture", "fixture-private-argv"}}, "stdio", "local-test-fixture"},
		{localmcp.Target{Endpoint: tcp.URL + "?token=fixture-private-query"}, "http", "tcp-fixture"},
		{localmcp.Target{Endpoint: "http://localhost/mcp", UnixSocket: socket}, "unix_http", longName},
	}
	want := map[string]LocalMCPIdentity{}
	for _, f := range fixtures {
		opened := localMCPRequest(t, s, owner, "open", &f.target, "", nil)
		if !opened.OK || opened.LocalMCPIdentity == nil || opened.LocalMCPIdentity.Transport != f.transport {
			t.Fatalf("open %s: %+v", f.transport, opened)
		}
		var initialized mcp.InitializeResult
		if err := json.Unmarshal(opened.JSONOutput, &initialized); err != nil || initialized.ServerInfo == nil || initialized.ServerInfo.Name != f.name {
			t.Fatal("original initialize payload changed")
		}
		id := *opened.LocalMCPIdentity
		if f.transport == "unix_http" {
			if !id.ServerNameTruncated || len(id.ServerName) > 256 || !utf8.ValidString(id.ServerName) ||
				!strings.HasPrefix(id.ServerName, "uds-fixture token=[REDACTED]") || strings.Contains(id.ServerName, "fixture-name-private") {
				t.Fatalf("unsafe or unbounded name: %+v", id)
			}
		} else if id.ServerName != f.name || id.ServerNameTruncated {
			t.Fatalf("wrong server name: %+v", id)
		}
		want[opened.SessionID] = id
		selected := owner
		selected.SessionID = opened.SessionID
		// Close before the independently owned transports are shut down.
		defer func() { _ = localMCPRequest(t, s, selected, "close", nil, "", nil) }()
		status := localMCPRequest(t, s, selected, "status", nil, "", nil)
		if !status.OK || status.LocalMCPIdentity == nil || *status.LocalMCPIdentity != id {
			t.Fatalf("status identity changed: %+v", status)
		}
		foreign := selected
		foreign.PrincipalID = "foreign"
		if r := localMCPRequest(t, s, foreign, "status", nil, "", nil); r.OK || r.LocalMCPIdentity != nil {
			t.Fatal("foreign status exposed session identity")
		}
	}
	inventory := localMCPRequest(t, s, owner, "sessions", nil, "", nil)
	if !inventory.OK || len(inventory.RuntimeEntries) != len(want) {
		t.Fatalf("inventory: %+v", inventory)
	}
	for _, entry := range inventory.RuntimeEntries {
		expected, ok := want[entry.ID]
		if !ok || entry.LocalMCPIdentity == nil || *entry.LocalMCPIdentity != expected {
			t.Fatalf("inventory identity mismatch: %+v", entry)
		}
	}
	raw, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{exe, "fixture-private-argv", tcp.URL, "fixture-private-query", socket, "fixture-name-private"} {
		if strings.Contains(string(raw), private) {
			t.Fatal("inventory copied a raw target or credential field")
		}
	}
	foreign := owner
	foreign.PrincipalID = "foreign"
	if r := localMCPRequest(t, s, foreign, "sessions", nil, "", nil); !r.OK || len(r.RuntimeEntries) != 0 {
		t.Fatal("foreign principal inventory exposed sessions")
	}
	otherWorkspace := owner
	otherWorkspace.Workspace = filepath.Join(filepath.Dir(workspace), "other")
	if err := os.Mkdir(otherWorkspace.Workspace, 0700); err != nil {
		t.Fatal(err)
	}
	if r := localMCPRequest(t, s, otherWorkspace, "sessions", nil, "", nil); !r.OK || len(r.RuntimeEntries) != 0 {
		t.Fatal("foreign workspace inventory exposed sessions")
	}
	for id := range want {
		selected := owner
		selected.SessionID = id
		if r := localMCPRequest(t, s, selected, "close", nil, "", nil); !r.OK {
			t.Fatalf("close: %+v", r)
		}
	}
	if r := localMCPRequest(t, s, owner, "sessions", nil, "", nil); !r.OK || len(r.RuntimeEntries) != 0 {
		t.Fatal("closed session identity retained")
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

func TestLocalMCPHTTPDeadlineAfterAdmission(t *testing.T) {
	s, owner, _ := testStdioBroker(t)
	started, canceled := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "deadline-fixture", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if attempts.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			close(canceled)
			return nil, ctx.Err()
		case <-time.After(8 * time.Second):
			return nil, context.DeadlineExceeded
		}
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	ts := httptest.NewServer(handler)
	defer ts.Close()
	open := localMCPRequest(t, s, owner, "open", &localmcp.Target{Endpoint: ts.URL}, "", nil)
	if !open.OK {
		t.Fatalf("open: %+v", open)
	}
	owner.SessionID = open.SessionID
	defer func() { _ = localMCPRequest(t, s, owner, "close", nil, "", nil) }()
	owner.Action = "local_mcp"
	owner.LocalMCP = &LocalMCPSpec{Operation: "call", Tool: "slow", Arguments: json.RawMessage("{}")}
	owner.TimeoutMS = 8000
	e, err := s.localMCPEntry(owner, false)
	if err != nil {
		t.Fatal(err)
	}
	// Consume part of the actual parent deadline while waiting for the
	// session's existing single-exchange admission gate.
	e.localMCP.gate <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	result := make(chan Response, 1)
	go func() { result <- s.localMCPAction(ctx, owner) }()
	time.Sleep(500 * time.Millisecond)
	<-e.localMCP.gate
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("admitted downstream call never started")
	}
	select {
	case r := <-result:
		if r.OK || r.Status != "outcome_uncertain" {
			t.Fatalf("deadline outcome: %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("upstream deadline not respected")
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("real HTTP downstream did not observe the remaining deadline")
	}
	if r := localMCPRequest(t, s, owner, "call", nil, "slow", json.RawMessage("{}")); r.OK || r.Status != "outcome_uncertain" || attempts.Load() != 1 {
		t.Fatalf("uncertain operation replayed: attempts=%d response=%+v", attempts.Load(), r)
	}
}

func TestLocalMCPNativeDiagnostics(t *testing.T) {
	s, owner, _ := testStdioBroker(t)
	// A real executable writes native diagnostics, not protocol output,
	// then exits without initialization. Preserve its final retained tail.
	for _, large := range []bool{false, true} {
		t.Run(strconv.FormatBool(large), func(t *testing.T) {
			cmd := "printf 'missing dependency; token=fixture-diagnostic-value\n' >&2; exit 23"
			if large {
				cmd = "head -c 90000 /dev/zero | tr '\\000' x >&2; printf '\n' >&2; " + cmd
			}
			r := localMCPRequest(t, s, owner, "open", &localmcp.Target{Executable: "/bin/sh", Args: []string{"-c", cmd}}, "", nil)
			if r.OK || r.SessionID == "" || r.Stderr == nil || !strings.Contains(r.Stderr.Output, "missing dependency") ||
				strings.Contains(r.Stderr.Output, "fixture-diagnostic-value") || !strings.Contains(r.Stderr.Output, "[REDACTED]") {
				t.Fatalf("startup diagnostic lost or not sanitized: ok=%t status=%s stderr=%v", r.OK, r.Status, r.Stderr != nil)
			}
			if r.Stderr.Truncated != large || (large && (r.Stderr.OmittedBytes <= 0 || r.Stderr.BytesSeen <= maxStdioOutputBytes)) {
				t.Fatalf("wrong diagnostic retention: seen=%d truncated=%t omitted=%d", r.Stderr.BytesSeen, r.Stderr.Truncated, r.Stderr.OmittedBytes)
			}
			// Unlike ordinary host-wide job output, native session diagnostics
			// belong to this owner. Do not publish them into a Job artifact.
			if len(r.Stderr.Output) > maxStdioOutputBytes || r.Stderr.JobID != "" {
				t.Fatal("diagnostic escaped the existing bounded owner response")
			}
			closedOwner := owner
			closedOwner.SessionID = r.SessionID
			if next := localMCPRequest(t, s, closedOwner, "status", nil, "", nil); next.OK || next.ErrorCode != "session_not_found" {
				t.Fatalf("failed initialization session not reclaimed: %+v", next)
			}
		})
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	open := localMCPRequest(t, s, owner, "open", &localmcp.Target{Executable: exe, Args: []string{"local-mcp-fixture"}}, "", nil)
	if !open.OK {
		t.Fatalf("open: %+v", open)
	}
	owner.SessionID = open.SessionID
	defer func() { _ = localMCPRequest(t, s, owner, "close", nil, "", nil) }()
	if r := localMCPRequest(t, s, owner, "call", nil, "diagnostic", json.RawMessage("{}")); !r.OK {
		t.Fatalf("diagnostic fixture call: %+v", r)
	}
	var status Response
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		status = localMCPRequest(t, s, owner, "status", nil, "", nil)
		if status.Stderr != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !status.OK || status.Stderr == nil || !strings.Contains(status.Stderr.Output, "fixture dependency warning") || strings.Contains(status.Stderr.Output, "fixture-diagnostic-value") {
		t.Fatal("owned status did not expose sanitized native diagnostics")
	}
	other := owner
	other.PrincipalID = "direct-other"
	if r := localMCPRequest(t, s, other, "status", nil, "", nil); r.OK || r.ErrorCode != "session_not_found" || r.Stderr != nil {
		t.Fatalf("unrelated principal observed diagnostics: %+v", r)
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
		if !r.OK || json.Unmarshal(recoverLocalMCPJSON(t, s, r), &page) != nil {
			t.Fatalf("list: %s", r.Error)
		}
		wire, _ := json.Marshal(r)
		t.Logf("TELYX_CATALOG_PASS tools=%d cursor=%q raw=%d envelope=%d retained=%t", len(page.Tools), page.NextCursor, r.BytesSeen, len(wire), r.JobID != "")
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

func TestLocalMCPObservedOutcomeSurvivesCaptureFailure(t *testing.T) {
	for _, tc := range []struct {
		name, tool, status, code string
		lock, deny               bool
	}{
		{"over_limit", "overspool", "completed", "output_limit_exceeded", false, false},
		{"disk_refusal", "large_tool_error", "tool_error", "output_capture_unavailable", false, true},
		{"cancel_spool_wait", "large_tool_error", "tool_error", "output_capture_unavailable", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, owner, workspace := testStdioBroker(t)
			jobs := filepath.Join(s.cfg.StateDir, "jobs")
			if err := os.Mkdir(jobs, 0711); err != nil {
				t.Fatal(err)
			}
			mockActiveUnits(t)
			rt := config.DefaultRuntimeSettings()
			rt.SyncOutputSpoolMiB = 8
			s.cfg.Runtime = &rt
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			open := localMCPRequest(t, s, owner, "open", &localmcp.Target{Executable: exe, Args: []string{"local-mcp-fixture"}}, "", nil)
			if !open.OK {
				t.Fatalf("open: %+v", open)
			}
			owner.SessionID = open.SessionID
			defer localMCPRequest(t, s, owner, "close", nil, "", nil)
			if tc.deny {
				s.syncSpoolReserveCheckTestHook = func(string, int64) (bool, int64, error) { return false, 0, nil }
			}
			waiting := make(chan struct{}, 1)
			if tc.lock {
				s.syncSpoolWaitTestHook = func() {
					select {
					case waiting <- struct{}{}:
					default:
					}
				}
				s.syncSpoolMu.Lock()
			}
			owner.Action = "local_mcp"
			owner.LocalMCP = &LocalMCPSpec{Operation: "call", Tool: tc.tool, Arguments: json.RawMessage("{}")}
			owner.TimeoutMS = 8000
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan Response, 1)
			start := time.Now()
			go func() { done <- s.localMCPAction(ctx, owner) }()
			if tc.lock {
				select {
				case <-waiting:
					cancel()
				case <-time.After(5 * time.Second):
					s.syncSpoolMu.Unlock()
					t.Fatal("capture did not reach contended spool lock")
				}
			}
			var r Response
			select {
			case r = <-done:
			case <-time.After(6 * time.Second):
				if tc.lock {
					s.syncSpoolMu.Unlock()
				}
				t.Fatal("capture did not respect request cancellation")
			}
			if tc.lock {
				s.syncSpoolMu.Unlock()
			}
			if r.OK || r.Status != "output_incomplete" || r.ErrorCode != tc.code || r.Delivery == nil || r.Delivery.OriginalStatus != tc.status || r.Delivery.OriginalOK != (tc.status == "completed") || r.SessionID != owner.SessionID || r.LocalMCPIdentity == nil || r.JobID != "" || r.BytesSeen <= 0 || r.BytesSeen != r.BytesReturned+r.OmittedBytes || r.OutputRecoveryError == "" {
				t.Fatalf("downstream outcome or accounting lost: status=%s code=%s delivery=%+v session=%s bytes=%d/%d/%d error=%q", r.Status, r.ErrorCode, r.Delivery, r.SessionID, r.BytesSeen, r.BytesReturned, r.OmittedBytes, r.Error)
			}
			if tc.deny && !strings.Contains(r.OutputRecoveryError, "disk capacity is insufficient") {
				t.Fatal("disk cause lost")
			}
			if tc.lock && !strings.Contains(r.OutputRecoveryError, "context canceled") {
				t.Fatalf("cancel cause lost: %q", r.OutputRecoveryError)
			}
			if _, err := os.Stat(filepath.Join(workspace, "local-mcp-"+tc.tool+"-executed")); err != nil {
				t.Fatal("downstream execution evidence missing")
			}
			if len(syncSpoolMarkerIDs(t, jobs)) != 0 {
				t.Fatal("partial spool leaked")
			}
			status := localMCPRequest(t, s, owner, "status", nil, "", nil)
			if status.Status != "outcome_uncertain" {
				t.Fatalf("incomplete framing reused: %+v", status)
			}
			if again := localMCPRequest(t, s, owner, "call", nil, tc.tool, json.RawMessage("{}")); again.OK || again.ErrorCode != "local_mcp_session_unavailable" {
				t.Fatal("unsafe replay")
			}
			t.Logf("LOCAL_MCP_CAPTURE_FAILURE_PASS case=%s observed=%s declared=%d returned=%d duration=%s", tc.name, tc.status, r.BytesSeen, r.BytesReturned, time.Since(start))
		})
	}
}

func TestLocalMCPHeaderOnlyOutcomeSurvivesDeadline(t *testing.T) {
	s, _, _ := testStdioBroker(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for _, native := range []Response{
		{OK: true, Status: "completed", SessionID: "stdio-fixture"},
		{Status: "outcome_uncertain", SessionID: "stdio-fixture", Error: "native deadline", ErrorCode: "downstream_transport_error", ErrorClass: "transport", ReasonCode: "downstream_transport_error"},
		{Status: "protocol_error", SessionID: "stdio-fixture", Error: "native protocol failure", ErrorCode: "downstream_protocol_error", ErrorClass: "protocol", ReasonCode: "downstream_protocol_error"},
	} {
		// Header already consumed by localMCPExchange. No pipe or spool
		// exists, because the header declares zero bytes of body data.
		got, framingLost := s.captureLocalMCPReply(ctx, nil, localMCPWorkerReply{PayloadBytes: 0}, native)
		if framingLost || got.OK != native.OK || got.Status != native.Status ||
			got.Error != native.Error || got.ErrorCode != native.ErrorCode || got.ErrorClass != native.ErrorClass ||
			got.ReasonCode != native.ReasonCode || got.SessionID != native.SessionID ||
			got.Delivery != nil || got.Truncated || got.OutputRecoveryError != "" ||
			got.BytesSeen != 0 || got.BytesReturned != 0 || got.OmittedBytes != 0 || got.JobID != "" {
			t.Fatalf("complete header outcome was changed: native=%+v got=%+v framingLost=%t", native, got, framingLost)
		}
	}
}
