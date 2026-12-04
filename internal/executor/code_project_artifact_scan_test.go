package executor

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestCargoArtifactHintUsesNativeDirectoryAndPreservesSources(t *testing.T) {
	const raw = `{"workspace_root":"/workspace","target_directory":"/workspace/build output","packages":[{"manifest_path":"/workspace/core/Cargo.toml","targets":[{"src_path":"/workspace/core/src/lib.rs"}]}]}`
	for _, tc := range []struct{ name, target, root, source, manifest, selected, status string }{
		{"custom", "/workspace/build output", "/workspace", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "requested"},
		{"external", "/cache/build", "/workspace", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "outside_workspace"},
		{"workspace root", "/workspace", "/workspace", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "source_overlap"},
		{"package overlap", "/workspace/build output", "/workspace", "/workspace/core/src/lib.rs", "/workspace/build output/Cargo.toml", "core/src/lib.rs", "source_overlap"},
		{"source overlap", "/workspace/build output", "/workspace", "/workspace/build output/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "source_overlap"},
		{"nested source directory", "/workspace/core/src/generated", "/workspace", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "source_overlap"},
		{"selected overlap", "/workspace/build output", "/workspace", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "build output/selected.rs", "source_overlap"},
		{"wrong root", "/workspace/build output", "/other", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "metadata_unverified"},
		{"relative", "target", "/workspace", "/workspace/core/src/lib.rs", "/workspace/core/Cargo.toml", "core/src/lib.rs", "metadata_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m cargoArtifactMetadata
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				t.Fatal(err)
			}
			m.TargetDirectory, m.WorkspaceRoot = tc.target, tc.root
			m.Packages[0].ManifestPath = tc.manifest
			m.Packages[0].Targets[0].SourcePath = tc.source
			got := cargoArtifactHint(m, "/workspace", map[string]string{tc.selected: "version"})
			if got.Status != tc.status || (got.Status == "requested" && got.ExcludeDirectory != tc.target) || (got.Status != "requested" && got.ExcludeDirectory != "") {
				t.Fatalf("unexpected artifact hint: %+v", got)
			}
		})
	}
}

func TestProjectMetadataReaderRecoversExactRetainedWindows(t *testing.T) {
	s := newSyncOutputTestServer(t)
	raw := `{"padding":"` + strings.Repeat("x", maxJobOutputReadBytes-len(`{"padding":"`)-1) + "é" + strings.Repeat("z", 64) + `","workspace_root":"/workspace","target_directory":"/workspace/target","packages":[]}`
	capture := newSyncOutputCapture(s)
	if _, err := capture.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	var result Response
	applyOutputResult(&result, capture.preview.Result())
	if err := capture.Finish(&result, 32768); err != nil {
		t.Fatal(err)
	}
	if !result.Truncated || result.JobID == "" {
		t.Fatal("missing retained metadata")
	}
	r := projectMetadataReader{server: s, ctx: context.Background(), jobID: result.JobID, total: result.BytesSeen}
	got, err := io.ReadAll(&r)
	if err != nil || string(got) != raw {
		t.Fatalf("lost retained metadata: %d bytes: %v", len(got), err)
	}
	r = projectMetadataReader{server: s, ctx: context.Background(), jobID: result.JobID, total: result.BytesSeen + 1}
	if _, err := io.ReadAll(&r); err == nil {
		t.Fatal("accepted mismatched native output length")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r = projectMetadataReader{server: s, ctx: ctx, jobID: result.JobID, total: result.BytesSeen}
	if _, err := io.ReadAll(&r); err == nil {
		t.Fatal("accepted canceled metadata recovery")
	}
}
