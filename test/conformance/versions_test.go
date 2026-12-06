// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// defaultOf reads a shell default, at the start of a line, from a script in
// hack/: either `NAME="${NAME:-value}"` or lib.sh's `: "${NAME:=value}"`.
func defaultOf(t *testing.T, script, name string) string {
	t.Helper()
	m := findDefault(t, script, name)
	if m == "" {
		t.Fatalf("hack/%s sets no default for %s", script, name)
	}
	return m
}

// findDefault is defaultOf without the failure: "" when the script sets none.
// It also matches a bare `NAME=value` assignment.
func findDefault(t *testing.T, script, name string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", script))
	if err != nil {
		t.Fatalf("read hack/%s: %v", script, err)
	}
	q := regexp.QuoteMeta(name)
	for _, re := range []string{
		`(?m)^` + q + `="\$\{` + q + `:-([^}]+)\}"`, // NAME="${NAME:-v}"
		`(?m)^: "\$\{` + q + `:=([^}]+)\}"`,         // : "${NAME:=v}"
		`(?m)^` + q + `=["']?([^"'$\s]+)`,           // NAME=v
	} {
		if m := regexp.MustCompile(re).FindSubmatch(body); m != nil {
			return string(m[1])
		}
	}
	return ""
}

// TestTheSliceCasesRunTheE2EsAgentgatewayRelease holds the first slice's
// cluster cases to the agentgateway release the operator's e2e runs (pinned in
// hack/lib.sh), as far as a check without a cluster can: an upgrade of lib.sh alone fails
// `make test` until hack/conformance-cluster.sh's default moves with it.
//
// It does NOT run the slice cases. Nothing does automatically: `make
// conformance-cluster` is in neither `make test` nor CI, so whoever moves both
// defaults must run it. What this makes impossible is moving the e2e without
// touching the line that names the release the cases are measured at.
func TestTheSliceCasesRunTheE2EsAgentgatewayRelease(t *testing.T) {
	slice := defaultOf(t, "conformance-cluster.sh", "SLICE_AGW_VERSION")
	e2e := defaultOf(t, "lib.sh", "AGW_VERSION")
	if slice != e2e {
		t.Errorf("hack/lib.sh pins agentgateway %s for the e2e, and hack/conformance-cluster.sh measures the "+
			"first slice's cases against %s. The cases pin what the operator's transactions rest "+
			"on (design 03 §8.1), so they must be re-measured at the release the e2e runs: set "+
			"SLICE_AGW_VERSION to %s and run `make conformance-cluster`", e2e, slice, e2e)
	}
}

// TestTheGatewayVersionsArePinnedOnlyInLib keeps hack/lib.sh the one default
// for the versions the e2e and quickstart install. A second default in a script
// that sources lib.sh is how the e2e once ran 1.5.0 while claiming 1.8.1: lib.sh
// assigned first, and the script's own `${AGW_VERSION:-…}` never fired.
func TestTheGatewayVersionsArePinnedOnlyInLib(t *testing.T) {
	for _, script := range []string{"e2e.sh", "quickstart.sh", "upgrade-test.sh"} {
		for _, name := range []string{"AGW_VERSION", "GWAPI_VERSION"} {
			if v := findDefault(t, script, name); v != "" {
				t.Errorf("hack/%s sets its own %s (%s); pin it only in hack/lib.sh", script, name, v)
			}
		}
	}
}
