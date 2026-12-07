package executor

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A plan is a finite ordered worker task, not a second scheduler. Native
// recipes (including parallel subprocesses) can be executed as a stage.
type JobPlan struct {
	Version int        `json:"version" jsonschema:"Execution plan contract version; currently 1"`
	Stages  []JobStage `json:"stages" jsonschema:"Ordered foreground stages; each reference names an earlier stage"`
}

type JobStage struct {
	ID       string       `json:"id" jsonschema:"Unique non-secret stage identifier (job label syntax)"`
	Command  string       `json:"command,omitempty" jsonschema:"Bash command; stdout includes stderr"`
	Program  *ProgramSpec `json:"program,omitempty" jsonschema:"Direct argv and stdin; separate stdout and stderr"`
	Requires []string     `json:"requires,omitempty" jsonschema:"Earlier stages that must have succeeded"`
	After    []string     `json:"after,omitempty" jsonschema:"Earlier stages that must have a known terminal outcome, including blocked"`
}

func (p *JobPlan) validate() error {
	if p == nil || p.Version != 1 || len(p.Stages) == 0 {
		return errors.New("nonempty execution plan version 1 required")
	}
	// The existing authenticated request frame bounds the total input. No
	// unrelated count/deadline cap: metadata is reserved for the actual plan.
	seen := make(map[string]bool, len(p.Stages))
	for _, st := range p.Stages {
		if st.ID == "" || validateJobLabel("task", st.ID) != nil {
			return errors.New("each stage requires a non-secret ID using job label syntax")
		}
		if seen[st.ID] {
			return fmt.Errorf("duplicate stage ID %q", st.ID)
		}
		if (strings.TrimSpace(st.Command) != "") == (st.Program != nil) || (st.Program != nil && st.Command != "") {
			return fmt.Errorf("stage %q must select exactly one nonempty command or program", st.ID)
		}
		if st.Program != nil {
			if err := st.Program.validate(); err != nil {
				return fmt.Errorf("stage %q: %w", st.ID, err)
			}
		} else if bad := commandInputError(st.Command); bad != nil {
			return fmt.Errorf("stage %q: %s", st.ID, bad.Error)
		}
		deps := make(map[string]bool, len(st.Requires)+len(st.After))
		for _, group := range [][]string{st.Requires, st.After} {
			for _, dep := range group {
				if !seen[dep] || deps[dep] {
					return fmt.Errorf("stage %q has a duplicate or non-earlier dependency", st.ID)
				}
				deps[dep] = true
			}
		}
		seen[st.ID] = true
	}
	return nil
}

const (
	JobPlanStartAction  = "start_job_plan_v1"
	JobPlanStatusAction = "job_status_plan_v1"
	JobPlanOutputAction = "job_output_plan_v1"
	planManifestSize    = 56 // fixed ID + stream mode, root-owned
	planEventSize       = 64 // independently committed dispatch and terminal observations
	planDefaultPage     = 8
	planMaxStages       = maxExecutorRequestBytes / len(`{"id":"x","command":"x"}`) // implied by existing request frame
	planMaxPage         = 256                                                       // response projection, not an execution limit

	planDispatch byte = 1
	planSuccess  byte = 2
	planFailure  byte = 3
	planBlocked  byte = 4

	planCauseExit    byte = 1
	planCauseSignal  byte = 2
	planCauseStart   byte = 3
	planCauseCapture byte = 4
	planCauseRequire byte = 5
)

// Job handles are opaque decimal strings, including for older raw-output
// readers. Ordinary timestamp and random decimal IDs are canonical (no
// leading zero). Reserve a leading zero for the new, unreleased plan mode
// so a missing manifest/claim cannot turn a plan into an ordinary success.
// This discriminator conveys no authority; all plan evidence is still checked.
func isPlanJobID(id string) bool { return len(id) > 1 && id[0] == '0' }

func (r Request) hasSeparateJobStreams() bool { return r.Program != nil || r.Plan != nil }
func isStartJobAction(action string) bool {
	return action == "start_job" || action == JobPlanStartAction
}

func (req Request) planMetadataBytes() int64 {
	if req.Plan == nil {
		return 0
	}
	return planMetadataSize(len(req.Plan.Stages))
}

func planMetadataSize(count int) int64 {
	return int64(count) * (planManifestSize + 2*planEventSize)
}

func planManifestRecord(st JobStage) [planManifestSize]byte {
	var b [planManifestSize]byte
	copy(b[:48], st.ID)
	if st.Program == nil {
		b[48] = 1
	}
	return b
}

func planManifestChecksum(st JobStage) uint32 {
	b := planManifestRecord(st)
	return crc32.ChecksumIEEE(b[:])
}

func decodePlanManifest(b []byte) (string, bool, error) {
	if len(b) != planManifestSize {
		return "", false, errors.New("incomplete stage manifest")
	}
	id := strings.TrimRight(string(b[:48]), "\x00")
	if id == "" || validateJobLabel("task", id) != nil || b[48] > 1 || !allZero(b[49:]) {
		return "", false, errors.New("invalid protected stage manifest")
	}
	return id, b[48] == 1, nil
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// The manifest contains no executable intent or dependency payload. The
// protected operation fingerprint binds the full plan; the runner consumes
// the existing one-time, private handoff. Preallocate exactly two fixed
// journal slots per stage so no live metadata growth can escape admission.
func (s *Server) preparePlanMetadata(paths jobPaths, p *JobPlan) error {
	m, err := os.OpenFile(paths.planManifest, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	for _, st := range p.Stages {
		b := planManifestRecord(st)
		if _, err = m.Write(b[:]); err != nil {
			break
		}
	}
	err = errors.Join(err, m.Sync(), m.Close())
	if err != nil {
		return err
	}
	if err := createJobFile(paths.planJournal, s.workerUID, s.workerGID); err != nil {
		return err
	}
	f, err := os.OpenFile(paths.planJournal, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	err = unix.Fallocate(int(f.Fd()), 0, 0, int64(len(p.Stages))*2*planEventSize)
	return errors.Join(err, f.Sync(), f.Close())
}

type planEvent struct {
	Ordinal     int
	Kind        byte
	Cause       byte
	Started     bool
	Incomplete  bool
	Exit        int
	Signal      int
	At          int64
	Stdout      int64
	Stderr      int64
	DurationMS  int64
	ManifestCRC uint32
}

// Fixed, versioned, checksummed records detect missing/torn slots without
// overwriting prior dispatch observations. This is worker observation, not
// root attestation or protection against a malicious same-UID process.
func (e planEvent) encode() [planEventSize]byte {
	var b [planEventSize]byte
	copy(b[:4], "AJP1")
	binary.LittleEndian.PutUint32(b[4:8], uint32(e.Ordinal))
	b[8], b[9] = e.Kind, e.Cause
	if e.Started {
		b[10] |= 1
	}
	if e.Incomplete {
		b[10] |= 2
	}
	binary.LittleEndian.PutUint32(b[12:16], uint32(int32(e.Exit)))
	binary.LittleEndian.PutUint32(b[16:20], uint32(e.Signal))
	binary.LittleEndian.PutUint64(b[24:32], uint64(e.At))
	binary.LittleEndian.PutUint64(b[32:40], uint64(e.Stdout))
	binary.LittleEndian.PutUint64(b[40:48], uint64(e.Stderr))
	binary.LittleEndian.PutUint64(b[48:56], uint64(e.DurationMS))
	binary.LittleEndian.PutUint32(b[56:60], e.ManifestCRC)
	binary.LittleEndian.PutUint32(b[60:64], crc32.ChecksumIEEE(b[:60]))
	return b
}

func decodePlanEvent(b []byte, ordinal int, dispatch bool, manifestCRC uint32) (planEvent, error) {
	if len(b) != planEventSize {
		return planEvent{}, errors.New("incomplete journal slot")
	}
	if allZero(b) {
		return planEvent{}, nil
	}
	if string(b[:4]) != "AJP1" || int(binary.LittleEndian.Uint32(b[4:8])) != ordinal ||
		b[10]&^byte(3) != 0 || b[11] != 0 || !allZero(b[20:24]) || binary.LittleEndian.Uint32(b[56:60]) != manifestCRC ||
		binary.LittleEndian.Uint32(b[60:64]) != crc32.ChecksumIEEE(b[:60]) {
		return planEvent{}, errors.New("invalid or torn journal slot")
	}
	e := planEvent{Ordinal: ordinal, Kind: b[8], Cause: b[9], Started: b[10]&1 != 0, Incomplete: b[10]&2 != 0,
		Exit: int(int32(binary.LittleEndian.Uint32(b[12:16]))), Signal: int(binary.LittleEndian.Uint32(b[16:20])),
		At: int64(binary.LittleEndian.Uint64(b[24:32])), Stdout: int64(binary.LittleEndian.Uint64(b[32:40])), Stderr: int64(binary.LittleEndian.Uint64(b[40:48])), DurationMS: int64(binary.LittleEndian.Uint64(b[48:56])), ManifestCRC: manifestCRC}
	valid := e.At > 0 && e.Stdout >= 0 && e.Stderr >= 0 && e.Exit >= -1 && e.Exit <= 255 && e.Signal >= 0 && e.Signal <= 64 && e.DurationMS >= 0
	switch {
	case dispatch:
		valid = valid && e.Kind == planDispatch && e.Cause == 0 && e.DurationMS == 0 && !e.Started && !e.Incomplete && e.Exit == -1 && e.Signal == 0
	case e.Kind == planSuccess:
		valid = valid && e.Cause == planCauseExit && e.Started && !e.Incomplete && e.Exit == 0 && e.Signal == 0
	case e.Kind == planBlocked:
		valid = valid && e.Cause == planCauseRequire && e.DurationMS == 0 && !e.Started && !e.Incomplete && e.Exit == -1 && e.Signal == 0
	case e.Kind == planFailure:
		switch e.Cause {
		case planCauseExit:
			valid = valid && e.Started && !e.Incomplete && e.Exit > 0 && e.Signal == 0
		case planCauseSignal:
			valid = valid && e.Started && !e.Incomplete && e.Exit == -1 && e.Signal > 0
		case planCauseStart:
			valid = valid && !e.Started && !e.Incomplete && e.Exit == -1 && e.Signal == 0
		case planCauseCapture:
			valid = valid && e.Incomplete && (e.Started || e.Exit == -1 && e.Signal == 0) && (e.Signal == 0 || e.Exit == -1)
		default:
			valid = false
		}
	default:
		valid = false
	}
	if !valid {
		return planEvent{}, errors.New("invalid journal event semantics")
	}
	return e, nil
}

func commitPlanEvent(f *os.File, e planEvent) error {
	// A worker can wait for an in-progress read without inventing a stage
	// deadline. The existing supervised unit remains stoppable.
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	slot := int64(e.Ordinal-1) * 2
	if e.Kind != planDispatch {
		slot++
	}
	b := e.encode()
	n, err := f.WriteAt(b[:], slot*planEventSize)
	if err == nil && n != len(b) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		// A failed durability barrier is not a committed stage receipt.
		// Best effort invalidate only this slot; the aggregate stays unknown.
		_, _ = f.WriteAt(make([]byte, planEventSize), slot*planEventSize)
		_ = f.Sync()
		return err
	}
	return nil
}

func (w *jobLogWriter) planOffset() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.h.CurrentEnd
}

func (w *jobLogWriter) syncPlanStream() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return errors.Join(w.failure, w.f.Sync())
}

func stageCommand(st JobStage, cwd string) *exec.Cmd {
	if st.Program != nil {
		return newProgramCommand(context.Background(), *st.Program, cwd, executionPath(os.Getenv("HOME"), false))
	}
	cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-s")
	cmd.Stdin = strings.NewReader(st.Command)
	return cmd
}

func runPlanStage(st JobStage, cwd string, out, stderr *jobLogWriter, start planEvent) planEvent {
	cmd := stageCommand(st, cwd)
	cmd.Env = os.Environ()
	cmd.Stdout, cmd.Stderr = out, stderr
	if st.Program == nil {
		cmd.Stderr = out // preserve Bash's merged stream
	}
	// Cmd.Run drains its non-file output pipes before returning. A
	// descendant retaining a pipe keeps the stage live; there is no hidden
	// timeout, interstage byte mixing or claim that escaped effects stopped.
	began := time.Now()
	err := cmd.Run()
	finish := planEvent{Ordinal: start.Ordinal, ManifestCRC: start.ManifestCRC, Kind: planFailure, Exit: -1, Started: cmd.Process != nil}
	if cmd.ProcessState != nil {
		finish.Exit = cmd.ProcessState.ExitCode()
		if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			finish.Signal = int(status.Signal())
		}
	}
	switch {
	case cmd.Process == nil:
		finish.Cause = planCauseStart
		_, _ = fmt.Fprintf(cmd.Stderr, "[program start failed: %v]\n", err)
	case finish.Signal != 0:
		finish.Cause = planCauseSignal
	case finish.Exit > 0:
		finish.Cause = planCauseExit
	case err == nil && finish.Exit == 0:
		finish.Kind, finish.Cause = planSuccess, planCauseExit
	default:
		finish.Cause, finish.Incomplete = planCauseCapture, true
		_, _ = fmt.Fprintf(cmd.Stderr, "[stage wait/capture failed: %v]\n", err)
	}
	if err := errors.Join(out.syncPlanStream(), stderr.syncPlanStream()); err != nil {
		finish.Kind, finish.Cause, finish.Incomplete = planFailure, planCauseCapture, true
	}
	finish.DurationMS = time.Since(began).Milliseconds()
	finish.At, finish.Stdout, finish.Stderr = time.Now().UnixNano(), out.planOffset(), stderr.planOffset()
	return finish
}

func runJobPlan(commandPath, logPath, stderrPath, statusPath, startedPath string) int {
	committed := false
	defer func() {
		if !committed {
			// Unknown is not a fabricated child exit or successful aggregate.
			_ = writeJobStatusText(statusPath, jobStatusUnknown)
		}
	}()
	if err := writeJobMarker(startedPath); err != nil {
		_ = retireRunnerCommandHandoff(commandPath)
		return jobRunnerFailureExit
	}
	command, err := readAndRemoveJobCommandBounded(commandPath, maxExecutorRequestBytes)
	if err != nil {
		return jobRunnerFailureExit
	}
	var p JobPlan
	if err := json.Unmarshal(command, &p); err != nil || p.validate() != nil {
		return jobRunnerFailureExit
	}
	out, err := newJobLogWriter(logPath)
	if err != nil {
		return jobRunnerFailureExit
	}
	defer out.Close()
	stderr, err := newJobLogWriter(stderrPath)
	if err != nil {
		return jobRunnerFailureExit
	}
	defer stderr.Close()
	journalPath := strings.TrimSuffix(statusPath, ".status") + ".plan-journal"
	journal, err := os.OpenFile(journalPath, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return jobRunnerFailureExit
	}
	defer journal.Close()
	fi, err := journal.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != int64(len(p.Stages))*2*planEventSize {
		return jobRunnerFailureExit
	}
	info, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || info.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0022 != 0 {
		return jobRunnerFailureExit
	}
	cwd, err := os.Getwd()
	if err != nil {
		return jobRunnerFailureExit
	}
	outcomes := make(map[string]byte, len(p.Stages))
	aggregate := 0
	for i, st := range p.Stages {
		start := planEvent{Ordinal: i + 1, ManifestCRC: planManifestChecksum(st), Kind: planDispatch, Exit: -1, At: time.Now().UnixNano(), Stdout: out.planOffset(), Stderr: stderr.planOffset()}
		blocked := false
		for _, dep := range st.Requires {
			if outcomes[dep] != planSuccess {
				blocked = true
				break
			}
		}
		// All previous stages are known terminal by construction; an
		// uncertain journal/capture failure stops dispatch, not a retry.
		if blocked {
			start.Kind, start.Cause = planBlocked, planCauseRequire
			if err := commitPlanEvent(journal, start); err != nil {
				return jobRunnerFailureExit
			}
			outcomes[st.ID], aggregate = planBlocked, 1
			continue
		}
		if err := commitPlanEvent(journal, start); err != nil {
			return jobRunnerFailureExit
		}
		finish := runPlanStage(st, cwd, out, stderr, start)
		if err := commitPlanEvent(journal, finish); err != nil {
			return jobRunnerFailureExit
		}
		outcomes[st.ID] = finish.Kind
		if finish.Kind != planSuccess {
			aggregate = 1
		}
		if finish.Incomplete {
			// Attribution/durability is lost. Preserve earlier evidence
			// and do not launch more potentially unverifiable effects.
			return jobRunnerFailureExit
		}
	}
	if err := errors.Join(out.Close(), stderr.Close()); err != nil {
		return jobRunnerFailureExit
	}
	ext := strings.TrimSuffix(statusPath, ".status") + ".program-status"
	if err := writeJobStatusText(ext, fmt.Sprintf("plan-v1:%d", aggregate)); err != nil {
		return jobRunnerFailureExit
	}
	if err := writeJobStatus(statusPath, aggregate); err != nil {
		return jobRunnerFailureExit
	}
	committed = true
	return aggregate
}

// A protected manifest must be owned by the Executor, not the worker. The
// existing job directory owns its pathname lifecycle. A worker-readable
// journal is never interpreted as an authorization decision.
func openPlanManifest(path string, count int) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || st.Uid != uint32(os.Geteuid()) || fi.Mode().Perm()&0077 != 0 ||
		fi.Size() != int64(count)*planManifestSize {
		f.Close()
		return nil, errors.New("protected stage manifest is missing, inconsistent or unsafe")
	}
	return f, nil
}
