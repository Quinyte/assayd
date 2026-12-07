// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestVerifyBackendShapeValidStatic verifies the happy path: a valid static backend.
// MUTATION: remove any shape check → this FAILS
func TestVerifyBackendShapeValidStatic(t *testing.T) {
	backend := validStaticBackend("test-backend")
	result := verifyBackendShape(backend)
	if !result.Approved {
		t.Errorf("valid static backend refused: %s: %s", result.Reason, result.Message)
	}
}

// TestVerifyBackendShapeNoMCP verifies non-MCP backends are refused.
// MUTATION: remove MCP check → this FAILS
func TestVerifyBackendShapeNoMCP(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "no-mcp", "namespace": "gateway-ns"},
		"spec":       map[string]any{},
	}}
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("non-MCP backend should be refused")
	}
	if result.Reason != ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, ReasonToolBackendNotApproved)
	}
}

// TestVerifyBackendShapeStateful verifies Stateful session routing is refused.
// MUTATION: allow Stateful → this FAILS
func TestVerifyBackendShapeStateful(t *testing.T) {
	backend := validStaticBackend("stateful-backend")
	_ = unstructured.SetNestedField(backend.Object, "Stateful", "spec", "mcp", "sessionRouting")
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("Stateful session routing should be refused")
	}
	if result.Reason != ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, ReasonToolBackendNotApproved)
	}
}

// TestVerifyBackendShapeNoTargets verifies backends with no targets are refused.
// MUTATION: remove targets check → this FAILS
func TestVerifyBackendShapeNoTargets(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "no-targets", "namespace": "gateway-ns"},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
			},
		},
	}}
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("backend with no targets should be refused")
	}
}

// TestVerifyBackendShapeMultipleTargets verifies backends with >1 target are refused.
// MUTATION: allow multiple targets → this FAILS
func TestVerifyBackendShapeMultipleTargets(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "multi-target", "namespace": "gateway-ns"},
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
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("backend with multiple targets should be refused")
	}
}

// TestVerifyBackendShapeSelectorTarget verifies selector targets are refused.
// MUTATION: allow selector → this FAILS
func TestVerifyBackendShapeSelectorTarget(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "selector-backend", "namespace": "gateway-ns"},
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
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("selector target should be refused")
	}
	if result.Reason != ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, ReasonToolBackendNotApproved)
	}
}

// TestVerifyBackendShapeBackendRefTarget verifies backendRef targets are refused.
// MUTATION: allow backendRef → this FAILS
func TestVerifyBackendShapeBackendRefTarget(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "backendref-backend", "namespace": "gateway-ns"},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name": "target",
						"backendRef": map[string]any{
							"name":      "some-service",
							"namespace": "default",
						},
					},
				},
			},
		},
	}}
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("backendRef target should be refused")
	}
	if result.Reason != ReasonToolBackendNotApproved {
		t.Errorf("reason = %s, want %s", result.Reason, ReasonToolBackendNotApproved)
	}
}

// TestVerifyBackendShapeNoHost verifies static targets without host are refused.
// MUTATION: skip host check → this FAILS
func TestVerifyBackendShapeNoHost(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "no-host", "namespace": "gateway-ns"},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "target",
						"static": map[string]any{"port": int64(8080)},
					},
				},
			},
		},
	}}
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("static target without host should be refused")
	}
}

// TestVerifyBackendShapeNoPort verifies static targets without port are refused.
// MUTATION: skip port check → this FAILS
func TestVerifyBackendShapeNoPort(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "no-port", "namespace": "gateway-ns"},
		"spec": map[string]any{
			"mcp": map[string]any{
				"sessionRouting": "Stateless",
				"targets": []any{
					map[string]any{
						"name":   "target",
						"static": map[string]any{"host": "mcp.example"},
					},
				},
			},
		},
	}}
	result := verifyBackendShape(backend)
	if result.Approved {
		t.Error("static target without port should be refused")
	}
}

// validStaticBackend creates a valid static backend for testing.
func validStaticBackend(name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": name, "namespace": "gateway-ns"},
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

// TestRefOnlyStaticTargetIsValidOn181AndRefused pins P1-8 against the version
// design 30 supports: the envtest suite loads agentgateway 1.4.1's CRDs, so
// this case validates the ref-only static target against the vendored 1.8.1
// AgentgatewayBackend schema, then checks the shape check refuses it for its
// missing literal host.
// MUTATION: drop the host check → this FAILS
func TestRefOnlyStaticTargetIsValidOn181AndRefused(t *testing.T) {
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": AgentgatewayBackendAPIVersion,
		"kind":       AgentgatewayBackendKind,
		"metadata":   map[string]any{"name": "ref-only", "namespace": "gw"},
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
	validateAgainstSchema(t, loadAgentgatewayCRDSchema(t, "agentgateway.dev_agentgatewaybackends.yaml"), backend)

	got := verifyBackendShape(backend)
	if got.Approved {
		t.Fatal("a ref-only static target passed the shape check; design 30 requires a literal host")
	}
	if got.Reason != ReasonToolBackendNotApproved || !strings.Contains(got.Message, "no host") {
		t.Errorf("reason=%s message=%q, want %s naming the missing host", got.Reason, got.Message, ReasonToolBackendNotApproved)
	}
}
