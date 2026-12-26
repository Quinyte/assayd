// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalsuite"
)

// The pin rule's two reasons (design 16 §1.1, Q5 (a)).
const (
	// ReasonPinnedRollback is GatesBypassed's reason for a pin the rule
	// admits on a gated Agent: the pinned revision is promoted, not
	// evaluated again.
	ReasonPinnedRollback = "PinnedRollback"
	// ReasonPinnedRevisionNotEligible is Degraded's reason for a pin the rule
	// refuses, through the unresolvable-pin path: nothing is rolled back.
	ReasonPinnedRevisionNotEligible = "PinnedRevisionNotEligible"
)

// pinIneligible is the pass rule of design 38, which stands on design 16 Q5
// (a), for a pin that resolved on an Agent whose gate is declared and whose
// EvalSuite CRD is installed. It says why
// the pinned digest may not be served, or "" when it may. It is derived from
// the spec and status on every pass and reads no stored judgement and no
// condition, so nothing can be lost or forged between passes.
//
//   - A pin to the revision serving has nothing to admit or refuse.
//   - The current candidate is the revision the gate is evaluating, which is
//     the one the current spec mints: specDigest, computed each pass from the
//     spec and the content of its env sources, as the rollout step computes
//     it. So a revision the current spec mints again after it served is
//     refused, however many writes brought the spec back to it (Q5 (a)'s
//     stated residue); and a pinned revision the rollout recorded in
//     status.candidateRevisionDigest while it comes up is not its own
//     candidate, because the spec mints another.
//   - A digest in status.eval.failed[] paired with the current suite digest is
//     refused. With no current suite digest — the suite does not exist or
//     cannot be read, suiteDigest is "" — only the candidate refusal applies,
//     and a digest in failed[] is admitted: refusing would let a deleted or
//     unreadable suite block every rollback during an incident, which is when
//     one is needed (Q5 (a), A6). Only failed[] is read, never the current
//     verdict: the eval controller writes a Failed verdict and its failed[]
//     entry in one patch, and a verdict's pair can leave failed[] only after
//     ten later failures, each of which replaces the verdict first. An Agent
//     CRD that prunes status.eval (EvalRecordNotKept) keeps no failed[], so
//     there a pin is never refused on it.
//   - Any other digest needs a recorded pass, in status.eval's pair or in
//     status.eval.passed[]. A pass against any suite counts, also when no
//     suite can be read: a suite edit must not take every rollback away. So a
//     revision that served before the gate was added, one whose run never
//     finished, and any revision under a CRD that prunes status.eval are
//     refused, because nothing says they passed.
//
// A pin admitted and not yet serving is judged again on each pass, so a suite
// edited to one it failed refuses it before it serves. Because specDigest
// follows the env sources' content, an edit to a referenced ConfigMap or
// Secret, with no write to the Agent, mints a new candidate and lifts a
// "current candidate" refusal of the old one, which then needs a pass.
func pinIneligible(pinDigest, specDigest string, status *assaydv1alpha1.AgentStatus,
	suiteName, suiteDigest string) string {
	if pinDigest == status.ActiveRevisionDigest {
		return ""
	}
	if pinDigest == specDigest {
		return fmt.Sprintf("it is the current candidate: the revision the current spec mints, which "+
			"the gate on EvalSuite %q evaluates before it serves. On a gated Agent a pin does not promote "+
			"the revision the gate is evaluating (design 16 Q5 (a)). While this pin stands the release, "+
			"its recorded candidate included, is left as it was. Clear the pin and let the gate decide; or, to "+
			"serve it without a verdict, leave the pin in place and remove spec.gates (design 16 Q9)", suiteName)
	}
	if suiteDigest != "" && status.Eval != nil && pairFailed(status.Eval.Failed, pinDigest, suiteDigest) {
		return fmt.Sprintf("status.eval.failed[] records it as failed against EvalSuite %q at digest "+
			"%s, which is the suite in force, and on a gated Agent a pin does not serve a revision that "+
			"fails the suite its owner declared (design 16 Q5 (a)). Pin another retained "+
			"revision that has passed; or leave the pin in place and remove spec.gates, which serves it "+
			"without a gate (design 16 Q9)", suiteName, suiteDigest)
	}
	if _, ok := recordedPass(status.Eval, pinDigest); !ok {
		return fmt.Sprintf("no Passed verdict is recorded for it, in status.eval's pair or in "+
			"status.eval.passed[], and on a gated Agent a pin serves only a revision that has passed (design "+
			"38). To recover, clear the pin and revert the spec, so that the gate on EvalSuite %q evaluates "+
			"the result; or leave the pin in place and remove spec.gates, which serves it without a gate and "+
			"is recorded (design 16 Q9)", suiteName)
	}
	return ""
}

// pinRule applies pinIneligible to a resolved pin that does not name the
// revision serving; the pin step does not call it for one. It reads the suite to learn the current suite digest, and returns
// the refusal as an unresolvablePinError, which takes the existing
// unresolvable-pin path, or why the pin was admitted, for GatesBypassed's
// message.
func (r *AgentReconciler) pinRule(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, pin *releasePin, specDigest string) (*unresolvablePinError, string) {
	suiteName := agent.Spec.Gates[0].EvalSuiteRef
	// Any failure to learn the digest — NotFound, another read error, or a
	// suite that cannot be digested — leaves no current suite digest, which
	// Q5 (a) treats alike.
	// The reason names the failure's class, not its text, which can differ
	// from pass to pass while the class stands; the text is logged. A suite
	// that cannot be digested keeps the "could not be read" lead Q5 fixes,
	// and says which (design 16 A27.8).
	suiteDigest, unread := "", ""
	var s assaydv1alpha1.EvalSuite
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: agent.Namespace, Name: suiteName}, &s)
	class := ""
	if err != nil {
		class = readErrorClass(err)
	} else if suiteDigest, err = evalsuite.Digest(s.Spec); err != nil {
		class = "it cannot be digested"
	}
	if err != nil {
		log.FromContext(ctx).V(1).Info("the pin rule could not learn the current suite digest; "+
			"status.eval.failed[] is not consulted", "evalSuite", suiteName, "error", err.Error())
		suiteDigest, unread = "", fmt.Sprintf("EvalSuite %q could not be read (%s)", suiteName, class)
	}
	if why := pinIneligible(pin.Digest, specDigest, status, suiteName, suiteDigest); why != "" {
		return &unresolvablePinError{digest: pin.Digest, reason: why, condReason: ReasonPinnedRevisionNotEligible}, ""
	}
	pass, _ := recordedPass(status.Eval, pin.Digest)
	if unread != "" {
		return nil, fmt.Sprintf("%s, and it is not the current candidate; %s, so there is no current suite "+
			"digest and status.eval.failed[] was not consulted", pass, unread)
	}
	return nil, fmt.Sprintf("%s, it is not the current candidate, and status.eval.failed[] does not record "+
		"it against EvalSuite %q at its current digest %s", pass, suiteName, suiteDigest)
}

// recordedPass says where status.eval records a Passed verdict for the digest
// and against which suite digest, and whether it does.
func recordedPass(e *assaydv1alpha1.EvalStatus, digest string) (string, bool) {
	if evalPassedFor(e, digest) {
		return "status.eval records a Passed verdict for it against suite digest " + e.SuiteDigest, true
	}
	if p := passedEntry(e, digest); p != nil {
		return "status.eval.passed[] records a Passed verdict for it against suite digest " + p.SuiteDigest, true
	}
	return "", false
}

// evalPassedFor reports whether status.eval's pair records a Passed verdict
// for the digest. The serving form's predicate reads the pair alone, never
// status.eval.passed[] (design 16 A25.5).
func evalPassedFor(e *assaydv1alpha1.EvalStatus, digest string) bool {
	return e != nil && e.Verdict == assaydv1alpha1.EvalVerdictPassed && e.RevisionDigest == digest
}

// passedEntry is status.eval.passed[]'s entry for the digest, or nil. The
// eval controller keeps at most one per revision digest (design 16 A25.4).
func passedEntry(e *assaydv1alpha1.EvalStatus, digest string) *assaydv1alpha1.EvalPair {
	if e == nil || digest == "" {
		return nil
	}
	for i := range e.Passed {
		if e.Passed[i].RevisionDigest == digest {
			return &e.Passed[i]
		}
	}
	return nil
}

// ReasonNoPassedVerdictRecorded is ActiveRevisionPassUnrecorded's one reason
// (design 16 A25.7 (a)).
const ReasonNoPassedVerdictRecorded = "NoPassedVerdictRecorded"

// activeRevisionPassUnrecorded is the unpassed statement's message, derived
// from the spec and status alone, or "" (design 16 A25.1, A25.9). It holds
// while the gate is enforced (the caller's to check), status records an
// active revision digest, and no Passed verdict is recorded for that digest,
// in status.eval's pair or in status.eval.passed[], pinned or not. It reads
// no stored condition, and its own test is written here rather than through
// evalPassedFor, which the serving form's predicate keeps on the pair.
//
// The message names only the active revision and no status.eval pair, so a
// run start, a claim and a case record leave it unchanged; it says nothing
// of why no pass is recorded, because the record does not say. Its closing
// sentence changes only with whether spec.release.targetRevisionDigest is
// set.
func activeRevisionPassUnrecorded(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus) string {
	d := status.ActiveRevisionDigest
	if d == "" {
		return ""
	}
	e := status.Eval
	if (e != nil && e.Verdict == assaydv1alpha1.EvalVerdictPassed && e.RevisionDigest == d) ||
		passedEntry(e, d) != nil {
		return ""
	}
	msg := fmt.Sprintf("revision %s (digest %s) is the active revision, and no Passed verdict is "+
		"recorded for it in status.eval or status.eval.passed[]. A gate evaluates each new revision "+
		"this spec mints before it takes traffic, not the revision already active. This condition is "+
		"withdrawn when a revision with a recorded Passed verdict is promoted. ", status.ActiveRevision, d)
	if agent.Spec.Release == nil || agent.Spec.Release.TargetRevisionDigest == "" {
		return msg + "The next revision this spec mints is held for its gate before it takes traffic."
	}
	return msg + "While spec.release.targetRevisionDigest is set, no revision this spec mints is " +
		"promoted; GatesBypassed or Degraded says what the pin does, except on a pass that stops " +
		"earlier, such as one on an unresolved env source."
}

// servingPinBypass is GatesBypassed's message for a pin that names the
// revision serving, derived from the spec and status alone, or "". It holds
// while the gate is enforced (the caller's to check) and status.eval's pair
// records no Passed verdict for that revision; status.eval.passed[] does not
// enter the predicate (design 16 A25.5). No stored condition is read, so a
// forged one is recomputed away, and a pass that does not enforce the gate
// costs nothing once the gate is enforced again.
//
// The message states only what the record holds (servingRecord), never a
// claim that the gate was bypassed or why it was not passed. why is the
// reason the pin was admitted, given only on the pass that admitted a pin not
// yet serving and promoted it in the same pass; every later pass, and
// assessGates, gives "", so the steady-state text is one text.
func servingPinBypass(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus, why string) string {
	if agent.Spec.Release == nil || agent.Spec.Release.TargetRevisionDigest == "" {
		return ""
	}
	d := agent.Spec.Release.TargetRevisionDigest
	if d != status.ActiveRevisionDigest || evalPassedFor(status.Eval, d) {
		return ""
	}
	msg := fmt.Sprintf("spec.release.targetRevisionDigest pins revision %s (digest %s), the revision "+
		"serving, and it serves by pin", status.ActiveRevision, d)
	if why != "" {
		msg += "; design 38 admitted the pin: " + why
	}
	return msg + ". " + servingRecord(status.Eval, d) + " While the pin stands nothing is evaluated " +
		"in its place, and GatesPassed is asserted for the revision serving on each pass that reaches the promotion branch, as with no pin set, except on a pass that stops earlier"
}

// servingRecord is what status.eval records about digest d, which has no
// Passed verdict in its pair, chosen from a fixed set of sentences by the
// record alone: status.eval's one pair, status.eval.passed[]'s entry for d,
// and the failed[] pairs for d. Where passed[] holds no entry for d, only
// when the pair names another revision does it say that whether d passed is
// not recorded, because then the pair says nothing about d; and it adds "or
// never ran" only when failed[] holds no pair for d either, since a failed[]
// pair records a run of it. Where passed[] holds an entry for d, the first
// sentence speaks of status.eval's pair, drops the not-recorded clause, and
// is followed by the entry; it says nothing of how the entry came (design 16
// A25.5).
func servingRecord(e *assaydv1alpha1.EvalStatus, d string) string {
	var suites []string
	if e != nil {
		for _, p := range e.Failed {
			if p.RevisionDigest == d {
				suites = append(suites, p.SuiteDigest)
			}
		}
	}
	var out string
	entry := passedEntry(e, d)
	switch {
	case entry != nil && e.RevisionDigest == "":
		out = "status.eval's pair records no run."
	case entry != nil && e.RevisionDigest != d:
		out = fmt.Sprintf("status.eval's pair records a run of another revision (digest %s).", e.RevisionDigest)
	case e == nil || e.RevisionDigest == "":
		out = "status.eval records no run."
	case e.RevisionDigest != d && len(suites) > 0:
		out = fmt.Sprintf("status.eval records a run of another revision (digest %s), so whether this "+
			"revision passed its gate is not recorded.", e.RevisionDigest)
	case e.RevisionDigest != d:
		out = fmt.Sprintf("status.eval records a run of another revision (digest %s), so whether this "+
			"revision passed its gate or never ran is not recorded.", e.RevisionDigest)
	case e.Verdict == assaydv1alpha1.EvalVerdictFailed:
		out = fmt.Sprintf("status.eval records a Failed verdict for it against suite digest %s.", e.SuiteDigest)
	case e.Verdict == assaydv1alpha1.EvalVerdictRunning:
		out = fmt.Sprintf("status.eval records a run of it against suite digest %s with no verdict yet.",
			e.SuiteDigest)
	default:
		out = fmt.Sprintf("status.eval names it against suite digest %s with its verdict cleared.", e.SuiteDigest)
	}
	if entry != nil {
		out += fmt.Sprintf(" status.eval.passed[] records a Passed verdict for it against suite digest %s.",
			entry.SuiteDigest)
	}
	if len(suites) > 0 {
		out += fmt.Sprintf(" status.eval.failed[] records %d failed pair(s) for it, against suite digest(s) %s.",
			len(suites), strings.Join(suites, ", "))
	}
	return out
}

// pendingPinBypass is GatesBypassed's message for a pin admitted on this pass
// whose revision is not yet serving.
func pendingPinBypass(pin *releasePin, why string) string {
	return fmt.Sprintf("spec.release.targetRevisionDigest pins revision %s (digest %s), which design 38 "+
		"admits: %s. It will be promoted once it is available, without another eval, and the eval "+
		"controller sends it no case. Until then it is judged again on each pass", pin.Revision, pin.Digest, why)
}
