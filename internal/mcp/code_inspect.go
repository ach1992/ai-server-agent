package mcp

import (
	"context"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type CodeInspectInput struct {
	Workspace   string `json:"workspace" jsonschema:"Exact absolute resolved aiworker workspace/worktree directory"`
	Path        string `json:"path" jsonschema:"Workspace-relative regular .go .ts .tsx .mts .cts .js .jsx .mjs or .cjs .py .pyi .sh .bash .htm .html .css .sql .pgsql .psql .mysql or .mariadb .rs or .php source path; no symlinks or .git files"`
	Language    string `json:"language,omitempty" jsonschema:"Optional language go, javascript, typescript, python, shell, html, css, sql, rust or php; checked against path extension (never selects project commands)"`
	FileVersion string `json:"file_version" jsonschema:"Required exact file_version returned by worker workspace_stat/read. Semantic results fail when source changes."`
	SQLDialect  string `json:"sql_dialect,omitempty" jsonschema:"Required for SQL files: explicit postgres, mysql or mariadb (MariaDB uses MySQL syntax subset); no implicit connections or project dialect fallback"`
	Line        int    `json:"line,omitempty" jsonschema:"Zero-based source line for definition/references; omit for symbols/diagnostics"`
	Character   int    `json:"character,omitempty" jsonschema:"Zero-based UTF-16 code-unit index for definition/references; omit for symbols/diagnostics"`
}

func (s *Server) registerCodeTools() {
	tools := []struct{ suffix, description string }{
		{"definition", "Find a symbol definition using a trusted workspace LSP"},
		{"references", "Find bounded symbol references using a trusted workspace LSP"},
		{"symbols", "List document symbols using a trusted workspace LSP"},
		{"diagnostics", "Get bounded source diagnostics using a trusted workspace LSP"},
	}
	for _, tool := range tools {
		method := tool.suffix
		mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
			Name: "code_" + method, Description: tool.description + ". Requires exact file_version; LSP source <=512 KiB, semantic result <=128 KiB (actual size). Narrow broad queries or use workspace_read/search. Supply sql_dialect only for SQL source files; omit it for non-SQL files. No execution, install or DB access.",
			Annotations: annotations(true, false, true, false),
		}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, input CodeInspectInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{
				Action: "code_inspect", CodeMethod: method, Workspace: input.Workspace, Path: input.Path,
				FileVersion: input.FileVersion, Language: input.Language, SQLDialect: input.SQLDialect, Line: input.Line, Character: input.Character,
			})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})
	}
}

// Separate annotation and operation: this is executable project analysis,
// never an opt-out flag hidden in a read-only inspection tool.
type ProjectCodeInput struct {
	Workspace   string `json:"workspace" jsonschema:"Exact Cargo workspace directory containing Cargo.toml"`
	Path        string `json:"path,omitempty" jsonschema:"Workspace-relative Rust source path"`
	FileVersion string `json:"file_version,omitempty" jsonschema:"Exact version from workspace_stat or workspace_read"`
	SessionID   string `json:"session_id,omitempty" jsonschema:"Original session identity for status/close; list discovers current project sessions"`
	executor.ProjectCodeSpec
}

func (s *Server) registerProjectCodeTool() {
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:        "code_project_inspect",
		Description: "Analyze versioned Rust sources in their real Cargo project; batch native LSP queries in one aiworker session. Executes build scripts/proc macros; may write files or use network. Passive code_* never opt into this mode. Rename returns versioned text edits for workspace_apply_edits; inspect partial results. operation=list/status/close recovers exact project sessions without new analysis. Cargo owns build/test truth.",
		Annotations: annotations(false, true, false, true),
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in ProjectCodeInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{
			Action: "code_project_inspect", Workspace: in.Workspace, Path: in.Path, FileVersion: in.FileVersion, ProjectCode: &in.ProjectCodeSpec, SessionID: in.SessionID, TimeoutMS: s.commandTimeoutMS(),
		})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
}
