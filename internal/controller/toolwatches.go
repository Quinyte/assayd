// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Design 30 §Watches: tool policy watches.
//
// Three watches enqueue Agents whose tool policy may need to change:
// (a) AgentgatewayBackends in the Gateway namespace → Agents whose active binding
//     names the Backend, or whose status.toolPolicy.backendName names it.
// (b) ConfigMap/<operator-ns>/assayd-tool-attestation → every Agent with a tool
//     binding or a non-empty status.toolPolicy.
// (c) the assayd Gateway (labels and listeners) → every Agent with a tool binding.

// AgentToolBackendIndex indexes Agents by the Backend name they reference.
// An Agent appears in this index if:
// - spec.tools[].backendRef.name names a Backend, OR
// - status.toolPolicy.backendName names a Backend (a published route)
const AgentToolBackendIndex = "assayd.dev/tool-backend"

// agentToolBackend extracts Backend names for the index.
func agentToolBackend(o client.Object) []string {
	agent, ok := o.(*assaydv1alpha1.Agent)
	if !ok {
		return nil
	}
	var names []string
	seen := map[string]bool{}

	// From spec: active tool binding's backendRef
	for _, tb := range agent.Spec.Tools {
		if tb.BackendRef != nil && tb.BackendRef.Name != "" && !seen[tb.BackendRef.Name] {
			names = append(names, tb.BackendRef.Name)
			seen[tb.BackendRef.Name] = true
		}
	}

	// From status: published route's backend
	if agent.Status.ToolPolicy != nil && agent.Status.ToolPolicy.BackendName != "" {
		name := agent.Status.ToolPolicy.BackendName
		if !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
	}

	return names
}

// IndexAgentToolBackend registers AgentToolBackendIndex on an indexer.
func IndexAgentToolBackend(ctx context.Context, indexer client.FieldIndexer) error {
	return indexer.IndexField(ctx, &assaydv1alpha1.Agent{}, AgentToolBackendIndex, agentToolBackend)
}

// NewAgentgatewayBackend returns an empty unstructured AgentgatewayBackend.
func NewAgentgatewayBackend() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(AgentgatewayBackendAPIVersion)
	u.SetKind(AgentgatewayBackendKind)
	return u
}

// toolSources builds the tool policy watches: Backends, the attestation
// ConfigMap, and the Gateway. All read through a cache scoped to objects they
// can map.
func (r *AgentReconciler) toolSources(mgr ctrl.Manager) ([]source.Source, error) {
	// Build a cache scoped to the Gateway namespace for Backends.
	backendOpts := cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			NewAgentgatewayBackend(): {
				Namespaces: map[string]cache.Config{r.Gateway.Namespace: {}},
			},
		},
	}
	backendCache, err := cache.New(mgr.GetConfig(), backendOpts)
	if err != nil {
		return nil, err
	}
	if err := mgr.Add(backendCache); err != nil {
		return nil, err
	}

	// Build a cache scoped to the operator namespace for the attestation ConfigMap.
	attestOpts := cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}: {
				Namespaces: map[string]cache.Config{r.OperatorNamespace: {}},
			},
		},
	}
	attestCache, err := cache.New(mgr.GetConfig(), attestOpts)
	if err != nil {
		return nil, err
	}
	if err := mgr.Add(attestCache); err != nil {
		return nil, err
	}

	// Build a cache scoped to the Gateway namespace for the Gateway itself.
	gwOpts := cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			&gatewayv1.Gateway{}: {
				Namespaces: map[string]cache.Config{r.Gateway.Namespace: {}},
			},
		},
	}
	gwCache, err := cache.New(mgr.GetConfig(), gwOpts)
	if err != nil {
		return nil, err
	}
	if err := mgr.Add(gwCache); err != nil {
		return nil, err
	}

	return []source.Source{
		// (a) Backend changes → Agents that name the Backend
		source.Kind[client.Object](backendCache, NewAgentgatewayBackend(),
			handler.EnqueueRequestsFromMapFunc(r.backendToAgents)),
		// (b) Attestation ConfigMap changes → all Agents with tool bindings
		source.Kind(attestCache, &corev1.ConfigMap{},
			handler.TypedEnqueueRequestsFromMapFunc(r.attestationToAgents)),
		// (c) Gateway changes → all Agents with tool bindings
		source.Kind(gwCache, &gatewayv1.Gateway{},
			handler.TypedEnqueueRequestsFromMapFunc(r.gatewayToToolAgents)),
	}, nil
}

// backendToAgents maps a Backend change to Agents that reference it.
func (r *AgentReconciler) backendToAgents(ctx context.Context, o client.Object) []reconcile.Request {
	name := o.GetName()
	if name == "" {
		return nil
	}

	var agents assaydv1alpha1.AgentList
	if err := r.List(ctx, &agents, client.MatchingFields{AgentToolBackendIndex: name}); err != nil {
		log.FromContext(ctx).Error(err, "list Agents for Backend change", "backend", name)
		return nil
	}

	out := make([]reconcile.Request, 0, len(agents.Items))
	for i := range agents.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&agents.Items[i])})
	}
	return out
}

// attestationToAgents maps a change to assayd-tool-attestation to Agents with
// tool bindings or published tool routes.
func (r *AgentReconciler) attestationToAgents(ctx context.Context, cm *corev1.ConfigMap) []reconcile.Request {
	// Only the attestation ConfigMap matters.
	if cm.Name != ToolAttestationConfigMap || cm.Namespace != r.OperatorNamespace {
		return nil
	}

	// List all Agents with tool bindings or published tool routes.
	var agents assaydv1alpha1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		log.FromContext(ctx).Error(err, "list Agents for attestation change")
		return nil
	}

	out := make([]reconcile.Request, 0)
	for i := range agents.Items {
		a := &agents.Items[i]
		// Enqueue if has tool binding or published tool policy
		hasToolBinding := len(a.Spec.Tools) > 0 && a.Spec.Tools[0].BackendRef != nil
		hasToolPolicy := a.Status.ToolPolicy != nil && a.Status.ToolPolicy.RouteName != ""
		if hasToolBinding || hasToolPolicy {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		}
	}
	return out
}

// gatewayToToolAgents maps a Gateway change to Agents with tool bindings.
func (r *AgentReconciler) gatewayToToolAgents(ctx context.Context, gw *gatewayv1.Gateway) []reconcile.Request {
	// Only the assayd Gateway matters.
	if gw.Name != r.Gateway.Name || gw.Namespace != r.Gateway.Namespace {
		return nil
	}

	// List all Agents with tool bindings.
	var agents assaydv1alpha1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		log.FromContext(ctx).Error(err, "list Agents for Gateway change")
		return nil
	}

	out := make([]reconcile.Request, 0)
	for i := range agents.Items {
		a := &agents.Items[i]
		if len(a.Spec.Tools) > 0 {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		}
	}
	return out
}
