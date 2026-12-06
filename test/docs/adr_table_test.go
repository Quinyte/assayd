// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Every ADR in docs/decisions/ has a row in docs/architecture.md's ADR table.
//
// Issue #208 recorded that the table stopped at 0034 while 0035 and 0036
// existed. Hand-maintained counts and ranges are the cheapest thing in a
// document to get wrong; this test makes the table a checked index rather than
// stale history.
//
// The test reads ONLY the first real table under the `### ADRs` heading
// (parseADRTable), so a row or the whole table moved into a fence fails.
func TestEveryADRHasARowInArchitectureMd(t *testing.T) {
	decisionsDir := filepath.Join(docsRoot, "decisions")
	entries, err := os.ReadDir(decisionsDir)
	if err != nil {
		t.Fatalf("read %s: %v", decisionsDir, err)
	}

	// Collect ADR numbers from filenames like "0001-codename-and-rename.md".
	adrPattern := regexp.MustCompile(`^(\d{4})-.*\.md$`)
	var adrNumbers []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		m := adrPattern.FindStringSubmatch(e.Name())
		if m != nil {
			adrNumbers = append(adrNumbers, m[1])
		}
	}
	sort.Strings(adrNumbers)

	if len(adrNumbers) < 30 {
		t.Fatalf("found only %d ADRs in %s; there are at least 30, so the reader is broken",
			len(adrNumbers), decisionsDir)
	}

	tableNumbers := adrTableNumbers(t, filepath.Join(docsRoot, "architecture.md"))

	// Every ADR file must have a row.
	var missing []string
	for _, num := range adrNumbers {
		if !tableNumbers[num] {
			missing = append(missing, num)
		}
	}

	if len(missing) > 0 {
		t.Errorf("ADRs in docs/decisions/ with no row in docs/architecture.md's ADR table: %s. "+
			"Add a row for each.", strings.Join(missing, ", "))
	}
}

// adrTableNumbers reads architecture.md and returns the ADR numbers in its
// table under `### ADRs`, failing the test if no such table exists.
func adrTableNumbers(t *testing.T, path string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	nums, err := parseADRTable(string(b))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if len(nums) < 30 {
		t.Fatalf("found only %d ADR rows in %s's table; there are at least 30, so the parser is broken",
			len(nums), path)
	}
	return nums
}

// parseADRTable returns the ADR numbers in the first real Markdown table
// under the `### ADRs` heading: a header row immediately followed by a
// delimiter row, outside any fenced block, read until the first non-table
// line. Content inside ``` or ~~~ fences is never a table, so fencing a row
// or the whole table removes it from the rendered index and from this result.
func parseADRTable(doc string) (map[string]bool, error) {
	lines := strings.Split(doc, "\n")
	isRow := func(l string) bool { return strings.HasPrefix(l, "|") && strings.HasSuffix(l, "|") }
	// cells counts a row's cells as GFM does: one leading and one trailing pipe
	// are dropped, and an escaped `\|` is not a separator.
	cells := func(l string) int {
		l = strings.TrimSuffix(strings.TrimPrefix(l, "|"), "|")
		n := 1
		for i := 0; i < len(l); i++ {
			if l[i] == '\\' {
				i++
				continue
			}
			if l[i] == '|' {
				n++
			}
		}
		return n
	}
	delim := regexp.MustCompile(`^\|(\s*:?-+:?\s*\|)+$`)
	rowNum := regexp.MustCompile(`^\|\s*(\d{4})\s*\|`)
	fenceOpen := regexp.MustCompile("^(`{3,}|~{3,})")
	// Fences are tracked from the start of the file, so a heading or table
	// inside one is never seen. A fence closes only on a run of the same
	// character at least as long as the one that opened it.
	var fenceChar byte
	fenceLen := 0
	seenHeading := false
	// indent is the line's leading spaces; four or more makes it indented code,
	// which can neither open nor close a fence.
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if indent(lines[i]) >= 4 {
			continue
		}
		if fenceLen > 0 {
			if m := fenceOpen.FindString(l); m != "" && m[0] == fenceChar && len(m) >= fenceLen &&
				strings.TrimLeft(l, string(fenceChar)) == "" {
				fenceLen = 0
			}
			continue
		}
		if m := fenceOpen.FindString(l); m != "" {
			fenceChar, fenceLen = m[0], len(m)
			continue
		}
		if !seenHeading {
			seenHeading = l == "### ADRs"
			continue
		}
		if strings.HasPrefix(l, "#") {
			return nil, errors.New("no table under `### ADRs` before the next heading")
		}
		if !isRow(l) || i+1 >= len(lines) {
			continue
		}
		next := strings.TrimSpace(lines[i+1])
		if !delim.MatchString(next) || cells(next) != cells(l) {
			continue
		}
		nums := map[string]bool{}
		for _, r := range lines[i+2:] {
			r = strings.TrimSpace(r)
			if !isRow(r) {
				break
			}
			if m := rowNum.FindStringSubmatch(r); m != nil {
				nums[m[1]] = true
			}
		}
		return nums, nil
	}
	if !seenHeading {
		return nil, errors.New("no `### ADRs` heading outside a fence")
	}
	return nil, errors.New("no table under `### ADRs`")
}

// The parser the real test uses, on fixtures: a fenced row or a fenced table
// is not the index, a removed row is missing, and a header without a
// delimiter row is not a table.
func TestTheADRTableParser(t *testing.T) {
	table := "| # | Decision | Status |\n|---|---|---|\n| 0001 | Codename | accepted |\n| 0002 | Doctrine | accepted |\n"
	fenced := func(body string) string { return "```\n" + body + "```\n" }
	cases := []struct {
		name    string
		doc     string
		want    []string
		absent  []string
		wantErr bool
	}{
		{name: "table", doc: "### ADRs\n\n" + table, want: []string{"0001", "0002"}},
		{name: "row after the table in a fence", doc: "### ADRs\n\n" + table + "\n" + fenced("| 0003 | x | y |\n"),
			want: []string{"0001", "0002"}, absent: []string{"0003"}},
		{name: "whole table fenced", doc: "### ADRs\n\n" + fenced(table) + "\n## Next\n", wantErr: true},
		{name: "row removed", doc: "### ADRs\n\n| # | D | S |\n|---|---|---|\n| 0001 | C | a |\n",
			want: []string{"0001"}, absent: []string{"0002"}},
		{name: "header without delimiter", doc: "### ADRs\n\n| # | D | S |\n| 0001 | C | a |\n", wantErr: true},
		{name: "heading and table fenced together", doc: fenced("### ADRs\n\n"+table) + "\n" + table, wantErr: true},
		{name: "short fence inside a longer one", doc: "### ADRs\n\n````\n```\n" + table + "````\n\n## Next\n", wantErr: true},
		{name: "delimiter with fewer cells", doc: "### ADRs\n\n| # | D | S |\n|---|---|\n| 0001 | C | a |\n", wantErr: true},
		{name: "header with an empty edge cell", doc: "### ADRs\n\n| # | D | S ||\n|---|---|---|\n| 0001 | C | a |\n", wantErr: true},
		{name: "escaped pipe is not a separator", doc: "### ADRs\n\n| # | D \\| x | S |\n|---|---|---|\n| 0001 | C | a |\n", want: []string{"0001"}},
		{name: "indented fence marker does not close", doc: "### ADRs\n\n```\n    ```\n" + table + "```\n\n## Next\n", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseADRTable(c.doc)
			if c.wantErr {
				if err == nil {
					t.Fatalf("want an error, got rows %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range c.want {
				if !got[n] {
					t.Errorf("%s missing", n)
				}
			}
			for _, n := range c.absent {
				if got[n] {
					t.Errorf("%s counted, want absent", n)
				}
			}
		})
	}
}
