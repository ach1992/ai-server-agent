package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/audit"
	"github.com/ach1992/ai-server-agent/internal/config"
	"golang.org/x/sys/unix"
)

func requireJobStorageReserve(t *testing.T, cfg config.Config) int64 {
	t.Helper()
	n, _, err := readJobStorageReserve(context.Background(), filepath.Join(cfg.StateDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestJobStorageCapacitySurvivesSettingsChange(t *testing.T) {
	s, jobs, _ := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	paths := jobPathsFor(jobs, "123")
	capBytes := int64(12 << 20)
	if err := s.prepareJobFilesWithCapture(paths, Request{Command: "true"}, capBytes, ""); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(paths.log)
	if err != nil {
		t.Fatal(err)
	}
	if before.Size() != capBytes+jobLogHeaderSize || jobRingGrowth(paths.log, capBytes) != 0 {
		t.Fatalf("ring not physically reserved: %d", before.Size())
	}
	writer, err := newJobLogWriter(paths.log)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 13; i++ {
		data := bytes.Repeat([]byte{byte('A' + i)}, 1<<20)
		if n, err := writer.Write(data); err != nil || n != len(data) {
			t.Fatalf("write %d: %d %v", i, n, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r := s.jobOutputBounded(Request{JobID: "123", Offset: 0, Limit: 128})
	if !r.OK || !r.RetentionTruncated || r.AvailableFromOffset != 1<<20 || r.CurrentEnd != 13<<20 || r.Output != string(bytes.Repeat([]byte{'B'}, 128)) {
		t.Fatalf("changed settings changed old ring: %+v", r)
	}
	tail := s.jobOutputBounded(Request{JobID: "123", Offset: (13 << 20) - 128, Limit: 128})
	if !tail.OK || tail.Output != string(bytes.Repeat([]byte{'M'}, 128)) {
		t.Fatalf("tail mismatch: %+v", tail)
	}
	if err := ValidateLegacyJobStorage(s.cfg); err == nil {
		t.Fatal("older binary accepted nonlegacy ring after settings reset")
	}
	after, err := os.Stat(paths.log)
	if err != nil || after.Size() != before.Size() {
		t.Fatalf("preflight mutated ring: %v %v", after, err)
	}
	t.Logf("JOB_CAPTURE_PASS recorded=%d logical=%d retained_from=%d legacy_rollback_rejected=true", capBytes, r.CurrentEnd, r.AvailableFromOffset)
}
func TestJobStorageLegacyAndUnusedAllocation(t *testing.T) {
	s, jobs, _ := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	paths := jobPathsFor(jobs, "124")
	if err := s.prepareJobFiles(paths, Request{Command: "true"}); err != nil {
		t.Fatal(err)
	}
	w, err := newJobLogWriter(paths.log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(paths.log)
	if err != nil || fi.Size() != jobLogHeaderSize+5 {
		t.Fatalf("unused reservation not released: %v %v", fi, err)
	}
	if err := os.WriteFile(filepath.Join(jobs, "125.log"), []byte("legacy flat output"), 0640); err != nil {
		t.Fatal(err)
	}
	r := s.jobOutputBounded(Request{JobID: "125", Limit: 100})
	if !r.OK || r.Output != "legacy flat output" || r.BytesSeen != int64(len("legacy flat output")) || r.BytesReturned != r.BytesSeen || r.ExitCode != -1 {
		t.Fatalf("legacy transcript: %+v", r)
	}
	if err := ValidateLegacyJobStorage(s.cfg); err != nil {
		t.Fatalf("compatible storage: %v", err)
	}
}
func TestJobStorageGrowthCountsActualObligations(t *testing.T) {
	s, jobs, claims := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	now := time.Now().UTC().Format(time.RFC3339Nano)
	fixtureRuntimeClaim(t, claims, "101", "owner", "task", "/tmp", now)
	capBytes := int64(16 << 20)
	for _, rec := range []jobClaim{
		{Version: 1, JobID: "102", Fingerprint: "test", State: "started", Workspace: "/tmp", Kind: "service", CaptureBytes: capBytes, CaptureStreams: 1},
		{Version: 1, JobID: "103", Fingerprint: "test", State: "launching", Workspace: "/tmp", Kind: "task", CaptureBytes: capBytes, CaptureStreams: 2},
		{Version: 1, JobID: "104", Fingerprint: "test", State: "started", Workspace: "/tmp", Kind: "task", CaptureBytes: capBytes, CaptureStreams: 1},
	} {
		if err := createJobClaim(filepath.Join(claims, "job-"+rec.JobID+".json"), rec); err != nil {
			t.Fatal(err)
		}
	}
	p := jobPathsFor(jobs, "102")
	if err := s.prepareJobFilesWithCapture(p, Request{Command: "true"}, capBytes, ""); err != nil {
		t.Fatal(err)
	}
	mockActiveUnits(t, "101", "102")
	o, err := observeJobStorage(context.Background(), jobs, "")
	want := maxJobLogBytes + jobLogHeaderSize + 2*(capBytes+jobLogHeaderSize)
	if err != nil || o.tasks != 1 || o.services != 1 || o.growth != want {
		t.Fatalf("growth=%+v expected=%d err=%v", o, want, err)
	}
	o, err = observeJobStorage(context.Background(), jobs, "103")
	if err != nil || o.growth != maxJobLogBytes+jobLogHeaderSize {
		t.Fatalf("replay double-reserved its own capture: %+v %v", o, err)
	}
	t.Logf("JOB_DISK_PASS actual_growth=%d preallocated_bytes=%d completed_growth=0", want, capBytes+jobLogHeaderSize)
}
func TestRuntimeDiscoveryRetainedHistoryPagination(t *testing.T) {
	s, state, root := newSharedRuntimeTestServer(t)
	jobs := filepath.Join(state, "jobs")
	claims := filepath.Join(jobs, "claims")
	if err := os.MkdirAll(claims, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for i := 1; i <= 310; i++ {
		fixtureRuntimeClaim(t, claims, fmt.Sprint(i), "owner", "task", root, now)
	}
	fixtureRuntimeClaim(t, claims, "999", "other", "task", root, now)
	mockActiveUnits(t, "1")
	req := Request{PrincipalID: "owner", PrincipalClass: "direct", Workspace: root, Kind: "task", Limit: 17}
	seen := map[string]bool{}
	pages := 0
	for {
		r := s.runtimeList(req)
		pages++
		if !r.OK || r.RuntimeCapacity == nil || !r.RuntimeCapacity.StateReliable || r.RuntimeCapacity.TasksActive != 1 {
			t.Fatalf("page %d unreliable: %+v", pages, r)
		}
		for _, e := range r.RuntimeEntries {
			if seen[e.ID] || e.ID == "999" {
				t.Fatalf("duplicate or unowned entry: %s", e.ID)
			}
			seen[e.ID] = true
		}
		if pages == 1 && (len(r.RuntimeEntries) == 0 || r.RuntimeEntries[0].ID != "1") {
			t.Fatal("active-first lost")
		}
		if r.RuntimeNextAfter == nil {
			if r.Truncated {
				t.Fatal("final page marked incomplete")
			}
			break
		}
		if !r.Truncated || *r.RuntimeNextAfter == req.RuntimeAfter || pages > 40 {
			t.Fatal("pagination did not advance")
		}
		req.RuntimeAfter = *r.RuntimeNextAfter
		bad := req
		bad.PrincipalID = "other"
		if s.runtimeList(bad).OK {
			t.Fatal("cross-principal cursor accepted")
		}
	}
	if len(seen) != 310 {
		t.Fatalf("history silently capped: %d", len(seen))
	}
	if _, _, found, err := findJobClaimForID(claims, "310"); err != nil || !found {
		t.Fatalf("exact recovery beyond former cap: %t %v", found, err)
	}
	t.Logf("RUNTIME_HISTORY_PASS entries=%d pages=%d", len(seen), pages)
}
func TestJobStorageLegacyRetentionPreflight(t *testing.T) {
	s, jobs, claims := verifiedStopFixture(t)
	for i := 1; i <= config.DefaultJobRetainedSets+1; i++ {
		p := jobPathsFor(jobs, fmt.Sprint(i))
		if err := os.WriteFile(p.status, []byte("0"), 0640); err != nil {
			t.Fatal(err)
		}
	}
	if err := ValidateLegacyJobStorage(s.cfg); err == nil {
		t.Fatal("legacy retention would discard an existing set")
	}
	p := jobPathsFor(jobs, fmt.Sprint(config.DefaultJobRetainedSets+1))
	if _, err := os.Stat(p.status); err != nil {
		t.Fatal("preflight deleted evidence")
	}
	if err := os.Remove(p.status); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLegacyJobStorage(s.cfg); err != nil {
		t.Fatalf("legacy-compatible state: %v", err)
	}
	c := jobClaim{Version: 1, JobID: "200", Fingerprint: "test", State: "launching", CaptureBytes: 12 << 20, CaptureStreams: 1}
	if err := createJobClaim(filepath.Join(claims, "job-200.json"), c); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLegacyJobStorage(s.cfg); err == nil {
		t.Fatal("nonlegacy pending claim not protected")
	}
}

func TestJobStorageConfiguredRetentionPreservesActiveAndUncertain(t *testing.T) {
	s, jobs, claims := verifiedStopFixture(t)
	rt := config.DefaultRuntimeSettings()
	rt.JobRetainedSets = 2
	s.cfg.Runtime = &rt
	now := time.Now().Add(-time.Hour)
	for i := 1; i <= 5; i++ {
		id := fmt.Sprint(i)
		p := jobPathsFor(jobs, id)
		state := "started"
		if i == 1 {
			state = "launching"
		}
		c := jobClaim{Version: 1, JobID: id, Fingerprint: "test", State: state, CreatedAt: now.Format(time.RFC3339Nano), Workspace: "/tmp", Kind: "task"}
		if err := createJobClaim(filepath.Join(claims, "job-"+id+".json"), c); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.status, []byte("0"), 0640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p.log, []byte(id), 0640); err != nil {
			t.Fatal(err)
		}
		stamp := now.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(p.status, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	// Model PID1's glob and exact-unit filtering separately. A fake
	// inventory that returns unit 2 for the exact probe of unit 3 would
	// correctly prevent expiry, but would not exercise this retention case.
	bin := t.TempDir()
	probes := filepath.Join(bin, "probes")
	script := "#!/bin/sh\n" +
		"[ \"$1\" = list-units ] || exit 64\n" +
		"for arg; do last=$arg; done\n" +
		"printf '%s\\n' \"$last\" >> " + shellQuote(probes) + "\n" +
		"case \"$last\" in 'ai-job-*.service'|ai-job-2.service) printf 'ai-job-2.service loaded active running\\n';; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := s.cleanupCompletedJobArtifacts(jobs, claims); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2", "4", "5"} {
		if _, err := os.Stat(jobPathsFor(jobs, id).log); err != nil {
			t.Fatalf("retention lost %s: %v", id, err)
		}
	}
	if _, err := os.Stat(jobPathsFor(jobs, "3").log); !os.IsNotExist(err) {
		t.Fatalf("expired record retained: %v", err)
	}
	if _, _, found, err := findJobClaimForID(claims, "3"); err != nil || found {
		t.Fatalf("expired claim retained: %t %v", found, err)
	}
	got, err := os.ReadFile(probes)
	if err != nil || string(got) != "ai-job-*.service\nai-job-3.service\n" {
		t.Fatalf("expected aggregate classification and exact expiry recheck: %q %v", got, err)
	}
}
func TestJobStorageIndependentStructuredRings(t *testing.T) {
	s, jobs, _ := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	p := jobPathsFor(jobs, "987")
	capBytes := int64(2 << 20)
	if err := s.prepareJobFilesWithCapture(p, Request{Program: &ProgramSpec{}}, capBytes, ""); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{p.log, p.stderr} {
		if jobRingGrowth(path, capBytes) != 0 {
			t.Fatalf("stream not reserved: %s", path)
		}
		w, err := newJobLogWriter(path)
		if err != nil {
			t.Fatal(err)
		}
		payload := []byte(filepath.Base(path))
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	stdout := s.jobOutputBounded(Request{JobID: "987", Limit: 100})
	stderr := s.jobOutputBounded(Request{JobID: "987", JobStream: "stderr", Limit: 100})
	if !stdout.OK || !stderr.OK || stdout.Output != filepath.Base(p.log) || stderr.Output != filepath.Base(p.stderr) {
		t.Fatalf("mixed streams: %+v %+v", stdout, stderr)
	}
}

func TestRuntimeDiscoveryProgressAcrossObservationDeadlines(t *testing.T) {
	s, state, root := newSharedRuntimeTestServer(t)
	jobs := filepath.Join(state, "jobs")
	claims := filepath.Join(jobs, "claims")
	if err := os.MkdirAll(claims, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	const total = 120
	for i := 1; i <= total; i++ {
		id := fmt.Sprint(i)
		fixtureRuntimeClaim(t, claims, id, "owner", "task", root, now)
		if err := os.WriteFile(jobPathsFor(jobs, id).status, []byte("0\n"), 0640); err != nil {
			t.Fatal(err)
		}
	}
	fixtureRuntimeClaim(t, claims, "999", "other", "task", root, now)
	f, err := os.OpenFile(jobPathsFor(jobs, "2").status, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	mockActiveUnits(t, "1")
	s.runtimeListObservationTimeoutTest = 55 * time.Millisecond
	reads := 0
	s.runtimeClaimReadTestHook = func(ctx context.Context, _ string) error {
		reads++
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Millisecond):
			return nil
		}
	}
	req := Request{PrincipalID: "owner", PrincipalClass: "direct", Workspace: root, Kind: "task", Limit: 17}
	seen := map[string]string{}
	pages, wireBytes, deadlines := 0, 0, 0
	capacityReliable := false
	for {
		r := s.runtimeList(req)
		pages++
		b, _ := json.Marshal(r)
		wireBytes += len(b)
		if !r.OK || r.RuntimeCapacity == nil || pages > 100 {
			t.Fatalf("progress failed: page=%d %+v", pages, r)
		}
		if r.TimedOut {
			deadlines++
			if !r.RuntimeObservationIncomplete {
				t.Fatal("deadline presented as complete")
			}
		}
		if r.RuntimeCapacity.StateReliable {
			capacityReliable = true
			if r.RuntimeCapacity.TasksActive != 1 {
				t.Fatal("incorrect active capacity")
			}
		}
		for _, e := range r.RuntimeEntries {
			if _, ok := seen[e.ID]; ok || e.ID == "999" {
				t.Fatalf("duplicate or unowned record %s", e.ID)
			}
			if len(seen) == 0 && e.ID != "1" {
				t.Fatalf("active phase lost: %s", e.ID)
			}
			seen[e.ID] = e.Status
		}
		if r.RuntimeNextAfter == nil {
			if !r.RuntimeObservationIncomplete {
				t.Fatal("locked record was not marked incomplete")
			}
			break
		}
		if *r.RuntimeNextAfter == req.RuntimeAfter {
			t.Fatal("no native cursor progress")
		}
		req.RuntimeAfter = *r.RuntimeNextAfter
		if pages == 1 {
			for _, bad := range []Request{
				{PrincipalID: "other", PrincipalClass: "direct", Workspace: root, Kind: "task", RuntimeAfter: req.RuntimeAfter},
				{PrincipalID: "owner", PrincipalClass: "direct", Workspace: root, Kind: "service", RuntimeAfter: req.RuntimeAfter},
				{PrincipalID: "owner", PrincipalClass: "direct", Kind: "task", RuntimeAfter: req.RuntimeAfter},
			} {
				if s.runtimeList(bad).OK {
					t.Fatal("cursor accepted for changed scope")
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			got := s.runtimeListContext(ctx, req)
			if got.RuntimeNextAfter != nil && *got.RuntimeNextAfter != req.RuntimeAfter {
				t.Fatal("canceled scan consumed records")
			}
		}
	}
	if len(seen) != total || seen["2"] != "unknown" || seen["1"] != "active" || !capacityReliable || deadlines < 2 || reads > 3*(total+1) {
		t.Fatalf("progress coverage=%d busy=%s reliable=%t reads=%d deadlines=%d", len(seen), seen["2"], capacityReliable, reads, deadlines)
	}
	t.Logf("RUNTIME_PROGRESS_PASS records=%d pages=%d inspections=%d old_full_scan_inspections=%d serialized_bytes=%d deadline_pages=%d", len(seen), pages, reads, pages*(total+1), wireBytes, deadlines)
	// A new live member between pages cannot be mistaken for a stable
	// snapshot or silently skipped in the history phase.
	s.runtimeClaimReadTestHook = nil
	s.runtimeListObservationTimeoutTest = 0
	req.RuntimeAfter = ""
	req.Limit = 1
	r := s.runtimeList(req)
	if r.RuntimeNextAfter == nil {
		t.Fatal("missing continuation")
	}
	req.RuntimeAfter = *r.RuntimeNextAfter
	mockActiveUnits(t, "1", "3")
	r = s.runtimeList(req)
	if !r.OK || !r.RuntimeObservationIncomplete || !r.Truncated || !strings.Contains(r.OperatorHint, "changed") {
		t.Fatalf("changed membership concealed: %+v", r)
	}
}

func TestJobStorageLazyAuditReserveReconcilesActualGrowth(t *testing.T) {
	s, jobs, claims := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	path := filepath.Join(claims, "job-700.json")
	c := jobClaim{Version: 1, JobID: "700", Fingerprint: "lazy", State: "claimed", Workspace: "/tmp", Kind: "task", CaptureBytes: 2 << 20, CaptureStreams: 1}
	// Establish the normal zero-obligation fast path before lazy admission.
	if n, err := s.auditJobStorageReserve(); err != nil || n != jobStateOverheadBytes {
		t.Fatalf("initial reserve=%d %v", n, err)
	}
	if err := createJobClaim(path, c); err != nil {
		t.Fatal(err)
	}
	s.jobRingAllocateTestHook = func(int, int64) error { return unix.EOPNOTSUPP }
	paths := jobPathsFor(jobs, c.JobID)
	if err := s.prepareJobFilesWithCapture(paths, Request{Command: "true"}, c.CaptureBytes, path); err != nil {
		t.Fatal(err)
	}
	c.State = "started"
	if err := updateJobClaim(path, c); err != nil {
		t.Fatal(err)
	}
	mockActiveUnits(t, c.JobID)
	reserve := func(s *Server) int64 {
		t.Helper()
		n, err := s.auditJobStorageReserve()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	initial := reserve(s)
	if initial <= jobStateOverheadBytes {
		t.Fatal("lazy growth not reserved")
	}
	w, err := newJobLogWriter(paths.log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write(bytes.Repeat([]byte("x"), 1<<20)); err != nil {
		t.Fatal(err)
	}
	if err = w.f.Sync(); err != nil {
		t.Fatal(err)
	}
	partial := reserve(s)
	if partial >= initial || partial != jobStateOverheadBytes+jobRingGrowth(paths.log, c.CaptureBytes) {
		t.Fatalf("stale reserve initial=%d partial=%d", initial, partial)
	}
	logpath := filepath.Join(t.TempDir(), "audit.jsonl")
	if err := audit.New(logpath).Write(audit.Entry{Action: "fixture", Phase: "start"}); err != nil {
		t.Fatal(err)
	}
	logger := audit.NewWithKeyAndReserveProvider(logpath, logpath+".key", s.auditJobStorageReserve)
	if err := logger.Write(audit.Entry{Action: "fixture", Phase: "start"}); err != nil {
		t.Fatal(err)
	}
	// A surviving legacy lazy ring without explicit capacity must be
	// rediscovered after restart, not treated as physically allocated.
	legacy := jobClaim{Version: 1, JobID: "701", Fingerprint: "legacy", State: "started", Workspace: "/tmp", Kind: "task"}
	if err := createJobClaim(filepath.Join(claims, "job-701.json"), legacy); err != nil {
		t.Fatal(err)
	}
	legacyPaths := jobPathsFor(jobs, "701")
	if err := os.WriteFile(legacyPaths.log, []byte("legacy output"), 0640); err != nil {
		t.Fatal(err)
	}
	mockActiveUnits(t, "700", "701")
	restarted := &Server{cfg: s.cfg}
	if got := reserve(restarted); got != partial+jobRingGrowth(legacyPaths.log, maxJobLogBytes) {
		t.Fatalf("startup legacy growth=%d", got)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	mockActiveUnits(t)
	if err := logger.WriteCompletion(audit.Entry{Action: "fixture", Phase: "complete"}); err != nil {
		t.Fatal(err)
	}
	if got := reserve(s); got != jobStateOverheadBytes {
		t.Fatalf("stale terminal obligation=%d", got)
	}
	if got := reserve(restarted); got != jobStateOverheadBytes {
		t.Fatalf("stale restart obligation=%d", got)
	}
	if err := logger.Write(audit.Entry{Action: "fixture", Phase: "start"}); err != nil {
		t.Fatal(err)
	}
	t.Logf("AUDIT_LAZY_RESERVE_PASS initial=%d partially_allocated=%d completed=%d", initial, partial, jobStateOverheadBytes)
}

func TestJobStorageMalformedInventoryDoesNotEstablishReserve(t *testing.T) {
	s, jobs, claims := verifiedStopFixture(t)
	if err := os.WriteFile(filepath.Join(claims, "corrupt.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.jobStorageReserveContext(context.Background(), jobs); err == nil {
		t.Fatal("malformed inventory accepted")
	}
	if _, err := s.auditJobStorageReserve(); err == nil {
		t.Fatal("audit accepted incomplete inventory")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if _, _, err := s.jobStorageReserveContext(context.Background(), jobs); err == nil {
		t.Fatal("conservative fallback lost inventory error")
	}
	if _, err := s.auditJobStorageReserve(); err == nil {
		t.Fatal("audit silently accepted fallback error")
	}
	capture := newSyncOutputCapture(s)
	if _, err := capture.Write(bytes.Repeat([]byte("x"), maxSyncOutputBytes+1)); err == nil || capture.jobID != "" || len(syncSpoolMarkerIDs(t, jobs)) != 0 {
		t.Fatalf("spool accepted partial inventory: %v id=%s", err, capture.jobID)
	}
}

func TestJobStorageLegacyPreflightUnresolvedDefaultLaunch(t *testing.T) {
	s, jobs, claims := verifiedStopFixture(t)
	c := jobClaim{Version: 1, JobID: "900", Fingerprint: "original-operation", State: "launching", Workspace: "/tmp", Kind: "task", CaptureBytes: maxJobLogBytes, CaptureStreams: 1}
	path := filepath.Join(claims, "job-900.json")
	if err := createJobClaim(path, c); err != nil {
		t.Fatal(err)
	}
	paths := jobPathsFor(jobs, "900")
	for _, status := range []string{"0\n", jobStatusUnknown + "\n"} {
		if err := os.WriteFile(paths.status, []byte(status), 0640); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(path)
		if err := ValidateLegacyJobStorage(s.cfg); err == nil || !strings.Contains(err.Error(), "unresolved launch") {
			t.Fatalf("unsafe downgrade accepted: %v", err)
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) {
			t.Fatal("preflight changed recovery identity")
		}
	}
	// Native verified stop (protected claim) resolves ambiguity; ordinary
	// active/started jobs are not rejected merely for existing.
	c.VerifiedStopped = true
	if err := updateJobClaim(path, c); err != nil {
		t.Fatal(err)
	}
	if err := ValidateLegacyJobStorage(s.cfg); err != nil {
		t.Fatalf("resolved launch rejected: %v", err)
	}
}

// The native inventory fixture captures membership before signaling the
// observer's barrier. The successful systemd-run fixture can publish started
// before that old membership result is returned. There is no timing-based
// assumption about the relative order of launch, publication and claim read.
func TestJobStorageLaunchPublicationCannotLoseLazyGrowth(t *testing.T) {
	for _, tc := range []string{"audit_cached", "audit_restart", "sync_spool"} {
		t.Run(tc, func(t *testing.T) {
			s, jobs, claims := verifiedStopFixture(t)
			s.workerGID = uint32(os.Getegid())
			settings := config.DefaultRuntimeSettings()
			settings.SyncOutputSpoolMiB = 8
			s.cfg.Runtime = &settings
			c := jobClaim{Version: 1, JobID: "765", Fingerprint: "launch-race", State: "claimed", Workspace: "/tmp", Kind: "task", CaptureBytes: 4 << 20, CaptureStreams: 1, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
			path := filepath.Join(claims, "job-765.json")
			paths := jobPathsFor(jobs, c.JobID)
			if tc == "audit_cached" {
				if n, err := s.auditJobStorageReserve(); err != nil || n != jobStateOverheadBytes {
					t.Fatalf("initialize cached reserve: %d %v", n, err)
				}
			}
			// Match the production lock/dispatch order. In particular, spool
			// must not acquire jobsMu for opportunistic retention while launch
			// is in flight. Ring preparation releases syncSpoolMu.
			s.jobsMu.Lock()
			locked := true
			defer func() {
				if locked {
					s.jobsMu.Unlock()
				}
			}()
			if err := createJobClaim(path, c); err != nil {
				t.Fatal(err)
			}
			s.jobRingAllocateTestHook = func(int, int64) error { return unix.EOPNOTSUPP }
			if err := s.prepareJobFilesWithCapture(paths, Request{Command: "true"}, c.CaptureBytes, path); err != nil {
				t.Fatal(err)
			}
			c.State = "launching"
			if err := updateJobClaim(path, c); err != nil {
				t.Fatal(err)
			}
			growth := jobRingGrowth(paths.log, c.CaptureBytes)
			if growth <= 0 {
				t.Fatal("fixture did not establish lazy growth")
			}
			if tc == "audit_cached" && s.jobReserveClaims[path] != c.JobID {
				t.Fatal("lazy obligation not registered")
			}
			bin := t.TempDir()
			active := filepath.Join(bin, "active")
			pause := filepath.Join(bin, "pause")
			entered := filepath.Join(bin, "snapshot")
			release := filepath.Join(bin, "release")
			probes := filepath.Join(bin, "probes")
			for _, f := range []string{active, pause} {
				if err := os.WriteFile(f, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			q := shellQuote
			script := "#!/bin/sh\nset -eu\ncase \"$1\" in\n" +
				" list-units)\n" +
				"   snapshot=$(cat " + q(active) + ")\n" +
				"   printf 'probe\\n' >> " + q(probes) + "\n" +
				"   if [ -e " + q(pause) + " ]; then\n" +
				"     rm " + q(pause) + "\n" +
				"     printf '%s' \"$snapshot\" > " + q(entered) + "\n" +
				"     while [ ! -e " + q(release) + " ]; do sleep 0.01; done\n" +
				"   fi\n" +
				"   printf '%s\\n' \"$snapshot\" ;;\n" +
				" show) printf 'not-found\\n' ;;\n *) exit 88 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			launch := "#!/bin/sh\nprintf '%s\\n' 'ai-job-765.service loaded active running' > " + q(active) + "\n"
			if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(launch), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			// If a failing assertion interrupts the fixture, release the
			// subprocess and let its bounded native deadline do the rest.
			defer os.WriteFile(release, nil, 0600)
			type result struct {
				reserve int64
				err     error
			}
			done := make(chan result, 1)
			var capture *syncOutputCapture
			if tc == "sync_spool" {
				capture = newSyncOutputCapture(s)
				// Enough capacity for the spool alone, not for both obligations.
				free := jobStateOverheadBytes + capture.max + growth/2
				s.syncSpoolReserveCheckTestHook = func(dir string, required int64) (bool, int64, error) {
					if dir != jobs {
						return false, 0, fmt.Errorf("wrong storage filesystem: %s", dir)
					}
					return required <= free, free, nil
				}
				go func() { done <- result{err: capture.spill()} }()
			} else {
				go func() { n, err := s.auditJobStorageReserve(); done <- result{reserve: n, err: err} }()
			}
			waitForJobLivenessMarker(t, entered)
			b, err := os.ReadFile(entered)
			if err != nil || len(b) != 0 {
				t.Fatalf("old PID1 snapshot not empty: %q %v", b, err)
			}
			// Successful launch and the real started-publication path both
			// finish while the storage observation still holds its old snapshot.
			if got := s.launchPreparedJob(Request{Workspace: c.Workspace}, paths, c.JobID); !got.OK {
				t.Fatalf("fixture launch: %+v", got)
			}
			if err := s.publishStartedJobClaim(path, c); err != nil {
				t.Fatal(err)
			}
			if claim, found, err := readJobClaim(path); err != nil || !found || claim.State != "started" {
				t.Fatalf("started not published: %+v %t %v", claim, found, err)
			}
			if err := os.WriteFile(release, nil, 0600); err != nil {
				t.Fatal(err)
			}
			var got result
			select {
			case got = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("storage observation failed to finish")
			}
			s.jobsMu.Unlock()
			locked = false
			if capture != nil {
				if got.err == nil {
					_ = capture.abortSyncSpool(errors.New("fixture cleanup"))
					t.Fatalf("stale inventory over-admitted spool; outstanding growth=%d", growth)
				}
				if !strings.Contains(got.err.Error(), "output spool disk capacity is insufficient") || !strings.Contains(got.err.Error(), fmt.Sprint(jobStateOverheadBytes+capture.max+growth)) || capture.jobID != "" || len(syncSpoolMarkerIDs(t, jobs)) != 0 {
					t.Fatalf("wrong refusal or partial spool: %v id=%q", got.err, capture.jobID)
				}
			} else {
				if got.err != nil || got.reserve != jobStateOverheadBytes+growth || s.jobReserveClaims[path] != c.JobID {
					t.Fatalf("stale PID1 inventory lost lazy obligation: reserve=%d want=%d locator=%q err=%v", got.reserve, jobStateOverheadBytes+growth, s.jobReserveClaims[path], got.err)
				}
				// A second audit must still account for the same active ring.
				if n, err := s.auditJobStorageReserve(); err != nil || n != got.reserve {
					t.Fatalf("cached obligation lost: %d %v", n, err)
				}
			}
			// Both storage surfaces observe genuine completion and release
			// the remaining growth; retain the transcript and protected claim.
			if err := os.WriteFile(paths.status, []byte("0\n"), 0640); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(active, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if n, err := s.auditJobStorageReserve(); err != nil || n != jobStateOverheadBytes || len(s.jobReserveClaims) != 0 {
				t.Fatalf("terminal obligation not discharged: %d %v", n, err)
			}
			if capture != nil {
				next := newSyncOutputCapture(s)
				if err := next.spill(); err != nil {
					t.Fatalf("spool still refused after completion: %v", err)
				}
				// Verify it actually allocated; retire only the fixture's
				// disposable spool rather than changing retention policy.
				if next.file == nil {
					t.Fatal("spool not physically allocated")
				}
				_ = next.abortSyncSpool(errors.New("fixture cleanup"))
			}
			calls, err := os.ReadFile(probes)
			if err != nil {
				t.Fatal(err)
			}
			wantProbes := 4 // one invalidated + one fresh + active + completed
			if capture != nil {
				wantProbes = 5 // invalidated/fresh, terminal audit, retention and next admission
			}
			if count := strings.Count(string(calls), "probe"); count != wantProbes {
				t.Fatalf("unexpected PID1 observation work: got %d want %d", count, wantProbes)
			}
			t.Logf("LAZY_LAUNCH_OBSERVATION_PASS surface=%s growth=%d stale_snapshot=empty publication=started terminal_released=true pid1_probes=%d", tc, growth, wantProbes)
		})
	}
}

// Cancellation during a started publication or a superseded observation
// must not return an apparently usable reservation.
func TestJobStoragePublicationObservationCancellation(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	s.jobStartPublication.Add(1) // a publisher is between its two markers
	defer cancel()
	calls := 0
	if err := s.observeStableJobStorage(ctx, func() error { calls++; return nil }); !errors.Is(err, context.DeadlineExceeded) || calls != 0 {
		t.Fatalf("publication wait ignored deadline: calls=%d err=%v", calls, err)
	}
	// No claim write succeeded in this isolated failure fixture. A failed
	// real publication must still close the bracket and not strand readers.
	s.jobStartPublication.Add(1)
	before := s.jobStartPublication.Load()
	if err := s.publishStartedJobClaim(filepath.Join(t.TempDir(), "absent", "claim.json"), jobClaim{}); err == nil || s.jobStartPublication.Load() != before+2 {
		t.Fatalf("failed claim publication stranded observation: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	err := s.observeStableJobStorage(ctx, func() error {
		calls++
		s.jobStartPublication.Add(2) // a publication completed during this observation
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("canceled stale observation reused: calls=%d err=%v", calls, err)
	}
}
