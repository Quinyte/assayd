// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/revision"
)

// Design 30: tool policy emission, lifecycle and teardown.
//
// Two hooks in the reconcile loop:
// - Hook A (revokeTool): right after the finalizer is ensured, BEFORE early exits.
//   It withdraws published routes when attestation reports loss, the Backend loses
//   approval, the policy drifts, or the gateway is disabled.
// - Hook B (reconcileTool): right after ensureRunNamespace succeeds. It stages the
//   route PREPARED, writes the policy, and adds backendRefs when status tuples pass,
//   attestation is effective, the Backend verifies, and no conflict blocks it.

// Tool policy reasons (design 30 A1.1). These are set on ToolPolicyApplied.
const (
	// ReasonToolPolicyPending: publication has not converged.
	ReasonToolPolicyPending = "ToolPolicyPending"

	// ReasonToolStatusNotKept: the Agent CRD does not keep status.toolPolicy.
	ReasonToolStatusNotKept = "ToolStatusNotKept"

	// ReasonToolBindingIncomplete: name-only binding (legacy).
	ReasonToolBindingIncomplete = "ToolBindingIncomplete"

	// ReasonToolBindingUnsupported: requiresApproval: true.
	ReasonToolBindingUnsupported = "ToolBindingUnsupported"

	// ReasonToolBindingComplete: policy is applied and confirmed.
	ReasonToolBindingComplete = "ToolBindingComplete"

	// ReasonToolHostnameTooLong: hostname >253 characters.
	ReasonToolHostnameTooLong = "ToolHostnameTooLong"

	// ReasonToolNameCollision: managed name held by an object without this Agent's UID.
	ReasonToolNameCollision = "ToolNameCollision"

	// ReasonToolRouteNotAccepted: route Accepted=False or ResolvedRefs=False.
	ReasonToolRouteNotAccepted = "ToolRouteNotAccepted"

	// ReasonToolPolicyRejected: policy Accepted=False.
	ReasonToolPolicyRejected = "ToolPolicyRejected"

	// ReasonToolPolicyPartiallyValid: policy Accepted=True reason PartiallyValid.
	ReasonToolPolicyPartiallyValid = "ToolPolicyPartiallyValid"

	// ReasonToolPolicyNotAttached: policy Attached=False.
	ReasonToolPolicyNotAttached = "ToolPolicyNotAttached"

	// ReasonToolPolicyConverged: policy converged but route still pending.
	ReasonToolPolicyConverged = "ToolPolicyConverged"

	// ReasonToolPolicyNarrowed: Gateway-level MCP Allow policy detected.
	ReasonToolPolicyNarrowed = "ToolPolicyNarrowed"

	// ReasonToolPolicyOverridden: foreign policy with local limiter.
	ReasonToolPolicyOverridden = "ToolPolicyOverridden"

	// ReasonToolPolicyUnverifiable: cannot read the Gateway or policies, or
	// cannot record or verify the revision's tool intent.
	ReasonToolPolicyUnverifiable = "ToolPolicyUnverifiable"

	// ReasonToolCallerKeysUnavailable: the serving revision asks for a check on
	// who calls, and the cluster's token keys have never been read (design 32).
	ReasonToolCallerKeysUnavailable = "ToolCallerKeysUnavailable"
)

// toolPolicyIntent is the canonical projection of one tool binding's intent.
// Used for the material checksum and the policy rendering.
//
// A lone binding without a hostPrefix is recorded as this object by itself, the
// bytes every release since v0.8.0 has written (toolIntentFormat).
type toolPolicyIntent struct {
	Name               string   `json:"name"`
	BackendRef         string   `json:"backendRef"`
	AllowedTools       []string `json:"allowedTools"`
	RateLimitPerMinute *int32   `json:"rateLimitPerMinute,omitempty"`
	// CallerAuth is left out when unset, so an intent recorded before the field
	// existed keeps its checksum (design 32).
	CallerAuth assaydv1alpha1.ToolCallerAuth `json:"callerAuth,omitempty"`
	HostPrefix string                        `json:"hostPrefix,omitempty"`
}

// toolIntentList is what is recorded for any other set of bindings (design 35,
// toolIntentListFormat). Bindings is sorted by hostPrefix. A release that knows
// only toolPolicyIntent finds no backendRef in it, and publishes nothing.
type toolIntentList struct {
	Format   string             `json:"format"`
	Bindings []toolPolicyIntent `json:"bindings"`
}

// toolIntentFormatOf names the encoding that a set of bindings is recorded in.
func toolIntentFormatOf(bindings []assaydv1alpha1.ToolBinding) string {
	if len(bindings) == 1 && bindings[0].HostPrefix == "" {
		return toolIntentFormat
	}
	return toolIntentListFormat
}

// encodeToolIntent returns the canonical tool intent of a revision, or nil when
// it has none: no binding, or one that cannot be compiled.
func encodeToolIntent(bindings []assaydv1alpha1.ToolBinding) []byte {
	if len(bindings) == 0 {
		return nil
	}
	intents := make([]toolPolicyIntent, 0, len(bindings))
	for _, binding := range sortedToolBindings(bindings) {
		if !toolBindingComplete(&binding) {
			return nil
		}
		intents = append(intents, toolPolicyIntent{
			Name:               binding.Name,
			BackendRef:         binding.BackendRef.Name,
			AllowedTools:       slices.Sorted(slices.Values(binding.AllowedTools)),
			RateLimitPerMinute: binding.RateLimitPerMinute,
			CallerAuth:         binding.CallerAuth,
			HostPrefix:         binding.HostPrefix,
		})
	}
	var recorded any = intents[0]
	if format := toolIntentFormatOf(bindings); format != toolIntentFormat {
		recorded = toolIntentList{Format: format, Bindings: intents}
	}
	data, _ := json.Marshal(recorded)
	return data
}

// decodeToolIntent reads what encodeToolIntent wrote.
func decodeToolIntent(data []byte) ([]assaydv1alpha1.ToolBinding, error) {
	var list toolIntentList
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	switch list.Format {
	case toolIntentListFormat:
	case "":
		var intent toolPolicyIntent
		if err := json.Unmarshal(data, &intent); err != nil {
			return nil, err
		}
		list.Bindings = []toolPolicyIntent{intent}
	default:
		return nil, fmt.Errorf("unknown tool intent format %q", list.Format)
	}
	bindings := make([]assaydv1alpha1.ToolBinding, 0, len(list.Bindings))
	for _, intent := range list.Bindings {
		if intent.BackendRef == "" || len(intent.AllowedTools) == 0 {
			return nil, fmt.Errorf("tool intent of binding %q has no backendRef or no allowedTools", intent.Name)
		}
		bindings = append(bindings, assaydv1alpha1.ToolBinding{
			Name:               intent.Name,
			HostPrefix:         intent.HostPrefix,
			BackendRef:         &assaydv1alpha1.ToolBackendRef{Name: intent.BackendRef},
			AllowedTools:       intent.AllowedTools,
			RateLimitPerMinute: intent.RateLimitPerMinute,
			CallerAuth:         intent.CallerAuth,
		})
	}
	return bindings, nil
}

// toolIntentChecksum computes the SHA-256 of the canonical tool intent, or ""
// when there is none.
func toolIntentChecksum(bindings []assaydv1alpha1.ToolBinding) string {
	data := encodeToolIntent(bindings)
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ToolMaterialName returns the name for the tool intent ConfigMap.
// Format: <agent>-<ns-hash>-<rev>-tools-0
func ToolMaterialName(agentName, agentNamespace, revision string) string {
	hash := toolNameHash(agentNamespace, agentName)
	return fmt.Sprintf("%s-%s-%s-tools-0", truncateName(agentName, 40), hash, revision)
}

// truncateName truncates a name to maxLen characters.
func truncateName(name string, maxLen int) string {
	if len(name) > maxLen {
		return name[:maxLen]
	}
	return name
}

// snapshotToolIntent records the desired revision's tool intent on the mint
// path, including when its workload is not available or its Backend is not
// approved. A pin only selects retained material; it never runs this path. It
// returns false when the ConfigMap could not be written or was refused, which a
// later pass may find mended.
func (r *AgentReconciler) snapshotToolIntent(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS, rev, digest string, status *assaydv1alpha1.AgentStatus, conds *conditionSet) bool {
	checksum := toolIntentChecksum(agent.Spec.Tools)
	if checksum == "" {
		return true
	}
	if recorded := status.ToolIntentChecksums[digest]; recorded != "" && recorded != checksum {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyUnverifiable,
			fmt.Sprintf("recorded tool intent checksum does not match revision %s", rev))
		return true
	}
	if _, err := r.ensureToolMaterial(ctx, agent, runNS, rev, digest, agent.Spec.Tools); err != nil {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyUnverifiable,
			fmt.Sprintf("cannot record tool intent for revision %s: %s", rev, toolIntentFault(ctx, err, ToolMaterialName(agent.Name, agent.Namespace, rev))))
		return false
	}
	if status.ToolIntentChecksums == nil {
		status.ToolIntentChecksums = make(map[string]string)
	}
	status.ToolIntentChecksums[digest] = checksum
	return true
}

// refusedToolMaterial is why an existing ConfigMap is not this revision's.
type refusedToolMaterial string

func (e refusedToolMaterial) Error() string { return string(e) }

// toolIntentFault words a failure for the condition. An API error is logged and
// not quoted: a webhook can vary its text on every call, and each new message is
// a status write that starts another pass (design 03 A90).
func toolIntentFault(ctx context.Context, err error, name string) string {
	var refused refusedToolMaterial
	if errors.As(err, &refused) {
		return refused.Error()
	}
	log.FromContext(ctx).Info("tool intent not recorded", "configMap", name, "error", err.Error())
	return fmt.Sprintf("tool material %s could not be read or written; the operator logs carry the error", name)
}

// pruneToolIntentChecksums prunes the authoritative markers along with the
// material. The published marker survives even when it no longer matches the
// active revision, so withdrawal can still identify what was published.
func pruneToolIntentChecksums(status *assaydv1alpha1.AgentStatus, owned []appsv1.Deployment, keep map[string]bool) bool {
	retained := map[string]bool{status.ActiveRevisionDigest: true, status.CandidateRevisionDigest: true}
	for _, hostPrefix := range toolRecordPrefixes(status) {
		retained[toolRecord(status, hostPrefix).ServingDigest] = true
	}
	for _, workload := range owned {
		if keep[workload.Labels[LabelRevision]] {
			retained[workload.Annotations[RevisionDigestAnnotation]] = true
		}
	}
	changed := false
	for digest := range status.ToolIntentChecksums {
		if !retained[digest] {
			delete(status.ToolIntentChecksums, digest)
			changed = true
		}
	}
	return changed
}

// ensureToolMaterial creates or verifies the tool intent ConfigMap for a revision.
// Design 30: the ConfigMap holds the canonical tool intent and its checksum is
// stored in status.toolPolicy.intentChecksum.
func (r *AgentReconciler) ensureToolMaterial(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS, rev, revDigest string, bindings []assaydv1alpha1.ToolBinding) (string, error) {
	name := ToolMaterialName(agent.Name, agent.Namespace, rev)
	checksum := toolIntentChecksum(bindings)

	labels := map[string]string{
		MaterialAgentUIDLabel: string(agent.UID),
		MaterialRevisionLabel: rev,
		ToolMaterialLabel:     "true",
	}
	annotations := map[string]string{
		MaterialDigestAnnotation:     revDigest,
		"assayd.dev/intent-checksum": checksum,
	}

	data := encodeToolIntent(bindings)

	key := types.NamespacedName{Namespace: runNS, Name: name}
	var existing corev1.ConfigMap
	switch err := r.Get(ctx, key, &existing); {
	case apierrors.IsNotFound(err):
		yes := true
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   runNS,
				Labels:      labels,
				Annotations: annotations,
			},
			Data:      map[string]string{"intent.json": string(data)},
			Immutable: &yes,
		}
		if err := r.Create(ctx, cm); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return name, fmt.Errorf("tool material %s appeared between read and create; requeueing: %w", name, err)
			}
			return "", fmt.Errorf("create tool material %s: %w", name, err)
		}
		return name, nil
	case err != nil:
		return "", fmt.Errorf("read tool material %s: %w", name, err)
	}

	// Verify the existing ConfigMap matches.
	if existing.DeletionTimestamp != nil {
		return "", refusedToolMaterial(fmt.Sprintf("tool material %s is terminating; requeueing until it is gone", name))
	}

	// The same Agent created again has the same revision, and so this name.
	// Operators before v0.10.0 deleted the Agent and not this ConfigMap, so one
	// under another UID may be its predecessor's (design 30 A3).
	predecessors := maps.Clone(labels)
	predecessors[MaterialAgentUIDLabel] = existing.Labels[MaterialAgentUIDLabel]
	if existing.Labels[MaterialAgentUIDLabel] == "" || !maps.Equal(existing.Labels, predecessors) ||
		existing.Annotations[MaterialDigestAnnotation] != revDigest {
		return "", refusedToolMaterial(fmt.Sprintf("tool material %s does not match the revision's provenance", name))
	}
	if existing.Immutable == nil || !*existing.Immutable || !reflect.DeepEqual(existing.Data, map[string]string{"intent.json": string(data)}) ||
		len(existing.BinaryData) != 0 || existing.Annotations["assayd.dev/intent-checksum"] != checksum {
		return "", refusedToolMaterial(fmt.Sprintf("tool material %s does not contain the expected immutable intent", name))
	}
	if left := existing.Labels[MaterialAgentUIDLabel]; left != string(agent.UID) {
		// The name holds a hash, so another Agent's could be the same. Taking a
		// living Agent's intent would withdraw its tools.
		var agents assaydv1alpha1.AgentList
		if err := r.reader().List(ctx, &agents, client.InNamespace(agent.Namespace)); err != nil {
			return "", fmt.Errorf("check whose tool material %s is: %w", name, err)
		}
		if slices.ContainsFunc(agents.Items, func(a assaydv1alpha1.Agent) bool { return string(a.UID) == left }) {
			return "", refusedToolMaterial(fmt.Sprintf("tool material %s belongs to another Agent", name))
		}
	}
	if err := r.repairMetadata(ctx, &existing, labels, annotations, name); err != nil {
		return "", err
	}
	return name, nil
}

// revokeTool is Hook A for one binding (toolPass calls it for each): runs right after finalizer is ensured, before early exits.
// It uses only status.toolPolicy coordinates to withdraw published routes when:
// - The Backend lost approval or re-attestation
// - The policy drifted or went missing
// - The binding was removed
// - The gateway is disabled
// - Attestation reports observed loss
//
// It verifies withdrawal (live stripped spec plus status at that generation, or
// live absence). The attestation runnable verifies the full inventory before recovering.
func (r *AgentReconciler) revokeTool(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet) error {

	logger := log.FromContext(ctx).WithName("tool-policy")

	// No published coordinates means nothing to revoke.
	tp := toolRecord(status, hostPrefix)
	if tp == nil || tp.RouteName == "" {
		return nil
	}

	logger = logger.WithValues("route", tp.RouteName, "policy", tp.PolicyName)

	// Check if revocation is needed.
	needsRevocation := false
	var reason, message string

	// 1. Gateway disablement does not remove the old external Gateway.
	binding := toolBindingFor(agent.Spec.Tools, hostPrefix)
	if agent.Spec.Runtime == nil {
		needsRevocation = true
		reason = ReasonToolBindingUnsupported
		message = "no managed runtime remains; withdrawing published tool route"
	} else if !r.Gateway.Enabled {
		needsRevocation = true
		reason = ReasonToolPolicyPending
		message = "gateway disabled; withdrawing published tool route"
	} else if binding == nil || binding.BackendRef == nil {
		needsRevocation = true
		reason = ReasonToolBindingIncomplete
		message = "tool binding removed or incomplete; withdrawing published route"
	} else if binding.RequiresApproval {
		needsRevocation = true
		reason = ReasonToolBindingUnsupported
		message = "requiresApproval is not supported; withdrawing published tool route"
	}

	// 2. Check if gateway namespace changed (cleanup using old coordinates).
	if !needsRevocation && tp.RouteNamespace != r.Gateway.Namespace {
		needsRevocation = true
		reason = ReasonToolPolicyPending
		message = fmt.Sprintf("gateway namespace changed from %s to %s; withdrawing from old namespace",
			tp.RouteNamespace, r.Gateway.Namespace)
	}

	// 3. Check attestation if we have an attestation runnable.
	if !needsRevocation && r.ToolAttestation != nil {
		outcome := r.ToolAttestation.CheckAuthority(ctx)
		switch outcome {
		case OutcomeNotEffective:
			needsRevocation = true
			reason = ReasonToolAdmissionNotEffective
			message = "tool admission authority not effective; withdrawing published routes"
		case OutcomeLossPending:
			needsRevocation = true
			reason = ReasonToolAdmissionNotEffective
			message = "tool admission loss pending verification; withdrawing published routes"
		case OutcomeUnreadable:
			// Fail closed: don't revoke, don't publish new, report unverifiable.
			const unreadable = "tool admission authority unreadable; failing closed"
			key := client.ObjectKey{Namespace: tp.RouteNamespace, Name: tp.RouteName}
			live := &gatewayv1.HTTPRoute{}
			if err := r.reader().Get(ctx, key, live); err == nil && !ownsToolRoute(agent, tp, live) {
				return &toolRouteReplacedError{route: key, withdrawal: unreadable, reason: ReasonToolAdmissionUnverifiable}
			}
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolAdmissionUnverifiable, unreadable)
			return nil
		}
	}

	// 4. Check approval for the recorded publication, not the desired
	// binding: a held candidate may refer to a different Backend.
	if !needsRevocation && r.ToolAttestation != nil {
		token := r.ToolAttestation.Token()
		result := VerifyToolBackend(ctx, r.reader(), r.Gateway, tp.BackendName, token)
		if !result.Approved {
			needsRevocation = true
			reason = result.Reason
			message = result.Message
		} else if result.UID != tp.BackendUID || result.SpecChecksum != tp.BackendSpecChecksum {
			if _, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, tp); err != nil {
				return err
			}
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
				"the approved Backend identity changed; withdrawing before publishing its replacement")
			return nil
		}
	}

	if !needsRevocation {
		// Reversible drift withdraws now, but only Hook B may repair the
		// policy or replace the publication record after confirmation.
		intact, callerKeys, err := r.recordedToolPolicyIntact(ctx, agent, tp)
		if intact && err == nil {
			return r.checkRecordedToolForwarding(ctx, agent, hostPrefix, tp, callerKeys, conds)
		}
		if _, withdrawErr := r.holdToolPolicyUntilWithdrawn(ctx, agent, tp); withdrawErr != nil {
			return errors.Join(err, withdrawErr)
		}
		if err != nil {
			return err
		}
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
			"the recorded tool policy changed or is absent; withdrawing before repair")
		return nil
	}

	logger.Info("revoking tool route", "reason", reason)

	finish := func() error {
		waiting, err := r.cleanupToolPolicy(ctx, tp, logger)
		if err != nil {
			return err
		}
		if waiting != "" {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason, message+" ("+waiting+")")
			return nil
		}
		setToolRecord(status, hostPrefix, nil)
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason, message)
		return nil
	}

	// Withdraw the route by stripping backendRefs.
	routeKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.RouteName}
	route := &gatewayv1.HTTPRoute{}
	if err := r.reader().Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return finish()
		}
		return fmt.Errorf("read tool route %s: %w", routeKey, err)
	}

	if !ownsToolRoute(agent, tp, route) {
		if r.Gateway.Enabled && tp.RouteNamespace != r.Gateway.Namespace {
			// This Agent has no more use for the name, and the object must not
			// keep it from its route in the new namespace.
			if err := finish(); err != nil {
				return err
			}
			if toolRecord(status, hostPrefix) == nil {
				r.warnToolRouteLeft(ctx, agent, hostPrefix, routeKey)
			}
			return nil
		}
		// The policy and the record stay with it: the policy targets the route
		// by name, and the record is what keeps this reported.
		replaced := &toolRouteReplacedError{route: routeKey, withdrawal: message, reason: ReasonToolNameCollision}
		if reason == ReasonToolAdmissionNotEffective {
			replaced.reason = ReasonToolAdmissionNotEffective
		}
		return replaced
	}

	// Strip all backendRefs from the route.
	if routePublished(route) {
		for i := range route.Spec.Rules {
			route.Spec.Rules[i].BackendRefs = nil
		}
		if err := r.Update(ctx, route); err != nil {
			return fmt.Errorf("strip backendRefs from tool route %s: %w", routeKey, err)
		}
	}

	// Verify withdrawal: check that the live spec is stripped and status is at that generation.
	if err := r.reader().Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return finish()
		}
		return fmt.Errorf("re-read tool route after strip: %w", err)
	}

	// Terminal revocation removes both objects even in the same namespace.
	// An obsolete Gateway or recorded authority loss can complete by live
	// route absence rather than waiting for a report that may never arrive.
	if ownsToolRoute(agent, tp, route) && !routePublished(route) {
		deleteRoute := toolWithdrawalConfirmed(route) || !route.DeletionTimestamp.IsZero() || reason == ReasonToolAdmissionNotEffective
		if !deleteRoute {
			canReport, err := r.toolGatewayCanReport(ctx, route)
			if err != nil {
				return err
			}
			deleteRoute = !canReport
		}
		if deleteRoute {
			if err := r.Delete(ctx, route, client.Preconditions{UID: &route.UID}); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete withdrawn tool route %s: %w", routeKey, err)
			}
			if err := r.reader().Get(ctx, routeKey, route); err == nil {
				conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason,
					message+" (waiting for tool route deletion)")
				return nil
			} else if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
				return fmt.Errorf("verify withdrawn route absence: %w", err)
			}
			return finish()
		}
	}

	// Not yet verified; will retry.
	conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, reason,
		message+" (withdrawal pending)")
	return nil
}

// toolWithdrawalConfirmed matches the parent named by the live recorded
// route, not the current install flags (which may no longer name a Gateway).
func toolWithdrawalConfirmed(route *gatewayv1.HTTPRoute) bool {
	if len(route.Spec.ParentRefs) != 1 {
		return false
	}
	parent := route.Spec.ParentRefs[0]
	return CheckToolRouteStatus(route, GatewayConfig{Namespace: route.Namespace, Name: string(parent.Name)}) == ToolRouteConverged
}

// committedToolIntent binds immutable tool material to the revision named by
// the live serving route. A pending rollout or a rollback pin can make the
// Agent spec describe a different revision; neither is evidence of routing.
func (r *AgentReconciler) committedToolIntent(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) (
	bindings []assaydv1alpha1.ToolBinding, digest, materialName, reason, message string,
) {
	name, err := compiler.ServingRouteName(agent.Name)
	if err != nil {
		return nil, "", "", ReasonToolPolicyUnverifiable, err.Error()
	}
	route, err := r.liveServingRoute(ctx, agent, runNS, name)
	if err != nil {
		return nil, "", "", ReasonToolPolicyUnverifiable, err.Error()
	}
	if route == nil || !route.DeletionTimestamp.IsZero() || !routePublished(route) {
		return nil, "", "", ReasonToolPolicyPending, "waiting for a committed A2A serving route"
	}
	digest = route.Annotations[RevisionDigestAnnotation]
	rev := route.Labels[LabelRevision]
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || len(route.Spec.Rules) != 1 ||
		len(route.Spec.Rules[0].BackendRefs) != 1 || rev != digest[:revision.HashLength] {
		return nil, "", "", ReasonToolPolicyUnverifiable, "cannot identify a single committed A2A revision"
	}
	ref := route.Spec.Rules[0].BackendRefs[0]
	if string(ref.Name) != WorkloadName(agent.Name, rev) || (ref.Group != nil && *ref.Group != "") ||
		(ref.Kind != nil && *ref.Kind != "Service") || (ref.Namespace != nil && string(*ref.Namespace) != runNS) {
		return nil, "", "", ReasonToolPolicyUnverifiable, "A2A route backend does not match its recorded revision"
	}
	var live assaydv1alpha1.Agent
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(agent), &live); err != nil {
		return nil, "", "", ReasonToolPolicyUnverifiable, fmt.Sprintf("cannot read the live Agent tool intent: %v", err)
	}
	checksum := live.Status.ToolIntentChecksums[digest]
	if live.UID != agent.UID || live.Generation != agent.Generation || checksum == "" {
		return nil, "", "", ReasonToolPolicyUnverifiable, "no verified tool intent checksum for the committed A2A revision"
	}
	materialName = ToolMaterialName(agent.Name, agent.Namespace, rev)
	var cm corev1.ConfigMap
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: runNS, Name: materialName}, &cm); err != nil {
		return nil, "", "", ReasonToolPolicyUnverifiable, fmt.Sprintf("cannot read committed tool intent: %v", err)
	}
	data := []byte(cm.Data["intent.json"])
	if !cm.DeletionTimestamp.IsZero() || cm.Immutable == nil || !*cm.Immutable ||
		cm.Labels[MaterialAgentUIDLabel] != string(agent.UID) || cm.Labels[MaterialRevisionLabel] != rev ||
		cm.Labels[ToolMaterialLabel] != "true" || cm.Annotations[MaterialDigestAnnotation] != digest ||
		cm.Annotations["assayd.dev/intent-checksum"] != checksum || fmt.Sprintf("%x", sha256.Sum256(data)) != checksum {
		return nil, "", "", ReasonToolPolicyUnverifiable, "committed tool intent does not match its revision checksum or provenance"
	}
	bindings, err = decodeToolIntent(data)
	if err != nil {
		return nil, "", "", ReasonToolPolicyUnverifiable, "cannot decode committed tool intent"
	}
	return bindings, digest, materialName, "", ""
}

// reconcileTool is Hook B for one binding (toolPass calls it for each): runs right after ensureRunNamespace succeeds.
// It stages the route PREPARED (no backendRefs), writes the policy, and adds
// backendRefs ONLY when BOTH status tuples pass AND attestation is effective
// AND the Backend verifies AND no conflict blocks it.
//
// Design 30 A1.1: a tool-policy problem never changes Ready, Degraded, or A2A
// serving. A tool-only retry or error is handled independently by Reconcile.
func (r *AgentReconciler) reconcileTool(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string,
	runNS string, status *assaydv1alpha1.AgentStatus, conds *conditionSet) (needsRequeue bool, err error) {

	logger := log.FromContext(ctx).WithName("tool-policy")

	// If gateway is disabled, nothing to do.
	if !r.Gateway.Enabled {
		conds.unset(assaydv1alpha1.CondToolPolicyApplied)
		return false, nil
	}

	// Current spec decides whether tools are enabled, but not their intent.
	binding := toolBindingFor(agent.Spec.Tools, hostPrefix)

	// With no binding, keep Hook A's report until withdrawal is confirmed.
	if binding == nil {
		if toolRecord(status, hostPrefix) == nil {
			conds.unset(assaydv1alpha1.CondToolPolicyApplied)
		}
		return false, nil
	}

	// Hook A owns withdrawal and teardown of old-namespace objects. While
	// its coordinates remain, preserve both that record and its report.
	if tp := toolRecord(status, hostPrefix); tp != nil && tp.RouteNamespace != r.Gateway.Namespace {
		return true, nil
	}

	if binding.BackendRef == nil {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolBindingIncomplete,
			fmt.Sprintf("tool binding %q has no backendRef; native tool policy requires backendRef and allowedTools", binding.Name))
		return false, nil
	}

	if binding.RequiresApproval {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolBindingUnsupported,
			fmt.Sprintf("tool binding %q has requiresApproval: true, which is not supported yet", binding.Name))
		return false, nil
	}

	if len(binding.AllowedTools) == 0 {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolBindingIncomplete,
			fmt.Sprintf("tool binding %q has no allowedTools", binding.Name))
		return false, nil
	}

	committed, servingDigest, materialName, reason, message := r.committedToolIntent(ctx, agent, runNS)
	binding = toolBindingFor(committed, hostPrefix)
	if binding == nil {
		withdrawn, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, toolRecord(status, hostPrefix))
		if err != nil {
			return false, err
		}
		if committed != nil {
			reason, message = ReasonToolPolicyPending,
				"the serving revision does not have this binding, so its host serves nothing until a revision that has it is promoted"
			if !withdrawn {
				message = "the serving revision does not have this binding; waiting for the Gateway to report withdrawal of its tool publication"
			}
		}
		if reason == ReasonToolPolicyPending {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending, message)
		} else {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyUnverifiable, message)
		}
		return false, nil
	}

	// Check hostname length.
	hostname, tooLong := ToolHostnameTooLong(agent.Name, agent.Namespace, hostPrefix, r.Gateway.HostnameSuffix)
	if tooLong {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolHostnameTooLong,
			fmt.Sprintf("tool hostname %q exceeds 253 characters", hostname))
		return false, nil
	}

	// Check attestation.
	var token string
	if r.ToolAttestation != nil {
		outcome := r.ToolAttestation.CheckAuthority(ctx)
		switch outcome {
		case OutcomeEffective:
			token = r.ToolAttestation.Token()
		case OutcomeNotEffective:
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionNotEffective, "tool admission authority not effective")
			return false, nil
		case OutcomeLossPending:
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionNotEffective, "tool admission loss pending verification")
			return false, nil
		default:
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolAdmissionUnverifiable, "tool admission authority is unreadable or not configured")
			return false, nil
		}
	}

	// Verify the Backend.
	result := VerifyToolBackend(ctx, r.reader(), r.Gateway, binding.BackendRef.Name, token)
	if !result.Approved {
		if _, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, toolRecord(status, hostPrefix)); err != nil {
			return false, err
		}
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			result.Reason, result.Message)
		return false, nil
	}

	// Get the managed names.
	routeName := ToolBindingObjectName(agent.Name, agent.Namespace, hostPrefix)
	policyName := routeName
	agentUID := string(agent.UID)

	// Check for name collision (existing object with different Agent UID).
	// Design 30 A1.1: read failures set ToolPolicyApplied=False and let A2A continue.
	routeKey := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: routeName}
	existingRoute := &gatewayv1.HTTPRoute{}
	if err := r.reader().Get(ctx, routeKey, existingRoute); err == nil {
		if existingRoute.Labels[LabelAgentUID] != agentUID {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolNameCollision,
				fmt.Sprintf("tool route %s is held by a different Agent UID %s",
					routeName, existingRoute.Labels[LabelAgentUID]))
			return false, nil
		}
	} else if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("read tool route %s: %w", routeKey, err)
	}

	policyKey := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: policyName}
	existingPolicy := NewAgentgatewayPolicy()
	if err := r.reader().Get(ctx, policyKey, existingPolicy); err == nil {
		if existingPolicy.GetLabels()[LabelAgentUID] != agentUID {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolNameCollision,
				fmt.Sprintf("tool policy %s is held by a different Agent UID %s",
					policyName, existingPolicy.GetLabels()[LabelAgentUID]))
			return false, nil
		}
	} else if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return false, fmt.Errorf("read tool policy %s: %w", policyKey, err)
	}

	if !existingRoute.DeletionTimestamp.IsZero() || existingPolicy.GetDeletionTimestamp() != nil {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
			"waiting for deletion of the previous tool route or policy")
		return true, nil
	}

	// Design 32: who may call. Decided before the conflict checks, so that a
	// route published without the check is withdrawn even while they cannot run.
	caller, ok := r.resolveToolCaller(agent, runNS, binding, toolRecord(status, hostPrefix), existingPolicy)
	if !ok {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolCallerKeysUnavailable,
			"callerAuth is set and the operator has not read the cluster's token issuer and keys yet, "+
				"so this Agent has no tool route; if this lasts, the operator logs carry the error")
		// The key reader wakes this Agent when it reads them.
		_, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, toolRecord(status, hostPrefix))
		return false, err
	}

	// Check for conflicts (design 30's limiter override and narrowing detection).
	gw, err := r.getGateway(ctx)
	if err != nil {
		if !meta.IsNoMatchError(err) {
			return false, fmt.Errorf("read tool Gateway: %w", err)
		}
	}

	policies, policiesListed := r.listToolPolicies(ctx)
	routeLabels := map[string]string{
		LabelAgent:          agent.Name,
		LabelAgentNamespace: agent.Namespace,
		LabelAgentUID:       agentUID,
	}
	conflictResult := CheckToolConflicts(gw, r.Gateway, policies, policiesListed,
		policyName, agentUID, routeName, routeLabels)

	if conflictResult.Unverifiable {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyUnverifiable, "cannot verify tool policy conflicts")
		return true, nil
	}

	if conflictResult.HasOverride() {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyOverridden,
			fmt.Sprintf("foreign policy overrides tool rate limit: %v", conflictResult.OverridingPolicies))
		_, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, toolRecord(status, hostPrefix))
		return false, err
	}

	// Design 32: checked for an opted-in Agent only, so an Agent that never
	// asked for the check is not withdrawn on an upgrade.
	if caller.check != nil {
		overriding, tokenChecks := toolCallerConflicts(gw, r.Gateway, policies, policyName, agentUID, routeName, routeLabels)
		if len(overriding) > 0 {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolPolicyOverridden, callerOverrideMessage(overriding))
			_, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, toolRecord(status, hostPrefix))
			return false, err
		}
		if len(tokenChecks) > 0 {
			caller.report += fmt.Sprintf("; other policies check tokens on this route and may refuse it: %v", tokenChecks)
		}
	}

	if conflictResult.HasNarrowing() {
		// Report narrowing but don't withdraw (narrowing fails closed).
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyNarrowed,
			fmt.Sprintf("Gateway-level MCP authorization may narrow tool access: %v", conflictResult.NarrowingPolicies))
		// Continue to publish; narrowing doesn't block.
	}

	if conflictResult.ListenerSetsAdmitted != "" {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyUnverifiable,
			fmt.Sprintf("Gateway admits ListenerSets (%s), which is not supported", conflictResult.ListenerSetsAdmitted))
		return false, nil
	}

	// Do not replace a policy or its recorded Backend before withdrawal,
	// including on a same-revision repair or a same-name Backend replacement.
	keepPublished := r.matchesPublishedToolRoute(agent, toolIntentChecksum(committed), toolRecord(status, hostPrefix), existingRoute, existingPolicy, binding, caller.check, servingDigest)
	if previous := toolRecord(status, hostPrefix); previous != nil && previous.RouteNamespace == r.Gateway.Namespace {
		desiredPolicy := r.renderToolPolicy(agent, binding, caller.check, routeName)
		if previous.ServingDigest != servingDigest || previous.BackendUID != result.UID ||
			previous.BackendSpecChecksum != result.SpecChecksum || previous.IntentFormat != toolIntentFormatOf(committed) ||
			previous.PolicyUID != existingPolicy.GetUID() ||
			!reflect.DeepEqual(existingPolicy.Object["spec"], desiredPolicy.Object["spec"]) ||
			(routePublished(existingRoute) && !keepPublished) {
			withdrawn, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, previous)
			if err != nil {
				return false, err
			}
			if !withdrawn {
				conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
					"waiting for the Gateway to report withdrawal of the previous tool publication")
				return false, nil
			}
		}
	}

	// Keep an unchanged publication while the Gateway catches up to its new
	// generation. Re-preparing it on every pass would undo the backend write
	// before that generation could ever be credited.
	route := existingRoute
	routeCreated := false
	if !keepPublished {
		route, routeCreated, err = r.ensurePreparedToolRoute(ctx, agent, hostPrefix, existingRoute)
		if err != nil {
			return false, fmt.Errorf("ensure tool route: %w", err)
		}
	}

	// Create or update the policy.
	policy, policyCreated, err := r.ensureToolPolicy(ctx, agent, binding, caller.check, routeName, existingPolicy)
	if err != nil {
		return false, fmt.Errorf("ensure tool policy: %w", err)
	}

	// Persist coordinates and read them back BEFORE forwarding.
	policyChecksum, err := toolPolicySpecChecksum(r.renderToolPolicy(agent, binding, caller.check, routeName).Object["spec"])
	if err != nil {
		return false, fmt.Errorf("fingerprint intended tool policy: %w", err)
	}
	newTP := &assaydv1alpha1.ToolPolicyStatus{
		RouteNamespace:      r.Gateway.Namespace,
		RouteName:           route.Name,
		RouteUID:            route.UID,
		PolicyName:          policy.GetName(),
		PolicyUID:           policy.GetUID(),
		PolicySpecChecksum:  policyChecksum,
		BackendName:         binding.BackendRef.Name,
		BackendUID:          result.UID,
		BackendSpecChecksum: result.SpecChecksum,
		IntentFormat:        toolIntentFormatOf(committed),
		ServingDigest:       servingDigest,
		IntentChecksum:      toolIntentChecksum(committed),
		MaterialName:        materialName,
	}

	setToolRecord(status, hostPrefix, newTP)

	// Write status to persist coordinates.
	if err := r.writeStatus(ctx, agent, status); err != nil {
		return false, fmt.Errorf("persist tool policy coordinates: %w", err)
	}

	// Read back to verify.
	var readBack assaydv1alpha1.Agent
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(agent), &readBack); err != nil {
		return false, fmt.Errorf("read back Agent after persisting tool policy coordinates: %w", err)
	}

	if readBack.UID != agent.UID || readBack.Generation != agent.Generation {
		return false, nil
	}
	if !reflect.DeepEqual(toolRecord(&readBack.Status, hostPrefix), newTP) || readBack.Status.ToolIntentChecksums[servingDigest] != newTP.IntentChecksum {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolStatusNotKept,
			"the live Agent no longer has the expected publication coordinates and revision intent checksum; check the installed Agent CRD")
		return false, nil
	}

	// Check route status.
	if err := r.reader().Get(ctx, routeKey, route); err != nil {
		return false, fmt.Errorf("re-read tool route: %w", err)
	}
	routeResult := CheckToolRouteStatus(route, r.Gateway)

	// Check policy status.
	if err := r.reader().Get(ctx, policyKey, existingPolicy); err != nil {
		return false, fmt.Errorf("re-read tool policy: %w", err)
	}
	if route.UID != newTP.RouteUID || existingPolicy.GetUID() != newTP.PolicyUID {
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolNameCollision,
			"the live tool route or policy no longer has the recorded UID")
		return false, nil
	}
	policyResult := CheckToolPolicyStatus(existingPolicy, r.Gateway)

	// Report based on status.
	switch {
	case routeResult == ToolRouteNotAccepted:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolRouteNotAccepted, "tool route not accepted by Gateway")
		return false, nil

	case policyResult == ToolPolicyRejected:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyRejected, "tool policy rejected by Gateway")
		return false, nil

	case policyResult == ToolPolicyPartiallyValid:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyPartiallyValid, "tool policy only partially valid")
		return false, nil

	case policyResult == ToolPolicyNotAttached:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyNotAttached, "tool policy not attached")
		return false, nil

	case routeResult == ToolRoutePending || policyResult == ToolPolicyPending:
		conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
			ReasonToolPolicyPending, "tool route and policy pending convergence")
		return false, nil

	case routeResult == ToolRouteConverged && policyResult == ToolPolicyConverged:
		// Both converged; add backendRefs if not already present.
		if len(route.Spec.Rules) > 0 && len(route.Spec.Rules[0].BackendRefs) == 0 {
			published, err := r.publishToolForwarding(ctx, agent, newTP, binding, caller.check, token)
			if err != nil {
				return false, fmt.Errorf("add backendRefs to tool route: %w", err)
			}
			if !published {
				conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
					"publication prerequisites changed before the forwarding write; retrying")
				return false, nil
			}
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse, ReasonToolPolicyPending,
				"waiting for the Gateway to report on the published route generation")
			return false, nil
		}

		// Verify Backend is in the live route spec.
		hasBackend := false
		if len(route.Spec.Rules) > 0 {
			for _, ref := range route.Spec.Rules[0].BackendRefs {
				if string(ref.Name) == binding.BackendRef.Name {
					hasBackend = true
					break
				}
			}
		}

		if hasBackend {
			msg := fmt.Sprintf("tool policy applied for binding %q with backend %s; %s",
				binding.Name, binding.BackendRef.Name, caller.report)
			if conflictResult.HasNarrowing() {
				msg += fmt.Sprintf(" (narrowing policies may restrict access: %v)", conflictResult.NarrowingPolicies)
			}
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue,
				ReasonToolBindingComplete, msg)
		} else {
			conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
				ReasonToolPolicyPending, "backend not yet confirmed in live route spec")
		}
		return false, nil
	}

	// Log route/policy creation.
	if routeCreated {
		logger.Info("created tool route", "route", routeName)
	}
	if policyCreated {
		logger.Info("created tool policy", "policy", policyName)
	}

	conds.set(assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionFalse,
		ReasonToolPolicyPending, "tool route and policy staged")
	return false, nil
}

// matchesPublishedToolRoute keeps only the recorded route with unchanged intent
// and matching route and policy specs. An unrecorded backendRef is not credited.
func (r *AgentReconciler) matchesPublishedToolRoute(agent *assaydv1alpha1.Agent, checksum string, tp *assaydv1alpha1.ToolPolicyStatus, route *gatewayv1.HTTPRoute, policy *unstructured.Unstructured, binding *assaydv1alpha1.ToolBinding, check *ToolCallerCheck, digest string) bool {
	if tp == nil || route.UID == "" || policy.GetUID() == "" || !route.DeletionTimestamp.IsZero() || policy.GetDeletionTimestamp() != nil ||
		tp.RouteNamespace != route.Namespace || tp.RouteName != route.Name || tp.RouteUID != route.UID ||
		tp.PolicyName != policy.GetName() || tp.PolicyUID != policy.GetUID() || tp.ServingDigest != digest ||
		tp.BackendName != binding.BackendRef.Name || tp.IntentChecksum != checksum {
		return false
	}
	desiredRoute := renderToolBindingRoute(agent, binding.HostPrefix, r.Gateway, ToolRoutePublished, binding.BackendRef.Name)
	// The HTTPRoute CRD defaults an omitted backend weight to one.
	desiredRoute.Spec.Rules[0].BackendRefs[0].Weight = ptr(int32(1))
	desiredPolicy := r.renderToolPolicy(agent, binding, check, route.Name)
	return reflect.DeepEqual(route.Spec, desiredRoute.Spec) && reflect.DeepEqual(policy.Object["spec"], desiredPolicy.Object["spec"])
}

// ensurePreparedToolRoute creates or updates a backendless tool HTTPRoute.
func (r *AgentReconciler) ensurePreparedToolRoute(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string, checked *gatewayv1.HTTPRoute) (*gatewayv1.HTTPRoute, bool, error) {
	desired := renderToolBindingRoute(agent, hostPrefix, r.Gateway, ToolRoutePrepared, "")
	key := client.ObjectKeyFromObject(desired)
	if checked.UID == "" {
		if err := r.Create(ctx, desired); err != nil {
			return nil, false, fmt.Errorf("create tool route %s: %w", key, err)
		}
		return desired, true, nil
	}
	if reflect.DeepEqual(checked.Spec, desired.Spec) && reflect.DeepEqual(checked.Labels, desired.Labels) {
		return checked, false, nil
	}
	// Use only the live object whose owner and previous state were checked.
	// A replacement or concurrent edit must restart the decision.
	existing := checked.DeepCopy()
	existing.Spec = desired.Spec
	existing.Labels = desired.Labels
	if err := r.Update(ctx, existing); err != nil {
		return nil, false, fmt.Errorf("update tool route %s: %w", key, err)
	}
	return existing, false, nil
}

func (r *AgentReconciler) renderToolPolicy(agent *assaydv1alpha1.Agent, binding *assaydv1alpha1.ToolBinding, check *ToolCallerCheck, routeName string) *unstructured.Unstructured {
	var limit int32
	if binding.RateLimitPerMinute != nil {
		limit = *binding.RateLimitPerMinute
	}
	policy := RenderToolPolicy(agent.Name, agent.Namespace, string(agent.UID), r.Gateway, binding.AllowedTools, limit, routeName)
	policy.SetName(ToolBindingObjectName(agent.Name, agent.Namespace, binding.HostPrefix))
	if check != nil {
		AddToolCallerCheck(policy, *check)
	}
	return policy
}

// ensureToolPolicy creates or updates the tool AgentgatewayPolicy.
func (r *AgentReconciler) ensureToolPolicy(ctx context.Context, agent *assaydv1alpha1.Agent,
	binding *assaydv1alpha1.ToolBinding, check *ToolCallerCheck, routeName string, checked *unstructured.Unstructured) (*unstructured.Unstructured, bool, error) {
	desired := r.renderToolPolicy(agent, binding, check, routeName)
	key := client.ObjectKeyFromObject(desired)
	if checked.GetUID() == "" {
		if err := r.Create(ctx, desired); err != nil {
			return nil, false, fmt.Errorf("create tool policy %s: %w", key, err)
		}
		return desired, true, nil
	}
	if reflect.DeepEqual(checked.Object["spec"], desired.Object["spec"]) && reflect.DeepEqual(checked.GetLabels(), desired.GetLabels()) {
		return checked, false, nil
	}
	existing := checked.DeepCopy()
	existing.Object["spec"] = desired.Object["spec"]
	existing.SetLabels(desired.GetLabels())
	if err := r.Update(ctx, existing); err != nil {
		return nil, false, fmt.Errorf("update tool policy %s: %w", key, err)
	}
	return existing, false, nil
}

// getGateway reads the exact Gateway live. The manager's default cache
// would start a cluster-wide Gateway informer, outside the chart's RBAC.
func (r *AgentReconciler) getGateway(ctx context.Context) (*gatewayv1.Gateway, error) {
	gw := &gatewayv1.Gateway{}
	key := types.NamespacedName{Namespace: r.Gateway.Namespace, Name: r.Gateway.Name}
	if err := r.reader().Get(ctx, key, gw); err != nil {
		return nil, err
	}
	return gw, nil
}

// listToolPolicies lists all AgentgatewayPolicies in the Gateway namespace.
func (r *AgentReconciler) listToolPolicies(ctx context.Context) ([]unstructured.Unstructured, bool) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(AgentgatewayPolicyGVK)
	list.SetKind("AgentgatewayPolicyList")

	if err := r.reader().List(ctx, list, client.InNamespace(r.Gateway.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, true // CRD not installed, treat as empty
		}
		return nil, false
	}
	return list.Items, true
}

// revokeToolRoute is the teardown path for one binding's tool route. Design 30:
// "Route first; verify LIVE ABSENCE before deleting the policy. Distinguish
// absent CRD (skip) from failed read (retry). Cleanup runs independently of
// run-namespace existence and gateway enablement."
//
// It returns what it is still waiting for, and "" once neither object remains.
func (r *AgentReconciler) revokeToolRoute(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string) (string, error) {
	tp := toolRecord(&agent.Status, hostPrefix)
	if tp == nil || tp.RouteName == "" {
		return "", nil
	}

	logger := log.FromContext(ctx).WithName("tool-policy-teardown")

	// Delete the route first.
	routeKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.RouteName}
	route := &gatewayv1.HTTPRoute{}
	if err := r.reader().Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) {
			// Route already gone; delete the policy.
			return r.deleteToolPolicy(ctx, agent, hostPrefix, tp)
		}
		if meta.IsNoMatchError(err) {
			// CRD not installed; skip.
			logger.Info("HTTPRoute CRD not installed; skipping tool route teardown")
			return r.deleteToolPolicy(ctx, agent, hostPrefix, tp)
		}
		return "", fmt.Errorf("read tool route %s: %w", routeKey, err)
	}

	// Someone else's object must not hold this Agent, so it is left and announced.
	if !ownsToolRoute(agent, tp, route) {
		waiting, err := r.deleteToolPolicy(ctx, agent, hostPrefix, tp)
		if err == nil && waiting == "" {
			r.warnToolRouteLeft(ctx, agent, hostPrefix, routeKey)
		}
		return waiting, err
	}

	// Delete the route.
	if err := r.Delete(ctx, route, client.Preconditions{UID: &route.UID}); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("delete tool route %s: %w", routeKey, err)
	}

	// Verify live absence.
	if err := r.reader().Get(ctx, routeKey, route); err != nil {
		if apierrors.IsNotFound(err) {
			// Route is gone; delete the policy.
			return r.deleteToolPolicy(ctx, agent, hostPrefix, tp)
		}
		if meta.IsNoMatchError(err) {
			return r.deleteToolPolicy(ctx, agent, hostPrefix, tp)
		}
		return "", fmt.Errorf("verify tool route absence %s: %w", routeKey, err)
	}

	// Route still exists (finalizer held); report waiting.
	return heldBy("HTTPRoute", route), nil
}

// deleteToolPolicy deletes the tool policy after the route is gone.
func (r *AgentReconciler) deleteToolPolicy(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string,
	tp *assaydv1alpha1.ToolPolicyStatus) (string, error) {

	logger := log.FromContext(ctx).WithName("tool-policy-teardown")

	if tp.PolicyName == "" {
		// No policy to delete; clear status.
		return r.clearToolPolicyStatus(ctx, agent, hostPrefix)
	}

	policyKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.PolicyName}
	policy := NewAgentgatewayPolicy()
	if err := r.reader().Get(ctx, policyKey, policy); err != nil {
		if apierrors.IsNotFound(err) {
			// Policy already gone; clear status.
			return r.clearToolPolicyStatus(ctx, agent, hostPrefix)
		}
		if meta.IsNoMatchError(err) {
			// CRD not installed; skip.
			logger.Info("AgentgatewayPolicy CRD not installed; skipping policy teardown")
			return r.clearToolPolicyStatus(ctx, agent, hostPrefix)
		}
		return "", fmt.Errorf("read tool policy %s: %w", policyKey, err)
	}

	// Verify UID matches before deleting.
	if policy.GetUID() != tp.PolicyUID {
		logger.Info("policy UID mismatch; not ours, skipping delete",
			"expected", tp.PolicyUID, "found", policy.GetUID())
		return r.clearToolPolicyStatus(ctx, agent, hostPrefix)
	}

	// Delete the policy.
	if err := r.Delete(ctx, policy, client.Preconditions{UID: &tp.PolicyUID}); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("delete tool policy %s: %w", policyKey, err)
	}
	if err := r.reader().Get(ctx, policyKey, policy); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return r.clearToolPolicyStatus(ctx, agent, hostPrefix)
		}
		return "", fmt.Errorf("verify tool policy absence %s: %w", policyKey, err)
	}
	return heldBy("AgentgatewayPolicy", policy), nil
}

// cleanupToolPolicy deletes the tool policy if it exists and matches the UID.
// It does not write Agent status - that is the caller's responsibility.
// Returns "" when cleanup is complete, or a waiting message if held by a finalizer.
func (r *AgentReconciler) cleanupToolPolicy(ctx context.Context, tp *assaydv1alpha1.ToolPolicyStatus,
	logger logr.Logger) (string, error) {

	if tp.PolicyName == "" {
		return "", nil
	}

	policyKey := types.NamespacedName{Namespace: tp.RouteNamespace, Name: tp.PolicyName}
	policy := NewAgentgatewayPolicy()
	if err := r.reader().Get(ctx, policyKey, policy); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", fmt.Errorf("read tool policy %s: %w", policyKey, err)
	}

	// Verify UID matches before deleting.
	if policy.GetUID() != tp.PolicyUID {
		logger.Info("policy UID mismatch; not ours, skipping delete",
			"expected", tp.PolicyUID, "found", policy.GetUID())
		return "", nil
	}

	// Delete the policy.
	if err := r.Delete(ctx, policy, client.Preconditions{UID: &tp.PolicyUID}); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("delete tool policy %s: %w", policyKey, err)
	}

	// Verify absence.
	if err := r.reader().Get(ctx, policyKey, policy); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			logger.Info("tool policy deleted", "policy", policyKey)
			return "", nil
		}
		return "", fmt.Errorf("verify tool policy absence %s: %w", policyKey, err)
	}

	// Policy still exists (finalizer held); report waiting.
	return "waiting for old policy deletion", nil
}

// clearToolPolicyStatus clears one binding's publication record and returns "" to indicate done.
func (r *AgentReconciler) clearToolPolicyStatus(ctx context.Context, agent *assaydv1alpha1.Agent, hostPrefix string) (string, error) {
	if toolRecord(&agent.Status, hostPrefix) == nil {
		return "", nil
	}

	// Use a status patch to clear the field.
	status := agent.Status.DeepCopy()
	setToolRecord(status, hostPrefix, nil)
	agent.Status = *status
	if err := r.Status().Update(ctx, agent); err != nil {
		return "", fmt.Errorf("clear tool policy status: %w", err)
	}
	return "", nil
}
