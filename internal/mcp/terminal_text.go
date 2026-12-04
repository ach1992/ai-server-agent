package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"

	"github.com/ach1992/ai-server-agent/internal/executor"
)

// terminalTextProjection returns only complete ordered pane events. It never
// advances a text consumer over unseen events, and never changes the full
// structuredContent cursor. No repeated terminal action is needed to obtain
// an already returned prefix.
func terminalTextProjection(resp executor.Response, maxBytes int) (string, bool) {
	if !resp.OK || resp.Delivery != nil || resp.RequestedCursor == nil ||
		resp.SessionEpoch == "" || resp.OutputEncoding != "base64" || len(resp.TerminalEvents) == 0 {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Output)
	if err != nil || int64(len(raw)) != resp.BytesReturned {
		return "", false
	}
	ends := make([]int, len(resp.TerminalEvents))
	offset, cursor := 0, *resp.RequestedCursor
	for i, event := range resp.TerminalEvents {
		data, err := base64.StdEncoding.DecodeString(event.Data)
		if err != nil || len(data) == 0 || event.Cursor <= cursor ||
			len(data) > len(raw)-offset || !bytes.Equal(raw[offset:offset+len(data)], data) {
			return "", false
		}
		offset += len(data)
		cursor = event.Cursor
		ends[i] = offset
	}
	if offset != len(raw) || cursor != resp.NextCursor {
		return "", false
	}

	// Serialized size grows with the complete event prefix. Search for
	// the largest fitting prefix without sending partial base64 frames.
	type projection struct {
		executor.Response
		TextProjection       string `json:"text_projection"`
		StructuredNextCursor uint64 `json:"structured_next_cursor"`
		TextRemainingBytes   int64  `json:"text_remaining_bytes"`
	}
	var best []byte
	for low, high := 1, len(ends); low <= high; {
		n := low + (high-low)/2
		p := projection{Response: resp, TextProjection: "terminal_prefix", StructuredNextCursor: resp.NextCursor}
		p.TerminalEvents = resp.TerminalEvents[:n]
		p.NextCursor = p.TerminalEvents[n-1].Cursor
		p.Output = base64.StdEncoding.EncodeToString(raw[:ends[n-1]])
		p.BytesSeen, p.BytesReturned = int64(ends[n-1]), int64(ends[n-1])
		p.TextRemainingBytes = int64(len(raw) - ends[n-1])
		encoded, err := json.Marshal(p)
		if err != nil {
			return "", false
		}
		if len(encoded) <= maxBytes {
			best = encoded
			low = n + 1
		} else {
			high = n - 1
		}
	}
	return string(best), len(best) != 0
}
