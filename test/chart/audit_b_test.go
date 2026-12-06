// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"strings"
	"testing"
)

// B1 (#237): Gateway identifier validation and consistency. The operator's
// --gateway-namespace, the RBAC Role/RoleBinding namespaces, and the admission
// CEL's gatewayRef must all use the same resolved namespace.

func TestGatewayNamespaceConsistencyBetweenOperatorRBACAndCEL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		wantNS string
	}{
		{
			name:   "explicit gateway.namespace",
			args:   []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "gateway.namespace=gw-ns"},
			wantNS: "gw-ns",
		},
		{
			name:   "fallback to operator namespace",
			args:   []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "namespace=custom-ns"},
			wantNS: "custom-ns",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := render(t, tc.args...)

			// 1. Operator args: --gateway-namespace=...
			var opGwNS string
			for _, d := range kindsOf(docs, "Deployment") {
				if nameOf(d) != "assayd-agent-operator" {
					continue
				}
				spec := dig(d, "spec", "template", "spec")
				containers := toList(spec["containers"])
				for _, c := range containers {
					cm, _ := c.(map[string]any)
					for _, a := range toStrings(cm["args"]) {
						if strings.HasPrefix(a, "--gateway-namespace=") {
							opGwNS = strings.TrimPrefix(a, "--gateway-namespace=")
						}
					}
				}
			}
			if opGwNS != tc.wantNS {
				t.Errorf("operator --gateway-namespace=%q, want %q", opGwNS, tc.wantNS)
			}

			// 2. RBAC Role namespace
			for _, d := range kindsOf(docs, "Role") {
				name := nameOf(d)
				if !strings.HasPrefix(name, "assayd-agent-operator-gateway-") {
					continue
				}
				ns := toStr(dig(d, "metadata")["namespace"])
				if ns != tc.wantNS {
					t.Errorf("Role %s namespace=%q, want %q", name, ns, tc.wantNS)
				}
			}

			// 3. RBAC RoleBinding namespace
			for _, d := range kindsOf(docs, "RoleBinding") {
				name := nameOf(d)
				if !strings.HasPrefix(name, "assayd-agent-operator-gateway-") {
					continue
				}
				ns := toStr(dig(d, "metadata")["namespace"])
				if ns != tc.wantNS {
					t.Errorf("RoleBinding %s namespace=%q, want %q", name, ns, tc.wantNS)
				}
			}

			// 4. Admission CEL: the gatewayRef expression contains the namespace
			policies := byName(docs, "ValidatingAdmissionPolicy")
			routePolicy := policies["assayd-gateway-routes"]
			if routePolicy == nil {
				t.Fatal("assayd-gateway-routes policy not found")
			}
			attached := variable(t, routePolicy, "attached")
			// The CEL contains: ... == "gw-ns" or "custom-ns"
			if !strings.Contains(attached, `"`+tc.wantNS+`"`) {
				t.Errorf("assayd-gateway-routes 'attached' variable does not contain %q: %s", tc.wantNS, attached)
			}
		})
	}
}

// B1: Bad identifier refusal tests - table-driven, each failing for the
// intended field.
func TestGatewayIdentifierRefusal(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantError string
	}{
		{
			name:      "gateway.namespace trailing space",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.namespace=gw-ns "},
			wantError: "gateway.namespace",
		},
		{
			name:      "gateway.namespace uppercase",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.namespace=GW-NS"},
			wantError: "gateway.namespace",
		},
		// Note: gateway.namespace="" falls back to .Values.namespace (assayd-system)
		// which is valid, so no error expected. Test removed.
		{
			name:      "gateway.namespace leading digit",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.namespace=1gateway"},
			wantError: "gateway.namespace",
		},
		{
			name:      "gateway.name trailing space",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.name=gw "},
			wantError: "gateway.name",
		},
		{
			name:      "gateway.name uppercase",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.name=GW"},
			wantError: "gateway.name",
		},
		{
			name:      "gateway.name empty",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.name="},
			wantError: "gateway.name",
		},
		{
			name:      "namespace (operator's) trailing space",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "namespace=assayd-system "},
			wantError: "gateway.namespace", // falls back to operator's namespace
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := helmTemplate(t, tc.args...)
			if err == nil {
				t.Errorf("expected failure for %s, but render succeeded", tc.name)
				return
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("expected error to mention %q, got: %v", tc.wantError, err)
			}
		})
	}
}

// B2 (#237): The default image tag matches appVersion and is not published.
// A checkout install must override the tag or set a digest.
func TestDefaultImageTagIsRefusedForCheckoutInstall(t *testing.T) {
	// The default values have operator.image.tag equal to appVersion and no digest
	// Use helmTemplateRaw to bypass the test helper's auto-added tag
	_, err := helmTemplateRaw(t)
	if err == nil {
		t.Error("the default install should fail because the default image tag (matching appVersion) " +
			"is not published; either override operator.image.tag or use a released chart with a digest")
		return
	}
	if !strings.Contains(err.Error(), "not published") {
		t.Errorf("expected error about unpublished image, got: %v", err)
	}
}

func TestExplicitImageTagAllowsRender(t *testing.T) {
	// Setting an explicit tag different from appVersion should work
	// Use helmTemplateRaw to test the actual behavior without the test helper's tag
	_, err := helmTemplateRaw(t, "--set", "operator.image.tag=v1.0.0-custom")
	if err != nil {
		t.Errorf("setting an explicit operator.image.tag should allow render: %v", err)
	}
}

func TestImageDigestAllowsRender(t *testing.T) {
	// Setting a digest (like a released chart) should work even with default tag
	// Use helmTemplateRaw to test the actual behavior without the test helper's tag
	_, err := helmTemplateRaw(t, "--set", "operator.image.digest=sha256:"+strings.Repeat("a", 64))
	if err != nil {
		t.Errorf("setting operator.image.digest should allow render: %v", err)
	}
}

// B3 (#237): createNamespace=false must NOT render the Namespace.
func TestCreateNamespaceFalseDoesNotRenderNamespace(t *testing.T) {
	docs := render(t, "--set", "operator.image.tag=test", "--set", "createNamespace=false")
	for _, d := range kindsOf(docs, "Namespace") {
		t.Errorf("createNamespace=false but a Namespace %q was rendered; "+
			"the chart used `| default true` which treats false as empty", nameOf(d))
	}
}

func TestCreateNamespaceTrueRendersNamespace(t *testing.T) {
	docs := render(t, "--set", "operator.image.tag=test", "--set", "createNamespace=true")
	found := false
	for _, d := range kindsOf(docs, "Namespace") {
		if nameOf(d) == "assayd-system" {
			found = true
		}
	}
	if !found {
		t.Error("createNamespace=true but no Namespace assayd-system was rendered")
	}
}

func TestCreateNamespaceDefaultRendersNamespace(t *testing.T) {
	// Default (not explicitly set) should render the namespace
	docs := render(t, "--set", "operator.image.tag=test")
	found := false
	for _, d := range kindsOf(docs, "Namespace") {
		if nameOf(d) == "assayd-system" {
			found = true
		}
	}
	if !found {
		t.Error("the default install should render the operator's Namespace")
	}
}

// B1: gateway.name also reaches the RBAC resourceNames
func TestGatewayNameReachesRBACResourceNames(t *testing.T) {
	docs := render(t, "--set", "operator.image.tag=test",
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=gw-ns",
		"--set", "gateway.name=custom-gw")

	for _, d := range kindsOf(docs, "Role") {
		if nameOf(d) != "assayd-agent-operator-gateway-labels" {
			continue
		}
		rules := toList(d["rules"])
		if len(rules) == 0 {
			t.Fatal("gateway-labels Role has no rules")
		}
		rule := rules[0].(map[string]any)
		resourceNames := toStrings(rule["resourceNames"])
		if len(resourceNames) != 1 || resourceNames[0] != "custom-gw" {
			t.Errorf("gateway-labels Role resourceNames=%v, want [custom-gw]", resourceNames)
		}
	}

	// Also check operator args
	var opGwName string
	for _, d := range kindsOf(docs, "Deployment") {
		if nameOf(d) != "assayd-agent-operator" {
			continue
		}
		spec := dig(d, "spec", "template", "spec")
		containers := toList(spec["containers"])
		for _, c := range containers {
			cm, _ := c.(map[string]any)
			for _, a := range toStrings(cm["args"]) {
				if strings.HasPrefix(a, "--gateway-name=") {
					opGwName = strings.TrimPrefix(a, "--gateway-name=")
				}
			}
		}
	}
	if opGwName != "custom-gw" {
		t.Errorf("operator --gateway-name=%q, want custom-gw", opGwName)
	}

	// And check admission CEL
	policies := byName(docs, "ValidatingAdmissionPolicy")
	routePolicy := policies["assayd-gateway-routes"]
	if routePolicy == nil {
		t.Fatal("assayd-gateway-routes policy not found")
	}
	attached := variable(t, routePolicy, "attached")
	if !strings.Contains(attached, `"custom-gw"`) {
		t.Errorf("assayd-gateway-routes 'attached' variable does not contain custom-gw: %s", attached)
	}
}

// B1: YAML namespace fields in metadata are quoted. This is not strictly
// necessary for safety since the validation rejects non-DNS-1123 values,
// but it documents the defensive practice.
func TestNamespaceFieldsAreQuoted(t *testing.T) {
	out, err := helmTemplate(t, "--set", "operator.image.tag=test",
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=gw-ns")
	if err != nil {
		t.Fatalf("helm template failed: %v", err)
	}

	// Count quoted vs unquoted namespace fields in metadata sections
	// (not in comments or CEL expressions)
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Skip comments
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Look for unquoted namespace: fields that are YAML metadata
		// (indented by 2 spaces, not in a list)
		if strings.HasPrefix(line, "  namespace:") && !strings.Contains(line, "\"") {
			// Check context - should be in a metadata block
			if i > 0 && strings.HasPrefix(lines[i-1], "metadata:") ||
				(i > 1 && strings.HasPrefix(lines[i-2], "metadata:")) {
				t.Errorf("unquoted namespace field in metadata found at line %d: %s", i+1, trimmed)
			}
		}
	}
}
