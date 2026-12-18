// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package docanchor supplies the repository's GitHub Markdown base slugs.
package docanchor

import (
	"bytes"
	"regexp"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/util"
)

var strip = regexp.MustCompile(`[^\p{L}\p{M}\p{N}\p{Pc} -]`)

// BaseSlug returns a heading's fragment before duplicate suffix allocation.
// Only ASCII space becomes a hyphen. In particular, do not fold or collapse
// whitespace: a nonbreaking space is removed, while two spaces give two hyphens.
// As in the docs checker, Go's lowercasing does not model Greek final sigma.
func BaseSlug(text string) string {
	text = strip.ReplaceAllString(strings.ToLower(text), "")
	return strings.ReplaceAll(text, " ", "-")
}

// HeadingSlug uses rendered heading text without normalizing its whitespace.
// Text nodes resolve entities; code spans keep their content literally.
func HeadingSlug(heading *ast.Heading, source []byte) string {
	var text bytes.Buffer
	appendHeadingText(heading, source, &text)
	return BaseSlug(text.String())
}

func appendHeadingText(n ast.Node, source []byte, text *bytes.Buffer) {
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		switch c := child.(type) {
		case *ast.Text:
			text.Write(util.ResolveNumericReferences(util.ResolveEntityNames(c.Value(source))))
		case *ast.CodeSpan:
			for gc := c.FirstChild(); gc != nil; gc = gc.NextSibling() {
				if t, ok := gc.(*ast.Text); ok {
					text.Write(t.Value(source))
				}
			}
		default:
			appendHeadingText(child, source, text)
		}
	}
}
