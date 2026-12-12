// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"golang.org/x/mod/modfile"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// assignments returns every non-comment line of hack/<script> that assigns
// name: `name=…` anywhere a word can start (after whitespace, `;`, `&`, `|`
// or `(`, so `then name=…`, `export a=1 name=…` and an env prefix count), and
// any `${name:=…}` or `${name=…}` expansion. It is a line
// scanner, not a shell parser: `read name`, eval, and assignments built at
// run time are not seen.
func assignments(t *testing.T, script, name string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", script))
	if err != nil {
		t.Fatalf("read hack/%s: %v", script, err)
	}
	q := regexp.QuoteMeta(name)
	assign := regexp.MustCompile(`(?:^|[\s;&|(])` + q + `=`)
	expand := regexp.MustCompile(`\$\{` + q + `:?=`)
	var out []string
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if assign.MatchString(line) || expand.MatchString(line) {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

// pinOf returns the value of the one assignment of name in hack/<script>,
// which must have the form `form` (a regexp with one capture group for the
// value). Any second assignment fails: tried in order, a later line could
// override the one read here.
func pinOf(t *testing.T, script, name, form string) string {
	t.Helper()
	lines := assignments(t, script, name)
	if len(lines) != 1 {
		t.Fatalf("hack/%s assigns %s %d times (%q); want exactly one", script, name, len(lines), lines)
	}
	m := regexp.MustCompile(form).FindStringSubmatch(lines[0])
	if m == nil {
		t.Fatalf("hack/%s assigns %s as %q, not in the expected form", script, name, lines[0])
	}
	return m[1]
}

func libPin(t *testing.T, name string) string {
	q := regexp.QuoteMeta(name)
	return pinOf(t, "lib.sh", name, `^: "\$\{`+q+`:=([^}]+)\}"$`)
}

// TestTheSliceCasesRunTheE2EsAgentgatewayRelease holds the first slice's
// cluster cases to the agentgateway release the operator's e2e runs (pinned in
// hack/lib.sh), as far as a check without a cluster can: an upgrade of lib.sh alone fails
// `make test` until hack/conformance-cluster.sh's default moves with it.
//
// It does NOT run the slice cases. `make conformance-cluster` is not in `make
// test` or ci.yml. Its own workflow, conformance-cluster.yml, runs it on a pull
// request that changes either pin file, weekly and by hand (#179); it is not
// a required check, so whoever moves both defaults should read its result. What this makes impossible is moving the e2e without
// touching the line that names the release the cases are measured at.
func TestTheSliceCasesRunTheE2EsAgentgatewayRelease(t *testing.T) {
	slice := pinOf(t, "conformance-cluster.sh", "SLICE_AGW_VERSION",
		`^SLICE_AGW_VERSION="\$\{SLICE_AGW_VERSION:-([^}]+)\}"$`)
	e2e := libPin(t, "AGW_VERSION")
	if slice != e2e {
		t.Errorf("hack/lib.sh pins agentgateway %s for the e2e, and hack/conformance-cluster.sh measures the "+
			"first slice's cases against %s. The cases pin what the operator's transactions rest "+
			"on (design 03 §8.1), so they must be re-measured at the release the e2e runs: set "+
			"SLICE_AGW_VERSION to %s and run `make conformance-cluster`", e2e, slice, e2e)
	}
}

// TestTheGatewayVersionsArePinnedOnlyInLib keeps hack/lib.sh the one place
// the versions the e2e and quickstart install are set. A second default in a
// script that sources lib.sh is how the e2e once ran 1.5.0 while claiming
// 1.8.1: lib.sh assigned first, and the script's own `${AGW_VERSION:-…}`
// never fired. Any assignment in those scripts fails, as does anything but
// one canonical default in lib.sh. The environment still overrides lib.sh.
func TestTheGatewayVersionsArePinnedOnlyInLib(t *testing.T) {
	for _, name := range []string{"AGW_VERSION", "GWAPI_VERSION"} {
		libPin(t, name)
		for _, script := range []string{"e2e.sh", "quickstart.sh", "upgrade-test.sh"} {
			if lines := assignments(t, script, name); len(lines) > 0 {
				t.Errorf("hack/%s assigns %s (%q); pin it only in hack/lib.sh", script, name, lines)
			}
		}
	}
}

// TestGoModGatewayAPIMatchesLib ensures the sigs.k8s.io/gateway-api Go types
// in go.mod match the Gateway API CRDs installed by hack/lib.sh (GWAPI_VERSION).
// The operator must talk to the CRDs the e2e and quickstart install; a mismatch
// causes drift between compiled types and runtime schema.
func TestGoModGatewayAPIMatchesLib(t *testing.T) {
	// Read GWAPI_VERSION from lib.sh (e.g. "v1.6.0").
	gwapiVersion := libPin(t, "GWAPI_VERSION")

	// Parse go.mod properly: a regexp truncated prerelease versions and
	// could match a comment.
	path := filepath.Join("..", "..", "go.mod")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	f, err := modfile.Parse(path, data, nil)
	if err != nil {
		t.Fatalf("parse go.mod: %v", err)
	}
	gomodVersion := ""
	for _, r := range f.Require {
		if r.Mod.Path == "sigs.k8s.io/gateway-api" {
			gomodVersion = r.Mod.Version
		}
	}
	for _, r := range f.Replace {
		if r.Old.Path == "sigs.k8s.io/gateway-api" {
			t.Fatalf("go.mod replaces sigs.k8s.io/gateway-api (with %s); this check reads the require line and does not model replacements", r.New)
		}
	}
	if gomodVersion == "" {
		t.Fatal("go.mod does not require sigs.k8s.io/gateway-api")
	}

	if gomodVersion != gwapiVersion {
		t.Errorf("go.mod declares sigs.k8s.io/gateway-api %s but hack/lib.sh pins GWAPI_VERSION=%s; "+
			"the Go types must match the CRDs the e2e and quickstart install. Update both together, "+
			"and check .github/dependabot.yml ignores gateway-api minor/major bumps",
			gomodVersion, gwapiVersion)
	}
}
