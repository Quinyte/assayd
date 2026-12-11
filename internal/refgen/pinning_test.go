// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package refgen

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// regexpScan is the matcher ScanTestReferences used before #299: one
// `\b(?:reason|ident)\b` per reason, run over every file's full text. It is
// kept here as the oracle the faster matcher must agree with.
func regexpScan(root string, v *Vocabulary, files []string) map[string][]string {
	identOf := map[string]string{}
	for _, rc := range v.ReasonConsts {
		identOf[rc.Value] = rc.Ident
	}
	pats := map[string]*regexp.Regexp{}
	for reason := range v.ReasonsByName {
		alt := regexp.QuoteMeta(reason)
		if id := identOf[reason]; id != "" {
			alt += "|" + regexp.QuoteMeta(id)
		}
		pats[reason] = regexp.MustCompile(`\b(?:` + alt + `)\b`)
	}
	out := map[string][]string{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			panic(err)
		}
		for reason, re := range pats {
			if re.Match(b) {
				out[reason] = append(out[reason], f)
			}
		}
	}
	for reason := range out {
		sort.Strings(out[reason])
	}
	return out
}

// The boundary cases the regexp's \b decided, on a fixture: a reason inside a
// longer identifier, after an underscore or a digit, next to non-ASCII text,
// at the start and end of the file, and by its Reason* identifier.
func TestTheWordRunScanKeepsTheRegexpsWordBoundaries(t *testing.T) {
	v := &Vocabulary{
		ReasonsByName: map[string][]Site{"AuthLock": nil, "AuthLockPending": nil, "Plain": nil, "Edge": nil,
			"Retry:Pending": nil, "ApiOnly": nil},
		ReasonConsts: []ReasonConst{{Ident: "ReasonAuthLock", Value: "AuthLock"},
			{Ident: "ReasonRetryPending", Value: "Retry:Pending"}},
	}
	cases := map[string]string{
		"longer_test.go":     "var _ = AuthLockPendingX // AuthLockPending is named\n",
		"underscore_test.go": "var _ = x_Plain\nvar _ = Plain_y\n",
		"digit_test.go":      "var _ = 9Plain\n",
		"nonascii_test.go":   "// éPlainé\n",
		"ident_test.go":      "var _ = controller.ReasonAuthLock\n",
		"edges_test.go":      "Edge",
		"quoted_test.go":     `var _ = "AuthLock"` + "\n",
		// A reason with a non-word character takes the regexp path: a
		// literal match, an identifier-only match, and a longer non-match.
		"colon_test.go":     `var _ = "Retry:Pending"` + "\n",
		"colonid_test.go":   "var _ = controller.ReasonRetryPending\n",
		"colonlong_test.go": "var _ = \"Retry:PendingX\"\n",
		// api/ is scanned for _test.go files only.
		"../api/x_test.go": "var _ = ApiOnly\n",
		"../api/helper.go": "var _ = ApiOnly\n",
	}
	root := t.TempDir()
	var files []string
	for name, body := range cases {
		p := filepath.Join(root, "test", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if rel, _ := filepath.Rel(root, p); strings.HasSuffix(rel, "_test.go") || strings.HasPrefix(rel, "test"+string(filepath.Separator)) {
			files = append(files, filepath.ToSlash(rel))
		}
	}
	sort.Strings(files)
	got, err := ScanTestReferences(root, v)
	if err != nil {
		t.Fatal(err)
	}
	want := regexpScan(root, v, files)
	for reason := range v.ReasonsByName {
		g := got[reason].Files
		if len(g) == 0 {
			g = nil
		}
		if !reflect.DeepEqual(g, want[reason]) {
			t.Errorf("%s: word-run scan credits %v, regexp scan %v", reason, g, want[reason])
		}
	}
	// And the expected answers, so the oracle itself is held to something.
	for reason, files := range map[string][]string{
		"AuthLock":        {"test/ident_test.go", "test/quoted_test.go"},
		"AuthLockPending": {"test/longer_test.go"},
		"Plain":           {"test/nonascii_test.go"},
		"Edge":            {"test/edges_test.go"},
		"Retry:Pending":   {"test/colon_test.go", "test/colonid_test.go"},
		"ApiOnly":         {"api/x_test.go"},
	} {
		if !reflect.DeepEqual(got[reason].Files, files) {
			t.Errorf("%s is credited to %v, want %v", reason, got[reason].Files, files)
		}
	}
}

// scannedFiles lists, repository-relative, the files ScanTestReferences
// should read: every .go file under test/, and every _test.go file under
// internal/ and api/, outside testdata and internal/refgen. It names its own
// roots rather than reading testTrees, so a root dropped from the scan is not
// dropped from the oracle too.
func scannedFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	for _, tree := range []string{"internal", "api", "test"} {
		err := filepath.Walk(filepath.Join(root, tree), func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			if info.IsDir() {
				if info.Name() == "testdata" || rel == filepath.Join("internal", "refgen") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(p, ".go") && (tree == "test" || strings.HasSuffix(p, "_test.go")) {
				files = append(files, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(files)
	return files
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}
