// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
)

const authPolicyNotAsServed = "AuthPolicyNotAsServed"

// Design 34 E8, on the gateway this run installed: a served API-key Agent whose
// own -auth policy no longer is the one that was served says so, at a moment
// when the gateway answers a caller with no key, and following the message ends
// it.
//
// The change is made as the operator's own identity, because assayd-gateway-
// policies refuses everyone else in a run namespace (design 03 §6).
//
// A neighbour is served beside it and never touched. It is what holds the
// comparison to this cluster's CRD: a default that agentgateway's CRD filled in
// inside the fields assayd renders would make every served policy differ from
// its recorded digest (design 34 §3), and envtest installs another CRD version.
func TestAnAuthPolicyThatIsNotTheOneServedIsReportedAndHealed(t *testing.T) {
	requireCluster(t)
	requireOperator(t)
	img := responderImage(t)
	gwNS, gwName := requireGateway(t)
	ctx := context.Background()
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)

	const name, untouched = "notasserved", "asserved"
	for _, n := range []string{untouched, name} {
		deployResponder(t, ctx, n, img)
	}
	for _, n := range []string{untouched, name} {
		waitForPublishedRoute(t, ctx, n, 3*time.Minute)
		assertServedUnderAPIKey(t, ctx, n)
		waitForReason(t, ctx, n, assaydv1alpha1.CondReady, "Available", 2*time.Minute)
	}
	neighbour := getOwnAuthPolicy(t, ctx, untouched)
	neighbourReady := waitForReason(t, ctx, untouched, assaydv1alpha1.CondReady, "Available", time.Minute)

	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:8080", gatewayService(t, ctx, gwNS, gwName), gwNS) +
		a2aSendMessage
	host := emittedHostname(t, name, "assayd-e2e")
	body := sendMessage("not as served")
	waitForCode(t, ctx, "notserved-before", url, host, body, "401", 2*time.Minute,
		"an anonymous caller of a served API-key Agent must be refused")

	asOperator := operatorClient(t)
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		p := getOwnAuthPolicy(t, ctx, name)
		labels := p.GetLabels()
		delete(labels, compiler.LabelAgentUID)
		p.SetLabels(labels)
		refs, _, err := unstructured.NestedSlice(p.Object, "spec", "targetRefs")
		if err != nil || len(refs) != 1 {
			return fmt.Errorf("the served policy's targetRefs are %v (%v), want one", refs, err)
		}
		refs[0].(map[string]any)["name"] = "nothing-here"
		if err := unstructured.SetNestedSlice(p.Object, refs, "spec", "targetRefs"); err != nil {
			return err
		}
		return asOperator.Update(ctx, p)
	}); err != nil {
		t.Fatalf("change the policy as the operator's identity: %v", err)
	}

	// The report, inside a minute: the policy watch wakes the operator, and the
	// Agent's own timed requeue is five minutes.
	for _, typ := range []assaydv1alpha1.ConditionType{assaydv1alpha1.CondPolicyApplyIncomplete,
		assaydv1alpha1.CondGovernanceSkipped, assaydv1alpha1.CondReady, assaydv1alpha1.CondDegraded} {
		c := waitForReason(t, ctx, name, typ, authPolicyNotAsServed, time.Minute)
		if want := "Delete the object: the operator then writes its own"; !strings.Contains(c.Message, want) {
			t.Errorf("%s does not say %q: %s", typ, want, c.Message)
		}
	}
	// What the message says may be true is true here: the gateway answers a
	// caller with no key, and the operator withdrew nothing.
	waitForCode(t, ctx, "notserved-open", url, host, body, "200", 2*time.Minute,
		"the message says this route may be open without authentication, and the operator does not withdraw it")
	changed := getOwnAuthPolicy(t, ctx, name)
	if _, ok := changed.GetLabels()[compiler.LabelAgentUID]; ok {
		t.Errorf("the operator took the object back; design 34 only reports it: %v", changed.GetLabels())
	}

	// The way out the message names.
	if err := asOperator.Delete(ctx, changed, client.Preconditions{UID: ptr(changed.GetUID())}); err != nil {
		t.Fatalf("delete the object as the message says: %v", err)
	}
	waitForReason(t, ctx, name, assaydv1alpha1.CondReady, "Available", 7*time.Minute)
	if again := getOwnAuthPolicy(t, ctx, name); again.GetUID() == changed.GetUID() {
		t.Errorf("Ready again with the deleted object still there (%s)", again.GetUID())
	}
	waitForCode(t, ctx, "notserved-after", url, host, body, "401", 2*time.Minute,
		"the operator wrote its own policy back, so an anonymous caller must be refused")
	assertServedUnderAPIKey(t, ctx, name)

	// The neighbour was never reported: its Ready has not changed since before
	// its neighbour's policy was, and its object is the one it was served with.
	now := waitForReason(t, ctx, untouched, assaydv1alpha1.CondReady, "Available", time.Minute)
	if !now.LastTransitionTime.Equal(&neighbourReady.LastTransitionTime) {
		t.Errorf("the untouched Agent's Ready changed at %s, having stood since %s", now.LastTransitionTime,
			neighbourReady.LastTransitionTime)
	}
	if p := getOwnAuthPolicy(t, ctx, untouched); p.GetUID() != neighbour.GetUID() ||
		p.GetGeneration() != neighbour.GetGeneration() {
		t.Error("the untouched Agent's policy was rewritten")
	}
	var a assaydv1alpha1.Agent
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: "assayd-e2e", Name: untouched}, &a); err != nil {
		t.Fatal(err)
	}
	for _, c := range a.Status.Conditions {
		if strings.Contains(c.Reason+c.Message, authPolicyNotAsServed) {
			t.Errorf("the untouched Agent is reported: %s=%s/%s: %s", c.Type, c.Status, c.Reason, c.Message)
		}
	}
}

func getOwnAuthPolicy(t *testing.T, ctx context.Context, agentName string) *unstructured.Unstructured {
	t.Helper()
	name, err := compiler.AuthPolicyName(agentName)
	if err != nil {
		t.Fatal(err)
	}
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(agentgatewayPolicyGVK)
	if err := k8s.Get(ctx, types.NamespacedName{Namespace: runNS, Name: name}, p); err != nil {
		t.Fatalf("read %s/%s: %v", runNS, name, err)
	}
	return p
}
