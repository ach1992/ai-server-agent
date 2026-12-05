package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/config"
)

func repositoryTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	return &Server{
		cfg: config.Config{
			WorkspaceDir: root,
		},
		workerUID: uint32(os.Geteuid()),
		workerGID: uint32(os.Getegid()),
		runs:      newRunLimiterWith(2, 1),
	}, root
}

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Repository Test",
		"GIT_AUTHOR_EMAIL=repository-test@example.invalid",
		"GIT_COMMITTER_NAME=Repository Test",
		"GIT_COMMITTER_EMAIL=repository-test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func initFixtureRepo(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, path, "init")
	fixtureGit(t, path, "branch", "-M", "main")
	if err := os.WriteFile(filepath.Join(path, "tracked.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, path, "add", "tracked.txt")
	fixtureGit(t, path, "commit", "-m", "base")
	return fixtureGit(t, path, "rev-parse", "HEAD")
}

func hasOperation(ops []string, want string) bool {
	for _, op := range ops {
		if op == want {
			return true
		}
	}
	return false
}

func TestRepositoryInspectIdentityDirtyDetachedAndSanitizedRemote(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "arbitrary-directory-name")
	head := initFixtureRepo(t, repo)
	fixtureGit(t, repo, "remote", "add", "origin", "https://user:secret@example.com/acme/project.git?token=secret")

	state, code, err := s.inspectRepository(context.Background(), repo, false)
	if err != nil {
		t.Fatalf("inspect clean repo: code=%s err=%v", code, err)
	}
	if state.Head != head || state.Branch != "main" || state.Detached || state.Dirty {
		t.Fatalf("unexpected clean identity: %+v", state)
	}
	if len(state.Remotes) != 1 || state.Remotes[0].Identity != "example.com/acme/project" {
		t.Fatalf("unexpected remote identity: %+v", state.Remotes)
	}
	if strings.Contains(state.Remotes[0].URL, "secret") || strings.Contains(state.Remotes[0].URL, "user:") || strings.Contains(state.Remotes[0].URL, "token=") {
		t.Fatalf("remote URL leaked credentials/query: %q", state.Remotes[0].URL)
	}

	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("unstaged\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "staged.txt"), []byte("staged\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repo, "add", "staged.txt")
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("untracked\n"), 0644); err != nil {
		t.Fatal(err)
	}
	state, code, err = s.inspectRepository(context.Background(), repo, false)
	if err != nil {
		t.Fatalf("inspect dirty repo: code=%s err=%v", code, err)
	}
	if !state.Dirty || state.Staged == 0 || state.Unstaged == 0 || state.Untracked == 0 {
		t.Fatalf("dirty state not fully surfaced: %+v", state)
	}

	fixtureGit(t, repo, "reset", "--hard", "HEAD")
	_ = os.Remove(filepath.Join(repo, "untracked.txt"))
	fixtureGit(t, repo, "checkout", "--detach")
	state, code, err = s.inspectRepository(context.Background(), repo, false)
	if err != nil {
		t.Fatalf("inspect detached repo: code=%s err=%v", code, err)
	}
	if !state.Detached || state.Branch != "" || state.Head != head {
		t.Fatalf("detached state not surfaced: %+v", state)
	}
}

func TestRepositoryInspectConflictAndDivergence(t *testing.T) {
	s, root := repositoryTestServer(t)
	remote := filepath.Join(root, "remote.git")
	fixtureGit(t, root, "init", "--bare", remote)
	repo := filepath.Join(root, "repo")
	initFixtureRepo(t, repo)
	fixtureGit(t, repo, "remote", "add", "origin", remote)
	fixtureGit(t, repo, "push", "-u", "origin", "main")

	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("local\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repo, "commit", "-am", "local")

	other := filepath.Join(root, "other")
	fixtureGit(t, root, "clone", remote, other)
	fixtureGit(t, other, "checkout", "main")
	if err := os.WriteFile(filepath.Join(other, "remote.txt"), []byte("remote\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, other, "add", "remote.txt")
	fixtureGit(t, other, "commit", "-m", "remote")
	fixtureGit(t, other, "push", "origin", "main")
	fixtureGit(t, repo, "fetch", "origin")

	state, code, err := s.inspectRepository(context.Background(), repo, false)
	if err != nil {
		t.Fatalf("inspect divergence: code=%s err=%v", code, err)
	}
	if state.Ahead != 1 || state.Behind != 1 {
		t.Fatalf("expected 1/1 divergence, got ahead=%d behind=%d", state.Ahead, state.Behind)
	}

	conflictRepo := filepath.Join(root, "conflict")
	initFixtureRepo(t, conflictRepo)
	fixtureGit(t, conflictRepo, "checkout", "-b", "side")
	if err := os.WriteFile(filepath.Join(conflictRepo, "tracked.txt"), []byte("side\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, conflictRepo, "commit", "-am", "side")
	fixtureGit(t, conflictRepo, "checkout", "main")
	if err := os.WriteFile(filepath.Join(conflictRepo, "tracked.txt"), []byte("main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, conflictRepo, "commit", "-am", "main")
	cmd := exec.Command("git", "merge", "side")
	cmd.Dir = conflictRepo
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Repository Test",
		"GIT_AUTHOR_EMAIL=repository-test@example.invalid",
		"GIT_COMMITTER_NAME=Repository Test",
		"GIT_COMMITTER_EMAIL=repository-test@example.invalid",
	)
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected merge conflict, got success: %s", out)
	}
	state, code, err = s.inspectRepository(context.Background(), conflictRepo, false)
	if err != nil {
		t.Fatalf("inspect conflict: code=%s err=%v", code, err)
	}
	if state.Conflicts == 0 || !hasOperation(state.Operations, "merge") {
		t.Fatalf("conflict/in-progress operation not surfaced: %+v", state)
	}
}

func TestRepositoryDiscoverFiltersIdentityAndDeduplicatesWorktrees(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "z-unexpected-main")
	initFixtureRepo(t, repo)
	fixtureGit(t, repo, "remote", "add", "origin", "https://github.com/Acme/Project.git")
	head := fixtureGit(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(root, "a-task-copy")
	fixtureGit(t, repo, "worktree", "add", "-b", "task", wt, head)

	resp := s.repositoryDiscoverContext(context.Background(), Request{RemoteIdentity: "github.com/Acme/Project"})
	if !resp.OK {
		t.Fatalf("discover failed: %+v", resp)
	}
	if len(resp.Repositories) != 1 {
		t.Fatalf("expected one deduplicated repository, got %d: %+v", len(resp.Repositories), resp.Repositories)
	}
	if resp.Repositories[0].Root != repo || resp.Repositories[0].LinkedWorktree {
		t.Fatalf("discovery did not canonicalize to main worktree: %+v", resp.Repositories[0])
	}
	if len(resp.Repositories[0].Worktrees) != 2 {
		t.Fatalf("expected both worktrees in identity, got %+v", resp.Repositories[0].Worktrees)
	}
}

func TestRepositoryDiscoverIncludesWorkspaceRootRepository(t *testing.T) {
	s, root := repositoryTestServer(t)
	head := initFixtureRepo(t, root)
	resp := s.repositoryDiscoverContext(context.Background(), Request{})
	if !resp.OK || len(resp.Repositories) != 1 {
		t.Fatalf("workspace-root repository not discovered: %+v", resp)
	}
	if resp.Repositories[0].Root != root || resp.Repositories[0].Head != head {
		t.Fatalf("unexpected workspace-root identity: %+v", resp.Repositories[0])
	}
}

func TestWorktreeCreateIsOptimisticAndIdempotent(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	target := filepath.Join(root, "task-worktree")
	req := Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	}
	resp := s.worktreeCreateContext(context.Background(), req)
	if !resp.OK || resp.Status != "created" || resp.Repository == nil || resp.Repository.Branch != "task" {
		t.Fatalf("create failed: %+v", resp)
	}
	replay := s.worktreeCreateContext(context.Background(), req)
	if !replay.OK || replay.Status != "already_exists" || !replay.IdempotentReplay {
		t.Fatalf("idempotent replay not recognized: %+v", replay)
	}

	second := req
	second.WorktreePath = filepath.Join(root, "second")
	resp = s.worktreeCreateContext(context.Background(), second)
	if resp.ErrorCode != "branch_in_use" {
		t.Fatalf("expected branch_in_use, got %+v", resp)
	}

	fixtureGit(t, repo, "checkout", "main")
	if err := os.WriteFile(filepath.Join(repo, "next.txt"), []byte("next\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repo, "add", "next.txt")
	fixtureGit(t, repo, "commit", "-m", "advance")
	stale := Request{
		RepositoryPath: repo,
		WorktreePath:   filepath.Join(root, "stale"),
		Branch:         "stale-task",
		StartRef:       "main",
		ExpectedSHA:    head,
	}
	resp = s.worktreeCreateContext(context.Background(), stale)
	if resp.ErrorCode != "start_sha_mismatch" || !resp.Retryable {
		t.Fatalf("expected stale start precondition, got %+v", resp)
	}
}

func TestWorktreeRemovePreservesDirtyStateAndRequiresDurability(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	fixtureGit(t, repo, "remote", "add", "origin", "https://example.com/acme/project.git")
	target := filepath.Join(root, "task")
	create := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	})
	if !create.OK {
		t.Fatalf("create: %+v", create)
	}
	fixtureGit(t, target, "config", "branch.task.remote", "origin")
	fixtureGit(t, target, "config", "branch.task.merge", "refs/heads/task")

	if err := os.WriteFile(filepath.Join(target, "untracked.txt"), []byte("keep me\n"), 0644); err != nil {
		t.Fatal(err)
	}
	resp := s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		ExpectedSHA:    head,
		Disposable:     true,
	})
	if resp.ErrorCode != "dirty_worktree" {
		t.Fatalf("dirty worktree was not protected: %+v", resp)
	}
	if _, err := os.Stat(filepath.Join(target, "untracked.txt")); err != nil {
		t.Fatalf("dirty state was lost: %v", err)
	}
	_ = os.Remove(filepath.Join(target, "untracked.txt"))

	s.workspaceHooks = &workspaceTestHooks{remoteHead: func(remoteURL, remoteRef string) (string, bool, error) {
		if remoteRef != "refs/heads/task" {
			t.Fatalf("unexpected remote ref %q", remoteRef)
		}
		return strings.Repeat("f", 40), true, nil
	}}
	resp = s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		ExpectedSHA:    head,
	})
	if resp.ErrorCode != "remote_head_mismatch" || !resp.Retryable {
		t.Fatalf("remote mismatch did not fail safe: %+v", resp)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("worktree removed despite remote mismatch: %v", err)
	}

	s.workspaceHooks.remoteHead = func(remoteURL, remoteRef string) (string, bool, error) {
		return head, true, nil
	}
	resp = s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		ExpectedSHA:    head,
	})
	if !resp.OK || resp.Status != "removed" {
		t.Fatalf("durable removal failed: %+v", resp)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree path still exists: %v", err)
	}
	if got := fixtureGit(t, repo, "rev-parse", "refs/heads/task"); got != head {
		t.Fatalf("worktree removal deleted/changed branch: %s", got)
	}
	replay := s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		ExpectedSHA:    head,
	})
	if !replay.OK || replay.Status != "already_absent" || !replay.IdempotentReplay {
		t.Fatalf("remove replay not idempotent: %+v", replay)
	}
}

func TestWorktreeRemoveRejectsConcurrentIdentityChange(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	target := filepath.Join(root, "task")
	create := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	})
	if !create.OK {
		t.Fatalf("create: %+v", create)
	}
	s.workspaceHooks = &workspaceTestHooks{beforeWorktreeRemove: func() {
		if err := os.WriteFile(filepath.Join(target, "raced.txt"), []byte("new durable candidate\n"), 0644); err != nil {
			t.Fatal(err)
		}
		fixtureGit(t, target, "add", "raced.txt")
		fixtureGit(t, target, "commit", "-m", "concurrent")
	}}
	resp := s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		ExpectedSHA:    head,
		Disposable:     true,
	})
	if resp.ErrorCode != "repository_changed" || !resp.Retryable {
		t.Fatalf("concurrent HEAD movement was not rejected: %+v", resp)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("worktree was removed after stale identity: %v", err)
	}
	if got := fixtureGit(t, target, "rev-parse", "HEAD"); got == head {
		t.Fatal("concurrency fixture did not move HEAD")
	}
}

func TestWorktreeRemoveRefusesMainAndUnprovenRemote(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)

	resp := s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   repo,
		ExpectedSHA:    head,
		Disposable:     true,
	})
	if resp.ErrorCode != "main_worktree_protected" {
		t.Fatalf("main worktree removal was not blocked: %+v", resp)
	}

	target := filepath.Join(root, "task")
	create := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	})
	if !create.OK {
		t.Fatalf("create: %+v", create)
	}
	resp = s.worktreeRemoveContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		ExpectedSHA:    head,
	})
	if resp.ErrorCode != "durability_not_proven" {
		t.Fatalf("missing remote durability was not blocked: %+v", resp)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("worktree removed without durability proof: %v", err)
	}
}

func TestFreshCloneRecoveryCreatesTaskWorktreeFromRemoteBranch(t *testing.T) {
	s, root := repositoryTestServer(t)
	remote := filepath.Join(root, "durable.git")
	fixtureGit(t, root, "init", "--bare", remote)
	source := filepath.Join(root, "source")
	mainHead := initFixtureRepo(t, source)
	fixtureGit(t, source, "remote", "add", "origin", remote)
	fixtureGit(t, source, "push", "-u", "origin", "main")
	fixtureGit(t, source, "checkout", "-b", "issue-123")
	if err := os.WriteFile(filepath.Join(source, "task.txt"), []byte("durable task\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, source, "add", "task.txt")
	fixtureGit(t, source, "commit", "-m", "task")
	taskHead := fixtureGit(t, source, "rev-parse", "HEAD")
	fixtureGit(t, source, "push", "-u", "origin", "issue-123")
	if taskHead == mainHead {
		t.Fatal("task branch did not advance")
	}

	fresh := filepath.Join(root, "fresh-unrelated-name")
	fixtureGit(t, root, "clone", remote, fresh)
	fixtureGit(t, fresh, "checkout", "main")
	resp := s.repositoryDiscoverContext(context.Background(), Request{})
	if !resp.OK {
		t.Fatalf("discover fresh clone: %+v", resp)
	}
	found := false
	for _, state := range resp.Repositories {
		if state.Root == fresh {
			found = true
		}
	}
	if !found {
		t.Fatalf("fresh clone was not discoverable: %+v", resp.Repositories)
	}

	target := filepath.Join(root, "recovered-task")
	create := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: fresh,
		WorktreePath:   target,
		Branch:         "issue-123",
		StartRef:       "origin/issue-123",
		ExpectedSHA:    taskHead,
	})
	if !create.OK || create.Repository == nil || create.Repository.Head != taskHead {
		t.Fatalf("fresh-server task recovery failed: %+v", create)
	}
}

func TestRepositoryInspectReconcilesExplicitPushTarget(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	fixtureGit(t, repo, "remote", "add", "origin", "https://example.com/acme/project.git")
	s.workspaceHooks = &workspaceTestHooks{remoteHead: func(remoteURL, remoteRef string) (string, bool, error) {
		if remoteRef != "refs/heads/pushed-branch" {
			t.Fatalf("unexpected remote ref %q", remoteRef)
		}
		return head, true, nil
	}}
	resp := s.repositoryInspectContext(context.Background(), Request{
		RepositoryPath: repo,
		VerifyRemote:   true,
		RemoteName:     "origin",
		RemoteBranch:   "pushed-branch",
	})
	if !resp.OK || resp.Repository == nil {
		t.Fatalf("explicit push reconciliation failed: %+v", resp)
	}
	proof := resp.Repository.RemoteVerification
	if !proof.Attempted || !proof.Succeeded || !proof.Exists || !proof.MatchesHead || proof.Head != head || proof.Branch != "pushed-branch" {
		t.Fatalf("unexpected explicit remote proof: %+v", proof)
	}
}

func TestRemoteVerificationFailureIsExplicit(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	fixtureGit(t, repo, "remote", "add", "origin", "https://example.com/acme/project.git")
	fixtureGit(t, repo, "config", "branch.main.remote", "origin")
	fixtureGit(t, repo, "config", "branch.main.merge", "refs/heads/main")
	s.workspaceHooks = &workspaceTestHooks{remoteHead: func(remoteURL, remoteRef string) (string, bool, error) {
		return "", false, errors.New("ambiguous remote outcome")
	}}
	state, code, err := s.inspectRepository(context.Background(), repo, true)
	if err != nil {
		t.Fatalf("local inspection should survive remote verification failure: code=%s err=%v", code, err)
	}
	if !state.RemoteVerification.Attempted || state.RemoteVerification.Succeeded || state.RemoteVerification.ErrorCode != "remote_verification_failed" {
		t.Fatalf("remote failure not explicit: %+v", state.RemoteVerification)
	}
	if state.Head != head {
		t.Fatalf("local identity changed: %s", state.Head)
	}
}

func TestRepositoryProtocolExpectedSHAIsFullLength(t *testing.T) {
	if fullCommitSHA.MatchString(strings.Repeat("a", 39)) || !fullCommitSHA.MatchString(strings.Repeat("a", 40)) {
		t.Fatal("full commit SHA validation is not exact")
	}
}

func TestRepositoryStructuredGitDisablesHooksAndFSMonitor(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	marker := filepath.Join(root, "hook-ran")
	monitor := filepath.Join(root, "fsmonitor-ran")
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nprintf hook > "+marker+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	monitorScript := filepath.Join(root, "monitor.sh")
	if err := os.WriteFile(monitorScript, []byte("#!/bin/sh\nprintf monitor > "+monitor+"\nprintf '0\n'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repo, "config", "core.fsmonitor", monitorScript)

	state, code, err := s.inspectRepository(context.Background(), repo, false)
	if err != nil {
		t.Fatalf("inspect with hostile hooks configured: code=%s err=%v", code, err)
	}
	if state.Head != head {
		t.Fatalf("unexpected head: %s", state.Head)
	}
	target := filepath.Join(root, "task")
	resp := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	})
	if !resp.OK {
		t.Fatalf("structured worktree create failed: %+v", resp)
	}
	for _, path := range []string{marker, monitor} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("structured Git executed repository-owned hook/fsmonitor %s: %v", path, err)
		}
	}
}

func TestWorktreeCreateRefusesRepositoryCheckoutFiltersWithoutExecutingThem(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	initFixtureRepo(t, repo)
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repo, "add", ".gitattributes")
	fixtureGit(t, repo, "commit", "-m", "declare filter")
	head := fixtureGit(t, repo, "rev-parse", "HEAD")
	marker := filepath.Join(root, "filter-ran")
	fixtureGit(t, repo, "config", "filter.evil.smudge", "sh -c 'printf ran > "+marker+"; cat'")
	fixtureGit(t, repo, "config", "filter.evil.clean", "cat")
	fixtureGit(t, repo, "config", "filter.evil.required", "true")

	target := filepath.Join(root, "task")
	resp := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   target,
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	})
	if resp.ErrorCode != "checkout_filter_unsupported" {
		t.Fatalf("expected checkout_filter_unsupported, got %+v", resp)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("structured preflight executed repository filter: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree was partially created after refusing filter: %v", err)
	}
}

func TestRepositoryRejectsGitMetadataOutsideWorkspace(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	outside := t.TempDir()
	separate := filepath.Join(outside, "gitdir")
	if err := os.MkdirAll(repo, 0755); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, root, "init", "--separate-git-dir", separate, repo)
	fixtureGit(t, repo, "config", "user.name", "Repository Test")
	fixtureGit(t, repo, "config", "user.email", "repository-test@example.invalid")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, repo, "add", "tracked.txt")
	fixtureGit(t, repo, "commit", "-m", "base")

	if _, code, err := s.inspectRepository(context.Background(), repo, false); err == nil || code != "invalid_repository_path" {
		t.Fatalf("external Git metadata was accepted: code=%s err=%v", code, err)
	}
}

func TestRepositoryPathsCannotEscapeWorkspace(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo")
	head := initFixtureRepo(t, repo)
	outside := t.TempDir()

	if _, code, err := s.inspectRepository(context.Background(), outside, false); err == nil || code != "invalid_repository_path" {
		t.Fatalf("outside repository path accepted: code=%s err=%v", code, err)
	}
	resp := s.worktreeCreateContext(context.Background(), Request{
		RepositoryPath: repo,
		WorktreePath:   filepath.Join(outside, "task"),
		Branch:         "task",
		StartRef:       "main",
		ExpectedSHA:    head,
	})
	if resp.ErrorCode != "invalid_worktree_path" {
		t.Fatalf("outside worktree path accepted: %+v", resp)
	}
}

func TestRepositoryMutationAuditIncludesServerDerivedPrincipal(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "repo-audit")
	head := initFixtureRepo(t, repo)
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	s.audit = audit.New(auditPath)
	req := Request{
		RepositoryPath: repo,
		WorktreePath:   filepath.Join(root, "task-worktree-audit"),
		Branch:         "audit-task",
		StartRef:       "main",
		ExpectedSHA:    head,
		RequestID:      "req-repository-audit",
		PrincipalID:    "direct-secondary",
		PrincipalClass: "direct",
		PrincipalName:  "direct/secondary",
	}
	resp := s.worktreeCreateContext(context.Background(), req)
	if !resp.OK {
		t.Fatalf("audited worktree creation failed: %+v", resp)
	}
	b, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"phase":"start"`,
		`"phase":"complete"`,
		`"action":"worktree_create"`,
		`"request_id":"req-repository-audit"`,
		`"principal_id":"direct-secondary"`,
		`"principal_class":"direct"`,
		`"principal_name":"direct/secondary"`,
	} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("repository mutation audit missing %s: %s", want, b)
		}
	}
	if strings.Contains(string(b), req.WorktreePath) || strings.Contains(string(b), req.Branch) {
		t.Fatalf("raw repository mutation identity leaked instead of keyed fingerprint: %s", b)
	}
}

func TestRepositoryDiscoveryPagedDeepAndScoped(t *testing.T) {
	s, root := repositoryTestServer(t)
	repos := []string{"a/x", "a-", "deep/one/two/three/four/five/six/repo", "z"}
	for _, p := range repos {
		initFixtureRepo(t, filepath.Join(root, p))
	}
	initFixtureRepo(t, filepath.Join(root, ".hidden", "repo"))
	initFixtureRepo(t, filepath.Join(root, "a/x", "nested"))
	var paths []string
	req := Request{Limit: 1}
	for i := 0; i < 10; i++ {
		resp := s.repositoryDiscoverContext(context.Background(), req)
		if !resp.OK || len(resp.RepositoryErrors) != 0 {
			t.Fatalf("page %d: %+v", i, resp)
		}
		for _, r := range resp.Repositories {
			rel, _ := filepath.Rel(root, r.Root)
			paths = append(paths, rel)
		}
		if resp.RepositoryNextAfter == nil {
			break
		}
		if !resp.DiscoveryTruncated || *resp.RepositoryNextAfter == req.RepositoryAfter {
			t.Fatalf("no continuation progress: %+v", resp)
		}
		req.RepositoryAfter = *resp.RepositoryNextAfter
	}
	if strings.Join(paths, ",") != strings.Join(repos, ",") {
		t.Fatalf("ordered discovery: %v; want %v", paths, repos)
	}
	for _, path := range []string{".hidden", "a/x/nested"} {
		resp := s.repositoryDiscoverContext(context.Background(), Request{RepositoryPath: path})
		if !resp.OK || len(resp.Repositories) != 1 {
			t.Fatalf("scope %s: %+v", path, resp)
		}
	}
	for _, req := range []Request{{RepositoryPath: ".."}, {RepositoryAfter: discoveryCursor(root, "", "../outside")}, {RepositoryAfter: "%bad"}, {RepositoryAfter: discoveryCursor(root, "wrong-filter", "a/x")}, {RepositoryPath: "a", RepositoryAfter: discoveryCursor(root, "", "a/x")}, {Limit: -1}} {
		if resp := s.repositoryDiscoverContext(context.Background(), req); resp.OK {
			t.Fatalf("accepted invalid scope/cursor: %+v", req)
		}
	}
}

func TestRepositoryDiscoveryContinuesPastOldMarkerLimit(t *testing.T) {
	s, root := repositoryTestServer(t)
	for i := 0; i < 130; i++ {
		if err := os.MkdirAll(filepath.Join(root, fmt.Sprintf("invalid-%03d", i), ".git"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	want := filepath.Join(root, "z-valid")
	initFixtureRepo(t, want)
	req := Request{}
	errorsSeen, found := 0, false
	for i := 0; i < 10; i++ {
		resp := s.repositoryDiscoverContext(context.Background(), req)
		if !resp.OK {
			t.Fatalf("page: %+v", resp)
		}
		errorsSeen += len(resp.RepositoryErrors)
		if len(resp.RepositoryErrors) > 0 && !resp.DiscoveryTruncated {
			t.Fatal("errors concealed partial coverage")
		}
		for _, r := range resp.Repositories {
			if r.Root == want {
				found = true
			}
		}
		if resp.RepositoryNextAfter == nil {
			break
		}
		if *resp.RepositoryNextAfter == req.RepositoryAfter {
			t.Fatal("cursor failed to advance")
		}
		req.RepositoryAfter = *resp.RepositoryNextAfter
	}
	if errorsSeen != 130 || !found {
		t.Fatalf("errors=%d found=%t", errorsSeen, found)
	}
}

func TestRepositoryDiscoveryCancelledDoesNotClaimComplete(t *testing.T) {
	s, root := repositoryTestServer(t)
	initFixtureRepo(t, filepath.Join(root, "repo"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resp := s.repositoryDiscoverContext(ctx, Request{})
	if resp.OK && !resp.DiscoveryTruncated {
		t.Fatalf("cancelled scan claimed completeness: %+v", resp)
	}
}

func TestRepositoryDiscoveryOversizedRecordRecovery(t *testing.T) {
	s, root := repositoryTestServer(t)
	s.cfg.StateDir = t.TempDir()
	if err := os.Mkdir(filepath.Join(s.cfg.StateDir, "jobs"), 0711); err != nil {
		t.Fatal(err)
	}
	mockActiveUnits(t)
	rt := config.DefaultRuntimeSettings()
	rt.TextFallbackBytes = 4096
	s.cfg.Runtime = &rt
	first, last := filepath.Join(root, "a-large"), filepath.Join(root, "z-small")
	head := initFixtureRepo(t, first)
	initFixtureRepo(t, last)
	for i := 0; i < 40; i++ {
		fixtureGit(t, first, "remote", "add", fmt.Sprintf("remote-%02d", i), fmt.Sprintf("https://example.invalid/organization/%s-%02d.git", strings.Repeat("project-", 12), i))
	}
	r := s.repositoryDiscoverContext(context.Background(), Request{Limit: 1})
	wire, _ := json.Marshal(r)
	if !r.OK || r.JobID == "" || len(wire) > 4096 || r.RepositoryNextAfter != nil || r.Delivery == nil || !r.Truncated {
		t.Fatalf("no bounded retained page: %+v", r)
	}
	var page Response
	if err := json.Unmarshal(recoverLocalMCPJSON(t, s, r), &page); err != nil || len(page.Repositories) != 1 || page.Repositories[0].Root != first || page.Repositories[0].Head != head || len(page.Repositories[0].Remotes) != 40 || page.RepositoryNextAfter == nil || page.RepositoryScanRoot != root {
		t.Fatalf("incomplete record recovery: err=%v records=%d", err, len(page.Repositories))
	}
	next := s.repositoryDiscoverContext(context.Background(), Request{Limit: 1, RepositoryAfter: *page.RepositoryNextAfter})
	if !next.OK || len(next.Repositories) != 1 || next.Repositories[0].Root != last || next.RepositoryNextAfter != nil {
		t.Fatalf("continuation after artifact: %+v", next)
	}
	t.Logf("REPOSITORY_OVERSIZED_RECOVERY_PASS record_bytes=%d envelope=%d remotes=40 continuation=verified", r.BytesSeen, len(wire))
	// An oversized error is a record too. It must not disappear in a
	// fallback which tells a limit=1 caller to request a smaller page.
	cursor := "next-error"
	errPage := Response{OK: true, Status: "partial", RepositoryScanRoot: root, RepositoryNextAfter: &cursor, RepositoryErrors: []RepositoryDiscoveryError{{Path: first, ErrorCode: "test", Error: strings.Repeat("diagnostic ", 600)}}}
	r = s.retainInventoryPage(context.Background(), errPage, "repository", true)
	var recovered Response
	if r.JobID == "" || r.RepositoryNextAfter != nil || json.Unmarshal(recoverLocalMCPJSON(t, s, r), &recovered) != nil || len(recovered.RepositoryErrors) != 1 || recovered.RepositoryErrors[0] != errPage.RepositoryErrors[0] || recovered.RepositoryNextAfter == nil || *recovered.RepositoryNextAfter != cursor {
		t.Fatal("oversized error recovery lost evidence")
	}
}
