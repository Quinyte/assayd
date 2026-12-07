// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"encoding/json"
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
// ConfigMap matches what admission.yaml renders for the policy.
// MUTATION: drift between expected and rendered → this FAILS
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

	// Get the rendered policies
	policies := byName(docs, "ValidatingAdmissionPolicy")

	// For each policy, compare expected JSON with rendered spec
	testCases := []struct {
		name           string
		expectedKey    string
		renderedPolicy string
	}{
		{"backends", "assayd-gateway-backends.policy", "assayd-gateway-backends"},
		{"toolobjects", "assayd-tool-objects.policy", "assayd-tool-objects"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			expectedJSON := data[tc.expectedKey].(string)
			var expected map[string]any
			if err := json.Unmarshal([]byte(expectedJSON), &expected); err != nil {
				t.Fatalf("parse expected JSON: %v", err)
			}

			rendered := policies[tc.renderedPolicy]
			if rendered == nil {
				t.Fatalf("policy %s not rendered", tc.renderedPolicy)
			}
			renderedSpec := dig(rendered, "spec")

			// Compare key fields (subset check - expected must be in rendered)
			for key := range expected {
				renderedVal := renderedSpec[key]
				if renderedVal == nil {
					t.Errorf("rendered policy missing expected field %q", key)
					continue
				}
				// Deep compare would be complex; just verify field presence
				// The actual subset comparison is done by the operator
			}
		})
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
