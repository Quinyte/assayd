// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package refgen

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// repoRoot is where the generator reads its inputs from. The tests run from
// internal/refgen.
const repoRoot = "../.."

// The gate that makes the generated reference honest.
//
// The three prose answers per reason live in reasons.yaml, and nothing in Go
// forces them to exist. This test is what forces it: add a reason to the
// operator without describing it and this fails, so `make unit` fails, so CI
// fails — before `make verify` ever runs the generator. Delete an entry whose
// reason is still set and it fails the same way.
func TestEveryReasonTheOperatorCanSetIsDescribed(t *testing.T) {
	v := vocabulary(t)
	if _, err := loadAnnotations(v); err != nil {
		t.Fatalf("the reference's prose and the operator's code have parted company:\n%v", err)
	}
}

// The CondReason* prefix is recognized in addition to Reason*. Without this,
// constants like CondReasonServiceRecordNotKept would be ignored, and the
// reference would report their values (e.g. RevisionServiceRecordNotKept) as
// "not found by this scan" even when tests assert them.
//
// Mutation (#237 A5): remove the CondReason prefix check in reasonConstants.
func TestCondReasonConstantsAreRecognized(t *testing.T) {
	v := vocabulary(t)
	// CondReasonServiceRecordNotKept is defined in agent_controller.go and
	// asserted in service_record_crd_test.go. It is a real example of a
	// CondReason* constant that the scan must find.
	for _, rc := range v.ReasonConsts {
		if rc.Ident == "CondReasonServiceRecordNotKept" {
			return // found
		}
	}
	t.Error("CondReasonServiceRecordNotKept was not found in ReasonConsts; " +
		"the CondReason* prefix is not recognized by reasonConstants")
}

// The annotation check must happen BEFORE the scan. If both fail, the user
// should see the annotation error (which they can fix in reasons.yaml) rather
// than a scan error (which might be transient or harder to diagnose).
//
// This test verifies the lazy scan ordering is preserved after the refactor:
// renderConditionsVocab calls loadAnnotations before scanRefs().
func TestAnnotationErrorComesBeforeScanError(t *testing.T) {
	// Create a vocabulary with a reason that has no annotation.
	v := &Vocabulary{
		ReasonsByName: map[string][]Site{
			"FakeReasonWithNoAnnotation": {{Condition: "Ready", Reasons: []string{"FakeReasonWithNoAnnotation"}}},
		},
		Conditions: []ConditionType{{Name: "Ready", Reasons: []string{"FakeReasonWithNoAnnotation"}}},
	}

	// A scan func that would fail if called.
	scanErr := fmt.Errorf("simulated scan error")
	scanCalled := false
	scanRefs := func() (map[string]TestReference, error) {
		scanCalled = true
		return nil, scanErr
	}

	err := renderConditionsVocab(v, scanRefs, t.TempDir())

	// The annotation error should be reported, not the scan error.
	if err == nil {
		t.Fatal("expected an error from loadAnnotations, got nil")
	}
	if strings.Contains(err.Error(), "simulated scan error") {
		t.Error("scan error was reported; annotation error should come first")
	}
	if !strings.Contains(err.Error(), "FakeReasonWithNoAnnotation") {
		t.Errorf("expected annotation error mentioning the missing reason, got: %v", err)
	}
	if scanCalled {
		t.Error("scanRefs was called despite annotation error; scan should be lazy")
	}
}

// createOrderingFixture builds an isolated fixture (under t.TempDir()) with:
// - Minimal api/v1alpha1 and internal/controller packages
// - A dangling symlink in test/ (would trigger scan error if reached)
//
// The fixture does NOT have all k8s.io dependencies, so ExtractVocabulary may
// fail during type-checking. The tests verify that if extraction fails, it's
// NOT because of a scan error (which would indicate eager scanning).
func createOrderingFixture(t *testing.T) string {
	t.Helper()
	fixture := t.TempDir()

	// Create minimal go.mod.
	gomod := `module github.com/Quinyte/assayd

go 1.26.0
`
	if err := os.WriteFile(filepath.Join(fixture, "go.mod"), []byte(gomod), 0644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	// Create api/v1alpha1 with a ConditionType (no external deps).
	apiDir := filepath.Join(fixture, "api", "v1alpha1")
	if err := os.MkdirAll(apiDir, 0755); err != nil {
		t.Fatalf("create api dir: %v", err)
	}
	apiCode := `package v1alpha1

// ConditionType is the type name for a condition.
type ConditionType string

// Condition types.
const CondReady ConditionType = "Ready"

// designConditions returns the designed conditions.
func designConditions() []ConditionType { return []ConditionType{CondReady} }
`
	if err := os.WriteFile(filepath.Join(apiDir, "conditions.go"), []byte(apiCode), 0644); err != nil {
		t.Fatalf("write api: %v", err)
	}

	// Create internal/controller (minimal, no external deps).
	ctrlDir := filepath.Join(fixture, "internal", "controller")
	if err := os.MkdirAll(ctrlDir, 0755); err != nil {
		t.Fatalf("create controller dir: %v", err)
	}
	ctrlCode := `package controller

func init() {}
`
	if err := os.WriteFile(filepath.Join(ctrlDir, "agent.go"), []byte(ctrlCode), 0644); err != nil {
		t.Fatalf("write controller: %v", err)
	}

	// Create test/ with a dangling symlink (would cause scan error if reached).
	testDir := filepath.Join(fixture, "test")
	if err := os.MkdirAll(testDir, 0755); err != nil {
		t.Fatalf("create test dir: %v", err)
	}
	dangling := filepath.Join(testDir, "dangling.go")
	if err := os.Symlink("/nonexistent/path", dangling); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	return fixture
}

// Test through the PUBLIC Dump entry point with an isolated fixture.
// The fixture is completely under t.TempDir() — nothing is written to the
// real checkout, so concurrent runs cannot collide.
//
// The fixture has a dangling symlink in test/. Extraction succeeds, the
// header and Sites are printed, and then the lazy scan fails on the symlink.
// An eager scan (no header) and a fixture whose extraction fails (no scan
// error) each fail this test.
func TestPublicDumpPrintsDiagnosticsBeforeScanError(t *testing.T) {
	fixture := createOrderingFixture(t)

	var buf bytes.Buffer
	err := Dump(fixture, &buf)

	// We expect an error (the fixture won't fully pass).
	if err == nil {
		t.Fatal("expected an error, got nil")
	}

	// The fixture's outcome is fixed: extraction succeeds, the header is
	// printed, then the lazy scan meets the dangling symlink. Both halves are
	// required, so an eager scan (no header) and an extraction failure (no
	// scan error) each fail this test.
	if !strings.Contains(err.Error(), "dangling.go") || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("want the scan error on test/dangling.go; got %v", err)
	}
	if !strings.Contains(buf.String(), "condition types") {
		t.Errorf("scan error with no header printed first; the scan ran before the Sites: %q", buf.String())
	}
}

// Test through the PUBLIC renderConditions entry point with an isolated fixture
// under t.TempDir(), so nothing is written to the real checkout. Extraction
// succeeds and the annotation check fails, because the fixture's controller
// writes none of the reasons reasons.yaml describes; that error must be
// reported, not the scan error on the fixture's dangling symlink.
func TestPublicRenderConditionsReportsTheAnnotationErrorNotTheScanError(t *testing.T) {
	fixture := createOrderingFixture(t)

	err := renderConditions(fixture, t.TempDir())
	if err == nil {
		t.Fatal("expected an error, got nil")
	}

	// The fixture's outcome is fixed: extraction succeeds and the annotation
	// check fails, because the fixture's controller writes none of the reasons
	// reasons.yaml describes. That error must win over the dangling symlink,
	// so an eager scan, and a fixture whose extraction fails, each fail here.
	if strings.Contains(err.Error(), "no such file") {
		t.Fatalf("the scan error was reported; the annotation check must run first: %v", err)
	}
	if !strings.Contains(err.Error(), "reasons.yaml and internal/controller disagree") {
		t.Fatalf("want the annotation error; got %v", err)
	}
}

// A reason the extractor cannot fold is a hole in the published vocabulary: the
// page would describe every reason but that one, and say nothing about the gap
// unless someone read the honesty note. The extractor reports such sites rather
// than dropping them; this holds the count at zero, so that a new call site
// shaped in a way the resolver cannot follow is a test failure and not a silent
// omission.
func TestTheExtractorFoldsEveryConditionWrite(t *testing.T) {
	v := vocabulary(t)
	var bad []string
	for _, s := range v.Sites {
		if s.Resolution == Unresolved {
			bad = append(bad, s.Condition+" at "+s.File+" reason "+s.Expr)
		}
	}
	if len(bad) > 0 {
		t.Fatalf("%d condition write(s) have a reason the generator could not fold, so the "+
			"published vocabulary is incomplete by exactly those rows:\n  %s",
			len(bad), strings.Join(bad, "\n  "))
	}
	if len(v.Sites) == 0 {
		t.Fatal("no condition writes found at all; the extractor is not looking where it thinks it is")
	}
}

// Reasons are resolved by VARIABLE, not by name.
//
// reconcileRuntime declares a local called `reason` more than once, in separate
// blocks, for unrelated causes. An earlier draft resolved by name and unioned
// them, which published MaterialUnavailable as something PolicyApplyIncomplete
// could carry and RouteApplyFailed as something RevisionMaterialUnavailable
// could — a reference naming a plausible cause that was never checked, which is
// the failure AGENTS.md rule 8 names, one level up from the operator.
//
// This asserts the narrow set, so widening it fails rather than passing quietly.
func TestReasonsResolveByVariableAndNotByName(t *testing.T) {
	v := vocabulary(t)
	got := reasonsOf(t, v, "RevisionMaterialUnavailable")
	want := map[string]bool{"MaterialUnavailable": true, "MaterialInvalid": true}
	if len(got) != len(want) {
		t.Fatalf("RevisionMaterialUnavailable carries %v; it is written from one local whose only "+
			"assignments are MaterialUnavailable and MaterialInvalid", got)
	}
	for _, r := range got {
		if !want[r] {
			t.Errorf("RevisionMaterialUnavailable must not carry %q: that reason belongs to a "+
				"different local of the same name in the same function", r)
		}
	}
}

// A struct-field reason is narrowed through the function that BUILT the value.
//
// PolicyCompileFailed's reason arrives as `fails[0].reason`, a failure.reason
// like any other. Answering it from every write to failure.reason anywhere in
// the package would say this condition can carry ServingRouteNotAccepted, which
// it cannot; answering it from compileFailures, which built the slice, gives
// the three it really can.
func TestAFieldReasonIsNarrowedThroughItsProducer(t *testing.T) {
	v := vocabulary(t)
	got := reasonsOf(t, v, "PolicyCompileFailed")
	want := map[string]bool{
		"AuthInputAbsent": true, "AuthTransitionNotBuilt": true, "ConcernNotBuilt": true,
	}
	if len(got) != len(want) {
		t.Fatalf("PolicyCompileFailed carries %v; compileFailures builds exactly %d", got, len(want))
	}
	for _, r := range got {
		if !want[r] {
			t.Errorf("PolicyCompileFailed must not carry %q: nothing compileFailures builds "+
				"carries that reason", r)
		}
	}
}

// The test-reference scan is what the "no test names this reason" list rests
// on, and an over-eager matcher would shrink that list and make the page claim
// coverage it does not have.
//
// Several reasons CONTAIN another as a substring — `EnvSourceUnresolved`
// contains `Unresolved` — so a matcher without word boundaries credits the
// inner one everywhere the outer one is mentioned. The first version of this
// test only counted referenced-versus-unreferenced, and the independent review
// removed the boundaries and still got `ok`, with the headline count moving
// 17 → 14 underneath it. So this now drives the matcher over a SYNTHETIC corpus
// that names only the outer reasons, where the inner one being credited is
// unambiguous.
func TestTheTestReferenceScanMatchesOnWordBoundaries(t *testing.T) {
	v := vocabulary(t)

	var inner, outer []string
	seen := map[string]bool{}
	for a := range v.ReasonsByName {
		for b := range v.ReasonsByName {
			if a != b && strings.Contains(b, a) && !seen[a] {
				seen[a] = true
				inner = append(inner, a)
				outer = append(outer, b)
			}
		}
	}
	if len(inner) == 0 {
		t.Fatal("no reason contains another as a substring, so this test proves nothing; if the " +
			"vocabulary really has no such pair, delete it rather than leaving it passing vacuously")
	}

	root := t.TempDir()
	dir := filepath.Join(root, "test")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var corpus strings.Builder
	corpus.WriteString("package fixture\n\n// Names only the OUTER reasons.\nvar _ = []string{\n")
	for _, o := range outer {
		corpus.WriteString("\t\"" + o + "\",\n")
	}
	corpus.WriteString("}\n")
	if err := os.WriteFile(filepath.Join(dir, "fixture_test.go"), []byte(corpus.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	refs, err := ScanTestReferences(root, v)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	for i, in := range inner {
		if n := len(refs[in].Files); n != 0 {
			t.Errorf("%q was credited to %d file(s) by a corpus that names only %q — the matcher is "+
				"matching a substring, so the unpinned list is shorter than the truth",
				in, n, outer[i])
		}
	}
	for _, o := range outer {
		if len(refs[o].Files) == 0 {
			t.Errorf("%q was NOT credited by a corpus that names it; the matcher matches nothing", o)
		}
	}

	// And over the real repository, both halves must be non-empty: all-referenced
	// means the matcher matches anything, none-referenced means it matches
	// nothing, and either way the published list is worthless.
	real := testRefs(t)
	if len(real) != len(v.ReasonsByName) {
		t.Fatalf("scanned %d reasons, the operator can set %d", len(real), len(v.ReasonsByName))
	}
	var referenced, unreferenced int
	for _, tr := range real {
		if len(tr.Files) > 0 {
			referenced++
		} else {
			unreferenced++
		}
	}
	if referenced == 0 || unreferenced == 0 {
		t.Fatalf("the scan found %d referenced and %d unreferenced reasons; one of those being zero "+
			"means the matcher is broken, not that the repository changed", referenced, unreferenced)
	}
}

// Every in-page link this generator emits must land, and two headings must not
// slug alike. The first version shipped 51 dead anchors — 23 index entries for
// condition types it gave no section, and 28 chart keys slugged by an algorithm
// no renderer uses — so the check now runs inside write() and this pins that it
// really refuses.
func TestABrokenAnchorIsRefusedRatherThanWritten(t *testing.T) {
	if err := checkAnchors("x.md", "## A heading\n\n[ok](#a-heading)\n"); err != nil {
		t.Fatalf("a link that lands was refused: %v", err)
	}
	if err := checkAnchors("x.md", "## A heading\n\n[dead](#no-such-thing)\n"); err == nil {
		t.Error("a link to an anchor the page does not have was accepted")
	}
	// github-slugger drops dots and backticks rather than turning them into
	// hyphens: `gateway.enabled` is #gatewayenabled, never #gateway-enabled.
	if got := anchor("gateway.enabled"); got != "gatewayenabled" {
		t.Errorf("anchor(\"gateway.enabled\") = %q, want %q — links in the chart index are dead "+
			"on GitHub with any other answer", got, "gatewayenabled")
	}
	if err := checkAnchors("x.md", "## Same\n\n## Same\n"); err == nil {
		t.Error("two headings that slug alike were accepted; every link to the second lands on the first")
	}
}

// Nothing about the machine that ran the generator may reach a public page.
//
// Generators embed source paths by habit, and this repository's reference is
// published. The check is on the OUTPUT, not on the generator, because that is
// where the leak would appear.
func TestTheGeneratedReferenceCarriesNoLocalPath(t *testing.T) {
	// The home-directory names are alternated rather than written out one by
	// one, so that this line does not itself match the repository's own "no
	// absolute path in a committed file" grep and turn the guard into noise.
	leak := regexp.MustCompile(`(?i)/(Users|home|private|var/folders)/`)
	dir := filepath.Join(repoRoot, "docs", "reference")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v — run `make reference`", dir, err)
	}
	var seen int
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		seen++
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if leak.MatchString(line) {
				t.Errorf("%s:%d carries a filesystem path from the machine that generated it:\n  %s",
					e.Name(), i+1, strings.TrimSpace(line))
			}
		}
	}
	if seen < 3 {
		t.Fatalf("found %d generated page(s) under docs/reference; expected the three the "+
			"generator writes", seen)
	}
}

// Two generations of unchanged inputs must be byte-identical, or `make verify`
// fails for whoever runs it second and the drift check becomes noise people
// learn to re-run until it passes.
//
// This test does TWO INDEPENDENT end-to-end generations (fresh extract + fresh
// scan + render) BACK-TO-BACK. It does NOT reuse the memoized generation for
// the comparison, because other tests may consume extractions before this one
// runs, making the extraction count non-deterministic. By doing two consecutive
// fresh generations, the test is immune to extraction count from other tests.
//
// The memoized generation is still populated (for other read-only tests) but
// is not used in the determinism comparison itself.
func TestGenerationIsDeterministic(t *testing.T) {
	// Populate the memoized generation for other tests that need it.
	// This is not used in the comparison below.
	firstGen(t)

	// Generation A: fresh extraction + scan + render.
	a := t.TempDir()
	if err := renderValues(repoRoot, a); err != nil {
		t.Fatalf("render values (A): %v", err)
	}
	if err := renderConditions(repoRoot, a); err != nil {
		t.Fatalf("render conditions (A): %v", err)
	}

	// Generation B: another fresh extraction + scan + render, immediately after A.
	// If the pipeline is deterministic, A and B must be identical.
	b := t.TempDir()
	if err := renderValues(repoRoot, b); err != nil {
		t.Fatalf("render values (B): %v", err)
	}
	if err := renderConditions(repoRoot, b); err != nil {
		t.Fatalf("render conditions (B): %v", err)
	}

	for _, name := range []string{"helm-values.md", "conditions.md"} {
		x, err := os.ReadFile(filepath.Join(a, name))
		if err != nil {
			t.Fatal(err)
		}
		y, err := os.ReadFile(filepath.Join(b, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(x) != string(y) {
			t.Errorf("%s differs between two generations of the same inputs", name)
		}
	}
}

// The committed pages must equal a fresh generation — the same property `make
// verify` enforces, asserted here too so that `make unit` catches it without a
// working crdoc install. crd-agent.md is not covered: it needs the pinned
// binary, and `make verify` is where that is checked.
//
// Uses the memoized first generation from firstGenFile, shared with
// TestGenerationIsDeterministic.
func TestTheCommittedReferenceMatchesAFreshGeneration(t *testing.T) {
	for _, name := range []string{"helm-values.md", "conditions.md"} {
		fresh := firstGenFile(t, name)
		committed, err := os.ReadFile(filepath.Join(repoRoot, "docs", "reference", name))
		if err != nil {
			t.Fatalf("read the committed %s: %v — run `make reference`", name, err)
		}
		if string(fresh) != string(committed) {
			t.Errorf("docs/reference/%s is stale: it differs from what the generator writes today. "+
				"Run `make reference` and commit.", name)
		}
	}
}

// A generator nobody runs is worse than no generator: its output reads as
// current and is not. This holds the WIRING — not the generator — so that
// removing `make reference` from `make verify`, or dropping docs/reference from
// the paths it compares, fails a test rather than quietly turning the drift
// check off.
func TestTheDriftCheckIsWiredIntoVerify(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	mk := string(b)

	// SOURCE WIRING CHECK: Parse the verify target's recipe only.
	// Find `verify:` and extract tab-indented lines. Non-tab lines that are
	// comments (start with #) are skipped even inside the recipe; non-tab
	// lines that are not comments end the recipe.
	verifyIdx := strings.Index(mk, "\nverify:")
	if verifyIdx < 0 {
		t.Fatal("no verify: target in Makefile")
	}
	var recipe []string
	lines := strings.Split(mk[verifyIdx+1:], "\n")
	for i, line := range lines {
		if i == 0 {
			continue // skip the "verify:" line itself
		}
		if strings.HasPrefix(line, "\t") {
			if !strings.HasPrefix(strings.TrimSpace(line), "#") {
				recipe = append(recipe, line)
			}
		} else if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") {
			// non-tab comment line: allowed even inside recipe
			continue
		} else {
			// The first non-tab, non-comment line ends the recipe, even before
			// any recipe line: a prerequisite-only verify must not borrow the
			// next target's recipe.
			break
		}
	}
	if len(recipe) == 0 {
		t.Fatal("no recipe lines found under `verify:`")
	}

	// Find the exact `@?$(MAKE) reference` line, rejecting if the previous
	// recipe line ends in `\` (would be a continuation, not a standalone command).
	found := false
	for i, line := range recipe {
		trimmed := strings.TrimSpace(line)
		if trimmed == "$(MAKE) reference" || trimmed == "@$(MAKE) reference" {
			if i > 0 && strings.HasSuffix(strings.TrimSpace(recipe[i-1]), "\\") {
				t.Error("`$(MAKE) reference` appears to be a continuation of the previous line")
			}
			found = true
			break
		}
	}
	if !found {
		t.Error("`make verify` does not contain the exact recipe line `@$(MAKE) reference`; " +
			"docs/reference/ would not regenerate")
	}
	// The path must be in the argument list of the porcelain comparison, not
	// merely somewhere in the block. crd-agent.md is covered by NOTHING else:
	// TestTheCommittedReferenceMatchesAFreshGeneration excludes it by design,
	// so without this argument a hand-edited CRD reference reaches main.
	body := strings.Join(recipe, "\n")
	compare := regexp.MustCompile(`(?m)^\t.*--porcelain\b[^\n]*\bdocs/reference\b`)
	if !compare.MatchString(body) {
		t.Errorf("`make verify` does not pass docs/reference to its --porcelain comparison, so a "+
			"reference that regenerated differently — crd-agent.md included, which nothing else "+
			"checks — would pass CI. Recipe:\n%s", body)
	}
	if !strings.Contains(mk, "\nreference:") {
		t.Error("there is no `make reference` target")
	}

	// An EXACT version, not a column position. The first version of this test
	// asked for the literal "CRDOC_VERSION            ?= " — twelve spaces — so
	// `CRDOC_VERSION            ?= latest` passed, which is verbatim the failure
	// its own message describes, and a correctly pinned but re-aligned
	// `CRDOC_VERSION ?= v0.6.4` failed with a message that was then false.
	pinned := regexp.MustCompile(`(?m)^CRDOC_VERSION\s*\?=\s*v\d+\.\d+\.\d+\s*$`)
	if !pinned.MatchString(mk) {
		t.Error("crdoc is not pinned to an exact vMAJOR.MINOR.PATCH; a generator whose output " +
			"depends on when it ran makes `make verify` fail for whoever picks up a new version first")
	}
}

// Two honesty mechanisms shipped WRITE-ONLY in the first version: the count of
// conditions re-asserted from an earlier pass, and the mark on a struct reason
// field whose writes did not all fold. Both were computed, neither was
// rendered, and the package doc promised both. The independent review found
// them. These pin the rendering, so deleting it fails rather than quietly
// restoring a page that over-claims.
func TestTheHonestyMechanismsAreRendered(t *testing.T) {
	v := vocabulary(t)
	if v.CarrySites == 0 {
		t.Fatal("no conditionSet.carry sites found; the extractor counts them and there are some, " +
			"so the counter is broken")
	}
	page := conditionsPage(t)
	if !strings.Contains(page, "re-assert a condition an EARLIER pass stored") {
		t.Error("the page does not say that some conditions are re-asserted rather than decided, " +
			"though the generator counts those sites")
	}

	// The open-field mark: pinned on the renderer, because producing a genuinely
	// open field needs a change in internal/controller that this test cannot
	// make. What is asserted is that an open row READS differently from a closed
	// one — so the mark cannot be silently dropped.
	open := resolutionNote(Site{Resolution: ResolvedField, Expr: "w.reason",
		Reasons: []string{"A", "B"}, FieldOpen: true})
	closed := resolutionNote(Site{Resolution: ResolvedField, Expr: "w.reason",
		Reasons: []string{"A", "B"}})
	if open == closed {
		t.Error("a call site whose reason field has unfolded writes reads exactly like one whose " +
			"set is closed, so the page presents a partial set as the whole one")
	}
	if !strings.Contains(open, "NOT necessarily all") {
		t.Errorf("an open field row does not say its set may be incomplete: %q", open)
	}
}

// The front matter of every committed page must PARSE, and carry a title.
//
// The first attempt at front matter emitted bare scalars, and one description
// contains ": " — YAML reads that as a nested mapping key. `make reference`,
// `make verify` and `make unit` were all green on a page no site could load,
// because reproducible invalid YAML is still reproducible; the only thing that
// caught it was a docs-site build in another repository. Nothing in this one
// had ever parsed what it wrote.
func TestTheFrontMatterOfEveryPageIsValidYAML(t *testing.T) {
	dir := filepath.Join(repoRoot, "docs", "reference")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v — run `make reference`", dir, err)
	}
	var seen int
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		seen++
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		// INDEPENDENTLY of the gate: this test splits the block itself and
		// decodes with sigs.k8s.io/yaml, which goes through go-yaml v2 and a
		// JSON round-trip, while FrontMatter uses go-yaml v3 directly. Calling
		// FrontMatter here would have been the same code and the same library
		// as checkFrontMatter, so a bug in its block-splitting would have been
		// invisible to both — the shape this whole round is about.
		fm, err := independentFrontMatter(string(b))
		if err != nil {
			t.Errorf("%s: %v", e.Name(), err)
			continue
		}
		title, _ := fm["title"].(string)
		if strings.TrimSpace(title) == "" {
			t.Errorf("%s has no `title`, which is the one field an Astro content collection requires",
				e.Name())
		}
		// And the two readings must AGREE. A divergence means one of them is
		// wrong about what a site would load.
		viaGate, err := FrontMatter(string(b))
		if err != nil {
			t.Errorf("%s parses independently but not through FrontMatter: %v", e.Name(), err)
			continue
		}
		if got, _ := viaGate["title"].(string); got != title {
			t.Errorf("%s: the gate reads title %q, an independent parse reads %q", e.Name(), got, title)
		}
	}
	if seen < 3 {
		t.Fatalf("found %d page(s) under docs/reference; expected the three the generator writes", seen)
	}

	// And the emitter must survive the characters that broke it, plus the ones
	// that would break it next. The two at the top are the ones that could end
	// the block early and put the rest of a title into the document body.
	for _, s := range []string{
		`---`, "before\n---\nafter",
		`a: b`, `ends with colon: `, `he said "hi"`, `back\slash`, "line\nbreak",
		`#hash`, `- dash`, `{brace}`, `[bracket]`, `%YAML 1.2 thing`, `@reserved`,
		"`backticked`", `true`, `null`, `0755`, "tab\there", "carriage\rreturn",
		"line separator", strings.Repeat("long ", 1200),
	} {
		page := frontMatter(s, s) + "\nbody\n"
		fm, err := FrontMatter(page)
		if err != nil {
			t.Errorf("front matter with title %q does not parse through the gate: %v", s, err)
			continue
		}
		got, _ := fm["title"].(string)
		if got != s {
			t.Errorf("title round-tripped through the gate as %q, want %q", got, s)
		}
		// And the same block through a different YAML implementation, because
		// agreeing with itself proves nothing.
		ind, err := independentFrontMatter(page)
		if err != nil {
			t.Errorf("front matter with title %q does not parse independently: %v", s, err)
			continue
		}
		if indTitle, _ := ind["title"].(string); indTitle != got {
			t.Errorf("for title %q the gate reads %q and an independent parser reads %q",
				s, got, indTitle)
		}
	}
}

// independentFrontMatter splits and decodes a page's front matter WITHOUT using
// any of the generator's own code.
//
// sigs.k8s.io/yaml rather than go.yaml.in/yaml/v3: it decodes through go-yaml
// v2 and a JSON round-trip, so this is a different implementation and not the
// same library called twice. The split is done here for the same reason — the
// gate's own block-splitting is part of what is under test.
func independentFrontMatter(page string) (map[string]any, error) {
	lines := strings.Split(page, "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return nil, fmt.Errorf("the page does not open with a `---` line")
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if lines[i] == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, fmt.Errorf("the front matter block is never closed")
	}
	var out map[string]any
	block := strings.Join(lines[1:end], "\n")
	if err := sigsyaml.Unmarshal([]byte(block), &out); err != nil {
		return nil, fmt.Errorf("an independent parser rejects the front matter: %w", err)
	}
	return out, nil
}

// The CRD page must carry every rule UNDER THE NODE IT BELONGS TO.
//
// Agent.spec.llm.fallback and Agent.spec.llm.providers[index] are the same Go
// struct, so their rules are byte-identical. A gate that asked whether a rule
// appeared anywhere on the page passed with every `providers` node deleted —
// the twin's text satisfied it — and the page then announced a rule count that
// was false about the CRD. That duplication is what hid the original blocker,
// so this drives the mutation that defeated the first gate.
func TestARuleMissingFromItsOwnNodeIsRefused(t *testing.T) {
	src := filepath.Join(repoRoot, CRDSource)
	rules, err := celRules(src)
	if err != nil {
		t.Fatalf("read the CRD: %v", err)
	}
	if len(rules) == 0 {
		t.Fatal("no CEL rules found in the CRD; this test would pass by having nothing to check")
	}

	page, err := os.ReadFile(filepath.Join(repoRoot, "docs", "reference", "crd-agent.md"))
	if err != nil {
		t.Fatalf("read the committed page: %v — run `make reference`", err)
	}
	if err := verifyEveryRuleIsPublished(string(page), src); err != nil {
		t.Fatalf("the committed CRD reference does not publish every rule under its own node:\n%v", err)
	}

	// Delete one node's section and the gate must object, even though its twin
	// still carries identical text elsewhere on the page.
	var twin string
	for _, r := range rules {
		if strings.Contains(r.Node, "providers") {
			twin = r.Node
			break
		}
	}
	if twin == "" {
		t.Skip("no providers node in this CRD; the duplication this guards is not present")
	}
	cut := dropSection(string(page), celHeading(twin))
	if cut == string(page) {
		t.Fatalf("could not find %q to remove; this test is not testing what it says", celHeading(twin))
	}
	if err := verifyEveryRuleIsPublished(cut, src); err == nil {
		t.Errorf("a page with %s removed entirely passed the gate — its rules are byte-identical to "+
			"another node's, which is exactly how the original omission hid", twin)
	}
}

// The census check must be scoped and unique, because taking the first match
// over the whole page failed in BOTH directions.
//
// A decoy carrying the true numbers, placed before the real sentence, was
// validated while the sentence a reader gets went unchecked — a silent false
// pass. And a CEL message containing the census pattern renders in the field
// tables, which sit EARLIER in the page than the rule section, so it matched
// first and a correct page was refused under a cause that was never true —
// rule 8, in the gate built to catch rule-8 defects.
func TestTheCensusIsReadFromTheRuleSectionAndOnlyOnce(t *testing.T) {
	src := filepath.Join(repoRoot, CRDSource)
	rules, err := celRules(src)
	if err != nil {
		t.Fatalf("read the CRD: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(repoRoot, "docs", "reference", "crd-agent.md"))
	if err != nil {
		t.Fatalf("read the committed page: %v — run `make reference`", err)
	}
	page := string(b)
	if err := verifyCensus(page, rules); err != nil {
		t.Fatalf("the committed page's census does not check out: %v", err)
	}

	truth := fmt.Sprintf("All %d `x-kubernetes-validations` rules in the CRD, on all %d schema nodes",
		len(rules), countNodes(rules))
	lie := fmt.Sprintf("All %d `x-kubernetes-validations` rules in the CRD, on all %d schema nodes",
		len(rules)+7, countNodes(rules)+3)

	// A decoy INSIDE the section must be refused rather than validated in place
	// of the real sentence.
	decoyed := strings.Replace(page, celSectionHeading, celSectionHeading+"\n\n"+truth, 1)
	decoyed = strings.Replace(decoyed, truth+" that carry any.", lie+" that carry any.", 1)
	if err := verifyCensus(decoyed, rules); err == nil {
		t.Error("a page carrying a decoy census before a lying one passed; the gate is checking " +
			"whichever sentence comes first rather than the one a reader gets")
	}

	// A CEL MESSAGE containing the census pattern must not be mistaken for the
	// census — not in the field tables, and not in the rule section, which
	// renders every message. This is the case that would otherwise refuse a
	// correct page and cost a contributor an afternoon.
	before := strings.Index(page, celSectionHeading)
	if before < 0 {
		t.Fatal("the committed page has no rule section")
	}
	inTables := page[:before] + "> " + lie + " that carry any.\n\n" + page[before:]
	if err := verifyCensus(inTables, rules); err != nil {
		t.Errorf("a page whose FIELD TABLES contain the census pattern was refused, though its own "+
			"census is correct: %v", err)
	}
	firstNode := strings.Index(page, "\n### Rules on ")
	if firstNode < 0 {
		t.Fatal("the committed page's rule section has no per-node heading")
	}
	// INSIDE the first node's body, which is where a rendered message actually
	// sits. Putting it above the heading would be putting it in the preamble,
	// where no message ever appears.
	bodyStart := firstNode + 1 + strings.Index(page[firstNode+1:], "\n")
	inRuleBody := page[:bodyStart] + "\n\n> " + lie + " that carry any.\n" + page[bodyStart:]
	if err := verifyCensus(inRuleBody, rules); err != nil {
		t.Errorf("a page whose RULE SECTION quotes a message containing the census pattern was "+
			"refused, though its own census is correct: %v", err)
	}
}

// The message transformation must round-trip, not merely not shrink.
//
// A length bound was the first attempt at this and it only covered shortening:
// reversing the rendered bytes preserves length and corrupts every message,
// and widening a character grows it. escapeMD is invertible, so the exact
// property costs the same few lines.
func TestTheMessageTransformationRoundTrips(t *testing.T) {
	for _, msg := range []string{
		"plain", "a > b", "a < b", "a & b", "&lt; literal", "&amp;", "<registry>[:port]",
		"line\nbreak", "em — dash", "", "&&&", "<<>>", "a &lt; b &gt; c",
	} {
		if got, want := unescapeMD(renderedMessage(msg)), strings.ReplaceAll(msg, "\n", " "); got != want {
			t.Errorf("renderedMessage(%q) does not round-trip: un-escaped to %q, want %q", msg, got, want)
		}
	}
	// And the mangles a length bound let through must now fail it.
	for name, mangle := range map[string]func(string) string{
		"reversed":  func(s string) string { r := []byte(s); slices.Reverse(r); return string(r) },
		"widened":   func(s string) string { return strings.ReplaceAll(s, "—", "-----") },
		"truncated": func(s string) string { return s[:min(len(s), 12)] },
	} {
		const msg = "an Agent name must be at most 52 characters — the operator appends a suffix"
		if mangled := mangle(renderedMessage(msg)); unescapeMD(mangled) == strings.ReplaceAll(msg, "\n", " ") {
			t.Errorf("a %s message still round-trips, so the gate would publish it", name)
		}
	}
}

// dropSection removes one `### ` section, heading and body.
func dropSection(page, heading string) string {
	i := strings.Index(page, heading)
	if i < 0 {
		return page
	}
	rest := page[i+len(heading):]
	end := len(rest)
	for _, mark := range []string{"\n### ", "\n## ", "\n# "} {
		if j := strings.Index(rest, mark); j >= 0 && j < end {
			end = j
		}
	}
	return page[:i] + rest[end:]
}

// ============================================================================
// Test-side memoization.
//
// The extraction type-checks two packages with their dependencies, which is
// under a second normally and over a minute under -race. The reference scan
// walks every test file and runs one regex per reason over each — also tens
// of seconds under -race.
//
// Tests that only READ the vocabulary or the scan results share the first
// extraction through these helpers. TestGenerationIsDeterministic is the
// exception: it must do TWO INDEPENDENT end-to-end generations to verify
// that the pipeline is deterministic. It uses firstGenDir for one and does
// a second fresh call for the other.
// ============================================================================

var (
	// First extraction — shared by vocabulary(t) and firstGen.
	vocabOnce sync.Once
	vocabVal  *Vocabulary
	vocabErr  error

	// First reference scan — shared by testRefs(t) and firstGen.
	refsOnce sync.Once
	refsVal  map[string]TestReference
	refsErr  error

	// First full generation (extract + scan + render) — cached file contents.
	// Used by TestGenerationIsDeterministic (as one of its two generations) and
	// by read-only tests like TestTheCommittedReferenceMatchesAFreshGeneration.
	// Caches rendered bytes rather than a temp dir to avoid leaking directories.
	gen1Once       sync.Once
	gen1Values     []byte // helm-values.md content
	gen1Conditions []byte // conditions.md content
	gen1Err        error
)

func vocabulary(t *testing.T) *Vocabulary {
	t.Helper()
	vocabOnce.Do(func() { vocabVal, vocabErr = ExtractVocabulary(repoRoot) })
	if vocabErr != nil {
		t.Fatalf("extract: %v", vocabErr)
	}
	return vocabVal
}

func testRefs(t *testing.T) map[string]TestReference {
	t.Helper()
	v := vocabulary(t) // ensure vocab is extracted first
	refsOnce.Do(func() { refsVal, refsErr = ScanTestReferences(repoRoot, v) })
	if refsErr != nil {
		t.Fatalf("scan: %v", refsErr)
	}
	return refsVal
}

// firstGen populates the cached first generation (helm-values.md and conditions.md).
// It uses memoized vocabulary and refs to avoid redundant extraction.
func firstGen(t *testing.T) {
	t.Helper()
	refs := testRefs(t) // also ensures vocab is extracted
	gen1Once.Do(func() {
		dir, err := os.MkdirTemp("", "refgen-test-gen1-*")
		if err != nil {
			gen1Err = fmt.Errorf("create temp dir: %w", err)
			return
		}
		defer func() { _ = os.RemoveAll(dir) }() // clean up immediately after reading contents

		if err := renderValues(repoRoot, dir); err != nil {
			gen1Err = fmt.Errorf("render values: %w", err)
			return
		}
		// Use pre-extracted vocabulary and refs to avoid redundant extraction.
		// The lazy func returns memoized refs.
		if err := renderConditionsVocab(vocabVal, func() (map[string]TestReference, error) {
			return refs, nil
		}, dir); err != nil {
			gen1Err = fmt.Errorf("render conditions: %w", err)
			return
		}

		gen1Values, err = os.ReadFile(filepath.Join(dir, "helm-values.md"))
		if err != nil {
			gen1Err = fmt.Errorf("read helm-values.md: %w", err)
			return
		}
		gen1Conditions, err = os.ReadFile(filepath.Join(dir, "conditions.md"))
		if err != nil {
			gen1Err = fmt.Errorf("read conditions.md: %w", err)
			return
		}
	})
	if gen1Err != nil {
		t.Fatalf("first generation: %v", gen1Err)
	}
}

// firstGenFile returns the cached content of the named file from the first generation.
func firstGenFile(t *testing.T, name string) []byte {
	t.Helper()
	firstGen(t)
	switch name {
	case "helm-values.md":
		return gen1Values
	case "conditions.md":
		return gen1Conditions
	default:
		t.Fatalf("unknown file %q in first generation", name)
		return nil
	}
}

func conditionsPage(t *testing.T) string {
	t.Helper()
	return string(firstGenFile(t, "conditions.md"))
}

func reasonsOf(t *testing.T, v *Vocabulary, condition string) []string {
	t.Helper()
	for _, c := range v.Conditions {
		if c.Name == condition {
			if len(c.Reasons) == 0 {
				t.Fatalf("%s has no reasons; the extractor found no write of it", condition)
			}
			return c.Reasons
		}
	}
	t.Fatalf("%s is not a declared condition type", condition)
	return nil
}
