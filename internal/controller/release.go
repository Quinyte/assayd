// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/revision"
)

// releasePin is a resolved rollback request: which retained revision the user
// asked to serve, and the workload that proves it is still there.
type releasePin struct {
	// Digest is the full SHA-256 the user pinned. Never the 40-bit name.
	Digest string
	// Revision is that revision's 40-bit name, read off the retained workload
	// rather than recomputed — under source drift, recomputing is precisely the
	// operation that would produce a different answer.
	Revision string
	// podSpec is the retained Deployment's. It says which copies the pinned
	// revision reads, which the current spec may no longer (design 38).
	podSpec corev1.PodSpec
}

// unresolvablePinError is terminal for this reconcile and reaches the object as
// a condition. A pin that cannot be resolved must NOT fall through to the
// ordinary desired spec: the user asked to serve R1 and silently serving R2
// instead is the opposite of a rollback, at the moment someone is most likely
// to be recovering from an incident.
//
// condReason is Degraded's reason when it is not ReleasePinUnresolvable: the
// pass rule's PinnedRevisionNotEligible (pinrule.go) and the Secret rule's
// PinnedSecretChanged (design 38).
type unresolvablePinError struct {
	digest     string
	reason     string
	condReason string
}

// ReasonReleasePinUnresolvable is Degraded's reason for a pin that names no
// retained revision, or one whose material cannot be checked.
const ReasonReleasePinUnresolvable = "ReleasePinUnresolvable"

// conditionReason is the reason the refusal takes on Degraded and Progressing.
func (e *unresolvablePinError) conditionReason() string {
	if e.condReason != "" {
		return e.condReason
	}
	return ReasonReleasePinUnresolvable
}

func (e *unresolvablePinError) Error() string {
	return fmt.Sprintf("spec.release.targetRevisionDigest %s cannot be served: %s. Nothing is "+
		"rolled back and the current release is untouched. Clear the field to resume the "+
		"ordinary desired spec.", e.digest, e.reason)
}

// resolveReleasePin answers "which revision does this Agent serve" when the
// user has pinned one.
//
// **It resolves against what is retained, never against current spec.** That is
// the whole reason the field exists. Design 02 promised instant rollback and
// retention delivers the material — but reapplying the old YAML does not reach
// it, because env-source CONTENT is part of the revision identity: once a
// referenced ConfigMap has drifted, the same spec computes a NEW digest and
// mints a new revision instead of returning to the evaluated one. So the pin
// names a digest and the operator goes looking for it among the revisions that
// still exist, which is a selection and not a computation.
//
// The retained workload is the evidence. It carries the full digest under
// assayd.dev/revision-digest and its name embeds the revision, and both are
// checked: the annotation because the 40-bit name is forgeable by a chosen
// collision (A57), the name shape because ownedWorkloads is the authority on
// what this operator created for this Agent.
//
// **It selects and does not judge.** The pin step (phaseReleasePin) then checks
// that the revision's copies are intact, that no Secret value it reads has
// changed since (pinnedSecrets), and, on a gated Agent, that the revision has
// a recorded pass (pinRule). Those are design 38's answer to what ADR-0031
// Amendment 1 asked of a rollback.
func (r *AgentReconciler) resolveReleasePin(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) (*releasePin, error) {
	if agent.Spec.Release == nil || agent.Spec.Release.TargetRevisionDigest == "" {
		return nil, nil
	}
	want := agent.Spec.Release.TargetRevisionDigest

	owned, err := r.ownedWorkloads(ctx, agent, runNS)
	if err != nil {
		return nil, err
	}
	for i := range owned {
		d := owned[i].Annotations[RevisionDigestAnnotation]
		if d == "" || d != want {
			continue
		}
		rev := owned[i].Labels[LabelRevision]
		if rev == "" {
			continue
		}
		// The name is derived, not trusted: ownedWorkloads already required
		// `<agent>-<revision>` and the Agent's UID, so reaching here means this
		// operator created this object for this Agent at this revision.
		return &releasePin{Digest: want, Revision: rev, podSpec: owned[i].Spec.Template.Spec}, nil
	}
	return nil, &unresolvablePinError{
		digest: want,
		reason: "no retained revision of this Agent carries that digest. It may have left the " +
			"retained set and been collected, or it may never have existed — a digest is a full " +
			"SHA-256 and is not guessable, so a typo reads the same as a collected revision here",
	}
}

// finishRefusedPin puts the refusal on the object, and finishes the pass for
// the revision that serves, as candidateMaterialHold does for a candidate
// whose material fails (design 38 §2, #161). A refused pin used to return
// before Ready was derived and before the gateway step, so the Agent kept the
// Ready of an earlier fault and a missing -auth policy was not written again.
//
// The refusal is Degraded and never by itself Ready=False: the message says
// the current release is untouched and it is, so setting the canonical
// condition False would page the on-call for a typo in a 64-character digest
// while the agent serves normally (A13).
//
// The candidate is left as recorded, nothing is collected, and neither the
// Deployment nor the Service of the active revision is repaired: a fault there
// is reported (reportActiveRevision). Every refusal requeues within
// CardDriftInterval, because nothing watches suites, Secrets or copies.
//
// It is the one writer of the sentence that names a pinned-rollback hold
// (design 16 A26.3): on a pass that enforces the gate, with a candidate
// pending in the pass's own status, the message also says the recorded
// candidate is held exactly when pinnedRollbackHolds does, against
// specDigest, the digest the current spec mints as this pass computed it. It
// reads nothing: every pass that reaches a pin refusal has computed specDigest.
func (r *AgentReconciler) finishRefusedPin(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, runNS string, e *unresolvablePinError,
	gating gateMode, specDigest string) (ctrl.Result, error) {
	reason := e.conditionReason()
	msg := withHoldSentence(e.Error(), pinHoldSentence(agent, status, gating, specDigest))

	status.Phase = assaydv1alpha1.PhaseDegraded
	conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionFalse, reason,
		"no revision is rolling out: spec.release.targetRevisionDigest is refused, and Degraded says why")
	if status.ActiveRevision == "" {
		conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, reason, "no revision is serving, and "+msg)
	} else if err := r.reportActiveRevision(ctx, agent, runNS, status, conds); err != nil {
		return ctrl.Result{}, err
	}

	gw, rerr := r.convergeGateway(ctx, agent, status, conds, runNS, desiredAuth(agent, runNS))
	// The gateway step may leave the phase Pending, for an Agent whose first
	// route is still coming up. It gives Degraded no cause then.
	if d, ok := conds.get(assaydv1alpha1.CondDegraded); ok && d.Status == metav1.ConditionTrue {
		// Another fault leads, and the refusal is kept beside it.
		d.Message += " | " + reason + ": " + msg
		conds.carry(d)
	} else {
		conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reason, msg)
	}

	status.Conditions = conds.merge(agent.Status.Conditions)
	status.ObservedGeneration = agent.Generation
	if err := r.writeStatus(ctx, agent, status); err != nil {
		return ctrl.Result{}, err
	}
	if rerr != nil {
		return ctrl.Result{}, rerr
	}
	return ctrl.Result{RequeueAfter: earliest(CardDriftInterval, gw.requeue)}, nil
}

// reportActiveRevision derives Ready for the active revision while a pin is
// refused, and Degraded when that revision is at fault. Unlike
// activeRevisionUnaddressable it covers a Service that is missing, and an
// active revision the current spec mints: no other step of this pass looks at
// either (design 38 §2).
func (r *AgentReconciler) reportActiveRevision(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS string, status *assaydv1alpha1.AgentStatus, conds *conditionSet) error {
	active := status.ActiveRevision
	available, err := r.workloadAvailable(ctx, agent, runNS, active, status.ActiveRevisionDigest)
	if err != nil {
		return err
	}
	if !available {
		activeRevisionAtFault(conds, "WorkloadUnavailable",
			fmt.Sprintf("revision %s is the active revision but has no available replicas", active)+
				r.startCause(ctx, agent, runNS, active))
		return nil
	}

	name := WorkloadName(agent.Name, active)
	what := ""
	var svc corev1.Service
	switch err := r.reader().Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, &svc); {
	case apierrors.IsNotFound(err):
		what = "does not exist"
	case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
		activeRevisionAtFault(conds, CondReasonServiceUnreadable, (&serviceReadError{ns: runNS, name: name, cause: err}).Error())
		return nil
	case err != nil:
		return fmt.Errorf("read the active revision's Service %s/%s: %w", runNS, name, err)
	case svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone:
		what = fmt.Sprintf("has no ClusterIP (spec.clusterIP %q)", svc.Spec.ClusterIP)
	}
	if what != "" {
		activeRevisionAtFault(conds, CondReasonActiveServiceUnaddressable, fmt.Sprintf("the ACTIVE revision %s remains selected, "+
			"and its Service %s/%s %s, so nothing that addresses the revision by its Service reaches it. "+
			"Nothing repairs it while spec.release.targetRevisionDigest is refused. To recover: clear the "+
			"pin; if the current spec does not mint revision %s, also restore the inputs that produced it, "+
			"or let a new revision promote.", active, runNS, name, what, active))
		return nil
	}
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available",
		fmt.Sprintf("active revision %s remains selected and has available replicas", active)+
			r.partCause(ctx, agent, runNS, active))
	return nil
}

func activeRevisionAtFault(conds *conditionSet, reason, msg string) {
	conds.set(assaydv1alpha1.CondReady, metav1.ConditionFalse, reason, msg)
	conds.set(assaydv1alpha1.CondDegraded, metav1.ConditionTrue, reason, msg)
}

// ReasonPinRefusalNotReasserted is what a stored Progressing that names a pin
// refusal becomes on the first pass that refuses none, wherever it ends.
const ReasonPinRefusalNotReasserted = "PinRefusalNotReasserted"

// seedRefusedPinProgressing withdraws a stored refusal's reason from
// Progressing, which is sticky: a pass that stops before the rollout step
// would otherwise keep naming a pin that may be gone. A pass that refuses the
// pin again, or reaches the rollout step, overrides it (design 38 §2).
func seedRefusedPinProgressing(agent *assaydv1alpha1.Agent, conds *conditionSet) {
	c := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondProgressing))
	if c == nil || (c.Reason != ReasonReleasePinUnresolvable && c.Reason != ReasonPinnedRevisionNotEligible &&
		c.Reason != ReasonPinnedSecretChanged) {
		return
	}
	conds.set(assaydv1alpha1.CondProgressing, metav1.ConditionFalse, ReasonPinRefusalNotReasserted,
		"an earlier pass refused spec.release.targetRevisionDigest, and this pass did not judge it: the pin "+
			"may have been cleared, or the pass may have stopped earlier for another reason")
}

// withHoldSentence appends the held sentence to a refusal's message with one
// separator: a full stop where the message does not already end in one, then
// a space. With no sentence the message is unchanged.
func withHoldSentence(msg, held string) string {
	if held == "" {
		return msg
	}
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg + " " + held
}

// pinHoldSentence is the sentence a pin refusal's Degraded message carries
// while the recorded candidate is held beside the pin, or "" (design 16
// A26.3). It holds exactly when the gate is enforced — only then does the eval
// controller run —, a candidate is pending in status, and pinnedRollbackHolds
// holds for the pin, that candidate and specDigest.
func pinHoldSentence(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus, gating gateMode,
	specDigest string) string {
	if gating != gateEnforced || !candidatePending(status) || agent.Spec.Release == nil ||
		!pinnedRollbackHolds(agent.Spec.Release.TargetRevisionDigest, status.CandidateRevisionDigest,
			specDigest, true) {
		return ""
	}
	return fmt.Sprintf("As of this pass, the recorded candidate, revision %s (digest %s), which the "+
		"current spec does not mint, is held: the eval controller sends it no case until a change to "+
		"the spec or its env sources ends the hold, and none after that while its pair has a final "+
		"verdict or is in failed[]; clearing the pin supersedes it, unless the next pass stops first on "+
		"a missing env source, an unavailable run namespace or a revision-name collision, each of which "+
		"leaves it recorded.", status.CandidateRevision, status.CandidateRevisionDigest)
}

// verifyRetainedMaterial checks that a PINNED revision's immutable copies are
// still there and are the ones it was minted with. It returns no names, and
// that is the point: since the BLOCKER fix, a pinned revision's workload is not
// re-rendered at all, so there is nothing to point at a copy — the Deployment
// already references them. What remains is a REFUSAL: a revision whose material
// has been collected, or whose spec has since changed shape, cannot be served,
// and saying so beats serving something adjacent to what was asked for.
//
// This is the operation that makes a rollback a rollback. ensureRevisionMaterial
// takes buffers resolved from the CURRENT objects and writes them; run against a
// pinned revision after the source has drifted, it tries to write the drifted
// bytes into an immutable copy that holds the evaluated ones and the copy
// correctly refuses — RevisionMaterialUnavailable/MaterialInvalid. That refusal
// is right and the call was wrong. The retained copies are already there, named
// deterministically, and the pin should point the workload at them.
//
// **The shape must still match, and where it does not this refuses.** The names
// are MaterialName(agent, rev, i) over the CURRENT spec's source list, so index
// i means "the i-th source of the spec as it is now". Rolling back to a revision
// whose spec declared different sources would mis-map them. Each copy records
// which source it came from, so that is checkable rather than assumed: if copy i
// does not name the ref the current spec has at i, the pin is refused. The
// record that would answer this properly is status.revisions[], which is not on
// the CRD (§5) — so this checks what it can and refuses what it cannot.
func (r *AgentReconciler) verifyRetainedMaterial(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS, rev, revDigest string) error {
	for i, ref := range revision.EnvSources(agent.Spec) {
		name := MaterialName(agent.Name, rev, i)
		var obj client.Object
		if ref.Kind == "Secret" {
			obj = &corev1.Secret{}
		} else {
			obj = &corev1.ConfigMap{}
		}
		err := r.Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, obj)
		if apierrors.IsNotFound(err) {
			return &unresolvablePinError{digest: revDigest, reason: fmt.Sprintf(
				"it has no immutable copy %q of %s, which the current spec reads. Either the copy was "+
					"collected, or the pinned revision never read that object: a pin is refused while the "+
					"spec's env sources differ from the pinned revision's. Clear the pin and revert the "+
					"spec", name, ref)}
		}
		if err != nil {
			return &unresolvablePinError{digest: revDigest, reason: fmt.Sprintf(
				"its immutable copy %q of %s is unreadable (%v). A revision whose "+
					"material has been collected cannot be served: the bytes it was evaluated "+
					"with no longer exist and reading the user's object instead would serve "+
					"content that revision never saw", name, ref, err)}
		}
		if got := obj.GetAnnotations()[MaterialSourceAnnotation]; got != ref.Kind+"."+ref.Name {
			return &unresolvablePinError{digest: revDigest, reason: fmt.Sprintf(
				"its immutable copy %q was made from %q but this spec's source at that position "+
					"is %q. The pinned revision declared a different set of sources, and nothing "+
					"records which copy belongs to which — status.revisions[] is not on the CRD. "+
					"Refusing rather than mapping them by position", name, got, ref.Kind+"."+ref.Name)}
		}
	}
	return nil
}

// ReasonPinnedSecretChanged is Degraded's reason for a pin to a revision that
// reads a Secret value which is no longer the live one.
const ReasonPinnedSecretChanged = "PinnedSecretChanged"

// retainedReads is what one retained Pod spec reads through env and envFrom,
// by the name of the object it reads. A Secret's keys map to nil when envFrom
// reads all of them.
type retainedReads struct {
	secrets    map[string][]string
	configMaps []string
}

func readsOf(spec corev1.PodSpec) retainedReads {
	out := retainedReads{secrets: map[string][]string{}}
	whole := map[string]bool{}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				continue
			}
			if s := e.ValueFrom.SecretKeyRef; s != nil {
				out.secrets[s.Name] = append(out.secrets[s.Name], s.Key)
			}
			if m := e.ValueFrom.ConfigMapKeyRef; m != nil {
				out.configMaps = append(out.configMaps, m.Name)
			}
		}
		for _, f := range c.EnvFrom {
			if f.SecretRef != nil {
				whole[f.SecretRef.Name] = true
			}
			if f.ConfigMapRef != nil {
				out.configMaps = append(out.configMaps, f.ConfigMapRef.Name)
			}
		}
	}
	for name := range whole {
		out.secrets[name] = nil
	}
	slices.Sort(out.configMaps)
	out.configMaps = slices.Compact(out.configMaps)
	return out
}

// pinnedCopies reads every copy the pinned revision's Pods read, by the
// retained Deployment and not by the current spec, which may no longer name the
// object a copy was made from (verifyRetainedMaterial walks the spec). A copy
// that cannot be read refuses the pin: the Pods could not start again. It
// returns the Secret copies by name.
//
// No message here carries a read error's text, which could hold a value.
func pinnedCopies(ctx context.Context, from client.Reader, runNS string, pin *releasePin,
	reads retainedReads) (map[string]*corev1.Secret, *unresolvablePinError) {
	lost := func(kind, name string, err error) *unresolvablePinError {
		return &unresolvablePinError{digest: pin.Digest, reason: fmt.Sprintf(
			"its immutable copy %q of a %s cannot be read (%s). Its Pods read that copy and nothing "+
				"else, so without it the revision cannot be served",
			name, kind, readErrorClass(err))}
	}
	for _, name := range reads.configMaps {
		var cp corev1.ConfigMap
		if err := from.Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, &cp); err != nil {
			return nil, lost("ConfigMap", name, err)
		}
	}
	secrets := map[string]*corev1.Secret{}
	for _, name := range slices.Sorted(maps.Keys(reads.secrets)) {
		cp := &corev1.Secret{}
		if err := from.Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, cp); err != nil {
			return nil, lost("Secret", name, err)
		}
		secrets[name] = cp
	}
	return secrets, nil
}

// pinnedSecrets is design 38's Secret rule, on every Agent. A revision reads
// its own copy of each Secret, made when it was minted, so a rollback brings
// back the value of that day: a leaked key that was rotated since, or one that
// no longer works. A pin is refused when a value the revision reads is not the
// live one.
//
// The live Secret and the copies are read uncached, so a rotation made just
// before the pin is seen. Keys the revision does not read may change, and
// ConfigMaps are not compared.
//
// No message or log line here carries a key or a value, or a read error's
// text, which could.
func (r *AgentReconciler) pinnedSecrets(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS string, pin *releasePin) *unresolvablePinError {
	reads := readsOf(pin.podSpec)
	copies, refused := pinnedCopies(ctx, r.reader(), runNS, pin, reads)
	if refused != nil {
		return refused
	}
	for _, name := range slices.Sorted(maps.Keys(copies)) {
		cp, live := copies[name], corev1.Secret{}
		source, ok := strings.CutPrefix(cp.Annotations[MaterialSourceAnnotation], "Secret.")
		if !ok {
			return &unresolvablePinError{digest: pin.Digest, reason: fmt.Sprintf(
				"its copy %q does not record which Secret it was made from (annotation %s), so it cannot "+
					"be compared with the Secret in use now", name, MaterialSourceAnnotation)}
		}
		changed := func(what string) *unresolvablePinError {
			return &unresolvablePinError{digest: pin.Digest, condReason: ReasonPinnedSecretChanged,
				reason: fmt.Sprintf("it reads Secret %q, and %s. A rollback would serve with the old value, "+
					"which may have been replaced because it leaked, so it is refused on every Agent "+
					"(design 38). To recover, clear the pin and revert the spec, which mints a revision "+
					"with today's Secret; or put the old value back if it is still good. If the spec then "+
					"mints the pinned revision itself, a gated Agent needs the pin cleared too", source, what)}
		}
		if err := r.reader().Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: source}, &live); err != nil {
			if apierrors.IsNotFound(err) {
				return changed("that Secret no longer exists")
			}
			return &unresolvablePinError{digest: pin.Digest, reason: fmt.Sprintf(
				"it reads Secret %q, which cannot be read now (%s), so whether its value has changed since "+
					"is not known", source, readErrorClass(err))}
		}
		keys := reads.secrets[name]
		for key, was := range cp.Data {
			if keys != nil && !slices.Contains(keys, key) {
				continue
			}
			if now, ok := live.Data[key]; !ok || !bytes.Equal(now, was) {
				return changed("a value it reads there has changed or is gone since this revision was made")
			}
		}
	}
	return nil
}
