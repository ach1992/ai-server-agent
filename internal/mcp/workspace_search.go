package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ach1992/ai-server-agent/internal/executor"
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
		Description: "Read-only aiworker source search: mode=text (rg) or mode=structural (ast-grep). Returns bounded source matches; never applies rewrites. Use rg/git grep via run_command for advanced text and LSP for symbols/types. No source symlinks or project ast-grep config. Large text-only results use job_output when retained.",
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
	if !resp.OK {
		result, _, err := responseResultWithLimit(resp, budget)
		return result, executor.WorkspaceSearchResult{}, err
	}
	var result executor.WorkspaceSearchResult
	if err := json.Unmarshal([]byte(resp.Output), &result); err != nil {
		return textResult("workspace search response could not be decoded", true), executor.WorkspaceSearchResult{}, nil
	}
	result.JobID, result.OutputRecoveryError = resp.JobID, resp.OutputRecoveryError
	if result.RequestID == "" {
		result.RequestID = resp.RequestID
	}
	// Compatibility with an older Executor: if it omitted audit/correlation
	// metadata from the report, keep the observed outer diagnostics.
	view := resp.Output
	if resp.AuditDegraded && !result.AuditDegraded {
		result.AuditDegraded, result.AuditError = true, resp.AuditError
		if raw, err := json.Marshal(result); err == nil {
			view = string(raw)
		}
	}
	if len(view) <= budget {
		return textResult(view, false), result, nil
	}
	fallback := fmt.Sprintf(
		"mode=%s engine=%s@%s matches=%d complete=%t truncated=%t reason=%q duration_ms=%d text_matches_omitted=true",
		result.Mode, result.Engine, result.EngineVersion, len(result.Matches),
		result.Complete, result.Truncated, result.TruncationReason, result.DurationMS,
	)
	if result.JobID != "" {
		fallback += fmt.Sprintf("; exact search report retained: job_id=%q; read job_output from offset=0 through EOF, then parse JSON", result.JobID)
	} else {
		fallback += "; no retained report; use structuredContent or narrow the search"
	}
	if result.RequestID != "" {
		fallback += fmt.Sprintf("; request_id=%q", result.RequestID)
	}
	if result.AuditDegraded {
		fallback += fmt.Sprintf("; audit_degraded=true audit_error=%q", result.AuditError)
	}
	if result.OutputRecoveryError != "" {
		fallback += fmt.Sprintf("; output_recovery_error=%q", result.OutputRecoveryError)
	}
	if len(fallback) > budget {
		fallback = diagnosticTextFallback(resp, budget)
	}
	return textResult(fallback, false), result, nil
}
