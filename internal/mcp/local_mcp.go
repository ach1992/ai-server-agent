package mcp

import (
	"context"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type LocalMCPInput struct {
	executor.LocalMCPSpec
	Workspace string `json:"workspace,omitempty" jsonschema:"Existing worker working directory; use the same workspace across calls"`
	SessionID string `json:"session_id,omitempty" jsonschema:"Session identity returned by open or sessions"`
}

func (s *Server) registerLocalMCPTool() {
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:         "local_mcp",
		Description:  "Use an independently installed downstream MCP server as aiworker. open selects a stdio executable/argv or local HTTP/Unix socket; sessions/status inspect owned connections with transport and server-declared name; status returns bounded native stderr diagnostics; list_tools returns live definitions and cursor; call uses exact tool and JSON arguments; close disconnects. No implicit install or replay. Downstream results retain their own application status; recover large JSON via job_output. " + s.commandTimeoutDescription() + " No start_job equivalent for session/tool calls; reconcile uncertain effects via status and downstream state.",
		InputSchema:  programSchema[LocalMCPInput](),
		OutputSchema: programSchema[executor.Response](),
		Annotations:  annotations(false, true, false, true),
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in LocalMCPInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{
			Action: "local_mcp", Workspace: in.Workspace, SessionID: in.SessionID, LocalMCP: &in.LocalMCPSpec, TimeoutMS: s.commandTimeoutMS(),
		})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
}
