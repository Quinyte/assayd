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

	// Read architecture.md and find table rows.
	archPath := filepath.Join(docsRoot, "architecture.md")
	archBytes, err := os.ReadFile(archPath)
	if err != nil {
		t.Fatalf("read %s: %v", archPath, err)
	}
	arch := string(archBytes)

	// Match table rows like "| 0001 | ... |" or "| 0001 | ... | ... |"
	rowPattern := regexp.MustCompile(`(?m)^\|\s*(\d{4})\s*\|`)
	matches := rowPattern.FindAllStringSubmatch(arch, -1)
	tableNumbers := make(map[string]bool)
	for _, m := range matches {
		tableNumbers[m[1]] = true
	}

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
