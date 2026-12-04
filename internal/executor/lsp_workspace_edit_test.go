package executor

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func editPosition(line, character int) *lspEditPosition {
	return &lspEditPosition{Line: &line, Character: &character}
}

func nativeTextEdit(sl, sc, el, ec int, text string) lspTextEdit {
	return lspTextEdit{Range: &lspEditRange{Start: editPosition(sl, sc), End: editPosition(el, ec)}, NewText: &text}
}

func TestLSPWorkspaceEditUTF16AndStableRanges(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
		edits              []lspTextEdit
	}{
		{"utf16-crlf-and-repeated-name", "a😀Name Name\r\nlast\rnext\n", "a😀New New\r\nlast\rEND\n", []lspTextEdit{
			nativeTextEdit(0, 8, 0, 12, "New"), nativeTextEdit(2, 0, 2, 4, "END"), nativeTextEdit(0, 3, 0, 7, "New"),
		}},
		{"multiline", "abc\r\ndef\n", "aXf\n", []lspTextEdit{nativeTextEdit(0, 1, 1, 2, "X")}},
		{"same-position-inserts", "abc", "a12Xc", []lspTextEdit{nativeTextEdit(0, 1, 0, 1, "1"), nativeTextEdit(0, 1, 0, 1, "2"), nativeTextEdit(0, 1, 0, 2, "X")}},
		{"trailing-empty-line", "abc\n", "abc\nz", []lspTextEdit{nativeTextEdit(1, 0, 1, 0, "z")}},
		{"unicode-deletion", "a😀z", "az", []lspTextEdit{nativeTextEdit(0, 1, 0, 3, "")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lspTextEditContent(tc.source, tc.edits)
			if err != nil || got != tc.want {
				t.Fatalf("got %q err=%v want %q", got, err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name  string
		edits []lspTextEdit
	}{
		{"split-surrogate", []lspTextEdit{nativeTextEdit(0, 2, 0, 3, "bad")}},
		{"too-long", []lspTextEdit{nativeTextEdit(0, 0, 0, 10, "bad")}},
		{"negative", []lspTextEdit{nativeTextEdit(0, -1, 0, 1, "bad")}},
		{"outside", []lspTextEdit{nativeTextEdit(0, 0, 2, 0, "bad")}},
		{"reverse", []lspTextEdit{nativeTextEdit(0, 3, 0, 1, "bad")}},
		{"overlap", []lspTextEdit{nativeTextEdit(0, 0, 0, 3, "bad"), nativeTextEdit(0, 1, 0, 4, "bad")}},
		{"insert-after-replacement-at-same-start", []lspTextEdit{nativeTextEdit(0, 1, 0, 3, "bad"), nativeTextEdit(0, 1, 0, 1, "bad")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := lspTextEditContent("a😀z\n", tc.edits); err == nil {
				t.Fatalf("invalid ranges accepted: %q", got)
			}
		})
	}
}

func TestLSPWorkspaceEditNativeVersionsAndTargets(t *testing.T) {
	ws := "/workspace"
	uri := "file:///workspace/src/lib.rs"
	edits := []lspTextEdit{nativeTextEdit(0, 0, 0, 1, "x")}
	text, _ := json.Marshal(edits)
	change := func(u, v string) string {
		return fmt.Sprintf("{\"textDocument\":{\"uri\":%q,\"version\":%s},\"edits\":%s}", u, v, text)
	}
	docs := func(items ...string) json.RawMessage {
		out, _ := json.Marshal(map[string]any{"documentChanges": json.RawMessage("[" + strings.Join(items, ",") + "]")})
		return out
	}
	decode := func(raw json.RawMessage) (map[string][]lspTextEdit, error) {
		return decodeLSPTextEdits(ws, rustLSPSelectionProfile, map[string]int{uri: 7}, raw)
	}
	for _, raw := range []json.RawMessage{
		docs(change(uri, "7")),
		docs(change(uri, "null")),
		json.RawMessage(fmt.Sprintf("{\"changes\":{%q:%s}}", uri, text)),
	} {
		got, err := decode(raw)
		if err != nil || len(got["src/lib.rs"]) != 1 {
			t.Fatalf("valid native edit rejected %s: %v %+v", raw, err, got)
		}
	}
	if _, err := decode(docs(change(uri, "6"))); !errors.Is(err, errCodeTargetUnstable) {
		t.Fatalf("stale generation accepted: %v", err)
	}
	if _, err := decode(docs(change("file:///workspace/src/other.rs", "7"))); !errors.Is(err, errCodeTargetUnstable) {
		t.Fatalf("version for unopened source accepted: %v", err)
	}
	for _, raw := range []json.RawMessage{
		docs(change("file:///outside.rs", "null")),
		docs(change("file://host/workspace/src/lib.rs", "null")),
		docs(change(uri+"?x=1", "null")),
		docs(change("file:///workspace/.git/lib.rs", "null")),
		docs(change("file:///workspace/src/../lib.rs", "null")),
		docs(change(uri, "7"), change(uri, "7")),
		docs(change(uri, "7"), "{\"kind\":\"rename\",\"oldUri\":\"file:///workspace/a.rs\",\"newUri\":\"file:///workspace/b.rs\"}"),
		json.RawMessage(fmt.Sprintf("{\"changes\":{%q:[{\"newText\":\"x\"}]}}", uri)),
		json.RawMessage(fmt.Sprintf("{\"changes\":{%q:null}}", uri)),
		json.RawMessage(fmt.Sprintf("{\"changes\":{%q:[{\"range\":{\"start\":{\"line\":0},\"end\":{\"line\":0,\"character\":1}},\"newText\":\"x\"}]}}", uri)),
		json.RawMessage(fmt.Sprintf("{\"changes\":{%q:%s},\"documentChanges\":[%s]}", uri, text, change(uri, "7"))),
	} {
		if _, err := decode(raw); err == nil {
			t.Fatalf("invalid native edit accepted: %s", raw)
		}
	}
	empty, err := decode(json.RawMessage("null"))
	if err != nil || len(empty) != 0 {
		t.Fatalf("null is not an explicit no-edit: %+v %v", empty, err)
	}
}
