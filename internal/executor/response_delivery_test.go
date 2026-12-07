package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResponseOverflowKeepsObservedOutcomeAndRecovery(t *testing.T) {
	raw := bytes.Repeat([]byte{0}, 800<<10)
	stdout, stderr := newBoundedOutputCollector(maxSyncOutputBytes), newBoundedOutputCollector(maxSyncOutputBytes)
	_, _ = stdout.Write(raw)
	_, _ = stderr.Write(raw)
	resp := Response{OK: true, RequestID: "req-fixture", OperationID: "op-fixture", JobID: "12345", ExitCode: 0, Status: "completed", ProcessStarted: boolPtr(true)}
	applyOutputResult(&resp, stdout.Result())
	separate := Response{JobID: "67890"}
	applyOutputResult(&separate, stderr.Result())
	resp.Stderr = programStream(separate, nil)
	original, _ := json.Marshal(resp)
	if len(original)+1 <= maxExecutorResponseBytes {
		t.Fatal("fixture no longer exceeds frame")
	}
	payload := encodeExecutorResponse(resp)
	var got Response
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatal(err)
	}
	if len(payload) > maxExecutorResponseBytes || got.OK || got.Retryable || got.Stage != "response" ||
		got.ErrorCode != "response_too_large" || got.ErrorClass != "data" || got.Delivery == nil ||
		!got.Delivery.OriginalOK || got.Delivery.OriginalStatus != "completed" ||
		got.RequestID != resp.RequestID || got.OperationID != resp.OperationID || got.JobID != resp.JobID ||
		got.Stderr == nil || got.Stderr.JobID != "67890" || got.ProcessStarted == nil || !*got.ProcessStarted ||
		got.ExitCode != 0 || got.BytesReturned != 0 || got.OmittedBytes != int64(len(raw)) || !got.Truncated ||
		got.Stderr.BytesReturned != 0 || got.Stderr.OmittedBytes != int64(len(raw)) {
		t.Fatalf("lost outcome or recovery: %+v", got)
	}
	if resp.Stderr.Output == "" || resp.Stderr.BytesReturned != int64(len(raw)) {
		t.Fatal("delivery mutated original stream")
	}
	t.Logf("frame original=%d emitted=%d, both retained stream identities and observed outcome preserved", len(original), len(payload))
}

func TestSemanticReportRetentionPreservesExactPayload(t *testing.T) {
	s := newSyncOutputTestServer(t)
	raw := `{"results":["` + strings.Repeat("report", 10000) + `"]}`
	resp := Response{OK: true, Status: "complete", Output: raw, OutputEncoding: "json", BytesSeen: int64(len(raw)), BytesReturned: int64(len(raw))}
	got := s.retainWorkerReport(context.Background(), resp)
	if !got.OK || got.JobID == "" || got.Output != raw || got.Status != "complete" || got.OutputRecoveryError != "" {
		t.Fatalf("report retention failed: ok=%t id=%s cause=%s", got.OK, got.JobID, got.OutputRecoveryError)
	}
	var recovered strings.Builder
	for offset := int64(0); ; {
		p := s.jobOutputBounded(Request{JobID: got.JobID, Offset: offset, Limit: 4096})
		if !p.OK || p.NextOffset == nil || p.EOF == nil {
			t.Fatalf("read offset %d: %+v", offset, p)
		}
		recovered.WriteString(p.Output)
		if *p.EOF {
			break
		}
		if *p.NextOffset <= offset {
			t.Fatal("no progress")
		}
		offset = *p.NextOffset
	}
	if recovered.String() != raw {
		t.Fatal("report was corrupted")
	}
	small := s.retainWorkerReport(context.Background(), Response{OK: true, OutputEncoding: "json", Output: "{}"})
	if small.JobID != "" {
		t.Fatal("small report was unnecessarily retained")
	}
}

func TestSearchReportRetentionUsesExactTextBudget(t *testing.T) {
	mockActiveUnits(t) // this fixture owns no live systemd units
	s := newSyncOutputTestServer(t)
	budget := s.cfg.EffectiveRuntime().TextFallbackBytes
	report := func(size int) Response {
		raw := `{"matches":["` + strings.Repeat("x", size-len(`{"matches":[""]}`)) + `"]}`
		return Response{OK: true, Status: "complete", OutputEncoding: "utf-8", Output: raw}
	}
	small := report(budget)
	got := s.retainSearchReport(t.Context(), small)
	if got.JobID != "" || got.Output != small.Output {
		t.Fatal("inline search was unnecessarily retained or changed")
	}
	large := report(budget + 1)
	got = s.retainSearchReport(t.Context(), large)
	if !got.OK || got.JobID == "" || got.Output != large.Output || got.OutputRecoveryError != "" {
		t.Fatalf("large search retention failed: id=%q error=%q", got.JobID, got.OutputRecoveryError)
	}
	restored := s.jobOutputBounded(Request{JobID: got.JobID, Offset: 0, Limit: len(large.Output)})
	if !restored.OK || restored.Output != large.Output || restored.EOF == nil || !*restored.EOF {
		t.Fatalf("search artifact did not preserve exact report: %+v", restored)
	}
	// The existing non-process artifact path also retains a valid report
	// from an unsuccessful native search without rewriting the outcome.
	failure := large
	failure.OK, failure.Status, failure.ExitCode = false, "partial", 2
	failure.ErrorCode = "search_engine_error"
	failureGot := s.retainSearchReport(t.Context(), failure)
	if failureGot.OK || failureGot.ExitCode != 2 || failureGot.ErrorCode != failure.ErrorCode ||
		failureGot.JobID == "" || failureGot.OutputRecoveryError != "" {
		t.Fatalf("failed search retention altered native outcome: ok=%t exit=%d id=%q recovery_error=%q", failureGot.OK, failureGot.ExitCode, failureGot.JobID, failureGot.OutputRecoveryError)
	}
	failurePage := s.jobOutputBounded(Request{JobID: failureGot.JobID, Offset: 0, Limit: len(failure.Output)})
	if !failurePage.OK || failurePage.Output != failure.Output || failurePage.EOF == nil || !*failurePage.EOF {
		t.Fatal("failed search report could not be recovered exactly")
	}
	s.syncSpoolReserveCheckTestHook = func(_ string, reserve int64) (bool, int64, error) {
		return false, 0, nil
	}
	blocked := s.retainSearchReport(t.Context(), large)
	blockedFailure := s.retainSearchReport(t.Context(), failure)
	if blockedFailure.OK || blockedFailure.ExitCode != 2 || blockedFailure.JobID != "" ||
		blockedFailure.Output != failure.Output || blockedFailure.OutputRecoveryError == "" {
		t.Fatal("storage refusal erased native error or its verified report")
	}
	ordinaryFailure := s.retainSearchReport(t.Context(), Response{Output: large.Output, Status: "helper_failed", ErrorCode: "workspace_helper_failed"})
	if ordinaryFailure.JobID != "" || ordinaryFailure.OutputRecoveryError != "" {
		t.Fatal("non-report helper failure was incorrectly retained")
	}
	if !blocked.OK || blocked.JobID != "" || blocked.Output != large.Output || blocked.OutputRecoveryError == "" {
		t.Fatal("failed retention concealed outcome or claimed a nonexistent artifact")
	}
}

func TestSemanticReportRetentionFailurePreservesEvidence(t *testing.T) {
	s := newSyncOutputTestServer(t)
	raw := `{"results":["` + strings.Repeat("report", 10000) + `"]}`
	checked := false
	s.syncSpoolReserveCheckTestHook = func(_ string, reserve int64) (bool, int64, error) {
		checked = true
		if want := requireJobStorageReserve(t, s.cfg) + int64(len(raw)); reserve != want {
			t.Fatalf("known report reserved %d; want %d", reserve, want)
		}
		return false, 12345, nil
	}
	original := Response{OK: true, Status: "complete", Output: raw, OutputEncoding: "json", BytesSeen: int64(len(raw)), BytesReturned: int64(len(raw))}
	got := s.retainWorkerReport(context.Background(), original)
	if !checked || !got.OK || got.Status != original.Status || got.Output != raw || got.JobID != "" ||
		!strings.Contains(got.OutputRecoveryError, "disk capacity is insufficient") {
		t.Fatalf("retention failure changed report or concealed cause: checked=%t status=%s ok=%t recovery_error=%q", checked, got.Status, got.OK, got.OutputRecoveryError)
	}
}

func TestResponseDeliveryFailureDoesNotAdvanceOmittedRead(t *testing.T) {
	resp := Response{OK: true, RequestedOffset: 16, NextOffset: int64Ptr(48), EOF: boolPtr(true), Output: strings.Repeat("x", 32), BytesReturned: 32, FileVersion: "v1:fixture"}
	got := responseDeliveryFailure(resp, "response_too_large", "oversized")
	if got.NextOffset == nil || *got.NextOffset != 16 || got.EOF == nil || *got.EOF || got.BytesReturned != 0 || got.Delivery == nil || !got.Delivery.OriginalOK || *resp.NextOffset != 48 || !*resp.EOF {
		t.Fatalf("undelivered bytes advanced cursor or mutated source: %+v", got)
	}
}

func TestRetainedReportArtifactStatusSurvivesRestart(t *testing.T) {
	s := newSyncOutputTestServer(t)
	for _, tc := range []struct {
		name, status, encoding string
		ok                     bool
	}{
		{"inspection", "complete", "json", true},
		{"edit-success", "complete", "utf-8", true},
		{"edit-partial", "partial", "utf-8", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Synthetic large receipts here test storage semantics; real
			// successful/partial mutations are exercised by the helper tests.
			data := `{"report":"` + strings.Repeat("fixture-data", 5000) + `"}`
			original := Response{OK: tc.ok, Status: tc.status, Output: data, OutputEncoding: tc.encoding,
				BytesSeen: int64(len(data)), BytesReturned: int64(len(data))}
			got := s.retainWorkerReport(context.Background(), original)
			if got.JobID == "" || got.OutputRecoveryError != "" || got.Output != data || got.OK != tc.ok || got.Status != tc.status {
				t.Fatalf("original report changed: status=%s err=%s", got.Status, got.OutputRecoveryError)
			}
			paths := jobPathsFor(filepath.Join(s.cfg.StateDir, "jobs"), got.JobID)
			primary, err := os.ReadFile(paths.status)
			if err != nil || string(primary) != jobStatusUnknown+"\n" {
				t.Fatalf("legacy primary invented exit: %q %v", primary, err)
			}
			extension, err := os.ReadFile(paths.programStatus)
			if err != nil || string(extension) != jobArtifactRecord+"\n" {
				t.Fatalf("missing committed artifact record: %q %v", extension, err)
			}
			// New server has no in-memory capture object or process.
			restarted := &Server{cfg: s.cfg, workerUID: s.workerUID}
			status := restarted.jobStatus(Request{JobID: got.JobID})
			if !status.OK || status.Status != "artifact_available" || status.ExitCode != -1 || status.ProcessStarted == nil || *status.ProcessStarted || status.JobID != got.JobID {
				t.Fatalf("artifact confused with execution: %+v", status)
			}
			out := restarted.jobOutputBounded(Request{JobID: got.JobID, Limit: len(data)})
			if !out.OK || out.Output != data || out.EOF == nil || !*out.EOF {
				t.Fatal("exact recovery failed after restart")
			}
			// A data artifact must not dispatch a systemd stop or invent stop evidence.
			bin := t.TempDir()
			called := filepath.Join(bin, "called")
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\ntouch \""+called+"\"\nexit 1\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			stopped := restarted.jobStop(Request{JobID: got.JobID})
			if !stopped.OK || stopped.Status != "artifact_available" || stopped.ExitCode != -1 || stopped.ProcessStarted == nil || *stopped.ProcessStarted {
				t.Fatalf("artifact stop fabricated a process result: %+v", stopped)
			}
			if _, err := os.Stat(called); !os.IsNotExist(err) {
				t.Fatalf("artifact stop dispatched systemd: %v", err)
			}
			if err := restarted.cleanupCompletedJobArtifacts(filepath.Dir(paths.status), filepath.Join(filepath.Dir(paths.status), "claims")); err != nil {
				t.Fatalf("ordinary retention rejected artifact: %v", err)
			}
		})
	}
}

func TestInspectionReportRetentionReusesBoundedCancelableAdmission(t *testing.T) {
	s := newSyncOutputTestServer(t)
	s.runs = newRunLimiterWith(2, 1)
	// Deliberately hold the real shared disk-admission lock. Two active
	// slots and their two existing bounded waiters are the whole retention
	// population; no independent queue or additional count is introduced.
	s.syncSpoolMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.syncSpoolMu.Unlock()
		}
	}()
	report := Response{OK: true, Status: "complete", OutputEncoding: "json", Output: `{"symbols":"` + strings.Repeat("s", 60000) + `"}`}
	type pending struct {
		cancel context.CancelFunc
		done   chan Response
	}
	launch := func() pending {
		ctx, cancel := context.WithCancel(t.Context())
		p := pending{cancel: cancel, done: make(chan Response, 1)}
		go func() { p.done <- s.retainInspectionReport(ctx, report) }()
		return p
	}
	waitCount := func(ch chan struct{}, count int) {
		t.Helper()
		until := time.Now().Add(time.Second)
		for len(ch) != count {
			if time.Now().After(until) {
				t.Fatalf("admission count=%d want=%d", len(ch), count)
			}
			time.Sleep(time.Millisecond)
		}
	}
	a, b := launch(), launch()
	defer a.cancel()
	defer b.cancel()
	waitCount(s.runs.worker, 2)
	c, d := launch(), launch()
	defer c.cancel()
	defer d.cancel()
	waitCount(s.runs.workerWaiters, 2)
	rejected := s.retainInspectionReport(t.Context(), report)
	if !rejected.OK || rejected.Output != report.Output || rejected.Status != report.Status || rejected.JobID != "" ||
		!strings.Contains(rejected.OutputRecoveryError, "wait_queue_full") {
		t.Fatalf("unbounded admission or reclassified report: %+v", rejected)
	}
	// Ordinary small reports require neither a slot nor disk I/O.
	small := s.retainInspectionReport(t.Context(), Response{OK: true, Status: "complete", OutputEncoding: "json", Output: "{}"})
	if !small.OK || small.JobID != "" || small.OutputRecoveryError != "" || small.Output != "{}" {
		t.Fatal("small inline report was delayed/reclassified")
	}
	// Cancel a parked request and an admitted request while storage is
	// still unavailable. Both must return before unlocking storage.
	awaitCanceled := func(p pending) {
		t.Helper()
		p.cancel()
		select {
		case got := <-p.done:
			if !got.OK || got.Output != report.Output || got.JobID != "" || !strings.Contains(got.OutputRecoveryError, "cancel") {
				t.Fatalf("cancellation lost semantic result: %s", got.OutputRecoveryError)
			}
		case <-time.After(time.Second):
			t.Fatal("canceled retention still parked on disk")
		}
	}
	awaitCanceled(c)
	awaitCanceled(a)
	s.syncSpoolMu.Unlock()
	locked = false
	for _, p := range []pending{b, d} {
		select {
		case got := <-p.done:
			if !got.OK || got.Output != report.Output || got.JobID == "" || got.OutputRecoveryError != "" {
				t.Fatalf("admitted report failed: %s", got.OutputRecoveryError)
			}
			part := s.jobOutputBounded(Request{JobID: got.JobID, Limit: len(report.Output)})
			if !part.OK || part.Output != report.Output {
				t.Fatal("admitted report not exactly recoverable")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("retention did not converge")
		}
	}
	if len(s.runs.worker) != 0 || len(s.runs.workerWaiters) != 0 {
		t.Fatal("worker admission leaked")
	}
	if !s.jobsMu.TryLock() {
		t.Fatal("job state lock leaked")
	}
	s.jobsMu.Unlock()
	if !s.syncSpoolMu.TryLock() {
		t.Fatal("storage lock leaked")
	}
	s.syncSpoolMu.Unlock()
	entries, err := os.ReadDir(filepath.Join(s.cfg.StateDir, "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	logs := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), syncSpoolMarkerSuffix) {
			t.Fatal("canceled capture leaked marker")
		}
		if strings.HasSuffix(e.Name(), ".log") {
			logs++
		}
	}
	if logs != 2 {
		t.Fatalf("unexpected retained artifacts: %d", logs)
	}
	t.Log("REPORT_RETENTION_ADMISSION_PASS active=2 waiters=2 excess_refused=true canceled=2 recovered=2 leaked=0")
}

func TestRepositoryDeliveryFailureKeepsUnconsumedCursor(t *testing.T) {
	next := "next"
	resp := Response{OK: true, Status: "partial", RepositoryScanRoot: "/work", RepositoryAfter: "before", RepositoryNextAfter: &next, Repositories: []RepositoryState{{Root: "/work/repo"}}}
	got := responseDeliveryFailure(resp, "response_too_large", "oversized")
	if got.OK || got.RepositoryNextAfter == nil || *got.RepositoryNextAfter != "before" || !got.DiscoveryTruncated || !strings.Contains(got.OperatorHint, "Do not advance") {
		t.Fatalf("lost continuation: %+v", got)
	}
	if *resp.RepositoryNextAfter != "next" {
		t.Fatal("original response mutated")
	}
}
