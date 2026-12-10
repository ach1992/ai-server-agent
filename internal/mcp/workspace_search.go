package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/secretoutput"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type WorkspaceSearchInput struct {
	Mode      string   `json:"mode" jsonschema:"Search layer: text uses bounded ripgrep regex or literal matching; structural uses ast-grep; LSP remains semantic owner."`
	Workspace string   `json:"workspace" jsonschema:"Explicit workspace/repository directory, absolute or relative to the configured Agent workspace root"`
	Language  string   `json:"language,omitempty" jsonschema:"ast-grep language identifier such as go, js, ts, tsx, py, rust, java, c or cpp"`
	Pattern   string   `json:"pattern" jsonschema:"Text regex/literal or structural ast-grep pattern; maximum 65536 bytes"`
	Literal   bool     `json:"literal,omitempty" jsonschema:"For mode=text, treat pattern as an exact literal rather than a regex"`
	Paths     []string `json:"paths,omitempty" jsonschema:"Optional relative files/directories within workspace; default searches the workspace root; maximum 32"`
	Globs     []string `json:"globs,omitempty" jsonschema:"Optional text/structural include/exclude globs; prefix exclusions with !; maximum 32"`
	Limit     int      `json:"limit,omitempty" jsonschema:"Maximum matches returned; default 100, maximum 1000"`
	TimeoutMS int64    `json:"timeout_ms,omitempty" jsonschema:"Search timeout in milliseconds; default 30000, maximum 120000"`
}

func (s *Server) registerWorkspaceSearchTool() {
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:        "workspace_search",
		Description: "Read-only aiworker source search: mode=text (rg) or mode=structural (ast-grep). Returns bounded matches with zero-based lines and absolute byte offsets; never applies rewrites. Text columns are UTF-8 bytes; structural columns are native ast-grep positions. Convert source offsets to LSP UTF-16 positions, not raw columns. Use rg/git grep via run_command for advanced text and LSP for symbols/types. No source symlinks or project ast-grep config. Partial reports can include native failure evidence. Large text-only results use job_output when retained.",
		Annotations: annotations(true, false, true, false),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, input WorkspaceSearchInput) (*mcpsdk.CallToolResult, executor.WorkspaceSearchResult, error) {
		action := "workspace_search"
		if input.Mode == "text" {
			action = "workspace_text_search"
		}
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{
			Action:      action,
			SearchMode:  input.Mode,
			Workspace:   input.Workspace,
			Language:    input.Language,
			Pattern:     input.Pattern,
			SearchPaths: input.Paths,
			Globs:       input.Globs,
			SearchLimit: input.Limit,
			Literal:     input.Literal,
			TimeoutMS:   input.TimeoutMS,
		})
		if err != nil {
			result, _, callErr := executorTransportErrorResult(err)
			return result, executor.WorkspaceSearchResult{}, callErr
		}
		return workspaceSearchResultWithLimit(resp, s.cfg.EffectiveRuntime().TextFallbackBytes)
	})
}

// Preserve the typed search result for clients that consume structuredContent,
// and deliver the exact report to text-only clients whenever it fits. A large
// report uses the same retained worker artifact as other source inspections;
// never imply that the omitted match data was delivered or force a new scan.
func workspaceSearchResultWithLimit(resp executor.Response, budget int) (*mcpsdk.CallToolResult, executor.WorkspaceSearchResult, error) {
	// A failed search with a verified partial report is different from a
	// validation, helper-start, or transport failure with no search result.
	if !resp.OK && (resp.Status != "partial" || resp.Output == "") {
		result, _, err := responseResultWithLimit(resp, budget)
		return result, executor.WorkspaceSearchResult{}, err
	}
	var result executor.WorkspaceSearchResult
	if err := json.Unmarshal([]byte(resp.Output), &result); err != nil {
		return textResult("workspace search response could not be decoded", true), executor.WorkspaceSearchResult{}, nil
	}
	// SDK attaches typed results automatically only on successful calls.
	// Explicitly attach the same report on a native failure: IsError remains
	// true and the observed match prefix must not disappear.
	deliver := func(view string) (*mcpsdk.CallToolResult, executor.WorkspaceSearchResult, error) {
		call := textResult(view, !resp.OK)
		if !resp.OK {
			call.StructuredContent = result
		}
		return call, result, nil
	}
	changed := result.JobID != resp.JobID || result.OutputRecoveryError != resp.OutputRecoveryError
	result.JobID, result.OutputRecoveryError = resp.JobID, resp.OutputRecoveryError
	if result.RequestID == "" && resp.RequestID != "" {
		result.RequestID = resp.RequestID
		changed = true
	}
	if resp.AuditDegraded && !result.AuditDegraded {
		result.AuditDegraded, result.AuditError = true, resp.AuditError
		changed = true
	}
	view := resp.Output
	// Normal inline reports already contain their correlation and outcome.
	// Only project exceptional/older envelopes with additional metadata.
	if changed && len(view) <= budget {
		if raw, err := json.Marshal(result); err == nil {
			view = string(raw)
		}
	}
	if len(view) <= budget {
		return deliver(view)
	}
	fallback := fmt.Sprintf(
		"ok=%t mode=%s engine=%s@%s matches=%d complete=%t truncated=%t timed_out=%t reason=%q duration_ms=%d text_report_omitted=true text_matches_omitted=%t",
		resp.OK, result.Mode, result.Engine, result.EngineVersion, len(result.Matches),
		result.Complete, result.Truncated, result.TimedOut, result.TruncationReason, result.DurationMS, len(result.Matches) > 0,
	)
	if result.JobID != "" {
		fallback += fmt.Sprintf("; exact search report retained: job_id=%q; read job_output from offset=0 through EOF, then parse JSON", result.JobID)
	} else {
		fallback += "; no retained report; use structuredContent or narrow the search"
	}
	if result.RequestID != "" {
		fallback += fmt.Sprintf("; request_id=%q", result.RequestID)
	}
	if result.ReportOutputLimited {
		fallback += "; report_output_limited=true"
	}
	if result.ProcessStarted != nil {
		fallback += fmt.Sprintf("; process_started=%t signal=%d", *result.ProcessStarted, result.Signal)
	}
	if result.ExitCode != nil {
		fallback += fmt.Sprintf("; exit_code=%d", *result.ExitCode)
	}
	if result.ErrorCode != "" {
		fallback += fmt.Sprintf("; error_code=%q", result.ErrorCode)
	}
	if result.NativeStderrBytes != 0 {
		fallback += fmt.Sprintf("; native_stderr_bytes_seen=%d native_stderr_truncated=%t", result.NativeStderrBytes, result.NativeStderrTruncated)
	}
	if result.NativeStderrCaptureIncomplete {
		fallback += "; native_stderr_capture_incomplete=true"
	}
	if result.AuditDegraded {
		fallback += fmt.Sprintf("; audit_degraded=true audit_error=%q", result.AuditError)
	}
	if result.OutputRecoveryError != "" {
		fallback += fmt.Sprintf("; output_recovery_error=%q", result.OutputRecoveryError)
	}
	// The diagnostic was redacted BEFORE the worker clipped it. Keep its
	// actionable end in a compact projection, not thousands of echoed bytes.
	if result.NativeStderr != "" {
		preview, omitted := secretoutput.BoundedDiagnosticExcerpt(result.NativeStderr, 512)
		fallback += fmt.Sprintf("; native_stderr_preview=%q diagnostic_preview_truncated=%t", preview, omitted > 0)
	} else if result.Error != "" {
		preview, omitted := secretoutput.BoundedDiagnosticExcerpt(result.Error, 512)
		fallback += fmt.Sprintf("; error=%q diagnostic_preview_truncated=%t", preview, omitted > 0)
	}
	if len(fallback) > budget {
		// Reuse the standard continuation-first fallback for exceptionally
		// large metadata. Its stderr view retains the sanitized trailing cause.
		if result.NativeStderr != "" {
			resp.Stderr = &executor.ProgramStream{Output: result.NativeStderr, OutputEncoding: "utf-8", BytesSeen: result.NativeStderrBytes, Truncated: result.NativeStderrTruncated}
		}
		fallback = diagnosticTextFallback(resp, budget)
	}
	return deliver(fallback)
}
