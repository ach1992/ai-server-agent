package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// Bound prepared content, not the count of files or replacement operations.
// The helper's existing serialized request/response frame and deadline also
// bound metadata and work. Larger workloads can use additional versioned batches.
const maxWorkspaceBatchBytes = 3 << 20

// WorkspaceReplace is an exact, unambiguous text replacement (not a custom
// diff language). Each expected substring must appear exactly once when its
// edit is applied. LSP WorkspaceEdit and future structural rewrite consumers
// can plan immutable versioned edits into this same bounded application path.
type WorkspaceReplace struct {
	Old string `json:"old"`
	New string `json:"new"`
}

type WorkspaceFileEdit struct {
	Path         string             `json:"path"`
	FileVersion  string             `json:"file_version,omitempty"`
	MustNotExist bool               `json:"must_not_exist,omitempty"`
	Content      *string            `json:"content,omitempty"`
	Replacements []WorkspaceReplace `json:"replacements,omitempty"`
}

type WorkspaceEditFileOutcome struct {
	Path        string `json:"path"`
	Status      string `json:"status"`
	ErrorCode   string `json:"error_code,omitempty"`
	FileVersion string `json:"file_version,omitempty"`
}

type WorkspaceEditResult struct {
	Complete bool                       `json:"complete"`
	Partial  bool                       `json:"partial"`
	Applied  int                        `json:"applied"`
	Files    []WorkspaceEditFileOutcome `json:"files"`
}

type plannedWorkspaceEdit struct {
	input   WorkspaceFileEdit
	content string
}

func workspaceEditResponse(outcome WorkspaceEditResult, failure string) Response {
	b, err := json.Marshal(outcome)
	if err != nil {
		return fileError("response_encode_failed", "internal", err)
	}
	resp := Response{
		OK:     outcome.Complete,
		Output: string(b), OutputEncoding: "utf-8",
		BytesSeen: int64(len(b)), BytesReturned: int64(len(b)),
	}
	if outcome.Complete {
		resp.Status = "complete"
		return resp
	}
	if outcome.Partial {
		resp.Status = "partial"
		resp.ReasonCode = "partial_workspace_edit"
		resp.ErrorCode = "partial_workspace_edit"
		resp.ErrorClass = "state"
		resp.Error = "Some files were changed; inspect exact outcomes before retrying"
		return resp
	}
	resp.Status = "not_started"
	resp.ReasonCode = failure
	resp.ErrorCode = failure
	resp.ErrorClass = "conflict"
	resp.Error = "No workspace files were changed"
	return resp
}

// A successful receipt contains a fixed-length version per applied file.
// A partial receipt contains a prefix of applied rows, at most one failed
// or unknown row and a suffix of unattempted rows. Account for the actual
// nested JSON encoding, not the number of entries. Use the larger partial
// envelope and the longest possible one-row failure as the wire bound.
func workspaceEditReceiptFits(entries []WorkspaceFileEdit) bool {
	header, err := json.Marshal(workspaceEditResponse(WorkspaceEditResult{
		Partial: true, Applied: len(entries), Files: []WorkspaceEditFileOutcome{},
	}, ""))
	if err != nil {
		return false
	}
	stopHeader, err := json.Marshal(workspaceEditStopped(WorkspaceEditResult{
		Partial: true, Applied: len(entries), Files: []WorkspaceEditFileOutcome{},
	}, "commit", context.DeadlineExceeded))
	if err != nil {
		return false
	}
	// Two byte-count fields can each grow to the decimal width of int64.
	size := max(len(header), len(stopHeader)) + 2*20 + 1
	rowSize := func(row WorkspaceEditFileOutcome) int {
		b, err := json.Marshal(row)
		if err != nil {
			return maxExecutorResponseBytes + 1
		}
		escaped, err := json.Marshal(string(b))
		if err != nil {
			return maxExecutorResponseBytes + 1
		}
		return len(escaped) - 2
	}
	version := "v1:" + strings.Repeat("0", 64)
	// File version strings and these outcome labels are ASCII; their
	// contribution relative to the applied row is path-independent.
	appliedSize := rowSize(WorkspaceEditFileOutcome{Status: "applied", FileVersion: version})
	notAttemptedSize := rowSize(WorkspaceEditFileOutcome{Status: "not_attempted"})
	// Existing stable file/validation error codes are shorter than the
	// 67-byte version. This explicit envelope allows a longer error code
	// in the single failure row without assuming that every row fails.
	failedSize := rowSize(WorkspaceEditFileOutcome{Status: "unknown_completion", ErrorCode: strings.Repeat("x", 64)})
	extra := max(0, failedSize-max(appliedSize, notAttemptedSize))
	for i, edit := range entries {
		size += rowSize(WorkspaceEditFileOutcome{Path: edit.Path, Status: "applied", FileVersion: version})
		size += max(0, notAttemptedSize-appliedSize)
		if i > 0 {
			size++
		}
		if size+extra > maxExecutorResponseBytes {
			return false
		}
	}
	return size+extra <= maxExecutorResponseBytes
}

// Preflight ALL targets and file versions before the first mutation. After
// preflight, each per-file write repeats the optimistic check at the atomic
// commit boundary. Concurrent changes may still cause a truthful partial
// result, never an all-or-nothing claim or a silent destructive rollback.
func applyWorkerWorkspaceEdits(op workspaceFileOperation) Response {
	return applyWorkerWorkspaceEditsContext(context.Background(), op, nil)
}

// Hook exists only for deterministic local concurrency tests. The production
// worker helper never supplies one.
func applyWorkerWorkspaceEditsWithHook(op workspaceFileOperation, beforeCommit func(int)) Response {
	return applyWorkerWorkspaceEditsContext(context.Background(), op, beforeCommit)
}

// A cooperative stop is a known boundary, not a failed individual write.
// Preserve the exact verified prefix and never label untouched files failed.
func workspaceEditStopped(outcome WorkspaceEditResult, stage string, cause error) Response {
	resp := workspaceEditResponse(outcome, "workspace_edit_interrupted")
	resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = "workspace_edit_interrupted", "workspace_edit_interrupted", "context"
	resp.Stage = stage
	resp.TimedOut = errors.Is(cause, context.DeadlineExceeded)
	if resp.TimedOut {
		resp.ErrorCode, resp.ReasonCode = "workspace_edit_deadline", "workspace_edit_deadline"
	}
	resp.Error = "Workspace edit stopped at a safe " + stage + " boundary: " + cause.Error()
	if outcome.Partial {
		resp.Error += "; inspect the applied and not_attempted files before continuing"
	} else {
		resp.Error += "; no files were changed"
	}
	return resp
}

func applyWorkerWorkspaceEditsContext(ctx context.Context, op workspaceFileOperation, beforeCommit func(int)) Response {
	entries := op.Edits
	if len(entries) == 0 {
		return fileError("invalid_edit_count", "validation", errors.New("edit batch must contain at least one file"))
	}
	// Prove that the exact per-file outcome can fit the existing helper
	// response frame before any changes. Count encoded bytes, including the
	// nested JSON string escaping; a batch of tiny/empty files can otherwise
	// fit the input frame but lose its receipt after applying changes.
	if !workspaceEditReceiptFits(entries) {
		resp := fileError("batch_receipt_too_large", "resource", errors.New("per-file outcomes exceed the existing workspace helper response frame; split into versioned batches before applying"))
		resp.Status = "not_started"
		return resp
	}
	seen := make(map[string]bool, len(entries))
	planned := make([]plannedWorkspaceEdit, 0, len(entries))
	outcomes := make([]WorkspaceEditFileOutcome, len(entries))
	for i := range entries {
		outcomes[i].Path = entries[i].Path
	}
	applied := 0
	stop := func(stage string, cause error) Response {
		for i := range outcomes {
			if outcomes[i].Status == "" {
				outcomes[i].Status = "not_attempted"
			}
		}
		return workspaceEditStopped(WorkspaceEditResult{
			Partial: applied > 0, Applied: applied, Files: outcomes,
		}, stage, cause)
	}
	totalBytes := 0
	failAt := func(i int, code string) Response {
		outcomes[i].Status = "failed"
		outcomes[i].ErrorCode = code
		for j := range outcomes {
			if outcomes[j].Status == "" {
				outcomes[j].Status = "not_attempted"
			}
		}
		return workspaceEditResponse(WorkspaceEditResult{Files: outcomes}, "workspace_preflight_failed")
	}
	for i, edit := range entries {
		if err := ctx.Err(); err != nil {
			return stop("preflight", err)
		}
		outcomes[i].Path = edit.Path
		clean, err := safeWorkspaceRelativeFile(edit.Path)
		if err != nil {
			return failAt(i, "invalid_path")
		}
		if seen[clean] {
			return failAt(i, "duplicate_path")
		}
		seen[clean] = true
		if edit.MustNotExist == (edit.FileVersion != "") {
			return failAt(i, "invalid_precondition")
		}
		if (edit.Content == nil) == (len(edit.Replacements) == 0) {
			return failAt(i, "invalid_edit")
		}
		content := ""
		if edit.MustNotExist {
			if edit.Content == nil {
				return failAt(i, "create_requires_content")
			}
			content = *edit.Content
			// Check destination absence now, before ANY batch mutation.
			ws, err := openWorkerWorkspace(op)
			if err != nil {
				return failAt(i, "invalid_workspace")
			}
			parent, base, err := openWorkerParent(int(ws.Fd()), clean)
			if err != nil {
				ws.Close()
				return failAt(i, "invalid_path")
			}
			_, exists, stateErr := destinationState(int(parent.Fd()), base)
			parent.Close()
			ws.Close()
			if stateErr != nil {
				return failAt(i, "unsafe_file_type")
			}
			if exists {
				return failAt(i, "file_exists")
			}
		} else {
			read := readWorkerWorkspaceFile(workspaceFileOperation{
				Action: "workspace_read", WorkspaceRoot: op.WorkspaceRoot, Workspace: op.Workspace,
				Path: clean, Limit: maxFileReadBytes, FileVersion: edit.FileVersion,
			})
			if !read.OK {
				return failAt(i, read.ErrorCode)
			}
			if read.EOF == nil || !*read.EOF || read.OutputEncoding != "utf-8" {
				return failAt(i, "unsupported_content")
			}
			if edit.Content != nil {
				content = *edit.Content
			} else {
				content = read.Output
				for _, replace := range edit.Replacements {
					if err := ctx.Err(); err != nil {
						return stop("preflight", err)
					}
					if replace.Old == "" || !utf8.ValidString(replace.Old) || !utf8.ValidString(replace.New) {
						return failAt(i, "invalid_replacement")
					}
					at := strings.Index(content, replace.Old)
					if at < 0 || strings.Contains(content[at+len(replace.Old):], replace.Old) {
						return failAt(i, "patch_context_mismatch")
					}
					end := at + len(replace.Old)
					if len(replace.New) > maxFileWriteBytes-(len(content)-len(replace.Old)) {
						return failAt(i, "input_too_large")
					}
					content = content[:at] + replace.New + content[end:]
				}
			}
		}
		if !utf8.ValidString(content) || len(content) > maxFileWriteBytes {
			return failAt(i, "invalid_content")
		}
		totalBytes += len(content)
		if totalBytes > maxWorkspaceBatchBytes {
			return failAt(i, "batch_too_large")
		}
		planned = append(planned, plannedWorkspaceEdit{input: edit, content: content})
	}
	if err := ctx.Err(); err != nil {
		return stop("preflight", err)
	}
	for i, plan := range planned {
		if beforeCommit != nil {
			beforeCommit(i)
		}
		if err := ctx.Err(); err != nil {
			return stop("commit", err)
		}
		// Once started, finish this single atomic write and verify its
		// directory sync. A hard kill before its result is still unknown.
		result := writeWorkerWorkspaceFile(workspaceFileOperation{
			Action: "workspace_write", WorkspaceRoot: op.WorkspaceRoot, Workspace: op.Workspace,
			Path: plan.input.Path, Content: plan.content,
			FileVersion: plan.input.FileVersion, MustNotExist: plan.input.MustNotExist,
		})
		if !result.OK {
			outcomes[i].Status = "failed"
			outcomes[i].ErrorCode = result.ErrorCode
			// Unknown completion is NOT proven unchanged. It must not be
			// counted as applied, but callers need explicit reconciliation.
			if result.ErrorCode == "unknown_completion" {
				outcomes[i].Status = "unknown_completion"
			}
			for j := i + 1; j < len(outcomes); j++ {
				outcomes[j].Status = "not_attempted"
			}
			return workspaceEditResponse(WorkspaceEditResult{Complete: false, Partial: applied > 0 || result.ErrorCode == "unknown_completion", Applied: applied, Files: outcomes}, "workspace_apply_failed")
		}
		outcomes[i].Status = "applied"
		outcomes[i].FileVersion = result.FileVersion
		applied++
	}
	return workspaceEditResponse(WorkspaceEditResult{Complete: true, Applied: applied, Files: outcomes}, "")
}

func decodeWorkspaceEditResult(resp Response) (WorkspaceEditResult, error) {
	var out WorkspaceEditResult
	if resp.Output == "" {
		return out, errors.New("missing workspace edit outcome")
	}
	err := json.Unmarshal([]byte(resp.Output), &out)
	return out, err
}
