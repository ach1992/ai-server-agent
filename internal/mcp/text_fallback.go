package mcp

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/secretoutput"
)

// diagnosticTextFallback is a deliberately small textual view of an unchanged
// structured Executor response. Its budget is measured AFTER quoting/escaping,
// and a reserved truncation marker never gets silently squeezed out.
func diagnosticTextFallback(resp executor.Response, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	const truncatedMarker = " diagnostic_truncated=true"
	budget := maxBytes - len(truncatedMarker)
	if budget < 0 {
		return truncatedMarker[:min(len(truncatedMarker), maxBytes)]
	}
	var b strings.Builder
	shortened := false
	add := func(s string) {
		if len(s) > budget-b.Len() {
			shortened = true
			return
		}
		b.WriteString(s)
	}
	addQuoted := func(key, value string, maxRaw int) {
		value = secretoutput.RedactDiagnosticText(value)
		if len(value) > maxRaw {
			value = value[:maxRaw]
			for !utf8.ValidString(value) {
				value = value[:len(value)-1]
			}
			shortened = true
		}
		prefix := " " + key + "="
		// Limit each quoted field's *encoded* footprint as well as its
		// source length. Otherwise control-byte escape expansion in a
		// single early field could displace later correlation/diagnostic
		// fields even with the continuation envelope already prioritized.
		remaining := min(budget-b.Len()-len(prefix), maxRaw*2+2)
		if remaining < 2 {
			shortened = true
			return
		}
		encoded := strconv.Quote(value)
		if len(encoded) > remaining {
			shortened = true
			// Quote expansion can be up to six bytes per source byte. Shrink
			// safely on a UTF-8 boundary instead of cutting a quoted field.
			for len(encoded) > remaining && len(value) > 0 {
				_, size := utf8.DecodeLastRuneInString(value)
				value = value[:len(value)-size]
				encoded = strconv.Quote(value)
			}
		}
		add(prefix + encoded)
	}
	addIdentity := func(key, value string) {
		if value == "" {
			return
		}
		// Correlation IDs are validated non-secret protocol identifiers, not
		// free-form diagnostic text. Never emit a clipped actionable value.
		if executor.ValidateCorrelationID(key, value) != nil {
			shortened = true
			return
		}
		add(" " + key + "=" + strconv.Quote(value))
	}
	// Place the actionable continuation envelope before expandable provider
	// text. The minimum 4096-byte budget can fit these bounded identifiers,
	// numeric windows and recovery instructions even with quoted control bytes.
	add(fmt.Sprintf("ok=%t audit_degraded=%t", resp.OK, resp.AuditDegraded))
	add(fmt.Sprintf(" retryable=%t timed_out=%t exit_code=%d", resp.Retryable, resp.TimedOut, resp.ExitCode))
	addIdentity("request_id", resp.RequestID)
	addIdentity("operation_id", resp.OperationID)
	if resp.Stderr != nil {
		addIdentity("stderr_job_id", resp.Stderr.JobID)
	}
	addIdentity("job_id", resp.JobID)
	addIdentity("session_id", resp.SessionID)
	addIdentity("session_epoch", resp.SessionEpoch)
	addIdentity("file_version", resp.FileVersion)
	if resp.JobStage != nil {
		addQuoted("stage_id", resp.JobStage.ID, 48)
		addQuoted("stage_state", resp.JobStage.State, 48)
		addQuoted("stage_reason", resp.JobStage.Reason, 80)
		add(fmt.Sprintf(" stage_output_incomplete=%t", resp.JobStage.OutputIncomplete))
		if resp.JobStage.ExitCode != nil {
			add(fmt.Sprintf(" stage_exit_code=%d", *resp.JobStage.ExitCode))
		}
		if resp.JobStage.ProcessStarted != nil {
			add(fmt.Sprintf(" stage_process_started=%t", *resp.JobStage.ProcessStarted))
		}
		if resp.JobStage.Signal != 0 {
			add(fmt.Sprintf(" stage_signal=%d", resp.JobStage.Signal))
		}
	}
	if resp.JobStream != "" {
		addQuoted("job_stream", resp.JobStream, 32)
	}
	if resp.ProcessStarted != nil {
		add(fmt.Sprintf(" process_started=%t signal=%d", *resp.ProcessStarted, resp.Signal))
	}
	if resp.JobState != "" {
		addQuoted("job_state", resp.JobState, 32)
	}
	addQuoted("status", resp.Status, 80)
	addQuoted("error_code", resp.ErrorCode, 80)
	addQuoted("reason_code", resp.ReasonCode, 80)
	addQuoted("error_class", resp.ErrorClass, 80)
	if resp.Delivery != nil {
		add(fmt.Sprintf(" original_ok=%t", resp.Delivery.OriginalOK))
		addQuoted("original_status", resp.Delivery.OriginalStatus, 80)
		addQuoted("original_error_code", resp.Delivery.OriginalErrorCode, 80)
		addQuoted("original_error_class", resp.Delivery.OriginalErrorClass, 80)
		addQuoted("original_reason_code", resp.Delivery.OriginalReasonCode, 80)
		addQuoted("omitted_fields", strings.Join(resp.Delivery.OmittedFields, ","), 256)
	}
	if resp.FileSize != nil {
		add(fmt.Sprintf(" file_size=%d", *resp.FileSize))
	}
	// Worst-case JSON escaping is six bytes per raw byte. Preserve
	// the familiar default-size recommendation when it fits, and derive
	// a smaller usable retry window at the minimum configured text budget.
	recoveryLimit := max(1, (maxBytes-2048)/6)
	if resp.JobPlan != nil {
		p := resp.JobPlan
		addQuoted("plan_aggregate", p.Aggregate, 32)
		add(fmt.Sprintf(" stage_count=%d stage_after=%d journal_consistent=%t", p.StageCount, p.After, p.JournalConsistent))
		addQuoted("selected_stage_id", p.SelectedStageID, 48)
		addQuoted("first_failure_id", p.FirstFailureID, 48)
		addQuoted("first_unknown_id", p.FirstUnknownID, 48)
		add("; stage receipts omitted from text fallback: use structuredContent or request job_status with the same after and a smaller limit, or exact stage_id; do not advance over undelivered receipts")
	} else if resp.IsRuntimeInventoryPage() {
		add("; runtime page omitted from text fallback: use structuredContent or retry the same filters and after with smaller limit; do not advance over undelivered items")
		// One very long original workspace can exceed even limit=1 at the
		// minimum text budget. Preserve its exact opaque handle, never a
		// clipped path or a cursor that skips omitted entries.
		if len(resp.RuntimeEntries) == 1 {
			entry := resp.RuntimeEntries[0]
			if entry.Kind == "browser" || entry.Kind == "dap" {
				addIdentity("session_id", entry.ID)
				add(" session_kind=" + entry.Kind + "; use the original exact workspace; full inventory entry omitted")
			}
		}
	} else if resp.RepositoryScanRoot != "" {
		add("; repository page omitted from text fallback: use structuredContent or retry the same path, filter and after with smaller limit; do not advance over undelivered items")
	} else if resp.RequestedCursor != nil {
		add(fmt.Sprintf(" requested_cursor=%d next_cursor=%d earliest=%d latest=%d retention_truncated=%t",
			*resp.RequestedCursor, resp.NextCursor, resp.Earliest, resp.Latest, resp.RetentionTruncated))
		add("; terminal events omitted from text fallback: use structuredContent or re-read with the same session_epoch from requested_cursor; do not advance next_cursor before consuming the events. For older Executor frames that do not fit, use structuredContent or increase the configured text budget")
	} else if resp.NextOffset != nil {
		add(fmt.Sprintf(" requested_offset=%d next_offset=%d", resp.RequestedOffset, *resp.NextOffset))
		if resp.EOF != nil {
			add(fmt.Sprintf(" eof=%t", *resp.EOF))
		}
		if resp.StageEffectiveOffset != nil {
			add(fmt.Sprintf(" stage_effective_offset=%d", *resp.StageEffectiveOffset))
		}
		if resp.JobID != "" {
			add(fmt.Sprintf(" available_from_offset=%d current_end=%d retention_truncated=%t",
				resp.AvailableFromOffset, resp.CurrentEnd, resp.RetentionTruncated))
		}
		// The output budget is raw bytes BEFORE Base64 and JSON encoding.
		limit := min(recoveryLimit, 4096)
		if resp.OutputEncoding == "base64" {
			// Known base64 bytes do not have control-byte escape expansion.
			limit = min(2048, max(1, (maxBytes-1024)*3/4))
		}
		add(fmt.Sprintf("; output omitted from text fallback: use structuredContent, or re-request the needed range starting at requested_offset with limit<=%d (keep file_version for files and job_stream/stage_id for jobs); only continue via the consumed window's next_offset; reduce limit if still omitted", limit))
	} else if resp.JobID != "" {
		add(fmt.Sprintf("; output omitted from text fallback: retrieve retained output using job_output(job_id, offset=0, limit<=%d), continuing with next_offset (retention is bounded)", min(recoveryLimit, 4096)))
	} else {
		add("; output omitted from text fallback: use structuredContent; no output recovery ID was returned")
	}
	if resp.JSONStatus != "" {
		addQuoted("json_status", resp.JSONStatus, 32)
	}
	if resp.Stderr != nil {
		if resp.Stderr.JobID != "" {
			add("; use job_output with stderr_job_id for the separate retained stderr transcript")
		}
		add(fmt.Sprintf(" stderr_bytes_seen=%d stderr_truncated=%t", resp.Stderr.BytesSeen, resp.Stderr.Truncated))
		if resp.Stderr.CaptureError != "" {
			addQuoted("stderr_capture_error", resp.Stderr.CaptureError, 160)
		}
		if resp.Stderr.JobID == "" && resp.Stderr.Output != "" && resp.Stderr.OutputEncoding == "utf-8" {
			// Native startup errors are often the final line of a verbose
			// stderr stream. Keep that cause even for text-only clients;
			// the full bounded, sanitized snapshot is structuredContent.
			preview := resp.Stderr.Output
			if len(preview) > 512 {
				preview = preview[len(preview)-512:]
				for len(preview) > 0 && !utf8.RuneStart(preview[0]) {
					preview = preview[1:]
				}
				shortened = true
			}
			addQuoted("stderr_preview", preview, 512)
		}
	}
	if resp.HTTPStatusCode != 0 {
		add(fmt.Sprintf(" http_status_code=%d", resp.HTTPStatusCode))
	}
	if resp.HTTPComplete != nil {
		add(fmt.Sprintf(" http_response_complete=%t", *resp.HTTPComplete))
	}
	if resp.OutputRecoveryError != "" {
		addQuoted("output_recovery_error", resp.OutputRecoveryError, 256)
	}
	if resp.Stage != "" {
		addQuoted("stage", resp.Stage, 80)
	}
	addQuoted("prerequisite_code", resp.PrerequisiteCode, 96)
	addQuoted("operator_hint", resp.OperatorHint, 520)
	add(fmt.Sprintf(" bytes_seen=%d bytes_returned=%d", resp.BytesSeen, resp.BytesReturned))
	addQuoted("output_encoding", resp.OutputEncoding, 64)
	add(fmt.Sprintf(" truncated=%t omitted_bytes=%d", resp.Truncated, resp.OmittedBytes))
	if resp.Error != "" {
		addQuoted("error", resp.Error, 240)
	}
	if resp.AuditDegraded {
		addQuoted("audit_error", resp.AuditError, 160)
		if resp.AuditError == "" {
			add(" audit_recovery=inspect_audit_and_operation_status")
		}
	}
	// Keep owner-visible Local MCP identity useful even when stderr or an
	// inventory exceeds the ordinary serialized text budget. Do not displace
	// earlier error/recovery metadata or truncate an entry into an ambiguous ID.
	if id := resp.LocalMCPIdentity; id != nil {
		addQuoted("local_mcp_transport", id.Transport, 32)
		if id.ServerName != "" {
			addQuoted("local_mcp_server_name", id.ServerName, 256)
		}
		if id.ServerNameTruncated {
			add(" local_mcp_server_name_truncated=true")
		}
	}
	for _, entry := range resp.RuntimeEntries {
		if entry.Kind != "local_mcp" || entry.LocalMCPIdentity == nil {
			continue
		}
		id := entry.LocalMCPIdentity
		add(fmt.Sprintf("\nlocal_mcp_session=%q status=%q transport=%q server_name=%q server_name_truncated=%t",
			entry.ID, entry.Status, id.Transport, id.ServerName, id.ServerNameTruncated))
	}
	if shortened {
		b.WriteString(truncatedMarker)
	}
	return b.String()
}
