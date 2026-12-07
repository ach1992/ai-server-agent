package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/secretoutput"
	"golang.org/x/sys/unix"
)

// The helper has *only* the aiworker Unix credentials. It receives no bearer,
// executor token, policy grant, or protected process environment from the root
// executor. A purpose-specific child is necessary: Go cannot safely switch
// per-goroutine Unix credentials inside the concurrent root executor.
type workspaceFileOperation struct {
	Action              string              `json:"action"`
	RequestID           string              `json:"request_id,omitempty"`
	TransferRoot        string              `json:"transfer_root,omitempty"`
	PrincipalID         string              `json:"principal_id,omitempty"`
	PrincipalClass      string              `json:"principal_class,omitempty"`
	TransferKey         string              `json:"transfer_key,omitempty"`
	TransferOp          string              `json:"transfer_op,omitempty"`
	TransferID          string              `json:"transfer_id,omitempty"`
	ExpectedSize        int64               `json:"expected_size,omitempty"`
	SHA256              string              `json:"sha256,omitempty"`
	ChunkBase64         string              `json:"chunk_base64,omitempty"`
	ChunkSHA256         string              `json:"chunk_sha256,omitempty"`
	TransferQuotaMiB    int                 `json:"transfer_quota_mib,omitempty"`
	TransferTTLSeconds  int                 `json:"transfer_ttl_seconds,omitempty"`
	TransferMaxSessions int                 `json:"transfer_max_sessions,omitempty"`
	WorkspaceRoot       string              `json:"workspace_root"`
	Workspace           string              `json:"workspace"`
	Path                string              `json:"path"`
	Offset              int64               `json:"offset,omitempty"`
	Limit               int                 `json:"limit,omitempty"`
	Content             string              `json:"content,omitempty"`
	FileVersion         string              `json:"file_version,omitempty"`
	MustNotExist        bool                `json:"must_not_exist,omitempty"`
	Edits               []WorkspaceFileEdit `json:"edits,omitempty"`
	Pattern             string              `json:"pattern,omitempty"`
	SearchLimit         int                 `json:"search_limit,omitempty"`
	SearchPaths         []string            `json:"search_paths,omitempty"`
	Globs               []string            `json:"globs,omitempty"`
	Literal             bool                `json:"literal,omitempty"`
	SearchHidden        bool                `json:"search_hidden,omitempty"`
	TimeoutMS           int64               `json:"timeout_ms,omitempty"`
}

const (
	// Same bounded wire-budget as the executor request. The parent must
	// serialize/check before audit admission and helper process launch.
	// JSON escaping can turn 1 MiB of valid UTF-8 content into >2 MiB.
	maxWorkspaceHelperRequestBytes = maxExecutorRequestBytes
)

const workspaceHelperDiagnosticBytes = 4096

// Internal, parent-selected absolute deadline on the same host. The edit
// helper stops starting work at this deadline, and uses the existing TERM
// grace to finish an in-flight file and serialize the verified receipt.
const workspaceEditDeadlineEnv = "AI_SERVER_AGENT_WORKSPACE_EDIT_DEADLINE_NS"

// The helper's stderr is never a substitute for its authoritative JSON
// response; retain a bounded independent native diagnostic on failure.
type workspaceHelperDiagnosticBuffer struct {
	buf   bytes.Buffer
	seen  int64
	limit int
}

func (b *workspaceHelperDiagnosticBuffer) Write(p []byte) (int, error) {
	b.seen += int64(len(p))
	limit := b.limit
	if limit == 0 {
		limit = workspaceHelperDiagnosticBytes
	}
	if n := limit - b.buf.Len(); n > 0 {
		_, _ = b.buf.Write(p[:min(n, len(p))])
	}
	return len(p), nil
}

func (b *workspaceHelperDiagnosticBuffer) String() string { return b.buf.String() }

// Internal source checks can run while a DAP/LSP or other lifecycle lock is
// held. Preserve their original non-queueing admission. Only direct client
// workspace requests opt in to waiting at the authenticated dispatch edge.
func (s *Server) workerWorkspaceFile(parent context.Context, req Request) Response {
	return s.workspaceFileWithAdmission(parent, req, false)
}

func (s *Server) clientWorkspaceFile(parent context.Context, req Request) Response {
	return s.workspaceFileWithAdmission(parent, req, true)
}

func (s *Server) workspaceFileWithAdmission(parent context.Context, req Request, allowWait bool) (resp Response) {
	write := req.Action == "workspace_write" || req.Action == "workspace_apply_edits" || req.Action == "workspace_transfer" || req.Action == "workspace_transfer_gc"
	if req.Action != "workspace_stat" && req.Action != "workspace_read" && req.Action != "workspace_write" && req.Action != "workspace_apply_edits" && req.Action != "workspace_transfer" && req.Action != "workspace_transfer_gc" && req.Action != "workspace_text_search" && req.Action != "workspace_php_index_manifest" {
		return fileError("invalid_action", "validation", errors.New("unsupported worker workspace action"))
	}
	if strings.TrimSpace(req.Workspace) == "" || (req.Action != "workspace_text_search" && req.Action != "workspace_php_index_manifest" && req.Action != "workspace_apply_edits" && req.Action != "workspace_transfer_gc" && strings.TrimSpace(req.Path) == "") {
		return fileError("invalid_workspace", "validation", errors.New("workspace and relative file path are required"))
	}
	if req.Root || req.Approval || req.Mode != 0 {
		return fileError("invalid_request", "validation", errors.New("workspace files always use worker authority without privilege/mode override"))
	}
	if req.Action == "workspace_php_index_manifest" {
		if req.Path != "" || req.Content != "" || req.FileVersion != "" || req.Limit != 0 || req.Offset != 0 {
			return fileError("php_index_invalid_request", "validation", errors.New("PHP index manifest accepts only the workspace"))
		}
	} else if req.Action == "workspace_text_search" {
		probe := workspaceFileOperation{Action: req.Action, Pattern: req.Pattern, SearchLimit: req.SearchLimit, SearchPaths: req.SearchPaths, Globs: req.Globs, Literal: req.Literal, SearchHidden: req.SearchHidden, TimeoutMS: req.TimeoutMS}
		if err := validateWorkerTextSearch(probe); err != nil {
			return fileError("invalid_text_search", "validation", err)
		}
	} else if req.Action == "workspace_transfer_gc" {
		if req.Path != "" || req.Content != "" || req.TransferOp != "" || req.TransferID != "" || req.ChunkBase64 != "" || req.Workspace != s.cfg.WorkspaceDir {
			return fileError("invalid_request", "validation", errors.New("sweeper takes only configured workspace root"))
		}
	} else if req.Action == "workspace_transfer" {
		if err := validateWorkspaceTransferRequest(req); err != nil {
			return fileError("invalid_transfer", "validation", err)
		}
	} else if req.Action == "workspace_apply_edits" {
		if len(req.WorkspaceEdits) == 0 {
			return fileError("invalid_edit_count", "validation", errors.New("invalid multi-file edit count"))
		}
	} else if write {
		if !utf8.ValidString(req.Content) {
			return fileError("invalid_content", "validation", errors.New("workspace write content must be valid UTF-8"))
		}
		if len(req.Content) > maxFileWriteBytes {
			return fileError("input_too_large", "validation", errors.New("workspace content exceeds limit"))
		}
		if req.MustNotExist == (req.FileVersion != "") {
			return fileError("invalid_precondition", "validation", errors.New("write requires exactly one of must_not_exist or file_version"))
		}
	} else if req.Action == "workspace_stat" {
		// The stat operation never accepts source bytes or range parameters.
		if req.Offset != 0 || req.Limit != 0 || req.Content != "" || req.MustNotExist {
			return fileError("invalid_request", "validation", errors.New("workspace_stat is metadata-only"))
		}
	} else if req.Offset < 0 || req.Limit < 0 || req.Limit > maxFileReadBytes {
		return fileError("invalid_range", "validation", errors.New("invalid bounded read offset or limit"))
	}
	if req.Action != "workspace_apply_edits" && req.Action != "workspace_transfer_gc" && req.Action != "workspace_text_search" && req.Action != "workspace_php_index_manifest" {
		if _, err := safeWorkspaceRelativeFile(req.Path); err != nil {
			return fileError("invalid_path", "validation", err)
		}
	}
	// Acquire the existing worker slot BEFORE serializing a potentially
	// multi-megabyte request: do not let concurrent authenticated calls consume
	// unbounded executor memory bypassing the command capacity limiter.
	var release func()
	if !allowWait || req.Action == "workspace_transfer_gc" {
		// Nested source checks and periodic cleanup are not queued clients.
		var admitted bool
		release, admitted = s.runs.acquire(false)
		if !admitted {
			return runCapacityResponse(false)
		}
	} else {
		var blocked *Response
		release, blocked = s.admitWorker(parent)
		if blocked != nil {
			return *blocked
		}
	}
	defer release()
	// Validate the exact serialized helper frame BEFORE required intent audit
	// and subprocess side effects. Raw UTF-8 content may expand in JSON.
	op := workspaceFileOperation{
		Action: req.Action, WorkspaceRoot: s.cfg.WorkspaceDir,
		TransferRoot: filepath.Join(s.cfg.StateDir, "worker-home", "transfers"),
		PrincipalID:  req.PrincipalID, PrincipalClass: req.PrincipalClass,
		TransferKey: req.TransferKey, TransferOp: req.TransferOp, TransferID: req.TransferID,
		ExpectedSize: req.ExpectedSize, SHA256: req.SHA256,
		ChunkBase64: req.ChunkBase64, ChunkSHA256: req.ChunkSHA256,
		TransferQuotaMiB:    s.cfg.EffectiveRuntime().TransferStagingMiB,
		TransferTTLSeconds:  s.cfg.EffectiveRuntime().TransferSessionTTLSeconds,
		TransferMaxSessions: s.cfg.EffectiveRuntime().TransferActiveSessions,
		Workspace:           req.Workspace, Path: req.Path,
		Offset: req.Offset, Limit: req.Limit, Content: req.Content,
		FileVersion: req.FileVersion, MustNotExist: req.MustNotExist,
		Edits: req.WorkspaceEdits, Pattern: req.Pattern, SearchLimit: req.SearchLimit,
		SearchPaths: req.SearchPaths, Globs: req.Globs, Literal: req.Literal, SearchHidden: req.SearchHidden,
		TimeoutMS: req.TimeoutMS,
	}
	if req.Action == "workspace_text_search" && allowWait {
		op.RequestID = req.RequestID
	}
	payload, err := json.Marshal(op)
	if err != nil {
		return fileError("invalid_request", "validation", err)
	}
	if len(payload) > maxWorkspaceHelperRequestBytes {
		return fileError("input_too_large", "resource", fmt.Errorf("serialized workspace helper request exceeds %d-byte frame", maxWorkspaceHelperRequestBytes))
	}
	auditStart := time.Now()
	if write {
		if blocked := s.beginActionAudit(req, req.Action, "worker", req.Workspace+"\x00"+req.Path, "workspace"); blocked != nil {
			return *blocked
		}
		defer func() {
			resp = s.finishActionAudit(req, req.Action, "worker", req.Workspace+"\x00"+req.Path, "workspace", auditStart, resp)
		}()
	}

	exe, err := os.Executable()
	if err != nil {
		return fileError("workspace_helper_unavailable", "state", err)
	}
	if s.workspaceHelperBinary != "" {
		exe = s.workspaceHelperBinary
	}
	helperTimeout := time.Duration(s.cfg.EffectiveRuntime().WorkspaceFileTimeoutSeconds) * time.Second
	if req.Action == "workspace_text_search" {
		helperTimeout = defaultWorkspaceSearchTimeout + 5*time.Second
		if req.TimeoutMS > 0 {
			helperTimeout = time.Duration(req.TimeoutMS)*time.Millisecond + 5*time.Second
		}
	}
	ctx, cancel := context.WithTimeout(parent, helperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "workspace-helper")
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = sanitizedCommandEnv(s.cfg.WorkspaceDir)
	if req.Action == "workspace_apply_edits" {
		deadline, _ := ctx.Deadline()
		cmd.Env = append(cmd.Env, workspaceEditDeadlineEnv+"="+strconv.FormatInt(deadline.UnixNano(), 10))
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The helper may run ripgrep. Cancel the entire worker process group,
	// not just its leader, on disconnect/timeout to avoid orphaned search.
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
		return fileError("worker_identity_unavailable", "policy", errors.New("executor cannot adopt configured worker identity"))
	}
	stdout := &boundedGitBuffer{limit: maxExecutorResponseBytes}
	stderr := &workspaceHelperDiagnosticBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	// A failed Start is definitive: no helper code executed and no workspace
	// mutation happened. Wait and invalid responses are different phases.
	if startErr := cmd.Start(); startErr != nil {
		failed := fileError("workspace_helper_start_failed", "process",
			fmt.Errorf("workspace helper did not start (%s): %w; inspect helper executable and worker permissions", req.Action, startErr))
		failed.Status = "helper_not_started"
		failed.Retryable = true // No helper process started; retry is side-effect safe after remediation.
		failed.ExitCode = -1
		failed.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		return failed
	}
	waitErr := cmd.Wait()
	helperFailure := func(stage string, cause error, uncertain bool) Response {
		message := fmt.Sprintf("workspace helper %s for %s: %v", stage, req.Action, cause)
		if uncertain {
			message += "; operation may have taken effect; inspect workspace state before retrying"
		} else {
			message += "; no workspace result was obtained; inspect helper and retry read-only inspection"
		}
		var failed Response
		if uncertain {
			failed = unknownFileCompletion(message, nil)
			failed.Status = "unknown"
		} else {
			failed = fileError("workspace_helper_failed", "process", errors.New(message))
			failed.Status = "helper_failed"
			failed.Retryable = true
		}
		failed.ExitCode = -1
		if cmd.ProcessState != nil {
			failed.ExitCode = cmd.ProcessState.ExitCode()
		}
		failed.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		// Native bytes seen and sanitized presentation bytes are different
		// units: masking may expand output, and cannot fabricate native bytes.
		var clipped int64
		failed.Output, clipped = secretoutput.BoundedDiagnosticText(stderr.String(), workspaceHelperDiagnosticBytes)
		failed.OutputEncoding = "utf-8"
		failed.BytesSeen = stderr.seen
		failed.BytesReturned = int64(len(failed.Output))
		failed.OmittedBytes = stderr.seen - int64(stderr.buf.Len()) + clipped
		failed.Truncated = failed.OmittedBytes > 0
		return failed
	}
	// CommandContext may return the context error even when a TERM-aware
	// child exited successfully. Accept only a complete, cleanly exited
	// edit-helper response; a forced kill, pipe failure or malformed frame
	// remains an uncertain mutation. Non-edit helper semantics are unchanged.
	cooperativeEdit := req.Action == "workspace_apply_edits" && cmd.ProcessState != nil &&
		cmd.ProcessState.Success() && ctx.Err() != nil &&
		(waitErr == nil || errors.Is(waitErr, ctx.Err()))
	if ((waitErr != nil || ctx.Err() != nil) && !cooperativeEdit) || stdout.overflow {
		switch {
		case ctx.Err() != nil:
			waitErr = errors.Join(waitErr, fmt.Errorf("helper context: %w", ctx.Err()))
		case stdout.overflow:
			waitErr = errors.Join(waitErr, errors.New("helper response exceeded bounded output"))
		}
		return helperFailure("exited without a verified response", waitErr, write)
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return helperFailure("returned invalid JSON response", err, write)
	}
	if cooperativeEdit && errors.Is(ctx.Err(), context.DeadlineExceeded) && resp.ErrorCode == "workspace_edit_interrupted" {
		// TERM and the child's same-host deadline can race; the parent
		// knows why its own cancellation was initiated.
		resp.ErrorCode, resp.ReasonCode, resp.TimedOut = "workspace_edit_deadline", "workspace_edit_deadline", true
	}
	if req.Action == "workspace_apply_edits" && resp.Output != "" && resp.OutputEncoding == "utf-8" {
		// The helper's exact per-file receipt is authoritative even if
		// retaining a text-client recovery artifact is not possible.
		// The helper deadline is not the caller's deadline. Use the
		// original request context to retain an exact stopped receipt.
		resp = s.retainWorkerReport(parent, resp)
	}
	if !write && resp.OK && s.audit != nil {
		// Read-only audit is diagnostic, never an authorization gate.
		// The pathname is fingerprinted; source content is not recorded.
		if auditErr := s.audit.Write(audit.Entry{
			Phase: "complete", Action: req.Action, Mode: "worker",
			Command: req.Workspace + "\x00" + req.Path, Success: audit.Bool(true),
			RequestID: req.RequestID, PrincipalID: req.PrincipalID,
			PrincipalClass: req.PrincipalClass, PrincipalName: req.PrincipalName,
		}); auditErr != nil {
			// Read-only logging is diagnostic, not an authorization gate.
			// The successful read stays successful, but hiding the failed
			// audit would mislead callers and hinder later diagnosis.
			markReadAuditFailure(&resp, auditErr)
		}
	}
	// Only direct client searches need text-only report recovery. Include
	// any observed diagnostic audit failure in the report before retention.
	if allowWait && req.Action == "workspace_text_search" {
		resp = s.retainSearchReport(parent, resp)
	}
	return resp
}

func safeWorkspaceRelativeFile(path string) (string, error) {
	if len(path) > 4096 || strings.IndexByte(path, 0) >= 0 || filepath.IsAbs(path) {
		return "", errors.New("file path must be a bounded relative path")
	}
	clean := filepath.Clean(path)
	for _, part := range strings.Split(clean, string(filepath.Separator)) {
		if part == ".git" {
			return "", errors.New("Git administrative files are not ordinary source files")
		}
	}
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("file path must remain within source files, outside Git administrative metadata")
	}
	return clean, nil
}

// RunWorkspaceFileHelper is an internal self-exec entry, before config loading.
// Security comes from the actual aiworker OS identity and Openat2 containment,
// not from a privileged in-process filesystem prefix check.
func RunWorkspaceFileHelper() int {
	editCtx := context.Background()
	if rawDeadline := os.Getenv(workspaceEditDeadlineEnv); rawDeadline != "" {
		ns, err := strconv.ParseInt(rawDeadline, 10, 64)
		if err != nil {
			return 2
		}
		signalCtx, stop := signal.NotifyContext(editCtx, syscall.SIGTERM)
		defer stop()
		var cancel context.CancelFunc
		editCtx, cancel = context.WithDeadline(signalCtx, time.Unix(0, ns))
		defer cancel()
	}
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, maxWorkspaceHelperRequestBytes+1))
	if err != nil {
		return 2
	}
	if len(raw) > maxWorkspaceHelperRequestBytes {
		// This is a known pre-execution rejection, not an unknown filesystem
		// completion. The parent validates the same bound before auditing.
		_ = json.NewEncoder(os.Stdout).Encode(fileError("input_too_large", "resource", errors.New("workspace helper wire frame exceeds limit")))
		return 0
	}
	var op workspaceFileOperation
	if err := json.Unmarshal(raw, &op); err != nil {
		return 2
	}
	// The helper opens only the configured private staging anchor before
	// installing Landlock; no client-selected workspace file is opened
	// until confinement is active. Unsupported kernels fail closed.
	var unlock func()
	var sandboxErr error
	if op.Action == "workspace_transfer" || op.Action == "workspace_transfer_gc" {
		selected := op.Workspace
		if op.Action == "workspace_transfer_gc" {
			selected = op.WorkspaceRoot
		}
		if sandboxErr = prepareWorkerTransferRoot(op.TransferRoot); sandboxErr == nil {
			unlock, sandboxErr = workerLandlockRestrictTransfer(op.WorkspaceRoot, selected, op.TransferRoot)
		}
	} else {
		unlock, sandboxErr = workerLandlockRestrict(op.WorkspaceRoot, op.Workspace, op.Action == "workspace_text_search")
	}
	if sandboxErr != nil {
		_ = json.NewEncoder(os.Stdout).Encode(fileError("workspace_sandbox_unavailable", "security", sandboxErr))
		return 0
	}
	defer unlock()
	var resp Response
	if op.Action == "workspace_php_index_manifest" {
		resp = workerPHPIndexManifest(op)
	} else if op.Action == "workspace_read" || op.Action == "workspace_stat" {
		resp = readWorkerWorkspaceFile(op)
	} else if op.Action == "workspace_write" {
		resp = writeWorkerWorkspaceFile(op)
	} else if op.Action == "workspace_apply_edits" {
		resp = applyWorkerWorkspaceEditsContext(editCtx, op, nil)
	} else if op.Action == "workspace_transfer" {
		resp = workerWorkspaceTransfer(op)
	} else if op.Action == "workspace_transfer_gc" {
		resp = workerWorkspaceTransferGC(op)
	} else if op.Action == "workspace_text_search" {
		resp = workerTextSearch(op)
	} else {
		return 2
	}
	if err := json.NewEncoder(os.Stdout).Encode(resp); err != nil {
		return 2
	}
	return 0
}

// Anchor both workspace and file resolution to directory descriptors. No
// symlink is followed, including intermediate components, and no traversal
// outside the configured Agent workspace can be resolved under concurrency.
func openWorkerWorkspace(op workspaceFileOperation) (*os.File, error) {
	if !filepath.IsAbs(op.WorkspaceRoot) || op.Workspace == "" || strings.IndexByte(op.WorkspaceRoot, 0) >= 0 {
		return nil, errors.New("configured workspace root is invalid")
	}
	root := filepath.Clean(op.WorkspaceRoot)
	selected := op.Workspace
	if !filepath.IsAbs(selected) {
		selected = filepath.Join(root, selected)
	}
	relative, err := filepath.Rel(root, filepath.Clean(selected))
	if err != nil || !withinPath(root, filepath.Clean(selected)) {
		return nil, errors.New("selected workspace is outside configured workspace")
	}
	rootFD, err := unix.Openat2(unix.AT_FDCWD, root, &unix.OpenHow{Flags: uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC), Resolve: unix.RESOLVE_NO_SYMLINKS})
	if err != nil {
		return nil, fmt.Errorf("open configured workspace: %w", err)
	}
	defer unix.Close(rootFD)
	fd, err := unix.Openat2(rootFD, relative, &unix.OpenHow{Flags: uint64(unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, fmt.Errorf("open selected workspace: %w", err)
	}
	return os.NewFile(uintptr(fd), selected), nil
}

func openWorkerParent(workspaceFD int, relative string) (*os.File, string, error) {
	clean, err := safeWorkspaceRelativeFile(relative)
	if err != nil {
		return nil, "", err
	}
	fd, err := unix.Openat2(workspaceFD, filepath.Dir(clean), &unix.OpenHow{Flags: uint64(unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return nil, "", fmt.Errorf("open worker file parent: %w", err)
	}
	return os.NewFile(uintptr(fd), filepath.Dir(clean)), filepath.Base(clean), nil
}

func readWorkerWorkspaceFile(op workspaceFileOperation) Response {
	if op.Action != "" && op.Action != "workspace_read" && op.Action != "workspace_stat" {
		// Empty Action remains an internal read-only helper convention
		// used by versioned batch-edit preflight, not an accepted wire
		// action: RunWorkspaceFileHelper dispatches only named actions.
		return fileError("invalid_action", "validation", errors.New("unsupported worker file inspection action"))
	}
	if op.Action == "workspace_stat" && (op.Offset != 0 || op.Limit != 0 || op.Content != "" || op.MustNotExist) {
		return fileError("invalid_request", "validation", errors.New("workspace_stat is metadata-only"))
	}
	if op.Action != "workspace_stat" && (op.Offset < 0 || op.Limit < 0 || op.Limit > maxFileReadBytes) {
		return fileError("invalid_range", "validation", errors.New("invalid worker read range"))
	}
	workspace, err := openWorkerWorkspace(op)
	if err != nil {
		return fileError("invalid_workspace", "validation", err)
	}
	defer workspace.Close()
	parent, base, err := openWorkerParent(int(workspace.Fd()), op.Path)
	if err != nil {
		return fileError("invalid_path", "validation", err)
	}
	defer parent.Close()
	// Opening O_RDONLY first could block forever on a FIFO or activate a device.
	// Inspect the inode via O_PATH before opening data under worker authority.
	fd, err := unix.Openat2(int(parent.Fd()), base, &unix.OpenHow{Flags: uint64(unix.O_PATH | unix.O_CLOEXEC), Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV})
	if err != nil {
		return fileError("file_unavailable", "io", err)
	}
	defer unix.Close(fd)
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return fileError("file_unavailable", "io", err)
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG {
		return fileError("unsupported_file_type", "validation", errors.New("workspace reads require regular files"))
	}
	if err := rejectPseudoFilesystem(fd); err != nil {
		return fileError("unsupported_file_type", "validation", err)
	}
	// Reopen the pinned regular inode, not the mutable pathname. Kernel
	// permission checks still apply to the unprivileged worker process.
	dataFD, err := unix.Open(fmt.Sprintf("/proc/self/fd/%d", fd), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fileError("file_unavailable", "io", err)
	}
	defer unix.Close(dataFD)
	var reopened unix.Stat_t
	if err := unix.Fstat(dataFD, &reopened); err != nil || !sameFileIdentity(before, reopened) {
		return fileError("file_changed", "conflict", errors.New("file changed during safe worker open"))
	}
	version := fileVersion(before)
	if op.FileVersion != "" && op.FileVersion != version {
		return fileError("file_changed", "conflict", errors.New("file changed before read"))
	}
	if op.Action == "workspace_stat" {
		// Check a second inode snapshot on the opened, read-authorized file.
		// No Pread, content decoding, MIME guesswork or byte allocation.
		if version != fileVersion(reopened) {
			return fileError("file_changed", "conflict", errors.New("file changed during metadata inspection"))
		}
		return Response{OK: true, Status: "metadata_only", OutputEncoding: "none", FileSize: int64Ptr(before.Size), FileVersion: version}
	}
	limit := op.Limit
	if limit == 0 {
		limit = maxFileReadBytes
	}
	raw := make([]byte, limit)
	n, err := unix.Pread(dataFD, raw, op.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return fileError("file_read_failed", "io", err)
	}
	raw = raw[:n]
	var after unix.Stat_t
	if err := unix.Fstat(dataFD, &after); err != nil {
		return fileError("file_unavailable", "io", err)
	}
	if version != fileVersion(after) {
		return fileError("file_changed", "conflict", errors.New("file changed during read"))
	}
	output, encoding := encodeOutputBytes(raw)
	if len(output) > maxFileEncodedBytes {
		return fileError("response_too_large", "resource", errors.New("encoded workspace read exceeds response limit"))
	}
	next := op.Offset + int64(n)
	omitted := int64(0)
	if next < before.Size {
		omitted = before.Size - next
	}
	return Response{OK: true, Status: "read", Output: output, OutputEncoding: encoding, BytesSeen: int64(n), BytesReturned: int64(n), FileSize: int64Ptr(before.Size), FileVersion: version, RequestedOffset: op.Offset, NextOffset: int64Ptr(next), EOF: boolPtr(next >= before.Size), OmittedBytes: omitted, Truncated: omitted > 0}
}

func writeWorkerWorkspaceFile(op workspaceFileOperation) Response {
	if !utf8.ValidString(op.Content) {
		return fileError("invalid_content", "validation", errors.New("workspace write content must be valid UTF-8"))
	}
	if len(op.Content) > maxFileWriteBytes {
		return fileError("input_too_large", "validation", errors.New("workspace file content exceeds write limit"))
	}
	if op.MustNotExist == (op.FileVersion != "") {
		return fileError("invalid_precondition", "validation", errors.New("require one write precondition"))
	}
	workspace, err := openWorkerWorkspace(op)
	if err != nil {
		return fileError("invalid_workspace", "validation", err)
	}
	defer workspace.Close()
	parent, base, err := openWorkerParent(int(workspace.Fd()), op.Path)
	if err != nil {
		return fileError("invalid_path", "validation", err)
	}
	defer parent.Close()
	parentFD := int(parent.Fd())
	if err := rejectPseudoFilesystem(parentFD); err != nil {
		return fileError("unsupported_file_type", "validation", err)
	}
	original, exists, err := destinationState(parentFD, base)
	if err != nil {
		return fileError("unsafe_file_type", "validation", err)
	}
	if op.MustNotExist && exists {
		return fileError("file_exists", "conflict", errors.New("destination already exists"))
	}
	if op.FileVersion != "" && (!exists || op.FileVersion != fileVersion(original)) {
		return fileError("file_changed", "conflict", errors.New("destination has changed"))
	}
	mode := uint32(0644)
	if exists {
		mode = original.Mode & 0777
	}
	tempFD, tempName, err := createTempFileAt(parentFD)
	if err != nil {
		return fileError("file_write_failed", "io", err)
	}
	tempOwned := true
	defer func() {
		_ = unix.Close(tempFD)
		if tempOwned {
			_ = unix.Unlinkat(parentFD, tempName, 0)
		}
	}()
	if err = writeAllFD(tempFD, []byte(op.Content)); err != nil {
		return fileError("file_write_failed", "io", err)
	}
	if err = unix.Fchmod(tempFD, mode); err != nil {
		return fileError("file_write_failed", "io", err)
	}
	if err = unix.Fsync(tempFD); err != nil {
		return fileError("file_write_failed", "io", err)
	}
	var prepared unix.Stat_t
	if err = unix.Fstat(tempFD, &prepared); err != nil {
		return fileError("file_write_failed", "io", err)
	}
	current, currentExists, err := destinationState(parentFD, base)
	if err != nil {
		return fileError("unsafe_file_type", "validation", err)
	}
	if exists && (!currentExists || !sameFileSnapshot(original, current)) {
		return fileError("file_changed", "conflict", errors.New("destination changed before commit"))
	}
	if !exists && currentExists {
		return fileError("file_changed", "conflict", errors.New("destination appeared before commit"))
	}
	if exists {
		if err = unix.Renameat2(parentFD, tempName, parentFD, base, unix.RENAME_EXCHANGE); err != nil {
			return fileError("file_write_failed", "io", err)
		}
		tempOwned = false // temp name now references displaced user data; never unlink blindly.
		displaced, found, inspectErr := pathState(parentFD, tempName)
		if inspectErr != nil || !found {
			return unknownFileCompletion("displaced file state cannot be verified", nil)
		}
		if !sameFileCommitState(original, displaced) {
			if err := rollbackExistingExchange(parentFD, base, tempName, prepared, displaced); err != nil {
				return unknownFileCompletion("concurrent replacement raced with commit; rollback unproven", nil)
			}
			tempOwned = true
			return fileError("file_changed", "conflict", errors.New("destination changed during commit"))
		}
		if err = unix.Unlinkat(parentFD, tempName, 0); err != nil {
			return unknownFileCompletion("displaced file cleanup failed", &prepared)
		}
	} else {
		if err = unix.Renameat2(parentFD, tempName, parentFD, base, unix.RENAME_NOREPLACE); err != nil {
			if errors.Is(err, unix.EEXIST) {
				return fileError("file_changed", "conflict", errors.New("destination appeared during commit"))
			}
			return fileError("file_write_failed", "io", err)
		}
		tempOwned = false
	}
	final, exists, err := destinationState(parentFD, base)
	if err != nil || !exists || !sameFileIdentity(prepared, final) {
		return unknownFileCompletion("committed workspace file identity cannot be proven", nil)
	}
	if err = unix.Fsync(parentFD); err != nil {
		return unknownFileCompletion("committed worker file directory sync failed", &final)
	}
	confirmed, exists, err := destinationState(parentFD, base)
	if err != nil || !exists || !sameFileIdentity(prepared, confirmed) {
		return unknownFileCompletion("workspace file changed after directory sync", nil)
	}
	return Response{OK: true, Status: "written", FileSize: int64Ptr(confirmed.Size), FileVersion: fileVersion(confirmed)}
}
