//go:build !race

// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// The repository-wide oracle runs the old regexp matcher over every test file,
// which under -race took most of a minute and grows with the repository: the
// cost #299 removed. It is a single-goroutine comparison, so the race build
// adds nothing to it. It runs in `make unit`, and in CI's non-race unit job;
// TestTheWordRunScanKeepsTheRegexpsWordBoundaries runs in both builds.

package refgen

import (
	"reflect"
	"testing"
)

// #299: the word-run matcher credits exactly the files the regexp matcher
// did, over this repository's own test files. It compares each reason's whole
// credited file list, so any difference changes the published references, and
// can move a reason on or off the "unpinned" list.
func TestTheWordRunScanAgreesWithTheRegexpScanOnTheRepository(t *testing.T) {
	v := vocabulary(t)
	got := testRefs(t)
	seen := map[string]bool{}
	for _, tr := range got {
		for _, f := range tr.Files {
			seen[f] = true
		}
	}
	// The oracle needs every file the scan reads, not only those it credited,
	// or a file the new matcher wrongly skipped could not be noticed, so it
	// walks the tree itself with the scan's rules.
	files := scannedFiles(t, repoRoot)
	if len(files) < 50 {
		t.Fatalf("found %d test files to scan; the walk is broken", len(files))
	}
	for f := range seen {
		if !contains(files, f) {
			t.Fatalf("the scan credited %s, which the oracle's walk did not find", f)
		}
	}
	want := regexpScan(repoRoot, v, files)
	mismatches := 0
	for reason := range v.ReasonsByName {
		g := got[reason].Files
		if len(g) == 0 {
			g = nil
		}
		if !reflect.DeepEqual(g, want[reason]) {
			mismatches++
			if mismatches <= 5 {
				t.Errorf("%s: word-run scan credits %v, regexp scan %v", reason, g, want[reason])
			}
		}
	}
	if mismatches > 5 {
		t.Errorf("... and %d more mismatches", mismatches-5)
	}
}
