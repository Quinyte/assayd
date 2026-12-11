// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Quinyte/assayd/internal/controller"
)

// Design 30: tool backend verification tests.
// Each test covers a row from the test matrix in docs/research/30-tool-policy-evidence-2026-12.md.

func TestApprovedToolBackendIdentityFollowsUIDAndSpec(t *testing.T) {
	ctx := context.Background()
	gw := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	const token = "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"
	b := validBackendForTest("backend-publication-identity", gw.Namespace, token)
	if err := k8s.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), b) })
	check := func() controller.ToolBackendResult {
		t.Helper()
		got := controller.VerifyToolBackend(ctx, k8s, gw, b.GetName(), token)
		if !got.Approved || got.UID != b.GetUID() || len(got.SpecChecksum) != 64 {
			t.Fatalf("verification did not return the approved Backend identity: %+v", got)
		}
		return got
	}
	before := check()
	b.SetAnnotations(map[string]string{"test.assayd.dev/note": "metadata-only update"})
	if err := k8s.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	if got := check(); got != before {
		t.Fatalf("metadata-only edit changed Backend identity: before=%+v after=%+v", before, got)
	}
	targets, _, err := unstructured.NestedSlice(b.Object, "spec", "mcp", "targets")
	if err != nil || len(targets) != 1 {
		t.Fatalf("setup has no static target: %v", err)
	}
	targets[0].(map[string]any)["static"].(map[string]any)["port"] = int64(8081)
	if err := unstructured.SetNestedSlice(b.Object, targets, "spec", "mcp", "targets"); err != nil {
		t.Fatal(err)
	}
	if err := k8s.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	if got := check(); got.SpecChecksum == before.SpecChecksum {
		t.Fatal("changing the Backend port did not change the verified identity")
	}
}

// TestBackendMissingRefused verifies that a missing Backend is refused.
// MUTATION: remove existence check → this FAILS
func TestBackendMissingRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "nonexistent-backend", token)
	if result.Approved {
		t.Error("missing Backend should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendWrongNamespaceRefused verifies that a Backend in the wrong namespace is refused.
// MUTATION: remove namespace check → this FAILS
func TestBackendWrongNamespaceRefused(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	// Create a valid Backend in the wrong namespace
	backend := validBackendForTest("wrong-ns-backend", ns, token)
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	// Verify by name - but the Backend is in the wrong namespace
	result := controller.VerifyToolBackend(ctx, k8s, gateway, "wrong-ns-backend", token)
	if result.Approved {
		t.Error("Backend in wrong namespace should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendUnlabelledRefused verifies that an unlabelled Backend is refused.
// MUTATION: remove label check → this FAILS
func TestBackendUnlabelledRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	// Create a valid Backend without the label
	backend := validBackendForTest("unlabelled-backend", suiteGatewayNamespace, "")
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "unlabelled-backend", token)
	if result.Approved {
		t.Error("unlabelled Backend should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotReattested {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotReattested)
	}
}

// TestBackendUnlabelledWithEmptyCurrentTokenRefused verifies that an unlabelled
// Backend is STILL refused when the current token is empty.
// P1 B4: guards against bypassing the label check when lossPending.
// MUTATION: skip label check when currentToken empty → this FAILS
func TestBackendUnlabelledWithEmptyCurrentTokenRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}

	// Create a valid Backend without the label
	backend := validBackendForTest("unlabelled-empty-token-backend", suiteGatewayNamespace, "")
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	// Verify with empty current token (simulating lossPending state)
	// The Backend has no label, so it should be refused regardless.
	result := controller.VerifyToolBackend(ctx, k8s, gateway, "unlabelled-empty-token-backend", "")
	if result.Approved {
		t.Error("unlabelled Backend should be refused even when current token is empty")
	}
	if result.Reason != controller.ReasonToolBackendNotReattested {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotReattested)
	}
}

// TestBackendWrongTokenRefused verifies that a Backend with the wrong token is refused.
// MUTATION: skip token comparison → this FAILS
func TestBackendWrongTokenRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	currentToken := "12345678-1234-1234-1234-123456789012-currentepochcurrentepoxx"
	oldToken := "12345678-1234-1234-1234-123456789012-oldepocholdepocholdepxx"

	// Create a valid Backend with the old token
	backend := validBackendForTest("old-token-backend", suiteGatewayNamespace, oldToken)
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "old-token-backend", currentToken)
	if result.Approved {
		t.Error("Backend with wrong token should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotReattested {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotReattested)
	}
}

// TestBackendNonMCPRefused verifies that a non-MCP Backend is refused.
// MUTATION: remove MCP check → this FAILS
// Note: This test uses the unit test verifyBackendShape since the CRD requires
// one of mcp/ai/static/etc to be set, so we can't create an invalid object.
func TestBackendNonMCPRefused(t *testing.T) {
	// Create a backend object directly (bypassing API server validation)
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "non-mcp-backend", "namespace": suiteGatewayNamespace},
		"spec":       map[string]any{},
	}}
	// Use the unit test logic for shape verification
	result := controller.VerifyToolBackend(context.Background(), &fakeReader{backend: backend},
		controller.GatewayConfig{Namespace: suiteGatewayNamespace},
		"non-mcp-backend", "token")
	if result.Approved {
		t.Error("non-MCP Backend should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendSelectorRefused verifies that a selector target is refused.
// MUTATION: allow selector → this FAILS
func TestBackendSelectorRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "selector-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: token},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name": "target",
						"selector": map[string]any{
							"services": map[string]any{
								"matchLabels": map[string]any{"app": "mcp"},
							},
						},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "selector-backend", token)
	if result.Approved {
		t.Error("selector target Backend should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendRefOnlyStaticTargetRefused: the vendored 1.8.1 CRD lets a
// static target name a Service by backendRef instead of host (exactly one of
// the two, with port required). Design 30's v0.6 shape is a literal host, so
// the operator refuses a ref-only target: the object is admitted by the API
// server and refused by the host check.
// MUTATION: drop the host check → this FAILS
func TestBackendRefOnlyStaticTargetRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "ref-only-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: token},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{map[string]any{
					"name": "ref",
					"static": map[string]any{
						"backendRef": map[string]any{"name": "mcp-svc"},
						"port":       int64(8080),
					},
				}},
			},
		},
	}}
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("the API server refused a ref-only static target, which the vendored CRD admits: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "ref-only-backend", token)
	if result.Approved {
		t.Fatal("a ref-only static target was approved; design 30 requires a literal host")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved || !strings.Contains(result.Message, "no host") {
		t.Errorf("reason=%s message=%q, want %s naming the missing host", result.Reason, result.Message, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendMultipleTargetsRefused verifies that >1 target is refused.
// MUTATION: allow multiple targets → this FAILS
func TestBackendMultipleTargetsRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "multi-target-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: token},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "target1",
						"static": map[string]any{"host": "host1.example", "port": int64(8080)},
					},
					map[string]any{
						"name":   "target2",
						"static": map[string]any{"host": "host2.example", "port": int64(8080)},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "multi-target-backend", token)
	if result.Approved {
		t.Error("Backend with >1 target should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendStatefulRefused verifies that Stateful session routing is refused.
// MUTATION: allow Stateful → this FAILS
func TestBackendStatefulRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "stateful-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: token},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateful",
				"targets": []any{
					map[string]any{
						"name":   "target",
						"static": map[string]any{"host": "mcp.example", "port": int64(8080)},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "stateful-backend", token)
	if result.Approved {
		t.Error("Stateful Backend should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendSSEProtocolRefused verifies that a Backend with SSE protocol is refused.
// MUTATION: allow SSE protocol → this FAILS
func TestBackendSSEProtocolRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	// Create a Backend with SSE protocol (protocol is inside static per CRD)
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "sse-protocol-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: token},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "sse-target",
						"static": map[string]any{"host": "mcp.example.svc", "port": int64(8080), "protocol": "SSE"},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "sse-protocol-backend", token)
	if result.Approved {
		t.Error("SSE protocol Backend should be refused")
	}
	if result.Reason != controller.ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotApproved)
	}
}

// TestBackendStreamableHTTPAllowed verifies that a Backend with explicit StreamableHTTP protocol is allowed.
func TestBackendStreamableHTTPAllowed(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-streamablehttptokenxx"

	// Create a Backend with explicit StreamableHTTP protocol (protocol is inside static per CRD)
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      "streamablehttp-backend",
			"namespace": suiteGatewayNamespace,
			"labels":    map[string]any{controller.LabelToolBackend: token},
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "streamablehttp-target",
						"static": map[string]any{"host": "mcp.example.svc", "port": int64(8080), "protocol": "StreamableHTTP"},
					},
				},
			},
		},
	}}
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "streamablehttp-backend", token)
	if !result.Approved {
		t.Errorf("StreamableHTTP protocol Backend should be approved: %s: %s", result.Reason, result.Message)
	}
}

// TestBackendEmptyCurrentTokenRefused verifies that a valid Backend is refused
// when the current token is empty (lossPending or unreadable state).
// MUTATION: skip empty token check → this FAILS
func TestBackendEmptyCurrentTokenRefused(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	validToken := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	// Create a valid Backend with a valid token label
	backend := validBackendForTest("empty-token-backend", suiteGatewayNamespace, validToken)
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	// Verify with empty current token (simulating lossPending state)
	result := controller.VerifyToolBackend(ctx, k8s, gateway, "empty-token-backend", "")
	if result.Approved {
		t.Error("Backend should be refused when current token is empty")
	}
	if result.Reason != controller.ReasonToolBackendNotReattested {
		t.Errorf("reason = %s, want %s", result.Reason, controller.ReasonToolBackendNotReattested)
	}
}

// TestBackendValidApproved verifies that a valid Backend is approved.
func TestBackendValidApproved(t *testing.T) {
	ctx := context.Background()
	gateway := controller.GatewayConfig{Namespace: suiteGatewayNamespace, Name: suiteGatewayName}
	token := "12345678-1234-1234-1234-123456789012-abcdefghijklmnopqrstuvwxyz"

	backend := validBackendForTest("valid-backend", suiteGatewayNamespace, token)
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })

	result := controller.VerifyToolBackend(ctx, k8s, gateway, "valid-backend", token)
	if !result.Approved {
		t.Errorf("valid Backend should be approved: %s: %s", result.Reason, result.Message)
	}
}

// validBackendForTest creates a valid static Backend for testing.
func validBackendForTest(name, namespace, token string) *unstructured.Unstructured {
	labels := map[string]any{}
	if token != "" {
		labels[controller.LabelToolBackend] = token
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": controller.AgentgatewayBackendAPIVersion,
		"kind":       controller.AgentgatewayBackendKind,
		"metadata": map[string]any{
			"name":      name,
			"namespace": namespace,
			"labels":    labels,
		},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "mcp-target",
						"static": map[string]any{"host": "mcp.example.svc", "port": int64(8080)},
					},
				},
			},
		},
	}}
}

// fakeReader is a client.Reader that returns a single backend.
type fakeReader struct {
	backend *unstructured.Unstructured
}

func (r *fakeReader) Get(ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
	if r.backend == nil {
		return apierrors.NewNotFound(corev1.Resource("agentgatewaybackends"), key.Name)
	}
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	r.backend.DeepCopyInto(u)
	return nil
}

func (r *fakeReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return nil
}
