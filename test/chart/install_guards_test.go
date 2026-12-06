// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"os"
	"os/exec"
	"path/filepath"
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
		{
			name:   "unmanaged: digit-first namespace (2-platform)",
			args:   []string{"--set", "operator.image.tag=test", "--set", "gateway.enabled=true", "--set", "gateway.servingUrl=http://gw.example:8080", "--set-string", "gateway.namespace=2-platform"},
			wantNS: "2-platform",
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

// A private registry with the appVersion tag is allowed (e.g. mirrored image).
func TestPrivateRepoWithAppVersionTagAllowsRender(t *testing.T) {
	// Use helmTemplateRaw to test without the test helper's auto-added tag
	_, err := helmTemplateRaw(t, "--set", "operator.image.repository=my.registry/assayd-operator")
	if err != nil {
		t.Errorf("private repo with appVersion tag should allow render: %v", err)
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

// A missing createNamespace key (e.g. `helm upgrade --reuse-values` from a
// pre-keep chart) must render the Namespace, not silently drop it.
func TestMissingCreateNamespaceKeyRendersNamespace(t *testing.T) {
	// `helm upgrade --reuse-values` renders the new templates against the OLD
	// release's values, which predate createNamespace. A values file cannot
	// remove a key the chart's own defaults set, so reproduce it on a copy of
	// the chart whose values.yaml lacks the key.
	old := filepath.Join(t.TempDir(), "assayd")
	if err := os.CopyFS(old, os.DirFS(chartPath)); err != nil {
		t.Fatalf("copy chart: %v", err)
	}
	valuesPath := filepath.Join(old, "values.yaml")
	values, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(values), "\n") {
		if !strings.HasPrefix(line, "createNamespace:") {
			kept = append(kept, line)
		}
	}
	if len(kept) == len(strings.Split(string(values), "\n")) {
		t.Fatal("values.yaml has no top-level createNamespace line to remove; update this test")
	}
	if err := os.WriteFile(valuesPath, []byte(strings.Join(kept, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("helm", "template", "assayd", old, "--set", "operator.image.tag=test").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template on the chart without createNamespace: %v\n%s", err, out)
	}
	found := false
	var docs []map[string]any
	for _, d := range parseRendered(t, string(out)) {
		docs = append(docs, d.doc)
	}
	for _, d := range kindsOf(docs, "Namespace") {
		if nameOf(d) == "assayd-system" {
			found = true
		}
	}
	if !found {
		t.Error("with no createNamespace key the Namespace is not rendered, so " +
			"`helm upgrade --reuse-values` from a chart that predates the key would delete it")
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

// Dotted Gateway names (like "edge.prod") are valid DNS-1123 subdomains and
// must be allowed on the unmanaged path. Verify consistency across RBAC, args, and CEL.
func TestDottedGatewayNameAllowedOnUnmanagedPath(t *testing.T) {
	wantName := "edge.prod"
	docs := render(t, "--set", "operator.image.tag=test",
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set-string", "gateway.name="+wantName)

	// 1. RBAC resourceNames must contain the dotted name
	roles := byName(docs, "Role")
	labelsRole := roles["assayd-agent-operator-gateway-labels"]
	if labelsRole == nil {
		t.Fatal("gateway-labels Role not found")
	}
	rules := toList(labelsRole["rules"])
	if len(rules) == 0 {
		t.Fatal("gateway-labels Role has no rules")
	}
	rule := rules[0].(map[string]any)
	resourceNames := toStrings(rule["resourceNames"])
	if len(resourceNames) != 1 || resourceNames[0] != wantName {
		t.Errorf("gateway-labels Role resourceNames=%v, want [%s]", resourceNames, wantName)
	}

	// 2. Operator args must have the dotted name
	deployments := byName(docs, "Deployment")
	opDeploy := deployments["assayd-agent-operator"]
	if opDeploy == nil {
		t.Fatal("Deployment assayd-agent-operator not found")
	}
	spec := dig(opDeploy, "spec", "template", "spec")
	containers := toList(spec["containers"])
	var foundArg bool
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		for _, a := range toStrings(cm["args"]) {
			if strings.HasPrefix(a, "--gateway-name=") {
				foundArg = true
				got := strings.TrimPrefix(a, "--gateway-name=")
				if got != wantName {
					t.Errorf("operator --gateway-name=%q, want %q", got, wantName)
				}
			}
		}
	}
	if !foundArg {
		t.Error("operator --gateway-name arg not found")
	}

	// 3. CEL attached variable must contain the dotted name as a quoted string
	policies := byName(docs, "ValidatingAdmissionPolicy")
	routePolicy := policies["assayd-gateway-routes"]
	if routePolicy == nil {
		t.Fatal("assayd-gateway-routes policy not found")
	}
	attached := variable(t, routePolicy, "attached")
	if !strings.Contains(attached, `"`+wantName+`"`) {
		t.Errorf("assayd-gateway-routes 'attached' variable does not contain %q: %s", wantName, attached)
	}
}

// Namespace values survive YAML parsing as strings when quoted properly.
// Render with YAML-coercible values (pure digits) and verify that parsed YAML
// at ALL namespace sites contains the exact string. YAML 1.1 would coerce
// "123" to int 123 if unquoted.
func TestNamespaceValuesPreservedThroughYAML(t *testing.T) {
	// Use pure-digit namespaces that YAML 1.1 would coerce to ints if unquoted
	wantOpNS := "123"
	wantGwNS := "456"
	docs := render(t, "--set", "operator.image.tag=test",
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set-string", "gateway.namespace="+wantGwNS,
		"--set-string", "namespace="+wantOpNS)

	// 1. The Namespace object's metadata.name must be the exact string
	namespaces := byName(docs, "Namespace")
	opNS := namespaces[wantOpNS]
	if opNS == nil {
		t.Errorf("Namespace %q not found; got names: %v", wantOpNS, mapKeys(namespaces))
	}

	// 2. ALL namespaced objects in the operator namespace must have metadata.namespace
	// as the exact string. This catches unquoted namespace fields that YAML would coerce.
	opNSObjects := map[string][]string{
		"ServiceAccount":      {"assayd-agent-operator"},
		"Deployment":          {"assayd-agent-operator"},
		"PodDisruptionBudget": {"assayd-agent-operator"},
	}
	for kind, names := range opNSObjects {
		objects := byName(docs, kind)
		for _, name := range names {
			obj := objects[name]
			if obj == nil {
				t.Errorf("%s %s not found", kind, name)
				continue
			}
			ns := toStr(dig(obj, "metadata")["namespace"])
			if ns != wantOpNS {
				t.Errorf("%s %s: metadata.namespace=%q, want %q", kind, name, ns, wantOpNS)
			}
		}
	}

	// 4. Gateway Roles must be in the gateway namespace
	requiredRoles := []string{"assayd-agent-operator-gateway-events", "assayd-agent-operator-gateway-labels"}
	roles := byName(docs, "Role")
	for _, roleName := range requiredRoles {
		role := roles[roleName]
		if role == nil {
			t.Errorf("required Role %s not found", roleName)
			continue
		}
		ns := toStr(dig(role, "metadata")["namespace"])
		if ns != wantGwNS {
			t.Errorf("Role %s: metadata.namespace=%q, want %q", roleName, ns, wantGwNS)
		}
	}

	// 5. Gateway RoleBindings must be in the gateway namespace with correct subject
	requiredBindings := []string{"assayd-agent-operator-gateway-events", "assayd-agent-operator-gateway-labels"}
	bindings := byName(docs, "RoleBinding")
	for _, bindingName := range requiredBindings {
		binding := bindings[bindingName]
		if binding == nil {
			t.Errorf("required RoleBinding %s not found", bindingName)
			continue
		}
		ns := toStr(dig(binding, "metadata")["namespace"])
		if ns != wantGwNS {
			t.Errorf("RoleBinding %s: metadata.namespace=%q, want %q", bindingName, ns, wantGwNS)
		}
		// Check subjects
		subjects := toList(binding["subjects"])
		if len(subjects) == 0 {
			t.Errorf("RoleBinding %s has no subjects", bindingName)
			continue
		}
		for i, s := range subjects {
			sm, ok := s.(map[string]any)
			if !ok {
				t.Errorf("RoleBinding %s subject[%d] is %T, not map", bindingName, i, s)
				continue
			}
			subNS := toStr(sm["namespace"])
			if subNS != wantOpNS {
				t.Errorf("RoleBinding %s subject[%d].namespace=%q, want %q", bindingName, i, subNS, wantOpNS)
			}
		}
	}

	// 6. ClusterRoleBindings must have correct subject namespace
	crbs := kindsOf(docs, "ClusterRoleBinding")
	if len(crbs) == 0 {
		t.Error("no ClusterRoleBindings found")
	}
	for _, crb := range crbs {
		subjects := toList(crb["subjects"])
		for i, s := range subjects {
			sm, ok := s.(map[string]any)
			if !ok {
				t.Errorf("ClusterRoleBinding %s subject[%d] is %T, not map", nameOf(crb), i, s)
				continue
			}
			subNS := toStr(sm["namespace"])
			if subNS != wantOpNS {
				t.Errorf("ClusterRoleBinding %s subject[%d].namespace=%q, want %q", nameOf(crb), i, subNS, wantOpNS)
			}
		}
	}

	// 7. Operator args must have gateway namespace as string
	deployments := byName(docs, "Deployment")
	opDeploy := deployments["assayd-agent-operator"]
	if opDeploy == nil {
		t.Fatal("Deployment assayd-agent-operator not found")
	}
	spec := dig(opDeploy, "spec", "template", "spec")
	containers := toList(spec["containers"])
	var foundGwNSArg bool
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		for _, a := range toStrings(cm["args"]) {
			if strings.HasPrefix(a, "--gateway-namespace=") {
				foundGwNSArg = true
				got := strings.TrimPrefix(a, "--gateway-namespace=")
				if got != wantGwNS {
					t.Errorf("operator --gateway-namespace=%q, want %q", got, wantGwNS)
				}
			}
		}
	}
	if !foundGwNSArg {
		t.Error("operator --gateway-namespace arg not found")
	}

	// 8. CEL variables must contain the gateway namespace as a quoted string
	policies := byName(docs, "ValidatingAdmissionPolicy")
	routePolicy := policies["assayd-gateway-routes"]
	if routePolicy == nil {
		t.Fatal("assayd-gateway-routes policy not found")
	}
	attached := variable(t, routePolicy, "attached")
	if !strings.Contains(attached, `"`+wantGwNS+`"`) {
		t.Errorf("assayd-gateway-routes 'attached' variable does not contain %q: %s", wantGwNS, attached)
	}
	wasAttached := variable(t, routePolicy, "wasAttached")
	if !strings.Contains(wasAttached, `"`+wantGwNS+`"`) {
		t.Errorf("assayd-gateway-routes 'wasAttached' variable does not contain %q: %s", wantGwNS, wasAttached)
	}
}

// mapKeys returns the keys of a map for error messages.
func mapKeys(m map[string]map[string]any) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// All Namespaces carry helm.sh/resource-policy: keep so Helm won't delete them.
func TestNamespaceHasKeepAnnotation(t *testing.T) {
	// Test operator namespace (always rendered)
	t.Run("operator namespace", func(t *testing.T) {
		docs := render(t, "--set", "operator.image.tag=test")
		namespaces := kindsOf(docs, "Namespace")
		if len(namespaces) == 0 {
			t.Fatal("no Namespace rendered")
		}
		for _, d := range namespaces {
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
	})

	// Test managed Gateway namespace (rendered when gateway.managed=true)
	t.Run("managed gateway namespace", func(t *testing.T) {
		docs := render(t, "--set", "operator.image.tag=test",
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=assayd-gateway")
		namespaces := byName(docs, "Namespace")
		gwNS := namespaces["assayd-gateway"]
		if gwNS == nil {
			t.Fatal("Gateway Namespace not rendered")
		}
		annotations, _ := dig(gwNS, "metadata")["annotations"].(map[string]any)
		if annotations == nil {
			t.Fatal("Gateway Namespace has no annotations")
		}
		policy := toStr(annotations["helm.sh/resource-policy"])
		if policy != "keep" {
			t.Errorf("Gateway Namespace has helm.sh/resource-policy=%q, want keep", policy)
		}
	})
}
