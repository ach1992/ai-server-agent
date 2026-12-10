package executor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultRuntimePageSize        = maxPersistentJobClaims + maxFailedJobClaims + maxConfigurableStdioSessions
	runtimeListObservationTimeout = 5 * time.Second
)

type RuntimeEntry struct {
	Kind             string            `json:"kind"`
	ID               string            `json:"id"`
	Workspace        string            `json:"workspace"`
	Status           string            `json:"status"`
	CreatedAt        string            `json:"created_at,omitempty"`
	ExpiresAt        string            `json:"expires_at,omitempty"`
	Label            string            `json:"label,omitempty"`
	LocalMCPIdentity *LocalMCPIdentity `json:"local_mcp_identity,omitempty"`
	Root             bool              `json:"root,omitempty"`
}

type RuntimeCapacity struct {
	WorkerLimit                int    `json:"worker_limit"`
	WorkersActive              int    `json:"workers_active"`
	WorkersWaiting             int    `json:"workers_waiting"`
	WorkerWaitLimit            int    `json:"worker_wait_limit"`
	WorkerAdmissionWaitSeconds int    `json:"worker_admission_wait_seconds"`
	WorkerWaitedTotal          uint64 `json:"worker_waited_total"`
	WorkerBusyTotal            uint64 `json:"worker_busy_total"`
	RootLimit                  int    `json:"root_limit"`
	RootActive                 int    `json:"root_active"`
	TaskLimit                  int    `json:"task_limit"`
	ServiceLimit               int    `json:"service_limit"`
	SessionLimit               int    `json:"session_limit"`
	TasksActive                int    `json:"tasks_active"`
	ServicesActive             int    `json:"services_active"`
	UnclassifiedActive         int    `json:"unclassified_active"`
	StateReliable              bool   `json:"state_reliable"`
}

func runtimeRank(s string) int {
	switch s {
	case "active", "pending":
		return 0
	case "unknown":
		return 1
	default:
		return 2
	}
}

func (s *Server) runtimeList(req Request) Response {
	return s.runtimeListContext(context.Background(), req)
}

func (s *Server) runtimeListContext(parent context.Context, req Request) Response {
	timeout := runtimeListObservationTimeout
	if s.runtimeListObservationTimeoutTest > 0 {
		timeout = s.runtimeListObservationTimeoutTest
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if req.PrincipalID == "" || req.PrincipalClass == "" {
		return fileError("invalid_principal", "authorization", errors.New("authenticated principal required for runtime discovery"))
	}
	switch req.Kind {
	case "browser", "dap":
		return s.runtimeSessionList(ctx, req)
	case "", "task", "service", "terminal":
	default:
		return fileError("invalid_kind", "validation", errors.New("kind must be task, service, terminal, browser, dap or omitted"))
	}
	workspace := ""
	if req.Workspace != "" {
		var err error
		workspace, err = s.workerCommandWorkspace(req.Workspace)
		if err != nil {
			return fileError("invalid_workspace", "validation", err)
		}
	}
	prefix := runtimePagePrefix(req, workspace)
	after, err := runtimePageAfter(prefix, req.RuntimeAfter)
	if err != nil || after.Phase == "session" || req.Limit < 0 {
		return fileError("invalid_runtime_page", "validation", errors.New("invalid runtime page cursor or limit"))
	}
	limit := req.Limit
	if limit == 0 {
		limit = defaultRuntimePageSize
	}
	// A page may be smaller than requested to fit the existing response
	// budget; no total inventory count is capped by this page size.
	budget := max(1, s.cfg.EffectiveRuntime().TextFallbackBytes-2048)
	limit = min(limit, max(defaultRuntimePageSize, budget/64))
	page := runtimePage{limit: limit, budget: budget}
	now := time.Now().UTC()
	response := Response{
		OK:              true,
		Status:          "observed",
		RuntimeAfter:    req.RuntimeAfter,
		GeneratedAt:     now,
		RuntimeEntries:  []RuntimeEntry{},
		RuntimeCapacity: &RuntimeCapacity{TaskLimit: s.persistentTaskCapacity(), ServiceLimit: s.persistentServiceCapacity(), SessionLimit: s.stdioSessionCapacity()},
	}
	capacity := response.RuntimeCapacity
	if s.runs != nil {
		capacity.WorkerLimit = cap(s.runs.worker)
		capacity.WorkersActive = len(s.runs.worker)
		capacity.WorkersWaiting = len(s.runs.workerWaiters)
		capacity.WorkerAdmissionWaitSeconds = s.cfg.EffectiveRuntime().WorkerAdmissionWaitSeconds
		if capacity.WorkerAdmissionWaitSeconds > 0 {
			capacity.WorkerWaitLimit = cap(s.runs.workerWaiters)
		}
		capacity.WorkerWaitedTotal = s.runs.workerWaited.Load()
		capacity.WorkerBusyTotal = s.runs.workerBusy.Load()
		capacity.RootLimit = cap(s.runs.root)
		capacity.RootActive = len(s.runs.root)
	}
	// A passive inspection never creates directories, claims, markers or units.
	if err := trustedDir(s.cfg.StateDir); err != nil {
		return jobStateError("runtime_unavailable", err)
	}
	jobsDir := filepath.Join(s.cfg.StateDir, "jobs")
	if err := trustedDir(jobsDir); err != nil {
		return jobStateError("runtime_unavailable", err)
	}
	ids, inventoryErr := activeAgentUnitIDsContext(ctx)
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = true
	}
	membership := runtimeMembership(ids, inventoryErr == nil)
	if inventoryErr != nil {
		after.Drift = true
		response.RuntimeObservationIncomplete = true
		if ctx.Err() != nil {
			response.Truncated = true
			return response
		}
	}
	if after.Membership == "" {
		after.Membership = membership
	} else if membership != after.Membership {
		// Keep making historical progress. On a changed live set, include
		// active records encountered in history instead of skipping any that
		// may not have been emitted during the earlier live phase.
		after.Drift = true
	}
	dir := filepath.Join(jobsDir, "claims")
	// Only cache bounded live claim locators, never historical records.
	// Each cached claim is re-read and validated before capacity is reported.
	activeClaims := s.runtimeActiveClaimHints(dir, active)
	seen := map[string]bool{}
	ambiguousActive := map[string]bool{}
	onChange := func() { after.Drift = true }
	observeClaim := func(name string, live bool) error {
		if s.runtimeClaimReadTestHook != nil {
			if err := s.runtimeClaimReadTestHook(ctx, name); err != nil {
				return err
			}
		}
		path := filepath.Join(dir, name)
		claim, found, err := readJobClaim(path)
		if err != nil {
			after.Partial, after.ClaimsIncomplete = true, true
			return nil
		}
		if !found {
			after.Drift = true
			return nil
		}
		id := claim.JobID
		if _, err := safeID(id); err != nil {
			after.Partial, after.ClaimsIncomplete = true, true
			return nil
		}
		if active[id] {
			if old, ok := activeClaims[id]; ambiguousActive[id] || ok && old.path != path {
				after.Partial, after.ClaimsIncomplete = true, true
				ambiguousActive[id] = true
				delete(activeClaims, id)
			} else {
				activeClaims[id] = runtimeActiveClaim{path: path, claim: claim}
			}
		}
		if live && !active[id] || !live && active[id] && !after.Drift {
			return nil
		}
		if req.Kind == "terminal" || claim.PrincipalID != req.PrincipalID || claim.PrincipalClass != req.PrincipalClass {
			return nil
		}
		if claim.Workspace == "" || (claim.Kind != "task" && claim.Kind != "service") {
			after.Partial = true
			return nil
		}
		if workspace != "" && workspace != claim.Workspace || req.Kind != "" && req.Kind != claim.Kind {
			return nil
		}
		if seen[id] {
			// A duplicate protected identity is not two distinct Jobs.
			// During a changed live sequence it may be a prior live item.
			if !after.Drift {
				after.Partial = true
			}
			return nil
		}
		status := "unknown"
		switch {
		case active[id]:
			status = "active"
		case inventoryErr != nil:
		case claim.State == "failed":
			status = "failed"
		case claim.State == "claimed":
			status = "pending"
		case claim.State == "launching" && !claim.VerifiedStopped:
			// A worker status alone cannot resolve an uncertain dispatch.
		default:
			value, readErr := s.readRuntimeJobStatus(filepath.Join(jobsDir, id+".status"))
			if readErr != nil && !os.IsNotExist(readErr) {
				after.Partial = true
			}
			if readErr == nil {
				if _, parseErr := strconv.Atoi(value); parseErr == nil {
					status = "completed"
				}
			}
			if status == "unknown" && claim.VerifiedStopped {
				status = "stopped"
			}
		}
		if err := page.offer(RuntimeEntry{Kind: claim.Kind, ID: id, Workspace: claim.Workspace, Status: status, CreatedAt: claim.CreatedAt, Label: claim.Label, Root: claim.Root}); err != nil {
			return err
		}
		seen[id] = true
		return nil
	}

	advance := func(phase string) {
		after.Phase = phase
		after.Directory = runtimeDirectoryCursor{}
		if phase == "history" {
			after.Directory = after.LiveDirectory
			after.Directory.Offset = 0
			after.LiveDirectory = runtimeDirectoryCursor{}
		}
	}
	finished := false
	for !finished {
		var done, changed bool
		var scanErr error
		switch after.Phase {
		case "live":
			if len(ids) == 0 || inventoryErr != nil {
				done = true
			} else {
				done, changed, scanErr = scanRuntimeDirectory(ctx, dir, &after.Directory, onChange, func(name string) error {
					return observeClaim(name, true)
				})
			}
			if done {
				after.LiveDirectory = after.Directory
				if len(activeClaims) != len(active) {
					after.Drift = true
				}
				advance("terminal")
			}
		case "terminal":
			if req.Kind != "" && req.Kind != "terminal" {
				done = true
			} else {
				recordsDir := filepath.Join(s.cfg.StateDir, "terminal-sessions")
				done, changed, scanErr = scanRuntimeDirectory(ctx, recordsDir, &after.Directory, onChange, func(name string) error {
					entry, found, err := s.runtimeTerminalEntry(ctx, recordsDir, name, req, workspace, now)
					if err != nil {
						after.Partial = true
						return nil
					}
					if found {
						return page.offer(entry)
					}
					return nil
				})
			}
			if done {
				if req.Kind == "terminal" {
					finished = true
				} else {
					advance("history")
				}
			}
		case "history":
			done, changed, scanErr = scanRuntimeDirectory(ctx, dir, &after.Directory, onChange, func(name string) error {
				return observeClaim(name, false)
			})
			finished = done
		}
		if changed {
			after.Drift = true
		}
		if scanErr != nil {
			if errors.Is(scanErr, errRuntimeDirectoryChanged) {
				response.RuntimeObservationIncomplete = true
				response.OperatorHint = "Runtime inventory directory was replaced; restart with after omitted. Earlier pages are not a snapshot."
				finished = true
			} else if errors.Is(scanErr, errRuntimePageFull) {
				// The rejected item has not advanced the native cookie.
			} else if ctx.Err() != nil {
				response.RuntimeObservationIncomplete = true
				response.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
			} else {
				response.RuntimeObservationIncomplete = true
				response.OperatorHint = "Runtime inventory unavailable: " + scanErr.Error()
				// Do not invent a cursor past an unobserved directory error.
				finished = true
			}
			break
		}
	}
	s.rememberRuntimeActiveClaims(active, activeClaims)
	capacity.StateReliable = inventoryErr == nil && !after.ClaimsIncomplete && !after.Drift
	for _, id := range ids {
		entry, found := activeClaims[id]
		claim := entry.claim
		if !found || (claim.Kind != "task" && claim.Kind != "service") || claim.Workspace == "" {
			capacity.UnclassifiedActive++
			capacity.StateReliable = false
			continue
		}
		if claim.Kind == "task" {
			capacity.TasksActive++
		} else {
			capacity.ServicesActive++
		}
	}
	response.RuntimeObservationIncomplete = response.RuntimeObservationIncomplete || after.Partial || after.Drift
	if !finished {
		next := runtimePageCursor(prefix, after)
		response.RuntimeNextAfter = &next
	}
	response.Truncated = !finished || response.RuntimeObservationIncomplete
	if response.OperatorHint == "" {
		if after.Drift {
			response.OperatorHint = "Live membership or directory changed during pagination. Continue to inspect history; deduplicate by kind and ID and restart for a fresh observation if needed."
		} else if after.Partial {
			response.OperatorHint = "Some protected records or status observations were unavailable; unknown status is not completion. Use exact job_status or retry a fresh observation."
		} else if response.RuntimeObservationIncomplete {
			response.OperatorHint = "Observation stopped at its deadline or PID1 was unavailable. Consume this page, then continue with runtime_next_after; retry if no progress."
		}
	}
	page.finish(&response)
	return s.retainInventoryPage(parent, response, "runtime", false)
}

type runtimeActiveClaim struct {
	path  string
	claim jobClaim
}

func (s *Server) runtimeActiveClaimHints(dir string, active map[string]bool) map[string]runtimeActiveClaim {
	s.runtimeActiveMu.Lock()
	hints := make(map[string]string, len(active))
	for id := range active {
		if path, ok := s.runtimeActivePaths[id]; ok {
			hints[id] = path
		}
	}
	s.runtimeActiveMu.Unlock()
	observed := make(map[string]runtimeActiveClaim, len(hints))
	for id, path := range hints {
		if filepath.Dir(path) != dir {
			continue
		}
		c, found, err := readJobClaim(path)
		if err == nil && found && c.JobID == id {
			observed[id] = runtimeActiveClaim{path: path, claim: c}
		}
	}
	return observed
}
func (s *Server) rememberRuntimeActiveClaims(active map[string]bool, observed map[string]runtimeActiveClaim) {
	s.runtimeActiveMu.Lock()
	defer s.runtimeActiveMu.Unlock()
	s.runtimeActivePaths = make(map[string]string, len(active))
	for id := range active {
		if entry, ok := observed[id]; ok {
			s.runtimeActivePaths[id] = entry.path
		}
	}
}

// Passive inventory does not wait on a worker-owned status lock. Deliver the
// protected identity with unknown status, and allow exact status reconciliation.
func (s *Server) readRuntimeJobStatus(path string) (string, error) {
	f, err := s.openJobFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return "", err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	b, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil {
		return "", err
	}
	if len(b) > 64 {
		return "", errors.New("job status exceeds size limit")
	}
	value := strings.TrimSpace(string(b))
	if value != "" && value != jobStatusUnknown && value != jobStatusStopped {
		if _, err := strconv.Atoi(value); err != nil {
			return "", err
		}
	}
	return value, nil
}

func (s *Server) runtimeTerminalEntry(ctx context.Context, recordsDir, name string, req Request, workspace string, now time.Time) (RuntimeEntry, bool, error) {
	id := strings.TrimSuffix(name, ".json")
	if !validTerminalID(id) {
		return RuntimeEntry{}, false, errors.New("invalid Terminal record identity")
	}
	f, err := os.OpenFile(filepath.Join(recordsDir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return RuntimeEntry{}, false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	var rec terminalRecord
	valid := err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() == 0600 && fi.Size() <= 4096
	if valid {
		st, ok := fi.Sys().(*syscall.Stat_t)
		valid = ok && st.Uid == uint32(os.Geteuid())
	}
	if valid {
		data, readErr := io.ReadAll(io.LimitReader(f, 4097))
		valid = readErr == nil && len(data) <= 4096 && json.Unmarshal(data, &rec) == nil
	}
	if !valid {
		return RuntimeEntry{}, false, errors.New("invalid protected Terminal record")
	}
	if rec.OwnerID != req.PrincipalID || rec.OwnerClass != req.PrincipalClass || rec.Root ||
		workspace != "" && rec.Workspace != workspace ||
		rec.ID != id || !validTerminalRecordVersion(rec) || !rec.Scoped || rec.Lifecycle != "active" ||
		!validTmuxSessionName(rec.Name) || !validTmuxPaneID(rec.Pane) ||
		!filepath.IsAbs(rec.Workspace) || filepath.Clean(rec.Workspace) != rec.Workspace ||
		rec.ExpiresAt.IsZero() || !rec.ExpiresAt.After(now) ||
		!passiveWorkerTerminalSocketPresent(s.cfg.StateDir, rec) {
		return RuntimeEntry{}, false, nil
	}
	status := "active"
	if err := s.verifyRuntimeTerminalBackend(ctx, rec.Name, rec.Version); err != nil {
		status = "unknown"
	}
	createdAt := rec.CreatedAt
	if rec.Version == 1 {
		createdAt = rec.ExpiresAt.Add(-maxStdioSessionAge)
	}
	return RuntimeEntry{Kind: "terminal", ID: rec.ID, Workspace: rec.Workspace, Status: status,
		CreatedAt: createdAt.UTC().Format(time.RFC3339Nano), ExpiresAt: rec.ExpiresAt.UTC().Format(time.RFC3339)}, true, nil
}

func (s *Server) verifyRuntimeTerminalBackend(ctx context.Context, name string, version int) error {
	if s.runtimeTerminalVerifyTestHook != nil {
		return s.runtimeTerminalVerifyTestHook(ctx, name)
	}
	if err := verifyScopedTerminalBackendVersionContext(ctx, name, version); err != nil {
		return err
	}
	if version == 2 {
		return verifyTerminalLeaseTimer(name)
	}
	return nil
}

// This read-only check parallels the production reconnect socket identity
// boundary without calling terminalRecordsDir (which creates directories),
// opening a tmux client, or refreshing a terminal expiry.
func passiveWorkerTerminalSocketPresent(stateDir string, rec terminalRecord) bool {
	base := filepath.Join(stateDir, "worker-terminals")
	if !filepath.IsAbs(rec.SocketDir) || rec.SocketDir == base ||
		!withinPath(base, rec.SocketDir) ||
		!strings.HasPrefix(filepath.Base(rec.SocketDir), ".asa-tmux-") {
		return false
	}
	socket := filepath.Join(rec.SocketDir, "socket")
	if len(socket) > terminalMaxUnixSocketPath {
		return false
	}
	info, err := os.Lstat(rec.SocketDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return false
	}
	info, err = os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	st, ok = info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}

// Read only one entry beyond the accepted state bound. A root-controlled
// namespace can still be corrupt; inventory must not allocate an unbounded
// list of directory names before setting truncated/unknown.
func readDirBounded(path string, limit int) ([]os.DirEntry, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	entries, err := f.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if len(entries) > limit {
		return entries[:limit], true, nil
	}
	return entries, false, nil
}
