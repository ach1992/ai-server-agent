package executor

import (
	"bufio"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Stage receipts are observations made by the ordinary worker runner. Only
// the protected claim, manifest identity and verified unit stop are Executor
// evidence. Ranges are absolute logical offsets in the existing job rings.
type JobStageReceipt struct {
	ID               string     `json:"id"`
	Ordinal          int        `json:"ordinal"`
	State            string     `json:"state"`
	Reason           string     `json:"reason,omitempty"`
	Merged           bool       `json:"merged"`
	DispatchAt       *time.Time `json:"dispatch_at,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	ProcessStarted   *bool      `json:"process_started,omitempty"`
	ExitCode         *int       `json:"exit_code,omitempty"`
	DurationMS       *int64     `json:"duration_ms,omitempty"`
	Signal           int        `json:"signal,omitempty"`
	OutputIncomplete bool       `json:"output_incomplete,omitempty"`
	StdoutStart      *int64     `json:"stdout_start,omitempty"`
	StdoutEnd        *int64     `json:"stdout_end,omitempty"`
	StderrStart      *int64     `json:"stderr_start,omitempty"`
	StderrEnd        *int64     `json:"stderr_end,omitempty"`
}

type JobPlanStatus struct {
	Version           int               `json:"version"`
	ObservedAt        time.Time         `json:"observed_at"`
	SelectedStageID   string            `json:"selected_stage_id,omitempty"`
	StageCount        int               `json:"stage_count"`
	Counts            map[string]int    `json:"counts"`
	Aggregate         string            `json:"aggregate"`
	JournalConsistent bool              `json:"journal_consistent"`
	AllStagesTerminal bool              `json:"all_stages_terminal"`
	VerifiedStopped   bool              `json:"verified_stopped,omitempty"`
	FirstFailureID    string            `json:"first_failure_id,omitempty"`
	FirstUnknownID    string            `json:"first_unknown_id,omitempty"`
	After             int               `json:"after"`
	NextAfter         *int              `json:"next_after,omitempty"`
	FinalStdoutEnd    int64             `json:"final_stdout_end"`
	FinalStderrEnd    int64             `json:"final_stderr_end"`
	Stages            []JobStageReceipt `json:"stages,omitempty"`
	EvidenceError     string            `json:"evidence_error,omitempty"`
}

func (s *Server) planClaim(id string) (jobClaim, bool, error) {
	c, _, found, err := findJobClaimForID(filepath.Join(s.cfg.StateDir, "jobs", "claims"), id)
	return c, found && c.PlanStages > 0, err
}

// Unknown plan evidence must not look like a successful child exit.
func unknownPlanResponse(id, message string) Response {
	r := unknownJobLaunchResponse(id, message)
	r.ExitCode = -1
	return r
}

func stageTime(ns int64) *time.Time {
	t := time.Unix(0, ns).UTC()
	return &t
}

func planReason(cause byte) string {
	switch cause {
	case planCauseExit:
		return "child_exit"
	case planCauseSignal:
		return "child_signal"
	case planCauseStart:
		return "process_start_failed"
	case planCauseCapture:
		return "output_capture_unavailable"
	case planCauseRequire:
		return "required_predecessor_not_successful"
	}
	return ""
}

func validPlanPair(start, end planEvent, prevOut, prevErr int64, merged bool) bool {
	if end.Kind == planBlocked {
		return start.Kind == 0 && end.Stdout == prevOut && end.Stderr == prevErr
	}
	return start.Kind == planDispatch && start.Stdout == prevOut && start.Stderr == prevErr &&
		end.Stdout >= start.Stdout && end.Stderr >= start.Stderr &&
		(!merged || end.Stderr == start.Stderr)
}

func stageFromEvents(r JobStageReceipt, start, end planEvent) JobStageReceipt {
	if start.Kind == planDispatch {
		r.DispatchAt = stageTime(start.At)
		r.StdoutStart, r.StderrStart = int64Ptr(start.Stdout), int64Ptr(start.Stderr)
	}
	if end.Kind == 0 {
		r.State, r.Reason = "unknown", "dispatch_unfinalized"
		r.OutputIncomplete = true
		return r
	}
	r.FinishedAt = stageTime(end.At)
	r.Reason = planReason(end.Cause)
	r.ProcessStarted = boolPtr(end.Started)
	r.OutputIncomplete = end.Incomplete
	r.StdoutEnd, r.StderrEnd = int64Ptr(end.Stdout), int64Ptr(end.Stderr)
	switch end.Kind {
	case planSuccess:
		r.State = "succeeded"
	case planFailure:
		r.State = "failed"
	case planBlocked:
		r.State = "blocked"
		r.StdoutStart, r.StderrStart = int64Ptr(end.Stdout), int64Ptr(end.Stderr)
	}
	if end.Kind != planBlocked {
		code := end.Exit
		r.ExitCode, r.Signal = &code, end.Signal
		r.DurationMS = int64Ptr(end.DurationMS)
	}
	return r
}

// Read a stable journal prefix with bounded memory. An ordinal cursor names
// an immutable manifest entry; counts and live observations may change on
// each call. Never skip invalid/missing earlier evidence to invent a suffix.
func (s *Server) readPlanStatus(c jobClaim, lifecycle string, after, limit int, selected string) (*JobPlanStatus, error) {
	p := &JobPlanStatus{Version: 1, ObservedAt: time.Now().UTC(), StageCount: c.PlanStages,
		Counts: map[string]int{}, JournalConsistent: true, Aggregate: "unknown",
		VerifiedStopped: c.VerifiedStopped, After: after, SelectedStageID: selected}
	paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), c.JobID)
	if after < 0 || after > c.PlanStages || limit < 0 || (selected != "" && (after != 0 || validateJobLabel("task", selected) != nil)) {
		return nil, errors.New("invalid stage selection or after ordinal")
	}
	if limit == 0 && after > 0 {
		limit = planDefaultPage
	}
	// Fit ordinary text clients as well as structured frames. This is a
	// page size, not a limit on executing or retaining stages.
	limit = min(limit, planMaxPage, max(1, (s.cfg.EffectiveRuntime().TextFallbackBytes-2048)/800))
	m, err := openPlanManifest(paths.planManifest, c.PlanStages)
	if err != nil {
		p.JournalConsistent, p.Counts["unknown"] = false, c.PlanStages
		p.EvidenceError = "protected stage manifest unavailable: " + err.Error()
		return p, nil
	}
	defer m.Close()
	manifest := bufio.NewReader(m)
	var journal io.Reader
	j, jerr := s.openJobFile(paths.planJournal)
	if jerr == nil {
		defer j.Close()
		if err := lockJobStatusFile(j, syscall.LOCK_SH); err != nil {
			jerr = err
		} else {
			defer syscall.Flock(int(j.Fd()), syscall.LOCK_UN)
			fi, err := j.Stat()
			if err != nil || fi.Size() != int64(c.PlanStages)*2*planEventSize {
				p.JournalConsistent = false
				p.EvidenceError = "journal length unavailable or inconsistent; retaining readable prefix only"
			}
			journal = bufio.NewReader(io.NewSectionReader(j, 0, int64(c.PlanStages)*2*planEventSize))
		}
	}
	if jerr != nil {
		p.JournalConsistent = false
		p.EvidenceError = "stage journal unavailable: " + jerr.Error()
	}
	var prevOut, prevErr int64
	gap, dispatchGap := 0, false
	gapID := ""
	missing := 0
	found := false
	lastPage := after
	for ordinal := 1; ordinal <= c.PlanStages; ordinal++ {
		var mb [planManifestSize]byte
		if _, err := io.ReadFull(manifest, mb[:]); err != nil {
			return nil, err
		}
		id, merged, err := decodePlanManifest(mb[:])
		if err != nil {
			return nil, err
		}
		r := JobStageReceipt{ID: id, Ordinal: ordinal, Merged: merged, State: "unknown", Reason: "journal_inconsistent"}
		var a, b [planEventSize]byte
		var ar, br error
		if journal != nil {
			_, ar = io.ReadFull(journal, a[:])
			_, br = io.ReadFull(journal, b[:])
		} else {
			ar, br = io.ErrUnexpectedEOF, io.ErrUnexpectedEOF
		}
		manifestCRC := crc32.ChecksumIEEE(mb[:])
		start, ae := decodePlanEvent(a[:], ordinal, true, manifestCRC)
		end, be := decodePlanEvent(b[:], ordinal, false, manifestCRC)
		if ar != nil || br != nil || ae != nil || be != nil {
			p.JournalConsistent = false
		}
		if gap != 0 {
			if !allZero(a[:]) || !allZero(b[:]) {
				p.JournalConsistent = false
			}
			missing++
			r.Reason = "not_observed"
		} else if ar == nil && br == nil && ae == nil && be == nil && end.Kind != 0 &&
			validPlanPair(start, end, prevOut, prevErr, merged) {
			r = stageFromEvents(r, start, end)
			prevOut, prevErr = end.Stdout, end.Stderr
		} else {
			gap, gapID, missing = ordinal, id, 1
			if ar == nil && br == nil && ae == nil && be == nil && end.Kind == 0 &&
				(start.Kind == 0 || start.Stdout == prevOut && start.Stderr == prevErr) {
				if start.Kind != 0 {
					dispatchGap = true
					r = stageFromEvents(r, start, end)
				} else {
					r.Reason = "not_observed"
				}
			} else {
				p.JournalConsistent = false
				if ar == nil && ae == nil && start.Kind == planDispatch && start.Stdout == prevOut && start.Stderr == prevErr {
					r = stageFromEvents(r, start, planEvent{})
					r.Reason = "terminal_receipt_inconsistent"
				}
			}
		}
		p.Counts[r.State]++
		if (r.State == "failed" || r.State == "blocked") && p.FirstFailureID == "" {
			p.FirstFailureID = id
		}
		if selected != "" {
			if id == selected {
				p.Stages = append(p.Stages, r)
				found = true
			}
		} else if ordinal > after && len(p.Stages) < limit {
			p.Stages = append(p.Stages, r)
			lastPage = ordinal
		}
	}
	if selected != "" && !found {
		return nil, errors.New("stage ID not present in protected plan manifest")
	}
	if selected == "" && lastPage < c.PlanStages {
		p.NextAfter = &lastPage
	}
	if gap != 0 {
		p.FirstUnknownID = gapID
		if p.JournalConsistent && (lifecycle == "running" || lifecycle == "accepted" || lifecycle == "stopped") {
			p.Counts["unknown"] -= missing
			p.FirstUnknownID = ""
			rest, first := "pending", "pending"
			if dispatchGap {
				first = "running"
			}
			if lifecycle == "stopped" && c.VerifiedStopped {
				rest, first = "not_run", "not_run"
				if dispatchGap {
					first = "stopped"
				}
			}
			p.Counts[first]++
			p.Counts[rest] += missing - 1
			for i := range p.Stages {
				r := &p.Stages[i]
				if r.Ordinal < gap {
					continue
				}
				r.State = rest
				if r.Ordinal == gap {
					r.State = first
				}
				if r.State == "not_run" {
					r.Reason, r.ProcessStarted = "verified_stop_before_dispatch", boolPtr(false)
				}
				if r.State == "stopped" {
					r.Reason = "unit_stop_verified_stage_effects_unconfirmed"
				}
			}
		}
	}
	if !p.JournalConsistent && p.EvidenceError == "" {
		p.EvidenceError = "missing, torn or inconsistent stage journal; prior valid prefix preserved"
	}
	p.FinalStdoutEnd, p.FinalStderrEnd = prevOut, prevErr
	p.AllStagesTerminal = gap == 0 && p.JournalConsistent
	switch {
	case lifecycle == "completed" && p.AllStagesTerminal && p.Counts["failed"]+p.Counts["blocked"] == 0:
		p.Aggregate = "succeeded"
	case lifecycle == "completed" && p.AllStagesTerminal:
		p.Aggregate = "failed"
	case lifecycle == "stopped" && c.VerifiedStopped:
		p.Aggregate = "stopped"
	case (lifecycle == "running" || lifecycle == "accepted") && p.JournalConsistent:
		p.Aggregate = "running"
	}
	return p, nil
}

func planLifecycle(r Response) string {
	switch r.Status {
	case "accepted", "completed", "stopped", "unknown":
		return r.Status
	}
	if r.OK && (strings.Contains(r.Status, "ActiveState=active") || strings.Contains(r.Status, "ActiveState=activating") || strings.Contains(r.Status, "ActiveState=deactivating")) {
		return "running"
	}
	return "unknown"
}

// Plans share exact-ID access with ordinary jobs. Principal-scoped replay and
// inventory do not imply a new per-job ACL for either existing or new views.
func (s *Server) attachPlanStatus(resp Response, req Request, c jobClaim) Response {
	resp.JobID = c.JobID
	lifecycle := planLifecycle(resp)
	p, err := s.readPlanStatus(c, lifecycle, req.StageAfter, req.Limit, req.StageID)
	if err != nil {
		r := fileError("job_plan_evidence_unavailable", "state", err)
		r.JobID = c.JobID
		return r
	}
	resp.JobPlan = p
	resp.Status = lifecycle
	if lifecycle == "completed" {
		paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), c.JobID)
		marker, _, err := s.readJobRecord(paths.programStatus)
		expected := 0
		if p.Aggregate == "failed" {
			expected = 1
		}
		if err != nil || !p.AllStagesTerminal || p.Aggregate == "unknown" ||
			marker != fmt.Sprintf("plan-v1:%d", expected) || resp.ExitCode != expected || p.Counts["unknown"] != 0 ||
			!s.planRingMatches(paths.log, p.FinalStdoutEnd) || !s.planRingMatches(paths.stderr, p.FinalStderrEnd) {
			p.Aggregate = "unknown"
			resp.OK, resp.ExitCode, resp.Status = false, -1, "unknown"
			resp.Error, resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = "plan terminal evidence unavailable or inconsistent", "job_plan_evidence_unavailable", "job_plan_evidence_unavailable", "state"
		}
		// The numeric legacy marker is the aggregate, not any child exit.
		resp.ProcessStarted, resp.Signal = nil, 0
	}
	if lifecycle == "unknown" {
		resp.OK, resp.ExitCode = false, -1
		if resp.ErrorCode == "" {
			resp.Error, resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = "plan lifecycle cannot be established", "unknown_completion", "unknown_completion", "state"
		}
	}
	return resp
}

func (s *Server) jobPlanWindow(req Request, header jobLogHeader) (JobStageReceipt, int64, int64, bool, error) {
	c, found, err := s.planClaim(req.JobID)
	if err != nil {
		return JobStageReceipt{}, 0, 0, false, err
	}
	if !found {
		return JobStageReceipt{}, 0, 0, false, errors.New("job has no retained execution plan")
	}
	// Caller holds the selected ring's read lock. A later stage cannot
	// append bytes while we observe the journal and this exact ring header.
	lifecycle := "unknown"
	if c.VerifiedStopped {
		lifecycle = "stopped"
	}
	p, err := s.readPlanStatus(c, lifecycle, 0, 1, req.StageID)
	if err != nil || p == nil || len(p.Stages) != 1 {
		if err == nil {
			err = errors.New("stage evidence is unavailable")
		}
		return JobStageReceipt{}, 0, 0, false, err
	}
	r := p.Stages[0]
	start, end := r.StdoutStart, r.StdoutEnd
	if req.JobStream == "stderr" {
		if r.Merged {
			return r, 0, 0, false, errors.New("Bash stage uses the merged stdout stream")
		}
		start, end = r.StderrStart, r.StderrEnd
	}
	if start == nil {
		return r, 0, 0, false, errors.New("stage output range not observed")
	}
	final := end != nil
	if !final && !p.JournalConsistent {
		return r, 0, 0, false, errors.New("unfinalized stage range is inconsistent")
	}
	last := header.CurrentEnd
	if final {
		last = *end
	}
	if *start < 0 || last < *start || last > header.CurrentEnd {
		return r, 0, 0, false, errors.New("stage receipt disagrees with retained ring offsets")
	}
	return r, *start, last, final || (c.VerifiedStopped && r.State == "stopped"), nil
}

func (s *Server) hasPlanManifest(paths jobPaths) bool {
	_, err := os.Lstat(paths.planManifest)
	return err == nil || !os.IsNotExist(err)
}

func (s *Server) planRingMatches(path string, end int64) bool {
	f, err := s.openJobFile(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := lockJobStatusFile(f, syscall.LOCK_SH); err != nil {
		return false
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	h, ring, err := readJobLogHeader(f, fi.Size())
	return err == nil && ring && h.CurrentEnd == end
}
