package executor

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/credential"
	"golang.org/x/sys/unix"
)

// Exercise real authenticated Unix request dispatch across the death and
// replacement of a private Executor test process. Browser and DAP have
// actual broker-owned fixture processes, but no Chromium/debuggee here:
// the existing pinned Browser and installed DAP tests prove those paths.
// No installed control plane, systemd unit or actual project is touched.
func TestRuntimeSessionRecoveryProcessReplacement(t *testing.T) {
	dir, err := os.MkdirTemp("", "asa-recovery-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, name := range []string{"work", "state", "state/worker-home"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A single-process Browser handshake fixture, without children.
	script := "#!/bin/sh\nprintf 'ASA_BROWSER_SESSION {\"event\":\"ready\"}\\n'\nwhile IFS= read -r line; do :; done\n"
	if err := os.WriteFile(filepath.Join(dir, "browser"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	socket := filepath.Join(dir, "executor.sock")
	owner := credential.WithPrincipal(ctx, credential.Principal{ID: "session-recovery-fixture", Class: "direct"})
	call := func(req Request) Response {
		t.Helper()
		req.Workspace = filepath.Join(dir, "work")
		r, err := ClientCallContext(owner, socket, "fixture-only", req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	start := func(seed string) (*exec.Cmd, []int) {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRuntimeSessionRecoveryProcessFixture$")
		cmd.Env = append(os.Environ(), "ASA_RECOVERY_PROCESS_DIR="+dir, "ASA_RECOVERY_PROCESS_SEED="+seed)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		reader := bufio.NewReader(out)
		line, err := reader.ReadBytes('\n')
		var pids []int
		if err != nil || json.Unmarshal(line, &pids) != nil {
			rest, _ := io.ReadAll(reader)
			_ = cmd.Wait()
			t.Fatalf("private Executor fixture readiness: %v %s%s", err, line, rest)
		}
		return cmd, pids
	}
	old, pids := start("yes")
	if len(pids) != 2 {
		t.Fatalf("expected two live broker fixture processes: %v", pids)
	}
	// Pin only the test-owned children while they are known live; no
	// numeric-PID cleanup or assertion about production descendant trees.
	var pins []int
	for _, pid := range pids {
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			t.Fatal(err)
		}
		pins = append(pins, fd)
		t.Cleanup(func() { _ = unix.Close(fd) })
	}
	ids := map[string]string{}
	for _, kind := range []string{"browser", "dap"} {
		page := call(Request{Action: "runtime_list", Kind: kind})
		if !page.OK || page.Truncated || len(page.RuntimeEntries) != 1 || page.RuntimeEntries[0].Status != "active" {
			t.Fatalf("live %s recovery on private Executor: %+v", kind, page)
		}
		ids[kind] = page.RuntimeEntries[0].ID
	}
	// No close or inventory mutation before replacement. The parent-death
	// signal of these simple, test-owned children is verified independently.
	if err := old.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := old.Wait(); err == nil {
		t.Fatal("expected interrupted private Executor")
	}
	for _, fd := range pins {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if n, err := unix.Poll(fds, 5000); err != nil || n != 1 || fds[0].Revents&unix.POLLIN == 0 {
			t.Fatalf("fixture process exit unverified: %v %v", fds, err)
		}
	}
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	fresh, pids := start("no")
	if len(pids) != 0 || fresh.Process.Pid == old.Process.Pid {
		t.Fatal("replacement fixture identity not established")
	}
	for _, kind := range []string{"browser", "dap"} {
		page := call(Request{Action: "runtime_list", Kind: kind})
		if !page.OK || page.Truncated || len(page.RuntimeEntries) != 0 || !strings.Contains(page.OperatorHint, "does not prove") {
			t.Fatalf("replacement %s inventory: %+v", kind, page)
		}
		action, code := "browser_session_status", "browser_session_not_found"
		if kind == "dap" {
			action, code = "debug_status", "debug_session_not_found"
		}
		if r := call(Request{Action: action, SessionID: ids[kind]}); r.OK || r.ErrorCode != code {
			t.Fatalf("replacement accepted stale %s identity: %+v", kind, r)
		}
	}
	t.Log("private Executor process replaced; live fixture handles retired, original fixture child exits independently observed")
}

func TestRuntimeSessionRecoveryProcessFixture(t *testing.T) {
	dir := os.Getenv("ASA_RECOVERY_PROCESS_DIR")
	if dir == "" {
		t.Skip("private subprocess fixture only")
	}
	workspace := filepath.Join(dir, "work")
	s := &Server{
		cfg:   config.Config{WorkspaceDir: workspace, StateDir: filepath.Join(dir, "state")},
		token: "fixture-only", workerUID: uint32(os.Geteuid()), workerGID: uint32(os.Getegid()),
		sessions: newStdioSessionBroker(), browserNodeBinary: filepath.Join(dir, "browser"),
	}
	pids := make([]int, 0, 2)
	if os.Getenv("ASA_RECOVERY_PROCESS_SEED") == "yes" {
		req := Request{PrincipalID: "session-recovery-fixture", PrincipalClass: "direct", Workspace: workspace, RequestID: "fixture-recovery", Action: "browser_session_open", Content: "fixture"}
		r := s.browserSessionAction(t.Context(), req)
		if !r.OK || r.SessionID == "" {
			t.Fatalf("fixture browser start: %+v", r)
		}
		browser, err := s.sessions.getForCleanup(req, r.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		req.Action = "debug_launch"
		id, err := s.workerStdioSession(req, "dap", workspace, "/bin/cat")
		if err != nil {
			t.Fatal(err)
		}
		dap, err := s.sessions.getForCleanup(req, id)
		if err != nil {
			t.Fatal(err)
		}
		dap.mu.Lock()
		dap.dap = &dapState{workspace: workspace, stage: "starting"}
		dap.mu.Unlock()
		s.publishSessionRecovery(req, "dap", Response{OK: true, SessionID: id, Status: "starting"})
		for _, entry := range []*stdioSession{browser, dap} {
			entry.mu.Lock()
			pids = append(pids, entry.pid)
			entry.mu.Unlock()
		}
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "executor.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := json.NewEncoder(os.Stdout).Encode(pids); err != nil {
		t.Fatal(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		go s.handle(c)
	}
}
