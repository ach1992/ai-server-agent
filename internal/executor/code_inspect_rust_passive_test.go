package executor

import (
	"strings"
	"testing"
)

func TestPassiveRustEditionDeclarationFidelity(t *testing.T) {
	const root = "[workspace]\nmembers=['crates/*']\n[workspace.package]\nedition='2024'\n"
	const member = "[package]\nname='demo'\nversion='0.1.0'\n"
	tests := []struct {
		name, path, edition, basis string
		manifests                  map[string]string
		wantVersions               int
	}{
		{"explicit 2024", "src/lib.rs", "2024", "package declaration", map[string]string{"Cargo.toml": member + "edition='2024'"}, 1},
		{"legacy Cargo default", "src/lib.rs", "2015", "Cargo default", map[string]string{"Cargo.toml": member}, 1},
		{"member explicit", "crates/a/src/lib.rs", "2018", "crates/a/Cargo.toml", map[string]string{"Cargo.toml": root, "crates/a/Cargo.toml": member + "edition='2018'"}, 1},
		{"workspace inheritance", "crates/a/src/lib.rs", "2024", "native membership unverified", map[string]string{"Cargo.toml": root, "crates/a/Cargo.toml": member + "edition.workspace=true"}, 2},
		{"explicit workspace path", "crates/a/src/lib.rs", "2024", "meta/Cargo.toml", map[string]string{"meta/Cargo.toml": root, "crates/a/Cargo.toml": member + "edition.workspace=true\nworkspace='../../meta'"}, 2},
		{"future declaration not capped", "src/lib.rs", "2099", "package declaration", map[string]string{"Cargo.toml": member + "edition='2099'"}, 1},
		{"standalone unknown", "src/lib.rs", "2021", "unresolved", nil, 0},
		{"malformed closer declaration", "crates/a/src/lib.rs", "2021", "unresolved", map[string]string{"Cargo.toml": member + "edition='2024'", "crates/a/Cargo.toml": "["}, 1},
		{"virtual workspace alone", "src/lib.rs", "2021", "unresolved", map[string]string{"Cargo.toml": root}, 1},
		{"invalid edition not default", "src/lib.rs", "2021", "unresolved", map[string]string{"Cargo.toml": member + "edition=2024"}, 1},
		{"outside workspace unknown", "src/lib.rs", "2021", "unresolved", map[string]string{"Cargo.toml": member + "edition.workspace=true\nworkspace='../outside'"}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resolvePassiveRustEdition(tt.path, func(name string) Response {
				if _, err := safeWorkspaceRelativeFile(name); err != nil {
					t.Fatalf("outside manifest probe: %s", name)
				}
				if content, ok := tt.manifests[name]; ok {
					return Response{OK: true, FileVersion: "fixture:" + name, EOF: boolPtr(true), OutputEncoding: "utf-8", Output: content}
				}
				return Response{ErrorCode: "file_unavailable"}
			})
			if result.edition != tt.edition || !strings.Contains(result.basis, tt.basis) || len(result.versions) != tt.wantVersions {
				t.Fatalf("edition result: %+v", result)
			}
			if !strings.Contains(result.hint(), "source-only") || !strings.Contains(result.hint(), "not resolved") {
				t.Fatalf("passive fidelity not disclosed: %s", result.hint())
			}
			for name := range result.versions {
				if strings.HasPrefix(name, "../") {
					t.Fatalf("outside manifest read: %s", name)
				}
			}
		})
	}
}
