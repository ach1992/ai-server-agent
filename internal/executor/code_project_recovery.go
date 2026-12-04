package executor

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// A distinct consumer kind, not another broker. Only executable project
// sessions can be recovered through the project API; passive LSP, DAP and
// other consumers cannot be stopped through it.
const projectLSPKind = "project_lsp"

type projectSessionInfo struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Running   *bool  `json:"running,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
}

func projectSessionSnapshot(entry *stdioSession) projectSessionInfo {
	entry.mu.Lock()
	defer entry.mu.Unlock()
	info := projectSessionInfo{SessionID: entry.id, Status: "starting"}
	// Startup owns the process until the broker publishes its timer, even
	// if a fast child has already exited.
	if entry.expiry == nil {
		return info
	}
	switch {
	case entry.cleanupErr != nil:
		info.Status = "cleanup_unverified"
	case entry.exited:
		info.Status = "exited"
		running := false
		info.Running = &running
	case entry.closed:
		info.Status = "stopping"
	case entry.pid > 0 && entry.expiry != nil:
		running := true
		info.Status, info.Running = "running", &running
	}
	if entry.exited {
		code := entry.exitCode
		info.ExitCode = &code
	}
	return info
}

func validateProjectSessionRecovery(spec *ProjectCodeSpec, req Request) error {
	if spec == nil || req.Root || req.Approval || req.PrincipalID == "" || req.PrincipalClass == "" ||
		!filepath.IsAbs(req.Workspace) || filepath.Clean(req.Workspace) != req.Workspace {
		return errors.New("authenticated worker and original exact absolute workspace required")
	}
	// Recovery selects an existing broker identity, never an implicit new
	// project execution or changed analysis context. The original directory
	// may no longer exist; do not require resolving it to stop its old process.
	if req.Path != "" || req.FileVersion != "" || len(spec.Queries) != 0 ||
		spec.Analyzer != "" || spec.CachePriming != nil || len(spec.Features) != 0 || spec.AllFeatures || spec.NoDefaultFeatures || spec.Target != "" {
		return errors.New("project session recovery accepts only operation, workspace and session_id")
	}
	switch spec.Operation {
	case "list":
		if req.SessionID != "" {
			return errors.New("list does not accept session_id")
		}
	case "status", "close":
		if req.SessionID == "" {
			return errors.New("session_id required")
		}
	default:
		return errors.New("unsupported project session operation")
	}
	return nil
}

func projectSessionRecoveryError(id, detail string, cause error) Response {
	r := fileError("code_project_cleanup_unverified", "state", fmt.Errorf("%s: %w", detail, cause))
	r.Status, r.SessionID = "cleanup_unverified", id
	r.OperatorHint = "Use code_project_inspect operation=status or close with the original workspace and session_id; list recovers current broker identities after a lost response. Audit failures require existing operator audit recovery."
	return r
}

func (s *Server) recoverProjectSession(req Request) Response {
	spec := req.ProjectCode
	if err := validateProjectSessionRecovery(spec, req); err != nil {
		return fileError("invalid_project_session_request", "validation", err)
	}
	if spec.Operation == "list" {
		entries := make([]projectSessionInfo, 0)
		if s.sessions != nil {
			s.sessions.mu.Lock()
			for _, e := range s.sessions.sessions {
				if e.kind == projectLSPKind && e.ownerID == req.PrincipalID && e.ownerClass == req.PrincipalClass && e.workspace == req.Workspace {
					entries = append(entries, projectSessionSnapshot(e))
				}
			}
			s.sessions.mu.Unlock()
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].SessionID < entries[j].SessionID })
		data, err := json.Marshal(entries)
		if err != nil {
			return fileError("response_encode_failed", "internal", err)
		}
		return Response{OK: true, Status: "observed", Output: string(data), OutputEncoding: "json", BytesSeen: int64(len(data)), BytesReturned: int64(len(data)),
			OperatorHint: "Current Executor broker records only; absence does not establish past cleanup or a surviving session after Executor replacement."}
	}
	entry, err := s.sessions.getForCleanup(req, req.SessionID)
	if err != nil || entry.kind != projectLSPKind || entry.workspace != req.Workspace {
		return fileError("session_not_found", "authorization", errSessionNotFound)
	}
	info := projectSessionSnapshot(entry)
	if spec.Operation == "status" {
		data, err := json.Marshal(info)
		if err != nil {
			return fileError("response_encode_failed", "internal", err)
		}
		result := Response{OK: true, Status: info.Status, SessionID: entry.id, Running: info.Running,
			Output: string(data), OutputEncoding: "json", BytesSeen: int64(len(data)), BytesReturned: int64(len(data))}
		if info.ExitCode != nil {
			result.ExitCode = *info.ExitCode
		}
		result.Stderr = sessionNativeDiagnostics(entry)
		return result
	}
	// The reservation is visible before the launch is complete. Never
	// race a stop against the still-unpublished process/pidfd/timer.
	if info.Status == "starting" {
		r := fileError("code_project_session_starting", "state", errors.New("original session launch is still being reconciled"))
		r.Status, r.SessionID, r.Retryable = "starting", entry.id, true
		return r
	}
	closeErr := s.workerStdioClose(req, entry.id)
	if !s.sessions.cleanlyRemoved(entry) {
		if closeErr == nil {
			closeErr = errors.New("broker completion could not be confirmed")
		}
		r := projectSessionRecoveryError(entry.id, "project session cleanup unverified", closeErr)
		r.Stderr = sessionNativeDiagnostics(entry)
		return r
	}
	if closeErr != nil && !errors.Is(closeErr, errSessionNotFound) {
		return Response{SessionID: entry.id, Status: "closed_audit_degraded", ErrorCode: "audit_degraded", ReasonCode: "audit_degraded", ErrorClass: "audit", AuditDegraded: true,
			Error: "Project process termination verified; audit completion degraded; existing operator audit recovery required", Stderr: sessionNativeDiagnostics(entry)}
	}
	return Response{OK: true, Status: "closed", SessionID: entry.id, Stderr: sessionNativeDiagnostics(entry)}
}

// Preserve the original semantic or startup outcome independently of
// cleanup. An audit failure after verified removal is not a live orphan.
func (s *Server) finishProjectSession(req Request, entry *stdioSession, resp Response) Response {
	closeErr := s.workerStdioClose(req, entry.id)
	if !resp.OK || closeErr != nil {
		resp.Stderr = sessionNativeDiagnostics(entry)
	}
	if s.sessions.cleanlyRemoved(entry) {
		if closeErr != nil && !errors.Is(closeErr, errSessionNotFound) {
			resp.OK, resp.Status, resp.AuditDegraded = false, "closed_audit_degraded", true
			resp.SessionID = entry.id
			resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = "audit_degraded", "audit_degraded", "audit"
			resp.Error = strings.TrimSpace(resp.Error + "; project process termination verified; audit completion degraded")
		}
		return resp
	}
	if closeErr == nil {
		closeErr = errors.New("broker completion could not be confirmed")
	}
	original := resp.Error
	if original != "" {
		original += "; "
	}
	recovery := projectSessionRecoveryError(entry.id, "project session cleanup unverified", closeErr)
	resp.OK, resp.Status, resp.SessionID = false, recovery.Status, recovery.SessionID
	resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = recovery.ErrorCode, recovery.ReasonCode, recovery.ErrorClass
	resp.Error = original + recovery.Error
	resp.OperatorHint = recovery.OperatorHint
	resp.Stderr = sessionNativeDiagnostics(entry)
	return resp
}
