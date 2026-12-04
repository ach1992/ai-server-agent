package executor

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/policy"
	"github.com/ach1992/ai-server-agent/internal/serviceaccess"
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
		{Action: "run_program", CredentialRef: "svc_fixture", Program: &ProgramSpec{Executable: "true"}},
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

// A real program can exit successfully while inherited background work
// prevents a successful synchronous Agent result.
func TestStructuredProgramObservedExitOnCleanupFailure(t *testing.T) {
	s := programTestServer(t)
	r := s.runContext(context.Background(), Request{Action: "run_program", Program: &ProgramSpec{
		Executable: "/bin/sh", Args: []string{"-c", "(sleep 5) >/dev/null 2>&1 & exit 0"},
	}})
	if r.OK || r.ExitCode != 0 || r.ProcessStarted == nil || !*r.ProcessStarted ||
		(r.ErrorCode != "background_process" && r.ErrorCode != "unknown_completion") {
		t.Fatalf("observed child exit was conflated with Agent cleanup: %+v", r)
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
	missing := configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{Executable: "asa-nonexistent-program-fixture"}, cwd, safeCommandPath), cwd, cwd, safeCommandPath)
	if err := missing.Run(); err == nil || missing.Process != nil {
		t.Fatalf("missing executable: %v", err)
	}
	literal := "literal space; $(not executed) ' \" *"
	cmd := configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{
		Executable: "printf", Args: []string{"%s", literal},
	}, cwd, safeCommandPath), cwd, cwd, safeCommandPath)
	b, err := cmd.Output()
	if err != nil || string(b) != literal {
		t.Fatalf("argv: %q %v", b, err)
	}
	raw := json.RawMessage("{\"id\":9007199254740993,\"items\":[null,true]}")
	cmd = configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{
		Executable: "cat", StdinJSON: raw,
	}, cwd, safeCommandPath), cwd, cwd, safeCommandPath)
	b, err = cmd.Output()
	if err != nil || !bytes.Equal(b, raw) {
		t.Fatalf("JSON: %q %v", b, err)
	}
	binary := base64.StdEncoding.EncodeToString([]byte{0xff, 0, 0xfe})
	cmd = configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{Executable: "cat", StdinBase64: &binary}, cwd, safeCommandPath), cwd, cwd, safeCommandPath)
	b, err = cmd.Output()
	if err != nil || base64.StdEncoding.EncodeToString(b) != binary {
		t.Fatalf("binary: %q %v", b, err)
	}
}

func TestStructuredProgramValidationWithoutRoot(t *testing.T) {
	text := "text"
	for _, req := range []Request{
		{Action: "run_program"},
		{Action: "run_program", CredentialRef: "svc_fixture", Program: &ProgramSpec{Executable: "true"}},
		{Action: "run_program", Command: "true", Program: &ProgramSpec{Executable: "true"}},
		{Action: "run_program", Program: &ProgramSpec{Executable: "cat", Stdin: &text, StdinJSON: json.RawMessage("null")}},
		{Action: "run_program", Program: &ProgramSpec{Executable: "cat", Args: []string{"bad\x00arg"}}},
	} {
		if bad := executionInputError(req); bad == nil || bad.ErrorClass != "validation" {
			t.Fatalf("invalid structured input accepted: %+v", req)
		}
	}
}

func TestStructuredRootProgramPolicy(t *testing.T) {
	// Guard decisions are exercised without executing privileged operations.
	s := &Server{guard: policy.New([]string{"/etc/ai-server-agent"})}
	for _, p := range []ProgramSpec{
		{Executable: "/bin/systemctl", Args: []string{"restart", "ai-server-agent.service"}},
		{Executable: "rm", Args: []string{"-r", "-f", "/tmp/disposable-fixture"}},
		{Executable: "/bin/bash", StdinJSON: json.RawMessage(`"reboot"`)},
		{Executable: "/usr/bin/cat", Args: []string{"/etc/ai-server-agent/config.json"}},
	} {
		req := Request{Action: "run_program", Root: true, Program: &p}
		resp := s.runContext(context.Background(), req)
		if resp.OK || resp.ErrorCode != "approval_required" || resp.ProcessStarted != nil {
			t.Fatalf("root approval parity lost for %s: %+v", p.Executable, resp)
		}
	}
	p := ProgramSpec{Executable: "/usr/bin/printf", Args: []string{"%s", "rm -rf /tmp/disposable-fixture"}}
	if dec := s.executionPolicy(Request{Root: true, Program: &p}, "/root"); !dec.Allowed || dec.RequiresApproval {
		t.Fatalf("literal external print wrongly gated: %+v", dec)
	}
}

func TestStructuredRootProgramIdentity(t *testing.T) {
	s := programTestServer(t)
	resp := s.runContext(context.Background(), Request{Action: "run_program", Root: true, Program: &ProgramSpec{Executable: "id", Args: []string{"-u"}}})
	if !resp.OK || strings.TrimSpace(resp.Output) != "0" || resp.Stderr == nil {
		t.Fatalf("root identity: %+v", resp)
	}
}

func TestStructuredRootProgramCredentialRedaction(t *testing.T) {
	s := programTestServer(t)
	s.cfg.InstanceID = "asa_program_fixture"
	const private = "test-only-structured-root-secret"
	store := serviceaccess.New(s.cfg.StateDir)
	meta, err := store.Register(serviceaccess.Registration{HostID: s.cfg.InstanceID, Service: "fixture", Username: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enroll(meta.ID, "password", "test", private, 7, false); err != nil {
		t.Fatal(err)
	}
	input := "data remains stdin"
	spec := ProgramSpec{Executable: "/bin/bash", Args: []string{"-c", `IFS= read -r password <&3; IFS= read -r data || true; printf 'stdout:%s:%s' "$data" "$password"; printf 'stderr:%s' "$password" >&2`}, Stdin: &input}
	resp := s.runContext(context.Background(), Request{Action: "run_program", Root: true, Program: &spec, CredentialRef: meta.ID, PrincipalID: "direct-default", PrincipalClass: "direct"})
	if !resp.OK || resp.Stderr == nil || resp.Output != "stdout:data remains stdin:[REDACTED]" || resp.Stderr.Output != "stderr:[REDACTED]" {
		t.Fatalf("private root stream contract failed: ok=%t error=%q stdoutBytes=%d stderrPresent=%t", resp.OK, resp.Error, resp.BytesReturned, resp.Stderr != nil)
	}
}

func TestStructuredPersistentJobHelper(t *testing.T) {
	s := newSyncOutputTestServer(t)
	s.workerGID = uint32(os.Getegid())
	raw := json.RawMessage(`{"id":9007199254740993,"items":[null,true]}`)
	for i, p := range []ProgramSpec{
		{Executable: "/bin/bash", Args: []string{"-c", "cat; printf 'diagnostic' >&2; exit 7"}, StdinJSON: raw},
		{Executable: "/bin/bash", Args: []string{"-c", "kill -TERM $$"}},
		{Executable: "asa-job-fixture-nonexistent"},
	} {
		id := []string{"70001", "70002", "70003"}[i]
		paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), id)
		req := Request{Action: "start_job", Program: &p, Workspace: s.cfg.StateDir}
		if err := s.prepareJobFiles(paths, req); err != nil {
			t.Fatal(err)
		}
		encoded, err := os.ReadFile(paths.command)
		if err != nil || !json.Valid(encoded) {
			t.Fatalf("structured handoff: %v", err)
		}
		code := RunJobHelper([]string{"--command-file", paths.command, "--log-file", paths.log, "--status-file", paths.status, "--started-file", paths.started, "--program", "--stderr-file", paths.stderr})
		status, _, err := s.readJobStatusValue(paths.status)
		if err != nil {
			t.Fatal(err)
		}
		// The preceding Stable parser uses strconv.Atoi on the entire
		// status record. Keep that exact boundary compatible.
		numeric := terminalJobResponse(status, id)
		if !numeric.OK || numeric.ProcessStarted != nil {
			t.Fatalf("rollback-compatible numeric status lost: %q", status)
		}
		resp := s.jobTerminalResponse(paths.status, status, id)
		if resp.ExitCode != numeric.ExitCode {
			t.Fatalf("extension disagrees with numeric exit: %+v", resp)
		}
		out := s.jobOutputBounded(Request{JobID: id})
		stderr := s.jobOutputBounded(Request{JobID: id, JobStream: "stderr"})
		if !resp.OK || resp.ProcessStarted == nil || !out.OK || !stderr.OK {
			t.Fatalf("program job: %+v %+v %+v", resp, out, stderr)
		}
		switch i {
		case 0:
			if code != 7 || resp.ExitCode != 7 || !*resp.ProcessStarted || out.Output != string(raw) || stderr.Output != "diagnostic" {
				t.Fatalf("structured job result: %+v %+v %+v", resp, out, stderr)
			}
		case 1:
			if resp.Signal != 15 || resp.ExitCode != -1 || !*resp.ProcessStarted {
				t.Fatalf("signal status: %+v", resp)
			}
		case 2:
			if code != jobRunnerFailureExit || *resp.ProcessStarted || resp.ExitCode != -1 || !strings.Contains(stderr.Output, "program start failed") {
				t.Fatalf("startup failure: %+v %+v", resp, stderr)
			}
		}
		if b, err := os.ReadFile(paths.command); !os.IsNotExist(err) && (err != nil || len(b) != 0) {
			t.Fatalf("handoff not retired: %v", err)
		}
		if err := removeJobPaths(paths); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{paths.stderr, paths.programStatus} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("structured artifact cleanup: %s: %v", path, err)
			}
		}
	}
	legacy := terminalJobResponse("7", "legacy")
	if !legacy.OK || legacy.ExitCode != 7 || legacy.ProcessStarted != nil {
		t.Fatalf("legacy status changed: %+v", legacy)
	}
}

func TestStructuredJobMissingTerminalExtension(t *testing.T) {
	s := newSyncOutputTestServer(t)
	paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), "70004")
	req := Request{Program: &ProgramSpec{Executable: "true"}}
	s.workerGID = uint32(os.Getegid())
	if err := s.prepareJobFiles(paths, req); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(paths.programStatus); err != nil {
		t.Fatal(err)
	}
	if err := writeProgramJobStatus(paths.status, jobProgramExit{ExitCode: 0, ProcessStarted: boolPtr(true)}); err == nil {
		t.Fatal("missing extension falsely committed completion")
	}
	if value, _, err := s.readJobStatusValue(paths.status); err != nil || value != "" {
		t.Fatalf("failed extension committed primary status: %q %v", value, err)
	}
	if err := writeJobStatus(paths.status, 0); err != nil {
		t.Fatal(err)
	}
	r := s.jobTerminalResponse(paths.status, "0", "70004")
	if r.OK || r.ExitCode != 0 || r.ErrorCode != "job_status_unavailable" {
		t.Fatalf("missing structured evidence was silently treated as Bash: %+v", r)
	}
}

func TestStructuredJobFingerprint(t *testing.T) {
	s := &Server{token: "isolated-fingerprint-key", cfg: config.Config{WorkspaceDir: "/tmp"}}
	base := Request{Root: true, Program: &ProgramSpec{Executable: "cat", StdinJSON: json.RawMessage("123")}}
	p := *base.Program
	p.StdinJSON = json.RawMessage("124")
	different := base
	different.Program = &p
	legacy := Request{Root: true, Command: executionIntent(base)}
	if s.jobFingerprint(base) == s.jobFingerprint(different) || s.jobFingerprint(base) == s.jobFingerprint(legacy) {
		t.Fatal("structured idempotency fingerprint failed to bind input/mode")
	}
}

// Real argv dispatch must retain a Rustup-style proxy basename and use the
// same ordinary worker path as Bash. Root and trusted adapters must not
// inherit the worker-writable install directory.
func TestWorkerCargoPathAcrossCommandModes(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".cargo", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	proxy := filepath.Join(bin, "rustup-fixture")
	if err := os.WriteFile(proxy, []byte("#!/bin/sh\nprintf '%s' \"${0##*/}\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const name = "asa-cargo-proxy-fixture"
	if err := os.Symlink(filepath.Base(proxy), filepath.Join(bin, name)); err != nil {
		t.Fatal(err)
	}
	path := executionPath(home, false)
	if !strings.HasPrefix(path, safeCommandPath+":") || executionPath(home, true) != safeCommandPath {
		t.Fatalf("execution path/precedence: %s", path)
	}
	for _, cmd := range []*exec.Cmd{
		newShellCommandContext(context.Background(), name, home, home, path),
		configureProcessCommand(newProgramCommand(context.Background(), ProgramSpec{Executable: name}, home, path), home, home, path),
	} {
		got, err := cmd.Output()
		if err != nil || string(got) != name {
			t.Fatalf("native dispatch: %q %v", got, err)
		}
	}
	if _, err := programPath(name, home, executionPath(home, true)); err == nil {
		t.Fatal("root resolves worker-owned program")
	}
	for _, entry := range sanitizedSessionEnv(home) {
		if strings.HasPrefix(entry, "PATH=") && entry != "PATH="+safeCommandPath {
			t.Fatalf("trusted session PATH changed: %s", entry)
		}
	}
}

func TestWorkerCargoPathThroughExecutor(t *testing.T) {
	s := programTestServer(t)
	home, err := s.workerSessionHome()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".cargo", "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	const name = "asa-cargo-worker-fixture"
	executable := filepath.Join(bin, "rustup-fixture")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf '%s:%s' \"${0##*/}\" \"$(id -u)\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Dir(bin), bin, executable} {
		if err := os.Chown(path, int(s.workerUID), int(s.workerGID)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Base(executable), filepath.Join(bin, name)); err != nil {
		t.Fatal(err)
	}
	for _, req := range []Request{
		{Command: name},
		{Action: "run_program", Program: &ProgramSpec{Executable: name}},
	} {
		r := s.runContext(context.Background(), req)
		if !r.OK || strings.TrimSpace(r.Output) != name+":65534" {
			t.Fatalf("ordinary worker execution failed: %+v", r)
		}
	}
	root := s.runContext(context.Background(), Request{Root: true, Action: "run_program", Program: &ProgramSpec{Executable: name}})
	if root.OK || root.ProcessStarted == nil || *root.ProcessStarted {
		t.Fatalf("root resolved worker path: %+v", root)
	}
}

func TestKnownFixedGrepIdentityUsesExecutionPath(t *testing.T) {
	if !knownSystemGrep("grep", "/root", "/usr/bin:/bin") {
		t.Skip("distribution grep unavailable")
	}
	g := policy.New([]string{"/etc/ai-server-agent"})
	s := &Server{guard: g}
	root := t.TempDir()
	wrapper := filepath.Join(root, "grep")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const command = "grep -nF 'DROP TABLE' schema.sql"
	args := []string{"-nF", "DROP TABLE", "schema.sql"}
	for _, tc := range []struct {
		name, pathEnv string
		approval      bool
	}{
		{"distribution", "/usr/bin:/bin", false},
		{"earlier wrapper", root + ":/usr/bin:/bin", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolve := func(name string) bool { return knownSystemGrep(name, "/root", tc.pathEnv) }
			got := g.EvaluateShell(command, true, resolve)
			selected, err := programPath("grep", "/root", tc.pathEnv)
			if err != nil {
				t.Fatal(err)
			}
			direct := g.EvaluateProgramWithGrepIdentity(selected, args, "", true, resolve(selected))
			if got.RequiresApproval != tc.approval || direct.RequiresApproval != tc.approval {
				t.Fatalf("shell/direct identity mismatch: selected=%s shell=%+v direct=%+v", selected, got, direct)
			}
		})
	}
	for _, req := range []Request{
		{Root: true, Command: "/usr/bin/grep -nF 'DROP TABLE' schema.sql"},
		{Root: true, Program: &ProgramSpec{Executable: "/usr/bin/grep", Args: args}},
	} {
		if got := s.executionPolicy(req, "/root"); got.RequiresApproval {
			t.Fatalf("trusted distribution grep gated: %+v", got)
		}
	}
	for _, req := range []Request{
		{Root: true, Command: "/usr/bin/grep -nF 'DROP TABLE' /etc/ai-server-agent/config.json"},
		{Root: true, Program: &ProgramSpec{Executable: "/usr/bin/grep", Args: []string{"-nF", "DROP TABLE", "/etc/ai-server-agent/config.json"}}},
	} {
		if got := s.executionPolicy(req, "/root"); !got.RequiresApproval {
			t.Fatalf("protected operand lost advisory decision: %+v", got)
		}
	}
	if got := g.Evaluate(command, true); !got.RequiresApproval {
		t.Fatal("unresolved shell identity inherited exception")
	}
}
