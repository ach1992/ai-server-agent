package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/credential"
	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func testConfig(t *testing.T, authMode string) config.Config {
	t.Helper()
	d := t.TempDir()
	et := filepath.Join(d, "exec")
	bt := filepath.Join(d, "mcp")
	if err := os.WriteFile(et, []byte("exec-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bt, []byte("mcp-token\n"), 0600); err != nil {
		t.Fatal(err)
	}
	c := config.Default()
	c.ExecutorToken = et
	c.BearerTokenFile = bt
	c.StateDir = d
	c.LogDir = d
	c.WorkspaceDir = d
	c.AuthMode = authMode
	return c
}

type bearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (t bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+t.token)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func TestMCPImplementationVersionBuildIdentity(t *testing.T) {
	revision := strings.Repeat("a", 40)
	cases := []struct {
		name    string
		marker  string
		stamped string
		info    *debug.BuildInfo
		want    string
	}{
		{name: "release without provenance", marker: "0.1.10", want: "0.1.10"},
		{name: "stamped release", marker: "0.1.10", stamped: revision, want: "0.1.10+g" + revision},
		{name: "stamped dirty release", marker: "0.1.10", stamped: revision + "-dirty", want: "0.1.10+g" + revision + ".dirty"},
		{name: "unknown source", marker: "0.1.0-dev", want: "source-unknown"},
		{name: "stamped source", marker: "0.1.0-dev", stamped: revision, want: "source-" + revision},
		{name: "stamped dirty source", marker: "0.1.0-dev", stamped: revision + "-dirty", want: "source-" + revision + "-dirty"},
		{name: "bad stamped source", marker: "0.1.0-dev", stamped: "invalid", want: "source-unknown"},
		{name: "clean source", marker: "0.1.0-dev", info: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: revision}, {Key: "vcs.modified", Value: "false"}}}, want: "source-" + revision},
		{name: "dirty source", marker: "0.1.0-dev", info: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: revision}, {Key: "vcs.modified", Value: "true"}}}, want: "source-" + revision + "-dirty"},
		{name: "missing dirty status", marker: "0.1.0-dev", info: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: revision}}}, want: "source-unknown"},
		{name: "invalid revision", marker: "0.1.0-dev", info: &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "untrusted"}, {Key: "vcs.modified", Value: "false"}}}, want: "source-unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := versionForBuild(tc.marker, tc.stamped, tc.info); got != tc.want {
				t.Fatalf("versionForBuild() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOfficialSDKCanDiscoverTools(t *testing.T) {
	cfg := testConfig(t, "bearer")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	ctx := context.Background()
	httpClient := ts.Client()
	httpClient.Transport = bearerRoundTripper{base: httpClient.Transport, token: "mcp-token"}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "ai-server-agent-test", Version: "v0"}, nil)
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: ts.URL + cfg.MCPPath, HTTPClient: httpClient}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()
	if got := session.InitializeResult().ServerInfo.Version; got != ImplementationVersion() || (strings.HasSuffix(version, "-dev") && got == version) {
		t.Fatalf("MCP initialize serverInfo.Version = %q, want truthful build identity, not stale development marker %q", got, version)
	}
	if got := session.InitializeResult().Instructions; got != instructions(cfg) || !strings.Contains(got, "ai-server-agent scratch --help") || !strings.Contains(got, "Use workspaces for persistent project files and prefer managed Scratch for disposable artifacts.") || !strings.Contains(got, "Preserve required evidence and release Scratch when no longer needed.") {
		t.Fatalf("MCP initialize instructions did not expose server tool-routing guidance: got %q", got)
	}

	res, err := session.ListTools(ctx, &mcpsdk.ListToolsParams{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	if len(res.Tools) < 10 {
		t.Fatalf("got %d tools, want at least 10", len(res.Tools))
	}
	foundEnvironment := false
	foundRunCommand := false
	foundRoot := false
	foundBrowser := false
	foundBrowserE2E := false
	foundBrowserSessions := map[string]bool{}
	foundBrowserStatus := false
	foundStartJob := false
	foundRuntimeList := false
	foundJobStatus := false
	foundReadFile := false
	foundWriteFile := false
	foundWorkerStat := false
	foundWorkerRead := false
	foundWorkerWrite := false
	foundWorkerApplyEdits := false
	foundRepositoryEnvironment := false
	foundRepositoryDiscover := false
	foundRepositoryInspect := false
	foundWorktreeCreate := false
	foundWorktreeRemove := false
	foundWorkspaceSearch := false
	for _, tool := range res.Tools {
		switch tool.Name {
		case "run_command", "run_program", "start_job":
			if !strings.Contains(tool.Description, "ai-server-agent scratch --help") || !strings.Contains(tool.Description, "Prefer managed Scratch for disposable artifacts across calls") || !strings.Contains(tool.Description, "scratch run --tmpdir sets TMPDIR/GOTMPDIR") || !strings.Contains(tool.Description, "ordinary execution does not automatically set them") {
				t.Fatalf("%s does not advertise the preferred managed Scratch workflow: %q", tool.Name, tool.Description)
			}
		}
		switch tool.Name {
		case "agent_environment":
			foundEnvironment = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatal("agent_environment must advertise readOnlyHint")
			}
		case "run_command":
			foundRunCommand = true
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatal("run_command must advertise potentially destructive arbitrary Bash effects")
			}
		case "run_root_command":
			foundRoot = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatal("run_root_command must advertise destructiveHint")
			}
			if tool.OutputSchema == nil {
				t.Fatal("run_root_command must advertise a typed output schema")
			}
			b, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			schema := string(b)
			for _, field := range []string{"error_code", "error_class", "output", "output_encoding", "bytes_seen", "bytes_returned", "truncated", "omitted_bytes", "duration_ms", "timed_out", "exit_code"} {
				if !strings.Contains(schema, `"`+field+`"`) {
					t.Fatalf("run_root_command output schema missing %q: %s", field, schema)
				}
			}
		case "start_job":
			foundStartJob = true
			b, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), `"operation_id"`) {
				t.Fatalf("start_job input schema missing operation_id: %s", b)
			}
		case "runtime_list":
			foundRuntimeList = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint ||
				!tool.Annotations.IdempotentHint ||
				(tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint) {
				t.Fatal("runtime_list must be passive read-only discovery")
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"workspace", "kind", "after", "limit"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("runtime_list schema missing %s: %s", field, in)
				}
			}
			if tool.OutputSchema == nil {
				t.Fatal("runtime_list typed output missing")
			}
			out, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"runtime_entries", "runtime_capacity", "truncated", "generated_at", "runtime_next_after"} {
				if !strings.Contains(string(out), `"`+field+`"`) {
					t.Fatalf("runtime_list output missing %s: %s", field, out)
				}
			}
		case "job_status":
			foundJobStatus = true
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint {
				t.Fatal("job_status must not advertise readOnlyHint because interrupted-state reconciliation may persist bounded local recovery state")
			}
			if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatal("job_status reconciliation is non-destructive")
			}
			if !tool.Annotations.IdempotentHint {
				t.Fatal("job_status reconciliation must remain idempotent")
			}
		case "read_file":
			foundReadFile = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
				t.Fatal("read_file must advertise readOnlyHint")
			}
			if !strings.Contains(tool.Description, "root-readable") {
				t.Fatalf("read_file description must state root-readable authority: %q", tool.Description)
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"offset", "limit", "file_version"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("read_file input schema missing %q: %s", field, in)
				}
			}
			out, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"file_size", "file_version", "requested_offset", "next_offset", "eof", "output_encoding", "bytes_returned"} {
				if !strings.Contains(string(out), `"`+field+`"`) {
					t.Fatalf("read_file output schema missing %q: %s", field, out)
				}
			}
		case "write_file":
			foundWriteFile = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatal("write_file must advertise destructiveHint")
			}
			if !strings.Contains(tool.Description, "root-capable") {
				t.Fatalf("write_file description must state root-capable authority: %q", tool.Description)
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"file_version", "must_not_exist"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("write_file input schema missing %q: %s", field, in)
				}
			}
		case "workspace_stat":
			foundWorkerStat = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint ||
				tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatal("workspace_stat must advertise read-only worker metadata")
			}
			if !strings.Contains(tool.Description, "aiworker") || !strings.Contains(tool.Description, "without reading") {
				t.Fatal("workspace_stat must disclose worker authority and no-content semantics")
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"workspace", "path", "file_version"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("workspace_stat input missing %q: %s", field, in)
				}
			}
			if strings.Contains(string(in), `"limit"`) || strings.Contains(string(in), `"offset"`) ||
				strings.Contains(string(in), `"content"`) {
				t.Fatal("workspace_stat must not expose a content read/write parameter")
			}
		case "workspace_read":
			foundWorkerRead = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatal("workspace_read must be read-only and non-destructive")
			}
			if !strings.Contains(tool.Description, "aiworker") || !strings.Contains(tool.Description, "not root") {
				t.Fatal("workspace_read description must disclose worker authority")
			}
		case "workspace_apply_edits":
			foundWorkerApplyEdits = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatal("workspace_apply_edits must disclose mutation")
			}
			if !strings.Contains(tool.Description, "NOT an all-or-nothing transaction") {
				t.Fatal("multi-file tool must disclose partial outcomes")
			}
			b, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"workspace", "edits", "file_version", "must_not_exist", "replacements"} {
				if !strings.Contains(string(b), `"`+field+`"`) {
					t.Fatalf("workspace_apply_edits schema missing %s: %s", field, b)
				}
			}
		case "workspace_write":
			foundWorkerWrite = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatal("workspace_write must disclose mutation")
			}
			b, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"workspace", "path", "content", "file_version", "must_not_exist"} {
				if !strings.Contains(string(b), `"`+field+`"`) {
					t.Fatalf("workspace_write missing %s", field)
				}
			}
		case "workspace_search":
			foundWorkspaceSearch = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("workspace_search must advertise read-only/idempotent hints")
			}
			if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatal("workspace_search must remain non-destructive")
			}
			if tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
				t.Fatal("workspace_search must remain local-only")
			}
			if !strings.Contains(tool.Description, "never applies rewrites") || !strings.Contains(tool.Description, "rg/git grep") || !strings.Contains(tool.Description, "LSP") || !strings.Contains(tool.Description, "mode=text") || !strings.Contains(tool.Description, "mode=structural") {
				t.Fatalf("workspace_search description must preserve inspection responsibility ladder: %q", tool.Description)
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"mode", "workspace", "language", "pattern", "literal", "paths", "globs", "limit", "timeout_ms"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("workspace_search input schema missing %q: %s", field, in)
				}
			}
			if strings.Contains(string(in), `"rewrite"`) || strings.Contains(string(in), `"update_all"`) {
				t.Fatalf("workspace_search must not expose automatic rewrite/apply inputs: %s", in)
			}
			out, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"engine_version", "matches", "complete", "truncated", "truncation_reason", "timed_out", "duration_ms", "file", "range", "captures"} {
				if !strings.Contains(string(out), `"`+field+`"`) {
					t.Fatalf("workspace_search output schema missing %q: %s", field, out)
				}
			}
		case "repository_discover":
			foundRepositoryDiscover = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("repository_discover must advertise read-only/idempotent hints")
			}
			if tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
				t.Fatal("repository_discover must remain local-only")
			}
			in, _ := json.Marshal(tool.InputSchema)
			for _, field := range []string{"remote_identity", "path", "after", "limit"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("repository_discover input schema missing %q: %s", field, in)
				}
			}
			out, _ := json.Marshal(tool.OutputSchema)
			for _, field := range []string{"repository_scan_root", "repository_after", "repository_next_after", "discovery_truncated", "repository_errors"} {
				if !strings.Contains(string(out), `"`+field+`"`) {
					t.Fatalf("repository_discover output schema missing %q: %s", field, out)
				}
			}
		case "repository_inspect":
			foundRepositoryInspect = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("repository_inspect must advertise read-only/idempotent hints")
			}
			if tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
				t.Fatal("repository_inspect must disclose optional remote verification")
			}
			in, _ := json.Marshal(tool.InputSchema)
			for _, field := range []string{"path", "verify_remote", "remote", "remote_branch"} {
				if !strings.Contains(string(in), "\""+field+"\"") {
					t.Fatalf("repository_inspect input schema missing %q: %s", field, in)
				}
			}
		case "worktree_create":
			foundWorktreeCreate = true
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("worktree_create must advertise mutating/idempotent semantics")
			}
			if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatal("worktree_create is reversible and must not advertise destructiveHint")
			}
			in, _ := json.Marshal(tool.InputSchema)
			for _, field := range []string{"repository_path", "worktree_path", "branch", "start_ref", "expected_start_sha"} {
				if !strings.Contains(string(in), "\""+field+"\"") {
					t.Fatalf("worktree_create input schema missing %q: %s", field, in)
				}
			}
		case "worktree_remove":
			foundWorktreeRemove = true
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("worktree_remove must advertise mutating/idempotent semantics")
			}
			if tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint || tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
				t.Fatal("worktree_remove must disclose destructive/remote-verification semantics")
			}
			in, _ := json.Marshal(tool.InputSchema)
			for _, field := range []string{"repository_path", "worktree_path", "expected_head", "remote", "remote_branch", "disposable"} {
				if !strings.Contains(string(in), "\""+field+"\"") {
					t.Fatalf("worktree_remove input schema missing %q: %s", field, in)
				}
			}
		case "repository_environment":
			foundRepositoryEnvironment = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("repository_environment must advertise read-only/idempotent hints")
			}
			if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatal("repository_environment must remain non-destructive")
			}
			if tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
				t.Fatal("repository_environment discovery must remain local-only")
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(in), `"path"`) {
				t.Fatalf("repository_environment input schema missing explicit path: %s", in)
			}
			out, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"repository_root", "repository_head", "declarations", "languages", "mechanisms", "tools", "entrypoints", "host_status", "selection_required", "isolation_requirement"} {
				if !strings.Contains(string(out), `"`+field+`"`) {
					t.Fatalf("repository_environment output schema missing %q: %s", field, out)
				}
			}
		case "browser_status":
			foundBrowserStatus = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
				t.Fatal("browser_status must advertise read-only/idempotent hints")
			}
			if !strings.Contains(tool.Description, "shared") {
				t.Fatalf("browser_status must disclose shared-profile semantics: %q", tool.Description)
			}
			out, err := json.Marshal(tool.OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"inspection_complete", "installed", "ready", "busy", "shared_profile", "desired", "installed_state"} {
				if !strings.Contains(string(out), `"`+field+`"`) {
					t.Fatalf("browser_status output schema missing %q: %s", field, out)
				}
			}
		case "browser_session_open", "browser_session_flow", "browser_session_script", "browser_session_capture", "browser_session_trace", "browser_session_image", "browser_session_status", "browser_session_close":
			foundBrowserSessions[tool.Name] = true
			if tool.Annotations == nil {
				t.Fatalf("%s lacks annotations", tool.Name)
			}
			if tool.Name == "browser_session_status" {
				if !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
					t.Fatal("Browser session status must be read-only/idempotent")
				}
			} else if tool.Name == "browser_session_capture" {
				if !tool.Annotations.ReadOnlyHint || tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint || (tool.Annotations.DestructiveHint != nil && *tool.Annotations.DestructiveHint) {
					t.Fatal("Browser capture must be read-only, open-world and non-destructive")
				}
			} else if tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Fatalf("%s can affect an open-world Browser session", tool.Name)
			}
			input, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"workspace"} {
				if !strings.Contains(string(input), `"`+field+`"`) {
					t.Fatalf("%s missing %s: %s", tool.Name, field, input)
				}
			}
			if tool.Name != "browser_session_open" && !strings.Contains(string(input), `"session_id"`) {
				t.Fatalf("%s lacks opaque session identity: %s", tool.Name, input)
			}
			if tool.Name == "browser_session_open" {
				for _, field := range []string{"profile_mode", "chromium_sandbox"} {
					if !strings.Contains(string(input), `"`+field+`"`) {
						t.Fatalf("browser_session_open %s not exposed: %s", field, input)
					}
				}
			}
			if tool.Name == "browser_session_image" {
				for _, field := range []string{"operation", "quality", "max_width", "max_height", "crop_x", "crop_y", "file_version", "offset", "limit", "session_id"} {
					if !strings.Contains(string(input), `"`+field+`"`) {
						t.Fatalf("image staging schema missing %s: %s", field, input)
					}
				}
				for _, label := range []string{"1 MiB", "8192", "SHA-256", "discard", "client-dependent"} {
					if !strings.Contains(tool.Description, label) {
						t.Fatalf("image staging description missing %s: %s", label, tool.Description)
					}
				}
			}
			if tool.Name == "browser_session_trace" {
				for _, field := range []string{"operation", "steps", "file_version", "offset", "session_id"} {
					if !strings.Contains(string(input), `"`+field+`"`) {
						t.Fatalf("trace schema missing %s: %s", field, input)
					}
				}
				for _, field := range []string{"16 MiB", "8192", "SHA256", "discard", "session", "disk"} {
					if !strings.Contains(tool.Description, field) {
						t.Fatalf("trace description missing %s", field)
					}
				}
			}
			if tool.Name == "browser_session_capture" {
				for _, field := range []string{"representation", "quality", "max_width", "session_id"} {
					if !strings.Contains(string(input), `"`+field+`"`) {
						t.Fatalf("screenshot schema missing %s: %s", field, input)
					}
				}
				if !strings.Contains(tool.Description, "256 KiB") || !strings.Contains(tool.Description, "64 KiB") || !strings.Contains(tool.Description, "SHA256") || !strings.Contains(tool.Description, "base64") {
					t.Fatal("screenshot missing limits, integrity, or text-only fallback description")
				}
			}
			if tool.Name == "browser_session_script" {
				for _, field := range []string{"workspace", "session_id", "script", "timeout_ms"} {
					if !strings.Contains(string(input), `"`+field+`"`) {
						t.Fatalf("script input schema missing %s: %s", field, input)
					}
				}
				if !strings.Contains(tool.Description, "SAME") || !strings.Contains(tool.Description, "Playwright") {
					t.Fatal("same-session advanced Playwright contract missing")
				}
			}
			if tool.Name == "browser_session_flow" {
				for _, field := range []string{"steps", "ref", "timeout_ms"} {
					if !strings.Contains(string(input), `"`+field+`"`) {
						t.Fatalf("session flow missing %s: %s", field, input)
					}
				}
				for _, description := range []string{"browser_e2e it is flow-only", "browser_session_flow it persists across calls"} {
					if !strings.Contains(string(input), description) {
						t.Fatalf("session flow ref schema contradicts tool lifetime: missing %q in %s", description, input)
					}
				}
			}
		case "browser_e2e":
			foundBrowserE2E = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint ||
				tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
				t.Fatal("browser_e2e must disclose open-world/action-capable behavior")
			}
			for _, label := range []string{"same pinned Chromium", "shared profile is exclusive", "isolated sessions/runs have bounded concurrent admission", "TLS/resource limits remain", "one browser execution", "not a cross-call live session", "refs expire on navigation"} {
				if !strings.Contains(tool.Description, label) {
					t.Fatalf("browser_e2e description missing %q", label)
				}
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"steps", "action", "url", "selector", "ref", "role", "name", "value", "expected", "timeout_ms", "ignore_https_errors", "profile_mode"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("browser_e2e schema missing %q: %s", field, in)
				}
			}
			if !strings.Contains(string(in), "browser_e2e it is flow-only") {
				t.Fatalf("browser_e2e ref lifetime not clear: %s", in)
			}
		case "browser_run":
			foundBrowser = true
			if tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint || tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
				t.Fatal("browser_run must advertise destructive/open-world hints")
			}
			if !strings.Contains(tool.Description, "HTTPS certificate validation is enabled by default") || !strings.Contains(tool.Description, "shared exclusive persistent profile by default") || !strings.Contains(tool.Description, "profile_mode=isolated") {
				t.Fatalf("browser_run must disclose TLS/shared-profile semantics: %q", tool.Description)
			}
			in, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"script", "timeout_ms", "ignore_https_errors", "profile_mode"} {
				if !strings.Contains(string(in), `"`+field+`"`) {
					t.Fatalf("browser_run input schema missing %q: %s", field, in)
				}
			}
		}
	}
	for _, name := range []string{"browser_session_open", "browser_session_flow", "browser_session_script", "browser_session_capture", "browser_session_trace", "browser_session_image", "browser_session_status", "browser_session_close"} {
		if !foundBrowserSessions[name] {
			t.Errorf("missing managed Browser tool %s", name)
		}
	}
	if !foundEnvironment || !foundRunCommand || !foundRoot || !foundStartJob || !foundRuntimeList || !foundJobStatus || !foundReadFile || !foundWriteFile || !foundWorkerStat || !foundWorkerRead || !foundWorkerWrite || !foundWorkerApplyEdits || !foundWorkspaceSearch || !foundRepositoryEnvironment || !foundRepositoryDiscover || !foundRepositoryInspect || !foundWorktreeCreate || !foundWorktreeRemove || !foundBrowserStatus || !foundBrowser || !foundBrowserE2E {
		t.Fatalf("required tools missing: environment=%v root=%v start_job=%v job_status=%v read_file=%v write_file=%v workspace_search=%v repository_environment=%v repository_discover=%v repository_inspect=%v worktree_create=%v worktree_remove=%v browser_status=%v browser=%v browser_e2e=%v", foundEnvironment, foundRoot, foundStartJob, foundJobStatus, foundReadFile, foundWriteFile, foundWorkspaceSearch, foundRepositoryEnvironment, foundRepositoryDiscover, foundRepositoryInspect, foundWorktreeCreate, foundWorktreeRemove, foundBrowserStatus, foundBrowser, foundBrowserE2E)
	}
}

// A connected client showed only the first 512 characters of initialize
// instructions alongside each tool. Replay that view, without limiting the
// server response or assuming other clients have the same projection.
func TestInstructionPreviewKeepsDecisionCues(t *testing.T) {
	for _, tc := range []struct{ profile, label string }{
		{"development", "Dev Server"},
		{"validation", "Test Server"},
		{"production", strings.Repeat("ب", 80)},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			cfg := config.Default()
			cfg.EnvironmentProfile, cfg.ServerLabel = tc.profile, tc.label
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
			all := []rune(instructions(cfg))
			preview := string(all[:min(512, len(all))])
			cues := []string{
				"Environment purpose: " + tc.profile, "Server label: " + tc.label,
				"not an authorization boundary", "approval_required: obtain explicit human authorization",
				"run_command: Bash", "run_program: argv", "start_job: long tasks",
				"job_status: exit", "job_output: logs", "native exit", "error_code/error_class",
			}
			if tc.profile == "production" {
				cues = append(cues, "Before each change", "fresh action-specific consent",
					"never reuse prior approval", "Agent cannot verify consent")
			} else {
				cues = append(cues, "repository_discover", "repository_inspect",
					"worktree_create", "worktree_remove", "repository_environment: toolchains",
					"workspace_search", "workspace_read", "workspace_apply_edits")
			}
			for _, cue := range cues {
				if !strings.Contains(preview, cue) {
					t.Errorf("missing %q in client preview", cue)
				}
			}
		})
	}
}

func TestInstructionsRouteToolsConciselyAndPreserveSafety(t *testing.T) {
	maxLabel := strings.TrimSpace(strings.Repeat("a ", 40)) // 79 characters, 40 words.
	for _, tc := range []struct {
		profile   string
		label     string
		workspace string
	}{
		{profile: "development"},
		{profile: "development", label: maxLabel},
		{profile: "validation", label: "QA Server"},
		{profile: "validation", label: maxLabel},
		{profile: "production", label: maxLabel},
		{profile: "development", label: maxLabel, workspace: "/srv/shared developer workspace"},
		{profile: "validation", label: maxLabel, workspace: "/srv/shared developer workspace"},
	} {
		cfg := config.Default()
		cfg.EnvironmentProfile = tc.profile
		cfg.ServerLabel = tc.label
		if tc.workspace != "" {
			cfg.WorkspaceDir = tc.workspace
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("valid instruction profile rejected: %+v: %v", tc, err)
		}
		got := instructions(cfg)
		if !strings.Contains(got, "Environment purpose: "+tc.profile) || !strings.Contains(got, "Role guidance; it is not an authorization boundary") {
			t.Errorf("profile guidance missing for %q: %q", tc.profile, got)
		}
		if tc.label != "" && !strings.Contains(got, "Server label: "+tc.label) {
			t.Errorf("configured server label missing for %q", tc.profile)
		}
		if tc.profile == "production" && (!strings.Contains(got, "Before each change") || !strings.Contains(got, "never reuse prior approval") || !strings.Contains(got, "Agent cannot verify consent")) {
			t.Error("production fresh-consent guidance missing")
		}
		for _, want := range []string{
			"Configured workspace root is persistent",
			"repository_discover",
			"repository_inspect",
			"worktree_create",
			"worktree_remove",
			"repository_environment: toolchains",
			"workspace_search",
			"workspace_read",
			"workspace_apply_edits",
			"workspace_transfer",
			"code_definition",
			"code_references",
			"code_symbols",
			"code_diagnostics (optional LSP)",
			"ai-server-agent scratch --help",
			"code_project_inspect performs project execution",
			"debug_adapter_status, debug_launch (DAP)",
			"terminal_open (PTY)",
			"browser_e2e (one call)",
			"browser_session_open followed by browser_session_flow (cross-call)",
			"local_mcp for downstream MCP sessions",
			"browser_run (Playwright)",
			"Choose by task",
			"no blanket preflight",
			"runtime_list observes jobs/Terminals; kind=browser or dap recovers existing same-Executor session handles.",
			"browser_status for readiness",
			"Workspace labels are not project ACLs",
			"hints advisory",
			"service_access refs",
			"service_use HTTP/SSH/SQL",
			"Host run_root_command, Guest managed_environment",
			"verify role/login",
			"Preserve Agent access before host changes",
			"agent_environment may help",
			"Never delete dirty, untracked or uncertain state",
			"privileged read_file/write_file only when necessary",
			"approval_required",
			"explicit human authorization",
			"instructions grant no additional permissions",
			"Prefer native exit and error_code/error_class to client labels",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("MCP instructions missing %q", want)
			}
		}
		for _, implementationDetail := range []string{"Landlock ABI", "ports 80/443", "nginx", "managed state", "Node.js"} {
			if strings.Contains(got, implementationDetail) {
				t.Errorf("MCP instructions duplicate implementation detail %q", implementationDetail)
			}
		}
	}
}

func TestNewRejectsUnsupportedAuthMode(t *testing.T) {
	cfg := testConfig(t, "none")
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "bearer authentication is required") {
		t.Fatalf("New() error = %v, want unsupported auth mode rejection", err)
	}
}

func TestNewRejectsEmptyBearerToken(t *testing.T) {
	cfg := testConfig(t, "bearer")
	if err := os.WriteFile(cfg.BearerTokenFile, []byte(" \n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "MCP bearer token is empty") {
		t.Fatalf("New() error = %v, want empty bearer-token rejection", err)
	}
}

func TestNewRejectsEmptyExecutorToken(t *testing.T) {
	cfg := testConfig(t, "bearer")
	if err := os.WriteFile(cfg.ExecutorToken, []byte("\n\t"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "executor token is empty") {
		t.Fatalf("New() error = %v, want empty executor-token rejection", err)
	}
}

func TestBearerAuthRejectsMissingToken(t *testing.T) {
	cfg := testConfig(t, "bearer")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, cfg.MCPPath, nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want %d", w.Code, http.StatusUnauthorized)
	}
}

func TestBearerAuthRejectsInvalidToken(t *testing.T) {
	cfg := testConfig(t, "bearer")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, cfg.MCPPath, nil)
	r.Header.Set("Authorization", "Bearer wrong-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want %d", w.Code, http.StatusUnauthorized)
	}
}

func TestBearerAuthAcceptsValidToken(t *testing.T) {
	cfg := testConfig(t, "bearer")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/agent-environment.json", nil)
	r.Header.Set("Authorization", "Bearer mcp-token")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want %d", w.Code, http.StatusOK)
	}
}

func TestHealthDoesNotRequireMCPAuth(t *testing.T) {
	cfg := testConfig(t, "bearer")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, cfg.HealthPath, nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want %d", w.Code, http.StatusOK)
	}
}

func TestNamedCredentialAuthAttachesServerDerivedPrincipal(t *testing.T) {
	cfg := testConfig(t, "bearer")
	token := strings.Repeat("a", credential.TokenHexLength)
	digest, err := credential.VerifyToken(token)
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(cfg.StateDir, "mcp-credentials.json")
	directToken := strings.Repeat("c", credential.TokenHexLength)
	directDigest, err := credential.VerifyToken(directToken)
	if err != nil {
		t.Fatal(err)
	}
	storeJSON := `{"version":1,"credentials":[{"principal":{"id":"direct-default","class":"direct","name":"direct/default"},"verifier_algorithm":"sha256-v1","verifier":"` + directDigest + `","created_at":"2026-10-08T00:00:00Z","enabled":true},{"principal":{"id":"direct-secondary","class":"direct","name":"direct/secondary"},"verifier_algorithm":"sha256-v1","verifier":"` + digest + `","created_at":"2026-10-08T00:00:00Z","enabled":true}]}`
	if err := os.WriteFile(storePath, []byte(storeJSON), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.BearerTokenFile = ""
	cfg.CredentialStoreFile = storePath
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	var got credential.Principal
	protected := s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		got, ok = credential.PrincipalFromContext(r.Context())
		if !ok {
			t.Fatal("authenticated principal missing from request context")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	protected.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNoContent)
	}
	if got.ID != "direct-secondary" || got.Class != "direct" || got.Name != "direct/secondary" {
		t.Fatalf("unexpected principal: %+v", got)
	}
}

// Independently enrolled clients must not be artificially limited to two.
func TestMCPMultipleNamedClientsAndRevocation(t *testing.T) {
	cfg := testConfig(t, "bearer")
	names := []string{"default", "secondary", "chatgpt", "ci_runner", "automation"}
	records := make([]credential.Record, 0, len(names))
	tokens := make([]string, len(names))
	for i, name := range names {
		tokens[i] = strings.Repeat(string(rune('1'+i)), credential.TokenHexLength)
		digest, err := credential.VerifyToken(tokens[i])
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, credential.Record{
			Principal:         credential.Principal{ID: "direct-" + name, Class: "direct", Name: "direct/" + name},
			VerifierAlgorithm: credential.VerifierAlgorithm, Verifier: digest,
			CreatedAt: "2026-10-08T00:00:00Z", Enabled: true,
		})
	}
	path := filepath.Join(cfg.StateDir, "named-clients.json")
	cfg.BearerTokenFile = ""
	cfg.CredentialStoreFile = path
	makeServer := func() *Server {
		t.Helper()
		data, err := json.Marshal(credential.Store{Version: credential.StoreVersion, Credentials: records})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		server, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return server
	}
	check := func(server *Server, token, name string, allowed bool) {
		t.Helper()
		got := credential.Principal{}
		protected := server.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var ok bool
			got, ok = credential.PrincipalFromContext(r.Context())
			if !ok {
				t.Fatal("missing authenticated principal")
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		recorder := httptest.NewRecorder()
		protected.ServeHTTP(recorder, request)
		if allowed && (recorder.Code != http.StatusNoContent || got.ID != "direct-"+name || got.Name != "direct/"+name || got.Class != "direct") {
			t.Fatalf("client %s failed auth isolation: %d %+v", name, recorder.Code, got)
		}
		if !allowed && recorder.Code != http.StatusUnauthorized {
			t.Fatalf("revoked old client %s still accepted: %d", name, recorder.Code)
		}
	}
	server := makeServer()
	for i, name := range names {
		check(server, tokens[i], name, true)
	}
	// Revoking one client must not unexpectedly revoke unrelated clients.
	records[2].Enabled = false
	records[2].RevokedAt = "2026-10-09T00:00:00Z"
	server = makeServer()
	check(server, tokens[2], "chatgpt", false)
	check(server, tokens[3], "ci_runner", true)
	// Rotating one client invalidates its previous verifier on next startup.
	oldToken := tokens[4]
	newToken := strings.Repeat("a", credential.TokenHexLength)
	digest, _ := credential.VerifyToken(newToken)
	records[4].Verifier = digest
	records[4].RotatedAt = "2026-10-10T00:00:00Z"
	server = makeServer()
	check(server, oldToken, "automation", false)
	check(server, newToken, "automation", true)
	check(server, tokens[0], "default", true)
}

func TestRetiredGatewayBearerCannotAccessMCP(t *testing.T) {
	cfg := testConfig(t, "bearer")
	direct := strings.Repeat("3", credential.TokenHexLength)
	retired := strings.Repeat("4", credential.TokenHexLength)
	directDigest, err := credential.VerifyToken(direct)
	if err != nil {
		t.Fatal(err)
	}
	retiredDigest, err := credential.VerifyToken(retired)
	if err != nil {
		t.Fatal(err)
	}
	store := credential.Store{Version: credential.StoreVersion, Credentials: []credential.Record{
		{Principal: credential.Principal{ID: "direct-default", Class: "direct", Name: "direct/default"},
			VerifierAlgorithm: credential.VerifierAlgorithm, Verifier: directDigest,
			CreatedAt: "2026-10-08T00:00:00Z", Enabled: true},
		{Principal: credential.Principal{ID: "mcp-gateway", Class: "gateway", Name: "mcp-gateway"},
			VerifierAlgorithm: credential.VerifierAlgorithm, Verifier: retiredDigest,
			CreatedAt: "2026-10-08T00:00:00Z", Enabled: true},
	}}
	raw, err := json.Marshal(store)
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(cfg.StateDir, "mcp-credentials.json")
	if err := os.WriteFile(storePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg.BearerTokenFile = ""
	cfg.CredentialStoreFile = storePath
	server, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token string
		want  int
	}{
		{retired, http.StatusUnauthorized}, {direct, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/agent-environment.json", nil)
		req.Header.Set("Authorization", "Bearer "+tc.token)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, req)
		if response.Code != tc.want {
			t.Fatalf("authenticated route status = %d; want %d", response.Code, tc.want)
		}
	}
}

func TestNamedCredentialStoreFailsClosedOnDuplicateVerifier(t *testing.T) {
	cfg := testConfig(t, "bearer")
	token := strings.Repeat("b", credential.TokenHexLength)
	digest, err := credential.VerifyToken(token)
	if err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(cfg.StateDir, "mcp-credentials.json")
	storeJSON := `{"version":1,"credentials":[{"principal":{"id":"direct-default","class":"direct","name":"direct/default"},"verifier_algorithm":"sha256-v1","verifier":"` + digest + `","created_at":"2026-10-08T00:00:00Z","enabled":true},{"principal":{"id":"direct-secondary","class":"direct","name":"direct/secondary"},"verifier_algorithm":"sha256-v1","verifier":"` + digest + `","created_at":"2026-10-08T00:00:00Z","enabled":true}]}`
	if err := os.WriteFile(storePath, []byte(storeJSON), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.BearerTokenFile = ""
	cfg.CredentialStoreFile = storePath
	if _, err := New(cfg); err == nil || !strings.Contains(err.Error(), "duplicate MCP credential verifier") {
		t.Fatalf("New() error = %v, want duplicate verifier rejection", err)
	}
}

func TestAuthenticatedAgentEnvironmentIncludesStableInstanceID(t *testing.T) {
	cfg := testConfig(t, "bearer")
	cfg.InstanceID = "asa_0123456789abcdef0123456789abcdef"
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	unauthorized := httptest.NewRequest(http.MethodGet, "/agent-environment.json", nil)
	unauthorizedRecorder := httptest.NewRecorder()
	s.Handler().ServeHTTP(unauthorizedRecorder, unauthorized)
	if unauthorizedRecorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated identity read returned HTTP %d", unauthorizedRecorder.Code)
	}
	request := httptest.NewRequest(http.MethodGet, "/agent-environment.json", nil)
	request.Header.Set("Authorization", "Bearer mcp-token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("authenticated identity read returned HTTP %d", response.Code)
	}
	var environment struct {
		InstanceID string `json:"instance_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &environment); err != nil {
		t.Fatal(err)
	}
	if environment.InstanceID != cfg.InstanceID {
		t.Fatalf("authenticated instance_id = %q, want %q", environment.InstanceID, cfg.InstanceID)
	}
}

func TestExecutorTransportFailureClassifiesReplaySafety(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		status    string
		retryable bool
	}{
		{"connect", &executor.CallTransportError{Stage: "connect", NotStarted: true, Err: errors.New("dial failed")}, "not_started", true},
		{"prepare", &executor.CallTransportError{Stage: "prepare", NotStarted: true, Err: errors.New("invalid request")}, "not_started", false},
		{"canceled before send", &executor.CallTransportError{Stage: "send", NotStarted: true, Err: context.Canceled}, "not_started", false},
		{"response lost", &executor.CallTransportError{Stage: "receive", Err: errors.New("read failed")}, "outcome_uncertain", false},
		{"unclassified", errors.New("response missing"), "outcome_uncertain", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, resp, err := executorTransportErrorResult(tc.err)
			if err != nil || !result.IsError || resp.Status != tc.status || resp.Retryable != tc.retryable || resp.Error != tc.err.Error() || resp.OperatorHint == "" {
				t.Fatalf("bad classification: %+v, %v", resp, err)
			}
			raw, err := json.Marshal(result.Content)
			if err != nil || !strings.Contains(string(raw), tc.status) || !strings.Contains(string(raw), tc.err.Error()) {
				t.Fatalf("text fallback lacks replay evidence: %s (%v)", raw, err)
			}
		})
	}
}
