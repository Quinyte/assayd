// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"golang.org/x/mod/semver"
)

var (
	releaseHeading          = regexp.MustCompile(`^## \[(` + version + `)\]( - [0-9]{4}-[0-9]{2}-[0-9]{2})?$`)
	missingHeadingSeparator = regexp.MustCompile(`^ {0,3}##\[`)
)

// Index the parsed inline comment continuations by their source offsets.
// Only those bytes are exempt; other RawHTML and nearby prose are not.
func inlineCommentLineEnds(p *ast.Paragraph, source []byte) map[int]int {
	ends := make(map[int]int)
	_ = ast.Walk(p, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if raw, ok := n.(*ast.RawHTML); entering && ok {
			first := raw.Segments.At(0)
			if bytes.HasPrefix(source[first.Start:first.Stop], []byte("<!--")) {
				for i := 1; i < raw.Segments.Len(); i++ {
					segment := raw.Segments.At(i)
					ends[segment.Start] = segment.Stop
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return ends
}

func previousStable(source []byte, tag string) (string, error) {
	return selectPreviousStable(source, tag, false)
}

// The preparation gate additionally requires the first release heading to be
// the requested tag. A public historical lookup must not impose that rule.
func selectPreviousStable(source []byte, tag string, requireCurrent bool) (string, error) {
	if v, ok := strings.CutPrefix(tag, "v"); !ok || !validVersion.MatchString(v) {
		return "", fmt.Errorf("CHANGELOG.md: invalid target release tag")
	}
	base, _, _ := strings.Cut(tag, "-rc.")
	doc := goldmark.DefaultParser().Parse(text.NewReader(source))
	seen := make(map[string]bool)
	var best, current string
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		// Without the separator, ##[version] is paragraph text, not a
		// heading. Reject it at the root without scanning nested examples.
		if p, ok := n.(*ast.Paragraph); ok {
			commentEnds := inlineCommentLineEnds(p, source)
			for i := range p.Lines().Len() {
				at := p.Lines().At(i).Start
				if missingHeadingSeparator.MatchString(lineAt(source, at)) && commentEnds[at] < at+len("##[") {
					return "", fmt.Errorf("CHANGELOG.md:%d: invalid release heading (missing space after ##)", lineNumber(source, at))
				}
			}
		}
		h, ok := n.(*ast.Heading)
		if !ok || h.Level != 2 {
			continue
		}
		// The repository reserves root-level H2s for release sections. Do not
		// scan examples inside code, HTML comments, or block quotes for pins.
		if h.Lines().Len() == 0 {
			return "", fmt.Errorf("CHANGELOG.md: invalid release heading (empty)")
		}
		at := h.Lines().At(0).Start
		raw := strings.TrimRight(lineAt(source, at), " \t\r")
		if raw == "## [Unreleased]" {
			continue
		}
		match := releaseHeading.FindStringSubmatch(raw)
		if match == nil {
			return "", fmt.Errorf("CHANGELOG.md:%d: invalid release heading", lineNumber(source, at))
		}
		candidate := "v" + match[1]
		if current == "" {
			current = candidate
		}
		if seen[candidate] {
			return "", fmt.Errorf("CHANGELOG.md:%d: duplicate release heading for %s", lineNumber(source, at), candidate)
		}
		seen[candidate] = true
		if semver.Prerelease(candidate) == "" && semver.Compare(candidate, base) < 0 && semver.Compare(candidate, best) > 0 {
			best = candidate
		}
	}
	if requireCurrent && current != tag {
		return "", fmt.Errorf("CHANGELOG.md: newest release heading %q does not match requested %s", current, tag)
	}
	if best == "" {
		return "", fmt.Errorf("CHANGELOG.md: no previous stable release below %s", base)
	}
	return best, nil
}
