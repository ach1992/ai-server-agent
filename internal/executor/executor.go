package executor

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/policy"
)

type Server struct {
	cfg                               config.Config
	token                             string
	buildVersion                      string
	guard                             *policy.Guard
	audit                             *audit.Logger
	auditWriteHook                    func(string) error // test-only pre-action failure injection
	auditBeforeCompletionHook         func()             // test-only completion-path failure/interleaving injection
	workerUID                         uint32
	workerGID                         uint32
	agentUID                          uint32 // privileged Executor socket/credential peer identity
	agentGID                          uint32
	browserUID                        uint32 // dedicated isolated Browser account; never the worker/Agent identity
	browserGID                        uint32
	runs                              *runLimiter
	sessions                          *stdioSessionBroker
	phpIndexMu                        sync.Mutex              // single fresh index/build/lookup at a time; bounded, no second broker
	terminalAdmissionMu               sync.Mutex              // serializes disk-backed terminal capacity and scope creation
	browserAdmission                  browserSessionAdmission // shared, isolated and maintenance admission
	serviceSSHBinary                  string                  // private native client test fixture; production uses /usr/bin/ssh
	serviceSSHPassBinary              string                  // private native client test fixture; production uses /usr/bin/sshpass
	servicePSQLBinary                 string                  // private native client test fixture; production uses /usr/bin/psql
	serviceMySQLBinary                string                  // private native client test fixture; production uses /usr/bin/mysql
	browserNodeBinary                 string                  // test-only private fixture override; production always uses root-owned pinned Node
	browserRunTerminateTestHook       func(int) (bool, error) // private one-shot Browser uncertain-stop test hook
	browserKillTestHook               func() error            // private root-fixture pause/fault, never public API
	managedWatchMu                    sync.Mutex
	managedWatching                   map[string]bool // active or queued native-operation observers
	managedWatchQueue                 []nativeWatchTicket
	managedWatchActive                int
	managedWatchObserveTestHook       func(context.Context, string) bool // test-only bounded observer scheduler fixture
	jobsMu                            sync.Mutex
	jobStartPublication               atomic.Uint64                            // even: stable; odd: publishing started under jobsMu
	jobReserveMu                      sync.Mutex                               // serializes lazy-growth observation and publication
	jobReserveClaims                  map[string]string                        // nil until initial observation; only outstanding growth locators thereafter
	jobRingAllocateTestHook           func(int, int64) error                   // deterministic unsupported-fallocate fixture
	syncSpoolMu                       sync.Mutex                               // short, shared persistent-Job/sync-spool disk admission
	syncSpoolWaitTestHook             func()                                   // deterministic observation of a contended spool lock
	syncSpoolReserveCheckTestHook     func(string, int64) (bool, int64, error) // private deterministic disk-pressure fixture
	jobUnknownBeforeWriteTestHook     func()                                   // test-only deterministic status reconciliation interleaving
	lifecycleLockPath                 string
	fileWriteHooks                    *fileWriteTestHooks
	workspaceHooks                    *workspaceTestHooks
	structuralSearchBinary            string                                                    // test-only override; production resolves trusted ast-grep paths
	localMCPHelperBinary              string                                                    // test-only original worker helper fixture
	workspaceHelperBinary             string                                                    // test-only compiled Agent binary; production self-executes
	terminalBinary                    string                                                    // test-only isolated tmux fixture; production uses /usr/bin/tmux
	terminalScopeStartTestHook        func(Request, string, *tmuxTerminalState, []string) error // test-only fault
	terminalScopeStopTestHook         func(string) error                                        // test-only exact-scope stop fault
	terminalActivePublishTestHook     func(*tmuxTerminalState) error                            // test-only post-scope/pre-ACTIVE fault
	runtimeActiveMu                   sync.Mutex
	runtimeActivePaths                map[string]string                   // revalidated locators for the bounded active PID1 set only
	runtimeClaimReadTestHook          func(context.Context, string) error // deterministic progressive enumeration fixture
	runtimeListObservationTimeoutTest time.Duration                       // test-only passive inventory deadline override
	runtimeTerminalVerifyTestHook     func(context.Context, string) error // test-only passive terminal verifier
	goplsBinary                       string                              // test-only Go language server fixture
	ts7Binary                         string                              // test-only native TS 7 language server fixture
	tyBinary                          string                              // test-only native Python ty language server fixture
	bashNodeBinary                    string                              // test-only Bash LSP Node executable fixture
	bashCLIBinary                     string                              // test-only Bash LSP trusted JS entrypoint fixture
	bashShellcheckBinary              string                              // test-only Bash LSP ShellCheck executable fixture
	webNodeBinary                     string                              // test-only HTML/CSS LSP Node executable fixture
	webHTMLCLIBinary                  string                              // test-only HTML LSP entrypoint fixture
	webCSSCLIBinary                   string                              // test-only CSS LSP entrypoint fixture
	sqlNodeBinary                     string                              // test-only SQL LSP Node executable fixture
	sqlCLIBinary                      string                              // test-only SQL LSP entrypoint fixture
	rustAnalyzerBinary                string                              // test-only pinned native rust-analyzer fixture
	rustCompilerBinary                string                              // test-only pinned native rustc fixture
	rustSysrootDir                    string                              // test-only Rust toolchain/sysroot fixture
	phpBinary                         string                              // test-only recognized system PHP fixture
	phpActorPHAR                      string                              // test-only pinned Phpactor artifact fixture
	environmentGoSystemPath           string                              // test-only Go discovery path; empty uses fixed safeCommandPath
	environmentProbeRemoveAll         func(string) error                  // test-only cleanup fault injection; nil uses os.RemoveAll
	codeTargetSnapshotHook            func()                              // test-only interleaving: alter target after LSP overlay snapshot
	dlvBinary                         string                              // test-only Delve DAP fixture; production uses admin-owned binary
	pythonDebugpyBinary               string                              // test-only recognized Python interpreter fixture
	pythonDebugpyModules              string                              // test-only unprivileged verified wheel fixture
	javascriptDAPNode                 string                              // test-only JS adapter Node fixture
	javascriptDAPCLI                  string                              // test-only JS adapter entrypoint fixture
	javascriptDAPBrowserBinary        string                              // test-only pinned local Chromium fixture
	rustLLDBDAPBinary                 string                              // test-only known LLDB-DAP executable fixture
	phpDAPNodeBinary                  string                              // test-only trusted Node fixture
	phpDAPCLIBinary                   string                              // test-only verified PHP adapter entrypoint
	phpDAPNativeBinary                string                              // test-only recognized PHP interpreter
	phpDAPXdebugModule                string                              // test-only native Xdebug extension
}

func NewServer(cfg config.Config, token, buildVersion string) (*Server, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("executor token is empty")
	}
	u, err := user.Lookup(cfg.WorkerUser)
	if err != nil {
		return nil, fmt.Errorf("lookup worker user: %w", err)
	}
	uid64, _ := strconv.ParseUint(u.Uid, 10, 32)
	gid64, _ := strconv.ParseUint(u.Gid, 10, 32)
	// Existing CI/source-only and older installations must still start and
	// retain shared Browser/worker operations. The isolated launch fails
	// closed if dedicated Browser and Agent identities cannot be proved.
	// Numeric Linux permissions, not account names, protect the Executor
	// socket and its root:aiagent credential material.
	var agentUID, agentGID, browserUID, browserGID uint64
	if agentUser, lookupErr := user.Lookup(cfg.AgentUser); lookupErr == nil {
		agentUID, _ = strconv.ParseUint(agentUser.Uid, 10, 32)
		agentGID, _ = strconv.ParseUint(agentUser.Gid, 10, 32)
	}
	if browserUser, lookupErr := user.Lookup("aibrowser"); lookupErr == nil {
		browserUID, _ = strconv.ParseUint(browserUser.Uid, 10, 32)
		browserGID, _ = strconv.ParseUint(browserUser.Gid, 10, 32)
	}
	if !distinctIsolatedBrowserIdentity(uint32(browserUID), uint32(browserGID),
		uint32(uid64), uint32(gid64), uint32(agentUID), uint32(agentGID)) {
		browserUID, browserGID = 0, 0
	}
	// A named group may not equal an account's primary GID on hosts with
	// pre-existing NSS entries. Reject aliases to either protected group,
	// including the actual aiagent socket/credential group.
	for _, groupName := range []string{cfg.AgentUser, cfg.WorkerUser, "aibrowser"} {
		group, groupErr := user.LookupGroup(groupName)
		if groupErr != nil {
			browserUID, browserGID = 0, 0
			break
		}
		namedGID, parseErr := strconv.ParseUint(group.Gid, 10, 32)
		if parseErr != nil || namedGID == 0 ||
			(groupName == "aibrowser" && namedGID != browserGID) ||
			(groupName != "aibrowser" && namedGID == browserGID) {
			browserUID, browserGID = 0, 0
			break
		}
	}
	protected := []string{"ai-server-agent", "/usr/local/bin/ai-server-agent", "/etc/ai-server-agent", cfg.StateDir, cfg.LogDir, cfg.ExecutorSocket, cfg.ListenAddress}
	// Reconcile surviving lazy captures on the first audit admission. Ordinary
	// physically allocated rings consume free blocks and require no extra floor.
	s := &Server{
		cfg:               cfg,
		token:             token,
		buildVersion:      buildVersion,
		guard:             policy.New(protected),
		workerUID:         uint32(uid64),
		workerGID:         uint32(gid64),
		agentUID:          uint32(agentUID),
		agentGID:          uint32(agentGID),
		browserUID:        uint32(browserUID),
		browserGID:        uint32(browserGID),
		runs:              newRunLimiterForSlots(cfg.EffectiveRuntime().WorkerCommandSlots),
		sessions:          newStdioSessionBrokerForSlots(cfg.EffectiveRuntime().StdioSessionSlots),
		lifecycleLockPath: lifecycleManagementLockPath,
	}
	s.audit = audit.NewWithKeyAndReserveProvider(filepath.Join(cfg.LogDir, "audit.jsonl"), filepath.Join(filepath.Dir(cfg.ExecutorToken), "audit-fingerprint.key"), s.auditJobStorageReserve)
	return s, nil
}

func (s *Server) Serve() error {
	_ = os.Remove(s.cfg.ExecutorSocket)
	if err := os.MkdirAll(filepath.Dir(s.cfg.ExecutorSocket), 0750); err != nil {
		return err
	}
	ln, err := net.Listen("unix", s.cfg.ExecutorSocket)
	if err != nil {
		return err
	}
	defer ln.Close()
	// Only files marked as interrupted synchronous transcripts are retired
	// at startup. Normal persistent Jobs and complete output stay untouched.
	if _, err := os.Lstat(filepath.Join(s.cfg.StateDir, "jobs")); err == nil {
		jobsDir, _, stateErr := s.ensureJobState()
		if stateErr != nil {
			return fmt.Errorf("inspect Job state on Executor startup: %w", stateErr)
		}
		if err := s.cleanupInterruptedSyncSpools(jobsDir); err != nil {
			return fmt.Errorf("reconcile interrupted synchronous output: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect Job state directory on Executor startup: %w", err)
	}
	if err := os.Chmod(s.cfg.ExecutorSocket, 0660); err != nil {
		return err
	}
	if g, err := user.LookupGroup(s.cfg.AgentUser); err == nil {
		if gid, er := strconv.Atoi(g.Gid); er == nil {
			_ = os.Chown(s.cfg.ExecutorSocket, 0, gid)
		}
	}
	sweepContext, stopSweep := context.WithCancel(context.Background())
	defer stopSweep()
	go s.runTransferSweepLoop(sweepContext)
	s.resumeNativeOperations()
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.handle(c)
	}
}

func (s *Server) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(executorConnectionTimeout))
	var req Request
	if err := json.NewDecoder(io.LimitReader(c, maxExecutorRequestBytes)).Decode(&req); err != nil {
		_, _ = c.Write(encodeExecutorResponse(Response{Error: "invalid request: " + err.Error(), GeneratedAt: time.Now().UTC()}))
		return
	}
	ctx, cancel := connectionContext(c)
	defer cancel()
	if !isStartJobAction(req.Action) {
		req.OperationID = ""
	}
	if err := ensureRequestCorrelation(&req); err != nil {
		_, _ = c.Write(encodeExecutorResponse(Response{Error: "invalid correlation metadata: " + err.Error(), ReasonCode: "invalid_correlation", ErrorCode: "invalid_correlation", ErrorClass: "validation", GeneratedAt: time.Now().UTC()}))
		return
	}
	resp := s.dispatchContext(ctx, req)
	if resp.RequestID == "" {
		resp.RequestID = req.RequestID
	}
	if resp.OperationID == "" {
		resp.OperationID = req.OperationID
	}
	resp.GeneratedAt = time.Now().UTC()
	_, _ = c.Write(encodeExecutorResponse(resp))
}

func (s *Server) auth(tok string) bool {
	a := []byte(strings.TrimSpace(tok))
	b := []byte(s.token)
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

func (s *Server) dispatch(req Request) Response {
	if !s.auth(req.Token) {
		return Response{Error: "unauthorized"}
	}
	switch req.Action {
	case "executor_identity":
		return s.processIdentityResponse()
	case "service_access":
		return s.serviceAccessAction(context.Background(), req)
	case "service_use":
		return s.serviceUseAction(context.Background(), req)
	case "managed_environment":
		return s.managedEnvironmentAction(context.Background(), req)
	case "run", "run_program":
		return s.run(req)
	case "local_mcp":
		return s.localMCPAction(context.Background(), req)
	case "start_job", JobPlanStartAction:
		return s.startJob(req)
	case "runtime_list":
		return s.runtimeList(req)
	case "job_status", JobPlanStatusAction:
		return s.jobStatus(req)
	case "job_output", JobPlanOutputAction:
		return s.jobOutput(req)
	case "job_stop":
		return s.jobStop(req)
	case "read_file":
		return s.readFile(req)
	case "write_file":
		return s.writeFile(req)
	case "workspace_stat", "workspace_read", "workspace_write", "workspace_apply_edits", "workspace_text_search":
		return s.clientWorkspaceFile(context.Background(), req)
	case "workspace_search":
		return s.workspaceSearchContext(context.Background(), req)
	case "repository_environment":
		return s.repositoryEnvironmentContext(context.Background(), req)
	case "repository_discover":
		return s.repositoryDiscoverContext(context.Background(), req)
	case "repository_inspect":
		return s.repositoryInspectContext(context.Background(), req)
	case "worktree_create":
		return s.worktreeCreateContext(context.Background(), req)
	case "worktree_remove":
		return s.worktreeRemoveContext(context.Background(), req)
	case "code_inspect":
		return s.codeInspect(context.Background(), req)
	case "code_project_inspect":
		return s.codeProjectInspect(context.Background(), req)
	case "debug_adapter_status", "debug_launch", "debug_action", "debug_status", "debug_stop":
		return s.debugAction(context.Background(), req)
	case "terminal_open", "terminal_read", "terminal_write", "terminal_interrupt", "terminal_resize", "terminal_close", "terminal_reconnect":
		return s.terminalAction(req)
	case "browser_admission_status":
		return s.browserAdmissionResponse()
	case "browser_session_open", "browser_session_credential_login", "browser_session_flow", "browser_session_script", "browser_session_capture", "browser_session_trace", "browser_session_image", "browser_session_status", "browser_session_close":
		return s.browserSessionAction(context.Background(), req)
	default:
		return Response{Error: "unknown action"}
	}
}

const safeCommandPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// executionPath is for explicitly authorized command execution, not passive
// discovery, trusted adapters, or the root-owned tmux server. Preserve existing
// system-tool precedence; Rustup/Cargo's ordinary per-user install is a fallback.
func executionPath(home string, root bool) string {
	if root || !filepath.IsAbs(home) || strings.ContainsRune(home, os.PathListSeparator) {
		return safeCommandPath
	}
	return safeCommandPath + string(os.PathListSeparator) + filepath.Join(home, ".cargo", "bin")
}

func sanitizedCommandEnv(home string) []string {
	return commandEnv(home, safeCommandPath)
}

func commandEnv(home, path string) []string {
	return []string{
		"HOME=" + home,
		"PATH=" + path,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"AI_SERVER_AGENT=1",
	}
}

func newShellCommand(command, home, dir string) *exec.Cmd {
	return newShellCommandContext(context.Background(), command, home, dir, safeCommandPath)
}

func (s *Server) command(req Request) (*exec.Cmd, policy.Decision) {
	return s.commandContext(context.Background(), req)
}

func (s *Server) run(req Request) Response {
	return s.runContext(context.Background(), req)
}

func trustedDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("trusted path is not a real directory: %s", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("trusted directory is not owned by executor uid: %s", path)
	}
	if fi.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("trusted directory is group/other writable: %s", path)
	}
	return nil
}

func createJobFile(path string, uid, gid uint32) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0640)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chown(int(uid), int(gid)); err != nil {
		return err
	}
	return f.Chmod(0640)
}

func (s *Server) openJobFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("job path is not a regular file: %s", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid != 0 && st.Uid != s.workerUID) {
		f.Close()
		return nil, fmt.Errorf("job file has an unexpected owner: %s", path)
	}
	if fi.Mode().Perm()&0002 != 0 {
		f.Close()
		return nil, fmt.Errorf("job file is world-writable: %s", path)
	}
	return f, nil
}

// workerCommandWorkspace selects a canonical existing CWD. No Git discovery
// or filesystem isolation is implied by the selected working directory.
func (s *Server) workerCommandWorkspace(input string) (string, error) {
	if input == "" {
		return s.workspaceRoot()
	}
	return s.workspacePath(input, true)
}

func (s *Server) startJob(req Request) Response {
	return s.startJobBounded(req)
}
func (s *Server) jobStatus(req Request) (resp Response) {
	// Preserve the legacy status/native diagnostic text while exposing one
	// machine-readable lifecycle. A successful probe is not a job exit.
	defer func() {
		resp.JobState = jobLifecycle(resp)
		if _, err := safeID(req.JobID); err == nil && resp.JobID == "" {
			resp.JobID = req.JobID
		}
		if resp.JobState != "completed" {
			resp.ExitCode = -1
		}
	}()
	resp = s.jobStatusBase(req)
	if _, err := safeID(req.JobID); err != nil || resp.JobPlan != nil {
		return resp
	}
	paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), req.JobID)
	if !isPlanJobID(req.JobID) && !s.hasPlanManifest(paths) {
		if req.Action == JobPlanStatusAction || req.StageID != "" || req.StageAfter != 0 || req.Limit != 0 {
			return fileError("job_plan_evidence_unavailable", "state", errors.New("no retained execution plan for this job"))
		}
		return resp
	}
	c, found, err := s.planClaim(req.JobID)
	if err != nil {
		return unknownPlanResponse(req.JobID, "protected plan claim unavailable: "+err.Error())
	}
	if !found {
		return unknownPlanResponse(req.JobID, "protected plan claim unavailable; aggregate completion cannot be proven")
	}
	return s.attachPlanStatus(resp, req, c)
}
func (s *Server) jobStatusBase(req Request) Response {
	id, err := safeID(req.JobID)
	if err != nil {
		return Response{Error: err.Error(), ReasonCode: "invalid_job_id", ErrorCode: "invalid_job_id", ErrorClass: "validation"}
	}
	// start_job/replay/retention already hold this lock. Serialize stop with
	// status reconciliation; the separate runner shares the status inode flock.
	if err := s.lockJobState(context.Background()); err != nil {
		return jobStateBusyResponse("job_status", id, err)
	}
	defer s.jobsMu.Unlock()
	jobsDir := filepath.Join(s.cfg.StateDir, "jobs")
	paths := jobPathsFor(jobsDir, id)
	if terminal, found := s.jobTerminalReplayResponseForRequest(paths.status, id, req); found {
		return terminal
	}

	started, err := s.jobStarted(paths.started)
	if err != nil {
		return jobStateError("job_status_unavailable", err)
	}
	accepted := started
	if !accepted {
		accepted, err = jobHasStartedClaim(filepath.Join(jobsDir, "claims"), id)
		if err != nil {
			return jobStateError("job_status_unavailable", err)
		}
	}
	if accepted {
		active, err := jobUnitActive(id)
		if err != nil {
			return jobStateError("job_status_unavailable", err)
		}
		if !active {
			if err := s.markJobStatusUnknownIfEmpty(paths.status); err != nil {
				return jobStateError("job_status_unavailable", err)
			}
			if err := removeTerminalCommandHandoff(paths.command); err != nil {
				return jobStateError("job_status_unavailable", err)
			}
			terminal, _ := s.jobTerminalReplayResponseForRequest(paths.status, id, req)
			return terminal
		}
	}

	unit := "ai-job-" + id
	result, er := runBoundedJobSystemd(context.Background(), jobSystemdProbeTimeout, "systemctl", "show", unit, "--property=ActiveState,SubState,ExecMainStatus,MainPID", "--no-pager")
	if er != nil {
		resp := Response{Error: er.Error(), ReasonCode: "job_status_unavailable", ErrorCode: "job_status_unavailable", ErrorClass: "state"}
		applyOutputResult(&resp, result)
		return resp
	}
	resp := Response{OK: true, Status: strings.TrimSpace(result.Output)}
	applyOutputResult(&resp, result)
	return resp
}
func (s *Server) jobStop(req Request) (resp Response) {
	id, err := safeID(req.JobID)
	if err != nil {
		return Response{Error: err.Error(), ReasonCode: "invalid_job_id", ErrorCode: "invalid_job_id", ErrorClass: "validation"}
	}
	req.JobID = id
	auditStarted := time.Now()
	if blocked := s.beginActionAudit(req, "job_stop", "root", "", ""); blocked != nil {
		return *blocked
	}
	defer func() {
		resp = s.finishActionAudit(req, "job_stop", "root", "", "", auditStarted, resp)
	}()
	// Include lock acquisition in the overall stop deadline. A stalled
	// status/replay/start operation cannot keep a different Job unstoppable.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), jobSystemdStopTimeout)
	defer stopCancel()
	if err := s.lockJobState(stopCtx); err != nil {
		return jobStateBusyResponse("job_stop", id, err)
	}
	defer s.jobsMu.Unlock()

	// A data recovery ID does not identify a process to stop.
	paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), id)
	if status, _, err := s.readJobStatusValue(paths.status); err == nil {
		if artifact, artifactErr := s.hasRetainedArtifact(paths, status); artifactErr != nil {
			return jobStateError("job_status_unavailable", artifactErr)
		} else if artifact {
			return retainedArtifactResponse(id)
		}
	}

	// systemctl stop can be interrupted after PID1 has observed the action.
	// Such an outcome is unknown, never proof of successful termination.
	result, er := runBoundedJobSystemd(stopCtx, jobSystemdStopTimeout, "systemctl", "stop", "ai-job-"+id)
	if er != nil {
		if stopCtx.Err() != nil || errors.Is(er, context.DeadlineExceeded) || errors.Is(er, exec.ErrWaitDelay) {
			resp = unknownJobLaunchResponse(id, "systemd job stop timed out; unit termination has not been verified")
			applyOutputResult(&resp, result)
			return resp
		}
		// --collect can unload an interrupted plan before the explicit stop.
		// Only a protected, previously started plan and an affirmative exact
		// absent-unit observation qualify for reconciliation. Keep the original
		// stop error for all other failures, and still verify inactivity below.
		claim, found, claimErr := s.planClaim(id)
		absent := false
		if claimErr == nil && found && claim.State == "started" {
			probe, probeErr := runBoundedJobSystemd(stopCtx, jobSystemdProbeTimeout, "systemctl", "show", "ai-job-"+id, "--property=LoadState", "--value", "--no-pager")
			absent = probeErr == nil && !probe.Truncated && strings.TrimSpace(probe.Output) == "not-found"
		}
		if !absent || stopCtx.Err() != nil {
			resp = Response{Error: er.Error(), ReasonCode: "job_stop_failed", ErrorCode: "job_stop_failed", ErrorClass: "process", JobID: id}
			applyOutputResult(&resp, result)
			return resp
		}
	}
	active, verifyErr := jobUnitActiveContext(stopCtx, id)
	if verifyErr != nil || active {
		reason := "job unit remains active after stop"
		if verifyErr != nil {
			reason = "job termination cannot be verified: " + verifyErr.Error()
		}
		resp = unknownJobLaunchResponse(id, reason)
		applyOutputResult(&resp, result)
		return resp
	}
	// Verify the existing runner status record is a safe regular file
	// before recording privileged stop evidence; never follow symlinks.
	statusPath := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), id).status
	status, _, statusErr := s.readJobStatusValue(statusPath)
	if statusErr != nil && !os.IsNotExist(statusErr) {
		resp = unknownJobLaunchResponse(id, "job unit is inactive but status evidence is unsafe: "+statusErr.Error())
		applyOutputResult(&resp, result)
		return resp
	}
	if err := s.recordVerifiedJobStop(id, statusErr == nil); err != nil {
		resp = unknownJobLaunchResponse(id, "job unit is inactive, but protected stop evidence could not be saved: "+err.Error())
		applyOutputResult(&resp, result)
		return resp
	}
	resp = Response{OK: true, JobID: id, Status: "stopped", ExitCode: -1}
	// The runner's genuine numeric exit, when available, must be preserved.
	if status != "" && status != jobStatusUnknown && status != jobStatusStopped {
		terminal := s.jobTerminalResponse(statusPath, status, id)
		resp.ExitCode, resp.Signal, resp.ProcessStarted = terminal.ExitCode, terminal.Signal, terminal.ProcessStarted
		if !terminal.OK {
			// A verified stop and incomplete terminal evidence are distinct.
			resp.OperatorHint = terminal.Error
		}
	}
	applyOutputResult(&resp, result)
	return resp
}
func (s *Server) jobOutput(req Request) Response {
	return s.jobOutputBounded(req)
}
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
func limit(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n[output truncated]"
}
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func safeID(s string) (string, error) {
	if s == "" {
		return "", errors.New("job_id required")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return "", errors.New("invalid job_id")
		}
	}
	return s, nil
}

func ClientCall(socket, token string, req Request) (Response, error) {
	return ClientCallContext(context.Background(), socket, token, req)
}
