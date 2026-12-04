package executor

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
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
	got := s.retainWorkerReport(resp)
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
	small := s.retainWorkerReport(Response{OK: true, OutputEncoding: "json", Output: "{}"})
	if small.JobID != "" {
		t.Fatal("small report was unnecessarily retained")
	}
}

func TestSemanticReportRetentionFailurePreservesEvidence(t *testing.T) {
	s := newSyncOutputTestServer(t)
	raw := `{"results":["` + strings.Repeat("report", 10000) + `"]}`
	checked := false
	s.syncSpoolReserveCheckTestHook = func(_ string, reserve int64) (bool, int64, error) {
		checked = true
		if want := jobAuditSafetyReserveAtStartup(s.cfg) + int64(len(raw)); reserve != want {
			t.Fatalf("known report reserved %d; want %d", reserve, want)
		}
		return false, 12345, nil
	}
	original := Response{OK: true, Status: "complete", Output: raw, OutputEncoding: "json", BytesSeen: int64(len(raw)), BytesReturned: int64(len(raw))}
	got := s.retainWorkerReport(original)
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
