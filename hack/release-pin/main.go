// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-pin inspects tagged Markdown without evaluating its shell.
package main

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

const (
	marker        = "assayd-release:chart-pin"
	chart         = `oci://ghcr\.io/quinyte/charts/assayd`
	legacyCommand = `^helm[ \t]+install[ \t]+assayd[ \t]+` + chart
	version       = `(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.(0|[1-9][0-9]*))?`
	versionFlag   = `--version(?:=|[ \t]+)`
	recipeSpace   = `[ \t]+(?:\\\n[ \t]*)*`
)

var (
	modernPull       = regexp.MustCompile(`^helm` + recipeSpace + `pull` + recipeSpace + chart + recipeSpace + `--version(?:=|` + recipeSpace + `)([^ \t\n]+)$`)
	legacyInstall    = regexp.MustCompile(legacyCommand + `([ \t]|$)`)
	legacyAssignment = regexp.MustCompile(`^(RELEASE_NS|OPERATOR_NS)=[a-z0-9-]+([ \t]+#.*)?$`)
	legacyFlag       = regexp.MustCompile(`[ \t]+--version(?:=|[ \t]|$)`)
	legacyArgument   = regexp.MustCompile(legacyCommand + `[ \t]+` + versionFlag + `([^ \t]+)`)
	validVersion     = regexp.MustCompile(`^` + version + `$`)
)

func lineAt(source []byte, at int) string {
	start := bytes.LastIndexByte(source[:at], '\n') + 1
	line, _, _ := bytes.Cut(source[start:], []byte("\n"))
	return string(line)
}

func lineNumber(source []byte, at int) int {
	return bytes.Count(source[:at], []byte("\n")) + 1
}

func pathA(doc ast.Node, source []byte) ([]ast.Node, error) {
	var nodes []ast.Node
	var installSection, inPathA bool
	var sections int
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		if h, ok := n.(*ast.Heading); ok {
			if h.Level <= 2 {
				installSection = h.Level == 2 && string(h.Lines().Value(source)) == "3. Install the chart"
			}
			if h.Level <= 3 {
				inPathA = installSection && h.Level == 3 && bytes.HasPrefix(h.Lines().Value(source), []byte("Path A: Published chart"))
				if inPathA {
					sections++
				}
			}
			continue
		}
		if inPathA {
			nodes = append(nodes, n)
		}
	}
	if sections != 1 {
		return nil, fmt.Errorf("docs/install.md: expected exactly one published Path A in section 3")
	}
	return nodes, nil
}

func bashBlock(n ast.Node, source []byte) (*ast.FencedCodeBlock, bool) {
	block, ok := n.(*ast.FencedCodeBlock)
	return block, ok && block.Info != nil && lineAt(source, block.Info.Segment.Start) == "```bash"
}

func closed(block *ast.FencedCodeBlock, source []byte) bool {
	lines := block.Lines()
	return lines.Len() > 0 && lineAt(source, lines.At(lines.Len()-1).Stop) == "```"
}

func literalVersion(word string) string {
	if len(word) >= 2 && (word[0] == '\'' || word[0] == '"') && word[len(word)-1] == word[0] {
		word = word[1 : len(word)-1]
	}
	if validVersion.MatchString(word) {
		return word
	}
	return ""
}

// The marked block deliberately supports only a single simple literal pull
// (with continuations only in whitespace between tokens). In particular,
// backslash-newline in a single-quoted Bash word is not a line continuation.
func markedPin(nodes []ast.Node, source []byte) (string, int, error) {
	for _, n := range nodes {
		html, ok := n.(*ast.HTMLBlock)
		if !ok || html.Lines().Len() != 1 || lineAt(source, html.Lines().At(0).Start) != "<!-- "+marker+" -->" {
			continue
		}
		block, ok := bashBlock(html.NextSibling(), source)
		if !ok || lineNumber(source, html.Lines().At(0).Start)+1 != lineNumber(source, block.Info.Segment.Start) {
			break
		}
		line := lineNumber(source, block.Info.Segment.Start) + 1
		if !closed(block, source) {
			return "", 0, fmt.Errorf("docs/install.md:%d: chart-pin requires a closed bash fence", line-1)
		}
		body := strings.TrimRight(string(block.Lines().Value(source)), "\n")
		args := modernPull.FindStringSubmatch(body)
		if args != nil {
			if pin := literalVersion(args[1]); pin != "" {
				return pin, line, nil
			}
		}
		return "", 0, fmt.Errorf("docs/install.md:%d: expected one literal assayd Helm pull in chart-pin", line)
	}
	return "", 0, fmt.Errorf("docs/install.md: chart-pin marker must immediately precede a root-level bash fence in Path A")
}

// Legacy v0.7.0 has a standalone install block: optional namespace
// assignments followed by the install command. A transcript or heredoc is
// not an install block. Legacy input is never executable, even if pin-correct.
func legacyPin(nodes []ast.Node, source []byte) (string, int, error) {
	var command string
	var line int
	for _, n := range nodes {
		block, ok := bashBlock(n, source)
		if !ok || !closed(block, source) {
			continue
		}
		lines := block.Lines()
		var candidate string
		var start int
		for i := 0; i < lines.Len(); i++ {
			physical := lines.At(i)
			if candidate == "" {
				start = physical.Start
			}
			candidate += strings.TrimSuffix(string(physical.Value(source)), "\n")
			if strings.HasSuffix(candidate, `\`) && i+1 < lines.Len() {
				// The historical recipe continues between words. Preserve a
				// break inside a word so it cannot synthesize a literal pin.
				if strings.HasSuffix(candidate, ` \`) || strings.HasSuffix(candidate, "\t\\") {
					candidate = strings.TrimSuffix(candidate, `\`)
				} else {
					candidate += "\n"
				}
				continue
			}
			logical := strings.TrimSpace(candidate)
			candidate = ""
			if logical == "" || strings.HasPrefix(logical, "#") || legacyAssignment.MatchString(logical) {
				continue
			}
			if legacyInstall.MatchString(logical) {
				if command != "" || i != lines.Len()-1 {
					return "", 0, fmt.Errorf("docs/install.md: expected one Path A assayd Helm install")
				}
				command, line = logical, lineNumber(source, start)
			}
			break
		}
	}
	if command == "" {
		return "", 0, fmt.Errorf("docs/install.md: expected one Path A assayd Helm install")
	}
	flags := legacyFlag.FindAllStringIndex(command, -1)
	if len(flags) == 1 {
		args := legacyArgument.FindStringSubmatch(command)
		if args != nil {
			if pin := literalVersion(args[1]); pin != "" {
				return pin, line, nil
			}
		}
	}
	return "", 0, fmt.Errorf("docs/install.md:%d: expected one literal assayd Helm install version", line)
}

func checkPin(source []byte, tag string) error {
	source = bytes.ReplaceAll(source, []byte("\r\n"), []byte("\n"))
	nodes, err := pathA(goldmark.DefaultParser().Parse(text.NewReader(source)), source)
	if err != nil {
		return err
	}
	var pin string
	var line int
	legacy := tag == "v0.7.0" && !bytes.Contains(source, []byte("assayd-release:"))
	switch count := bytes.Count(source, []byte(marker)); {
	case legacy:
		pin, line, err = legacyPin(nodes, source)
	case count == 1:
		pin, line, err = markedPin(nodes, source)
	case count == 0:
		return fmt.Errorf("docs/install.md: missing Path A chart-pin marker")
	default:
		return fmt.Errorf("docs/install.md: ambiguous chart-pin marker")
	}
	if err != nil {
		return err
	}
	if want := strings.TrimPrefix(tag, "v"); pin != want {
		return fmt.Errorf("docs/install.md:%d: stale-install-pin: found %s, expected %s", line, pin, want)
	}
	if legacy {
		return fmt.Errorf("docs/install.md:%d: legacy v0.7.0 has no executable release recipe", line)
	}
	return nil
}

func main() {
	if len(os.Args) == 5 && os.Args[1] == "prepare" {
		if err := prepareRelease(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "previous-stable" {
		source, err := os.ReadFile(os.Args[2])
		if err == nil {
			var candidate string
			candidate, err = previousStable(source, os.Args[3])
			if err == nil {
				fmt.Println(candidate)
				return
			}
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(os.Args) == 7 && os.Args[1] == "recipes" {
		if err := releaseRecipeData(os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: release-pin DOC TAG")
		os.Exit(2)
	}
	source, err := os.ReadFile(os.Args[1])
	if err == nil {
		err = checkPin(source, os.Args[2])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
