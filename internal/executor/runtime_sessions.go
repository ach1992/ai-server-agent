package executor

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"time"
)

// Publish only after the consumer's launch and its reconciliation have
// returned. Discovery must not expose a handle while startup still owns
// the protocol or its cleanup. A returned uncertain handle is useful too;
// listing never changes the existing exact-session authorization or lease.
func (s *Server) publishSessionRecovery(req Request, kind string, result Response) Response {
	if result.SessionID == "" {
		return result
	}
	entry, err := s.sessions.getForCleanup(req, result.SessionID)
	if err != nil || entry.kind != kind {
		return result
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.recoveryPublished = true
	if kind == "browser" {
		entry.recoveryLabel = entry.browserMode
		if entry.recoveryLabel == "" {
			entry.recoveryLabel = "shared"
		}
	} else {
		entry.recoveryLabel = req.Language
		if entry.recoveryLabel == "" {
			entry.recoveryLabel = "go"
		}
		if req.DebugMode != "" {
			entry.recoveryLabel += "/" + req.DebugMode
		}
	}
	return result
}

// Runtime capacity belongs to the Job/Terminal view. Explicit Browser/DAP
// pages deliberately do not scan PID1, probe adapters, inspect pages, drain
// protocol events or retain session identities in shared Job artifacts.
func (r Response) IsRuntimeInventoryPage() bool {
	if r.RuntimeCapacity != nil || r.RuntimeNextAfter != nil {
		return true
	}
	return len(r.RuntimeEntries) > 0 &&
		(r.RuntimeEntries[0].Kind == "browser" || r.RuntimeEntries[0].Kind == "dap")
}

func (s *Server) runtimeSessionList(ctx context.Context, req Request) Response {
	if req.Root || req.Approval {
		return fileError("invalid_principal", "authorization", errors.New("session discovery requires an authenticated worker principal"))
	}
	workspace := req.Workspace
	// Match the recorded identity, not a replacement directory or a
	// symlink's current target. Like exact cleanup, this can recover an
	// existing handle even after its source directory was removed.
	if workspace != "" && (!filepath.IsAbs(workspace) || filepath.Clean(workspace) != workspace) {
		return fileError("invalid_workspace", "validation", errors.New("session filter requires the original exact absolute workspace"))
	}
	prefix := runtimePagePrefix(req, workspace)
	after, err := runtimePageAfter(prefix, req.RuntimeAfter)
	if err != nil || req.Limit < 0 || (req.RuntimeAfter != "" && after.Phase != "session") {
		return fileError("invalid_runtime_page", "validation", errors.New("invalid session page cursor or limit"))
	}
	after.Phase = "session"
	limit := req.Limit
	if limit == 0 {
		limit = defaultRuntimePageSize
	}
	budget := max(1, s.cfg.EffectiveRuntime().TextFallbackBytes-2048)
	page := runtimePage{limit: min(limit, max(defaultRuntimePageSize, budget/64)), budget: budget}
	now := time.Now().UTC()
	result := Response{OK: true, Status: "observed", GeneratedAt: now, RuntimeAfter: req.RuntimeAfter,
		RuntimeEntries: []RuntimeEntry{},
		OperatorHint:   "Current Executor broker records only. Active is not protocol readiness. Use the exact workspace and handle with the matching status/close/stop tool. An empty page does not prove a launch never ran, past cleanup or survival after Executor replacement."}
	entries, membership, complete := s.sessions.observeRecoverySessions(ctx, req, workspace, now)
	if !complete {
		result.RuntimeObservationIncomplete = true
		result.OperatorHint += " Some matching records are starting, busy or unavailable; retry a fresh observation without replaying launch."
	}
	if after.Membership != "" && after.Membership != membership {
		after.Drift = true
	}
	after.Membership = membership
	if after.Drift {
		result.RuntimeObservationIncomplete = true
		result.OperatorHint += " Membership changed during pagination; deduplicate by kind and ID and restart for a fresh observation."
	}
	for _, entry := range entries {
		if entry.ID <= after.SessionAfter {
			continue
		}
		if err := page.offer(entry); err != nil {
			if !errors.Is(err, errRuntimePageFull) {
				result.RuntimeObservationIncomplete = true
			}
			next := runtimePageCursor(prefix, after)
			result.RuntimeNextAfter = &next
			break
		}
		after.SessionAfter = entry.ID
	}
	if ctx.Err() != nil {
		result.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		result.RuntimeObservationIncomplete = true
	}
	result.Truncated = result.RuntimeNextAfter != nil || result.RuntimeObservationIncomplete
	page.finish(&result)
	return result
}

// The broker map is already capacity-bound. A nonblocking observation
// neither prunes records nor extends a lease; unavailable records are
// explicit partial evidence, never silently treated as absent.
func (b *stdioSessionBroker) observeRecoverySessions(ctx context.Context, req Request, workspace string, now time.Time) ([]RuntimeEntry, string, bool) {
	if b == nil || ctx.Err() != nil || !b.mu.TryLock() {
		return nil, "unknown", false
	}
	defer b.mu.Unlock()
	entries := make([]RuntimeEntry, 0)
	membership := make([]string, 0)
	complete := true
	for _, entry := range b.sessions {
		if ctx.Err() != nil {
			complete = false
			break
		}
		if entry.kind != req.Kind || entry.ownerID != req.PrincipalID || entry.ownerClass != req.PrincipalClass ||
			(workspace != "" && entry.workspace != workspace) {
			continue
		}
		if !entry.mu.TryLock() {
			membership = append(membership, entry.id+":busy")
			complete = false
			continue
		}
		if !entry.recoveryPublished {
			membership = append(membership, entry.id+":unpublished")
			complete = false
			entry.mu.Unlock()
			continue
		}
		membership = append(membership, entry.id+":published")
		info := RuntimeEntry{Kind: entry.kind, ID: entry.id, Workspace: entry.workspace, Status: "unknown", Label: entry.recoveryLabel}
		if !entry.createdAt.IsZero() {
			info.CreatedAt = entry.createdAt.Format(time.RFC3339Nano)
		}
		if !entry.closed && !entry.exited && !entry.lastAuthenticatedAction.IsZero() {
			info.ExpiresAt = entry.lastAuthenticatedAction.Add(maxStdioSessionAge).UTC().Format(time.RFC3339Nano)
		}
		switch {
		case entry.cleanupErr != nil || (entry.kind == "dap" && entry.dap == nil) || (entry.kind == "browser" && entry.browser == nil):
			info.Status = "cleanup_unverified"
		case entry.exited:
			info.Status = "exited"
		case entry.closed:
			info.Status = "stopping"
		case !entry.lastAuthenticatedAction.IsZero() && !now.Before(entry.lastAuthenticatedAction.Add(maxStdioSessionAge)):
			info.Status = "expired_unverified"
		case entry.pid > 0 && entry.expiry != nil:
			info.Status = "active"
		}
		entry.mu.Unlock()
		entries = append(entries, info)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, runtimeMembership(membership, true), complete
}
