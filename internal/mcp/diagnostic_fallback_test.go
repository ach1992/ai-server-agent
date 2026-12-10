package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/secretoutput"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDiagnosticTextFallbackRetainsFailureAndAuditWithMinimumBudget(t *testing.T) {
	for _, auditDegraded := range []bool{false, true} {
		resp := executor.Response{
			OK: auditDegraded, AuditDegraded: auditDegraded,
			Status: "native_failure", ErrorCode: "native_command_failed",
			ReasonCode: "native_command_failed", ErrorClass: "process",
			Retryable: false, TimedOut: true, ExitCode: 47,
			RequestID: "req-live-trace", OperationID: "operation-reconcile",
			Error:      "incus list failed at native CLI: socket missing, password=TOPSECRET; inspect daemon status",
			AuditError: "completion audit failed token=HIDDEN; check audit storage",
			Output:     strings.Repeat("\x00", 16<<10),
		}
		result, structured, err := responseResultWithLimit(resp, 4096)
		if err != nil {
			t.Fatal(err)
		}
		text := result.Content[0].(*mcpsdk.TextContent).Text
		for _, fragment := range []string{
			"ok=", "audit_degraded=", "native_command_failed", "request_id=\"req-live-trace\"",
			"operation_id=\"operation-reconcile\"", "retryable=false", "timed_out=true",
			"exit_code=47", "socket missing", "structuredContent",
		} {
			if !strings.Contains(text, fragment) {
				t.Errorf("degraded=%t: text omitted %q: %s", auditDegraded, fragment, text)
			}
		}
		if auditDegraded && !strings.Contains(text, "audit_error=") {
			t.Errorf("success with degraded audit failed to warn: %s", text)
		}
		if len(text) > 4096 || strings.Contains(text, "TOPSECRET") || strings.Contains(text, "HIDDEN") || strings.Contains(text, "\x00") {
			t.Errorf("fallback overflowed or leaked: %q", text)
		}
		if structured.Error != resp.Error || structured.AuditError != resp.AuditError ||
			structured.RequestID != resp.RequestID || structured.Output != resp.Output {
			t.Fatal("structured response was modified by the fallback")
		}
		if result.IsError == auditDegraded {
			t.Fatal("MCP IsError must track native OK, independently of degraded audit")
		}
	}
}

func TestDiagnosticTextFallbackExtremeMetadataStaysBounded(t *testing.T) {
	next, eof := int64(17), false
	resp := executor.Response{OK: false, ErrorCode: "request_failed", ReasonCode: "native_failed",
		Error: strings.Repeat("\x00", 3000), AuditDegraded: true, AuditError: strings.Repeat("\x00", 3000),
		RequestID: "req-critical", OperationID: "op-critical",
		FileVersion: strings.Repeat("\x00", 3000), JobID: "1234",
		NextOffset: &next, EOF: &eof,
		OutputEncoding: "base64", Output: strings.Repeat("\x00", 8192)}
	result, _, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	text := result.Content[0].(*mcpsdk.TextContent).Text
	if len(text) > 4096 || !strings.Contains(text, "diagnostic_truncated=true") ||
		!strings.Contains(text, "req-critical") || !strings.Contains(text, "audit_degraded=true") ||
		!strings.Contains(text, "job_id=") || !strings.Contains(text, "next_offset=17") ||
		!strings.Contains(text, "limit<=2048") {
		t.Fatalf("minimum fallback lost metadata/budget: len=%d %q", len(text), text)
	}
}

func TestDiagnosticTextFallbackPrioritizesCompleteRecoveryEnvelope(t *testing.T) {
	next, eof, fileSize := int64(9223372036854775807), true, int64(987654321)
	escaped := strings.Repeat("\x00\t", 2000)
	resp := executor.Response{
		OK: false, Status: escaped, ErrorCode: escaped, ReasonCode: escaped,
		ErrorClass: escaped, RequestID: strings.Repeat("R", 128), OperationID: strings.Repeat("O", 128),
		Error: escaped, AuditError: escaped, AuditDegraded: true,
		JobID: "job-stable-recovery-id", FileVersion: "sha256:valid-file-recovery-version",
		FileSize: &fileSize, RequestedOffset: 214, NextOffset: &next, EOF: &eof,
		AvailableFromOffset: 12, CurrentEnd: next, RetentionTruncated: true,
		OutputEncoding: "base64", Output: escaped,
	}
	result, structured, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	got := result.Content[0].(*mcpsdk.TextContent).Text
	for _, want := range []string{
		"diagnostic_truncated=true", "job_id=\"job-stable-recovery-id\"",
		"file_version=\"sha256:valid-file-recovery-version\"",
		"file_size=987654321", "requested_offset=214",
		"next_offset=9223372036854775807", "eof=true",
		"available_from_offset=12", "current_end=9223372036854775807",
		"retention_truncated=true", "limit<=2048", "structuredContent",
		"retryable=false", "audit_degraded=true",
		"status=", "error_code=", "reason_code=", "error_class=",
		"request_id=" + fmt.Sprintf("%q", resp.RequestID), "operation_id=" + fmt.Sprintf("%q", resp.OperationID), "error=", "audit_error=",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("recovery-critical fallback fragment lost: %s: %q", want, got)
		}
	}
	if len(got) > 4096 || strings.Contains(got, "\x00") {
		t.Fatalf("fallback exceeded exact text-byte budget: %d", len(got))
	}
	if structured.Output != resp.Output || structured.ErrorCode != resp.ErrorCode ||
		structured.FileVersion != resp.FileVersion || structured.RequestID != resp.RequestID {
		t.Fatal("priority fallback mutated structured content")
	}
}

func TestRepositoryGitFailureMCPEnvelopeDoesNotExposeAuthorization(t *testing.T) {
	for _, native := range []string{
		"git status exited 47: fatal: unable to read index; Authorization: Basic PRIVATE-BASE64; connection refused",
		"git status exited 47: fatal: unable to read index; Authorization: AWS4-HMAC-SHA256 Credential=TEST_ID/20261109/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-date, Signature=PRIVATE-SIGNATURE; connection refused",
	} {
		safe, _ := secretoutput.BoundedDiagnosticText(native, 4096)
		for _, fallback := range []bool{false, true} {
			resp := executor.Response{
				OK: false, ErrorCode: "git_failed", ReasonCode: "git_failed",
				ErrorClass: "process", ExitCode: 47, Error: safe,
			}
			if fallback {
				resp.Output = strings.Repeat("X", 16384)
			}
			result, structured, err := responseResultWithLimit(resp, 4096)
			if err != nil {
				t.Fatal(err)
			}
			text := result.Content[0].(*mcpsdk.TextContent).Text
			if strings.Contains(text, "PRIVATE-") || strings.Contains(structured.Error, "PRIVATE-") ||
				!strings.Contains(text, "git_failed") || !strings.Contains(text, "exit_code") ||
				!strings.Contains(structured.Error, "Authorization: [REDACTED]") ||
				!strings.Contains(structured.Error, "connection refused") {
				t.Fatalf("MCP repository diagnostic redaction/exit failed: fallback=%t text=%q structured=%+v", fallback, text, structured)
			}
		}
	}
}

func TestLocalMCPTextFallbackKeepsNativeDiagnosticTail(t *testing.T) {
	resp := executor.Response{
		SessionID: "stdio_fixture",
		ErrorCode: "downstream_transport_error",
		Stderr: &executor.ProgramStream{
			Output:         strings.Repeat("verbose startup\n", 300) + "missing dependency; token=[REDACTED]",
			OutputEncoding: "utf-8", BytesSeen: 10000, Truncated: true,
		},
	}
	out := diagnosticTextFallback(resp, 4096)
	for _, want := range []string{"session_id", "stdio_fixture", "missing dependency", "stderr_truncated=true", "diagnostic_truncated=true"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q from bounded diagnostics: %s", want, out)
		}
	}
	if len(out) > 4096 {
		t.Fatal("text fallback exceeded its bound")
	}
}

func TestLocalMCPIdentityTextFallback(t *testing.T) {
	identity := &executor.LocalMCPIdentity{Transport: "unix_http", ServerName: "Telyx"}
	resp := executor.Response{OK: true, SessionID: "stdio_fixture", LocalMCPIdentity: identity, Output: strings.Repeat("x", 5000)}
	result, structured, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	text := result.Content[0].(*mcpsdk.TextContent).Text
	if len(text) > 4096 || !strings.Contains(text, `local_mcp_transport="unix_http"`) || !strings.Contains(text, `local_mcp_server_name="Telyx"`) ||
		structured.LocalMCPIdentity == nil || *structured.LocalMCPIdentity != *identity {
		t.Fatalf("identity lost: %s", text)
	}
	inventory := executor.Response{OK: true, Status: "observed"}
	for i := range 64 {
		inventory.RuntimeEntries = append(inventory.RuntimeEntries, executor.RuntimeEntry{
			Kind: "local_mcp", ID: fmt.Sprintf("stdio_%032x", i), Status: "connected",
			LocalMCPIdentity: &executor.LocalMCPIdentity{Transport: "stdio", ServerName: "fixture" + strings.Repeat("x", 249), ServerNameTruncated: true},
		})
	}
	result, structured, err = responseResultWithLimit(inventory, 4096)
	if err != nil {
		t.Fatal(err)
	}
	text = result.Content[0].(*mcpsdk.TextContent).Text
	if len(text) > 4096 || !strings.Contains(text, `local_mcp_session="stdio_00000000000000000000000000000000"`) ||
		!strings.Contains(text, `transport="stdio"`) || !strings.Contains(text, "diagnostic_truncated=true") ||
		len(structured.RuntimeEntries) != len(inventory.RuntimeEntries) {
		t.Fatalf("inventory identity or truncation lost: %s", text)
	}
}

func TestDiagnosticTextFallbackNeverClipsValidatedRecoveryIDs(t *testing.T) {
	next, eof, started := int64(123456789), false, true
	resp := executor.Response{
		OK: false, Status: "output_incomplete", Stage: "response", ErrorCode: "response_too_large", ErrorClass: "data",
		ReasonCode: "response_too_large", RequestID: "req-" + strings.Repeat("r", 124), OperationID: "op-" + strings.Repeat("o", 125),
		Delivery: &executor.ResponseDelivery{OriginalOK: true, OriginalStatus: "completed", OmittedFields: []string{"output", "stderr.output"}},
		JobID:    strings.Repeat("1", 39), JobStream: "stderr", SessionID: "stdio_fixture", SessionEpoch: "epoch-1234",
		Stderr:         &executor.ProgramStream{JobID: strings.Repeat("2", 39), BytesSeen: 99999, Truncated: true, CaptureError: strings.Repeat("native detail ", 500)},
		ProcessStarted: &started, ExitCode: 0, NextOffset: &next, EOF: &eof, RequestedOffset: 17, FileVersion: "v1:" + strings.Repeat("a", 64),
		AuditDegraded: true, AuditError: "token=PRIVATE-FIXTURE; " + strings.Repeat("\x00", 5000),
		Error: "password=PRIVATE-FIXTURE; " + strings.Repeat("\x00", 5000), OperatorHint: strings.Repeat("diagnostic ", 4000),
		Output: strings.Repeat("x", 50000), OutputEncoding: "utf-8",
	}
	result, structured, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	out := result.Content[0].(*mcpsdk.TextContent).Text
	for key, value := range map[string]string{"request_id": resp.RequestID, "operation_id": resp.OperationID, "job_id": resp.JobID, "stderr_job_id": resp.Stderr.JobID,
		"session_id": resp.SessionID, "session_epoch": resp.SessionEpoch, "file_version": resp.FileVersion, "job_stream": "stderr"} {
		if !strings.Contains(out, fmt.Sprintf("%s=%q", key, value)) {
			t.Fatalf("lost exact %s: %q", key, out)
		}
	}
	for _, fragment := range []string{"original_ok=true", "original_status=\"completed\"", "process_started=true", "exit_code=0", "requested_offset=17", "next_offset=123456789", "diagnostic_truncated=true"} {
		if !strings.Contains(out, fragment) {
			t.Fatalf("lost %s: %q", fragment, out)
		}
	}
	if len(out) > 4096 || strings.Contains(out, "PRIVATE-FIXTURE") || structured.RequestID != resp.RequestID || structured.OperationID != resp.OperationID {
		t.Fatalf("unsafe or altered recovery envelope: len=%d", len(out))
	}
	// Invalid untrusted values are not transformed into actionable IDs.
	resp.RequestID = strings.Repeat("x", 129)
	resp.OperationID = "invalid\nkey"
	out = diagnosticTextFallback(resp, 4096)
	if strings.Contains(out, " request_id=") || strings.Contains(out, " operation_id=") || !strings.Contains(out, "diagnostic_truncated=true") {
		t.Fatalf("invalid identity was presented as recoverable: %q", out)
	}
}

func TestWorkspaceConflictKeepsMCPToolErrorAndNativeClassification(t *testing.T) {
	resp := executor.Response{Error: "destination has changed", ErrorCode: "file_changed",
		ReasonCode: "file_changed", ErrorClass: "conflict", ExitCode: -1, RequestID: "req-conflict"}
	result, structured, err := responseResult(resp)
	if err != nil || !result.IsError || structured.OK || structured.ErrorClass != "conflict" || structured.ExitCode != -1 {
		t.Fatalf("conflict envelope %+v %+v %v", result, structured, err)
	}
	for _, want := range []string{`"error_code":"file_changed"`, `"error_class":"conflict"`, `"exit_code":-1`, "req-conflict"} {
		if !strings.Contains(result.Content[0].(*mcpsdk.TextContent).Text, want) {
			t.Fatalf("missing conflict evidence %s: %+v", want, result)
		}
	}
}

func TestJobStatusTextFallbackPreservesLifecycle(t *testing.T) {
	resp := executor.Response{OK: true, JobID: "123", JobState: "running",
		Status: "ActiveState=active", ExitCode: -1, Output: strings.Repeat("diagnostic", 4096)}
	result, structured, err := responseResultWithLimit(resp, 4096)
	if err != nil || result.IsError || structured.JobState != "running" || structured.ExitCode != -1 {
		t.Fatalf("job lifecycle fallback %+v %+v %v", result, structured, err)
	}
	text := result.Content[0].(*mcpsdk.TextContent).Text
	for _, want := range []string{`job_state="running"`, `job_id="123"`, "exit_code=-1", "ActiveState=active"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s: %s", want, text)
		}
	}
}

func TestRuntimeSessionPageTextFallback(t *testing.T) {
	resp := executor.Response{OK: true, Status: "observed", RuntimeAfter: "original-cursor"}
	for i := range 20 {
		resp.RuntimeEntries = append(resp.RuntimeEntries, executor.RuntimeEntry{
			Kind: "dap", ID: fmt.Sprintf("stdio_%032x", i), Workspace: "/workspace/" + strings.Repeat("x", 240), Status: "active",
		})
	}
	result, structured, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	out := result.Content[0].(*mcpsdk.TextContent).Text
	if len(out) > 4096 || !strings.Contains(out, "runtime page omitted") || !strings.Contains(out, "same filters and after") || len(structured.RuntimeEntries) != len(resp.RuntimeEntries) {
		t.Fatalf("session page fallback lost recovery instructions or typed page: %s", out)
	}
}

func TestRuntimeSessionSingleLongWorkspaceFallbackKeepsHandle(t *testing.T) {
	id := "stdio_00000000000000000000000000000001"
	resp := executor.Response{OK: true, Status: "observed", RuntimeEntries: []executor.RuntimeEntry{{Kind: "browser", ID: id, Workspace: "/workspace/" + strings.Repeat("x/", 2040), Status: "active"}}}
	result, structured, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	out := result.Content[0].(*mcpsdk.TextContent).Text
	if len(out) > 4096 || !strings.Contains(out, "runtime page omitted") || !strings.Contains(out, fmt.Sprintf("session_id=%q", id)) || !strings.Contains(out, "original exact workspace") ||
		structured.RuntimeEntries[0] != resp.RuntimeEntries[0] {
		t.Fatalf("single oversized recovery handle lost: %s", out)
	}
}
