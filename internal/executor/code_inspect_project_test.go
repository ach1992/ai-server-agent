package executor

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProjectCodeRequiresExplicitWorkerAndValidQueries(t *testing.T) {
	req := Request{PrincipalID: "p", PrincipalClass: "direct", Workspace: "/workspace", FileVersion: "v1:fixture"}
	spec := &ProjectCodeSpec{Queries: []ProjectCodeQuery{{Method: "hover"}}}
	if err := validateProjectCode(spec, req); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Request){
		func(r *Request) { r.Root = true },
		func(r *Request) { r.Approval = true },
		func(r *Request) { r.PrincipalID = "" },
		func(r *Request) { r.PrincipalClass = "" },
		func(r *Request) { r.FileVersion = "" },
		func(r *Request) { r.Workspace = "" },
	} {
		invalid := req
		mutate(&invalid)
		if err := validateProjectCode(spec, invalid); err == nil {
			t.Fatalf("invalid authority accepted: %+v", invalid)
		}
	}
	for _, invalid := range []ProjectCodeSpec{
		{},
		{Queries: []ProjectCodeQuery{{Method: "execute_command"}}},
		{Queries: []ProjectCodeQuery{{Method: "rename"}}},
		{Queries: []ProjectCodeQuery{{Method: "hover", NewName: "ignored"}}},
		{Queries: []ProjectCodeQuery{{Method: "hover", Line: -1}}},
		{Queries: []ProjectCodeQuery{{Method: "hover", Path: "src/lib.rs"}}},
		{Queries: []ProjectCodeQuery{{Method: "hover", FileVersion: "v1:fixture"}}},
		{Queries: []ProjectCodeQuery{{Method: "hover", Path: "../outside.rs", FileVersion: "v1:fixture"}}},
		{Queries: spec.Queries, AllFeatures: true, Features: []string{"feature"}},
	} {
		if err := validateProjectCode(&invalid, req); err == nil {
			t.Fatalf("invalid query accepted: %+v", invalid)
		}
	}
	profile := projectRustProfile(ProjectCodeSpec{Features: []string{"fast"}, NoDefaultFeatures: true, Target: "native-target"}, "/workspace/Cargo.toml", projectArtifactScanHint{})
	raw, _ := json.Marshal(profile.initOptions)
	for _, want := range []string{`"linkedProjects":["/workspace/Cargo.toml"]`, `"buildScripts":{"enable":true}`, `"procMacro":{"enable":true}`, `"features":["fast"]`, `"noDefaultFeatures":true`, `"target":"native-target"`, `"cachePriming":{"enable":false}`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s: %s", want, raw)
		}
	}
	eager := true
	explicit := projectRustProfile(ProjectCodeSpec{CachePriming: &eager}, "/workspace/Cargo.toml", projectArtifactScanHint{})
	raw, _ = json.Marshal(explicit.initOptions)
	if !strings.Contains(string(raw), `"cachePriming":{"enable":true}`) {
		t.Fatalf("explicit eager priming lost: %s", raw)
	}
	passive := rustLSPProfile("/workspace/src/lib.rs", "/analyzer", "/rustc", "/sysroot", "2024")
	p, _ := json.Marshal(passive.initOptions)
	if !strings.Contains(string(p), `"edition":"2024"`) || !strings.Contains(string(p), `"buildScripts":{"enable":false}`) || !strings.Contains(string(p), `"procMacro":{"enable":false}`) {
		t.Fatalf("passive profile widened: %s", p)
	}
}

// Opt-in real native analyzer. The test creates private disposable Rustup
// links and local multi-crate source; never downloads or mutates the selected
// installed compiler/toolchain. All analyzer actions use the production
// worker session broker and safe versioned workspace reader.
func TestCodeInspectRealRustProjectBatch(t *testing.T) {
	installedRustup := os.Getenv("AGENT_RUST_PROJECT_PROOF_RUSTUP")
	toolchain := os.Getenv("AGENT_RUST_PROJECT_PROOF_TOOLCHAIN")
	if installedRustup == "" && toolchain == "" {
		t.Skip("requires installed worker Rustup and native toolchain directory")
	}
	if installedRustup == "" || toolchain == "" {
		t.Fatal("incomplete native proof inputs")
	}
	requireWorkerLandlockV2(t)
	s, req, workspace := testStdioBroker(t)
	s.runs = newRunLimiterWith(2, 1)
	home := filepath.Join(s.cfg.StateDir, "worker-home")
	bin := filepath.Join(home, ".cargo", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	// Copy exact proxy basename so Rustup and its aliases retain argv[0].
	copyProxy := exec.Command("cp", installedRustup, filepath.Join(bin, "rustup"))
	if out, err := copyProxy.CombinedOutput(); err != nil {
		t.Fatalf("copy fixture proxy: %v %s", err, out)
	}
	for _, name := range []string{"cargo", "rustc", "rustdoc", "rust-analyzer"} {
		if err := os.Symlink("rustup", filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	env := commandEnv(home, executionPath(home, false))
	link := exec.Command(filepath.Join(bin, "rustup"), "toolchain", "link", "asa-project-fixture", toolchain)
	link.Env = env
	if out, err := link.CombinedOutput(); err != nil {
		t.Fatalf("link fixture native toolchain: %v %s", err, out)
	}
	helper := os.Getenv("AGENT_RUST_PROJECT_PROOF_HELPER")
	if helper == "" {
		goBin, err := exec.LookPath("go")
		if err != nil {
			t.Fatal(err)
		}
		helper = filepath.Join(t.TempDir(), "asa-project-helper")
		build := exec.Command(goBin, "build", "-o", helper, "./cmd/ai-server-agent")
		build.Dir = filepath.Join("..", "..")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("helper: %v %s", err, out)
		}
	}
	s.workspaceHelperBinary = helper
	externalInput := filepath.Join(t.TempDir(), "generated-type")
	if err := os.WriteFile(externalInput, []byte("u32"), 0600); err != nil {
		t.Fatal(err)
	}
	source := "fn main() { let value = fixture_core::answer(); let _: u32 = value; let _ = fixture_core::from_macro(); let _ = fixture_core::GENERATED; let _ = fixture_core::EXTERNAL_TYPE; let _: &dyn fixture_core::Answer = &fixture_core::Value; }\n"
	files := map[string]string{
		"Cargo.toml":          "[workspace]\nmembers=[\"core\",\"cli\",\"derive\"]\nresolver=\"3\"\n",
		"rust-toolchain.toml": "[toolchain]\nchannel=\"asa-project-fixture\"\n",
		"core/Cargo.toml":     "[package]\nname=\"fixture_core\"\nversion=\"0.1.0\"\nedition=\"2024\"\n[features]\ndefault=[\"enabled\"]\nenabled=[]\n[dependencies]\nfixture_macro={path=\"../derive\"}\n",
		"core/build.rs": fmt.Sprintf(`fn main() {
    let input = %q;
    let ty = std::fs::read_to_string(input).unwrap();
    println!("cargo:rerun-if-changed={}", input);
    let out = std::env::var("OUT_DIR").unwrap();
    std::fs::write(std::path::Path::new(&out).join("generated.rs"),
        format!("pub const GENERATED: u32 = 7; pub const EXTERNAL_TYPE: {} = 11;", ty)).unwrap();
    std::fs::write("BUILD-SCRIPT-RAN", "worker").unwrap();
}`+"\n", externalInput),
		"core/src/lib.rs":   "include!(concat!(env!(\"OUT_DIR\"), \"/generated.rs\"));\n#[cfg(feature=\"enabled\")]\npub fn answer() -> u32 { GENERATED }\n#[cfg(not(feature=\"enabled\"))]\npub fn answer() -> u64 { 9 }\nfixture_macro::declare!();\npub trait Answer { fn value(&self)->u32; }\npub struct Value;\nimpl Answer for Value { fn value(&self)->u32{7} }\n",
		"derive/Cargo.toml": "[package]\nname=\"fixture_macro\"\nversion=\"0.1.0\"\nedition=\"2021\"\n[lib]\nproc-macro=true\n",
		"derive/src/lib.rs": "use proc_macro::TokenStream;\n#[proc_macro]\npub fn declare(_:TokenStream)->TokenStream { \"pub fn from_macro()->u32 { 8 }\".parse().unwrap() }\n",
		"cli/Cargo.toml":    "[package]\nname=\"fixture_cli\"\nversion=\"0.1.0\"\nedition=\"2024\"\n[dependencies]\nfixture_core={path=\"../core\",default-features=false}\n[features]\ndefault=[\"fixture_core/enabled\"]\n",
		"cli/src/main.rs":   source,
	}
	for name, body := range files {
		path := filepath.Join(workspace, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stat := func(path string) string {
		t.Helper()
		r := s.workerWorkspaceFile(context.Background(), Request{Action: "workspace_stat", Workspace: workspace, Path: path})
		if !r.OK || r.FileVersion == "" {
			t.Fatalf("stat %s: %+v", path, r)
		}
		return r.FileVersion
	}
	req.Path, req.FileVersion = "cli/src/main.rs", stat("cli/src/main.rs")
	pos := strings.Index(source, "answer")
	req.ProjectCode = &ProjectCodeSpec{Analyzer: filepath.Join(bin, "rust-analyzer"), Queries: []ProjectCodeQuery{
		{Method: "definition", Character: pos + 1}, {Method: "hover", Character: pos + 1}, {Method: "symbols"},
		{Method: "references", Character: pos + 1}, {Method: "signature_help", Character: pos + 7},
		{Method: "hover", Character: strings.Index(source, "from_macro") + 1},
		{Method: "hover", Character: strings.Index(source, "GENERATED") + 1},
		{Method: "implementation", Character: strings.Index(source, "Answer") + 1},
	}}
	req.TimeoutMS = 90000
	call := func() projectCodeReport {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
		defer cancel()
		resp := s.codeProjectInspect(ctx, req)
		if !resp.OK {
			t.Fatalf("native project analysis failed: %+v", resp)
		}
		var report projectCodeReport
		if err := json.Unmarshal([]byte(resp.Output), &report); err != nil {
			t.Fatal(err)
		}
		if !report.Complete || report.GraphStatus != "native_ready" || len(report.Results) != len(req.ProjectCode.Queries) {
			t.Fatalf("incomplete native report: %s", resp.Output)
		}
		t.Logf("native batch total=%dms init=%dms: %s", resp.DurationMS, report.InitializationMS, resp.Output)
		s.sessions.mu.Lock()
		active := len(s.sessions.sessions)
		s.sessions.mu.Unlock()
		if active != 0 {
			t.Fatalf("project broker leak: %d", active)
		}
		return report
	}
	report := call()
	def := string(report.Results[0].Result)
	if !strings.Contains(def, "core/src/lib.rs") || !strings.Contains(def, stat("core/src/lib.rs")) {
		t.Fatalf("cross-crate definition not proven: %s", def)
	}
	if !strings.Contains(string(report.Results[1].Result), "u32") {
		t.Fatalf("default feature type not resolved: %s", report.Results[1].Result)
	}
	if len(report.Results) < 7 || !strings.Contains(string(report.Results[5].Result), "from_macro") || !strings.Contains(string(report.Results[5].Result), "u32") {
		t.Fatalf("native proc-macro result unresolved: %+v", report.Results)
	}
	if !strings.Contains(string(report.Results[6].Result), "GENERATED") || !strings.Contains(string(report.Results[6].Result), "u32") {
		t.Fatalf("generated Rust result unresolved: %s", report.Results[6].Result)
	}
	if len(report.Results) != 8 || !strings.Contains(string(report.Results[7].Result), "core/src/lib.rs") ||
		!strings.Contains(string(report.Results[7].Result), stat("core/src/lib.rs")) {
		t.Fatalf("native implementation navigation not proven: %+v", report.Results)
	}
	if b, err := os.ReadFile(filepath.Join(workspace, "core", "BUILD-SCRIPT-RAN")); err != nil || string(b) != "worker" {
		t.Fatalf("authorized project build script missing: %v %q", err, b)
	}
	// The caller may select eager native priming for a broad batch. Compare
	// actual semantic outputs on identical source versions and context.
	if report.ArtifactScanHint.Status != "requested" || report.ArtifactScanHint.ExcludeDirectory != filepath.Join(workspace, "target") {
		t.Fatalf("native default target hint missing: %+v", report.ArtifactScanHint)
	}
	lazy := report
	eagerPriming := true
	req.ProjectCode.CachePriming = &eagerPriming
	eager := call()
	req.ProjectCode.CachePriming = nil
	if lazy.RequestedCachePriming || !eager.RequestedCachePriming ||
		len(lazy.Results) != len(eager.Results) {
		t.Fatalf("native priming selection lost: lazy=%+v eager=%+v", lazy, eager)
	}
	for i := range lazy.Results {
		if string(lazy.Results[i].Result) != string(eager.Results[i].Result) {
			t.Fatalf("priming changed semantic result %d: lazy=%s eager=%s", i, lazy.Results[i].Result, eager.Results[i].Result)
		}
	}
	t.Logf("REAL_RUST_PRIMING_EQUIVALENCE_PASS lazy_init=%dms eager_init=%dms", lazy.InitializationMS, eager.InitializationMS)
	// An external build input is not represented by the selected source,
	// manifest or Git version. Fresh native sessions must see its real
	// generated type. Never advertise full graph identity from these pins.
	originalQueries := req.ProjectCode.Queries
	req.ProjectCode.Queries = []ProjectCodeQuery{{Method: "hover", Character: strings.Index(source, "EXTERNAL_TYPE") + 1}}
	beforeExternal := call()
	if !strings.Contains(string(beforeExternal.Results[0].Result), "EXTERNAL_TYPE") ||
		!strings.Contains(string(beforeExternal.Results[0].Result), "u32") {
		t.Fatalf("external generated input positive control unresolved: %s", beforeExternal.Results[0].Result)
	}
	if err := os.WriteFile(externalInput, []byte("u64"), 0600); err != nil {
		t.Fatal(err)
	}
	afterExternal := call()
	if beforeExternal.FileVersion != afterExternal.FileVersion ||
		beforeExternal.ManifestVersion != afterExternal.ManifestVersion ||
		!strings.Contains(string(afterExternal.Results[0].Result), "EXTERNAL_TYPE") ||
		!strings.Contains(string(afterExternal.Results[0].Result), "u64") {
		t.Fatalf("fresh native generated input not resolved: before=%s after=%s", beforeExternal.Results[0].Result, afterExternal.Results[0].Result)
	}
	t.Logf("REAL_RUST_EXTERNAL_BUILD_INPUT_PASS unchanged source+manifest; native generated u32 -> u64")
	if err := os.WriteFile(externalInput, []byte("u32"), 0600); err != nil {
		t.Fatal(err)
	}
	// Exercise native project-owned target-dir (including spaces), without
	// deleting the original warm artifacts or changing Cargo's selection.
	configDir := filepath.Join(workspace, ".cargo")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "config.toml")
	if err := os.WriteFile(configPath, []byte("[build]\ntarget-dir = \"build output\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	req.ProjectCode.Queries = []ProjectCodeQuery{{Method: "hover", Character: strings.Index(source, "GENERATED") + 1}}
	for _, eager := range []bool{false, true} {
		req.ProjectCode.CachePriming = &eager
		actual := call()
		if actual.ArtifactScanHint.Status != "requested" || actual.ArtifactScanHint.ExcludeDirectory != filepath.Join(workspace, "build output") ||
			!strings.Contains(string(actual.Results[0].Result), "GENERATED") || !strings.Contains(string(actual.Results[0].Result), "u32") {
			t.Fatalf("custom native target semantic failure: hint=%+v result=%s", actual.ArtifactScanHint, actual.Results[0].Result)
		}
	}
	t.Log("REAL_RUST_CUSTOM_TARGET_WARM_PASS")
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	req.ProjectCode.CachePriming = nil
	req.ProjectCode.Queries = originalQueries
	// Multi-source reuse: two actual crates and a return to the original
	// source in one native session. Every selected source is version-pinned.
	coreVersion := stat("core/src/lib.rs")
	req.ProjectCode.Queries = []ProjectCodeQuery{
		{Method: "definition", Character: pos + 1},
		{Method: "symbols", Path: "core/src/lib.rs", FileVersion: coreVersion},
		{Method: "hover", Character: pos + 1},
		{Method: "diagnostics", Path: "core/src/lib.rs", FileVersion: coreVersion},
		{Method: "symbols"},
	}
	multi := call()
	if multi.SourceVersions["core/src/lib.rs"] != coreVersion || multi.SourceVersions[req.Path] != req.FileVersion ||
		!strings.Contains(string(multi.Results[1].Result), "answer") ||
		!strings.Contains(string(multi.Results[2].Result), "u32") ||
		!strings.Contains(string(multi.Results[3].Result), "items") {
		t.Fatalf("multi-source semantic results/version mismatch: %+v", multi)
	}
	req.ProjectCode.Queries = []ProjectCodeQuery{
		{Method: "symbols", Path: "core/src/lib.rs", FileVersion: "v1:stale"},
	}
	if stale := s.codeProjectInspect(context.Background(), req); stale.OK || stale.ErrorCode != "file_changed" {
		t.Fatalf("stale secondary source accepted: %+v", stale)
	}
	req.ProjectCode.Queries = []ProjectCodeQuery{
		{Method: "symbols", Path: req.Path, FileVersion: "v1:stale"},
	}
	if conflict := s.codeProjectInspect(context.Background(), req); conflict.OK || conflict.ErrorCode != "code_project_source_version_conflict" {
		t.Fatalf("inconsistent batch versions accepted: %+v", conflict)
	}
	req.ProjectCode.Queries = originalQueries
	req.ProjectCode.NoDefaultFeatures = true
	report = call()
	if !strings.Contains(string(report.Results[1].Result), "u64") {
		t.Fatalf("alternate feature graph not resolved: %s", report.Results[1].Result)
	}
	// A native project session must not be started for an obsolete version.
	if err := os.WriteFile(filepath.Join(workspace, req.Path), []byte(source+"// edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if stale := s.codeProjectInspect(context.Background(), req); stale.OK || stale.ErrorCode != "file_changed" {
		t.Fatalf("stale project source accepted: %+v", stale)
	}
	req.FileVersion = stat(req.Path)
	req.ProjectCode.NoDefaultFeatures = false
	req.ProjectCode.Queries = []ProjectCodeQuery{{Method: "definition", Character: pos + 1}}
	s.codeTargetSnapshotHook = func() {
		if err := os.WriteFile(filepath.Join(workspace, "core/src/lib.rs"), []byte(files["core/src/lib.rs"]+"// raced target\n"), 0600); err != nil {
			panic(err)
		}
	}
	changed := s.codeProjectInspect(context.Background(), req)
	s.codeTargetSnapshotHook = nil
	if changed.OK || !strings.Contains(changed.Output, "code_target_changed") {
		t.Fatalf("raced project target was accepted or conflict lost: %+v", changed)
	}
	if err := os.WriteFile(filepath.Join(workspace, req.Path), []byte("fn broken( {\n"), 0600); err != nil {
		t.Fatal(err)
	}
	req.FileVersion = stat(req.Path)
	req.ProjectCode.Queries = []ProjectCodeQuery{{Method: "diagnostics"}}
	report = call()
	if !strings.Contains(string(report.Results[0].Result), "syntax-error") {
		t.Fatalf("native syntax diagnostic missing: %s", report.Results[0].Result)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := s.codeProjectInspect(ctx, req)
	if canceled.OK {
		t.Fatal("canceled batch reported success")
	}
	s.sessions.mu.Lock()
	active := len(s.sessions.sessions)
	s.sessions.mu.Unlock()
	if active != 0 {
		t.Fatalf("canceled project session leak: %d", active)
	}
	fmt.Println("REAL_RUST_PROJECT_BATCH_PASS")
}

// A real broker child verifies that native readiness waits for the independent
// status signal and still answers configuration requests before asking for a
// positively loaded workspace report.
func TestRustProjectReadinessFixtureProcess(t *testing.T) {
	if len(os.Args) < 2 || !strings.HasPrefix(os.Args[len(os.Args)-1], "asa-rust-ready-") {
		return
	}
	mode := os.Args[len(os.Args)-1]
	reader := bufio.NewReader(os.Stdin)
	send := func(m any) {
		if err := fixtureLSPSend(os.Stdout, m); err != nil {
			os.Exit(51)
		}
	}
	status := func(health string, quiet bool) {
		send(map[string]any{"jsonrpc": "2.0", "method": "experimental/serverStatus", "params": map[string]any{"health": health, "quiescent": quiet}})
	}
	status("ok", false)
	send(map[string]any{"jsonrpc": "2.0", "id": 71, "method": "workspace/configuration", "params": map[string]any{"items": []any{}}})
	msg, err := fixtureLSPPacket(reader)
	if err != nil || string(msg.ID) != "71" || msg.Method != "" {
		os.Exit(52)
	}
	if mode == "asa-rust-ready-busy" {
		// No final native status: the client must not claim readiness.
		_, _ = fixtureLSPPacket(reader)
		return
	}
	health := "ok"
	if mode == "asa-rust-ready-unhealthy" {
		health = "error"
	}
	status(health, true)
	msg, err = fixtureLSPPacket(reader)
	if err != nil || msg.Method != "rust-analyzer/analyzerStatus" {
		os.Exit(53)
	}
	send(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": "Workspaces: Loaded 1 package"})
	_, _ = fixtureLSPPacket(reader)
}

func TestRustProjectReadinessWaitsForNativeStatus(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"ready", ""}, {"unhealthy", "rust_project_not_healthy"}, {"busy", "context deadline exceeded"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			s, owner, workspace := testStdioBroker(t)
			id, err := s.workerStdioSession(owner, projectLSPKind, workspace, os.Args[0], "-test.run=^TestRustProjectReadinessFixtureProcess$", "--", "asa-rust-ready-"+tc.mode)
			if err != nil {
				t.Fatal(err)
			}
			defer s.workerStdioClose(owner, id)
			w := newLSPWire(s, owner, id)
			w.projectMode = true
			timeout := 5 * time.Second
			if tc.mode == "busy" {
				timeout = 400 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			err = w.waitRustProjectReady(ctx)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("readiness %s: %v", tc.mode, err)
			}
		})
	}
}
