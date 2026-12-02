package mcp

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestRunProgramMCPExactRequestAndFallback(t *testing.T) {
	cfg := testConfig(t, "bearer")
	d, err := os.MkdirTemp("/tmp", "asa-program-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	cfg.ExecutorSocket = filepath.Join(d, "x.sock")
	ln, err := net.Listen("unix", cfg.ExecutorSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	raw := json.RawMessage("{\"id\":9007199254740993,\"list\":[null,true]}")
	received := make(chan executor.Request, 1)
	failed := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			failed <- err
			return
		}
		defer conn.Close()
		var req executor.Request
		if err := json.NewDecoder(conn).Decode(&req); err != nil {
			failed <- err
			return
		}
		received <- req
		started := true
		if err := json.NewEncoder(conn).Encode(executor.Response{
			OK: true, ProcessStarted: &started, Output: string(raw), OutputEncoding: "utf-8",
			JSONStatus: "valid", JSONOutput: raw,
			Stderr: &executor.ProgramStream{Output: "warning", OutputEncoding: "utf-8"},
		}); err != nil {
			failed <- err
		}
	}()
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(srv.Handler())
	defer web.Close()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "program-fixture", Version: "0"}, nil)
	hc := web.Client()
	hc.Transport = bearerRoundTripper{base: hc.Transport, token: "mcp-token"}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: web.URL + cfg.MCPPath, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	args := json.RawMessage("{\"program\":{\"executable\":\"cat\",\"args\":[\"a; b\"],\"stdin_json\":" + string(raw) + "},\"parse_json\":true}")
	result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "run_program", Arguments: args})
	if err != nil || result.IsError {
		t.Fatalf("result: %v %v", result, err)
	}
	select {
	case req := <-received:
		if req.Action != "run_program" || req.Root || req.Approval || req.PrincipalID != "direct-default" || req.Program == nil ||
			req.Program.Executable != "cat" || len(req.Program.Args) != 1 || req.Program.Args[0] != "a; b" ||
			string(req.Program.StdinJSON) != string(raw) || !req.ParseJSON {
			t.Fatalf("wire contract lost: %+v", req)
		}
	case err := <-failed:
		t.Fatal(err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	encoded, err := json.Marshal(result.StructuredContent)
	if err != nil || !strings.Contains(string(encoded), `"id":9007199254740993`) {
		t.Fatalf("lossy structured output: %s %v", encoded, err)
	}
	text, ok := result.Content[0].(*mcpsdk.TextContent)
	if !ok || !strings.Contains(text.Text, "9007199254740993") || !strings.Contains(text.Text, "warning") {
		t.Fatalf("lossy text fallback: %+v", result.Content)
	}
}
