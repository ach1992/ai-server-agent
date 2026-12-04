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

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/config"
)

func helperFailureServer(t *testing.T) (*Server, string) {
	t.Helper()
	root, repo, _ := workspaceFixture(t)
	return &Server{
		cfg:  config.Config{WorkspaceDir: root},
		runs: newRunLimiterWith(2, 1), workerUID: uint32(os.Geteuid()), workerGID: uint32(os.Getegid()),
		audit: audit.New(filepath.Join(t.TempDir(), "audit.jsonl")),
	}, repo
}

func TestWorkspaceHelperPreSpawnFailureIsDefiniteForReadAndWrite(t *testing.T) {
	s, repo := helperFailureServer(t)
	for _, path := range []string{filepath.Join(t.TempDir(), "does-not-exist"), filepath.Join(t.TempDir(), "not-executable")} {
		if strings.HasSuffix(path, "not-executable") {
			if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		s.workspaceHelperBinary = path
		for _, action := range []string{"workspace_stat", "workspace_write"} {
			req := Request{Action: action, Workspace: repo, Path: "src/new.txt"}
			if action == "workspace_write" {
				req.MustNotExist = true
				req.Content = "not-written"
			}
			resp := s.workerWorkspaceFile(context.Background(), req)
			if resp.OK || resp.ErrorCode != "workspace_helper_start_failed" ||
				resp.Status != "helper_not_started" || resp.ErrorClass != "process" ||
				!resp.Retryable || resp.ExitCode != -1 || strings.Contains(resp.Error, "may have taken effect") ||
				!strings.Contains(resp.Error, "did not start") {
				t.Fatalf("%s %s: %+v", path, action, resp)
			}
			if _, err := os.Stat(filepath.Join(repo, "src/new.txt")); !os.IsNotExist(err) {
				t.Fatalf("helper did not start but mutation observed: %v", err)
			}
		}
	}
}

func TestWorkspaceHelperPostSpawnOutcomeDiffersForReadAndWrite(t *testing.T) {
	s, repo := helperFailureServer(t)
	helper := filepath.Join(t.TempDir(), "broken-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho 'helper provider failed token=NEVER_LEAK' >&2\nexit 47\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.workspaceHelperBinary = helper
	for _, action := range []string{"workspace_stat", "workspace_write"} {
		req := Request{Action: action, Workspace: repo, Path: "src/not-created"}
		if action == "workspace_write" {
			req.MustNotExist = true
			req.Content = "private-content"
		}
		got := s.workerWorkspaceFile(context.Background(), req)
		expected := "workspace_helper_failed"
		if action == "workspace_write" {
			expected = "unknown_completion"
		}
		if got.OK || got.ErrorCode != expected || got.ExitCode != 47 ||
			!strings.Contains(got.Output, "helper provider failed") ||
			strings.Contains(got.Output, "NEVER_LEAK") {
			t.Fatalf("%s: %+v", action, got)
		}
	}
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho '{invalid-json'\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if stat := s.workerWorkspaceFile(context.Background(), Request{Action: "workspace_stat", Workspace: repo, Path: "src/file"}); stat.ErrorCode != "workspace_helper_failed" {
		t.Fatalf("invalid JSON read-only classification: %+v", stat)
	}
	if write := s.workerWorkspaceFile(context.Background(), Request{Action: "workspace_write", Workspace: repo, Path: "src/file", MustNotExist: true, Content: "x"}); write.ErrorCode != "unknown_completion" {
		t.Fatalf("invalid JSON after spawned writer classification: %+v", write)
	}
}

// Read-only audit remains advisory, but suppressing its error would incorrectly
// imply the diagnostic record was durably captured.
func TestWorkspaceHelperReadOnlyAuditFailureIsVisibleWithoutReclassifyingRead(t *testing.T) {
	s, repo := helperFailureServer(t)
	helper := filepath.Join(t.TempDir(), "successful-helper")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho '{\"ok\":true,\"status\":\"metadata_only\"}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	s.workspaceHelperBinary = helper
	blockedParent := filepath.Join(t.TempDir(), "blocked-audit-parent")
	if err := os.WriteFile(blockedParent, []byte("regular file, not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	s.audit = audit.New(filepath.Join(blockedParent, "audit.jsonl"))
	got := s.workerWorkspaceFile(context.Background(), Request{Action: "workspace_stat", Workspace: repo, Path: "src/file"})
	if !got.OK || !got.AuditDegraded || !strings.Contains(got.AuditError, "read succeeded") ||
		!strings.Contains(got.AuditError, "blocked-audit-parent") {
		t.Fatalf("read-only audit failure was suppressed or misclassified: %+v", got)
	}
}

func TestWorkspaceHelperRedactedStderrFinalBoundsAndRawAccounting(t *testing.T) {
	s, repo := helperFailureServer(t)
	helper := filepath.Join(t.TempDir(), "large-stderr-helper")
	s.workspaceHelperBinary = helper
	for _, tc := range []struct {
		name, script string
		seen         int64
	}{
		{"below-raw-window-with-mask-expansion", "#!/bin/sh\ni=0; while [ \"$i\" -lt 500 ]; do printf 'token=a;'; i=$((i+1)); done >&2\nexit 47\n", 4000},
		{"exact-raw-window-with-mask-expansion", "#!/bin/sh\ni=0; while [ \"$i\" -lt 512 ]; do printf 'token=a;'; i=$((i+1)); done >&2\nexit 47\n", 4096},
		{"exceeds-raw-window", "#!/bin/sh\ni=0; while [ \"$i\" -lt 600 ]; do printf 'token=a;'; i=$((i+1)); done >&2\nexit 47\n", 4800},
		{"incomplete-quoted-secret-at-boundary", "#!/bin/sh\nprintf 'worker failed; password=\"private words near boundary ' >&2\nhead -c 6000 /dev/zero | tr '\\000' x >&2\nexit 47\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(helper, []byte(tc.script), 0700); err != nil {
				t.Fatal(err)
			}
			resp := s.workerWorkspaceFile(context.Background(), Request{Action: "workspace_stat", Workspace: repo, Path: "src/file"})
			if resp.OK || resp.ExitCode != 47 || len(resp.Output) > workspaceHelperDiagnosticBytes ||
				resp.BytesReturned != int64(len(resp.Output)) || !resp.Truncated ||
				resp.OmittedBytes <= 0 || strings.Contains(resp.Output, "private words") ||
				strings.Contains(resp.Output, "token=a;") {
				t.Fatalf("native diagnostic leaked or inconsistent: %+v", resp)
			}
			if tc.seen != 0 && resp.BytesSeen != tc.seen {
				t.Fatalf("raw native bytes seen were altered by redaction: got=%d want=%d", resp.BytesSeen, tc.seen)
			}
			if tc.seen == 0 && resp.BytesSeen <= 4096 {
				t.Fatalf("native exceeded cap but accounting falsely bounded: %+v", resp)
			}
		})
	}
}

// Exercise the parent process boundary separately from the deterministic
// real filesystem prefix test. A fixture that exits cleanly on TERM can
// deliver a receipt; an unresponsive in-flight fixture cannot.
func TestWorkspaceEditHelperCancellationDistinguishesReceiptAndUnknown(t *testing.T) {
	for _, cooperative := range []bool{true, false} {
		t.Run(fmt.Sprintf("cooperative=%t", cooperative), func(t *testing.T) {
			s, repo := helperFailureServer(t)
			helper := filepath.Join(t.TempDir(), "helper")
			ready := filepath.Join(repo, "src/ready")
			effect := filepath.Join(repo, "src/first.txt")
			// Only the disposable fixture path is changed. No real host
			// process or production workspace is touched.
			outcome := WorkspaceEditResult{Partial: true, Applied: 1, Files: []WorkspaceEditFileOutcome{
				{Path: "src/first.txt", Status: "applied", FileVersion: "v1:" + strings.Repeat("a", 64)},
				{Path: "src/second.txt", Status: "not_attempted"},
			}}
			receipt := workspaceEditStopped(outcome, "commit", context.Canceled)
			wire, _ := json.Marshal(receipt)
			// Construct the trap as one safely quoted shell argument;
			// nested JSON quoting must survive intact.
			handler := "trap " + shellQuote("printf '%s\\n' "+shellQuote(string(wire))+"; exit 0") + " TERM\n"
			if !cooperative {
				handler = "trap '' TERM\n"
			}
			script := "#!/bin/sh\n" + handler + "printf fixture > " + shellQuote(effect) + "\n: > " + shellQuote(ready) + "\nwhile :; do sleep 0.05; done\n"
			if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			s.workspaceHelperBinary = helper
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan Response, 1)
			go func() {
				done <- s.workerWorkspaceFile(ctx, Request{Action: "workspace_apply_edits", Workspace: repo, WorkspaceEdits: []WorkspaceFileEdit{
					{Path: "src/first.txt", MustNotExist: true, Content: editPtr("fixture")},
					{Path: "src/second.txt", MustNotExist: true, Content: editPtr("fixture")},
				}})
			}()
			until := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatal("helper never reached fixture boundary")
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			select {
			case got := <-done:
				if cooperative {
					if got.Status != "partial" || got.ErrorCode != "workspace_edit_interrupted" || got.Output != receipt.Output {
						t.Fatalf("clean canceled receipt lost: %+v", got)
					}
				} else if got.OK || got.ErrorCode != "unknown_completion" || got.Status != "unknown" || got.JobID != "" {
					t.Fatalf("forced termination falsely verified: %+v", got)
				}
				if data, err := os.ReadFile(effect); err != nil || string(data) != "fixture" {
					t.Fatalf("fixture effect missing: %v", err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("helper cancellation did not terminate")
			}
		})
	}
}
