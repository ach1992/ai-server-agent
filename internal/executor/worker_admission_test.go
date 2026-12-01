package executor

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
)

// Use the actual authenticated executor transport, not the live Agent socket.
// The isolated Git repository exercises a real worker helper while both shared
// worker slots are occupied. This fixture works without a privileged host.
func admissionTestSocket(t *testing.T, s *Server) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "asa-admit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "executor.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s.token = "isolated-admission-test"
	var handlers sync.WaitGroup
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func() { defer handlers.Done(); s.handle(c) }()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-stopped; handlers.Wait() })
	return socket
}

func TestWorkerAdmissionTransientContention(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "fixture")
	head := initFixtureRepo(t, repo)
	socket := admissionTestSocket(t, s)
	releases := make([]func(), 0, 2)
	for i := 0; i < 2; i++ {
		release, ok := s.runs.acquire(false)
		if !ok {
			t.Fatal("could not reserve worker")
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		resp    Response
		err     error
		elapsed time.Duration
	}
	results := make(chan result, 2)
	started := make(chan struct{}, 2)
	for i := 0; i < 2; i++ {
		go func() {
			begin := time.Now()
			started <- struct{}{}
			resp, err := ClientCallContext(ctx, socket, s.token, Request{Action: "repository_inspect", RepositoryPath: repo})
			results <- result{resp, err, time.Since(begin)}
		}()
	}
	<-started
	<-started
	awaitWorkerWaiters(t, s.runs, 2)
	// A short, finite occupancy window models two concurrent busy workers;
	// release without a client retry. Long saturation is covered separately.
	time.Sleep(250 * time.Millisecond)
	for _, release := range releases {
		release()
	}
	releases = nil
	successes, busy := 0, 0
	var total, maxLatency time.Duration
	for i := 0; i < 2; i++ {
		got := <-results
		if got.err != nil {
			t.Fatal(got.err)
		}
		total += got.elapsed
		maxLatency = max(maxLatency, got.elapsed)
		if got.resp.OK && got.resp.Repository != nil && got.resp.Repository.Head == head {
			successes++
		} else if got.resp.ErrorCode == "resource_limit" {
			busy++
		} else {
			t.Fatalf("unexpected response: %+v", got.resp)
		}
	}
	t.Logf("worker_slots=2 transient_hold_ms=250 clients=2 success=%d busy=%d mean_ms=%.2f max_ms=%.2f", successes, busy, float64(total.Microseconds())/2000, float64(maxLatency.Microseconds())/1000)
	if successes != 2 {
		t.Fatalf("transient contention: %d of 2 clients completed without retry", successes)
	}
	if len(s.runs.worker) != 0 || len(s.runs.workerWaiters) != 0 || s.runs.workerWaited.Load() != 2 {
		t.Fatal("worker admission state or counter inconsistent")
	}
}

func awaitWorkerWaiters(t *testing.T, l *runLimiter, count int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(l.workerWaiters) != count {
		if time.Now().After(deadline) {
			t.Fatalf("waiting workers=%d; want %d", len(l.workerWaiters), count)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestWorkerAdmissionBoundedWait(t *testing.T) {
	l := newRunLimiterWith(1, 1)
	release, ok := l.acquire(false)
	if !ok {
		t.Fatal("reserve worker")
	}
	defer release()
	if r, why := l.acquireWorker(context.Background(), 0); r != nil || why != "wait_disabled" {
		t.Fatalf("disabled wait: %v", why)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reason := make(chan string, 1)
	go func() {
		r, why := l.acquireWorker(ctx, 5*time.Second)
		if r != nil {
			r()
		}
		reason <- why
	}()
	awaitWorkerWaiters(t, l, 1)
	if r, why := l.acquireWorker(context.Background(), time.Second); r != nil || why != "wait_queue_full" {
		t.Fatalf("full wait queue: %v", why)
	}
	root, ok := l.acquire(true)
	if !ok {
		t.Fatal("worker wait blocked independent root capacity")
	}
	root()
	cancel()
	if why := <-reason; why != "request_canceled" {
		t.Fatalf("cancel: %v", why)
	}
	awaitWorkerWaiters(t, l, 0)
	if r, why := l.acquireWorker(context.Background(), 20*time.Millisecond); r != nil || why != "wait_expired" {
		t.Fatalf("expiration: %v", why)
	}
	parent, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	if r, why := l.acquireWorker(parent, time.Second); r != nil || why != "request_canceled" {
		t.Fatalf("parent deadline: %v", why)
	}
	if len(l.workerWaiters) != 0 || len(l.worker) != 1 {
		t.Fatal("capacity leaked or active reservation lost")
	}
}

func TestWorkerAdmissionCanceledMutationDoesNotStart(t *testing.T) {
	s, root := repositoryTestServer(t)
	repo := filepath.Join(root, "fixture")
	head := initFixtureRepo(t, repo)
	s.runs = newRunLimiterWith(1, 1)
	socket := admissionTestSocket(t, s)
	release, ok := s.runs.acquire(false)
	if !ok {
		t.Fatal("reserve worker")
	}
	held := true
	defer func() {
		if held {
			release()
		}
	}()
	target := filepath.Join(root, "task")
	req := Request{Action: "worktree_create", RepositoryPath: repo, WorktreePath: target, Branch: "task", StartRef: "main", ExpectedSHA: head}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := ClientCallContext(ctx, socket, s.token, req); done <- err }()
	awaitWorkerWaiters(t, s.runs, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled transport: %v", err)
	}
	awaitWorkerWaiters(t, s.runs, 0)
	release()
	held = false
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("canceled mutation changed target: %v", err)
	}
	if refs := fixtureGit(t, repo, "branch", "--list", "task"); refs != "" {
		t.Fatalf("canceled mutation created ref: %s", refs)
	}
	resp, err := ClientCallContext(context.Background(), socket, s.token, req)
	if err != nil || !resp.OK || resp.Status != "created" {
		t.Fatalf("explicit later request: %+v %v", resp, err)
	}
	resp, err = ClientCallContext(context.Background(), socket, s.token, req)
	if err != nil || !resp.OK || resp.Status != "already_exists" {
		t.Fatalf("idempotent recovery: %+v %v", resp, err)
	}
}

// Opt-in subprocess fixture for the MCP memory probe. The actual Executor
// server/decoder/worker helper path runs in its own process. Occupy precisely
// two existing slots without starting privileged or host workload processes.
func TestWorkerAdmissionMemoryExecutorFixture(t *testing.T) {
	path := os.Getenv("ASA_ADMISSION_FIXTURE_CONFIG")
	if path == "" {
		t.Skip("memory probe subprocess only")
	}
	if os.Geteuid() == 0 {
		t.Fatal("fixture must be unprivileged")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(cfg.ExecutorToken)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(cfg, string(token), "test-build")
	if err != nil {
		t.Fatal(err)
	}
	s.workspaceHelperBinary = os.Getenv("ASA_ADMISSION_FIXTURE_BINARY")
	if s.workspaceHelperBinary == "" || cap(s.runs.worker) != 2 {
		t.Fatal("invalid fixture")
	}
	var release []func()
	for i := 0; i < 2; i++ {
		r, ok := s.runs.acquire(false)
		if !ok {
			t.Fatal("fixture failed to reserve slot")
		}
		release = append(release, r)
	}
	go func() {
		// The parent owns this fixture; a finite watchdog avoids an
		// indefinite reservation if it fails to create the release marker.
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(cfg.WorkspaceDir, "release")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		for _, r := range release {
			r()
		}
	}()
	if err := s.Serve(); err != nil {
		t.Fatal(err)
	}
}
