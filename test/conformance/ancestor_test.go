// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"testing"

	"github.com/Quinyte/assayd/internal/controller"
)

const policyGeneration int64 = 7

type ancestorReportCase struct {
	name              string
	rep               ancestorReport
	answer            policyAnswer
	converged         bool
	alsoReportGateway bool
}

func ancestorReportCases() []ancestorReportCase {
	cond := func(status, reason string) ancestorCondition {
		return ancestorCondition{Status: status, Reason: reason, ObservedGeneration: policyGeneration}
	}
	realGW := func(conds map[string]ancestorCondition) ancestorReport {
		return ancestorReport{
			Group: "gateway.networking.k8s.io", Kind: "Gateway",
			Name: "assayd", Namespace: "assayd-gateway", Conds: conds,
		}
	}
	synthetic := func(conds map[string]ancestorCondition) ancestorReport {
		return ancestorReport{
			Group: "agentgateway.dev", Kind: "Gateway", Name: "StatusSummary", Conds: conds,
		}
	}
	return []ancestorReportCase{
		{
			name:      "converged: the real Gateway, Accepted=True/Valid and Attached=True",
			rep:       realGW(map[string]ancestorCondition{"Accepted": cond("True", "Valid"), "Attached": cond("True", "Attached")}),
			answer:    answerHolding,
			converged: true,
		},
		{
			name:   "§5 shape 1: Accepted=False",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("False", "Invalid"), "Attached": cond("True", "Attached")}),
			answer: answerBroken,
		},
		{
			name:   "§5 shape 2: Accepted=True with a reason other than Valid — measured as PartiallyValid",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("True", "PartiallyValid"), "Attached": cond("True", "Attached")}),
			answer: answerBroken,
		},
		{
			name:   "§5 shape 3: Attached=False",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("True", "Valid"), "Attached": cond("False", "Pending")}),
			answer: answerBroken,
		},
		{
			name:   "§5 shape 4: the synthetic ancestor, even reporting Accepted=True/Valid",
			rep:    synthetic(map[string]ancestorCondition{"Accepted": cond("True", "Valid"), "Attached": cond("False", "Pending")}),
			answer: answerBroken,
		},
		{
			name:   "the synthetic ancestor with no conditions at all: its PRESENCE is the signal (§3.3.2, A81)",
			rep:    synthetic(map[string]ancestorCondition{}),
			answer: answerBroken,
		},
		{
			name: "the synthetic ancestor reporting a PERFECT tuple is still broken and still not " +
				"converged — the ancestor outranks its conditions, which is the only row that " +
				"separates converged's ancestor check from its condition checks",
			rep:    synthetic(map[string]ancestorCondition{"Accepted": cond("True", "Valid"), "Attached": cond("True", "Attached")}),
			answer: answerBroken,
		},
		{
			name: "Accepted=Unknown is NOT a break: policyReport counts it as known and falls through both arms. " +
				"This is the row the first transcription got wrong",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("Unknown", "Valid"), "Attached": cond("True", "Attached")}),
			answer: answerHolding,
		},
		{
			name: "Attached=Unknown is not a break either, and it holds — but it does not CONVERGE, " +
				"which is why the two predicates are not one",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("True", "Valid"), "Attached": cond("Unknown", "Pending")}),
			answer: answerHolding,
		},
		{
			name:   "Accepted=Unknown with the WRONG reason still holds: the reason arm needs an explicit True",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("Unknown", "PartiallyValid"), "Attached": cond("True", "Attached")}),
			answer: answerHolding,
		},
		{
			name: "a GATEWAY-API ancestor that happens to be named StatusSummary is not synthetic — " +
				"a Gateway may carry any name, and reading the name alone would call a healthy " +
				"report a break",
			rep: ancestorReport{
				Group: "gateway.networking.k8s.io", Kind: "Gateway", Name: "StatusSummary",
				Namespace: "assayd-gateway",
				Conds: map[string]ancestorCondition{
					"Accepted": cond("True", "Valid"), "Attached": cond("True", "Attached")},
			},
			answer:    answerHolding,
			converged: true,
		},
		{
			name: "an agentgateway.dev ancestor that is NOT StatusSummary is not synthetic: the " +
				"signal is the group AND the name, and dropping either half of that is the " +
				"mutation this row exists for",
			rep: ancestorReport{
				Group: "agentgateway.dev", Kind: "Gateway", Name: "SomethingElse",
				Conds: map[string]ancestorCondition{
					"Accepted": cond("True", "Valid"), "Attached": cond("True", "Attached")},
			},
			answer:            answerHolding,
			converged:         true,
			alsoReportGateway: true,
		},
		{
			name:   "unknown: no conditions on the real Gateway's ancestor",
			rep:    realGW(map[string]ancestorCondition{}),
			answer: answerUnknown,
		},
		{
			name:   "unknown: Accepted alone, Attached absent",
			rep:    realGW(map[string]ancestorCondition{"Accepted": cond("True", "Valid")}),
			answer: answerUnknown,
		},
		{
			name:   "unknown: Attached alone, Accepted absent",
			rep:    realGW(map[string]ancestorCondition{"Attached": cond("True", "Attached")}),
			answer: answerUnknown,
		},
		{
			name:   "an absent condition does not hide a break in the other one",
			rep:    realGW(map[string]ancestorCondition{"Attached": cond("False", "Pending")}),
			answer: answerBroken,
		},
	}
}

// TestAncestorReportTranscribesPolicyReport pins the cluster predicates
// against the expected answers, including convergence. The same untagged
// cases cross-check answer against the controller at the current generation
// in TestAncestorReportMatchesControllerPolicyReport (design 03 A82).
func TestAncestorReportTranscribesPolicyReport(t *testing.T) {
	for _, tc := range ancestorReportCases() {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rep.answer(); got != tc.answer {
				t.Errorf("answer() = %v, want %v", got, tc.answer)
			}
			if got := tc.rep.broken(); got != (tc.answer == answerBroken) {
				t.Errorf("broken() = %v, want %v", got, tc.answer == answerBroken)
			}
			if got := tc.rep.converged(); got != tc.converged {
				t.Errorf("converged() = %v, want %v", got, tc.converged)
			}
			if tc.converged && tc.answer != answerHolding {
				t.Fatal("a converged report must also be holding, or the two predicates disagree " +
					"about the state the cluster cases wait for")
			}
		})
	}
}

func TestAncestorReportMatchesControllerPolicyReport(t *testing.T) {
	for _, tc := range ancestorReportCases() {
		t.Run(tc.name, func(t *testing.T) {
			rep := tc.rep
			conditions := make([]any, 0, len(rep.Conds))
			for typ, c := range rep.Conds {
				conditions = append(conditions, map[string]any{
					"type": typ, "status": c.Status, "reason": c.Reason, "message": c.Message,
					"observedGeneration": c.ObservedGeneration,
				})
			}
			ancestor := func(group, kind, name, namespace string) map[string]any {
				return map[string]any{
					"ancestorRef": map[string]any{
						"group": group, "kind": kind, "name": name, "namespace": namespace,
					},
					"conditions": conditions,
				}
			}
			gw := controller.GatewayConfig{Name: rep.Name, Namespace: rep.Namespace}
			ancestors := []any{ancestor(rep.Group, rep.Kind, rep.Name, rep.Namespace)}
			if tc.alsoReportGateway {
				// answer reads conditions on an already selected ancestor.
				// The controller ignores the foreign ref unless it mistakes it
				// for StatusSummary, so also put those conditions on its Gateway.
				gw = controller.GatewayConfig{Name: "assayd", Namespace: "assayd-gateway"}
				ancestors = append(ancestors, ancestor("gateway.networking.k8s.io", "Gateway", gw.Name, gw.Namespace))
			}
			p := controller.NewAgentgatewayPolicy()
			p.SetGeneration(policyGeneration)
			p.Object["status"] = map[string]any{"ancestors": ancestors}

			answer := rep.answer()
			known, broken := controller.PolicyReport(p, gw)
			if known != (answer != answerUnknown) || broken != (answer == answerBroken) {
				t.Errorf("answer() = %v, policyReport known=%t broken=%t", answer, known, broken)
			}
		})
	}
}
