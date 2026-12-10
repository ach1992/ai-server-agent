package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/secretoutput"
)

const maxCorrelationIDBytes = 128

type requestCorrelationContextKey struct{}

func WithNewRequestCorrelation(ctx context.Context) (context.Context, string, error) {
	id, err := newCorrelationID("req-")
	if err != nil {
		return ctx, "", err
	}
	return context.WithValue(ctx, requestCorrelationContextKey{}, id), id, nil
}

func RequestCorrelationID(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(requestCorrelationContextKey{}).(string)
	return id, ok && id != ""
}

func EnsureRequestCorrelationContext(ctx context.Context) (context.Context, string, error) {
	if id, ok := RequestCorrelationID(ctx); ok {
		return ctx, id, nil
	}
	return WithNewRequestCorrelation(ctx)
}

func newCorrelationID(prefix string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}

func auditActionName(req Request, fallback string) string {
	switch req.AuditAction {
	case "browser_setup", "browser_cleanup", "browser_run":
		return req.AuditAction
	default:
		return fallback
	}
}

func auditMode(root bool) string {
	if root {
		return "root"
	}
	return "worker"
}

// Only bounded workspace-relative target names are surfaced for structured
// worker write intent. Raw command bodies, root paths, and file content remain
// fingerprint-only. Names themselves may be sensitive; audit storage is protected.
func auditWorkspaceTargetPaths(req Request, action string) ([]string, int) {
	if req.Root || req.Action != action {
		return nil, 0
	}
	// Audit is a bounded diagnostic projection, independent of the number
	// of files a legitimate versioned edit can apply.
	const maxAuditTargetPaths = 12
	const maxAuditTargetPathBytes = 256
	paths := make([]string, 0, min(len(req.WorkspaceEdits)+1, maxAuditTargetPaths))
	omitted := 0
	add := func(candidate string) {
		if len(paths) >= maxAuditTargetPaths {
			omitted++
			return
		}
		clean, err := safeWorkspaceRelativeFile(candidate)
		if err != nil || !utf8.ValidString(clean) || len(clean) > maxAuditTargetPathBytes || strings.IndexFunc(clean, unicode.IsControl) >= 0 {
			omitted++
			return
		}
		paths = append(paths, clean)
	}
	switch action {
	case "workspace_write":
		add(req.Path)
	case "workspace_apply_edits":
		for _, edit := range req.WorkspaceEdits {
			add(edit.Path)
		}
	case "workspace_transfer":
		if req.TransferOp != "commit" {
			return nil, 0
		}
		add(req.Path)
	default:
		return nil, 0
	}
	if len(paths) == 0 {
		return nil, omitted
	}
	return paths, omitted
}

func (s *Server) beginActionAudit(req Request, action, mode, command, policyCategory string) *Response {
	if s.audit == nil {
		return nil
	}
	decision := "allowed"
	if req.Approval {
		decision = "approved"
	}
	entry := audit.Entry{
		Phase:          "start",
		Action:         auditActionName(req, action),
		Mode:           mode,
		PolicyCategory: policyCategory,
		Decision:       decision,
		Command:        command,
		RequestID:      req.RequestID,
		OperationID:    req.OperationID,
		ApprovalID:     req.ApprovalID,
		JobID:          req.JobID,
		PrincipalID:    req.PrincipalID,
		PrincipalClass: req.PrincipalClass,
		PrincipalName:  req.PrincipalName,
	}
	entry.TargetPaths, entry.TargetPathsOmitted = auditWorkspaceTargetPaths(req, action)
	if s.auditWriteHook != nil {
		if err := s.auditWriteHook("start"); err != nil {
			resp := auditUnavailableResponse(err)
			resp.RequestID = req.RequestID
			resp.OperationID = req.OperationID
			return &resp
		}
	}
	if err := s.audit.Write(entry); err != nil {
		resp := auditUnavailableResponse(err)
		resp.RequestID = req.RequestID
		resp.OperationID = req.OperationID
		return &resp
	}
	return nil
}

func (s *Server) finishActionAudit(req Request, action, mode, command, policyCategory string, started time.Time, resp Response) Response {
	resp.RequestID = req.RequestID
	resp.OperationID = req.OperationID
	if s.audit == nil {
		return resp
	}
	entry := audit.Entry{
		Phase:          "complete",
		Action:         auditActionName(req, action),
		Mode:           mode,
		PolicyCategory: policyCategory,
		Decision:       "executed",
		Success:        audit.Bool(resp.OK),
		ExitCode:       resp.ExitCode,
		DurationMS:     time.Since(started).Milliseconds(),
		ErrorClass:     resp.ErrorClass,
		ReasonCode:     resp.ReasonCode,
		Command:        command,
		RequestID:      req.RequestID,
		OperationID:    req.OperationID,
		ApprovalID:     req.ApprovalID,
		JobID:          firstNonEmpty(resp.JobID, req.JobID),
		PrincipalID:    req.PrincipalID,
		PrincipalClass: req.PrincipalClass,
		PrincipalName:  req.PrincipalName,
	}
	entry.TargetPaths, entry.TargetPathsOmitted = auditWorkspaceTargetPaths(req, action)
	if s.auditBeforeCompletionHook != nil {
		s.auditBeforeCompletionHook()
	}
	if auditErr := s.audit.WriteCompletion(entry); auditErr != nil {
		resp.AuditDegraded = true
		cause, omitted := secretoutput.BoundedDiagnosticText(auditErr.Error(), 512)
		resp.AuditError = "completion audit failed: " + cause
		if omitted != 0 {
			resp.AuditError += " [diagnostic truncated]"
		}
		resp.AuditError += "; repair audit path and restart executor; original operation outcome retained"
		// One log entry at the original completion failure, not every
		// later request that encounters the same latched condition.
		if !errors.Is(auditErr, audit.ErrDegraded) {
			log.Printf("audit_completion_failed time_utc=%s action=%q request_id=%q operation_id=%q cause=%q", time.Now().UTC().Format(time.RFC3339Nano), action, req.RequestID, req.OperationID, cause)
		}
	}
	return resp
}

func auditUnavailableResponse(err error) Response {
	detail := "required pre-action audit record could not be durably written; action was not started"
	if err != nil {
		msg, omitted := secretoutput.BoundedDiagnosticText(strings.TrimSpace(err.Error()), 512)
		if omitted != 0 {
			msg += " [diagnostic truncated]"
		}
		if msg != "" {
			detail += ": " + msg
		}
	}
	return Response{
		Error:        detail,
		ReasonCode:   "audit_unavailable",
		ErrorCode:    "audit_unavailable",
		ErrorClass:   "audit",
		Status:       "degraded_safety",
		OperatorHint: "Inspect the native audit/storage error and Agent health; resolve the actual cause before retrying. The requested action did not start.",
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// ValidateCorrelationID is shared by the authenticated protocol and its text
// projection so a valid non-secret correlation ID is never silently clipped.
func ValidateCorrelationID(name, value string) error {
	if value == "" {
		return nil
	}
	if len(value) > maxCorrelationIDBytes {
		return fmt.Errorf("%s exceeds %d bytes", name, maxCorrelationIDBytes)
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' && r != '.' && r != ':' {
			return fmt.Errorf("%s contains unsupported characters", name)
		}
	}
	return nil
}

func ensureRequestCorrelation(req *Request) error {
	if req.RequestID == "" {
		id, err := newCorrelationID("req-")
		if err != nil {
			return fmt.Errorf("generate request correlation id: %w", err)
		}
		req.RequestID = id
	}
	if err := ValidateCorrelationID("request_id", req.RequestID); err != nil {
		return err
	}
	if !req.Approval {
		req.ApprovalID = ""
	} else if req.ApprovalID == "" {
		id, err := newCorrelationID("approval-")
		if err != nil {
			return fmt.Errorf("generate approval correlation id: %w", err)
		}
		req.ApprovalID = id
	}
	return ValidateCorrelationID("approval_id", req.ApprovalID)
}

// Diagnostic read logging never changes the observed successful read.
func markReadAuditFailure(resp *Response, err error) {
	resp.AuditDegraded = true
	detail, omitted := secretoutput.BoundedDiagnosticText(err.Error(), 256)
	if omitted != 0 {
		detail += " [audit diagnostic truncated]"
	}
	resp.AuditError = "read succeeded, but diagnostic audit record could not be written: " + detail
}
