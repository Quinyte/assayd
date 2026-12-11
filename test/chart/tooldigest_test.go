// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Design 30: tool admission expected ConfigMap tests.
// The chart renders the expected specs for tool admission policies into a
// ConfigMap that the operator reads to verify the live objects match.

// TestToolAdmissionExpectedConfigMapRendered verifies that the chart renders
// assayd-tool-admission-expected ConfigMap when gateway.enabled is true.
func TestToolAdmissionExpectedConfigMapRendered(t *testing.T) {
	docs := render(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local")

	configMaps := byName(docs, "ConfigMap")
	cm := configMaps["assayd-tool-admission-expected"]
	if cm == nil {
		t.Fatal("assayd-tool-admission-expected ConfigMap not rendered")
	}

	data := dig(cm, "data")
	if data == nil {
		t.Fatal("ConfigMap has no data")
	}

	// Verify all expected keys exist
	expectedKeys := []string{
		"assayd-gateway-backends.policy",
		"assayd-gateway-backends.binding",
		"assayd-tool-objects.policy",
		"assayd-tool-objects.binding",
	}
	for _, key := range expectedKeys {
		if data[key] == nil {
			t.Errorf("ConfigMap missing key %s", key)
		}
	}

	// Verify each value is valid JSON
	for key, val := range data {
		valStr, ok := val.(string)
		if !ok {
			t.Errorf("ConfigMap key %s is not a string", key)
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(valStr), &parsed); err != nil {
			t.Errorf("ConfigMap key %s is not valid JSON: %v", key, err)
		}
	}
}

// TestToolAdmissionExpectedConfigMapNotRenderedWithoutGateway verifies that the
// ConfigMap is not rendered when gateway.enabled is false.
func TestToolAdmissionExpectedConfigMapNotRenderedWithoutGateway(t *testing.T) {
	docs := render(t) // gateway.enabled defaults to false

	configMaps := byName(docs, "ConfigMap")
	if configMaps["assayd-tool-admission-expected"] != nil {
		t.Error("assayd-tool-admission-expected ConfigMap should not be rendered when gateway.enabled=false")
	}
}

// TestExpectedSpecMatchesRenderedPolicy verifies that the JSON in the expected
// ConfigMap DEEP EQUALS what admission.yaml renders for each policy and binding.
// P1-6: each of the 2 VAP specs and 2 binding specs rendered equals the JSON
// for it in the rendered expected ConfigMap.
// MUTATION: change one rendered field in the VAP template only → this FAILS
func TestExpectedSpecMatchesRenderedPolicy(t *testing.T) {
	docs := render(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local")

	// Get the expected ConfigMap
	configMaps := byName(docs, "ConfigMap")
	cm := configMaps["assayd-tool-admission-expected"]
	if cm == nil {
		t.Fatal("assayd-tool-admission-expected ConfigMap not rendered")
	}
	data := dig(cm, "data")

	// Get the rendered policies and bindings.
	policies := byName(docs, "ValidatingAdmissionPolicy")
	bindings := byName(docs, "ValidatingAdmissionPolicyBinding")

	// For each policy and binding, compare expected JSON with rendered spec.
	testCases := []struct {
		name        string
		expectedKey string
		kind        string
		objectName  string
	}{
		{"backends-policy", "assayd-gateway-backends.policy", "Policy", "assayd-gateway-backends"},
		{"backends-binding", "assayd-gateway-backends.binding", "Binding", "assayd-gateway-backends"},
		{"toolobjects-policy", "assayd-tool-objects.policy", "Policy", "assayd-tool-objects"},
		{"toolobjects-binding", "assayd-tool-objects.binding", "Binding", "assayd-tool-objects"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			expectedJSON := data[tc.expectedKey].(string)
			var expected map[string]any
			if err := json.Unmarshal([]byte(expectedJSON), &expected); err != nil {
				t.Fatalf("parse expected JSON: %v", err)
			}

			var rendered map[string]any
			if tc.kind == "Policy" {
				rendered = policies[tc.objectName]
			} else {
				rendered = bindings[tc.objectName]
			}
			if rendered == nil {
				t.Fatalf("%s %s not rendered", tc.kind, tc.objectName)
			}
			renderedSpec := dig(rendered, "spec")

			// Deep equality: normalized JSON comparison.
			renderedJSON, err := json.Marshal(renderedSpec)
			if err != nil {
				t.Fatalf("marshal rendered spec: %v", err)
			}
			var renderedParsed map[string]any
			if err := json.Unmarshal(renderedJSON, &renderedParsed); err != nil {
				t.Fatalf("re-parse rendered spec: %v", err)
			}

			if !deepEqualMaps(expected, renderedParsed) {
				expectedPretty, _ := json.MarshalIndent(expected, "", "  ")
				renderedPretty, _ := json.MarshalIndent(renderedParsed, "", "  ")
				t.Errorf("expected ConfigMap JSON does not deep-equal rendered %s spec:\nexpected:\n%s\nrendered:\n%s",
					tc.kind, expectedPretty, renderedPretty)
			}
		})
	}
}

// deepEqualMaps compares two maps for deep equality.
func deepEqualMaps(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		if !ok {
			return false
		}
		if !deepEqualValues(av, bv) {
			return false
		}
	}
	return true
}

// deepEqualValues compares two values for deep equality.
func deepEqualValues(a, b any) bool {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return false
		}
		return deepEqualMaps(av, bv)
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !deepEqualValues(av[i], bv[i]) {
				return false
			}
		}
		return true
	case float64:
		// JSON numbers are float64.
		bv, ok := b.(float64)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case nil:
		return b == nil
	default:
		return false
	}
}

// TestExpectedSpecChangesWithBackendWriters verifies that changing
// admission.backendWriters changes the expected specs.
// MUTATION: ignore backendWriters in expected → this FAILS
func TestExpectedSpecChangesWithBackendWriters(t *testing.T) {
	base := []string{"--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local"}

	specFor := func(args ...string) string {
		docs := render(t, append(base, args...)...)
		cm := byName(docs, "ConfigMap")["assayd-tool-admission-expected"]
		if cm == nil {
			return ""
		}
		data := dig(cm, "data")
		return data["assayd-gateway-backends.policy"].(string)
	}

	// Default spec
	defaultSpec := specFor()
	if defaultSpec == "" {
		t.Fatal("no expected spec found with default settings")
	}

	// With a custom backendWriter user
	withUserSpec := specFor("--set", "admission.backendWriters.users={custom-user}")
	if withUserSpec == "" {
		t.Fatal("no expected spec found with custom backendWriter user")
	}
	if withUserSpec == defaultSpec {
		t.Error("expected spec did not change when admission.backendWriters.users was added")
	}

	// With a custom backendWriter group
	withGroupSpec := specFor("--set", "admission.backendWriters.groups={custom-group}")
	if withGroupSpec == "" {
		t.Fatal("no expected spec found with custom backendWriter group")
	}
	if withGroupSpec == defaultSpec {
		t.Error("expected spec did not change when admission.backendWriters.groups was added")
	}
}

// TestExpectedSpecChangesWithGatewayNamespace verifies that changing
// gateway.namespace changes the expected specs (affects matchConstraints).
// MUTATION: ignore gateway namespace in expected → this FAILS
func TestExpectedSpecChangesWithGatewayNamespace(t *testing.T) {
	base := []string{"--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local"}

	specFor := func(args ...string) string {
		docs := render(t, append(base, args...)...)
		cm := byName(docs, "ConfigMap")["assayd-tool-admission-expected"]
		if cm == nil {
			return ""
		}
		data := dig(cm, "data")
		return data["assayd-tool-objects.policy"].(string)
	}

	// Default gateway namespace (falls back to operator namespace)
	defaultSpec := specFor()
	if defaultSpec == "" {
		t.Fatal("no expected spec found with default settings")
	}

	// With explicit gateway namespace
	withNSSpec := specFor("--set", "gateway.namespace=custom-gateway-ns")
	if withNSSpec == "" {
		t.Fatal("no expected spec found with custom gateway namespace")
	}
	if withNSSpec == defaultSpec {
		t.Error("expected spec did not change when gateway.namespace was set")
	}
}

// TestExpectedSpecChangesWithHostnameSuffix verifies that changing
// gateway.hostnameSuffix changes the expected specs (affects toolsSuffix variable).
// MUTATION: ignore hostnameSuffix in expected → this FAILS
func TestExpectedSpecChangesWithHostnameSuffix(t *testing.T) {
	base := []string{"--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local"}

	specFor := func(args ...string) string {
		docs := render(t, append(base, args...)...)
		cm := byName(docs, "ConfigMap")["assayd-tool-admission-expected"]
		if cm == nil {
			return ""
		}
		data := dig(cm, "data")
		return data["assayd-tool-objects.policy"].(string)
	}

	// Default hostname suffix
	defaultSpec := specFor()
	if defaultSpec == "" {
		t.Fatal("no expected spec found with default settings")
	}

	// With custom hostname suffix
	withSuffixSpec := specFor("--set", "gateway.hostnameSuffix=custom.local")
	if withSuffixSpec == "" {
		t.Fatal("no expected spec found with custom hostname suffix")
	}
	if withSuffixSpec == defaultSpec {
		t.Error("expected spec did not change when gateway.hostnameSuffix was set")
	}
}

// TestEmptyBackendWritersGroupsRendersNoSystemMasters verifies that an explicit
// backendWriters.groups=[] renders no groups (not defaulted to system:masters).
// P1 M9: empty backendWriters.groups should render NO system:masters subject.
func TestEmptyBackendWritersGroupsRendersNoSystemMasters(t *testing.T) {
	docs := render(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local",
		"--set-json", `admission.backendWriters.groups=[]`)

	cm := byName(docs, "ConfigMap")["assayd-tool-admission-expected"]
	if cm == nil {
		t.Fatal("assayd-tool-admission-expected ConfigMap not rendered")
	}
	data := dig(cm, "data")
	specJSON := data["assayd-gateway-backends.policy"].(string)

	// The spec should contain g in [] (empty groups)
	if !strings.Contains(specJSON, `g in []`) {
		t.Errorf("expected spec should have empty groups, got: %s", specJSON)
	}
	if strings.Contains(specJSON, "system:masters") {
		t.Error("system:masters should not appear when groups is explicitly empty")
	}
}

// TestDefaultBackendWritersGroupsIncludesSystemMasters verifies that the default
// backendWriters.groups includes system:masters.
func TestDefaultBackendWritersGroupsIncludesSystemMasters(t *testing.T) {
	docs := render(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local")

	cm := byName(docs, "ConfigMap")["assayd-tool-admission-expected"]
	if cm == nil {
		t.Fatal("assayd-tool-admission-expected ConfigMap not rendered")
	}
	data := dig(cm, "data")
	specJSON := data["assayd-gateway-backends.policy"].(string)

	if !strings.Contains(specJSON, "system:masters") {
		t.Error("default backendWriters.groups should include system:masters")
	}
}

// P1-4: TestToolAttestationReadersRoleBindingSubjects verifies the tool-attestation-readers
// RoleBinding subjects for the default, a custom, and an empty groups list.
func TestToolAttestationReadersRoleBindingSubjects(t *testing.T) {
	testCases := []struct {
		name             string
		args             []string
		wantGroupSubject bool
		wantGroup        string
	}{
		{
			name: "default groups",
			args: []string{"--set", "gateway.enabled=true",
				"--set", "gateway.name=test-gw",
				"--set", "gateway.servingUrl=http://test.local"},
			wantGroupSubject: true,
			wantGroup:        "system:masters",
		},
		{
			name: "custom group",
			args: []string{"--set", "gateway.enabled=true",
				"--set", "gateway.name=test-gw",
				"--set", "gateway.servingUrl=http://test.local",
				"--set", "admission.backendWriters.groups={custom-group}"},
			wantGroupSubject: true,
			wantGroup:        "custom-group",
		},
		{
			name: "empty groups",
			args: []string{"--set", "gateway.enabled=true",
				"--set", "gateway.name=test-gw",
				"--set", "gateway.servingUrl=http://test.local",
				"--set-json", `admission.backendWriters.groups=[]`},
			wantGroupSubject: false,
			wantGroup:        "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			docs := render(t, tc.args...)
			roleBindings := byName(docs, "RoleBinding")
			rb := roleBindings["assayd-agent-operator-tool-attestation-readers"]
			if rb == nil {
				if tc.wantGroupSubject {
					t.Fatal("tool-attestation-readers RoleBinding not rendered but expected")
				}
				return // With no subjects, the whole Role+RoleBinding is not rendered.
			}

			subjects := rb["subjects"]
			if subjects == nil {
				if tc.wantGroupSubject {
					t.Error("RoleBinding has no subjects but expected one")
				}
				return
			}

			subList, ok := subjects.([]any)
			if !ok {
				t.Fatalf("subjects is not a slice: %T", subjects)
			}

			// Check for group subjects.
			var foundGroups []string
			for _, s := range subList {
				subj, ok := s.(map[string]any)
				if !ok {
					continue
				}
				if subj["kind"] == "Group" {
					foundGroups = append(foundGroups, subj["name"].(string))
				}
			}

			if tc.wantGroupSubject {
				if len(foundGroups) == 0 {
					t.Errorf("expected group subject %q, got none", tc.wantGroup)
				} else if foundGroups[0] != tc.wantGroup {
					t.Errorf("group = %q, want %q", foundGroups[0], tc.wantGroup)
				}
				// Should NOT have system:masters if custom group is set.
				if tc.wantGroup != "system:masters" {
					for _, g := range foundGroups {
						if g == "system:masters" {
							t.Error("system:masters should not be present when custom group is set")
						}
					}
				}
			} else {
				// Should have NO group subjects.
				if len(foundGroups) > 0 {
					t.Errorf("expected no group subjects, got %v", foundGroups)
				}
			}
		})
	}
}

// TestToolAttestationReadersCount pins the website's count: four Roles and
// RoleBindings with gateway.enabled, three when backendWriters names no one,
// whether the empty lists come from a values file or from `--set x={}`
// (which Helm parses as [""]); no subject is ever rendered with an empty name.
func TestToolAttestationReadersCount(t *testing.T) {
	gw := []string{"--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://x"}
	count := func(t *testing.T, args ...string) (roles, bindings int) {
		t.Helper()
		for _, d := range render(t, append(append([]string{}, gw...), args...)...) {
			switch d["kind"] {
			case "Role":
				roles++
			case "RoleBinding":
				bindings++
				for _, s := range toList(d["subjects"]) {
					if m, _ := s.(map[string]any); m != nil && toStr(m["name"]) == "" {
						t.Errorf("RoleBinding %v renders a subject with an empty name", dig(d, "metadata")["name"])
					}
				}
			}
		}
		return
	}
	if r, b := count(t); r != 4 || b != 4 {
		t.Errorf("default: %d Roles and %d RoleBindings, want 4 and 4", r, b)
	}
	if r, b := count(t, "--set", "admission.backendWriters.users={}", "--set", "admission.backendWriters.groups={}"); r != 3 || b != 3 {
		t.Errorf("empty backendWriters via --set: %d Roles and %d RoleBindings, want 3 and 3", r, b)
	}
}

// TestNoEmptyWriterNameIsAdmitted: `--set x={}` yields [""]. The reader
// RoleBinding drops empty names (TestToolAttestationReadersCount); admission
// must drop them too, or a request whose username or group is "" (possible
// through token-webhook authentication) would be admitted as a Backend writer
// the installer never named.
func TestNoEmptyWriterNameIsAdmitted(t *testing.T) {
	docs := render(t, "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://x",
		"--set", "admission.backendWriters.users={}", "--set", "admission.backendWriters.groups={}",
		"--set", "admission.extraOperators={}")
	for _, name := range []string{"assayd-gateway-backends", "assayd-tool-objects"} {
		pol := byName(docs, "ValidatingAdmissionPolicy")[name]
		if pol == nil {
			t.Fatalf("no %s policy rendered", name)
		}
		b, err := json.Marshal(dig(pol, "spec"))
		if err != nil {
			t.Fatal(err)
		}
		if spec := string(b); strings.Contains(spec, `[\"\"`) || strings.Contains(spec, `,\"\"`) {
			t.Errorf("%s admits an empty user or group name: %s", name, spec)
		}
	}
}

// TestBackendWriterGroupsAgreeBetweenRBACAndAdmission: the token reader
// RoleBinding and assayd-gateway-backends must name the same writer groups,
// however the list is given: the default, a custom list, an empty list in a
// values file, null in a values file (Helm drops the key), and --set x={}.
func TestBackendWriterGroupsAgreeBetweenRBACAndAdmission(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct {
		name  string
		extra []string
		want  []string
	}{
		{"default", nil, []string{"system:masters"}},
		{"custom", []string{"--set", "admission.backendWriters.groups={tool-admins}"}, []string{"tool-admins"}},
		{"empty values", []string{"-f", write("empty.yaml", "admission:\n  backendWriters:\n    groups: []\n")}, nil},
		{"null values", []string{"-f", write("null.yaml", "admission:\n  backendWriters:\n    groups: null\n")}, nil},
		{"empty --set", []string{"--set", "admission.backendWriters.groups={}"}, nil},
	}
	groupsIn := regexp.MustCompile(`groups\.exists\(g, g in (\[[^\]]*\])\)`)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://x"}, c.extra...)
			docs := render(t, args...)

			rbac := []string{}
			if rb := byName(docs, "RoleBinding")["assayd-agent-operator-tool-attestation-readers"]; rb != nil {
				for _, s := range toList(rb["subjects"]) {
					if m, _ := s.(map[string]any); m != nil && toStr(m["kind"]) == "Group" {
						rbac = append(rbac, toStr(m["name"]))
					}
				}
			}

			pol := byName(docs, "ValidatingAdmissionPolicy")["assayd-gateway-backends"]
			if pol == nil {
				t.Fatal("no assayd-gateway-backends policy rendered")
			}
			b, _ := json.Marshal(dig(pol, "spec"))
			var specStrings []string
			var collect func(any)
			collect = func(v any) {
				switch x := v.(type) {
				case string:
					specStrings = append(specStrings, x)
				case map[string]any:
					for _, y := range x {
						collect(y)
					}
				case []any:
					for _, y := range x {
						collect(y)
					}
				}
			}
			var spec any
			_ = json.Unmarshal(b, &spec)
			collect(spec)
			admission := []string{}
			found := 0
			for _, s := range specStrings {
				for _, m := range groupsIn.FindAllStringSubmatch(s, -1) {
					found++
					var gs []string
					if err := json.Unmarshal([]byte(m[1]), &gs); err != nil {
						t.Fatalf("parse admission group list %s: %v", m[1], err)
					}
					admission = append(admission, gs...)
				}
			}
			if found != 1 {
				t.Fatalf("found %d group lists in assayd-gateway-backends, want exactly 1", found)
			}

			want := append([]string{}, c.want...)
			sort.Strings(want)
			sort.Strings(rbac)
			sort.Strings(admission)
			if !reflect.DeepEqual(rbac, nonNil(want)) {
				t.Errorf("RBAC token-reader groups = %v, want %v", rbac, want)
			}
			if !reflect.DeepEqual(admission, nonNil(want)) {
				t.Errorf("admission writer groups = %v, want %v", admission, want)
			}
		})
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
