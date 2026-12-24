// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The release workflow publishes docs/release-notes/<tag>.md as the body of the
// GitHub Release. GitHub resolves a relative link there against the repository's
// URL, not this directory: v0.8.0's "../install.md" became /blob/install.md.
const releaseNotesDir = "docs/release-notes/"

var repoFileURL = regexp.MustCompile(`https://github\.com/Quinyte/assayd/(?:blob|tree|raw)/([^/?#\s)>"]*)/?`)

// newestRelease returns the tag of the first released CHANGELOG heading, or "".
func newestRelease(changelog []byte) string {
	if m := releasedHeading.FindSubmatch(changelog); m != nil {
		return "v" + string(m[1])
	}
	return ""
}

func checkReleaseNotes(tag string, source []byte) []string {
	var problems []string
	for _, link := range extractLinks(source) {
		dest := link.dest
		if !link.external && link.fragment != "" {
			dest += "#" + link.fragment
		}
		if !strings.HasPrefix(dest, "https://") {
			problems = append(problems, fmt.Sprintf(
				"%s: not a full https:// link, so it breaks on the GitHub Release page; link a repository file as https://github.com/Quinyte/assayd/blob/%s/<path>", dest, tag))
			continue
		}
		if m := repoFileURL.FindStringSubmatch(dest); m != nil && m[1] != tag {
			problems = append(problems, fmt.Sprintf("%s: links to a file at %q; these notes must link to files at %s", dest, m[1], tag))
		}
	}
	return problems
}

func TestReleaseNotesLinksWorkOnTheReleasePage(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repoRoot, releaseNotesDir, "v*.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no notes in %s; scan is broken", releaseNotesDir)
	}
	for _, file := range files {
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(file)
		for _, problem := range checkReleaseNotes(strings.TrimSuffix(name, ".md"), source) {
			t.Errorf("%s%s: %s", releaseNotesDir, name, problem)
		}
	}
}

func TestReleaseNotesLinkFixtures(t *testing.T) {
	const repo = "https://github.com/Quinyte/assayd/"
	for _, tt := range []struct{ name, source, want string }{
		{"own tag", "[x](" + repo + "blob/v1.2.3/docs/install.md#a)", ""},
		{"own tag directory", "[x](" + repo + "tree/v1.2.3/docs)", ""},
		{"issue", "[x](" + repo + "issues/1)", ""},
		{"another release's page", "[x](" + repo + "releases/tag/v1.2.2)", ""},
		{"another site", "[x](https://example.com/blob/main/x)", ""},
		{"link in a code block", "```\n[x](../install.md)\n```", ""},
		{"parent path", "[x](../install.md#a)", "../install.md#a: not a full https:// link"},
		{"root path", "[x](/docs/install.md)", "/docs/install.md: not a full https:// link"},
		{"same page", "# A\n[x](#a)", "#a: not a full https:// link"},
		{"no scheme", "[x](//github.com/Quinyte/assayd)", "not a full https:// link"},
		{"reference style", "[x][y]\n\n[y]: ../install.md", "../install.md: not a full https:// link"},
		{"raw HTML", `<a href="../install.md">x</a>`, "../install.md: not a full https:// link"},
		{"branch", "[x](" + repo + "blob/main/docs/install.md)", `at "main"`},
		{"earlier tag", "[x](" + repo + "blob/v1.2.2/docs/install.md)", `at "v1.2.2"`},
		{"candidate of this tag", "[x](" + repo + "blob/v1.2.3-rc.1/docs/install.md)", `at "v1.2.3-rc.1"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := checkReleaseNotes("v1.2.3", []byte(tt.source+"\n"))
			if tt.want == "" {
				if len(got) != 0 {
					t.Errorf("unexpected: %v", got)
				}
			} else if len(got) != 1 || !strings.Contains(got[0], tt.want) {
				t.Errorf("want one problem containing %q, got %v", tt.want, got)
			}
		})
	}
}

// The full link hides its target from the ordinary cross-file check, so the
// newest notes are checked against the checkout instead.
func TestNewestReleaseNotesTargets(t *testing.T) {
	const notes = releaseNotesDir + "v1.2.3.md"
	for _, tt := range []struct{ name, file, tag, target, allow, want string }{
		{"lands", notes, "v1.2.3", "docs/t.md#here", "", ""},
		{"missing file", notes, "v1.2.3", "docs/gone.md", "", "target not found: docs/gone.md"},
		{"missing anchor", notes, "v1.2.3", "docs/t.md#gone", "", "fragment #gone not found in docs/t.md"},
		{"moved after the tag", notes, "v1.2.3", "docs/t.md#gone", "/docs/t.md#gone", ""},
		{"older notes keep their tag's paths", releaseNotesDir + "v1.2.2.md", "v1.2.2", "docs/gone.md", "", ""},
		{"other documents are not rewritten", "docs/d.md", "v1.2.3", "docs/gone.md", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inv := fileInventory{files: map[string][]byte{
				"CHANGELOG.md": []byte("## [Unreleased]\n\n## [1.2.3]\n\n## [1.2.2]\n"),
				"docs/t.md":    []byte("# Here\n"),
				tt.file:        []byte("[x](https://github.com/Quinyte/assayd/blob/" + tt.tag + "/" + tt.target + ")\n"),
			}, targets: map[string]bool{"docs/t.md": true}}
			got := checkLinks(inv, map[string]map[string]string{tt.file: {tt.allow: "test"}}).broken
			if tt.want == "" {
				if len(got) != 0 {
					t.Errorf("unexpected: %v", got)
				}
			} else if len(got) != 1 || !strings.Contains(got[0], tt.want) {
				t.Errorf("want one problem containing %q, got %v", tt.want, got)
			}
		})
	}
}
