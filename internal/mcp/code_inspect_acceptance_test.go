package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/systemexec"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// This opt-in test proves source-build -> bearer MCP -> Unix Executor ->
// sandboxed worker source reads -> trusted real gopls -> direct-client output.
// It uses only disposable local state and never touches installed services.
// A passing SDK test is not proof of a particular ChatGPT UI's presentation.
func TestDirectMCPGoSemanticClientAcceptance(t *testing.T) {
	if testing.Short() || os.Getenv("ASA_MCP_GOPLS_ACCEPTANCE") != "1" {
		t.Skip("opt in to real direct MCP/gopls acceptance with ASA_MCP_GOPLS_ACCEPTANCE=1")
	}
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires an unprivileged Linux worker with Landlock, not root")
	}
	// Deliberately use the same trusted path and optional dependency as
	// production; do not weaken binary trust for the test.
	// Resolve the exact same ordered candidates as production, not merely
	// the presence of any trusted gopls. In pinned CI, the selected pathname
	// and raw executable SHA-256 are mandatory and any mismatch is fatal.
	selected := systemexec.First("/usr/local/bin/gopls", "/usr/bin/gopls")
	wantPath := os.Getenv("ASA_MCP_GOPLS_EXPECT_BINARY")
	wantSHA := os.Getenv("ASA_MCP_GOPLS_EXPECT_SHA256")
	if selected == "" {
		if wantPath != "" || wantSHA != "" {
			t.Fatalf("pinned gopls missing from production trusted lookup (expected %q)", wantPath)
		}
		t.Skip("trusted root-owned optional gopls not found at either production path")
	}
	if wantPath != "" && selected != wantPath {
		t.Fatalf("production gopls selection %q shadows expected pinned %q", selected, wantPath)
	}
	if wantSHA != "" {
		bytesSHA, err := hex.DecodeString(wantSHA)
		if err != nil || len(bytesSHA) != sha256.Size {
			t.Fatal("invalid expected pinned gopls SHA-256")
		}
		binary, err := os.Open(selected)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.New()
		_, copyErr := io.Copy(digest, binary)
		closeErr := binary.Close()
		if copyErr != nil || closeErr != nil {
			t.Fatalf("hash selected gopls: copy=%v close=%v", copyErr, closeErr)
		}
		got := hex.EncodeToString(digest.Sum(nil))
		if got != wantSHA {
			t.Fatalf("selected production gopls SHA-256 %s differs from pinned %s", got, wantSHA)
		}
		t.Logf("GOPLS_SELECTED_BINARY_PATH=%s SHA256=%s", selected, got)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("required Go toolchain is absent: %v", err)
	}
	runDirectMCPSemanticAcceptance(t, "", "")
}

func TestDirectMCPRustProjectAcceptance(t *testing.T) {
	rustup, toolchain := os.Getenv("AGENT_RUST_PROJECT_PROOF_RUSTUP"), os.Getenv("AGENT_RUST_PROJECT_PROOF_TOOLCHAIN")
	if testing.Short() || (rustup == "" && toolchain == "") {
		t.Skip("requires opt-in native Rustup and installed toolchain")
	}
	if rustup == "" || toolchain == "" {
		t.Fatal("incomplete native Rust acceptance inputs")
	}
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("requires unprivileged Linux worker")
	}
	runDirectMCPSemanticAcceptance(t, rustup, toolchain)
}

// One isolated, real bearer SDK -> Agent -> Unix Executor -> worker fixture.
// Both native Go and Rust acceptance share the actual process/lifecycle setup.
func runDirectMCPSemanticAcceptance(t *testing.T, rustup, toolchain string) {
	t.Helper()
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, "bearer")
	fixture := t.TempDir()
	cfg.WorkspaceDir = filepath.Join(fixture, "workspace")
	cfg.StateDir = filepath.Join(fixture, "state")
	cfg.LogDir = filepath.Join(fixture, "logs")
	cfg.ExecutorSocket = filepath.Join(fixture, "executor.sock")
	cfg.WorkerUser, cfg.AgentUser = current.Username, current.Username
	for _, dir := range []string{cfg.WorkspaceDir, cfg.StateDir, cfg.LogDir, filepath.Join(cfg.StateDir, "worker-home")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Retained worker-report receipts use the same private jobs store as
	// installed execution. Model the installed directory in this fixture.
	if err := os.Mkdir(filepath.Join(cfg.StateDir, "jobs"), 0711); err != nil {
		t.Fatal(err)
	}
	rustAnalyzer := ""
	if rustup != "" {
		home := filepath.Join(cfg.StateDir, "worker-home")
		bin := filepath.Join(home, ".cargo", "bin")
		if err := os.MkdirAll(bin, 0700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("cp", rustup, filepath.Join(bin, "rustup"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("copy native proxy: %v %s", err, out)
		}
		for _, name := range []string{"cargo", "rustc", "rustdoc", "rust-analyzer"} {
			if err := os.Symlink("rustup", filepath.Join(bin, name)); err != nil {
				t.Fatal(err)
			}
		}
		link := exec.Command(filepath.Join(bin, "rustup"), "toolchain", "link", "asa-mcp-project", toolchain)
		link.Env = []string{"HOME=" + home, "PATH=/usr/local/bin:/usr/bin:/bin:" + bin, "LANG=C.UTF-8", "RUSTUP_AUTO_INSTALL=0"}
		if out, err := link.CombinedOutput(); err != nil {
			t.Fatalf("link native toolchain: %v %s", err, out)
		}
		rustAnalyzer = filepath.Join(bin, "rust-analyzer")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(cfg.ExecutorToken), "audit-fingerprint.key"), []byte("v1:"+hex.EncodeToString(key)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(fixture, "config.json")
	if err := config.Save(cfgFile, cfg); err != nil {
		t.Fatal(err)
	}

	// A real compiled production executable contains the self-executing
	// workspace-helper. No fake Executor responses are used.
	agentBinary := filepath.Join(fixture, "ai-server-agent")
	build := exec.Command("go", "build", "-trimpath", "-o", agentBinary, "./cmd/ai-server-agent")
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build isolated Agent: %v: %s", err, output)
	}
	procCtx, stop := context.WithCancel(context.Background())
	process := exec.CommandContext(procCtx, agentBinary, "-config", cfgFile, "executor")
	var stderr bytes.Buffer
	process.Stdout, process.Stderr = &stderr, &stderr
	if err := process.Start(); err != nil {
		stop()
		t.Fatal(err)
	}
	terminated := make(chan error, 1)
	go func() { terminated <- process.Wait() }()
	t.Cleanup(func() {
		stop()
		select {
		case <-terminated:
		case <-time.After(5 * time.Second):
			t.Error("disposable Executor failed to stop")
		}
	})
	for until := time.Now().Add(8 * time.Second); ; {
		conn, err := net.DialTimeout("unix", cfg.ExecutorSocket, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		select {
		case exited := <-terminated:
			t.Fatalf("disposable Executor exited before readiness: %v; log=%q", exited, stderr.String())
		default:
		}
		if time.Now().After(until) {
			t.Fatalf("Executor was not ready: %v; log=%q", err, stderr.String())
		}
		time.Sleep(25 * time.Millisecond)
	}

	agent, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(agent.Handler())
	defer web.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	httpClient := web.Client()
	httpClient.Transport = bearerRoundTripper{base: httpClient.Transport, token: "mcp-token"}
	connect := func() *mcpsdk.ClientSession {
		t.Helper()
		client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "direct-gopls-acceptance", Version: "v1"}, nil)
		session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{
			Endpoint: web.URL + cfg.MCPPath, HTTPClient: httpClient,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	session := connect()
	defer func() { _ = session.Close() }()
	catalog, err := session.ListTools(ctx, &mcpsdk.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, tool := range catalog.Tools {
		if tool.Name == "code_project_inspect" {
			if tool.Annotations == nil || tool.Annotations.ReadOnlyHint ||
				tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint ||
				tool.Annotations.OpenWorldHint == nil || !*tool.Annotations.OpenWorldHint {
				t.Fatal("executable project analysis must disclose worker effects")
			}
			continue
		}
		if strings.HasPrefix(tool.Name, "code_") {
			seen[tool.Name] = true
			if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint ||
				tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
				t.Fatalf("%s changed read-only public contract", tool.Name)
			}
		}
	}
	for _, name := range []string{"code_definition", "code_references", "code_symbols", "code_diagnostics"} {
		if !seen[name] {
			t.Fatalf("public MCP catalog does not expose %s", name)
		}
	}
	// Every tool must deliver the same structured metadata and sufficiently
	// small text fallback to support text-only clients.
	call := func(name string, args map[string]any) (executor.Response, string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s transport: %v", name, err)
		}
		encoded, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var response executor.Response
		if err := json.Unmarshal(encoded, &response); err != nil {
			t.Fatalf("%s missing structured response: %v", name, err)
		}
		if result.IsError == response.OK {
			t.Fatalf("%s error hint disagrees with Executor result: %+v", name, response)
		}
		if len(result.Content) != 1 {
			t.Fatalf("%s text fallback item count = %d", name, len(result.Content))
		}
		text, ok := result.Content[0].(*mcpsdk.TextContent)
		if !ok {
			t.Fatalf("%s omitted text-only fallback: %T", name, result.Content[0])
		}
		if len(text.Text) > 32<<10 {
			t.Fatalf("%s unbounded fallback = %d bytes", name, len(text.Text))
		}
		return response, text.Text
	}

	if rustAnalyzer != "" {
		source := "fn main(){ let _ = fixture_core::answer(); }\n"
		const extraModules = 14
		for i := 0; i < extraModules; i++ {
			source += fmt.Sprintf("mod extra_%02d;\n", i)
		}
		files := map[string]string{
			"Cargo.toml":          "[workspace]\nmembers=[\"core\",\"cli\"]\nresolver=\"3\"\n",
			"rust-toolchain.toml": "[toolchain]\nchannel=\"asa-mcp-project\"\n",
			"core/Cargo.toml":     "[package]\nname=\"fixture_core\"\nversion=\"0.1.0\"\nedition=\"2024\"\n",
			"core/src/lib.rs":     "pub fn answer()->u32{7}\n",
			"core/build.rs":       "fn main(){std::fs::write(\"MCP-BUILD-RAN\",\"ok\").unwrap();}\n",
			"cli/Cargo.toml":      "[package]\nname=\"fixture_cli\"\nversion=\"0.1.0\"\nedition=\"2024\"\n[dependencies]\nfixture_core={path=\"../core\"}\n",
			"cli/src/main.rs":     source,
		}
		for i := 0; i < extraModules; i++ {
			files[fmt.Sprintf("cli/src/extra_%02d.rs", i)] = fmt.Sprintf("pub fn ref_%02d(){ let _=fixture_core::answer(); }\n", i)
		}
		for path, body := range files {
			file := filepath.Join(cfg.WorkspaceDir, path)
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		stat, _ := call("workspace_stat", map[string]any{"workspace": cfg.WorkspaceDir, "path": "cli/src/main.rs"})
		if !stat.OK || stat.FileVersion == "" {
			t.Fatalf("native source stat: %+v", stat)
		}
		target, _ := call("workspace_stat", map[string]any{"workspace": cfg.WorkspaceDir, "path": "core/src/lib.rs"})
		args := map[string]any{"workspace": cfg.WorkspaceDir, "path": "cli/src/main.rs", "file_version": stat.FileVersion,
			"analyzer": rustAnalyzer, "queries": []map[string]any{
				{"method": "definition", "character": strings.Index(source, "answer") + 1},
				{"method": "symbols", "path": "core/src/lib.rs", "file_version": target.FileVersion},
				{"method": "hover", "character": strings.Index(source, "answer") + 1},
				{"method": "rename", "character": strings.Index(source, "answer") + 1, "new_name": "renamed_answer"},
			}}
		result, fallback := call("code_project_inspect", args)
		if !result.OK || result.FileVersion != stat.FileVersion || !strings.Contains(result.Output, "core/src/lib.rs") ||
			!strings.Contains(result.Output, target.FileVersion) || !strings.Contains(result.Output, "u32") ||
			!strings.Contains(result.Output, `"source_versions":`) ||
			!strings.Contains(result.Output, `"complete":true`) {
			t.Fatalf("real native project MCP result: %+v", result)
		}
		if !strings.Contains(fallback, "core/src/lib.rs") {
			t.Fatalf("native project text fallback lost: %s", fallback)
		}
		if marker, err := os.ReadFile(filepath.Join(cfg.WorkspaceDir, "core", "MCP-BUILD-RAN")); err != nil || string(marker) != "ok" {
			t.Fatalf("worker build script not observed: %v %q", err, marker)
		}
		var report struct {
			Results []struct {
				Result json.RawMessage
			}
		}
		var plan struct {
			Status string
			Edits  []executor.WorkspaceFileEdit
		}
		if err := json.Unmarshal([]byte(result.Output), &report); err != nil || len(report.Results) != 4 {
			t.Fatalf("native rename report: %v %s", err, result.Output)
		}
		if err := json.Unmarshal(report.Results[3].Result, &plan); err != nil ||
			plan.Status != "versioned_plan" || len(plan.Edits) != 2+extraModules {
			t.Fatalf("cross-crate native edit plan missing: %v %s", err, report.Results[3].Result)
		}
		for _, edit := range plan.Edits {
			current, _ := call("workspace_stat", map[string]any{"workspace": cfg.WorkspaceDir, "path": edit.Path})
			if !current.OK || current.FileVersion != edit.FileVersion || edit.Content == nil ||
				!strings.Contains(*edit.Content, "renamed_answer") {
				t.Fatalf("plan mutated source or omitted exact version/content: %+v", edit)
			}
		}
		// Real concurrent source change after plan generation. The shared
		// mutation path preflights every target before writing the first.
		corePath := filepath.Join(cfg.WorkspaceDir, "core/src/lib.rs")
		coreOriginal := "pub fn answer()->u32{7}\n"
		if err := os.WriteFile(corePath, []byte(coreOriginal+"// external change\n"), 0600); err != nil {
			t.Fatal(err)
		}
		apply := func() executor.Response {
			value, _ := call("workspace_apply_edits", map[string]any{"workspace": cfg.WorkspaceDir, "edits": plan.Edits})
			return value
		}
		rejected := apply()
		if rejected.OK || rejected.Status != "not_started" {
			t.Fatalf("stale semantic plan not rejected before first write: %+v", rejected)
		}
		if got, err := os.ReadFile(filepath.Join(cfg.WorkspaceDir, "cli/src/main.rs")); err != nil || string(got) != source {
			t.Fatalf("stale semantic edit modified another file: %v %q", err, got)
		}
		// Re-plan against the current graph, preserving the external edit.
		args["queries"] = []map[string]any{{"method": "rename", "character": strings.Index(source, "answer") + 1, "new_name": "renamed_answer"}}
		fresh, _ := call("code_project_inspect", args)
		if !fresh.OK || json.Unmarshal([]byte(fresh.Output), &report) != nil || len(report.Results) != 1 ||
			json.Unmarshal(report.Results[0].Result, &plan) != nil || plan.Status != "versioned_plan" || len(plan.Edits) != 2+extraModules {
			t.Fatalf("fresh native rename plan: %+v", fresh)
		}
		if applied := apply(); !applied.OK || applied.Status != "complete" {
			t.Fatalf("shared versioned mutation failed: %+v", applied)
		}
		if got, err := os.ReadFile(corePath); err != nil || !strings.Contains(string(got), "pub fn renamed_answer()") ||
			!strings.Contains(string(got), "// external change") {
			t.Fatalf("native rename failed to preserve external edit: %v %q", err, got)
		}
		// The same-UID fixture cannot set supplementary process groups.
		// Verify native compilation as its owner; the root-Executor acceptance
		// separately exercises the authenticated run_program path.
		bin := filepath.Dir(rustAnalyzer)
		build := exec.CommandContext(ctx, filepath.Join(bin, "cargo"), "check", "--workspace", "--offline", "--locked")
		build.Dir = cfg.WorkspaceDir
		build.Env = []string{"HOME=" + filepath.Join(cfg.StateDir, "worker-home"), "PATH=" + bin + ":/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "RUSTUP_AUTO_INSTALL=0"}
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("renamed native project does not build: %v %s", err, out)
		}
		t.Logf("REAL_VERSIONED_RUST_RENAME_MCP_PASS files=%d", len(plan.Edits))
		// More than 12 files and a receipt larger than the text budget.
		// The same authenticated direct client must recover the exact report
		// without re-executing the mutation or depending on structured output.
		if err := os.Mkdir(filepath.Join(cfg.WorkspaceDir, "bulk"), 0700); err != nil {
			t.Fatal(err)
		}
		const count = 320
		bulk := make([]executor.WorkspaceFileEdit, 0, count)
		for i := 0; i < count; i++ {
			content := fmt.Sprintf("fixture-%03d", i)
			bulk = append(bulk, executor.WorkspaceFileEdit{Path: fmt.Sprintf("bulk/%03d.txt", i), MustNotExist: true, Content: &content})
		}
		bulkResult, bulkText := call("workspace_apply_edits", map[string]any{"workspace": cfg.WorkspaceDir, "edits": bulk})
		if !bulkResult.OK || bulkResult.JobID == "" || len(bulkResult.Output) <= cfg.EffectiveRuntime().TextFallbackBytes ||
			!strings.Contains(bulkText, bulkResult.JobID) {
			t.Fatalf("large receipt not recoverable: ok=%t job=%s bytes=%d recovery=%q", bulkResult.OK, bulkResult.JobID, len(bulkResult.Output), bulkResult.OutputRecoveryError)
		}
		artifactStatus, _ := call("job_status", map[string]any{"job_id": bulkResult.JobID})
		if !artifactStatus.OK || artifactStatus.Status != "artifact_available" || artifactStatus.ProcessStarted == nil ||
			*artifactStatus.ProcessStarted || artifactStatus.ExitCode != -1 {
			t.Fatalf("retained receipt asserted a process exit: %+v", artifactStatus)
		}
		var recovered strings.Builder
		offset := int64(0)
		reads := 0
		for {
			full, text := call("job_output", map[string]any{"job_id": bulkResult.JobID, "offset": offset})
			var window executor.Response
			if err := json.Unmarshal([]byte(text), &window); err != nil || !window.OK || window.JobID != bulkResult.JobID ||
				window.NextOffset == nil || window.EOF == nil || *window.NextOffset <= offset || !full.OK {
				t.Fatalf("text-only receipt window unavailable: %v %.200s", err, text)
			}
			if window.OutputEncoding != "utf-8" {
				t.Fatal("receipt not UTF-8")
			}
			recovered.WriteString(window.Output)
			offset = *window.NextOffset
			reads++
			if *window.EOF {
				break
			}
		}
		if recovered.String() != bulkResult.Output {
			t.Fatal("recovered edit receipt changed")
		}
		var outcome executor.WorkspaceEditResult
		if err := json.Unmarshal([]byte(recovered.String()), &outcome); err != nil || !outcome.Complete || outcome.Applied != count || len(outcome.Files) != count {
			t.Fatalf("receipt outcomes incomplete: %v applied=%d", err, outcome.Applied)
		}
		for i, entry := range outcome.Files {
			if entry.Status != "applied" || entry.FileVersion == "" || entry.Path != bulk[i].Path {
				t.Fatalf("wrong applied outcome: %+v", entry)
			}
			actual, err := os.ReadFile(filepath.Join(cfg.WorkspaceDir, entry.Path))
			if err != nil || string(actual) != *bulk[i].Content {
				t.Fatalf("actual file mismatch %s: %v", entry.Path, err)
			}
		}
		t.Logf("REAL_LARGE_EDIT_RECEIPT_TEXT_ONLY_PASS files=%d bytes=%d reads=%d", count, len(bulkResult.Output), reads)
		// Old source version must be rejected before dispatch of another native session.
		if err := os.WriteFile(filepath.Join(cfg.WorkspaceDir, "cli/src/main.rs"), []byte(source+"// changed\n"), 0600); err != nil {
			t.Fatal(err)
		}
		stale, _ := call("code_project_inspect", args)
		if stale.OK || stale.ErrorCode != "file_changed" {
			t.Fatalf("stale native source accepted: %+v", stale)
		}
		// A lost/in-flight project request must be discoverable and stoppable
		// through the same authenticated project API, not raw LSP access.
		// Use a deliberate non-responding worker adapter to make the
		// interleaving deterministic without racing native initialization.
		stalledAnalyzer := filepath.Join(cfg.WorkspaceDir, "stalled-analyzer")
		if err := os.WriteFile(stalledAnalyzer, []byte("#!/bin/sh\nprintf 'fixture analyzer waiting\\n' >&2\nexec sleep 60\n"), 0700); err != nil {
			t.Fatal(err)
		}
		current, _ := call("workspace_stat", map[string]any{"workspace": cfg.WorkspaceDir, "path": "cli/src/main.rs"})
		if !current.OK {
			t.Fatalf("current source: %+v", current)
		}
		activeCtx, stopActive := context.WithCancel(ctx)
		defer stopActive()
		type activeResult struct {
			result *mcpsdk.CallToolResult
			err    error
		}
		active := make(chan activeResult, 1)
		go func() {
			r, err := session.CallTool(activeCtx, &mcpsdk.CallToolParams{Name: "code_project_inspect", Arguments: map[string]any{
				"workspace": cfg.WorkspaceDir, "path": "cli/src/main.rs", "file_version": current.FileVersion,
				"analyzer": stalledAnalyzer, "queries": []map[string]any{{"method": "symbols"}},
			}})
			active <- activeResult{r, err}
		}()
		// Reconnect the SDK client under the same principal. Recovery does
		// not rely on the original MCP connection or native RPC cursor.
		recovery := connect()
		defer recovery.Close()
		recoverCall := func(op, id string) executor.Response {
			t.Helper()
			args := map[string]any{"workspace": cfg.WorkspaceDir, "operation": op}
			if id != "" {
				args["session_id"] = id
			}
			result, err := recovery.CallTool(ctx, &mcpsdk.CallToolParams{Name: "code_project_inspect", Arguments: args})
			if err != nil {
				t.Fatalf("recovery %s: %v", op, err)
			}
			data, err := json.Marshal(result.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			var reply executor.Response
			if json.Unmarshal(data, &reply) != nil || result.IsError == reply.OK {
				t.Fatalf("recovery %s: %+v", op, result)
			}
			return reply
		}
		id := ""
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			list := recoverCall("list", "")
			// Explicit tags for the snake_case transport identity.
			var listed []struct {
				ID     string `json:"session_id"`
				Status string `json:"status"`
			}
			if !list.OK || json.Unmarshal([]byte(list.Output), &listed) != nil {
				t.Fatalf("recovery list: %+v", list)
			}
			if len(listed) > 1 {
				t.Fatalf("unexpected leaked sessions: %s", list.Output)
			}
			if len(listed) == 1 && listed[0].Status == "running" {
				status := recoverCall("status", listed[0].ID)
				if status.OK && status.Stderr != nil && strings.Contains(status.Stderr.Output, "fixture analyzer waiting") {
					id = listed[0].ID
					break
				}
			}
			select {
			case unexpected := <-active:
				t.Fatalf("stalled request completed before recovery: %+v", unexpected)
			case <-time.After(25 * time.Millisecond):
			}
		}
		if id == "" {
			t.Fatal("active project session not discoverable")
		}
		closed := recoverCall("close", id)
		if !closed.OK || closed.Status != "closed" {
			t.Fatalf("reconnected close: %+v", closed)
		}
		select {
		case interrupted := <-active:
			if interrupted.err != nil || interrupted.result == nil || !interrupted.result.IsError {
				t.Fatalf("interrupted project call reported success or lost response: %+v", interrupted)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("original project operation did not terminate")
		}
		list := recoverCall("list", "")
		if !list.OK || list.Output != "[]" {
			t.Fatalf("project session leaked after close: %+v", list)
		}
		t.Log("REAL_PROJECT_SESSION_RECOVERY_MCP_PASS")
		t.Logf("REAL_AUTHENTICATED_RUST_PROJECT_MCP_PASS duration=%dms", result.DurationMS)
		return
	}

	// This realistic 53 KiB Go source exceeds the previous 32 KiB adapter
	// boundary and exercises the complete, untruncated didOpen document.
	source := "package demo\nfunc Hello() {}\nfunc main() { Hello() }\n" +
		strings.Repeat("// Representative Go source for a larger semantic document\n", 900)
	if len(source) <= 47_350 || len(source) >= 64<<10 {
		t.Fatalf("invalid large Go fixture length: %d", len(source))
	}
	for name, content := range map[string]string{
		"go.mod":    "module example.org/direct-gopls-acceptance\n\ngo 1.26.0\n",
		"main.go":   source,
		"target.go": "package demo\nfunc TargetValue() int { return 42 }\n",
		"caller.go": "package demo\nfunc Use() int { return TargetValue() }\n",
	} {
		if err := os.WriteFile(filepath.Join(cfg.WorkspaceDir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(path string) executor.Response {
		t.Helper()
		value, _ := call("workspace_stat", map[string]any{"workspace": cfg.WorkspaceDir, "path": path})
		if !value.OK || value.FileVersion == "" {
			t.Fatalf("worker stat %s: %+v", path, value)
		}
		return value
	}
	mainVersion := stat("main.go").FileVersion
	if size := stat("main.go").FileSize; size == nil || *size != int64(len(source)) {
		t.Fatal("MCP worker metadata did not preserve exact source length")
	}
	code := func(method, path, version string, line, column int) executor.Response {
		t.Helper()
		args := map[string]any{"workspace": cfg.WorkspaceDir, "path": path,
			"file_version": version, "line": line, "character": column}
		result, fallback := call("code_"+method, args)
		if result.OK && (result.FileVersion != version || !json.Valid([]byte(result.Output))) {
			t.Fatalf("code_%s omitted version or returned invalid JSON: %+v", method, result)
		}
		if result.OK && len(result.Output) < 4000 {
			var decoded executor.Response
			if err := json.Unmarshal([]byte(fallback), &decoded); err != nil || decoded.FileVersion != version ||
				decoded.Output != result.Output {
				t.Fatalf("code_%s small text fallback missing semantic content: %v", method, err)
			}
		}
		return result
	}
	started := time.Now()
	definition := code("definition", "main.go", mainVersion, 2, 14)
	if !definition.OK || !strings.Contains(definition.Output, "\"line\":1") {
		t.Fatalf("real large-Go definition failed: %+v", definition)
	}
	references := code("references", "main.go", mainVersion, 2, 14)
	if !references.OK || !strings.Contains(references.Output, "main.go") {
		t.Fatalf("real gopls references missing: %+v", references)
	}
	symbols := code("symbols", "main.go", mainVersion, 2, 14)
	if !symbols.OK || !strings.Contains(symbols.Output, "Hello") {
		t.Fatalf("real gopls symbols missing: %+v", symbols)
	}
	diagnostics := code("diagnostics", "main.go", mainVersion, 2, 14)
	if !diagnostics.OK {
		t.Fatalf("real gopls diagnostics failed: %+v", diagnostics)
	}
	// The stateless public MCP transport can be replaced between calls; the
	// owner/version must still select the correct workspace and source.
	_ = session.Close()
	session = connect()

	callerVersion := stat("caller.go").FileVersion
	targetVersion := stat("target.go").FileVersion
	target := code("definition", "caller.go", callerVersion, 1, 26)
	if !target.OK || !strings.Contains(target.Output, "\"uri\":\"target.go\"") ||
		!strings.Contains(target.Output, "\"file_version\":\""+targetVersion+"\"") {
		t.Fatalf("cross-file semantic target has no proven worker version: %+v", target)
	}
	replacement := "package demo\nfunc TargetValue() int { return 43 }\n"
	changed, _ := call("workspace_write", map[string]any{
		"workspace": cfg.WorkspaceDir, "path": "target.go", "content": replacement,
		"file_version": targetVersion,
	})
	if !changed.OK {
		t.Fatalf("version-pinned worker edit failed: %+v", changed)
	}
	updatedVersion := stat("target.go").FileVersion
	if updatedVersion == targetVersion {
		t.Fatal("target version did not advance")
	}
	refreshed := code("definition", "caller.go", callerVersion, 1, 26)
	if !refreshed.OK || !strings.Contains(refreshed.Output, "\"file_version\":\""+updatedVersion+"\"") {
		t.Fatalf("updated cross-file version absent: %+v", refreshed)
	}
	// The source itself must fail closed on a stale client-supplied version.
	revised := "package demo\nfunc Hello() {}\nfunc main() { neverDeclaredSymbol(); Hello() }\n"
	replaced, _ := call("workspace_write", map[string]any{
		"workspace": cfg.WorkspaceDir, "path": "main.go",
		"file_version": mainVersion, "content": revised,
	})
	if !replaced.OK {
		t.Fatalf("worker source edit rejected: %+v", replaced)
	}
	stale := code("definition", "main.go", mainVersion, 2, 37)
	if stale.OK || stale.ErrorCode != "file_changed" {
		t.Fatalf("stale source semantic query was accepted: %+v", stale)
	}
	newVersion := stat("main.go").FileVersion
	if newVersion == mainVersion {
		t.Fatal("source version did not advance")
	}
	broken := code("diagnostics", "main.go", newVersion, 2, 14)
	if !broken.OK || !strings.Contains(broken.Output, "neverDeclaredSymbol") {
		t.Fatalf("real gopls failed to diagnose updated broken source: %+v", broken)
	}
	outside := code("definition", "../invalid.go", newVersion, 0, 0)
	if outside.OK || outside.ErrorCode != "invalid_code_path" {
		t.Fatalf("out-of-workspace source path was accepted: %+v", outside)
	}
	sha := sha256.Sum256([]byte(source))
	t.Logf("DIRECT_REAL_GOPLS_PASS source_bytes=%d sha256=%s methods=4 cross_file_versions=2 stale_rejected=true elapsed=%s",
		len(source), hex.EncodeToString(sha[:]), time.Since(started))
}
