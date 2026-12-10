package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/ach1992/ai-server-agent/internal/secretoutput"
)

// Marshal the complete result when it fits. If it cannot cross the existing
// frame, retain an explicit outcome and recovery envelope instead of replacing
// a possibly already executed action with an anonymous resource error.
func encodeExecutorResponse(resp Response) []byte {
	payload, err := json.Marshal(resp)
	if err == nil && len(payload)+1 <= maxExecutorResponseBytes {
		return append(payload, '\n')
	}
	reason := "response_too_large"
	message := "executor response exceeded the local frame limit"
	if err != nil {
		reason = "response_encode_failed"
		message = "executor could not encode the complete response"
	}
	fallback := responseDeliveryFailure(resp, reason, message)
	payload, err = json.Marshal(fallback)
	if err == nil && len(payload)+1 <= maxExecutorResponseBytes {
		return append(payload, '\n')
	}
	// This residual path is only for malformed or unexpectedly enormous
	// metadata. Construct a minimal envelope from validated correlation
	// values rather than emitting a second oversized frame.
	minimal := Response{
		Error: message, ErrorCode: reason, ReasonCode: reason, ErrorClass: "data",
		Status: "output_incomplete", Stage: "response", GeneratedAt: resp.GeneratedAt,
		Delivery:     &ResponseDelivery{OriginalOK: resp.OK, OmittedFields: []string{"additional_response_fields"}},
		OperatorHint: "The operation may already have run. Inspect its authoritative state before retrying.",
	}
	if ValidateCorrelationID("request_id", resp.RequestID) == nil {
		minimal.RequestID = resp.RequestID
	}
	if ValidateCorrelationID("operation_id", resp.OperationID) == nil {
		minimal.OperationID = resp.OperationID
	}
	payload, _ = json.Marshal(minimal)
	return append(payload, '\n')
}

func responseDeliveryFailure(resp Response, reason, message string) Response {
	// Response is a value copy; do not mutate original pointed-to streams.
	delivery := &ResponseDelivery{
		OriginalOK: resp.OK, OriginalStatus: resp.Status,
		OriginalErrorCode: resp.ErrorCode, OriginalErrorClass: resp.ErrorClass,
		OriginalReasonCode: resp.ReasonCode,
	}
	omit := func(field string, present bool) {
		if present {
			delivery.OmittedFields = append(delivery.OmittedFields, field)
		}
	}
	omit("output", resp.Output != "")
	omit("json_output", len(resp.JSONOutput) != 0)
	omit("terminal_events", len(resp.TerminalEvents) != 0)
	omit("runtime_entries", len(resp.RuntimeEntries) != 0)
	omit("repository", resp.Repository != nil)
	omit("repositories", len(resp.Repositories) != 0)
	omit("repository_errors", len(resp.RepositoryErrors) != 0)
	omit("approval", resp.Approval != nil)
	outputOmitted := resp.Output != "" || resp.BytesReturned > 0
	eventsOmitted := len(resp.TerminalEvents) != 0
	runtimeOmitted := len(resp.RuntimeEntries) > 0
	runtimePageOmitted := runtimeOmitted && resp.IsRuntimeInventoryPage()
	repositoriesOmitted := len(resp.Repositories)+len(resp.RepositoryErrors) > 0
	if resp.Output != "" {
		resp.Truncated = true
	}
	if len(resp.JSONOutput) != 0 {
		resp.JSONStatus = "incomplete"
	}
	resp.Output, resp.JSONOutput = "", nil
	resp.TerminalEvents, resp.RuntimeEntries = nil, nil
	resp.Repository, resp.Repositories, resp.RepositoryErrors = nil, nil, nil
	resp.Approval = nil
	if resp.BytesReturned > 0 {
		resp.OmittedBytes += resp.BytesReturned
		resp.BytesReturned, resp.HeadBytes, resp.TailBytes = 0, 0, 0
		resp.Truncated = true
	}
	if resp.Stderr != nil {
		stderr := *resp.Stderr
		omit("stderr.output", stderr.Output != "")
		if stderr.Output != "" {
			stderr.Truncated = true
		}
		stderr.Output = ""
		if stderr.BytesReturned > 0 {
			stderr.OmittedBytes += stderr.BytesReturned
			stderr.BytesReturned, stderr.HeadBytes, stderr.TailBytes = 0, 0, 0
			stderr.Truncated = true
		}
		resp.Stderr = &stderr
	}
	native, omitted := secretoutput.BoundedDiagnosticText(resp.Error, 4096)
	resp.Error = message
	if native != "" {
		resp.Error += "; original diagnostic: " + native
		if omitted != 0 {
			resp.Error += " [diagnostic truncated]"
		}
	}
	hint := "The response is incomplete; the original operation outcome is recorded separately. Do not repeat an uncertain effect."
	if resp.JobID != "" {
		hint += " Retrieve retained output using job_output with the returned job_id and stream/offset when present."
	}
	if resp.Stderr != nil && resp.Stderr.JobID != "" {
		hint += " Retrieve the separately retained stderr using stderr.job_id."
	}
	if runtimePageOmitted {
		resp.Truncated = true
		resp.RuntimeNextAfter = &resp.RuntimeAfter
		hint += " Runtime page omitted; retry the same filters and after with a smaller limit. Do not advance over undelivered items."
	}
	if resp.RepositoryScanRoot != "" && repositoriesOmitted {
		resp.RepositoryNextAfter = &resp.RepositoryAfter
		resp.DiscoveryTruncated = true
		hint += " Repository page omitted; retry the same path, filter and after with a smaller limit. Do not advance over undelivered items."
	}
	if resp.RequestedCursor != nil && eventsOmitted {
		resp.NextCursor = *resp.RequestedCursor
		hint += " Re-read from requested_cursor with the same session_epoch; do not advance over omitted events."
	}
	if resp.NextOffset != nil && outputOmitted {
		// No output bytes were delivered by the frame failure. Preserve
		// the requested position; a consumer must not skip the window.
		resp.NextOffset = int64Ptr(resp.RequestedOffset)
		if resp.EOF != nil {
			resp.EOF = boolPtr(false)
		}
		if resp.FileVersion != "" && resp.JobID == "" {
			hint += " Re-read the requested_offset with the same file_version; do not advance over omitted bytes."
		}
	}
	if resp.OperatorHint != "" {
		safe, omitted := secretoutput.BoundedDiagnosticText(resp.OperatorHint, 2048)
		hint += " " + safe
		if omitted != 0 {
			hint += " [diagnostic truncated]"
		}
	}
	resp.OK, resp.Retryable = false, false
	resp.Status, resp.Stage = "output_incomplete", "response"
	resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = reason, reason, "data"
	resp.OperatorHint = strings.TrimSpace(hint)
	resp.Delivery = delivery
	return resp
}

// Search already returns a serialized typed report. Unlike a generic
// Response envelope, its text view can deliver those exact JSON bytes
// directly. Do not reserve storage or serialize a second envelope for
// reports that fit; use the existing worker-held artifact path otherwise.
func (s *Server) retainSearchReport(ctx context.Context, resp Response) Response {
	// Native search errors may carry an authoritative partial report.
	// Helper/validation/transport failures without a report remain ordinary
	// error envelopes, not artifacts.
	if resp.Output == "" || (!resp.OK && resp.Status != "partial") {
		return resp
	}
	// Audit degradation is an exceptional path. Do not decode and re-encode
	// successful normal reports just to attach optional diagnostics.
	if resp.AuditDegraded {
		var report WorkspaceSearchResult
		if err := json.Unmarshal([]byte(resp.Output), &report); err == nil {
			report.AuditDegraded, report.AuditError = true, resp.AuditError
			if raw, err := json.Marshal(report); err == nil {
				resp.Output = string(raw)
				resp.BytesSeen, resp.BytesReturned = int64(len(raw)), int64(len(raw))
			}
		}
	}
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	if len(resp.Output) <= budget {
		return resp
	}
	return s.spoolWorkerReport(ctx, resp, budget)
}

// Only known worker reports/receipts use this path. No Browser/credential
// data or arbitrary response objects are persisted.
func workerReportNeedsRetention(resp Response, budget int) bool {
	if (resp.OutputEncoding != "json" && resp.OutputEncoding != "utf-8") || resp.Output == "" || resp.JobID != "" {
		return false
	}
	if len(resp.Output)+2048 > budget {
		return true
	}
	wire, err := json.Marshal(resp)
	return err != nil || len(wire)+2048 > budget
}

// Inspection sessions have closed by this point. Reuse the existing bounded
// worker admission (including its configured bounded waiter population) for
// storage. No unbounded population of reports can wait on disk reservation.
// A refused/canceled recovery attempt never changes the semantic outcome.
func (s *Server) retainInspectionReport(ctx context.Context, resp Response) Response {
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	if !workerReportNeedsRetention(resp, budget) {
		return resp
	}
	release, blocked := s.admitWorker(ctx)
	if blocked != nil {
		return workerReportRetentionFailure(resp, errors.New(blocked.Error+" ("+blocked.AdmissionReason+")"))
	}
	defer release()
	return s.spoolWorkerReport(ctx, resp, budget)
}

// Workspace helpers already hold the worker slot. Never reacquire it.
func (s *Server) retainWorkerReport(ctx context.Context, resp Response) Response {
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	if !workerReportNeedsRetention(resp, budget) {
		return resp
	}
	return s.spoolWorkerReport(ctx, resp, budget)
}

func workerReportRetentionFailure(resp Response, err error) Response {
	safe, omitted := secretoutput.BoundedDiagnosticText(err.Error(), 512)
	resp.OutputRecoveryError = "could not retain worker report: " + safe
	if omitted != 0 {
		resp.OutputRecoveryError += " [diagnostic truncated]"
	}
	return resp
}

func (s *Server) spoolWorkerReport(ctx context.Context, resp Response, budget int) Response {
	if err := ctx.Err(); err != nil {
		return workerReportRetentionFailure(resp, err)
	}
	// Known content: reserve exactly the actual report bytes; do not
	// allocate the command's 1 MiB preview or staging buffer.
	capture := &syncOutputCapture{server: s, artifact: true, ctx: ctx,
		max: min(s.syncOutputSpoolBytes(), int64(len(resp.Output)))}
	if int64(len(resp.Output)) > capture.max {
		return workerReportRetentionFailure(resp, errSyncOutputLimit)
	}
	if err := capture.spill(); err != nil {
		return workerReportRetentionFailure(resp, err)
	}
	_, writeErr := capture.Write([]byte(resp.Output))
	artifact := Response{}
	finishErr := capture.Finish(&artifact, budget)
	if finishErr == nil {
		finishErr = writeErr
	}
	if finishErr != nil {
		return workerReportRetentionFailure(resp, finishErr)
	}
	resp.JobID = artifact.JobID
	return resp
}

// Retain the exact typed inventory page only when its text representation
// cannot fit. The artifact includes scope, input and forward cursor. The
// compact envelope never advances an unconsumed cursor.
func (s *Server) retainInventoryPage(ctx context.Context, resp Response, kind string, workerHeld bool) Response {
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	raw, err := json.Marshal(resp)
	if err != nil {
		return workerReportRetentionFailure(resp, err)
	}
	if len(raw)+512 <= budget {
		return resp
	}
	report := Response{OK: resp.OK, Status: resp.Status, Output: string(raw), OutputEncoding: "json"}
	if workerHeld {
		report = s.spoolWorkerReport(ctx, report, budget)
	} else {
		report = s.retainInspectionReport(ctx, report)
	}
	if report.JobID == "" {
		resp.OutputRecoveryError = report.OutputRecoveryError
		return resp
	}
	return Response{
		OK: resp.OK, Status: "output_incomplete", JobID: report.JobID,
		ExitCode: -1, OutputEncoding: "json", JSONStatus: "incomplete",
		BytesSeen: int64(len(raw)), OmittedBytes: int64(len(raw)), Truncated: true,
		Delivery: &ResponseDelivery{OriginalOK: resp.OK, OriginalStatus: resp.Status,
			OriginalErrorCode: resp.ErrorCode, OriginalErrorClass: resp.ErrorClass,
			OriginalReasonCode: resp.ReasonCode, OmittedFields: []string{kind + "_page"}},
		OperatorHint: "Complete " + kind + " inventory page retained as JSON. Read job_output from offset=0 through EOF; the artifact contains exact identities, input and forward cursor. Consume it before continuing discovery.",
	}
}
