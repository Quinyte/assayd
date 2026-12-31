// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package releaseversion names the reviewed release series and predecessor.
package releaseversion

import (
	"fmt"
	"strings"
)

const (
	Series      = "v0.11.0"
	BaselineTag = "v0.10.0"
)

func CheckTarget(tag string) error {
	if base, _, _ := strings.Cut(tag, "-rc."); base != Series {
		return fmt.Errorf("upgrade supports the %s release series, got %s", Series, tag)
	}
	return nil
}

func CheckBaseline(tag string) error {
	if tag != BaselineTag {
		return fmt.Errorf("upgrade baseline: expected %s, got %s", BaselineTag, tag)
	}
	return nil
}
