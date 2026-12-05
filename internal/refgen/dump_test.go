// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package refgen

import (
	"bytes"
	"errors"
	"strings"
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
//
// Uses memoized vocabulary and refs in subtests to avoid redundant extraction,
// but includes one test through the public Dump path to verify error propagation.
func TestDumpReturnsErrorOnWriteFailure(t *testing.T) {
	v := vocabulary(t)
	refs := testRefs(t)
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
			// Use dumpVocab with memoized refs (lazy func returns cached refs).
			err := dumpVocab(v, func() (map[string]TestReference, error) { return refs, nil }, w)
			if !errors.Is(err, errWriteFailed) {
				t.Errorf("dumpVocab with writer failing on write %d (%s): got %v, want %v",
					tc.failAt, tc.name, err, errWriteFailed)
			}
		})
	}

	// At least one test through the PUBLIC Dump path to verify error propagation.
	// This does one fresh extraction, which is acceptable.
	t.Run("public_Dump_header", func(t *testing.T) {
		w := &failOnN{failAt: 1}
		err := Dump(repoRoot, w)
		if !errors.Is(err, errWriteFailed) {
			t.Errorf("Dump with writer failing on header: got %v, want %v", err, errWriteFailed)
		}
	})
}

// A dangling symlink in the test directories causes the scan to fail. The scan
// must happen AFTER printing the diagnostic lines (Sites), so that a user sees
// the diagnostics before the error. This tests that the lazy scan ordering is
// preserved after the refactor.
func TestDumpPrintsDiagnosticsBeforeScanError(t *testing.T) {
	v := vocabulary(t)

	// Create a scan that will fail: return an error from the lazy func.
	scanErr := errors.New("simulated scan error")
	var buf bytes.Buffer
	err := dumpVocab(v, func() (map[string]TestReference, error) {
		return nil, scanErr
	}, &buf)

	// The error should be the scan error.
	if !errors.Is(err, scanErr) {
		t.Errorf("expected scan error, got %v", err)
	}

	// But diagnostics (Sites) should have been printed first.
	output := buf.String()
	if !strings.Contains(output, "condition types") {
		t.Error("header line was not printed before scan error")
	}
	// The Sites section should contain at least some entries.
	if len(v.Sites) > 0 && !strings.Contains(output, v.Sites[0].Condition) {
		t.Error("Sites were not printed before scan error")
	}
	// But the reasons section should NOT be printed (it needs refs).
	if strings.Contains(output, "== reasons") {
		t.Error("reasons header was printed despite scan error")
	}
}

// Mutation check: removing the lazy scan would cause the test to fail.
// This test is a change detector: if someone moves the scan earlier, the test
// should fail (no diagnostics printed before the error).
func TestDumpScanOrderingMutation(t *testing.T) {
	v := vocabulary(t)

	// If scan happened BEFORE printing, an error would prevent any output.
	// The test verifies that output IS produced before the error.
	var buf bytes.Buffer
	_ = dumpVocab(v, func() (map[string]TestReference, error) {
		return nil, errors.New("scan error")
	}, &buf)

	// With lazy scan, we should see output. With eager scan, buf would be empty.
	if buf.Len() == 0 {
		t.Error("no output produced before scan error; scan ordering may have changed")
	}
}


