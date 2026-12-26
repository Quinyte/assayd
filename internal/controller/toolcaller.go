// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// Design 32: check which Agent is calling a tool.
//
// An Agent whose tool binding sets callerAuth runs as its own ServiceAccount
// and holds a token made out to its own tool host. The managed tool policy then
// admits that ServiceAccount's token and nothing else.
//
// Design 37 reuses the ServiceAccount and the tokens for an Agent that calls
// others (spec.agents). agentcallers.go has the called Agent's side.

const (
	// toolCallerAccountPrefix precedes the Agent's name in the name of its
	// ServiceAccount. A run namespace serves one source namespace, so the
	// Agent's name is enough to keep two Agents apart.
	toolCallerAccountPrefix = "assayd-agent-"

	// ToolTokenLifetimeSeconds is how long one token lasts, for a tool (design 32
	// Q3) or another Agent (design 37).
	ToolTokenLifetimeSeconds int64 = 3600

	// The token's volume and file in the agent container.
	toolTokenVolume   = "assayd-tool-token"
	toolTokenMountDir = "/var/run/secrets/assayd.dev/tool-token"
	toolTokenFileName = "token"
	// The token of a binding with a hostPrefix is in this directory, under the
	// hostPrefix. A hostPrefix may be "token", so it cannot sit beside the file.
	toolTokenBindingsDir = "bindings"

	// The volume with a token for each Agent that this one calls (design 37).
	agentTokenVolume   = "assayd-agent-tokens"
	agentTokenMountDir = "/var/run/secrets/assayd.dev/agent-tokens"

	// ToolTokenFile is the value of ASSAYD_TOOL_TOKEN_FILE.
	ToolTokenFile = toolTokenMountDir + "/" + toolTokenFileName

	// toolCallerNotChecked is what ToolPolicyApplied says of a binding without
	// callerAuth. It is also what an install shows whose Agent CRD predates the
	// field, because the API server drops the field there.
	toolCallerNotChecked = "the caller is not checked"
)

// ToolCallerAccountName names the ServiceAccount an Agent runs as when it proves
// who it is, to a tool or to another Agent.
func ToolCallerAccountName(agentName string) string {
	return toolCallerAccountPrefix + agentName
}

// ToolCallerCheck is the caller a tool policy admits, and what proves it.
type ToolCallerCheck struct {
	ToolCallerKeySet
	// Subject is the token subject of the Agent's own ServiceAccount.
	Subject string
	// Audience is the tool hostname of the binding.
	Audience string
}

// AddToolCallerCheck adds the caller check to a rendered tool policy, beside
// the tool allowlist and any rate limit.
//
// The rule is Require: rules from every policy that reaches the route add up,
// and beside an Allow elsewhere a second Allow here would admit a caller this
// one does not. It repeats the issuer and the audience because another policy
// can replace the token check on the route, and a subject alone would then be
// taken on that policy's issuer's word, for a token meant for another service.
func AddToolCallerCheck(policy *unstructured.Unstructured, check ToolCallerCheck) {
	addCallerCheck(policy, check.ToolCallerKeySet, check.Audience, "jwt.sub == "+quoteCELString(check.Subject))
}

// AddAgentCallersCheck is AddToolCallerCheck for the route that other Agents
// call (design 37): the same check, with a list of subjects in place of one. A
// tool policy's own rule stays byte for byte as it is, because the operator
// withdraws a tool route whose policy no longer matches its record.
func AddAgentCallersCheck(policy *unstructured.Unstructured, keys ToolCallerKeySet, subjects []string, audience string) {
	quoted := make([]string, 0, len(subjects))
	for _, s := range subjects {
		quoted = append(quoted, quoteCELString(s))
	}
	addCallerCheck(policy, keys, audience, "jwt.sub in ["+strings.Join(quoted, ", ")+"]")
}

func addCallerCheck(policy *unstructured.Unstructured, keys ToolCallerKeySet, audience, subjectRule string) {
	spec := policy.Object["spec"].(map[string]any)
	traffic, _ := spec["traffic"].(map[string]any)
	if traffic == nil {
		traffic = map[string]any{}
		spec["traffic"] = traffic
	}
	traffic["jwtAuthentication"] = map[string]any{
		"mode": "Strict",
		"providers": []any{map[string]any{
			"issuer":    keys.Issuer,
			"audiences": []any{audience},
			"jwks":      map[string]any{"inline": keys.JWKS},
		}},
	}
	traffic["authorization"] = map[string]any{
		"action": "Require",
		"policy": map[string]any{"matchExpressions": []any{
			fmt.Sprintf(`jwt.iss == %s && %s && %s in jwt.aud`,
				quoteCELString(keys.Issuer), subjectRule, quoteCELString(audience)),
		}},
	}
}

// callerKeysIn returns the issuer and keys a policy checks tokens with, or the
// zero value when it checks none.
func callerKeysIn(policy *unstructured.Unstructured) ToolCallerKeySet {
	providers, _, _ := unstructured.NestedSlice(policy.Object, "spec", "traffic", "jwtAuthentication", "providers")
	if len(providers) != 1 {
		return ToolCallerKeySet{}
	}
	provider, _ := providers[0].(map[string]any)
	issuer, _, _ := unstructured.NestedString(provider, "issuer")
	jwks, _, _ := unstructured.NestedString(provider, "jwks", "inline")
	return ToolCallerKeySet{Issuer: issuer, JWKS: jwks}
}

// toolCaller is what one pass decided about a binding's caller check.
type toolCaller struct {
	// check is nil when the binding does not ask for one.
	check *ToolCallerCheck
	// report is what ToolPolicyApplied says about the caller.
	report string
}

// resolveToolCaller works out the caller check of the SERVING revision's
// binding. It returns false when the binding asks for a check and no keys are
// known, which must never render a policy without one.
//
// With no keys in memory, after a restart that cannot read them, the keys of a
// policy this operator recorded are used again. They count only while that
// policy still has the recorded UID and checksum, so an edited key set is never
// taken for the operator's own.
func (r *AgentReconciler) resolveToolCaller(agent *assaydv1alpha1.Agent, runNS string, binding *assaydv1alpha1.ToolBinding,
	tp *assaydv1alpha1.ToolPolicyStatus, published *unstructured.Unstructured,
) (toolCaller, bool) {
	if binding.CallerAuth == "" {
		return toolCaller{report: toolCallerNotChecked}, true
	}
	var keys ToolCallerKeySet
	current := false
	if r.ToolCallerKeys != nil {
		keys, current = r.ToolCallerKeys.Current()
	}
	if keys == (ToolCallerKeySet{}) && tp != nil && published.GetUID() == tp.PolicyUID {
		if checksum, err := toolPolicySpecChecksum(published.Object["spec"]); err == nil && checksum == tp.PolicySpecChecksum {
			keys = callerKeysIn(published)
		}
	}
	if keys == (ToolCallerKeySet{}) {
		return toolCaller{}, false
	}
	account := ToolCallerAccountName(agent.Name)
	report := fmt.Sprintf("only ServiceAccount %s/%s may call", runNS, account)
	if !current {
		report += "; the operator has no fresh read of the cluster's token keys, so the last ones stay in use"
	}
	return toolCaller{
		check: &ToolCallerCheck{
			ToolCallerKeySet: keys,
			Subject:          "system:serviceaccount:" + runNS + ":" + account,
			Audience:         ToolBindingHostname(agent.Name, agent.Namespace, binding.HostPrefix, r.Gateway.HostnameSuffix),
		},
		report: report,
	}, true
}

// toolCallerConflicts finds the policies that reach an opted-in Agent's route
// and touch its caller check.
//
// overriding can remove the rule: the gateway stops collecting authorization
// rules at the first policy whose inheritance is Override, and it reads the
// Gateway's, the listener's and newer route policies before ours.
//
// tokenChecks replace or come before our token check. They cannot admit another
// caller, because our rule repeats the issuer, subject and audience, but they
// can refuse this Agent, so they are reported.
func toolCallerConflicts(gw *gatewayv1.Gateway, gwConfig GatewayConfig, policies []unstructured.Unstructured,
	managedPolicyName, managedAgentUID, routeName string, routeLabels map[string]string,
) (overriding, tokenChecks []string) {
	capture := toolsCapturingListeners(gw)
	for i := range policies {
		p := &policies[i]
		if p.GetName() == managedPolicyName && p.GetLabels()[LabelAgentUID] == managedAgentUID {
			continue
		}
		onGateway := targetsGatewayTools(p, gwConfig.Name, gw.Labels, capture)
		onRoute := targetsHTTPRouteByNameOrLabels(p, routeName, routeLabels)
		if !onGateway && !onRoute {
			continue
		}
		name := p.GetNamespace() + "/" + p.GetName()
		inheritance, _, _ := unstructured.NestedString(p.Object, "spec", "strategy", "inheritance")
		if hasTraffic(p, "authorization") && inheritance == "Override" && phaseAllowsOverride(p) {
			overriding = append(overriding, name)
		}
		// Below the route, a Gateway's token check gives way to ours unless it
		// is an Override or runs before routing.
		if hasTraffic(p, "jwtAuthentication") && (onRoute || inheritance == "Override" || !phaseAllowsOverride(p)) {
			tokenChecks = append(tokenChecks, name)
		}
	}
	return overriding, tokenChecks
}

// hasTraffic reports whether a policy sets the named field under spec.traffic.
func hasTraffic(p *unstructured.Unstructured, field string) bool {
	_, found, _ := unstructured.NestedFieldNoCopy(p.Object, "spec", "traffic", field)
	return found
}

// callerOverrideMessage is ToolPolicyApplied's message for toolCallerConflicts'
// overriding policies.
func callerOverrideMessage(overriding []string) string {
	return fmt.Sprintf("an authorization policy with inheritance Override can remove the check on who calls: %v", overriding)
}

// foreignServiceAccountError is a ServiceAccount under an Agent's name that
// this operator did not create for it.
type foreignServiceAccountError struct{ namespace, name string }

func (e *foreignServiceAccountError) Error() string {
	return fmt.Sprintf("ServiceAccount %s/%s exists and was not created for this Agent, so the Agent will not run as it; "+
		"delete it if nothing else uses it", e.namespace, e.name)
}

// ensureToolCallerAccount creates the ServiceAccount that a revision with
// callerAuth or spec.agents runs as, before its Deployment. It binds no role. It
// is never updated, and a rollout or a removed field leaves it, so that a
// rollback still has it.
//
// The read is live: a cached one would need list and watch on every
// ServiceAccount in the cluster.
func (r *AgentReconciler) ensureToolCallerAccount(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) error {
	if cfg := r.injectedEnvFor(agent); len(cfg.toolTokens())+len(cfg.agentTokens()) == 0 {
		return nil
	}
	key := client.ObjectKey{Namespace: runNS, Name: ToolCallerAccountName(agent.Name)}
	var existing corev1.ServiceAccount
	err := r.reader().Get(ctx, key, &existing)
	switch {
	case apierrors.IsNotFound(err):
		account := &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{
				LabelAgent:          agent.Name,
				LabelAgentNamespace: agent.Namespace,
				LabelAgentUID:       string(agent.UID),
			}},
			AutomountServiceAccountToken: ptr(false),
		}
		if err := r.Create(ctx, account); err != nil {
			return &workloadWriteError{kind: "ServiceAccount", verb: "create", name: key.Name, cause: err}
		}
		return nil
	case err != nil:
		return fmt.Errorf("get ServiceAccount %s: %w", key, err)
	case existing.Labels[LabelAgentUID] != string(agent.UID):
		return &foreignServiceAccountError{namespace: key.Namespace, name: key.Name}
	}
	return nil
}

// deleteToolCallerAccount removes the Agent's ServiceAccount at teardown. One
// that carries another UID, or none, is not this Agent's and is left.
func (r *AgentReconciler) deleteToolCallerAccount(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) error {
	key := client.ObjectKey{Namespace: runNS, Name: ToolCallerAccountName(agent.Name)}
	var existing corev1.ServiceAccount
	if err := r.reader().Get(ctx, key, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get ServiceAccount %s: %w", key, err)
	}
	if existing.Labels[LabelAgentUID] != string(agent.UID) {
		return nil
	}
	if err := r.Delete(ctx, &existing, client.Preconditions{UID: &existing.UID}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete ServiceAccount %s: %w", key, err)
	}
	return nil
}

// callerToken is one token the Agent's Pods get: whom it is made out to, and its
// file under the volume's mount path.
type callerToken struct{ audience, path string }

// toolTokenPath is a binding's token file under toolTokenMountDir (design 35).
func toolTokenPath(hostPrefix string) string {
	if hostPrefix == "" {
		return toolTokenFileName
	}
	return toolTokenBindingsDir + "/" + hostPrefix
}

// withCallerTokens makes a pod spec run as the Agent's own ServiceAccount and
// mounts tokens of it. Every defaulted field is set, because the pod spec is
// compared exactly.
//
// The mode is 0644: the kubelet narrows it to 0600 and hands the file to the
// container's user where runAsUser is set, and an image that names its own user
// could not read a 0600 file.
func withCallerTokens(spec *corev1.PodSpec, account, volume, mountDir string, tokens []callerToken) {
	if len(tokens) == 0 {
		return
	}
	spec.ServiceAccountName = account
	sources := make([]corev1.VolumeProjection, 0, len(tokens))
	for _, token := range tokens {
		sources = append(sources, corev1.VolumeProjection{
			ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
				Audience:          token.audience,
				ExpirationSeconds: ptr(ToolTokenLifetimeSeconds),
				Path:              token.path,
			},
		})
	}
	spec.Volumes = append(spec.Volumes, corev1.Volume{
		Name: volume,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			DefaultMode: ptr(int32(0o644)),
			Sources:     sources,
		}},
	})
	spec.Containers[0].VolumeMounts = append(spec.Containers[0].VolumeMounts, corev1.VolumeMount{
		Name: volume, MountPath: mountDir, ReadOnly: true,
	})
}
