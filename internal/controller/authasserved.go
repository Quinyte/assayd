// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
)

// Design 34: the served `<agent>-auth` compared with the digest status.auth
// records, and a difference reported as AuthPolicyNotAsServed.

// servedComparison is what one pass learned by comparing the object at a served
// API-key Agent's own -auth name with status.auth.appliedDigest. The zero value
// is a pass that compared nothing, which must keep a stored report and never
// clear it.
type servedComparison struct {
	// made says the object was read and compared.
	made bool
	// differs says it exists and does not digest to appliedDigest.
	differs bool
	// putBack says the operator wrote its own policy on this pass, or found it
	// there, before comparing. An object that still differs is then one that
	// something changes as the operator writes it, and after a delete the next
	// one would likely be changed too.
	putBack bool
}

// compareAsServed compares an object that exists. The digest covers the name,
// the namespace, the three assayd.dev labels and the whole spec, so it catches
// a removed label, a moved target and a removed `traffic` block alike. An
// object that cannot be digested is not the one that was served.
func compareAsServed(p *unstructured.Unstructured, appliedDigest string) servedComparison {
	have, err := compiler.Digest(p)
	return servedComparison{made: true, differs: err != nil || have != appliedDigest}
}

// rendersDigest reports whether this build renders digest for this Agent. It
// decides whether deleting `<agent>-auth` is a way out: the Lock and the Create
// write only a target this build renders (createTarget), so with any other
// digest nothing would be written back. A render that fails is no way out
// either.
func rendersDigest(agent *assaydv1alpha1.Agent, runNS, digest string) bool {
	p, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: agent.Name,
		AgentNamespace: agent.Namespace, AgentUID: agent.UID, RunNamespace: runNS})
	if err != nil {
		return false
	}
	have, err := compiler.Digest(p)
	return err == nil && have == digest
}

// servesAPIKeyIdle is the report's gate: an API-key Agent already served, with
// no transaction in the slot. A transaction in flight reports the object under
// its own reasons.
func servesAPIKeyIdle(status *assaydv1alpha1.AgentStatus) bool {
	auth := status.Auth
	return auth != nil && auth.Mode == string(compiler.AuthModeAPIKey) && auth.Transaction == nil
}

// notAsServedTail ends every message notAsServedMessage builds, so that a
// seeded report can tell its own text from the causes appended after it.
const notAsServedTail = "With the chart, only the operator's ServiceAccount or an " +
	"admission.extraOperators identity can change or delete it (design 34)"

// notAsServedCarried is the note of a report kept by a pass that compared
// nothing, and why. Neither carriedNote nor erroredNote is true of it: both speak
// of the Gateway's report. It stands before the tail, so a pass that rebuilds the
// message replaces it.
const (
	notAsServedCarried = "This is carried from the last pass that compared the two: the latest pass %s. "

	// changedOnWrite is in the message of a report whose object differs although
	// the operator put its own policy back. A pass that compares nothing knows
	// it only from the stored message (storedChangedOnWrite), so rewording it
	// makes the first pass after an upgrade advise the delete it warns against.
	changedOnWrite = "although the operator put its own policy back"

	stoppedEarlier = "returned before the -auth step"
	couldNot       = "could not"
)

// notAsServedMessage names the object and the way out that applies now. The way
// out is worked out on every pass, for a kept report too, because an operator
// upgrade can change it: following the first advice under the second case
// leaves the route with no policy and nothing to write one.
//
// changed says the object differs although the operator put its own policy back.
// carried says why the pass compared nothing, or is empty.
//
// It says the route MAY be open: a removed assayd.dev label can leave
// authentication working, and this comparison cannot tell (design 34 §3).
func notAsServedMessage(agent *assaydv1alpha1.Agent, runNS, appliedDigest string, changed bool,
	carried string) string {
	own, _ := compiler.AuthPolicyName(agent.Name)
	msg := fmt.Sprintf("%s/%s is not the policy status.auth records as served", runNS, own)
	if changed {
		msg += ", " + changedOnWrite + ": something changes what it writes, such as a default in the " +
			"installed agentgateway CRD or an admission webhook. This Agent's route may be open without " +
			"authentication. The route is not withdrawn. "
	} else {
		msg += ": its assayd.dev labels or its spec were changed, or another object took its name, so " +
			"this Agent's route may be open without authentication. The route is not withdrawn, and the " +
			"operator neither changes nor deletes the object. "
	}
	const recreate = "Delete the Agent, then this object, then create the Agent again. This is an outage. "
	switch {
	case agent.Spec.External != nil:
		msg += "Do not delete the object on its own: the operator writes no policy for an external Agent, so " +
			"nothing would be written back and the route would be left with no policy. " + recreate
	case changed && rendersDigest(agent, runNS, appliedDigest):
		msg += "Do not delete the object on its own: the next one would likely be changed too, and the operator " +
			"trusts a policy it writes only when it reads that policy back unchanged. Find what changes it " +
			"and stop that, and this report clears by itself. "
	case rendersDigest(agent, runNS, appliedDigest):
		msg += "Delete the object: the operator then writes its own by the Lock of a missing policy, and " +
			"trusts it only after an anonymous request gets a 401 it can attribute to the gateway. The " +
			"operator may notice the delete only on a later pass. " + onlyAtTheAuthStep + ". "
	default:
		msg += "Do not delete the object on its own: this operator renders another policy than the one " +
			"recorded, because of an upgrade or a status restored under another UID, so nothing would be " +
			"written back and the route would be left with no policy. " + recreate
	}
	if carried != "" {
		msg += fmt.Sprintf(notAsServedCarried, carried)
	}
	return msg + notAsServedTail
}

// storedNotAsServed is the last pass's report, on either condition it leads.
func storedNotAsServed(agent *assaydv1alpha1.Agent) bool {
	for _, t := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
		assaydv1alpha1.CondGovernanceSkipped} {
		if c := meta.FindStatusCondition(agent.Status.Conditions, string(t)); c != nil &&
			c.Status == metav1.ConditionTrue && c.Reason == ReasonAuthPolicyNotAsServed {
			return true
		}
	}
	return false
}

// storedChangedOnWrite says the stored report is of an object that something
// changes as the operator writes it.
func storedChangedOnWrite(agent *assaydv1alpha1.Agent) bool {
	for _, t := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
		assaydv1alpha1.CondGovernanceSkipped} {
		if c := meta.FindStatusCondition(agent.Status.Conditions, string(t)); c != nil &&
			c.Reason == ReasonAuthPolicyNotAsServed && strings.Contains(c.Message, changedOnWrite) {
			return true
		}
	}
	return false
}

// reportNotAsServed is design 34's report, made after reportForeign and before
// the reports it outranks. The slot is read as the pass leaves it.
//
//   - A pass that compared reports what it saw, even when a later write failed.
//     The one exception is an object reportForeign named on this pass, whose
//     report stands alone. reportForeign does not run on an errored pass, so
//     there this report covers that object too.
//   - A pass that compared nothing keeps a stored report, with this pass's
//     advice.
//   - A pass that found the object as recorded clears it. So does one that found
//     it absent, which leaves a Lock in the slot.
//
// It withdraws nothing, writes nothing and deletes nothing.
func (r *AgentReconciler) reportNotAsServed(agent *assaydv1alpha1.Agent, runNS string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out *gatewayOutcome, err error) {
	if !r.Gateway.Enabled || !servesAPIKeyIdle(status) {
		return
	}
	switch {
	case out.asServed.made && !out.asServed.differs:
		return
	case out.asServed.made:
		if err == nil && foreignAtOwnName(out.foreign, agent, runNS) {
			return
		}
		msg := notAsServedMessage(agent, runNS, status.Auth.AppliedDigest, out.asServed.putBack, "")
		raiseIncomplete(conds, ReasonAuthPolicyNotAsServed, msg)
		leadGovernance(conds, ReasonAuthPolicyNotAsServed, msg)
		withholdInOrder(out, ReasonAuthPolicyNotAsServed, msg)
		out.served = true
	case storedNotAsServed(agent):
		why := couldNot
		if err != nil {
			why += fmt.Sprintf(" (%v)", err)
		}
		msg := notAsServedMessage(agent, runNS, status.Auth.AppliedDigest, storedChangedOnWrite(agent), why)
		holdIncomplete(agent, conds, out, ReasonAuthPolicyNotAsServed, msg, "")
		leadGovernance(conds, ReasonAuthPolicyNotAsServed, msg)
	}
}

// leadGovernance makes reason GovernanceSkipped's, naming a ForeignTrafficPolicy
// it displaces. It runs before the reporters whose reasons are kept beside it
// (governanceKeptAbove).
func leadGovernance(conds *conditionSet, reason, msg string) {
	if c, ok := conds.get(assaydv1alpha1.CondGovernanceSkipped); ok && c.Status == metav1.ConditionTrue &&
		c.Reason == ReasonForeignTrafficPolicy {
		msg += " | " + c.Reason + ": " + c.Message
	}
	conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, reason, msg)
}

// seedNotAsServed carries the last pass's report into a pass that returns before
// the -auth step. The stored times are kept, and the message is rebuilt with the
// advice that is true of this build, keeping any cause appended after it. The
// -auth step withdraws the seed (carriedReason) and compares afresh.
func (r *AgentReconciler) seedNotAsServed(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus,
	conds *conditionSet) {
	if !r.Gateway.Enabled || !servesAPIKeyIdle(status) {
		return
	}
	msg := notAsServedMessage(agent, RunNamespaceName(agent.Namespace), status.Auth.AppliedDigest,
		storedChangedOnWrite(agent), stoppedEarlier)
	for _, t := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
		assaydv1alpha1.CondGovernanceSkipped} {
		c := meta.FindStatusCondition(agent.Status.Conditions, string(t))
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonAuthPolicyNotAsServed {
			continue
		}
		_, beside, _ := strings.Cut(c.Message, notAsServedTail)
		held := *c
		held.Message = msg + beside
		conds.carry(held)
	}
}

// leadsNotAsServed reports whether this pass's PolicyApplyIncomplete is design
// 34's.
func leadsNotAsServed(conds *conditionSet) bool {
	c, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete)
	return ok && c.Reason == ReasonAuthPolicyNotAsServed
}

// readyFollowsCarriedAdvice is for the one early return that leaves Ready as it
// was stored. Ready repeats the delete advice of the two reports that give one,
// so it takes the text this pass carried, or an upgrade would leave it telling
// its reader to delete what the other conditions say to keep. With the gateway
// off this pass carried neither report, and nothing writes a policy back. That
// text stays until a pass gets past the pin, so it is worded to be true of a
// gateway that has been turned on again.
func (r *AgentReconciler) readyFollowsCarriedAdvice(agent *assaydv1alpha1.Agent, conds *conditionSet) {
	ready := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondReady))
	if ready == nil || (ready.Reason != ReasonAuthPolicyNotAsServed && ready.Reason != ReasonForeignTrafficPolicy) {
		return
	}
	held := *ready
	if c, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete); ok && c.Reason == ready.Reason {
		held.Message = c.Message
	} else if !r.Gateway.Enabled {
		held.Message = "stored before the gateway was turned off, which cleared the report this repeats: do " +
			"not delete an auth policy because of it. The next pass that gets past spec.release judges " +
			"Ready afresh"
	}
	conds.carry(held)
}
