package mcp

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestWorkspaceSearchTextDelivery(t *testing.T) {
	report := executor.WorkspaceSearchResult{
		Mode: "text", Workspace: "/fixture", Engine: "ripgrep", Limit: 100, Complete: true,
		Matches: []executor.WorkspaceSearchMatch{{File: "src/main.php", Text: "function price()"}},
	}
	test := func(resp executor.Response, budget int) (string, executor.WorkspaceSearchResult, bool) {
		t.Helper()
		call, result, err := workspaceSearchResultWithLimit(resp, budget)
		if err != nil {
			t.Fatal(err)
		}
		text, ok := call.Content[0].(*mcpsdk.TextContent)
		if !ok || len(text.Text) > budget {
			t.Fatalf("invalid or unbounded text fallback: %+v", call)
		}
		return text.Text, result, call.IsError
	}
	const budget = 4096
	raw, _ := json.Marshal(report)
	text, result, failed := test(executor.Response{OK: true, Output: string(raw)}, budget)
	if failed || text != string(raw) || len(result.Matches) != 1 {
		t.Fatal("small text result lost exact match data")
	}
	report.Matches[0].Text = strings.Repeat("large-", 1000)
	raw, _ = json.Marshal(report)
	for _, tc := range []struct{ id, recoveryError, want string }{
		{"12345", "", "job_output from offset=0 through EOF"},
		{"", "disk capacity is insufficient", "output_recovery_error"},
		{"", "", "no retained report"},
	} {
		text, result, failed := test(executor.Response{OK: true, Output: string(raw), JobID: tc.id, OutputRecoveryError: tc.recoveryError}, budget)
		if failed || !strings.Contains(text, "text_matches_omitted=true") || !strings.Contains(text, tc.want) ||
			result.JobID != tc.id || result.OutputRecoveryError != tc.recoveryError ||
			len(result.Matches) != 1 || result.Matches[0].Text != report.Matches[0].Text {
			t.Fatalf("large report lost typed result or recovery: %s", text)
		}
	}
	text, _, failed = test(executor.Response{Error: "ripgrep native stderr: unclosed character class", ErrorCode: "search_engine_error", ExitCode: 2}, budget)
	if !failed || !strings.Contains(text, "unclosed character class") || !strings.Contains(text, `"exit_code":2`) {
		t.Fatalf("search failure lost native diagnostic: %s", text)
	}
}

// Exercise the authenticated SDK wire, not only the presentation helper.
func TestWorkspaceSearchMCPWireDelivery(t *testing.T) {
	cfg := testConfig(t, "bearer")
	dir, err := os.MkdirTemp("/tmp", "asa-search-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	cfg.ExecutorSocket = filepath.Join(dir, "x.sock")
	ln, err := net.Listen("unix", cfg.ExecutorSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	report := executor.WorkspaceSearchResult{Mode: "text", Engine: "ripgrep", Workspace: "/fixture", Limit: 100, Complete: true,
		Matches: []executor.WorkspaceSearchMatch{{File: "src/main.php", Text: "function price()"}}}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	large := report
	large.Matches = []executor.WorkspaceSearchMatch{{File: "src/main.php", Text: strings.Repeat("large-", 10000)}}
	largeRaw, err := json.Marshal(large)
	if err != nil {
		t.Fatal(err)
	}
	responses := []executor.Response{
		{OK: true, Output: string(raw)},
		{OK: true, Output: string(largeRaw), JobID: "12345"},
		{Error: "ripgrep native stderr: invalid pattern", ErrorCode: "search_engine_error", ExitCode: 2, RequestID: "req-search-fixture"},
	}
	done := make(chan error, 1)
	go func() {
		for _, response := range responses {
			conn, err := ln.Accept()
			if err != nil {
				done <- err
				return
			}
			var request executor.Request
			err = json.NewDecoder(conn).Decode(&request)
			if err == nil && request.Action != "workspace_text_search" {
				err = fmt.Errorf("wrong action %s", request.Action)
			}
			if err == nil {
				err = json.NewEncoder(conn).Encode(response)
			}
			conn.Close()
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(srv.Handler())
	defer web.Close()
	hc := web.Client()
	hc.Transport = bearerRoundTripper{base: hc.Transport, token: "mcp-token"}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "search-fixture", Version: "0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: web.URL + cfg.MCPPath, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for i := range responses {
		got, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "workspace_search", Arguments: map[string]any{"mode": "text", "workspace": "/fixture", "pattern": "price"}})
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(got.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		view, ok := got.Content[0].(*mcpsdk.TextContent)
		if !ok {
			t.Fatal("missing text result")
		}
		switch i {
		case 0:
			if got.IsError || view.Text != string(raw) || !strings.Contains(string(encoded), "function price()") {
				t.Fatal("inline wire report lost")
			}
		case 1:
			if got.IsError || !strings.Contains(view.Text, `job_id="12345"`) || !strings.Contains(string(encoded), `"job_id":"12345"`) || !strings.Contains(string(encoded), large.Matches[0].Text) {
				t.Fatal("large wire report lost")
			}
		case 2:
			if !got.IsError || !strings.Contains(view.Text, "invalid pattern") || !strings.Contains(string(encoded), `"exit_code":2`) || !strings.Contains(string(encoded), "req-search-fixture") {
				t.Fatalf("error envelope lost: %s / %s", view.Text, encoded)
			}
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
