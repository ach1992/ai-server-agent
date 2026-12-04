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
		var restored []byte
		var cursor uint64
		for cursor < 8 {
			start := cursor
			suffix := expected[int(start)*test.chunk:]
			resp := executor.Response{OK: true, Status: "running", SessionID: "terminal-fixture", SessionEpoch: "epoch-fixture", RequestedCursor: &start, NextCursor: 8, Earliest: 1, Latest: 8, Output: base64.StdEncoding.EncodeToString(suffix), OutputEncoding: "base64", BytesReturned: int64(len(suffix)), BytesSeen: int64(len(suffix)), TerminalEvents: events[int(start):]}
			result, structured, err := responseResultWithLimit(resp, test.budget)
			if err != nil || len(result.Content) != 1 {
				t.Fatalf("result: %v", err)
			}
			text := result.Content[0].(*mcpsdk.TextContent).Text
			var got executor.Response
			if err := json.Unmarshal([]byte(text), &got); err != nil {
				t.Fatalf("not consumable: %v: %.200s", err, text)
			}
			if len(text) > test.budget || got.NextCursor <= cursor || got.SessionEpoch != resp.SessionEpoch || structured.NextCursor != 8 || structured.Output != resp.Output {
				t.Fatalf("invalid continuation at cursor %d, text bytes %d", cursor, len(text))
			}
			part, err := base64.StdEncoding.DecodeString(got.Output)
			if err != nil || len(part) != int(got.BytesReturned) {
				t.Fatal("invalid output")
			}
			for _, e := range got.TerminalEvents {
				if e.Cursor <= cursor || e.Cursor > got.NextCursor || e.PaneID != "%0" {
					t.Fatal("lost event identity")
				}
			}
			restored = append(restored, part...)
			cursor = got.NextCursor
		}
		if !bytes.Equal(expected, restored) {
			t.Fatal("text-only consumer lost or duplicated data")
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
