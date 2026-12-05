// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package refgen

import (
	"errors"
	"testing"
)

// failWriter fails on every write, simulating a closed stdout.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

// A failing writer makes Dump return an error rather than exit 0.
// Before the fix, `refgen -dump 1>&-` exited 0 despite writing nothing.
func TestDumpReturnsErrorOnWriteFailure(t *testing.T) {
	err := Dump(repoRoot, failWriter{})
	if err == nil {
		t.Fatal("Dump returned nil error on a failing writer; want non-nil")
	}
}
