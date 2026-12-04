package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRepositoryEnvironmentRustDeclarationsAndUnverifiedProxy(t *testing.T) {
	s, root := environmentTestServer(t)
	s.cfg.StateDir = t.TempDir()
	provisionSharedWorkerHome(t, s.cfg.StateDir)
	home, err := s.workerSessionHome()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".cargo", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "PROXY_EXECUTED")
	proxy := filepath.Join(bin, "rustup")
	if err := os.WriteFile(proxy, []byte("#!/bin/sh\ntouch "+shellQuote(marker)+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"rustc", "cargo", "rustfmt", "cargo-clippy", "rust-analyzer"} {
		if err := os.Symlink("rustup", filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	repo, _ := initEnvironmentFixture(t, root, map[string]string{
		"Cargo.toml": `[workspace]
members = [
  "crates/*", # real Cargo syntax
  "tools/cli",
]
default-members = ["tools/cli"]
exclude = ["crates/old"]
resolver = "3"
[workspace.package]
edition = "2024"
rust-version = "1.85"
[package]
name = "root"
version = "0.1.0"
edition.workspace = true
rust-version.workspace = true
links = "fixture"
build = "native/build.rs"
[features]
default = ["native"]
native = []
extra = ["native"]
`,
		"rust-toolchain":      "nightly-2026-10-01\n",
		"rust-toolchain.toml": "[toolchain]\nchannel='1.88.0'\ncomponents=['rustfmt','clippy']\ntargets=['wasm32-unknown-unknown']\nprofile='minimal'\n",
		".cargo/config.toml": `[build]
target = ["x86_64-unknown-linux-gnu", "wasm32-unknown-unknown"]
rustc-wrapper = "./never-run"
[target.'cfg(unix)']
linker = "./never-run"
[env]
PASSWORD = "not-for-discovery"
[registries.private]
token = "not-for-discovery"
`,
		"build.rs": "fn main() { panic!(\"must not run\"); }\n",
	})
	summary, code, err := s.inspectRepositoryEnvironment(context.Background(), repo)
	if err != nil {
		t.Fatalf("inspect: %s: %v", code, err)
	}
	r := summary.Rust
	if r == nil || r.Manifest == nil || r.ResolutionStatus != "native_probe_required" || summary.HostStatus == "ready" {
		t.Fatalf("false readiness or missing declarations: %+v", summary)
	}
	m := r.Manifest
	if m.ParseStatus != "parsed" || !m.Package.EditionInherited || !m.Package.RustVersionInherited || m.Package.Links != "fixture" || m.Package.BuildScript != "native/build.rs" || !m.BuildScriptFile || m.Workspace.Edition != "2024" || m.Workspace.RustVersion != "1.85" || m.Workspace.Resolver != "3" {
		t.Fatalf("manifest: %+v package=%+v workspace=%+v", m, m.Package, m.Workspace)
	}
	if !reflect.DeepEqual(m.Workspace.Members, []string{"crates/*", "tools/cli"}) || !reflect.DeepEqual(m.Features, []string{"default", "extra", "native"}) || !reflect.DeepEqual(m.DefaultFeatures, []string{"native"}) {
		t.Fatalf("workspace/features: %+v", m)
	}
	if len(r.Toolchains) != 2 || r.Toolchains[0].Channel != "nightly-2026-10-01" || r.Toolchains[1].Channel != "1.88.0" || !reflect.DeepEqual(r.Toolchains[1].Components, []string{"rustfmt", "clippy"}) || !reflect.DeepEqual(r.Toolchains[1].Targets, []string{"wasm32-unknown-unknown"}) {
		t.Fatalf("toolchains: %+v", r.Toolchains)
	}
	compiler, ok := environmentToolByExecutable(summary, "rustc")
	if !ok {
		t.Fatal("compiler missing")
	}
	if len(compiler.Requirements) != 2 || compiler.Requirements[0].Value != "1.85" || compiler.Requirements[0].Mode != "minimum" || compiler.Requirements[1].Value != "nightly-2026-10-01" || compiler.Requirements[1].Mode != "channel" {
		t.Fatalf("native precedence/MSRV/date fidelity: %+v", compiler)
	}
	if len(r.CargoConfigs) != 1 || !reflect.DeepEqual(r.CargoConfigs[0].BuildTargets, []string{"x86_64-unknown-linux-gnu", "wasm32-unknown-unknown"}) || !reflect.DeepEqual(r.CargoConfigs[0].BuildKeys, []string{"rustc-wrapper", "target"}) || !reflect.DeepEqual(r.CargoConfigs[0].TargetTables, []string{"cfg(unix)"}) {
		t.Fatalf("cargo config: %+v", r.CargoConfigs)
	}
	for _, name := range []string{"cargo", "rustc", "rustfmt", "cargo-clippy", "rust-analyzer"} {
		candidates := s.environmentExecutableCandidates(repo, name)
		found := false
		for _, candidate := range candidates {
			if candidate.source == "worker_home" && candidate.path == filepath.Join(bin, name) {
				found = true
			}
		}
		if !found {
			t.Fatalf("proxy invocation identity lost for %s: %+v", name, candidates)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("passive discovery executed worker proxy: %v", err)
	}
	wire, err := json.Marshal(summary)
	if err != nil || strings.Contains(string(wire), "not-for-discovery") || strings.Contains(string(wire), "./never-run") {
		t.Fatalf("passive discovery exposed executable config/credentials: %v", err)
	}
}

func TestRustDeclarationSyntaxAndUnresolvedValues(t *testing.T) {
	m := parseRustManifest([]byte("[package]\nname='demo'\nedition='2099'\nrust-version='99.0'\n"))
	if m.ParseStatus != "parsed" || m.Package.Edition != "2099" || m.Package.RustVersion != "99.0" {
		t.Fatalf("unexpected fixed version/edition assumption: %+v", m)
	}
	if m := parseRustManifest([]byte("[workspace\n")); m.ParseStatus != "unparsed" {
		t.Fatalf("malformed manifest accepted: %+v", m)
	}
	tc := parseRustToolchain("rust-toolchain", []byte("[toolchain]\npath='/custom/toolchain'\n"))
	if tc.ParseStatus != "parsed" || !tc.CustomPathDeclared || tc.Channel != "" {
		t.Fatalf("legacy TOML custom path: %+v", tc)
	}
	if tc := parseRustToolchain("rust-toolchain.toml", []byte("stable")); tc.ParseStatus != "unparsed" {
		t.Fatalf("incorrect legacy syntax accepted: %+v", tc)
	}
}
