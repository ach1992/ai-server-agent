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

func TestTerminalTextProjectionUsesConsumedCursor(t *testing.T) {
	for _, test := range []struct{ budget, chunk int }{{4096, 960}, {32768, 4096}} {
		var expected []byte
		var events []executor.TerminalOutputEvent
		for i := 0; i < 8; i++ {
			raw := bytes.Repeat([]byte{byte(i), 0xff, 0, 0x1b}, test.chunk/4)
			expected = append(expected, raw...)
			events = append(events, executor.TerminalOutputEvent{Cursor: uint64(i + 1), PaneID: "%0", Data: base64.StdEncoding.EncodeToString(raw)})
		}
		var calls, payload [2]int
		for mode, eventsOnly := range []bool{false, true} {
			var restored []byte
			var cursor uint64
			for cursor < 8 {
				start := cursor
				suffix := expected[int(start)*test.chunk:]
				resp := executor.Response{OK: true, Status: "running", SessionID: "terminal-fixture", SessionEpoch: "epoch-fixture", RequestedCursor: &start, NextCursor: 8, Earliest: 1, Latest: 8, Output: base64.StdEncoding.EncodeToString(suffix), OutputEncoding: "base64", BytesReturned: int64(len(suffix)), BytesSeen: int64(len(suffix)), TerminalEvents: events[int(start):]}
				var result *mcpsdk.CallToolResult
				var structured executor.Response
				var err error
				if eventsOnly {
					result, structured, err = terminalEventsOnlyResult(resp, test.budget)
				} else {
					result, structured, err = responseResultWithLimit(resp, test.budget)
				}
				if err != nil || len(result.Content) != 1 {
					t.Fatalf("result: %v", err)
				}
				text := result.Content[0].(*mcpsdk.TextContent).Text
				var got executor.Response
				if err := json.Unmarshal([]byte(text), &got); err != nil {
					t.Fatalf("not consumable: %v: %.200s", err, text)
				}
				if len(text) > test.budget || got.NextCursor <= cursor || got.SessionEpoch != resp.SessionEpoch ||
					structured.NextCursor != 8 || len(structured.TerminalEvents) != len(resp.TerminalEvents) ||
					structured.BytesReturned != resp.BytesReturned {
					t.Fatalf("invalid continuation at cursor %d, text bytes %d", cursor, len(text))
				}
				var part []byte
				for _, e := range got.TerminalEvents {
					if e.Cursor != cursor+1 || e.Cursor > got.NextCursor || e.PaneID != "%0" {
						t.Fatal("lost event identity or order")
					}
					raw, err := base64.StdEncoding.DecodeString(e.Data)
					if err != nil {
						t.Fatal(err)
					}
					part = append(part, raw...)
					cursor = e.Cursor
				}
				if cursor != got.NextCursor || len(part) != int(got.BytesReturned) {
					t.Fatal("invalid event byte count or delivered cursor")
				}
				if eventsOnly {
					if got.Output != "" || structured.Output != "" {
						t.Fatal("compact result repeated aggregate data")
					}
				} else {
					aggregate, err := base64.StdEncoding.DecodeString(got.Output)
					if err != nil || !bytes.Equal(aggregate, part) || structured.Output != resp.Output {
						t.Fatal("legacy aggregate changed")
					}
				}
				restored = append(restored, part...)
				calls[mode]++
				payload[mode] += len(text)
			}
			if !bytes.Equal(expected, restored) {
				t.Fatal("text-only consumer lost or duplicated data")
			}
		}
		t.Logf("raw=%d budget=%d default_calls=%d default_text_bytes=%d events_only_calls=%d events_only_text_bytes=%d", len(expected), test.budget, calls[0], payload[0], calls[1], payload[1])
		if calls[1] >= calls[0] || payload[1] >= payload[0] {
			t.Fatal("representative compact projection did not improve delivery")
		}
	}
}

func TestLargeStderrFallbackKeepsStream(t *testing.T) {
	next := int64(48000)
	resp := executor.Response{OK: true, JobID: "12345", JobStream: "stderr", Output: strings.Repeat("diagnostic", 4800), OutputEncoding: "utf-8", NextOffset: &next}
	result, _, err := responseResultWithLimit(resp, 4096)
	if err != nil {
		t.Fatal(err)
	}
	text := result.Content[0].(*mcpsdk.TextContent).Text
	if !strings.Contains(text, `job_stream="stderr"`) || !strings.Contains(text, "requested_offset=0") {
		t.Fatalf("stderr recovery identity missing: %s", text)
	}
}

func TestTerminalEventsOnlyPreservesUnverifiedNativeOutput(t *testing.T) {
	cursor := uint64(0)
	for _, tc := range []struct {
		name   string
		mutate func(*executor.Response)
	}{
		{"missing events", func(r *executor.Response) { r.TerminalEvents = nil }},
		{"mismatched bytes", func(r *executor.Response) { r.TerminalEvents[0].Data = "YmFk" }},
		{"invalid encoding", func(r *executor.Response) { r.TerminalEvents[0].Data = "!" }},
		{"wrong cursor", func(r *executor.Response) { r.NextCursor = 3 }},
		{"failure", func(r *executor.Response) { r.OK = false; r.ErrorCode = "native_failure" }},
		{"incomplete", func(r *executor.Response) { r.Delivery = &executor.ResponseDelivery{OriginalOK: true} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := executor.Response{OK: true, Status: "running", SessionID: "terminal-fixture", SessionEpoch: "epoch-fixture", RequestedCursor: &cursor, NextCursor: 1, Output: "YWJj", OutputEncoding: "base64", BytesReturned: 3, BytesSeen: 3,
				OperatorHint: "native hint", TerminalEvents: []executor.TerminalOutputEvent{{Cursor: 1, PaneID: "%0", Data: "YWJj"}}}
			tc.mutate(&resp)
			result, got, err := terminalEventsOnlyResult(resp, 4096)
			if err != nil || got.Output != resp.Output || got.NextCursor != resp.NextCursor || got.OK != resp.OK || got.ErrorCode != resp.ErrorCode || len(got.TerminalEvents) != len(resp.TerminalEvents) || result.IsError == got.OK {
				t.Fatalf("native outcome changed: %+v %v", got, err)
			}
			if !strings.Contains(got.OperatorHint, "native hint") || (resp.OK && resp.Delivery == nil && !strings.Contains(got.OperatorHint, "events_only not applied")) {
				t.Fatalf("native/fallback diagnostic missing: %+v", got)
			}
		})
	}
}
