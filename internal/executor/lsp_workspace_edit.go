package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

// Translate native LSP text-only WorkspaceEdits to the existing versioned
// workspace mutation contract. Planning never writes source or executes
// adapter commands. Resource operations and annotated changes are not
// advertised by this client; they cannot be silently discarded.
type lspEditPosition struct {
	Line      *int `json:"line"`
	Character *int `json:"character"`
}

type lspEditRange struct {
	Start *lspEditPosition `json:"start"`
	End   *lspEditPosition `json:"end"`
}

type lspTextEdit struct {
	Range        *lspEditRange `json:"range"`
	NewText      *string       `json:"newText"`
	AnnotationID string        `json:"annotationId,omitempty"`
}

type lspWorkspaceEdit struct {
	Changes         map[string][]lspTextEdit `json:"changes"`
	DocumentChanges []struct {
		Kind         string `json:"kind"`
		TextDocument *struct {
			URI     string          `json:"uri"`
			Version json.RawMessage `json:"version"`
		} `json:"textDocument"`
		Edits []lspTextEdit `json:"edits"`
	} `json:"documentChanges"`
	ChangeAnnotations map[string]json.RawMessage `json:"changeAnnotations"`
}

func lspEditPath(workspace, uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Host != "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !filepath.IsAbs(u.Path) ||
		filepath.Clean(u.Path) != u.Path {
		return "", errors.New("unsupported native edit URI")
	}
	rel, err := filepath.Rel(workspace, u.Path)
	if err != nil {
		return "", errors.New("unsupported native edit target")
	}
	clean, err := safeWorkspaceRelativeFile(rel)
	if err != nil || clean != rel {
		return "", errors.New("native edit target outside ordinary workspace files")
	}
	return rel, nil
}

// A supplied document version must match the exact live overlay. Null is
// legal for native edits against disk. Those edits still need independent
// snapshots and a second semantic request before a plan can be returned.
func decodeLSPTextEdits(workspace string, profile lspInspectionProfile, opened map[string]int, raw json.RawMessage) (map[string][]lspTextEdit, error) {
	var edit lspWorkspaceEdit
	if json.Unmarshal(raw, &edit) != nil {
		return nil, fmt.Errorf("%w: invalid native workspace edit", errLSPInvalidResult)
	}
	if len(edit.ChangeAnnotations) != 0 {
		return nil, errors.New("native edit requires unsupported annotation handling")
	}
	// A conforming server chooses documentChanges when supported; do not
	// guess which of two populated, possibly different representations to use.
	if len(edit.Changes) != 0 && len(edit.DocumentChanges) != 0 {
		return nil, fmt.Errorf("%w: ambiguous native workspace edit", errLSPInvalidResult)
	}
	out := make(map[string][]lspTextEdit)
	add := func(uri string, edits []lspTextEdit) error {
		if edits == nil {
			return fmt.Errorf("%w: missing native text edits", errLSPInvalidResult)
		}
		path, err := lspEditPath(workspace, uri)
		if err != nil {
			return err
		}
		if profile.languageForPath(path) == "" {
			return errors.New("native edit includes unsupported source type")
		}
		if _, exists := out[path]; exists {
			return fmt.Errorf("%w: duplicate native edit target", errLSPInvalidResult)
		}
		for _, e := range edits {
			if e.Range == nil || e.Range.Start == nil || e.Range.End == nil || e.NewText == nil ||
				e.AnnotationID != "" || e.Range.Start.Line == nil || e.Range.Start.Character == nil ||
				e.Range.End.Line == nil || e.Range.End.Character == nil {
				return fmt.Errorf("%w: incomplete or annotated native text edit", errLSPInvalidResult)
			}
		}
		out[path] = edits
		return nil
	}
	for uri, edits := range edit.Changes {
		if err := add(uri, edits); err != nil {
			return nil, err
		}
	}
	for _, doc := range edit.DocumentChanges {
		if doc.Kind != "" || doc.TextDocument == nil || len(doc.TextDocument.Version) == 0 {
			return nil, errors.New("native edit includes resource operation or invalid document identity; no partial plan")
		}
		d := doc.TextDocument
		if string(d.Version) != "null" {
			var version int
			if json.Unmarshal(d.Version, &version) != nil || version <= 0 || opened[d.URI] != version {
				return nil, fmt.Errorf("%w: native edit document version does not match current overlay", errCodeTargetUnstable)
			}
		}
		if err := add(d.URI, doc.Edits); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type lspEditLine struct{ start, end int }

// LSP positions refer to UTF-16 code units, not UTF-8 bytes. Index line
// boundaries once, preserving original LF, CRLF and CR. A split surrogate
// or out-of-document endpoint is not an exact byte range for mutation.
func lspEditLines(source string) []lspEditLine {
	lines := make([]lspEditLine, 0)
	start := 0
	for i := 0; i < len(source); i++ {
		if source[i] != '\n' && source[i] != '\r' {
			continue
		}
		lines = append(lines, lspEditLine{start, i})
		if source[i] == '\r' && i+1 < len(source) && source[i+1] == '\n' {
			i++
		}
		start = i + 1
	}
	return append(lines, lspEditLine{start, len(source)})
}

func lspTextEditContent(source string, edits []lspTextEdit) (string, error) {
	if !utf8.ValidString(source) {
		return "", errors.New("invalid UTF-8 edit source")
	}
	lines := lspEditLines(source)
	// Convert only requested positions, in monotonic order per line, to
	// avoid repeated scanning of long minified/one-line source.
	type endpoint struct {
		line, char, index int
		end               bool
	}
	positions := make([]endpoint, 0, 2*len(edits))
	type span struct {
		start, end int
		text       string
	}
	spans := make([]span, len(edits))
	for i, edit := range edits {
		for j, pos := range []*lspEditPosition{edit.Range.Start, edit.Range.End} {
			line, char := *pos.Line, *pos.Character
			if line < 0 || line >= len(lines) || char < 0 {
				return "", errors.New("native text edit position outside source")
			}
			positions = append(positions, endpoint{line, char, i, j == 1})
		}
		spans[i].text = *edit.NewText
	}
	sort.Slice(positions, func(i, j int) bool {
		a, b := positions[i], positions[j]
		if a.line != b.line {
			return a.line < b.line
		}
		return a.char < b.char
	})
	currentLine, offset, units := -1, 0, 0
	for _, p := range positions {
		line := lines[p.line]
		if p.line != currentLine {
			currentLine, offset, units = p.line, line.start, 0
		}
		for units < p.char && offset < line.end {
			r, n := utf8.DecodeRuneInString(source[offset:line.end])
			offset += n
			units++
			if r > 0xffff {
				units++
			}
		}
		if units != p.char {
			return "", errors.New("native text edit position splits UTF-16 character or exceeds line")
		}
		if p.end {
			spans[p.index].end = offset
		} else {
			spans[p.index].start = offset
		}
	}
	// Stable order preserves multiple inserts at the same position. Text
	// edits are relative to one snapshot, never sequentially shifted ranges.
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var out strings.Builder
	cursor := 0
	for _, e := range spans {
		if e.start < cursor || e.end < e.start {
			return "", errors.New("overlapping or reversed native text edits")
		}
		out.WriteString(source[cursor:e.start])
		out.WriteString(e.text)
		cursor = e.end
	}
	out.WriteString(source[cursor:])
	return out.String(), nil
}

type semanticEditPlan struct {
	Status string              `json:"status"`
	Edits  []WorkspaceFileEdit `json:"edits"`
}

func (s *Server) planLSPRename(ctx context.Context, req Request, profile lspInspectionProfile, wire *lspWire, workspace, uri string, q ProjectCodeQuery, observed map[string]string) (json.RawMessage, error) {
	query := func() (map[string][]lspTextEdit, error) {
		raw, err := wire.call(ctx, "textDocument/rename", map[string]any{
			"textDocument": map[string]string{"uri": uri},
			"position":     map[string]int{"line": q.Line, "character": q.Character},
			"newName":      q.NewName,
		})
		if err != nil {
			return nil, err
		}
		if len(raw) > codeMaxResultBytes {
			return nil, errLSPResultTooLarge
		}
		return decodeLSPTextEdits(workspace, profile, wire.opened, raw)
	}
	first, err := query()
	if err != nil {
		return nil, err
	}
	// Reuse the existing application capacity, not a new rename-specific
	// limit. A plan that cannot be applied by that contract is not returned
	// as complete. Native CLI/editor alternatives remain available.
	if len(first) > maxWorkspaceBatchFiles {
		return nil, fmt.Errorf("%w: native edit exceeds workspace_apply_edits batch capacity", errCodeResultTooLarge)
	}
	paths := make([]string, 0, len(first))
	for path := range first {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	snapshots := make(map[string]Response, len(paths))
	for _, path := range paths {
		readReq := req
		readReq.Action, readReq.Path, readReq.FileVersion, readReq.Limit, readReq.Offset = "workspace_read", path, observed[path], codeMaxDocumentBytes, 0
		read := s.workerWorkspaceFile(ctx, readReq)
		if !read.OK || read.FileVersion == "" || read.EOF == nil || !*read.EOF || read.OutputEncoding != "utf-8" ||
			(readReq.FileVersion != "" && read.FileVersion != readReq.FileVersion) {
			return nil, fmt.Errorf("%w: native edit target snapshot unavailable or changed", errCodeTargetUnstable)
		}
		snapshots[path] = read
		targetURI := fileURI(filepath.Join(workspace, path))
		if _, exists := wire.opened[targetURI]; !exists {
			if err := wire.openInspectionDocument(targetURI, profile.languageForPath(path), read.Output); err != nil {
				return nil, err
			}
		}
	}
	if s.codeTargetSnapshotHook != nil {
		s.codeTargetSnapshotHook()
	}
	second, err := query()
	if err != nil {
		return nil, err
	}
	// Versions were validated on each native response; only compare the
	// canonical text ranges and edits, not optional LSP wire generations.
	a, _ := json.Marshal(first)
	b, _ := json.Marshal(second)
	if string(a) != string(b) {
		return nil, fmt.Errorf("%w: native rename changed across snapshot validation", errCodeTargetUnstable)
	}
	plan := semanticEditPlan{Status: "no_edit", Edits: make([]WorkspaceFileEdit, 0, len(paths))}
	// Account the actual encoded plan incrementally, before collecting more
	// full-file replacement content than the existing inline budget permits.
	planHeader, _ := json.Marshal(semanticEditPlan{Status: "versioned_plan", Edits: []WorkspaceFileEdit{}})
	planBytes := len(planHeader)
	for _, path := range paths {
		read := snapshots[path]
		statReq := req
		statReq.Action, statReq.Path, statReq.FileVersion, statReq.Limit, statReq.Offset = "workspace_stat", path, read.FileVersion, 0, 0
		stable := s.workerWorkspaceFile(ctx, statReq)
		if !stable.OK || stable.FileVersion != read.FileVersion {
			return nil, fmt.Errorf("%w: native edit target changed", errCodeTargetUnstable)
		}
		content, err := lspTextEditContent(read.Output, second[path])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errLSPInvalidResult, err)
		}
		if len(content) > maxFileWriteBytes {
			return nil, fmt.Errorf("%w: native edit exceeds workspace write capacity", errCodeResultTooLarge)
		}
		observed[path] = read.FileVersion
		if content != read.Output {
			plan.Status = "versioned_plan"
			edit := WorkspaceFileEdit{Path: path, FileVersion: read.FileVersion, Content: &content}
			encoded, err := json.Marshal(edit)
			if err != nil {
				return nil, err
			}
			if len(plan.Edits) != 0 {
				planBytes++
			}
			planBytes += len(encoded)
			if planBytes > codeMaxResultBytes {
				return nil, fmt.Errorf("%w: native edit plan exceeds inline semantic budget", errCodeResultTooLarge)
			}
			plan.Edits = append(plan.Edits, edit)
		}
	}
	out, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	if len(out) > codeMaxResultBytes {
		return nil, fmt.Errorf("%w: native edit plan exceeds inline semantic budget", errCodeResultTooLarge)
	}
	return out, nil
}
