package executor

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/policy"
)

const (
	maxActivePersistentJobs           = 64 // hard bound; configured default is six
	maxActivePersistentServices       = 64 // hard bound; configured default is three
	maxCompletedJobArtifacts          = config.DefaultJobRetainedSets
	maxFailedJobClaims                = maxCompletedJobArtifacts
	maxPersistentJobClaims            = 2*maxCompletedJobArtifacts + maxActivePersistentJobs + maxActivePersistentServices
	maxJobLogBytes              int64 = config.DefaultJobCaptureMiB << 20
	jobLogHeaderSize                  = 32
	maxOperationIDBytes               = 128
	systemdOutputLimit                = 64 << 10
	jobSystemdProbeTimeout            = 4 * time.Second
	jobSystemdLaunchTimeout           = 25 * time.Second
	jobSystemdStopTimeout             = 25 * time.Second
	jobStateLockTimeout               = 5 * time.Second
	jobSystemdWaitDelay               = 750 * time.Millisecond
	jobRunnerFailureExit              = 125
	jobStateOverheadBytes       int64 = 64 << 20
	lifecycleManagementLockPath       = "/run/lock/ai-server-agent/management.lock"
)

var jobLogMagic = [8]byte{'A', 'I', 'S', 'A', 'J', 'L', '0', '1'}

const jobStatusUnknown = "unknown"
const jobStatusStopped = "stopped"
const jobArtifactRecord = "retained-artifact-v1"

// A stalled systemd operation must not hold jobsMu indefinitely. Keep
// the synchronization needed for protected claims and runner status, but
// give every caller a bounded, retryable path when another Job is busy.
func (s *Server) lockJobState(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, jobStateLockTimeout)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.jobsMu.TryLock() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func jobStateBusyResponse(operation, jobID string, err error) Response {
	return Response{
		Error:      fmt.Sprintf("%s could not acquire Job state lock within %s: %v; retry after the other operation finishes", operation, jobStateLockTimeout, err),
		ReasonCode: "job_state_unavailable", ErrorCode: "job_state_unavailable",
		ErrorClass: "state", Status: "busy", Retryable: true, JobID: jobID,
	}
}

// Systemd calls share a bounded collector and independent deadlines. A
// disconnected client does not cancel durable launch/stop reconciliation.
func runBoundedJobSystemd(parent context.Context, timeout time.Duration, program string, args ...string) (boundedOutputResult, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	out := newBoundedOutputCollector(systemdOutputLimit)
	cmd := exec.CommandContext(ctx, program, args...)
	// A child inheriting stdout must not keep Cmd.Wait alive after the
	// systemd process exits or is killed by the context deadline.
	cmd.WaitDelay = jobSystemdWaitDelay
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	result := out.Result()
	if ctx.Err() != nil {
		return result, fmt.Errorf("%s operation exceeded its deadline: %w", program, ctx.Err())
	}
	return result, err
}

type jobPaths struct {
	command       string
	log           string
	stderr        string
	programStatus string
	planManifest  string
	planJournal   string
	status        string
	started       string
}

type jobClaim struct {
	Version        int    `json:"version"`
	JobID          string `json:"job_id"`
	Fingerprint    string `json:"fingerprint"`
	State          string `json:"state"`
	CreatedAt      string `json:"created_at"`
	PrincipalID    string `json:"principal_id,omitempty"`
	PrincipalClass string `json:"principal_class,omitempty"`
	Root           bool   `json:"root,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Label          string `json:"label,omitempty"`
	// Root Executor proof; never sourced from a worker-writable .status file.
	CaptureBytes    int64 `json:"capture_bytes,omitempty"` // Root-owned admission-time stream capacity; zero denotes a legacy claim.
	CaptureStreams  int   `json:"capture_streams,omitempty"`
	PlanStages      int   `json:"plan_stages,omitempty"`
	VerifiedStopped bool  `json:"verified_stopped,omitempty"`
}

type jobLogHeader struct {
	Capacity      int64
	AvailableFrom int64
	CurrentEnd    int64
}

type jobLogWriter struct {
	mu      sync.Mutex
	f       *os.File
	h       jobLogHeader
	failure error
}

type completedJobArtifact struct {
	id           string
	modTime      time.Time
	retainedData bool
}

func (s *Server) startJobBounded(req Request) (resp Response) {
	if req.Plan != nil {
		if req.Command != "" || req.Program != nil || req.Root || (req.Kind != "" && req.Kind != "task") || req.ParseJSON || req.CredentialRef != "" || req.AuditAction != "" {
			return fileError("invalid_job_plan_mode", "validation", errors.New("a plan selects ordinary worker task execution, exclusively of command/program/root/service/protected credential modes"))
		}
		if err := req.Plan.validate(); err != nil {
			return fileError("invalid_job_plan", "validation", err)
		}
	} else if req.Action == JobPlanStartAction {
		return fileError("invalid_job_plan", "validation", errors.New("plan is required"))
	} else if bad := executionInputError(req); bad != nil {
		return *bad
	}
	if req.Program != nil && (req.ParseJSON || req.CredentialRef != "") {
		return fileError("invalid_job_program_options", "validation", errors.New("persistent jobs deliver output through job_output; protected credential descriptors belong to synchronous root execution"))
	}
	if req.Root && req.Workspace != "" {
		return fileError("invalid_workspace", "validation", errors.New("worker workspace cannot be supplied for a root job"))
	}
	// Evaluate every executable intent under the existing worker policy
	// before any claim, storage allocation or systemd dispatch.
	var dec policy.Decision
	if req.Plan != nil {
		for _, stage := range req.Plan.Stages {
			child := req
			child.Plan, child.Command, child.Program = nil, stage.Command, stage.Program
			dec = s.executionPolicy(child, req.Workspace)
			if !dec.Allowed || dec.RequiresApproval {
				return Response{Error: "stage " + stage.ID + ": " + dec.Reason, ReasonCode: "policy_denied", ErrorCode: "policy_denied", ErrorClass: "policy"}
			}
		}
	} else {
		dec = s.executionPolicy(req, "/root")
	}
	if !dec.Allowed {
		return Response{Error: dec.Reason, ReasonCode: "policy_denied", ErrorCode: "policy_denied", ErrorClass: "policy"}
	}
	if dec.RequiresApproval && !req.Approval {
		return Response{Error: "approval_required", ReasonCode: "approval_required", ErrorCode: "approval_required", ErrorClass: "approval", Approval: dec}
	}
	if req.Kind == "" {
		req.Kind = "task"
	}
	if req.Kind != "task" && req.Kind != "service" {
		return fileError("invalid_job_kind", "validation", errors.New("kind must be task or service"))
	}
	if err := validateJobLabel(req.Kind, req.Label); err != nil {
		return fileError("invalid_job_label", "validation", err)
	}
	if req.Root {
		if req.Workspace != "" {
			return fileError("invalid_workspace", "validation", errors.New("worker workspace cannot be supplied for a root job"))
		}
		req.Workspace = "/root"
	} else {
		cwd, err := s.workerCommandWorkspace(req.Workspace)
		if err != nil {
			return fileError("invalid_workspace", "validation", err)
		}
		if _, err := s.workerSessionHome(); err != nil {
			return fileError("worker_home_unavailable", "state", err)
		}
		req.Workspace = cwd
	}
	if err := validateOperationID(req.OperationID); err != nil {
		return Response{Error: err.Error(), ReasonCode: "invalid_operation_id", ErrorCode: "invalid_operation_id", ErrorClass: "validation"}
	}

	lifecycleLock, blocked := s.acquirePersistentJobAdmissionLock()
	if blocked != nil {
		return *blocked
	}
	if lifecycleLock != nil {
		defer releasePersistentJobAdmissionLock(lifecycleLock)
	}

	if err := s.lockJobState(context.Background()); err != nil {
		return jobStateBusyResponse("start_job", "", err)
	}
	defer s.jobsMu.Unlock()

	if req.OperationID == "" {
		req.OperationID = "@internal-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	auditStarted := time.Now()
	if blocked := s.beginActionAudit(req, "start_job", auditMode(req.Root), executionIntent(req), dec.Category); blocked != nil {
		return *blocked
	}
	defer func() {
		resp = s.finishActionAudit(req, "start_job", auditMode(req.Root), executionIntent(req), dec.Category, auditStarted, resp)
	}()

	jobsDir, claimsDir, err := s.ensureJobState()
	if err != nil {
		return jobStateError("job_state_unavailable", err)
	}
	if err := s.cleanupCompletedJobArtifacts(jobsDir, claimsDir); err != nil {
		return jobStateError("job_state_unavailable", err)
	}
	if err := s.cleanupStalePrelaunchClaims(jobsDir, claimsDir, time.Now()); err != nil {
		return jobStateError("job_state_unavailable", err)
	}

	fingerprint := s.jobFingerprint(req)
	var claimPath string
	if req.OperationID != "" {
		claimPath = filepath.Join(claimsDir, operationClaimName(req.OperationID, req.PrincipalID))
		if claim, found, err := readJobClaim(claimPath); err != nil {
			return jobStateError("job_state_unavailable", err)
		} else if found {
			return s.resumeClaimedJob(req, jobsDir, claimPath, claim, fingerprint)
		}
		// Before named principals, direct/default idempotency claims were keyed
		// only by operation_id. Preserve those claims for the migrated direct
		// principal while keeping every newly created claim principal-scoped.
		if req.PrincipalID == "direct-default" {
			legacyClaimPath := filepath.Join(claimsDir, legacyOperationClaimName(req.OperationID))
			if claim, found, err := readJobClaim(legacyClaimPath); err != nil {
				return jobStateError("job_state_unavailable", err)
			} else if found {
				return s.resumeClaimedJob(req, jobsDir, legacyClaimPath, claim, fingerprint)
			}
		}
		if err := cleanupFailedJobClaimsWithRetention(jobsDir, claimsDir, s.cfg.EffectiveRuntime().EffectiveJobRetainedSets()); err != nil {
			return jobStateError("job_state_unavailable", err)
		}
	}

	captureBytes := int64(s.cfg.EffectiveRuntime().EffectiveJobCaptureMiB()) << 20
	if blocked = s.checkPersistentJobAdmission(jobsDir, req.Kind, captureBytes, req.hasSeparateJobStreams(), "", req.planMetadataBytes()); blocked != nil {
		return *blocked
	}

	id := strconv.FormatInt(time.Now().UnixNano(), 10)
	if req.Plan != nil {
		id = "0" + id
	}
	paths := jobPathsFor(jobsDir, id)
	claim := jobClaim{
		Version:        1,
		JobID:          id,
		Fingerprint:    fingerprint,
		State:          "claimed",
		CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		PrincipalID:    req.PrincipalID,
		PrincipalClass: req.PrincipalClass,
		Root:           req.Root,
		Workspace:      req.Workspace,
		Kind:           req.Kind,
		Label:          req.Label,
		CaptureBytes:   captureBytes,
		CaptureStreams: jobStreamCount(req.hasSeparateJobStreams()),
	}
	if req.Plan != nil {
		claim.PlanStages = len(req.Plan.Stages)
	}
	if claimPath != "" {
		if err := createJobClaim(claimPath, claim); err != nil {
			if errors.Is(err, os.ErrExist) {
				existing, found, readErr := readJobClaim(claimPath)
				if readErr != nil {
					return jobStateError("job_state_unavailable", readErr)
				}
				if found {
					return s.resumeClaimedJob(req, jobsDir, claimPath, existing, fingerprint)
				}
			}
			return jobStateError("job_state_unavailable", err)
		}
	}
	if err := s.prepareJobFilesWithCapture(paths, req, captureBytes, claimPath); err != nil {
		s.failJobClaim(claimPath, &claim)
		cleanupJobPaths(paths)
		return jobStateError("job_prepare_failed", err)
	}

	// Persist before calling systemd-run: from this point an external
	// dispatch may have happened, even if the unit has not appeared yet.
	// Only a still-claimed record proves that no launch was attempted.
	claim.State = "launching"
	if claimPath != "" {
		if err := updateJobClaim(claimPath, claim); err != nil {
			s.failJobClaim(claimPath, &claim)
			cleanupJobPaths(paths)
			return jobStateError("job_state_unavailable", err)
		}
	}

	resp = s.launchPreparedJob(req, paths, id)
	if resp.OK {
		if claimPath != "" {
			if err := s.publishStartedJobClaim(claimPath, claim); err != nil {
				return Response{
					Error:      "job started but idempotency state could not be finalized: " + err.Error(),
					ReasonCode: "unknown_completion",
					ErrorCode:  "unknown_completion",
					ErrorClass: "state",
					JobID:      id,
				}
			}
		}
	} else if resp.ErrorCode != "unknown_completion" {
		cleanupJobPaths(paths)
		if claimPath != "" {
			s.failJobClaim(claimPath, &claim)
		}
	}

	return resp
}

func (s *Server) resumeClaimedJob(req Request, jobsDir, claimPath string, claim jobClaim, fingerprint string) Response {
	if claim.Fingerprint != fingerprint {
		return Response{
			Error:      "operation_id is already bound to a different persistent-job request",
			ReasonCode: "idempotency_conflict",
			ErrorCode:  "idempotency_conflict",
			ErrorClass: "conflict",
			JobID:      claim.JobID,
		}
	}
	kind := claim.Kind
	if kind == "" {
		// Claims created before task/service classification were tasks only.
		kind = "task"
	}
	reqKind := req.Kind
	if reqKind == "" {
		reqKind = "task"
	}
	if (kind != "task" && kind != "service") || kind != reqKind {
		return jobStateError("job_state_unavailable", errors.New("persistent job claim kind is invalid or does not match replay request"))
	}
	if _, err := safeID(claim.JobID); err != nil {
		return jobStateError("job_state_unavailable", fmt.Errorf("invalid claimed job id: %w", err))
	}
	paths := jobPathsFor(jobsDir, claim.JobID)
	if terminal, found := s.jobTerminalReplayResponse(paths.status, claim.JobID); found {
		terminal.IdempotentReplay = true
		return terminal
	}

	switch claim.State {
	case "started":
		active, err := jobUnitActive(claim.JobID)
		if err != nil {
			return jobStateError("job_state_unavailable", err)
		}
		if active {
			return Response{OK: true, JobID: claim.JobID, Status: "accepted", IdempotentReplay: true}
		}
		if err := s.markJobStatusUnknownIfEmpty(paths.status); err != nil {
			return jobStateError("job_state_unavailable", err)
		}
		if err := removeTerminalCommandHandoff(paths.command); err != nil {
			return jobStateError("job_status_unavailable", err)
		}
		resp, _ := s.jobTerminalReplayResponse(paths.status, claim.JobID)
		resp.IdempotentReplay = true
		return resp
	case "failed":
		return Response{
			Error:            "the prior start attempt for this operation_id failed before a durable job start could be proven",
			ReasonCode:       "job_start_failed",
			ErrorCode:        "job_start_failed",
			ErrorClass:       "state",
			JobID:            claim.JobID,
			IdempotentReplay: true,
		}
	case "claimed", "launching":
		// Reconciled below.
	default:
		return jobStateError("job_state_unavailable", fmt.Errorf("unsupported job claim state %q", claim.State))
	}

	evidence, active, err := s.jobExecutionEvidenceState(paths, claim.JobID)
	if err != nil {
		return jobStateError("job_state_unavailable", err)
	}
	if evidence {
		if err := s.publishStartedJobClaim(claimPath, claim); err != nil {
			resp := jobClaimFinalizeError(claim.JobID, err)
			resp.IdempotentReplay = true
			return resp
		}
		if active {
			return Response{OK: true, JobID: claim.JobID, Status: "accepted", IdempotentReplay: true}
		}
		if err := s.markJobStatusUnknownIfEmpty(paths.status); err != nil {
			return jobStateError("job_state_unavailable", err)
		}
		if err := removeTerminalCommandHandoff(paths.command); err != nil {
			return jobStateError("job_status_unavailable", err)
		}
		resp, _ := s.jobTerminalReplayResponse(paths.status, claim.JobID)
		resp.IdempotentReplay = true
		return resp
	}

	// "launching" was durably committed before systemd-run was invoked.
	// A lost/timed-out reply or Executor restart cannot establish non-delivery
	// merely from a missing transient unit or started marker. Never submit a
	// second launch for the same operation_id, including legacy launching
	// claims created before this no-blind-replay correction.
	if claim.State == "launching" {
		resp := unknownJobLaunchResponse(claim.JobID,
			"persistent job launch may have reached systemd but execution is not proven; inspect the original job_id; the original operation_id cannot be automatically re-dispatched")
		resp.IdempotentReplay = true
		return resp
	}

	// Only "claimed" proves systemd-run was never invoked. Safely rebuild
	// any partial handoff before rechecking resource admission.
	cleanupJobPaths(paths)
	captureBytes := claim.CaptureBytes
	if captureBytes == 0 {
		captureBytes = maxJobLogBytes
	}
	if blocked := s.checkPersistentJobAdmission(jobsDir, kind, captureBytes, req.hasSeparateJobStreams(), claim.JobID, req.planMetadataBytes()); blocked != nil {
		blocked.JobID = claim.JobID
		blocked.IdempotentReplay = true
		return *blocked
	}

	claim.CaptureBytes = captureBytes
	claim.CaptureStreams = jobStreamCount(req.hasSeparateJobStreams())
	if req.Plan != nil {
		claim.PlanStages = len(req.Plan.Stages)
	}
	if err := updateJobClaim(claimPath, claim); err != nil {
		return jobStateError("job_state_unavailable", err)
	}
	if err := s.prepareJobFilesWithCapture(paths, req, captureBytes, claimPath); err != nil {
		claim.State = "failed"
		_ = updateJobClaim(claimPath, claim)
		return jobStateError("job_prepare_failed", err)
	}
	// The durable transition is the one-way external-dispatch boundary.
	// A crash before this write remains safely retryable; after it,
	// uncertain delivery is never blindly retried.
	claim.State = "launching"
	if err := updateJobClaim(claimPath, claim); err != nil {
		cleanupJobPaths(paths)
		return jobStateError("job_state_unavailable", err)
	}

	resp := s.launchPreparedJob(req, paths, claim.JobID)
	resp.IdempotentReplay = true
	if resp.OK {
		if err := s.publishStartedJobClaim(claimPath, claim); err != nil {
			finalize := jobClaimFinalizeError(claim.JobID, err)
			finalize.IdempotentReplay = true
			return finalize
		}
	} else if resp.ErrorCode != "unknown_completion" {
		cleanupJobPaths(paths)
		claim.State = "failed"
		_ = updateJobClaim(claimPath, claim)
	}
	return resp
}

func (s *Server) launchPreparedJob(req Request, paths jobPaths, id string) Response {
	return s.launchPreparedJobWithTimeout(req, paths, id, jobSystemdLaunchTimeout)
}

func (s *Server) launchPreparedJobWithTimeout(req Request, paths jobPaths, id string, timeout time.Duration) Response {
	home := filepath.Join(s.cfg.StateDir, "worker-home")
	workDir := req.Workspace
	if req.Root {
		home = "/root"
		workDir = "/root"
	}
	runnerPath, err := os.Executable()
	if err != nil {
		return jobStateError("job_start_failed", fmt.Errorf("resolve executor binary: %w", err))
	}

	args := []string{"--unit", "ai-job-" + id, "--collect", "--property=WorkingDirectory=" + workDir}
	if !req.Root {
		args = append(args, "--uid="+s.cfg.WorkerUser)
	}
	args = append(args, "/usr/bin/env", "-i")
	args = append(args, sessionEnv(home, executionPath(home, req.Root))...)
	args = append(args,
		runnerPath, "job-runner",
		"--command-file", paths.command,
		"--log-file", paths.log,
		"--status-file", paths.status,
		"--started-file", paths.started,
	)
	if req.Plan != nil {
		args = append(args, "--plan", "--stderr-file", paths.stderr)
	} else if req.Program != nil {
		args = append(args, "--program", "--stderr-file", paths.stderr)
	}

	result, err := runBoundedJobSystemd(context.Background(), timeout, "systemd-run", args...)
	if err != nil {
		active, activeErr := jobUnitActive(id)
		if activeErr != nil {
			resp := unknownJobLaunchResponse(id, "systemd-run failed and authoritative active state could not be determined: "+activeErr.Error())
			applyOutputResult(&resp, result)
			return resp
		}
		if active {
			resp := Response{OK: true, JobID: id, Status: "accepted"}
			applyOutputResult(&resp, result)
			return resp
		}

		status, _, statusErr := s.readJobStatusValue(paths.status)
		if statusErr != nil && !os.IsNotExist(statusErr) {
			resp := unknownJobLaunchResponse(id, "systemd-run failed and durable job status could not be read: "+statusErr.Error())
			applyOutputResult(&resp, result)
			return resp
		}
		if status != "" {
			if cleanupErr := removeTerminalCommandHandoff(paths.command); cleanupErr != nil {
				resp := unknownJobLaunchResponse(id, "job reached terminal state but command handoff cleanup failed: "+cleanupErr.Error())
				applyOutputResult(&resp, result)
				return resp
			}
			return s.jobTerminalResponse(paths.status, status, id)
		}

		started, startedErr := s.jobStarted(paths.started)
		if startedErr != nil {
			resp := unknownJobLaunchResponse(id, "systemd-run failed and durable start state could not be read: "+startedErr.Error())
			applyOutputResult(&resp, result)
			return resp
		}
		exists, existsErr := jobUnitExists(id)
		if existsErr != nil {
			resp := unknownJobLaunchResponse(id, "systemd-run failed and unit load state could not be reconciled: "+existsErr.Error())
			applyOutputResult(&resp, result)
			return resp
		}
		if started || exists {
			if markErr := s.markJobStatusUnknownIfEmpty(paths.status); markErr != nil {
				resp := unknownJobLaunchResponse(id, "systemd-run failed and unknown completion could not be persisted: "+markErr.Error())
				applyOutputResult(&resp, result)
				return resp
			}
			if cleanupErr := removeTerminalCommandHandoff(paths.command); cleanupErr != nil {
				resp := unknownJobLaunchResponse(id, "systemd-run failed and terminal command handoff cleanup failed: "+cleanupErr.Error())
				applyOutputResult(&resp, result)
				return resp
			}
			resp := unknownJobLaunchResponse(id, "systemd-run failed after launch became possible; completion cannot be proven")
			applyOutputResult(&resp, result)
			return resp
		}

		// A timed-out systemd-run may have reached PID1 before its reply was
		// lost. Preserve the protected launching claim and handoff rather
		// than treating the absence of immediate unit evidence as failure.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, exec.ErrWaitDelay) {
			resp := unknownJobLaunchResponse(id, "systemd-run exceeded its process or output deadline; launch outcome remains uncertain; reconcile the original operation_id before retrying")
			applyOutputResult(&resp, result)
			return resp
		}
		if cleanupErr := removeTerminalCommandHandoff(paths.command); cleanupErr != nil {
			resp := jobStateError("job_state_unavailable", cleanupErr)
			resp.JobID = id
			applyOutputResult(&resp, result)
			return resp
		}
		resp := Response{
			Error:      "persistent job could not be started: " + err.Error(),
			ReasonCode: "job_start_failed",
			ErrorCode:  "job_start_failed",
			ErrorClass: "process",
			JobID:      id,
		}
		applyOutputResult(&resp, result)
		return resp
	}

	resp := Response{OK: true, JobID: id, Status: "accepted"}
	applyOutputResult(&resp, result)
	return resp
}

func (s *Server) ensureJobState() (string, string, error) {
	if err := trustedDir(s.cfg.StateDir); err != nil {
		return "", "", err
	}
	jobsDir := filepath.Join(s.cfg.StateDir, "jobs")
	if err := trustedDir(jobsDir); err != nil {
		return "", "", err
	}
	claimsDir := filepath.Join(jobsDir, "claims")
	if err := os.Mkdir(claimsDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", "", err
	}
	if err := os.Chmod(claimsDir, 0700); err != nil {
		return "", "", err
	}
	if err := trustedDir(claimsDir); err != nil {
		return "", "", err
	}
	return jobsDir, claimsDir, nil
}

func (s *Server) prepareJobFiles(paths jobPaths, req Request) error {
	return s.prepareJobFilesWithCapture(paths, req, int64(s.cfg.EffectiveRuntime().EffectiveJobCaptureMiB())<<20, "")
}

func (s *Server) prepareJobFilesWithCapture(paths jobPaths, req Request, captureBytes int64, claimPath string) error {
	fileUID, fileGID := uint32(0), uint32(0)
	if !req.Root {
		fileUID, fileGID = s.workerUID, s.workerGID
	}
	created := []string{}
	files := []string{paths.log, paths.status, paths.started, paths.command}
	if req.hasSeparateJobStreams() {
		files = append(files, paths.stderr, paths.programStatus)
	}
	for _, path := range files {
		if err := createJobFile(path, fileUID, fileGID); err != nil {
			for _, p := range created {
				_ = os.Remove(p)
			}
			return err
		}
		created = append(created, path)
	}
	rings := []string{paths.log}
	if req.hasSeparateJobStreams() {
		rings = append(rings, paths.stderr)
	}
	if err := s.reserveJobStorage(rings, captureBytes, claimPath, req.Plan); err != nil {
		cleanupJobPaths(paths)
		return err
	}
	if err := os.Chmod(paths.command, 0600); err != nil {
		cleanupJobPaths(paths)
		return err
	}
	f, err := os.OpenFile(paths.command, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		cleanupJobPaths(paths)
		return err
	}
	if req.Plan != nil {
		err = json.NewEncoder(f).Encode(req.Plan)
	} else if req.Program != nil {
		err = json.NewEncoder(f).Encode(req.Program)
	} else {
		_, err = io.WriteString(f, req.Command)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		cleanupJobPaths(paths)
		return err
	}
	return nil
}

func jobPathsFor(jobsDir, id string) jobPaths {
	return jobPaths{
		command:       filepath.Join(jobsDir, id+".cmd"),
		log:           filepath.Join(jobsDir, id+".log"),
		stderr:        filepath.Join(jobsDir, id+".stderr.log"),
		programStatus: filepath.Join(jobsDir, id+".program-status"),
		planManifest:  filepath.Join(jobsDir, id+".plan-manifest"),
		planJournal:   filepath.Join(jobsDir, id+".plan-journal"),
		status:        filepath.Join(jobsDir, id+".status"),
		started:       filepath.Join(jobsDir, id+".started"),
	}
}

func removeJobPaths(paths jobPaths) error {
	var firstErr error
	for _, path := range []string{paths.command, paths.log, paths.status, paths.started, paths.stderr, paths.programStatus, paths.planManifest, paths.planJournal} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = fmt.Errorf("remove job artifact %s: %w", path, err)
		}
	}
	return firstErr
}

func cleanupJobPaths(paths jobPaths) {
	_ = removeJobPaths(paths)
}

// Labels are public, bounded operational hints, not commands or credentials.
func validateJobLabel(kind, label string) error {
	if kind == "service" && label == "" {
		return errors.New("service requires a non-secret label")
	}
	if len(label) > 48 {
		return errors.New("job label exceeds 48 bytes")
	}
	for i, c := range label {
		alnum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if alnum {
			continue
		}
		if i == 0 || (c != '_' && c != '-' && c != '.') {
			return errors.New("job label must start with a letter or digit and contain only ASCII letters, digits, dot, dash or underscore")
		}
	}
	return nil
}

func validateOperationID(id string) error {
	if id == "" {
		return nil
	}
	if len(id) > maxOperationIDBytes {
		return fmt.Errorf("operation_id exceeds %d bytes", maxOperationIDBytes)
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._:-", r) {
			continue
		}
		return errors.New("operation_id contains unsupported characters")
	}
	return nil
}

func operationClaimName(operationID string, principalID ...string) string {
	principal := ""
	if len(principalID) > 0 {
		principal = principalID[0]
	}
	sum := sha256.Sum256([]byte(principal + "\x00" + operationID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func legacyOperationClaimName(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return hex.EncodeToString(sum[:]) + ".json"
}

func (s *Server) jobFingerprint(req Request) string {
	mac := hmac.New(sha256.New, []byte(s.token))
	if req.Plan != nil {
		_, _ = io.WriteString(mac, "persistent-plan-job-v1\x00")
	} else if req.Program != nil {
		_, _ = io.WriteString(mac, "persistent-program-job-v1\x00")
	} else {
		_, _ = io.WriteString(mac, "persistent-job-v1\x00")
	}
	if req.Root {
		_, _ = io.WriteString(mac, "root\x00")
	} else {
		_, _ = io.WriteString(mac, "worker\x00")
	}
	kind := req.Kind
	if kind == "" {
		kind = "task"
	}
	cwd := req.Workspace
	if cwd == "" {
		if req.Root {
			cwd = "/root"
		} else if root, err := s.workspaceRoot(); err == nil {
			cwd = root
		} else {
			cwd = s.cfg.WorkspaceDir
		}
	}
	_, _ = io.WriteString(mac, cwd+"\x00"+kind+"\x00"+req.Label+"\x00")
	_, _ = mac.Write([]byte(executionIntent(req)))
	return hex.EncodeToString(mac.Sum(nil))
}

func createJobClaim(path string, claim jobClaim) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	b, err := json.Marshal(claim)
	if err == nil {
		_, err = f.Write(append(b, '\n'))
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	return err
}

func updateJobClaim(path string, claim jobClaim) error {
	dir := filepath.Dir(path)
	if err := trustedDir(dir); err != nil {
		return err
	}
	b, err := json.Marshal(claim)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".claim-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// Locate root-owned recovery proof using the existing protected claim store.
// A worker-controlled status-file string is never affirmative stop evidence.
func findJobClaimForID(dir, id string) (jobClaim, string, bool, error) {
	if err := trustedDir(dir); err != nil {
		if os.IsNotExist(err) {
			return jobClaim{}, "", false, nil
		}
		return jobClaim{}, "", false, err
	}
	var match jobClaim
	var matchPath string
	err := visitJobClaims(context.Background(), dir, func(path string, claim jobClaim) error {
		if claim.JobID != id {
			return nil
		}
		if matchPath != "" {
			return errors.New("ambiguous duplicate protected claims for job")
		}
		match, matchPath = claim, path
		return nil
	})
	if err != nil {
		return jobClaim{}, "", false, err
	}
	return match, matchPath, matchPath != "", nil
}

// Only the root Executor calls this after verifying exact-unit inactivity.
// Atomic claim replacement keeps the proof recoverable across Executor restarts.
func (s *Server) recordVerifiedJobStop(id string, hasStatusRecord bool) error {
	claim, path, found, err := findJobClaimForID(filepath.Join(s.cfg.StateDir, "jobs", "claims"), id)
	if err != nil {
		return err
	}
	if !found {
		// Legacy jobs without any state record retain their old stop
		// acknowledgement. Never silently lose the mandatory protected proof
		// for a newly-recorded job.
		if hasStatusRecord {
			return errors.New("protected job claim missing for existing status record")
		}
		return nil
	}
	if claim.VerifiedStopped {
		return nil
	}
	claim.VerifiedStopped = true
	return updateJobClaim(path, claim)
}

func readJobClaim(path string) (jobClaim, bool, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return jobClaim{}, false, nil
		}
		return jobClaim{}, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return jobClaim{}, false, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0077 != 0 {
		return jobClaim{}, false, errors.New("job claim has unsafe ownership or mode")
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return jobClaim{}, false, err
	}
	if len(b) > 4096 {
		return jobClaim{}, false, errors.New("job claim exceeds size limit")
	}
	var claim jobClaim
	if err := json.Unmarshal(b, &claim); err != nil {
		return jobClaim{}, false, err
	}
	if claim.PlanStages < 0 || claim.PlanStages > planMaxStages || (claim.PlanStages > 0 && (claim.Root || claim.Kind != "task" || claim.CaptureStreams != 2)) {
		return jobClaim{}, false, errors.New("invalid plan claim")
	}
	if claim.Version != 1 || claim.JobID == "" || claim.Fingerprint == "" || (claim.CaptureBytes != 0 && (!validJobCaptureBytes(claim.CaptureBytes) || (claim.CaptureStreams != 1 && claim.CaptureStreams != 2))) || (claim.CaptureBytes == 0 && claim.CaptureStreams != 0) {
		return jobClaim{}, false, errors.New("invalid job claim")
	}
	return claim, true, nil
}

func jobClaimFinalizeError(jobID string, err error) Response {
	return Response{
		Error:      "job started but idempotency state could not be finalized: " + err.Error(),
		ReasonCode: "unknown_completion",
		ErrorCode:  "unknown_completion",
		ErrorClass: "state",
		JobID:      jobID,
	}
}

func (s *Server) failJobClaim(path string, claim *jobClaim) {
	if path == "" || claim == nil {
		return
	}
	claim.State = "failed"
	_ = updateJobClaim(path, *claim)
}

func activeAgentJobCount() (int, error) {
	result, err := runBoundedJobSystemd(context.Background(), jobSystemdProbeTimeout, "systemctl", "list-units", "--type=service", "--state=activating,active,deactivating,reloading", "--no-legend", "--no-pager", "ai-job-*.service")
	if err != nil {
		return 0, fmt.Errorf("list persistent jobs: %w: %s", err, result.Output)
	}
	if result.Truncated {
		return 0, errors.New("persistent job listing exceeded its bounded response")
	}
	count := 0
	for _, line := range strings.Split(result.Output, "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count, nil
}

func jobUnitExists(id string) (bool, error) {
	result, err := runBoundedJobSystemd(context.Background(), jobSystemdProbeTimeout, "systemctl", "show", "ai-job-"+id, "--property=LoadState", "--value", "--no-pager")
	value := strings.TrimSpace(result.Output)
	if err != nil {
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, exec.ErrWaitDelay) &&
			(strings.Contains(value, "not-found") || strings.Contains(value, "could not be found")) {
			return false, nil
		}
		return false, fmt.Errorf("inspect persistent job unit: %w: %s", err, value)
	}
	return value != "" && value != "not-found", nil
}

func jobUnitActive(id string) (bool, error) {
	return jobUnitActiveContext(context.Background(), id)
}

func jobUnitActiveContext(parent context.Context, id string) (bool, error) {
	result, err := runBoundedJobSystemd(parent, jobSystemdProbeTimeout, "systemctl", "list-units", "--type=service", "--state=activating,active,deactivating,reloading", "--no-legend", "--no-pager", "ai-job-"+id+".service")
	if err != nil {
		return false, fmt.Errorf("inspect persistent job activity: %w: %s", err, result.Output)
	}
	if result.Truncated {
		return false, errors.New("persistent job activity response exceeded its bounded limit")
	}
	return strings.TrimSpace(result.Output) != "", nil
}

func (s *Server) jobExecutionEvidenceState(paths jobPaths, id string) (bool, bool, error) {
	started, err := s.jobStarted(paths.started)
	if err != nil {
		return false, false, err
	}
	if started {
		active, err := jobUnitActive(id)
		return true, active, err
	}
	exists, err := jobUnitExists(id)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, false, nil
	}
	active, err := jobUnitActive(id)
	return true, active, err
}

func (s *Server) acquirePersistentJobAdmissionLock() (*os.File, *Response) {
	if s.lifecycleLockPath == "" {
		return nil, nil
	}
	if err := trustedDir(filepath.Dir(s.lifecycleLockPath)); err != nil {
		resp := jobStateError("job_state_unavailable", fmt.Errorf("validate lifecycle lock directory: %w", err))
		return nil, &resp
	}
	f, err := os.OpenFile(s.lifecycleLockPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		resp := jobStateError("job_state_unavailable", fmt.Errorf("open lifecycle lock: %w", err))
		return nil, &resp
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		resp := jobStateError("job_state_unavailable", fmt.Errorf("inspect lifecycle lock: %w", err))
		return nil, &resp
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0077 != 0 {
		_ = f.Close()
		resp := jobStateError("job_state_unavailable", errors.New("lifecycle lock has unsafe ownership or mode"))
		return nil, &resp
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, &Response{
				Error:      "persistent job admission is unavailable while lifecycle management is active",
				ReasonCode: "resource_limit",
				ErrorCode:  "resource_limit",
				ErrorClass: "resource",
				Retryable:  true,
				Status:     "busy",
			}
		}
		resp := jobStateError("job_state_unavailable", fmt.Errorf("acquire lifecycle admission lock: %w", err))
		return nil, &resp
	}
	return f, nil
}

func releasePersistentJobAdmissionLock(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

func unknownJobLaunchResponse(jobID, message string) Response {
	return Response{
		Error:      message,
		ReasonCode: "unknown_completion",
		ErrorCode:  "unknown_completion",
		ErrorClass: "state",
		JobID:      jobID,
		Status:     "unknown",
	}
}

func removeTerminalCommandHandoff(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove terminal command handoff %s: %w", path, err)
	}
	return nil
}

func verifiedJobStopResponse(jobID string) Response {
	const detail = "stop verified; command exit code unavailable"
	return Response{OK: true, Status: "stopped", JobID: jobID, ExitCode: -1,
		Output: detail, OutputEncoding: "utf-8",
		BytesSeen: int64(len(detail)), BytesReturned: int64(len(detail))}
}

// A native unit observation can establish activity, never a terminal
// command exit. Use exact property values rather than substring matches.
func jobLifecycle(r Response) string {
	if !r.OK {
		return "unknown"
	}
	switch r.Status {
	case "accepted", "running", "completed", "stopped", "unknown", "artifact_available":
		return r.Status
	}
	if !r.Truncated {
		for _, line := range strings.Split(r.Status, "\n") {
			switch line {
			case "ActiveState=active", "ActiveState=activating", "ActiveState=deactivating":
				return "running"
			}
		}
	}
	return "unknown"
}

func terminalJobResponse(status, jobID string) Response {
	if status == jobStatusUnknown || status == jobStatusStopped {
		return unknownJobLaunchResponse(jobID, "persistent job ended without a trusted terminal exit status; completion cannot be proven")
	}
	code, err := strconv.Atoi(status)
	if err != nil {
		return jobStateError("job_status_unavailable", fmt.Errorf("invalid terminal job status for %s: %w", jobID, err))
	}
	text := strconv.Itoa(code)
	return Response{
		OK:             true,
		Status:         "completed",
		Output:         text,
		OutputEncoding: "utf-8",
		BytesSeen:      int64(len(text)),
		BytesReturned:  int64(len(text)),
		ExitCode:       code,
		JobID:          jobID,
	}
}

// A numeric .status remains readable by eligible older installed Agents.
// The structured extension is committed first and checked against that code.
// Corrupt/missing extension evidence affects this job's result, not admission
// of unrelated Bash jobs by either version.
func (s *Server) jobTerminalResponse(statusPath, status, jobID string) Response {
	return s.jobTerminalResponseForRequest(statusPath, status, jobID, Request{JobID: jobID})
}

func (s *Server) jobTerminalResponseForRequest(statusPath, status, jobID string, req Request) Response {
	resp := terminalJobResponse(status, jobID)
	if !resp.OK {
		return resp
	}
	paths := jobPathsFor(filepath.Dir(statusPath), jobID)
	record, _, err := s.readJobRecord(paths.programStatus)
	// Ordinary numeric terminal evidence is independent of unrelated claim
	// integrity. A plan handle (or surviving plan marker) is never decoded
	// as Bash/program success, even when all other plan files disappeared.
	if isPlanJobID(jobID) || strings.HasPrefix(record, "plan-v1:") || s.hasPlanManifest(paths) {
		c, found, claimErr := s.planClaim(jobID)
		if claimErr != nil {
			return unknownPlanResponse(jobID, "protected plan claim unavailable: "+claimErr.Error())
		}
		if !found {
			return unknownPlanResponse(jobID, "protected plan claim unavailable; aggregate completion cannot be proven")
		}
		return s.attachPlanStatus(resp, req, c)
	}
	if os.IsNotExist(err) {
		if _, statErr := os.Lstat(paths.stderr); os.IsNotExist(statErr) {
			return resp // ordinary Bash or synchronous output artifact
		} else if statErr != nil {
			err = statErr
		}
	}
	var result jobProgramExit
	if err == nil {
		result, err = parseJobProgramExit(record)
		if err == nil && result.ExitCode != resp.ExitCode {
			err = errors.New("structured terminal evidence disagrees with numeric exit status")
		}
	}
	if err != nil {
		resp.OK = false
		resp.Error, resp.ErrorCode, resp.ReasonCode, resp.ErrorClass =
			"structured job terminal evidence unavailable: "+err.Error(), "job_status_unavailable", "job_status_unavailable", "state"
		return resp
	}
	resp.Signal, resp.ProcessStarted = result.Signal, result.ProcessStarted
	if result.OutputIncomplete {
		resp.OK = false
		resp.Error, resp.ErrorCode, resp.ReasonCode, resp.ErrorClass =
			"program job ended but its complete retained output could not be verified", "output_capture_unavailable", "output_capture_unavailable", "data"
	}
	return resp
}

func (s *Server) persistentTaskCapacity() int {
	n := s.cfg.EffectiveRuntime().PersistentTaskSlots
	if n < 1 || n > maxActivePersistentJobs {
		return config.DefaultRuntimeSettings().PersistentTaskSlots // same safe default as a config with no runtime section
	}
	return n
}

func (s *Server) persistentServiceCapacity() int {
	n := s.cfg.EffectiveRuntime().PersistentServiceSlots
	if n < 1 || n > maxActivePersistentServices {
		return config.DefaultRuntimeSettings().PersistentServiceSlots // legacy configs and incomplete internal test fixtures
	}
	return n
}

// Kept for fixture-level checks of the maximum independently protected cap.
func persistentJobAdmissionResponse(jobsDir string, kinds ...string) *Response {
	kind := "task"
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	return persistentJobAdmissionResponseWithLimit(jobsDir, maxActivePersistentJobs, kind)
}

// Fixture wrapper exercises the current default independent service quota.
func persistentJobAdmissionResponseWithLimit(jobsDir string, taskLimit int, kind string) *Response {
	return persistentJobAdmissionResponseWithLimits(jobsDir, taskLimit, config.DefaultRuntimeSettings().PersistentServiceSlots, kind)
}

func persistentJobAdmissionResponseWithLimits(jobsDir string, taskLimit, serviceLimit int, kind string) *Response {
	return persistentJobAdmissionResponseWithReserveCheckAndLimits(jobsDir, taskLimit, serviceLimit, kind, jobStateHasReserve)
}

// Fixture wrapper uses the current default independent service quota.
func persistentJobAdmissionResponseWithReserveCheck(jobsDir string, taskLimit int, kind string, reserveCheck func(string, int64) (bool, int64, error)) *Response {
	return persistentJobAdmissionResponseWithReserveCheckAndLimits(jobsDir, taskLimit, config.DefaultRuntimeSettings().PersistentServiceSlots, kind, reserveCheck)
}

// Production and deterministic tests share admission logic with independently
// configured task/service quotas. The filesystem check may be injected only
// in tests; production always examines real disk space.
func persistentJobAdmissionResponseWithReserveCheckAndLimits(jobsDir string, taskLimit, serviceLimit int, kind string, reserveCheck func(string, int64) (bool, int64, error)) *Response {
	return persistentJobAdmissionForCapture(jobsDir, taskLimit, serviceLimit, kind, maxJobLogBytes, 1, "", reserveCheck)
}

func (s *Server) checkPersistentJobAdmission(jobsDir, kind string, capture int64, program bool, excludeID string, metadata ...int64) *Response {
	return persistentJobAdmissionForCapture(jobsDir, s.persistentTaskCapacity(), s.persistentServiceCapacity(), kind, capture, jobStreamCount(program), excludeID, jobStateHasReserve, metadata...)
}

func persistentJobAdmissionForCapture(jobsDir string, taskLimit, serviceLimit int, kind string, capture int64, streams int, excludeID string, reserveCheck func(string, int64) (bool, int64, error), metadata ...int64) *Response {
	if taskLimit < 1 || taskLimit > maxActivePersistentJobs {
		taskLimit = config.DefaultRuntimeSettings().PersistentTaskSlots
	}
	if serviceLimit < 1 || serviceLimit > maxActivePersistentServices {
		serviceLimit = config.DefaultRuntimeSettings().PersistentServiceSlots
	}
	counts, err := observeJobStorage(context.Background(), jobsDir, excludeID)
	if err != nil {
		resp := jobStateError("job_state_unavailable", err)
		return &resp
	}
	if counts.tasks > maxActivePersistentJobs || counts.services > maxActivePersistentServices {
		resp := jobStateError("job_state_unavailable", errors.New("active persistent jobs exceed the hard per-kind bounds"))
		return &resp
	}
	if (kind == "task" && counts.tasks >= taskLimit) || (kind == "service" && counts.services >= serviceLimit) {
		return &Response{Error: "persistent task/service execution capacity is busy", ReasonCode: "resource_limit", ErrorCode: "resource_limit", ErrorClass: "resource", Retryable: true, Status: "busy"}
	}
	if kind != "task" && kind != "service" {
		resp := jobStateError("job_state_unavailable", errors.New("unrecognized persistent job kind"))
		return &resp
	}
	if !validJobCaptureBytes(capture) || (streams != 1 && streams != 2) {
		resp := jobStateError("job_state_unavailable", errors.New("invalid admission-time job capture capacity"))
		return &resp
	}
	reserve := jobStorageAdd(counts.growthReserve(), (capture+jobLogHeaderSize)*int64(streams))
	for _, size := range metadata {
		reserve = jobStorageAdd(reserve, size)
	}
	ok, free, err := reserveCheck(jobsDir, reserve)
	if err != nil {
		resp := jobStateError("job_state_unavailable", err)
		return &resp
	}
	if !ok {
		return &Response{Error: fmt.Sprintf("job state filesystem has %d bytes available; %d required for existing growth, the requested rings, metadata and safety overhead", free, reserve), ReasonCode: "resource_limit", ErrorCode: "resource_limit", ErrorClass: "resource", Retryable: true, Status: "disk_pressure"}
	}
	return nil
}

// Kept as the pre-extension conservative fallback when the live inventory
// cannot be established; ordinary admission uses actual ring obligations.
func legacyUnknownJobReserve() int64 {
	return int64(maxPersistentJobClaims)*maxJobLogBytes + jobStateOverheadBytes
}

func jobStateHasReserve(path string, reserve int64) (bool, int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return false, 0, err
	}
	free := int64(stat.Bavail) * int64(stat.Bsize)
	return free >= reserve, free, nil
}

func (s *Server) cleanupCompletedJobArtifacts(jobsDir, claimsDir string) error {
	return s.cleanupCompletedJobArtifactsContext(context.Background(), jobsDir, claimsDir)
}

func (s *Server) cleanupCompletedJobArtifactsContext(ctx context.Context, jobsDir, claimsDir string) error {
	if err := s.cleanupInterruptedSyncSpoolsContext(ctx, jobsDir); err != nil {
		return err
	}
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return err
	}
	if err := cleanupExpiredProgramExtensionsContext(ctx, jobsDir, entries); err != nil {
		return err
	}
	claimPaths := map[string]string{}
	launching := map[string]bool{}
	err = visitJobClaims(ctx, claimsDir, func(path string, c jobClaim) error {
		if _, exists := claimPaths[c.JobID]; exists {
			return errors.New("ambiguous duplicate protected claims for job")
		}
		claimPaths[c.JobID] = path
		if c.State == "launching" {
			launching[c.JobID] = true
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	completed := []completedJobArtifact{}
	// Ordinary terminal jobs have already retired their command handoffs.
	// Collect those observations before a single PID1 inventory rather than
	// spawning systemctl once for every retained terminal record.
	var observedTerminal []completedJobArtifact
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".status") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".status")
		if _, err := safeID(id); err != nil {
			continue
		}
		// A possibly dispatched launch must be reconciled through its
		// protected claim; a worker-writable status alone cannot expire it.
		if launching[id] {
			continue
		}
		paths := jobPathsFor(jobsDir, id)
		// An active synchronous writer has no numeric status yet. Its
		// exclusive marker flock is the active proof; never treat the
		// missing persistent-job started marker as a stale completed Job.
		if _, markerErr := os.Lstat(filepath.Join(jobsDir, id+syncSpoolMarkerSuffix)); markerErr == nil {
			continue
		} else if !os.IsNotExist(markerErr) {
			return markerErr
		}
		status, modTime, err := s.readJobStatusValue(paths.status)
		if err != nil {
			return err
		}
		artifact, err := s.hasRetainedArtifact(paths, status)
		if err != nil {
			return err
		}
		_, numericErr := strconv.Atoi(status)
		knownTerminal := status == jobStatusUnknown || status == jobStatusStopped || numericErr == nil
		if !artifact && knownTerminal {
			if _, err := os.Lstat(paths.command); os.IsNotExist(err) {
				observedTerminal = append(observedTerminal, completedJobArtifact{id: id, modTime: modTime})
				continue
			} else if err != nil {
				return err
			}
		}
		if !artifact {
			active, err := jobUnitActiveContext(ctx, id)
			if err != nil {
				return err
			}
			if active {
				continue
			}
		}
		if status == "" {
			started, err := s.jobStarted(paths.started)
			if err != nil {
				return err
			}
			accepted := started
			if !accepted {
				accepted, err = jobHasStartedClaim(claimsDir, id)
				if err != nil {
					return err
				}
			}
			if !accepted {
				continue
			}
			// A started/accepted job whose transient unit is no longer
			// active/pending and has no durable numeric status ended with an
			// unknown completion state. Persist that state before retention.
			if err := s.markJobStatusUnknownIfEmpty(paths.status); err != nil {
				return err
			}
			status, modTime, err = s.readJobStatusValue(paths.status)
			if err != nil {
				return err
			}
		}
		if status != jobStatusUnknown && status != jobStatusStopped {
			if _, err := strconv.Atoi(status); err != nil {
				return fmt.Errorf("invalid job status file: %s", paths.status)
			}
		}
		if err := removeTerminalCommandHandoff(paths.command); err != nil {
			return err
		}
		completed = append(completed, completedJobArtifact{id: id, modTime: modTime, retainedData: artifact})
	}
	if len(observedTerminal) > 0 {
		ids, inventoryErr := activeAgentUnitIDsContext(ctx)
		active := make(map[string]bool, len(ids))
		for _, id := range ids {
			active[id] = true
		}
		for _, job := range observedTerminal {
			isActive := active[job.id]
			// An unavailable or malformed aggregate observation cannot impose a
			// new restriction on an otherwise valid exact-unit recovery.
			if inventoryErr != nil {
				var err error
				isActive, err = jobUnitActiveContext(ctx, job.id)
				if err != nil {
					return err
				}
			}
			if !isActive {
				completed = append(completed, job)
			}
		}
	}
	sort.Slice(completed, func(i, j int) bool { return completed[i].modTime.After(completed[j].modTime) })
	retained := s.cfg.EffectiveRuntime().EffectiveJobRetainedSets()
	if len(completed) > retained {
		for _, old := range completed[retained:] {
			if err := ctx.Err(); err != nil {
				return err
			}
			paths := jobPathsFor(jobsDir, old.id)
			// The batch is an optimization for classification, never affirmative
			// stop evidence. Before destructive expiry, recheck this exact unit
			// (except root-owned non-process artifacts). Preserve a unit that
			// appeared after the earlier observation.
			if !old.retainedData {
				active, err := jobUnitActiveContext(ctx, old.id)
				if err != nil {
					return err
				}
				if active {
					continue
				}
			}
			if err := removeJobPaths(paths); err != nil {
				return err
			}
			if path := claimPaths[old.id]; path != "" {
				if err := removeIfExists(path); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// A rollback target predating structured jobs may expire the ordinary
// artifacts without knowing their extensions. Only reap extensions whose
// primary artifacts have already expired and whose exact unit is inactive.
func cleanupExpiredProgramExtensions(jobsDir string, entries []os.DirEntry) error {
	return cleanupExpiredProgramExtensionsContext(context.Background(), jobsDir, entries)
}

func cleanupExpiredProgramExtensionsContext(ctx context.Context, jobsDir string, entries []os.DirEntry) error {
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		id := name
		for _, suffix := range []string{".program-status", ".plan-manifest", ".plan-journal"} {
			if strings.HasSuffix(name, suffix) {
				id = strings.TrimSuffix(name, suffix)
				break
			}
		}
		if id == name {
			continue
		}
		if _, err := safeID(id); err != nil {
			continue
		}
		paths := jobPathsFor(jobsDir, id)
		expired := true
		for _, path := range []string{paths.status, paths.log, paths.started, paths.command} {
			if _, err := os.Lstat(path); err == nil {
				expired = false
				break
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		if !expired {
			continue
		}
		// A surviving plan claim is recovery evidence even when the primary
		// files disappeared unexpectedly. Ordinary set expiry removes the
		// claim and files together; orphan cleanup must not erase this prefix.
		if strings.HasSuffix(name, ".plan-manifest") || strings.HasSuffix(name, ".plan-journal") {
			claim, _, found, err := findJobClaimForID(filepath.Join(jobsDir, "claims"), id)
			if err != nil {
				return err
			}
			if found && claim.PlanStages > 0 && claim.State != "failed" {
				continue
			}
		} else if _, err := os.Lstat(paths.planManifest); err == nil {
			// Let the plan-specific path decide whether the set is an orphan.
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		active, err := jobUnitActiveContext(ctx, id)
		if err != nil {
			return err
		}
		if !active {
			if err := removeIfExists(paths.stderr); err != nil {
				return err
			}
			if err := removeIfExists(paths.programStatus); err != nil {
				return err
			}
			if err := removeIfExists(paths.planManifest); err != nil {
				return err
			}
			if err := removeIfExists(paths.planJournal); err != nil {
				return err
			}
		}
	}
	return nil
}

// A retained report is not a process. Its versioned terminal extension is
// executor-owned, not writable by the worker. A normal worker's structured
// exit extension must never be mistaken for this record.
func (s *Server) hasRetainedArtifact(paths jobPaths, status string) (bool, error) {
	if status != jobStatusUnknown {
		return false, nil
	}
	owned := func(info os.FileInfo) bool {
		st, ok := info.Sys().(*syscall.Stat_t)
		return ok && st.Uid == uint32(os.Geteuid()) && info.Mode().IsRegular() && info.Mode().Perm()&0022 == 0
	}
	fi, err := os.Lstat(paths.programStatus)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !owned(fi) {
		return false, nil
	}
	f, err := s.openJobFile(paths.programStatus)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err = f.Stat()
	if err != nil {
		return false, err
	}
	if !owned(fi) {
		return false, nil
	}
	if err := lockJobStatusFile(f, syscall.LOCK_SH); err != nil {
		return false, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	raw, err := io.ReadAll(io.LimitReader(f, int64(len(jobArtifactRecord)+2)))
	if err != nil {
		return false, err
	}
	if string(raw) != jobArtifactRecord+"\n" {
		return false, nil
	}
	for _, path := range []string{paths.status, paths.log} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !owned(info) {
			return false, errors.New("retained artifact has unsafe ownership or mode")
		}
	}
	return true, nil
}

func retainedArtifactResponse(jobID string) Response {
	return Response{OK: true, Status: "artifact_available", JobID: jobID, ExitCode: -1, ProcessStarted: boolPtr(false),
		OperatorHint: "Retained non-process data; no command exit code applies. Read the artifact using job_output."}
}

// Terminal status is numeric runner exit evidence. The affirmative stop is
// separately recorded in the protected, atomically replaced Executor claim.
func (s *Server) jobTerminalReplayResponse(statusPath, jobID string) (Response, bool) {
	return s.jobTerminalReplayResponseForRequest(statusPath, jobID, Request{JobID: jobID})
}

func (s *Server) jobTerminalReplayResponseForRequest(statusPath, jobID string, req Request) (Response, bool) {
	status, _, err := s.readJobStatusValue(statusPath)
	if err != nil && !os.IsNotExist(err) {
		return jobStateError("job_status_unavailable", err), true
	}
	if artifact, err := s.hasRetainedArtifact(jobPathsFor(filepath.Dir(statusPath), jobID), status); err != nil {
		return jobStateError("job_status_unavailable", err), true
	} else if artifact {
		return retainedArtifactResponse(jobID), true
	}
	verified := false
	if status == "" || status == jobStatusUnknown || status == jobStatusStopped {
		claim, _, found, claimErr := findJobClaimForID(filepath.Join(s.cfg.StateDir, "jobs", "claims"), jobID)
		if claimErr != nil {
			return jobStateError("job_status_unavailable", claimErr), true
		}
		verified = found && claim.VerifiedStopped
	}
	if status == "" && !verified {
		return Response{}, false
	}
	active, err := jobUnitActive(jobID)
	if err != nil {
		return jobStateError("job_status_unavailable", err), true
	}
	if active {
		return Response{}, false
	}
	commandPath := strings.TrimSuffix(statusPath, ".status") + ".cmd"
	if err := removeTerminalCommandHandoff(commandPath); err != nil {
		return jobStateError("job_status_unavailable", err), true
	}
	if status != "" && status != jobStatusUnknown && status != jobStatusStopped {
		return s.jobTerminalResponseForRequest(statusPath, status, jobID, req), true
	}
	if verified {
		return verifiedJobStopResponse(jobID), true
	}
	if status == jobStatusStopped {
		return unknownJobLaunchResponse(jobID, "worker job status cannot prove a verified stop"), true
	}
	return terminalJobResponse(status, jobID), true
}

func (s *Server) readJobStatusValue(path string) (string, time.Time, error) {
	status, modTime, err := s.readJobRecord(path)
	if err == nil && status != "" && status != jobStatusUnknown && status != jobStatusStopped {
		if _, parseErr := strconv.Atoi(status); parseErr != nil {
			return "", time.Time{}, fmt.Errorf("invalid job status file: %s", path)
		}
	}
	return status, modTime, err
}

func (s *Server) readJobRecord(path string) (string, time.Time, error) {
	f, err := s.openJobFile(path)
	if err != nil {
		return "", time.Time{}, err
	}
	defer f.Close()
	// Coordinate readers with the runner's numeric exit writer and the
	// unknown-status reconciler on the same status inode.
	if err := lockJobStatusFile(f, syscall.LOCK_SH); err != nil {
		return "", time.Time{}, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil {
		return "", time.Time{}, err
	}
	if len(b) > 64 {
		return "", time.Time{}, fmt.Errorf("job status file exceeds limit: %s", path)
	}
	fi, err := f.Stat()
	if err != nil {
		return "", time.Time{}, err
	}
	return strings.TrimSpace(string(b)), fi.ModTime(), nil
}

func (s *Server) jobStarted(path string) (bool, error) {
	f, err := s.openJobFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 17))
	if err != nil {
		return false, err
	}
	if len(b) > 16 {
		return false, fmt.Errorf("job started marker exceeds limit: %s", path)
	}
	marker := strings.TrimSpace(string(b))
	if marker == "" {
		return false, nil
	}
	if marker != "started" {
		return false, fmt.Errorf("invalid job started marker: %s", path)
	}
	return true, nil
}

// Unknown reconciliation never overwrites numeric runner exit evidence.
// Verified stop proof resides in the root claim, not this worker-owned file.
// A worker can retain a file lock. Bound each privilege-crossing wait so
// status inspection and reconciliation cannot hang the root Executor.
func lockJobStatusFile(f *os.File, mode int) error {
	deadline := time.Now().Add(750 * time.Millisecond)
	for {
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("job status file is busy; retry after the writer finishes")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Server) markJobStatusUnknownIfEmpty(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || (st.Uid != 0 && st.Uid != s.workerUID) || fi.Mode().Perm()&0002 != 0 {
		return fmt.Errorf("job status file has unsafe ownership or mode: %s", path)
	}
	if err := lockJobStatusFile(f, syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil {
		return err
	}
	if len(b) > 64 {
		return fmt.Errorf("job status file exceeds limit: %s", path)
	}
	if strings.TrimSpace(string(b)) != "" {
		return nil
	}
	if s.jobUnknownBeforeWriteTestHook != nil {
		s.jobUnknownBeforeWriteTestHook()
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.WriteString(f, jobStatusUnknown+"\n"); err != nil {
		return err
	}
	return f.Sync()
}

func cleanupFailedJobClaims(jobsDir, claimsDir string) error {
	return cleanupFailedJobClaimsWithRetention(jobsDir, claimsDir, maxFailedJobClaims)
}

func cleanupFailedJobClaimsWithRetention(jobsDir, claimsDir string, retained int) error {
	entries, err := os.ReadDir(claimsDir)
	if err != nil {
		return err
	}
	type failedClaim struct {
		path    string
		modTime time.Time
	}
	failed := []failedClaim{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(claimsDir, entry.Name())
		claim, found, err := readJobClaim(path)
		if err != nil {
			return err
		}
		if !found || claim.State != "failed" {
			continue
		}
		id, err := safeID(claim.JobID)
		if err != nil {
			return fmt.Errorf("invalid failed claim job id: %w", err)
		}
		if err := removeJobPaths(jobPathsFor(jobsDir, id)); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		failed = append(failed, failedClaim{path: path, modTime: info.ModTime()})
	}
	sort.Slice(failed, func(i, j int) bool { return failed[i].modTime.After(failed[j].modTime) })
	if len(failed) <= retained {
		return nil
	}
	for _, old := range failed[retained:] {
		if err := os.Remove(old.path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func jobHasStartedClaim(claimsDir, jobID string) (bool, error) {
	c, _, found, err := findJobClaimForID(claimsDir, jobID)
	return found && c.State == "started", err
}

func jobStateError(code string, err error) Response {
	return Response{
		Error:      err.Error(),
		ReasonCode: code,
		ErrorCode:  code,
		ErrorClass: "state",
	}
}

func (s *Server) jobOutputBounded(req Request) (resp Response) {
	defer func() {
		// A byte-window observation is not a process-exit observation.
		resp.ExitCode = -1
		if resp.OK {
			// Legacy flat transcripts also need a recovery identity in
			// every returned window, not just the original launch result.
			resp.JobID = req.JobID
			if req.JobStream == "stderr" {
				resp.JobStream = "stderr"
			}
		}
	}()
	id, err := safeID(req.JobID)
	if err != nil {
		return Response{Error: err.Error(), ReasonCode: "invalid_job_id", ErrorCode: "invalid_job_id", ErrorClass: "validation"}
	}
	if req.Action == JobPlanOutputAction && req.StageID == "" {
		return fileError("invalid_stage_id", "validation", errors.New("stage_id is required"))
	}
	if req.StageID != "" && validateJobLabel("task", req.StageID) != nil {
		return fileError("invalid_stage_id", "validation", errors.New("invalid stage ID"))
	}
	paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), id)
	path := paths.log
	switch req.JobStream {
	case "", "stdout":
		// Default remains the merged log for Bash, stdout for a program.
	case "stderr":
		path = paths.stderr
	default:
		return fileError("invalid_job_stream", "validation", errors.New("stream must be stdout or stderr"))
	}
	f, err := s.openJobFile(path)
	if err != nil {
		code := "job_output_unavailable"
		if os.IsNotExist(err) {
			code = "job_not_found"
			if req.JobStream == "stderr" {
				code = "job_stream_unavailable"
			}
		}
		return Response{Error: err.Error(), ReasonCode: code, ErrorCode: code, ErrorClass: "state"}
	}
	defer f.Close()

	requested := req.Offset
	if requested < 0 {
		requested = 0
	}
	limit := req.Limit
	if limit <= 0 || limit > maxJobOutputReadBytes {
		limit = maxJobOutputReadBytes
	}

	var lockErr error
	if req.StageID != "" {
		lockErr = lockJobStatusFile(f, syscall.LOCK_SH)
	} else {
		lockErr = syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
	}
	if lockErr != nil {
		return jobStateError("job_output_unavailable", lockErr)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)

	fi, err := f.Stat()
	if err != nil {
		return jobStateError("job_output_unavailable", err)
	}
	header, ring, err := readJobLogHeader(f, fi.Size())
	if err != nil {
		return jobStateError("job_output_unavailable", err)
	}
	if !ring {
		if req.StageID != "" {
			return fileError("job_stage_output_unavailable", "state", errors.New("no stage-indexed ring evidence"))
		}
		return readLegacyJobOutput(f, fi.Size(), requested, limit)
	}
	if req.StageID != "" {
		receipt, start, end, final, err := s.jobPlanWindow(req, header)
		if err != nil {
			resp := fileError("job_stage_output_unavailable", "state", err)
			resp.JobID = id
			if receipt.ID != "" {
				resp.JobStage = &receipt
			}
			return resp
		}
		// Absolute offsets retain the original ring locator. Stage zero
		// starts at its own boundary, not at earlier stage bytes.
		available := min(end, max(start, header.AvailableFrom))
		effective := min(end, max(available, requested))
		want := min(int64(limit), end-effective)
		raw := make([]byte, int(want))
		if want > 0 {
			if err := readRingBytes(f, header, effective, raw); err != nil {
				return jobStateError("job_output_unavailable", err)
			}
		}
		output, encoding := encodeOutputBytes(raw)
		next := effective + want
		return Response{OK: true, JobID: id, JobStage: &receipt, Output: output, OutputEncoding: encoding, BytesSeen: int64(len(raw)), BytesReturned: int64(len(raw)),
			RequestedOffset: requested, Offset: int64Ptr(requested), StageEffectiveOffset: int64Ptr(effective), AvailableFromOffset: available, CurrentEnd: end, NextOffset: int64Ptr(next),
			EOF: boolPtr(final && next >= end), RetentionTruncated: max(requested, start) < available}
	}

	effective := requested
	retentionTruncated := false
	if effective < header.AvailableFrom {
		effective = header.AvailableFrom
		retentionTruncated = true
	}
	if effective > header.CurrentEnd {
		effective = header.CurrentEnd
	}
	remaining := header.CurrentEnd - effective
	want := int64(limit)
	if remaining < want {
		want = remaining
	}
	raw := make([]byte, int(want))
	if want > 0 {
		if err := readRingBytes(f, header, effective, raw); err != nil {
			return jobStateError("job_output_unavailable", err)
		}
	}
	output, encoding := encodeOutputBytes(raw)
	next := effective + int64(len(raw))
	return Response{
		OK:                  true,
		Output:              output,
		OutputEncoding:      encoding,
		BytesSeen:           int64(len(raw)),
		BytesReturned:       int64(len(raw)),
		JobID:               id,
		RequestedOffset:     requested,
		Offset:              int64Ptr(requested),
		AvailableFromOffset: header.AvailableFrom,
		NextOffset:          int64Ptr(next),
		CurrentEnd:          header.CurrentEnd,
		EOF:                 boolPtr(next >= header.CurrentEnd),
		RetentionTruncated:  retentionTruncated,
	}
}

func readLegacyJobOutput(f *os.File, size, requested int64, limit int) Response {
	effective := requested
	if effective > size {
		effective = size
	}
	raw := make([]byte, minInt64(int64(limit), size-effective))
	if len(raw) > 0 {
		if _, err := f.ReadAt(raw, effective); err != nil && !errors.Is(err, io.EOF) {
			return jobStateError("job_output_unavailable", err)
		}
	}
	output, encoding := encodeOutputBytes(raw)
	next := effective + int64(len(raw))
	return Response{
		OK:                  true,
		Output:              output,
		OutputEncoding:      encoding,
		BytesSeen:           int64(len(raw)),
		BytesReturned:       int64(len(raw)),
		RequestedOffset:     requested,
		AvailableFromOffset: 0,
		Offset:              int64Ptr(requested),
		NextOffset:          int64Ptr(next),
		CurrentEnd:          size,
		EOF:                 boolPtr(next >= size),
	}
}

func minInt64(a, b int64) int {
	if a < b {
		return int(a)
	}
	return int(b)
}

func RunJobHelper(args []string) int {
	fs := flag.NewFlagSet("job-runner", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	commandPath := fs.String("command-file", "", "")
	logPath := fs.String("log-file", "", "")
	statusPath := fs.String("status-file", "", "")
	startedPath := fs.String("started-file", "", "")
	program := fs.Bool("program", false, "")
	plan := fs.Bool("plan", false, "")
	stderrPath := fs.String("stderr-file", "", "")
	if err := fs.Parse(args); err != nil || *commandPath == "" || *logPath == "" || *statusPath == "" || *startedPath == "" || (*program && *plan) || ((*program || *plan) != (*stderrPath != "")) {
		return jobRunnerFailureExit
	}

	if *plan {
		return runJobPlan(*commandPath, *logPath, *stderrPath, *statusPath, *startedPath)
	}

	logWriter, err := newJobLogWriter(*logPath)
	if err != nil {
		_ = retireRunnerCommandHandoff(*commandPath)
		if *program {
			_ = writeProgramJobStatus(*statusPath, jobProgramExit{ExitCode: -1, ProcessStarted: boolPtr(false), OutputIncomplete: true})
		} else {
			_ = writeJobStatus(*statusPath, jobRunnerFailureExit)
		}
		return jobRunnerFailureExit
	}
	defer logWriter.Close()

	exitCode := jobRunnerFailureExit
	var programExit *jobProgramExit
	if *program {
		programExit = &jobProgramExit{ExitCode: -1, ProcessStarted: boolPtr(false)}
	}
	defer func() {
		var err error
		if programExit != nil {
			// Both structured streams must be flushed before a terminal
			// record represents the captured result as complete.
			if closeErr := logWriter.Close(); closeErr != nil {
				programExit.OutputIncomplete = true
			}
			// Do not write to the already closed ring on status failure.
			if err := writeProgramJobStatus(*statusPath, *programExit); err != nil {
				fmt.Fprintf(os.Stderr, "[agent job runner could not persist exit status: %v]\n", err)
			}
			return
		} else {
			err = writeJobStatus(*statusPath, exitCode)
		}
		if err != nil {
			_, _ = logWriter.Write([]byte("\n[agent job runner could not persist exit status]\n"))
		}
	}()

	if err := writeJobMarker(*startedPath); err != nil {
		if cleanupErr := retireRunnerCommandHandoff(*commandPath); cleanupErr != nil {
			_, _ = logWriter.Write([]byte("\n[agent job runner could not retire protected command handoff after start-marker failure]\n"))
		}
		_, _ = logWriter.Write([]byte("\n[agent job runner could not persist start marker]\n"))
		return exitCode
	}
	commandLimit := maxCommandBytes
	if *program {
		commandLimit = maxExecutorRequestBytes
	}
	command, err := readAndRemoveJobCommandBounded(*commandPath, commandLimit)
	if err != nil {
		_, _ = logWriter.Write([]byte("\n[agent job runner rejected protected command handoff]\n"))
		return exitCode
	}

	if *program {
		exitCode = runJobProgram(command, logWriter, *stderrPath, programExit)
		return exitCode
	}
	cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-s")
	cmd.Stdin = bytes.NewReader(command)
	cmd.Stdout = logWriter
	cmd.Stderr = logWriter
	cmd.Env = os.Environ()
	err = cmd.Run()
	exitCode = commandExitCode(err)
	return exitCode
}

func commandExitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return jobRunnerFailureExit
}

func readAndRemoveJobCommand(path string) ([]byte, error) {
	return readAndRemoveJobCommandBounded(path, maxCommandBytes)
}

func readAndRemoveJobCommandBounded(path string, limit int) (command []byte, retErr error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	validated := false
	defer func() {
		if validated {
			if err := retireOpenedRunnerCommandHandoff(f, path); retErr == nil && err != nil {
				retErr = err
			}
			return
		}
		_ = f.Close()
	}()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) {
		return nil, errors.New("protected command handoff has unsafe ownership or type")
	}
	if fi.Mode().Perm()&0077 != 0 {
		validated = true
		return nil, errors.New("protected command handoff has unsafe mode")
	}
	validated = true
	command, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(command) > limit {
		return nil, errors.New("protected command handoff exceeds command size limit")
	}
	return command, nil
}

func retireRunnerCommandHandoff(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0077 != 0 {
		_ = f.Close()
		return errors.New("protected command handoff has unsafe ownership or mode")
	}
	return retireOpenedRunnerCommandHandoff(f, path)
}

func retireOpenedRunnerCommandHandoff(f *os.File, path string) error {
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) && !errors.Is(err, os.ErrPermission) && !errors.Is(err, syscall.EPERM) {
		return err
	}
	return nil
}

func writeJobMarker(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := io.WriteString(f, "started\n"); err != nil {
		return err
	}
	return f.Sync()
}

func writeJobStatus(path string, code int) error {
	return writeJobStatusText(path, strconv.Itoa(code))
}

func writeJobStatusText(path, status string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := lockJobStatusFile(f, syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(f, "%s\n", status); err != nil {
		return err
	}
	return f.Sync()
}

// Keep the original numeric status as the terminal commit marker, including
// for structured jobs. The small per-job extension preserves start/signal/
// capture evidence that older versions cannot represent. No separate journal.
type jobProgramExit struct {
	ExitCode         int
	Signal           int
	ProcessStarted   *bool
	OutputIncomplete bool
}

func (r jobProgramExit) status() string {
	return fmt.Sprintf("program:%d:%d:%t:%t", r.ExitCode, r.Signal, r.ProcessStarted != nil && *r.ProcessStarted, r.OutputIncomplete)
}

func writeProgramJobStatus(statusPath string, result jobProgramExit) error {
	extension := strings.TrimSuffix(statusPath, ".status") + ".program-status"
	if err := writeJobStatusText(extension, result.status()); err != nil {
		return fmt.Errorf("persist structured terminal evidence: %w", err)
	}
	// Do not publish completion before the extension is durable.
	return writeJobStatus(statusPath, result.ExitCode)
}

func parseJobProgramExit(status string) (jobProgramExit, error) {
	fields := strings.Split(status, ":")
	if len(fields) != 5 || fields[0] != "program" {
		return jobProgramExit{}, errors.New("invalid structured job status")
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return jobProgramExit{}, err
	}
	signal, err := strconv.Atoi(fields[2])
	if err != nil {
		return jobProgramExit{}, err
	}
	started, err := strconv.ParseBool(fields[3])
	incomplete, incompleteErr := strconv.ParseBool(fields[4])
	if err != nil || incompleteErr != nil || signal < 0 || (!started && (code != -1 || signal != 0)) || (signal != 0 && code != -1) {
		return jobProgramExit{}, errors.New("invalid structured job process evidence")
	}
	return jobProgramExit{ExitCode: code, Signal: signal, ProcessStarted: &started, OutputIncomplete: incomplete}, nil
}

func runJobProgram(command []byte, stdout *jobLogWriter, stderrPath string, result *jobProgramExit) int {
	stderr, err := newJobLogWriter(stderrPath)
	if err != nil {
		result.OutputIncomplete = true
		_, _ = stdout.Write([]byte("[agent job runner could not open separate stderr ring: " + err.Error() + "]\n"))
		return jobRunnerFailureExit
	}
	defer func() {
		// Release unused preallocation on normal runner completion; a
		// stopped/crashed unit is reconciled by ordinary job retention.
		if err := errors.Join(stderr.failure, stderr.Close(), stdout.failure); err != nil {
			result.OutputIncomplete = true
		}
	}()
	var spec ProgramSpec
	if err := json.Unmarshal(command, &spec); err != nil {
		_, _ = fmt.Fprintf(stderr, "[invalid structured program handoff: %v]\n", err)
		return jobRunnerFailureExit
	}
	if err := spec.validate(); err != nil {
		_, _ = fmt.Fprintf(stderr, "[invalid structured program: %v]\n", err)
		return jobRunnerFailureExit
	}
	cwd, err := os.Getwd()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "[job working directory unavailable: %v]\n", err)
		return jobRunnerFailureExit
	}
	// The authenticated launch sets a sanitized environment after selecting the
	// job UID. Reuse exactly the same path as the job's Bash execution.
	cmd := newProgramCommand(context.Background(), spec, cwd, executionPath(os.Getenv("HOME"), os.Geteuid() == 0))
	cmd.Env = os.Environ()
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	result.ProcessStarted = boolPtr(cmd.Process != nil)
	if cmd.ProcessState != nil {
		result.ExitCode = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			result.Signal = int(status.Signal())
		}
	}
	if err != nil && cmd.ProcessState == nil {
		_, _ = fmt.Fprintf(stderr, "[program start failed: %v]\n", err)
	}
	return commandExitCode(err)
}

func newJobLogWriter(path string) (*jobLogWriter, error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0002 != 0 {
		f.Close()
		return nil, errors.New("job log has unsafe ownership or mode")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)

	header, ring, err := readJobLogHeader(f, fi.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	if !ring {
		if fi.Size() != 0 {
			f.Close()
			return nil, errors.New("job log already contains legacy data")
		}
		header = jobLogHeader{Capacity: maxJobLogBytes}
		if err := writeJobLogHeader(f, header); err != nil {
			f.Close()
			return nil, err
		}
	}
	return &jobLogWriter{f: f, h: header}, nil
}

func (w *jobLogWriter) Write(p []byte) (n int, retErr error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer func() {
		if retErr != nil && w.failure == nil {
			w.failure = retErr
		}
	}()
	if len(p) == 0 {
		return 0, nil
	}
	if err := syscall.Flock(int(w.f.Fd()), syscall.LOCK_EX); err != nil {
		return 0, err
	}
	defer syscall.Flock(int(w.f.Fd()), syscall.LOCK_UN)

	n = len(p)
	oldEnd := w.h.CurrentEnd
	if int64(n) > math.MaxInt64-oldEnd {
		return 0, errors.New("job output logical offset overflow")
	}
	newEnd := oldEnd + int64(n)
	start := oldEnd
	data := p
	if int64(len(data)) > w.h.Capacity {
		skip := int64(len(data)) - w.h.Capacity
		data = data[skip:]
		start = newEnd - int64(len(data))
	}
	if err := writeRingBytes(w.f, w.h.Capacity, start, data); err != nil {
		return 0, err
	}
	available := newEnd - w.h.Capacity
	if available < 0 {
		available = 0
	}
	w.h.AvailableFrom = available
	w.h.CurrentEnd = newEnd
	if err := writeJobLogHeader(w.f, w.h); err != nil {
		return 0, err
	}
	return n, nil
}

func (w *jobLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := syscall.Flock(int(w.f.Fd()), syscall.LOCK_EX)
	if err == nil {
		if w.failure == nil {
			if fi, statErr := w.f.Stat(); statErr != nil {
				err = statErr
			} else if size := int64(jobLogHeaderSize) + min(w.h.CurrentEnd, w.h.Capacity); fi.Size() > size {
				err = w.f.Truncate(size)
			}
		}
		err = errors.Join(err, w.f.Sync())
		_ = syscall.Flock(int(w.f.Fd()), syscall.LOCK_UN)
	}
	closeErr := w.f.Close()
	w.f = nil
	if err != nil {
		return err
	}
	return closeErr
}

func writeJobLogHeader(f *os.File, h jobLogHeader) error {
	var raw [jobLogHeaderSize]byte
	copy(raw[:8], jobLogMagic[:])
	binary.LittleEndian.PutUint64(raw[8:16], uint64(h.Capacity))
	binary.LittleEndian.PutUint64(raw[16:24], uint64(h.AvailableFrom))
	binary.LittleEndian.PutUint64(raw[24:32], uint64(h.CurrentEnd))
	_, err := f.WriteAt(raw[:], 0)
	return err
}

func readJobLogHeader(f *os.File, size int64) (jobLogHeader, bool, error) {
	if size == 0 {
		return jobLogHeader{}, false, nil
	}
	if size < jobLogHeaderSize {
		return jobLogHeader{}, false, nil
	}
	var raw [jobLogHeaderSize]byte
	if _, err := f.ReadAt(raw[:], 0); err != nil {
		return jobLogHeader{}, false, err
	}
	if !bytes.Equal(raw[:8], jobLogMagic[:]) {
		return jobLogHeader{}, false, nil
	}
	h := jobLogHeader{
		Capacity:      int64(binary.LittleEndian.Uint64(raw[8:16])),
		AvailableFrom: int64(binary.LittleEndian.Uint64(raw[16:24])),
		CurrentEnd:    int64(binary.LittleEndian.Uint64(raw[24:32])),
	}
	expectedAvailable := h.CurrentEnd - h.Capacity
	if expectedAvailable < 0 {
		expectedAvailable = 0
	}
	if !validJobCaptureBytes(h.Capacity) || h.AvailableFrom < 0 || h.CurrentEnd < h.AvailableFrom || h.CurrentEnd-h.AvailableFrom > h.Capacity || h.AvailableFrom != expectedAvailable {
		return jobLogHeader{}, false, errors.New("invalid bounded job log header")
	}
	if size < int64(jobLogHeaderSize)+min(h.CurrentEnd, h.Capacity) {
		return jobLogHeader{}, false, errors.New("bounded job log is shorter than its recorded data")
	}
	if size > int64(jobLogHeaderSize)+h.Capacity {
		return jobLogHeader{}, false, errors.New("bounded job log exceeds physical size limit")
	}
	return h, true, nil
}

func writeRingBytes(f *os.File, capacity, logicalStart int64, data []byte) error {
	for len(data) > 0 {
		pos := logicalStart % capacity
		room := capacity - pos
		take := int64(len(data))
		if take > room {
			take = room
		}
		if _, err := f.WriteAt(data[:int(take)], int64(jobLogHeaderSize)+pos); err != nil {
			return err
		}
		data = data[int(take):]
		logicalStart += take
	}
	return nil
}

func readRingBytes(f *os.File, h jobLogHeader, logicalStart int64, dst []byte) error {
	for len(dst) > 0 {
		pos := logicalStart % h.Capacity
		room := h.Capacity - pos
		take := int64(len(dst))
		if take > room {
			take = room
		}
		if _, err := f.ReadAt(dst[:int(take)], int64(jobLogHeaderSize)+pos); err != nil {
			return err
		}
		dst = dst[int(take):]
		logicalStart += take
	}
	return nil
}
