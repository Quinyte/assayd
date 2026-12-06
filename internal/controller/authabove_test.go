// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The agentgateway CRD charts A75's classification is pinned against:
// 1.4.1, the release design 03 is written to; 1.5.0, the release §8.1's
// measurements were first taken on; and 1.8.1, the release the e2e and
// conformance-cluster now run. All are vendored in test/conformance/testdata
// and pinned by digest, so replacing one is a decision and not a refresh.
var vendoredCRDCharts = map[string]string{
	"1.4.1": "16a6f36c51ec82832dd3684ea6d45e7c48ca642a6297116878fc02ce3ba8da3a",
	"1.5.0": "a6e554e344e4d57e426fd04a9f54e57ea605bc58511d2f65a5626d741e7a73fa",
	"1.8.1": "99037d75baaaeecd81665e9c7df8a55961ee93bda395ac2c4e6badb7de12263f",
}

// conservativelyCountsFields are CRD fields that exist in a vendored release
// but have no row in design 03's frozen field table. At runtime, classifyPolicy
// treats them as "counts" (the most conservative classification: they hold
// -auth transactions). This list tracks them explicitly so the test can verify
// they are NOT in harmlessPolicyFields or authenticationFields, which would be
// incorrect. A one-page design per ADR-0036 is needed to classify them otherwise.
// See docs/research/agentgateway-1.8-bump-2026-12.md.
var conservativelyCountsFields = map[string]string{
	"backend.authorization":   "1.8.1", // new in 1.8.x, not in design 03
	"backend.sessionAffinity": "1.8.1", // new in 1.8.x, not in design 03
	"traffic.compression":     "1.8.1", // new in 1.8.x, not in design 03
}

// design03Versions are the agentgateway releases design 03's field table was
// written against. Its "in" column lists which of these have each field. The
// column is not updated for later releases because design 03 is frozen; the
// test only checks it against these versions.
var design03Versions = map[string]bool{"1.4.1": true, "1.5.0": true}

func chartVersions() []string {
	out := make([]string, 0, len(vendoredCRDCharts))
	for v := range vendoredCRDCharts {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// vendoredPolicyCRD is the AgentgatewayPolicy CRD in one vendored chart: the
// artifact, never a fixture written here.
func vendoredPolicyCRD(t *testing.T, version string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	chart := "agentgateway-crds-" + version + ".tgz"
	raw, err := os.ReadFile(filepath.Join("..", "..", "test", "conformance", "testdata", chart))
	if err != nil {
		t.Fatalf("read the vendored chart %s: %v", chart, err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != vendoredCRDCharts[version] {
		t.Fatalf("%s has digest %s, pinned %s: replacing the dependency is a decision, not a refresh",
			chart, got, vendoredCRDCharts[version])
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("%s carries no agentgateway.dev_agentgatewaypolicies.yaml", chart)
		}
		if err != nil {
			t.Fatal(err)
		}
		if path.Base(h.Name) != "agentgateway.dev_agentgatewaypolicies.yaml" {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(b, &crd); err != nil {
			t.Fatalf("parse the policy CRD in %s: %v", chart, err)
		}
		return &crd
	}
}

// classifiedSections are the `spec` sections A75 classifies field by field.
// targetRefs and targetSelectors are what a policy targets, which A75's
// target rule reads.
var classifiedSections = []string{"backend", "frontend", "strategy", "traffic"}

// tableRow is one row of design 03's field table.
type tableRow struct{ class, in string }

// design03FieldTable reads the field table under design 03's heading
// "Gateway-level policies above the route (A75)": every row whose first cell
// is `<section>.<field>`.
func design03FieldTable(t *testing.T) map[string]tableRow {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "docs", "designs", "03-policy-compiler.md"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	const heading = "#### Gateway-level policies above the route (A75)"
	row := regexp.MustCompile("^\\| `((?:traffic|backend|frontend|strategy)\\.[A-Za-z]+)` \\| ([^|]+) \\| ([^|]+) \\|")
	out := map[string]tableRow{}
	in := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == heading:
			in = true
			continue
		case in && (strings.HasPrefix(line, "#### ") || strings.HasPrefix(line, "### ") || strings.HasPrefix(line, "## ")):
			in = false
		}
		if !in {
			continue
		}
		if m := row.FindStringSubmatch(line); m != nil {
			if _, dup := out[m[1]]; dup {
				t.Errorf("design 03's field table lists %s twice", m[1])
			}
			out[m[1]] = tableRow{class: strings.TrimSpace(m[2]), in: strings.TrimSpace(m[3])}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("design 03 has no field table under %q; A75's classification has no source", heading)
	}
	return out
}

// TestTheFieldClassificationIsDesign03sTable pins three things together:
// design 03 A75's field table, the code's harmlessPolicyFields and
// authenticationFields, and every field of every classified `spec` section of
// both vendored CRDs. A field a CRD adds, one it renames, a section it adds,
// or a table row the code disagrees with, fails here until a person decides.
func TestTheFieldClassificationIsDesign03sTable(t *testing.T) {
	table := design03FieldTable(t)
	for field, r := range table {
		switch r.class {
		case "harmless":
			if !harmlessPolicyFields[field] || authenticationFields[field] {
				t.Errorf("design 03 calls %s harmless, and the code does not", field)
			}
		case "counts":
			if harmlessPolicyFields[field] || authenticationFields[field] {
				t.Errorf("design 03 says %s counts and, on a served Agent, is W1's, and the code disagrees", field)
			}
		case "counts, replaced":
			if harmlessPolicyFields[field] || !authenticationFields[field] {
				t.Errorf("design 03 says %s counts and is replaced by <agent>-auth's authentication, "+
					"and the code disagrees", field)
			}
		case "by value":
			if field != "strategy.inheritance" && field != "traffic.phase" {
				t.Errorf("design 03 classifies %s by value; only strategy.inheritance and traffic.phase are", field)
			}
		default:
			t.Errorf("design 03's field table gives %s the class %q", field, r.class)
		}
	}
	for f := range harmlessPolicyFields {
		if _, ok := table[f]; !ok {
			t.Errorf("the code calls %s harmless, and design 03's table has no row for it", f)
		}
	}
	for f := range authenticationFields {
		if _, ok := table[f]; !ok {
			t.Errorf("the code says %s is replaced by <agent>-auth, and design 03's table has no row for it", f)
		}
	}
	seen := map[string]map[string]bool{}
	for _, version := range chartVersions() {
		for _, v := range vendoredPolicyCRD(t, version).Spec.Versions {
			spec := v.Schema.OpenAPIV3Schema.Properties["spec"]
			for section := range spec.Properties {
				known := section == "targetRefs" || section == "targetSelectors"
				for _, s := range classifiedSections {
					known = known || s == section
				}
				if !known {
					t.Errorf("%s %s: spec.%s is a section A75 does not classify. Until its fields have rows "+
						"in design 03's table, a Gateway-level policy setting one holds every -auth "+
						"transaction", version, v.Name, section)
				}
			}
			for _, section := range classifiedSections {
				for f := range spec.Properties[section].Properties {
					field := section + "." + f
					if seen[field] == nil {
						seen[field] = map[string]bool{}
					}
					seen[field][version] = true
					if _, ok := table[field]; !ok {
						// Not in design 03's table. Check if it's a known conservatively-counted field.
						if since, known := conservativelyCountsFields[field]; known {
							// Verify it's truly conservative: NOT in harmless or authentication.
							if harmlessPolicyFields[field] {
								t.Errorf("%s is in conservativelyCountsFields (since %s) but ALSO in "+
									"harmlessPolicyFields: remove it from harmless or add a table row", field, since)
							}
							if authenticationFields[field] {
								t.Errorf("%s is in conservativelyCountsFields (since %s) but ALSO in "+
									"authenticationFields: remove it from authentication or add a table row", field, since)
							}
							// Otherwise it defaults to "counts" at runtime, which is correct.
						} else {
							t.Errorf("%s %s: %s has no row in design 03's field table (A75) and is not in "+
								"conservativelyCountsFields. At runtime this field COUNTS, so a Gateway-level policy "+
								"that sets it holds every -auth Create and Lock, and probe attribution CANNOT BE "+
								"ESTABLISHED. Add it to conservativelyCountsFields with the version that introduced it, "+
								"or write a one-page design per ADR-0036 to classify it",
								version, v.Name, field)
						}
					}
				}
			}
		}
	}
	// Check design 03's "in" column against only the versions design 03 was
	// written for. Design 03 is frozen and its "in" column cannot be updated,
	// so checking against later versions (like 1.8.1) would always fail.
	for field, r := range table {
		var want []string
		for _, version := range chartVersions() {
			if design03Versions[version] && seen[field][version] {
				want = append(want, version)
			}
		}
		if got := strings.Join(want, ", "); r.in != got {
			t.Errorf("design 03's table says %s is in %q; the vendored CRDs define it in %q", field, r.in, got)
		}
	}

	// EXACT equality: classifiedCountingFields must contain exactly the "counts"
	// rows from design 03's table (not "counts, replaced", which is authentication,
	// not "harmless", not "by value"). Missing or extra entries fail.
	wantCounting := map[string]bool{}
	for field, r := range table {
		if r.class == "counts" {
			wantCounting[field] = true
		}
	}
	for field := range wantCounting {
		if !classifiedCountingFields[field] {
			t.Errorf("design 03's table says %s counts, but classifiedCountingFields is missing it", field)
		}
	}
	for field := range classifiedCountingFields {
		if !wantCounting[field] {
			t.Errorf("classifiedCountingFields has %s, but design 03's table does not say it counts "+
				"(it may be harmless, authentication, or by-value)", field)
		}
	}
}

// TestTheKindsATrafficPolicyTargetsArePinned: the CRD lets a `traffic` policy
// target a Gateway, ListenerSet, GRPCRoute, HTTPRoute or InferencePool. A75
// reads the Gateway, holds on any ListenerSet the Gateway admits, and leaves
// HTTPRoute to §3.2's route-level detection; a GRPCRoute or InferencePool does
// not carry the serving HTTPRoute. A kind a CRD adds may sit above the route.
func TestTheKindsATrafficPolicyTargetsArePinned(t *testing.T) {
	kinds := regexp.MustCompile(`t\.kind in \[([^\]]*)\]`)
	want := []string{"GRPCRoute", "Gateway", "HTTPRoute", "InferencePool", "ListenerSet"}
	for _, version := range chartVersions() {
		for _, v := range vendoredPolicyCRD(t, version).Spec.Versions {
			seen := 0
			for _, rule := range v.Schema.OpenAPIV3Schema.Properties["spec"].XValidations {
				if !strings.Contains(rule.Message, "'traffic' field can only target") {
					continue
				}
				m := kinds.FindStringSubmatch(rule.Rule)
				if m == nil {
					t.Fatalf("%s %s: the traffic target rule no longer lists kinds: %s", version, v.Name, rule.Rule)
				}
				var got []string
				for _, k := range strings.Split(m[1], ",") {
					got = append(got, strings.Trim(strings.TrimSpace(k), "'"))
				}
				sort.Strings(got)
				if strings.Join(got, ",") != strings.Join(want, ",") {
					t.Errorf("%s %s: a traffic policy may target %v, where A75 was written for %v",
						version, v.Name, got, want)
				}
				seen++
			}
			if seen != 2 {
				t.Errorf("%s %s: want the traffic target rule for targetRefs and targetSelectors, found %d",
					version, v.Name, seen)
			}
		}
	}
}

func policySpec(spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
}

func TestWhichPoliciesCountAndWhichWiden(t *testing.T) {
	set := func(section, field string, v any) map[string]any {
		return map[string]any{section: map[string]any{field: v}}
	}
	for _, c := range []struct {
		name           string
		spec           map[string]any
		counts, widens bool
		unclassified   []string // non-nil means unclassifiedOnly should contain these fields
	}{
		{"a harmless traffic field", set("traffic", "timeouts", map[string]any{}), false, false, nil},
		{"a harmless frontend field", set("frontend", "accessLog", map[string]any{}), false, false, nil},
		{"a harmless backend field", set("backend", "health", map[string]any{}), false, false, nil},
		{"API-key authentication", set("traffic", "apiKeyAuthentication", map[string]any{}), true, false, nil},
		{"every authentication field", map[string]any{"traffic": map[string]any{"apiKeyAuthentication": map[string]any{},
			"basicAuthentication": map[string]any{}, "jwtAuthentication": map[string]any{}}}, true, false, nil},
		{"authentication, PostRouting", map[string]any{"traffic": map[string]any{"apiKeyAuthentication": map[string]any{},
			"phase": "PostRouting"}}, true, false, nil},
		{"authentication, PreRouting", map[string]any{"traffic": map[string]any{"apiKeyAuthentication": map[string]any{},
			"phase": "PreRouting"}}, true, true, nil},
		{"PreRouting beside harmless fields", map[string]any{"traffic": map[string]any{"timeouts": map[string]any{},
			"phase": "PreRouting"}}, false, false, nil},
		{"authorization", set("traffic", "authorization", map[string]any{}), true, true, nil},
		{"authentication and authorization", map[string]any{"traffic": map[string]any{"apiKeyAuthentication": map[string]any{},
			"authorization": map[string]any{}}}, true, true, nil},
		{"transformation", set("traffic", "transformation", map[string]any{}), true, true, nil},
		{"headerModifiers", set("traffic", "headerModifiers", map[string]any{}), true, true, nil},
		{"extProc", set("traffic", "extProc", map[string]any{}), true, true, nil},
		{"backend.extAuth", set("backend", "extAuth", map[string]any{}), true, true, nil},
		// A field nothing has classified: counts as unclassified-only.
		{"a field nothing has classified", set("traffic", "neverClassified", true), true, true,
			[]string{"traffic.neverClassified"}},
		{"a section nothing has classified", set("sidecar", "anything", true), true, true,
			[]string{"sidecar.anything"}},
		// 1.8.1's new fields (not in design 03's table): unclassified-only.
		{"traffic.compression (1.8.1)", set("traffic", "compression", map[string]any{}), true, true,
			[]string{"traffic.compression"}},
		{"backend.authorization (1.8.1)", set("backend", "authorization", map[string]any{}), true, true,
			[]string{"backend.authorization"}},
		{"backend.sessionAffinity (1.8.1)", set("backend", "sessionAffinity", map[string]any{}), true, true,
			[]string{"backend.sessionAffinity"}},
		// Unclassified beside a classified counting field: NOT unclassified-only
		// for COUNTING, but still tracked for WIDENING. classifyPolicy returns
		// the unclassified fields; the caller decides based on hasClassified.
		{"compression beside authorization", map[string]any{"traffic": map[string]any{
			"compression": map[string]any{}, "authorization": map[string]any{}}}, true, true,
			[]string{"traffic.compression"}}, // unclassified IS returned; hasClassified=true
		{"compression beside authentication", map[string]any{"traffic": map[string]any{
			"compression": map[string]any{}, "apiKeyAuthentication": map[string]any{}}}, true, true,
			[]string{"traffic.compression"}}, // auth doesn't widen, compression does
		{"compression beside Override", map[string]any{
			"traffic": map[string]any{"compression": map[string]any{}}, "strategy": map[string]any{"inheritance": "Override"}},
			true, true, []string{"traffic.compression"}}, // Override is classified; compression still returned
		{"Override beside harmless fields", map[string]any{
			"traffic": map[string]any{"timeouts": map[string]any{}}, "strategy": map[string]any{"inheritance": "Override"}},
			true, true, nil},
		{"Default beside harmless fields", map[string]any{
			"traffic": map[string]any{"timeouts": map[string]any{}}, "strategy": map[string]any{"inheritance": "Default"}},
			false, false, nil},
		{"targets alone", map[string]any{"targetRefs": []any{}}, false, false, nil},
	} {
		counts, widens, hasClassified, unclassified, _ := classifyPolicy(policySpec(c.spec))
		if counts != c.counts || widens != c.widens {
			t.Errorf("%s: counts=%v widens=%v, want %v %v", c.name, counts, widens, c.counts, c.widens)
		}
		// Check unclassified fields. The test expects nil when a classified
		// counting field IS set (hasClassified=true).
		if c.unclassified == nil {
			// Either no unclassified fields, or they're cleared by hasClassified.
			// With the new logic, unclassified is NEVER cleared by classifyPolicy.
			// The caller decides based on hasClassified.
			if len(unclassified) > 0 && !hasClassified {
				t.Errorf("%s: unclassified=%v with hasClassified=false, want empty",
					c.name, unclassified)
			}
		} else {
			// Expect specific unclassified fields.
			if len(unclassified) != len(c.unclassified) {
				t.Errorf("%s: unclassified=%v, want %v", c.name, unclassified, c.unclassified)
			} else {
				for i, f := range c.unclassified {
					if unclassified[i] != f {
						t.Errorf("%s: unclassified[%d]=%q, want %q", c.name, i, unclassified[i], f)
					}
				}
			}
		}
	}
}

// TestUnclassifiedFieldsGetCannotBeEstablishedMessage verifies that policies
// counting ONLY due to unclassified fields (like 1.8.1's traffic.compression)
// get a "CANNOT BE ESTABLISHED" message, while classified counting fields
// (like traffic.authorization) get the original assertion message.
func TestUnclassifiedFieldsGetCannotBeEstablishedMessage(t *testing.T) {
	gw := GatewayConfig{Namespace: "assayd", Name: "agw"}

	// A policy with only a classified counting field (authorization): original message.
	// Note: authorization is in classifiedCountingFields, so it widens.
	classifiedAuth := gatewayAuth{
		policies:           []string{"assayd/classified-auth"},
		widening:           []string{"assayd/classified-auth"},
		classifiedWidening: map[string][]string{"assayd/classified-auth": {"traffic.authorization"}},
	}
	msg := classifiedAuth.describe(gw)
	if !strings.Contains(msg, "can answer an anonymous request with a status of its choosing") {
		t.Errorf("classified counting field message should contain the original assertion; got %q", msg)
	}
	if strings.Contains(msg, "CANNOT BE ESTABLISHED") {
		t.Errorf("classified counting field message should NOT say CANNOT BE ESTABLISHED; got %q", msg)
	}

	// A policy with only an unclassified field (compression): CANNOT BE ESTABLISHED.
	unclassifiedAuth := gatewayAuth{
		policies:         []string{"assayd/compression-only"},
		widening:         []string{"assayd/compression-only"},
		unclassifiedOnly: map[string][]string{"assayd/compression-only": {"traffic.compression"}},
	}
	msg = unclassifiedAuth.describe(gw)
	if !strings.Contains(msg, "CANNOT BE ESTABLISHED") {
		t.Errorf("unclassified-only policy message MUST say CANNOT BE ESTABLISHED; got %q", msg)
	}
	if !strings.Contains(msg, "traffic.compression") {
		t.Errorf("unclassified-only policy message MUST name the unclassified field; got %q", msg)
	}
	if strings.Contains(msg, "can answer an anonymous request with a status of its choosing") {
		t.Errorf("unclassified-only policy message should NOT assert it can answer; got %q", msg)
	}

	// Mixed: one classified, one unclassified-only. Both messages appear.
	mixedAuth := gatewayAuth{
		policies:           []string{"assayd/classified", "assayd/unclassified"},
		widening:           []string{"assayd/classified", "assayd/unclassified"},
		unclassifiedOnly:   map[string][]string{"assayd/unclassified": {"backend.sessionAffinity"}},
		classifiedWidening: map[string][]string{"assayd/classified": {"traffic.authorization"}},
	}
	msg = mixedAuth.describe(gw)
	if !strings.Contains(msg, "can answer an anonymous request with a status of its choosing") {
		t.Errorf("mixed auth message should contain the original assertion for classified; got %q", msg)
	}
	if !strings.Contains(msg, "CANNOT BE ESTABLISHED") {
		t.Errorf("mixed auth message should say CANNOT BE ESTABLISHED for unclassified; got %q", msg)
	}
	if !strings.Contains(msg, "backend.sessionAffinity") {
		t.Errorf("mixed auth message should name the unclassified field; got %q", msg)
	}

	// Also check wideningMessage for unclassified-only. Must populate
	// unclassifiedWidening for the widening message.
	unclassifiedAuth.unclassifiedWidening = map[string][]string{"assayd/compression-only": {"traffic.compression"}}
	wMsg := unclassifiedAuth.wideningMessage(gw)
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("unclassified-only wideningMessage MUST say CANNOT BE ESTABLISHED; got %q", wMsg)
	}
	if !strings.Contains(wMsg, "traffic.compression") {
		t.Errorf("unclassified-only wideningMessage MUST name the unclassified field; got %q", wMsg)
	}

	// And wideningMessage for classified.
	wMsg = classifiedAuth.wideningMessage(gw)
	if strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("classified wideningMessage should NOT say CANNOT BE ESTABLISHED; got %q", wMsg)
	}
	if !strings.Contains(wMsg, "sets more than authentication alone") {
		t.Errorf("classified wideningMessage should contain the original assertion; got %q", wMsg)
	}

	// Auth + compression: has classified counting (auth) but widens due to
	// unclassified (compression). Auth doesn't widen, only compression does.
	// The WIDENING message must be hedged (unclassified-only widening).
	authPlusCompressionAuth := gatewayAuth{
		policies: []string{"assayd/auth-plus-compression"},
		widening: []string{"assayd/auth-plus-compression"},
		// NOT in unclassifiedOnly (has classified counting field: auth)
		unclassifiedOnly: nil,
		// IS in unclassifiedWidening (widens due to compression)
		unclassifiedWidening: map[string][]string{"assayd/auth-plus-compression": {"traffic.compression"}},
		// NO classifiedWidening (auth doesn't widen)
		classifiedWidening: nil,
	}
	wMsg = authPlusCompressionAuth.wideningMessage(gw)
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("auth+compression wideningMessage MUST say CANNOT BE ESTABLISHED (compression is unclassified); got %q", wMsg)
	}
	// But describe() should NOT say CANNOT BE ESTABLISHED (classified counting: auth)
	msg = authPlusCompressionAuth.describe(gw)
	if strings.Contains(msg, "CANNOT BE ESTABLISHED") {
		t.Errorf("auth+compression describe() should NOT say CANNOT BE ESTABLISHED (has classified counting: auth); got %q", msg)
	}

	// Override + compression: has BOTH classified widening (Override) AND unclassified
	// widening (compression). The message must name the known cause (Override) AND
	// hedge the unclassified field's effect (compression).
	overridePlusCompressionAuth := gatewayAuth{
		policies: []string{"assayd/override-plus-compression"},
		widening: []string{"assayd/override-plus-compression"},
		// NOT in unclassifiedOnly (has classified counting field: Override)
		unclassifiedOnly: nil,
		// IS in both widening maps
		unclassifiedWidening: map[string][]string{"assayd/override-plus-compression": {"traffic.compression"}},
		classifiedWidening:   map[string][]string{"assayd/override-plus-compression": {"Override"}},
	}
	wMsg = overridePlusCompressionAuth.wideningMessage(gw)
	// Must name Override (the known cause)
	if !strings.Contains(wMsg, "Override") {
		t.Errorf("override+compression wideningMessage MUST name Override (the known cause); got %q", wMsg)
	}
	// Must also hedge compression (the unclassified field)
	if !strings.Contains(wMsg, "CANNOT BE ESTABLISHED") {
		t.Errorf("override+compression wideningMessage MUST say CANNOT BE ESTABLISHED (compression is unclassified); got %q", wMsg)
	}
	if !strings.Contains(wMsg, "traffic.compression") {
		t.Errorf("override+compression wideningMessage MUST name the unclassified field; got %q", wMsg)
	}

	// holdMessage for unclassified-only: lead should be about attribution.
	hMsg := unclassifiedAuth.holdMessage(gw, "run-ns", "agent-auth", true)
	if !strings.Contains(hMsg, "cannot be attributed") {
		t.Errorf("unclassified-only holdMessage with 401 should say 'cannot be attributed'; got %q", hMsg)
	}
	if strings.Contains(hMsg, "could answer it") {
		t.Errorf("unclassified-only holdMessage should NOT say 'could answer it'; got %q", hMsg)
	}

	// holdMessage for classified: lead should assert capability.
	hMsg = classifiedAuth.holdMessage(gw, "run-ns", "agent-auth", true)
	if strings.Contains(hMsg, "cannot be attributed") {
		t.Errorf("classified holdMessage should NOT say 'cannot be attributed'; got %q", hMsg)
	}
	if !strings.Contains(hMsg, "could answer it") {
		t.Errorf("classified holdMessage should say 'could answer it'; got %q", hMsg)
	}
}

func TestAPolicyTargetsTheGatewayOnlyOnAListenerThatCanTakeTheRoute(t *testing.T) {
	host := "pricer.team.assayd.internal"
	hn := func(s string) *gatewayv1.Hostname { h := gatewayv1.Hostname(s); return &h }
	gw := &gatewayv1.Gateway{Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
		{Name: GatewayListenerName, Port: 8080},
		{Name: "tools", Port: 8081},
		{Name: "edge", Port: 8080, Hostname: hn("*.assayd.internal")},
		{Name: "other", Port: 8080, Hostname: hn("other.example.com")},
		{Name: "exact", Port: 8080, Hostname: hn(host)},
	}}}
	capture := capturingListeners(gw, host)
	labels := map[string]string{"role": "serving"}
	ref := func(group, kind, name, section string) map[string]any {
		m := map[string]any{"group": group, "kind": kind, "name": name}
		if section != "" {
			m["sectionName"] = section
		}
		return map[string]any{"targetRefs": []any{m}}
	}
	sel := func(kind string, want map[string]any, section string) map[string]any {
		m := map[string]any{"group": gatewayv1.GroupName, "kind": kind, "matchLabels": want}
		if section != "" {
			m["sectionName"] = section
		}
		return map[string]any{"targetSelectors": []any{m}}
	}
	for _, c := range []struct {
		name string
		spec map[string]any
		want bool
	}{
		{"the Gateway", ref(gatewayv1.GroupName, "Gateway", "assayd", ""), true},
		{"the Gateway, group left empty", ref("", "Gateway", "assayd", ""), true},
		{"the serving listener", ref(gatewayv1.GroupName, "Gateway", "assayd", GatewayListenerName), true},
		{"a same-port listener whose wildcard matches the host", ref(gatewayv1.GroupName, "Gateway", "assayd", "edge"), true},
		{"a same-port listener naming the host", ref(gatewayv1.GroupName, "Gateway", "assayd", "exact"), true},
		{"a same-port listener for another host", ref(gatewayv1.GroupName, "Gateway", "assayd", "other"), false},
		{"the tools listener, on another port", ref(gatewayv1.GroupName, "Gateway", "assayd", "tools"), false},
		{"another Gateway", ref(gatewayv1.GroupName, "Gateway", "elsewhere", ""), false},
		{"another group's Gateway", ref("example.com", "Gateway", "assayd", ""), false},
		{"a route of the Gateway's name", ref(gatewayv1.GroupName, "HTTPRoute", "assayd", ""), false},
		{"a ListenerSet", ref(gatewayv1.GroupName, "ListenerSet", "assayd", ""), false},
		{"a selector matching the Gateway's labels", sel("Gateway", map[string]any{"role": "serving"}, ""), true},
		{"a selector on the tools listener", sel("Gateway", map[string]any{"role": "serving"}, "tools"), false},
		{"a selector matching other labels", sel("Gateway", map[string]any{"role": "edge"}, ""), false},
		{"a ListenerSet selector", sel("ListenerSet", map[string]any{"role": "serving"}, ""), false},
	} {
		if got := targetsGateway(policySpec(c.spec), "assayd", labels, capture, true); got != c.want {
			t.Errorf("%s: targets=%v, want %v", c.name, got, c.want)
		}
	}
	// A Gateway that could not be read has unknown listeners and labels, so
	// every sectionName captures and every Gateway selector matches; another
	// Gateway's name and another kind still do not.
	for _, c := range []struct {
		name string
		spec map[string]any
		want bool
	}{
		{"the tools listener", ref(gatewayv1.GroupName, "Gateway", "assayd", "tools"), true},
		{"a selector matching other labels", sel("Gateway", map[string]any{"role": "edge"}, ""), true},
		{"another Gateway", ref(gatewayv1.GroupName, "Gateway", "elsewhere", ""), false},
		{"a ListenerSet selector", sel("ListenerSet", map[string]any{"role": "serving"}, ""), false},
	} {
		if got := targetsGateway(policySpec(c.spec), "assayd", nil, nil, false); got != c.want {
			t.Errorf("unread Gateway, %s: targets=%v, want %v", c.name, got, c.want)
		}
	}
}

func TestAGatewayAdmitsListenerSetsUnlessFromIsNone(t *testing.T) {
	from := func(f gatewayv1.FromNamespaces) *gatewayv1.Gateway {
		return &gatewayv1.Gateway{Spec: gatewayv1.GatewaySpec{AllowedListeners: &gatewayv1.AllowedListeners{
			Namespaces: &gatewayv1.ListenerNamespaces{From: &f}}}}
	}
	for _, c := range []struct {
		name string
		gw   *gatewayv1.Gateway
		want string
	}{
		{"absent", &gatewayv1.Gateway{}, ""},
		{"{}", &gatewayv1.Gateway{Spec: gatewayv1.GatewaySpec{AllowedListeners: &gatewayv1.AllowedListeners{}}}, ""},
		{"None", from(gatewayv1.NamespacesFromNone), ""},
		{"Same", from(gatewayv1.NamespacesFromSame), "Same"},
		{"Selector", from(gatewayv1.NamespacesFromSelector), "Selector"},
		{"All", from(gatewayv1.NamespacesFromAll), "All"},
	} {
		if got := admitsListenerSets(c.gw); got != c.want {
			t.Errorf("%s: admits=%q, want %q", c.name, got, c.want)
		}
	}
}

// TestTheRevisionServiceCarriesNoAppProtocol pins the premise design 03 A75
// classifies backend.ai and backend.mcp as harmless on: they apply only to a
// backend of their type, and the Service the serving route names is never
// one. An appProtocol on its port is how a Service would say otherwise.
func TestTheRevisionServiceCarriesNoAppProtocol(t *testing.T) {
	r := &AgentReconciler{}
	agent := &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "pricer", Namespace: "team-a", UID: types.UID("uid-1")},
		Spec: assaydv1alpha1.AgentSpec{Runtime: &assaydv1alpha1.AgentRuntime{
			Image: "ghcr.io/acme/a@sha256:" + strings.Repeat("0", 64)}},
	}
	svc := r.serviceFor(agent, RunNamespaceName("team-a"), "abc1234567")
	for _, p := range svc.Spec.Ports {
		if p.AppProtocol != nil {
			t.Errorf("the revision Service's port %s carries appProtocol %q. Design 03 A75 calls backend.ai "+
				"and backend.mcp harmless because the serving route's backend is never of their type: "+
				"revisit their rows in its field table", p.Name, *p.AppProtocol)
		}
	}
}

// TestBackendAIAndMCPMayNotTargetAService pins, in both vendored CRDs, the
// CEL rules design 03 A75's field table cites for backend.ai and backend.mcp.
func TestBackendAIAndMCPMayNotTargetAService(t *testing.T) {
	for _, version := range chartVersions() {
		for _, v := range vendoredPolicyCRD(t, version).Spec.Versions {
			found := map[string]bool{}
			for _, rule := range v.Schema.OpenAPIV3Schema.Properties["spec"].XValidations {
				found[rule.Message] = true
			}
			for _, want := range []string{"backend.ai may not be used with a Service target",
				"backend.mcp may not be used with a Service target"} {
				if !found[want] {
					t.Errorf("%s %s: the CEL rule %q is gone; design 03 A75's field table cites it", version, v.Name, want)
				}
			}
		}
	}
}

// TestAMixedPolicyHedgesItsClassifiedFields pins the combined widening message
// for a policy that sets a classified counting field beside an unclassified
// one. Design 03 A75 does not establish that traffic.rateLimit widens a route,
// so the message must not assert it does: it names the field and keeps the
// hedge, and it still tells the reader how to clear the hold.
func TestAMixedPolicyHedgesItsClassifiedFields(t *testing.T) {
	gw := GatewayConfig{Namespace: "assayd", Name: "agw"}
	g := gatewayAuth{
		policies:             []string{"assayd/mixed"},
		widening:             []string{"assayd/mixed"},
		classifiedWidening:   map[string][]string{"assayd/mixed": {"traffic.rateLimit"}},
		unclassifiedWidening: map[string][]string{"assayd/mixed": {"traffic.compression"}},
	}
	msg := g.wideningMessage(gw)
	for _, want := range []string{
		"traffic.rateLimit, so it cannot be ruled out that it widens or bypasses",
		"traffic.compression, which this release has not classified",
		"CANNOT BE ESTABLISHED",
		"remove the policy, or scope it to routes or listeners that cannot take this Agent's traffic",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q; got %q", want, msg)
		}
	}
	if strings.Contains(msg, "which can widen this route") {
		t.Errorf("message asserts the classified field widens the route; got %q", msg)
	}
}
