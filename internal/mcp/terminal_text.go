package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Only omit duplicate data after proving every event byte agrees with the
// native aggregate and that the delivered cursor matches the final event.
func terminalEventWindow(resp executor.Response) ([]byte, []int, bool) {
	if !resp.OK || resp.Delivery != nil || resp.RequestedCursor == nil ||
		resp.SessionEpoch == "" || resp.OutputEncoding != "base64" || len(resp.TerminalEvents) == 0 {
		return nil, nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(resp.Output)
	if err != nil || int64(len(raw)) != resp.BytesReturned {
		return nil, nil, false
	}
	ends := make([]int, len(resp.TerminalEvents))
	offset, cursor := 0, *resp.RequestedCursor
	for i, event := range resp.TerminalEvents {
		data, err := base64.StdEncoding.DecodeString(event.Data)
		if err != nil || len(data) == 0 || event.Cursor <= cursor ||
			len(data) > len(raw)-offset || !bytes.Equal(raw[offset:offset+len(data)], data) {
			return nil, nil, false
		}
		offset += len(data)
		cursor = event.Cursor
		ends[i] = offset
	}
	if offset != len(raw) || cursor != resp.NextCursor {
		return nil, nil, false
	}

	return raw, ends, true
}

// terminalTextProjection returns only complete ordered pane events. It never
// advances a text consumer over unseen events, and never changes the full
// structuredContent cursor.
func terminalTextProjection(resp executor.Response, maxBytes int) (string, bool) {
	raw, ends, ok := terminalEventWindow(resp)
	if !ok {
		return "", false
	}
	return terminalTextPrefix(resp, maxBytes, raw, ends, true)
}

// This option is solely an Agent-side delivery projection of the native
// result. No Executor protocol, lease, event storage, or default is changed.
func terminalEventsOnlyResult(resp executor.Response, maxBytes int) (*mcpsdk.CallToolResult, executor.Response, error) {
	raw, ends, ok := terminalEventWindow(resp)
	if !ok {
		// Preserve legacy/unknown/malformed native data and failure evidence.
		// Empty successful reads have nothing redundant to remove.
		if resp.OK && resp.Delivery == nil && (resp.Output != "" || resp.BytesReturned != 0 || len(resp.TerminalEvents) != 0) {
			resp.OperatorHint = strings.TrimSpace(resp.OperatorHint + " events_only not applied: native event window could not be verified against aggregate output; original data retained.")
		}
		return responseResultWithLimit(resp, maxBytes)
	}
	resp.Output = ""
	encoded, err := json.Marshal(resp)
	if err != nil {
		return nil, executor.Response{}, err
	}
	if len(encoded) <= maxBytes {
		return executorTextResult(string(encoded), resp), resp, nil
	}
	if prefix, ok := terminalTextPrefix(resp, maxBytes, raw, ends, false); ok {
		return executorTextResult(prefix, resp), resp, nil
	}
	return executorTextResult(diagnosticTextFallback(resp, maxBytes), resp), resp, nil
}

func terminalTextPrefix(resp executor.Response, maxBytes int, raw []byte, ends []int, includeAggregate bool) (string, bool) {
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
		if includeAggregate {
			p.Output = base64.StdEncoding.EncodeToString(raw[:ends[n-1]])
		}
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
