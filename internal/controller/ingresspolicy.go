// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

const (
	IngressPolicyName = "assayd-ingress"

	// Reasons on CondRunNamespaceUnavailable (Design 07 A10).
	ReasonIngressPolicyCollision    = "IngressPolicyCollision"
	ReasonIngressPolicyUnverifiable = "IngressPolicyUnverifiable"
)

// IngressPolicyConfig limits ingress to the two configured Pod selectors in
// their respective namespaces. Startup requires both selectors when enabled.
type IngressPolicyConfig struct {
	Enabled           bool
	GatewayPodLabels  map[string]string
	OperatorPodLabels map[string]string
}

// ensureIngressPolicy runs under the run namespace lock, with an already
// verified Namespace. API operations on the Namespace and NetworkPolicy are
// not atomic: refresh the identity at write boundaries and before permitting
// workload convergence, but do not claim to fence a concurrent replacement.
func (r *AgentReconciler) ensureIngressPolicy(ctx context.Context, ns *corev1.Namespace) error {
	if !r.IngressPolicy.Enabled {
		return nil
	}
	key := types.NamespacedName{Namespace: ns.Name, Name: IngressPolicyName}
	var existing networkingv1.NetworkPolicy
	err := r.reader().Get(ctx, key, &existing)
	if err != nil && !apierrors.IsNotFound(err) {
		return ingressPolicyFailure(ctx, ns.Name, "read policy", err)
	}
	desired := r.buildIngressPolicy(ns)
	if apierrors.IsNotFound(err) {
		if err := r.verifyIngressNamespace(ctx, ns); err != nil {
			return err
		}
		if err := r.Create(ctx, desired); err != nil {
			return ingressPolicyFailure(ctx, ns.Name, "create policy", err)
		}
		return r.verifyIngressNamespace(ctx, ns)
	}
	if !existing.DeletionTimestamp.IsZero() {
		return &runNamespaceError{reason: ReasonIngressPolicyUnverifiable,
			message: fmt.Sprintf("ingress policy %s is being deleted; waiting for it to be gone", key)}
	}
	if !isOwnedByNamespace(&existing, ns) {
		return &runNamespaceError{reason: ReasonIngressPolicyCollision, terminal: true,
			message: fmt.Sprintf("ingress policy %s has no owner reference matching Namespace UID %s; the operator will not adopt it. Review the policy and remove or rename it if appropriate", key, ns.UID)}
	}
	if !equality.Semantic.DeepEqual(existing.Spec, desired.Spec) {
		if err := r.verifyIngressNamespace(ctx, ns); err != nil {
			return err
		}
		existing.Spec = desired.Spec
		if err := r.Update(ctx, &existing); err != nil {
			return ingressPolicyFailure(ctx, ns.Name, "update policy", err)
		}
	}
	return r.verifyIngressNamespace(ctx, ns)
}

func ingressPolicyFailure(ctx context.Context, runName, action string, err error) error {
	log.FromContext(ctx).Error(err, "cannot "+action+" for ingress convergence", "namespace", runName)
	return &runNamespaceError{reason: ReasonIngressPolicyUnverifiable,
		message: fmt.Sprintf("cannot %s for ingress convergence in %s; see operator logs", action, runName)}
}

func (r *AgentReconciler) verifyIngressNamespace(ctx context.Context, want *corev1.Namespace) error {
	var live corev1.Namespace
	err := r.reader().Get(ctx, types.NamespacedName{Name: want.Name}, &live)
	switch {
	case apierrors.IsNotFound(err) || (err == nil && !live.DeletionTimestamp.IsZero()):
		return &runNamespaceError{reason: ReasonTerminating,
			message: fmt.Sprintf("run namespace %s disappeared or is being deleted; pausing ingress and workload convergence", want.Name)}
	case err != nil:
		return ingressPolicyFailure(ctx, want.Name, "read run namespace", err)
	case live.UID != want.UID:
		return &runNamespaceError{reason: ReasonNotCreatedByOperator, terminal: true,
			message: fmt.Sprintf("run namespace %s has UID %s, expected %s; refusing further convergence", want.Name, live.UID, want.UID)}
	}
	return nil
}

func (r *AgentReconciler) buildIngressPolicy(ns *corev1.Namespace) *networkingv1.NetworkPolicy {
	peer := func(namespace string, pods map[string]string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: pods},
		}
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: IngressPolicyName, Namespace: ns.Name,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: ns.Name, UID: ns.UID}}},
		// Empty podSelector selects the whole run namespace. No port filter:
		// Agent runtime ports are configurable. Egress is not restricted.
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{
				peer(r.Gateway.Namespace, r.IngressPolicy.GatewayPodLabels),
				peer(r.OperatorNamespace, r.IngressPolicy.OperatorPodLabels),
			}}},
		},
	}
}

func isOwnedByNamespace(policy *networkingv1.NetworkPolicy, ns *corev1.Namespace) bool {
	for _, ref := range policy.OwnerReferences {
		if ref.APIVersion == "v1" && ref.Kind == "Namespace" && ref.Name == ns.Name && ref.UID == ns.UID {
			return true
		}
	}
	return false
}

// convergeIngressPolicyOnly is for a managed Agent whose revision inputs
// cannot be resolved. It never provisions a namespace, mirrors other objects,
// or changes a binding; previously admitted workloads may still be serving.
func (r *AgentReconciler) convergeIngressPolicyOnly(ctx context.Context, agent *assaydv1alpha1.Agent) error {
	if !r.IngressPolicy.Enabled {
		return nil
	}
	run := RunNamespaceName(agent.Namespace)
	defer r.lockRunNamespace(run)()
	b, err := r.readBinding(ctx, run)
	if err != nil {
		return ingressPolicyFailure(ctx, run, "read binding", err)
	}
	if b == nil || b.state != bindingBound || b.sourceNamespace != agent.Namespace {
		return nil
	}
	ok, err := r.LabelAuthorityPresent(ctx)
	if err != nil {
		return ingressPolicyFailure(ctx, run, "check label authority", err)
	}
	if !ok {
		return &runNamespaceError{reason: ReasonLabelAuthorityAbsent, terminal: true,
			message: "cannot converge ingress policy: run namespace label authority policies are absent"}
	}
	var source corev1.Namespace
	err = r.reader().Get(ctx, types.NamespacedName{Name: agent.Namespace}, &source)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return ingressPolicyFailure(ctx, run, "read source namespace", err)
	}
	if string(source.UID) != b.sourceNamespaceUID || !source.DeletionTimestamp.IsZero() {
		return nil
	}
	var ns corev1.Namespace
	err = r.reader().Get(ctx, types.NamespacedName{Name: run}, &ns)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return ingressPolicyFailure(ctx, run, "read run namespace", err)
	}
	if !ns.DeletionTimestamp.IsZero() {
		return nil
	}
	if string(ns.UID) != b.runNamespaceUID {
		return r.notCreatedByOperator(run, agent.Namespace, "has a different UID from the binding record")
	}
	return r.ensureIngressPolicy(ctx, &ns)
}
