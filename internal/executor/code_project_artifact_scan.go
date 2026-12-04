package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ach1992/ai-server-agent/internal/policy"
	"github.com/ach1992/ai-server-agent/internal/systemexec"
)

// The hint is a requested native scanner setting, not an attestation of the
// effective analyzer configuration or a complete generated-source snapshot.
type projectArtifactScanHint struct {
	Status           string `json:"status"`
	ExcludeDirectory string `json:"requested_exclude_directory,omitempty"`
}

type cargoArtifactMetadata struct {
	WorkspaceRoot   string `json:"workspace_root"`
	TargetDirectory string `json:"target_directory"`
	Packages        []struct {
		ManifestPath string `json:"manifest_path"`
		Targets      []struct {
			SourcePath string `json:"src_path"`
		} `json:"targets"`
	} `json:"packages"`
}

// rust-analyzer 1.85.1 scans the entire virtual workspace root before its
// build-script OUT_DIR source roots are known. A warm generated file can
// already belong to the wrong source root; reloading an unchanged VFS file
// does not repartition it. Request the native scanner exclusion for the
// actual Cargo artifact directory, not a guessed "target" or a new Cargo
// target-dir override. Explicit native generated roots remain in scope.
// Never exclude the workspace itself, a known package/source, or a selected
// source. Project-owned nonstandard layouts retain their native behavior.
func cargoArtifactHint(metadata cargoArtifactMetadata, workspace string, sources map[string]string) projectArtifactScanHint {
	hint := projectArtifactScanHint{Status: "metadata_unverified"}
	target := metadata.TargetDirectory
	if metadata.WorkspaceRoot != workspace || !filepath.IsAbs(target) || filepath.Clean(target) != target || strings.ContainsRune(target, 0) || len(metadata.Packages) == 0 {
		return hint
	}
	if target == workspace {
		hint.Status = "source_overlap"
		return hint
	}
	if !withinPath(workspace, target) {
		hint.Status = "outside_workspace"
		return hint
	}
	for _, pkg := range metadata.Packages {
		if !filepath.IsAbs(pkg.ManifestPath) || filepath.Clean(pkg.ManifestPath) != pkg.ManifestPath || len(pkg.Targets) == 0 {
			return hint
		}
		if withinPath(target, pkg.ManifestPath) {
			hint.Status = "source_overlap"
			return hint
		}
		for _, src := range pkg.Targets {
			if !filepath.IsAbs(src.SourcePath) || filepath.Clean(src.SourcePath) != src.SourcePath {
				return hint
			}
			if withinPath(target, src.SourcePath) || withinPath(filepath.Dir(src.SourcePath), target) {
				hint.Status = "source_overlap"
				return hint
			}
		}
	}
	for path := range sources {
		sourcePath := filepath.Join(workspace, path)
		if withinPath(target, sourcePath) || withinPath(filepath.Dir(sourcePath), target) {
			hint.Status = "source_overlap"
			return hint
		}
	}
	hint.Status = "requested"
	hint.ExcludeDirectory = target
	return hint
}

// Retrieve the existing retained native output incrementally if the normal
// command preview is incomplete. No second metadata/output cap or artifact
// cache is introduced. Offset and completeness checks prevent interpreting
// a retained suffix, malformed frame, or partial metadata as authority.
type projectMetadataReader struct {
	server        *Server
	ctx           context.Context
	jobID         string
	offset, total int64
	pending       []byte
}

func (r *projectMetadataReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(r.pending) == 0 {
		if r.offset == r.total {
			return 0, io.EOF
		}
		part := r.server.jobOutputBounded(Request{JobID: r.jobID, Offset: r.offset})
		if !part.OK || part.RetentionTruncated || part.Offset == nil || *part.Offset != r.offset || part.CurrentEnd != r.total || part.NextOffset == nil || *part.NextOffset <= r.offset || *part.NextOffset > r.total {
			return 0, errors.New("incomplete retained Cargo metadata")
		}
		var err error
		switch part.OutputEncoding {
		case "utf-8":
			r.pending = []byte(part.Output)
		case "base64":
			r.pending, err = base64.StdEncoding.DecodeString(part.Output)
		default:
			err = errors.New("unrecognized Cargo metadata output encoding")
		}
		if err != nil || int64(len(r.pending)) != *part.NextOffset-r.offset {
			return 0, errors.New("invalid retained Cargo metadata window")
		}
		r.offset = *part.NextOffset
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (s *Server) projectCargoArtifactHint(ctx context.Context, req Request, home string, sources map[string]string) (projectArtifactScanHint, *Response) {
	unknown := projectArtifactScanHint{Status: "metadata_unverified"}
	cargo, err := programPath("cargo", req.Workspace, executionPath(home, false))
	if err != nil {
		// A caller-selected analyzer may supply its own native Cargo context.
		// Do not turn an optional compatibility scan hint into a prerequisite.
		return unknown, nil
	}
	metadataReq := Request{
		Action: "run_program", Workspace: req.Workspace, TimeoutMS: req.TimeoutMS,
		RequestID: req.RequestID, PrincipalID: req.PrincipalID, PrincipalClass: req.PrincipalClass, PrincipalName: req.PrincipalName,
		Program: &ProgramSpec{Executable: systemexec.SQLLensEnv, Args: []string{
			"RUSTUP_AUTO_INSTALL=0", cargo, "metadata", "--no-deps", "--format-version", "1",
			"--manifest-path", filepath.Join(req.Workspace, "Cargo.toml"),
		}},
	}
	result := s.runContextWithCommand(ctx, metadataReq, func(ctx context.Context, native Request) (*exec.Cmd, policy.Decision) {
		cmd, decision := s.commandContext(ctx, native)
		// Same ordinary-worker identity support as the session broker. The
		// installed root Executor always drops to its configured worker
		// using the original command pipeline; public run_program is unchanged.
		if !native.Root && os.Geteuid() != 0 && uint32(os.Geteuid()) == s.workerUID && uint32(os.Getegid()) == s.workerGID {
			cmd.SysProcAttr.Credential = nil
		}
		return cmd, decision
	})
	if ctx.Err() != nil || result.AuditDegraded || result.ErrorCode == "unknown_completion" || result.ErrorCode == "background_process" || result.ErrorCode == "audit_unavailable" {
		// Never start a new analyzer after an uncertain/expired execution.
		result.OK = false
		if result.ErrorCode == "" {
			if err := ctx.Err(); err != nil {
				result.ErrorCode = "rust_project_initialization_canceled"
				result.ErrorClass = "context"
				result.Error = err.Error()
				result.TimedOut = errors.Is(err, context.DeadlineExceeded)
			} else {
				result.ErrorCode = "rust_project_metadata_completion_unverified"
				result.ErrorClass = "execution"
				result.Error = "Cargo metadata completion could not be verified"
			}
			result.ReasonCode = result.ErrorCode
		}
		// Retain the original execution result, diagnostic bytes, audit
		// status and job recovery identity on uncertain completion.
		return unknown, &result
	}
	if !result.OK {
		return unknown, nil
	}
	var reader io.Reader
	if !result.Truncated && result.OutputEncoding == "utf-8" {
		reader = strings.NewReader(result.Output)
	} else if result.JobID != "" && result.BytesSeen > 0 {
		reader = &projectMetadataReader{server: s, ctx: ctx, jobID: result.JobID, total: result.BytesSeen}
	} else {
		return unknown, nil
	}
	var metadata cargoArtifactMetadata
	decoder := json.NewDecoder(reader)
	if decoder.Decode(&metadata) != nil || decoder.Decode(new(any)) != io.EOF {
		return unknown, nil
	}
	return cargoArtifactHint(metadata, req.Workspace, sources), nil
}
