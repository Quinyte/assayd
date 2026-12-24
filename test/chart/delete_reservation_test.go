// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"strings"
	"testing"
)

// Design 07 A11 (#177, the owner's D3): the reservations cover DELETE. What a
// DELETE is admitted for is measured in test/envtest
// (admission_delete_test.go) against a real API server; this pins what the
// chart says, so that a policy cannot quietly drop DELETE again, and so that
// the two policies A11 leaves out stay out.

// The six reservations A11's table lists.
var deleteReserved = []string{
	"assayd-gateway-routes",
	"assayd-run-namespace-routes",
	"assayd-gateway-policies",
	"assayd-api-keys",
	"assayd-tool-objects",
	"assayd-gateway-backends",
}

func TestTheReservationsCoverDelete(t *testing.T) {
	policies := byName(render(t), "ValidatingAdmissionPolicy")
	for _, name := range deleteReserved {
		p := policies[name]
		if p == nil {
			t.Errorf("the chart renders no ValidatingAdmissionPolicy %s", name)
			continue
		}
		rules := toList(dig(dig(p, "spec"), "matchConstraints")["resourceRules"])
		if len(rules) == 0 {
			t.Errorf("policy %s has no resource rules", name)
		}
		for i, r := range rules {
			rm, _ := r.(map[string]any)
			if !contains(toStrings(rm["operations"]), "DELETE") {
				t.Errorf("policy %s resource rule %d matches %v, without DELETE: anyone with RBAC "+
					"may delete what it reserves (design 07 A11)", name, i, toStrings(rm["operations"]))
			}
		}
		// The namespace controller is admitted by the namespace's state, read
		// from namespaceObject, and not by a username that depends on how
		// kube-controller-manager runs.
		released := variable(t, p, "released")
		if !strings.Contains(released, "namespaceObject") || !strings.Contains(released, "deletionTimestamp") {
			t.Errorf("policy %s's released does not read the namespace's deletionTimestamp: %s", name, released)
		}
		// The garbage collector is admitted to delete an object that carries
		// an ownerReference, under the two usernames it can run as, and no
		// other.
		collected := variable(t, p, "collected")
		for _, want := range []string{"oldObject.metadata.ownerReferences",
			"request.userInfo.username in ['system:serviceaccount:kube-system:generic-garbage-collector', 'system:kube-controller-manager']"} {
			if !strings.Contains(collected, want) {
				t.Errorf("policy %s's collected lacks %q: %s", name, want, collected)
			}
		}
		// A DELETE is a write unless the namespace is terminating or the
		// collector removes a dependent; the writer check each policy already
		// has then decides it.
		touched := variable(t, p, "touched")
		if !strings.HasPrefix(touched, "variables.deleting ? !(variables.released || variables.collected) : (") {
			t.Errorf("policy %s's touched does not make a DELETE a write: %s", name, touched)
		}
		if got := variable(t, p, "deleting"); got != "request.operation == 'DELETE'" {
			t.Errorf("policy %s's deleting is %q", name, got)
		}
	}
}

// A11 leaves the namespace labels and the EvalSuite writers out, each for a
// reason it records. Adding DELETE to either is a design change, not a fix.
func TestTheNamespaceLabelsAndEvalSuitePoliciesDoNotMatchDelete(t *testing.T) {
	policies := byName(render(t), "ValidatingAdmissionPolicy")
	for _, name := range []string{"assayd-namespace-labels", "assayd-evalsuite-writers"} {
		p := policies[name]
		if p == nil {
			t.Errorf("the chart renders no ValidatingAdmissionPolicy %s", name)
			continue
		}
		for i, r := range toList(dig(dig(p, "spec"), "matchConstraints")["resourceRules"]) {
			rm, _ := r.(map[string]any)
			if contains(toStrings(rm["operations"]), "DELETE") {
				t.Errorf("policy %s resource rule %d matches DELETE; design 07 A11 leaves it out", name, i)
			}
		}
	}
}

// A11's adoption rule: an ownerReference the object carried before it was
// reserved must not survive the write that reserves it, for everyone, in the
// two reservations an object can enter by a writer's UPDATE. The other four
// have no such entry, so they declare no such rule.
func TestAnOwnedObjectCannotBeAdoptedIntoAReservation(t *testing.T) {
	policies := byName(render(t), "ValidatingAdmissionPolicy")
	for name, entry := range map[string]string{
		"assayd-api-keys":       "!(has(oldObject.metadata.labels) && 'assayd.dev/api-keys' in oldObject.metadata.labels)",
		"assayd-gateway-routes": "size(variables.wasAttached) == 0",
	} {
		p := policies[name]
		if p == nil {
			t.Fatalf("the chart renders no ValidatingAdmissionPolicy %s", name)
		}
		adopts := variable(t, p, "adoptsOwned")
		for _, want := range []string{"request.operation == 'UPDATE'", entry,
			"object.metadata.ownerReferences.exists(o, oldObject.metadata.ownerReferences.exists(p, p.uid == o.uid))"} {
			if !strings.Contains(adopts, want) {
				t.Errorf("policy %s's adoptsOwned lacks %q: %s", name, want, adopts)
			}
		}
		found := false
		for _, v := range toList(dig(p, "spec")["validations"]) {
			vm, _ := v.(map[string]any)
			if vm["expression"] == "!variables.adoptsOwned" {
				found = true
			}
		}
		if !found {
			t.Errorf("policy %s has no validation `!variables.adoptsOwned`, exempting no identity", name)
		}
	}
}
