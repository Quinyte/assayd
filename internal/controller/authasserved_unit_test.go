// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
)

// Deleting a policy at the Agent's own -auth name is a way out only where the
// operator would write one back, and what it would write is the transaction's
// target while one is in the slot, not the digest last served (issue #365).
//
// Mutations: read AppliedDigest whatever the slot holds; drop any one case of
// foreignAdvice's switch.
func TestTheDeleteAdviceFollowsWhatWouldBeWrittenBack(t *testing.T) {
	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-1"}}
	p, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: "a", AgentNamespace: "ns", AgentUID: "uid-1",
		RunNamespace: "run"})
	if err != nil {
		t.Fatal(err)
	}
	renders, err := compiler.Digest(p)
	if err != nil {
		t.Fatal(err)
	}
	other := "sha256:" + strings.Repeat("0", 64)
	apikey := string(compiler.AuthModeAPIKey)
	const (
		deleteIt = "delete it: the operator then writes this Agent's own policy there"
		upgraded = "this operator renders another policy than the one status.auth records"
		refused  = "Adopt is refused"
		external = "no policy for an external Agent"
	)
	served := func(digest string) *assaydv1alpha1.AuthStatus {
		return &assaydv1alpha1.AuthStatus{Mode: apikey, AppliedDigest: digest}
	}
	during := func(auth *assaydv1alpha1.AuthStatus, kind, target string) *assaydv1alpha1.AuthStatus {
		auth.Transaction = &assaydv1alpha1.AuthTransaction{Kind: kind, TargetMode: apikey, TargetDigest: target}
		return auth
	}
	for name, tc := range map[string]struct {
		auth     *assaydv1alpha1.AuthStatus
		external bool
		want     string // "" where no policy of this Agent's is written at all
	}{
		"served, digest rendered":       {auth: served(renders), want: deleteIt},
		"served, digest not rendered":   {auth: served(other), want: upgraded},
		"first Create, target rendered": {auth: during(&assaydv1alpha1.AuthStatus{}, TxCreate, renders), want: deleteIt},
		"Lock, target not rendered":     {auth: during(served(renders), TxLock, other), want: upgraded},
		"a refused Adopt":               {auth: during(&assaydv1alpha1.AuthStatus{}, TxAdopt, renders), want: refused},
		"edited to run elsewhere":       {auth: served(renders), external: true, want: external},
		"served under auth none":        {auth: &assaydv1alpha1.AuthStatus{Mode: string(compiler.AuthModeNone)}},
	} {
		t.Run(name, func(t *testing.T) {
			a := agent.DeepCopy()
			if tc.external {
				a.Spec.External = &assaydv1alpha1.ExternalAgent{Endpoint: "https://a.example.com"}
			}
			got := foreignAdvice(a, "run", &assaydv1alpha1.AgentStatus{Auth: tc.auth}, true)
			for _, s := range []string{deleteIt, upgraded, refused, external} {
				if strings.Contains(got, s) != (s == tc.want) {
					t.Errorf("the advice reads %q, want %q alone", got, tc.want)
				}
			}
			keeps := tc.want != "" && tc.want != deleteIt
			if strings.Contains(got, "Do not delete it on its own") != keeps ||
				strings.HasPrefix(got, "Remove it (") == keeps ||
				strings.Contains(got, onlyAtTheAuthStep) != (tc.want == deleteIt) {
				t.Errorf("the advice reads %q", got)
			}
		})
	}
}

// A claim raised after design 34's report, or held from an earlier pass, is
// appended to it on GovernanceSkipped and does not retire it.
//
// Mutation: leave AuthPolicyNotAsServed out of governanceKeptAbove.
func TestALaterClaimIsAppendedToAPolicyNotAsServed(t *testing.T) {
	const report, claim = "the policy is not the one served", "the Gateway reports the policy broken"
	stored := &assaydv1alpha1.Agent{Status: assaydv1alpha1.AgentStatus{Conditions: []metav1.Condition{{
		Type: string(assaydv1alpha1.CondGovernanceSkipped), Status: metav1.ConditionTrue,
		Reason: ReasonAuthPolicyNotAttached, Message: claim}}}}
	for name, add := range map[string]func(*conditionSet){
		"raised": func(c *conditionSet) { appendGovernance(c, ReasonAuthPolicyNotAttached, claim) },
		"held":   func(c *conditionSet) { holdGovernance(stored, c, claim, "") },
	} {
		t.Run(name, func(t *testing.T) {
			conds := newConditionSet(1)
			conds.set(assaydv1alpha1.CondGovernanceSkipped, metav1.ConditionTrue, ReasonAuthPolicyNotAsServed, report)
			add(conds)
			c, _ := conds.get(assaydv1alpha1.CondGovernanceSkipped)
			if c.Reason != ReasonAuthPolicyNotAsServed || !strings.HasPrefix(c.Message, report) ||
				!strings.Contains(c.Message, ReasonAuthPolicyNotAttached) || !strings.Contains(c.Message, claim) {
				t.Errorf("GovernanceSkipped is %s: %s", c.Reason, c.Message)
			}
		})
	}
}

// The first pass after an upgrade may carry a message that v0.8.0 stored, and a
// later one a message this build stored under another state. Both get the advice
// that is true now, and keep what stood beside it.
//
// Mutations: change a word of foreignHeadEnd; leave out what follows the advice.
func TestAStoredForeignMessageIsBroughtUpToDate(t *testing.T) {
	// Word for word from v0.8.0's reportForeign.
	const (
		head = ": a traffic policy the operator did not emit targets this Agent's route. Two same-level " +
			"traffic policies on one target resolve at random, per gateway replica and per restart, so this " +
			"Agent's -auth cannot be claimed while it stands, and no probe answer is taken. A route not yet " +
			"published is not published, a published route is not withdrawn, and the operator never deletes " +
			"it, because it is not this Agent's <agent>-auth by name and label. "
		plain = "Remove it (design 03 §3.2)"
		own   = ". run/a-auth sits at this Agent's own -auth name and does not carry its UID, so it is not " +
			"re-asserted. If it was this Agent's policy with its UID label removed, delete it: the operator " +
			"then writes this Agent's own policy there, for a served Agent by the Lock of a missing policy"
		beside = " | GatewayAuthPolicy: another cause | and a note"
	)
	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-1"}}
	p, err := compiler.AuthPolicy(compiler.AuthInput{AgentName: "a", AgentNamespace: "ns", AgentUID: "uid-1",
		RunNamespace: "run"})
	if err != nil {
		t.Fatal(err)
	}
	renders, err := compiler.Digest(p)
	if err != nil {
		t.Fatal(err)
	}
	served := &assaydv1alpha1.AgentStatus{Auth: &assaydv1alpha1.AuthStatus{Mode: string(compiler.AuthModeAPIKey),
		AppliedDigest: renders}}
	upgraded := served.DeepCopy()
	upgraded.Auth.AppliedDigest = "sha256:" + strings.Repeat("0", 64)
	adopt := &assaydv1alpha1.AgentStatus{Auth: &assaydv1alpha1.AuthStatus{
		Transaction: &assaydv1alpha1.AuthTransaction{Kind: TxAdopt}}}

	for name, tc := range map[string]struct {
		stored, found string
		status        *assaydv1alpha1.AgentStatus
	}{
		"v0.8.0, still rendered":      {"run/a-auth" + head + plain + own, "run/a-auth", served},
		"v0.8.0, no longer rendered":  {"run/a-auth" + head + plain + own, "run/a-auth", upgraded},
		"v0.8.0, a refused Adopt":     {"run/a-auth" + head + plain, "run/a-auth", adopt},
		"v0.8.0, one of two policies": {"run/a-auth, run/b" + head + plain + own, "run/a-auth, run/b", upgraded},
		"this build, rendered again": {"run/a-auth" + head + foreignAdvice(agent, "run", upgraded, true),
			"run/a-auth", served},
	} {
		t.Run(name, func(t *testing.T) {
			want := tc.found + head + foreignAdvice(agent, "run", tc.status, true) + beside
			got := rebuiltForeign(tc.stored+beside, agent, "run", tc.status)
			if got != want {
				t.Errorf("the message became\n%s\nwant\n%s", got, want)
			}
			if again := rebuiltForeign(got, agent, "run", tc.status); again != got {
				t.Errorf("a second carry changed it to %q", again)
			}
		})
	}
	other := "run/intruder" + head + plain + beside
	if got := rebuiltForeign(other, agent, "run", upgraded); got != other {
		t.Errorf("a report of another policy became %q", got)
	}
}
