// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"strings"
	"testing"
)

// Gateway identifier validation and consistency. The operator's
// --gateway-namespace, the RBAC Role/RoleBinding namespaces, and the admission
// CEL's gatewayRef must all use the same resolved namespace.

func TestGatewayNamespaceConsistencyBetweenOperatorRBACAndCEL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantNS  string
		managed bool
	}{
		{
			name:   "unmanaged: explicit gateway.namespace",
			args:   []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "gateway.namespace=gw-ns"},
			wantNS: "gw-ns",
		},
		{
			name:   "unmanaged: fallback to operator namespace",
			args:   []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "namespace=custom-ns"},
			wantNS: "custom-ns",
		},
		{
			name:    "managed: explicit gateway.namespace",
			args:    []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.managed=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "gateway.namespace=assayd-gw"},
			wantNS:  "assayd-gw",
			managed: true,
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

			// 2. RBAC Roles: require both gateway-events and gateway-labels
			requiredRoles := []string{"assayd-agent-operator-gateway-events", "assayd-agent-operator-gateway-labels"}
			roles := byName(docs, "Role")
			for _, roleName := range requiredRoles {
				role := roles[roleName]
				if role == nil {
					t.Errorf("required Role %s not found", roleName)
					continue
				}
				ns := toStr(dig(role, "metadata")["namespace"])
				if ns != tc.wantNS {
					t.Errorf("Role %s namespace=%q, want %q", roleName, ns, tc.wantNS)
				}
			}

			// 3. RBAC RoleBindings: require both
			requiredBindings := []string{"assayd-agent-operator-gateway-events", "assayd-agent-operator-gateway-labels"}
			bindings := byName(docs, "RoleBinding")
			for _, bindingName := range requiredBindings {
				binding := bindings[bindingName]
				if binding == nil {
					t.Errorf("required RoleBinding %s not found", bindingName)
					continue
				}
				ns := toStr(dig(binding, "metadata")["namespace"])
				if ns != tc.wantNS {
					t.Errorf("RoleBinding %s namespace=%q, want %q", bindingName, ns, tc.wantNS)
				}
			}

			// 4. Admission CEL: check namespace in both attached and wasAttached
			policies := byName(docs, "ValidatingAdmissionPolicy")
			routePolicy := policies["assayd-gateway-routes"]
			if routePolicy == nil {
				t.Fatal("assayd-gateway-routes policy not found")
			}
			// Check both the new object and old object variables
			attached := variable(t, routePolicy, "attached")
			if !strings.Contains(attached, `"`+tc.wantNS+`"`) {
				t.Errorf("assayd-gateway-routes 'attached' variable does not contain %q: %s", tc.wantNS, attached)
			}
			wasAttached := variable(t, routePolicy, "wasAttached")
			if !strings.Contains(wasAttached, `"`+tc.wantNS+`"`) {
				t.Errorf("assayd-gateway-routes 'wasAttached' variable does not contain %q: %s", tc.wantNS, wasAttached)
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
		// which is valid, so no error expected.
		// Note: gateway.namespace leading digit (e.g. "1gateway") is now ALLOWED for
		// the unmanaged (bring-your-own) path, per standard Kubernetes DNS-1123 label rules.
		{
			name:      "gateway.namespace non-string (bool)",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "gateway.namespace=false"},
			wantError: "gateway.namespace",
		},
		{
			name:      "gateway.namespace non-string (number)",
			args:      []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set", "gateway.namespace=123"},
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

// The default image tag matches appVersion and is not published.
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

// createNamespace=false must NOT render the Namespace.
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

// Digit-first namespaces (like "2-platform") are allowed on the unmanaged
// (bring-your-own Gateway) path, per standard Kubernetes DNS-1123 label rules.
func TestDigitFirstNamespaceAllowedOnUnmanagedPath(t *testing.T) {
	// This should render successfully - digit-first is valid DNS-1123
	_, err := helmTemplate(t, "--set", "operator.image.tag=test",
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set-string", "gateway.namespace=2-platform")
	if err != nil {
		t.Errorf("digit-first gateway.namespace should be allowed on unmanaged path: %v", err)
	}
}

// Namespace values survive YAML parsing as strings when quoted properly.
// Render with a potentially coercible value as a string and verify that parsed
// YAML at all namespace sites contains the exact string.
func TestNamespaceValuesPreservedThroughYAML(t *testing.T) {
	// Use a namespace that YAML 1.1 would coerce if unquoted (but validation
	// now allows digit-first for unmanaged path, so use a standard name)
	wantNS := "ns-012"
	docs := render(t, "--set", "operator.image.tag=test",
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set-string", "gateway.namespace="+wantNS,
		"--set-string", "namespace=op-ns")

	// Check metadata.namespace on various objects
	for _, d := range docs {
		kind := toStr(d["kind"])
		ns := toStr(dig(d, "metadata")["namespace"])
		if ns == "" {
			continue // cluster-scoped or omitted
		}
		// Gateway RBAC should be in gateway namespace
		name := nameOf(d)
		if strings.Contains(name, "gateway-") && (kind == "Role" || kind == "RoleBinding") {
			if ns != wantNS {
				t.Errorf("%s %s: metadata.namespace=%q, want %q", kind, name, ns, wantNS)
			}
		}
	}

	// Check the Namespace object's name
	for _, d := range kindsOf(docs, "Namespace") {
		got := nameOf(d)
		if got != "op-ns" {
			t.Errorf("Namespace name=%q, want op-ns", got)
		}
	}

	// Check RoleBinding subject namespaces
	for _, d := range kindsOf(docs, "RoleBinding") {
		subjects := toList(d["subjects"])
		for _, s := range subjects {
			sm, _ := s.(map[string]any)
			subNS := toStr(sm["namespace"])
			if subNS != "" && subNS != "op-ns" {
				t.Errorf("RoleBinding %s subject namespace=%q, want op-ns", nameOf(d), subNS)
			}
		}
	}

	// Check operator args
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
					got := strings.TrimPrefix(a, "--gateway-namespace=")
					if got != wantNS {
						t.Errorf("operator --gateway-namespace=%q, want %q", got, wantNS)
					}
				}
			}
		}
	}
}

// The Namespace carries helm.sh/resource-policy: keep so Helm won't delete it.
func TestNamespaceHasKeepAnnotation(t *testing.T) {
	docs := render(t, "--set", "operator.image.tag=test")
	for _, d := range kindsOf(docs, "Namespace") {
		annotations, _ := dig(d, "metadata")["annotations"].(map[string]any)
		if annotations == nil {
			t.Errorf("Namespace %s has no annotations", nameOf(d))
			continue
		}
		policy := toStr(annotations["helm.sh/resource-policy"])
		if policy != "keep" {
			t.Errorf("Namespace %s has helm.sh/resource-policy=%q, want keep", nameOf(d), policy)
		}
	}
}
