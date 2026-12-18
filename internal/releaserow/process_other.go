//go:build !linux

// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"context"
	"errors"
)

var errUnsupported = errors.New("row supervision requires Linux child subreaper, procfs and pidfd support")

func enableProcessTree() error { return errUnsupported }

func drainProcessTree(context.Context) (bool, error) { return false, errUnsupported }
