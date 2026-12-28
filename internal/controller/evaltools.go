// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// toolsHold is the wait for a candidate's own tools (design 39): no run starts
// and no case is claimed until each host that carries the candidate's policy is
// up. The hosts come from the spec, which mints the candidate on every pass
// that gets here, so a candidate whose own intent could not be recorded waits
// too. A host that the serving revision uses is not the candidate's, and its
// evals run as they did.
//
// Every read is live. The error is a read that failed: it is not an answer, so
// nothing is claimed on it, and the hold beside it names its class.
func (r *EvalReconciler) toolsHold(ctx context.Context, run *evalRun) (*assaydv1alpha1.EvalBlocked, error) {
	if !r.Gateway.Enabled {
		return nil, nil
	}
	st := &run.agent.Status
	var serving *servingTools
	for _, binding := range sortedToolBindings(run.agent.Spec.Tools) {
		if !toolBindingComplete(&binding) {
			continue
		}
		if serving == nil {
			s := toolReads{reader: r.uncached}.serving(ctx, run.agent, run.runNS, st)
			if err := s.failed(); err != nil {
				return &assaydv1alpha1.EvalBlocked{Reason: ReasonEvalWaitingForTools, Message: fmt.Sprintf("it is not "+
					"known whether the serving revision uses the host of tool binding %q, because its tools could not be "+
					"read (%s). No case is sent until they are read", binding.Name, readErrorClass(err))}, err
			}
			serving = &s
		}
		if serving.uses(binding.HostPrefix) {
			continue
		}
		tp := toolRecord(st, binding.HostPrefix)
		if tp == nil || tp.ServingDigest != run.revisionDigest {
			return waitingForTools(binding.Name, "its host does not carry this revision's policy yet"), nil
		}
		if fault, err := r.toolHostFault(ctx, run.agent, binding.HostPrefix, tp); fault != "" {
			return waitingForTools(binding.Name, fault), err
		}
	}
	return nil, nil
}

func waitingForTools(binding, fault string) *assaydv1alpha1.EvalBlocked {
	return &assaydv1alpha1.EvalBlocked{Reason: ReasonEvalWaitingForTools, Message: fmt.Sprintf("no serving "+
		"revision uses the host of tool binding %q, so the evals wait until it is up with the candidate's own "+
		"policy, and %s. No case is sent until then; ToolPolicyApplied says what the host waits for", binding, fault)}
}

// toolHostFault says why the recorded publication is not in force, or "". The
// record alone is never enough: the live route and policy must be the recorded
// objects and hold what the operator last wrote, and the Gateway must report
// both current. The Backend is not read, so a change to it is seen at the Agent
// reconciler's next pass (design 39 §3).
func (r *EvalReconciler) toolHostFault(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string,
	tp *assaydv1alpha1.ToolPolicyStatus) (string, error) {
	unread := func(what string, err error) (string, error) {
		if apierrors.IsNotFound(err) {
			return what + " is gone", nil
		}
		return fmt.Sprintf("%s could not be read (%s)", what, readErrorClass(err)), err
	}
	var route gatewayv1.HTTPRoute
	if err := r.uncached.Get(ctx, types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.RouteName}, &route); err != nil {
		return unread("its route", err)
	}
	if !routePublished(&route) {
		return "its route does not forward", nil
	}
	want := renderToolBindingRoute(agent, hostPrefix, r.Gateway, ToolRoutePublished, tp.BackendName)
	// The HTTPRoute CRD defaults an omitted backend weight to one.
	want.Spec.Rules[0].BackendRefs[0].Weight = ptr(int32(1))
	if route.UID != tp.RouteUID || !route.DeletionTimestamp.IsZero() || !reflect.DeepEqual(route.Spec, want.Spec) {
		return "its route is not the one that the operator published", nil
	}
	if CheckToolRouteStatus(&route, r.Gateway) != ToolRouteConverged {
		return "the Gateway does not report its route current", nil
	}
	policy := NewAgentgatewayPolicy()
	if err := r.uncached.Get(ctx, types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.PolicyName}, policy); err != nil {
		return unread("its policy", err)
	}
	sum, err := toolPolicySpecChecksum(policy.Object["spec"])
	if err != nil || sum != tp.PolicySpecChecksum || policy.GetUID() != tp.PolicyUID || policy.GetDeletionTimestamp() != nil {
		return "its policy is not the one that the operator wrote", nil
	}
	if CheckToolPolicyStatus(policy, r.Gateway) != ToolPolicyConverged {
		return "the Gateway does not report its policy current", nil
	}
	return "", nil
}
