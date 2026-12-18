package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ach1992/ai-server-agent/internal/browser"
	"github.com/ach1992/ai-server-agent/internal/cachemaintenance"
	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/credential"
	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/manifest"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The release packager substitutes its immutable release-version candidate into
// this marker in a temporary source tree. Normal source builds instead report
// their embedded VCS revision, never this old development placeholder.
const version = "0.1.0-dev"

// Synchronous command duration is operator-tunable; longer operations use jobs.

// Stamped by the existing release builder from the exact Git checkout. Go's
// automatic VCS build settings are optional (and absent in some -trimpath
// builds), so never infer a revision from the old development version marker.
var buildRevision string

// ImplementationVersion identifies the running binary for MCP and Executor.
func ImplementationVersion() string {
	info, _ := debug.ReadBuildInfo()
	return versionForBuild(version, buildRevision, info)
}

func versionForBuild(releaseMarker, stampedRevision string, info *debug.BuildInfo) string {
	var revision, modified string
	if stampedRevision != "" {
		revision, modified = stampedRevision, "false"
		if strings.HasSuffix(revision, "-dirty") {
			revision = strings.TrimSuffix(revision, "-dirty")
			modified = "true"
		}
	} else if info != nil {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				modified = setting.Value
			}
		}
	}
	validRevision := len(revision) == 40 && strings.Trim(revision, "0123456789abcdef") == "" &&
		(modified == "true" || modified == "false")
	if strings.HasSuffix(releaseMarker, "-dev") {
		if !validRevision {
			return "source-unknown"
		}
		if modified == "true" {
			return "source-" + revision + "-dirty"
		}
		return "source-" + revision
	}
	if !validRevision {
		return releaseMarker
	}
	identity := releaseMarker + "+g" + revision
	if modified == "true" {
		identity += ".dirty"
	}
	return identity
}

type Server struct {
	cfg             config.Config
	executorToken   string
	bearerToken     string
	credentialStore *credential.Store
	browser         *browser.Manager
	mcp             *mcpsdk.Server
}

type EmptyInput struct{}
type RunInput struct {
	Command   string `json:"command" jsonschema:"Bash command to execute"`
	Workspace string `json:"workspace,omitempty" jsonschema:"Optional existing worker directory within configured workspace root; defaults to workspace root; not a filesystem sandbox"`
}
type RootRunInput struct {
	Command       string `json:"command" jsonschema:"Bash command to execute as root; never include plaintext passwords or tokens"`
	CredentialRef string `json:"credential_ref,omitempty" jsonschema:"Optional host-bound service_access reference delivered privately to root Bash on fd 3 (ASA_SERVICE_SECRET_FD=3), not argv or script stdin; actual command must consume fd 3"`
	Approval      bool   `json:"approval,omitempty" jsonschema:"Set true only after explicit user approval when a previous call returned approval_required"`
}
type StartJobInput struct {
	Workspace   string                `json:"workspace,omitempty" jsonschema:"Optional existing worker CWD under workspace root; forbidden for root jobs"`
	Kind        string                `json:"kind,omitempty" jsonschema:"task (default) or service; service is a long-running foreground process"`
	Label       string                `json:"label,omitempty" jsonschema:"Non-secret label (max 48 ASCII letters/digits/dot/dash/underscore; start alphanumeric); required for service"`
	Command     string                `json:"command,omitempty" jsonschema:"Bash command; exclusive with program and plan"`
	Program     *executor.ProgramSpec `json:"program,omitempty" jsonschema:"Direct program with literal argv and optional stdin instead of Bash"`
	Plan        *executor.JobPlan     `json:"plan,omitempty" jsonschema:"Versioned ordered worker task; exclusive with command/program/root/service"`
	Root        bool                  `json:"root,omitempty" jsonschema:"Run as root instead of aiworker"`
	Approval    bool                  `json:"approval,omitempty" jsonschema:"Set true only after explicit user approval when a previous call returned approval_required"`
	OperationID string                `json:"operation_id,omitempty" jsonschema:"Optional idempotency key for the same request. Only a retained claim on the same Agent under the same principal protects retries. A retry after expiry can launch again. If unsure verify effects first."`
}
type RuntimeListInput struct {
	After     string `json:"after,omitempty" jsonschema:"Opaque runtime_next_after from a consumed page; reuse the same filters"`
	Limit     int    `json:"limit,omitempty" jsonschema:"Maximum requested records per page; response budget may yield fewer"`
	Workspace string `json:"workspace,omitempty" jsonschema:"Optional canonical workspace filter; browser/dap use the exact original absolute path (may no longer exist)"`
	Kind      string `json:"kind,omitempty" jsonschema:"Optional task, service, terminal, browser or dap filter; omit for job/Terminal inventory"`
}
type JobInput struct {
	JobID string `json:"job_id" jsonschema:"Persistent job id"`
}
type JobStatusInput struct {
	JobID   string `json:"job_id" jsonschema:"Exact job or retained artifact ID from a tool result"`
	StageID string `json:"stage_id,omitempty" jsonschema:"Select one exact plan stage instead of a page"`
	After   int    `json:"after,omitempty" jsonschema:"Stage ordinal after which to resume the plan page (use job_plan.next_after)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Omit for compact summary; positive receipt page size; response budget may yield fewer"`
}
type JobOutputInput struct {
	StageID string `json:"stage_id,omitempty" jsonschema:"Optional plan stage; offset remains absolute in its logical job stream"`
	Stream  string `json:"stream,omitempty" jsonschema:"Default stdout (merged log for Bash); stderr selects the separate structured-program log"`
	JobID   string `json:"job_id" jsonschema:"Exact job or retained artifact ID from a tool result"`
	Offset  int64  `json:"offset,omitempty" jsonschema:"Absolute byte offset; continue at consumed next_offset"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Maximum bytes to read; maximum 1048576"`
}
type ReadFileInput struct {
	Path        string `json:"path" jsonschema:"Absolute host path"`
	Offset      int64  `json:"offset,omitempty" jsonschema:"Raw byte offset to start reading at"`
	Limit       int    `json:"limit,omitempty" jsonschema:"Maximum raw bytes to read; default and maximum 1048576"`
	FileVersion string `json:"file_version,omitempty" jsonschema:"Optional consistency token returned by an earlier read; mismatches fail with file_changed"`
	Approval    bool   `json:"approval,omitempty" jsonschema:"Set true only after explicit user approval when reading an Agent-protected resource"`
}
type WriteFileInput struct {
	Path         string `json:"path" jsonschema:"Absolute host path; parent directory must already exist"`
	Content      string `json:"content" jsonschema:"Complete UTF-8 replacement file content; maximum 1048576 bytes"`
	Mode         uint32 `json:"mode,omitempty" jsonschema:"Optional Unix permission/special bits as decimal; existing mode is preserved when omitted, new files default to 0644"`
	FileVersion  string `json:"file_version,omitempty" jsonschema:"Optional optimistic precondition from an earlier read; mismatches fail with file_changed"`
	MustNotExist bool   `json:"must_not_exist,omitempty" jsonschema:"Require the destination not to exist; conflicts with file_version"`
	Approval     bool   `json:"approval,omitempty" jsonschema:"Set true only after explicit user approval when writing an Agent-protected resource"`
}
type BrowserSetupInput struct {
	Approval bool `json:"approval,omitempty" jsonschema:"Set true to allow downloading the private browser runtime and installing required shared libraries"`
}
type BrowserRunInput struct {
	ProfileMode       string `json:"profile_mode,omitempty" jsonschema:"shared (default, exclusive persistent profile) or isolated ephemeral cookies/localStorage with bounded concurrent Browser slots"`
	Script            string `json:"script" jsonschema:"JavaScript statements using the pre-created Playwright browser, context, and page variables; maximum 131072 raw bytes"`
	TimeoutMS         int64  `json:"timeout_ms,omitempty" jsonschema:"Browser execution timeout in milliseconds; default 90000, maximum 300000"`
	IgnoreHTTPSErrors bool   `json:"ignore_https_errors,omitempty" jsonschema:"Explicit scoped exception for local/self-signed development; default false preserves normal HTTPS certificate validation"`
}

type BrowserE2EInput struct {
	ProfileMode       string             `json:"profile_mode,omitempty" jsonschema:"shared (default) or isolated ephemeral Browser state"`
	Steps             []browser.FlowStep `json:"steps" jsonschema:"1..12 ordered steps: goto, snapshot (returns bounded eN refs), click/fill/assert_text by ref or role/name or CSS, assert_url, console, network. Refs are flow-only, never cross-call."`
	TimeoutMS         int64              `json:"timeout_ms,omitempty" jsonschema:"Total flow timeout milliseconds; default 90000, maximum 300000"`
	IgnoreHTTPSErrors bool               `json:"ignore_https_errors,omitempty" jsonschema:"Explicit scoped exception for self-signed development; default false"`
}

func New(cfg config.Config) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	et, err := os.ReadFile(cfg.ExecutorToken)
	if err != nil {
		return nil, fmt.Errorf("read executor token: %w", err)
	}
	executorToken := strings.TrimSpace(string(et))
	if executorToken == "" {
		return nil, errors.New("executor token is empty")
	}
	var bearerToken string
	var credentialStore *credential.Store
	if cfg.CredentialStoreFile != "" {
		credentialStore, err = credential.Load(cfg.CredentialStoreFile)
		if err != nil {
			return nil, err
		}
	} else {
		b, readErr := os.ReadFile(cfg.BearerTokenFile)
		if readErr != nil {
			return nil, fmt.Errorf("read MCP bearer token: %w", readErr)
		}
		bearerToken = strings.TrimSpace(string(b))
		if bearerToken == "" {
			return nil, errors.New("MCP bearer token is empty")
		}
	}

	s := &Server{
		cfg:             cfg,
		executorToken:   executorToken,
		bearerToken:     bearerToken,
		credentialStore: credentialStore,
		browser:         browser.New(cfg, executorToken),
	}
	s.mcp = mcpsdk.NewServer(
		&mcpsdk.Implementation{Name: "ai-server-agent", Version: ImplementationVersion()},
		&mcpsdk.ServerOptions{
			Instructions: instructions(cfg),
			Capabilities: &mcpsdk.ServerCapabilities{},
		},
	)
	s.mcp.AddReceivingMiddleware(requestCorrelationMiddleware())
	s.registerTools()
	return s, nil
}

func instructions(cfg config.Config) string {
	// Keep production consent before all actions. Other profile advice can
	// follow the shared execution and source routes in short client previews.
	consent := ""
	advice := "Prefer source work, builds and debugging.\n"
	switch cfg.EnvironmentProfile {
	case "validation":
		advice = "Prefer installs, integration/E2E and acceptance. Dev tools available.\n"
	case "production":
		advice = ""
		consent = "Inspect first. Before each change get fresh action-specific consent and never reuse prior approval. Agent cannot verify consent.\n"
	}
	label := ""
	if cfg.ServerLabel != "" {
		label = fmt.Sprintf("Server label: %s. ", cfg.ServerLabel)
	}
	return fmt.Sprintf(`Environment purpose: %s. %sRole guidance; it is not an authorization boundary.
%sapproval_required: obtain explicit human authorization.
run_command: Bash. run_program: argv. start_job: long tasks. job_status: exit. job_output: logs.
Prefer native exit and error_code/error_class to client labels.
Git: repository_discover, repository_inspect, worktree_create, worktree_remove. repository_environment: toolchains.
Source: workspace_search, workspace_read, workspace_apply_edits.

%sBrowser: browser_e2e (one call), browser_session_open followed by browser_session_flow (cross-call), browser_run (Playwright).

Choose by task; hints advisory, no blanket preflight. These instructions grant no additional permissions.
- Configured workspace root is persistent. %s
- Use workspace_transfer for staged file writes. code_definition, code_references, code_symbols, code_diagnostics (optional LSP). code_project_inspect performs project execution.
- runtime_list observes jobs/Terminals; kind=browser or dap recovers existing same-Executor session handles.
- Use browser_status for readiness when needed. Use isolated profiles for disposable/concurrent tests (state persists within the session); shared reuses the profile across sessions.
- Debug: debug_adapter_status, debug_launch (DAP), terminal_open (PTY). Use local_mcp for downstream MCP sessions.
- Credentials: service_access refs, service_use HTTP/SSH/SQL, browser_session_credential_login.
- Host run_root_command, Guest managed_environment; verify role/login. Workspace labels are not project ACLs.

For output_encoding=json, parse the returned output as JSON when present.
Preserve Agent access before host changes. agent_environment may help. Never delete dirty, untracked or uncertain state. Use run_root_command or privileged read_file/write_file only when necessary.`, cfg.EnvironmentProfile, label, consent, advice, cachemaintenance.ScratchLifecycleHint)
}

func annotations(readOnly, destructive, idempotent, openWorld bool) *mcpsdk.ToolAnnotations {
	return &mcpsdk.ToolAnnotations{
		ReadOnlyHint:    readOnly,
		DestructiveHint: &destructive,
		IdempotentHint:  idempotent,
		OpenWorldHint:   &openWorld,
	}
}

func requestCorrelationMiddleware() mcpsdk.Middleware {
	return func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/call" {
				correlated, _, err := executor.EnsureRequestCorrelationContext(ctx)
				if err != nil {
					return nil, fmt.Errorf("create MCP request correlation: %w", err)
				}
				ctx = correlated
			}
			return next(ctx, method, req)
		}
	}
}

func textResult(text string, isError bool) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: text}},
		IsError: isError,
	}
}

// SDK v1.9 only auto-populates typed structured content on successful
// calls. Agent failures carry a meaningful, existing executor envelope
// (including operation identity, recovery offsets and error classification).
// Explicitly attach that envelope for errors rather than losing it or
// changing IsError. Ordinary successful calls use SDK schema validation.
func executorTextResult(text string, resp executor.Response) *mcpsdk.CallToolResult {
	result := textResult(text, !resp.OK)
	if !resp.OK {
		result.StructuredContent = resp
	}
	return result
}

func responseResult(resp executor.Response) (*mcpsdk.CallToolResult, executor.Response, error) {
	return responseResultWithLimit(resp, config.DefaultRuntimeSettings().TextFallbackBytes)
}

func (s *Server) responseResult(resp executor.Response) (*mcpsdk.CallToolResult, executor.Response, error) {
	return responseResultWithLimit(resp, s.cfg.EffectiveRuntime().TextFallbackBytes)
}

func responseResultWithLimit(resp executor.Response, maxTextFallbackBytes int) (*mcpsdk.CallToolResult, executor.Response, error) {
	return responseResultWithProjection(resp, maxTextFallbackBytes, false)
}

func (s *Server) responseWindowResult(resp executor.Response) (*mcpsdk.CallToolResult, executor.Response, error) {
	return responseResultWithProjection(resp, s.cfg.EffectiveRuntime().TextFallbackBytes, true)
}

// Byte projection is enabled only by the three plain raw-byte read tools.
// Do not project arbitrary Browser frames or responses with per-window hashes.
func responseResultWithProjection(resp executor.Response, maxTextFallbackBytes int, byteWindow bool) (*mcpsdk.CallToolResult, executor.Response, error) {
	resp = annotatePrerequisiteFailure(resp)
	if len(resp.Output) <= maxTextFallbackBytes {
		b, err := json.Marshal(resp)
		if err != nil {
			return nil, executor.Response{}, err
		}
		// Escape sequences can expand short raw text substantially (for
		// example, NUL becomes \\u0000). Bound the serialized text result,
		// not just the unencoded output field.
		if len(b) <= maxTextFallbackBytes {
			return executorTextResult(string(b), resp), resp, nil
		}
	}
	// Terminal output is already a versioned event stream. A text-only
	// projection may deliver a complete prefix, with its OWN consumed cursor.
	// The typed response always retains the original complete bounded window.
	if projection, ok := terminalTextProjection(resp, maxTextFallbackBytes); ok {
		return executorTextResult(projection, resp), resp, nil
	}
	if byteWindow {
		if projection, ok := byteWindowTextProjection(resp, maxTextFallbackBytes); ok {
			return executorTextResult(projection, resp), resp, nil
		}
	}
	// Keep critical failure, audit and recovery metadata for text-only clients.
	// The complete structuredContent remains unchanged.
	summary := diagnosticTextFallback(resp, maxTextFallbackBytes)
	return executorTextResult(summary, resp), resp, nil
}

func executorTransportErrorResult(err error) (*mcpsdk.CallToolResult, executor.Response, error) {
	resp := executor.Response{
		Error:        err.Error(),
		ReasonCode:   "executor_transport",
		ErrorCode:    "executor_transport",
		ErrorClass:   "transport",
		Status:       "outcome_uncertain",
		OperatorHint: "Execution may have started. Inspect the exact operation and state before retrying.",
	}
	var transport *executor.CallTransportError
	var correlation string
	if errors.As(err, &transport) {
		resp.RequestID, resp.OperationID, resp.Stage = transport.RequestID, transport.OperationID, transport.Stage
		correlation = " stage=" + transport.Stage
		if resp.RequestID != "" {
			correlation += fmt.Sprintf(" request_id=%q", resp.RequestID)
		}
		if resp.OperationID != "" {
			correlation += fmt.Sprintf(" operation_id=%q", resp.OperationID)
		}
		resp.TimedOut = errors.Is(err, context.DeadlineExceeded)
		if transport.NotStarted {
			resp.Status = "not_started"
			resp.Retryable = transport.Stage == "connect" && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
			resp.OperatorHint = "No executor operation was dispatched. Resolve the failure before retrying if still intended."
		}
	}
	return executorTextResult(fmt.Sprintf("%s (status=%s, retryable=%t%s). %s", resp.Error, resp.Status, resp.Retryable, correlation, resp.OperatorHint), resp), resp, nil
}

func (s *Server) commandTimeoutMS() int64 {
	return int64(s.cfg.EffectiveRuntime().CommandTimeoutSeconds) * 1000
}

func (s *Server) commandTimeoutDescription() string {
	// Tool metadata is part of the client contract. The value advertised to
	// the model must match the timeout effective for this Agent instance.
	return fmt.Sprintf("Sync limited to %d seconds (operator-configured, default 300 seconds, supported 10..1800 seconds).", s.cfg.EffectiveRuntime().CommandTimeoutSeconds)
}

func (s *Server) registerTools() {
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:        "agent_environment",
		Description: "Live Agent/Executor identity, workspace, optional component inventory and self-preservation. Inventory is not exhaustive and does not prove readiness; use capability-specific status when needed. Read-only, no approval grant.",
		Annotations: annotations(true, false, true, false),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, input EmptyInput) (*mcpsdk.CallToolResult, any, error) {
		b, err := json.MarshalIndent(s.liveManifest(ctx), "", "  ")
		if err != nil {
			return nil, nil, err
		}
		return textResult(string(b), false), nil, nil
	})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:        "run_command",
		Description: "Run Bash as aiworker (not root); CWD defaults to the configured workspace root. May modify files or external systems. Recover retained output with job_output; reconcile uncertain effects before retrying. " + cachemaintenance.ScratchUsageHint + " " + s.commandTimeoutDescription() + " Use start_job for longer/high-output work.",
		Annotations: annotations(false, true, false, true),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, input RunInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "run", Command: input.Command, Workspace: input.Workspace, TimeoutMS: s.commandTimeoutMS()})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})

	s.registerProgramTool()
	s.registerLocalMCPTool()

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:        "run_root_command",
		Description: "Run root Bash for authorized host administration. Optional credential_ref passes a same-host protected secret on fd 3; Bash must read fd 3, not put it in argv or script stdin. Native diagnostics remain available with targeted secret redaction. Recover retained output with job_output; reconcile uncertain effects before retrying. " + s.commandTimeoutDescription() + " For longer/high-output Bash without credential_ref use start_job(root=true); protected credential execution is synchronous only. High-risk or destructive commands may return approval_required; obtain explicit user consent and pass approval=true.",
		Annotations: annotations(false, true, false, true),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, input RootRunInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "run", Command: input.Command, Root: true, CredentialRef: input.CredentialRef, Approval: input.Approval, TimeoutMS: s.commandTimeoutMS()})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name:        "start_job",
		Description: "Start a persistent worker task (Bash, argv or ordered plan) or labeled service across disconnects. Launch is not readiness. Check job_status for exit and job_output for logs. Lost reply? If uncertain, verify effects first. Only a retained claim on the same Agent under the same principal deduplicates the same request and operation_id. After expiry a retry can launch again. Root requires existing authorization and no worker CWD. No credential_ref. " + cachemaintenance.ScratchUsageHint,
		InputSchema: programSchema[StartJobInput](),
		Annotations: annotations(false, true, false, true),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, input StartJobInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		action := "start_job"
		if input.Plan != nil {
			action = executor.JobPlanStartAction
		}
		resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: action, Command: input.Command, Program: input.Program, Plan: input.Plan, Workspace: input.Workspace, Kind: input.Kind, Label: input.Label, Root: input.Root, Approval: input.Approval, OperationID: input.OperationID})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "runtime_list", Description: "Paged own tasks/services and worker Terminals by default; kind=browser or dap recovers current Executor session handles without renewing leases. Session entries are broker observations, not protocol readiness or historical cleanup proof. Use exact browser_session_status/close or debug_status/stop. Consume page (job_id: job_output JSON for job/Terminal inventory), then runtime_next_after as after; restart on partial/changed observations.", Annotations: annotations(true, false, true, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input RuntimeListInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "runtime_list", Workspace: input.Workspace, Kind: input.Kind, RuntimeAfter: input.After, Limit: input.Limit})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "job_status", Description: "Check job_state for an existing job or artifact. ok means observation success only. Process success requires job_state=completed and exit_code=0. Legacy: inspect status/output. exit_code=-1 means no numeric exit. stopped is verified, unknown is inconclusive. artifact_available is data, not a process. Plans: counts or stage_id/limit receipts.", Annotations: annotations(false, false, true, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input JobStatusInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			action := "job_status"
			if input.StageID != "" || input.After != 0 || input.Limit != 0 {
				action = executor.JobPlanStatusAction
			}
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: action, JobID: input.JobID, StageID: input.StageID, StageAfter: input.After, Limit: input.Limit})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "job_output", Description: "Read job/artifact bytes; Bash merges streams, program stderr is separate. bytes_seen/bytes_returned count raw bytes in this window, current_end is the logical stream end. Follow next_offset; retention_truncated means loss. stage_id selects plan output. EOF can be current end, not job completion; use job_status for exit evidence.", Annotations: annotations(true, false, true, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input JobOutputInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			action := "job_output"
			if input.StageID != "" {
				action = executor.JobPlanOutputAction
			}
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: action, JobID: input.JobID, JobStream: input.Stream, StageID: input.StageID, Offset: input.Offset, Limit: input.Limit})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			if input.StageID != "" && resp.OK && (resp.JobStage == nil || resp.JobStage.ID != input.StageID) {
				return s.responseResult(executor.Response{JobID: input.JobID, Error: "executor did not confirm requested stage attribution", ErrorCode: "job_stage_output_unavailable", ReasonCode: "job_stage_output_unavailable", ErrorClass: "compatibility"})
			}
			if input.Stream == "stderr" && resp.OK && resp.JobStream != "stderr" {
				return s.responseResult(executor.Response{Error: "executor did not confirm the separate stderr stream", ErrorCode: "job_stream_unavailable", ReasonCode: "job_stream_unavailable", ErrorClass: "compatibility"})
			}
			return s.responseWindowResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "job_stop", Description: "Stop an exact persistent job; verify its unit is inactive and retain root-owned stop evidence in its protected recovery claim (when present), without fabricating a command exit code.", Annotations: annotations(false, true, true, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input JobInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "job_stop", JobID: input.JobID})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "read_file", Description: "Read bounded host-file bytes with root-readable authority. Protected aliases require approval; binary response uses base64. Not a worker sandbox.", Annotations: annotations(true, false, true, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input ReadFileInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "read_file", Path: input.Path, Offset: input.Offset, Limit: input.Limit, FileVersion: input.FileVersion, Root: true, Approval: input.Approval})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseWindowResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "write_file", Description: "Atomically write a host regular file with root-capable authority. Parent must exist; optional file_version/must_not_exist guards lost updates; protected paths require approval.", Annotations: annotations(false, true, false, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input WriteFileInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "write_file", Path: input.Path, Content: input.Content, Root: true, Mode: input.Mode, FileVersion: input.FileVersion, MustNotExist: input.MustNotExist, Approval: input.Approval})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_status", Description: "Inspect bounded non-secret browser runtime readiness and pinned Node/Playwright/Chromium versions. The persistent browser profile is Agent-wide shared state, not per-client or per-user isolation.", Annotations: annotations(true, false, true, false)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input EmptyInput) (*mcpsdk.CallToolResult, browser.RuntimeStatus, error) {
			status := s.browser.Status(ctx)
			status.OperatorHint = browserStatusOperatorHint(status)
			return textResult(fmt.Sprintf("installed=%t ready=%t busy=%t shared_profile=%t shared_reserved=%t browser_slots=%d/%d isolated_available=%d reason=%q operator_hint=%q", status.Installed, status.Ready, status.Busy, status.SharedProfile, status.SharedProfileReserved, status.BrowserActive, status.BrowserLimit, status.IsolatedSlotsAvailable, status.Reason, status.OperatorHint), false), status, nil
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_setup", Description: "Install/repair pinned optional root-owned Node/Playwright/Chromium Browser runtime; may install OS libraries. Preserves shared profile, system Node and ports 80/443.", Annotations: annotations(false, true, true, true)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input BrowserSetupInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := s.browser.Setup(ctx, input.Approval)
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_run", Description: "Run bounded Playwright JavaScript with pre-created browser/context/page; console.log reports observations. Uses shared exclusive persistent profile by default (cookies may persist) or profile_mode=isolated for bounded concurrent disposable state. HTTPS certificate validation is enabled by default; ignore_https_errors is a per-call exception. Can cause page actions.", Annotations: annotations(false, true, false, true)},
		func(ctx context.Context, req *mcpsdk.CallToolRequest, input BrowserRunInput) (*mcpsdk.CallToolResult, executor.Response, error) {
			resp, err := s.browser.Run(ctx, browser.RunOptions{Script: input.Script, TimeoutMS: input.TimeoutMS, IgnoreHTTPSErrors: input.IgnoreHTTPSErrors, ProfileMode: input.ProfileMode})
			if err != nil {
				return executorTransportErrorResult(err)
			}
			return s.responseResult(resp)
		})

	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{
		Name: "browser_e2e", Description: "Execute bounded Browser steps (navigate/snapshot/click/fill/assert/console/network) in one browser execution, not a cross-call live session. Uses the same pinned Chromium; shared profile is exclusive, independently isolated sessions/runs have bounded concurrent admission, and TLS/resource limits remain. Snapshots are limited to 8192 UTF-8 bytes; stable eN refs work only within this call; refs expire on navigation, detachment or call end. Use browser_run for custom Playwright and browser_session_flow for cross-call sessions. No image/trace bytes.",
		Annotations: annotations(false, true, false, true),
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest, input BrowserE2EInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.Flow(ctx, browser.FlowOptions{Steps: input.Steps, TimeoutMS: input.TimeoutMS, IgnoreHTTPSErrors: input.IgnoreHTTPSErrors, ProfileMode: input.ProfileMode})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})

	s.registerBrowserSessionTools()
	s.registerRepositoryEnvironmentTool()
	s.registerWorkspaceFileTools()
	s.registerTerminalTools()
	s.registerCodeTools()
	s.registerProjectCodeTool()
	s.registerDebugTools()
	s.registerRepositoryTools()
	s.registerWorkspaceSearchTool()
	s.registerManagedTools()
	s.registerServiceUseTool()
	s.registerBrowserCredentialTool()
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		h := r.Header.Get("Authorization")
		if !strings.HasPrefix(h, prefix) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ai-server-agent"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		got := strings.TrimSpace(strings.TrimPrefix(h, prefix))
		principal := credential.Principal{ID: "direct-default", Class: "direct", Name: "direct/default"}
		authorized := false
		if s.credentialStore != nil {
			principal, authorized = s.credentialStore.Authenticate(got)
		} else {
			want := s.bearerToken
			authorized = len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
		}
		if !authorized {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ai-server-agent"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx := credential.WithPrincipal(r.Context(), principal)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(s.cfg.HealthPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"ai-server-agent"}`))
	})
	mux.Handle("/agent-environment.json", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.liveManifest(r.Context()))
	})))

	streamable := mcpsdk.NewStreamableHTTPHandler(func(r *http.Request) *mcpsdk.Server {
		return s.mcp
	}, &mcpsdk.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		MaxRequestBodyBytes:          8 << 20,
		PropagateRequestCancellation: true,
	})
	originProtection := http.NewCrossOriginProtection()
	mux.Handle(s.cfg.MCPPath, s.auth(originProtection.Handler(streamable)))
	return mux
}

// Both plain HTTP and native TLS use exactly the same validated timeout
// profile. These are network idle/header budgets, not MCP credential or
// executor session expiry.
func newHTTPServer(cfg config.Config, handler http.Handler) *http.Server {
	r := cfg.EffectiveRuntime()
	return &http.Server{
		Addr:              cfg.ListenAddress,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(r.HTTPReadHeaderTimeoutSeconds) * time.Second,
		IdleTimeout:       time.Duration(r.HTTPIdleTimeoutSeconds) * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
}

// Browser runtime inspection and executor-owned session admission are
// independent observations. Never erase verified installation/readiness
// evidence just because the admission probe could not complete.
func browserStatusOperatorHint(status browser.RuntimeStatus) string {
	switch {
	case !status.InspectionComplete && status.Installed && status.Ready:
		return "Browser runtime is installed and ready, but session admission could not be verified. Do not assume shared or isolated slots are available; inspect reason or recheck browser_status."
	case !status.InspectionComplete && status.Installed:
		return "Browser runtime was found, but readiness or session admission is unverified; inspect reason or recheck browser_status."
	case !status.InspectionComplete:
		return "Browser runtime inspection was incomplete; installation and session admission are unverified. Inspect reason or recheck browser_status."
	case !status.Installed && status.Reason == "browser runtime is not installed":
		return "Optional Browser runtime was not found at the expected private path."
	case !status.Installed:
		return "Browser runtime could not be verified; inspect the reported reason before inferring a missing installation."
	case !status.Ready:
		return "Browser runtime is not ready; the reported reason identifies the failed check."
	case status.Busy && status.IsolatedSlotsAvailable > 0:
		return "Shared Browser is busy; independently reported isolated slots are available."
	case status.Busy:
		return "Shared Browser is busy; isolated admission availability is reported separately."
	default:
		return ""
	}
}

func Serve(cfg config.Config) error {
	s, err := New(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.StateDir, 0750); err != nil {
		return err
	}
	if err := manifest.Write(filepath.Join(cfg.StateDir, "AI_ENVIRONMENT.json"), manifest.Build(cfg)); err != nil {
		return err
	}
	httpServer := newHTTPServer(cfg, s.Handler())
	fmt.Printf("ai-server-agent listening on %s%s\n", cfg.ListenAddress, cfg.MCPPath)
	return httpServer.ListenAndServe()
}
