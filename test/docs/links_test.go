// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

// githubSlugger implements GitHub's heading anchor algorithm.
//
// The algorithm: lowercase with strings.ToLower, remove characters not in
// \p{L}, \p{M}, \p{N}, \p{Pc}, space, or hyphen-minus, replace spaces with -,
// append -N for duplicates where N is allocated against all previous slugs.
//
// Known residue: Greek final sigma (ς vs σ) is not modeled; github-slugger uses
// a library that handles it specially. The repo has no Greek headings.
type githubSlugger struct {
	seen  map[string]bool
	strip *regexp.Regexp
}

func newGithubSlugger() *githubSlugger {
	return &githubSlugger{
		seen:  make(map[string]bool),
		strip: regexp.MustCompile(`[^\p{L}\p{M}\p{N}\p{Pc} -]`),
	}
}

func (s *githubSlugger) slug(text string) string {
	text = strings.ToLower(text)
	text = s.strip.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, " ", "-")
	base := text
	if s.seen[text] {
		for n := 1; ; n++ {
			candidate := fmt.Sprintf("%s-%d", base, n)
			if !s.seen[candidate] {
				text = candidate
				break
			}
		}
	}
	s.seen[text] = true
	return text
}

// linkInfo holds a parsed link destination and fragment.
type linkInfo struct {
	dest     string
	fragment string
	external bool
}

// fileInventory holds the files and content to check.
type fileInventory struct {
	files   map[string][]byte // path → content (Markdown files to scan)
	targets map[string]bool   // all valid target paths (files and dirs)
}

// extractAnchors returns all anchors in Markdown content: heading slugs and
// explicit HTML id/name attributes.
func extractAnchors(source []byte) map[string]bool {
	md := goldmark.New(goldmark.WithExtensions(extension.GFM))
	doc := md.Parser().Parse(text.NewReader(source))
	anchors := make(map[string]bool)
	slugger := newGithubSlugger()

	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Heading:
			var buf bytes.Buffer
			extractHeadingText(node, source, &buf)
			anchors[slugger.slug(buf.String())] = true
		case *ast.RawHTML:
			extractHTMLAnchors(node.Segments.Value(source), anchors)
		case *ast.HTMLBlock:
			var buf bytes.Buffer
			for i := 0; i < node.Lines().Len(); i++ {
				seg := node.Lines().At(i)
				buf.Write(seg.Value(source))
			}
			extractHTMLAnchors(buf.Bytes(), anchors)
		}
		return ast.WalkContinue, nil
	})
	return anchors
}

// extractHeadingText builds heading text: entities resolved in Text nodes,
// code span content taken literally (so `&amp;` slugs to "amp", not empty).
func extractHeadingText(n ast.Node, source []byte, buf *bytes.Buffer) {
	for child := n.FirstChild(); child != nil; child = child.NextSibling() {
		switch c := child.(type) {
		case *ast.Text:
			buf.Write(util.ResolveNumericReferences(util.ResolveEntityNames(c.Value(source))))
		case *ast.CodeSpan:
			for gc := c.FirstChild(); gc != nil; gc = gc.NextSibling() {
				if t, ok := gc.(*ast.Text); ok {
					buf.Write(t.Value(source))
				}
			}
		default:
			extractHeadingText(child, source, buf)
		}
	}
}

// extractHTMLAnchors extracts id (any element) and name (<a> only) from HTML.
func extractHTMLAnchors(content []byte, anchors map[string]bool) {
	tok := html.NewTokenizer(bytes.NewReader(content))
	for {
		tt := tok.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken {
			tagName, hasMore := tok.TagName()
			isAnchor := string(tagName) == "a"
			for hasMore {
				var k, v []byte
				k, v, hasMore = tok.TagAttr()
				key := string(k)
				if key == "id" || (key == "name" && isAnchor) {
					anchors[string(v)] = true
				}
			}
		}
	}
}

// extractLinks returns all links in Markdown: ast.Link, ast.AutoLink, and
// raw HTML <a href="..."> destinations.
func extractLinks(source []byte) []linkInfo {
	md := goldmark.New(goldmark.WithExtensions(extension.GFM))
	doc := md.Parser().Parse(text.NewReader(source))
	var links []linkInfo

	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node := n.(type) {
		case *ast.Link:
			links = append(links, parseLink(node.Destination))
		case *ast.AutoLink:
			if node.AutoLinkType != ast.AutoLinkEmail {
				links = append(links, parseLink(node.URL(source)))
			}
		case *ast.RawHTML:
			links = append(links, extractHTMLLinks(node.Segments.Value(source))...)
		case *ast.HTMLBlock:
			var buf bytes.Buffer
			for i := 0; i < node.Lines().Len(); i++ {
				seg := node.Lines().At(i)
				buf.Write(seg.Value(source))
			}
			links = append(links, extractHTMLLinks(buf.Bytes())...)
		}
		return ast.WalkContinue, nil
	})
	return links
}

// extractHTMLLinks extracts href from <a> tags in raw HTML.
func extractHTMLLinks(content []byte) []linkInfo {
	var links []linkInfo
	tok := html.NewTokenizer(bytes.NewReader(content))
	for {
		tt := tok.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt == html.StartTagToken || tt == html.SelfClosingTagToken {
			tagName, hasMore := tok.TagName()
			if string(tagName) != "a" {
				continue
			}
			for hasMore {
				var k, v []byte
				k, v, hasMore = tok.TagAttr()
				if string(k) == "href" {
					links = append(links, parseLink(v))
				}
			}
		}
	}
	return links
}

// parseLink normalizes a destination (backslash escapes, entities) and parses it.
func parseLink(dest []byte) linkInfo {
	dest = util.UnescapePunctuations(dest)
	dest = util.ResolveNumericReferences(util.ResolveEntityNames(dest))
	destStr := string(dest)
	u, err := url.Parse(destStr)
	if err != nil {
		if idx := strings.Index(destStr, "#"); idx >= 0 {
			return linkInfo{dest: destStr[:idx], fragment: destStr[idx+1:]}
		}
		return linkInfo{dest: destStr}
	}
	if u.Scheme != "" || u.Host != "" {
		return linkInfo{dest: destStr, fragment: u.Fragment, external: true}
	}
	return linkInfo{dest: u.Path, fragment: u.Fragment}
}

// resolveLink resolves a destination relative to sourceFile and the repo root.
// Returns (resolved path, escapes root, is local path to check).
func resolveLink(sourceFile, dest string) (string, bool, bool) {
	if dest == "" {
		return "", false, false
	}
	var resolved string
	if strings.HasPrefix(dest, "/") {
		resolved = dest[1:]
		if resolved == "" {
			resolved = "."
		}
		// Skip GitHub URLs like /Org/Repo/pull/123.
		parts := strings.SplitN(resolved, "/", 3)
		if len(parts) == 3 {
			switch strings.SplitN(parts[2], "/", 2)[0] {
			case "pull", "issues", "commit", "compare", "releases", "blob", "tree", "milestone":
				return "", false, false
			}
		}
	} else {
		resolved = filepath.Join(filepath.Dir(sourceFile), dest)
	}
	resolved = filepath.Clean(resolved)
	if resolved == ".." || strings.HasPrefix(resolved, "../") {
		return resolved, true, true
	}
	return resolved, false, true
}

// frozenAllowlist holds allowed broken links in frozen designs 03 and 16.
var frozenAllowlist = map[string]map[string]string{}

// checkResult holds check results.
type checkResult struct {
	broken       []string
	linkCount    int
	checkedCount int // every local link checked, same-page included
	crossFile    int // local links that name another file
}

// checkLinks checks all links in an inventory.
func checkLinks(inv fileInventory, allowlist map[string]map[string]string) checkResult {
	var result checkResult
	anchorCache := make(map[string]map[string]bool)

	for f, source := range inv.files {
		links := extractLinks(source)
		for _, link := range links {
			result.linkCount++
			if link.external {
				continue
			}
			// Same-page fragment: check against this file's anchors.
			if link.dest == "" && link.fragment != "" {
				result.checkedCount++
				anchors, ok := anchorCache[f]
				if !ok {
					anchors = extractAnchors(source)
					anchorCache[f] = anchors
				}
				if !anchors[link.fragment] {
					result.broken = append(result.broken, f+": #"+link.fragment+" → fragment not found")
				}
				continue
			}
			resolved, escape, valid := resolveLink(f, link.dest)
			if !valid {
				continue
			}
			result.checkedCount++
			result.crossFile++
			fullLink := link.dest
			if link.fragment != "" {
				fullLink += "#" + link.fragment
			}
			if al, ok := allowlist[f]; ok {
				if _, ok := al[fullLink]; ok {
					continue
				}
			}
			if escape {
				result.broken = append(result.broken, f+": "+fullLink+" → escapes repo root")
				continue
			}
			if resolved != "." && !inv.targets[resolved] {
				result.broken = append(result.broken, f+": "+fullLink+" → target not found: "+resolved)
				continue
			}
			if link.fragment != "" && strings.HasSuffix(resolved, ".md") {
				anchors, ok := anchorCache[resolved]
				if !ok {
					targetSource, exists := inv.files[resolved]
					if !exists {
						if data, err := os.ReadFile(filepath.Join(repoRoot, resolved)); err == nil {
							targetSource = data
						}
					}
					if targetSource != nil {
						anchors = extractAnchors(targetSource)
						anchorCache[resolved] = anchors
					}
				}
				if anchors != nil && !anchors[link.fragment] {
					result.broken = append(result.broken, f+": "+fullLink+" → fragment #"+link.fragment+" not found in "+resolved)
				}
			}
		}
	}
	return result
}

// TestEveryCrossFileLinkLands checks every link in tracked Markdown files.
func TestEveryCrossFileLinkLands(t *testing.T) {
	out, err := gitLsFilesZ(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	inv := fileInventory{files: make(map[string][]byte), targets: make(map[string]bool)}
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" {
			continue
		}
		inv.targets[rel] = true
		for d := filepath.Dir(rel); d != "." && d != "/"; d = filepath.Dir(d) {
			inv.targets[d] = true
		}
		if !strings.HasSuffix(rel, ".md") {
			continue
		}
		if strings.HasPrefix(rel, ".claude/") || strings.HasPrefix(rel, "vendor/") ||
			strings.HasPrefix(rel, "testdata/") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		inv.files[rel] = data
	}
	if len(inv.files) < 20 {
		t.Fatalf("only %d Markdown files; scan is broken", len(inv.files))
	}
	result := checkLinks(inv, frozenAllowlist)
	// Floors catch a checker that silently stops extracting a kind of link.
	// Same-page fragments are counted apart from cross-file links, so losing
	// the cross-file path cannot hide behind hundreds of same-page links.
	const minParsed, minCrossFile = 100, 30
	if result.linkCount < minParsed {
		t.Errorf("only %d links parsed; expected ≥%d", result.linkCount, minParsed)
	}
	if result.crossFile < minCrossFile {
		t.Errorf("only %d cross-file links checked; expected ≥%d", result.crossFile, minCrossFile)
	}
	if len(result.broken) > 0 {
		sort.Strings(result.broken)
		t.Errorf("%d broken link(s):\n  %s", len(result.broken), strings.Join(result.broken, "\n  "))
	}
}

func gitLsFilesZ(dir string) ([]byte, error) {
	return gitCmd(dir, "ls-files", "-z")
}

func gitCmd(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	return cmd.Output()
}

// TestGithubSlugger verifies the slugger against known GitHub behavior.
func TestGithubSlugger(t *testing.T) {
	tests := []struct {
		headings []string
		want     []string
	}{
		{[]string{"Hello World"}, []string{"hello-world"}},
		{[]string{"hello_world"}, []string{"hello_world"}},
		{[]string{"Hello, World!"}, []string{"hello-world"}},
		{[]string{"Foo", "Foo", "Foo"}, []string{"foo", "foo-1", "foo-2"}},
		{[]string{"a", "a-1", "a"}, []string{"a", "a-1", "a-2"}},
		{[]string{"a", "a", "a-1"}, []string{"a", "a-1", "a-1-1"}},
		{[]string{"Section 1.2.3"}, []string{"section-123"}},
		{[]string{"Hello   World"}, []string{"hello---world"}},
		{[]string{"A & B"}, []string{"a--b"}},
		// Unicode: em-dash (—) is removed, so "01 — The x" → "01--the-x".
		{[]string{"01 — The lightweight doctrine"}, []string{"01--the-lightweight-doctrine"}},
		// Unicode letter: Ü (U with umlaut) is kept, lowercase to ü.
		{[]string{"Über wichtig"}, []string{"über-wichtig"}},
	}
	for _, tt := range tests {
		s := newGithubSlugger()
		for i, h := range tt.headings {
			if got := s.slug(h); got != tt.want[i] {
				t.Errorf("slug(%q) = %q, want %q", h, got, tt.want[i])
			}
		}
	}
}

// TestCrossFileLinkFixtures runs table-driven tests with in-memory files.
func TestCrossFileLinkFixtures(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{"broken link", map[string]string{"doc.md": "[x](missing.md)\n"}, "target not found"},
		{"titled link", map[string]string{"doc.md": `[x](t.md "title")` + "\n", "t.md": "# T\n"}, ""},
		{"angle bracket", map[string]string{"doc.md": "[x](<t.md>)\n", "t.md": "# T\n"}, ""},
		{"fenced code ignored", map[string]string{"doc.md": "```\n[x](missing.md)\n```\n"}, ""},
		{"climb to root", map[string]string{"sub/doc.md": "[x](../root.md)\n", "root.md": "# R\n"}, ""},
		{"absolute path", map[string]string{"sub/doc.md": "[x](/root.md)\n", "root.md": "# R\n"}, ""},
		{"repo root slash", map[string]string{"sub/doc.md": "[x](/)\n", "root.md": "#\n"}, ""},
		{"percent-encoded path", map[string]string{"doc.md": "[x](t%20f.md)\n", "t f.md": "#\n"}, ""},
		{"backslash escape", map[string]string{"doc.md": "[x](t\\(1\\).md)\n", "t(1).md": "#\n"}, ""},
		{"HTML entity in dest", map[string]string{"doc.md": "[x](t&#46;md)\n", "t.md": "#\n"}, ""},
		{"duplicate headings", map[string]string{"doc.md": "[a](t.md#foo)\n[b](t.md#foo-1)\n", "t.md": "# Foo\n# Foo\n"}, ""},
		{"suffix collision", map[string]string{"doc.md": "[a](t.md#a)\n[b](t.md#a-1)\n[c](t.md#a-2)\n", "t.md": "# a\n# a-1\n# a\n"}, ""},
		{"setext heading", map[string]string{"doc.md": "[x](t.md#hi)\n", "t.md": "Hi\n==\n"}, ""},
		{"explicit id", map[string]string{"doc.md": "[x](t.md#cid)\n", "t.md": "# H\n<a id=\"cid\"></a>\n"}, ""},
		{"explicit name on a", map[string]string{"doc.md": "[x](t.md#nm)\n", "t.md": "# H\n<a name=\"nm\"></a>\n"}, ""},
		{"name on span not anchor", map[string]string{"doc.md": "[x](t.md#nm)\n", "t.md": "# H\n<span name=\"nm\"></span>\n"}, "fragment #nm not found"},
		{"broken fragment", map[string]string{"doc.md": "[x](t.md#bad)\n", "t.md": "# H\n"}, "fragment #bad not found"},
		{"id in comment not anchor", map[string]string{"doc.md": "[x](t.md#g)\n", "t.md": "# H\n<!-- id=\"g\" -->\n"}, "fragment #g not found"},
		{"data-id not anchor", map[string]string{"doc.md": "[x](t.md#d)\n", "t.md": "# H\n<div data-id=\"d\"></div>\n"}, "fragment #d not found"},
		{"fragment case mismatch", map[string]string{"doc.md": "[x](t.md#HEADING)\n", "t.md": "# heading\n"}, "fragment #HEADING not found"},
		{"ampersand entity in heading", map[string]string{"doc.md": "[x](t.md#a--b)\n", "t.md": "# A &amp; B\n"}, ""},
		{"code span in heading", map[string]string{"doc.md": "[x](t.md#amp)\n", "t.md": "# `&amp;`\n"}, ""},
		{"escape repo root", map[string]string{"doc.md": "[x](../out.md)\n"}, "escapes repo root"},
		{"..guide.md is filename", map[string]string{"doc.md": "[x](..g.md)\n", "..g.md": "#\n"}, ""},
		{"https skipped", map[string]string{"doc.md": "[x](https://example.com)\n"}, ""},
		{"HTTPS skipped", map[string]string{"doc.md": "[x](HTTPS://example.com)\n"}, ""},
		{"protocol-relative skipped", map[string]string{"doc.md": "[x](//example.org/p)\n"}, ""},
		{"mailto skipped", map[string]string{"doc.md": "[Email](mailto:x@y.z)\n"}, ""},
		{"same-page fragment", map[string]string{"doc.md": "# Foo\n[x](#foo)\n"}, ""},
		{"same-page fragment broken", map[string]string{"doc.md": "# Foo\n[x](#bar)\n"}, "fragment not found"},
		{"em-dash heading", map[string]string{"doc.md": "[x](t.md#01--the-lightweight-doctrine)\n", "t.md": "## 01 — The lightweight doctrine\n"}, ""},
		// P0-2: raw HTML href checked.
		{"HTML href checked", map[string]string{"doc.md": "# H\n<a href=\"t.md\">x</a>\n", "t.md": "#\n"}, ""},
		{"HTML href broken", map[string]string{"doc.md": "# H\n<a href=\"crd-evalsuiet.md\">x</a>\n"}, "target not found"},
		{"HTML href same-page", map[string]string{"doc.md": "# Foo\n<a href=\"#foo\">x</a>\n"}, ""},
		{"HTML href same-page broken", map[string]string{"doc.md": "# Foo\n<a href=\"#bar\">x</a>\n"}, "fragment not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inv := fileInventory{files: make(map[string][]byte), targets: make(map[string]bool)}
			for name, content := range tt.files {
				inv.files[name] = []byte(content)
				inv.targets[name] = true
				for d := filepath.Dir(name); d != "." && d != "/"; d = filepath.Dir(d) {
					inv.targets[d] = true
				}
			}
			result := checkLinks(inv, nil)
			if tt.wantErr == "" {
				if len(result.broken) > 0 {
					t.Errorf("unexpected: %v", result.broken)
				}
			} else {
				found := false
				for _, b := range result.broken {
					if strings.Contains(b, tt.wantErr) {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("expected error containing %q, got %v", tt.wantErr, result.broken)
				}
			}
		})
	}
}

// TestMailtoSkippedMutation verifies that removing scheme check fails mailto.
func TestMailtoSkippedMutation(t *testing.T) {
	// This test exists to verify that the scheme check in parseLink is pinned.
	// If you remove `u.Scheme != ""`, this link would be treated as a local path
	// "mailto:x@y.z" and fail because that file doesn't exist.
	link := parseLink([]byte("mailto:x@y.z"))
	if !link.external {
		t.Error("mailto: should be classified as external")
	}
}
