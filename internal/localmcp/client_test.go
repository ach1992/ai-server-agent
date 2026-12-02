package localmcp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func fixtureServer() *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "generic-fixture", Version: "1"}, nil)
}

func addEcho(s *mcp.Server, name string) {
	s.AddTool(&mcp.Tool{
		Name:        name,
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(req.Params.Arguments)}},
			StructuredContent: json.RawMessage(req.Params.Arguments),
		}, nil
	})
}

func TestLocalMCPDynamicCatalog(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	server := fixtureServer()
	addEcho(server, "first")
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	ts := httptest.NewServer(h)
	defer ts.Close()
	s, err := Open(ctx, Target{Endpoint: ts.URL}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.InitializeResult().ServerInfo.Name != "generic-fixture" {
		t.Fatal("wrong server")
	}
	page, err := s.ListTools(ctx, "")
	if err != nil || len(page.Tools) != 1 || page.Tools[0].Name != "first" {
		t.Fatalf("catalog: %v %v", page, err)
	}
	addEcho(server, "added_later")
	page, err = s.ListTools(ctx, "")
	if err != nil || len(page.Tools) != 2 {
		t.Fatalf("updated catalog: %v %v", page, err)
	}
	raw := json.RawMessage("{\"id\":9007199254740993}")
	result, err := s.CallTool(ctx, "added_later", raw)
	if err != nil || result.IsError {
		t.Fatalf("call: %v %v", result, err)
	}
	if txt, ok := result.Content[0].(*mcp.TextContent); !ok || txt.Text != string(raw) {
		t.Fatalf("raw arguments changed: %v", result.Content)
	}
	// Qualify the pinned SDK result path; a lossy structured result cannot
	// be accepted as the finished generic forwarding contract.
	b, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	exact := strings.Contains(string(b), "9007199254740993")
	t.Logf("SDK arbitrary structuredContent exact integer: %t (%s)", exact, b)
	if !exact {
		t.Fatal("SDK numeric precision regression")
	}
	// A connected client must discover removals and replacements from the
	// same native server, without an Agent catalog or process restart.
	server.RemoveTools("first")
	server.AddTool(&mcp.Tool{
		Name: "added_later",
		InputSchema: map[string]any{
			"type": "object", "required": []string{"message"},
			"properties": map[string]any{"message": map[string]any{"type": "string"}},
		},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{StructuredContent: json.RawMessage(req.Params.Arguments)}, nil
	})
	page, err = s.ListTools(ctx, "")
	if err != nil || len(page.Tools) != 1 || page.Tools[0].Name != "added_later" {
		t.Fatalf("removed/replaced catalog: %v %v", page, err)
	}
	schema, err := json.Marshal(page.Tools[0].InputSchema)
	if err != nil || !strings.Contains(string(schema), `"required":["message"]`) {
		t.Fatalf("updated schema: %s %v", schema, err)
	}
	updated, err := s.CallTool(ctx, "added_later", json.RawMessage(`{"message":"updated"}`))
	if err != nil || updated.IsError {
		t.Fatalf("call after schema change: %v %v", updated, err)
	}
	if _, err := s.CallTool(ctx, "added_later", json.RawMessage("[]")); err == nil {
		t.Fatal("invalid arguments accepted")
	}
}

func TestLocalMCPTargetValidation(t *testing.T) {
	for _, target := range []Target{
		{}, {Executable: "echo", Endpoint: "http://127.0.0.1:1"},
		{Endpoint: "http://192.0.2.1"}, {Endpoint: "http://127.0.0.1", UnixSocket: "relative"},
		{Endpoint: "http://user:pass@127.0.0.1"}, {Endpoint: "http://127.0.0.1", Args: []string{"arg"}},
	} {
		s, err := Open(context.Background(), target, io.Discard)
		if err == nil {
			s.Close()
			t.Fatalf("invalid target connected: %+v", target)
		}
	}
}

// Optional actual Telyx qualification. All state is synthetic, with no real
// core process or Telegram account. This tests the installed MCP adapters,
// not a mock of their protocol. No installation or network effect.
func TestInstalledTelyxTransports(t *testing.T) {
	executable := os.Getenv("ASA_TEST_TELYX_EXECUTABLE")
	if executable == "" {
		t.Skip("set ASA_TEST_TELYX_EXECUTABLE to an existing Telyx installation")
	}
	dir, err := os.MkdirTemp("", "asa-telyx-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	check := func(t *testing.T, s *Session) {
		t.Helper()
		defer s.Close()
		page, err := s.ListTools(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range page.Tools {
			names = append(names, tool.Name)
		}
		t.Logf("server=%s tools=%d cursor=%q", s.InitializeResult().ServerInfo.Name, len(names), page.NextCursor)
		if !strings.Contains(strings.Join(names, " "), "telyx_status") {
			t.Fatalf("status not advertised: %v", names)
		}
		result, err := s.CallTool(ctx, "telyx_status", json.RawMessage("{}"))
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(result)
		if err != nil || !strings.Contains(string(b), "core_transport_unavailable") {
			t.Fatalf("actual no-core result: %s %v", b, err)
		}
		t.Log("actual no-core error returned through native MCP; no Telegram action")
	}
	t.Run("stdio", func(t *testing.T) {
		s, err := Open(ctx, Target{Executable: executable, Args: []string{"--state", dir, "mcp", "--transport", "stdio"}}, os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		check(t, s)
	})
	t.Run("unix-http", func(t *testing.T) {
		cmd := exec.CommandContext(ctx, executable, "--state", dir, "mcp", "--transport", "streamable-http")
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
		// Readiness is a real socket, not a process-name match.
		conn, err := net.DialTimeout("unix", socket, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		s, err := Open(ctx, Target{Endpoint: "http://localhost:80/mcp", UnixSocket: socket}, os.Stderr)
		if err != nil {
			t.Fatal(err)
		}
		check(t, s)
	})
}
