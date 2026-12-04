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
	ResolutionStatus          string                     `json:"resolution_status"`
	Manifest                  *RustManifestDeclaration   `json:"manifest,omitempty"`
	Toolchains                []RustToolchainDeclaration `json:"toolchains,omitempty"`
	ToolchainPrecedenceStatus string                     `json:"toolchain_precedence_status,omitempty"`
	CargoConfigs              []RustConfigDeclaration    `json:"cargo_configs,omitempty"`
	WorkerCandidates          map[string]string          `json:"worker_path_candidates,omitempty"`
}

type RustManifestDeclaration struct {
	ParseStatus     string                    `json:"parse_status"`
	ReadStatus      string                    `json:"read_status"`
	Diagnostics     []string                  `json:"diagnostics,omitempty"`
	EmptyArrays     []string                  `json:"empty_arrays,omitempty"`
	Package         *RustPackageDeclaration   `json:"package,omitempty"`
	Workspace       *RustWorkspaceDeclaration `json:"workspace,omitempty"`
	Features        []string                  `json:"features,omitempty"`
	DefaultFeatures []string                  `json:"default_features,omitempty"`
	BuildScriptFile bool                      `json:"root_build_script_file,omitempty"`
}

type RustPackageDeclaration struct {
	// Retain declaration presence separately from a valid decoded value.
	// Source-only semantic consumers must not turn malformed fields into
	// omitted-field defaults.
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
	BuildScriptEnabled   bool   `json:"build_script_enabled,omitempty"`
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
	ReadStatus         string   `json:"read_status"`
	Diagnostics        []string `json:"diagnostics,omitempty"`
	EmptyArrays        []string `json:"empty_arrays,omitempty"`
	Channel            string   `json:"channel,omitempty"`
	CustomPathDeclared bool     `json:"custom_path_declared,omitempty"`
	Profile            string   `json:"profile,omitempty"`
	Components         []string `json:"components,omitempty"`
	Targets            []string `json:"targets,omitempty"`
}

type RustConfigDeclaration struct {
	File         string   `json:"file"`
	ParseStatus  string   `json:"parse_status"`
	ReadStatus   string   `json:"read_status"`
	Diagnostics  []string `json:"diagnostics,omitempty"`
	EmptyArrays  []string `json:"empty_arrays,omitempty"`
	BuildTargets []string `json:"build_targets,omitempty"`
	BuildKeys    []string `json:"build_keys,omitempty"`
	TargetTables []string `json:"target_tables,omitempty"`
}

var rustVersionPin = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)
var rustLegacyChannel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// These helpers validate only the shape of recognized fields. TOML syntax
// success remains distinct from native Cargo/Rustup semantic validation.
// Invalid fields never silently become a valid subset, and diagnostics
// expose field identities/types rather than arbitrary configuration values.
type rustDeclarationReader struct {
	diagnostics *[]string
	emptyArrays *[]string
}

func (r rustDeclarationReader) invalid(field, expected string) {
	*r.diagnostics = append(*r.diagnostics, field+": "+expected)
}

func (r rustDeclarationReader) table(doc map[string]any, key, field string) map[string]any {
	value, present := doc[key]
	if !present {
		return nil
	}
	if table, ok := value.(map[string]any); ok {
		return table
	}
	r.invalid(field, "expected table")
	return nil
}

func (r rustDeclarationReader) text(doc map[string]any, key, field string) string {
	value, present := doc[key]
	if !present {
		return ""
	}
	if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
		return text
	}
	r.invalid(field, "expected non-empty string")
	return ""
}

func (r rustDeclarationReader) inheritedText(doc map[string]any, key, field string) (string, bool) {
	value, present := doc[key]
	if !present {
		return "", false
	}
	if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
		return text, false
	}
	if table, ok := value.(map[string]any); ok && len(table) == 1 {
		if inherited, ok := table["workspace"].(bool); ok && inherited {
			return "", true
		}
	}
	r.invalid(field, "expected non-empty string or workspace=true inheritance")
	return "", false
}

func (r rustDeclarationReader) texts(doc map[string]any, key, field string, scalarAllowed bool) []string {
	value, present := doc[key]
	if !present {
		return nil
	}
	if scalarAllowed {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			return []string{text}
		}
	}
	items, ok := value.([]any)
	if ok {
		result := make([]string, 0, len(items))
		for _, item := range items {
			text, valid := item.(string)
			if !valid || strings.TrimSpace(text) == "" {
				ok = false
				break
			}
			result = append(result, text)
		}
		if ok {
			if len(result) == 0 {
				*r.emptyArrays = append(*r.emptyArrays, field)
			}
			return result
		}
	}
	expected := "expected array of non-empty strings"
	if scalarAllowed {
		expected = "expected non-empty string or array of non-empty strings"
	}
	r.invalid(field, expected)
	return nil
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
	out := &RustManifestDeclaration{ParseStatus: "unparsed", ReadStatus: "read"}
	var doc map[string]any
	if len(data) == 0 || toml.Unmarshal(data, &doc) != nil {
		out.Diagnostics = []string{"Cargo.toml: empty or invalid TOML declaration"}
		return out
	}
	out.ParseStatus = "parsed"
	r := rustDeclarationReader{&out.Diagnostics, &out.EmptyArrays}
	if pkg := r.table(doc, "package", "package"); pkg != nil {
		_, editionDeclared := pkg["edition"]
		_, workspaceDeclared := pkg["workspace"]
		out.Package = &RustPackageDeclaration{
			editionDeclared: editionDeclared, workspaceDeclared: workspaceDeclared,
			workspacePath: r.text(pkg, "workspace", "package.workspace"),
			Name:          r.text(pkg, "name", "package.name"), Links: r.text(pkg, "links", "package.links"),
		}
		out.Package.Edition, out.Package.EditionInherited = r.inheritedText(pkg, "edition", "package.edition")
		out.Package.RustVersion, out.Package.RustVersionInherited = r.inheritedText(pkg, "rust-version", "package.rust-version")
		if build, present := pkg["build"]; present {
			switch value := build.(type) {
			case string:
				out.Package.BuildScript = r.text(pkg, "build", "package.build")
			case bool:
				out.Package.BuildScriptEnabled = value
				out.Package.BuildScriptDisabled = !value
			default:
				r.invalid("package.build", "expected script path string or boolean")
			}
		}
	}
	if workspace := r.table(doc, "workspace", "workspace"); workspace != nil {
		pkg := r.table(workspace, "package", "workspace.package")
		out.Workspace = &RustWorkspaceDeclaration{
			Members:        r.texts(workspace, "members", "workspace.members", false),
			DefaultMembers: r.texts(workspace, "default-members", "workspace.default-members", false),
			Exclude:        r.texts(workspace, "exclude", "workspace.exclude", false),
			Resolver:       r.text(workspace, "resolver", "workspace.resolver"),
			Edition:        r.text(pkg, "edition", "workspace.package.edition"),
			RustVersion:    r.text(pkg, "rust-version", "workspace.package.rust-version"),
		}
	}
	features := r.table(doc, "features", "features")
	for _, key := range rustKeys(features) {
		values := r.texts(features, key, "features."+key, false)
		if values == nil {
			continue
		}
		out.Features = append(out.Features, key)
		if key == "default" {
			out.DefaultFeatures = values
		}
	}
	return out
}

func parseRustToolchain(file string, data []byte) RustToolchainDeclaration {
	out := RustToolchainDeclaration{File: file, ParseStatus: "unparsed", ReadStatus: "read"}
	var doc map[string]any
	if len(data) != 0 && toml.Unmarshal(data, &doc) == nil {
		out.ParseStatus = "parsed"
		r := rustDeclarationReader{&out.Diagnostics, &out.EmptyArrays}
		toolchain := r.table(doc, "toolchain", "toolchain")
		if len(toolchain) == 0 {
			r.invalid("toolchain", "required non-empty toolchain table")
			return out
		}
		_, channelPresent := toolchain["channel"]
		_, pathPresent := toolchain["path"]
		out.Channel = r.text(toolchain, "channel", "toolchain.channel")
		if out.Channel != strings.TrimSpace(out.Channel) {
			r.invalid("toolchain.channel", "surrounding whitespace leaves channel unresolved")
		}
		path := r.text(toolchain, "path", "toolchain.path")
		out.CustomPathDeclared = pathPresent
		out.Profile = r.text(toolchain, "profile", "toolchain.profile")
		out.Components = r.texts(toolchain, "components", "toolchain.components", false)
		out.Targets = r.texts(toolchain, "targets", "toolchain.targets", false)
		if channelPresent && pathPresent {
			r.invalid("toolchain.channel/path", "mutually exclusive declarations")
		}
		if path != "" && !filepath.IsAbs(path) {
			r.invalid("toolchain.path", "expected absolute custom toolchain path")
		}
		if pathPresent && (out.Profile != "" || out.Components != nil || out.Targets != nil) {
			r.invalid("toolchain.path", "custom path makes profile/components/targets ineffective")
		}
		if !channelPresent && !pathPresent && out.Profile == "" && out.Components == nil && out.Targets == nil {
			r.invalid("toolchain", "no understood toolchain setting")
		}
		return out
	}
	if file == "rust-toolchain" {
		channel := strings.TrimSpace(string(data))
		if rustLegacyChannel.MatchString(channel) {
			out.Channel, out.ParseStatus = channel, "parsed"
			return out
		}
	}
	out.Diagnostics = []string{"invalid toolchain declaration syntax"}
	return out
}

func parseRustConfig(file string, data []byte) RustConfigDeclaration {
	out := RustConfigDeclaration{File: file, ParseStatus: "unparsed", ReadStatus: "read"}
	var doc map[string]any
	if len(data) == 0 || toml.Unmarshal(data, &doc) != nil {
		out.Diagnostics = []string{"empty or invalid Cargo configuration TOML"}
		return out
	}
	out.ParseStatus = "parsed"
	r := rustDeclarationReader{&out.Diagnostics, &out.EmptyArrays}
	build := r.table(doc, "build", "build")
	out.BuildTargets = r.texts(build, "target", "build.target", true)
	// Do not copy compiler/wrapper commands, env, registry credentials or
	// arbitrary config values into the discovery response.
	out.BuildKeys = rustKeys(build)
	targets := r.table(doc, "target", "target")
	for _, key := range rustKeys(targets) {
		if r.table(targets, key, "target."+key) != nil {
			out.TargetTables = append(out.TargetTables, key)
		}
	}
	return out
}

func (b *environmentBuilder) rustDeclarationWarnings(file, status string, diagnostics []string) {
	if status != "read" {
		b.warnings = append(b.warnings, file+" declaration is "+status+"; native resolution remains necessary")
	}
	if len(diagnostics) != 0 {
		b.warnings = append(b.warnings, file+" has recognized declaration diagnostics; inspect the Rust summary before native resolution")
	}
}

func (b *environmentBuilder) discoverRust(ctx context.Context) {
	rust := &RustEnvironment{ResolutionStatus: "native_probe_required"}
	if data, status := b.readDeclarationEvidence(ctx, "Cargo.toml", "language_manifest"); status != "absent" {
		rust.Manifest = &RustManifestDeclaration{ParseStatus: "unparsed", ReadStatus: status}
		if status == "read" {
			rust.Manifest = parseRustManifest(data)
		}
		b.addLanguage("rust", "Cargo.toml")
		b.rustDeclarationWarnings("Cargo.toml", status, rust.Manifest.Diagnostics)
		if pkg := rust.Manifest.Package; pkg != nil {
			version := pkg.RustVersion
			if pkg.RustVersionInherited && rust.Manifest.Workspace != nil && (!pkg.workspaceDeclared || pkg.workspacePath == ".") {
				version = rust.Manifest.Workspace.RustVersion
			}
			if rustVersionPin.MatchString(version) {
				b.addTool("Rust compiler", "rustc", "language", true, repositoryRequirement(version, "minimum", "Cargo.toml"))
			}
		}
		rust.Manifest.BuildScriptFile = b.recordPresence(ctx, "build.rs", "native_build_script")
	}
	b.recordPresence(ctx, "Cargo.lock", "lockfile")
	// Keep present-but-unavailable files in native precedence order.
	// An inaccessible/invalid extensionless pin never authorizes a lower
	// precedence TOML pin. Neither is a native override resolution.
	for _, file := range []string{"rust-toolchain", "rust-toolchain.toml"} {
		data, status := b.readDeclarationEvidence(ctx, file, "toolchain_pin")
		if status == "absent" {
			continue
		}
		tc := RustToolchainDeclaration{File: file, ParseStatus: "unparsed", ReadStatus: status}
		if status == "read" {
			tc = parseRustToolchain(file, data)
		}
		rust.Toolchains = append(rust.Toolchains, tc)
		b.addLanguage("rust", file)
		b.rustDeclarationWarnings(file, status, tc.Diagnostics)
	}
	if rust.Manifest == nil && len(rust.Toolchains) == 0 {
		return
	}
	if len(rust.Toolchains) > 1 {
		b.warnings = append(b.warnings, "both Rustup toolchain files are observed; native same-directory precedence is rust-toolchain, but actual selection is not resolved")
	}
	if len(rust.Toolchains) > 0 {
		tc := rust.Toolchains[0]
		switch {
		case tc.ReadStatus != "read" || tc.ParseStatus != "parsed" || len(tc.Diagnostics) != 0:
			rust.ToolchainPrecedenceStatus = "unresolved_declaration"
			b.warnings = append(b.warnings, tc.File+" cannot establish a compiler pin; no lower-precedence declaration was substituted")
		default:
			rust.ToolchainPrecedenceStatus = "same_directory_declaration"
			if tc.Channel != "" && !tc.CustomPathDeclared {
				mode := "channel"
				if rustVersionPin.MatchString(tc.Channel) {
					mode = "exact"
				}
				b.addTool("Rust compiler", "rustc", "language", true, repositoryRequirement(tc.Channel, mode, tc.File))
			}
		}
	}
	for _, file := range []string{".cargo/config", ".cargo/config.toml"} {
		data, status := b.readDeclarationEvidence(ctx, file, "cargo_config")
		if status == "absent" {
			continue
		}
		config := RustConfigDeclaration{File: file, ParseStatus: "unparsed", ReadStatus: status}
		if status == "read" {
			config = parseRustConfig(file, data)
		}
		rust.CargoConfigs = append(rust.CargoConfigs, config)
		b.rustDeclarationWarnings(file, status, config.Diagnostics)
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
