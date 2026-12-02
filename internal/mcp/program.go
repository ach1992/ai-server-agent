package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/google/jsonschema-go/jsonschema"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type RunProgramInput struct {
	Program   executor.ProgramSpec `json:"program"`
	Workspace string               `json:"workspace,omitempty" jsonschema:"Existing worker working directory; same semantics as run_command"`
	ParseJSON bool                 `json:"parse_json,omitempty" jsonschema:"Return an additional JSON value only if the complete inline stdout is valid JSON; process success is separate"`
}

// This schema is generated from the real wire types, except RawMessage means
// arbitrary JSON, not an array of bytes. The SDK's typed AddTool currently
// validates via float64-valued generic maps and re-marshals object arguments.
// The raw handler preserves integers and JSON values exactly.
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
	s.mcp.AddTool(&mcpsdk.Tool{
		Name:         "run_program",
		Description:  "Execute a program directly as aiworker with exact argv and text/JSON/base64 stdin; no shell expansion. stdout and stderr are distinct, with job_output recovery IDs when needed. May modify files or external systems. Use run_command for Bash. " + s.commandTimeoutDescription(),
		InputSchema:  programSchema[RunProgramInput](),
		OutputSchema: programSchema[executor.Response](),
		Annotations:  annotations(false, true, false, true),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		var in RunProgramInput
		dec := json.NewDecoder(bytes.NewReader(req.Params.Arguments))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return textResult("invalid program arguments: "+err.Error(), true), nil
		}
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{
			Action: "run_program", Program: &in.Program, Workspace: in.Workspace,
			ParseJSON: in.ParseJSON, TimeoutMS: s.commandTimeoutMS(),
		})
		var result *mcpsdk.CallToolResult
		if err != nil {
			result, resp, err = executorTransportErrorResult(err)
		} else {
			result, resp, err = s.responseResult(resp)
		}
		if err != nil {
			return nil, err
		}
		// Do not round-trip arbitrary JSON through a float64 interface map.
		result.StructuredContent = resp
		return result, nil
	})
}
