// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"
)

// Test matrix row: "Route created PREPARED (no backendRefs)"
// Killing mutation: Create with backendRef
func TestRenderToolRoute_PreparedHasNoBackendRefs(t *testing.T) {
	gw := gwConfigForTest()
	route := RenderToolRoute("agent1", "ns1", "uid-123", gw, ToolRoutePrepared, "")

	for _, rule := range route.Spec.Rules {
		if len(rule.BackendRefs) > 0 {
			t.Fatalf("PREPARED route should have no backendRefs, got %d", len(rule.BackendRefs))
		}
	}
}

// Test: published route has one backendRef
func TestRenderToolRoute_PublishedHasBackendRef(t *testing.T) {
	gw := gwConfigForTest()
	route := RenderToolRoute("agent1", "ns1", "uid-123", gw, ToolRoutePublished, "my-backend")

	if len(route.Spec.Rules) == 0 {
		t.Fatal("route should have at least one rule")
	}
	rule := route.Spec.Rules[0]
	if len(rule.BackendRefs) != 1 {
		t.Fatalf("PUBLISHED route should have exactly one backendRef, got %d", len(rule.BackendRefs))
	}

	ref := rule.BackendRefs[0]
	if ref.Group == nil || string(*ref.Group) != "agentgateway.dev" {
		t.Errorf("backendRef group = %v, want agentgateway.dev", ref.Group)
	}
	if ref.Kind == nil || string(*ref.Kind) != "AgentgatewayBackend" {
		t.Errorf("backendRef kind = %v, want AgentgatewayBackend", ref.Kind)
	}
	if string(ref.Name) != "my-backend" {
		t.Errorf("backendRef name = %q, want %q", ref.Name, "my-backend")
	}
}

// Test: sole parent is the assayd Gateway with sectionName "tools"
func TestRenderToolRoute_SoleToolsParent(t *testing.T) {
	gw := gwConfigForTest()
	route := RenderToolRoute("agent1", "ns1", "uid-123", gw, ToolRoutePrepared, "")

	if len(route.Spec.ParentRefs) != 1 {
		t.Fatalf("route should have exactly one parentRef, got %d", len(route.Spec.ParentRefs))
	}

	parent := route.Spec.ParentRefs[0]
	if parent.Group == nil || string(*parent.Group) != gatewayv1.GroupName {
		t.Errorf("parent group = %v, want %s", parent.Group, gatewayv1.GroupName)
	}
	if parent.Kind == nil || string(*parent.Kind) != "Gateway" {
		t.Errorf("parent kind = %v, want Gateway", parent.Kind)
	}
	if string(parent.Name) != gw.Name {
		t.Errorf("parent name = %q, want %q", parent.Name, gw.Name)
	}
	if parent.Namespace == nil || string(*parent.Namespace) != gw.Namespace {
		t.Errorf("parent namespace = %v, want %s", parent.Namespace, gw.Namespace)
	}
	if parent.SectionName == nil || string(*parent.SectionName) != ToolsListenerName {
		t.Errorf("parent sectionName = %v, want %s", parent.SectionName, ToolsListenerName)
	}
}

// Test: hostname is <agent>.<namespace>.tools.<suffix>
func TestRenderToolRoute_ToolsHostname(t *testing.T) {
	gw := gwConfigForTest()
	route := RenderToolRoute("agent1", "ns1", "uid-123", gw, ToolRoutePrepared, "")

	if len(route.Spec.Hostnames) != 1 {
		t.Fatalf("route should have exactly one hostname, got %d", len(route.Spec.Hostnames))
	}

	want := ToolHostname("agent1", "ns1", gw.HostnameSuffix)
	if string(route.Spec.Hostnames[0]) != want {
		t.Errorf("hostname = %q, want %q", route.Spec.Hostnames[0], want)
	}
}

// Test: route lives in the Gateway namespace
func TestRenderToolRoute_GatewayNamespace(t *testing.T) {
	gw := gwConfigForTest()
	route := RenderToolRoute("agent1", "ns1", "uid-123", gw, ToolRoutePrepared, "")

	if route.Namespace != gw.Namespace {
		t.Errorf("route namespace = %q, want %q", route.Namespace, gw.Namespace)
	}
}

// Test: provenance labels include agent UID
func TestRenderToolRoute_ProvenanceLabels(t *testing.T) {
	gw := gwConfigForTest()
	route := RenderToolRoute("agent1", "ns1", "uid-123", gw, ToolRoutePrepared, "")

	if route.Labels[LabelAgentUID] != "uid-123" {
		t.Errorf("route missing or wrong agent UID label: %v", route.Labels)
	}
	if route.Labels[LabelAgent] != "agent1" {
		t.Errorf("route missing or wrong agent label: %v", route.Labels)
	}
	if route.Labels[LabelAgentNamespace] != "ns1" {
		t.Errorf("route missing or wrong agent namespace label: %v", route.Labels)
	}
}

// Test matrix row: "action: Require compiled"
// Killing mutation: Use Allow action
func TestRenderToolPolicy_RequireAction(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 0, "route-name")

	action, _, _ := unstructured.NestedString(policy.Object, "spec", "backend", "mcp", "authorization", "action")
	if action != "Require" {
		t.Fatalf("policy action = %q, want %q", action, "Require")
	}
}

// Test: policy targets the route with correct group
func TestRenderToolPolicy_TargetRef(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 0, "my-route")

	refs, _, _ := unstructured.NestedSlice(policy.Object, "spec", "targetRefs")
	if len(refs) != 1 {
		t.Fatalf("policy should have exactly one targetRef, got %d", len(refs))
	}

	ref, _ := refs[0].(map[string]any)
	if ref["group"] != gatewayv1.GroupName {
		t.Errorf("targetRef group = %v, want %s", ref["group"], gatewayv1.GroupName)
	}
	if ref["kind"] != "HTTPRoute" {
		t.Errorf("targetRef kind = %v, want HTTPRoute", ref["kind"])
	}
	if ref["name"] != "my-route" {
		t.Errorf("targetRef name = %v, want my-route", ref["name"])
	}
}

// Test: membership predicate uses mcp.tool.name
// The CEL variable is verified against the vendored CRD and gate test.
func TestRenderToolPolicy_McpToolNameVariable(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text", "delete_everything"}, 0, "route-name")

	exprs, _, _ := unstructured.NestedSlice(policy.Object, "spec", "backend", "mcp", "authorization", "policy", "matchExpressions")
	if len(exprs) == 0 {
		t.Fatal("policy should have matchExpressions")
	}

	expr, _ := exprs[0].(string)
	// Must contain mcp.tool.name references
	if !strings.Contains(expr, "mcp.tool.name") {
		t.Errorf("matchExpression should use mcp.tool.name, got %q", expr)
	}
	// Must be an OR predicate with both tools
	if !strings.Contains(expr, `mcp.tool.name == "delete_everything"`) ||
		!strings.Contains(expr, `mcp.tool.name == "echo_text"`) {
		t.Errorf("matchExpression missing expected tools: %q", expr)
	}
}

// Test matrix row: "Rendered limiter uses traffic.rateLimit.conditional[].policy.local"
// Killing mutation: Use wrong field
// CRD defines local as an ARRAY (1.8.1 vendor confirms "items" key).
func TestRenderToolPolicy_RateLimitStructure(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")

	// Verify the exact path: spec.traffic.rateLimit.conditional[].policy.local[]
	conditional, found, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "rateLimit", "conditional")
	if !found || len(conditional) == 0 {
		t.Fatal("policy should have traffic.rateLimit.conditional")
	}

	first, _ := conditional[0].(map[string]any)
	policyMap, _ := first["policy"].(map[string]any)
	if policyMap == nil {
		t.Fatal("conditional entry should have policy field")
	}

	// local MUST be an array per CRD schema
	localSlice, ok := policyMap["local"].([]any)
	if !ok || len(localSlice) == 0 {
		t.Fatal("policy.local must be a non-empty array per CRD schema")
	}

	local, _ := localSlice[0].(map[string]any)
	if local == nil {
		t.Fatal("local[0] should be a map")
	}
}

// Test matrix row: "Rendered limiter uses source.address"
// Killing mutation: Use wrong key
func TestRenderToolPolicy_RateLimitSourceAddress(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")

	conditional, _, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "rateLimit", "conditional")
	first, _ := conditional[0].(map[string]any)
	policyMap, _ := first["policy"].(map[string]any)
	localSlice, _ := policyMap["local"].([]any)
	local, _ := localSlice[0].(map[string]any)

	if local["key"] != "source.address" {
		t.Errorf("rate limit key = %v, want source.address", local["key"])
	}
}

// Test: rate limit condition is mcp.methodName == "tools/call"
func TestRenderToolPolicy_RateLimitCondition(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")

	conditional, _, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "rateLimit", "conditional")
	first, _ := conditional[0].(map[string]any)

	cond, _ := first["condition"].(string)
	if cond != `mcp.methodName == "tools/call"` {
		t.Errorf("rate limit condition = %q, want %q", cond, `mcp.methodName == "tools/call"`)
	}
}

// Test: rate limit unit is Minutes
func TestRenderToolPolicy_RateLimitUnit(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")

	conditional, _, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "rateLimit", "conditional")
	first, _ := conditional[0].(map[string]any)
	policyMap, _ := first["policy"].(map[string]any)
	localSlice, _ := policyMap["local"].([]any)
	local, _ := localSlice[0].(map[string]any)

	if local["unit"] != "Minutes" {
		t.Errorf("rate limit unit = %v, want Minutes", local["unit"])
	}
}

// Test: no rate limit when rateLimitPerMinute is 0
func TestRenderToolPolicy_NoRateLimitWhenZero(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 0, "route-name")

	traffic, found, _ := unstructured.NestedMap(policy.Object, "spec", "traffic")
	if found && traffic != nil {
		t.Fatalf("policy with rateLimitPerMinute=0 should not have traffic field")
	}
}

// Test: removing the limiter removes the block (rule 6: owned fields rendered exactly)
func TestRenderToolPolicy_RemovingLimiterRemovesBlock(t *testing.T) {
	gw := gwConfigForTest()

	// First render with rate limit
	withLimit := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")
	traffic, found, _ := unstructured.NestedMap(withLimit.Object, "spec", "traffic")
	if !found || traffic == nil {
		t.Fatal("policy with rate limit should have traffic field")
	}

	// Then render without rate limit
	withoutLimit := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 0, "route-name")
	traffic, found, _ = unstructured.NestedMap(withoutLimit.Object, "spec", "traffic")
	if found && traffic != nil {
		t.Fatal("policy without rate limit should NOT have traffic field")
	}
}

// Test: CEL quoting escapes special characters defensively
func TestQuoteCELString(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"echo_text", `"echo_text"`},
		{"simple-name", `"simple-name"`},
		{"name.with.dots", `"name.with.dots"`},
		{`has"quote`, `"has\"quote"`},
		{`has\backslash`, `"has\\backslash"`},
		{`has'single`, `"has\'single"`},
	}

	for _, tc := range cases {
		got := quoteCELString(tc.input)
		if got != tc.want {
			t.Errorf("quoteCELString(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// Test: tool names are sorted for determinism
func TestRenderToolPolicy_SortedTools(t *testing.T) {
	gw := gwConfigForTest()
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw,
		[]string{"zebra", "apple", "mango"}, 0, "route-name")

	exprs, _, _ := unstructured.NestedSlice(policy.Object, "spec", "backend", "mcp", "authorization", "policy", "matchExpressions")
	expr, _ := exprs[0].(string)

	// Extract tool names in order
	re := regexp.MustCompile(`mcp\.tool\.name == "([^"]*)"`)
	matches := re.FindAllStringSubmatch(expr, -1)
	if len(matches) != 3 {
		t.Fatalf("expected 3 tool matches, got %d in %q", len(matches), expr)
	}

	got := []string{matches[0][1], matches[1][1], matches[2][1]}
	want := []string{"apple", "mango", "zebra"}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("tool %d: got %q, want %q (not sorted)", i, got[i], w)
		}
	}
}

// Test: ValidateToolName per A1.2 grammar
func TestValidateToolName(t *testing.T) {
	cases := []struct {
		name  string
		valid bool
	}{
		{"echo_text", true},
		{"delete_everything", true},
		{"name-with-dashes", true},
		{"name.with.dots", true},
		{"MixedCase123", true},
		{"a", true},
		{strings.Repeat("a", 64), true},
		{strings.Repeat("a", 65), false}, // too long
		{"", false},                      // empty
		{"has space", false},             // space not allowed
		{"has@special", false},           // @ not allowed
		{`has"quote`, false},             // quote not allowed
		{"unicode\u00e9", false},         // unicode not allowed
	}

	for _, tc := range cases {
		got := ValidateToolName(tc.name)
		if got != tc.valid {
			t.Errorf("ValidateToolName(%q) = %v, want %v", tc.name, got, tc.valid)
		}
	}
}

// Test: ExtractPolicyRateLimit round-trips
func TestExtractPolicyRateLimit(t *testing.T) {
	gw := gwConfigForTest()

	// With rate limit
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")
	got := ExtractPolicyRateLimit(policy)
	if got != 100 {
		t.Errorf("ExtractPolicyRateLimit = %d, want 100", got)
	}

	// Without rate limit
	policy = RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 0, "route-name")
	got = ExtractPolicyRateLimit(policy)
	if got != 0 {
		t.Errorf("ExtractPolicyRateLimit = %d, want 0", got)
	}

	// nil policy
	got = ExtractPolicyRateLimit(nil)
	if got != 0 {
		t.Errorf("ExtractPolicyRateLimit(nil) = %d, want 0", got)
	}
}

// Test: ExtractPolicyAllowedTools round-trips
func TestExtractPolicyAllowedTools(t *testing.T) {
	gw := gwConfigForTest()

	tools := []string{"zebra", "apple", "mango"}
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, tools, 0, "route-name")
	got := ExtractPolicyAllowedTools(policy)

	// Tools are sorted in the policy
	want := []string{"apple", "mango", "zebra"}
	if len(got) != len(want) {
		t.Fatalf("ExtractPolicyAllowedTools returned %d tools, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("tool %d: got %q, want %q", i, got[i], w)
		}
	}

	// nil policy
	got = ExtractPolicyAllowedTools(nil)
	if got != nil {
		t.Errorf("ExtractPolicyAllowedTools(nil) = %v, want nil", got)
	}
}

// loadAgentgatewayPolicyCRDSchema extracts AgentgatewayPolicy's v1alpha1 schema
// from the vendored 1.8.1 tarball and converts it to the internal type.
func loadAgentgatewayPolicyCRDSchema(t *testing.T) *apiextensions.JSONSchemaProps {
	t.Helper()
	return loadAgentgatewayCRDSchema(t, "agentgateway.dev_agentgatewaypolicies.yaml")
}

// loadAgentgatewayCRDSchema extracts the v1alpha1 schema of the named CRD file
// from the vendored 1.8.1 tarball and converts it to the internal type.
func loadAgentgatewayCRDSchema(t *testing.T, file string) *apiextensions.JSONSchemaProps {
	t.Helper()

	const tgzPath = "../../test/conformance/testdata/agentgateway-crds-1.8.1.tgz"
	raw, err := os.ReadFile(tgzPath)
	if err != nil {
		t.Fatalf("read tarball: %v", err)
	}

	gz, err := gzip.NewReader(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		if !strings.HasSuffix(h.Name, file) {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read CRD: %v", err)
		}

		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(b, &crd); err != nil {
			t.Fatalf("unmarshal CRD: %v", err)
		}

		// Find v1alpha1 schema
		for _, v := range crd.Spec.Versions {
			if v.Name == "v1alpha1" {
				// Convert v1 to internal type
				internal := &apiextensions.JSONSchemaProps{}
				if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
					v.Schema.OpenAPIV3Schema, internal, nil); err != nil {
					t.Fatalf("convert schema: %v", err)
				}
				return internal
			}
		}
		t.Fatal("v1alpha1 version not found in CRD")
	}
	t.Fatalf("%s not found in tarball", file)
	return nil
}

// validateAgainstSchema validates an unstructured object against a CRD schema.
func validateAgainstSchema(t *testing.T, schema *apiextensions.JSONSchemaProps, obj *unstructured.Unstructured) {
	t.Helper()

	validator, _, err := validation.NewSchemaValidator(schema)
	if err != nil {
		t.Fatalf("create validator: %v", err)
	}

	result := validator.Validate(obj.Object)
	if result.HasErrors() {
		t.Fatalf("schema validation failed: %v", result.AsError())
	}
}

// Test: rendered policy validates against vendored CRD schema.
// Mutation: render local as object → FAIL
func TestRenderToolPolicy_SchemaValidation(t *testing.T) {
	schema := loadAgentgatewayPolicyCRDSchema(t)
	gw := gwConfigForTest()

	cases := []struct {
		name      string
		tools     []string
		rateLimit int32
	}{
		{"no limiter", []string{"echo_text"}, 0},
		{"with limiter", []string{"echo_text"}, 100},
		{"two tools", []string{"tool_a", "tool_b"}, 50},
		{"64 tools", make64Tools(), 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, tc.tools, tc.rateLimit, "route-name")
			validateAgainstSchema(t, schema, policy)
		})
	}
}

// make64Tools returns 64 valid tool names for the 64-tool test case.
func make64Tools() []string {
	tools := make([]string, 64)
	for i := range tools {
		tools[i] = strings.Repeat("a", i%10+1) + "_tool"
	}
	return tools
}

// Test: local as object (not array) fails schema validation.
// This is the mutation this test kills.
func TestRenderToolPolicy_LocalAsObjectFailsSchema(t *testing.T) {
	schema := loadAgentgatewayPolicyCRDSchema(t)
	gw := gwConfigForTest()

	// Render a valid policy
	policy := RenderToolPolicy("agent1", "ns1", "uid-123", gw, []string{"echo_text"}, 100, "route-name")

	// Corrupt it: change local from array to object (the mutation)
	conditional, _, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "rateLimit", "conditional")
	if len(conditional) == 0 {
		t.Fatal("expected conditional")
	}
	first := conditional[0].(map[string]any)
	policyMap := first["policy"].(map[string]any)
	// Get the first element and set it directly (object instead of array)
	localSlice := policyMap["local"].([]any)
	policyMap["local"] = localSlice[0] // object, not array

	// Re-set the path
	conditional[0] = first
	_ = unstructured.SetNestedSlice(policy.Object, conditional, "spec", "traffic", "rateLimit", "conditional")

	// Validate - should fail
	validator, _, err := validation.NewSchemaValidator(schema)
	if err != nil {
		t.Fatalf("create validator: %v", err)
	}

	result := validator.Validate(policy.Object)
	if !result.HasErrors() {
		t.Fatal("local as object should FAIL schema validation")
	}
	// Check that the error mentions "local"
	errStr := result.AsError().Error()
	if !strings.Contains(errStr, "local") {
		t.Errorf("error should mention 'local', got: %s", errStr)
	}
}

// Note: HTTPRoute schema validation is NOT included because the repo does not
// vendor a Gateway API HTTPRoute CRD schema. The Gateway-only schema in
// test/chart/testdata/schemas/ is for Gateway, not HTTPRoute.
