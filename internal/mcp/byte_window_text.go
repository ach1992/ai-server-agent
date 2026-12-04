package mcp

import (
	"encoding/base64"
	"encoding/json"
	"unicode/utf8"

	"github.com/ach1992/ai-server-agent/internal/executor"
)

// A text-only raw-byte reader can consume an exact prefix of a large native
// window in the same call. Its next_offset describes only consumed bytes;
// the full structuredContent remains unchanged. This is a representation,
// not a new file limit, permission decision or repeated read.
func byteWindowTextProjection(resp executor.Response, budget int) (string, bool) {
	if !resp.OK || resp.Delivery != nil || resp.NextOffset == nil || resp.EOF == nil ||
		resp.BytesReturned <= 0 || resp.BytesReturned > *resp.NextOffset ||
		(resp.FileVersion == "" && resp.JobID == "") {
		return "", false
	}
	start := *resp.NextOffset - resp.BytesReturned
	if start < resp.RequestedOffset || (resp.JobID == "" && start != resp.RequestedOffset) {
		return "", false
	}
	var raw []byte
	switch resp.OutputEncoding {
	case "utf-8":
		if !utf8.ValidString(resp.Output) {
			return "", false
		}
	case "base64":
		var err error
		raw, err = base64.StdEncoding.DecodeString(resp.Output)
		if err != nil || int64(len(raw)) != resp.BytesReturned {
			return "", false
		}
	default:
		return "", false
	}
	if resp.OutputEncoding == "utf-8" && int64(len(resp.Output)) != resp.BytesReturned {
		return "", false
	}
	type prefixResponse struct {
		executor.Response
		TextProjection         string `json:"text_projection"`
		TextReturnedFromOffset int64  `json:"text_returned_from_offset"`
		StructuredNextOffset   int64  `json:"structured_next_offset"`
		TextRemainingBytes     int64  `json:"text_remaining_bytes"`
	}
	var best []byte
	// No representation can fit more raw bytes than its serialized budget.
	for lo, hi := 1, min(int(resp.BytesReturned), budget); lo <= hi; {
		mid := lo + (hi-lo)/2
		n := mid
		p := prefixResponse{Response: resp, TextProjection: "byte_prefix", TextReturnedFromOffset: start, StructuredNextOffset: *resp.NextOffset}
		if resp.OutputEncoding == "utf-8" {
			// Never split a codepoint into invalid text. If the caller reads
			// from the resulting byte offset, the complete byte stream matches.
			for n < len(resp.Output) && n > 0 && !utf8.RuneStart(resp.Output[n]) {
				n--
			}
			p.Output = resp.Output[:n]
		} else {
			p.Output = base64.StdEncoding.EncodeToString(raw[:n])
		}
		next := start + int64(n)
		p.NextOffset = &next
		p.BytesReturned = int64(n)
		if resp.BytesSeen == resp.BytesReturned {
			p.BytesSeen = int64(n)
		}
		p.TextRemainingBytes = resp.BytesReturned - int64(n)
		eof := *resp.EOF && p.TextRemainingBytes == 0
		p.EOF = &eof
		if p.TextRemainingBytes > 0 {
			p.Truncated = true
			p.OmittedBytes += p.TextRemainingBytes
		}
		encoded, err := json.Marshal(p)
		if err != nil {
			return "", false
		}
		if len(encoded) <= budget {
			if n > 0 {
				best = encoded
			}
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	return string(best), len(best) > 0
}
