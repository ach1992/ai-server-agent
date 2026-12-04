package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ach1992/ai-server-agent/internal/systemexec"
)

// ProjectCodeSpec selects intentional worker execution for one versioned
// source and an ordered query batch. The project/native toolchain owns Cargo
// semantics. No project configuration is executed by the passive code tools.
type ProjectCodeSpec struct {
	Queries           []ProjectCodeQuery `json:"queries" jsonschema:"Ordered semantic queries against the same exact source version in one fresh native project session"`
	Analyzer          string             `json:"analyzer,omitempty" jsonschema:"Optional installed rust-analyzer executable name or path; default ordinary worker PATH selection"`
	Features          []string           `json:"features,omitempty" jsonschema:"Optional native Cargo feature names; omitted preserves analyzer/project defaults"`
	AllFeatures       bool               `json:"all_features,omitempty" jsonschema:"Analyze all native Cargo features instead of an explicit feature list"`
	NoDefaultFeatures bool               `json:"no_default_features,omitempty" jsonschema:"Select Cargo no-default-features for this analysis"`
	Target            string             `json:"target,omitempty" jsonschema:"Optional native Cargo compilation target; omitted preserves project configuration"`
}

type ProjectCodeQuery struct {
	Method    string `json:"method" jsonschema:"definition, references, symbols, hover, implementation, signature_help, diagnostics"`
	Line      int    `json:"line,omitempty" jsonschema:"Zero-based source line"`
	Character int    `json:"character,omitempty" jsonschema:"Zero-based UTF-16 character index"`
}

type projectCodeResult struct {
	Query      ProjectCodeQuery `json:"query"`
	Result     json.RawMessage  `json:"result,omitempty"`
	ErrorCode  string           `json:"error_code,omitempty"`
	Error      string           `json:"error,omitempty"`
	DurationMS int64            `json:"duration_ms"`
}

type projectCodeReport struct {
	Mode                 string              `json:"mode"`
	GraphStatus          string              `json:"graph_status"`
	RequestedCargo       map[string]any      `json:"requested_cargo"`
	RootInputVersions    map[string]string   `json:"root_input_versions"`
	UnverifiedRootInputs []string            `json:"unverified_root_inputs,omitempty"`
	DiagnosticsScope     string              `json:"diagnostics_scope"`
	ContextConsistency   string              `json:"context_consistency"`
	Analyzer             string              `json:"analyzer"`
	ServerInfo           json.RawMessage     `json:"server_info,omitempty"`
	ManifestVersion      string              `json:"manifest_version"`
	FileVersion          string              `json:"file_version"`
	RequestedQueries     int                 `json:"requested_queries"`
	Results              []projectCodeResult `json:"results"`
	Complete             bool                `json:"complete"`
	InitializationMS     int64               `json:"initialization_ms"`
}

type rustProjectStatus struct {
	Health    string `json:"health"`
	Quiescent bool   `json:"quiescent"`
	Message   string `json:"message"`
}

// A loaded crate graph alone is insufficient: native build scripts and proc
// macros can still be running. Require the adapter's actual status signal as
// well as its positive workspace report. Never convert a timeout to no errors.
func (w *lspWire) waitRustProjectReady(ctx context.Context) error {
	for {
		raw, err := w.call(ctx, "rust-analyzer/analyzerStatus", map[string]any{})
		if err != nil {
			return fmt.Errorf("rust_project_readiness: %w", err)
		}
		var status string
		if json.Unmarshal(raw, &status) != nil {
			return errors.New("rust_project_invalid_workspace_status")
		}
		if state := w.rustStatus; state != nil && state.Quiescent {
			if state.Health != "ok" {
				return fmt.Errorf("rust_project_not_healthy: %s: %s", state.Health, state.Message)
			}
			if rustWorkspaceStatusReady(status) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("rust_project_readiness_unverified: %w", ctx.Err())
		case <-time.After(60 * time.Millisecond):
		}
	}
}

func validateProjectCode(spec *ProjectCodeSpec, req Request) error {
	if spec == nil || req.Root || req.Approval || req.PrincipalID == "" || req.PrincipalClass == "" || req.FileVersion == "" || req.Workspace == "" {
		return errors.New("authenticated worker, explicit workspace/source version and project queries required")
	}
	if len(spec.Queries) == 0 || (spec.AllFeatures && len(spec.Features) != 0) {
		return errors.New("queries required; select explicit features or all features")
	}
	for _, q := range spec.Queries {
		switch q.Method {
		case "definition", "references", "symbols", "hover", "implementation", "signature_help", "diagnostics":
		default:
			return fmt.Errorf("unsupported semantic query %q", q.Method)
		}
		if q.Line < 0 || q.Character < 0 || q.Line > 1<<20 || q.Character > 1<<20 {
			return errors.New("invalid zero-based semantic position")
		}
	}
	return nil
}

func projectRustProfile(spec ProjectCodeSpec, manifest string) lspInspectionProfile {
	cargo := map[string]any{"buildScripts": map[string]any{"enable": true}}
	if spec.AllFeatures {
		cargo["features"] = "all"
	} else if len(spec.Features) != 0 {
		cargo["features"] = spec.Features
	}
	if spec.NoDefaultFeatures {
		cargo["noDefaultFeatures"] = true
	}
	if spec.Target != "" {
		cargo["target"] = spec.Target
	}
	settings := map[string]any{
		"linkedProjects": []string{manifest},
		"cargo":          cargo,
		"procMacro":      map[string]any{"enable": true},
		"checkOnSave":    false,
	}
	return lspInspectionProfile{
		extensions:  rustLSPSelectionProfile.extensions,
		initOptions: settings, staticConfiguration: map[string]any{"rust-analyzer": settings, "": settings},
		pushOnlyDiagnostics: true,
	}
}

func (s *Server) codeProjectInspect(parent context.Context, req Request) (resp Response) {
	if err := validateProjectCode(req.ProjectCode, req); err != nil {
		return fileError("invalid_project_code_request", "validation", err)
	}
	spec := *req.ProjectCode
	path, err := safeWorkspaceRelativeFile(req.Path)
	if err != nil || rustLSPSelectionProfile.languageForPath(path) == "" {
		return fileError("invalid_code_path", "validation", errors.New("select an ordinary Rust source in the Cargo workspace"))
	}
	workspace, err := s.workspacePath(req.Workspace, true)
	if err != nil || filepath.Clean(req.Workspace) != workspace {
		return fileError("invalid_workspace", "validation", errors.New("workspace must be the exact resolved Cargo directory"))
	}
	req.Workspace, req.Path = workspace, path
	ctx, cancel := context.WithTimeout(parent, requestRunTimeout(req))
	defer cancel()
	started := time.Now()
	check := Request{Workspace: workspace, Path: path, Action: "workspace_stat",
		PrincipalID: req.PrincipalID, PrincipalClass: req.PrincipalClass, RequestID: req.RequestID, FileVersion: req.FileVersion}
	st := s.workerWorkspaceFile(ctx, check)
	if !st.OK {
		return st
	}
	if st.FileSize == nil || *st.FileSize > codeMaxDocumentBytes {
		return fileError("code_document_too_large", "resource", errors.New("source exceeds existing complete-document budget"))
	}
	check.Action, check.Limit = "workspace_read", codeMaxDocumentBytes
	source := s.workerWorkspaceFile(ctx, check)
	if !source.OK {
		return source
	}
	if source.FileVersion != req.FileVersion || source.EOF == nil || !*source.EOF || source.OutputEncoding != "utf-8" {
		return fileError("code_source_unstable", "conflict", errors.New("incomplete, binary or changed source"))
	}
	manifestReq := check
	manifestReq.Action, manifestReq.Path, manifestReq.FileVersion, manifestReq.Limit = "workspace_stat", "Cargo.toml", "", 0
	manifest := s.workerWorkspaceFile(ctx, manifestReq)
	if !manifest.OK {
		return fileError("rust_project_manifest_unavailable", "validation", fmt.Errorf("select the actual Cargo workspace root: %s", manifest.Error))
	}
	rootInputs := map[string]Response{"Cargo.toml": manifest}
	for _, name := range []string{"rust-toolchain", "rust-toolchain.toml", ".cargo/config", ".cargo/config.toml", "rust-analyzer.toml"} {
		probe := manifestReq
		probe.Path = name
		rootInputs[name] = s.workerWorkspaceFile(ctx, probe)
	}
	home, err := s.workerSessionHome()
	if err != nil {
		return fileError("rust_project_worker_home_unavailable", "state", err)
	}
	analyzer := spec.Analyzer
	if analyzer == "" {
		analyzer = "rust-analyzer"
	}
	binary, err := programPath(analyzer, workspace, executionPath(home, false))
	if err != nil {
		return fileError("rust_project_analyzer_unavailable", "dependency", err)
	}
	if !systemexec.Trusted(systemexec.SQLLensEnv) {
		return fileError("rust_project_launcher_unavailable", "dependency", errors.New("trusted executable environment launcher missing"))
	}
	intent, _ := json.Marshal(spec)
	if blocked := s.beginActionAudit(req, "code_project_inspect", "worker", workspace+"\x00"+path+"\x00"+string(intent), "developer_session"); blocked != nil {
		return *blocked
	}
	defer func() {
		resp.DurationMS = time.Since(started).Milliseconds()
		resp = s.finishActionAudit(req, "code_project_inspect", "worker", workspace+"\x00"+path+"\x00"+string(intent), "developer_session", started, resp)
	}()
	// The trusted env launcher executes the chosen ordinary worker path only
	// AFTER credential drop by the existing broker. Never use worker PATH for
	// the privileged process, passive adapters, or root-owned terminal backend.
	id, err := s.workerStdioSession(req, "lsp", workspace, systemexec.SQLLensEnv,
		"PATH="+executionPath(home, false), "RUSTUP_AUTO_INSTALL=0", binary)
	if err != nil {
		return fileError("rust_project_session_unavailable", "runtime", err)
	}
	entry, err := s.sessions.getForCleanup(req, id)
	if err != nil {
		_ = s.workerStdioClose(req, id)
		return fileError("rust_project_session_unavailable", "state", err)
	}
	defer func() {
		closeErr := s.workerStdioClose(req, id)
		if !resp.OK || closeErr != nil {
			resp.Stderr = sessionNativeDiagnostics(entry)
		}
		if err := closeErr; err != nil {
			resp.OK, resp.Status, resp.SessionID = false, "cleanup_unverified", id
			resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = "code_project_cleanup_unverified", "code_project_cleanup_unverified", "state"
			resp.Error = strings.TrimSpace(resp.Error + "; " + err.Error())
		}
	}()
	wire := newLSPWire(s, req, id)
	wire.projectMode = true
	profile := projectRustProfile(spec, filepath.Join(workspace, "Cargo.toml"))
	wire.staticConfiguration = profile.staticConfiguration
	caps, err := initializeInspection(ctx, wire, profile, workspace)
	if err != nil {
		return codeInspectionFailure(err)
	}
	if err := wire.notify("initialized", map[string]any{}); err != nil {
		return codeInspectionFailure(err)
	}
	uri := fileURI(filepath.Join(workspace, path))
	openedContent := source.Output
	for _, q := range spec.Queries {
		if q.Method == "diagnostics" {
			openedContent = "\n"
			break
		}
	}
	if err := wire.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": "rust", "version": 1, "text": openedContent}}); err != nil {
		return codeInspectionFailure(err)
	}
	if err := wire.waitRustProjectReady(ctx); err != nil {
		r := fileError("rust_project_graph_unverified", "runtime", err)
		r.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		return r
	}
	if openedContent != source.Output {
		// Use the existing version-correlated diagnostic replay, but only
		// after the real project graph is ready. Early loading diagnostics
		// cannot be returned as current project diagnostics.
		if _, err := wire.call(ctx, "textDocument/documentSymbol", map[string]any{"textDocument": map[string]string{"uri": uri}}); err != nil {
			return codeInspectionFailure(err)
		}
		if err := wire.replaceSyntheticDiagnosticSource(uri, source.Output); err != nil {
			return codeInspectionFailure(err)
		}
		if err := wire.waitRustProjectReady(ctx); err != nil {
			return codeInspectionFailure(err)
		}
	}
	// Cargo may create/update its lock during authorized initialization.
	// Pin the observed post-initialization version, not a false preflight
	// expectation that ordinary native project resolution never writes.
	lockReq := manifestReq
	lockReq.Path = "Cargo.lock"
	rootInputs["Cargo.lock"] = s.workerWorkspaceFile(ctx, lockReq)
	report := projectCodeReport{Mode: "project_execution", GraphStatus: "native_ready",
		ContextConsistency: "source_and_returned_targets_version_checked; external project graph is not an atomic snapshot",
		Analyzer:           binary, ServerInfo: wire.serverInfo, ManifestVersion: manifest.FileVersion,
		FileVersion: req.FileVersion, RequestedQueries: len(spec.Queries),
		Results: make([]projectCodeResult, 0), InitializationMS: time.Since(started).Milliseconds(),
		RequestedCargo:    map[string]any{"features": spec.Features, "all_features": spec.AllFeatures, "no_default_features": spec.NoDefaultFeatures, "target": spec.Target},
		RootInputVersions: map[string]string{}, DiagnosticsScope: "native_lsp_only; not a Cargo check or test result"}
	observed := map[string]string{path: req.FileVersion}
	for name, state := range rootInputs {
		if state.OK && state.FileVersion != "" {
			report.RootInputVersions[name] = state.FileVersion
			observed[name] = state.FileVersion
		} else {
			report.UnverifiedRootInputs = append(report.UnverifiedRootInputs, name)
		}
	}
	sort.Strings(report.UnverifiedRootInputs)
	initialPayload, encErr := json.Marshal(report)
	if encErr != nil {
		return fileError("response_encode_failed", "internal", encErr)
	}
	if len(initialPayload) > maxSyncOutputBytes {
		return fileError("code_project_result_too_large", "resource", errors.New("project report metadata exceeds existing inline output budget"))
	}
	resultBytes := len(initialPayload)
	protocolUncertain := false
	// Each new batch owns a fresh native session; source and reported target
	// snapshots are verified again before returning.
	for _, q := range spec.Queries {
		t := time.Now()
		item := projectCodeResult{Query: q}
		if !caps.supports(q.Method) {
			item.ErrorCode, item.Error = "code_capability_unsupported", "native adapter does not advertise this method"
		} else {
			// Push diagnostics in an executing project can be incomplete
			// (especially compiler diagnostics with checkOnSave disabled).
			// Return native LSP diagnostics only; Cargo remains build truth.
			data, err := s.queryInspection(ctx, req, profile, wire, caps, workspace, uri, q.Method, q.Line, q.Character, observed)
			if err != nil {
				r := codeInspectionFailure(err)
				item.ErrorCode, item.Error = r.ErrorCode, r.Error
			} else {
				item.Result = data
			}
		}
		item.DurationMS = time.Since(t).Milliseconds()
		// Account incrementally using the existing inline output budget;
		// avoid re-marshaling all previous semantic results for every query.
		payload, encErr := json.Marshal(item)
		if encErr != nil {
			return fileError("response_encode_failed", "internal", encErr)
		}
		if resultBytes+len(payload)+1 > maxSyncOutputBytes {
			break
		}
		resultBytes += len(payload) + 1
		report.Results = append(report.Results, item)
		// A failed exchange can leave native protocol state uncertain. Close
		// rather than blindly reuse it. Unsupported capabilities do not send RPC.
		if item.ErrorCode != "" && item.ErrorCode != "code_capability_unsupported" {
			protocolUncertain = true
			break
		}
		// Release target overlays between queries. The source remains open;
		// observed target versions survive for batch-end conflict detection.
		for targetURI := range wire.opened {
			if targetURI == uri {
				continue
			}
			if err := wire.notify("textDocument/didClose", map[string]any{"textDocument": map[string]string{"uri": targetURI}}); err != nil {
				return codeInspectionFailure(err)
			}
			delete(wire.opened, targetURI)
			delete(wire.published, targetURI)
		}
	}
	if ctx.Err() != nil {
		r := fileError("code_project_canceled", "context", ctx.Err())
		r.Status = "unverified"
		r.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		return r
	}
	// Never issue a new request after an uncertain exchange. Earlier verified
	// results can be reported as partial if their file snapshots remain valid.
	if protocolUncertain {
		report.GraphStatus = "last_verified_before_failure"
	} else if err := wire.waitRustProjectReady(ctx); err != nil {
		return fileError("rust_project_graph_unverified", "runtime", err)
	}
	// Missing/inaccessible optional files remain explicitly unverified;
	// a file becoming inspectable mid-session changes the known context.
	for _, name := range report.UnverifiedRootInputs {
		probe := manifestReq
		probe.Path = name
		if now := s.workerWorkspaceFile(ctx, probe); now.OK {
			return fileError("code_project_snapshot_changed", "conflict", fmt.Errorf("project input appeared or became inspectable: %s", name))
		}
	}
	for file, version := range observed {
		check.Action, check.Path, check.FileVersion, check.Limit = "workspace_stat", file, version, 0
		stable := s.workerWorkspaceFile(ctx, check)
		if !stable.OK || stable.FileVersion != version {
			return fileError("code_project_snapshot_changed", "conflict", fmt.Errorf("observed project file changed or could not be verified: %s", file))
		}
	}
	report.Complete = len(report.Results) == len(spec.Queries)
	for _, r := range report.Results {
		if r.ErrorCode != "" {
			report.Complete = false
		}
	}
	payload, err := json.Marshal(report)
	if err != nil {
		return fileError("response_encode_failed", "internal", err)
	}
	resp = Response{OK: report.Complete, Status: "complete", Output: string(payload), OutputEncoding: "json",
		FileVersion: req.FileVersion, BytesSeen: int64(len(payload)), BytesReturned: int64(len(payload))}
	if !report.Complete {
		resp.Status, resp.ErrorCode, resp.ReasonCode, resp.ErrorClass = "partial", "code_project_partial", "code_project_partial", "state"
		resp.Error = "Some queries did not complete; inspect ordered results and requested_queries. Native build/test truth is separate."
		resp.OperatorHint = "For an output-budget partial result, submit the remaining queries in a fresh batch; inspect native errors before retrying."
		resp.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	}
	return resp
}
