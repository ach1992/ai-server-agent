package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/policy"
)

func programTestServer(t *testing.T) *Server {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("credential-dropping Executor path requires a root-owned isolated fixture")
	}
	// Use a real non-root child identity and test-owned directories.
	const uid, gid = 65534, 65534
	base, err := os.MkdirTemp("/tmp", "asa-program-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0755); err != nil {
		t.Fatal(err)
	}
	state, workspace := filepath.Join(base, "state"), filepath.Join(base, "workspace")
	for _, path := range []string{state, workspace} {
		if err := os.Mkdir(path, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0755); err != nil {
			t.Fatal(err)
		}
	}
	provisionSharedWorkerHome(t, state)
	if err := os.Chown(filepath.Join(state, "worker-home"), uid, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(workspace, uid, gid); err != nil {
		t.Fatal(err)
	}
	return &Server{
		cfg:   config.Config{WorkspaceDir: workspace, StateDir: state},
		guard: policy.New(nil), runs: newRunLimiterWith(1, 1),
		workerUID: uid, workerGID: gid,
	}
}

func TestStructuredProgramArgvJSONAndStderr(t *testing.T) {
	s := programTestServer(t)
	identity := s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{Executable: "id", Args: []string{"-u"}}})
	if !identity.OK || strings.TrimSpace(identity.Output) != "65534" {
		t.Fatalf("worker identity: %+v", identity)
	}
	literal := "literal space; $(not executed) ' \" \\ *"
	resp := s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{
		Executable: "printf", Args: []string{"%s", literal},
	}})
	if !resp.OK || resp.Output != literal || resp.Stderr == nil || resp.Stderr.Output != "" || resp.ProcessStarted == nil || !*resp.ProcessStarted {
		t.Fatalf("literal argv: %+v", resp)
	}
	raw := json.RawMessage("{\"id\":9007199254740993,\"items\":[null,true,\"x\"]}")
	resp = s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{Executable: "/bin/cat", StdinJSON: raw}, ParseJSON: true})
	if !resp.OK || resp.Output != string(raw) || resp.JSONStatus != "valid" || string(resp.JSONOutput) != string(raw) {
		t.Fatalf("JSON precision: %+v", resp)
	}
	resp = s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{
		Executable: "/bin/sh", Args: []string{"-c", "printf 'stdout'; printf 'stderr' >&2; exit 23"},
	}, ParseJSON: true})
	if resp.OK || resp.ExitCode != 23 || resp.Output != "stdout" || resp.Stderr == nil || resp.Stderr.Output != "stderr" || resp.JSONStatus != "invalid_json" {
		t.Fatalf("failure stream separation: %+v", resp)
	}
}

func TestStructuredProgramBinaryAndValidation(t *testing.T) {
	s := programTestServer(t)
	binary := base64.StdEncoding.EncodeToString([]byte{0xff, 0, 0xfe})
	resp := s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{Executable: "cat", StdinBase64: &binary}})
	if !resp.OK || resp.OutputEncoding != "base64" || resp.Output != binary {
		t.Fatalf("binary roundtrip: %+v", resp)
	}
	text := "text"
	for _, req := range []Request{
		{Action: "run_program"},
		{Action: "run_program", Root: true, Program: &ProgramSpec{Executable: "true"}},
		{Action: "run_program", Command: "true", Program: &ProgramSpec{Executable: "true"}},
		{Action: "run_program", Program: &ProgramSpec{Executable: "cat", Stdin: &text, StdinJSON: json.RawMessage("null")}},
		{Action: "run_program", Program: &ProgramSpec{Executable: "cat", Args: []string{"bad\x00arg"}}},
	} {
		resp = s.runContext(context.Background(), req)
		if resp.OK || resp.ErrorClass != "validation" || resp.ProcessStarted != nil {
			t.Fatalf("invalid request ran: %+v", resp)
		}
	}
	resp = s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{Executable: filepath.Join(s.cfg.WorkspaceDir, "missing")}})
	if resp.OK || resp.ExitCode != -1 || resp.ProcessStarted == nil || *resp.ProcessStarted {
		t.Fatalf("fabricated process exit: %+v", resp)
	}
}

func TestStructuredProgramSignal(t *testing.T) {
	s := programTestServer(t)
	resp := s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{Executable: "/bin/sh", Args: []string{"-c", "kill -TERM $$"}}})
	if resp.OK || resp.Signal != 15 || resp.ExitCode != -1 {
		t.Fatalf("signal fidelity: %+v", resp)
	}
}

func TestStructuredProgramSharedBudget(t *testing.T) {
	s := &Server{cfg: config.Config{}}
	out, stderr := newSyncOutputCapture(s), newSyncOutputCapture(s)
	budget := &syncOutputBudget{max: 10}
	out.budget, stderr.budget = budget, budget
	if _, err := out.Write([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	if _, err := stderr.Write([]byte("12345")); err == nil || !strings.Contains(err.Error(), "combined streams") {
		t.Fatalf("aggregate retention budget not enforced: %v", err)
	}
}

// Native command construction is also exercised by ordinary unprivileged CI.
func TestStructuredProgramNativeCommand(t *testing.T) {
	cwd := t.TempDir()
	missing := configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{Executable: "asa-nonexistent-program-fixture"}, cwd), cwd, cwd)
	if err := missing.Run(); err == nil || missing.Process != nil {
		t.Fatalf("missing executable: %v", err)
	}
	literal := "literal space; $(not executed) ' \" *"
	cmd := configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{
		Executable: "printf", Args: []string{"%s", literal},
	}, cwd), cwd, cwd)
	b, err := cmd.Output()
	if err != nil || string(b) != literal {
		t.Fatalf("argv: %q %v", b, err)
	}
	raw := json.RawMessage("{\"id\":9007199254740993,\"items\":[null,true]}")
	cmd = configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{
		Executable: "cat", StdinJSON: raw,
	}, cwd), cwd, cwd)
	b, err = cmd.Output()
	if err != nil || !bytes.Equal(b, raw) {
		t.Fatalf("JSON: %q %v", b, err)
	}
	binary := base64.StdEncoding.EncodeToString([]byte{0xff, 0, 0xfe})
	cmd = configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{Executable: "cat", StdinBase64: &binary}, cwd), cwd, cwd)
	b, err = cmd.Output()
	if err != nil || base64.StdEncoding.EncodeToString(b) != binary {
		t.Fatalf("binary: %q %v", b, err)
	}
}

func TestStructuredProgramValidationWithoutRoot(t *testing.T) {
	text := "text"
	for _, req := range []Request{
		{Action: "run_program"},
		{Action: "run_program", Root: true, Program: &ProgramSpec{Executable: "true"}},
		{Action: "run_program", Command: "true", Program: &ProgramSpec{Executable: "true"}},
		{Action: "run_program", Program: &ProgramSpec{Executable: "cat", Stdin: &text, StdinJSON: json.RawMessage("null")}},
		{Action: "run_program", Program: &ProgramSpec{Executable: "cat", Args: []string{"bad\x00arg"}}},
	} {
		if bad := executionInputError(req); bad == nil || bad.ErrorClass != "validation" {
			t.Fatalf("invalid structured input accepted: %+v", req)
		}
	}
}
