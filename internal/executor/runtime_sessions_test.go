package executor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func recoveryRecord(t *testing.T, s *Server, owner Request, id, kind string, published bool) *stdioSession {
	t.Helper()
	timer := time.NewTimer(time.Hour)
	t.Cleanup(func() { timer.Stop() })
	now := time.Now().UTC()
	e := &stdioSession{id: id, kind: kind, ownerID: owner.PrincipalID, ownerClass: owner.PrincipalClass,
		workspace: owner.Workspace, createdAt: now, recoveryPublished: published,
		pid: 1, expiry: timer, lastAuthenticatedAction: now, recoveryLabel: kind}
	// These records are pure broker fixtures. No PID or protocol is accessed
	// by inventory; never run lifecycle operations on these synthetic PIDs.
	switch kind {
	case "browser":
		e.browser = &browserStdioState{}
		e.browserMode = "isolated"
	case "dap":
		e.dap = &dapState{}
	}
	s.sessions.sessions[id] = e
	return e
}

func TestRuntimeSessionRecoveryOwnerLifecycleAndPassiveObservation(t *testing.T) {
	s, owner, workspace := testStdioBroker(t)
	browser := recoveryRecord(t, s, owner, "stdio_a", "browser", true)
	dap := recoveryRecord(t, s, owner, "stdio_b", "dap", false)
	foreign := owner
	foreign.PrincipalID = "other"
	recoveryRecord(t, s, foreign, "stdio_c", "browser", true)
	foreign = owner
	foreign.PrincipalClass = "other-class"
	recoveryRecord(t, s, foreign, "stdio_d", "browser", true)
	foreign = owner
	foreign.Workspace = filepath.Join(workspace, "other")
	recoveryRecord(t, s, foreign, "stdio_e", "browser", true)
	recoveryRecord(t, s, owner, "stdio_f", "local_mcp", true)

	list := owner
	list.Action = "runtime_list"
	list.Kind = "browser"
	before := browser.lastAuthenticatedAction
	r := s.runtimeList(list)
	if !r.OK || r.Truncated || r.RuntimeCapacity != nil || r.JobID != "" ||
		len(r.RuntimeEntries) != 1 || r.RuntimeEntries[0].ID != browser.id ||
		r.RuntimeEntries[0].Status != "active" || r.RuntimeEntries[0].Workspace != workspace ||
		r.RuntimeEntries[0].CreatedAt == "" || r.RuntimeEntries[0].ExpiresAt == "" {
		t.Fatalf("incorrect scoped inventory: %+v", r)
	}
	if !browser.lastAuthenticatedAction.Equal(before) {
		t.Fatal("observation renewed lease")
	}
	// A busy lock must not delay discovery or turn a matching record into
	// an authoritative absence.
	browser.mu.Lock()
	r = s.runtimeList(list)
	browser.mu.Unlock()
	if !r.OK || !r.Truncated || !r.RuntimeObservationIncomplete || len(r.RuntimeEntries) != 0 {
		t.Fatalf("busy record represented as complete: %+v", r)
	}
	s.sessions.mu.Lock()
	r = s.runtimeList(list)
	s.sessions.mu.Unlock()
	if !r.OK || !r.RuntimeObservationIncomplete {
		t.Fatalf("busy broker represented as complete: %+v", r)
	}
	list.Kind = "dap"
	r = s.runtimeList(list)
	if !r.OK || !r.RuntimeObservationIncomplete || len(r.RuntimeEntries) != 0 {
		t.Fatalf("startup handle published prematurely: %+v", r)
	}
	resp := Response{OK: true, SessionID: dap.id, Status: "starting"}
	foreign = owner
	foreign.PrincipalID = "other"
	_ = s.publishSessionRecovery(foreign, "dap", resp)
	if dap.recoveryPublished {
		t.Fatal("foreign response published another owner's record")
	}
	launch := owner
	launch.Language, launch.DebugMode = "python", "script"
	got := s.publishSessionRecovery(launch, "dap", resp)
	if !got.OK || got.SessionID != dap.id || !dap.recoveryPublished {
		t.Fatal("launch response changed or handle not published")
	}
	r = s.runtimeList(list)
	if !r.OK || r.Truncated || len(r.RuntimeEntries) != 1 || r.RuntimeEntries[0].ID != dap.id ||
		r.RuntimeEntries[0].Label != "python/script" || r.RuntimeEntries[0].Status != "active" {
		t.Fatalf("DAP recovery: %+v", r)
	}
	dap.cleanupErr = errors.New("unverified")
	r = s.runtimeList(list)
	if len(r.RuntimeEntries) != 1 || r.RuntimeEntries[0].Status != "cleanup_unverified" {
		t.Fatalf("uncertain cleanup represented as success: %+v", r)
	}
	for _, bad := range []Request{
		{Kind: "dap", PrincipalID: "other", PrincipalClass: owner.PrincipalClass, Workspace: workspace},
		{Kind: "dap", PrincipalID: owner.PrincipalID, PrincipalClass: "different", Workspace: workspace},
		{Kind: "dap", PrincipalID: owner.PrincipalID, PrincipalClass: owner.PrincipalClass, Workspace: workspace + "-moved"},
	} {
		got := s.runtimeList(bad)
		if !got.OK || got.Truncated || len(got.RuntimeEntries) != 0 {
			t.Fatalf("foreign inventory leaked identity: %+v", got)
		}
	}
	bad := list
	bad.Root = true
	if s.runtimeList(bad).OK {
		t.Fatal("privileged scope accepted")
	}
	bad = list
	bad.Workspace = "relative"
	if s.runtimeList(bad).OK {
		t.Fatal("ambiguous workspace accepted")
	}

	// A new Executor broker has no historical identity/cleanup proof.
	// This is a unit-level restart boundary, not a process restart test.
	fresh := &Server{cfg: s.cfg, sessions: newStdioSessionBroker()}
	r = fresh.runtimeList(list)
	if !r.OK || r.Truncated || len(r.RuntimeEntries) != 0 || !strings.Contains(r.OperatorHint, "Executor replacement") {
		t.Fatalf("absence misrepresented: %+v", r)
	}
}

func TestRuntimeSessionRecoveryPaginationAndDrift(t *testing.T) {
	s, owner, _ := testStdioBroker(t)
	for _, id := range []string{"stdio_a", "stdio_b", "stdio_c"} {
		recoveryRecord(t, s, owner, id, "browser", true)
	}
	list := owner
	list.Kind, list.Limit = "browser", 1
	seen := map[string]bool{}
	var firstCursor string
	for i := 0; i < 3; i++ {
		r := s.runtimeList(list)
		if !r.OK || r.RuntimeObservationIncomplete || len(r.RuntimeEntries) != 1 || seen[r.RuntimeEntries[0].ID] {
			t.Fatalf("page %d invalid: %+v", i, r)
		}
		seen[r.RuntimeEntries[0].ID] = true
		if i == 2 {
			if r.Truncated || r.RuntimeNextAfter != nil {
				t.Fatalf("complete page remains truncated: %+v", r)
			}
			break
		}
		if !r.Truncated || r.RuntimeNextAfter == nil {
			t.Fatalf("continuation lost: %+v", r)
		}
		list.RuntimeAfter = *r.RuntimeNextAfter
		if i == 0 {
			firstCursor = list.RuntimeAfter
		}
	}
	list.RuntimeAfter = firstCursor
	wrong := list
	wrong.PrincipalClass = "other"
	if s.runtimeList(wrong).OK {
		t.Fatal("foreign cursor accepted")
	}
	wrong = list
	wrong.Kind = "dap"
	if s.runtimeList(wrong).OK {
		t.Fatal("cross-kind cursor accepted")
	}
	wrong = list
	wrong.Workspace = owner.Workspace + "-moved"
	if s.runtimeList(wrong).OK {
		t.Fatal("cross-workspace cursor accepted")
	}
	// A new member behind the consumed cursor cannot be silently skipped.
	recoveryRecord(t, s, owner, "stdio_0", "browser", true)
	r := s.runtimeList(list)
	if !r.OK || !r.RuntimeObservationIncomplete || !r.Truncated || !strings.Contains(r.OperatorHint, "Membership changed") {
		t.Fatalf("membership drift not surfaced: %+v", r)
	}
	// Frame omission must never advance over an undelivered session page.
	omitted := responseDeliveryFailure(r, "response_too_large", "test fixture")
	if omitted.RuntimeNextAfter == nil || *omitted.RuntimeNextAfter != list.RuntimeAfter || !omitted.Truncated {
		t.Fatalf("omitted page lost cursor: %+v", omitted)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r = s.runtimeListContext(ctx, list)
	if !r.OK || !r.RuntimeObservationIncomplete {
		t.Fatalf("canceled observation represented as complete: %+v", r)
	}
}
