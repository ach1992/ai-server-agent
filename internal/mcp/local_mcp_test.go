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

func TestStructuredAndLocalMCPWire(t *testing.T) {
	cfg := testConfig(t, "bearer")
	d, err := os.MkdirTemp("", "asa-local-wire-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(d)
	cfg.ExecutorSocket = filepath.Join(d, "e.sock")
	ln, err := net.Listen("unix", cfg.ExecutorSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	received := make(chan executor.Request, 1)
	fail := make(chan error, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req executor.Request
			if err = json.NewDecoder(conn).Decode(&req); err != nil {
				conn.Close()
				fail <- err
				return
			}
			received <- req
			resp := executor.Response{OK: true, Output: "fixture", OutputEncoding: "utf-8"}
			if req.Action == "local_mcp" {
				resp.SessionID = req.SessionID
				resp.JSONOutput = req.LocalMCP.Arguments
				resp.JSONStatus = "valid"
			}
			// Old executor: returns a successful default log, but no stderr marker.
			if err = json.NewEncoder(conn).Encode(resp); err != nil {
				conn.Close()
				fail <- err
				return
			}
			conn.Close()
		}
	}()
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(srv.Handler())
	defer web.Close()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "local-wire-fixture", Version: "0"}, nil)
	hc := web.Client()
	hc.Transport = bearerRoundTripper{base: hc.Transport, token: "mcp-token"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: web.URL + cfg.MCPPath, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name, args string, wantError bool) (executor.Request, *mcpsdk.CallToolResult) {
		t.Helper()
		r, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
		if err != nil || r.IsError != wantError {
			t.Fatalf("%s: %v %v", name, r, err)
		}
		select {
		case req := <-received:
			return req, r
		case err := <-fail:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		panic("unreachable")
	}
	req, r := call("local_mcp", `{"operation":"call","workspace":"/fixture","session_id":"stdio_fixture","tool":"echo","arguments":{"id":9007199254740993,"null":null}}`, false)
	if req.LocalMCP == nil || req.LocalMCP.Tool != "echo" || req.SessionID != "stdio_fixture" || req.PrincipalID != "direct-default" || req.Root || !strings.Contains(string(req.LocalMCP.Arguments), "9007199254740993") {
		t.Fatalf("local MCP request: %+v", req)
	}
	out, err := json.Marshal(r.StructuredContent)
	if err != nil || !strings.Contains(string(out), "9007199254740993") {
		t.Fatalf("local MCP response: %s %v", out, err)
	}
	req, _ = call("run_program", `{"root":true,"approval":true,"credential_ref":"fixture-ref","program":{"executable":"cat","stdin_json":{"id":9007199254740993}}}`, false)
	if !req.Root || !req.Approval || req.CredentialRef != "fixture-ref" || req.Program == nil || !strings.Contains(string(req.Program.StdinJSON), "9007199254740993") {
		t.Fatalf("root program request: %+v", req)
	}
	req, _ = call("start_job", `{"program":{"executable":"cat","stdin_json":{"id":9007199254740993}},"operation_id":"fixture-op"}`, false)
	if req.Program == nil || req.Command != "" || req.OperationID != "fixture-op" || !strings.Contains(string(req.Program.StdinJSON), "9007199254740993") {
		t.Fatalf("job program request: %+v", req)
	}
	req, r = call("job_output", `{"job_id":"fixture","stream":"stderr"}`, true)
	out, err = json.Marshal(r.StructuredContent)
	if req.JobStream != "stderr" || err != nil || !strings.Contains(string(out), "job_stream_unavailable") || strings.Contains(string(out), `"output":"fixture"`) {
		t.Fatalf("old executor stream mismatch: %s %v", out, err)
	}
}
