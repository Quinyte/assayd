// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
)

// Design 03's first slice, PR 4: the `Create` transaction of `<agent>-auth`
// (§3.3, §3.3.1, §3.3.3). A new Agent's serving route is prepared with no
// backendRefs, its policy is written and converged, and the route is published
// only after an anonymous request through it gets `401`.
//
// Also here: a served API-key Agent's deleted route re-created prepared and
// published only through `Create`'s probe, its missing policy re-created by the
// `Lock` of a missing policy, and `Adopt`'s refusal with its record.
//
// Slice PR 5 adds the rest of §1.1's slice: J2's `Lock` of a served
// `auth: none` route edited to apikey, K2's edit that ends a refused `Adopt`,
// the abandonment of an unfinished `Create` or J2/K2 `Lock` whose target no
// longer matches the desired mode, a NACK that returns a transaction to
// `Converging` (authnack.go), and `ForeignTrafficPolicy` (authforeign.go).

const (
	// AuthTransactionDeadline is design 03 §3.3.3's deadline for `Create`:
	// set on first entering the first stage, kept on every re-entry, and a
	// condition when it passes, never a timeout. A constant, not a flag, as the
	// design says; the reconciler's AuthDeadline field exists for tests.
	AuthTransactionDeadline = 4 * time.Minute
	// AuthProbeInterval is how often `ProbingAfter` probes before the
	// deadline: the 5 s the e2e polls at. After it, the probe backs off to
	// CardRetryInterval (§3.3.3).
	AuthProbeInterval = 5 * time.Second
)

// The kinds and the stages this operator runs (status.auth.transaction). The
// other kinds the CRD admits, `Narrow` and `Loosen`, are written by no code
// here.
const (
	TxCreate              = "Create"
	TxAdopt               = "Adopt"
	TxLock                = "Lock"
	StageRefused          = "Refused"
	StageProbingBefore    = "ProbingBefore"
	StagePreparingRoute   = "PreparingRoute"
	StageApplyingPolicies = "ApplyingPolicies"
	StageConverging       = "Converging"
	StageProbingAfter     = "ProbingAfter"
	StagePublishing       = "Publishing"
)

// Reasons the -auth step writes. The design's names, except
// ReasonAuthEnforcementPending, which is Ready's while a `Create` is short of
// `Served` (§3.1: "Ready carries why").
const (
	// PolicyCompileFailed (§3.3.1).
	ReasonAuthInputAbsent        = "AuthInputAbsent"
	ReasonConcernNotBuilt        = "ConcernNotBuilt"
	ReasonAuthTransitionNotBuilt = "AuthTransitionNotBuilt"
	// PolicyApplyIncomplete (§3.3.3, §5).
	ReasonAuthEnforcementUnverified = "AuthEnforcementUnverified"
	ReasonAuthLockUnverified        = "AuthLockUnverified"
	ReasonAuthPolicyMissing         = "AuthPolicyMissing"
	ReasonForeignTrafficPolicy      = "ForeignTrafficPolicy"
	// AuthPolicyNotAsServed: a served API-key Agent's <agent>-auth exists and
	// is not the object status.auth.appliedDigest records, and the operator may
	// not put it back (design 34). A GovernanceSkipped reason too.
	ReasonAuthPolicyNotAsServed  = "AuthPolicyNotAsServed"
	ReasonPolicyWriteFailed      = "PolicyWriteFailed"
	ReasonAuthTargetUnrenderable = "AuthTargetUnrenderable"
	ReasonAuthRecordNotKept      = "AuthRecordNotKept"
	// GatewayAuthPolicy: a Create or Lock holds at ProbingAfter while
	// something on the assayd Gateway could answer the probe; and, on
	// GovernanceSkipped and PolicyApplyIncomplete, a served API-key Agent
	// beside a Gateway-level policy that could widen its route (A75, W1).
	ReasonGatewayAuthPolicy = "GatewayAuthPolicy"
	// A80's two, for a served Agent with no transaction in the slot or a
	// refused Adopt in it: the assayd Gateway reports the serving route
	// refused, and it reports §3.3.2's tuple for the served <agent>-auth
	// BROKEN. AuthPolicyNotAttached is a GovernanceSkipped reason too.
	//
	// AuthPolicyNotAttached's NAME is narrower than what it covers, and that
	// is a decision rather than an oversight: since A83 the reason also
	// carries the clause in which the Gateway accepted the policy only in part
	// and reported it ATTACHED. The human kept (B1)'s condition set on
	// 2026-09-23 and D5(b) is decided as no, because the claim store on
	// status.auth is one boolean per half and carries no clause, so a
	// per-clause reason could not be re-asserted on a pass that re-derives
	// nothing. The MESSAGE names what the Gateway actually said (§5, §9 D5).
	ReasonServingRouteNotAccepted = "ServingRouteNotAccepted"
	ReasonAuthPolicyNotAttached   = "AuthPolicyNotAttached"
	// Ready, while a `Create` is short of `Served` and before its deadline.
	ReasonAuthEnforcementPending = "AuthEnforcementPending"
	// GovernanceSkipped (§3.1).
	ReasonGoverned                   = "Governed"
	ReasonAuthVerifiedOnOneReplica   = "AuthVerifiedOnOneReplica"
	ReasonAuthOptedOut               = "AuthOptedOut"
	ReasonCompilerUpgradeUnsupported = "CompilerUpgradeUnsupported"
	ReasonAuthLockPending            = "AuthLockPending"
)

// failure is one cause the -auth step withholds Ready for.
type failure struct{ reason, message string }

// gatewayError is a failed write the step could not finish, with the reason
// PolicyApplyIncomplete reports it under.
type gatewayError struct {
	reason string
	err    error
}

func (e *gatewayError) Error() string { return e.err.Error() }
func (e *gatewayError) Unwrap() error { return e.err }

// gatewayErrorReason is the reason a failed gateway write is reported under.
func gatewayErrorReason(err error) string {
	if g := (*gatewayError)(nil); errors.As(err, &g) {
		return g.reason
	}
	return "RouteApplyFailed"
}

// gatewayOutcome is what the -auth step leaves for the rest of the pass.
type gatewayOutcome struct {
	requeue time.Duration
	// callersFailed says that the agents route could not be brought to this
	// pass's revision (design 37), so it may still name an older one.
	callersFailed bool
	// withhold makes Ready False, unless something else already has. served
	// says whether the Agent was serving, which decides Degraded over Pending
	// (§3.3.1's aggregation).
	withhold *failure
	served   bool
	// foreign names the `traffic` policies on this Agent's route that the
	// operator did not emit (§3.2). While any is set no probe answer is
	// evaluated, because two same-level policies resolve at random.
	foreign []string
	// nack is a genuine NACK naming this Agent's `<agent>-auth` since its last
	// write, as its message says (§3.3.2), or "".
	nack string
	// nackNote says that NACK Events past the page cap were not inspected,
	// or "". It is appended to the transaction's own message.
	nackNote string
	// aboveRead says that this pass's -auth step read the Gateway (A75), and
	// aboveHold, when set, is the hold that read found. On a lost race a hold
	// found this pass is raised again, and the last pass's is put back only
	// when no read ran.
	aboveRead bool
	aboveHold string
	// judgeRoute and judgePolicy are the two objects A80's served judgement
	// reads, carried out rather than read again. judgeRoute is the route this
	// pass already held: currentServingRoute's read from the top of the pass on
	// the API-key path, whose generation the pass has not yet moved, and
	// ensureServingRoute's return on the `auth: none` and refused-`Adopt`
	// paths, which after an update is the post-write object and so reads
	// unknown. judgePolicy is the served `<agent>-auth` reassertServedPolicy
	// read AFTER both of its guards passed: a policy at that name which is not
	// this Agent's, or one that does not render to status.auth.appliedDigest,
	// is never judged.
	judgeRoute  *gatewayv1.HTTPRoute
	judgePolicy *unstructured.Unstructured
	// keyPolicy is the live `<agent>-auth` A86's key-source half reads its
	// selector from: reassertServedPolicy's second return, under §3.2's UID
	// guard ALONE, never the digest guard (authkeysource.go).
	keyPolicy keySourcePolicy
	// asServed is design 34's comparison of the served `<agent>-auth` with
	// status.auth.appliedDigest, after any re-assert this pass made.
	asServed servedComparison
}

// authDesire is what the current spec's -auth compiles to, and whether any
// other mandatory concern of the serving route fails to compile.
type authDesire struct {
	target  compiler.AuthTarget
	authErr error
	// budget is a stored spec.budget: admission refuses it now, and nothing in
	// this build enforces one (§3.1, `ConcernNotBuilt`).
	budget bool
}

func desiredAuth(agent *assaydv1alpha1.Agent, runNS string) authDesire {
	target, err := compiler.CompileAuth(agent, runNS)
	return authDesire{target: target, authErr: err, budget: agent.Spec.Budget != nil}
}

// compiles is §3.3.1's entry condition for a transaction: the desired -auth
// compiles, and no other mandatory concern of the serving route is
// PolicyCompileFailed.
func (d authDesire) compiles() bool { return d.authErr == nil && !d.budget }

// compileFailures is PolicyCompileFailed's causes, in a stable order, so that
// one condition carries every one of them (§3.3.1).
//
// `inFlight` is the target mode of a route re-create's `Create` (a `Create`
// beside a recorded mode), or "". A spec-driven `Create` whose target no
// longer matches the desired mode is abandoned before this is judged (§3.3.3),
// so it never reaches here.
func compileFailures(d authDesire, recorded, inFlight string) []failure {
	var out []failure
	switch {
	case d.authErr != nil:
		msg := d.authErr.Error() + ". "
		if recorded != "" && inFlight != "" {
			// A Create beside a recorded mode is a re-create of a deleted route:
			// the route is unpublished until its probe passes (§3.3.3).
			msg += fmt.Sprintf("The -auth this Agent was last served with, %s, is still the one "+
				"applied, and its route is being re-created: it is UNPUBLISHED until an anonymous "+
				"request through it gets 401, and is then published under %s. The revision this "+
				"spec minted gains no weight while the input does not compile (design 03 §3.3.1, "+
				"I1; §3.3.3)", recorded, recorded)
		} else if recorded != "" {
			msg += fmt.Sprintf("The -auth this Agent was last served with, %s, is still enforced, "+
				"its route keeps serving under it, and the revision this spec minted gains no "+
				"weight while the input does not compile (design 03 §3.3.1, I1)", recorded)
		} else {
			msg += "No route is published for this Agent, and no transaction is entered, until " +
				"it compiles (design 03 §3.3.1)"
		}
		out = append(out, failure{ReasonAuthInputAbsent, msg})
	case recorded == string(compiler.AuthModeAPIKey) && d.target.Mode == compiler.AuthModeNone:
		out = append(out, failure{ReasonAuthTransitionNotBuilt, "spec.expose.a2a.auth moved from " +
			"apikey to none. That would open a route this operator has locked, and the transaction " +
			"that would do it is not built, so it is refused: the served -auth policy stays, and " +
			"the route keeps it. To serve this Agent unauthenticated, delete it and create it " +
			"again with auth: none (design 03 §3.3.1)."})
	}
	if d.budget {
		out = append(out, failure{ReasonConcernNotBuilt, "spec.budget is stored on this Agent " +
			"from before admission refused it, and nothing in this build enforces a budget. " +
			"Remove spec.budget. Until then no transaction is entered for this Agent's route, " +
			"and a route already served keeps the -auth it was served with (design 03 §3.1, " +
			"§3.3.1)"})
	}
	return out
}

func joinFailures(fs []failure) string {
	msgs := make([]string, len(fs))
	for i, f := range fs {
		msgs[i] = f.reason + ": " + f.message
	}
	return strings.Join(msgs, " | ")
}

// governanceReason is H2 (design 03 §3.3.3, ADR-0034 Amendment 1): a passing
// probe is a proof when exactly one gateway replica is declared, and evidence
// about the replica that answered otherwise, including when the count is
// unknown. Both are False, so neither withholds Ready.
//
// No flag declares the count yet (`--gateway-replicas` is owed, §8.1), so on
// every install this operator runs today the count is unknown and the reason
// is AuthVerifiedOnOneReplica.
func governanceReason(v *assaydv1alpha1.AuthVerification) string {
	if v != nil && v.ReplicasDeclared != nil && *v.ReplicasDeclared == 1 && v.ReplicasProbed >= 1 {
		return ReasonGoverned
	}
	return ReasonAuthVerifiedOnOneReplica
}

// governanceFor is GovernanceSkipped for an -auth recorded as served (§3.1).
func governanceFor(auth *assaydv1alpha1.AuthStatus) (metav1.ConditionStatus, string, string) {
	if auth.Mode == string(compiler.AuthModeNone) {
		return metav1.ConditionTrue, ReasonAuthOptedOut, "spec.expose.a2a.auth is none, so this " +
			"Agent's route is published unauthenticated at the owner's request, and carries the " +
			"label assayd.dev/auth: \"none\" to say so. Any caller that reaches the gateway reaches " +
			"the agent with no credential. It is an opt-out, not a hole (design 03 §3.1, §3.3.1)"
	}
	probed, declared := int32(0), "an unknown number of"
	if v := auth.Verified; v != nil {
		probed = v.ReplicasProbed
		if v.ReplicasDeclared != nil {
			declared = fmt.Sprint(*v.ReplicasDeclared)
		}
	}
	return metav1.ConditionFalse, governanceReason(auth.Verified), fmt.Sprintf("this Agent's "+
		"route carries the operator's -auth policy, converged at the control plane, and it was "+
		"published only after an anonymous request through it got 401 on %d of %s declared "+
		"gateway replicas. That claims control-plane convergence and enforcement on the replica "+
		"that answered: not that every replica took the policy, not that the group rule refuses a "+
		"key in the wrong group (the probe carries no key), nothing about reaching the Pod "+
		"directly (no NetworkPolicy is materialized), and nothing about where the agent's egress "+
		"goes (design 03 §3.1, §3.3.3 H2)", probed, declared)
}

// vacuousGovernance is GovernanceSkipped for an Agent this operator has
// published no route for through its compiler (§3.1: "vacuously False").
func vacuousGovernance(why string) (metav1.ConditionStatus, string, string) {
	return metav1.ConditionFalse, ReasonGoverned, "vacuously: " + why + ", so nothing reaches " +
		"this Agent through the gateway. Ready and the -auth conditions say why (design 03 §3.1)"
}

// reconcileGateway converges the one route and the one policy this operator
// emits for an Agent (design 03 §3.3, §3.3.1, §3.3.3), and sweeps any route it
// owns that should no longer exist. It reads and writes status.auth, and
// writes GovernanceSkipped, PolicyCompileFailed and PolicyApplyIncomplete.
//
// Which case applies is decided from status.auth first, and from the spec
// only where status.auth records nothing, because a transaction is keyed on
// its target and not on the generation (§3.3).
func (r *AgentReconciler) reconcileGateway(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS string, status *assaydv1alpha1.AgentStatus, conds *conditionSet, desire authDesire,
) (gatewayOutcome, error) {
	// assessGovernance raised PolicyApplyIncomplete for a Lock in flight, for
	// the paths that never reach this step, and this step re-derives it. But a
	// pass this step leaves with an error re-derives nothing, and dropping the
	// condition there would clear it mid-Lock, one pass before a 401 anybody
	// attributed. So it is withdrawn on the way in and put back on the way out
	// of an error that did not re-derive it, and only while a Lock is still in
	// the slot: a route re-create that replaced the Lock in this pass clears
	// its AuthPolicyMissing in the update that replaced it (A62, A63).
	pre, had := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete)
	had = had && (pre.Reason == ReasonAuthPolicyMissing || pre.Reason == ReasonAuthLockUnverified)
	if had {
		conds.unset(assaydv1alpha1.CondPolicyApplyIncomplete)
	}
	// A75's hold and W1 are raised by this step alone, and assessGovernance
	// derives neither, so seedStoredAbove carried the last pass's into this
	// pass's conditions for the paths that return before this step. This step
	// derives them afresh, so the seed is withdrawn here, and kept aside only
	// to put back the hold of a pass that lost a race before it read anything.
	if c, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete); ok && carriedReason(c.Reason) {
		conds.unset(assaydv1alpha1.CondPolicyApplyIncomplete)
	}
	if c, ok := conds.get(assaydv1alpha1.CondGovernanceSkipped); ok && carriedReason(c.Reason) {
		r.assessGovernance(conds, status)
	}
	stored, hasStored := storedHold(agent, status)
	// A80's claim store and gate, both read BEFORE the step: refuseAdopt
	// assigns status.auth wholesale on every pass of a refused `Adopt`, so
	// flags read where they are used would read wiped; and a pass that ENTERS
	// a transaction here is a transaction's pass, whose own reasons this
	// judgement must not second-guess.
	claims, judged := storedClaims(agent), judgesServed(status)
	out, err := r.gatewayStep(ctx, agent, runNS, status, conds, desire)
	stillLock := func() bool { tx := authTransaction(status); return tx != nil && tx.Kind == TxLock }
	if _, set := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete); err != nil && !set {
		// A Lock's own reason first, then the hold beside it, in A75's order:
		// a missing-policy Lock keeps AuthPolicyMissing, its route serving with
		// no policy, and the hold is named in the message.
		if had && stillLock() {
			conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, pre.Status, pre.Reason, pre.Message)
		}
		switch {
		case out.aboveHold != "":
			// This pass read the Gateway, found a hold, and then lost a race.
			raiseIncomplete(conds, ReasonGatewayAuthPolicy, out.aboveHold)
		case hasStored && !out.aboveRead:
			// No read ran this pass, so the last pass's hold is all there is. A
			// pass that read the Gateway and found nothing says so by leaving it
			// cleared, whatever it lost afterwards.
			raiseIncomplete(conds, ReasonGatewayAuthPolicy, strings.TrimSuffix(stored.Message, carriedNote))
		}
	}
	if err == nil {
		reportForeign(agent, runNS, status, conds, &out)
	}
	// After reportForeign, whose report of this same object stands alone, and
	// before every report this one outranks. It runs on an errored pass too.
	r.reportNotAsServed(agent, runNS, status, conds, &out, err)
	if err == nil || transientRouteWrite(err) {
		// It only reads, so a lost race does not stop it: W1 must not clear
		// for a pass (A75).
		r.reportAboveServed(ctx, agent, status, conds, &out)
	}
	// A80, after the step and beside the two reporters above. The gate is the
	// slot as this pass FOUND it and as it LEAVES it: a pass that reached
	// `Served`, or that entered a route re-create or a missing-policy `Lock`,
	// is a transaction's pass either way.
	if judged {
		if err == nil {
			r.judgeServed(agent, status, conds, &out, claims)
		} else {
			r.holdServedJudgement(agent, status, conds, &out, claims, err)
		}
	}
	// A86's key-source half, AFTER A80's two, under a gate of its own: the
	// slot as this pass LEAVES it, which takes in the pass that reached
	// `Served` (authkeysource.go).
	if err == nil {
		r.judgeKeySource(ctx, agent, runNS, status, conds, &out, claims)
	} else {
		r.holdKeySource(agent, status, conds, &out, claims, err)
	}
	return out, err
}

// reportAboveServed is A75's report on an Agent already served, with no
// transaction in the slot, while something on the Gateway would hold a new
// -auth transaction. The Agent is not held and its route is never withdrawn:
// its 401 was credited while nothing counted, and a re-creation of its route or
// its policy is a `Create` or a `Lock`, which holds.
//
//   - W1, an API-key Agent beside a counting policy that sets more than
//     authentication alone, or a PreRouting phase, or Override, which could
//     widen or bypass its route's <agent>-auth: GovernanceSkipped and
//     PolicyApplyIncomplete, both reason GatewayAuthPolicy, and Ready withheld,
//     Degraded, by §3.3.1's aggregation for a served Agent. It pages.
//   - A policy list that failed, beside an API-key Agent: GovernanceSkipped,
//     reason GatewayAuthPolicy, and nothing else, so a transient API error does
//     not page.
//   - Any other cause: a note on GovernanceSkipped's message, which keeps its
//     status and reason.
//
// One Gateway read and one policy list per pass of a served Agent (A75's scale
// note).
func (r *AgentReconciler) reportAboveServed(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out *gatewayOutcome) {
	auth := status.Auth
	if !r.Gateway.Enabled || auth == nil || auth.Mode == "" || auth.Transaction != nil {
		return
	}
	above := r.policyReads().gatewayAuthPolicies(ctx, r.Gateway.Hostname(agent.Name, agent.Namespace))
	if !above.stands() {
		return
	}
	if auth.Mode == string(compiler.AuthModeAPIKey) && len(above.widening) > 0 {
		msg := above.wideningMessage(r.Gateway)
		if c, ok := conds.get(assaydv1alpha1.CondGovernanceSkipped); ok && c.Status == metav1.ConditionTrue &&
			(c.Reason == ReasonForeignTrafficPolicy || c.Reason == ReasonAuthPolicyNotAsServed) {
			conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, c.Reason,
				c.Message+" | "+ReasonGatewayAuthPolicy+": "+msg)
		} else {
			conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonGatewayAuthPolicy, msg)
		}
		raiseIncomplete(conds, ReasonGatewayAuthPolicy, msg)
		withholdInOrder(out, ReasonGatewayAuthPolicy, msg)
		out.served = true
		return
	}
	if auth.Mode == string(compiler.AuthModeAPIKey) && above.unlisted {
		if c, ok := conds.get(assaydv1alpha1.CondGovernanceSkipped); ok && c.Reason == ReasonAuthPolicyNotAsServed {
			noteGovernance(conds, ReasonGatewayAuthPolicy+": "+above.unlistedMessage())
			return
		}
		conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonGatewayAuthPolicy,
			above.unlistedMessage())
		return
	}
	if c, ok := conds.get(assaydv1alpha1.CondGovernanceSkipped); ok {
		conds.set(assaydv1alpha1.CondGovernanceSkipped, c.Status, c.Reason,
			c.Message+" | "+above.servedNote(r.Gateway, auth.Mode))
	}
}

// storedHold is the last pass's A75 hold, from stored status, when it can
// still stand: PolicyApplyIncomplete=GatewayAuthPolicy beside a Create or Lock
// still at ProbingAfter, where the hold keeps it. A transaction that has left
// ProbingAfter credited a 401 and has no hold to carry.
func storedHold(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus) (metav1.Condition, bool) {
	c := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondPolicyApplyIncomplete))
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonGatewayAuthPolicy {
		return metav1.Condition{}, false
	}
	tx := authTransaction(status)
	if tx == nil || (tx.Kind != TxCreate && tx.Kind != TxLock) || tx.Stage != StageProbingAfter {
		return metav1.Condition{}, false
	}
	return *c, true
}

// seedStoredAbove carries the last pass's A75 conditions into this pass's
// set, right after the assessors: the hold of a transaction still at
// ProbingAfter (storedHold), and W1 on a served Agent with no transaction. A
// pass that returns before the -auth step, on a run namespace or material it
// cannot use, writes them as they were stored, keeping their
// ObservedGeneration and LastTransitionTime and marking them carried
// (carriedNote), rather than clearing them for a pass in which nothing was
// read. The -auth step withdraws the seed and derives both afresh
// (reconcileGateway).
func (r *AgentReconciler) seedStoredAbove(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus,
	conds *conditionSet) {
	if !r.Gateway.Enabled {
		return
	}
	if _, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete); !ok {
		if c, ok := storedHold(agent, status); ok {
			conds.carry(carried(c))
		}
	}
	r.seedForeign(agent, status, conds)
	// A80's two reasons, in a block of their own rather than an addition to
	// the W1 block below: that block returns unless status.auth.mode is apikey
	// AND no transaction is in the slot, which excludes a served `auth: none`
	// Agent and a refused `Adopt` — two of the three classes the route half
	// covers — so adding the new reasons there would carry nothing for them,
	// and an early-return pass would drop their report and reset the clock.
	if judgesServed(status) {
		for _, t := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondGovernanceSkipped,
			assaydv1alpha1.CondPolicyApplyIncomplete} {
			c := meta.FindStatusCondition(agent.Status.Conditions, string(t))
			if c == nil || c.Status != metav1.ConditionTrue || !a80Carried(c.Reason) {
				continue
			}
			if _, set := conds.get(t); set && t == assaydv1alpha1.CondPolicyApplyIncomplete {
				continue
			}
			conds.carry(carried(*c))
		}
	}
	r.seedNotAsServed(agent, status, conds)
	if !servesAPIKeyIdle(status) {
		return
	}
	gs := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondGovernanceSkipped))
	if gs == nil || gs.Status != metav1.ConditionTrue || gs.Reason != ReasonGatewayAuthPolicy {
		return
	}
	conds.carry(carried(*gs))
	if c := meta.FindStatusCondition(agent.Status.Conditions, string(assaydv1alpha1.CondPolicyApplyIncomplete)); c != nil &&
		c.Status == metav1.ConditionTrue && c.Reason == ReasonGatewayAuthPolicy {
		if _, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete); !ok {
			conds.carry(carried(*c))
		}
	}
}

// seedForeign carries a ForeignTrafficPolicy, which only the -auth step detects:
// its GovernanceSkipped, which assessGovernance has just overwritten, and its
// PolicyApplyIncomplete, where W1 or a hold beside it is stored under its reason.
// The advice is rebuilt, because it can have turned since it was stored.
func (r *AgentReconciler) seedForeign(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus,
	conds *conditionSet) {
	if !r.Gateway.Enabled {
		return
	}
	for _, t := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondGovernanceSkipped,
		assaydv1alpha1.CondPolicyApplyIncomplete} {
		c := meta.FindStatusCondition(agent.Status.Conditions, string(t))
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonForeignTrafficPolicy {
			continue
		}
		if _, set := conds.get(t); set && t == assaydv1alpha1.CondPolicyApplyIncomplete {
			continue
		}
		held := carried(*c)
		held.Message = rebuiltForeign(held.Message, agent, RunNamespaceName(agent.Namespace), status)
		conds.carry(held)
	}
}

// carriedNote marks a condition seedStoredAbove carries. A pass that returns
// before the -auth step re-reads nothing, so what it carries can outlive its
// policy until a pass reaches that step, and the condition says so.
//
// It is written for every reason it carries, and A86 rewrote it whole: the old
// text said the Gateway stored the claim "at the generation it names", which is
// false for ApiKeySourceEmpty, derived from a list with no generation.
const carriedNote = " | carried as the last pass that derived it stored it — from the Gateway's report at " +
	"the generation it names, or from a live list of the key source; this pass returned before the " +
	"-auth step and re-read neither (design 03 A75, A86)"

// carriedReason reports whether a condition's reason is one seedStoredAbove
// carries, and so one the -auth step withdraws and derives afresh. Neither is
// raised by anything that runs before that step.
func carriedReason(reason string) bool {
	return reason == ReasonGatewayAuthPolicy || reason == ReasonForeignTrafficPolicy ||
		reason == ReasonServingRouteNotAccepted || reason == ReasonAuthPolicyNotAttached ||
		reason == ReasonAPIKeySourceEmpty || reason == ReasonAuthPolicyNotAsServed
}

// a80Carried is the predicate of seedStoredAbove's A80 block: A80's two
// reasons, AND one carriedReason carries.
//
// The conjunction enforces ONE direction — everything seeded here is withdrawn
// by the -auth step on the way in — and that is the direction that fails
// silently: a reason seeded and not withdrawn survives the pass that
// re-derives it and never clears. It does NOT enforce the converse, and must
// not: GatewayAuthPolicy, ForeignTrafficPolicy and AuthPolicyNotAsServed are
// withdrawn too and are seeded by their own blocks. The conjunction therefore reduces to the
// disjunction today, and it is written this way so that dropping a reason from
// carriedReason drops it from the seed as well rather than splitting the two
// lists. TestSeedAndWithdrawAreTheSameSet is the pin.
func a80Carried(reason string) bool {
	return carriedReason(reason) &&
		(reason == ReasonServingRouteNotAccepted || reason == ReasonAuthPolicyNotAttached ||
			reason == ReasonAPIKeySourceEmpty)
}

// carried is c, as the last pass stored it, marked once as carried.
func carried(c metav1.Condition) metav1.Condition {
	if !strings.HasSuffix(c.Message, carriedNote) {
		c.Message += carriedNote
	}
	return c
}

// heldAbove reports whether this pass's PolicyApplyIncomplete is A75's
// hold, as reconcileGateway leaves it on a lost race.
func heldAbove(conds *conditionSet) bool {
	c, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete)
	return ok && c.Reason == ReasonGatewayAuthPolicy
}

// incompleteOrder is A75's order among PolicyApplyIncomplete's reasons that
// can stand together: the first is the condition's reason, and the message
// names every one. A reason not listed, a deadline's or a NACK's, keeps the
// condition's reason, and the others are appended to it.
// A80 appends its two AFTER GatewayAuthPolicy: neither can stand beside a
// transaction's reason, because neither is raised while a transaction that
// runs stages is in the slot, and AuthPolicyNotAttached cannot stand beside
// AuthPolicyMissing, which needs the policy to be absent.
//
// ServingRouteNotAccepted comes BEFORE AuthPolicyNotAttached, which reverses
// what A80 decided (A81). A80 put the route half last on the argument that
// leading with it "buys nothing, because the condition's message names every
// reason that stands either way" — and that rested on an untested assumption,
// that the two halves do not fire together. They do, in A80's own measured
// incident: renaming the Gateway's listener detaches the route, and
// agentgateway then writes the synthetic StatusSummary ancestor on
// <agent>-auth, so one pass reports both. Under A80's order all four
// conditions then opened with the policy half's "the route may be answering
// with no credential required" — announcing a security incident the same pass
// had refuted, over the real one, which is that nothing reaches the agent at
// all. An Agent nothing can reach is the cause to name first.
//
// Both can also stand beside ForeignTrafficPolicy and W1's GatewayAuthPolicy.
//
// A86's ApiKeySourceEmpty comes LAST. The four reasons that can stand beside
// it each make "every keyed request gets 401" false or unknown — a foreign or
// Gateway-level policy may widen the route, a refused route reaches nothing,
// a policy the Gateway reports broken may not be enforcing — and none of them
// depends on the key source, so each outranks it.
//
// Design 34's AuthPolicyNotAsServed comes just before ForeignTrafficPolicy, so
// that it leads every reason it can stand beside: the Agent's own policy is not
// the one that was served, whatever else targets the route. It never stands
// beside AuthPolicyMissing, which needs that policy to be absent.
var incompleteOrder = []string{ReasonAuthPolicyMissing, ReasonAuthPolicyNotAsServed, ReasonForeignTrafficPolicy,
	ReasonGatewayAuthPolicy, ReasonServingRouteNotAccepted, ReasonAuthPolicyNotAttached, ReasonAPIKeySourceEmpty}

func incompleteRank(reason string) int {
	for i, r := range incompleteOrder {
		if r == reason {
			return i
		}
	}
	return -1
}

// raiseIncomplete sets PolicyApplyIncomplete=True for reason, in
// incompleteOrder beside whatever this pass already raised.
func raiseIncomplete(conds *conditionSet, reason, msg string) {
	c, ok := conds.get(assaydv1alpha1.CondPolicyApplyIncomplete)
	switch {
	case !ok:
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, reason, msg)
	case incompleteRank(reason) >= 0 && incompleteRank(c.Reason) > incompleteRank(reason):
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, reason,
			msg+" | "+c.Reason+": "+c.Message)
	default:
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, c.Reason,
			c.Message+" | "+reason+": "+msg)
	}
}

// withholdInOrder makes reason the withhold for Ready when nothing withholds
// it yet, or when it outranks the one that does: Ready's reason follows
// incompleteOrder too (A75).
func withholdInOrder(out *gatewayOutcome, reason, msg string) {
	w := out.withhold
	if w == nil || (incompleteRank(reason) >= 0 && incompleteRank(w.reason) > incompleteRank(reason)) {
		out.withhold = &failure{reason, msg}
	}
}

// onlyAtTheAuthStep qualifies every advice to delete a policy at this Agent's
// own -auth name. A pass that stops earlier, on a pin or a run namespace, for as
// long as its cause lasts, writes nothing back, and a report can stand over such
// passes.
const onlyAtTheAuthStep = "Only a pass that reaches the -auth step writes it, so fix any other failure " +
	"this Agent reports before deleting anything"

// foreignHeadEnd ends the part of a ForeignTrafficPolicy message that says what
// was found. The advice follows it. v0.8.0 stored the same words, so the first
// pass after an upgrade can replace the advice of a message it carries.
const foreignHeadEnd = "by name and label. "

// foreignAdvice is what a ForeignTrafficPolicy report tells its reader to do,
// which turns on whether deleting a policy at this Agent's own -auth name makes
// the operator write its own there (issue #365).
func foreignAdvice(agent *assaydv1alpha1.Agent, runNS string, status *assaydv1alpha1.AgentStatus, atOwnName bool) string {
	const remove = "Remove it (design 03 §3.2)"
	if !atOwnName {
		return remove
	}
	name, _ := compiler.AuthPolicyName(agent.Name)
	own := fmt.Sprintf(". %s/%s sits at this Agent's own -auth name and does not carry its UID, so it is "+
		"not re-asserted. ", runNS, name)
	keep := func(why string) string {
		return "Remove any that is not at this Agent's own -auth name (design 03 §3.2)" + own +
			"Do not delete it on its own: " + why + ". Delete the Agent, then that policy, then create the " +
			"Agent again. This is an outage"
	}
	tx := authTransaction(status)
	// What would be written back is the transaction's target while one is in the
	// slot, and otherwise the Lock's, which is the digest on record.
	written := func() string {
		if tx != nil {
			return tx.TargetDigest
		}
		return status.Auth.AppliedDigest
	}
	switch {
	case tx != nil && tx.Kind == TxAdopt:
		return keep("the operator writes no policy while this Agent's Adopt is refused, so a published " +
			"route would be left with none")
	case !writesOwnPolicy(status):
		return remove
	case agent.Spec.External != nil:
		return keep("the operator writes no policy for an external Agent, so a published route would be " +
			"left with none of this Agent's")
	case !rendersDigest(agent, runNS, written()):
		return keep("this operator renders another policy than the one status.auth records, because of an " +
			"upgrade or a status restored under another UID, so nothing would be written back, and a " +
			"published route would be left with no policy of this Agent's")
	}
	return remove + own + "If it was this Agent's policy with its UID label removed, delete it: the operator " +
		"then writes this Agent's own policy there, for a served Agent by the Lock of a missing policy. " +
		onlyAtTheAuthStep
}

// rebuiltForeign is a stored ForeignTrafficPolicy message with the advice that is
// true now, keeping the causes and notes appended after the advice.
func rebuiltForeign(msg string, agent *assaydv1alpha1.Agent, runNS string, status *assaydv1alpha1.AgentStatus) string {
	head, rest, ok := strings.Cut(msg, foreignHeadEnd)
	if !ok {
		return msg
	}
	if _, beside, more := strings.Cut(rest, " | "); more {
		rest = " | " + beside
	} else {
		rest = ""
	}
	found, _, _ := strings.Cut(head, ": ")
	return head + foreignHeadEnd +
		foreignAdvice(agent, runNS, status, foreignAtOwnName(strings.Split(found, ", "), agent, runNS)) + rest
}

// reportForeign is §3.2's report of a `traffic` policy on this Agent's route
// that the operator did not emit: PolicyApplyIncomplete and GovernanceSkipped,
// both reason ForeignTrafficPolicy, naming each. It withholds Ready. It
// withdraws nothing and deletes nothing: a route not yet published is held by
// the transaction, which evaluates no probe while one stands, and a published
// route keeps serving (§3.2).
//
// A refused Adopt keeps GovernanceSkipped=CompilerUpgradeUnsupported, whose
// message is the only one that names that Agent's way out; the foreign policy
// is reported on PolicyApplyIncomplete there.
func reportForeign(agent *assaydv1alpha1.Agent, runNS string, status *assaydv1alpha1.AgentStatus,
	conds *conditionSet, out *gatewayOutcome) {
	if len(out.foreign) == 0 {
		return
	}
	msg := fmt.Sprintf("%s: a traffic policy the operator did not emit targets this Agent's route. "+
		"Two same-level traffic policies on one target resolve at random, per gateway replica and "+
		"per restart, so this Agent's -auth cannot be claimed while it stands, and no probe answer "+
		"is taken. A route not yet published is not published, a published route is not "+
		"withdrawn, and the operator never deletes it, because it is not this Agent's <agent>-auth "+
		"%s%s", strings.Join(out.foreign, ", "), foreignHeadEnd,
		foreignAdvice(agent, runNS, status, foreignAtOwnName(out.foreign, agent, runNS)))
	// One condition carries every failing path (§3.3.1), in A75's order.
	raiseIncomplete(conds, ReasonForeignTrafficPolicy, msg)
	if tx := authTransaction(status); tx == nil || tx.Kind != TxAdopt {
		conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonForeignTrafficPolicy, msg)
	}
	withholdInOrder(out, ReasonForeignTrafficPolicy, msg)
	if auth := status.Auth; auth != nil && (auth.Mode != "" ||
		(auth.Transaction != nil && (auth.Transaction.Kind == TxAdopt || auth.Transaction.Kind == TxLock))) {
		out.served = true
	}
}

// writesOwnPolicy reports whether the operator writes this Agent's own
// `<agent>-auth` once a foreign policy at that name goes: an Agent served
// under apikey, whose missing policy the Lock re-creates, or a Create or Lock
// to apikey in flight. A served auth: none Agent has no policy to write, so
// the recovery is not offered to it (the fourth review of slice PR 5).
func writesOwnPolicy(status *assaydv1alpha1.AgentStatus) bool {
	auth := status.Auth
	if auth == nil {
		return false
	}
	if auth.Mode == string(compiler.AuthModeAPIKey) {
		return true
	}
	tx := auth.Transaction
	return tx != nil && (tx.Kind == TxCreate || tx.Kind == TxLock) &&
		tx.TargetMode == string(compiler.AuthModeAPIKey)
}

// gatewayStep is reconcileGateway's body: what every pass reads before the
// -auth step, and the step.
func (r *AgentReconciler) gatewayStep(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS string, status *assaydv1alpha1.AgentStatus, conds *conditionSet, desire authDesire,
) (gatewayOutcome, error) {
	var out gatewayOutcome
	if !r.Gateway.Enabled {
		// Nothing is emitted, and nothing is SWEPT either. Design 03 §3.1 says a
		// `true → false` transition first runs §5's reverse-order teardown; that
		// teardown is NOT implemented, so a route left behind by an install that
		// was once enabled stays until the operator is re-enabled or a human
		// removes it.
		return out, nil
	}
	name, err := compiler.ServingRouteName(agent.Name)
	if err != nil {
		return out, err
	}

	// A pass acts on status.auth, so it must be the live one. The Agent was read
	// through the cache, and a cache that has not yet seen this operator's own
	// last status write would send this pass back a stage: a route just
	// published would be stripped again, or a refused Adopt read as absent.
	// Nothing is written on a stale read; the queue brings the pass back.
	if err := r.requireFreshAgent(ctx, agent); err != nil {
		return out, err
	}
	// Listed live, every pass: the watch cache holds only policies carrying
	// assayd.dev/agent, and a foreign policy is exactly one it may not hold.
	foreign, err := r.policyReads().foreignTrafficPolicies(ctx, agent, runNS, name)
	if err != nil {
		return out, err
	}
	out.foreign = foreign
	res, err := r.authStep(ctx, agent, runNS, name, status, conds, desire, out)
	res.foreign = foreign
	return res, err
}

// authStep decides which -auth case applies and runs it.
func (r *AgentReconciler) authStep(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, desire authDesire, out gatewayOutcome,
) (gatewayOutcome, error) {
	recorded, tx := recordOf(status)

	if tx != nil && tx.Kind == TxAdopt {
		// K2 (§3.3.3, ADR-0034 Amendment 4): a desired apikey beside a
		// refusedMode that is not apikey is an owner's edit observed since the
		// refusal, which is the consent the refusal lacked. It becomes a J2
		// Lock, entered only for a target that compiles (§3.3.1).
		if k2Consent(tx, agent) && desire.compiles() && status.ActiveRevision != "" {
			return r.enterLock(ctx, agent, runNS, name, status, conds, out, desire)
		}
		return r.refuseAdopt(ctx, agent, runNS, name, status, conds, desire)
	}
	if tx == nil && recorded == "" {
		// Adopt's trigger (§3.3.3): a PUBLISHED serving route and nothing in
		// status.auth. A route an operator without a compiler published, or one
		// whose status was lost. It is refused: no policy, and the route keeps
		// following promotion as the shipped emitter kept it. Checked before the
		// compile failure, because `Adopt` compiles nothing and outranks it
		// (§3.4.4). The refusal is recorded, so that deleting the route is not
		// an exit from it.
		// Read live: a cached copy of a route an abandonment has just deleted
		// would read as Adopt, and Adopt re-creates it published with no policy
		// (slice PR 5's second review).
		existing, err := r.liveServingRoute(ctx, agent, runNS, name)
		if err != nil {
			return out, err
		}
		if existing != nil && routePublished(existing) {
			return r.refuseAdopt(ctx, agent, runNS, name, status, conds, desire)
		}
	}

	// Abandonment (§3.3.3): an unfinished spec-driven `Create`, or a J2 or K2
	// `Lock`, whose target mode no longer equals the desired mode. Never a
	// re-creation, whose target is status.auth's.
	abandonedLock := false
	if tx != nil && abandons(status.Auth, desiredModeName(agent)) {
		wasLock := tx.Kind == TxLock
		res, cont, err := r.abandon(ctx, agent, runNS, name, status, conds, out, desire)
		if err != nil || !cont {
			return res, err
		}
		abandonedLock = wasLock
		recorded, tx = recordOf(status)
	}

	inFlight := ""
	if tx != nil && tx.Kind == TxCreate {
		inFlight = tx.TargetMode
	}
	if fails := compileFailures(desire, recorded, inFlight); len(fails) > 0 {
		if abandonedLock && fails[0].reason == ReasonAuthInputAbsent {
			policy, _ := compiler.AuthPolicyName(agent.Name)
			// "Deleted" only when it is gone. A policy at the name that is not
			// this Agent's was left by the name-and-label rule, and it may still
			// be enforcing on the route (slice PR 5's third review).
			remains, err := r.authPolicyPresent(ctx, agent, runNS)
			if err != nil {
				return out, err
			}
			if remains {
				fails[0].message += fmt.Sprintf(". The Lock to apikey was abandoned before it was proved. "+
					"%s/%s is still there and is not this Agent's: it does not carry this Agent's UID, so "+
					"it was not deleted, and it may still be enforcing on this route, which status "+
					"records as unauthenticated. Remove it (design 03 §3.2, §3.3.3)", runNS, policy)
			} else {
				fails[0].message += fmt.Sprintf(". The Lock to apikey was abandoned before it was proved, "+
					"and %s was deleted, so this route serves UNAUTHENTICATED again, whether or not the "+
					"gateway had taken the policy (design 03 §3.3.3)", policy)
			}
		}
		conds.set(assaydv1alpha1.CondPolicyCompileFailed, metav1.ConditionTrue, fails[0].reason,
			joinFailures(fails))
		out.withhold = &failure{fails[0].reason, joinFailures(fails)}
		out.served = recorded != ""
	}

	switch {
	case tx != nil && tx.Kind == TxCreate:
		return r.runCreate(ctx, agent, runNS, name, status, conds, out)
	case tx != nil && tx.Kind == TxLock:
		// A Lock that re-creates a missing policy, or J2's or K2's.
		return r.runLock(ctx, agent, runNS, name, status, conds, out)
	case tx != nil:
		// Nothing here writes another kind, and nothing here knows how to finish
		// one. Leaving everything as found, loudly, is the one safe answer.
		return out, fmt.Errorf("status.auth.transaction is a %s, which this operator does not run; "+
			"the route and the policy are left as they are", tx.Kind)
	case recorded == string(compiler.AuthModeNone) && desire.compiles() &&
		desire.target.Mode == compiler.AuthModeAPIKey && status.ActiveRevision != "":
		// J2 (§3.3.1, ADR-0034 Amendment 2): a served `auth: none` Agent edited
		// to apikey is locked in place.
		return r.enterLock(ctx, agent, runNS, name, status, conds, out, desire)
	case recorded != "":
		res, err := r.reconcileServed(ctx, agent, runNS, name, status, conds, out)
		if tx := authTransaction(status); err == nil && tx != nil && tx.Kind == TxCreate {
			// A route re-create began in this pass, after the compile failure
			// was judged: say what is true now, that the route is unpublished
			// (§3.3.3), and not that it keeps serving.
			if fails := compileFailures(desire, recorded, tx.TargetMode); len(fails) > 0 {
				conds.set(assaydv1alpha1.CondPolicyCompileFailed, metav1.ConditionTrue, fails[0].reason,
					joinFailures(fails))
				res.withhold = &failure{fails[0].reason, joinFailures(fails)}
			}
		}
		return res, err
	}

	// Never served. A transaction is entered only for a target that compiles
	// (§3.3.1), and only once a revision serves, because `Publishing` needs one
	// and a deadline that ran on a slow image pull would name the wrong cause.
	if !desire.compiles() || status.ActiveRevision == "" {
		if err := r.collectRoutes(ctx, agent, runNS, ""); err != nil {
			return out, err
		}
		why := "no revision of this Agent is serving yet"
		if !desire.compiles() {
			why = "this Agent's serving route does not compile, so no route is prepared for it"
		}
		st, reason, msg := vacuousGovernance(why)
		conds.set(assaydv1alpha1.CondGovernanceSkipped, st, reason, msg)
		return out, nil
	}

	// Truncated to the second, which is what metav1.Time keeps, so the
	// recorded deadline and the one in memory are the same instant.
	deadline := metav1.NewTime(time.Now().Add(r.authDeadline()).Truncate(time.Second))
	tx = &assaydv1alpha1.AuthTransaction{
		Kind:         TxCreate,
		TargetMode:   string(desire.target.Mode),
		TargetDigest: desire.target.Digest,
		Stage:        StagePreparingRoute,
		Deadline:     &deadline,
	}
	if desire.target.Mode == compiler.AuthModeNone {
		// `none` has no policy to prepare for: it is published at once, with
		// its marker (§3.3.1). It is still a recorded `Create`, so that a crash
		// after the route write re-enters it rather than reading as `Adopt`.
		tx.Stage = StagePublishing
	}
	if status.Auth == nil {
		status.Auth = &assaydv1alpha1.AuthStatus{}
	}
	status.Auth.Transaction = tx
	// Recorded BEFORE the route is written, so a crash between the two leaves a
	// `Create` with no route, which re-enters at its first stage (§3.3.3). An
	// abandonment earlier in this pass is replaced by this Create in this same
	// update (§3.3.3, "What runs next").
	if err := r.persistStatus(ctx, agent, status); err != nil {
		return out, err
	}
	return r.runCreate(ctx, agent, runNS, name, status, conds, out)
}

// recordOf is status.auth's recorded mode and its transaction.
func recordOf(status *assaydv1alpha1.AgentStatus) (string, *assaydv1alpha1.AuthTransaction) {
	if status.Auth == nil {
		return "", nil
	}
	return status.Auth.Mode, status.Auth.Transaction
}

// isReCreation is §3.3's classification, read from stored fields only: a
// `Create` while status.auth records a mode, or a `Lock` whose targetMode
// equals the recorded mode. A J2 Lock targets apikey over a recorded none, and
// a K2 Lock has no recorded mode, so neither is one.
func isReCreation(auth *assaydv1alpha1.AuthStatus) bool {
	if auth == nil || auth.Transaction == nil || auth.Mode == "" {
		return false
	}
	tx := auth.Transaction
	return tx.Kind == TxCreate || (tx.Kind == TxLock && tx.TargetMode == auth.Mode)
}

// abandons is §3.3.3's "When": an unfinished `Create` or J2/K2 `Lock` whose
// target mode no longer equals the desired mode. Re-creations never are.
func abandons(auth *assaydv1alpha1.AuthStatus, desiredMode string) bool {
	if auth == nil || auth.Transaction == nil || isReCreation(auth) {
		return false
	}
	tx := auth.Transaction
	// A record with no target is not a transaction this operator entered: it
	// is left as found, loudly, and nothing is deleted or published for it.
	if (tx.Kind != TxCreate && tx.Kind != TxLock) || tx.TargetMode == "" {
		return false
	}
	return tx.TargetMode != desiredMode
}

// k2Consent is K2's test (§3.3.3): the desired mode is apikey and the refused
// Adopt's refusedMode is not, so a reconcile has observed the Agent under
// another mode since the refusal and its owner has moved it to apikey.
func k2Consent(tx *assaydv1alpha1.AuthTransaction, agent *assaydv1alpha1.Agent) bool {
	return desiredModeName(agent) == string(compiler.AuthModeAPIKey) &&
		tx.RefusedMode != "" && tx.RefusedMode != string(compiler.AuthModeAPIKey)
}

// ReasonAuthAbandonWaiting is PolicyApplyIncomplete's reason while an
// abandoned transaction's policy delete has returned and the object is still
// held by a finalizer: status keeps the transaction until it is gone.
const ReasonAuthAbandonWaiting = "AuthAbandonWaiting"

// abandon is §3.3.3's abandonment. It returns cont=true when the pass should
// go on to whatever the desired spec now calls for, with status.auth already
// returned to the recorded state; the successor is entered in the same status
// update where it writes one (a `Create`), or the recorded state was persisted
// here where it does not (J2's `none`, a never-served Agent now uncompilable).
//
// Order, each step before the next:
//   - a `Create`'s route loses its backendRefs, and is deleted when the new
//     desired serving route does not compile, because no prepared route exists
//     while it does not (§3.3.1);
//   - the policy the transaction wrote (`written`) is deleted, by §3.2's
//     name-and-label rule. `status.auth` never recorded it as served, so it is
//     the transaction's own. Nothing else is deleted;
//   - the status update. For a `Lock` it comes AFTER the delete, so a crash
//     between them re-runs the abandonment with the Lock still in the slot,
//     and status never says open while an operator-written policy may still
//     lock the route (A67).
func (r *AgentReconciler) abandon(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome, desire authDesire,
) (gatewayOutcome, bool, error) {
	tx := status.Auth.Transaction
	log.FromContext(ctx).Info("abandoning an unfinished -auth transaction: the desired mode changed "+
		"(design 03 §3.3.3)", "kind", tx.Kind, "stage", tx.Stage, "target", tx.TargetMode,
		"desired", desiredModeName(agent), "written", tx.Written)
	if tx.Kind == TxCreate {
		// Read live: a cached "gone" would skip the strip and let the policy go
		// while the route still carried backends (slice PR 5's second review).
		rt, err := r.liveServingRoute(ctx, agent, runNS, name)
		if err != nil {
			return out, false, err
		}
		if rt != nil && routePublished(rt) {
			// First, whatever the new mode: the route loses its backendRefs
			// before anything else goes, so it never carries backends with no
			// policy, even while a delete of it is held (§3.3.3). Stripped on the
			// object the live read returned: through the cache, a route the
			// cache does not hold yet would turn the strip into a create that
			// the API server refuses (slice PR 5's third review).
			stripped := rt.DeepCopy()
			for i := range stripped.Spec.Rules {
				stripped.Spec.Rules[i].BackendRefs = nil
			}
			if err := r.Update(ctx, stripped); err != nil {
				return out, false, fmt.Errorf("strip route %s in %s before the abandonment removes "+
					"anything: %w", name, runNS, err)
			}
			rt = stripped
		}
		if rt != nil && !desire.compiles() {
			// No prepared route exists while the serving route does not compile
			// (§3.3.1), so it is deleted, and the abandonment waits until a live
			// read says it is gone. Until then status.auth keeps the Create: an
			// empty record beside a route still in the API is Adopt's trigger,
			// and Adopt would publish that route again with no policy.
			if rt.DeletionTimestamp.IsZero() {
				uid := rt.UID
				if err := r.Delete(ctx, rt, client.Preconditions{UID: &uid}); err != nil &&
					!apierrors.IsNotFound(err) {
					return out, false, fmt.Errorf("delete route %s in %s: %w", name, runNS, err)
				}
			}
			still, err := r.liveServingRoute(ctx, agent, runNS, name)
			if err != nil {
				return out, false, err
			}
			if still != nil {
				return abandonWaiting(conds, out, status, tx, agent, heldBy("HTTPRoute", still)), false, nil
			}
		}
	}
	if tx.Written {
		waiting, err := r.deleteAuthPolicy(ctx, agent, runNS)
		if err != nil {
			return out, false, &gatewayError{reason: ReasonPolicyWriteFailed, err: err}
		}
		if waiting != "" {
			return abandonWaiting(conds, out, status, tx, agent, waiting), false, nil
		}
	}
	switch {
	case tx.Kind == TxLock && status.Auth.Mode == "":
		// K2's: the refused Adopt, with refusedMode the new desired mode, in the
		// update that replaces the Lock (A66).
		res, err := r.refuseAdopt(ctx, agent, runNS, name, status, conds, desire)
		return res, false, err
	case tx.Kind == TxLock:
		// J2's: the recorded `none`. The route kept its backendRefs and its
		// marker throughout, because only Served removes the marker.
		kept := storedClaims(agent)
		status.Auth = &assaydv1alpha1.AuthStatus{Mode: status.Auth.Mode}
		// A80's claim store survives the assignment: nothing in an abandonment
		// read the route or the policy, so there is no explicit not-broken
		// tuple to clear it with (A81).
		kept.writeTo(status)
		if err := r.persistStatus(ctx, agent, status); err != nil {
			return out, false, err
		}
		return out, true, nil
	default:
		// A never-served Create's recorded state is an unpublished route and
		// nothing in status.auth. Its successor is entered by the caller, in the
		// update that writes it. With none to enter, the empty record is
		// written here, only once a live read found the route gone, and Adopt's
		// trigger reads the route live too, so a route this abandonment deleted
		// cannot come back as Adopt's.
		status.Auth = nil
		if !desire.compiles() {
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, false, err
			}
		}
		return out, true, nil
	}
}

// abandonWaiting is an abandonment that must wait for an object it removes:
// a route or a policy whose delete a finalizer holds. The transaction stays
// in the slot, PolicyApplyIncomplete says what it waits for, and the pass
// rechecks every 30 s, as teardown does (A70).
func abandonWaiting(conds *conditionSet, out gatewayOutcome, status *assaydv1alpha1.AgentStatus,
	tx *assaydv1alpha1.AuthTransaction, agent *assaydv1alpha1.Agent, waiting string) gatewayOutcome {
	msg := fmt.Sprintf("the -auth %s to %s is abandoned, because the desired mode is now %s, and what "+
		"it must remove is not gone yet: %s. status.auth keeps the transaction until it is (design 03 "+
		"§3.3.3)", tx.Kind, tx.TargetMode, desiredModeName(agent), waiting)
	conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, ReasonAuthAbandonWaiting, msg)
	if out.withhold == nil {
		out.withhold = &failure{ReasonAuthAbandonWaiting, msg}
	}
	out.served = status.Auth.Mode != "" || tx.Kind == TxLock
	out.requeue = 30 * time.Second
	return out
}

// foreignAtOwnName reports whether a policy at this Agent's -auth name is
// foreign: it does not carry this Agent's UID, so by §3.2's name-and-label
// rule it is not this Agent's, and it is neither taken over nor deleted.
func foreignAtOwnName(foreign []string, agent *assaydv1alpha1.Agent, runNS string) bool {
	own, err := compiler.AuthPolicyName(agent.Name)
	if err != nil {
		return false
	}
	for _, f := range foreign {
		if f == runNS+"/"+own {
			return true
		}
	}
	return false
}

// ownNameHeld is what a transaction waits on while a policy at its -auth name
// is not its own.
const ownNameHeld = "a policy at this Agent's -auth name does not carry this Agent's UID, so by the " +
	"name-and-label rule it is not this Agent's: it is neither taken over nor deleted, and nothing is " +
	"written until it is removed (design 03 §3.2)"

// enterLock records J2's `Lock`, or K2's, which replaces a refused Adopt's
// record: `{kind: Lock, targetMode: apikey, targetDigest}` from the spec, at
// `ProbingBefore`, with its deadline. K2 records no mode (§3.3.3).
func (r *AgentReconciler) enterLock(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome, desire authDesire,
) (gatewayOutcome, error) {
	deadline := metav1.NewTime(time.Now().Add(r.authDeadline()).Truncate(time.Second))
	tx := &assaydv1alpha1.AuthTransaction{Kind: TxLock, TargetMode: string(compiler.AuthModeAPIKey),
		TargetDigest: desire.target.Digest, Stage: StageProbingBefore, Deadline: &deadline}
	if status.Auth == nil || status.Auth.Mode == "" {
		// K2's, over a refused `Adopt`: the claim store survives, for the
		// reason the abandonment gives — nothing here read either object
		// (A81). The other arm keeps the record and so keeps the flags.
		kept := storedClaims(agent)
		status.Auth = &assaydv1alpha1.AuthStatus{Transaction: tx}
		kept.writeTo(status)
	} else {
		status.Auth.Transaction = tx
	}
	if err := r.persistStatus(ctx, agent, status); err != nil {
		return out, err
	}
	return r.runLock(ctx, agent, runNS, name, status, conds, out)
}

func (r *AgentReconciler) authDeadline() time.Duration {
	if r.AuthDeadline > 0 {
		return r.AuthDeadline
	}
	return AuthTransactionDeadline
}

// persistStatus writes status.auth NOW, ahead of the write it authorizes.
//
// Only status.auth: the rest of the pass's status is written at its end, with
// the conditions that go with it. Writing it here would publish, for
// instance, a phase of Ready beside the previous pass's conditions, for an
// Agent whose route is not published yet.
//
// And the record must be KEPT. The chart ships the CRD under crds/, which
// `helm upgrade` never updates, and an Agent CRD from before slice PR 1 prunes
// status.auth without an error. A transaction that cannot keep its record
// re-enters from nothing on every pass, and a route it published reads as
// Adopt's on the next one. So a record that did not come back stops the pass
// before the write it was meant to authorize.
func (r *AgentReconciler) persistStatus(ctx context.Context, agent *assaydv1alpha1.Agent,
	status *assaydv1alpha1.AgentStatus) error {
	next := agent.Status.DeepCopy()
	next.Auth = status.Auth.DeepCopy()
	if err := r.writeStatus(ctx, agent, next); err != nil {
		return err
	}
	if !authKept(status.Auth, agent.Status.Auth) {
		return &gatewayError{reason: ReasonAuthRecordNotKept, err: fmt.Errorf("status.auth was " +
			"written and did not come back: the Agent CRD installed on this cluster does not carry " +
			"it, and prunes it without an error. `helm upgrade` never updates a chart's crds/, so " +
			"apply this release's charts/assayd/crds/ with kubectl. Nothing is written to the " +
			"gateway until the record is kept")}
	}
	return nil
}

// authKept reports whether the fields that decide the next pass came back.
func authKept(want, got *assaydv1alpha1.AuthStatus) bool {
	if want == nil {
		return got == nil
	}
	if got == nil || got.Mode != want.Mode || (want.Transaction == nil) != (got.Transaction == nil) {
		return false
	}
	// A80's claim store decides what the NEXT pass holds, so a CRD that prunes
	// it is refused exactly as a lost mode is. Without this the hold degrades
	// silently to the fail-open behaviour it exists to prevent: the chart ships
	// the CRD under crds/, which `helm upgrade` never updates.
	if got.RouteRefused != want.RouteRefused || got.PolicyUnattached != want.PolicyUnattached {
		return false
	}
	if w, g := want.Transaction, got.Transaction; w != nil &&
		(g.Kind != w.Kind || g.Stage != w.Stage || g.Written != w.Written || g.TargetMode != w.TargetMode) {
		return false
	}
	return true
}

// requireFreshAgent reads the Agent through the uncached reader and refuses a
// pass whose cached copy is older.
func (r *AgentReconciler) requireFreshAgent(ctx context.Context, agent *assaydv1alpha1.Agent) error {
	var live assaydv1alpha1.Agent
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(agent), &live); err != nil {
		return fmt.Errorf("read agent %s/%s live: %w", agent.Namespace, agent.Name, err)
	}
	if live.ResourceVersion != agent.ResourceVersion {
		return fmt.Errorf("agent %s/%s: %w (cached %s, live %s)", agent.Namespace, agent.Name,
			errStaleAgent, agent.ResourceVersion, live.ResourceVersion)
	}
	return nil
}

// errStaleAgent is a pass that read an older Agent than the API server holds.
// It changes no condition: the next pass reads the current one.
var errStaleAgent = errors.New("the cached Agent is older than the live one; retrying")

// runCreate advances a `Create` as far as it can in one pass, and returns
// when a stage waits. Every stage's status update precedes the write it
// authorizes. The loop is bounded, so a write that does not keep can only
// requeue, never spin.
func (r *AgentReconciler) runCreate(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
) (gatewayOutcome, error) {
	tx := status.Auth.Transaction
	target, err := createTarget(agent, runNS, tx)
	if err != nil {
		return out, err
	}
	rev, revDigest := status.ActiveRevision, status.ActiveRevisionDigest
	now := time.Now()
	deadlinePassed := tx.Deadline != nil && !now.Before(tx.Deadline.Time)
	var unmet string
	published, held := false, false
	var above gatewayAuth
	requeue := time.Duration(0)
	policyName, _ := compiler.AuthPolicyName(agent.Name)

	for step := 0; ; step++ {
		if step == 12 {
			unmet = "the transaction moved back and forth without settling in one pass; a write " +
				"it made did not keep"
			requeue = AuthProbeInterval
			break
		}
		stage := tx.Stage
		if stage == StagePreparingRoute {
			if _, _, err := r.ensureServingRoute(ctx, agent, runNS, rev, revDigest, name,
				routePublicationFor(status.Auth)); err != nil {
				return out, err
			}
			if err := r.collectRoutes(ctx, agent, runNS, name); err != nil {
				return out, err
			}
			// `written` is set in the update that ENTERS ApplyingPolicies, before
			// the write, so a crash between the two reads as written (§3.3).
			tx.Stage, tx.Written = StageApplyingPolicies, true
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
			continue
		}
		if stage == StageApplyingPolicies {
			if foreignAtOwnName(out.foreign, agent, runNS) {
				unmet, requeue = ownNameHeld, AuthProbeInterval
				break
			}
			// Every entry repeats the write, a re-entry included: it is
			// create/update over owned fields, so a write that already landed is
			// a no-op, and a crash before it landed cannot skip it (§3.3.3).
			if _, err := r.ensureAuthPolicy(ctx, agent, target.Policy); err != nil {
				return out, &gatewayError{reason: ReasonPolicyWriteFailed, err: err}
			}
			tx.Stage = StageConverging
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
			continue
		}
		if stage == StageConverging || stage == StageProbingAfter {
			// The prepared route and the written policy must still be what
			// this transaction wrote. A route that is gone re-enters at
			// PreparingRoute, and a policy that is gone or changed re-enters
			// at the write: nothing past ApplyingPolicies writes a policy.
			rt, created, err := r.ensureServingRoute(ctx, agent, runNS, rev, revDigest, name,
				routePublicationFor(status.Auth))
			if err != nil {
				return out, err
			}
			policy, intact, err := r.authPolicyIntact(ctx, agent, runNS, target)
			if err != nil {
				return out, err
			}
			if created || !intact {
				tx.Stage = StageApplyingPolicies
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			if n := r.freshNack(ctx, agent, runNS, policy, &out); n != "" {
				// A NACK returns the machine to Converging and advances
				// nothing (§3.3).
				out.nack, unmet = n, n
				if stage != StageConverging {
					tx.Stage = StageConverging
					if err := r.persistStatus(ctx, agent, status); err != nil {
						return out, err
					}
				}
				requeue = AuthProbeInterval
				break
			}
			if stage == StageConverging {
				ok, why := routeConverged(rt, r.Gateway)
				if ok {
					ok, why = policyConverged(policy, r.Gateway)
				}
				if !ok {
					unmet = why
					break
				}
				tx.Stage = StageProbingAfter
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			// A75: the Gateway is read on every ProbingAfter pass, so the hold
			// is reported, and cleared, from what stands now, whatever the probe
			// answers; and it is read again after a 401, and only that second
			// read can let the 401 through.
			host := r.Gateway.Hostname(agent.Name, agent.Namespace)
			above = r.policyReads().gatewayAuthPolicies(ctx, host)
			held = above.stands()
			out.aboveRead = true
			if held {
				out.aboveHold = above.holdMessage(r.Gateway, runNS, policyName, false)
			}
			if len(out.foreign) > 0 {
				// A foreign traffic policy could answer the 401 as well as
				// this Agent's, at random: no answer is taken, and the route
				// is not published while it stands (§3.2).
				unmet = "a traffic policy the operator did not emit targets the route, so no probe " +
					"answer is taken: " + strings.Join(out.foreign, ", ")
				if held {
					unmet += "; and " + above.holdMessage(r.Gateway, runNS, policyName, false)
				}
				requeue = AuthProbeInterval
				break
			}
			answer, perr := r.probeAgent(ctx, agent)
			tx.Probe = &assaydv1alpha1.AuthProbe{}
			if perr == nil {
				code := int32(answer.Code)
				tx.Probe.After = &code
			}
			// A route with no backend answers 500, never 401, so a 401 here is
			// the route's -auth, on the replica that answered (§3.3.3), unless
			// something on the Gateway answered it (A75). It is credited only
			// when both of this pass's reads are clean: the one before the
			// probe, and one AFTER the answer, which sees any policy written
			// before the 401 it could have caused. What both miss is a policy
			// written after the first read and deleted before the second, and
			// one deleted whose removal the proxy has not applied yet, for a
			// window nothing here measures.
			got401 := perr == nil && answer.Code == 401
			if got401 {
				again := r.policyReads().gatewayAuthPolicies(ctx, host)
				if again.stands() || !held {
					above = again
				}
				held = held || again.stands()
				if held {
					out.aboveHold = above.holdMessage(r.Gateway, runNS, policyName, true)
				}
			}
			if got401 && !held {
				tx.Stage = StagePublishing
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
			unmet = describeProbe(agent, answer, perr)
			switch {
			case held && got401:
				unmet = above.holdMessage(r.Gateway, runNS, policyName, true)
			case held:
				unmet += "; and " + above.holdMessage(r.Gateway, runNS, policyName, false)
			}
			requeue = AuthProbeInterval
			if deadlinePassed {
				requeue = CardRetryInterval
			}
			break
		}
		if stage == StagePublishing {
			if target.Mode == compiler.AuthModeAPIKey {
				_, intact, err := r.authPolicyIntact(ctx, agent, runNS, target)
				if err != nil {
					return out, err
				}
				if !intact {
					// Back to the start: the route loses its backendRefs before the
					// policy is written again, so it never carries traffic under a
					// policy the probe did not see.
					tx.Stage = StagePreparingRoute
					if err := r.persistStatus(ctx, agent, status); err != nil {
						return out, err
					}
					continue
				}
			}
			if rev == "" {
				unmet = "no revision of this Agent is serving, so there is no backend to publish"
				break
			}
			if len(out.foreign) > 0 {
				// §3.2: a route not yet published is not published while a foreign
				// traffic policy stands, whichever stage saw it: a 401 taken
				// before it landed, or a none route, which runs no probe. One
				// already published is not withdrawn (slice PR 5's review).
				cur, err := r.currentServingRoute(ctx, agent, runNS, name)
				if err != nil {
					return out, err
				}
				if cur != nil && routePublished(cur) {
					// This stage already published it: it is not withdrawn, and
					// the messages must not say it is unpublished.
					published = true
					unmet = "a traffic policy the operator did not emit targets the route, which is " +
						"published and is not withdrawn; the Create does not reach Served while it " +
						"stands: " + strings.Join(out.foreign, ", ")
				} else {
					unmet = "a traffic policy the operator did not emit targets the route, so it is not " +
						"published: " + strings.Join(out.foreign, ", ")
				}
				requeue = AuthProbeInterval
				break
			}
			// An API-key route that is gone re-enters at PreparingRoute.
			// Re-created here it would carry backends at once, on an object no
			// probe has seen refuse (§3.3: "at PreparingRoute when it does not"
			// exist). A `none` route has no policy and no probe, and is
			// published at once, re-created or not (§3.3.1).
			current, err := r.currentServingRoute(ctx, agent, runNS, name)
			if err != nil {
				return out, err
			}
			if current == nil && target.Mode == compiler.AuthModeAPIKey {
				tx.Stage = StagePreparingRoute
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			rt, _, err := r.ensureServingRoute(ctx, agent, runNS, rev, revDigest, name,
				routePublicationFor(status.Auth))
			if errors.Is(err, errRouteGone) {
				// Gone between the check above and the write: re-prepared, never
				// created published.
				tx.Stage = StagePreparingRoute
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			if err != nil {
				return out, err
			}
			if err := r.collectRoutes(ctx, agent, runNS, name); err != nil {
				return out, err
			}
			published = true
			if ok, why := routeConverged(rt, r.Gateway); !ok {
				unmet = "the published route has not converged: " + why
				break
			}
			return r.recordServed(ctx, agent, runNS, target, status, conds, out)
		}
		return out, fmt.Errorf("status.auth.transaction is a Create in stage %q, which this "+
			"operator does not know", stage)
	}

	// Waiting.
	unmet += out.nackNote
	if requeue == 0 {
		requeue = CardRetryInterval
		if !deadlinePassed {
			// Positive: `now` is before the deadline, by the same reading.
			requeue = tx.Deadline.Sub(now) + time.Second
		}
	}
	out.requeue = requeue
	if status.Auth.Mode != "" {
		// A re-create: this Agent was serving (§3.3.1's aggregation).
		out.served = true
	}
	msg := fmt.Sprintf("the Create of this Agent's -auth (target %s) is in stage %s: %s",
		tx.TargetMode, tx.Stage, unmet)
	if deadlinePassed || out.nack != "" {
		// A NACK raises the condition at once, not at the deadline (§3.3).
		full := msg + ". The route stays unpublished, and the transaction keeps working (design 03 §3.3.3)"
		if deadlinePassed {
			full = fmt.Sprintf("%s. Its deadline, %s, has passed. The route stays unpublished, and "+
				"the transaction keeps working. Read the route's and the policy's status, and the "+
				"Gateway's Warning Events (design 03 §3.3.3)", msg, tx.Deadline.UTC().Format(time.RFC3339))
		}
		if published {
			full = fmt.Sprintf("%s. The transaction keeps working (design 03 §3.3.3)", msg)
			if deadlinePassed {
				full = fmt.Sprintf("%s. Its deadline, %s, has passed. The transaction keeps working "+
					"(design 03 §3.3.3)", msg, tx.Deadline.UTC().Format(time.RFC3339))
			}
		}
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue,
			ReasonAuthEnforcementUnverified, full)
		if out.withhold == nil {
			out.withhold = &failure{ReasonAuthEnforcementUnverified, full}
		}
	} else if held {
		// A75: raised at once, not at the deadline, because nothing but the
		// policy's removal lets the Create go on.
		full := msg + ". The route stays prepared and unpublished, and the Create holds in " +
			"ProbingAfter until it goes (design 03 §3.3.3)"
		raiseIncomplete(conds, ReasonGatewayAuthPolicy, full)
		withholdInOrder(&out, ReasonGatewayAuthPolicy, full)
	} else if !published && out.withhold == nil {
		out.withhold = &failure{ReasonAuthEnforcementPending, msg + ". The route is not " +
			"published until an anonymous request through it gets 401 (design 03 §3.3.3)"}
	}
	var st metav1.ConditionStatus
	var reason, gmsg string
	switch {
	case published && target.Mode == compiler.AuthModeNone:
		st, reason, gmsg = governanceFor(servedRecord(agent, runNS, target))
	case published:
		st, reason, gmsg = metav1.ConditionFalse, ReasonAuthVerifiedOnOneReplica, "this Agent's route "+
			"is published under the operator's -auth policy, after an anonymous request through it "+
			"got 401 on the gateway replica that answered, and the published route has not "+
			"converged at the control plane yet (design 03 §3.3.3, H2)"
	default:
		st, reason, gmsg = vacuousGovernance("this Agent's route is prepared and not yet published, " +
			"in the Create's stage " + tx.Stage)
	}
	conds.set(assaydv1alpha1.CondGovernanceSkipped, st, reason, gmsg)
	return out, nil
}

// createTarget re-renders the transaction's recorded target. It is the
// recorded one, never the spec's: a transaction is keyed on its target
// (§3.3), so an edit that changes the desired mode does not change what an
// unfinished `Create` applies. Abandoning it is the next change's (§3.3.3).
func createTarget(agent *assaydv1alpha1.Agent, runNS string, tx *assaydv1alpha1.AuthTransaction) (compiler.AuthTarget, error) {
	switch compiler.AuthMode(tx.TargetMode) {
	case compiler.AuthModeNone:
		return compiler.AuthTarget{Mode: compiler.AuthModeNone}, nil
	case compiler.AuthModeAPIKey:
		policy, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: agent.Name,
			AgentNamespace: agent.Namespace, AgentUID: agent.UID, RunNamespace: runNS})
		if err != nil {
			return compiler.AuthTarget{}, err
		}
		digest, err := compiler.Digest(policy)
		if err != nil {
			return compiler.AuthTarget{}, err
		}
		if digest != tx.TargetDigest {
			// Design 03 A69 left this comparison to PR 4: a status restored
			// under a new Agent UID records a digest no policy the compiler
			// renders can equal. The recorded target wins, so nothing is written.
			return compiler.AuthTarget{}, &gatewayError{reason: ReasonAuthTargetUnrenderable,
				err: fmt.Errorf("the Create in status.auth.transaction targets policy digest %s, and "+
					"this operator renders %s for this Agent, for example because its status was "+
					"restored under another UID, so it cannot apply the recorded target. Nothing is "+
					"written. Delete the Agent and create it again", tx.TargetDigest, digest)}
		}
		return compiler.AuthTarget{Mode: compiler.AuthModeAPIKey, Policy: policy, Digest: digest}, nil
	}
	return compiler.AuthTarget{}, fmt.Errorf("status.auth.transaction targets mode %q, which does "+
		"not compile", tx.TargetMode)
}

// servedRecord is what `Served` records (§3.3): the mode, and for apikey the
// key source, the admitted group, the digest and how far the probe reached.
func servedRecord(agent *assaydv1alpha1.Agent, runNS string, target compiler.AuthTarget) *assaydv1alpha1.AuthStatus {
	if target.Mode == compiler.AuthModeNone {
		return &assaydv1alpha1.AuthStatus{Mode: string(compiler.AuthModeNone)}
	}
	return &assaydv1alpha1.AuthStatus{
		Mode:           string(compiler.AuthModeAPIKey),
		KeySource:      compiler.KeySource(runNS),
		AdmittedGroups: []string{agent.Namespace},
		AppliedDigest:  target.Digest,
		// One probe reaches one replica, and no flag declares how many there
		// are, so the count is unknown: absent (H2).
		Verified: &assaydv1alpha1.AuthVerification{ReplicasProbed: 1},
	}
}

// recordServed is `Served`: only now does status.auth record the mode (§3.3).
func (r *AgentReconciler) recordServed(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	target compiler.AuthTarget, status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
) (gatewayOutcome, error) {
	// The claim store is NOT carried here, and that is the clearing rule rather
	// than an exception to it: a transaction reaching `Served` got §3.3.2's
	// full tuple — routeConverged and, for apikey, policyConverged — at the
	// object's current generation, which is exactly the explicit not-broken
	// reading §3.1 says clears a standing report (A81).
	status.Auth = servedRecord(agent, runNS, target)
	if err := r.persistStatus(ctx, agent, status); err != nil {
		return out, err
	}
	st, reason, msg := governanceFor(status.Auth)
	conds.set(assaydv1alpha1.CondGovernanceSkipped, st, reason, msg)
	return out, nil
}

// reconcileServed keeps a served Agent's route published under the mode
// status.auth records, and its `<agent>-auth` as status.auth records it.
//
// **For an API-key Agent, a route with backendRefs is never CREATED.**
// ensureServingRoute refuses to (errRouteGone), so backendRefs reach the route
// only as an update of a route that exists, one a Create prepared and published
// after a 401. And that update happens only after `<agent>-auth` was read
// present and intact in the same pass. One window remains, and it is named
// rather than claimed away: a policy deleted after that read and before the
// route update leaves the route published without it until the next pass,
// which the policy watch starts. What that pass does depends on where it
// finds the transaction. A Create still short of Served finds the policy
// missing or changed and re-enters at PreparingRoute, which strips the route
// before the policy is written again. A transaction already Served, including
// one whose Publishing found its route published and converged and so wrote
// nothing and recorded Served in the pass of the window, finds the policy
// missing here and enters the Lock below, with the route left open. So both objects are checked BEFORE the route is touched:
//
//   - a route that is absent, or has lost its backendRefs, is re-created
//     PREPARED, by a `Create` whose target is status.auth's and never the
//     spec's, and published only through that Create's probe (§3.3.3). A
//     prune that takes the route and the policy together ends here, whichever
//     delete is seen first;
//   - a policy that is missing beside a published route is re-created from
//     status.auth by a `Lock` from ApplyingPolicies, and trusted only once an
//     anonymous request gets a 401 that can be attributed (§3.3.3). The route
//     is not withdrawn: it is already open, and withdrawing it would hand
//     anyone who can delete a policy a switch that takes the Agent off the air.
//
// Nothing here deletes the policy. A compile failure means "the desired
// policy is unknown", never "no policy is desired" (§3.3.1, I1).
func (r *AgentReconciler) reconcileServed(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
) (gatewayOutcome, error) {
	apikey := status.Auth.Mode == string(compiler.AuthModeAPIKey)
	if apikey && status.ActiveRevision != "" {
		rt, err := r.currentServingRoute(ctx, agent, runNS, name)
		if err != nil {
			return out, err
		}
		if rt == nil || !routePublished(rt) {
			return r.recreateRoute(ctx, agent, runNS, name, status, conds, out)
		}
		// A80 judges this read, from the top of the pass, whose generation the
		// pass has not yet moved: a promoting pass then judges the last answer
		// the Gateway gave.
		out.judgeRoute = rt
		present, err := r.authPolicyPresent(ctx, agent, runNS)
		if err != nil {
			return out, err
		}
		if !present {
			return r.lockMissingPolicy(ctx, agent, runNS, name, status, conds, out)
		}
		// Re-asserted before the route, so that a promotion never moves the
		// route's backendRef while the policy has been changed out of band.
		p, live, cmp, err := r.reassertServedPolicy(ctx, agent, runNS, status.Auth)
		out.asServed = cmp
		if err != nil {
			return out, &gatewayError{reason: ReasonPolicyWriteFailed, err: err}
		}
		// A86 reads the key source from the live object whenever it is this
		// Agent's, whether or not it renders to appliedDigest.
		out.keyPolicy = keySourcePolicy{read: true, obj: live}
		// A80 judges the policy only where BOTH of that call's guards passed:
		// a policy at this name that is not this Agent's is ForeignTrafficPolicy
		// and is never judged here.
		out.judgePolicy = p
	}
	keep := ""
	if status.ActiveRevision != "" {
		rt, _, err := r.ensureServingRoute(ctx, agent, runNS, status.ActiveRevision,
			status.ActiveRevisionDigest, name, routePublicationFor(status.Auth))
		if !apikey {
			// On the `auth: none` path this is the only route object the pass
			// holds. After an update it is the post-write object, so a
			// promoting pass reads unknown there and holds (A80).
			out.judgeRoute = rt
		}
		if errors.Is(err, errRouteGone) {
			// Gone between the check above and the write.
			return r.recreateRoute(ctx, agent, runNS, name, status, conds, out)
		}
		if err != nil {
			return out, err
		}
		keep = name
	}
	if err := r.collectRoutes(ctx, agent, runNS, keep); err != nil {
		return out, err
	}
	// The value the served policy earned, compile failure or not (§3.3.1).
	st, reason, msg := governanceFor(status.Auth)
	conds.set(assaydv1alpha1.CondGovernanceSkipped, st, reason, msg)
	return out, nil
}

// recreateRoute is §3.3.3's re-create of a served Agent's deleted or stripped
// `<agent>-serving`: `{kind: Create, targetMode, targetDigest}` taken from
// status.auth, recorded before the prepared route is written. It displaces a
// missing-policy Lock, whose policy the Create writes at ApplyingPolicies, and
// which has no Publishing of its own (A62). It is never abandoned.
func (r *AgentReconciler) recreateRoute(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
) (gatewayOutcome, error) {
	deadline := metav1.NewTime(time.Now().Add(r.authDeadline()).Truncate(time.Second))
	status.Auth.Transaction = &assaydv1alpha1.AuthTransaction{Kind: TxCreate, TargetMode: status.Auth.Mode,
		TargetDigest: status.Auth.AppliedDigest, Stage: StagePreparingRoute, Deadline: &deadline}
	if err := r.persistStatus(ctx, agent, status); err != nil {
		return out, err
	}
	return r.runCreate(ctx, agent, runNS, name, status, conds, out)
}

// lockMissingPolicy records §3.3.3's Lock of a missing policy, from
// ApplyingPolicies, with its target taken from status.auth.
func (r *AgentReconciler) lockMissingPolicy(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
) (gatewayOutcome, error) {
	deadline := metav1.NewTime(time.Now().Add(r.authDeadline()).Truncate(time.Second))
	status.Auth.Transaction = &assaydv1alpha1.AuthTransaction{Kind: TxLock, TargetMode: status.Auth.Mode,
		TargetDigest: status.Auth.AppliedDigest, Stage: StageApplyingPolicies, Written: true, Deadline: &deadline}
	if err := r.persistStatus(ctx, agent, status); err != nil {
		return out, err
	}
	return r.runLock(ctx, agent, runNS, name, status, conds, out)
}

// runLock runs a `Lock` (§3.3.3) on a route that stays published throughout:
//
//   - a Lock that re-creates a missing policy (its targetMode equals the
//     recorded mode): ApplyingPolicies → Converging → ProbingAfter → Served. It
//     takes the route as found on the way in, and a route found absent or
//     stripped displaces it with the route re-create (A62). Since A77 it makes
//     ONE route write of its own, at ProbingAfter and nowhere else: the
//     re-point, which re-asserts the route published on status.activeRevision
//     while a card digest is recorded for that revision. Before A77 it wrote
//     nothing to the route at all;
//   - J2's, over a recorded `none`, and K2's, over a refused Adopt with no
//     recorded mode: ProbingBefore → ApplyingPolicies → Converging →
//     ProbingAfter → Served. The route is re-asserted published at once under
//     the recorded state (J2: with its no-auth marker; K2: as the shipped
//     emitter made it), so it is never without backendRefs, and it follows
//     promotion: the Lock does not hold its edit's weight shift (§1.1). The
//     marker is removed only at Served.
func (r *AgentReconciler) runLock(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
) (gatewayOutcome, error) {
	tx := status.Auth.Transaction
	reCreate := isReCreation(status.Auth)
	k2 := status.Auth.Mode == ""
	// The target first: a Lock whose recorded target does not render touches
	// nothing, the route included.
	target, err := createTarget(agent, runNS, tx)
	if err != nil {
		return out, fmt.Errorf("the Lock in status.auth.transaction: %w", err)
	}
	var rt *gatewayv1.HTTPRoute
	if reCreate {
		cur, err := r.currentServingRoute(ctx, agent, runNS, name)
		if err != nil {
			return out, err
		}
		if (cur == nil || !routePublished(cur)) && status.ActiveRevision != "" {
			return r.recreateRoute(ctx, agent, runNS, name, status, conds, out)
		}
		if cur == nil {
			return out, fmt.Errorf("a Lock of %s's missing policy has no route and no serving revision", agent.Name)
		}
		rt = cur
		// Carried out like every other pass's route (A80). Nothing judges it
		// while this Lock is in the slot: the GATE is what excludes a
		// transaction, not the absence of an object to judge.
		out.judgeRoute = rt
	} else {
		if status.ActiveRevision == "" {
			return out, fmt.Errorf("a Lock of %s has no serving revision to keep published", agent.Name)
		}
		cur, _, err := r.ensureServingRoute(ctx, agent, runNS, status.ActiveRevision,
			status.ActiveRevisionDigest, name, routePublicationFor(status.Auth))
		if err != nil {
			return out, err
		}
		if err := r.collectRoutes(ctx, agent, runNS, name); err != nil {
			return out, err
		}
		rt = cur
		out.judgeRoute = rt
		// A promotion puts a different backend behind the probe, so it clears
		// beforeObserved and beforeRevision in the status update that sees it,
		// and a 401 must then be attributed on the new revision's own digest
		// (§3.3.3, A61).
		if tx.BeforeRevision != "" && singleBackend(rt) != WorkloadName(agent.Name, tx.BeforeRevision) {
			tx.BeforeObserved, tx.BeforeRevision = false, ""
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
		}
	}
	now := time.Now()
	deadlinePassed := tx.Deadline != nil && !now.Before(tx.Deadline.Time)
	var unmet string
	held := false
	// repointed is A77's step 1, for the missing policy's Lock: whether THIS
	// pass re-asserted the route on status.activeRevision, which its message
	// reports either way (§3.3.3's deadline table).
	repointed := false
	var above gatewayAuth
	requeue := time.Duration(0)
	policyName, _ := compiler.AuthPolicyName(agent.Name)
steps:
	for step := 0; ; step++ {
		if step == 12 {
			unmet = "the transaction moved back and forth without settling in one pass; a write " +
				"it made did not keep"
			requeue = AuthProbeInterval
			break
		}
		switch tx.Stage {
		case StageProbingBefore:
			// J2 and K2 only, and an observation, never a gate: ONE anonymous
			// request, recorded whatever it got, and then the write (§3.3.3,
			// A58). It sets beforeObserved only on the card the route's one
			// backendRef names, by the digest status.cards records for that
			// revision (A62).
			answer, perr := r.probeAgent(ctx, agent)
			tx.Probe = &assaydv1alpha1.AuthProbe{}
			if perr == nil {
				code := int32(answer.Code)
				tx.Probe.Before = &code
				if rev := beforeRevisionFor(agent, status, rt, answer); rev != "" {
					tx.BeforeObserved, tx.BeforeRevision = true, rev
				}
			}
			tx.Stage, tx.Written = StageApplyingPolicies, true
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
		case StageApplyingPolicies:
			if foreignAtOwnName(out.foreign, agent, runNS) {
				unmet, requeue = ownNameHeld, AuthProbeInterval
				break steps
			}
			if _, err := r.ensureAuthPolicy(ctx, agent, target.Policy); err != nil {
				return out, &gatewayError{reason: ReasonPolicyWriteFailed, err: err}
			}
			tx.Stage = StageConverging
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
		case StageConverging, StageProbingAfter:
			policy, intact, err := r.authPolicyIntact(ctx, agent, runNS, target)
			if err != nil {
				return out, err
			}
			if !intact {
				tx.Stage = StageApplyingPolicies
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			if n := r.freshNack(ctx, agent, runNS, policy, &out); n != "" {
				out.nack, unmet = n, n
				if tx.Stage != StageConverging {
					tx.Stage = StageConverging
					if err := r.persistStatus(ctx, agent, status); err != nil {
						return out, err
					}
				}
				requeue = AuthProbeInterval
				break steps
			}
			if tx.Stage == StageConverging {
				ok, why := routeConverged(rt, r.Gateway)
				if ok {
					ok, why = policyConverged(policy, r.Gateway)
				}
				if !ok {
					unmet = why
					break steps
				}
				tx.Stage = StageProbingAfter
				if err := r.persistStatus(ctx, agent, status); err != nil {
					return out, err
				}
				continue
			}
			// A75: read on every ProbingAfter pass, and again after a 401 that
			// would be credited, as Create reads it.
			host := r.Gateway.Hostname(agent.Name, agent.Namespace)
			above = r.policyReads().gatewayAuthPolicies(ctx, host)
			held = above.stands()
			out.aboveRead = true
			if held {
				out.aboveHold = above.holdMessage(r.Gateway, runNS, policyName, false)
			}
			if len(out.foreign) > 0 {
				// Two same-level traffic policies resolve at random, so a 401
				// says nothing about which one answered (§3.2).
				unmet = "a traffic policy the operator did not emit targets the route, so no probe " +
					"answer is taken: " + strings.Join(out.foreign, ", ")
				if held {
					unmet += "; and " + above.holdMessage(r.Gateway, runNS, policyName, false)
				}
				requeue = AuthProbeInterval
				break steps
			}
			// A77 step 1, the re-point, for a missing policy's Lock only, and
			// after all four of this stage's reads. `<agent>-serving` is
			// re-asserted published on status.activeRevision — the write J2's
			// and K2's already make at the top of this function — followed by
			// the collection of this Agent's other routes.
			//
			// Two conditions, both required. `<agent>-auth` has been read
			// present and equal to the target in this pass, so the route never
			// moves ahead of the policy write (§3.3.1, "the policy is written
			// before the backendRef moves"): the intact read at the top of this
			// arm is that read, and a failed one rewinds to ApplyingPolicies and
			// never reaches here. And status.cards records a digest for
			// status.activeRevision, read by revision name as the attribution
			// reads it (cardedRevision). Without the second, an Agent whose
			// route names a CARDED revision beside an uncarded active one would
			// move from crediting to paging for ever — the inverse of the defect
			// (A77). The condition holds at the write and promises nothing
			// later: a failed card re-read clears a digest in place, so a route
			// re-pointed onto a carded revision can find it uncarded an interval
			// later, which delays this Lock rather than ending it.
			if reCreate && cardedRevision(status, status.ActiveRevision) {
				cur, _, err := r.ensureServingRoute(ctx, agent, runNS, status.ActiveRevision,
					status.ActiveRevisionDigest, name, routePublicationFor(status.Auth))
				if errors.Is(err, errRouteGone) {
					// Gone between this pass's read and this write. An API-key
					// route is never created published, so re-preparing it is
					// the route re-create's, not this Lock's (§3.3.1).
					return r.recreateRoute(ctx, agent, runNS, name, status, conds, out)
				}
				if err != nil {
					return out, err
				}
				if err := r.collectRoutes(ctx, agent, runNS, name); err != nil {
					return out, err
				}
				rt, repointed = cur, true
			}
			// A77 step 2, the route gate, in EVERY Lock, immediately before the
			// request: §3.3.2's route half only, re-checked against the route as
			// it stands now. Two things move a route under it — the re-point
			// above, and a promotion that moves J2's or K2's, which
			// ensureServingRoute writes at the top of runLock and which is the
			// case A77 exists to fix. Either way the pass that moves the route
			// skips the request and the next one sends it, once the Gateway has
			// reported at that generation. A write that changes nothing is a
			// no-op, so a settled route is probed on the pass that re-asserts it.
			//
			// It is a PRECONDITION of the request, not a reaction to a change:
			// it needs no record of what was probed before, and it holds after a
			// status write lost to a conflict and after a restart. The
			// transaction STAYS at ProbingAfter: rewinding it to Converging
			// would drop a standing Gateway-level hold on every pass after the
			// gated one, because storedHold carries it only at ProbingAfter and
			// the Converging arm breaks on the tuple before A75's read.
			//
			// What it proves is control-plane only, so it narrows the window
			// rather than closing it: the proxy may still lag the controller's
			// report, and the route is read through the manager's cache, so a
			// route someone else moved is compared stale against its matching
			// stale status (§3.3.3, and §3.3.2's own limit).
			if ok, why := routeConverged(rt, r.Gateway); !ok {
				unmet = "no anonymous request is sent and no answer is taken until the assayd " +
					"Gateway reports Accepted and ResolvedRefs on the serving route at its current " +
					"generation: " + why
				if held {
					unmet += "; and " + above.holdMessage(r.Gateway, runNS, policyName, false)
				}
				// The gate is the one wait A77 leaves unbounded — a route that
				// keeps moving never opens it — so it backs off past the
				// deadline exactly as the probe below does.
				requeue = AuthProbeInterval
				if deadlinePassed {
					requeue = CardRetryInterval
				}
				break steps
			}
			answer, perr := r.probeAgent(ctx, agent)
			if tx.Probe == nil {
				tx.Probe = &assaydv1alpha1.AuthProbe{}
			}
			tx.Probe.After = nil
			if perr == nil {
				code := int32(answer.Code)
				tx.Probe.After = &code
			}
			// A 401 on a published route counts only when it can be attributed:
			// after an observed 200 on the revision the route still names, or
			// while status.cards records a digest for a revision it serves.
			attributed, fetchedAt, why := cardAttributes(agent, status, rt)
			observed, beforeRev := tx.BeforeObserved, tx.BeforeRevision
			creditable := perr == nil && answer.Code == 401 && (observed || attributed)
			if creditable {
				// Both of this pass's reads must be clean, as for Create, and
				// they gate both attributions: the card digest, and an observed
				// 200, whose transition may be the Gateway's rather than
				// <agent>-auth's (A75).
				again := r.policyReads().gatewayAuthPolicies(ctx, host)
				if again.stands() || !held {
					above = again
				}
				if held = held || again.stands(); held {
					out.aboveHold = above.holdMessage(r.Gateway, runNS, policyName, true)
				}
				if !held {
					return r.lockServed(ctx, agent, runNS, name, target, status, conds, out, reCreate,
						observed, beforeRev, fetchedAt)
				}
			}
			if err := r.persistStatus(ctx, agent, status); err != nil {
				return out, err
			}
			switch {
			case creditable:
				unmet = above.holdMessage(r.Gateway, runNS, policyName, true)
			case perr == nil && answer.Code == 401:
				unmet = "the last anonymous probe got a 401 that cannot be attributed, so the " +
					"transition is not observed: " + why
			default:
				unmet = describeProbe(agent, answer, perr)
			}
			if held && !creditable {
				unmet += "; and " + above.holdMessage(r.Gateway, runNS, policyName, false)
			}
			requeue = AuthProbeInterval
			if deadlinePassed {
				requeue = CardRetryInterval
			}
			break steps
		default:
			return out, fmt.Errorf("status.auth.transaction is a Lock in stage %q, which this "+
				"operator does not know", tx.Stage)
		}
	}
	unmet += out.nackNote
	if requeue == 0 {
		requeue = CardRetryInterval
		if !deadlinePassed {
			requeue = tx.Deadline.Sub(now) + time.Second
		}
	}
	out.requeue = requeue
	out.served = true
	deadlineNote := ""
	if deadlinePassed {
		deadlineNote = fmt.Sprintf(". Its deadline, %s, has passed, and the Lock keeps working",
			tx.Deadline.UTC().Format(time.RFC3339))
	}
	if reCreate {
		msg := fmt.Sprintf("status.auth records this Agent as served under apikey, and its policy %s/%s "+
			"was missing, so its route served with no key. It has been re-created from status.auth, "+
			"and is trusted only once an anonymous request through the route gets a 401 that can be "+
			"attributed (design 03 §3.3.3, the Lock of a missing policy). The route is not withdrawn. "+
			"%s The Lock is in stage %s: %s%s", runNS, policyName,
			missingPolicyRouteNote(agent, status, rt, runNS, repointed, held, out.foreign),
			tx.Stage, unmet, deadlineNote)
		conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonAuthPolicyMissing, msg)
		// A75's order puts AuthPolicyMissing first, before and at the deadline:
		// the route is open with no policy, which outranks a 401 that cannot be
		// credited. The message carries the hold, because the stage's unmet
		// condition is it.
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, ReasonAuthPolicyMissing, msg)
		if out.withhold == nil {
			out.withhold = &failure{ReasonAuthPolicyMissing, msg}
		}
		return out, nil
	}
	msg := lockPendingMessage(k2, policyName, tx, unmet) + deadlineNote
	conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonAuthLockPending, msg)
	if deadlinePassed || out.nack != "" {
		// §3.3.3's deadline table, J2's row, K2's included: PolicyApplyIncomplete,
		// AuthLockUnverified, and Ready=False. The route keeps serving, open, as
		// before the edit. A NACK raises it at once (§3.3).
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, ReasonAuthLockUnverified, msg)
		if out.withhold == nil {
			out.withhold = &failure{ReasonAuthLockUnverified, msg}
		}
	} else if held {
		// A75: raised at once, and Ready withheld with it, Degraded, as
		// §3.3.1's aggregation makes every PolicyApplyIncomplete on a served
		// Agent. Unlike a J2 stall short of its deadline, this one ends only
		// when someone removes or rescopes the policy, so it pages.
		conds.set(assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, ReasonGatewayAuthPolicy, msg)
		withholdInOrder(&out, ReasonGatewayAuthPolicy, msg)
	}
	return out, nil
}

// missingPolicyRouteNote is the clause §3.3.3's deadline table requires of a
// missing policy's Lock, built once and carried before and at the deadline: the
// revision the route's single backendRef names, so a reader can tell which card
// digest the attribution is waiting on, and whether the route was re-pointed
// onto status.activeRevision or left as found (A77).
//
// Where the route was left as found because status.cards records no digest for
// status.activeRevision EITHER, nothing can attribute a 401 through this route
// as it stands, and the note says the state is terminal until a card records or
// an administrator acts, names both exits, and says which of them the state it
// reports admits. A message that read as waiting for a state nothing will end
// would be rule 8's loud-and-wrong, not its silent case — and so would one that
// named an administrator as the only way out when the operator's own card retry
// is the ordinary one (A78).
func missingPolicyRouteNote(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus,
	rt *gatewayv1.HTTPRoute, runNS string, repointed, held bool, foreign []string) string {
	route, _ := compiler.ServingRouteName(agent.Name)
	backend := singleBackend(rt)
	named := ""
	switch backend {
	case "":
		named = fmt.Sprintf("%s/%s does not carry exactly one backendRef, so it names no revision "+
			"and is unattributable until it does", runNS, route)
	default:
		named = fmt.Sprintf("%s/%s's single backendRef names revision %s, whose recorded card digest "+
			"is what the attribution waits on", runNS, route, strings.TrimPrefix(backend, agent.Name+"-"))
	}
	if repointed {
		named += ", and the route was re-pointed at status.activeRevision " + status.ActiveRevision +
			" — re-asserted on it in this pass, and written only if it had drifted"
	} else {
		named += ", and the route was left as found"
	}
	attributed, _, _ := cardAttributes(agent, status, rt)
	if attributed || cardedRevision(status, status.ActiveRevision) {
		return named + "."
	}
	// The state is reached in three ways that need different things, so the
	// reason it cannot attribute and the exit it admits are written per case.
	// Saying "no card digest is recorded for that revision" of a route that
	// names no revision would send a reader looking for a digest the sentence
	// before it says cannot exist — rule 8's loud-and-wrong.
	//
	// What ends every one of them without an administrator is the SAME event:
	// status.activeRevision's own card recording, which makes cardedRevision
	// true and fires the re-point above (A78). A77 said of the third case below
	// that "only an administrator ends it", which is false, and steered the
	// reader at the exit this same message calls an unbounded outage.
	//
	// But a card is fetched from a ready DESIRED revision alone (A60,
	// cardFetchDue and agent_controller.go), so with a candidate pending
	// nothing is fetching status.activeRevision's card. That does NOT make the
	// state administrator-only, and saying so was this defect class's third
	// statement: a candidate that becomes available records its own card, is
	// promoted, and the promotion fires the re-point, which ends the state with
	// nobody acting — measured. Reverting the spec then ABORTS the rollout that
	// was about to end it. So the candidate text says what is readable and
	// names the promotion; the revert is the remedy only where the candidate
	// can never promote. `status.candidateRevision` is also set on paths where
	// the candidate is not ready, so nothing here claims its card is being
	// fetched either — only that the active revision's is not.
	//
	// ends is EXIT-AGNOSTIC in both forms: each admits arm below names its own
	// remedy, because the no-single-backendRef arm has only one exit and a
	// shared sentence naming the other contradicts it.
	candidate := status.CandidateRevision != ""
	ends := "This state ends without an administrator when status.activeRevision's own card " +
		"records: the re-point then moves the route onto that revision and the 401 can be " +
		"attributed. The operator retries that fetch only while status.activeRevision is the " +
		"desired revision, which it is once a rollout has settled, and only while that revision " +
		"has a replica available, because a card is fetched from a ready desired revision alone. " +
		"An administrator is needed where that card never validates."
	if candidate {
		ends = "Nothing is fetching status.activeRevision's card: candidate revision " +
			status.CandidateRevision + " is the desired revision now, and a card is fetched from " +
			"a ready desired revision alone (design 03 A60). This still ends with nobody acting " +
			"if that candidate becomes available AND promotes: its own card records, and the " +
			"promotion fires the re-point. An administrator is needed only where the candidate " +
			"can never promote — held by a gate or an uncompilable spec, or never available — or " +
			"where the card never validates."
	}
	switch {
	case len(foreign) > 0:
		// This pass stopped above the re-point, so nothing moved and no answer
		// was taken: a card recording cannot end the state while that stands.
		ends += " None of that ends it while the foreign traffic policy this pass found stands, " +
			"named in the stage's unmet condition below: the pass stops before the route is " +
			"re-pointed and before any answer is taken."
	case held:
		// Not "the re-point still runs": in THIS state cardedRevision is false,
		// so the emitting pass made no re-point either.
		ends += " None of that ends it while the Gateway-level policy this pass found stands, " +
			"named in the stage's unmet condition below: even once a card records and the " +
			"re-point moves the route, no 401 through it is credited while a policy there could " +
			"have answered it (A75)."
	}
	// With a candidate pending, ends has already said its promotion may end
	// this; every arm's remedy is then the one to take ONLY where it cannot.
	// The warning is shared so no arm can steer at a revert while a rollout
	// that would finish the job is still running.
	only := ""
	if candidate {
		only = " Act only where that candidate can never promote: reverting the spec aborts a " +
			"rollout that would end this on its own."
	}
	why, admits := "", ""
	switch {
	case backend == "":
		why = "No card digest is recorded for status.activeRevision, and the route names no single " +
			"revision to attribute on instead"
		admits = ends + only + " Of the two exits, only the first applies: the second needs one " +
			"named revision to revert to, and this route does not name one."
	case backend == WorkloadName(agent.Name, status.ActiveRevision) && !candidate:
		why = "No card digest is recorded for that revision, which is also status.activeRevision"
		admits = ends + " Neither exit is needed here if the active revision is already desired: " +
			"wait for its card instead of deleting the route. If the spec now desires a different " +
			"revision, reverting to the active revision's inputs lets its card fetch resume."
	case backend == WorkloadName(agent.Name, status.ActiveRevision):
		why = "No card digest is recorded for that revision, which is also status.activeRevision"
		admits = ends + only + " The exit that works then is the second: the route already serves " +
			"status.activeRevision, and reverting the spec to it makes it the desired revision " +
			"again, which is what starts its card fetch."
	default:
		why = "No card digest is recorded for that revision or for status.activeRevision"
		admits = ends + only + " Either exit applies, and the second is the cheaper one: " +
			"reverting the spec to the revision the route names makes that revision desired again, " +
			"so its card can record too."
	}
	return named + ". " + why + ", so no 401 through this route can be attributed, and the state is " +
		"TERMINAL until a card records or an administrator acts. Two exits: an administrator with " +
		"delete in the run namespace removes " + runNS + "/" + route + ", which costs an outage until " +
		"Create republishes it and is unbounded while a Gateway-level or foreign policy holds that " +
		"Create; or, for a card fetch that later succeeds, the spec is reverted to the revision the " +
		"route names, so that revision is desired again and its card can record, which does nothing " +
		"for a card that never validates. " + admits
}

// lockPendingMessage is GovernanceSkipped=AuthLockPending's message, and
// AuthLockUnverified's at the deadline (§3.3.3): the stage, what it waits on
// (the last answer, and whether a 401 could be attributed), whether the
// before-state was observed, and that the lock is one-way once it lands.
func lockPendingMessage(k2 bool, policy string, tx *assaydv1alpha1.AuthTransaction, unmet string) string {
	what := "spec.expose.a2a.auth moved from none to apikey, so this Agent's serving route is being " +
		"locked in place by " + policy
	if k2 {
		what = "this route was published before the compiler (Adopt), and its owner edited " +
			"spec.expose.a2a.auth to apikey, which is the consent that ends the refusal (K2), so the " +
			"route is being locked in place by " + policy
	}
	before := "the before-state was not observed"
	if tx.BeforeObserved {
		before = fmt.Sprintf("the before-state was observed: an anonymous request was served "+
			"revision %s's own card", tx.BeforeRevision)
	}
	return fmt.Sprintf("%s (design 03 §3.3.3, Lock). The route keeps serving UNAUTHENTICATED until an "+
		"anonymous request through it gets a 401 that can be attributed. The Lock is in stage %s: %s; "+
		"%s. Once the lock lands it is ONE-WAY in this operator: apikey → none is refused, so only "+
		"deleting the Agent and creating it again undoes it. Editing auth away from apikey before "+
		"then abandons the Lock and deletes the policy it wrote (design 03 §1.1)", what, tx.Stage,
		unmet, before)
}

// lockServed is a Lock's `Served`: only now does status.auth record
// `mode: apikey` (§3.3.3). For J2 and K2 the route's no-auth marker is then
// removed, because until the probe saw 401 its claim may still have been true
// (§3.3.1). The message says "transition observed" when beforeObserved was
// set, and "transition not observed", with the card digest's fetchedAt,
// otherwise.
func (r *AgentReconciler) lockServed(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	target compiler.AuthTarget, status *assaydv1alpha1.AgentStatus, conds *conditionSet, out gatewayOutcome,
	reCreate, observed bool, beforeRev, fetchedAt string,
) (gatewayOutcome, error) {
	served, err := r.recordServed(ctx, agent, runNS, target, status, conds, out)
	if err != nil {
		return served, err
	}
	if !reCreate {
		if _, _, err := r.ensureServingRoute(ctx, agent, runNS, status.ActiveRevision,
			status.ActiveRevisionDigest, name, routePublicationFor(status.Auth)); err != nil {
			return served, err
		}
	}
	st, reason, msg := governanceFor(status.Auth)
	switch {
	case reCreate:
		msg += ". Its policy was missing and was re-created, and the 401 that proved it is attributed " +
			"by the card digest the operator's own fetch recorded at " + fetchedAt + ": transition " +
			"not observed (design 03 §3.3.3)"
	case observed:
		msg += fmt.Sprintf(". It was locked in place: an anonymous request that was served revision "+
			"%s's own card now gets 401, so the transition was observed (design 03 §3.3.3)", beforeRev)
	default:
		msg += ". It was locked in place, and the 401 that proved it is attributed by the card digest " +
			"the operator's own fetch recorded at " + fetchedAt + " for a revision the route serves: " +
			"transition not observed (design 03 §3.3.3)"
	}
	conds.set(assaydv1alpha1.CondGovernanceSkipped, st, reason, msg)
	return served, nil
}

// singleBackend is the name of the route's one backendRef, or "" when it has
// none or more than one.
func singleBackend(rt *gatewayv1.HTTPRoute) string {
	if rt == nil || len(rt.Spec.Rules) != 1 || len(rt.Spec.Rules[0].BackendRefs) != 1 {
		return ""
	}
	return string(rt.Spec.Rules[0].BackendRefs[0].Name)
}

// beforeRevisionFor is ProbingBefore's attribution (§3.3.3, A62): the
// revision the route's one backendRef names, when the answer was a 200 whose
// body digests to what status.cards records for THAT revision. A card that
// matches only another revision's digest proves nothing about the one the
// route now names.
func beforeRevisionFor(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus,
	rt *gatewayv1.HTTPRoute, a AuthProbeAnswer) string {
	backend := singleBackend(rt)
	if a.Code != 200 || a.CardDigest == "" || backend == "" {
		return ""
	}
	for _, c := range status.Cards {
		if c.Digest != "" && WorkloadName(agent.Name, c.Revision) == backend {
			if c.Digest == a.CardDigest {
				return c.Revision
			}
			return ""
		}
	}
	return ""
}

// cardAttributes is §3.3.3's attribution for a 401 on a published route: it
// counts only while status.cards records a digest for the revision the route's
// SINGLE backendRef names. The operator's own card fetch records one only from
// an anonymous 200 with a valid card on the same path, so that backend answered
// the path anonymously at its fetchedAt, and a 401 there now comes from
// something in front of it. With no digest, a backend's own 401 would pass
// for the lock whether or not the policy took.
//
// A route not carrying exactly one backendRef is unattributable, whatever
// status.cards holds (A77). It is the same singleBackend reading ProbingBefore
// uses, so the attribution and ProbingBefore agree on which backend they mean,
// and so the route gate, the re-point and the attribution all read one route
// object. Before A77 this read every rule and every ref and returned on the
// first recorded digest, so a route momentarily carrying two backends could be
// attributed on the carded one while the other answered.
//
// It returns the digest's fetchedAt, which the message names: how old the
// anonymous answer it rests on is (§3.3.3).
func cardAttributes(agent *assaydv1alpha1.Agent, status *assaydv1alpha1.AgentStatus,
	rt *gatewayv1.HTTPRoute) (bool, string, string) {
	backend := singleBackend(rt)
	if backend == "" {
		return false, "", "the route does not carry exactly one backendRef, so it is unattributable " +
			"whatever status.cards records, and no 401 through it can be credited until it carries one"
	}
	for _, c := range status.Cards {
		if c.Digest != "" && WorkloadName(agent.Name, c.Revision) == backend {
			at := "an unrecorded time"
			if c.FetchedAt != nil {
				at = c.FetchedAt.UTC().Format(time.RFC3339)
			}
			return true, at, ""
		}
	}
	return false, "", "no card digest is recorded for " + backend + ", the revision the route's " +
		"single backendRef names, so the backend's anonymous answer on the card path was never " +
		"observed, and the 401 could be the backend's own"
}

// cardedRevision reports whether status.cards records a non-empty digest for
// rev, read by revision NAME — exactly as cardAttributes reads it, and NOT
// through hasCardFor, which keys on the revision DIGEST. A77 gates the
// missing-policy Lock's re-point on this, and the two readings must never be
// able to disagree about the same revision (§3.3.3).
func cardedRevision(status *assaydv1alpha1.AgentStatus, rev string) bool {
	if rev == "" {
		return false
	}
	for _, c := range status.Cards {
		if c.Revision == rev && c.Digest != "" {
			return true
		}
	}
	return false
}

// authPolicyPresent reports whether `<agent>-auth` exists, read live.
func (r *AgentReconciler) authPolicyPresent(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string) (bool, error) {
	name, err := compiler.AuthPolicyName(agent.Name)
	if err != nil {
		return false, err
	}
	switch err := r.Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, NewAgentgatewayPolicy()); {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("read policy %s in %s: %w", name, runNS, err)
	}
	return true, nil
}

// reassertServedPolicy re-asserts a served `<agent>-auth` to the policy
// status.auth records (§3.3.1): a pure function of the Agent, checked against
// appliedDigest. A policy that is missing is the Lock's, not this.
// It returns the policy it judged intact — present, carrying this Agent's UID,
// and rendering to status.auth.appliedDigest — and nil when any of those three
// does not hold, because A80 judges the Gateway's report on THIS Agent's
// policy and on nothing else. It returned error alone until A80.
//
// Its SECOND return is design 03 A86's: the live object whenever §3.2's UID
// guard passes, whether or not it renders to appliedDigest — the policy as
// written, where this pass re-asserted it. The key-source half takes its
// selector from it and deliberately skips the digest guard, which an upgrade
// that changes the render fails permanently (case 20 (n)).
//
// Its THIRD return is design 34's comparison of the object as this pass LEAVES
// it with appliedDigest, whichever guard stopped the re-assert. A failed read, a
// failed write or an absent object compares nothing: PolicyWriteFailed reports
// the first two, and the next pass's Lock the third.
func (r *AgentReconciler) reassertServedPolicy(ctx context.Context, agent *assaydv1alpha1.Agent,
	runNS string, auth *assaydv1alpha1.AuthStatus) (judged, live *unstructured.Unstructured, cmp servedComparison, err error) {
	recorded, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: agent.Name,
		AgentNamespace: agent.Namespace, AgentUID: agent.UID, RunNamespace: runNS})
	if err != nil {
		return nil, nil, cmp, err
	}
	digest, err := compiler.Digest(recorded)
	if err != nil {
		return nil, nil, cmp, err
	}
	existing := NewAgentgatewayPolicy()
	switch err := r.Get(ctx, types.NamespacedName{Namespace: runNS, Name: recorded.GetName()}, existing); {
	case apierrors.IsNotFound(err):
		// Deleted since authPolicyPresent read it: the next pass Locks. Nothing
		// was compared, so a stored report stands until then.
		return nil, nil, cmp, nil
	case err != nil:
		return nil, nil, cmp, fmt.Errorf("read policy %s in %s: %w", recorded.GetName(), runNS, err)
	}
	if existing.GetLabels()[LabelAgentUID] != string(agent.UID) {
		// Not this Agent's by the name-and-label rule: reported as
		// ForeignTrafficPolicy, and neither taken over nor deleted (§3.2).
		log.FromContext(ctx).Info("not re-asserting a policy at this Agent's -auth name that does not "+
			"carry its UID", "policy", recorded.GetName())
		return nil, nil, compareAsServed(existing, auth.AppliedDigest), nil
	}
	if digest != auth.AppliedDigest {
		// What this build renders is not what was served, so the served policy
		// cannot be reproduced here. It is left as found (§3.3.1).
		log.FromContext(ctx).Info("not re-asserting the served -auth policy: this operator renders a "+
			"different digest than status.auth records", "policy", recorded.GetName(),
			"recorded", auth.AppliedDigest, "rendered", digest)
		return nil, existing, compareAsServed(existing, auth.AppliedDigest), nil
	}
	written, err := r.writeAuthPolicy(ctx, agent, existing, recorded, digest)
	if err != nil {
		return nil, nil, cmp, err
	}
	cmp = compareAsServed(written, auth.AppliedDigest)
	cmp.putBack = true
	return written, written, cmp, nil
}

// refuseAdopt is `Adopt`, refused (§3.3.3): no policy is written, and the
// route keeps following promotion, as the shipped emitter kept it, with no
// marker (§3.3.1). A route found deleted is re-created that way too.
// GovernanceSkipped says the route is unauthenticated.
func (r *AgentReconciler) refuseAdopt(ctx context.Context, agent *assaydv1alpha1.Agent, runNS, name string,
	status *assaydv1alpha1.AgentStatus, conds *conditionSet, desire authDesire,
) (gatewayOutcome, error) {
	var out gatewayOutcome
	if status.ActiveRevision != "" {
		rt, _, err := r.ensureServingRoute(ctx, agent, runNS, status.ActiveRevision,
			status.ActiveRevisionDigest, name, routePublicationFor(status.Auth))
		if err != nil {
			return gatewayOutcome{}, err
		}
		// A80: the only route object a refused `Adopt`'s pass holds. With no
		// status.activeRevision it holds none, and the judgement reads unknown.
		out.judgeRoute = rt
	}
	if err := r.collectRoutes(ctx, agent, runNS, name); err != nil {
		return gatewayOutcome{}, err
	}
	// §3.3.3's record: `{kind: Adopt, stage: Refused, refusedMode}`, so that a
	// deleted route is re-created as the shipped emitter did and is not an
	// exit into `Create` (ADR-0034 Amendment 3). refusedMode tracks the desired
	// mode while it is not apikey, and a desired apikey never overwrites it:
	// K2's consent is a desired apikey beside a refusedMode that is not
	// (authStep). An abandoned K2 Lock arrives here with a Lock in the slot,
	// and records the new desired mode afresh (A66).
	refused := desiredModeName(agent)
	if prev := status.Auth; prev != nil && prev.Transaction != nil && prev.Transaction.Kind == TxAdopt &&
		refused == string(compiler.AuthModeAPIKey) && prev.Transaction.RefusedMode != "" {
		refused = prev.Transaction.RefusedMode
	}
	status.Auth = &assaydv1alpha1.AuthStatus{Transaction: &assaydv1alpha1.AuthTransaction{
		Kind: TxAdopt, Stage: StageRefused, RefusedMode: refused}}
	// A80's claim store is carried across this wholesale assignment, and the
	// judgement re-derives it after the step. WITHOUT this the two writes fight
	// every pass — this one clears the flag, the judgement sets it again, and
	// each write re-enqueues the Agent, so a refused `Adopt` on a route the
	// Gateway refuses hot-loops for as long as it exists. The judgement still
	// reads the flags from STORED status, which is what makes it correct for
	// this class whatever this line does.
	storedClaims(agent).writeTo(status)
	if err := r.persistStatus(ctx, agent, status); err != nil {
		return gatewayOutcome{}, err
	}
	// How K2 ends the refusal, in the branch that is true for this record
	// (§3.3.3, A66).
	way := "While status.auth.transaction.refusedMode is not apikey, editing spec.expose.a2a.auth to " +
		"apikey locks this route in place instead (K2), and an anonymous caller then gets 401"
	if refused == string(compiler.AuthModeAPIKey) {
		way = "The spec already asked for apikey when this route was refused, and that is not taken as " +
			"consent to lock it: edit spec.expose.a2a.auth to none, wait until " +
			"status.auth.transaction.refusedMode reads none, then edit it to apikey, which locks the " +
			"route in place (K2). An edit made before a reconcile observes none is coalesced and does " +
			"not count"
	}
	if !desire.compiles() && desire.authErr == nil {
		way += ". Another mandatory concern of this route does not compile, spec.budget: remove it " +
			"first, because no Lock is entered until it does (design 03 §3.3.1)"
	}
	conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonCompilerUpgradeUnsupported,
		fmt.Sprintf("route %s/%s is published and UNAUTHENTICATED, and this operator has no record of "+
			"publishing it: it was published before this operator carried a compiler, or its status "+
			"was lost, for example by a backup restore. A first policy on a route that is already "+
			"serving is refused (design 03 §3.3.3, Adopt), so none is written, and new revisions "+
			"keep going live on it unauthenticated. Delete the Agent and create it again: it then "+
			"has no route, and is published only after its -auth is enforced. %s", runNS, name, way))
	return out, nil
}

// desiredModeName is the desired -auth mode as `refusedMode` records it: the
// derived apikey for an Agent with no expose.a2a, and the spec's value
// otherwise, which the CRD admits only as none, oauth or apikey.
func desiredModeName(agent *assaydv1alpha1.Agent) string {
	if agent.Spec.Expose == nil || agent.Spec.Expose.A2A == nil {
		return string(compiler.AuthModeAPIKey)
	}
	return agent.Spec.Expose.A2A.Auth
}

// routePublicationFor is how the emitter publishes the serving route, chosen
// from status.auth and never from the spec (§3.3.1's marker rule):
//
//   - a `Create` short of `Publishing`: prepared, with no backendRefs;
//   - a `Create` at `Publishing`: published under its TARGET mode, so a `none`
//     route carries its marker from its first published write, before
//     status.auth records the mode at `Served`;
//   - a recorded mode: published under it;
//   - nothing recorded: published with no marker. That is only the refused
//     `Adopt`, whose route the compiler did not publish (§3.3.1, A69).
func routePublicationFor(auth *assaydv1alpha1.AuthStatus) routePublication {
	if auth != nil && auth.Transaction != nil && auth.Transaction.Kind == TxCreate {
		if auth.Transaction.Stage == StagePublishing {
			return routePublication{mode: compiler.AuthMode(auth.Transaction.TargetMode)}
		}
		return routePublication{prepared: true}
	}
	if auth != nil && auth.Mode != "" {
		return routePublication{mode: compiler.AuthMode(auth.Mode)}
	}
	return routePublication{}
}

// probeAgent sends `Create`'s anonymous probe to the Agent's card path through
// the Gateway's serving listener (§3.3.3).
func (r *AgentReconciler) probeAgent(ctx context.Context, agent *assaydv1alpha1.Agent) (AuthProbeAnswer, error) {
	prober := r.AuthProbe
	if prober == nil {
		if r.Gateway.ServingURL == "" {
			return AuthProbeAnswer{}, fmt.Errorf("--gateway-serving-url is unset, so there is no " +
				"address to probe")
		}
		prober = httpAuthProber{timeout: DefaultCardFetchTimeout}
	}
	// Built from its parts, never concatenated: the card path is the Agent
	// author's, and appended to the listener it could name the host that
	// answers this probe — and so forge the 401 a route is published on.
	target, err := probeURL(r.Gateway.ServingURL, cardPath(agent))
	if err != nil {
		return AuthProbeAnswer{}, err
	}
	return prober.Probe(ctx, AuthProbeRequest{
		URL:  target,
		Host: r.Gateway.Hostname(agent.Name, agent.Namespace),
	})
}

// cardPath is the path the operator's own card fetch requests, and the one
// every probe requests (§3.3.3).
func cardPath(agent *assaydv1alpha1.Agent) string {
	if agent.Spec.Card.Path != "" {
		return agent.Spec.Card.Path
	}
	return "/.well-known/agent-card.json"
}

func describeProbe(agent *assaydv1alpha1.Agent, a AuthProbeAnswer, err error) string {
	path := cardPath(agent)
	switch {
	case err != nil:
		return fmt.Sprintf("the last anonymous probe of %s got no answer: %v", path, err)
	case a.Code == 500:
		return fmt.Sprintf("the last anonymous probe of %s got 500: the route has no backend, and "+
			"the gateway replica that answered has not taken the policy yet", path)
	case a.Code == 404:
		return fmt.Sprintf("the last anonymous probe of %s got 404: the route is not attached to "+
			"the serving listener yet", path)
	}
	return fmt.Sprintf("the last anonymous probe of %s got %d, not the 401 that shows the route's "+
		"-auth refusing it", path, a.Code)
}

// ensureAuthPolicy is ApplyingPolicies' write: create, or update over owned
// fields, never server-side apply (§3.2).
func (r *AgentReconciler) ensureAuthPolicy(ctx context.Context, agent *assaydv1alpha1.Agent,
	desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	digest, err := compiler.Digest(desired)
	if err != nil {
		return nil, err
	}
	existing := NewAgentgatewayPolicy()
	switch err := r.Get(ctx, types.NamespacedName{Namespace: desired.GetNamespace(),
		Name: desired.GetName()}, existing); {
	case apierrors.IsNotFound(err):
		obj := desired.DeepCopy()
		if err := r.Create(ctx, obj); err != nil {
			return nil, fmt.Errorf("create policy %s in %s: %w", obj.GetName(), obj.GetNamespace(), err)
		}
		return obj, nil
	case err != nil:
		return nil, fmt.Errorf("read policy %s in %s: %w", desired.GetName(), desired.GetNamespace(), err)
	}
	return r.writeAuthPolicy(ctx, agent, existing, desired, digest)
}

// writeAuthPolicy converges an existing policy to desired over the fields the
// compiler owns: the three provenance labels and all of `spec` (§3.2). The
// comparison is the digest, which covers exactly those fields, so another
// writer's label or annotation is not drift and is kept.
func (r *AgentReconciler) writeAuthPolicy(ctx context.Context, agent *assaydv1alpha1.Agent,
	existing, desired *unstructured.Unstructured, digest string) (*unstructured.Unstructured, error) {
	if err := policyCollision(agent, existing); err != nil {
		return nil, err
	}
	if have, err := compiler.Digest(existing); err == nil && have == digest {
		return existing, nil
	}
	updated := existing.DeepCopy()
	labels := updated.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range desired.GetLabels() {
		labels[k] = v
	}
	updated.SetLabels(labels)
	updated.Object["spec"] = runtimeDeepCopy(desired.Object["spec"])
	if err := r.Update(ctx, updated); err != nil {
		return nil, fmt.Errorf("converge policy %s in %s: %w", updated.GetName(), updated.GetNamespace(), err)
	}
	return updated, nil
}

func runtimeDeepCopy(v any) any {
	u := &unstructured.Unstructured{Object: map[string]any{"v": v}}
	return u.DeepCopy().Object["v"]
}

// policyCollision is §3.2's name-and-label rule for the policy: a policy at
// this Agent's -auth name is this Agent's only when it carries this Agent's
// UID. Any other, another Agent's, a deleted predecessor's, or one carrying
// no UID, is refused and never taken over. It is reported as
// ForeignTrafficPolicy while it targets the route, and the transactions hold
// before this is reached (foreignAtOwnName). A71 converged a predecessor's;
// slice PR 5's second review made one rule for every mode (A72).
func policyCollision(agent *assaydv1alpha1.Agent, existing *unstructured.Unstructured) error {
	l := existing.GetLabels()
	if l[LabelAgentUID] == string(agent.UID) {
		return nil
	}
	return fmt.Errorf("policy %s/%s has this Agent's -auth name and does not carry its UID (it carries "+
		"%q, for Agent %s/%s). By design 03 §3.2's name-and-label rule it is not this Agent's, so it is "+
		"left as it is rather than taken over", existing.GetNamespace(), existing.GetName(),
		l[LabelAgentUID], l[LabelAgentNamespace], l[LabelAgent])
}

// authPolicyIntact reads the stored `<agent>-auth` and reports whether it is
// still exactly the target. Absent, or changed in an owned field, is not.
func (r *AgentReconciler) authPolicyIntact(ctx context.Context, agent *assaydv1alpha1.Agent, runNS string,
	target compiler.AuthTarget) (*unstructured.Unstructured, bool, error) {
	if target.Policy == nil {
		return nil, true, nil
	}
	p := NewAgentgatewayPolicy()
	switch err := r.Get(ctx, types.NamespacedName{Namespace: runNS, Name: target.Policy.GetName()}, p); {
	case apierrors.IsNotFound(err):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("read policy %s in %s: %w", target.Policy.GetName(), runNS, err)
	}
	d, err := compiler.Digest(p)
	if err != nil {
		return nil, false, err
	}
	return p, d == target.Digest, nil
}

// routeConverged is §3.3.2's tuple for an HTTPRoute: `Accepted=True` and
// `ResolvedRefs=True` from the assayd Gateway, both at the route's current
// generation. There is no `Programmed` condition to wait for.
func routeConverged(rt *gatewayv1.HTTPRoute, gw GatewayConfig) (bool, string) {
	where := fmt.Sprintf("route %s/%s at generation %d", rt.Namespace, rt.Name, rt.Generation)
	for _, p := range rt.Status.Parents {
		ns := rt.Namespace
		if p.ParentRef.Namespace != nil {
			ns = string(*p.ParentRef.Namespace)
		}
		if string(p.ParentRef.Name) != gw.Name || ns != gw.Namespace {
			continue
		}
		for _, t := range []string{"Accepted", "ResolvedRefs"} {
			c := meta.FindStatusCondition(p.Conditions, t)
			switch {
			case c == nil:
				return false, fmt.Sprintf("%s: Gateway %s/%s reports no %s condition", where, gw.Namespace, gw.Name, t)
			case c.ObservedGeneration != rt.Generation:
				return false, fmt.Sprintf("%s: %s is reported for generation %d", where, t, c.ObservedGeneration)
			case c.Status != metav1.ConditionTrue:
				return false, fmt.Sprintf("%s: %s is %s, reason %s: %s", where, t, c.Status, c.Reason, c.Message)
			}
		}
		return true, ""
	}
	return false, fmt.Sprintf("%s: Gateway %s/%s has written no status for it", where, gw.Namespace, gw.Name)
}

// policyConverged is §3.3.2's tuple for an AgentgatewayPolicy: an ancestor
// that is the assayd GATEWAY, not the target route, with `Accepted=True`,
// reason `Valid`, and `Attached=True`, both at the policy's current
// generation; and no synthetic `StatusSummary` ancestor, whose presence is a
// negative signal. An empty ancestor list is a failure state, not a pending
// one: an unsupported target yields no ancestors and no conditions.
//
// `reason == Valid` is the controller's translation, not a proxy's
// acknowledgement (§3.3.2). This proves control-plane convergence only, which
// is why `Create` then probes.
func policyConverged(p *unstructured.Unstructured, gw GatewayConfig) (bool, string) {
	where := fmt.Sprintf("policy %s/%s at generation %d", p.GetNamespace(), p.GetName(), p.GetGeneration())
	ancestors, _, _ := unstructured.NestedSlice(p.Object, "status", "ancestors")
	if len(ancestors) == 0 {
		return false, where + ": it reports no ancestors. A policy whose target is not supported " +
			"reports none at all, so this is a failure state if it persists, not only a pending one"
	}
	var ours map[string]any
	for _, a := range ancestors {
		m, _ := a.(map[string]any)
		ref, _ := m["ancestorRef"].(map[string]any)
		group, _ := ref["group"].(string)
		kind, _ := ref["kind"].(string)
		name, _ := ref["name"].(string)
		ns, _ := ref["namespace"].(string)
		if group == "agentgateway.dev" && name == "StatusSummary" {
			return false, where + ": it carries agentgateway's synthetic StatusSummary ancestor, " +
				"which is written when the policy attached to nothing (" + describeConditions(m) + ")"
		}
		if group == gatewayv1.GroupName && kind == "Gateway" && name == gw.Name && ns == gw.Namespace {
			ours = m
		}
	}
	if ours == nil {
		return false, fmt.Sprintf("%s: no ancestor is Gateway %s/%s", where, gw.Namespace, gw.Name)
	}
	for _, want := range []struct{ typ, reason string }{{"Accepted", "Valid"}, {"Attached", ""}} {
		c, ok := findUnstructuredCondition(ours, want.typ)
		switch {
		case !ok:
			return false, fmt.Sprintf("%s: Gateway %s/%s reports no %s condition", where, gw.Namespace, gw.Name, want.typ)
		case c.ObservedGeneration != p.GetGeneration():
			return false, fmt.Sprintf("%s: %s is reported for generation %d", where, want.typ, c.ObservedGeneration)
		case c.Status != metav1.ConditionTrue:
			return false, fmt.Sprintf("%s: %s is %s, reason %s: %s", where, want.typ, c.Status, c.Reason, c.Message)
		case want.reason != "" && c.Reason != want.reason:
			return false, fmt.Sprintf("%s: %s is True with reason %s, not %s", where, want.typ, c.Reason, want.reason)
		}
	}
	return true, ""
}

func findUnstructuredCondition(ancestor map[string]any, typ string) (metav1.Condition, bool) {
	conds, _ := ancestor["conditions"].([]any)
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if t, _ := m["type"].(string); t != typ {
			continue
		}
		out := metav1.Condition{Type: typ}
		s, _ := m["status"].(string)
		out.Status = metav1.ConditionStatus(s)
		out.Reason, _ = m["reason"].(string)
		out.Message, _ = m["message"].(string)
		switch g := m["observedGeneration"].(type) {
		case int64:
			out.ObservedGeneration = g
		case float64:
			out.ObservedGeneration = int64(g)
		}
		return out, true
	}
	return metav1.Condition{}, false
}

func describeConditions(ancestor map[string]any) string {
	conds, _ := ancestor["conditions"].([]any)
	parts := make([]string, 0, len(conds))
	for _, c := range conds {
		m, _ := c.(map[string]any)
		parts = append(parts, fmt.Sprintf("%v=%v/%v", m["type"], m["status"], m["reason"]))
	}
	return strings.Join(parts, ", ")
}
