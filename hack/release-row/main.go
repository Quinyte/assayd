// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-row supervises one terminal row in the trusted launcher's scratch.
package main

import (
	"fmt"
	"os"

	"github.com/Quinyte/assayd/internal/releaserow"
)

func main() {
	floor := len(os.Args) == 2 && (os.Args[1] == "below-floor" || os.Args[1] == "floor-install")
	buildKit := len(os.Args) == 4 && (os.Args[1] == "floor-smoke" || os.Args[1] == "upgrade")
	if !floor && !buildKit {
		fmt.Fprintln(os.Stderr, "release row: expected below-floor, floor-install, or {floor-smoke|upgrade} LAUNCHER_CHECKOUT BUILDKIT_SOCKET")
		os.Exit(2)
	}
	os.Exit(releaserow.Run(os.Args[1], os.Args[2:]...))
}
