package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ach1992/ai-server-agent/internal/policy"
)

// ProgramSpec is the shell-free execution contract shared by worker and root
// execution consumers. Input is not implicitly interpreted as Bash source.
// The selected execution identity and OS permissions remain authoritative.
type ProgramSpec struct {
	Executable  string          `json:"executable" jsonschema:"Executable name on the sanitized execution PATH, absolute path, or path relative to the selected working directory"`
	Args        []string        `json:"args,omitempty" jsonschema:"Exact argument vector; no shell expansion"`
	Stdin       *string         `json:"stdin,omitempty" jsonschema:"Text bytes on standard input"`
	StdinJSON   json.RawMessage `json:"stdin_json,omitempty" jsonschema:"JSON value serialized directly to standard input"`
	StdinBase64 *string         `json:"stdin_base64,omitempty" jsonschema:"Base64 binary standard input"`
}

// ProgramStream describes a distinct output stream. Existing job_output
// windows recover the exact bytes when an inline preview is insufficient.
type ProgramStream struct {
	Output         string `json:"output"`
	OutputEncoding string `json:"output_encoding"`
	BytesSeen      int64  `json:"bytes_seen"`
	BytesReturned  int64  `json:"bytes_returned"`
	Truncated      bool   `json:"truncated"`
	OmittedBytes   int64  `json:"omitted_bytes"`
	HeadBytes      int64  `json:"head_bytes,omitempty"`
	TailBytes      int64  `json:"tail_bytes,omitempty"`
	JobID          string `json:"job_id,omitempty"`
	CaptureError   string `json:"capture_error,omitempty"`
}

func programStream(r Response, err error) *ProgramStream {
	return &ProgramStream{
		Output: r.Output, OutputEncoding: r.OutputEncoding,
		BytesSeen: r.BytesSeen, BytesReturned: r.BytesReturned,
		Truncated: r.Truncated, OmittedBytes: r.OmittedBytes,
		HeadBytes: r.HeadBytes, TailBytes: r.TailBytes, JobID: r.JobID,
		CaptureError: errString(err),
	}
}

func (p ProgramSpec) validate() error {
	if p.Executable == "" || strings.ContainsRune(p.Executable, 0) {
		return errors.New("executable is empty or contains NUL")
	}
	for _, arg := range p.Args {
		if strings.ContainsRune(arg, 0) {
			return errors.New("an argument contains NUL")
		}
	}
	count := 0
	if p.Stdin != nil {
		count++
	}
	if p.StdinJSON != nil {
		count++
		if !json.Valid(p.StdinJSON) {
			return errors.New("stdin_json is not a valid JSON value")
		}
	}
	if p.StdinBase64 != nil {
		count++
		// Validate before dispatch. No second independent payload cap.
		if _, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(*p.StdinBase64))); err != nil {
			return fmt.Errorf("invalid stdin_base64: %w", err)
		}
	}
	if count > 1 {
		return errors.New("select exactly one stdin representation or omit stdin")
	}
	return nil
}

func (p ProgramSpec) input() io.Reader {
	switch {
	case p.Stdin != nil:
		return strings.NewReader(*p.Stdin)
	case p.StdinJSON != nil:
		return bytes.NewReader(p.StdinJSON)
	case p.StdinBase64 != nil:
		return base64.NewDecoder(base64.StdEncoding, strings.NewReader(*p.StdinBase64))
	default:
		return nil
	}
}

// Resolve using the same sanitized PATH as Bash, not the Executor's
// ambient PATH. Explicit paths are resolved relative to the selected CWD.
// The child still runs and opens the executable with the selected execution credentials.
func programPath(name, cwd, executionPATH string) (string, error) {
	if strings.ContainsRune(name, '/') {
		if !filepath.IsAbs(name) {
			return filepath.Join(cwd, name), nil
		}
		return name, nil
	}
	for _, dir := range filepath.SplitList(executionPATH) {
		candidate := filepath.Join(dir, name)
		if _, err := exec.LookPath(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: executable %q not found on the execution PATH; supply its installed path", exec.ErrNotFound, name)
}

func newProgramCommand(ctx context.Context, p ProgramSpec, cwd, executionPATH string) *exec.Cmd {
	path, err := programPath(p.Executable, cwd, executionPATH)
	if err != nil {
		// Preserve the normal Cmd.Run start-error path and never fall back
		// to the Executor environment or a shell after lookup failed.
		return &exec.Cmd{Path: p.Executable, Args: append([]string{p.Executable}, p.Args...), Err: err}
	}
	cmd := exec.CommandContext(ctx, path, p.Args...)
	cmd.Args[0] = p.Executable
	cmd.Stdin = p.input()
	return cmd
}

func executionIntent(req Request) string {
	if req.Program == nil {
		return req.Command
	}
	// Audit stores a fingerprint, not the raw argument vector or stdin.
	b, _ := json.Marshal(req.Program)
	return "program\x00" + string(b)
}

// Keep a canonical fingerprint of the complete request separate from the
// human-approval heuristic: JSON escape/serialization is not command syntax.
func (s *Server) executionPolicy(req Request, cwd string) policy.Decision {
	if req.Program == nil {
		return s.guard.Evaluate(req.Command, req.Root)
	}
	home := filepath.Join(s.cfg.StateDir, "worker-home")
	path, err := programPath(req.Program.Executable, cwd, executionPath(home, req.Root))
	if err != nil {
		path = req.Program.Executable
	}
	if !req.Root {
		return s.guard.EvaluateProgram(path, nil, "", false)
	}
	var input []byte
	if reader := req.Program.input(); reader != nil {
		// Input has already been validated and is bounded by the existing
		// authenticated Executor request frame. Include script stdin in the
		// same root-risk heuristic; never log the plaintext.
		input, _ = io.ReadAll(reader)
	}
	return s.guard.EvaluateProgram(path, req.Program.Args, string(input), true)
}

func executionInputError(req Request) *Response {
	if req.Program == nil {
		if req.Action == "run_program" || req.ParseJSON {
			r := fileError("invalid_program", "validation", errors.New("a structured program is required"))
			return &r
		}
		return commandInputError(req.Command)
	}
	if req.AuditAction != "" || req.Command != "" || (req.CredentialRef != "" && !req.Root) {
		r := fileError("invalid_program_execution_mode", "validation", errors.New("structured execution cannot also select a Bash command or managed Browser action; protected host credentials require root"))
		return &r
	}
	if err := req.Program.validate(); err != nil {
		r := fileError("invalid_program", "validation", err)
		return &r
	}
	return nil
}

func setProgramJSONResult(resp *Response) {
	switch {
	case resp.Truncated:
		resp.JSONStatus = "incomplete"
	case resp.OutputEncoding != "utf-8" || !json.Valid([]byte(resp.Output)):
		resp.JSONStatus = "invalid_json"
	default:
		resp.JSONStatus = "valid"
		resp.JSONOutput = json.RawMessage(resp.Output)
	}
}
