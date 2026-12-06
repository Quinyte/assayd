// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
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
// The test scans ONLY the contiguous Markdown table under the `### ADRs`
// heading and stops at the first non-table line, so a row moved into a fenced
// block fails.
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

// adrTableNumbers extracts ADR numbers from the contiguous table under the
// `### ADRs` heading, stopping at the first non-table line after the table starts.
func adrTableNumbers(t *testing.T, path string) map[string]bool {
	t.Helper()
	archBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	arch := string(archBytes)

	// Find the ### ADRs heading.
	headingRe := regexp.MustCompile(`(?m)^### ADRs\s*$`)
	loc := headingRe.FindStringIndex(arch)
	if loc == nil {
		t.Fatalf("%s has no `### ADRs` heading", path)
	}
	afterHeading := arch[loc[1]:]

	// Find the table: skip prose until the table header, then read contiguous rows.
	lines := strings.Split(afterHeading, "\n")
	tableRowRe := regexp.MustCompile(`^\|.*\|`)
	delimiterRe := regexp.MustCompile(`^\|[-:|]+\|`)
	rowRe := regexp.MustCompile(`^\|\s*(\d{4})\s*\|`)

	tableNumbers := make(map[string]bool)
	inTable := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if inTable {
				// Blank line inside table ends it.
				break
			}
			continue
		}
		if !tableRowRe.MatchString(line) {
			if inTable {
				// Non-table line after table starts ends scanning.
				break
			}
			// Non-table line before table (prose paragraph) is skipped.
			continue
		}
		if delimiterRe.MatchString(line) {
			inTable = true
			continue
		}
		inTable = true
		if m := rowRe.FindStringSubmatch(line); m != nil {
			tableNumbers[m[1]] = true
		}
	}

	if len(tableNumbers) < 30 {
		t.Fatalf("found only %d ADR rows in %s's table; there are at least 30, so the parser is broken",
			len(tableNumbers), path)
	}
	return tableNumbers
}

// TestADRTableReaderRejectsFencedRows verifies that a row moved into a fenced
// block fails the test (mutation-check).
func TestADRTableReaderRejectsFencedRows(t *testing.T) {
	doc := `### ADRs

| # | Decision | Status |
|---|---|---|
| 0001 | Codename | accepted |
| 0002 | Doctrine | accepted |

` + "```" + `
| 0003 | In a fence | accepted |
` + "```" + `
`
	numbers := testADRTableNumbers(t, doc)
	if numbers["0003"] {
		t.Error("a row in a fenced block should not be counted, but 0003 was found")
	}
	if !numbers["0001"] || !numbers["0002"] {
		t.Error("rows before the fence should be counted")
	}
}

// TestADRTableReaderDetectsMissingRow verifies that a removed row fails (mutation-check).
func TestADRTableReaderDetectsMissingRow(t *testing.T) {
	docWithRow := `### ADRs

| # | Decision | Status |
|---|---|---|
| 0001 | Codename | accepted |
| 0002 | Doctrine | accepted |
`
	docWithoutRow := `### ADRs

| # | Decision | Status |
|---|---|---|
| 0001 | Codename | accepted |
`
	withRow := testADRTableNumbers(t, docWithRow)
	withoutRow := testADRTableNumbers(t, docWithoutRow)

	if !withRow["0002"] {
		t.Error("0002 should be present in the full doc")
	}
	if withoutRow["0002"] {
		t.Error("0002 should NOT be present when the row is removed")
	}
}

// testADRTableNumbers is a test helper that parses a string doc instead of a file.
func testADRTableNumbers(t *testing.T, doc string) map[string]bool {
	t.Helper()

	// Find the ### ADRs heading.
	headingRe := regexp.MustCompile(`(?m)^### ADRs\s*$`)
	loc := headingRe.FindStringIndex(doc)
	if loc == nil {
		t.Fatalf("doc has no `### ADRs` heading")
	}
	afterHeading := doc[loc[1]:]

	lines := strings.Split(afterHeading, "\n")
	tableRowRe := regexp.MustCompile(`^\|.*\|`)
	delimiterRe := regexp.MustCompile(`^\|[-:|]+\|`)
	rowRe := regexp.MustCompile(`^\|\s*(\d{4})\s*\|`)

	tableNumbers := make(map[string]bool)
	inTable := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if inTable {
				break
			}
			continue
		}
		if !tableRowRe.MatchString(line) {
			if inTable {
				break
			}
			continue
		}
		if delimiterRe.MatchString(line) {
			inTable = true
			continue
		}
		inTable = true
		if m := rowRe.FindStringSubmatch(line); m != nil {
			tableNumbers[m[1]] = true
		}
	}
	return tableNumbers
}
