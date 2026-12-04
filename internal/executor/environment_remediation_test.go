package executor

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEnvironmentPassiveDurabilityNeverRunsGitConversion(t *testing.T) {
	s, root := environmentTestServer(t)
	repo, _ := initEnvironmentFixture(t, root, map[string]string{
		".gitattributes":      "Cargo.toml filter=fixture-clean\n.cargo/config.toml filter=fixture-process\nbuild.rs filter=unspecified\n",
		"Cargo.toml":          "[package]\nname='fixture'\nversion='0.1.0'\n",
		".cargo/config.toml":  "[build]\ntarget='host-tuple'\n",
		"build.rs":            "fn main() {}\n",
		"rust-toolchain.toml": "[toolchain]\nchannel='1.88.0'\n",
	})
	// Harmless, disposable identity filter and marker. No real project,
	// credentials or external network is involved.
	marker := filepath.Join(repo, "FILTER-RAN")
	clean := "printf clean >> " + shellQuote(marker) + "; cat"
	process := "printf process >> " + shellQuote(marker) + "; exit 1"
	environmentGitFixture(t, repo, "config", "filter.fixture-clean.clean", clean)
	environmentGitFixture(t, repo, "config", "filter.fixture-process.process", process)
	// Attribute value "unspecified" is a real driver name, not absence.
	environmentGitFixture(t, repo, "config", "filter.unspecified.clean", clean)
	for _, path := range []string{"Cargo.toml", ".cargo/config.toml", "build.rs"} {
		f, err := os.OpenFile(filepath.Join(repo, path), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("\n# fixture content differs\n"); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	summary, code, err := s.inspectRepositoryEnvironment(context.Background(), repo)
	if err != nil {
		t.Fatalf("passive inspect %s: %v", code, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("passive discovery ran an external filter: %v", err)
	}
	states := map[string]EnvironmentDeclaration{}
	for _, d := range summary.Declarations {
		states[d.Path] = d
	}
	for _, path := range []string{"Cargo.toml", ".cargo/config.toml", "build.rs"} {
		d := states[path]
		if !d.Tracked || d.MatchesHead || d.DurabilityStatus != "unknown" || d.SHA256 == "" {
			t.Fatalf("conversion-dependent declaration not explicitly unknown: %+v", d)
		}
	}
	if d := states["rust-toolchain.toml"]; !d.Tracked || !d.MatchesHead || d.DurabilityStatus != "matches_head" {
		t.Fatalf("ordinary unconverted declaration lost: %+v", d)
	}
	if !strings.Contains(strings.Join(summary.Warnings, "\n"), "unknown without native conversion") {
		t.Fatalf("conversion uncertainty not diagnosed: %v", summary.Warnings)
	}
	// An intentional ordinary Git operation still uses its native filter;
	// passive-only controls do not edit the repository or global config.
	environmentGitFixture(t, repo, "add", "--", "Cargo.toml")
	content, err := os.ReadFile(marker)
	if err != nil || !strings.Contains(string(content), "clean") {
		t.Fatalf("explicit native Git filter behavior lost: %q %v", content, err)
	}
}

func TestEnvironmentDurabilityAutocrlfAndStagedState(t *testing.T) {
	s, root := environmentTestServer(t)
	repo, _ := initEnvironmentFixture(t, root, map[string]string{"Cargo.toml": "[package]\nname='demo'\n"})
	probe := func() EnvironmentDeclaration {
		b := &environmentBuilder{server: s, root: repo}
		if _, ok := b.readDeclaration(context.Background(), "Cargo.toml", "language_manifest"); !ok || len(b.declarations) != 1 {
			t.Fatalf("missing declaration: %+v", b)
		}
		return b.declarations[0]
	}
	environmentGitFixture(t, repo, "config", "core.autocrlf", "true")
	if err := os.WriteFile(filepath.Join(repo, "Cargo.toml"), []byte("[package]\r\nname='demo'\r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if d := probe(); d.DurabilityStatus != "unknown" || !d.Tracked || d.MatchesHead {
		t.Fatalf("autocrlf comparison: %+v", d)
	}
	for _, setting := range []string{"input", "yes"} {
		environmentGitFixture(t, repo, "config", "core.autocrlf", setting)
		if d := probe(); d.DurabilityStatus != "unknown" {
			t.Fatalf("native autocrlf setting %s: %+v", setting, d)
		}
	}
	// A valueless Git boolean means true, not the explicit empty string.
	environmentGitFixture(t, repo, "config", "--unset", "core.autocrlf")
	configFile := filepath.Join(repo, ".git", "config")
	f, err := os.OpenFile(configFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n[core]\n autocrlf\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if d := probe(); d.DurabilityStatus != "unknown" {
		t.Fatalf("implicit true autocrlf: %+v", d)
	}
	environmentGitFixture(t, repo, "config", "core.autocrlf", "false")
	if d := probe(); d.DurabilityStatus != "differs_from_head" {
		t.Fatalf("unconverted CRLF differs: %+v", d)
	}
	environmentGitFixture(t, repo, "add", "Cargo.toml")
	if err := os.WriteFile(filepath.Join(repo, "Cargo.toml"), []byte("[package]\nname='demo'\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if d := probe(); d.DurabilityStatus != "differs_from_head" {
		t.Fatalf("staged declaration differs: %+v", d)
	}
}

func TestRustRecognizedFieldDiagnosticsPreserveDeclarationFidelity(t *testing.T) {
	m := parseRustManifest([]byte(`[package]
name=17
edition.workspace=[true]
rust-version=88
links=false
build=42
[workspace]
members="crates/*"
default-members=["ok",9]
exclude=[]
resolver=3
[workspace.package]
edition=false
rust-version=1.88
[features]
default=["valid",9]
valid=[]
bad="valid"
`))
	if m.ParseStatus != "parsed" || m.Package == nil || m.Workspace == nil ||
		m.Package.Name != "" || m.Package.EditionInherited || !m.Package.editionDeclared ||
		m.Package.RustVersion != "" || m.Package.Links != "" || m.Package.BuildScript != "" ||
		m.Workspace.Members != nil || m.Workspace.DefaultMembers != nil ||
		m.Workspace.Exclude == nil || m.Workspace.Resolver != "" ||
		m.DefaultFeatures != nil || !reflect.DeepEqual(m.Features, []string{"valid"}) {
		t.Fatalf("invalid values became valid or valid empty arrays lost: %+v %+v %+v", m, m.Package, m.Workspace)
	}
	joined := strings.Join(m.Diagnostics, "\n")
	for _, field := range []string{"package.name", "package.edition", "package.rust-version", "package.links", "package.build", "workspace.members", "workspace.default-members", "workspace.resolver", "workspace.package.edition", "workspace.package.rust-version", "features.default", "features.bad"} {
		if !strings.Contains(joined, field+":") {
			t.Fatalf("missing diagnostic %s: %v", field, m.Diagnostics)
		}
	}
	if !reflect.DeepEqual(m.EmptyArrays, []string{"workspace.exclude", "features.valid"}) {
		t.Fatalf("valid array presence: %v", m.EmptyArrays)
	}
	tc := parseRustToolchain("rust-toolchain.toml", []byte("[toolchain]\nchannel='1.88.0'\npath='/custom'\ncomponents=['rustfmt',42]\ntargets='wasm'\nprofile=2\n"))
	if tc.ParseStatus != "parsed" || !tc.CustomPathDeclared || tc.Components != nil || tc.Targets != nil || len(tc.Diagnostics) < 4 {
		t.Fatalf("invalid Rustup combinations not explained: %+v", tc)
	}
	for _, value := range []string{"target='host-tuple'", "target=['a','b']"} {
		cfg := parseRustConfig(".cargo/config.toml", []byte("[build]\n"+value))
		if cfg.ParseStatus != "parsed" || len(cfg.Diagnostics) != 0 || len(cfg.BuildTargets) == 0 {
			t.Fatalf("valid native Cargo target form lost: %+v", cfg)
		}
	}
	cfg := parseRustConfig(".cargo/config.toml", []byte("[build]\ntarget=['a',7]\n[target]\nwrong=42\n"))
	if cfg.ParseStatus != "parsed" || cfg.BuildTargets != nil || len(cfg.Diagnostics) != 2 {
		t.Fatalf("malformed Cargo target evidence: %+v", cfg)
	}
}

func TestRustUnavailableHigherPrecedenceNeverSubstitutesLowerPin(t *testing.T) {
	for _, kind := range []string{"ignored", "too_large", "unreadable", "malformed", "conflicting", "missing_table", "absent"} {
		t.Run(kind, func(t *testing.T) {
			s, root := environmentTestServer(t)
			repo, _ := initEnvironmentFixture(t, root, map[string]string{
				"Cargo.toml":          "[package]\nname='demo'\nversion='0.1.0'\nrust-version='1.85'\n",
				"rust-toolchain.toml": "[toolchain]\nchannel='1.88.0'\n",
			})
			high := filepath.Join(repo, "rust-toolchain")
			switch kind {
			case "ignored":
				if err := os.Symlink("rust-toolchain.toml", high); err != nil {
					t.Fatal(err)
				}
			case "too_large":
				if err := os.WriteFile(high, []byte(strings.Repeat("x", maxEnvironmentFileBytes+1)), 0644); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if os.Geteuid() == 0 {
					t.Skip("worker-owned root fixture can read chmod-000")
				}
				if err := os.WriteFile(high, []byte("stable"), 0000); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if err := os.WriteFile(high, []byte("[toolchain]\nchannel=42\n"), 0644); err != nil {
					t.Fatal(err)
				}
			case "conflicting":
				if err := os.WriteFile(high, []byte("[toolchain]\nchannel='stable'\npath='/custom'\n"), 0644); err != nil {
					t.Fatal(err)
				}
			case "missing_table":
				if err := os.WriteFile(high, []byte("[other]\nchannel='stable'\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			b := &environmentBuilder{server: s, root: repo, languages: map[string]map[string]bool{}, tools: map[string]*EnvironmentTool{}}
			b.discoverRust(context.Background())
			if b.rust == nil || b.rust.ResolutionStatus != "native_probe_required" {
				t.Fatalf("missing Rust evidence: %+v", b.rust)
			}
			compiler := b.tools["rustc"]
			if kind == "absent" {
				if len(b.rust.Toolchains) != 1 || len(compiler.Requirements) != 2 || b.rust.ToolchainPrecedenceStatus != "same_directory_declaration" {
					t.Fatalf("valid lower-only pin lost: %+v %+v", b.rust, compiler)
				}
				return
			}
			if len(b.rust.Toolchains) != 2 || b.rust.Toolchains[0].File != "rust-toolchain" ||
				b.rust.ToolchainPrecedenceStatus != "unresolved_declaration" ||
				len(compiler.Requirements) != 1 || compiler.Requirements[0].Mode != "minimum" {
				t.Fatalf("higher precedence uncertainty lost: %+v %+v", b.rust, compiler)
			}
			if kind == "ignored" || kind == "too_large" || kind == "unreadable" {
				if b.rust.Toolchains[0].ReadStatus != kind {
					t.Fatalf("read status: %+v", b.rust.Toolchains[0])
				}
			} else if len(b.rust.Toolchains[0].Diagnostics) == 0 {
				t.Fatalf("missing declaration diagnostic: %+v", b.rust.Toolchains[0])
			}
		})
	}
}

func TestEnvironmentProxyInvocationAcrossCandidateSources(t *testing.T) {
	s, root := environmentTestServer(t)
	s.cfg.StateDir = t.TempDir()
	provisionSharedWorkerHome(t, s.cfg.StateDir)
	home, err := s.workerSessionHome()
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := initEnvironmentFixture(t, root, map[string]string{"Cargo.toml": "[package]\nname='demo'\n"})
	bin := filepath.Join(home, ".cargo", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	proxy := filepath.Join(bin, "rustup")
	if err := os.WriteFile(proxy, []byte("#!/bin/sh\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	locations := []string{bin, filepath.Join(root, ".cargo", "bin"), filepath.Join(root, ".local", "bin"), filepath.Join(root, ".toolchains", "rust1.88.0", "bin")}
	for _, dir := range locations {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"cargo", "rustc"} {
			if err := os.Symlink(proxy, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"cargo", "rustc"} {
		candidates := s.environmentExecutableCandidates(repo, name)
		paths := map[string]environmentExecutableCandidate{}
		for _, c := range candidates {
			paths[c.path] = c
		}
		for _, dir := range locations {
			path := filepath.Join(dir, name)
			c, ok := paths[path]
			if !ok || c.resolved != proxy || (c.source != "worker_cache" && c.source != "worker_home") {
				t.Fatalf("alias collapsed or trusted: %s %+v", path, candidates)
			}
		}
		path := filepath.Join(locations[1], name)
		// Directly exercise the same production candidate classifier for an
		// unverified system-path alias without changing real system PATH.
		c, ok := makeEnvironmentExecutableCandidate(repo, path, "system_path", "")
		if !ok || c.path != path || c.resolved != proxy || c.source != "system_path_unverified" {
			t.Fatalf("unverified system proxy: %+v", c)
		}
	}
}

func TestEnvironmentDurabilityLargeDeclarationAndFilemode(t *testing.T) {
	s, root := environmentTestServer(t)
	content := strings.Repeat("fixture\n", maxEnvironmentFileBytes/8+1)
	repo, _ := initEnvironmentFixture(t, root, map[string]string{"Cargo.lock": content})
	probe := func() EnvironmentDeclaration {
		b := &environmentBuilder{server: s, root: repo}
		data, ok := b.readDeclaration(context.Background(), "Cargo.lock", "lockfile")
		if !ok || data != nil || len(b.declarations) != 1 {
			t.Fatalf("large declaration was read for parsing: %+v", b)
		}
		return b.declarations[0]
	}
	if d := probe(); d.DurabilityStatus != "matches_head" || d.SHA256 != "" {
		t.Fatalf("native raw hash of large declaration: %+v", d)
	}
	if err := os.Chmod(filepath.Join(repo, "Cargo.lock"), 0755); err != nil {
		t.Fatal(err)
	}
	environmentGitFixture(t, repo, "config", "core.filemode", "true")
	if d := probe(); d.DurabilityStatus != "differs_from_head" {
		t.Fatalf("file mode difference lost: %+v", d)
	}
	environmentGitFixture(t, repo, "config", "core.filemode", "false")
	if d := probe(); d.DurabilityStatus != "matches_head" {
		t.Fatalf("native ignored filemode difference: %+v", d)
	}
	if err := os.WriteFile(filepath.Join(repo, "Cargo.lock"), []byte(content+"changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if d := probe(); d.DurabilityStatus != "differs_from_head" {
		t.Fatalf("large raw content difference lost: %+v", d)
	}
}

func TestEnvironmentDurabilitySHA256Repository(t *testing.T) {
	s, root := environmentTestServer(t)
	repo := filepath.Join(root, "repo-sha256")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}
	environmentGitFixture(t, repo, "init", "--object-format=sha256")
	if err := os.WriteFile(filepath.Join(repo, "Cargo.toml"), []byte("[package]\nname='demo'\n"), 0644); err != nil {
		t.Fatal(err)
	}
	environmentGitFixture(t, repo, "add", "Cargo.toml")
	environmentGitFixture(t, repo, "commit", "-m", "fixture")
	summary, code, err := s.inspectRepositoryEnvironment(context.Background(), repo)
	if err != nil || len(summary.RepositoryHead) != 64 {
		t.Fatalf("native SHA256 repository: %s %v %+v", code, err, summary)
	}
	for _, d := range summary.Declarations {
		if d.Path == "Cargo.toml" {
			if d.DurabilityStatus != "matches_head" {
				t.Fatalf("native SHA256 comparison: %+v", d)
			}
			return
		}
	}
	t.Fatal("Cargo declaration absent")
}
