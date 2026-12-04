package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The LSP framing/semantic consumer belongs to #56; it uses #66's executor-
// private stdio broker instead of opening a second process/control boundary.
// This is deliberately not a public generic JSON-RPC or MCP session API.
const (
	// Bound server replies independently from the larger didOpen/didChange payload.
	lspMaxFrameBytes        = 256 << 10
	lspMaxRequestFrameBytes = 6*codeMaxDocumentBytes + 64<<10 // worst-case JSON escaping plus envelope
	lspMaxHeaderBytes       = 1024
	lspPollInterval         = 20 * time.Millisecond
)

var errLSPDiagnosticsTooLarge = errors.New("lsp_diagnostics_result_too_large")

type lspWire struct {
	server        *Server
	owner         Request
	sessionID     string
	cursor        uint64
	pendingEvents []stdioSessionEvent // retain the already-read broker snapshot across frames
	input         []byte
	nextID        int
	// An LSP notification is asynchronous: retain only the latest bounded
	// diagnostics for documents explicitly opened by this request. Never
	// reuse diagnostics between principals, worktrees or adapter sessions.
	opened                  map[string]int
	published               map[string]json.RawMessage
	staticConfiguration     map[string]any // fixed adapter-owned values, never project data
	initialSyntheticVersion map[string]int // only Rust in-memory diagnostic replay; reject old reports
	projectMode             bool
	projectDocumentVersion  int
	rustStatus              *rustProjectStatus
	serverInfo              json.RawMessage
}

func newLSPWire(server *Server, owner Request, sessionID string) *lspWire {
	return &lspWire{server: server, owner: owner, sessionID: sessionID,
		opened: make(map[string]int), published: make(map[string]json.RawMessage),
		initialSyntheticVersion: make(map[string]int)}
}

func (w *lspWire) send(v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) == 0 || len(body) > lspMaxRequestFrameBytes {
		return errors.New("lsp_request_too_large")
	}
	frame := make([]byte, 0, len(body)+80)
	frame = append(frame, "Content-Length: "...)
	frame = strconv.AppendInt(frame, int64(len(body)), 10)
	frame = append(frame, "\r\n\r\n"...)
	frame = append(frame, body...)
	for len(frame) > 0 {
		n := len(frame)
		if n > maxStdioInputBytes {
			n = maxStdioInputBytes
		}
		if err := w.server.workerStdioWrite(w.owner, w.sessionID, frame[:n]); err != nil {
			return err
		}
		frame = frame[n:]
	}
	return nil
}

type lspPacket struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func readLSPFrame(buffer []byte) (body []byte, consumed int, err error) {
	end := bytes.Index(buffer, []byte("\r\n\r\n"))
	if end < 0 {
		if len(buffer) > lspMaxHeaderBytes {
			return nil, 0, errors.New("lsp_header_too_large")
		}
		return nil, 0, nil
	}
	if end > lspMaxHeaderBytes {
		return nil, 0, errors.New("lsp_header_too_large")
	}
	length := -1
	for _, line := range strings.Split(string(buffer[:end]), "\r\n") {
		label, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, 0, errors.New("lsp_invalid_header")
		}
		if strings.EqualFold(strings.TrimSpace(label), "Content-Length") {
			if length >= 0 {
				return nil, 0, errors.New("lsp_duplicate_content_length")
			}
			n, parseErr := strconv.Atoi(strings.TrimSpace(value))
			if parseErr != nil || n <= 0 || n > lspMaxFrameBytes {
				return nil, 0, errors.New("lsp_invalid_content_length")
			}
			length = n
		}
	}
	if length < 0 {
		return nil, 0, errors.New("lsp_missing_content_length")
	}
	start := end + 4
	if len(buffer)-start < length {
		return nil, 0, nil
	}
	return buffer[start : start+length], start + length, nil
}

func (w *lspWire) next(ctx context.Context) (lspPacket, error) {
	// The broker may return several independently framed notifications/replies
	// in one read. Parse incrementally so a valid burst larger than one LSP
	// frame does not produce a false lsp_output_frame_too_large failure.
	parse := func() (lspPacket, bool, error) {
		body, consumed, err := readLSPFrame(w.input)
		if err != nil || consumed == 0 {
			return lspPacket{}, false, err
		}
		var packet lspPacket
		if err := json.Unmarshal(body, &packet); err != nil || packet.JSONRPC != "2.0" {
			return lspPacket{}, false, errors.New("lsp_invalid_jsonrpc_frame")
		}
		w.input = w.input[consumed:]
		if packet.Method == "textDocument/publishDiagnostics" {
			if err := w.recordDiagnostics(packet); err != nil {
				return lspPacket{}, false, err
			}
		}
		if w.projectMode && packet.Method == "experimental/serverStatus" && len(packet.ID) == 0 {
			var status rustProjectStatus
			if err := json.Unmarshal(packet.Params, &status); err != nil {
				return lspPacket{}, false, errors.New("rust_project_invalid_status")
			}
			w.rustStatus = &status
		}
		return packet, true, nil
	}
	for {
		// Continuous native notifications are not a reason to ignore an
		// expired request. Check even when the broker never becomes idle.
		if err := ctx.Err(); err != nil {
			return lspPacket{}, err
		}
		if packet, found, err := parse(); found || err != nil {
			return packet, err
		}
		if len(w.pendingEvents) != 0 {
			event := w.pendingEvents[0]
			w.pendingEvents[0] = stdioSessionEvent{}
			w.pendingEvents = w.pendingEvents[1:]
			if event.Stream != "stdout" {
				continue // Diagnostic stderr is never interpreted as JSON-RPC.
			}
			// A broker event is up to 4 KiB, not one protocol frame.
			if len(event.Data) > maxStdioEventBytes || len(w.input)+len(event.Data) > lspMaxFrameBytes+lspMaxHeaderBytes+4+maxStdioEventBytes {
				return lspPacket{}, errors.New("lsp_output_frame_too_large")
			}
			w.input = append(w.input, event.Data...)
			continue
		}
		state, err := w.server.sessions.read(w.owner, w.sessionID, w.cursor, largeStdioOutputBytes)
		if err != nil {
			return lspPacket{}, err
		}
		if state.Truncated {
			return lspPacket{}, errors.New("lsp_output_retention_lost")
		}
		if len(state.Events) != 0 {
			// The broker already copied these events. Returning a frame must
			// not discard the remainder and require it to survive ring eviction
			// until the next semantic call. Keep one existing bounded snapshot.
			w.pendingEvents = state.Events
			w.cursor = state.Events[len(state.Events)-1].Sequence
			continue
		}
		if !state.Running {
			return lspPacket{}, fmt.Errorf("lsp_server_exited: %d", state.ExitCode)
		}
		select {
		case <-ctx.Done():
			return lspPacket{}, ctx.Err()
		case <-time.After(lspPollInterval):
		}
	}
}

func (w *lspWire) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.nextID++
	id := w.nextID
	if err := w.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, err
	}
	for {
		packet, err := w.next(ctx)
		if err != nil {
			// A request may already have changed language-server state. Best
			// effort LSP cancellation precedes broker teardown on deadline.
			if ctx.Err() != nil {
				_ = w.notify("$/cancelRequest", map[string]any{"id": id})
			}
			return nil, err
		}
		if packet.Method != "" && len(packet.ID) != 0 {
			if err := w.replyToServer(packet); err != nil {
				return nil, err
			}
			continue
		}
		if packet.Method != "" {
			continue // An asynchronous notification, not a response.
		}
		if string(packet.ID) != strconv.Itoa(id) {
			return nil, errors.New("lsp_unexpected_response_id")
		}
		if packet.Error != nil {
			return nil, fmt.Errorf("lsp_response_error(%d): %s", packet.Error.Code, packet.Error.Message)
		}
		if len(packet.Result) == 0 {
			return nil, errors.New("lsp_missing_result")
		}
		return packet.Result, nil
	}
}

func (w *lspWire) replyToServer(packet lspPacket) error {
	var result any
	if packet.Method == "workspace/configuration" {
		var params struct {
			Items []struct {
				Section string `json:"section"`
			} `json:"items"`
		}
		if err := json.Unmarshal(packet.Params, &params); err != nil ||
			len(params.Items) > 32 {
			return errors.New("lsp_invalid_configuration_request")
		}
		values := make([]any, len(params.Items))
		for i, item := range params.Items {
			// Only a predeclared read-only adapter profile may supply a setting.
			// Unknown/unrecognized requests never receive caller/project config.
			values[i] = w.staticConfiguration[item.Section]
		}
		result = values
	} else if packet.Method != "window/workDoneProgress/create" {
		return w.send(map[string]any{
			"jsonrpc": "2.0", "id": packet.ID,
			"error": map[string]any{"code": -32601, "message": "Method not found"},
		})
	}
	return w.send(map[string]any{"jsonrpc": "2.0", "id": packet.ID, "result": result})
}

// recordDiagnostics does not accept server-invented source versions or
// unopened/out-of-scope document URIs. The caller still proves the worker
// file_version after receiving the result, including for versionless push.
func (w *lspWire) recordDiagnostics(packet lspPacket) error {
	if len(packet.ID) != 0 {
		return errors.New("lsp_invalid_diagnostics_notification")
	}
	if len(packet.Params) > codeMaxResultBytes {
		return fmt.Errorf("%w: notification exceeds %d-byte semantic budget; request a narrower diagnostic scope", errLSPDiagnosticsTooLarge, codeMaxResultBytes)
	}
	var payload struct {
		URI         string          `json:"uri"`
		Version     *int            `json:"version"`
		Diagnostics json.RawMessage `json:"diagnostics"`
	}
	if json.Unmarshal(packet.Params, &payload) != nil {
		return errors.New("lsp_invalid_diagnostics_notification")
	}
	openedVersion, ok := w.opened[payload.URI]
	if !ok {
		return nil // Other files are not read authority or caller results.
	}
	if payload.Version != nil && *payload.Version != openedVersion {
		// A project batch may close and reopen a source/target. Delayed
		// diagnostics from an earlier generation must never satisfy a query.
		if w.projectMode && *payload.Version < openedVersion {
			return nil
		}
		if original, ok := w.initialSyntheticVersion[payload.URI]; ok && *payload.Version == original {
			// Rust diagnostic-only sessions open an empty in-memory document
			// and immediately replace it with the exact worker-read source.
			// A queued pre-replacement report is never current evidence.
			return nil
		}
		return errors.New("lsp_diagnostics_document_version_mismatch")
	}
	if _, synthetic := w.initialSyntheticVersion[payload.URI]; synthetic && payload.Version == nil {
		return errors.New("lsp_rust_diagnostics_version_required")
	}
	if len(payload.Diagnostics) > codeMaxResultBytes {
		return fmt.Errorf("%w: items exceed %d-byte semantic budget; request a narrower diagnostic scope", errLSPDiagnosticsTooLarge, codeMaxResultBytes)
	}
	if len(payload.Diagnostics) == 0 || payload.Diagnostics[0] != '[' || !json.Valid(payload.Diagnostics) {
		return errors.New("lsp_invalid_diagnostics_items")
	}
	report, err := json.Marshal(map[string]any{"kind": "full", "items": payload.Diagnostics})
	if err != nil || len(report) > codeMaxResultBytes {
		return fmt.Errorf("%w: normalized diagnostics exceed %d-byte semantic budget; request a narrower diagnostic scope", errLSPDiagnosticsTooLarge, codeMaxResultBytes)
	}
	w.published[payload.URI] = report
	return nil
}

// waitPublishedDiagnostics handles server-initiated requests while waiting.
// A missing notification is a failure, never an invented clean result.
func (w *lspWire) waitPublishedDiagnostics(ctx context.Context, uri string) (json.RawMessage, error) {
	for {
		if report, ok := w.published[uri]; ok {
			return report, nil
		}
		packet, err := w.next(ctx)
		if err != nil {
			return nil, err
		}
		if packet.Method != "" && len(packet.ID) != 0 {
			if err := w.replyToServer(packet); err != nil {
				return nil, err
			}
			continue
		}
		if packet.Method == "" {
			return nil, errors.New("lsp_unexpected_diagnostics_response")
		}
	}
}

// Phpactor emits interim empty diagnostics before its parser finishes.
// Wait the fixed, adapter-specific debounce period and return only a real
// version-correlated notification; never fabricate an error-free result.
func (w *lspWire) waitPublishedDiagnosticsSettled(ctx context.Context, uri string, window time.Duration) (json.RawMessage, error) {
	if window <= 0 || window > 3*time.Second {
		return nil, errors.New("lsp_invalid_diagnostic_settle_interval")
	}
	until := time.Now().Add(window)
	for {
		remaining := time.Until(until)
		if remaining <= 0 {
			if report, ok := w.published[uri]; ok {
				return report, nil
			}
			return nil, errors.New("lsp_diagnostics_missing_after_settle")
		}
		if remaining > 200*time.Millisecond {
			remaining = 200 * time.Millisecond
		}
		readCtx, cancel := context.WithTimeout(ctx, remaining)
		packet, err := w.next(readCtx)
		cancel()
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			return nil, err
		}
		if packet.Method != "" && len(packet.ID) != 0 {
			if err := w.replyToServer(packet); err != nil {
				return nil, err
			}
		} else if packet.Method == "" {
			return nil, errors.New("lsp_unexpected_diagnostics_response")
		}
	}
}

// Use UTF-16 as the sole advertised position encoding until conversions
// have substantive adapter fixtures; reject a server's incompatible choice.
type lspServerCapabilities struct {
	PositionEncoding       string          `json:"positionEncoding"`
	DiagnosticProvider     json.RawMessage `json:"diagnosticProvider"`
	DefinitionProvider     json.RawMessage `json:"definitionProvider"`
	ReferencesProvider     json.RawMessage `json:"referencesProvider"`
	DocumentSymbolProvider json.RawMessage `json:"documentSymbolProvider"`
	HoverProvider          json.RawMessage `json:"hoverProvider"`
	ImplementationProvider json.RawMessage `json:"implementationProvider"`
	SignatureHelpProvider  json.RawMessage `json:"signatureHelpProvider"`
	RenameProvider         json.RawMessage `json:"renameProvider"`
}

func lspProviderEnabled(provider json.RawMessage) bool {
	value := strings.TrimSpace(string(provider))
	return value == "true" || strings.HasPrefix(value, "{")
}

func lspProviderValid(provider json.RawMessage) bool {
	value := strings.TrimSpace(string(provider))
	return value == "" || value == "null" || value == "false" || lspProviderEnabled(provider)
}

func (c lspServerCapabilities) supports(method string) bool {
	switch method {
	case "definition":
		return lspProviderEnabled(c.DefinitionProvider)
	case "references":
		return lspProviderEnabled(c.ReferencesProvider)
	case "symbols":
		return lspProviderEnabled(c.DocumentSymbolProvider)
	case "hover":
		return lspProviderEnabled(c.HoverProvider)
	case "implementation":
		return lspProviderEnabled(c.ImplementationProvider)
	case "signature_help":
		return lspProviderEnabled(c.SignatureHelpProvider)
	case "rename":
		return lspProviderEnabled(c.RenameProvider)
	case "diagnostics":
		return true // push-only servers do not declare diagnosticProvider.
	default:
		return false
	}
}

func parseLSPServerCapabilities(raw json.RawMessage) (lspServerCapabilities, error) {
	var reply struct {
		Capabilities lspServerCapabilities `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return lspServerCapabilities{}, err
	}
	if reply.Capabilities.PositionEncoding != "" && reply.Capabilities.PositionEncoding != "utf-16" {
		return lspServerCapabilities{}, errors.New("lsp_unsupported_position_encoding")
	}
	for _, provider := range []json.RawMessage{
		reply.Capabilities.DiagnosticProvider, reply.Capabilities.DefinitionProvider,
		reply.Capabilities.ReferencesProvider, reply.Capabilities.DocumentSymbolProvider,
		reply.Capabilities.HoverProvider, reply.Capabilities.ImplementationProvider, reply.Capabilities.SignatureHelpProvider, reply.Capabilities.RenameProvider,
	} {
		if !lspProviderValid(provider) {
			return lspServerCapabilities{}, errors.New("lsp_invalid_capability_provider")
		}
	}
	return reply.Capabilities, nil
}

func (c lspServerCapabilities) pullDiagnostics() bool {
	return lspProviderEnabled(c.DiagnosticProvider)
}

func (w *lspWire) notify(method string, params any) error {
	if err := w.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params}); err != nil {
		return err
	}
	if method == "textDocument/didOpen" {
		var opened struct {
			TextDocument struct {
				URI     string `json:"uri"`
				Version int    `json:"version"`
			} `json:"textDocument"`
		}
		value, err := json.Marshal(params)
		if err != nil || json.Unmarshal(value, &opened) != nil ||
			opened.TextDocument.URI == "" || opened.TextDocument.Version <= 0 ||
			len(w.opened) >= codeMaxTargetFiles+1 {
			return errors.New("lsp_invalid_document_open")
		}
		w.opened[opened.TextDocument.URI] = opened.TextDocument.Version
	}
	return nil
}

// Open a source/target overlay with a fresh generation in project batches.
func (w *lspWire) openInspectionDocument(uri, language, source string) error {
	version := 1
	if w.projectMode {
		w.projectDocumentVersion++
		version = w.projectDocumentVersion
	}
	return w.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": language, "version": version, "text": source},
	})
}

func (w *lspWire) closeInspectionDocument(uri string) error {
	if err := w.notify("textDocument/didClose", map[string]any{"textDocument": map[string]string{"uri": uri}}); err != nil {
		return err
	}
	delete(w.opened, uri)
	delete(w.published, uri)
	delete(w.initialSyntheticVersion, uri)
	return nil
}

// replaceSyntheticDiagnosticSource updates only the private language server's
// in-memory document. It NEVER writes the user's workspace. The first open
// uses a known-empty buffer, then exactly the worker-authorized source bytes
// are applied as a new version. Some pinned adapters (Rust and PHP) require a
// didChange notification for useful diagnostics even on the first request.
func (w *lspWire) replaceSyntheticDiagnosticSource(uri, source string) error {
	current, ok := w.opened[uri]
	if !ok || (!w.projectMode && current != 1) || len(source) > codeMaxDocumentBytes || !utf8.ValidString(source) {
		return errors.New("rust_lsp_invalid_synthetic_change")
	}
	next := current + 1
	if w.projectMode {
		w.projectDocumentVersion++
		next = w.projectDocumentVersion
	}
	params := map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": next},
		"contentChanges": []map[string]string{{"text": source}},
	}
	if err := w.send(map[string]any{"jsonrpc": "2.0", "method": "textDocument/didChange", "params": params}); err != nil {
		return err
	}
	w.initialSyntheticVersion[uri] = current
	w.opened[uri] = next
	delete(w.published, uri)
	return nil
}

// workerGoDefinition is the first bounded, read-only consumer of the shared
// broker. Its caller must supply version-consistent source via #55's worker
// file read; this private helper never reads workspace files as root. No
// public tool or untrusted caller interface is published by this slice.
func (s *Server) workerGoDefinition(ctx context.Context, req Request, goplsPath, file string, source string, line, character int) (json.RawMessage, error) {
	if line < 0 || character < 0 || line > 1<<20 || character > 1<<20 {
		return nil, errors.New("lsp_invalid_position")
	}
	if !utf8.ValidString(source) {
		return nil, errors.New("lsp_invalid_document_utf8")
	}
	if len(source) > codeMaxDocumentBytes {
		return nil, errors.New("lsp_document_too_large")
	}
	workspace, err := s.workspacePath(req.Workspace, true)
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(file) || filepath.Ext(file) != ".go" {
		return nil, errors.New("lsp_file_must_be_absolute_go_source")
	}
	relative, err := filepath.Rel(workspace, filepath.Clean(file))
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, errors.New("lsp_file_outside_workspace")
	}
	file = filepath.Clean(file)
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	id, err := s.workerStdioSession(req, "lsp", workspace, goplsPath, "serve")
	if err != nil {
		return nil, err
	}
	defer func() { _ = s.workerStdioClose(req, id) }()
	wire := newLSPWire(s, req, id)
	root := (&url.URL{Scheme: "file", Path: workspace}).String()
	uri := (&url.URL{Scheme: "file", Path: file}).String()
	if _, err := wire.call(ctx, "initialize", map[string]any{
		"processId": nil, "rootUri": root,
		"workspaceFolders": []map[string]any{{"uri": root, "name": filepath.Base(workspace)}},
		"capabilities":     map[string]any{"workspace": map[string]any{"configuration": true}},
	}); err != nil {
		return nil, err
	}
	if err := wire.notify("initialized", map[string]any{}); err != nil {
		return nil, err
	}
	if err := wire.notify("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{"uri": uri, "languageId": "go", "version": 1, "text": source},
	}); err != nil {
		return nil, err
	}
	return wire.call(ctx, "textDocument/definition", map[string]any{
		"textDocument": map[string]string{"uri": uri},
		"position":     map[string]int{"line": line, "character": character},
	})
}

// rust-analyzer 2026-10-12 may return false empty definition/references
// until its explicit Rust crate graph has loaded. A valid Rust file can
// receive no initial publishDiagnostics; instead use the immutable
// adapter's own non-mutating status request as the bounded readiness gate.
func (w *lspWire) waitRustWorkspaceReady(ctx context.Context) error {
	lastState := "awaiting_status"
	for {
		raw, err := w.call(ctx, "rust-analyzer/analyzerStatus", map[string]any{})
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("rust_lsp_status_%s: %w", lastState, err)
			}
			return err
		}
		if err != nil {
			return err
		}
		var status string
		if err := json.Unmarshal(raw, &status); err != nil {
			return errors.New("rust_lsp_invalid_workspace_status")
		}
		// The 2026-10-12 protocol response has a newline between this
		// heading and its loaded-workspace line, not a space.
		if rustWorkspaceStatusReady(status) {
			return nil
		}
		if strings.Contains(status, "No workspaces") {
			lastState = "no_workspaces"
		} else if status == "" {
			lastState = "empty"
		} else {
			lastState = "loading"
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("rust_lsp_status_%s: %w", lastState, ctx.Err())
		case <-time.After(60 * time.Millisecond):
		}
	}
}

// Match only positively loaded workspaces, not an empty/transition reply.
// The pinned 2026-10-12 analyzer uses a two-line "Workspaces: \nLoaded"
// status; treating it as one line caused a hard semantic timeout.
func rustWorkspaceStatusReady(status string) bool {
	return (strings.Contains(status, "Workspaces:\nLoaded ") ||
		strings.Contains(status, "Workspaces: Loaded ")) &&
		!strings.Contains(status, "No workspaces")
}
