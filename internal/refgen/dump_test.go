// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package refgen

import (
	"errors"
	"testing"
)

// errWriteFailed is the sentinel returned by failOnN.
var errWriteFailed = errors.New("write failed")

// failOnN fails on the Nth write call, simulating a closed stdout.
type failOnN struct {
	failAt  int
	current int
}

func (f *failOnN) Write(p []byte) (int, error) {
	f.current++
	if f.current == f.failAt {
		return 0, errWriteFailed
	}
	return len(p), nil
}

// A failing writer makes Dump return an error rather than exit 0.
// Before the fix, `refgen -dump 1</dev/null` exited 0 despite writing nothing.
//
// Dump has 4 distinct error checks: (1) header line, (2) each site line,
// (3) reasons header, (4) each reason line. Each subtest fails on a write
// that exercises one of them. Removing any error check lets a subtest through.
func TestDumpReturnsErrorOnWriteFailure(t *testing.T) {
	// Determine where the reasons header appears by counting sites.
	v, err := ExtractVocabulary(repoRoot)
	if err != nil {
		t.Fatalf("ExtractVocabulary: %v", err)
	}
	// Header = write 1, sites = writes 2 to len(Sites)+1, reasons header = write len(Sites)+2
	reasonsHeader := len(v.Sites) + 2 // e.g., 105 sites → write 107
	firstReason := reasonsHeader + 1  // e.g., write 108

	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{"header", 1},
		{"first_site", 2},
		{"reasons_header", reasonsHeader},
		{"first_reason", firstReason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &failOnN{failAt: tc.failAt}
			err := Dump(repoRoot, w)
			if !errors.Is(err, errWriteFailed) {
				t.Errorf("Dump with writer failing on write %d (%s): got %v, want %v",
					tc.failAt, tc.name, err, errWriteFailed)
			}
		})
	}
}
