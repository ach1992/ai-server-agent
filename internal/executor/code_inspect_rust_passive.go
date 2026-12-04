package executor

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// The passive graph is still one source plus the selected trusted sysroot.
// Edition inference uses declaration evidence only; it does not assert
// native workspace membership, Cargo resolution, or full project semantics.
type rustPassiveEdition struct {
	edition     string
	basis       string
	versions    map[string]string
	unavailable map[string]bool
}

func (e rustPassiveEdition) hint() string {
	return fmt.Sprintf("Rust passive source-only graph; edition %s (%s); Cargo dependencies, cfg, build scripts, proc macros and native membership not resolved. Use explicit code_project_inspect for native project semantics.", e.edition, e.basis)
}

func passiveRustManifestRequest(req Request, path, version string, read bool) Request {
	probe := Request{Action: "workspace_stat", Workspace: req.Workspace, Path: path,
		FileVersion: version, PrincipalID: req.PrincipalID, PrincipalClass: req.PrincipalClass, RequestID: req.RequestID}
	if read {
		probe.Action, probe.Limit = "workspace_read", maxEnvironmentFileBytes
	}
	return probe
}

// Read and recheck only manifests inside the selected workspace, through the
// existing Landlock/Openat2 worker helper. An unavailable declaration is not
// proof of absence; the resulting edition is a static hint, not resolved Cargo.
func (s *Server) passiveRustEdition(ctx context.Context, req Request, path string) rustPassiveEdition {
	return resolvePassiveRustEdition(path, func(name string) Response {
		return s.workerWorkspaceFile(ctx, passiveRustManifestRequest(req, name, "", true))
	})
}

func resolvePassiveRustEdition(path string, read func(string) Response) rustPassiveEdition {
	result := rustPassiveEdition{edition: "2021", basis: "unresolved; reference adapter fallback, not a project edition claim",
		versions: make(map[string]string), unavailable: make(map[string]bool)}
	manifests := make(map[string]*RustManifestDeclaration)
	probe := func(name string) *RustManifestDeclaration {
		if m, ok := manifests[name]; ok {
			return m
		}
		if result.unavailable[name] {
			return nil
		}
		r := read(name)
		if !r.OK || r.FileVersion == "" {
			result.unavailable[name] = true
			return nil
		}
		result.versions[name] = r.FileVersion
		var manifest *RustManifestDeclaration
		if r.EOF != nil && *r.EOF && r.OutputEncoding == "utf-8" {
			manifest = parseRustManifest([]byte(r.Output))
		}
		// An unreadable/truncated/invalid manifest is not a valid declaration.
		manifests[name] = manifest
		return manifest
	}
	// Nearest readable package manifest supplies a lexical hint. A closer
	// observed but invalid/virtual manifest is ambiguous; do not substitute
	// an unrelated outer package.
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		name := filepath.Join(dir, "Cargo.toml")
		manifest := probe(name)
		if manifest != nil || result.versions[name] != "" {
			if manifest == nil || manifest.ParseStatus != "parsed" || manifest.Package == nil {
				return result
			}
			pkg := manifest.Package
			switch {
			case pkg.Edition != "":
				result.edition, result.basis = pkg.Edition, "nearest readable package declaration: "+name
			case !pkg.editionDeclared:
				// Cargo's package.edition default is 2015, independent of
				// what 'cargo new' would generate for a new package.
				result.edition, result.basis = "2015", "Cargo default for omitted edition in "+name
			case pkg.EditionInherited:
				// An explicit package.workspace is relative to this package.
				// Its target may be outside the caller's workspace: never
				// widen read authority just to resolve the inheritance.
				workspaceName := name
				workspaceManifest := manifest
				if pkg.workspaceDeclared {
					if pkg.workspacePath == "" || filepath.IsAbs(pkg.workspacePath) {
						return result
					}
					workspaceName = filepath.Join(dir, pkg.workspacePath, "Cargo.toml")
					clean, err := safeWorkspaceRelativeFile(workspaceName)
					if err != nil || clean != workspaceName {
						return result
					}
					workspaceManifest = probe(workspaceName)
				} else if manifest.Workspace == nil {
					for ancestor := filepath.Dir(dir); ancestor != dir; ancestor = filepath.Dir(ancestor) {
						workspaceName = filepath.Join(ancestor, "Cargo.toml")
						workspaceManifest = probe(workspaceName)
						if workspaceManifest != nil && workspaceManifest.ParseStatus == "parsed" && workspaceManifest.Workspace != nil {
							break
						}
						if result.versions[workspaceName] != "" && (workspaceManifest == nil || workspaceManifest.ParseStatus != "parsed") {
							return result
						}
						if ancestor == "." {
							break
						}
					}
				}
				if workspaceManifest != nil && workspaceManifest.ParseStatus == "parsed" && workspaceManifest.Workspace != nil && workspaceManifest.Workspace.Edition != "" {
					result.edition, result.basis = workspaceManifest.Workspace.Edition, "workspace package declaration: "+workspaceName+" (native membership unverified)"
				}
			}
			if len(result.unavailable) != 0 && !strings.HasPrefix(result.basis, "unresolved") {
				result.basis += "; some closer/ancestor manifests unavailable"
			}
			return result
		}
		if dir == "." {
			break
		}
	}
	return result
}

func (s *Server) verifyPassiveRustEdition(ctx context.Context, req Request, edition rustPassiveEdition) error {
	for name, version := range edition.versions {
		now := s.workerWorkspaceFile(ctx, passiveRustManifestRequest(req, name, version, false))
		if !now.OK || now.FileVersion != version {
			return fmt.Errorf("Rust edition declaration changed or could not be rechecked: %s", name)
		}
	}
	for name := range edition.unavailable {
		if now := s.workerWorkspaceFile(ctx, passiveRustManifestRequest(req, name, "", false)); now.OK {
			return fmt.Errorf("Rust edition declaration appeared or became inspectable: %s", name)
		}
	}
	return nil
}
