package executor

import (
	"context"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// RustEnvironment is a static root-level declaration summary, not an
// alternative Cargo resolver. Member expansion, effective features/targets,
// overrides, installed components and buildability require intentional native
// execution in the selected project context.
type RustEnvironment struct {
	ResolutionStatus string                     `json:"resolution_status"`
	Manifest         *RustManifestDeclaration   `json:"manifest,omitempty"`
	Toolchains       []RustToolchainDeclaration `json:"toolchains,omitempty"`
	CargoConfigs     []RustConfigDeclaration    `json:"cargo_configs,omitempty"`
	WorkerCandidates map[string]string          `json:"worker_path_candidates,omitempty"`
}

type RustManifestDeclaration struct {
	ParseStatus     string                    `json:"parse_status"`
	Package         *RustPackageDeclaration   `json:"package,omitempty"`
	Workspace       *RustWorkspaceDeclaration `json:"workspace,omitempty"`
	Features        []string                  `json:"features,omitempty"`
	DefaultFeatures []string                  `json:"default_features,omitempty"`
	BuildScriptFile bool                      `json:"root_build_script_file,omitempty"`
}

type RustPackageDeclaration struct {
	editionDeclared      bool
	workspaceDeclared    bool
	workspacePath        string
	Name                 string `json:"name,omitempty"`
	Edition              string `json:"edition,omitempty"`
	EditionInherited     bool   `json:"edition_inherited,omitempty"`
	RustVersion          string `json:"rust_version,omitempty"`
	RustVersionInherited bool   `json:"rust_version_inherited,omitempty"`
	Links                string `json:"links,omitempty"`
	BuildScript          string `json:"build_script,omitempty"`
	BuildScriptDisabled  bool   `json:"build_script_disabled,omitempty"`
}

type RustWorkspaceDeclaration struct {
	Members        []string `json:"members,omitempty"`
	DefaultMembers []string `json:"default_members,omitempty"`
	Exclude        []string `json:"exclude,omitempty"`
	Resolver       string   `json:"resolver,omitempty"`
	Edition        string   `json:"package_edition,omitempty"`
	RustVersion    string   `json:"package_rust_version,omitempty"`
}

type RustToolchainDeclaration struct {
	File               string   `json:"file"`
	ParseStatus        string   `json:"parse_status"`
	Channel            string   `json:"channel,omitempty"`
	CustomPathDeclared bool     `json:"custom_path_declared,omitempty"`
	Profile            string   `json:"profile,omitempty"`
	Components         []string `json:"components,omitempty"`
	Targets            []string `json:"targets,omitempty"`
}

type RustConfigDeclaration struct {
	File         string   `json:"file"`
	ParseStatus  string   `json:"parse_status"`
	BuildTargets []string `json:"build_targets,omitempty"`
	BuildKeys    []string `json:"build_keys,omitempty"`
	TargetTables []string `json:"target_tables,omitempty"`
}

var rustVersionPin = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)
var rustLegacyChannel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func rustTable(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func rustString(v any) string {
	s, _ := v.(string)
	return s
}

func rustInherited(v any) bool {
	inherited, _ := rustTable(v)["workspace"].(bool)
	return inherited
}

func rustStrings(v any) []string {
	if str, ok := v.(string); ok {
		return []string{str}
	}
	items, _ := v.([]any)
	var strings []string
	for _, item := range items {
		if str, ok := item.(string); ok {
			strings = append(strings, str)
		}
	}
	return strings
}

func rustKeys(table map[string]any) []string {
	keys := make([]string, 0, len(table))
	for key := range table {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func parseRustManifest(data []byte) *RustManifestDeclaration {
	out := &RustManifestDeclaration{ParseStatus: "unparsed"}
	var doc map[string]any
	if len(data) == 0 || toml.Unmarshal(data, &doc) != nil {
		return out
	}
	out.ParseStatus = "parsed"
	if pkg := rustTable(doc["package"]); pkg != nil {
		_, editionDeclared := pkg["edition"]
		_, workspaceDeclared := pkg["workspace"]
		out.Package = &RustPackageDeclaration{
			editionDeclared: editionDeclared, workspaceDeclared: workspaceDeclared, workspacePath: rustString(pkg["workspace"]),
			Name: rustString(pkg["name"]), Edition: rustString(pkg["edition"]), EditionInherited: rustInherited(pkg["edition"]),
			RustVersion: rustString(pkg["rust-version"]), RustVersionInherited: rustInherited(pkg["rust-version"]), Links: rustString(pkg["links"]),
		}
		switch build := pkg["build"].(type) {
		case string:
			out.Package.BuildScript = build
		case bool:
			if !build {
				out.Package.BuildScriptDisabled = true
			}
		}
	}
	if workspace := rustTable(doc["workspace"]); workspace != nil {
		pkg := rustTable(workspace["package"])
		out.Workspace = &RustWorkspaceDeclaration{
			Members: rustStrings(workspace["members"]), DefaultMembers: rustStrings(workspace["default-members"]), Exclude: rustStrings(workspace["exclude"]),
			Resolver: rustString(workspace["resolver"]), Edition: rustString(pkg["edition"]), RustVersion: rustString(pkg["rust-version"]),
		}
	}
	features := rustTable(doc["features"])
	out.Features = rustKeys(features)
	out.DefaultFeatures = rustStrings(features["default"])
	return out
}

func parseRustToolchain(file string, data []byte) RustToolchainDeclaration {
	out := RustToolchainDeclaration{File: file, ParseStatus: "unparsed"}
	var doc map[string]any
	if len(data) != 0 && toml.Unmarshal(data, &doc) == nil {
		if toolchain := rustTable(doc["toolchain"]); toolchain != nil {
			out.ParseStatus = "parsed"
			out.Channel = rustString(toolchain["channel"])
			out.CustomPathDeclared = rustString(toolchain["path"]) != ""
			out.Profile = rustString(toolchain["profile"])
			out.Components = rustStrings(toolchain["components"])
			out.Targets = rustStrings(toolchain["targets"])
			return out
		}
	}
	if file == "rust-toolchain" {
		channel := strings.TrimSpace(string(data))
		if rustLegacyChannel.MatchString(channel) {
			out.Channel, out.ParseStatus = channel, "parsed"
		}
	}
	return out
}

func parseRustConfig(file string, data []byte) RustConfigDeclaration {
	out := RustConfigDeclaration{File: file, ParseStatus: "unparsed"}
	var doc map[string]any
	if len(data) == 0 || toml.Unmarshal(data, &doc) != nil {
		return out
	}
	out.ParseStatus = "parsed"
	build := rustTable(doc["build"])
	out.BuildTargets = rustStrings(build["target"])
	// Do not copy compiler/wrapper commands, env, registry credentials or
	// arbitrary config values into the discovery response.
	out.BuildKeys = rustKeys(build)
	out.TargetTables = rustKeys(rustTable(doc["target"]))
	return out
}

func (b *environmentBuilder) discoverRust(ctx context.Context) {
	rust := &RustEnvironment{ResolutionStatus: "native_probe_required"}
	if data, ok := b.readDeclaration(ctx, "Cargo.toml", "language_manifest"); ok {
		rust.Manifest = parseRustManifest(data)
		b.addLanguage("rust", "Cargo.toml")
		if rust.Manifest.ParseStatus != "parsed" {
			b.warnings = append(b.warnings, "Cargo.toml could not be parsed; native Cargo metadata is needed")
		}
		if pkg := rust.Manifest.Package; pkg != nil {
			version := pkg.RustVersion
			if pkg.RustVersionInherited && rust.Manifest.Workspace != nil {
				version = rust.Manifest.Workspace.RustVersion
			}
			if rustVersionPin.MatchString(version) {
				b.addTool("Rust compiler", "rustc", "language", true, repositoryRequirement(version, "minimum", "Cargo.toml"))
			}
		}
		rust.Manifest.BuildScriptFile = b.recordPresence(ctx, "build.rs", "native_build_script")
	}
	b.recordPresence(ctx, "Cargo.lock", "lockfile")
	// Native Rustup gives the extensionless file same-directory precedence.
	// Report both declarations; higher-priority CLI/environment/directory
	// overrides and ancestor declarations still require a native probe.
	for _, file := range []string{"rust-toolchain", "rust-toolchain.toml"} {
		if data, ok := b.readDeclaration(ctx, file, "toolchain_pin"); ok {
			tc := parseRustToolchain(file, data)
			rust.Toolchains = append(rust.Toolchains, tc)
			b.addLanguage("rust", file)
			if tc.ParseStatus != "parsed" {
				b.warnings = append(b.warnings, file+" could not be parsed; native Rustup resolution is needed")
			}
		}
	}
	if rust.Manifest == nil && len(rust.Toolchains) == 0 {
		return
	}
	if len(rust.Toolchains) > 1 {
		b.warnings = append(b.warnings, "both Rustup toolchain files are present; native same-directory precedence is rust-toolchain, but actual selection is not resolved")
	}
	if len(rust.Toolchains) > 0 {
		tc := rust.Toolchains[0]
		if tc.Channel != "" && !tc.CustomPathDeclared {
			mode := "channel"
			if rustVersionPin.MatchString(tc.Channel) {
				mode = "exact"
			}
			b.addTool("Rust compiler", "rustc", "language", true, repositoryRequirement(tc.Channel, mode, tc.File))
		}
	}
	for _, file := range []string{".cargo/config", ".cargo/config.toml"} {
		if data, ok := b.readDeclaration(ctx, file, "cargo_config"); ok {
			config := parseRustConfig(file, data)
			rust.CargoConfigs = append(rust.CargoConfigs, config)
			if config.ParseStatus != "parsed" {
				b.warnings = append(b.warnings, file+" could not be parsed; effective Cargo configuration is unknown")
			}
		}
	}
	b.addTool("Rust compiler", "rustc", "language", true, nil)
	b.addTool("Cargo", "cargo", "package_manager", rust.Manifest != nil, nil)
	b.addTool("Rustup", "rustup", "toolchain_manager", false, nil)
	b.addTool("Rustfmt", "rustfmt", "formatter", false, nil)
	b.addTool("Clippy", "cargo-clippy", "linter", false, nil)
	b.addTool("Rust Analyzer (project)", "rust-analyzer", "language_server", false, nil)
	// This is a lookup candidate only, not a resolved Rustup toolchain or
	// proof that a proxy's corresponding component is installed.
	if home, err := b.server.workerSessionHome(); err == nil {
		rust.WorkerCandidates = map[string]string{}
		for _, name := range []string{"rustc", "cargo", "rustup", "rustfmt", "cargo-clippy", "rust-analyzer"} {
			if path, err := programPath(name, b.root, executionPath(home, false)); err == nil {
				rust.WorkerCandidates[name] = filepath.Clean(path)
			}
		}
	}
	b.rust = rust
}
