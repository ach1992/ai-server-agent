package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/ach1992/ai-server-agent/internal/cachemaintenance"
	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/google/jsonschema-go/jsonschema"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type RunProgramInput struct {
	Root          bool                 `json:"root,omitempty" jsonschema:"Run as root rather than aiworker; same authority as run_root_command"`
	Approval      bool                 `json:"approval,omitempty" jsonschema:"True only after explicit authorization when approval_required is returned"`
	CredentialRef string               `json:"credential_ref,omitempty" jsonschema:"Optional root-only host-bound protected reference delivered on fd 3; never plaintext in argv or stdin"`
	Program       executor.ProgramSpec `json:"program" jsonschema:"Executable and literal argv; optional stdin, no shell expansion"`
	Workspace     string               `json:"workspace,omitempty" jsonschema:"Existing worker working directory; forbidden for root execution"`
	ParseJSON     bool                 `json:"parse_json,omitempty" jsonschema:"Return an additional JSON value only if the complete inline stdout is valid JSON; process success is separate"`
}

// This schema is generated from the real wire types, except RawMessage means
// arbitrary JSON, not an array of bytes. SDK v1.9 preserves JSON numbers
// through schema validation and typed result decoding.
func programSchema[T any]() *jsonschema.Schema {
	schema, err := jsonschema.For[T](&jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[json.RawMessage](): {},
		},
	})
	if err != nil {
		panic(fmt.Errorf("structured execution schema: %w", err))
	}
	return schema
}

func (s *Server) registerProgramTool() {
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:         "run_program",
		Description:  "Exact argv as aiworker or authorized root, no shell expansion; text/JSON/base64 stdin. Root: existing approval policy; credential_ref on private fd 3. Separate stdout/stderr; job_output recovery. Bash: run_command/run_root_command. " + cachemaintenance.ScratchUsageHint + " " + s.commandTimeoutDescription() + " For longer/high-output argv without credential_ref use start_job (root=true for root; job_output instead of parse_json). Protected credential execution is synchronous only.",
		InputSchema:  programSchema[RunProgramInput](),
		OutputSchema: programSchema[executor.Response](),
		Annotations:  annotations(false, true, false, true),
	}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in RunProgramInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{
			Action: "run_program", Program: &in.Program, Workspace: in.Workspace,
			ParseJSON: in.ParseJSON, TimeoutMS: s.commandTimeoutMS(), Root: in.Root, Approval: in.Approval, CredentialRef: in.CredentialRef,
		})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
}
