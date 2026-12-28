// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/revision"
)

// Whose policy a tool host carries (design 39). A host that the serving
// revision uses carries the serving revision's policy, and one that it does not
// use carries the gated candidate's. The serving revision is the one that the
// live A2A route names, and status.activeRevision while no A2A route is
// published; neither the spec nor a pending rollout is evidence of routing.
// While the A2A route lags behind a promotion, a host that the active revision
// uses is not the candidate's either (amendment A1, decision 2).
//
// The Agent reconciler decides it to publish, and the eval controller decides
// it again, from its own live reads, to know which hosts a case must wait for.

// toolReads makes those reads through one live reader.
type toolReads struct {
	reader client.Reader
}

func (r *AgentReconciler) toolReads() toolReads { return toolReads{reader: r.reader()} }

// toolIntent is the tool policy that one revision recorded when it was minted.
type toolIntent struct {
	bindings             []assaydv1alpha1.ToolBinding
	digest, materialName string
}

// unreadIntent is why a revision's tool intent is not known.
type unreadIntent struct {
	message string
	// err is set when a read failed, so that the next one may answer. It is
	// nil when what was read proves that no verified intent exists.
	err error
}

func (u *unreadIntent) Error() string { return u.message }

// errAgentChanged is a pass that holds an older Agent than the live one. What
// it would decide is out of date, and says nothing of the recorded intent.
var errAgentChanged = errors.New("the Agent changed while its tool intent was read")

// intentOf reads the recorded intent of the revision with this digest, and
// verifies it against the live Agent's checksum and its own provenance. whose
// names the revision in a message.
func (t toolReads) intentOf(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, digest, whose string) (
	toolIntent, *unreadIntent) {
	var live assaydv1alpha1.Agent
	if err := t.reader.Get(ctx, client.ObjectKeyFromObject(agent), &live); err != nil {
		return toolIntent{}, &unreadIntent{err: err,
			message: fmt.Sprintf("cannot read the live Agent tool intent: %v", err)}
	}
	if live.UID != agent.UID || live.Generation != agent.Generation {
		return toolIntent{}, &unreadIntent{err: errAgentChanged, message: errAgentChanged.Error()}
	}
	checksum := live.Status.ToolIntentChecksums[digest]
	switch checksum {
	case "":
		return toolIntent{}, &unreadIntent{message: "no verified tool intent checksum for " + whose}
	case noTools:
		return toolIntent{}, nil
	}
	rev := digest[:revision.HashLength]
	name := ToolMaterialName(agent.Name, agent.Namespace, rev)
	var cm corev1.ConfigMap
	switch err := t.reader.Get(ctx, client.ObjectKey{Namespace: runNS, Name: name}, &cm); {
	case apierrors.IsNotFound(err):
		return toolIntent{}, &unreadIntent{message: "the recorded tool intent of " + whose + " is gone"}
	case err != nil:
		return toolIntent{}, &unreadIntent{err: err,
			message: fmt.Sprintf("cannot read the recorded tool intent of %s: %v", whose, err)}
	}
	data := []byte(cm.Data["intent.json"])
	if !cm.DeletionTimestamp.IsZero() || cm.Immutable == nil || !*cm.Immutable ||
		cm.Labels[MaterialAgentUIDLabel] != string(agent.UID) || cm.Labels[MaterialRevisionLabel] != rev ||
		cm.Labels[ToolMaterialLabel] != "true" || cm.Annotations[MaterialDigestAnnotation] != digest ||
		cm.Annotations["assayd.dev/intent-checksum"] != checksum || fmt.Sprintf("%x", sha256.Sum256(data)) != checksum {
		return toolIntent{}, &unreadIntent{
			message: "the recorded tool intent of " + whose + " does not match its checksum or provenance"}
	}
	bindings, err := decodeToolIntent(data)
	if err != nil {
		return toolIntent{}, &unreadIntent{message: "cannot decode the recorded tool intent of " + whose}
	}
	return toolIntent{bindings: bindings, digest: digest, materialName: name}, nil
}

// waitingForA2A is what ToolPolicyApplied says of a host whose serving revision
// may not be given it yet, and of a first revision's outside its gate.
const waitingForA2A = "waiting for a committed A2A serving route"

// servingTools is what is known of the serving revision's tools.
type servingTools struct {
	// first is true for an Agent's first revision: status names no active one,
	// and no object has the A2A route's name.
	first bool
	// intent is the serving revision's, unless first or unread is set.
	intent toolIntent
	unread *unreadIntent
	// unpublished is true while no A2A route is published, when the serving
	// revision keeps the tools that it has and is given no others.
	unpublished bool
	// active and activeUnread are status.activeRevision's, set only while the
	// A2A route names another revision.
	active       toolIntent
	activeUnread *unreadIntent
}

// has reports whether the serving revision uses the host. One whose intent is
// not known counts as using every host.
func (s servingTools) has(hostPrefix string) bool {
	return s.unread != nil || toolBindingFor(s.intent.bindings, hostPrefix) != nil
}

// uses reports whether the host is kept from a candidate: the serving revision
// uses it, or the active one does, which serves as soon as the A2A route is
// written.
func (s servingTools) uses(hostPrefix string) bool {
	return s.has(hostPrefix) || s.activeUnread != nil || toolBindingFor(s.active.bindings, hostPrefix) != nil
}

// failed is a read that got no answer, so that nothing is known on this pass.
func (s servingTools) failed() error {
	for _, unread := range []*unreadIntent{s.unread, s.activeUnread} {
		if unread != nil && unread.err != nil {
			return unread.err
		}
	}
	return nil
}

// serving identifies the serving revision and reads its tools.
func (t toolReads) serving(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	status *assaydv1alpha1.AgentStatus) servingTools {
	name, err := compiler.ServingRouteName(agent.Name)
	if err != nil {
		return servingTools{unread: &unreadIntent{message: err.Error()}}
	}
	route, err := readServingRoute(ctx, t.reader, agent, runNS, name)
	if err != nil {
		unread := &unreadIntent{message: err.Error(), err: err}
		// Another Agent's route at the name is an answer, not a failed read.
		var taken *routeCollisionError
		if errors.As(err, &taken) {
			unread.err = nil
		}
		return servingTools{unread: unread}
	}
	if route == nil || !route.DeletionTimestamp.IsZero() || !routePublished(route) {
		s := servingTools{unpublished: true}
		switch {
		case status.ActiveRevisionDigest != "":
			s.intent, s.unread = t.intentOf(ctx, agent, runNS, status.ActiveRevisionDigest, "the active revision")
		case route == nil:
			s.first = true
		default:
			// A route object beside an empty status.activeRevision means that the
			// status was lost, not that nothing serves. The first promotion writes
			// the route before the status, so the next pass can hold an Agent
			// from between the two.
			s.unread = &unreadIntent{message: "cannot identify the serving revision"}
			var live assaydv1alpha1.Agent
			if err := t.reader.Get(ctx, client.ObjectKeyFromObject(agent), &live); err == nil &&
				live.Status.ActiveRevisionDigest != "" {
				s.unread.err = errAgentChanged
			}
		}
		return s
	}
	digest := route.Annotations[RevisionDigestAnnotation]
	rev := route.Labels[LabelRevision]
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || len(route.Spec.Rules) != 1 ||
		len(route.Spec.Rules[0].BackendRefs) != 1 || rev != digest[:revision.HashLength] {
		return servingTools{unread: &unreadIntent{message: "cannot identify a single committed A2A revision"}}
	}
	ref := route.Spec.Rules[0].BackendRefs[0]
	if string(ref.Name) != WorkloadName(agent.Name, rev) || (ref.Group != nil && *ref.Group != "") ||
		(ref.Kind != nil && *ref.Kind != "Service") || (ref.Namespace != nil && string(*ref.Namespace) != runNS) {
		return servingTools{unread: &unreadIntent{message: "A2A route backend does not match its recorded revision"}}
	}
	var s servingTools
	s.intent, s.unread = t.intentOf(ctx, agent, runNS, digest, "the committed A2A revision")
	if active := status.ActiveRevisionDigest; active != "" && active != digest {
		s.active, s.activeUnread = t.intentOf(ctx, agent, runNS, active, "the active revision")
	}
	return s
}

// toolHostPolicy is whose policy one tool host carries.
type toolHostPolicy struct {
	// intent holds the revision's whole intent. It has the host's binding, or
	// is empty when the host carries nothing, which reason and message explain.
	intent          toolIntent
	reason, message string
	// candidate is true when intent is the gated candidate's.
	candidate bool
	// absent is true when a revision serves, it does not have the binding, and
	// no gated candidate has it either.
	absent bool
	// stale is true when the Agent has changed since the pass read it, so that
	// the host is left as it is for the next pass to decide.
	stale bool
}

// unverifiable is a host that carries nothing because an intent is not known.
func unverifiable(why *unreadIntent) toolHostPolicy {
	return toolHostPolicy{reason: ReasonToolPolicyUnverifiable, message: why.message,
		stale: errors.Is(why.err, errAgentChanged)}
}

// hostPolicy decides whose policy a host carries. gated is whether the pass
// enforces the Agent's gate: without it there are no evals to give a candidate
// its tools for, and it gets them at its promotion.
func (t toolReads) hostPolicy(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	status *assaydv1alpha1.AgentStatus, hostPrefix string, gated bool) toolHostPolicy {
	s := t.serving(ctx, agent, runNS, status)
	if s.has(hostPrefix) {
		tp := toolRecord(status, hostPrefix)
		switch {
		case s.unread != nil && errors.Is(s.unread.err, errAgentChanged):
			return unverifiable(s.unread)
		case s.unpublished && (tp == nil || tp.ServingDigest != status.ActiveRevisionDigest):
			// Only what the active revision already has is kept (design 39 §2).
			return toolHostPolicy{reason: ReasonToolPolicyPending, message: waitingForA2A}
		case s.unread != nil:
			return unverifiable(s.unread)
		}
		return toolHostPolicy{intent: s.intent}
	}
	nobody := toolHostPolicy{absent: true, reason: ReasonToolPolicyPending, message: "the serving revision does " +
		"not have this binding, so its host serves nothing until one that has it serves"}
	if s.first {
		nobody.absent, nobody.message = false, waitingForA2A
	}
	switch {
	case s.activeUnread != nil:
		return unverifiable(s.activeUnread)
	case !gated || !candidatePending(status) || s.uses(hostPrefix):
		return nobody
	}
	candidate, unread := t.intentOf(ctx, agent, runNS, status.CandidateRevisionDigest,
		"candidate revision "+status.CandidateRevision)
	switch {
	case unread != nil:
		return unverifiable(unread)
	case toolBindingFor(candidate.bindings, hostPrefix) == nil:
		// The spec has moved on from the recorded candidate.
		return nobody
	}
	return toolHostPolicy{intent: candidate, candidate: true}
}

// withdrawSuperseded runs on a pass that promotes, before the A2A route names
// the new revision: the route of a host that carries another candidate's policy
// is written first to forward nothing. It does not wait for the Gateway to
// report that. The hosts were decided for the candidate that the pass began
// with, and a pin or a restored spec can promote another revision on the same
// pass, which would then serve with a list it never passed with. The next pass
// gives the host to the revision that serves.
//
// A route that cannot be withdrawn holds the promotion. The pass then ends
// without the status it had worked out, so ToolPolicyApplied is written alone.
func (r *AgentReconciler) withdrawSuperseded(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus) error {
	if status.ActiveRevisionDigest == agent.Status.ActiveRevisionDigest {
		return nil
	}
	for _, hostPrefix := range toolRecordPrefixes(status) {
		tp := toolRecord(status, hostPrefix)
		if tp.ServingDigest == status.ActiveRevisionDigest || tp.ServingDigest == agent.Status.ActiveRevisionDigest {
			continue
		}
		// A route that is not the operator's any more forwards nothing for it.
		var replaced *toolRouteReplacedError
		if _, err := r.holdToolPolicyUntilWithdrawn(ctx, agent, tp); err != nil && !errors.As(err, &replaced) {
			held := agent.Status.DeepCopy()
			meta.SetStatusCondition(&held.Conditions, metav1.Condition{
				Type: string(assaydv1alpha1.CondToolPolicyApplied), Status: metav1.ConditionFalse,
				Reason: ReasonToolPolicyUnverifiable, ObservedGeneration: agent.Generation,
				Message: fmt.Sprintf("revision %s is not promoted yet: %s still carries another candidate's "+
					"policy, and its route %s/%s could not be withdrawn (%s). It is tried again until it can be",
					status.ActiveRevision, toolHostName(hostPrefix), tp.RouteNamespace, tp.RouteName, readErrorClass(err)),
			})
			return errors.Join(err, r.writeStatus(ctx, agent, held))
		}
	}
	return nil
}

// toolHostName names a host in a message, by what the binding's writer set.
func toolHostName(hostPrefix string) string {
	if hostPrefix == "" {
		return "the tool host without a hostPrefix"
	}
	return "the tool host with hostPrefix " + hostPrefix
}
