// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Quinyte/assayd/internal/releaseversion"
)

// prepareRelease uses the same recipe compiler as the read-only verifier,
// before any artifacts exist. The digests are placeholders, not evidence.
func prepareRelease(root, tag, commit string) error {
	changelog, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		return err
	}
	previous, err := selectPreviousStable(changelog, tag, true)
	if err != nil {
		return err
	}
	if err := releaseversion.CheckTarget(tag); err != nil {
		return err
	}
	if err := releaseversion.CheckBaseline(previous); err != nil {
		return err
	}
	if err := releaseRecipeData(root, tag, commit, "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64), io.Discard); err != nil {
		return err
	}
	fmt.Printf("prepared %s %s\n", tag, commit)
	fmt.Fprintln(os.Stderr, "release preparation: exact tagged recipes and upgrade pair checked (no artifact verification)")
	return nil
}
