// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30 PR5: spec.tools validation. The fields are admitted at the CRD layer;
// bounds and patterns are still validated.

// LITERAL messages — not shared constants, so a rewording is a test failure.
const (
	twoWithoutHostPrefixMessage = "at most one entry of spec.tools may leave out hostPrefix: that one is served at the " +
		"Agent's own tool host. Set a different hostPrefix on each of the others."
	sameHostPrefixMessage = "two entries of spec.tools have the same hostPrefix, and each needs a tool host of its own. " +
		"Change one of them."
	incompleteEntryMessage = "with two or more entries, or any hostPrefix, every entry of spec.tools needs backendRef and " +
		"allowedTools, and none may set requiresApproval: true, which is not supported yet. Complete or remove it."
)

// TestToolPolicyFieldsAdmitted verifies that backendRef, allowedTools
// and rateLimitPerMinute are admitted at admission. The route and policy
// compiler now ships with PR5 (#79).
func TestToolPolicyFieldsAdmitted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools string
	}{
		{
			name:  "backendRef only",
			tools: "[{name: payments, backendRef: {name: payments-mcp}}]",
		},
		{
			name:  "allowedTools only",
			tools: `[{name: payments, allowedTools: ["get_balance", "transfer"]}]`,
		},
		{
			name:  "rateLimitPerMinute only",
			tools: "[{name: payments, rateLimitPerMinute: 100}]",
		},
		{
			name:  "callerAuth",
			tools: `[{name: payments, backendRef: {name: payments-mcp}, allowedTools: ["get_balance"], callerAuth: ServiceAccountToken}]`,
		},
		{
			name:  "all three fields",
			tools: `[{name: payments, backendRef: {name: payments-mcp}, allowedTools: ["get_balance"], rateLimitPerMinute: 100}]`,
		},
	} {
		t.Run("admitted/"+tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			if _, err := applyYAML(t, ns, admissionAgent("tools-admitted", "tools", tc.tools)); err != nil {
				t.Fatalf("tool policy fields must be admitted now that PR5 ships: %v", err)
			}
		})
	}

	// A name-only binding is still admitted.
	t.Run("admitted/name-only binding", func(t *testing.T) {
		ns := newNamespace(t)
		if _, err := applyYAML(t, ns, admissionAgent("tools-ok", "tools", "[{name: payments}]")); err != nil {
			t.Fatalf("a name-only binding must be admitted: %v", err)
		}
	})

	// requiresApproval is still accepted (existing field).
	t.Run("admitted/requiresApproval", func(t *testing.T) {
		ns := newNamespace(t)
		if _, err := applyYAML(t, ns, admissionAgent("tools-approval", "tools", "[{name: payments, requiresApproval: true}]")); err != nil {
			t.Fatalf("requiresApproval must be admitted: %v", err)
		}
	})
}

// TestSeveralToolBindingRules is design 35 T11: each rule refuses its case, and
// it is that rule that refuses. causes counts how many of spec.tools' rules
// speak, so that a rule another one covers is still seen to be dropped.
func TestSeveralToolBindingRules(t *testing.T) {
	const ok = "backendRef: {name: x}, allowedTools: [e]"
	var nine []string
	for _, c := range "abcdefghi" {
		nine = append(nine, "{name: a, hostPrefix: "+string(c)+", "+ok+"}")
	}
	long := strings.Repeat("a", 63)
	for _, tc := range []struct{ name, tools, want string }{
		{"eight entries", "[" + strings.Join(nine[:8], ",") + "]", ""},
		{"a 63 character prefix", "[{name: a, hostPrefix: " + long + ", " + ok + "}]", ""},
		{"one of each kind", "[{name: a, " + ok + "}, {name: a, hostPrefix: p, " + ok + "}]", ""},
		{"requiresApproval false", "[{name: a, " + ok + ", requiresApproval: false}, {name: b, hostPrefix: p, " + ok + "}]", ""},
		{"nine entries", "[" + strings.Join(nine, ",") + "]", "must have at most 8 items"},
		{"a 64 character prefix", "[{name: a, hostPrefix: " + long + "a, " + ok + "}]", "may not be more than 63"},
		{"an empty prefix", `[{name: a, hostPrefix: "", ` + ok + "}]", "should match"},
		{"an upper case prefix", "[{name: a, hostPrefix: Ab, " + ok + "}]", "should match"},
		{"a prefix with a dot", "[{name: a, hostPrefix: a.b, " + ok + "}]", "should match"},
		{"a prefix that ends in a hyphen", "[{name: a, hostPrefix: a-, " + ok + "}]", "should match"},
		{"two without a prefix", "[{name: a, " + ok + "}, {name: b, " + ok + "}]", twoWithoutHostPrefixMessage},
		{"one prefix twice", "[{name: a, hostPrefix: p, " + ok + "}, {name: b, hostPrefix: p, " + ok + "}]", sameHostPrefixMessage},
		{"a lone prefixed entry without a Backend", "[{name: a, hostPrefix: p, allowedTools: [e]}]", incompleteEntryMessage},
		{"a lone prefixed entry without tools", "[{name: a, hostPrefix: p, backendRef: {name: x}}]", incompleteEntryMessage},
		{"two, one of them incomplete", "[{name: a}, {name: b, hostPrefix: p, " + ok + "}]", incompleteEntryMessage},
		{"two, one with approval", "[{name: a, " + ok + "}, {name: b, hostPrefix: p, requiresApproval: true, " + ok + "}]", incompleteEntryMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Not applyYAML: the Go type drops an empty or false field.
			agent := &unstructured.Unstructured{}
			if err := yaml.Unmarshal([]byte(admissionAgent("several-bindings", "tools", tc.tools)), &agent.Object); err != nil {
				t.Fatal(err)
			}
			agent.SetNamespace(newNamespace(t))
			err := k8s.Create(context.Background(), agent)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.want != "" && err == nil:
				t.Error("admitted")
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Errorf("refused, but not by the rule with %q: %v", tc.want, err)
			}
			if tc.want == "" || err == nil {
				return
			}
			for _, cause := range err.(apierrors.APIStatus).Status().Details.Causes {
				// The API server's own line for not running the CEL rules.
				if !strings.Contains(cause.Message, tc.want) && !strings.Contains(cause.Message, "some validation rules were not checked") {
					t.Errorf("another rule refuses it too: %s", cause.Message)
				}
			}
		})
	}
}

// An Agent stored with an incomplete lone entry, which every release has
// accepted, still takes an edit that is not about its tools.
func TestAStoredIncompleteToolBindingStaysEditable(t *testing.T) {
	ns := newNamespace(t)
	for i, tools := range []string{"[{name: a}]", "[{name: a, requiresApproval: true}]"} {
		a, err := applyYAML(t, ns, admissionAgent(fmt.Sprintf("stored-incomplete-%d", i), "tools", tools))
		if err != nil {
			t.Fatalf("setup: %v", err)
		}
		a.Spec.Runtime.Replicas = 2
		if err := k8s.Update(context.Background(), a); err != nil {
			t.Errorf("%s: an edit of replicas is refused: %v", tools, err)
		}
	}
}

// TestToolBindingFieldBounds verifies the bounds on backendRef.name, allowedTools
// and rateLimitPerMinute.
func TestToolBindingFieldBounds(t *testing.T) {
	// These tests verify that the bounds validation fires. The error will also
	// contain the XValidation refusal message, but the bounds error must be present.
	t.Run("backendRef.name empty", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "empty-backend", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "backendRef": map[string]any{"name": ""}}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("empty backendRef.name was admitted")
		}
		if !strings.Contains(err.Error(), "at least 1 chars long") {
			t.Errorf("expected minLength error, got: %v", err)
		}
	})

	t.Run("backendRef.name invalid DNS", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "bad-dns", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "backendRef": map[string]any{"name": "UPPER_CASE"}}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("invalid backendRef.name was admitted")
		}
		if !strings.Contains(err.Error(), "should match") {
			t.Errorf("expected pattern error, got: %v", err)
		}
	})

	t.Run("callerAuth unknown", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "unknown-caller-auth", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools": []any{map[string]any{"name": "db", "backendRef": map[string]any{"name": "db-mcp"},
					"allowedTools": []any{"read"}, "callerAuth": "None"}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("a callerAuth the operator does not know was admitted")
		}
		if !strings.Contains(err.Error(), `supported values: "ServiceAccountToken"`) {
			t.Errorf("expected enum error, got: %v", err)
		}
	})

	t.Run("allowedTools empty", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "empty-tools", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "allowedTools": []any{}}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("empty allowedTools was admitted")
		}
		if !strings.Contains(err.Error(), "at least 1 items") {
			t.Errorf("expected minItems error, got: %v", err)
		}
	})

	t.Run("allowedTools item invalid pattern", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "bad-tool-name", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "allowedTools": []any{"get balance"}}}, // space not allowed
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("invalid tool name pattern was admitted")
		}
		if !strings.Contains(err.Error(), "should match") {
			t.Errorf("expected pattern error, got: %v", err)
		}
	})

	t.Run("allowedTools item too long", func(t *testing.T) {
		ns := newNamespace(t)
		toolName := strings.Repeat("a", 65) // 65 chars, max is 64
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "long-tool-name", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "allowedTools": []any{toolName}}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("tool name >64 chars was admitted")
		}
		// Pattern match fails for >64 chars
		if !strings.Contains(err.Error(), "should match") {
			t.Errorf("expected pattern error, got: %v", err)
		}
	})

	t.Run("rateLimitPerMinute zero", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "zero-rate", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "rateLimitPerMinute": int64(0)}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("rateLimitPerMinute 0 was admitted")
		}
		if !strings.Contains(err.Error(), "greater than or equal to 1") {
			t.Errorf("expected minimum error, got: %v", err)
		}
	})

	t.Run("rateLimitPerMinute too high", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "high-rate", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "rateLimitPerMinute": int64(10001)}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("rateLimitPerMinute 10001 was admitted")
		}
		if !strings.Contains(err.Error(), "less than or equal to 10000") {
			t.Errorf("expected maximum error, got: %v", err)
		}
	})

	// Valid bounds - now admitted (PR5 ships)
	t.Run("rateLimitPerMinute at min (1)", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "min-rate", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "rateLimitPerMinute": int64(1)}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		// Now admitted because PR5 ships
		if err != nil {
			t.Fatalf("rateLimitPerMinute=1 must be admitted (PR5 ships): %v", err)
		}
	})

	t.Run("rateLimitPerMinute at max (10000)", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "max-rate", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "rateLimitPerMinute": int64(10000)}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		// Now admitted because PR5 ships
		if err != nil {
			t.Fatalf("rateLimitPerMinute=10000 must be admitted (PR5 ships): %v", err)
			t.Errorf("expected tool policy refusal, got: %v", err)
		}
	})

	// Mutation: drop MaxItems → this test must FAIL.
	t.Run("allowedTools too many items (65)", func(t *testing.T) {
		ns := newNamespace(t)
		// 65 items, max is 64
		items := make([]any, 65)
		for i := range items {
			items[i] = fmt.Sprintf("tool_%d", i)
		}
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "too-many-tools", "namespace": ns},
			"spec": map[string]any{
				"runtime": map[string]any{"image": admissionImage},
				"tools":   []any{map[string]any{"name": "db", "allowedTools": items}},
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("65 allowedTools items was admitted; MaxItems=64")
		}
		// The maxItems error must be present. The XValidation rule may or may not
		// fire depending on API server behavior (it stops after schema violations).
		if !strings.Contains(err.Error(), "at most 64 items") {
			t.Errorf("expected maxItems error, got: %v", err)
		}
	})
}

// T13. The chart reserves a prefixed binding's object name and host: they are
// inside what it already reserves for a tool route.
// Mutation: give ToolBindingObjectName or ToolBindingHostname another shape, or
// drop either test from the chart's policy.
func TestAPrefixedBindingsNameAndHostAreReserved(t *testing.T) {
	ctx := context.Background()
	scope := nsName(t, "")
	gw := scopedNamespace(t, nsName(t, "-gw"), scope, false)
	policy := installToolObjectsReservation(t, scope, gw)
	grantToolObjectWriters(t, scope, []string{gw}, renderedOperator, intruder, sentinelUser)
	waitForToolObjectsSentinel(t, policy, gw)

	name := controller.ToolBindingObjectName(strings.Repeat("a", 40), "team", "docs")
	host := controller.ToolBindingHostname("agent", "team", "docs", "assayd.internal")
	for what, o := range map[string]*unstructured.Unstructured{
		"a route with a prefixed binding's name":  toolRoute(gw, name, []string{"mcp.example.com"}),
		"a policy with a prefixed binding's name": toolPolicy(gw, name),
		"a route that takes its host":             toolRoute(gw, "plain", []string{host}),
	} {
		if err := as(t, intruder).Create(ctx, o.DeepCopy()); !refusedWith(err, policy, notOperatorToolObjects) {
			t.Errorf("another identity wrote %s: %v", what, err)
		}
	}
	// What the operator writes is admitted, and what neither name nor host
	// reserves is anybody's.
	if err := as(t, renderedOperator).Create(ctx, toolRoute(gw, name, []string{host})); err != nil {
		t.Errorf("the operator was refused its own route: %v", err)
	}
	if err := as(t, intruder).Create(ctx, toolRoute(gw, "ordinary", []string{"mcp.example.com"})); err != nil {
		t.Errorf("an ordinary route was refused: %v", err)
	}
}
