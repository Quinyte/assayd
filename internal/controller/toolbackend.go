// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Design 30: verify the approved Backend shape.
//
// The v0.6 approved shape is exactly ONE `static` target with a literal `host`
// and `port`, `sessionRouting: Stateless`, in the Gateway namespace, the label
// `assayd.dev/tool-backend` equal to the current token.
//
// Refuse:
// - missing → ToolBackendNotApproved
// - wrong namespace, non-MCP, selector, backendRef target or more than one target → ToolBackendNotApproved
// - a label that is not the current token → ToolBackendNotReattested
// - read error → ToolBackendUnreadable

const (
	// LabelToolBackend is the label that must equal the current attestation token.
	LabelToolBackend = "assayd.dev/tool-backend"

	// AgentgatewayBackendKind is the kind of the AgentgatewayBackend CRD.
	AgentgatewayBackendKind = "AgentgatewayBackend"

	// AgentgatewayBackendAPIVersion is the API version of the Backend CRD.
	AgentgatewayBackendAPIVersion = "agentgateway.dev/v1alpha1"
)

// ToolBackendResult is the result of verifying a Backend.
type ToolBackendResult struct {
	// Approved is true if the Backend is approved and correctly attested.
	Approved bool

	// UID and SpecChecksum identify the exact approved Backend, independent
	// of metadata that does not change its destination or behavior.
	UID          types.UID
	SpecChecksum string

	// Reason is the reason for refusal if not approved.
	Reason string

	// Message is a human-readable message for the refusal.
	Message string
}

// VerifyToolBackend verifies the Backend with the given name in the Gateway namespace.
// It returns whether the Backend is approved and correctly attested.
//
// Pure functions plus the reader.
func VerifyToolBackend(ctx context.Context, reader client.Reader, gateway GatewayConfig,
	name string, currentToken string) ToolBackendResult {

	// Read the Backend.
	backend := &unstructured.Unstructured{}
	backend.SetAPIVersion(AgentgatewayBackendAPIVersion)
	backend.SetKind(AgentgatewayBackendKind)

	key := types.NamespacedName{
		Namespace: gateway.Namespace,
		Name:      name,
	}

	if err := reader.Get(ctx, key, backend); err != nil {
		if apierrors.IsNotFound(err) {
			return ToolBackendResult{
				Approved: false,
				Reason:   ReasonToolBackendNotApproved,
				Message:  fmt.Sprintf("Backend %s/%s not found", gateway.Namespace, name),
			}
		}
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendUnreadable,
			Message:  fmt.Sprintf("failed to read Backend %s/%s: %v", gateway.Namespace, name, err),
		}
	}

	// Verify namespace is the Gateway namespace.
	if backend.GetNamespace() != gateway.Namespace {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s is not in the Gateway namespace %s", name, gateway.Namespace),
		}
	}

	// Check the Backend shape.
	result := verifyBackendShape(backend)
	if !result.Approved {
		return result
	}

	// Reject if there's no current token (design 30). An empty token means we're
	// in lossPending or unreadable state, and no Backend can be approved.
	if currentToken == "" {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotReattested,
			Message:  fmt.Sprintf("Backend %s cannot be approved: no attestation token (lossPending or unreadable state)", name),
		}
	}

	// Verify the label equals the current token.
	labels := backend.GetLabels()
	labelValue := labels[LabelToolBackend]
	if labelValue != currentToken {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotReattested,
			Message:  fmt.Sprintf("Backend %s label %s = %q does not match current token", name, LabelToolBackend, labelValue),
		}
	}

	spec, err := json.Marshal(backend.Object["spec"])
	if err != nil {
		return ToolBackendResult{
			Reason:  ReasonToolBackendUnreadable,
			Message: fmt.Sprintf("cannot encode Backend %s spec: %v", name, err),
		}
	}
	return ToolBackendResult{Approved: true, UID: backend.GetUID(), SpecChecksum: fmt.Sprintf("%x", sha256.Sum256(spec))}
}

// verifyBackendShape checks the Backend spec matches the v0.6 approved shape.
func verifyBackendShape(backend *unstructured.Unstructured) ToolBackendResult {
	name := backend.GetName()

	// Check for spec.mcp.
	mcp, found, err := unstructured.NestedMap(backend.Object, "spec", "mcp")
	if err != nil || !found {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s is not an MCP backend (no spec.mcp)", name),
		}
	}

	// Check sessionRouting is Stateless.
	sessionRouting, _, _ := unstructured.NestedString(backend.Object, "spec", "mcp", "sessionRouting")
	if sessionRouting != "Stateless" {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s has sessionRouting=%q, want Stateless", name, sessionRouting),
		}
	}

	// Check targets.
	targets, found, err := unstructured.NestedSlice(mcp, "targets")
	if err != nil || !found || len(targets) == 0 {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s has no targets", name),
		}
	}

	// Must have exactly one target.
	if len(targets) != 1 {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s has %d targets, want exactly 1", name, len(targets)),
		}
	}

	target, ok := targets[0].(map[string]any)
	if !ok {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s has invalid target format", name),
		}
	}

	// Check the target has static with host and port.
	static, hasStatic := target["static"].(map[string]any)
	if !hasStatic {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s target is not static", name),
		}
	}

	// Must have literal host.
	host, hasHost := static["host"].(string)
	if !hasHost || host == "" {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s static target has no host", name),
		}
	}

	// Must have explicit port.
	port, hasPort := static["port"]
	if !hasPort || port == nil {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s static target has no port", name),
		}
	}

	// Check the target does NOT have selector.
	if _, hasSelector := target["selector"]; hasSelector {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s target uses selector (not allowed)", name),
		}
	}

	// Check the static target does NOT use SSE protocol (design 30: only Streamable HTTP).
	// The protocol field is at spec.mcp.targets[].static.protocol.
	if protocol, hasProtocol := static["protocol"].(string); hasProtocol && protocol == "SSE" {
		return ToolBackendResult{
			Approved: false,
			Reason:   ReasonToolBackendNotApproved,
			Message:  fmt.Sprintf("Backend %s static target uses SSE protocol (only StreamableHTTP allowed)", name),
		}
	}

	// The vendored 1.8.1 CRD lets a static target name a Service by
	// backendRef instead of host (exactly one of the two; port required).
	// Design 30's v0.6 shape is a literal host, so the host check above
	// refuses a ref-only target (TestBackendRefOnlyStaticTargetRefused).

	return ToolBackendResult{Approved: true}
}

// VerifyToolBackendExists checks if a Backend exists in the Gateway namespace.
// A helper for callers that just need existence, not full verification.
func VerifyToolBackendExists(ctx context.Context, reader client.Reader, gateway GatewayConfig,
	name string) (bool, error) {

	backend := &unstructured.Unstructured{}
	backend.SetAPIVersion(AgentgatewayBackendAPIVersion)
	backend.SetKind(AgentgatewayBackendKind)

	key := types.NamespacedName{
		Namespace: gateway.Namespace,
		Name:      name,
	}

	if err := reader.Get(ctx, key, backend); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}
