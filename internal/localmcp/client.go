package localmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Target describes an explicitly selected local MCP endpoint. It contains no
// Telyx-specific knowledge. A worker-side caller owns authorization, process
// lifecycle, configuration and the choice of workspace.
type Target struct {
	Executable string   `json:"executable,omitempty" jsonschema:"Explicit installed program or executable path for stdio"`
	Args       []string `json:"args,omitempty" jsonschema:"Literal stdio launch arguments"`
	Workspace  string   `json:"-"`
	Endpoint   string   `json:"endpoint,omitempty" jsonschema:"Local Streamable HTTP endpoint; loopback address or HTTP Host with unix_socket"`
	UnixSocket string   `json:"unix_socket,omitempty" jsonschema:"Absolute owner-accessible Unix socket path for private HTTP"`
}

// Session owns one native SDK client session. Keep it on the worker side;
// never start third-party servers or connect to their sockets as the Executor.
type Session struct {
	client *mcp.ClientSession
	http   *http.Transport
}

// Open connects to a stdio server or a local Streamable HTTP server using the
// existing SDK. No discovery operation implicitly installs or starts another
// server. A started stdio process belongs to this session.
func Open(ctx context.Context, target Target, stderr io.Writer) (*Session, error) {
	var transport mcp.Transport
	s := &Session{}
	switch {
	case target.Executable != "":
		if target.Endpoint != "" || target.UnixSocket != "" {
			return nil, errors.New("select exactly one MCP transport")
		}
		cmd := exec.Command(target.Executable, target.Args...)
		cmd.Dir = target.Workspace
		cmd.Stderr = stderr
		// The direct server shares its worker helper's process group. If
		// the helper disappears, the direct child must not retain a new
		// independently owned MCP session.
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
		transport = &mcp.CommandTransport{Command: cmd}
	case target.Endpoint != "":
		if len(target.Args) != 0 || target.Workspace != "" {
			return nil, errors.New("process arguments and workspace require stdio")
		}
		u, err := url.Parse(target.Endpoint)
		if err != nil || u.Scheme != "http" || u.User != nil || u.Host == "" || u.Fragment != "" {
			return nil, errors.New("local HTTP requires an explicit HTTP endpoint")
		}
		dialer := &net.Dialer{}
		s.http = &http.Transport{DialContext: dialer.DialContext}
		if target.UnixSocket != "" {
			if !filepath.IsAbs(target.UnixSocket) {
				return nil, errors.New("Unix socket path must be absolute")
			}
			s.http.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", target.UnixSocket)
			}
		} else {
			ip := net.ParseIP(u.Hostname())
			if ip == nil || !ip.IsLoopback() {
				return nil, errors.New("local TCP HTTP requires a loopback IP")
			}
		}
		transport = &mcp.StreamableClientTransport{
			Endpoint: target.Endpoint,
			HTTPClient: &http.Client{
				Transport: s.http,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			},
			MaxRetries: -1,
		}
	default:
		return nil, errors.New("select a stdio executable or local HTTP endpoint")
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "ai-server-agent-local-mcp", Version: "dev"}, &mcp.ClientOptions{
		Capabilities: &mcp.ClientCapabilities{},
	})
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		if s.http != nil {
			s.http.CloseIdleConnections()
		}
		return nil, fmt.Errorf("MCP connect: %w", err)
	}
	s.client = cs
	return s, nil
}

func (s *Session) InitializeResult() *mcp.InitializeResult { return s.client.InitializeResult() }

// ListTools returns exactly one page from the current server, including the
// continuation cursor. Catalogs are not frozen into the Agent build.
func (s *Session) ListTools(ctx context.Context, cursor string) (*mcp.ListToolsResult, error) {
	return s.client.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
}

// CallTool forwards the original argument object. It does not turn an
// application-level isError result into a transport error or add call replay.
// The SDK may retry a compliant pre-dispatch HeaderMismatch rejection after
// refreshing the advertised header schema; HTTP transport retries are disabled.
// SDK v1.9 preserves numbers in arbitrary structuredContent; the
// downstream catalog and other content types still require qualification.
func (s *Session) CallTool(ctx context.Context, name string, args json.RawMessage) (*mcp.CallToolResult, error) {
	if name == "" {
		return nil, errors.New("tool name is required")
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	args = bytes.TrimSpace(args)
	if len(args) == 0 || args[0] != '{' || !json.Valid(args) {
		return nil, errors.New("tool arguments must be a JSON object")
	}
	return s.client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
}

func (s *Session) Close() error {
	err := s.client.Close()
	if s.http != nil {
		s.http.CloseIdleConnections()
	}
	return err
}
