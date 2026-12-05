// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// WS-1c (#80): the chart ships an optional Gateway behind gateway.managed.
// The default install renders exactly as before: no Gateway, no namespace for
// it. With the flag on the chart renders a Gateway with the shape design 03's
// hack/e2e.sh created by hand, and its namespace with PodSecurity baseline.

func TestDefaultRenderHasNoGateway(t *testing.T) {
	docs := render(t)
	for _, d := range docs {
		kind := toStr(d["kind"])
		if kind == "Gateway" {
			t.Errorf("gateway.managed defaults to false and the chart renders a Gateway %q; "+
				"the default install must render exactly as before", nameOf(d))
		}
	}
	// The only namespace the default renders is the operator's own,
	// assayd-system.
	for _, d := range kindsOf(docs, "Namespace") {
		if name := nameOf(d); name != "assayd-system" {
			t.Errorf("the default install renders a Namespace %q besides assayd-system; "+
				"the gateway.managed flag should be off by default", name)
		}
	}
}

// gateway.managed without gateway.enabled is a configuration error: the
// operator must know the Gateway exists to route through it.
func TestManagedWithoutEnabledIsRefused(t *testing.T) {
	_, err := helmTemplate(t, "--set", "gateway.managed=true", "--set", "gateway.namespace=assayd-gateway")
	if err == nil {
		t.Error("gateway.managed=true without gateway.enabled=true was accepted; " +
			"the chart should refuse this because the operator would not know to use it")
	}
}

// gateway.managed without gateway.namespace is refused: the namespace must be
// explicit and distinct from the operator's.
func TestManagedWithoutNamespaceIsRefused(t *testing.T) {
	_, err := helmTemplate(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.managed=true",
		"--set", "gateway.servingUrl=http://gw.example:8080")
	if err == nil {
		t.Error("gateway.managed=true without gateway.namespace was accepted; " +
			"the chart should require an explicit namespace distinct from the operator's")
	}
}

// gateway.namespace equal to the operator's namespace is refused: the two have
// incompatible PSA labels (baseline vs restricted).
func TestManagedWithSameNamespaceAsOperatorIsRefused(t *testing.T) {
	_, err := helmTemplate(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.managed=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=assayd-system") // same as default operator namespace
	if err == nil {
		t.Error("gateway.namespace=assayd-system (same as operator namespace) was accepted; " +
			"the chart should refuse this because the two have incompatible PSA labels")
	}
}

// Noncanonical gateway.namespace values are refused: trailing spaces, uppercase,
// empty, too long, and other invalid DNS-1123 labels could cause namespace
// mismatches (YAML strips trailing spaces, admission CEL compares the raw string).
func TestManagedWithNoncanonicalNamespaceIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"trailing space", "assayd-gateway "},
		{"uppercase", "Assayd-Gateway"},
		{"empty", ""},
		{"leading hyphen", "-assayd-gateway"},
		{"trailing hyphen", "assayd-gateway-"},
		{"underscore", "assayd_gateway"},
		{"64 chars", "a123456789012345678901234567890123456789012345678901234567890123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := helmTemplate(t,
				"--set", "gateway.enabled=true",
				"--set", "gateway.managed=true",
				"--set", "gateway.servingUrl=http://gw.example:8080",
				"--set", "gateway.namespace="+tc.value)
			if err == nil {
				t.Errorf("gateway.namespace=%q was accepted; "+
					"the chart should refuse noncanonical DNS-1123 labels", tc.value)
			}
		})
	}
	// 63 chars must pass
	t.Run("63 chars passes", func(t *testing.T) {
		_, err := helmTemplate(t,
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=a12345678901234567890123456789012345678901234567890123456789012")
		if err != nil {
			t.Errorf("63-char gateway.namespace was refused: %v", err)
		}
	})
}

// Noncanonical gateway.name values are refused.
func TestManagedWithNoncanonicalNameIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"trailing space", "assayd "},
		{"uppercase", "Assayd"},
		{"empty", ""},
		{"leading hyphen", "-assayd"},
		{"trailing hyphen", "assayd-"},
		{"64 chars", "a123456789012345678901234567890123456789012345678901234567890123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := helmTemplate(t,
				"--set", "gateway.enabled=true",
				"--set", "gateway.managed=true",
				"--set", "gateway.servingUrl=http://gw.example:8080",
				"--set", "gateway.namespace=assayd-gateway",
				"--set", "gateway.name="+tc.value)
			if err == nil {
				t.Errorf("gateway.name=%q was accepted; "+
					"the chart should refuse noncanonical DNS-1123 labels", tc.value)
			}
		})
	}
	// 63 chars must pass
	t.Run("63 chars passes", func(t *testing.T) {
		_, err := helmTemplate(t,
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=assayd-gateway",
			"--set", "gateway.name=a12345678901234567890123456789012345678901234567890123456789012")
		if err != nil {
			t.Errorf("63-char gateway.name was refused: %v", err)
		}
	})
}

// A noncanonical operator namespace is refused when managed=true, because
// a trailing-space operator namespace would compare unequal to gateway.namespace
// but render as the same Namespace name.
func TestManagedWithNoncanonicalOperatorNamespaceIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"trailing space", "assayd-system "},
		{"uppercase", "Assayd-System"},
		{"empty", ""},
		{"64 chars", "a123456789012345678901234567890123456789012345678901234567890123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := helmTemplate(t,
				"--set", "gateway.enabled=true",
				"--set", "gateway.managed=true",
				"--set", "gateway.servingUrl=http://gw.example:8080",
				"--set", "gateway.namespace=assayd-gateway",
				"--set", "namespace="+tc.value)
			if err == nil {
				t.Errorf("namespace=%q (operator namespace) was accepted with managed=true; "+
					"the chart should refuse noncanonical DNS-1123 labels", tc.value)
			}
		})
	}
	// 63 chars must pass
	t.Run("63 chars passes", func(t *testing.T) {
		_, err := helmTemplate(t,
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=assayd-gateway",
			"--set", "namespace=a12345678901234567890123456789012345678901234567890123456789012")
		if err != nil {
			t.Errorf("63-char namespace was refused: %v", err)
		}
	})
}

// YAML 1.1 coercible values (yes/no/on/off/true/false/null and all-digit strings)
// are refused because other templates render them unquoted, causing inconsistent
// parsing. The scope cut: refuse rather than accommodate.
func TestManagedWithYAMLCoercibleValuesIsRefused(t *testing.T) {
	// Values that YAML 1.1 coerces to booleans, null, or numbers
	coercible := []string{"y", "n", "yes", "no", "on", "off", "true", "false", "null", "123", "0x10", "0b10", "0o77", "1e3"}

	for _, val := range coercible {
		// gateway.namespace
		t.Run("gateway.namespace="+val, func(t *testing.T) {
			_, err := helmTemplate(t,
				"--set", "gateway.enabled=true",
				"--set", "gateway.managed=true",
				"--set", "gateway.servingUrl=http://gw.example:8080",
				"--set-string", "gateway.namespace="+val)
			if err == nil {
				t.Errorf("gateway.namespace=%q was accepted; "+
					"the chart should refuse YAML-coercible values", val)
			}
		})

		// gateway.name
		t.Run("gateway.name="+val, func(t *testing.T) {
			_, err := helmTemplate(t,
				"--set", "gateway.enabled=true",
				"--set", "gateway.managed=true",
				"--set", "gateway.servingUrl=http://gw.example:8080",
				"--set", "gateway.namespace=assayd-gateway",
				"--set-string", "gateway.name="+val)
			if err == nil {
				t.Errorf("gateway.name=%q was accepted; "+
					"the chart should refuse YAML-coercible values", val)
			}
		})

		// namespace (operator)
		t.Run("namespace="+val, func(t *testing.T) {
			_, err := helmTemplate(t,
				"--set", "gateway.enabled=true",
				"--set", "gateway.managed=true",
				"--set", "gateway.servingUrl=http://gw.example:8080",
				"--set", "gateway.namespace=assayd-gateway",
				"--set-string", "namespace="+val)
			if err == nil {
				t.Errorf("namespace=%q was accepted; "+
					"the chart should refuse YAML-coercible values", val)
			}
		})
	}
}

// Non-string values passed via --set (not --set-string) are refused.
// --set gateway.namespace=false passes a boolean, not the string "false".
func TestManagedWithNonStringValuesIsRefused(t *testing.T) {
	// gateway.namespace as boolean
	t.Run("gateway.namespace=false (bool)", func(t *testing.T) {
		_, err := helmTemplate(t,
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=false") // boolean, not string
		if err == nil || !strings.Contains(err.Error(), "--set-string gateway.namespace") {
			t.Errorf("gateway.namespace=false (boolean): err %v; want a refusal naming --set-string gateway.namespace", err)
		}
	})

	// gateway.name as boolean
	t.Run("gateway.name=true (bool)", func(t *testing.T) {
		_, err := helmTemplate(t,
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=assayd-gateway",
			"--set", "gateway.name=true") // boolean, not string
		if err == nil || !strings.Contains(err.Error(), "--set-string gateway.name") {
			t.Errorf("gateway.name=true (boolean): err %v; want a refusal naming --set-string gateway.name", err)
		}
	})

	// namespace (operator) as boolean
	t.Run("namespace=false (bool)", func(t *testing.T) {
		_, err := helmTemplate(t,
			"--set", "gateway.enabled=true",
			"--set", "gateway.managed=true",
			"--set", "gateway.servingUrl=http://gw.example:8080",
			"--set", "gateway.namespace=assayd-gateway",
			"--set", "namespace=false") // boolean, not string
		if err == nil || !strings.Contains(err.Error(), "--set-string namespace") {
			t.Errorf("namespace=false (boolean): err %v; want a refusal naming --set-string namespace", err)
		}
	})
}

// With gateway.managed=true the chart renders the Gateway and its namespace.
func TestManagedGatewayRendersTheGatewayAndNamespace(t *testing.T) {
	docs := render(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.managed=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=assayd-gateway")

	// Gateway
	gateways := kindsOf(docs, "Gateway")
	if len(gateways) != 1 {
		t.Fatalf("expected 1 Gateway, got %d", len(gateways))
	}
	gw := gateways[0]
	if nameOf(gw) != "assayd" {
		t.Errorf("Gateway name is %q, want %q (the default gateway.name)", nameOf(gw), "assayd")
	}
	if ns := toStr(dig(gw, "metadata")["namespace"]); ns != "assayd-gateway" {
		t.Errorf("Gateway namespace is %q, want %q", ns, "assayd-gateway")
	}
	if class := toStr(dig(gw, "spec")["gatewayClassName"]); class != "agentgateway" {
		t.Errorf("Gateway gatewayClassName is %q, want %q", class, "agentgateway")
	}

	// Listeners
	listeners := toList(dig(gw, "spec")["listeners"])
	if len(listeners) != 2 {
		t.Fatalf("expected 2 listeners, got %d", len(listeners))
	}
	listenerByName := map[string]map[string]any{}
	for _, l := range listeners {
		lm, _ := l.(map[string]any)
		listenerByName[toStr(lm["name"])] = lm
	}

	// http listener: port 8080, selects run-namespace label ONLY
	http := listenerByName["http"]
	if http == nil {
		t.Fatal("no http listener")
	}
	if port := toInt(http["port"]); port != 8080 {
		t.Errorf("http listener port is %d, want 8080", port)
	}
	if proto := toStr(http["protocol"]); proto != "HTTP" {
		t.Errorf("http listener protocol is %q, want HTTP", proto)
	}
	httpAllowed := dig(http, "allowedRoutes")
	httpNS := dig(httpAllowed, "namespaces")
	if from := toStr(httpNS["from"]); from != "Selector" {
		t.Errorf("http listener allowedRoutes.namespaces.from is %q, want Selector", from)
	}
	httpSelector := dig(httpNS, "selector")
	// Assert the ENTIRE selector: matchLabels AND absence of matchExpressions.
	// An added matchExpressions excluding run namespaces would otherwise survive.
	wantSelector := map[string]any{
		"matchLabels": map[string]any{"assayd.dev/run-namespace": "true"},
	}
	if !reflect.DeepEqual(httpSelector, wantSelector) {
		t.Errorf("http listener selector is %v, want exactly %v (matchLabels only, no matchExpressions)",
			httpSelector, wantSelector)
	}

	// tools listener: port 8081, same namespace
	tools := listenerByName["tools"]
	if tools == nil {
		t.Fatal("no tools listener")
	}
	if port := toInt(tools["port"]); port != 8081 {
		t.Errorf("tools listener port is %d, want 8081", port)
	}
	toolsAllowed := dig(tools, "allowedRoutes")
	toolsNS := dig(toolsAllowed, "namespaces")
	if from := toStr(toolsNS["from"]); from != "Same" {
		t.Errorf("tools listener allowedRoutes.namespaces.from is %q, want Same", from)
	}

	// Gateway namespace: must exist with PSA baseline
	namespaces := byName(docs, "Namespace")
	gwNS := namespaces["assayd-gateway"]
	if gwNS == nil {
		t.Fatal("gateway.managed renders no namespace for the Gateway")
	}
	labels := dig(gwNS, "metadata")["labels"].(map[string]any)
	if psa := toStr(labels["pod-security.kubernetes.io/enforce"]); psa != "baseline" {
		t.Errorf("gateway namespace PSA is %q, want baseline (agentgateway proxy cannot run "+
			"under restricted: design 07 A6.3)", psa)
	}
}

// The quickstart values must render a valid Gateway shape with EXACT URLs.
func TestQuickstartValuesRenderAValidGateway(t *testing.T) {
	docs := render(t, "-f", filepath.Join(chartPath, "values-quickstart.yaml"))

	// Must have a Gateway
	gateways := kindsOf(docs, "Gateway")
	if len(gateways) != 1 {
		t.Fatalf("quickstart values: expected 1 Gateway, got %d", len(gateways))
	}
	gw := gateways[0]
	if nameOf(gw) != "assayd" {
		t.Errorf("quickstart Gateway name is %q, want assayd", nameOf(gw))
	}
	if ns := toStr(dig(gw, "metadata")["namespace"]); ns != "assayd-gateway" {
		t.Errorf("quickstart Gateway namespace is %q, want assayd-gateway", ns)
	}

	// Must have the namespace
	namespaces := byName(docs, "Namespace")
	if namespaces["assayd-gateway"] == nil {
		t.Error("quickstart values: no namespace assayd-gateway rendered")
	}

	// Operator must get the right flags with EXACT values
	args := operatorArgs(t, "-f", filepath.Join(chartPath, "values-quickstart.yaml"))

	// Exact gateway-serving-url (Service name is gateway name, not gateway-name-agentgateway)
	wantServingUrl := "--gateway-serving-url=http://assayd.assayd-gateway.svc.cluster.local:8080"
	if !contains(args, wantServingUrl) {
		t.Errorf("quickstart: operator does not get %s: %v", wantServingUrl, args)
	}

	// Exact gateway-url
	wantUrl := "--gateway-url=http://assayd.assayd-gateway.svc.cluster.local:8081"
	if !contains(args, wantUrl) {
		t.Errorf("quickstart: operator does not get %s: %v", wantUrl, args)
	}

	if !contains(args, "--gateway-enabled=true") {
		t.Errorf("quickstart: operator does not get --gateway-enabled=true: %v", args)
	}

	// profile: local forces exactly one replica
	for _, d := range kindsOf(docs, "Deployment") {
		if nameOf(d) != "assayd-agent-operator" {
			continue
		}
		replicas := toInt(dig(d, "spec")["replicas"])
		if replicas != 1 {
			t.Errorf("quickstart renders %d operator replicas, want exactly 1 "+
				"(profile: local forces single replica for --wait to complete)", replicas)
		}
	}
}

// gateway.name reaches the rendered Gateway.
func TestGatewayNameReachesTheGateway(t *testing.T) {
	docs := render(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.managed=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=assayd-gateway",
		"--set", "gateway.name=edge")
	gws := kindsOf(docs, "Gateway")
	if len(gws) != 1 || nameOf(gws[0]) != "edge" {
		t.Errorf("gateway.name=edge did not reach the Gateway: got %v", gws)
	}
}

// The managed Gateway's namespace does not duplicate the operator's when both
// are distinct: check the output has two distinct namespaces.
func TestGatewayNamespaceAndOperatorNamespaceAreBothRendered(t *testing.T) {
	docs := render(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.managed=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=assayd-gateway")
	namespaces := byName(docs, "Namespace")
	if _, ok := namespaces["assayd-system"]; !ok {
		t.Error("no assayd-system namespace rendered for the operator")
	}
	if _, ok := namespaces["assayd-gateway"]; !ok {
		t.Error("no assayd-gateway namespace rendered for the Gateway")
	}
	// The Gateway's namespace must be PSA baseline, the operator's restricted.
	opLabels := dig(namespaces["assayd-system"], "metadata")["labels"].(map[string]any)
	gwLabels := dig(namespaces["assayd-gateway"], "metadata")["labels"].(map[string]any)
	if toStr(opLabels["pod-security.kubernetes.io/enforce"]) != "restricted" {
		t.Error("operator namespace is not PSA restricted")
	}
	if toStr(gwLabels["pod-security.kubernetes.io/enforce"]) != "baseline" {
		t.Error("gateway namespace is not PSA baseline")
	}
}

// Helper: get integer from any
func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// Verify that renderMatrix contains the quickstart profile, so it's tested
// for stateful dependencies and binding subjects. FAIL, not skip.
func TestQuickstartIsInRenderMatrix(t *testing.T) {
	quickstartPath := filepath.Join(chartPath, "values-quickstart.yaml")
	for _, row := range renderMatrix {
		for i, arg := range row.args {
			if arg == "-f" && i+1 < len(row.args) && row.args[i+1] == quickstartPath {
				return // found
			}
		}
	}
	t.Fatal("quickstart is not in renderMatrix; add it there so it is tested for " +
		"stateful dependencies and binding subjects")
}

// Verify no RBAC is added by the managed Gateway (the Gateway itself needs no
// RBAC grants; the roles are already granted by gateway.enabled).
// Compare all four RBAC kinds exactly.
func TestManagedGatewayAddsNoRBAC(t *testing.T) {
	// Render with gateway.enabled only
	enabledOnly := render(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=assayd-gateway")

	// Render with both enabled and managed
	enabledAndManaged := render(t,
		"--set", "gateway.enabled=true",
		"--set", "gateway.managed=true",
		"--set", "gateway.servingUrl=http://gw.example:8080",
		"--set", "gateway.namespace=assayd-gateway")

	// Compare all four RBAC kinds
	for _, kind := range []string{"ClusterRole", "ClusterRoleBinding", "Role", "RoleBinding"} {
		enabled := byName(enabledOnly, kind)
		managed := byName(enabledAndManaged, kind)
		if !reflect.DeepEqual(enabled, managed) {
			t.Errorf("gateway.managed changes %s objects; it should only render the Gateway. "+
				"enabled-only: %v, enabled+managed: %v", kind, namesOf(enabled), namesOf(managed))
		}
	}
}

// namesOf returns the keys of a map as a slice for error messages.
func namesOf(m map[string]map[string]any) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
