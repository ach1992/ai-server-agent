package executor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func planFixture(t *testing.T, stages ...JobStage) (*Server, jobPaths, jobClaim, *JobPlan) {
	t.Helper()
	s, jobs, claims := verifiedStopFixture(t)
	s.workerGID = uint32(os.Getegid())
	p := &JobPlan{Version: 1, Stages: stages}
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	c := jobClaim{Version: 1, JobID: "012345", State: "started", Fingerprint: "fixture",
		PrincipalID: "owner", Kind: "task", CaptureBytes: 1 << 20, CaptureStreams: 2, PlanStages: len(stages),
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano)}
	cp := filepath.Join(claims, "plan-fixture.json")
	if err := createJobClaim(cp, c); err != nil {
		t.Fatal(err)
	}
	paths := jobPathsFor(jobs, c.JobID)
	if err := s.prepareJobFilesWithCapture(paths, Request{Plan: p}, c.CaptureBytes, cp); err != nil {
		t.Fatal(err)
	}
	return s, paths, c, p
}

func runFixturePlan(paths jobPaths) int {
	return RunJobHelper([]string{"--plan", "--command-file", paths.command, "--log-file", paths.log,
		"--stderr-file", paths.stderr, "--status-file", paths.status, "--started-file", paths.started})
}

func TestJobPlanValidation(t *testing.T) {
	good := JobStage{ID: "a", Command: "true"}
	for _, p := range []*JobPlan{
		nil, {Version: 2, Stages: []JobStage{good}}, {Version: 1},
		{Version: 1, Stages: []JobStage{good, good}},
		{Version: 1, Stages: []JobStage{{ID: "a", Command: "true", Requires: []string{"a"}}}},
		{Version: 1, Stages: []JobStage{{ID: "a", Command: "true", After: []string{"b"}}, {ID: "b", Command: "true"}}},
		{Version: 1, Stages: []JobStage{good, {ID: "b", Command: "true", Requires: []string{"a"}, After: []string{"a"}}}},
		{Version: 1, Stages: []JobStage{{ID: "bad id", Command: "true"}}},
		{Version: 1, Stages: []JobStage{{ID: "a"}}},
		{Version: 1, Stages: []JobStage{{ID: "a", Command: "true", Program: &ProgramSpec{Executable: "true"}}}},
		{Version: 1, Stages: []JobStage{{ID: "a", Program: &ProgramSpec{Executable: "\x00"}}}},
	} {
		if p.validate() == nil {
			t.Fatalf("accepted invalid plan: %+v", p)
		}
	}
	s, _, _ := verifiedStopFixture(t)
	p := &JobPlan{Version: 1, Stages: []JobStage{good}}
	for _, req := range []Request{{Plan: p, Root: true}, {Plan: p, Kind: "service"}, {Plan: p, Command: "true"}, {Plan: p, Program: &ProgramSpec{Executable: "true"}}} {
		if r := s.startJobBounded(req); r.ErrorCode != "invalid_job_plan_mode" {
			t.Fatalf("mixed mode accepted: %+v", r)
		}
	}
	if s.jobFingerprint(Request{Plan: p}) == s.jobFingerprint(Request{Command: "true"}) {
		t.Fatal("plan fingerprint collided with Bash")
	}
	q := &JobPlan{Version: 1, Stages: []JobStage{good, {ID: "b", Command: "true", After: []string{"a"}}}}
	r := &JobPlan{Version: 1, Stages: []JobStage{good, {ID: "b", Command: "true", Requires: []string{"a"}}}}
	if s.jobFingerprint(Request{Plan: q}) == s.jobFingerprint(Request{Plan: r}) {
		t.Fatal("dependency intent missing from fingerprint")
	}
}

func TestJobPlanReceiptAndIndexedOutput(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte{0, 255, 27, 10})
	s, paths, c, _ := planFixture(t,
		JobStage{ID: "build", Command: "printf build; printf warning >&2"},
		JobStage{ID: "lint", Program: &ProgramSpec{Executable: "/bin/sh", Args: []string{"-c", "printf diagnostic >&2; exit 17"}}},
		JobStage{ID: "tests", Command: "printf NEVER", Requires: []string{"lint"}},
		JobStage{ID: "cleanup", Command: "printf cleanup", After: []string{"tests"}},
		JobStage{ID: "binary", Program: &ProgramSpec{Executable: "/bin/cat", StdinBase64: &encoded}},
		JobStage{ID: "missing", Program: &ProgramSpec{Executable: "/no-such-plan-test-executable"}},
		JobStage{ID: "signal", Program: &ProgramSpec{Executable: "/bin/sh", Args: []string{"-c", "kill -TERM $$"}}},
	)
	if got := runFixturePlan(paths); got != 1 {
		t.Fatalf("aggregate=%d", got)
	}
	summary := s.jobStatus(Request{JobID: c.JobID})
	if !summary.OK || summary.JobPlan == nil || len(summary.JobPlan.Stages) != 0 || summary.JobPlan.NextAfter == nil || *summary.JobPlan.NextAfter != 0 {
		t.Fatalf("default compact plan summary %+v", summary)
	}
	r := s.jobStatus(Request{JobID: c.JobID, Limit: 2, Action: JobPlanStatusAction})
	if !r.OK || r.Status != "completed" || r.ExitCode != 1 || r.JobPlan == nil {
		t.Fatalf("status: %+v", r)
	}
	p := r.JobPlan
	if p.Aggregate != "failed" || !p.JournalConsistent || !p.AllStagesTerminal || p.Counts["succeeded"] != 3 || p.Counts["failed"] != 3 || p.Counts["blocked"] != 1 || p.FirstFailureID != "lint" || p.NextAfter == nil || *p.NextAfter != 2 {
		t.Fatalf("summary %+v", p)
	}
	status := func(id string) JobStageReceipt {
		t.Helper()
		a := s.jobStatus(Request{JobID: c.JobID, StageID: id, Action: JobPlanStatusAction})
		if !a.OK || a.JobPlan == nil || len(a.JobPlan.Stages) != 1 {
			t.Fatalf("selector %s: %+v", id, a)
		}
		return a.JobPlan.Stages[0]
	}
	for _, tc := range []struct {
		id, state string
		exit      int
		signal    int
		started   bool
	}{
		{"lint", "failed", 17, 0, true}, {"missing", "failed", -1, 0, false}, {"signal", "failed", -1, 15, true},
	} {
		a := status(tc.id)
		if a.State != tc.state || a.ExitCode == nil || *a.ExitCode != tc.exit || a.Signal != tc.signal || a.ProcessStarted == nil || *a.ProcessStarted != tc.started || a.DurationMS == nil {
			t.Fatalf("native result %+v", a)
		}
	}
	blocked := status("tests")
	if blocked.State != "blocked" || blocked.ExitCode != nil || blocked.ProcessStarted == nil || *blocked.ProcessStarted {
		t.Fatalf("blocked %+v", blocked)
	}
	for _, tc := range []struct{ id, stream, output, encoding string }{
		{"build", "", "buildwarning", "utf-8"}, {"lint", "stderr", "diagnostic", "utf-8"},
		{"tests", "", "", "utf-8"}, {"cleanup", "", "cleanup", "utf-8"}, {"binary", "", encoded, "base64"},
	} {
		a := s.jobOutputBounded(Request{JobID: c.JobID, StageID: tc.id, JobStream: tc.stream, Limit: 1000})
		if !a.OK || a.Output != tc.output || a.OutputEncoding != tc.encoding || a.EOF == nil || !*a.EOF || a.JobStage == nil || a.JobStage.ID != tc.id || a.StageEffectiveOffset == nil || a.NextOffset == nil || a.BytesSeen != *a.NextOffset-*a.StageEffectiveOffset || a.BytesReturned != a.BytesSeen || a.ExitCode != -1 {
			t.Fatalf("stage output %s %+v", tc.id, a)
		}
	}
	if a := s.jobOutputBounded(Request{JobID: c.JobID, StageID: "build", JobStream: "stderr"}); a.OK {
		t.Fatal("merged stage mislabeled as separate stderr")
	}
	raw := s.jobOutputBounded(Request{JobID: c.JobID, Limit: 1000})
	if !raw.OK || raw.OutputEncoding != "base64" {
		t.Fatalf("raw stream: %+v", raw)
	}
	b, err := base64.StdEncoding.DecodeString(raw.Output)
	if err != nil || string(b[:len("buildwarningcleanup")]) != "buildwarningcleanup" || strings.Contains(string(b), "NEVER") {
		t.Fatalf("raw bytes %q %v", b, err)
	}
	if _, err := os.Stat(paths.command); !os.IsNotExist(err) {
		t.Fatalf("command handoff retained: %v", err)
	}
	for _, path := range []string{paths.planManifest, paths.planJournal} {
		b, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(b), "printf") || strings.Contains(string(b), encoded) {
			t.Fatalf("raw intent in retained plan evidence %s", path)
		}
	}
}

func TestJobPlanRetentionAndCorruption(t *testing.T) {
	s, paths, c, _ := planFixture(t, JobStage{ID: "old", Command: "printf old"}, JobStage{ID: "large", Command: "head -c 1200000 /dev/zero"}, JobStage{ID: "tail", Command: "printf tail"})
	if got := runFixturePlan(paths); got != 0 {
		t.Fatalf("aggregate=%d", got)
	}
	r := s.jobOutputBounded(Request{JobID: c.JobID, StageID: "old", Limit: 4})
	if !r.OK || !r.RetentionTruncated || r.BytesReturned != 0 || r.EOF == nil || !*r.EOF {
		t.Fatalf("evicted stage %+v", r)
	}
	r = s.jobOutputBounded(Request{JobID: c.JobID, StageID: "tail", Limit: 4})
	if !r.OK || r.RetentionTruncated || r.Output != "tail" || r.StageEffectiveOffset == nil || *r.StageEffectiveOffset != 1200003 {
		t.Fatalf("tail %+v", r)
	}
	f, err := os.OpenFile(paths.planJournal, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte{0xff}, 3*planEventSize+20); err != nil {
		t.Fatal(err)
	}
	f.Close()
	a := s.jobStatus(Request{JobID: c.JobID, Limit: 3})
	if a.OK || a.JobPlan == nil || a.JobPlan.JournalConsistent || a.JobPlan.Aggregate != "unknown" || a.JobPlan.Stages[0].State != "succeeded" || a.JobPlan.Stages[1].State != "unknown" {
		t.Fatalf("corrupt terminal %+v / %+v", a, a.JobPlan)
	}
	if a.JobPlan.Stages[1].DispatchAt == nil {
		t.Fatal("lost valid dispatch evidence")
	}
	for _, path := range []string{paths.planManifest, paths.planJournal, paths.stderr, paths.programStatus} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	a = s.jobStatus(Request{JobID: c.JobID})
	if a.OK || a.JobPlan == nil || a.JobPlan.Aggregate != "unknown" {
		t.Fatalf("missing plan appeared as successful legacy job: %+v", a)
	}
}

func TestJobPlanInterruptedAndVerifiedStop(t *testing.T) {
	s, paths, c, p := planFixture(t, JobStage{ID: "first", Command: "true"}, JobStage{ID: "later", Command: "true"})
	j, err := os.OpenFile(paths.planJournal, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Create an interrupted, valid dispatch without a terminal receipt.
	e := planEvent{Ordinal: 1, Kind: planDispatch, Exit: -1, At: time.Now().UnixNano(), ManifestCRC: planManifestChecksum(p.Stages[0])}
	if err = commitPlanEvent(j, e); err != nil {
		t.Fatal(err)
	}
	j.Close()
	if err = writeJobStatusText(paths.status, jobStatusUnknown); err != nil {
		t.Fatal(err)
	}
	a := s.jobStatus(Request{JobID: c.JobID})
	if a.OK || a.JobPlan == nil || a.JobPlan.Counts["unknown"] != 2 || a.JobPlan.FirstUnknownID != "first" {
		t.Fatalf("unknown %+v", a)
	}
	// Existing exact-unit stop proof, not a worker-writable status marker.
	stop := s.jobStop(Request{JobID: c.JobID})
	if !stop.OK {
		t.Fatalf("stop %+v", stop)
	}
	a = s.jobStatus(Request{JobID: c.JobID})
	if !a.OK || a.JobPlan == nil || a.JobPlan.Aggregate != "stopped" || a.JobPlan.Counts["stopped"] != 1 || a.JobPlan.Counts["not_run"] != 1 {
		t.Fatalf("verified stop %+v / %+v", a, a.JobPlan)
	}
	b, _ := json.Marshal(a)
	if strings.Contains(string(b), "\"aggregate\":\"succeeded\"") {
		t.Fatal("stopped aggregate fabricated success")
	}
}

func TestJobPlanLegacyRollbackPreflight(t *testing.T) {
	s, paths, c, _ := planFixture(t, JobStage{ID: "first", Command: "true"})
	if err := ValidateLegacyJobPlanStorage(s.cfg); err == nil {
		t.Fatal("unresolved plan permitted incompatible rollback")
	}
	if got := runFixturePlan(paths); got != 0 {
		t.Fatal(got)
	}
	if err := ValidateLegacyJobPlanStorage(s.cfg); err != nil {
		t.Fatalf("known terminal plan rollback: %v", err)
	}
	mockActiveUnits(t, c.JobID)
	if err := ValidateLegacyJobPlanStorage(s.cfg); err == nil {
		t.Fatal("active plan permitted incompatible rollback")
	}
}

func TestJobPlanOrphanCleanupPreservesClaimEvidence(t *testing.T) {
	_, paths, _, _ := planFixture(t, JobStage{ID: "first", Command: "true"})
	for _, path := range []string{paths.status, paths.log, paths.started, paths.command} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	dir := filepath.Dir(paths.status)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanupExpiredProgramExtensions(dir, entries); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.planManifest, paths.planJournal, paths.stderr, paths.programStatus} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("claim evidence lost: %s: %v", path, err)
		}
	}
}

func TestJobPlanCollectedUnitStopReconciliation(t *testing.T) {
	for _, tc := range []struct {
		name, load, active string
		want               bool
	}{
		{"collected", "not-found", "", true},
		{"loaded", "loaded", "", false},
		{"active", "not-found", "ai-job-012345.service loaded active running", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, paths, c, _ := planFixture(t, JobStage{ID: "first", Command: "true"})
			if err := writeJobStatusText(paths.status, jobStatusUnknown); err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			script := "#!/bin/sh\ncase \"$1\" in\n stop) exit 5 ;;\n show) printf '%s\\n' '" + tc.load + "' ;;\n list-units) printf '%s\\n' '" + tc.active + "' ;;\n *) exit 88 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			r := s.jobStop(Request{JobID: c.JobID})
			if r.OK != tc.want {
				t.Fatalf("stop result %+v", r)
			}
			protected, found, err := s.planClaim(c.JobID)
			if err != nil || !found || protected.VerifiedStopped != tc.want {
				t.Fatalf("protected proof %+v %v", protected, err)
			}
		})
	}
}

func TestJobPlanTerminalIdentityAndOrdinaryIsolation(t *testing.T) {
	s, paths, c, _ := planFixture(t, JobStage{ID: "check", Command: "true"})
	if got := runFixturePlan(paths); got != 0 {
		t.Fatal(got)
	}
	jobs := filepath.Dir(paths.status)
	claims := filepath.Join(jobs, "claims")
	for _, tc := range []struct {
		id  string
		req Request
	}{
		{"8101", Request{Command: "printf ordinary; exit 7"}},
		{"8102", Request{Program: &ProgramSpec{Executable: "/bin/sh", Args: []string{"-c", "printf native-error >&2; exit 7"}}}},
	} {
		p := jobPathsFor(jobs, tc.id)
		if err := s.prepareJobFilesWithCapture(p, tc.req, 1<<20, ""); err != nil {
			t.Fatal(err)
		}
		args := []string{"--command-file", p.command, "--log-file", p.log, "--status-file", p.status, "--started-file", p.started}
		if tc.req.Program != nil {
			args = append(args, "--program", "--stderr-file", p.stderr)
		}
		if got := RunJobHelper(args); got != 7 {
			t.Fatalf("native job exit %d", got)
		}
	}
	// An unrelated damaged protected record must not be a prerequisite
	// for reading valid numeric/structured terminal evidence.
	bad := filepath.Join(claims, "unrelated-malformed.json")
	if err := os.WriteFile(bad, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"8101", "8102"} {
		r := s.jobStatus(Request{JobID: id})
		if !r.OK || r.Status != "completed" || r.ExitCode != 7 || r.JobPlan != nil {
			t.Fatalf("unrelated claim broke ordinary job %s: %+v", id, r)
		}
		if id == "8102" {
			out := s.jobOutputBounded(Request{JobID: id, JobStream: "stderr"})
			if r.ProcessStarted == nil || !*r.ProcessStarted || !out.OK || out.Output != "native-error" {
				t.Fatalf("structured evidence lost: %+v %+v", r, out)
			}
		}
		claim := jobClaim{JobID: id, Fingerprint: "fixture", State: "started", Kind: "task"}
		replay := s.resumeClaimedJob(Request{Kind: "task"}, jobs, "", claim, claim.Fingerprint)
		if !replay.OK || !replay.IdempotentReplay || replay.ExitCode != 7 {
			t.Fatalf("ordinary recovery coupled to unrelated claim: %+v", replay)
		}
	}
	if r := s.jobStatus(Request{JobID: c.JobID}); r.OK {
		t.Fatalf("plan with unreadable claim inventory certified success: %+v", r)
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	// Even losing the plan's own claim AND every auxiliary plan artifact
	// cannot make its still-numeric legacy marker an ordinary success.
	for _, path := range []string{paths.planManifest, paths.planJournal, paths.stderr, paths.programStatus, filepath.Join(claims, "plan-fixture.json")} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	for _, req := range []Request{{JobID: c.JobID}, {JobID: c.JobID, StageID: "check", Action: JobPlanStatusAction}} {
		r := s.jobStatus(req)
		if r.OK || r.Status != "unknown" || r.JobID != c.JobID || r.ExitCode != -1 {
			t.Fatalf("missing plan identity was decoded as ordinary success: %+v", r)
		}
	}
}

func TestJobPlanAdmissionAccountsMetadataPressure(t *testing.T) {
	_, jobs, claims := verifiedStopFixture(t)
	p := &JobPlan{Version: 1, Stages: []JobStage{{ID: "build", Command: "true"}, {ID: "check", Command: "true"}}}
	const capture = int64(1 << 20)
	meta := (Request{Plan: p}).planMetadataBytes()
	if meta != 2*(56+2*64) {
		t.Fatal(meta)
	}
	// Include an unresolved earlier launch with its unallocated rings and
	// receipts. Check the exact production reservation with a deterministic
	// filesystem observation rather than fill the shared Dev filesystem.
	c := jobClaim{Version: 1, JobID: "01234", Fingerprint: "fixture", State: "launching", Kind: "task", CaptureBytes: capture, CaptureStreams: 2, PlanStages: 3}
	if err := createJobClaim(filepath.Join(claims, "pressure.json"), c); err != nil {
		t.Fatal(err)
	}
	o, err := observeJobStorage(context.Background(), jobs, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := 2*(capture+jobLogHeaderSize) + planMetadataSize(3); o.growth != want {
		t.Fatalf("existing launch growth=%d want %d", o.growth, want)
	}
	want := o.growthReserve() + 2*(capture+jobLogHeaderSize) + meta
	for _, free := range []int64{want - 1, want} {
		r := persistentJobAdmissionForCapture(jobs, 64, 64, "task", capture, 2, "", func(_ string, required int64) (bool, int64, error) {
			if required != want {
				t.Fatalf("required=%d want %d", required, want)
			}
			return free >= required, free, nil
		}, meta)
		if free < want && (r == nil || r.Status != "disk_pressure" || r.ErrorCode != "resource_limit") {
			t.Fatalf("plan metadata not included in pressure result: %+v", r)
		}
		if free == want && r != nil {
			t.Fatalf("sufficient reserve rejected: %+v", r)
		}
	}
}

func TestJobPlanCleanupFailureAndIndependentContinuation(t *testing.T) {
	s, paths, c, _ := planFixture(t,
		JobStage{ID: "build", Command: "true"},
		JobStage{ID: "cleanup", Command: "printf cleanup-failed; exit 9", After: []string{"build"}},
		JobStage{ID: "dependent", Command: "printf forbidden", Requires: []string{"cleanup"}},
		JobStage{ID: "independent", Command: "printf diagnosis", After: []string{"dependent"}},
	)
	if got := runFixturePlan(paths); got != 1 {
		t.Fatal(got)
	}
	r := s.jobStatus(Request{JobID: c.JobID, Limit: 4})
	if !r.OK || r.ExitCode != 1 || r.JobPlan == nil || r.JobPlan.Aggregate != "failed" || r.JobPlan.FirstFailureID != "cleanup" || len(r.JobPlan.Stages) != 4 {
		t.Fatalf("cleanup aggregate %+v", r)
	}
	st := r.JobPlan.Stages
	if st[1].ExitCode == nil || *st[1].ExitCode != 9 || st[2].State != "blocked" || st[3].State != "succeeded" {
		t.Fatalf("cleanup receipts %+v", st)
	}
	if out := s.jobOutputBounded(Request{JobID: c.JobID, StageID: "cleanup"}); !out.OK || out.Output != "cleanup-failed" {
		t.Fatalf("cleanup diagnostics %+v", out)
	}
}

func TestJobPlanTimedOutLaunchNeverRedispatches(t *testing.T) {
	s, paths, c, p := planFixture(t, JobStage{ID: "first", Command: "printf original"})
	jobs := filepath.Dir(paths.status)
	cp := filepath.Join(jobs, "claims", "plan-fixture.json")
	req := Request{Plan: p, Kind: "task", Workspace: t.TempDir()}
	c.Fingerprint, c.State = s.jobFingerprint(req), "launching"
	if err := updateJobClaim(cp, c); err != nil {
		t.Fatal(err)
	}
	bin, count := t.TempDir(), filepath.Join(t.TempDir(), "dispatch-count")
	script := "#!/bin/sh\nprintf x >> " + shellQuote(count) + "\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	first := s.launchPreparedJobWithTimeout(req, paths, c.JobID, 60*time.Millisecond)
	if first.OK || first.Status != "unknown" || first.ErrorCode != "unknown_completion" {
		t.Fatalf("launch timeout %+v", first)
	}
	cold := &Server{cfg: s.cfg, workerUID: s.workerUID, workerGID: s.workerGID}
	for _, server := range []*Server{s, cold} {
		r := server.resumeClaimedJob(req, jobs, cp, c, server.jobFingerprint(req))
		if r.OK || r.Status != "unknown" || !r.IdempotentReplay || r.JobID != c.JobID {
			t.Fatalf("uncertain plan replay %+v", r)
		}
		b, err := os.ReadFile(count)
		if err != nil || string(b) != "x" {
			t.Fatalf("re-dispatched plan %q %v", b, err)
		}
		if _, err := os.Stat(paths.command); err != nil {
			t.Fatalf("handoff lost: %v", err)
		}
	}
	if got := runFixturePlan(paths); got != 0 {
		t.Fatal(got)
	}
	r := cold.resumeClaimedJob(req, jobs, cp, c, c.Fingerprint)
	if !r.OK || !r.IdempotentReplay || r.JobPlan == nil || r.JobPlan.Aggregate != "succeeded" || r.JobID != c.JobID {
		t.Fatalf("later terminal evidence not recovered %+v", r)
	}
	if b, _ := os.ReadFile(count); string(b) != "x" {
		t.Fatalf("re-dispatched completed plan %q", b)
	}
}
