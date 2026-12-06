package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestByteWindowTextProjectionPreservesConsumedBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		raw      []byte
		encoding string
		start    int64
		job      bool
	}{
		{"unicode", []byte(strings.Repeat("A€😀", 15000)), "utf-8", 0, false},
		{"escaped", bytes.Repeat([]byte{0, '<', '"', '\n'}, 20000), "utf-8", 0, false},
		{"binary", bytes.Repeat([]byte{0xff, 0, 1, 2}, 20000), "base64", 27, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, budget := range []int{4096, 32768} {
				var consumed []byte
				requested := int64(0)
				pos := tc.start
				calls := 0
				for pos < tc.start+int64(len(tc.raw)) {
					end := tc.start + int64(len(tc.raw))
					remaining := tc.raw[pos-tc.start:]
					eof := true
					resp := executor.Response{OK: true, Status: "read", FileVersion: "v1:fixture", OutputEncoding: tc.encoding,
						Output: string(remaining), RequestedOffset: requested, NextOffset: &end, EOF: &eof, BytesReturned: int64(len(remaining)), BytesSeen: int64(len(remaining))}
					if tc.job {
						resp.FileVersion = ""
						resp.JobID = "1234"
						resp.JobStream = "stderr"
						resp.AvailableFromOffset = tc.start
						resp.CurrentEnd = end
						resp.RetentionTruncated = requested < tc.start
					}
					if tc.encoding == "base64" {
						resp.Output = base64.StdEncoding.EncodeToString(remaining)
					}
					result, structured, err := responseResultWithProjection(resp, budget, true)
					if err != nil || result.IsError || len(result.Content) != 1 {
						t.Fatalf("result: %v", err)
					}
					text := result.Content[0].(*mcpsdk.TextContent).Text
					var got executor.Response
					if len(text) > budget || json.Unmarshal([]byte(text), &got) != nil || got.NextOffset == nil || got.EOF == nil ||
						*got.NextOffset <= pos || *got.NextOffset > end || structured.Output != resp.Output || *structured.NextOffset != end ||
						got.JobID != resp.JobID || got.JobStream != resp.JobStream || got.FileVersion != resp.FileVersion || got.RetentionTruncated != resp.RetentionTruncated {
						t.Fatalf("bad text window budget=%d pos=%d len=%d", budget, pos, len(text))
					}
					raw := []byte(got.Output)
					if got.OutputEncoding == "base64" {
						raw, err = base64.StdEncoding.DecodeString(got.Output)
						if err != nil {
							t.Fatal(err)
						}
					}
					if int64(len(raw)) != *got.NextOffset-pos || got.BytesReturned != int64(len(raw)) || *got.EOF != (*got.NextOffset == end) {
						t.Fatal("wrong consumed offset/EOF")
					}
					consumed = append(consumed, raw...)
					pos = *got.NextOffset
					requested = pos
					calls++
				}
				if !bytes.Equal(consumed, tc.raw) {
					t.Fatal("lost/duplicated bytes")
				}
				t.Logf("budget=%d bytes=%d reads=%d exact", budget, len(consumed), calls)
			}
		})
	}
}

func TestJobPlanTextWindowPreservesStageIdentity(t *testing.T) {
	raw := bytes.Repeat([]byte{0xff, 0, 0x1b, '\n'}, 5000)
	const start = int64(127)
	stageStart := start
	end, eof, code, began := start+int64(len(raw)), true, 9, true
	receipt := &executor.JobStageReceipt{ID: "cleanup", State: "failed", Reason: "child_exit",
		ExitCode: &code, ProcessStarted: &began, StderrStart: &stageStart, StderrEnd: &end}
	var all []byte
	for offset := int64(0); ; {
		pos := max(offset, start)
		rest := raw[pos-start:]
		resp := executor.Response{OK: true, JobID: "012345", JobStream: "stderr", JobStage: receipt,
			RequestedOffset: offset, StageEffectiveOffset: &pos, AvailableFromOffset: start, CurrentEnd: end,
			NextOffset: &end, EOF: &eof, BytesReturned: int64(len(rest)), Output: base64.StdEncoding.EncodeToString(rest), OutputEncoding: "base64"}
		result, structured, err := responseResultWithProjection(resp, 4096, true)
		if err != nil {
			t.Fatal(err)
		}
		var got executor.Response
		txt := result.Content[0].(*mcpsdk.TextContent).Text
		if len(txt) > 4096 || json.Unmarshal([]byte(txt), &got) != nil || got.JobID != resp.JobID || got.JobStream != "stderr" || got.JobStage == nil || got.JobStage.ID != "cleanup" || got.JobStage.ExitCode == nil || *got.JobStage.ExitCode != 9 || got.StageEffectiveOffset == nil || *got.StageEffectiveOffset != pos || got.NextOffset == nil || got.EOF == nil || *structured.NextOffset != end {
			t.Fatalf("lost stage/window identity: %s", txt)
		}
		chunk, err := base64.StdEncoding.DecodeString(got.Output)
		if err != nil || len(chunk) == 0 || *got.NextOffset != pos+int64(len(chunk)) {
			t.Fatal("incorrect consumed bytes")
		}
		all = append(all, chunk...)
		if *got.EOF {
			break
		}
		offset = *got.NextOffset
	}
	if !bytes.Equal(raw, all) {
		t.Fatal("lost or duplicated stage bytes")
	}
}

func TestJobPlanDiagnosticFallbackPreservesNativeResult(t *testing.T) {
	code, started, next, eof := -1, true, int64(50000), false
	r := executor.Response{OK: true, JobID: "012345", JobStream: "stderr", JobStage: &executor.JobStageReceipt{ID: "cleanup", State: "failed", Reason: "child_signal", ExitCode: &code, ProcessStarted: &started, Signal: 15},
		Output: strings.Repeat("x", 50000), OutputEncoding: "utf-8", BytesReturned: 50000, NextOffset: &next, EOF: &eof}
	got := diagnosticTextFallback(r, 4096)
	for _, want := range []string{`job_id="012345"`, `stage_id="cleanup"`, `stage_state="failed"`, "stage_exit_code=-1", "stage_process_started=true", "stage_signal=15", "requested_offset=0", "next_offset=50000"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if len(got) > 4096 {
		t.Fatal("fallback exceeds budget")
	}
}
