package executor

import (
	"encoding/json"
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
	if validateCorrelationID("request_id", resp.RequestID) == nil {
		minimal.RequestID = resp.RequestID
	}
	if validateCorrelationID("operation_id", resp.OperationID) == nil {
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

// retainWorkerReport uses the existing retained output mechanism for
// verified worker-authority inspection reports and edit receipts. It does not record arbitrary
// response objects or extend this path to protected Browser/credential data.
// Retention failure must not replace the verified semantic report or outcome.
func (s *Server) retainWorkerReport(resp Response) Response {
	if (resp.OutputEncoding != "json" && resp.OutputEncoding != "utf-8") || resp.Output == "" || resp.JobID != "" {
		return resp
	}
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	wire, err := json.Marshal(resp)
	if err == nil && len(wire)+2048 <= budget {
		return resp
	}
	capture := newSyncOutputCapture(s)
	capture.forceSpool = true
	// The complete report is already known. Reserve its actual size rather
	// than preallocating the whole configured streaming budget.
	capture.max = min(capture.max, int64(len(resp.Output)))
	_, writeErr := capture.Write([]byte(resp.Output))
	// This is an artifact, not another executed process. Do not invent a
	// successful native exit for its synthetic retained-output status.
	artifact := Response{ExitCode: -1}
	finishErr := capture.Finish(&artifact, budget)
	if finishErr == nil {
		finishErr = writeErr
	}
	if finishErr != nil {
		safe, omitted := secretoutput.BoundedDiagnosticText(finishErr.Error(), 512)
		resp.OutputRecoveryError = "could not retain worker report: " + safe
		if omitted != 0 {
			resp.OutputRecoveryError += " [diagnostic truncated]"
		}
		return resp
	}
	resp.JobID = artifact.JobID
	return resp
}
