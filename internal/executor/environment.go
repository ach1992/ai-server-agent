package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ach1992/ai-server-agent/internal/secretoutput"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	environmentOperationTimeout = 10 * time.Second
	environmentProbeTimeout     = 2 * time.Second
	maxEnvironmentFileBytes     = 256 << 10
	maxEnvironmentOutputBytes   = 512 << 10
	maxEnvironmentEntrypoints   = 64
)

var environmentExecutableNameRe = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)
var environmentRequirementValueRe = regexp.MustCompile(`^[A-Za-z0-9._*+<>=^~|,!/ -]+$`)

type environmentBuilder struct {
	server           *Server
	root             string
	head             string
	declarations     []EnvironmentDeclaration
	languages        map[string]map[string]bool
	tools            map[string]*EnvironmentTool
	mechanisms       map[string]*EnvironmentMechanism
	entrypoints      []EnvironmentEntrypoint
	warnings         []string
	selectionReasons []string
	rust             *RustEnvironment
	autoCRLFChecked  bool
	autoCRLFSafe     bool
}

func environmentError(code, class, message string, retryable bool) Response {
	return Response{Error: message, ReasonCode: code, ErrorCode: code, ErrorClass: class, Retryable: retryable}
}

func (s *Server) repositoryEnvironmentContext(parent context.Context, req Request) Response {
	release, blocked := s.admitWorker(parent)
	if blocked != nil {
		return *blocked
	}
	defer release()

	ctx, cancel := context.WithTimeout(parent, environmentOperationTimeout)
	defer cancel()
	summary, code, err := s.inspectRepositoryEnvironment(ctx, req.Path)
	if err != nil {
		return environmentError(code, "state", err.Error(), code == "repository_changed" || code == "environment_probe_failed")
	}
	payload, err := json.Marshal(summary)
	if err != nil {
		return environmentError("environment_encode_failed", "internal", "environment summary could not be encoded", false)
	}
	if len(payload) > maxEnvironmentOutputBytes {
		return environmentError("environment_summary_too_large", "resource", "environment summary exceeded the bounded output limit", false)
	}
	return Response{
		OK:             true,
		Status:         summary.HostStatus,
		Output:         string(payload),
		OutputEncoding: "utf-8",
		BytesSeen:      int64(len(payload)),
		BytesReturned:  int64(len(payload)),
	}
}

func (s *Server) inspectRepositoryEnvironment(ctx context.Context, inputPath string) (RepositoryEnvironmentSummary, string, error) {
	root, head, code, err := s.environmentRepositoryIdentity(ctx, inputPath)
	if err != nil {
		return RepositoryEnvironmentSummary{}, code, err
	}
	b := &environmentBuilder{
		server:     s,
		root:       root,
		head:       head,
		languages:  map[string]map[string]bool{},
		tools:      map[string]*EnvironmentTool{},
		mechanisms: map[string]*EnvironmentMechanism{},
	}
	if err := b.discover(ctx); err != nil {
		return RepositoryEnvironmentSummary{}, "environment_probe_failed", err
	}
	headAfter, headCode, headErr := s.environmentGit(ctx, root, "rev-parse", "--verify", "HEAD")
	if headErr != nil || headCode != 0 {
		return RepositoryEnvironmentSummary{}, "environment_probe_failed",
			fmt.Errorf("recheck repository HEAD with git rev-parse (exit_code=%d): %v", headCode, headErr)
	}
	if strings.TrimSpace(headAfter) != head {
		return RepositoryEnvironmentSummary{}, "repository_changed", errors.New("repository HEAD changed during environment inspection")
	}
	return b.summary(), "", nil
}

func (s *Server) environmentRepositoryIdentity(ctx context.Context, inputPath string) (string, string, string, error) {
	if strings.TrimSpace(inputPath) == "" {
		return "", "", "invalid_repository_path", errors.New("repository path is empty")
	}
	workspace, err := filepath.Abs(s.cfg.WorkspaceDir)
	if err != nil {
		return "", "", "invalid_repository_path", err
	}
	workspace, err = filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", "", "invalid_repository_path", err
	}
	path := inputPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspace, path)
	}
	path, err = filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", "", "invalid_repository_path", err
	}
	if !pathWithin(workspace, path) {
		return "", "", "invalid_repository_path", errors.New("repository path is outside the configured workspace")
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", "", "invalid_repository_path", errors.New("repository path is not a directory")
	}
	rootOut, code, err := s.environmentGit(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil || code != 0 {
		return "", "", "not_repository", fmt.Errorf("git rev-parse --show-toplevel for %q failed (exit_code=%d): %v", path, code, err)
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(rootOut))
	if err != nil || !pathWithin(workspace, root) {
		return "", "", "invalid_repository_path", errors.New("repository root resolves outside the configured workspace")
	}
	head, code, err := s.environmentGit(ctx, root, "rev-parse", "--verify", "HEAD")
	if err != nil || code != 0 {
		return "", "", "not_repository", fmt.Errorf("git rev-parse --verify HEAD for %q failed (exit_code=%d): %v", root, code, err)
	}
	if !fullEnvironmentSHA(strings.TrimSpace(head)) {
		return "", "", "not_repository", errors.New("repository HEAD is not a full commit hash")
	}
	return filepath.Clean(root), strings.TrimSpace(head), "", nil
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func (s *Server) environmentGit(ctx context.Context, dir string, args ...string) (string, int, error) {
	return s.environmentGitInput(ctx, dir, nil, args...)
}

func (s *Server) environmentGitInput(ctx context.Context, dir string, input []byte, args ...string) (string, int, error) {
	gitPath := ""
	for _, candidate := range []string{"/usr/bin/git", "/usr/local/bin/git", "/bin/git"} {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err == nil && trustedSystemExecutable(resolved) {
			gitPath = resolved
			break
		}
	}
	if gitPath == "" {
		return "", -1, errors.New("git executable is unavailable")
	}
	safeArgs := []string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}
	safeArgs = append(safeArgs, args...)
	cmd := exec.CommandContext(ctx, gitPath, safeArgs...)
	cmd.Dir = dir
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	cmd.Env = []string{
		"HOME=/nonexistent",
		"XDG_CONFIG_HOME=/nonexistent",
		"XDG_CACHE_HOME=/nonexistent",
		"PATH=" + safeCommandPath,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"AI_SERVER_AGENT=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		// Passive metadata must not refresh the index or fetch missing objects
		// through a repository-selected remote/helper. Explicit worker Git is
		// unaffected. The protocol override also protects older Git versions.
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_ALLOW_PROTOCOL=",
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		_, err := terminateProcessGroup(cmd.Process.Pid)
		return err
	}
	cmd.WaitDelay = processGroupTerminateGrace
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: s.workerUID, Gid: s.workerGID, Groups: []uint32{s.workerGID}}
	} else if uint32(os.Geteuid()) != s.workerUID {
		return "", -1, errors.New("executor cannot assume configured worker identity")
	}
	stdout := &environmentLimitedBuffer{limit: maxEnvironmentOutputBytes}
	cmd.Stdout = stdout
	stderr := &boundedGitBuffer{limit: 4096}
	cmd.Stderr = stderr
	err := cmd.Run()
	if errors.Is(err, errEnvironmentOutputLimit) {
		return "", -1, errors.New("git metadata output exceeded environment discovery limit")
	}
	if err == nil {
		return strings.TrimSpace(stdout.String()), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		detail, clipped := secretoutput.BoundedDiagnosticText(strings.TrimSpace(stderr.String()), 4096)
		if stderr.overflow || clipped > 0 {
			detail += " [native stderr truncated at 4096 bytes]"
		}
		return strings.TrimSpace(stdout.String()), exitErr.ExitCode(),
			fmt.Errorf("git %s exited %d: %w; stderr=%q", args[0], exitErr.ExitCode(), err, detail)
	}
	if ctx.Err() != nil {
		return "", -1, fmt.Errorf("git %s canceled: %w", args[0], ctx.Err())
	}
	return "", -1, fmt.Errorf("git %s could not start or complete: %w", args[0], err)
}

// Keep the legacy presence contract for non-Rust callers. Rust also needs
// to distinguish absent from observed-but-unavailable higher-priority files.
func (b *environmentBuilder) readDeclaration(ctx context.Context, rel, kind string) ([]byte, bool) {
	data, status := b.readDeclarationEvidence(ctx, rel, kind)
	return data, status == "read" || status == "too_large"
}

func (b *environmentBuilder) readDeclarationEvidence(ctx context.Context, rel, kind string) ([]byte, string) {
	full := filepath.Join(b.root, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "absent"
	}
	if err != nil {
		b.warnings = append(b.warnings, fmt.Sprintf("%s could not be inspected: %v", rel, err))
		return nil, "unreadable"
	}
	resolved, resolveErr := filepath.EvalSymlinks(full)
	if resolveErr != nil || !pathWithin(b.root, resolved) || filepath.Clean(resolved) != filepath.Clean(full) {
		b.warnings = append(b.warnings, fmt.Sprintf("%s uses symlink/path indirection and was ignored", rel))
		return nil, "ignored"
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		b.warnings = append(b.warnings, fmt.Sprintf("%s is not a regular non-symlink declaration file and was ignored", rel))
		return nil, "ignored"
	}
	var data []byte
	status := "read"
	if info.Size() > maxEnvironmentFileBytes {
		status = "too_large"
		b.warnings = append(b.warnings, fmt.Sprintf("%s exceeds the bounded parse size; presence was recorded but content was not parsed", rel))
	} else {
		data, err = b.server.readEnvironmentFileAsWorker(ctx, full)
		if err != nil {
			b.warnings = append(b.warnings, fmt.Sprintf("%s could not be read with worker authority: %v", rel, err))
			status = "unreadable"
		}
	}
	tracked, matchesHead, durability := b.declarationDurability(ctx, rel, data, status, info.Mode())
	declaration := EnvironmentDeclaration{Path: rel, Kind: kind, Tracked: tracked, MatchesHead: matchesHead, DurabilityStatus: durability}
	if status == "read" {
		hash := sha256.Sum256(data)
		declaration.SHA256 = hex.EncodeToString(hash[:])
	}
	b.declarations = append(b.declarations, declaration)
	b.appendDeclarationDurabilityWarning(rel, durability)
	return data, status
}

func (s *Server) readEnvironmentFileAsWorker(ctx context.Context, path string) ([]byte, error) {
	catPath, err := filepath.EvalSymlinks("/bin/cat")
	if err != nil || !trustedSystemExecutable(catPath) {
		return nil, errors.New("trusted cat executable is unavailable")
	}
	cmd := exec.CommandContext(ctx, catPath, "--", path)
	cmd.Dir = s.cfg.WorkspaceDir
	cmd.Env = []string{"HOME=/nonexistent", "PATH=" + safeCommandPath, "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "AI_SERVER_AGENT=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		_, err := terminateProcessGroup(cmd.Process.Pid)
		return err
	}
	cmd.WaitDelay = processGroupTerminateGrace
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: s.workerUID, Gid: s.workerGID, Groups: []uint32{s.workerGID}}
	} else if uint32(os.Geteuid()) != s.workerUID {
		return nil, errors.New("executor cannot assume configured worker identity")
	}
	output := &environmentLimitedBuffer{limit: maxEnvironmentFileBytes}
	cmd.Stdout = output
	stderr := &boundedGitBuffer{limit: 4096}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, errEnvironmentOutputLimit) {
			return nil, errEnvironmentOutputLimit
		}
		detail, clipped := secretoutput.BoundedDiagnosticText(strings.TrimSpace(stderr.String()), 4096)
		if stderr.overflow || clipped > 0 {
			detail += " [native stderr truncated at 4096 bytes]"
		}
		return nil, fmt.Errorf("read declaration with worker cat %q: %w; stderr=%q", path, err, detail)
	}
	return []byte(output.String()), nil
}

// durabilityStatus makes a failed comparison distinct from a verified
// difference. The legacy tracked/matches_head booleans remain additive
// compatibility fields; false alone is not proof of a difference.
func (b *environmentBuilder) declarationDurability(ctx context.Context, rel string, data []byte, readStatus string, mode os.FileMode) (tracked, matchesHead bool, durabilityStatus string) {
	// ls-files and ls-tree enumerate object metadata, not working-tree
	// content conversion. Never use diff/status/hash-object with filters.
	index, code, err := b.server.environmentGit(ctx, b.root, "ls-files", "--stage", "-z", "--", rel)
	if code != 0 || err != nil {
		b.warnings = append(b.warnings, fmt.Sprintf("%s Git tracking probe failed: %v", rel, err))
		return false, false, "unknown"
	}
	if index == "" {
		return false, false, "untracked"
	}
	indexFields, ok := environmentGitEntry(index, rel)
	if !ok || len(indexFields) != 3 || indexFields[2] != "0" || !fullEnvironmentSHA(indexFields[1]) {
		b.warnings = append(b.warnings, rel+" has ambiguous Git index entries; declaration comparison is unknown")
		return true, false, "unknown"
	}
	head := b.head
	if head == "" {
		head = "HEAD" // fixture builders without captured repository identity
	}
	tree, code, err := b.server.environmentGit(ctx, b.root, "ls-tree", "-z", head, "--", rel)
	if code != 0 || err != nil {
		b.warnings = append(b.warnings, fmt.Sprintf("%s Git HEAD comparison failed: %v", rel, err))
		return true, false, "unknown"
	}
	if tree == "" {
		return true, false, "differs_from_head"
	}
	treeFields, ok := environmentGitEntry(tree, rel)
	if !ok || len(treeFields) != 3 || treeFields[1] != "blob" || !fullEnvironmentSHA(treeFields[2]) {
		b.warnings = append(b.warnings, rel+" has ambiguous Git HEAD entry; declaration comparison is unknown")
		return true, false, "unknown"
	}
	if indexFields[0] != treeFields[0] || indexFields[1] != treeFields[2] {
		return true, false, "differs_from_head"
	}
	if readStatus != "read" && readStatus != "too_large" {
		b.warnings = append(b.warnings, rel+" has no complete readable declaration snapshot; Git content comparison is unknown")
		return true, false, "unknown"
	}
	// A regular working declaration cannot match a committed symlink.
	if treeFields[0] != "100644" && treeFields[0] != "100755" {
		return true, false, "differs_from_head"
	}
	// Preserve native executable-bit semantics without inspecting worktree
	// contents through diff. Only consult filemode when the observed bit
	// actually differs from the committed regular file.
	if (mode&0100 != 0) != (treeFields[0] == "100755") {
		value, code, err := b.server.environmentGit(ctx, b.root, "config", "--type=bool", "--get", "core.filemode")
		switch {
		case (code == 1 && value == "") || (code == 0 && err == nil && value == "true"):
			return true, false, "differs_from_head"
		case code == 0 && err == nil && value == "false":
			// Native Git ignores executable-bit changes here.
		default:
			b.warnings = append(b.warnings, fmt.Sprintf("%s Git filemode probe failed: %v", rel, err))
			return true, false, "unknown"
		}
	}
	// Git conversion can change even identical raw bytes. Check effective
	// attributes and autocrlf without executing or simulating any filter.
	// With a conversion-dependent comparison, return honest uncertainty.
	if !b.declarationRawComparisonSafe(ctx, rel) {
		return true, false, "unknown"
	}
	// Use Git's native object format/collision checks without filters or
	// writes. Hash the already-read snapshot for parsed declarations, and
	// stream large declarations directly through the worker Git process.
	var oid string
	if readStatus == "read" {
		oid, code, err = b.server.environmentGitInput(ctx, b.root, data, "hash-object", "--no-filters", "--stdin")
	} else {
		oid, code, err = b.server.environmentGit(ctx, b.root, "hash-object", "--no-filters", "--", rel)
	}
	if code != 0 || err != nil || !fullEnvironmentSHA(oid) || len(oid) != len(treeFields[2]) {
		b.warnings = append(b.warnings, fmt.Sprintf("%s Git raw content hash failed: %v", rel, err))
		return true, false, "unknown"
	}
	if oid == treeFields[2] {
		return true, true, "matches_head"
	}
	return true, false, "differs_from_head"
}

func environmentGitEntry(raw, rel string) ([]string, bool) {
	if !strings.HasSuffix(raw, "\x00") || strings.Count(raw, "\x00") != 1 {
		return nil, false
	}
	metadata, name, ok := strings.Cut(strings.TrimSuffix(raw, "\x00"), "\t")
	return strings.Fields(metadata), ok && name == rel
}

func (b *environmentBuilder) declarationRawComparisonSafe(ctx context.Context, rel string) bool {
	raw, code, err := b.server.environmentGit(ctx, b.root, "check-attr", "-z", "--all", "--", rel)
	if code != 0 || err != nil {
		b.warnings = append(b.warnings, fmt.Sprintf("%s Git conversion attribute probe failed: %v", rel, err))
		return false
	}
	fields := strings.Split(raw, "\x00")
	if (len(fields)-1)%3 != 0 || fields[len(fields)-1] != "" {
		b.warnings = append(b.warnings, rel+" Git conversion attributes are ambiguous; declaration comparison is unknown")
		return false
	}
	for i := 0; i < len(fields)-1; i += 3 {
		if fields[i] != rel {
			b.warnings = append(b.warnings, rel+" Git conversion attribute path mismatch; declaration comparison is unknown")
			return false
		}
		switch fields[i+1] {
		case "filter", "text", "crlf", "eol", "ident", "working-tree-encoding":
			b.warnings = append(b.warnings, fmt.Sprintf("%s has Git conversion attributes (%s); declaration comparison is unknown without native conversion", rel, fields[i+1]))
			return false
		}
	}
	if !b.autoCRLFChecked {
		b.autoCRLFChecked = true
		value, code, err := b.server.environmentGit(ctx, b.root, "config", "--type=bool-or-str", "--get", "core.autocrlf")
		if code == 1 && value == "" {
			b.autoCRLFSafe = true // setting absent; native default is false
		} else if code == 0 && err == nil {
			b.autoCRLFSafe = value == "false"
		} else {
			b.warnings = append(b.warnings, fmt.Sprintf("Git autocrlf probe failed: %v", err))
		}
	}
	if !b.autoCRLFSafe {
		b.warnings = append(b.warnings, rel+" Git autocrlf conversion is enabled or unresolved; declaration comparison is unknown")
	}
	return b.autoCRLFSafe
}

func (b *environmentBuilder) appendDeclarationDurabilityWarning(rel, durabilityStatus string) {
	switch durabilityStatus {
	case "untracked":
		b.warnings = append(b.warnings, fmt.Sprintf("%s is not Git-tracked; it is visible working state but not durable repository truth", rel))
	case "differs_from_head":
		b.warnings = append(b.warnings, fmt.Sprintf("%s is Git-tracked but differs from HEAD; current working state is not durable repository truth until committed", rel))
	}
}

func (b *environmentBuilder) addLanguage(name, declaredBy string) {
	if b.languages[name] == nil {
		b.languages[name] = map[string]bool{}
	}
	b.languages[name][declaredBy] = true
}

func (b *environmentBuilder) addTool(name, executable, role string, required bool, requirement *EnvironmentRequirement) {
	executable = strings.TrimSpace(executable)
	if !environmentExecutableNameRe.MatchString(executable) {
		b.warnings = append(b.warnings, "repository declaration referenced an unsupported executable name; it was not probed")
		return
	}
	key := strings.ToLower(executable)
	tool := b.tools[key]
	if tool == nil {
		tool = &EnvironmentTool{Name: name, Executable: executable, Role: role, Required: required}
		b.tools[key] = tool
	}
	if required {
		tool.Required = true
	}
	if tool.Role == "" {
		tool.Role = role
	}
	if requirement != nil {
		for _, existing := range tool.Requirements {
			if existing.Value == requirement.Value && existing.Mode == requirement.Mode && existing.DeclaredBy == requirement.DeclaredBy {
				return
			}
		}
		tool.Requirements = append(tool.Requirements, *requirement)
	}
}

func repositoryRequirement(value, mode, declaredBy string) *EnvironmentRequirement {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if len(value) > 128 || !environmentRequirementValueRe.MatchString(value) {
		return &EnvironmentRequirement{Value: "[not_exposed]", Mode: "opaque", DeclaredBy: declaredBy, Ownership: "repository"}
	}
	return &EnvironmentRequirement{Value: value, Mode: mode, DeclaredBy: declaredBy, Ownership: "repository"}
}

func (b *environmentBuilder) addMechanism(name, tool string, declaredBy ...string) {
	m := b.mechanisms[name]
	if m == nil {
		m = &EnvironmentMechanism{Name: name, Tool: tool}
		b.mechanisms[name] = m
	}
	seen := map[string]bool{}
	for _, existing := range m.DeclaredBy {
		seen[existing] = true
	}
	for _, file := range declaredBy {
		if !seen[file] {
			m.DeclaredBy = append(m.DeclaredBy, file)
		}
	}
	if tool != "" {
		b.addTool(tool, tool, "environment", false, nil)
	}
}

func (b *environmentBuilder) requireSelection(reason string) {
	for _, existing := range b.selectionReasons {
		if existing == reason {
			return
		}
	}
	b.selectionReasons = append(b.selectionReasons, reason)
}

func (b *environmentBuilder) addEntrypoint(name, kind, file, command string) {
	if len(b.entrypoints) >= maxEnvironmentEntrypoints {
		return
	}
	for _, existing := range b.entrypoints {
		if existing.Name == name && existing.Kind == kind && existing.File == file {
			return
		}
	}
	b.entrypoints = append(b.entrypoints, EnvironmentEntrypoint{Name: name, Kind: kind, File: file, Command: command})
}

type environmentExecutableCandidate struct {
	path        string
	resolved    string
	source      string
	versionHint string
}

func (b *environmentBuilder) probeTools(ctx context.Context) {
	keys := make([]string, 0, len(b.tools))
	for key := range b.tools {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		tool := b.tools[key]
		candidates := b.server.environmentExecutableCandidates(b.root, tool.Executable)
		if environmentExactRequirementsConflict(tool.Requirements) {
			tool.Compatibility = "conflict"
			tool.Reason = "conflicting_exact_repository_requirements"
			if len(candidates) > 0 {
				tool.Available = true
				tool.Path = candidates[0].path
				tool.Source = candidates[0].source
				tool.Version = candidates[0].versionHint
			}
			continue
		}
		if len(candidates) == 0 {
			tool.Available = false
			tool.Compatibility = "missing"
			tool.Reason = "executable_not_found"
			continue
		}

		bestScore := -1
		for _, candidate := range candidates {
			version := candidate.versionHint
			compatibility := "compatible"
			reason := ""
			if candidate.source == "system_path_unverified" {
				compatibility = "unknown"
				reason = "system_executable_not_trusted_for_read_only_probe"
			} else if candidate.source == "system_path" {
				probed, err := b.server.environmentToolVersion(ctx, candidate.resolved, tool.Executable)
				if err != nil {
					compatibility = "unknown"
					reason = environmentVersionProbeReason(err)
				} else {
					version = probed
				}
			}
			if compatibility == "compatible" {
				switch candidate.source {
				case "worker_cache":
					compatibility = "unknown"
					reason = "worker_cache_version_hint_not_verified"
				case "worker_home":
					compatibility = "unknown"
					reason = "worker_home_executable_not_verified"
				default:
					compatibility, reason = evaluateEnvironmentRequirements(version, tool.Requirements)
				}
			}
			rank := environmentCompatibilityRank(compatibility)
			score := rank*10 + environmentCandidateEvidenceRank(candidate, version)
			if score <= bestScore {
				continue
			}
			bestScore = score
			tool.Available = true
			tool.Path = candidate.path
			tool.Source = candidate.source
			tool.Version = version
			tool.Compatibility = compatibility
			tool.Reason = reason
			if rank == 3 && candidate.source == "system_path" {
				break
			}
		}
	}
	for _, mechanism := range b.mechanisms {
		if mechanism.Tool == "" {
			mechanism.Available = true
			continue
		}
		if tool := b.tools[strings.ToLower(mechanism.Tool)]; tool != nil {
			mechanism.Available = tool.Available
			mechanism.Version = tool.Version
			if !tool.Available {
				mechanism.Notes = "declared mechanism is not currently available on the host; no automatic installation was attempted"
			}
		}
	}
}

func environmentCandidateEvidenceRank(candidate environmentExecutableCandidate, version string) int {
	switch candidate.source {
	case "system_path":
		return 3
	case "worker_cache", "worker_home":
		if version != "" {
			return 2
		}
		return 1
	case "system_path_unverified":
		if version != "" {
			return 1
		}
	}
	return 0
}

func environmentCompatibilityRank(compatibility string) int {
	switch compatibility {
	case "compatible":
		return 3
	case "unknown":
		return 2
	case "incompatible", "conflict":
		return 1
	default:
		return 0
	}
}

func (s *Server) environmentExecutableCandidates(repositoryRoot, name string) []environmentExecutableCandidate {
	var candidates []environmentExecutableCandidate
	seen := map[string]bool{}
	add := func(path, source, hint string) {
		candidate, ok := makeEnvironmentExecutableCandidate(repositoryRoot, path, source, hint)
		if !ok {
			return
		}
		key := candidate.path
		if candidate.source == "system_path" {
			// Same verified target and same invocation basename: preserve
			// the first system PATH spelling, without repeating its probe.
			key = candidate.resolved + "\x00" + filepath.Base(candidate.path)
		}
		if seen[key] {
			return
		}
		seen[key] = true
		candidates = append(candidates, candidate)
	}
	systemPath := safeCommandPath
	if name == "go" && s.environmentGoSystemPath != "" {
		systemPath = s.environmentGoSystemPath // hermetic Go-cache tests only
	}
	for _, dir := range strings.Split(systemPath, ":") {
		add(filepath.Join(dir, name), "system_path", "")
	}
	if home, err := s.workerSessionHome(); err == nil {
		add(filepath.Join(home, ".cargo", "bin", name), "worker_home", "")
	}
	workspace, err := filepath.EvalSymlinks(s.cfg.WorkspaceDir)
	if err != nil {
		return candidates
	}
	add(filepath.Join(workspace, ".local", "bin", name), "worker_cache", "")
	add(filepath.Join(workspace, ".cargo", "bin", name), "worker_cache", "")
	add(filepath.Join(workspace, "go", "bin", name), "worker_cache", "")
	matches, _ := filepath.Glob(filepath.Join(workspace, ".toolchains", "*", "bin", name))
	sort.Strings(matches)
	for _, match := range matches {
		add(match, "worker_cache", environmentCacheVersionHint(workspace, match))
	}
	return candidates
}

// Invocation and filesystem identity serve different purposes. Preserve the
// former for every candidate (including aliases to multicall executables),
// and use the latter for trust and explicitly permitted version probes.
func makeEnvironmentExecutableCandidate(repositoryRoot, path, source, hint string) (environmentExecutableCandidate, bool) {
	invocation := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(invocation)
	if err != nil || pathWithin(repositoryRoot, invocation) || pathWithin(repositoryRoot, resolved) || !executableFile(resolved) {
		return environmentExecutableCandidate{}, false
	}
	if source == "system_path" && (!trustedSystemExecutable(resolved) ||
		(filepath.Base(resolved) == "rustup" && filepath.Base(invocation) != "rustup")) {
		source = "system_path_unverified"
	}
	return environmentExecutableCandidate{path: invocation, resolved: resolved, source: source, versionHint: hint}, true
}

func environmentCacheVersionHint(workspace, candidate string) string {
	toolchains := filepath.Join(workspace, ".toolchains")
	rel, err := filepath.Rel(toolchains, candidate)
	if err != nil || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) < 3 || parts[1] != "bin" {
		return ""
	}
	version, ok := parseEnvironmentVersion(parts[0])
	if !ok {
		return ""
	}
	values := []string{fmt.Sprintf("%d", version.parts[0])}
	if version.count >= 2 {
		values = append(values, fmt.Sprintf("%d", version.parts[1]))
	}
	if version.count >= 3 {
		values = append(values, fmt.Sprintf("%d", version.parts[2]))
	}
	return strings.Join(values, ".")
}

func trustedSystemExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 || info.Mode().Perm()&0022 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0
}

func executableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0
}

type environmentLimitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

var errEnvironmentOutputLimit = errors.New("environment probe output exceeded bound")

// environmentProbeCleanupError keeps both underlying errors inspectable while
// repository_environment exposes only stable, non-sensitive reason codes.
type environmentProbeCleanupError struct {
	probeErr   error
	cleanupErr error
}

func (e *environmentProbeCleanupError) Error() string {
	if e.probeErr != nil {
		return fmt.Sprintf("%v; cleaning disposable environment probe HOME: %v", e.probeErr, e.cleanupErr)
	}
	return fmt.Sprintf("cleaning disposable environment probe HOME: %v", e.cleanupErr)
}

func (e *environmentProbeCleanupError) Unwrap() []error {
	if e.probeErr != nil {
		return []error{e.probeErr, e.cleanupErr}
	}
	return []error{e.cleanupErr}
}

func environmentVersionProbeReason(err error) string {
	var cleanup *environmentProbeCleanupError
	if errors.As(err, &cleanup) {
		if cleanup.probeErr != nil {
			return "version_probe_and_cleanup_failed"
		}
		return "version_probe_cleanup_failed"
	}
	return "version_probe_failed"
}

func (b *environmentLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) > b.limit-b.buf.Len() {
		return 0, errEnvironmentOutputLimit
	}
	return b.buf.Write(p)
}

func (b *environmentLimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (s *Server) environmentToolVersion(parent context.Context, path, executable string) (version string, err error) {
	args := environmentVersionArgs(executable)
	if args == nil {
		return "", errors.New("no bounded version probe is defined")
	}
	ctx, cancel := context.WithTimeout(parent, environmentProbeTimeout)
	defer cancel()
	probeHome, err := os.MkdirTemp("", "ai-server-agent-env-probe-")
	if err != nil {
		return "", err
	}
	removeProbeHome := os.RemoveAll
	if s.environmentProbeRemoveAll != nil {
		removeProbeHome = s.environmentProbeRemoveAll // test-only fault injection
	}
	defer func() {
		if cleanupErr := removeProbeHome(probeHome); cleanupErr != nil {
			err = &environmentProbeCleanupError{probeErr: err, cleanupErr: cleanupErr}
		}
	}()
	// Keep this HOME root-owned and non-traversable while preparing all
	// filesystem inputs. Chowning it to the worker before writing mode would
	// allow an untrusted same-UID process to race a root-owned WriteFile via
	// a symlink under the now worker-writable HOME.
	if err := os.Chmod(probeHome, 0700); err != nil {
		return "", err
	}
	cacheDir := filepath.Join(probeHome, ".cache")
	configDir := filepath.Join(probeHome, ".config")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return "", err
	}
	workerItems := []string{cacheDir, configDir}
	if executable == "go" {
		// Go's telemetry writer may outlive a synchronous 'go version' probe
		// and recreate its disposable HOME after cleanup. GOTELEMETRY=off is
		// insufficient; store the 'go telemetry off' mode inside this private
		// HOME, never in the worker's real Go configuration.
		goDir := filepath.Join(configDir, "go")
		telemetryDir := filepath.Join(goDir, "telemetry")
		if err := os.MkdirAll(telemetryDir, 0700); err != nil {
			return "", err
		}
		modeFile := filepath.Join(telemetryDir, "mode")
		if err := os.WriteFile(modeFile, []byte("off "+time.Now().UTC().Format(time.DateOnly)), 0600); err != nil {
			return "", err
		}
		workerItems = append(workerItems, goDir, telemetryDir, modeFile)
	}
	// Transfer ownership of the complete private tree while the worker
	// still cannot traverse its top-level HOME. Expose it last, just before
	// the version subprocess runs with the worker credential.
	for _, item := range workerItems {
		if err := os.Chown(item, int(s.workerUID), int(s.workerGID)); err != nil {
			return "", err
		}
	}
	if err := os.Chown(probeHome, int(s.workerUID), int(s.workerGID)); err != nil {
		return "", err
	}

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = probeHome
	cmd.Env = []string{
		"HOME=" + probeHome,
		"RUSTUP_AUTO_INSTALL=0",
		"XDG_CACHE_HOME=" + cacheDir,
		"XDG_CONFIG_HOME=" + configDir,
		"PATH=" + safeCommandPath,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"AI_SERVER_AGENT=1",
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		_, err := terminateProcessGroup(cmd.Process.Pid)
		return err
	}
	cmd.WaitDelay = processGroupTerminateGrace
	if os.Geteuid() == 0 {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: s.workerUID, Gid: s.workerGID, Groups: []uint32{s.workerGID}}
	} else if uint32(os.Geteuid()) != s.workerUID {
		return "", errors.New("executor cannot assume configured worker identity")
	}
	output := &environmentLimitedBuffer{limit: 64 << 10}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Run(); err != nil {
		if errors.Is(err, errEnvironmentOutputLimit) {
			return "", errEnvironmentOutputLimit
		}
		return "", err
	}
	line := strings.TrimSpace(output.String())
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = line[:idx]
	}
	return strings.TrimSpace(line), nil
}

func environmentVersionArgs(executable string) []string {
	switch executable {
	case "go":
		return []string{"version"}
	case "node", "npm", "pnpm", "yarn", "bun", "python3", "python", "ruby", "bundle", "cargo", "rustc", "rustup", "rustfmt", "cargo-clippy", "rust-analyzer", "php", "composer", "dotnet", "java", "mvn", "gradle", "cmake", "make", "mise", "devenv", "devcontainer", "task", "just":
		return []string{"--version"}
	case "dagger":
		return []string{"version"}
	default:
		return nil
	}
}

func (b *environmentBuilder) summary() RepositoryEnvironmentSummary {
	languages := make([]EnvironmentLanguage, 0, len(b.languages))
	for name, files := range b.languages {
		declaredBy := make([]string, 0, len(files))
		for file := range files {
			declaredBy = append(declaredBy, file)
		}
		sort.Strings(declaredBy)
		languages = append(languages, EnvironmentLanguage{Name: name, DeclaredBy: declaredBy})
	}
	sort.Slice(languages, func(i, j int) bool { return languages[i].Name < languages[j].Name })

	tools := make([]EnvironmentTool, 0, len(b.tools))
	hostStatus := "ready"
	for _, tool := range b.tools {
		sort.Slice(tool.Requirements, func(i, j int) bool {
			if tool.Requirements[i].DeclaredBy == tool.Requirements[j].DeclaredBy {
				return tool.Requirements[i].Value < tool.Requirements[j].Value
			}
			return tool.Requirements[i].DeclaredBy < tool.Requirements[j].DeclaredBy
		})
		tools = append(tools, *tool)
		if tool.Compatibility == "conflict" {
			b.requireSelection("conflicting repository version requirements exist for " + tool.Executable)
		}
		if tool.Required {
			switch tool.Compatibility {
			case "missing", "incompatible", "conflict":
				hostStatus = "unsatisfied"
			case "unknown":
				if hostStatus == "ready" {
					hostStatus = "unknown"
				}
			}
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Executable < tools[j].Executable })

	mechanisms := make([]EnvironmentMechanism, 0, len(b.mechanisms))
	var isolation []string
	for _, mechanism := range b.mechanisms {
		sort.Strings(mechanism.DeclaredBy)
		mechanisms = append(mechanisms, *mechanism)
		if mechanism.Tool != "" {
			if tool := b.tools[strings.ToLower(mechanism.Tool)]; tool == nil || !tool.Available || tool.Compatibility == "unknown" || tool.Compatibility == "missing" {
				if hostStatus == "ready" {
					hostStatus = "unknown"
				}
			}
		}
		if mechanism.Name == "devenv" || mechanism.Name == "devcontainer" || mechanism.Name == "dagger" {
			isolation = append(isolation, mechanism.Name)
		}
	}
	sort.Slice(mechanisms, func(i, j int) bool { return mechanisms[i].Name < mechanisms[j].Name })
	sort.Strings(isolation)

	if len(mechanisms) > 1 {
		b.requireSelection("multiple repository environment mechanisms are declared; no global precedence was inferred")
	}
	sort.Strings(b.selectionReasons)
	selectionRequired := len(b.selectionReasons) > 0
	selectionReason := strings.Join(b.selectionReasons, "; ")
	if selectionRequired && hostStatus == "ready" {
		hostStatus = "unknown"
	}
	if b.rust != nil && hostStatus == "ready" {
		// Static declarations and executable candidates are not a verified
		// Rustup/Cargo resolution in this repository's execution context.
		hostStatus = "unknown"
	}
	if len(b.declarations) == 0 {
		hostStatus = "unknown"
		b.warnings = append(b.warnings, "no recognized repository environment/toolchain declarations were found")
	}
	isolationRequirement := "not_declared"
	if len(isolation) > 0 {
		isolationRequirement = "unknown_from_declarations"
	}
	sort.Slice(b.declarations, func(i, j int) bool { return b.declarations[i].Path < b.declarations[j].Path })
	sort.Slice(b.entrypoints, func(i, j int) bool {
		if b.entrypoints[i].File == b.entrypoints[j].File {
			return b.entrypoints[i].Name < b.entrypoints[j].Name
		}
		return b.entrypoints[i].File < b.entrypoints[j].File
	})
	sort.Strings(b.warnings)

	return RepositoryEnvironmentSummary{
		SchemaVersion:        1,
		RepositoryRoot:       b.root,
		RepositoryHead:       b.head,
		Declarations:         b.declarations,
		Languages:            languages,
		Mechanisms:           mechanisms,
		Tools:                tools,
		Entrypoints:          b.entrypoints,
		HostStatus:           hostStatus,
		SelectionRequired:    selectionRequired,
		SelectionReason:      selectionReason,
		IsolationDeclared:    len(isolation) > 0,
		IsolationRequirement: isolationRequirement,
		IsolationMechanisms:  isolation,
		Warnings:             b.warnings,
		Rust:                 b.rust,
	}
}
