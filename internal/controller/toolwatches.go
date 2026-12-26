// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Design 30 §Watches: tool policy watches.
//
// Four watches, and design 32's key reader, enqueue Agents whose tool policy may
// need to change. (c), (d) and (e) also enqueue every Agent with a caller list or
// a route published for one, and (f) is theirs alone (design 37):
// (a) AgentgatewayBackends in the Gateway namespace → Agents whose active binding
//     names the Backend, or whose status.toolPolicy.backendName names it.
// (b) ConfigMap/<operator-ns>/assayd-tool-attestation → every Agent with a tool
//     binding or a non-empty status.toolPolicy.
// (c) the assayd Gateway (labels and listeners) → every Agent with a tool binding.
// (d) AgentgatewayPolicies in the Gateway namespace → Agents with published tool
//     routes or active tool bindings, so that foreign limiter policies trigger
//     live conflict detection (design 30's "Limiter override detection").
// (e) the cluster's token issuer and keys → every Agent with a tool binding or a
//     published tool route (design 32).
// (f) AgentgatewayPolicies anywhere without the Agent label → the Agents with a
//     caller list whose run namespace holds it, because one that targets the
//     agents route can remove its check.
//
// Watch (d) is DISTINCT from gatewaywiring.go's policy watch, which filters to
// Agent-labelled policies and maps by those labels. A foreign limiter policy —
// one that could override the managed rate limit — does not carry the Agent
// label, so it cannot trigger the gatewaywiring watch. This watch sees ALL
// policies in the Gateway namespace and maps them to relevant Agents.

// AgentToolBackendIndex indexes Agents by the Backend name they reference.
// An Agent appears in this index if:
// - spec.tools[].backendRef.name names a Backend, OR
// - a publication record in status names a Backend (a published route)
const AgentToolBackendIndex = "assayd.dev/tool-backend"

// agentToolBackend extracts Backend names for the index.
func agentToolBackend(o client.Object) []string {
	agent, ok := o.(*assaydv1alpha1.Agent)
	if !ok {
		return nil
	}
	var names []string
	seen := map[string]bool{}

	// From spec: each tool binding's backendRef
	for _, tb := range agent.Spec.Tools {
		if tb.BackendRef != nil && tb.BackendRef.Name != "" && !seen[tb.BackendRef.Name] {
			names = append(names, tb.BackendRef.Name)
			seen[tb.BackendRef.Name] = true
		}
	}

	// From status: published route's backend
	for _, hostPrefix := range toolRecordPrefixes(&agent.Status) {
		if name := toolRecord(&agent.Status, hostPrefix).BackendName; name != "" && !seen[name] {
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
// ConfigMap, the Gateway, and foreign policies. All read through caches scoped
// to the objects they can map.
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

	// The chart grants list/watch only for the named Gateway, so the
	// informer requests must also select metadata.name at the API server.
	gwOpts := cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			&gatewayv1.Gateway{}: {
				Namespaces: map[string]cache.Config{r.Gateway.Namespace: {}},
				Field:      fields.OneTermEqualSelector("metadata.name", r.Gateway.Name),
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

	// (d) Build a cache scoped to the Gateway namespace for ALL policies.
	// Design 30 "Limiter override detection": its scope is the Gateway
	// namespace, listed live and unfiltered, so foreign policies that could
	// override the managed rate limit trigger conflict detection. This is
	// DISTINCT from gatewaywiring.go's Agent-labelled policy watch.
	policyOpts := cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			NewAgentgatewayPolicy(): {
				Namespaces: map[string]cache.Config{r.Gateway.Namespace: {}},
			},
		},
	}
	policyCache, err := cache.New(mgr.GetConfig(), policyOpts)
	if err != nil {
		return nil, err
	}
	if err := mgr.Add(policyCache); err != nil {
		return nil, err
	}

	// (f) Metadata only, because the reconcile reads the policies live. The
	// policies this operator writes carry the label and are watched already, for
	// the Agent they name. One that somebody labels for another Agent wakes only
	// that Agent, so the Agent whose route it targets finds it on its next pass.
	unlabelled, err := labels.NewRequirement(LabelAgent, selection.DoesNotExist, nil)
	if err != nil {
		return nil, err
	}
	foreignOpts := cache.Options{
		HTTPClient: mgr.GetHTTPClient(),
		Scheme:     mgr.GetScheme(),
		Mapper:     mgr.GetRESTMapper(),
		ByObject: map[client.Object]cache.ByObject{
			foreignPolicyWatchObject(): {
				Label:     labels.NewSelector().Add(*unlabelled),
				Transform: stripKeySetMetadata,
			},
		},
	}
	foreignCache, err := cache.New(mgr.GetConfig(), foreignOpts)
	if err != nil {
		return nil, err
	}
	if err := mgr.Add(foreignCache); err != nil {
		return nil, err
	}

	sources := []source.Source{
		// (a) Backend changes → Agents that name the Backend
		source.Kind[client.Object](backendCache, NewAgentgatewayBackend(),
			handler.EnqueueRequestsFromMapFunc(r.backendToAgents)),
		// (b) Attestation ConfigMap changes → all Agents with tool bindings
		source.Kind(attestCache, &corev1.ConfigMap{},
			handler.TypedEnqueueRequestsFromMapFunc(r.attestationToAgents)),
		// (c) Gateway changes → all Agents with tool bindings
		source.Kind(gwCache, &gatewayv1.Gateway{},
			handler.TypedEnqueueRequestsFromMapFunc(r.gatewayToToolAgents)),
		// (d) Policy changes → Agents with published tool routes or active bindings
		source.Kind[client.Object](policyCache, NewAgentgatewayPolicy(),
			handler.EnqueueRequestsFromMapFunc(r.foreignPolicyToAgents)),
		// (f) Policy changes in a run namespace → its Agents with a caller list
		source.Kind[client.Object](foreignCache, foreignPolicyWatchObject(),
			handler.EnqueueRequestsFromMapFunc(r.runNamespacePolicyToAgents)),
	}
	// (e) Token issuer or key changes → all Agents with tool bindings (design 32)
	if keys, ok := r.ToolCallerKeys.(interface {
		Changed() <-chan event.GenericEvent
	}); ok {
		sources = append(sources, source.Channel(keys.Changed(),
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
				return r.toolAgents(ctx, "token key change")
			})))
	}
	return sources, nil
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
	return r.toolAgents(ctx, "attestation change")
}

// toolAgents lists the Agents with a tool binding, a caller list, or a route
// published for either.
func (r *AgentReconciler) toolAgents(ctx context.Context, why string) []reconcile.Request {
	var agents assaydv1alpha1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		log.FromContext(ctx).Error(err, "list Agents for "+why)
		return nil
	}

	out := make([]reconcile.Request, 0)
	for i := range agents.Items {
		a := &agents.Items[i]
		if usesToolGateway(a) || usesAgentCallers(a) {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		}
	}
	return out
}

// gatewayToToolAgents maps a Gateway change to Agents with
// tool bindings or published tool routes.
func (r *AgentReconciler) gatewayToToolAgents(ctx context.Context, gw *gatewayv1.Gateway) []reconcile.Request {
	// Only the assayd Gateway matters.
	if gw.Name != r.Gateway.Name || gw.Namespace != r.Gateway.Namespace {
		return nil
	}

	return r.toolAgents(ctx, "Gateway change")
}

// foreignPolicyToAgents maps a policy change in the Gateway namespace to Agents
// with published tool routes or active tool bindings. It enqueues for ANY
// policy change, not just Agent-labelled ones, because a foreign limiter policy
// (one without the Agent label) could override the managed tool rate limit.
//
// Design 30 "Limiter override detection": "Its scope is the Gateway namespace,
// listed live and unfiltered." The list is live at reconcile time, but without
// this watch, Agents would not be re-enqueued when such policies are created,
// updated, or deleted.
//
// The existing gatewaywiring.go policy watch filters to Agent-labelled policies
// and maps by those labels. A foreign limiter — one authored by an administrator
// to restrict traffic to the Gateway or its listeners — carries no Agent label,
// so it cannot trigger that watch. This handler fills that gap.
func (r *AgentReconciler) foreignPolicyToAgents(ctx context.Context, o client.Object) []reconcile.Request {
	// Labels do not prove a policy is managed. Filter by the features the
	// tool conflict check actually reads, including foreign labelled objects.
	policy, ok := o.(*unstructured.Unstructured)
	if !ok || (!hasLocalRateLimit(policy) && !hasMCPAuthorization(policy) &&
		!hasTraffic(policy, "authorization") && !hasTraffic(policy, "jwtAuthentication") &&
		!hasTraffic(policy, "apiKeyAuthentication") && !hasTraffic(policy, "basicAuthentication") &&
		!hasTraffic(policy, "extAuth")) {
		return nil
	}

	// Published routes: conflict detection matters because traffic flows.
	// Unpublished ones: they will reconcile and check conflicts.
	return r.toolAgents(ctx, "foreign policy change")
}

// foreignPolicyWatchObject is the object watch (f) is registered on.
func foreignPolicyWatchObject() client.Object {
	o := &metav1.PartialObjectMetadata{}
	o.SetGroupVersionKind(AgentgatewayPolicyGVK)
	return o
}

// runNamespacePolicyToAgents maps a policy in a run namespace to the Agents
// there that have a caller list.
func (r *AgentReconciler) runNamespacePolicyToAgents(ctx context.Context, o client.Object) []reconcile.Request {
	if !strings.HasPrefix(o.GetNamespace(), RunNamespacePrefix) {
		return nil
	}
	var agents assaydv1alpha1.AgentList
	if err := r.List(ctx, &agents); err != nil {
		log.FromContext(ctx).Error(err, "list Agents for a policy change", "policy", o.GetNamespace()+"/"+o.GetName())
		return nil
	}
	var out []reconcile.Request
	for i := range agents.Items {
		if a := &agents.Items[i]; usesAgentCallers(a) && RunNamespaceName(a.Namespace) == o.GetNamespace() {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(a)})
		}
	}
	return out
}
