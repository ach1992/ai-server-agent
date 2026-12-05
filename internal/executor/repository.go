package executor

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ach1992/ai-server-agent/internal/secretoutput"
)

const (
	repositoryOperationTimeout = 30 * time.Second
	maxGitMetadataBytes        = 1 << 20
	maxGitStderrBytes          = 4096
	defaultRepositoryPageSize  = 64
	maxStatusEntries           = 10000
)

var gitDiagnosticURL = regexp.MustCompile(`(?i)\b(?:https?|ssh|git)://[^\s<>"\x27]+`)

var fullCommitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func repositoryError(code, class, message string, retryable bool) Response {
	return Response{
		Error:      message,
		ReasonCode: code,
		ErrorCode:  code,
		ErrorClass: class,
		Retryable:  retryable,
	}
}

// Native failures retain the actual exit status without changing the existing
// repository error codes or retry policies.
func repositoryGitFailure(code, class string, err error, retryable bool) Response {
	resp := repositoryError(code, class, err.Error(), retryable)
	resp.ExitCode = -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		resp.ExitCode = exitErr.ExitCode()
	}
	return resp
}

func withinPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *Server) workspaceRoot() (string, error) {
	root, err := filepath.Abs(s.cfg.WorkspaceDir)
	if err != nil {
		return "", err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	return filepath.Clean(root), nil
}

func (s *Server) workspacePath(input string, mustExist bool) (string, error) {
	if strings.TrimSpace(input) == "" {
		return "", errors.New("workspace path is empty")
	}
	root, err := s.workspaceRoot()
	if err != nil {
		return "", err
	}
	path := input
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	path = filepath.Clean(path)
	if !withinPath(root, path) {
		return "", errors.New("path is outside the configured workspace")
	}
	if mustExist {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		resolved = filepath.Clean(resolved)
		if !withinPath(root, resolved) {
			return "", errors.New("resolved path is outside the configured workspace")
		}
		info, err := os.Stat(resolved)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", errors.New("workspace path is not a directory")
		}
		return resolved, nil
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", fmt.Errorf("resolve worktree parent: %w", err)
	}
	parent = filepath.Clean(parent)
	if !withinPath(root, parent) {
		return "", errors.New("worktree parent resolves outside the configured workspace")
	}
	if base := filepath.Base(path); base == "." || base == string(filepath.Separator) || base == "" {
		return "", errors.New("invalid worktree path")
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

var (
	errGitMetadataTooLarge = errors.New("git metadata output exceeded the bounded limit")
	errGitUnavailable      = errors.New("git executable is unavailable")
)

type boundedGitBuffer struct {
	bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedGitBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.Len()
	if remaining > 0 {
		keep := len(p)
		if keep > remaining {
			keep = remaining
		}
		_, _ = b.Buffer.Write(p[:keep])
	}
	if len(p) > remaining {
		b.overflow = true
	}
	return len(p), nil
}

func (s *Server) workerGitCommand(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	return s.workerGitCommandEnv(ctx, dir, nil, args...)
}

func (s *Server) workerGitCommandEnv(ctx context.Context, dir string, extraEnv []string, args ...string) (*exec.Cmd, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, errGitUnavailable
	}
	safeArgs := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.attributesFile=/dev/null",
		"-c", "core.sshCommand=ssh",
	}
	safeArgs = append(safeArgs, args...)
	cmd := exec.CommandContext(ctx, gitPath, safeArgs...)
	cmd.Dir = dir
	cmd.Env = append(sanitizedCommandEnv(s.cfg.WorkspaceDir),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=https:ssh:git",
		"GIT_ATTR_NOSYSTEM=1",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{
			Uid:    s.workerUID,
			Gid:    s.workerGID,
			Groups: []uint32{s.workerGID},
		}
	} else if uint32(os.Geteuid()) != s.workerUID {
		return nil, errors.New("executor cannot assume configured worker identity")
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		_, err := terminateProcessGroup(cmd.Process.Pid)
		return err
	}
	cmd.WaitDelay = processGroupTerminateGrace
	return cmd, nil
}

// gitNativeStderr keeps useful Git failures while removing recognizable
// credentials and bounding both captured and post-redaction diagnostic bytes.
func gitNativeStderr(stderr *boundedGitBuffer) string {
	captured := stderr.String()
	raw := gitDiagnosticURL.ReplaceAllStringFunc(captured, func(rawURL string) string {
		// The capture may end inside URL userinfo. Never emit an incomplete
		// URL that could conceal a truncated password or token.
		if stderr.overflow && strings.HasSuffix(captured, rawURL) {
			return "[TRUNCATED_URL]"
		}
		u, err := url.Parse(rawURL)
		if err != nil || u.Scheme == "" {
			return "[REDACTED_URL]"
		}
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	})
	detail, clipped := secretoutput.BoundedDiagnosticText(strings.TrimSpace(raw), maxGitStderrBytes)
	if stderr.overflow || clipped > 0 {
		const note = " [native stderr truncated at 4096 bytes]"
		detail, _ = secretoutput.BoundedDiagnosticText(strings.TrimSpace(raw), maxGitStderrBytes-len(note))
		detail += note
	}
	return detail
}

func gitExecutionError(ctx context.Context, stage string, cause error, stderr *boundedGitBuffer) error {
	detail := gitNativeStderr(stderr)
	if ctx.Err() != nil {
		return fmt.Errorf("git %s canceled: %w; stderr=%q", stage, ctx.Err(), detail)
	}
	var exitErr *exec.ExitError
	if errors.As(cause, &exitErr) {
		return fmt.Errorf("git %s exited %d: %w; stderr=%q", stage, exitErr.ExitCode(), cause, detail)
	}
	return fmt.Errorf("git %s could not start or complete: %w; stderr=%q", stage, cause, detail)
}

func runGitCommand(ctx context.Context, cmd *exec.Cmd, stdin []byte, raw bool, stage string) ([]byte, int, error) {
	stdout := &boundedGitBuffer{limit: maxGitMetadataBytes}
	stderr := &boundedGitBuffer{limit: maxGitStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	runErr := cmd.Run()
	if stdout.overflow {
		return nil, -1, fmt.Errorf("git %s: %w", stage, errGitMetadataTooLarge)
	}
	if ctx.Err() != nil {
		return nil, -1, gitExecutionError(ctx, stage, runErr, stderr)
	}
	output := stdout.Bytes()
	if !raw {
		output = bytes.TrimSpace(output)
	}
	if runErr == nil {
		return output, 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return output, exitErr.ExitCode(), gitExecutionError(ctx, stage, runErr, stderr)
	}
	return nil, -1, gitExecutionError(ctx, stage, runErr, stderr)
}

func (s *Server) gitResult(ctx context.Context, dir string, args ...string) (string, int, error) {
	cmd, err := s.workerGitCommand(ctx, dir, args...)
	if err != nil {
		return "", -1, err
	}
	output, code, err := runGitCommand(ctx, cmd, nil, false, args[0])
	return string(output), code, err
}

func (s *Server) gitRawResultEnv(ctx context.Context, dir string, extraEnv []string, stdin []byte, args ...string) ([]byte, int, error) {
	cmd, err := s.workerGitCommandEnv(ctx, dir, extraEnv, args...)
	if err != nil {
		return nil, -1, err
	}
	return runGitCommand(ctx, cmd, stdin, true, args[0])
}

func requireGitSuccess(output string, code int, err error, operation string) (string, error) {
	if err != nil {
		return "", fmt.Errorf("%s: %w", operation, err)
	}
	if code != 0 {
		return "", fmt.Errorf("%s failed", operation)
	}
	return output, nil
}

func absoluteGitPath(base, path string) (string, error) {
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	abs, err := filepath.Abs(filepath.Join(base, path))
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func conflictStatus(code string) bool {
	switch code {
	case "DD", "AU", "UD", "UA", "DU", "AA", "UU":
		return true
	default:
		return len(code) == 2 && (code[0] == 'U' || code[1] == 'U')
	}
}

func (s *Server) repositoryStatusCounts(ctx context.Context, dir string) (staged, unstaged, untracked, conflicts int, truncated bool, err error) {
	cmd, err := s.workerGitCommand(ctx, dir, "status", "--porcelain=v1", "--untracked-files=normal", "--no-renames", "--ignore-submodules=all")
	if err != nil {
		return 0, 0, 0, 0, false, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, 0, 0, 0, false, fmt.Errorf("git status stdout pipe: %w", err)
	}
	stderr := &boundedGitBuffer{limit: maxGitStderrBytes}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return 0, 0, 0, 0, false, fmt.Errorf("git status could not start: %w", err)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	entries := 0
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 2 {
			continue
		}
		entries++
		if entries > maxStatusEntries {
			truncated = true
			if cmd.Process != nil {
				_, _ = terminateProcessGroup(cmd.Process.Pid)
			}
			break
		}
		code := line[:2]
		if code == "??" {
			untracked++
			continue
		}
		if conflictStatus(code) {
			conflicts++
		}
		if code[0] != ' ' && code[0] != '?' {
			staged++
		}
		if code[1] != ' ' && code[1] != '?' {
			unstaged++
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if truncated {
		return staged, unstaged, untracked, conflicts, true, nil
	}
	if scanErr != nil {
		if waitErr != nil {
			return 0, 0, 0, 0, false, fmt.Errorf("git status output scan failed: %w", errors.Join(scanErr, gitExecutionError(ctx, "status", waitErr, stderr)))
		}
		return 0, 0, 0, 0, false, fmt.Errorf("git status output scan failed: %w", scanErr)
	}
	if waitErr != nil {
		return 0, 0, 0, 0, false, gitExecutionError(ctx, "status", waitErr, stderr)
	}
	return staged, unstaged, untracked, conflicts, false, nil
}

func parseWorktreeList(raw string) []RepositoryWorktree {
	var result []RepositoryWorktree
	var current *RepositoryWorktree
	flush := func() {
		if current != nil && current.Path != "" {
			result = append(result, *current)
		}
		current = nil
	}
	for _, line := range strings.Split(raw, "\n") {
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			flush()
			current = &RepositoryWorktree{Path: filepath.Clean(strings.TrimPrefix(line, "worktree "))}
		case current == nil:
			continue
		case strings.HasPrefix(line, "HEAD "):
			current.Head = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		case strings.HasPrefix(line, "branch refs/heads/"):
			current.Branch = strings.TrimPrefix(line, "branch refs/heads/")
		case line == "detached":
			current.Detached = true
		case line == "bare":
			current.Bare = true
		case strings.HasPrefix(line, "locked"):
			current.Locked = true
		case strings.HasPrefix(line, "prunable"):
			current.Prunable = true
		}
	}
	flush()
	return result
}

func operationState(gitDir string) []string {
	checks := []struct {
		name string
		path string
	}{
		{"merge", "MERGE_HEAD"},
		{"rebase", "rebase-merge"},
		{"rebase", "rebase-apply"},
		{"cherry-pick", "CHERRY_PICK_HEAD"},
		{"revert", "REVERT_HEAD"},
		{"bisect", "BISECT_START"},
		{"sequencer", "sequencer"},
	}
	seen := map[string]bool{}
	var result []string
	for _, check := range checks {
		if _, err := os.Lstat(filepath.Join(gitDir, check.path)); err == nil && !seen[check.name] {
			seen[check.name] = true
			result = append(result, check.name)
		}
	}
	sort.Strings(result)
	return result
}

var scpRemote = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

func describeRemote(raw string) (safeURL, identity string, external, supported bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false, false
	}
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" {
		scheme := strings.ToLower(u.Scheme)
		external = scheme != "file"
		supported = scheme == "https" || scheme == "ssh" || scheme == "git"
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		u.Host = strings.ToLower(u.Host)
		safeURL = u.String()
		path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
		if external {
			identity = u.Host + "/" + path
			identity = strings.TrimSuffix(identity, "/")
		} else {
			identity = "local:" + filepath.Clean(u.Path)
		}
		return safeURL, identity, external, supported
	}
	if match := scpRemote.FindStringSubmatch(raw); len(match) == 3 {
		host := strings.ToLower(match[1])
		path := strings.TrimSuffix(strings.Trim(match[2], "/"), ".git")
		return host + ":" + path, host + "/" + path, true, true
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "./") || strings.HasPrefix(raw, "../") {
		return filepath.Clean(raw), "local:" + filepath.Clean(raw), false, false
	}
	value := strings.TrimSuffix(strings.Trim(raw, "/"), ".git")
	if strings.Contains(value, "/") {
		parts := strings.SplitN(value, "/", 2)
		return value, strings.ToLower(parts[0]) + "/" + parts[1], true, false
	}
	return value, value, false, false
}

func (s *Server) repositoryRemotes(ctx context.Context, dir string) ([]RepositoryRemote, error) {
	raw, code, err := s.gitResult(ctx, dir, "remote")
	if err != nil || code != 0 {
		return nil, fmt.Errorf("git remote inspection failed: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	names := strings.Fields(raw)
	sort.Strings(names)
	result := make([]RepositoryRemote, 0, len(names))
	for _, name := range names {
		fetchRaw, code, err := s.gitResult(ctx, dir, "config", "--get", "remote."+name+".url")
		if err != nil || code != 0 {
			continue
		}
		pushRaw, pushCode, pushErr := s.gitResult(ctx, dir, "config", "--get", "remote."+name+".pushurl")
		if pushErr != nil || pushCode != 0 || pushRaw == "" {
			pushRaw = fetchRaw
		}
		safe, identity, _, _ := describeRemote(fetchRaw)
		safePush, _, _, _ := describeRemote(pushRaw)
		result = append(result, RepositoryRemote{
			Name:     name,
			URL:      safe,
			PushURL:  safePush,
			Identity: identity,
		})
	}
	return result, nil
}

func (s *Server) branchUpstreamConfig(ctx context.Context, dir, branch string) (remote, remoteBranch string, ok bool) {
	if branch == "" {
		return "", "", false
	}
	remote, code, err := s.gitResult(ctx, dir, "config", "--get", "branch."+branch+".remote")
	if err != nil || code != 0 || remote == "" || remote == "." {
		return "", "", false
	}
	merge, code, err := s.gitResult(ctx, dir, "config", "--get", "branch."+branch+".merge")
	if err != nil || code != 0 || !strings.HasPrefix(merge, "refs/heads/") {
		return "", "", false
	}
	return remote, strings.TrimPrefix(merge, "refs/heads/"), true
}

func normalizeRemoteBranch(branch string) (string, error) {
	branch = strings.TrimSpace(branch)
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch == "" || strings.ContainsAny(branch, "\n\r\x00") {
		return "", errors.New("invalid remote branch")
	}
	return branch, nil
}

func (s *Server) resolveRemoteHead(ctx context.Context, dir, remoteName, remoteBranch string) (head string, exists bool, code string) {
	rawURL, exitCode, err := s.gitResult(ctx, dir, "config", "--get", "remote."+remoteName+".url")
	if err != nil || exitCode != 0 || rawURL == "" {
		return "", false, "remote_not_configured"
	}
	_, _, external, supported := describeRemote(rawURL)
	if !external || !supported {
		return "", false, "remote_protocol_not_supported"
	}
	ref := "refs/heads/" + remoteBranch
	if s.workspaceHooks != nil && s.workspaceHooks.remoteHead != nil {
		head, exists, err := s.workspaceHooks.remoteHead(rawURL, ref)
		if err != nil {
			return "", false, "remote_verification_failed"
		}
		return head, exists, ""
	}
	// Run network reconciliation outside the repository so repository-local
	// credential helpers, SSH commands and HTTP settings cannot affect it.
	out, exitCode, err := s.gitResult(ctx, "/", "ls-remote", "--exit-code", rawURL, ref)
	if exitCode == 2 {
		return "", false, ""
	}
	if err != nil {
		return "", false, "remote_verification_failed"
	}
	if exitCode != 0 {
		return "", false, "remote_verification_failed"
	}
	fields := strings.Fields(out)
	if len(fields) < 2 || !fullCommitSHA.MatchString(fields[0]) {
		return "", false, "remote_verification_failed"
	}
	return fields[0], true, ""
}

func repositoryHasRemote(remotes []RepositoryRemote, name string) bool {
	for _, remote := range remotes {
		if remote.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) verifyRepositoryRemote(ctx context.Context, path string, state *RepositoryState, remote, remoteBranch string) {
	state.RemoteVerification = RepositoryRemoteVerification{
		Attempted: true,
		Remote:    remote,
		Branch:    remoteBranch,
	}
	if !repositoryHasRemote(state.Remotes, remote) {
		state.RemoteVerification.ErrorCode = "remote_not_configured"
		return
	}
	normalized, err := normalizeRemoteBranch(remoteBranch)
	if err != nil {
		state.RemoteVerification.ErrorCode = "invalid_remote_branch"
		return
	}
	if err := validateBranchName(s, ctx, path, normalized); err != nil {
		state.RemoteVerification.ErrorCode = "invalid_remote_branch"
		return
	}
	state.RemoteVerification.Branch = normalized
	remoteHead, exists, remoteCode := s.resolveRemoteHead(ctx, path, remote, normalized)
	state.RemoteVerification.ErrorCode = remoteCode
	if remoteCode != "" {
		return
	}
	state.RemoteVerification.Succeeded = true
	state.RemoteVerification.Exists = exists
	state.RemoteVerification.Head = remoteHead
	state.RemoteVerification.MatchesHead = exists && remoteHead == state.Head
}

func (s *Server) inspectRepository(ctx context.Context, inputPath string, verifyRemote bool) (RepositoryState, string, error) {
	path, err := s.workspacePath(inputPath, true)
	if err != nil {
		return RepositoryState{}, "invalid_repository_path", err
	}
	headBefore, code, err := s.gitResult(ctx, path, "rev-parse", "--verify", "HEAD")
	if errors.Is(err, errGitUnavailable) {
		return RepositoryState{}, "git_unavailable", errGitUnavailable
	}
	if err != nil || code != 0 || !fullCommitSHA.MatchString(headBefore) {
		return RepositoryState{}, "not_repository", errors.New("path is not a usable Git worktree")
	}
	rootOut, rootCode, rootErr := s.gitResult(ctx, path, "rev-parse", "--show-toplevel")
	root, err := requireGitSuccess(rootOut, rootCode, rootErr, "resolve repository root")
	if err != nil {
		return RepositoryState{}, "not_repository", err
	}
	root, err = absoluteGitPath(path, root)
	if err != nil {
		return RepositoryState{}, "not_repository", err
	}
	workspaceRoot, err := s.workspaceRoot()
	if err != nil || !withinPath(workspaceRoot, root) {
		return RepositoryState{}, "invalid_repository_path", errors.New("repository root is outside the configured workspace")
	}
	gitDirOut, gitDirCode, gitDirErr := s.gitResult(ctx, path, "rev-parse", "--git-dir")
	gitDirRaw, err := requireGitSuccess(gitDirOut, gitDirCode, gitDirErr, "resolve git dir")
	if err != nil {
		return RepositoryState{}, "not_repository", err
	}
	gitDir, err := absoluteGitPath(path, gitDirRaw)
	if err != nil {
		return RepositoryState{}, "not_repository", err
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil || !withinPath(workspaceRoot, filepath.Clean(gitDir)) {
		return RepositoryState{}, "invalid_repository_path", errors.New("repository Git directory is outside the configured workspace")
	}
	gitDir = filepath.Clean(gitDir)
	commonOut, commonCode, commonErr := s.gitResult(ctx, path, "rev-parse", "--git-common-dir")
	commonRaw, err := requireGitSuccess(commonOut, commonCode, commonErr, "resolve common git dir")
	if err != nil {
		return RepositoryState{}, "not_repository", err
	}
	commonDir, err := absoluteGitPath(path, commonRaw)
	if err != nil {
		return RepositoryState{}, "not_repository", err
	}
	commonDir, err = filepath.EvalSymlinks(commonDir)
	if err != nil || !withinPath(workspaceRoot, filepath.Clean(commonDir)) {
		return RepositoryState{}, "invalid_repository_path", errors.New("repository common Git directory is outside the configured workspace")
	}
	commonDir = filepath.Clean(commonDir)
	worktreeOut, worktreeCode, worktreeErr := s.gitResult(ctx, path, "worktree", "list", "--porcelain")
	worktreeRaw, err := requireGitSuccess(worktreeOut, worktreeCode, worktreeErr, "list worktrees")
	if err != nil {
		return RepositoryState{}, "git_failed", err
	}
	worktrees := parseWorktreeList(worktreeRaw)
	mainWorktree := ""
	if len(worktrees) > 0 && !worktrees[0].Bare {
		mainWorktree = filepath.Clean(worktrees[0].Path)
	}
	branch, branchCode, branchErr := s.gitResult(ctx, path, "symbolic-ref", "--quiet", "--short", "HEAD")
	if branchErr != nil && branchCode != 1 {
		return RepositoryState{}, "git_failed", branchErr
	}
	detached := branchCode != 0
	if detached {
		branch = ""
	}
	upstream := ""
	ahead, behind := 0, 0
	if !detached {
		if value, upstreamCode, upstreamErr := s.gitResult(ctx, path, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); upstreamErr == nil && upstreamCode == 0 {
			upstream = value
			if counts, countCode, countErr := s.gitResult(ctx, path, "rev-list", "--left-right", "--count", "HEAD...@{upstream}"); countErr == nil && countCode == 0 {
				fields := strings.Fields(counts)
				if len(fields) == 2 {
					ahead, _ = strconv.Atoi(fields[0])
					behind, _ = strconv.Atoi(fields[1])
				}
			}
		}
	}
	staged, unstaged, untracked, conflicts, statusTruncated, err := s.repositoryStatusCounts(ctx, path)
	if err != nil {
		return RepositoryState{}, "git_failed", err
	}
	remotes, err := s.repositoryRemotes(ctx, path)
	if err != nil {
		return RepositoryState{}, "git_failed", err
	}
	state := RepositoryState{
		Path:            path,
		Root:            root,
		GitDir:          gitDir,
		CommonGitDir:    commonDir,
		MainWorktree:    mainWorktree,
		LinkedWorktree:  mainWorktree != "" && filepath.Clean(root) != filepath.Clean(mainWorktree),
		Head:            headBefore,
		Branch:          branch,
		Detached:        detached,
		Upstream:        upstream,
		Ahead:           ahead,
		Behind:          behind,
		Dirty:           staged > 0 || unstaged > 0 || untracked > 0 || conflicts > 0 || statusTruncated,
		Staged:          staged,
		Unstaged:        unstaged,
		Untracked:       untracked,
		Conflicts:       conflicts,
		StatusTruncated: statusTruncated,
		Operations:      operationState(gitDir),
		Remotes:         remotes,
		Worktrees:       worktrees,
	}
	if verifyRemote {
		remote, remoteBranch, ok := s.branchUpstreamConfig(ctx, path, branch)
		if !ok {
			state.RemoteVerification.Attempted = true
			state.RemoteVerification.ErrorCode = "upstream_not_configured"
		} else {
			s.verifyRepositoryRemote(ctx, path, &state, remote, remoteBranch)
		}
	}
	headAfter, code, err := s.gitResult(ctx, path, "rev-parse", "--verify", "HEAD")
	if err != nil || code != 0 || headAfter != headBefore {
		return state, "repository_changed", errors.New("repository HEAD changed during inspection")
	}
	return state, "", nil
}

func repositoryIdentityMatches(state RepositoryState, requested string) bool {
	if strings.TrimSpace(requested) == "" {
		return true
	}
	_, identity, _, _ := describeRemote(requested)
	if identity == "" {
		identity = strings.TrimSuffix(strings.Trim(requested, "/"), ".git")
	}
	for _, remote := range state.Remotes {
		if strings.EqualFold(remote.Identity, identity) || strings.EqualFold(remote.URL, requested) {
			return true
		}
	}
	return false
}

// Discovery is an ordered, resumable observation, not a workspace snapshot.
// Compare directory components in WalkDir order, not whole path strings:
// e.g. a/x precedes a- even though '/' sorts after '-'.
func discoveryOrder(a, b string) int {
	if a == b {
		return 0
	}
	if a == "." {
		return -1
	}
	if b == "." {
		return 1
	}
	aa, bb := strings.Split(a, string(filepath.Separator)), strings.Split(b, string(filepath.Separator))
	for i := 0; i < min(len(aa), len(bb)); i++ {
		if c := strings.Compare(aa[i], bb[i]); c != 0 {
			return c
		}
	}
	return len(aa) - len(bb)
}

func discoveryCursorPrefix(root, filter string) string {
	return fmt.Sprintf("v1.%x.", sha256.Sum256([]byte(root+"\x00"+filter)))
}
func discoveryCursor(root, filter, path string) string {
	return discoveryCursorPrefix(root, filter) + base64.RawURLEncoding.EncodeToString([]byte(path))
}
func decodeDiscoveryCursor(root, filter, cursor string) (string, error) {
	if cursor == "" {
		return "", nil
	}
	prefix := discoveryCursorPrefix(root, filter)
	if !strings.HasPrefix(cursor, prefix) {
		return "", errors.New("repository discovery cursor does not match scope or filter")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(cursor, prefix))
	path := string(b)
	if err != nil || path == "" || filepath.IsAbs(path) || filepath.Clean(path) != path || !withinPath(".", path) || strings.ContainsRune(path, 0) {
		return "", errors.New("invalid repository discovery cursor")
	}
	return path, nil
}

var errDiscoveryPage = errors.New("repository discovery page complete")

func (s *Server) repositoryDiscoverContext(parent context.Context, req Request) Response {
	if _, err := exec.LookPath("git"); err != nil {
		return repositoryError("git_unavailable", "environment", errGitUnavailable.Error(), false)
	}
	root, err := s.workspaceRoot()
	if err == nil && req.RepositoryPath != "" {
		root, err = s.workspacePath(req.RepositoryPath, true)
	}
	if err != nil {
		return repositoryError("invalid_repository_path", "validation", err.Error(), false)
	}
	after, err := decodeDiscoveryCursor(root, req.RemoteIdentity, req.RepositoryAfter)
	if err != nil {
		return repositoryError("invalid_discovery_page", "validation", err.Error(), false)
	}
	if req.Limit < 0 {
		return repositoryError("invalid_discovery_page", "validation", "negative limit", false)
	}
	limit := req.Limit
	if limit == 0 {
		limit = defaultRepositoryPageSize
	}
	release, blocked := s.admitWorker(parent)
	if blocked != nil {
		return *blocked
	}
	defer release()
	ctx, cancel := context.WithTimeout(parent, repositoryOperationTimeout)
	defer cancel()

	resp := Response{OK: true, Status: "complete", RepositoryScanRoot: root, RepositoryAfter: req.RepositoryAfter}
	last := req.RepositoryAfter
	seen := map[string]bool{}
	// The configured text response budget is a target for a usable page,
	// not a maximum repository size. Always allow one item so a large
	// repository can be inspected through the existing retained artifact.
	budget := max(1, min(s.cfg.EffectiveRuntime().TextFallbackBytes, maxExecutorResponseBytes)-2048)
	used := 0
	full := func() bool { return len(resp.Repositories)+len(resp.RepositoryErrors) >= limit }
	addError := func(path, code string, cause error) error {
		item := RepositoryDiscoveryError{Path: path, ErrorCode: code}
		if cause != nil {
			detail, omitted := secretoutput.BoundedDiagnosticText(cause.Error(), maxGitStderrBytes)
			item.Error = detail
			if omitted > 0 {
				item.Error += " [diagnostic truncated]"
			}
		}
		raw, _ := json.Marshal(item)
		if used > 0 && used+len(raw)+1 > budget {
			return errDiscoveryPage
		}
		resp.RepositoryErrors = append(resp.RepositoryErrors, item)
		used += len(raw) + 1
		return nil
	}
	walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		// Skip previously consumed subtrees but still traverse ancestors of the
		// cursor. A deleted cursor does not cause a restart or skip later siblings.
		previous := after != "" && discoveryOrder(rel, after) <= 0
		ancestor := after != "" && withinPath(rel, after)
		if previous && !ancestor {
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if walkErr != nil {
			if full() {
				return errDiscoveryPage
			}
			if err := addError(path, "workspace_scan_failed", walkErr); err != nil {
				return err
			}
			// A read error on an already visited ancestor must not move the cursor
			// backwards. The caller has explicit evidence of incomplete coverage.
			if !previous {
				last = discoveryCursor(root, req.RemoteIdentity, rel)
			}
			return nil
		}
		if !entry.IsDir() {
			return nil
		}
		if path != root {
			switch entry.Name() {
			case "node_modules", "vendor":
				return filepath.SkipDir
			}
			if strings.HasPrefix(entry.Name(), ".") {
				return filepath.SkipDir
			}
		}
		if previous {
			// The original scan never descends into a non-root repository.
			if path != root {
				if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if full() {
			return errDiscoveryPage
		}
		_, markerErr := os.Lstat(filepath.Join(path, ".git"))
		if markerErr != nil {
			if !os.IsNotExist(markerErr) {
				if err := addError(path, "repository_marker_unreadable", markerErr); err != nil {
					return err
				}
			}
			last = discoveryCursor(root, req.RemoteIdentity, rel)
			return nil
		}
		state, code, inspectErr := s.inspectRepository(ctx, path, false)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if inspectErr == nil && state.Root != path {
			code, inspectErr = "repository_marker_mismatch", errors.New("Git marker resolves to a different worktree")
		}
		if inspectErr == nil && state.LinkedWorktree && state.MainWorktree != "" {
			mainState, mainCode, mainErr := s.inspectRepository(ctx, state.MainWorktree, false)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if mainErr != nil {
				code, inspectErr = mainCode, mainErr
			} else if mainState.CommonGitDir != state.CommonGitDir {
				code, inspectErr = "repository_identity_mismatch", errors.New("worktree identity changed")
			} else {
				state = mainState
			}
		}
		if inspectErr != nil {
			if err := addError(path, code, inspectErr); err != nil {
				return err
			}
		} else if !seen[state.CommonGitDir] && repositoryIdentityMatches(state, req.RemoteIdentity) {
			raw, err := json.Marshal(state)
			if err != nil {
				return err
			}
			if used > 0 && used+len(raw)+1 > budget {
				return errDiscoveryPage
			}
			resp.Repositories = append(resp.Repositories, state)
			used += len(raw) + 1
			seen[state.CommonGitDir] = true
		}
		last = discoveryCursor(root, req.RemoteIdentity, rel)
		if path != root {
			return filepath.SkipDir
		}
		return nil
	})
	sort.Slice(resp.Repositories, func(i, j int) bool { return resp.Repositories[i].Root < resp.Repositories[j].Root })
	if walkErr != nil {
		resp.RepositoryNextAfter = &last
		resp.DiscoveryTruncated = true
		resp.Status = "partial"
		if !errors.Is(walkErr, errDiscoveryPage) {
			resp.OperatorHint = "Discovery stopped before completing the scope. Continue with next_after and the same path/filter; if the cursor did not advance, retry or select a narrower path."
			resp.TimedOut = errors.Is(walkErr, context.DeadlineExceeded)
		}
	}
	if len(resp.RepositoryErrors) > 0 {
		resp.DiscoveryTruncated = true
		resp.Status = "partial"
	}
	// A single legitimate record (or cursor/path metadata) may exceed the
	// text budget. Retain the exact serialized page, including both cursors,
	// scope and errors. Do not advertise the forward cursor outside that
	// artifact: the client must consume its data before advancing.
	return s.retainInventoryPage(parent, resp, "repository", true)
}

func (s *Server) repositoryInspectContext(parent context.Context, req Request) Response {
	release, blocked := s.admitWorker(parent)
	if blocked != nil {
		return *blocked
	}
	defer release()
	ctx, cancel := context.WithTimeout(parent, repositoryOperationTimeout)
	defer cancel()
	customRemote := strings.TrimSpace(req.RemoteName) != "" || strings.TrimSpace(req.RemoteBranch) != ""
	if customRemote && !req.VerifyRemote {
		return repositoryError("invalid_remote_proof", "validation", "remote and remote_branch require verify_remote=true", false)
	}
	if customRemote && (strings.TrimSpace(req.RemoteName) == "" || strings.TrimSpace(req.RemoteBranch) == "") {
		return repositoryError("invalid_remote_proof", "validation", "remote and remote_branch must be supplied together", false)
	}
	state, code, err := s.inspectRepository(ctx, req.RepositoryPath, req.VerifyRemote && !customRemote)
	if err != nil {
		resp := repositoryError(code, "state", err.Error(), code == "repository_changed")
		if code == "git_failed" {
			resp = repositoryGitFailure(code, "state", err, false)
		}
		if state.Head != "" {
			resp.Repository = &state
		}
		return resp
	}
	if customRemote {
		s.verifyRepositoryRemote(ctx, state.Path, &state, strings.TrimSpace(req.RemoteName), strings.TrimSpace(req.RemoteBranch))
		headAfter, headCode, headErr := s.gitResult(ctx, state.Path, "rev-parse", "--verify", "HEAD")
		if headErr != nil || headCode != 0 || headAfter != state.Head {
			resp := repositoryError("repository_changed", "state", "repository HEAD changed during remote verification", true)
			resp.Repository = &state
			return resp
		}
	}
	return Response{OK: true, Status: "complete", Repository: &state}
}
