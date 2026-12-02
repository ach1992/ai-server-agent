//go:build ignore

// Verify ordinary Go comment-only edits with the native lexical scanner.
// Explicitly run this file outside the module; it has no external dependencies.
package main

import (
	"bytes"
	"fmt"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"unicode/utf8"
)

type lexeme struct {
	kind token.Token
	text string
}

func ordinaryComment(text string) bool {
	// Block comments and directive-like line comments require normal scope.
	// In particular, build constraints, line directives, generated-source
	// markers, go: directives and cgo declarations are not prose.
	if text == "//" {
		return true
	}
	if !strings.HasPrefix(text, "// ") && !strings.HasPrefix(text, "//\t") {
		return false
	}
	body := strings.TrimSpace(text[2:])
	for _, prefix := range []string{"+build", "go:", "line ", "line\t", "#cgo", "Code generated", "export ", "extern ", "nolint", "lint:"} {
		if strings.HasPrefix(body, prefix) {
			return false
		}
	}
	return true
}

func tokens(src []byte) ([]lexeme, bool) {
	if !utf8.Valid(src) {
		return nil, false
	}
	file := token.NewFileSet().AddFile("source.go", -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)
	var result []lexeme
	for {
		_, kind, text := s.Scan()
		if kind == token.EOF {
			return result, s.ErrorCount == 0
		}
		if kind == token.COMMENT {
			if !ordinaryComment(text) {
				return nil, false
			}
			continue
		}
		// cgo consumes comments as source and compiler configuration.
		if kind == token.STRING && (text == "\"C\"" || text == "`C`") {
			return nil, false
		}
		// Preserve inserted semicolons, raw strings, and every other
		// non-comment token. No parser or ad-hoc regex strips strings.
		result = append(result, lexeme{kind, text})
	}
}

func main() {
	if len(os.Args) < 4 {
		os.Exit(2)
	}
	for _, path := range os.Args[3:] {
		old, err := exec.Command("git", "show", os.Args[1]+":"+path).Output()
		if err != nil {
			continue
		}
		new, err := exec.Command("git", "show", os.Args[2]+":"+path).Output()
		if err != nil {
			continue
		}
		a, validA := tokens(old)
		b, validB := tokens(new)
		if validA && validB && reflect.DeepEqual(a, b) {
			// Keep the existing formatting/syntax contract without running
			// product tests. If local gofmt cannot prove it, use normal CI.
			cmd := exec.Command("gofmt")
			cmd.Stdin = bytes.NewReader(new)
			formatted, err := cmd.Output()
			if err == nil && bytes.Equal(formatted, new) {
				fmt.Println(path)
			}
		}
	}
}
