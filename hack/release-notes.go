// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	table "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

const recordMarker = "assayd-release-record-v1"

func lineAt(source []byte, at int) []byte {
	start := bytes.LastIndexByte(source[:at], '\n') + 1
	line, _, _ := bytes.Cut(source[start:], []byte("\n"))
	return line
}

func parseNotes(source []byte, tag string) (string, error) {
	source = bytes.ReplaceAll(source, []byte("\r\n"), []byte("\n"))
	md := goldmark.New(goldmark.WithExtensions(extension.Table))
	doc := md.Parser().Parse(text.NewReader(source))
	// Only root children can carry release metadata. HTML blocks, examples,
	// lists and block quotes are not searched. A marker anywhere prevents
	// legacy fallback, even if hidden or malformed.
	switch bytes.Count(source, []byte(recordMarker)) {
	case 0:
		if tag != "v0.7.0" {
			return "", fmt.Errorf("missing release record for %s", tag)
		}
		return legacyTable(doc, source)
	case 1:
		for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
			block, ok := n.(*ast.FencedCodeBlock)
			if !ok || block.Info == nil || block.Lines().Len() == 0 ||
				string(lineAt(source, block.Info.Segment.Start)) != "```"+recordMarker {
				continue
			}
			// CommonMark permits unclosed blocks and longer/indented
			// closers. The producer-owned envelope does not.
			if string(lineAt(source, block.Lines().At(block.Lines().Len()-1).Stop)) == "```" {
				return "modern\n" + string(block.Lines().Value(source)), nil
			}
		}
	}
	return "", fmt.Errorf("ambiguous or malformed release record block for %s", tag)
}

var (
	chartRow = regexp.MustCompile("^\\| Chart `oci://ghcr\\.io/quinyte/charts/assayd` 0\\.7\\.0 \\| `(sha256:[0-9a-f]{64})` \\|$")
	imageRow = regexp.MustCompile("^\\| Operator image `ghcr\\.io/quinyte/assayd-operator` \\(pinned by the chart\\) \\| `(sha256:[0-9a-f]{64})` \\|$")
)

func rowText(row ast.Node, source []byte) []byte {
	if cell := row.FirstChild(); cell != nil && cell.Lines().Len() != 0 {
		return lineAt(source, cell.Lines().At(0).Start)
	}
	return nil
}

func legacyTable(doc ast.Node, source []byte) (string, error) {
	var found int
	var chart, image string
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		p, ok := n.(*ast.Paragraph)
		if !ok || !bytes.HasPrefix(p.Lines().Value(source), []byte("Verified on ")) {
			continue
		}
		t, ok := p.NextSibling().(*table.Table)
		if !ok || string(rowText(t.FirstChild(), source)) != "| Artifact | Digest |" {
			continue
		}
		found++
		for r := t.FirstChild().NextSibling(); r != nil; r = r.NextSibling() {
			line := rowText(r, source)
			if m := chartRow.FindSubmatch(line); m != nil && chart == "" {
				chart = string(m[1])
			} else if m := imageRow.FindSubmatch(line); m != nil && image == "" {
				image = string(m[1])
			} else {
				return "", fmt.Errorf("invalid v0.7.0 legacy digest table row")
			}
		}
	}
	if found != 1 || chart == "" || image == "" {
		return "", fmt.Errorf("missing or ambiguous v0.7.0 legacy digest table")
	}
	return "legacy\n" + chart + " " + image, nil
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: release-notes TAG")
		os.Exit(1)
	}
	source, err := io.ReadAll(os.Stdin)
	if err == nil {
		var payload string
		payload, err = parseNotes(source, os.Args[1])
		if err == nil {
			fmt.Print(payload)
			return
		}
	}
	fmt.Fprintln(os.Stderr, "release record:", err)
	os.Exit(1)
}
