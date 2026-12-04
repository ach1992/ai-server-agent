package executor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/audit"
)

func projectRecoveryRequest(owner Request, op, id string) Request {
	owner.Action = "code_project_inspect"
	owner.Path, owner.FileVersion, owner.SessionID = "", "", id
	owner.ProjectCode = &ProjectCodeSpec{Operation: op}
	return owner
}

func projectRecoveryList(t *testing.T, s *Server, owner Request) []projectSessionInfo {
	t.Helper()
	r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "list", ""))
	var infos []projectSessionInfo
	if !r.OK || json.Unmarshal([]byte(r.Output), &infos) != nil {
		t.Fatalf("project list: %+v", r)
	}
	return infos
}

func TestProjectSessionRecoveryIdentityAndLifecycle(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	start := func(kind string) string {
		t.Helper()
		id, err := s.workerStdioSession(owner, kind, workspace, "/bin/cat")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := s.sessions.getForCleanup(owner, id); err == nil {
				_ = s.sessions.close(owner, id)
			}
		})
		return id
	}
	id, passive := start(projectLSPKind), start("lsp")
	if list := projectRecoveryList(t, s, owner); len(list) != 1 || list[0].SessionID != id || list[0].Status != "running" {
		t.Fatalf("project recovery list crossed capability scope: %+v", list)
	}
	status := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "status", id))
	if !status.OK || status.Status != "running" || status.Running == nil || !*status.Running {
		t.Fatalf("status: %+v", status)
	}
	other := owner
	other.PrincipalID = "other"
	class := owner
	class.PrincipalClass = "different"
	wrong := owner
	wrong.Workspace = filepath.Join(filepath.Dir(workspace), "other")
	for _, bad := range []Request{other, class, wrong} {
		if len(projectRecoveryList(t, s, bad)) != 0 {
			t.Fatal("project session identity leaked")
		}
		for _, op := range []string{"status", "close"} {
			r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(bad, op, id))
			if r.OK || r.ErrorCode != "session_not_found" || r.SessionID != "" || r.Stderr != nil {
				t.Fatalf("wrong owner/worktree accepted: %+v", r)
			}
		}
	}
	for _, op := range []string{"status", "close"} {
		r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, op, passive))
		if r.OK || r.ErrorCode != "session_not_found" {
			t.Fatalf("passive session exposed: %+v", r)
		}
	}
	// Status/list is observational, not a lease renewal. Recovery is still
	// possible after the original source/worktree is renamed or removed.
	entry, _ := s.sessions.getForCleanup(owner, id)
	entry.mu.Lock()
	before := entry.lastAuthenticatedAction
	entry.mu.Unlock()
	_ = projectRecoveryList(t, s, owner)
	_ = s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "status", id))
	entry.mu.Lock()
	after := entry.lastAuthenticatedAction
	entry.mu.Unlock()
	if !before.Equal(after) {
		t.Fatal("read-only recovery renewed idle lease")
	}
	if err := os.Rename(workspace, workspace+"-moved"); err != nil {
		t.Fatal(err)
	}
	closed := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "close", id))
	if !closed.OK || closed.Status != "closed" || !s.sessions.cleanlyRemoved(entry) {
		t.Fatalf("close after path loss: %+v", closed)
	}
	if list := projectRecoveryList(t, s, owner); len(list) != 0 {
		t.Fatalf("closed session retained: %+v", list)
	}
	if r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "status", id)); r.OK || r.ErrorCode != "session_not_found" {
		t.Fatalf("removed session revived: %+v", r)
	}
}

func TestProjectSessionRecoveryStartingAndInvalidRequests(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	entry := &stdioSession{id: "stdio_starting", kind: projectLSPKind, ownerID: owner.PrincipalID, ownerClass: owner.PrincipalClass, workspace: workspace, done: make(chan struct{}), exitCode: -1}
	if err := s.sessions.reserve(entry); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.remove(entry)
	if r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "close", entry.id)); r.OK || r.Status != "starting" || !r.Retryable {
		t.Fatalf("premature stop: %+v", r)
	}
	for _, mutate := range []func(*Request){
		func(r *Request) { r.Root = true },
		func(r *Request) { r.Approval = true },
		func(r *Request) { r.Path = "src/main.rs" },
		func(r *Request) { r.ProjectCode.Analyzer = "/bin/cat" },
		func(r *Request) { v := false; r.ProjectCode.CachePriming = &v },
		func(r *Request) { r.ProjectCode.Queries = []ProjectCodeQuery{{Method: "symbols"}} },
		func(r *Request) { r.ProjectCode.Operation = "unknown" },
		func(r *Request) { r.Workspace = "relative" },
	} {
		req := projectRecoveryRequest(owner, "status", entry.id)
		mutate(&req)
		if r := s.codeProjectInspect(context.Background(), req); r.OK || r.ErrorCode != "invalid_project_session_request" {
			t.Fatalf("invalid recovery accepted: %+v", r)
		}
	}
}

func TestProjectSessionRecoveryAfterAuditFailure(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s.audit = audit.New(path)
	var sabotage error
	s.auditBeforeCompletionHook = func() {
		if sabotage != nil {
			return
		}
		sabotage = os.Remove(path)
		if sabotage == nil {
			sabotage = os.Symlink(path+".invalid", path)
		}
	}
	id, err := s.workerStdioSession(owner, projectLSPKind, workspace, "/bin/cat")
	if sabotage != nil || id == "" || err == nil || !strings.Contains(err.Error(), "session_started_audit_degraded") {
		t.Fatalf("startup audit injection did not retain identity: %s %v %v", id, err, sabotage)
	}
	entry, err := s.sessions.getForCleanup(owner, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.sessions.close(owner, id) })
	original := fileError("rust_project_session_unavailable", "runtime", errors.New("session_started_audit_degraded"))
	failure := s.finishProjectSession(owner, entry, original)
	if failure.OK || failure.SessionID != id || failure.Status != "cleanup_unverified" || !strings.Contains(failure.Error, "session_started_audit_degraded") {
		t.Fatalf("original outcome or recovery lost: %+v", failure)
	}
	if list := projectRecoveryList(t, s, owner); len(list) != 1 || list[0].SessionID != id {
		t.Fatalf("lost response cannot recover session: %+v", list)
	}
	blocked := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "close", id))
	if blocked.OK || blocked.Status != "cleanup_unverified" {
		t.Fatalf("audit gate bypassed: %+v", blocked)
	}
	// Model the existing operator audit repair. No change to production
	// audit policy, and the same process identity must be reconciled.
	s.auditBeforeCompletionHook = nil
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s.audit = audit.New(path)
	closed := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "close", id))
	if !closed.OK || !s.sessions.cleanlyRemoved(entry) {
		t.Fatalf("recovery after audit repair: %+v", closed)
	}
}

func TestProjectSessionCloseCompletionAuditFailureDistinguishesRemoval(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	s.audit = audit.New(path)
	id, err := s.workerStdioSession(owner, projectLSPKind, workspace, "/bin/cat")
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := s.sessions.getForCleanup(owner, id)
	t.Cleanup(func() { _ = s.sessions.close(owner, id) })
	var sabotage error
	s.auditBeforeCompletionHook = func() {
		sabotage = os.Remove(path)
		if sabotage == nil {
			sabotage = os.Symlink(path+".invalid", path)
		}
	}
	result := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "close", id))
	if sabotage != nil || result.OK || result.Status != "closed_audit_degraded" || !result.AuditDegraded || !s.sessions.cleanlyRemoved(entry) {
		t.Fatalf("verified removal conflated with unknown cleanup: %+v %v", result, sabotage)
	}
}

func TestProjectSessionRecoveryReportsNativeExit(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	id, err := s.workerStdioSession(owner, projectLSPKind, workspace, "/bin/sh", "-c", "printf 'native analyzer failed\\n' >&2; exit 23")
	if err != nil {
		t.Fatal(err)
	}
	entry, _ := s.sessions.getForCleanup(owner, id)
	t.Cleanup(func() { _ = s.sessions.close(owner, id) })
	select {
	case <-entry.done:
	case <-time.After(5 * time.Second):
		t.Fatal("process did not exit")
	}
	r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "status", id))
	if !r.OK || r.Status != "exited" || r.ExitCode != 23 || r.Stderr == nil || !strings.Contains(r.Stderr.Output, "native analyzer failed") {
		t.Fatalf("native exit/diagnostic lost: %+v", r)
	}
	if r := s.codeProjectInspect(context.Background(), projectRecoveryRequest(owner, "close", id)); !r.OK {
		t.Fatalf("exited cleanup: %+v", r)
	}
}
