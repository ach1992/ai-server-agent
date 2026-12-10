package executor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ach1992/ai-server-agent/internal/localmcp"
	"github.com/ach1992/ai-server-agent/internal/secretoutput"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LocalMCPSpec identifies a selected worker-side downstream connection.
// Neither a repository manifest nor a downstream tool definition authorizes
// installation, privileged execution or another connection.
type LocalMCPSpec struct {
	Operation string           `json:"operation" jsonschema:"open, sessions, status, list_tools, call, close"`
	Target    *localmcp.Target `json:"target,omitempty" jsonschema:"Explicit target for open only; may launch a worker stdio server"`
	Cursor    string           `json:"cursor,omitempty" jsonschema:"Opaque tools/list continuation cursor"`
	Tool      string           `json:"tool,omitempty" jsonschema:"Exact downstream tool name from the current catalog"`
	Arguments json.RawMessage  `json:"arguments,omitempty" jsonschema:"Downstream JSON argument object; preserved without shell interpretation"`
}

// This is only private worker-helper IPC. The actual downstream protocol,
// negotiation, transport and content semantics remain the official MCP SDK.
type localMCPWorkerRequest struct {
	Spec     LocalMCPSpec
	Deadline time.Time
	Cancel   bool
}

type localMCPWorkerReply struct {
	Status       string
	Error        string
	PayloadBytes int64
	// A bounded descriptive name from the native initialize result, separate
	// from the lossless (possibly spooled) downstream payload.
	ServerName          string
	ServerNameTruncated bool
}

// LocalMCPIdentity is descriptive session metadata, not an authenticated
// downstream identity. Never populate it from launch arguments or addresses.
type LocalMCPIdentity struct {
	Transport           string `json:"transport"`
	ServerName          string `json:"server_name,omitempty"`
	ServerNameTruncated bool   `json:"server_name_truncated,omitempty"`
}

func localMCPTransport(target *localmcp.Target) string {
	if target == nil {
		return ""
	}
	switch {
	case target.Executable != "" && target.Endpoint == "" && target.UnixSocket == "":
		return "stdio"
	case target.Executable == "" && target.Endpoint != "" && target.UnixSocket != "":
		return "unix_http"
	case target.Executable == "" && target.Endpoint != "":
		return "http"
	default:
		return ""
	}
}

type localMCPState struct {
	identity    LocalMCPIdentity // protected by entry.mu
	gate        chan struct{}    // one complete helper exchange at a time
	initialized bool             // protected by entry.mu
	uncertain   bool             // protected by entry.mu
}

// Reuse the authenticated Executor frame budget for small IPC headers and
// requests. Results can stream independently to the existing sync spool.
func localMCPWriteFrame(w io.Writer, obj any) error {
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	if len(b) > maxExecutorRequestBytes {
		return errors.New("local MCP helper request/header exceeds Executor frame")
	}
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(b)))
	if _, err = io.Copy(w, bytes.NewReader(n[:])); err != nil {
		return err
	}
	_, err = io.Copy(w, bytes.NewReader(b))
	return err
}

func localMCPReadFrame(r io.Reader, obj any) error {
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size == 0 || size > maxExecutorRequestBytes {
		return errors.New("invalid local MCP helper frame length")
	}
	b := make([]byte, int(size))
	if _, err := io.ReadFull(r, b); err != nil {
		return err
	}
	return json.Unmarshal(b, obj)
}

// The SDK exposes JSON-RPC errors via errors.As, including its own transport
// rejection wrapper. In v1.9 that wrapper has code -32005 (ErrRejected),
// also used for HTTP 503 and failures from http.Client.Do. It does not prove
// that a tool was never dispatched. Keep transport ambiguity separate from
// a genuine downstream protocol error; use the SDK's public closed/session
// sentinels and its exposed wire code, not error-message matching.
func localMCPErrorStatus(err error) string {
	const sdkTransportRejected = -32005
	if errors.Is(err, mcp.ErrConnectionClosed) || errors.Is(err, mcp.ErrSessionMissing) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "transport_error"
	}
	var protocol *jsonrpc.Error
	if errors.As(err, &protocol) && protocol.Code != sdkTransportRejected {
		return "protocol_error"
	}
	return "transport_error"
}

// RunLocalMCPWorker is entered only by the already credential-dropped
// original Agent helper. Child launches and UDS dials occur as aiworker;
// no root/Agent-control-plane credentials are passed through this path.
func RunLocalMCPWorker(in io.Reader, out, stderr io.Writer) int {
	var session *localmcp.Session
	defer func() {
		if session != nil {
			_ = session.Close()
		}
	}()
	// One reader owns the private input pipe throughout the helper lifetime.
	// It can observe cancellation while the official SDK is waiting on a
	// downstream call. A canceled exchange is never reused by the broker.
	lifetime, cancelLifetime := context.WithCancel(context.Background())
	defer cancelLifetime()
	requests := make(chan localMCPWorkerRequest)
	var readErr error
	go func() {
		defer close(requests)
		defer cancelLifetime()
		for {
			var request localMCPWorkerRequest
			if readErr = localMCPReadFrame(in, &request); readErr != nil {
				return
			}
			if request.Cancel {
				// Keep the connection alive until the broker closes it, so
				// the SDK can deliver its best-effort cancellation notification.
				cancelLifetime()
				continue
			}
			select {
			case requests <- request:
			case <-lifetime.Done():
				return
			}
		}
	}()
	for request := range requests {
		// Absolute deadline comes from the actual upstream context, after
		// admission. No fresh full-duration timeout after queueing/IPC.
		ctx, cancel := context.WithDeadline(lifetime, request.Deadline)
		reply := localMCPWorkerReply{Status: "completed"}
		var value any
		var err error
		if err = ctx.Err(); err == nil {
			switch spec := request.Spec; spec.Operation {
			case "open":
				if session != nil || spec.Target == nil {
					err = errors.New("select one target for a new session")
					break
				}
				session, err = localmcp.Open(ctx, *spec.Target, stderr)
				if err == nil {
					init := session.InitializeResult()
					value = init
					if init != nil && init.ServerInfo != nil {
						// The name is server-declared, not verified. Reuse targeted
						// diagnostic masking and bound only the presentation.
						name, omitted := secretoutput.BoundedDiagnosticText(init.ServerInfo.Name, 256)
						reply.ServerName, reply.ServerNameTruncated = name, omitted > 0
					}
				}
			case "list_tools":
				if session == nil {
					err = errors.New("MCP session is not open")
					break
				}
				value, err = session.ListTools(ctx, spec.Cursor)
			case "call":
				if session == nil {
					err = errors.New("MCP session is not open")
					break
				}
				result, callErr := session.CallTool(ctx, spec.Tool, spec.Arguments)
				err = callErr
				if err == nil && result == nil {
					err = errors.New("downstream returned no tool result")
				}
				if err == nil {
					value = result
					if result.IsError {
						reply.Status = "tool_error"
					}
					if result.NeedsInput() {
						reply.Status = "input_required"
					}
				}
			case "close":
				if session != nil {
					err = session.Close()
					session = nil
				}
			default:
				err = errors.New("unsupported worker MCP operation")
			}
		}
		cancel()
		if err != nil {
			reply.Status = localMCPErrorStatus(err)
			reply.Error = secretoutput.RedactDiagnosticText(err.Error())
		}
		var body []byte
		if value != nil && err == nil {
			body, err = json.Marshal(value)
			if err != nil {
				reply.Status = "output_error"
				reply.Error = secretoutput.RedactDiagnosticText(err.Error())
			}
		}
		reply.PayloadBytes = int64(len(body))
		if err := localMCPWriteFrame(out, reply); err != nil {
			return 1
		}
		if _, err := io.Copy(out, bytes.NewReader(body)); err != nil {
			return 1
		}
	}
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return 1
	}
	return 0
}

func (s *Server) localMCPEntry(req Request, cleanup bool) (*stdioSession, error) {
	var e *stdioSession
	var err error
	if cleanup {
		e, err = s.sessions.getForCleanup(req, req.SessionID)
	} else {
		e, err = s.sessions.get(req, req.SessionID)
	}
	if err != nil || e == nil || e.kind != "local_mcp" || e.localMCP == nil {
		return nil, errSessionNotFound
	}
	return e, nil
}

func (s *Server) localMCPStatus(e *stdioSession) Response {
	e.mu.Lock()
	defer e.mu.Unlock()
	running := !e.exited && !e.closed
	status := "connecting"
	if e.localMCP.initialized {
		status = "connected"
	}
	if !running {
		status = "disconnected"
	}
	if e.localMCP.uncertain || e.cleanupErr != nil {
		status = "outcome_uncertain"
	}
	identity := e.localMCP.identity
	return Response{OK: true, Status: status, SessionID: e.id, Running: boolPtr(running), ExitCode: e.exitCode, LocalMCPIdentity: &identity}
}

func (s *Server) localMCPAction(parent context.Context, req Request) (resp Response) {
	if req.Root || req.Approval || req.PrincipalID == "" || req.PrincipalClass == "" || req.LocalMCP == nil {
		return fileError("local_mcp_invalid_authority", "authorization", errors.New("local MCP requires an authenticated worker request and operation"))
	}
	if s.sessions == nil {
		return fileError("local_mcp_unavailable", "state", errors.New("worker session broker unavailable"))
	}
	cwd, err := s.workerCommandWorkspace(req.Workspace)
	if err != nil {
		return fileError("invalid_workspace", "validation", err)
	}
	req.Workspace = cwd
	spec := *req.LocalMCP
	switch spec.Operation {
	case "open":
		if spec.Target == nil || req.SessionID != "" {
			return fileError("invalid_local_mcp_target", "validation", errors.New("open requires an explicit target and no existing session ID"))
		}
	case "sessions", "status", "list_tools", "call", "close":
		if spec.Target != nil {
			return fileError("invalid_local_mcp_target", "validation", errors.New("target is only supplied when opening a session"))
		}
		if spec.Operation == "call" {
			if spec.Tool == "" {
				return fileError("invalid_local_mcp_tool", "validation", errors.New("exact downstream tool name is required"))
			}
			args := bytes.TrimSpace(spec.Arguments)
			if len(args) > 0 && (args[0] != '{' || !json.Valid(args)) {
				return fileError("invalid_local_mcp_arguments", "validation", errors.New("downstream arguments must be a JSON object"))
			}
		}
	default:
		return fileError("invalid_local_mcp_operation", "validation", errors.New("unknown local MCP operation"))
	}
	if spec.Operation == "sessions" {
		result := Response{OK: true, Status: "observed"}
		s.sessions.mu.Lock()
		defer s.sessions.mu.Unlock()
		for _, e := range s.sessions.sessions {
			if e.kind == "local_mcp" && e.ownerID == req.PrincipalID && e.ownerClass == req.PrincipalClass && e.workspace == cwd {
				state := s.localMCPStatus(e)
				result.RuntimeEntries = append(result.RuntimeEntries, RuntimeEntry{Kind: "local_mcp", ID: e.id, Workspace: cwd, Status: state.Status, LocalMCPIdentity: state.LocalMCPIdentity})
			}
		}
		return result
	}
	ctx, cancel := context.WithTimeout(parent, requestRunTimeout(req))
	defer cancel()
	if spec.Operation == "status" {
		e, err := s.localMCPEntry(req, true)
		if err != nil {
			return fileError("session_not_found", "state", err)
		}
		r := s.localMCPStatus(e)
		r.Stderr = sessionNativeDiagnostics(e)
		return r
	}
	intent, _ := json.Marshal(spec)
	auditIntent := req.SessionID + "\x00" + string(intent)
	if blocked := s.beginActionAudit(req, "local_mcp_"+spec.Operation, "worker", auditIntent, "local_mcp"); blocked != nil {
		return *blocked
	}
	started := time.Now()
	defer func() {
		resp = s.finishActionAudit(req, "local_mcp_"+spec.Operation, "worker", auditIntent, "local_mcp", started, resp)
	}()
	if spec.Operation == "open" {
		binary, err := os.Executable()
		if s.localMCPHelperBinary != "" {
			binary = s.localMCPHelperBinary
			err = nil
		}
		if err != nil {
			return fileError("local_mcp_helper_unavailable", "state", err)
		}
		id, err := s.workerStdioSession(req, "local_mcp", cwd, binary, "local-mcp-worker")
		req.SessionID = id
		if err != nil {
			resp := fileError("local_mcp_session_open_failed", "state", err)
			resp.SessionID = id
			return resp
		}
	}
	e, err := s.localMCPEntry(req, spec.Operation == "close")
	if err != nil {
		r := fileError("session_not_found", "state", err)
		r.SessionID = req.SessionID
		return r
	}
	select {
	case e.localMCP.gate <- struct{}{}:
		defer func() { <-e.localMCP.gate }()
	case <-ctx.Done():
		r := fileError("local_mcp_admission_canceled", "canceled", ctx.Err())
		r.SessionID = e.id
		r.Status = "not_started"
		if spec.Operation == "open" {
			if closeErr := s.workerStdioClose(req, e.id); closeErr != nil {
				r.Error = errors.Join(ctx.Err(), closeErr).Error()
				r.Status = "outcome_uncertain"
			}
		}
		return r
	}
	state := s.localMCPStatus(e)
	if spec.Operation == "close" {
		// A tainted stream cannot safely accept another helper frame; the
		// existing exact process identity still permits explicit cleanup.
		var closeReply Response
		attempted := state.Status == "connected"
		if attempted {
			closeReply = s.localMCPExchange(ctx, e, localMCPWorkerRequest{Spec: spec})
		}
		err := s.workerStdioClose(req, e.id)
		if err != nil {
			r := fileError("local_mcp_close_unverified", "state", err)
			r.SessionID = e.id
			r.Stderr = sessionNativeDiagnostics(e)
			return r
		}
		if attempted && !closeReply.OK {
			closeReply.Status = "closed"
			closeReply.Running = boolPtr(false)
			closeReply.SessionID = e.id
			closeReply.OperatorHint = "Local helper stopped; downstream protocol close was not confirmed. This does not prove that an independently running server stopped."
			closeReply.Stderr = sessionNativeDiagnostics(e)
			return closeReply
		}
		r := Response{OK: true, SessionID: e.id, Status: "closed", Running: boolPtr(false)}
		r.Stderr = sessionNativeDiagnostics(e)
		return r
	}
	if state.Status != "connected" && !(spec.Operation == "open" && state.Status == "connecting") {
		state.OK = false
		state.Error = "session is disconnected or has an uncertain previous exchange; inspect downstream state, then close/reopen explicitly"
		state.ErrorCode = "local_mcp_session_unavailable"
		state.ErrorClass = "state"
		state.Stderr = sessionNativeDiagnostics(e)
		return state
	}
	resp = s.localMCPExchange(ctx, e, localMCPWorkerRequest{Spec: spec})
	resp.SessionID = e.id
	if spec.Operation == "open" && resp.OK {
		e.mu.Lock()
		e.localMCP.initialized = true
		if resp.LocalMCPIdentity != nil {
			e.localMCP.identity = *resp.LocalMCPIdentity
		}
		e.mu.Unlock()
		resp.Status = "connected"
		resp.Running = boolPtr(true)
	}
	if spec.Operation == "open" && !resp.OK {
		// Failed initialization does not create a reusable connected
		// session. Keep the original identity if cleanup cannot be proven.
		if closeErr := s.workerStdioClose(req, e.id); closeErr != nil {
			resp.Error = errors.Join(errors.New(resp.Error), closeErr).Error()
			resp.Status = "outcome_uncertain"
		} else {
			resp.Running = boolPtr(false)
		}
		resp.Stderr = sessionNativeDiagnostics(e)
	} else if !resp.OK {
		resp.Stderr = sessionNativeDiagnostics(e)
	}
	return resp
}

func (s *Server) localMCPExchange(ctx context.Context, e *stdioSession, request localMCPWorkerRequest) Response {
	aborted := false
	written := false
	failure := func(err error) Response {
		aborted = true
		e.mu.Lock()
		e.localMCP.uncertain = true
		e.mu.Unlock()
		r := fileError("local_mcp_exchange_uncertain", "transport", err)
		r.Status = "outcome_uncertain"
		r.SessionID = e.id
		r.OperatorHint = "Inspect the downstream operation before repeating it. Close this exact session and reopen explicitly if needed."
		return r
	}
	if err := ctx.Err(); err != nil {
		r := fileError("local_mcp_not_started", "canceled", err)
		r.Status = "not_started"
		return r
	}
	if e.localMCPOutput == nil || e.stdin == nil {
		return failure(errors.New("worker helper pipe unavailable"))
	}
	deadline, _ := ctx.Deadline()
	request.Deadline = deadline
	if err := e.stdin.SetWriteDeadline(deadline); err != nil {
		return failure(err)
	}
	if err := e.localMCPOutput.SetReadDeadline(deadline); err != nil {
		return failure(err)
	}
	cancelDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = e.stdin.SetWriteDeadline(time.Now())
		_ = e.localMCPOutput.SetReadDeadline(time.Now())
		close(cancelDone)
	})
	defer func() {
		if !stop() {
			<-cancelDone
		}
		if aborted && (ctx.Err() != nil || !time.Now().Before(deadline)) {
			// The gate still owns the pipe. A fully written request can
			// receive one cancellation frame; a partial frame is not safe
			// to extend, so EOF cancels the worker's lifetime instead.
			if written {
				if err := e.stdin.SetWriteDeadline(time.Now().Add(time.Second)); err == nil {
					if localMCPWriteFrame(e.stdin, localMCPWorkerRequest{Cancel: true}) == nil {
						return
					}
				}
			}
			_ = e.stdin.Close()
		}
	}()
	if err := localMCPWriteFrame(e.stdin, request); err != nil {
		return failure(err)
	}
	written = true
	var reply localMCPWorkerReply
	if err := localMCPReadFrame(e.localMCPOutput, &reply); err != nil {
		return failure(err)
	}
	if reply.PayloadBytes < 0 {
		return failure(errors.New("invalid helper payload length"))
	}
	r := Response{OK: reply.Status == "completed", Status: reply.Status, SessionID: e.id, Error: reply.Error}
	e.mu.Lock()
	identity := e.localMCP.identity
	e.mu.Unlock()
	if identity.Transport != "" {
		r.LocalMCPIdentity = &identity
	}
	if request.Spec.Operation == "open" && r.OK {
		r.LocalMCPIdentity = &LocalMCPIdentity{
			Transport:           localMCPTransport(request.Spec.Target),
			ServerName:          reply.ServerName,
			ServerNameTruncated: reply.ServerNameTruncated,
		}
	}
	switch reply.Status {
	case "completed":
	case "tool_error":
		r.ErrorCode = "downstream_tool_error"
		r.ErrorClass = "downstream"
		r.Error = "downstream reported a tool error; inspect its result"
	case "input_required":
		r.ErrorCode = "downstream_input_required"
		r.ErrorClass = "compatibility"
		r.Error = "downstream requires client input; inspect its result"
	case "protocol_error":
		r.ErrorCode = "downstream_protocol_error"
		r.ErrorClass = "protocol"
	case "transport_error":
		r.ErrorCode = "downstream_transport_error"
		r.ErrorClass = "transport"
		if request.Spec.Operation == "call" {
			r.Status = "outcome_uncertain"
			e.mu.Lock()
			e.localMCP.uncertain = true
			e.mu.Unlock()
		}
	default:
		r.ErrorCode = "downstream_output_error"
		r.ErrorClass = "data"
	}
	r.ReasonCode = r.ErrorCode
	r, aborted = s.captureLocalMCPReply(ctx, e, reply, r)
	return r
}

// The observed reply header owns the native outcome. A zero-length body is
// already fully delivered, even if the request deadline expires immediately
// after the header is read. Nonempty bodies retain the existing capture and
// incomplete-delivery contract; the bool reports loss of stream framing.
func (s *Server) captureLocalMCPReply(ctx context.Context, e *stdioSession, reply localMCPWorkerReply, r Response) (Response, bool) {
	capture := newSyncOutputCapture(s)
	if reply.PayloadBytes == 0 {
		applyOutputResult(&r, capture.preview.Result())
		return r, false
	}
	capture.ctx = ctx
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	// The helper has already obtained the downstream outcome. A storage or
	// framing error cannot retroactively erase that observation. Only a
	// fully consumed body leaves the session framing reusable.
	incomplete := func(cause error, code string, copied int64, framingLost bool) (Response, bool) {
		if framingLost {
			e.mu.Lock()
			e.localMCP.uncertain = true
			e.mu.Unlock()
		}
		applyOutputResult(&r, capture.preview.Result())
		r.Delivery = &ResponseDelivery{
			OriginalOK: r.OK, OriginalStatus: r.Status, OriginalErrorCode: r.ErrorCode,
			OriginalErrorClass: r.ErrorClass, OriginalReasonCode: r.ReasonCode,
			OmittedFields: []string{"complete_downstream_payload"},
		}
		r.OK = false
		r.Status = "output_incomplete"
		r.ErrorCode, r.ReasonCode, r.ErrorClass = code, code, "data"
		r.Error = fmt.Sprintf("downstream reply delivery: %v (captured %d of %d declared bytes)", cause, copied, reply.PayloadBytes)
		r.OutputRecoveryError = cause.Error()
		r.BytesSeen = reply.PayloadBytes
		r.OmittedBytes = max(0, reply.PayloadBytes-r.BytesReturned)
		r.Truncated = true
		r.JSONOutput = nil
		r.JSONStatus = "incomplete"
		r.OperatorHint = "The downstream reply header was observed. Inspect original outcome and incomplete payload; do not repeat an uncertain or completed effect."
		if framingLost {
			r.OperatorHint += " Session framing is incomplete; close this exact session and reopen explicitly if needed."
		}
		return r, framingLost
	}
	if reply.PayloadBytes > capture.max {
		return incomplete(fmt.Errorf("downstream reply exceeds configured synchronous retention (%d bytes)", capture.max), "output_limit_exceeded", 0, true)
	}
	// For a known payload size, reserve only its actual declared bytes.
	capture.max = reply.PayloadBytes
	copied, err := io.CopyN(capture, e.localMCPOutput, reply.PayloadBytes)
	if err != nil {
		capture.failure = err
		if finishErr := capture.Finish(&r, budget); finishErr != nil {
			err = finishErr
		}
		return incomplete(err, "output_capture_unavailable", copied, true)
	}
	applyOutputResult(&r, capture.preview.Result())
	setProgramJSONResult(&r)
	// A downstream response is data, not a process exit. Keep the
	// existing spool identity, but publish it as a non-process artifact.
	// The preview was already captured while reading the helper pipe.
	capture.artifact = true
	if err := capture.Finish(&r, budget); err != nil {
		return incomplete(err, "output_capture_unavailable", copied, false)
	} else if r.JobID != "" {
		// The exact complete JSON is already durable. A large duplicated
		// head/tail preview + typed result can exceed an upstream client
		// envelope even when the Executor frame accepts it. Project only
		// after successful retention; small results remain inline.
		wire, marshalErr := json.Marshal(r)
		if marshalErr != nil || len(wire) > budget {
			r.Output = ""
			r.JSONOutput = nil
			r.JSONStatus = "incomplete"
			r.Truncated = true
			r.BytesReturned = 0
			r.OmittedBytes = r.BytesSeen
			r.HeadBytes = 0
			r.TailBytes = 0
			r.OperatorHint = "Complete downstream JSON retained as a non-process artifact. Use job_output with job_id, offset=0 and a bounded limit; continue using next_offset. Do not repeat the downstream call to recover its result."
		}
	}
	return r, false
}
