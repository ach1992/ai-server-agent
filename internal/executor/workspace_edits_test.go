package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func editPtr(s string) *string { return &s }

func TestWorkspaceEditBatchPreflightAndPartialOutcomes(t *testing.T) {
	root, repo, _ := workspaceFixture(t)
	a := filepath.Join(repo, "src", "a.txt")
	b := filepath.Join(repo, "src", "b.txt")
	if err := os.WriteFile(a, []byte("alpha one"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("beta two"), 0644); err != nil {
		t.Fatal(err)
	}
	version := func(path string) string {
		r := readWorkerWorkspaceFile(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Path: "src/" + filepath.Base(path)})
		if !r.OK {
			t.Fatalf("read version %q: %+v", path, r)
		}
		return r.FileVersion
	}
	makeOp := func() workspaceFileOperation {
		return workspaceFileOperation{
			Action: "workspace_apply_edits", WorkspaceRoot: root, Workspace: repo,
			Edits: []WorkspaceFileEdit{
				{Path: "src/a.txt", FileVersion: version(a), Replacements: []WorkspaceReplace{{Old: "one", New: "ONE"}}},
				{Path: "src/b.txt", FileVersion: version(b), Replacements: []WorkspaceReplace{{Old: "two", New: "TWO"}}},
			},
		}
	}
	mismatch := makeOp()
	mismatch.Edits[1].Replacements[0].Old = "missing"
	bad := applyWorkerWorkspaceEdits(mismatch)
	if bad.OK || bad.ErrorCode != "workspace_preflight_failed" {
		t.Fatalf("preflight incorrectly accepted: %+v", bad)
	}
	outcome, err := decodeWorkspaceEditResult(bad)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Applied != 0 || outcome.Files[0].Status != "not_attempted" || outcome.Files[1].ErrorCode != "patch_context_mismatch" {
		t.Fatalf("preflight outcome incorrect: %+v", outcome)
	}
	before, _ := os.ReadFile(a)
	if string(before) != "alpha one" {
		t.Fatal("first file mutated before full batch preflight")
	}

	op := makeOp()
	success := applyWorkerWorkspaceEdits(op)
	if !success.OK || success.Status != "complete" {
		t.Fatalf("batch success: %+v", success)
	}
	complete, err := decodeWorkspaceEditResult(success)
	if err != nil {
		t.Fatal(err)
	}
	if !complete.Complete || complete.Applied != 2 || complete.Files[0].FileVersion == "" || complete.Files[1].FileVersion == "" {
		t.Fatalf("batch success outcome: %+v", complete)
	}
	first, _ := os.ReadFile(a)
	second, _ := os.ReadFile(b)
	if string(first) != "alpha ONE" || string(second) != "beta TWO" {
		t.Fatalf("wrong edits: %q %q", first, second)
	}
	stale := applyWorkerWorkspaceEdits(op)
	if stale.OK || stale.ErrorCode != "workspace_preflight_failed" {
		t.Fatalf("stale edit accepted: %+v", stale)
	}

	// Fresh versions; the second file changes after full preflight but before
	// its commit. The first change must be reported, not rolled back.
	partialOp := makeOp()
	partialOp.Edits[0].Replacements[0] = WorkspaceReplace{Old: "ONE", New: "one"}
	partialOp.Edits[1].Replacements[0] = WorkspaceReplace{Old: "TWO", New: "two"}
	partial := applyWorkerWorkspaceEditsWithHook(partialOp, func(i int) {
		if i == 1 {
			if err := os.WriteFile(b, []byte("external edit"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	})
	if partial.OK || partial.ErrorCode != "partial_workspace_edit" || partial.Status != "partial" {
		t.Fatalf("failed to report partial commit: %+v", partial)
	}
	outcome, err = decodeWorkspaceEditResult(partial)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Complete || !outcome.Partial || outcome.Applied != 1 || outcome.Files[0].Status != "applied" || outcome.Files[1].Status != "failed" || outcome.Files[1].ErrorCode != "file_changed" {
		t.Fatalf("partial outcomes wrong: %+v", outcome)
	}
	first, _ = os.ReadFile(a)
	second, _ = os.ReadFile(b)
	if string(first) != "alpha one" || string(second) != "external edit" {
		t.Fatalf("unsafe partial results: %q %q", first, second)
	}
}

func TestWorkspaceEditBatchRejectsDuplicatesOversizeAndExternalPaths(t *testing.T) {
	root, repo, _ := workspaceFixture(t)
	original := filepath.Join(repo, "src", "a.txt")
	if err := os.WriteFile(original, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	version := readWorkerWorkspaceFile(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Path: "src/a.txt"}).FileVersion
	input := WorkspaceFileEdit{Path: "src/a.txt", FileVersion: version, Content: editPtr("modified")}
	dup := applyWorkerWorkspaceEdits(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Edits: []WorkspaceFileEdit{input, input}})
	if dup.OK || dup.ErrorCode != "workspace_preflight_failed" {
		t.Fatalf("duplicate edits accepted: %+v", dup)
	}
	oversized := applyWorkerWorkspaceEdits(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Edits: []WorkspaceFileEdit{{Path: "src/a.txt", FileVersion: version, Content: editPtr(strings.Repeat("x", maxFileWriteBytes+1))}}})
	if oversized.OK {
		t.Fatal("oversized batch accepted")
	}
	escape := applyWorkerWorkspaceEdits(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Edits: []WorkspaceFileEdit{input, {Path: "../../escaped.txt", MustNotExist: true, Content: editPtr("escaped")}}})
	if escape.OK {
		t.Fatalf("unsafe path batch accepted: %+v", escape)
	}
	result, err := os.ReadFile(original)
	if err != nil || string(result) != "original" {
		t.Fatalf("preflight rejection changed file: %v %q", err, result)
	}
}

// A create can lose a race after the batch-wide preflight. Never overwrite
// the other writer or claim that the entire batch rolled back; a retry must
// reconcile the already-applied edit before planning new changes.
func TestWorkspaceEditBatchConcurrentCreateReconciliation(t *testing.T) {
	root, repo, _ := workspaceFixture(t)
	firstPath := filepath.Join(repo, "src", "a.txt")
	newPath := filepath.Join(repo, "src", "new.txt")
	if err := os.WriteFile(firstPath, []byte("before"), 0644); err != nil {
		t.Fatal(err)
	}
	initial := readWorkerWorkspaceFile(workspaceFileOperation{
		WorkspaceRoot: root, Workspace: repo, Path: "src/a.txt",
	})
	if !initial.OK || initial.FileVersion == "" {
		t.Fatalf("initial version unavailable: %+v", initial)
	}
	batch := workspaceFileOperation{
		Action: "workspace_apply_edits", WorkspaceRoot: root, Workspace: repo,
		Edits: []WorkspaceFileEdit{
			{Path: "src/a.txt", FileVersion: initial.FileVersion, Replacements: []WorkspaceReplace{{Old: "before", New: "after"}}},
			{Path: "src/new.txt", MustNotExist: true, Content: editPtr("our new file")},
		},
	}
	// A pre-existing destination is detected before the first write.
	if err := os.WriteFile(newPath, []byte("pre-existing"), 0600); err != nil {
		t.Fatal(err)
	}
	preflight := applyWorkerWorkspaceEdits(batch)
	if preflight.OK || preflight.ErrorCode != "workspace_preflight_failed" {
		t.Fatalf("existing destination accepted: %+v", preflight)
	}
	if got, err := os.ReadFile(firstPath); err != nil || string(got) != "before" {
		t.Fatalf("preflight unexpectedly changed first file: %v %q", err, got)
	}
	if err := os.Remove(newPath); err != nil {
		t.Fatal(err)
	}

	// Race: the destination appears after preflight, just before commit 2.
	raced := applyWorkerWorkspaceEditsWithHook(batch, func(i int) {
		if i == 1 {
			if err := os.WriteFile(newPath, []byte("concurrent writer"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	})
	if raced.OK || raced.Status != "partial" || raced.ErrorCode != "partial_workspace_edit" {
		t.Fatalf("create race not truthfully reported: %+v", raced)
	}
	outcome, err := decodeWorkspaceEditResult(raced)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Partial || outcome.Applied != 1 || len(outcome.Files) != 2 ||
		outcome.Files[0].Status != "applied" || outcome.Files[0].FileVersion == "" ||
		outcome.Files[1].Status != "failed" || outcome.Files[1].ErrorCode != "file_exists" {
		t.Fatalf("incorrect per-file race outcome: %+v", outcome)
	}
	for path, want := range map[string]string{firstPath: "after", newPath: "concurrent writer"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("race clobbered %s: %v %q", path, err, got)
		}
	}
	// Replaying a stale batch must not undo the applied change or overwrite
	// the concurrent writer; fresh versions are required to resume safely.
	retry := applyWorkerWorkspaceEdits(batch)
	if retry.OK || retry.ErrorCode != "workspace_preflight_failed" {
		t.Fatalf("stale retry unexpectedly accepted: %+v", retry)
	}
	for path, want := range map[string]string{firstPath: "after", newPath: "concurrent writer"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("stale retry clobbered %s: %v %q", path, err, got)
		}
	}
}

func TestWorkspaceEditBatchRemovesArtificialCountCeilings(t *testing.T) {
	root, repo, _ := workspaceFixture(t)
	const files = 40
	const replacements = 48
	batch := workspaceFileOperation{Action: "workspace_apply_edits", WorkspaceRoot: root, Workspace: repo}
	for i := 0; i < files; i++ {
		content := fmt.Sprintf("content-%d", i)
		batch.Edits = append(batch.Edits, WorkspaceFileEdit{Path: fmt.Sprintf("src/many-%02d.txt", i), MustNotExist: true, Content: &content})
	}
	var original, expected strings.Builder
	var edits []WorkspaceReplace
	for i := 0; i < replacements; i++ {
		old, newValue := fmt.Sprintf("old-%03d;", i), fmt.Sprintf("new-%03d;", i)
		original.WriteString(old)
		expected.WriteString(newValue)
		edits = append(edits, WorkspaceReplace{Old: old, New: newValue})
	}
	path := "src/replacements.txt"
	if err := os.WriteFile(filepath.Join(repo, path), []byte(original.String()), 0600); err != nil {
		t.Fatal(err)
	}
	v := readWorkerWorkspaceFile(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Path: path})
	batch.Edits = append(batch.Edits, WorkspaceFileEdit{Path: path, FileVersion: v.FileVersion, Replacements: edits})
	got := applyWorkerWorkspaceEdits(batch)
	outcome, err := decodeWorkspaceEditResult(got)
	if err != nil || !got.OK || !outcome.Complete || outcome.Applied != files+1 || len(outcome.Files) != files+1 {
		t.Fatalf("valid larger batch failed: %v code=%s applied=%d", err, got.ErrorCode, outcome.Applied)
	}
	for i, e := range outcome.Files {
		if e.Status != "applied" || e.FileVersion == "" {
			t.Fatalf("missing receipt %d: %+v", i, e)
		}
	}
	if actual, err := os.ReadFile(filepath.Join(repo, path)); err != nil || string(actual) != expected.String() {
		t.Fatalf("replacements: %v %q", err, actual)
	}
	t.Logf("verified %d applied files, %d exact replacements; prepared content well below byte budget", files+1, replacements)
}

func TestWorkspaceEditReceiptWireBoundPrecedesMutation(t *testing.T) {
	root, repo, _ := workspaceFixture(t)
	content := ""
	op := workspaceFileOperation{Action: "workspace_apply_edits", WorkspaceRoot: root, Workspace: repo}
	for i := 0; i < 70000; i++ {
		op.Edits = append(op.Edits, WorkspaceFileEdit{Path: fmt.Sprintf("src/f-%05d", i), MustNotExist: true, Content: &content})
	}
	wire, err := json.Marshal(op)
	if err != nil || len(wire) >= maxWorkspaceHelperRequestBytes {
		t.Fatalf("fixture input should fit: %d %v", len(wire), err)
	}
	got := applyWorkerWorkspaceEdits(op)
	if got.OK || got.ErrorCode != "batch_receipt_too_large" {
		t.Fatalf("receipt oversize was not rejected before work: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(repo, "src/f-00000")); !os.IsNotExist(err) {
		t.Fatalf("first file mutated: %v", err)
	}
	t.Logf("wire=%d, receipt exceeds existing frame; no file effects", len(wire))
}

// Deterministic simulated deadline during a real preflight, without sleeps
// or changing the production operator timeout.
type editDeadlineAfterChecks struct {
	context.Context
	remaining int
}

func (c *editDeadlineAfterChecks) Err() error {
	if c.remaining <= 0 {
		return context.DeadlineExceeded
	}
	c.remaining--
	return nil
}

func TestWorkspaceEditDeadlinePreservesExactUnattemptedAndAppliedPrefix(t *testing.T) {
	root, repo, _ := workspaceFixture(t)
	const count = 320
	op := workspaceFileOperation{Action: "workspace_apply_edits", WorkspaceRoot: root, Workspace: repo}
	for i := 0; i < count; i++ {
		op.Edits = append(op.Edits, WorkspaceFileEdit{Path: fmt.Sprintf("src/deadline-%03d.txt", i), MustNotExist: true, Content: editPtr(fmt.Sprintf("fixture-%03d", i))})
	}
	check := func(resp Response, applied int, stage string) {
		t.Helper()
		outcome, err := decodeWorkspaceEditResult(resp)
		if err != nil || resp.OK || !resp.TimedOut || resp.ErrorCode != "workspace_edit_deadline" || resp.Stage != stage ||
			outcome.Complete || outcome.Partial != (applied > 0) || outcome.Applied != applied || len(outcome.Files) != count {
			t.Fatalf("bad deadline outcome: status=%s stage=%s applied=%d err=%v", resp.Status, resp.Stage, outcome.Applied, err)
		}
		for i, row := range outcome.Files {
			if row.Path != op.Edits[i].Path {
				t.Fatalf("path %d changed", i)
			}
			info, statErr := os.Stat(filepath.Join(repo, row.Path))
			if i < applied {
				stat := readWorkerWorkspaceFile(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Path: row.Path})
				if row.Status != "applied" || row.FileVersion == "" || statErr != nil || info.Size() == 0 || !stat.OK || stat.FileVersion != row.FileVersion ||
					stat.Output != *op.Edits[i].Content {
					t.Fatalf("verified prefix %d: %+v", i, row)
				}
			} else if row.Status != "not_attempted" || row.FileVersion != "" || !os.IsNotExist(statErr) {
				t.Fatalf("unattempted %d: %+v stat=%v", i, row, statErr)
			}
		}
	}
	preflight := applyWorkerWorkspaceEditsContext(&editDeadlineAfterChecks{Context: context.Background(), remaining: 17}, op, nil)
	check(preflight, 0, "preflight")
	// Expire exactly between two real commits, after verifying the first
	// 270 actual fsync-backed files. The remaining 50 must not start.
	ctx := &editDeadlineAfterChecks{Context: context.Background(), remaining: 100000}
	start := time.Now()
	partial := applyWorkerWorkspaceEditsContext(ctx, op, func(i int) {
		if i == 270 {
			ctx.remaining = 0
		}
	})
	elapsed := time.Since(start)
	check(partial, 270, "commit")
	s := newSyncOutputTestServer(t)
	retained := s.retainWorkerReport(context.Background(), partial)
	if retained.JobID == "" || retained.OutputRecoveryError != "" || retained.Status != partial.Status || retained.OK != partial.OK {
		t.Fatalf("partial receipt retention: %s", retained.OutputRecoveryError)
	}
	status := s.jobStatus(Request{JobID: retained.JobID})
	if !status.OK || status.Status != "artifact_available" || status.ExitCode != -1 || status.ProcessStarted == nil || *status.ProcessStarted {
		t.Fatalf("artifact status: %+v", status)
	}
	var recovered strings.Builder
	for off := int64(0); ; {
		part := s.jobOutputBounded(Request{JobID: retained.JobID, Offset: off, Limit: 4096})
		if !part.OK || part.NextOffset == nil || part.EOF == nil || *part.NextOffset <= off {
			t.Fatal("missing receipt range")
		}
		recovered.WriteString(part.Output)
		if *part.EOF {
			break
		}
		off = *part.NextOffset
	}
	if recovered.String() != partial.Output {
		t.Fatal("receipt altered")
	}
	// Resume only unattempted files, keeping the verified prefix intact.
	before, _ := decodeWorkspaceEditResult(partial)
	suffix := op
	suffix.Edits = op.Edits[270:]
	rest := applyWorkerWorkspaceEdits(suffix)
	if !rest.OK {
		t.Fatalf("suffix failed: %s", rest.Error)
	}
	for i := 0; i < 270; i++ {
		stat := readWorkerWorkspaceFile(workspaceFileOperation{WorkspaceRoot: root, Workspace: repo, Path: before.Files[i].Path})
		if !stat.OK || stat.FileVersion != before.Files[i].FileVersion {
			t.Fatalf("prefix %d was replayed", i)
		}
	}
	t.Logf("DEADLINE_PREFIX_RECOVERY_PASS applied=270 unattempted=50 receipt_bytes=%d duration=%s; exact suffix resumed", len(partial.Output), elapsed)
}
