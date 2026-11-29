package executor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
)

// Exercise the actual debugControl/source-check and debugStop paths on an
// authenticated broker fixture. The adapter peer acknowledges only disconnect
// and publishes the existing broker exit evidence; no host PID is signaled.
func TestDAPWorkerContentionDoesNotParkRecovery(t *testing.T) {
	s, owner, peer := completedDAPSession(t, "stopped", nil)
	settings := config.DefaultRuntimeSettings()
	settings.WorkerAdmissionWaitSeconds = 60
	s.cfg.Runtime = &settings
	s.runs = newRunLimiterWith(2, 1)
	var releases []func()
	for i := 0; i < 2; i++ {
		release, ok := s.runs.acquire(false)
		if !ok {
			t.Fatal("reserve worker")
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	e, err := s.sessions.get(owner, owner.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.exited = false
	e.dap.configured = true
	e.dap.sourceVersions = map[string]string{"pinned.go": "fixture-version"}
	e.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	peerResult := make(chan error, 1)
	go func() {
		req, err := dapFixtureRead(bufio.NewReader(peer))
		if err != nil {
			peerResult <- err
			return
		}
		if req.Command != "disconnect" {
			peerResult <- fmt.Errorf("unexpected DAP request %s", req.Command)
			return
		}
		e.mu.Lock()
		e.exited = true
		e.mu.Unlock()
		peerResult <- dapFixtureResult(peer, req, true)
	}()
	// Gate the action at its first session recheck while it holds actionMu,
	// then let a competing stop enter. A source check MUST NOT queue here.
	e.dap.actionMu.Lock()
	control := owner
	control.Action, control.DebugMethod = "debug_action", "continue"
	control.DebugThreadID = 1
	actionDone := make(chan Response, 1)
	go func() { actionDone <- s.debugAction(ctx, control) }()
	e.dap.actionMu.Unlock()
	// On the buggy candidate the action parks for 60 s. On a fixed build
	// it may already be done. In either case issue stop without freeing slots.
	deadline := time.After(2 * time.Second)
	var action Response
	haveAction := false
	for !haveAction && len(s.runs.workerWaiters) == 0 {
		select {
		case action = <-actionDone:
			haveAction = true
		case <-deadline:
			t.Fatal("debug action failed to reach source check")
		case <-time.After(time.Millisecond):
		}
	}
	stop := owner
	stop.Action = "debug_stop"
	stopDone := make(chan Response, 1)
	go func() { stopDone <- s.debugAction(ctx, stop) }()
	select {
	case resp := <-stopDone:
		if !resp.OK || resp.Status != "terminated" {
			t.Fatalf("stop failed: %+v", resp)
		}
	case <-time.After(2 * time.Second):
		cancel()
		<-stopDone
		t.Fatal("worker admission parked independent debug_stop")
	}
	if !haveAction {
		action = <-actionDone
	}
	if action.OK || action.ErrorCode != "debug_source_changed" {
		t.Fatalf("source check bypassed: %+v", action)
	}
	if err := <-peerResult; err != nil {
		t.Fatal(err)
	}
	if _, err := s.sessions.get(owner, owner.SessionID); !errors.Is(err, errSessionNotFound) {
		t.Fatalf("session not retired: %v", err)
	}
	if len(s.runs.worker) != 2 || len(s.runs.workerWaiters) != 0 {
		t.Fatal("recovery consumed or leaked worker capacity")
	}
}
