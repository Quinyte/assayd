// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
)

// Design 37: a second route to an Agent, for the Agents its spec lists. It has
// its own host and its own policy, so the Agent's API-key route and policy are
// never touched. The route gets a backend only once the Gateway has reported its
// policy as in force, and loses it before the operator changes that policy.

// Reasons for AgentCallersApplied, beside the shared ReasonGatewayDisabled.
const (
	ReasonCallerKeysUnavailable        = "CallerKeysUnavailable"
	ReasonAgentCallersApplied          = "AgentCallersInForce"
	ReasonAgentCallersPending          = "AgentCallersPending"
	ReasonAgentCallersUnverifiable     = "AgentCallersUnverifiable"
	ReasonAgentCallersOverridden       = "AgentCallersOverridden"
	ReasonAgentCallersHostnameTooLong  = "AgentCallersHostnameTooLong"
	ReasonAgentCallersNameCollision    = "AgentCallersNameCollision"
	ReasonAgentCallersRouteNotAccepted = "AgentCallersRouteNotAccepted"
	ReasonAgentCallersPolicyRefused    = "AgentCallersPolicyRefused"
)

// AgentsHostname is the host other Agents call one Agent at:
// `<agent>.<namespace>.agents.<suffix>`. It is also the audience of their
// tokens. An Agent's name holds no dot, so it is no Agent's own host.
func (g GatewayConfig) AgentsHostname(agentName, agentNamespace string) string {
	return agentName + "." + agentNamespace + ".agents." + g.HostnameSuffix
}

// usesAgentCallers reports whether a change at the gateway can matter to an
// Agent's caller list: it has one, or a route published for one.
func usesAgentCallers(agent *assaydv1alpha1.Agent) bool {
	return len(agentCallersOf(agent)) > 0 || agent.Status.AgentCallers != nil
}

func agentCallersOf(agent *assaydv1alpha1.Agent) []assaydv1alpha1.AgentCaller {
	if agent.Spec.Expose == nil || agent.Spec.Expose.A2A == nil {
		return nil
	}
	return agent.Spec.Expose.A2A.AgentCallers
}

// agentsRouteFor renders the agents route: the Agent's own route under another
// name and host.
func (r *AgentReconciler) agentsRouteFor(agent *assaydv1alpha1.Agent, runNS, name, rev string,
	port int32, prepared bool) *gatewayv1.HTTPRoute {
	rt := r.servingRouteFor(agent, runNS, rev, name, port, routePublication{prepared: prepared})
	rt.Spec.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(r.Gateway.AgentsHostname(agent.Name, agent.Namespace))}
	return rt
}

// agentsPolicyFor renders the policy on the agents route.
func (r *AgentReconciler) agentsPolicyFor(agent *assaydv1alpha1.Agent, runNS, name string,
	keys ToolCallerKeySet) *unstructured.Unstructured {
	callers := agentCallersOf(agent)
	subjects := make([]string, 0, len(callers))
	for _, c := range callers {
		subjects = append(subjects, "system:serviceaccount:"+runNS+":"+ToolCallerAccountName(c.Name))
	}
	// Sorted, so that reordering the list withdraws nothing.
	sort.Strings(subjects)
	p := NewAgentgatewayPolicy()
	p.SetName(name)
	p.SetNamespace(runNS)
	p.SetLabels(map[string]string{
		LabelAgent:          agent.Name,
		LabelAgentNamespace: agent.Namespace,
		LabelAgentUID:       string(agent.UID),
	})
	p.Object["spec"] = map[string]any{
		"targetRefs": []any{map[string]any{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "name": name}},
	}
	AddAgentCallersCheck(p, keys, subjects, r.Gateway.AgentsHostname(agent.Name, agent.Namespace))
	return p
}

// agentsRoute and agentsPolicy read the live objects. Absent, or of a kind the
// cluster no longer serves, is nil.
func (r *AgentReconciler) agentsRoute(ctx context.Context, runNS, name string) (*gatewayv1.HTTPRoute, error) {
	var rt gatewayv1.HTTPRoute
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: runNS, Name: name}, &rt); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read agents route %s/%s: %w", runNS, name, err)
	}
	return &rt, nil
}

func (r *AgentReconciler) agentsPolicy(ctx context.Context, runNS, name string) (*unstructured.Unstructured, error) {
	p := NewAgentgatewayPolicy()
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: runNS, Name: name}, p); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read agents policy %s/%s: %w", runNS, name, err)
	}
	return p, nil
}

// stripAgentsRoute takes the backend off the route it was given, which was read
// live: another writer in between makes this a conflict, never a lost edit.
func (r *AgentReconciler) stripAgentsRoute(ctx context.Context, rt *gatewayv1.HTTPRoute) error {
	for i := range rt.Spec.Rules {
		rt.Spec.Rules[i].BackendRefs = nil
	}
	if err := r.Update(ctx, rt); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("withdraw agents route %s/%s: %w", rt.Namespace, rt.Name, err)
	}
	return nil
}

// callersVerdict is what the live objects say about an Agent's list.
type callersVerdict struct {
	// policy is the live policy, nil when absent.
	policy *unstructured.Unstructured
	// want is the policy the current list and keys ask for.
	want *unstructured.Unstructured
	// withdraw says a published route must lose its backend now.
	withdraw bool
	// reason and message say why the route may not be published. Empty: it may.
	reason, message string
	// notes is what the True message adds.
	notes string
}

// judgeAgentCallers compares the route it is given and the live policy with the
// current list, keys and Gateway. An error leaves the verdict valid as far as it
// got: a withdrawal decided before the Gateway could not be read still stands.
func (r *AgentReconciler) judgeAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	rec *assaydv1alpha1.AgentCallersStatus, route *gatewayv1.HTTPRoute) (callersVerdict, error) {
	var v callersVerdict
	var err error
	if v.policy, err = r.agentsPolicy(ctx, runNS, name); err != nil {
		return v, err
	}
	if v.policy != nil && !isAgentsPolicyOf(agent, rec, v.policy) {
		v.withdraw = true
		v.reason, v.message = ReasonAgentCallersNameCollision, fmt.Sprintf("AgentgatewayPolicy %s/%s is not this Agent's, "+
			"and the agents route needs one of that name; it is left as it is", runNS, name)
		return v, nil
	}
	host := r.Gateway.AgentsHostname(agent.Name, agent.Namespace)
	if len(host) > maxHostnameLen {
		v.withdraw = true
		v.reason, v.message = ReasonAgentCallersHostnameTooLong, fmt.Sprintf(
			"the host other Agents would call, %s, has %d characters and at most %d are allowed; shorten the "+
				"Agent's name, its namespace or gateway.hostnameSuffix", host, len(host), maxHostnameLen)
		return v, nil
	}

	var keys ToolCallerKeySet
	current := false
	if r.ToolCallerKeys != nil {
		keys, current = r.ToolCallerKeys.Current()
	}
	intact, err := agentsPolicyIntact(agent, rec, v.policy)
	if err != nil {
		return v, err
	}
	if keys == (ToolCallerKeySet{}) && intact {
		keys = callerKeysIn(v.policy)
	}
	if keys == (ToolCallerKeySet{}) {
		v.withdraw = true
		v.reason, v.message = ReasonCallerKeysUnavailable,
			"the operator has not read the cluster's token issuer and keys yet, so no Agent can call this one; "+
				"if this lasts, the operator logs carry the error"
		return v, nil
	}
	if !current {
		v.notes = "; the operator has no fresh read of the cluster's token keys, so the last ones stay in use"
	}
	v.want = r.agentsPolicyFor(agent, runNS, name, keys)
	v.withdraw = !intact || !reflect.DeepEqual(v.policy.Object["spec"], v.want.Object["spec"]) ||
		route.UID != rec.RouteUID || !r.isAgentsRoute(agent, runNS, route)
	if routePublished(route) && !v.withdraw {
		// The proxy may no longer check calls with a policy the Gateway refuses.
		if refused := r.agentsPolicyRefused(v.policy); refused != "" {
			v.withdraw = true
			v.reason, v.message = ReasonAgentCallersPolicyRefused, refused
			return v, nil
		}
	}

	gw, err := r.getGateway(ctx)
	if err != nil {
		return v, fmt.Errorf("read the assayd Gateway: %w", err)
	}
	reads := r.policyReads()
	const purpose = "one that affects the agents route"
	policies, err := reads.listPolicies(ctx, r.Gateway.Namespace, purpose, false)
	if err != nil {
		return v, err
	}
	onRoute, err := reads.listPolicies(ctx, runNS, purpose, false)
	if err != nil {
		return v, err
	}
	overriding, checks := agentCallersConflicts(gw, append(policies, onRoute...), v.want, route, host)
	if len(overriding) > 0 {
		v.withdraw = true
		v.reason, v.message = ReasonAgentCallersOverridden, callerOverrideMessage(overriding)
		return v, nil
	}
	if from := admitsListenerSets(gw); from != "" {
		v.reason, v.message = ReasonAgentCallersUnverifiable, fmt.Sprintf(
			"the Gateway admits ListenerSets (%s), which this operator does not read, so it cannot tell which "+
				"policies apply to the agents route", from)
		return v, nil
	}
	if len(checks) > 0 {
		v.notes += fmt.Sprintf("; other policies check callers here too and may refuse a listed Agent: %v", checks)
	}
	return v, nil
}

// isAgentsPolicyOf reports whether a policy is this Agent's to change or delete:
// the recorded one, or one labelled for an Agent of this name. As for a route,
// that includes one an earlier Agent of this name left.
func isAgentsPolicyOf(agent *assaydv1alpha1.Agent, rec *assaydv1alpha1.AgentCallersStatus,
	policy *unstructured.Unstructured) bool {
	labels := policy.GetLabels()
	return (rec != nil && policy.GetUID() == rec.PolicyUID) ||
		(labels[LabelAgent] == agent.Name && labels[LabelAgentNamespace] == agent.Namespace)
}

// agentsPolicyIntact reports whether the live policy is the one recorded before
// the route was published.
func agentsPolicyIntact(agent *assaydv1alpha1.Agent, rec *assaydv1alpha1.AgentCallersStatus,
	policy *unstructured.Unstructured) (bool, error) {
	if rec == nil || policy == nil {
		return false, nil
	}
	checksum, err := toolPolicySpecChecksum(policy.Object["spec"])
	if err != nil {
		return false, fmt.Errorf("fingerprint agents policy: %w", err)
	}
	return policy.GetUID() == rec.PolicyUID && policy.GetDeletionTimestamp() == nil &&
		policy.GetLabels()[LabelAgentUID] == string(agent.UID) && checksum == rec.PolicySpecChecksum, nil
}

// isAgentsRoute reports whether a route is one this operator would write for
// the revision and port it names. Which revision that should be is decided
// after the Agent's own route has moved, not here.
func (r *AgentReconciler) isAgentsRoute(agent *assaydv1alpha1.Agent, runNS string, rt *gatewayv1.HTTPRoute) bool {
	var port int32
	if rules := rt.Spec.Rules; len(rules) > 0 && len(rules[0].BackendRefs) > 0 && rules[0].BackendRefs[0].Port != nil {
		port = int32(*rules[0].BackendRefs[0].Port)
	}
	want := r.agentsRouteFor(agent, runNS, rt.Name, rt.Labels[LabelRevision], port, !routePublished(rt))
	return reflect.DeepEqual(rt.Spec, want.Spec)
}

// agentCallersConflicts finds the policies on the serving listener, its Gateway
// or the agents route that touch who may call.
//
// overriding are HTTP authorization policies with inheritance Override, which
// can remove our rule: the route is withdrawn. checks ask for a credential of
// their own. They cannot admit another caller, because our rule still runs and
// repeats the issuer, subject and audience, but they can refuse a listed Agent,
// so they are reported.
func agentCallersConflicts(gw *gatewayv1.Gateway, policies []unstructured.Unstructured, own *unstructured.Unstructured,
	route *gatewayv1.HTTPRoute, host string) (overriding, checks []string) {
	capture := capturingListeners(gw, host)
	for i := range policies {
		p := &policies[i]
		if p.GetNamespace() == own.GetNamespace() && p.GetName() == own.GetName() {
			continue
		}
		// A policy targets objects in its own namespace only.
		onGateway := p.GetNamespace() == gw.Namespace &&
			targetsGateway(withPresentSelectorKeys(p, gw.Labels), gw.Name, gw.Labels, capture, true)
		onRoute := p.GetNamespace() == route.Namespace && targetsHTTPRouteByNameOrLabels(p, route.Name, route.Labels)
		if !onGateway && !onRoute {
			continue
		}
		name := p.GetNamespace() + "/" + p.GetName()
		inheritance, _, _ := unstructured.NestedString(p.Object, "spec", "strategy", "inheritance")
		override := inheritance == "Override"
		if hasTraffic(p, "authorization") && override && phaseAllowsOverride(p) {
			overriding = append(overriding, name)
			continue
		}
		// Below the route, a Gateway's token check gives way to ours unless it
		// is an Override or runs before routing.
		if hasTraffic(p, "apiKeyAuthentication") || hasTraffic(p, "basicAuthentication") || hasTraffic(p, "extAuth") ||
			(hasTraffic(p, "jwtAuthentication") && (onRoute || override || !phaseAllowsOverride(p))) {
			checks = append(checks, name)
		}
	}
	return overriding, checks
}

// checkAgentCallers runs on every pass, before anything that can end it early.
// It withdraws a published route that the current list, keys, policy or Gateway
// no longer allow, and removes both objects once the list or the gateway is
// gone. It publishes nothing. It reports whether to look again soon.
func (r *AgentReconciler) checkAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet) bool {
	listed := len(agentCallersOf(agent)) > 0
	if err := r.findLeftAgentsRoute(ctx, agent, status); err != nil {
		log.FromContext(ctx).Error(err, "look for an earlier Agent's agents route")
		if listed {
			noAgentCallers(conds, ReasonAgentCallersUnverifiable, "whether an earlier Agent of this name left a route for other "+
				"Agents could not be read ("+readErrorClass(err)+"); if it did, that route still takes calls. The read is retried")
		}
		return true
	}
	rec := status.AgentCallers
	if rec == nil {
		// Nothing was ever published, so there is nothing to withdraw.
		if listed && !r.Gateway.Enabled {
			noAgentCallers(conds, ReasonGatewayDisabled, agentCallersGatewayOff)
		} else if listed {
			noAgentCallers(conds, ReasonAgentCallersPending, "no route is published for the list yet, so no Agent can call this one")
		}
		return false
	}

	runNS := RunNamespaceName(agent.Namespace)
	if !listed || !r.Gateway.Enabled {
		reason, cause := ReasonAgentCallersPending, "this Agent lists no callers"
		if listed {
			reason, cause = ReasonGatewayDisabled, "the gateway is disabled"
		}
		waiting, err := r.removeAgentCallers(ctx, agent, runNS, rec)
		switch {
		case errors.Is(err, errOnlyAgentsPolicyLeft):
			log.FromContext(ctx).Error(err, "remove the agents route's policy")
			noAgentCallers(conds, reason, cause+", so its route for other Agents is gone, but that route's policy could not be "+
				"deleted ("+readErrorClass(err)+"). This is retried")
			return true
		case err != nil:
			log.FromContext(ctx).Error(err, "remove the agents route")
			noAgentCallers(conds, ReasonAgentCallersUnverifiable, cause+", but its route for other Agents could not be "+
				"withdrawn or removed ("+readErrorClass(err)+"). This is retried, and until then the route may still take calls")
			return true
		case waiting != "":
			noAgentCallers(conds, reason, cause+", so its route for other Agents is withdrawn and being removed; waiting: "+waiting)
			return true
		}
		status.AgentCallers = nil
		if listed {
			noAgentCallers(conds, reason, agentCallersGatewayOff)
		}
		return false
	}

	// Until a later step speaks, the last report stands.
	stored := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondAgentCallersApplied))
	if stored != nil {
		conds.carry(*stored)
	}
	route, err := r.agentsRoute(ctx, runNS, rec.RouteName)
	if err == nil && (route == nil || !routePublished(route)) {
		if stored == nil || stored.Status == metav1.ConditionTrue {
			noAgentCallers(conds, ReasonAgentCallersPending, "the agents route has no backend, so no Agent can call this one yet")
		}
		return false
	}
	if err == nil {
		if collision := agentsRouteCollision(agent, route); collision != "" {
			noAgentCallers(conds, ReasonAgentCallersNameCollision, collision)
			return false
		}
	}
	var v callersVerdict
	if err == nil {
		v, err = r.judgeAgentCallers(ctx, agent, runNS, rec.RouteName, rec, route)
	}
	if v.withdraw {
		err := r.withdrawForVerdict(ctx, route, &v)
		if err != nil {
			log.FromContext(ctx).Error(err, "withdraw the agents route")
		}
		noAgentCallers(conds, v.reason, v.message)
		return err != nil
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "check the agents route")
		noAgentCallers(conds, ReasonAgentCallersUnverifiable, "the agents route could not be checked ("+readErrorClass(err)+
			"); it stays as it is until it can be")
		return true
	}
	return false
}

// findLeftAgentsRoute records the agents route that an earlier Agent of this name
// left when it was deleted without its finalizer. Such a route still lets that
// Agent's callers in. Once recorded it is this Agent's to withdraw or remove, on
// the same pass and whatever else its spec holds up.
//
// One read that finds none settles it for as long as the operator runs: every
// route made since is recorded before it exists.
func (r *AgentReconciler) findLeftAgentsRoute(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus) error {
	if status.AgentCallers != nil {
		return nil
	}
	if _, none := r.noLeftAgentsRoute.Load(agent.UID); none {
		return nil
	}
	name, err := compiler.AgentsRouteName(agent.Name)
	if err != nil {
		return err
	}
	route, err := r.agentsRoute(ctx, RunNamespaceName(agent.Namespace), name)
	if err != nil {
		return err
	}
	// A route without this Agent's name on it is not one the operator left.
	if route == nil || route.Labels[LabelAgent] != agent.Name || route.Labels[LabelAgentNamespace] != agent.Namespace {
		r.noLeftAgentsRoute.Store(agent.UID, true)
		return nil
	}
	status.AgentCallers = &assaydv1alpha1.AgentCallersStatus{RouteName: name, PolicyName: name}
	return nil
}

// withdrawForVerdict withdraws the route as a verdict asks, and makes the verdict
// say what became of it. After an error the route still forwards.
func (r *AgentReconciler) withdrawForVerdict(ctx context.Context, route *gatewayv1.HTTPRoute, v *callersVerdict) error {
	if v.reason == "" {
		v.reason, v.message = ReasonAgentCallersPending, "the route or its policy is not what this "+
			"Agent's list and the cluster's token keys now ask for"
	}
	if err := r.stripAgentsRoute(ctx, route); err != nil {
		v.message += "; withdrawing the route failed (" + readErrorClass(err) + ") and is retried, and until then the " +
			"route still takes calls as it did"
		return err
	}
	v.message += "; the route is withdrawn, and calls from other Agents fail until it is published again"
	return nil
}

// agentsRouteCollision says that a live route of the agents route's name is
// another Agent's, or "" when this Agent may take it.
func agentsRouteCollision(agent *assaydv1alpha1.Agent, route *gatewayv1.HTTPRoute) string {
	if routeCollision(agent, route) == nil {
		return ""
	}
	return fmt.Sprintf("HTTPRoute %s/%s, the name of the route for other Agents, belongs to Agent %s/%s; it is left as it is",
		route.Namespace, route.Name, route.Labels[LabelAgentNamespace], route.Labels[LabelAgent])
}

// noAgentCallers reports that the list is not in force, and why.
func noAgentCallers(conds *conditionSet, reason, message string) {
	conds.set(assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionFalse, reason, message)
}

const agentCallersGatewayOff = "the gateway is disabled, so no Agent can call this one through it"

// agentCallersRetry is how soon a failed read or write of the agents route is tried
// again. Nothing else wakes the Agent for it.
const agentCallersRetry = 5 * time.Second

// publishAgentCallers runs once the pass has a serving revision and the Agent's
// own route is written. It moves the agents route to the serving revision, or
// takes the next step towards publishing. A pass that writes anything does not
// also publish: the backend goes on only what one read found complete and the
// Gateway confirmed.
//
// An error is reported on the condition and returned for the caller to retry. It
// is not the pass's error: nothing here may hold up the Agent's own route, tools
// or card.
func (r *AgentReconciler) publishAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet) error {
	if len(agentCallersOf(agent)) == 0 || !r.Gateway.Enabled || status.ActiveRevision == "" {
		return nil
	}
	v, err := r.stepAgentCallers(ctx, agent, runNS, status)
	if err != nil {
		log.FromContext(ctx).Error(err, "publish the agents route")
	}
	switch {
	case v.reason != "":
		noAgentCallers(conds, v.reason, v.message)
	case apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err):
		noAgentCallers(conds, ReasonAgentCallersPending, "the agents route or its policy changed while it was being written; retrying")
	case err != nil:
		noAgentCallers(conds, ReasonAgentCallersUnverifiable, "the agents route or its policy could not be read or written ("+
			readErrorClass(err)+"); retrying")
	default:
		conds.set(assaydv1alpha1.CondAgentCallersApplied, metav1.ConditionTrue, ReasonAgentCallersApplied, v.message)
	}
	return err
}

// stepAgentCallers takes publishAgentCallers' one step and says where it stands.
// No reason and no error mean that the list is in force.
func (r *AgentReconciler) stepAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	status *assaydv1alpha1.AgentStatus) (callersVerdict, error) {
	name, err := compiler.AgentsRouteName(agent.Name)
	if err != nil {
		return callersVerdict{}, err
	}
	route, err := r.agentsRoute(ctx, runNS, name)
	if err != nil {
		return callersVerdict{}, err
	}
	port, err := r.servingBackendPort(ctx, agent, runNS, status.ActiveRevision)
	if err != nil {
		return callersVerdict{}, err
	}
	prepared := r.agentsRouteFor(agent, runNS, name, status.ActiveRevision, port, true)
	published := r.agentsRouteFor(agent, runNS, name, status.ActiveRevision, port, false)
	judged := route
	if judged == nil {
		judged = prepared
	}
	if collision := agentsRouteCollision(agent, judged); collision != "" {
		return callersVerdict{reason: ReasonAgentCallersNameCollision, message: collision}, nil
	}
	// Judged again, although checkAgentCallers judged this pass: its withdrawal
	// may have failed, and a backend goes on only what is true now.
	v, err := r.judgeAgentCallers(ctx, agent, runNS, name, status.AgentCallers, judged)
	if v.withdraw && routePublished(judged) {
		err := r.withdrawForVerdict(ctx, route, &v)
		return v, err
	}
	// A route whose list, keys and policy still hold moves even when the Gateway
	// cannot be judged: it must not stay on a revision about to be collected.
	if v.want != nil && routePublished(judged) && !reflect.DeepEqual(route.Spec, published.Spec) {
		if err := r.writeAgentsRoute(ctx, route, published); err != nil {
			return callersVerdict{}, err
		}
		return callersVerdict{reason: ReasonAgentCallersPending, message: "the agents route moved to revision " +
			status.ActiveRevision + "; " + agentCallersWaiting}, nil
	}
	switch {
	case v.reason != "":
		return v, nil
	case err != nil:
		return callersVerdict{}, err
	case judged.DeletionTimestamp != nil || (v.policy != nil && v.policy.GetDeletionTimestamp() != nil):
		return callersVerdict{reason: ReasonAgentCallersPending, message: "waiting for the previous agents route or policy to be deleted"}, nil
	}

	if !routePublished(judged) {
		wrote, err := r.prepareAgentCallers(ctx, agent, status, route, prepared, v)
		if err != nil {
			return callersVerdict{}, err
		}
		if wrote {
			return callersVerdict{reason: ReasonAgentCallersPending, message: agentCallersWaiting}, nil
		}
	}
	if refused := r.agentCallersRefused(route, v.policy); refused != nil {
		return *refused, nil
	}
	if !routePublished(route) {
		if err := r.writeAgentsRoute(ctx, route, published); err != nil {
			return callersVerdict{}, err
		}
		return callersVerdict{reason: ReasonAgentCallersPending, message: agentCallersWaiting}, nil
	}
	names := make([]string, 0, len(agentCallersOf(agent)))
	for _, c := range agentCallersOf(agent) {
		names = append(names, c.Name)
	}
	return callersVerdict{message: fmt.Sprintf("these Agents of namespace %s may call this one, at host %s: %s%s",
		agent.Namespace, r.Gateway.AgentsHostname(agent.Name, agent.Namespace), strings.Join(names, ", "), v.notes)}, nil
}

// writeAgentsRoute gives a live route the spec and labels of another.
func (r *AgentReconciler) writeAgentsRoute(ctx context.Context, live, want *gatewayv1.HTTPRoute) error {
	live.Spec = want.Spec
	if live.Labels == nil {
		live.Labels = map[string]string{}
	}
	maps.Copy(live.Labels, want.Labels)
	if err := r.Update(ctx, live); err != nil {
		return fmt.Errorf("write agents route %s/%s: %w", live.Namespace, live.Name, err)
	}
	return nil
}

const agentCallersWaiting = "waiting for the Gateway to report on the agents route and its policy"

// prepareAgentCallers brings the route with no backend, its policy and their
// record to what the verdict asks for, and reports whether it wrote all of that
// and wrote something. While the policy has to wait for the Gateway to report the
// withdrawal it says false, and the caller says what is waited for.
// The record is written with the names before either object exists, so that no
// object is ever left without one.
func (r *AgentReconciler) prepareAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, route, prepared *gatewayv1.HTTPRoute, v callersVerdict) (bool, error) {
	if status.AgentCallers == nil {
		status.AgentCallers = &assaydv1alpha1.AgentCallersStatus{RouteName: prepared.Name, PolicyName: prepared.Name}
		if err := r.writeStatus(ctx, agent, status); err != nil {
			return false, err
		}
	}
	wrote := false
	switch {
	case route == nil:
		route, wrote = prepared, true
		if err := r.Create(ctx, route); err != nil {
			return false, fmt.Errorf("create agents route: %w", err)
		}
	case !reflect.DeepEqual(route.Spec, prepared.Spec):
		wrote = true
		if err := r.writeAgentsRoute(ctx, route, prepared); err != nil {
			return false, err
		}
	}
	policy := v.policy
	switch {
	case policy == nil:
		policy, wrote = v.want, true
		if err := r.Create(ctx, policy); err != nil {
			return false, fmt.Errorf("create agents policy: %w", err)
		}
	case !reflect.DeepEqual(policy.Object["spec"], v.want.Object["spec"]) || !reflect.DeepEqual(policy.GetLabels(), v.want.GetLabels()):
		// The proxy may still forward with the old policy until the Gateway has
		// reported the withdrawal. The caller says why it has not.
		if checkRouteStatus(route, r.Gateway, GatewayListenerName) != ToolRouteConverged {
			return false, nil
		}
		policy, wrote = policy.DeepCopy(), true
		policy.Object["spec"] = v.want.Object["spec"]
		policy.SetLabels(v.want.GetLabels())
		if err := r.Update(ctx, policy); err != nil {
			return false, fmt.Errorf("update agents policy: %w", err)
		}
	}
	checksum, err := toolPolicySpecChecksum(v.want.Object["spec"])
	if err != nil {
		return false, fmt.Errorf("fingerprint agents policy: %w", err)
	}
	rec := &assaydv1alpha1.AgentCallersStatus{
		RouteName: route.Name, RouteUID: route.UID,
		PolicyName: policy.GetName(), PolicyUID: policy.GetUID(), PolicySpecChecksum: checksum,
	}
	if *status.AgentCallers != *rec {
		// A new object, never an edit in place: writeStatus compares with the
		// status it last wrote, which shares the old one.
		status.AgentCallers, wrote = rec, true
		if err := r.writeStatus(ctx, agent, status); err != nil {
			return false, err
		}
	}
	return wrote, nil
}

// agentCallersRefused says what the Gateway reports against the live route and
// policy, or nil when it accepted both as they now are. What it refuses is named
// before what it has not reported on yet.
func (r *AgentReconciler) agentCallersRefused(route *gatewayv1.HTTPRoute, policy *unstructured.Unstructured) *callersVerdict {
	reported := checkRouteStatus(route, r.Gateway, GatewayListenerName)
	if reported == ToolRouteNotAccepted {
		return &callersVerdict{reason: ReasonAgentCallersRouteNotAccepted, message: "the Gateway does not accept the agents route"}
	}
	if refused := r.agentsPolicyRefused(policy); refused != "" {
		return &callersVerdict{reason: ReasonAgentCallersPolicyRefused, message: refused}
	}
	if reported != ToolRouteConverged || CheckToolPolicyStatus(policy, r.Gateway) != ToolPolicyConverged {
		return &callersVerdict{reason: ReasonAgentCallersPending, message: agentCallersWaiting}
	}
	return nil
}

// agentsPolicyRefused says how the Gateway refuses the policy as it now is, or
// "" when it has not.
func (r *AgentReconciler) agentsPolicyRefused(policy *unstructured.Unstructured) string {
	switch CheckToolPolicyStatus(policy, r.Gateway) {
	case ToolPolicyRejected:
		return "the Gateway rejects the agents route's policy"
	case ToolPolicyPartiallyValid:
		return "the Gateway reports the agents route's policy as only partially valid"
	case ToolPolicyNotAttached:
		return "the Gateway reports the agents route's policy as not attached"
	default:
		return ""
	}
}

// removeAgentCallers withdraws the route, deletes it once the Gateway reports
// the withdrawal or cannot, and only then deletes the policy. It returns what it
// still waits for, "" once neither object remains.
func (r *AgentReconciler) removeAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	rec *assaydv1alpha1.AgentCallersStatus) (string, error) {
	route, err := r.agentsRoute(ctx, runNS, rec.RouteName)
	if err != nil {
		return "", err
	}
	if route != nil && routeCollision(agent, route) == nil {
		// Also when it is being deleted: until its finalizers go it still forwards.
		if routePublished(route) {
			if err := r.stripAgentsRoute(ctx, route); err != nil {
				return "", err
			}
		}
		reporting, err := r.gatewayStillReports(ctx, route)
		if err != nil {
			return "", err
		}
		if reporting {
			return "the Gateway has not reported the withdrawal of HTTPRoute " + runNS + "/" + route.Name, nil
		}
	}
	return r.deleteAgentCallers(ctx, agent, runNS, rec)
}

// gatewayStillReports says whether to wait for the Gateway this route names: it
// is there, and has not yet reported on the route as it now is. A Gateway that
// refuses the route has reported. One that is gone, or that this install may no
// longer read, never will, and a report on a route that an edit moved to another
// listener is not one checkRouteStatus can read.
func (r *AgentReconciler) gatewayStillReports(ctx context.Context, route *gatewayv1.HTTPRoute) (bool, error) {
	if len(route.Spec.ParentRefs) != 1 || route.Spec.ParentRefs[0].Namespace == nil {
		return false, nil
	}
	parent := GatewayConfig{Name: string(route.Spec.ParentRefs[0].Name), Namespace: string(*route.Spec.ParentRefs[0].Namespace)}
	if !hasSoleParentInSpec(route, parent, GatewayListenerName) ||
		checkRouteStatus(route, parent, GatewayListenerName) != ToolRoutePending {
		return false, nil
	}
	var gw gatewayv1.Gateway
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: parent.Namespace, Name: parent.Name}, &gw)
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the agents route's Gateway: %w", err)
	}
	return gw.DeletionTimestamp.IsZero(), nil
}

// errOnlyAgentsPolicyLeft marks an error met once the route is absent, when
// nothing can be called there any more.
var errOnlyAgentsPolicyLeft = errors.New("the agents route is gone and its policy is not")

// deleteAgentCallers deletes the route, and the policy once the route is absent.
// It returns the object whose delete something else holds, "" once neither
// remains.
func (r *AgentReconciler) deleteAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	rec *assaydv1alpha1.AgentCallersStatus) (string, error) {
	route, err := r.agentsRoute(ctx, runNS, rec.RouteName)
	if err != nil {
		return "", err
	}
	if route != nil && routeCollision(agent, route) == nil {
		if err := r.deleteExact(ctx, route); err != nil {
			return "", err
		}
		if route, err = r.agentsRoute(ctx, runNS, rec.RouteName); err != nil {
			return "", err
		}
		if route != nil {
			return heldBy("HTTPRoute", route), nil
		}
	}
	held, err := r.deleteAgentsPolicy(ctx, agent, runNS, rec)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errOnlyAgentsPolicyLeft, err)
	}
	return held, nil
}

// deleteAgentsPolicy is deleteAgentCallers' last step.
func (r *AgentReconciler) deleteAgentsPolicy(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	rec *assaydv1alpha1.AgentCallersStatus) (string, error) {
	policy, err := r.agentsPolicy(ctx, runNS, rec.PolicyName)
	if err != nil || policy == nil || !isAgentsPolicyOf(agent, rec, policy) {
		return "", err
	}
	if err := r.deleteExact(ctx, policy); err != nil {
		return "", err
	}
	if policy, err = r.agentsPolicy(ctx, runNS, rec.PolicyName); err != nil || policy == nil {
		return "", err
	}
	return heldBy("AgentgatewayPolicy", policy), nil
}

func (r *AgentReconciler) deleteExact(ctx context.Context, o client.Object) error {
	uid := o.GetUID()
	if err := r.Delete(ctx, o, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s/%s: %w", o.GetNamespace(), o.GetName(), err)
	}
	return nil
}

// withdrawAgentCallers takes the backend off a deleted Agent's agents route, so
// that it takes no more calls there while its own route drains. It returns the
// withdrawal that failed, "" once the route has no backend. A failure is never an
// error, which would keep the Agent's own route from being withdrawn.
//
// It does not wait for the Gateway to report: deleteAgentCallers runs once the
// Pods have drained, and a Gateway that refuses the route would hold the Agent
// for good.
func (r *AgentReconciler) withdrawAgentCallers(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) string {
	rec := agent.Status.AgentCallers
	if rec == nil {
		return ""
	}
	route, err := r.agentsRoute(ctx, runNS, rec.RouteName)
	if err == nil && route != nil && routePublished(route) && routeCollision(agent, route) == nil {
		err = r.stripAgentsRoute(ctx, route)
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "withdraw the agents route of a deleted Agent")
		return fmt.Sprintf("the withdrawal of route %s/%s, which other Agents call and which could not be read or "+
			"written (%s); the operator's log has the error", runNS, rec.RouteName, readErrorClass(err))
	}
	if c := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondAgentCallersApplied)); c != nil &&
		c.Status == metav1.ConditionTrue {
		if err := r.writeTeardownConditions(ctx, agent, metav1.Condition{
			Type: string(assaydv1alpha1.CondAgentCallersApplied), Status: metav1.ConditionFalse,
			Reason:  ReasonAgentCallersPending,
			Message: "the Agent is being deleted, and its route for other Agents is withdrawn",
		}); err != nil {
			log.FromContext(ctx).Error(err, "report the withdrawn agents route of a deleted Agent")
		}
	}
	return ""
}

// agentsRouteRevision is the revision a published agents route sends calls to,
// "" when none is published.
func (r *AgentReconciler) agentsRouteRevision(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) (string, error) {
	name, err := compiler.AgentsRouteName(agent.Name)
	if err != nil {
		return "", err
	}
	route, err := r.agentsRoute(ctx, runNS, name)
	if err != nil || route == nil || !routePublished(route) {
		return "", err
	}
	return route.Labels[LabelRevision], nil
}
