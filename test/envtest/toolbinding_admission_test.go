// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Design 30 PR2: spec.tools validation. The fields are accepted at the CRD
// layer but refused by XValidation until the route and policy compiler ships.

// LITERAL messages — not shared constants, so a rewording is a test failure.
const (
	toolPolicyRefusedMessage = "native tool policy is not enforced yet (#79): backendRef, " +
		"allowedTools and rateLimitPerMinute are refused until the route and policy compiler ships. " +
		"Use a name-only binding."
	tooManyBindingsMessage = "spec.tools holds at most one binding in this release (design 30): " +
		"native tool policy compiles one binding. Remove the extra bindings."
)

// TestToolPolicyFieldsRefusedUntilEnforced verifies that backendRef, allowedTools
// and rateLimitPerMinute are refused at admission with the expected message.
// Each is a no-op silent field until the route and policy compiler ships.
func TestToolPolicyFieldsRefusedUntilEnforced(t *testing.T) {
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
			name:  "all three fields",
			tools: `[{name: payments, backendRef: {name: payments-mcp}, allowedTools: ["get_balance"], rateLimitPerMinute: 100}]`,
		},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			_, err := applyYAML(t, newNamespace(t), admissionAgent("tools-refused", "tools", tc.tools))
			if err == nil {
				t.Fatalf("tool policy fields were admitted. Nothing enforces them until the " +
					"route and policy compiler ships (#79).")
			}
			if !strings.Contains(err.Error(), toolPolicyRefusedMessage) {
				t.Errorf("refused, but not with the message that names the fix.\n got: %v\nwant substring: %q",
					err, toolPolicyRefusedMessage)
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

// TestMoreThanOneToolBindingRefused verifies that >1 binding is refused.
func TestMoreThanOneToolBindingRefused(t *testing.T) {
	_, err := applyYAML(t, newNamespace(t), admissionAgent("two-bindings", "tools", "[{name: a}, {name: b}]"))
	if err == nil {
		t.Fatal("two bindings were admitted. Design 30 compiles one binding.")
	}
	if !strings.Contains(err.Error(), tooManyBindingsMessage) {
		t.Errorf("refused, but not with the message that names the fix.\n got: %v\nwant substring: %q",
			err, tooManyBindingsMessage)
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

	// Valid bounds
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
		// Will fail due to XValidation refusing tool policy fields, not bounds
		if err == nil {
			t.Fatal("expected XValidation refusal for tool policy fields")
		}
		if !strings.Contains(err.Error(), toolPolicyRefusedMessage) {
			t.Errorf("expected tool policy refusal, got: %v", err)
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
		// Will fail due to XValidation refusing tool policy fields, not bounds
		if err == nil {
			t.Fatal("expected XValidation refusal for tool policy fields")
		}
		if !strings.Contains(err.Error(), toolPolicyRefusedMessage) {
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
