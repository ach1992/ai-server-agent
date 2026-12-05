package executor

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
)

func TestJobStorageCapacitySurvivesSettingsChange(t *testing.T) {
	s, jobs, _ := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	paths := jobPathsFor(jobs, "123")
	capBytes := int64(12 << 20)
	if err := s.prepareJobFilesWithCapture(paths, Request{Command: "true"}, capBytes); err != nil {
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
	if !r.OK || r.Output != "legacy flat output" {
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
	if err := s.prepareJobFilesWithCapture(p, Request{Command: "true"}, capBytes); err != nil {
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
	if err := s.prepareJobFilesWithCapture(p, Request{Program: &ProgramSpec{}}, capBytes); err != nil {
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
