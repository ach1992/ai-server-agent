package executor

import (
	"encoding/json"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/config"
)

func TestWorkerLandlockedTextSearchResultsAndBounds(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("worker helper black-box test runs with ordinary worker authority")
	}
	requireWorkerLandlockV2(t)
	if _, err := os.Stat("/usr/bin/rg"); err != nil {
		t.Skip("ripgrep not installed in optional development host")
	}
	root, repo, _ := workspaceFixture(t)
	if err := os.WriteFile(filepath.Join(repo, "src", "one.go"), []byte("package main\nhello_alpha(1)\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "two.go"), []byte("package main\nhello_beta(2)\n"), 0644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secrets.go")
	if err := os.WriteFile(outside, []byte("hello_OUTSIDE"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "src", "link.go")); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "ai-server-agent")
	build := exec.Command("go", "build", "-o", binary, "./cmd/ai-server-agent")
	build.Dir = filepath.Join("..", "..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v %s", err, output)
	}
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "jobs"), 0711); err != nil {
		t.Fatal(err)
	}
	server := &Server{cfg: config.Config{WorkspaceDir: root, StateDir: state}, runs: newRunLimiterWith(2, 1), workerUID: uint32(os.Geteuid()), workerGID: uint32(os.Getegid()), audit: audit.New(filepath.Join(t.TempDir(), "audit.jsonl")), workspaceHelperBinary: binary}
	search := func(req Request) WorkspaceSearchResult {
		t.Helper()
		req.Action = "workspace_text_search"
		req.Workspace = repo
		resp := server.workerWorkspaceFile(t.Context(), req)
		if !resp.OK {
			t.Fatalf("worker ripgrep error: %+v", resp)
		}
		var out WorkspaceSearchResult
		if err := json.Unmarshal([]byte(resp.Output), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The client may use a root-relative workspace selector; it must resolve
	// to the same authorized checkout irrespective of the helper's cwd.
	relative := server.workerWorkspaceFile(t.Context(), Request{Action: "workspace_text_search", Workspace: "repo", Pattern: "hello_"})
	if !relative.OK {
		t.Fatalf("relative workspace failed: %+v", relative)
	}
	found := search(Request{Pattern: "hello_"})
	if !found.Complete || found.Truncated || len(found.Matches) != 2 || found.Engine != "ripgrep" {
		t.Fatalf("unexpected search: %+v", found)
	}
	for _, m := range found.Matches {
		if strings.Contains(m.File, "link") || strings.Contains(m.Text, "OUTSIDE") || !strings.HasPrefix(m.File, "src/") {
			t.Fatalf("escaped or malformed result: %+v", m)
		}
	}
	exact := search(Request{Pattern: "hello_", SearchLimit: 2})
	if !exact.Complete || exact.Truncated || len(exact.Matches) != 2 {
		t.Fatalf("exact count was falsely reported as incomplete: %+v", exact)
	}
	one := search(Request{Pattern: "hello_", SearchLimit: 1})
	if one.Complete || !one.Truncated || len(one.Matches) != 1 || one.TruncationReason != "result_limit" ||
		one.ExitCode == nil || one.ProcessStarted == nil || !*one.ProcessStarted || (*one.ExitCode == -1 && one.Signal == 0) {
		t.Fatalf("limit not enforced: %+v", one)
	}
	filtered := search(Request{Pattern: "hello_", Globs: []string{"!two.go"}})
	if len(filtered.Matches) != 1 || !strings.Contains(filtered.Matches[0].File, "one.go") {
		t.Fatalf("unexpected globs: %+v", filtered)
	}
	literal := search(Request{Pattern: "hello_.+", Literal: true})
	if !literal.Complete || len(literal.Matches) != 0 {
		t.Fatalf("fixed-string mode interpreted regex metacharacters: %+v", literal)
	}
	regex := search(Request{Pattern: "hello_.+"})
	if !regex.Complete || len(regex.Matches) != 2 {
		t.Fatalf("regex mode did not match expected content: %+v", regex)
	}
	// Caller globs must never turn source search into a read of Git's
	// administrative entries. Exercise both .git directories (including
	// nested repositories) and .git pointer files used by linked worktrees.
	for path, content := range map[string]string{
		".git/config":                  "hello_private_git_config",
		".git/worktrees/linked/HEAD":   "hello_private_common_git_dir",
		"src/nested/.git/config":       "hello_private_nested_git_dir",
		"src/worktree/.git":            "hello_private_worktree_pointer",
		"src/.gitkeep":                 "hello_public_gitkeep",
		"src/.github/workflows/ci.yml": "hello_public_github_workflow",
	} {
		full := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		globs []string
		paths []string
		want  []string
	}{
		{name: "positive glob reincludes git directories", globs: []string{"**/*", "**/.git/**", "**/.git", "**/*"}, want: []string{"src/one.go", "src/two.go", "src/.gitkeep", "src/.github/workflows/ci.yml"}},
		{name: "specific nested git inclusion", globs: []string{"**/.git/**", "**/.git", "**/config"}},
		{name: "ordinary positive source glob", globs: []string{"**/*.go"}, want: []string{"src/one.go", "src/two.go"}},
		{name: "ordinary negative source glob", globs: []string{"**/*.go", "!**/two.go"}, want: []string{"src/one.go"}},
		{name: "path-scoped nested git inclusion", paths: []string{"src"}, globs: []string{"**/*.go", "**/.git/**", "**/.git"}, want: []string{"src/one.go", "src/two.go"}},
		{name: "legitimate hidden source file", globs: []string{"**/.gitkeep"}, want: []string{"src/.gitkeep"}},
		{name: "legitimate github workflow", globs: []string{"**/.github", "**/.github/**"}, want: []string{"src/.github/workflows/ci.yml"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := search(Request{Pattern: "hello_", Globs: tc.globs, SearchPaths: tc.paths})
			if !result.Complete || result.Truncated || len(result.Matches) != len(tc.want) {
				t.Fatalf("unsafe, incomplete or overrestricted search: %+v (want %v)", result, tc.want)
			}
			want := make(map[string]bool, len(tc.want))
			for _, path := range tc.want {
				want[path] = true
			}
			for _, match := range result.Matches {
				if !want[match.File] || !strings.HasPrefix(match.Text, "hello_") {
					t.Fatalf("unexpected match from Git metadata or wrong source: %+v", match)
				}
				delete(want, match.File)
			}
			if len(want) != 0 {
				t.Fatalf("ordinary source paths were lost: %v", want)
			}
		})
	}
	// An explicit search path must not bypass the same Git metadata policy.
	for _, path := range []string{".git/config", "src/nested/.git/config", "src/worktree/.git"} {
		blocked := server.workerWorkspaceFile(t.Context(), Request{
			Action: "workspace_text_search", Workspace: repo, Pattern: "hello_", SearchPaths: []string{path},
		})
		if blocked.OK || blocked.ErrorCode != "invalid_text_search" {
			t.Fatalf("explicit Git metadata path %q accepted: %+v", path, blocked)
		}
	}
	invalidTimeout := server.workerWorkspaceFile(t.Context(), Request{Action: "workspace_text_search", Workspace: repo, Pattern: "hello_", TimeoutMS: int64(maxWorkspaceSearchTimeout/time.Millisecond) + 1})
	if invalidTimeout.OK || invalidTimeout.ErrorCode != "invalid_text_search" {
		t.Fatalf("excessive timeout accepted: %+v", invalidTimeout)
	}
	empty := search(Request{Pattern: "never_present_XXXXXXXXX"})
	if !empty.Complete || len(empty.Matches) != 0 || empty.ExitCode == nil || *empty.ExitCode != 1 {
		t.Fatalf("no-match should be complete: %+v", empty)
	}
	// JSON events for a giant matched source line are bounded while streaming;
	// the scanner must report a partial result, not buffer the full line.
	huge := filepath.Join(repo, "src", "huge.txt")
	if err := os.WriteFile(huge, []byte("giant_marker_"+strings.Repeat("a", maxWorkspaceSearchLineBytes)), 0644); err != nil {
		t.Fatal(err)
	}
	oversized := search(Request{Pattern: "giant_marker_"})
	if oversized.Complete || !oversized.Truncated || oversized.TruncationReason != "engine_event_too_large" {
		t.Fatalf("giant event unbounded or mislabeled: %+v", oversized)
	}
	// A malicious FIFO in the tree must not block bounded text search.
	if err := os.Remove(huge); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(repo, "src", "blocked.fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	noPipe := search(Request{Pattern: "nonexistent_pipe_marker"})
	if !noPipe.Complete || noPipe.TimedOut {
		t.Fatalf("search blocked by nonregular file: %+v", noPipe)
	}
	invalid := server.workerWorkspaceFile(t.Context(), Request{Action: "workspace_text_search", Workspace: repo, Pattern: "["})
	if invalid.OK || invalid.ErrorCode != "search_engine_error" || invalid.ExitCode != 2 || !strings.Contains(invalid.Error, "unclosed character class") {
		t.Fatalf("invalid regex lost native cause or exit: %+v", invalid)
	}
	// A native parse diagnostic can echo a valid-sized pattern twice.
	// The final cause must survive the presentation budget, including at
	// the maximum supported pattern size.
	for _, size := range []int{6001, maxWorkspaceSearchPattern} {
		long := server.workerWorkspaceFile(t.Context(), Request{
			Action: "workspace_text_search", Workspace: repo,
			Pattern: strings.Repeat("a", size-1) + "[",
		})
		var report WorkspaceSearchResult
		if long.OK || long.ExitCode != 2 || json.Unmarshal([]byte(long.Output), &report) != nil ||
			report.Complete || report.ProcessStarted == nil || !*report.ProcessStarted ||
			report.ExitCode == nil || *report.ExitCode != 2 || !report.NativeStderrTruncated ||
			report.NativeStderrBytes <= workspaceHelperDiagnosticBytes ||
			len(report.NativeStderr) > workspaceHelperDiagnosticBytes ||
			!strings.Contains(report.NativeStderr, "unclosed character class") {
			t.Fatalf("long regex diagnostic lost native evidence: size=%d exit=%d code=%s report_len=%d cause=%q", size, long.ExitCode, long.ErrorCode, len(report.NativeStderr), report.NativeStderr)
		}
	}
	// Synthetic credential marker in an echoed query exercises the actual
	// native stderr path, not just a standalone redaction helper.
	const sentinel = "synthetic-audit-only-value"
	secretPattern := server.workerWorkspaceFile(t.Context(), Request{
		Action: "workspace_text_search", Workspace: repo,
		Pattern: "token=" + sentinel + ";" + strings.Repeat("a", 6000) + "[",
	})
	if secretPattern.OK || secretPattern.ExitCode != 2 ||
		strings.Contains(secretPattern.Output, sentinel) || strings.Contains(secretPattern.Error, sentinel) ||
		!strings.Contains(secretPattern.Output, "unclosed character class") ||
		!strings.Contains(secretPattern.Output, "[REDACTED]") {
		t.Fatal("native echoed pattern lost its cause or exposed a synthetic credential")
	}
	missing := server.workerWorkspaceFile(t.Context(), Request{Action: "workspace_text_search", Workspace: repo, Pattern: "hello_", SearchPaths: []string{"src/missing-file.txt"}})
	if missing.OK || missing.ExitCode != 2 || !strings.Contains(missing.Error, "missing-file.txt") {
		t.Fatalf("native path failure lost: %+v", missing)
	}
	for _, tc := range []struct {
		name  string
		limit int
		want  int
	}{
		{"below_limit", 10, 2}, {"exact_limit", 2, 2}, {"above_limit", 1, 1},
	} {
		t.Run("mixed_native_failure/"+tc.name, func(t *testing.T) {
			got := server.workerWorkspaceFile(t.Context(), Request{
				Action: "workspace_text_search", Workspace: repo, Pattern: "hello_", SearchLimit: tc.limit,
				SearchPaths: []string{"src/missing-file.txt", "src/one.go", "src/two.go"},
			})
			var report WorkspaceSearchResult
			if err := json.Unmarshal([]byte(got.Output), &report); err != nil {
				t.Fatalf("mixed result lost report: %v; %s", err, got.Error)
			}
			if report.Complete || !report.Truncated || len(report.Matches) != tc.want ||
				report.ProcessStarted == nil || !*report.ProcessStarted ||
				report.ExitCode == nil || *report.ExitCode != got.ExitCode || report.Signal != got.Signal {
				t.Fatalf("mixed result lost match prefix or native identity: %+v", report)
			}
			for _, match := range report.Matches {
				if match.File != "src/one.go" && match.File != "src/two.go" {
					t.Fatalf("invalid mixed match: %+v", match)
				}
			}
			if tc.limit >= 2 || got.ExitCode == 2 {
				if got.OK || got.ExitCode != 2 || report.ErrorCode != "search_engine_error" ||
					!strings.Contains(report.NativeStderr, "missing-file.txt") {
					t.Fatalf("observed native failure was concealed: %+v", report)
				}
			}
			if tc.limit == 1 {
				if report.TruncationReason != "result_limit" {
					t.Fatalf("missing actual count boundary: %+v", report)
				}
				// The missing-path diagnostic may race with cancellation. Only
				// assert the evidence actually seen, never invent exit 2 or a
				// failure on an unvisited path.
				if report.NativeStderrBytes > 0 && !strings.Contains(report.NativeStderr, "missing-file.txt") {
					t.Fatalf("observed stderr lost at intentional stop: %+v", report)
				}
				if got.ExitCode == -1 && got.Signal == 0 {
					t.Fatal("canceled native process lost signal evidence")
				}
			}
		})
	}

	// Many JSON-escaped bytes make the actual response much larger than
	// the match's raw source length. Keep a valid bounded partial report.
	escaped := filepath.Join(repo, "src", "escaped.txt")
	if err := os.WriteFile(escaped, []byte(strings.Repeat(strings.Repeat("<", 8000)+"\n", 100)), 0644); err != nil {
		t.Fatal(err)
	}
	escapedResult := search(Request{Pattern: "<+", SearchPaths: []string{"src/escaped.txt"}, SearchLimit: 100})
	if escapedResult.Complete || !escapedResult.Truncated || escapedResult.TruncationReason != "output_limit" || len(escapedResult.Matches) == 0 || len(escapedResult.Matches) >= 100 {
		t.Fatalf("escaped output did not produce a bounded partial report: matches=%d complete=%t reason=%s", len(escapedResult.Matches), escapedResult.Complete, escapedResult.TruncationReason)
	}
	// This test's job store is task-owned and has no running systemd units.
	// Reuse the repository's PID1 inventory fixture for the retention checks
	// only, so an unrelated live host Job cannot contaminate this isolated
	// storage view. The actual trusted rg, Landlock helper, reservation,
	// disk writes and offset reader remain real.
	mockActiveUnits(t)
	// Direct client search retains the report under the already-held worker
	// slot; internal source-analysis calls never allocate that artifact.
	client := server.clientWorkspaceFile(t.Context(), Request{Action: "workspace_text_search", Workspace: repo, Pattern: "<+", SearchPaths: []string{"src/escaped.txt"}, SearchLimit: 100})
	if !client.OK || client.JobID == "" || client.OutputRecoveryError != "" {
		t.Fatalf("client search retention failed: ok=%t id=%s error=%s", client.OK, client.JobID, client.OutputRecoveryError)
	}
	checkArtifact := func(client Response) {
		t.Helper()
		if client.JobID == "" || client.OutputRecoveryError != "" {
			t.Fatalf("search artifact not retained: id=%q error=%q", client.JobID, client.OutputRecoveryError)
		}
		var restored strings.Builder
		for offset := int64(0); ; {
			page := server.jobOutputBounded(Request{JobID: client.JobID, Offset: offset, Limit: 32768})
			if !page.OK || page.EOF == nil || page.NextOffset == nil || page.RetentionTruncated {
				t.Fatalf("search artifact page lost: %+v", page)
			}
			restored.WriteString(page.Output)
			if *page.EOF {
				break
			}
			if *page.NextOffset <= offset {
				t.Fatal("search artifact stalled")
			}
			offset = *page.NextOffset
		}
		if restored.String() != client.Output {
			t.Fatal("retained search report differs from the original")
		}
	}
	checkArtifact(client)

	// Native error with a report that cannot fit the text fallback must
	// retain exactly the same valid match and diagnostic, without replay.
	if err := os.WriteFile(filepath.Join(repo, "src", "mixed-large.txt"), []byte(strings.Repeat("<", 8000)+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	failed := server.clientWorkspaceFile(t.Context(), Request{
		Action: "workspace_text_search", Workspace: repo, Pattern: "<+", SearchLimit: 2,
		SearchPaths: []string{"src/missing-file.txt", "src/mixed-large.txt"},
	})
	var failedReport WorkspaceSearchResult
	if failed.OK || failed.ExitCode != 2 || json.Unmarshal([]byte(failed.Output), &failedReport) != nil ||
		len(failedReport.Matches) != 1 || failedReport.Complete ||
		!strings.Contains(failedReport.NativeStderr, "missing-file.txt") {
		t.Fatalf("large mixed failure lost report: ok=%t exit=%d code=%s", failed.OK, failed.ExitCode, failed.ErrorCode)
	}
	checkArtifact(failed)
	blockedAudit := filepath.Join(t.TempDir(), "blocked-parent")
	if err := os.WriteFile(blockedAudit, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	server.audit = audit.New(filepath.Join(blockedAudit, "audit.jsonl"))
	degraded := server.clientWorkspaceFile(t.Context(), Request{Action: "workspace_text_search", Workspace: repo, Pattern: "hello_", SearchPaths: []string{"src/one.go"}, RequestID: "req-fixture-search"})
	var diagnostic WorkspaceSearchResult
	if !degraded.OK || json.Unmarshal([]byte(degraded.Output), &diagnostic) != nil || !diagnostic.AuditDegraded ||
		!strings.Contains(diagnostic.AuditError, "read succeeded") || diagnostic.RequestID != "req-fixture-search" || len(diagnostic.Matches) != 1 {
		t.Fatalf("read-only search concealed audit outcome or lost result: %+v / %+v", degraded, diagnostic)
	}

}
