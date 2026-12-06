//go:build cluster

// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package conformance

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/controller"
)

// publishedWithAuth writes an Agent's serving route, published on conf-rev1,
// waits for it to serve, then writes the compiler's `<agent>-auth` and waits
// for it to refuse an anonymous request. It returns the route's hostname.
func publishedWithAuth(t *testing.T, gw, agent string) string {
	t.Helper()
	route, _ := compiler.ServingRouteName(agent)
	host := sliceHost(agent)
	if err := apply(t, servingRoute(t, agent, "conf-rev1")); err != nil {
		t.Fatal(err)
	}
	deleteLater(t, "httproute", sliceNS, route)
	awaitCode(t, gw, servingPort, host, cardPath, "", 200, []int{404}, 2*time.Minute, agent+": the open route")
	p := authPolicy(t, agent)
	applyObject(t, p)
	deleteLater(t, "agentgatewaypolicy", sliceNS, p.GetName())
	requireAttached(t, p.GetName())
	awaitCode(t, gw, servingPort, host, cardPath, "", 401, []int{200}, controller.AuthTransactionDeadline,
		agent+": <agent>-auth enforcing")
	return host
}

func codes(t *testing.T, n int, gw string, port int, host, key string) []int {
	t.Helper()
	var out []int
	for i := 0; i < n; i++ {
		out = append(out, send(t, gw, port, host, cardPath, key).code)
	}
	return out
}

func all(cs []int, want int) bool {
	for _, c := range cs {
		if c != want {
			return false
		}
	}
	return len(cs) > 0
}

// deleteAndWaitLater removes an object when the test ends and waits until it
// is gone, so a re-run on a kept cluster does not apply into a namespace or a
// Gateway that is still being deleted. An empty ns is a cluster-scoped kind.
func deleteAndWaitLater(t *testing.T, kind, ns, name string) {
	t.Cleanup(func() {
		args := []string{"delete", kind, name, "--ignore-not-found", "--wait=true", "--timeout=180s"}
		if ns != "" {
			args = append(args, "-n", ns)
		}
		if out, err := kubectl(t, args...); err != nil {
			t.Logf("clean up %s %s: %s", kind, name, out)
		}
	})
}

// Every wait below is for a NEW answer, with the old one allowed on the way,
// through awaitCode. An earlier helper, settle, returned the first three
// answers that agreed, stale or not, so a wait for a key set or a policy to
// land passed on the old state whenever it had not landed yet; it passed in
// practice only because propagation beat about 100 ms, and on a loaded
// gateway it would have failed naming the wrong cause (an independent review
// of this change).

// ---- §8.1 cluster case 3: a key set in another namespace ------------------

// TestSliceAKeySetInAnotherNamespaceDoesNotAdmit measures the reach of
// `configMapSelector`, which the CRD does not state (§3.4.4: "That is
// unmeasured"). A ConfigMap carrying the product's key-source label, in a
// namespace other than the policy's, holds a key in the one group the policy
// admits. That key gets 401, as an unknown key does: the selector reached
// only the policy's own namespace. A key in the policy's namespace, in the
// same group, is admitted in the same round, so the 401 is not a policy that
// refuses everyone.
//
// It is what §3.4.4's tenancy sentence waited on: a labelled ConfigMap in
// another namespace mints no principal for this policy. It measures one
// other namespace on one release; it does not prove that no selector ever
// reaches further.
func TestSliceAKeySetInAnotherNamespaceDoesNotAdmit(t *testing.T) {
	gw := sliceFixture(t)
	const elsewhere = "conf-elsewhere"
	const keyElsewhere = "conf-elsewhere-key"
	// Written before the policy, so a selector that did reach it would have it
	// from the start. The namespace goes with its key set when the test ends.
	if err := apply(t, fmt.Sprintf(`
apiVersion: v1
kind: Namespace
metadata: {name: %s}
---
%s`, elsewhere, keySet(elsewhere, "conf-elsewhere-keys", map[string]string{keyElsewhere: sliceTeam}))); err != nil {
		t.Fatal(err)
	}
	deleteAndWaitLater(t, "namespace", "", elsewhere)
	host := publishedWithAuth(t, gw, agentName("xns"))
	awaitCode(t, gw, servingPort, host, cardPath, keyTeam, 200, nil, time.Minute,
		"a key in the policy's own namespace, in its group: the control must be admitted, or this "+
			"case measures a policy that refuses everyone")
	// A canary in the policy's own namespace, written AFTER the other
	// namespace's key set. Once the gateway admits it, the key sets have been
	// read at least up to that write, so a selector that reached the other
	// namespace would have its key by now. Without it, five quick 401s could be
	// a key set not yet read. That rests on the controller reading ConfigMap
	// events in order, which one cluster-wide watch delivers; it is not
	// measured separately.
	canary := "conf-xns-canary-" + runID
	if err := apply(t, keySet(sliceNS, "conf-xns-canary", map[string]string{canary: sliceTeam})); err != nil {
		t.Fatal(err)
	}
	deleteLater(t, "configmap", sliceNS, "conf-xns-canary")
	awaitCode(t, gw, servingPort, host, cardPath, canary, 200, []int{401}, 2*time.Minute,
		"the canary written after the other namespace's key set: until it is admitted the key sets "+
			"have not been read, and nothing below measures the other namespace's")
	if got := codes(t, 5, gw, servingPort, host, keyElsewhere); !all(got, 401) {
		t.Errorf("a key in the admitted group, stored only in namespace %s, got %v; want 401 every "+
			"time. Anything else means configMapSelector reaches another namespace, and §3.4.4's "+
			"group rule is no tenancy boundary: a labelled ConfigMap anywhere mints a principal",
			elsewhere, got)
	}
}

// ---- §8.1 cluster case 4: a duplicate keyHash -----------------------------

// dupWrites is how many times the duplicate is rewritten. Each write swaps
// which ConfigMap gives the key which group, and every second pair of writes
// reverses the order the two ConfigMaps are written in, so a winner chosen by
// name and one chosen by write order give different answers.
//
// The case asserts that the key is admitted at least once and refused at
// least once, and that is probabilistic. In the three runs the research note
// quotes, the rarer outcome came up in 2, 4 and 2 of 8 writes, so take its
// rate as at least 1 in 4. Treating the writes as independent, which is
// assumed and not measured, a gateway behaving as measured fails the case by
// chance with probability 0.75^N + 0.25^N. At the earlier N = 8 that is about
// 10%. At N = 28 it is 0.75^28 ≈ 3.2 × 10⁻⁴ (ln 0.75 ≈ −0.2877, × 28 ≈
// −8.06), plus 0.25^28, which is negligible: about 0.03%, under the 0.1% an
// independent review of this change asked for. 28 keeps the four-write
// pattern whole. 24 would be just over 0.1%.
const dupWrites = 28

// dupAnswers is how many answers are taken once a write has landed. All must
// agree.
const dupAnswers = 30

// TestSliceADuplicateKeyHashIsNotRefused measures the CRD's "the behavior is
// undefined" for one key hash stored in two selected ConfigMaps under two
// groups (§3.4.4: "writing a known key's hash under another group re-groups
// that credential rather than adding one").
//
// Each write carries a CANARY in each ConfigMap: a key of its own, new with
// every write, in the admitted group. The write is taken as landed only once
// both canaries are admitted. The first version of this case slept ten
// seconds instead, and its answers could come from a write that had not
// landed. An independent review of this change found it.
//
// Asserted: the duplicate is not refused, and the key never gets 401; once a
// write has landed, every one of dupAnswers answers is the same, admitted as
// one group or refused as the other; and across the writes the key is
// admitted at least once and refused at least once, so a duplicate does move a
// credential into and out of the admitted group. The last is probabilistic
// (dupWrites).
//
// WHICH ConfigMap wins: on agentgateway 1.8.1+, the source that sorts last by
// namespace/name wins (upstream #3885, shipped in 1.7.0). Both ConfigMaps are
// in sliceNS, so the name alone decides: "conf-dup-b" > "conf-dup-a", and
// conf-dup-b wins every write. This is asserted: if the winner differs, the
// test fails naming the rule so an upstream change fails loudly.
func TestSliceADuplicateKeyHashIsNotRefused(t *testing.T) {
	gw := sliceFixture(t)
	const keyDup = "conf-dup-key"
	deleteLater(t, "configmap", sliceNS, "conf-dup-a")
	deleteLater(t, "configmap", sliceNS, "conf-dup-b")
	canary := func(cm string, i int) string { return fmt.Sprintf("conf-canary-%s-%s-%d", cm, runID, i) }
	writeOne := func(cm, group string, i int) {
		t.Helper()
		if err := apply(t, keySet(sliceNS, "conf-dup-"+cm,
			map[string]string{keyDup: group, canary(cm, i): sliceTeam})); err != nil {
			t.Fatalf("the API server refused a duplicate key hash in ConfigMap conf-dup-%s: %v", cm, err)
		}
	}

	var host string
	var admitted, refused int
	byName := map[string]int{}
	byOrder := map[string]int{}
	for i := 0; i < dupWrites; i++ {
		groups := map[string]string{"a": sliceTeam, "b": "rogue"}
		if i%2 == 1 {
			groups = map[string]string{"a": "rogue", "b": sliceTeam}
		}
		order := []string{"a", "b"}
		if (i/2)%2 == 1 {
			order = []string{"b", "a"}
		}
		for _, cm := range order {
			writeOne(cm, groups[cm], i)
		}
		if host == "" {
			host = publishedWithAuth(t, gw, agentName("dup"))
		}
		for _, cm := range order {
			awaitCode(t, gw, servingPort, host, cardPath, canary(cm, i), 200, []int{401}, 2*time.Minute,
				fmt.Sprintf("write %d: the canary in conf-dup-%s; until it is admitted the write has not "+
					"landed, and nothing after it measures that write", i+1, cm))
		}
		got := codes(t, dupAnswers, gw, servingPort, host, keyDup)
		if !all(got, got[0]) {
			t.Fatalf("write %d: once the write had landed, the duplicated key's answers were %v. "+
				"They are not stable, so the gateway chooses per request, and §3.4.4's \"one of "+
				"the two groups\" is not what it does", i+1, got)
		}
		var winner string
		switch got[0] {
		case 200:
			admitted++
			winner = map[bool]string{true: "a", false: "b"}[groups["a"] == sliceTeam]
		case 403:
			refused++
			winner = map[bool]string{true: "a", false: "b"}[groups["a"] == "rogue"]
		default:
			t.Fatalf("write %d: the duplicated key got %v. A 401 means the gateway refused the "+
				"duplicate or dropped the key, which would make §3.4.4's re-grouping sentence "+
				"false; any other code is not an answer the group rule gives", i+1, got)
		}
		byName["conf-dup-"+winner]++
		if winner == order[1] {
			byOrder["written last"]++
		} else {
			byOrder["written first"]++
		}
		t.Logf("DUPLICATE-KEY write %d: a=%s b=%s, written %s then %s: HTTP %d, so conf-dup-%s won",
			i+1, groups["a"], groups["b"], order[0], order[1], got[0], winner)
	}
	t.Logf("DUPLICATE-KEY winners by name %v, by write order %v", byName, byOrder)

	// Assert the deterministic winner (owner decision #197, 2026-12-06, option a).
	// On agentgateway 1.8.1+, sources are sorted by namespace/name and the last one
	// wins (upstream #3885). Both ConfigMaps are in sliceNS, so "conf-dup-b" wins
	// every write. The key is admitted when conf-dup-b gives it the admitted group,
	// refused when conf-dup-b gives it the rogue group.
	const expectedWinner = "conf-dup-b"
	if byName[expectedWinner] != dupWrites {
		t.Errorf("%s won %d of %d writes; want %d. "+
			"agentgateway 1.8.1+ sorts sources by namespace/name and the last one wins (upstream #3885). "+
			"If this fails, the upstream sorting rule changed",
			expectedWinner, byName[expectedWinner], dupWrites, dupWrites)
	}

	// Each missing side still means something different. Never admitted: conf-dup-b
	// never gave the key the admitted group. Never refused: conf-dup-b never gave it
	// the rogue group. Either is a test bug (the write pattern should produce both).
	switch {
	case admitted == 0:
		t.Errorf("across %d writes the duplicated key was refused every time and never admitted. "+
			"conf-dup-b should give the key the admitted group on half the writes", dupWrites)
	case refused == 0:
		t.Errorf("across %d writes the duplicated key was admitted every time and never refused. "+
			"conf-dup-b should give the key the rogue group on half the writes", dupWrites)
	}
}

// ---- §8.1 cluster case 7: a Gateway-level policy beside `-auth` ------------

// TestSliceARoutePolicyOverridesAGatewayLevelOne measures what §3.2's
// route-level detection leaves out: an `AgentgatewayPolicy` with `traffic`
// authentication and authorization targeting the GATEWAY, beside the route's
// `<agent>-auth`. The Gateway's policy admits group `gwgroup` from a key set
// in the Gateway's namespace; the route's admits the Agent's namespace group.
//
// Two results, both measured on 1.5.0, for this one shape (Strict API-key
// authentication and one authorization rule, at both levels):
//
//   - Once `<agent>-auth` is on the route, the route's policy decides alone:
//     the Gateway's key gets 401 and the route's key 200. They do not merge,
//     so a Gateway-level policy neither adds to nor subtracts from what
//     `-auth` enforces, on a route `-auth` has reached.
//   - Before `<agent>-auth` exists, the Gateway's policy answers an
//     anonymous request on a PREPARED route with 401 — the answer `Create`'s
//     probe waits for (§3.3.3). So on such a Gateway the probe can pass with
//     no `-auth` enforcing, and the route is then published under the
//     Gateway's policy, admitting the Gateway's keys. That is §3.3.3's open
//     MINOR 5, measured. The same 401 reaches `Lock`'s card-digest branch on a
//     serving route, which is §3.3.3's open item too (A74).
func TestSliceARoutePolicyOverridesAGatewayLevelOne(t *testing.T) {
	sliceFixture(t)
	const gwName = "conf-slice-gwpol"
	const keyGw = "conf-gw-key"
	if err := apply(t, gatewayYAML(gwName)+"\n---\n"+
		keySet(sliceGatewayNS, "conf-gw-keys", map[string]string{keyGw: "gwgroup"})); err != nil {
		t.Fatal(err)
	}
	// The second Gateway runs a proxy Deployment of its own, and goes with it.
	deleteAndWaitLater(t, "gateway", sliceGatewayNS, gwName)
	deleteLater(t, "configmap", sliceGatewayNS, "conf-gw-keys")
	gw := gatewayAddress(t, gwName)

	// The Gateway-level policy: the compiler's shape, moved to the Gateway's
	// namespace (a targetRef selects same-namespace objects only, §3.2),
	// targeting the Gateway, admitting gwgroup.
	gp := authPolicy(t, agentName("gwlevel"))
	gp.SetNamespace(sliceGatewayNS)
	gp.SetName("conf-gateway-auth-" + runID)
	if err := unstructured.SetNestedSlice(gp.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": gwName}}, "spec", "targetRefs"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(gp.Object, []string{`apiKey.group == "gwgroup"`},
		"spec", "traffic", "authorization", "policy", "matchExpressions"); err != nil {
		t.Fatal(err)
	}
	applyObject(t, gp)
	deleteLater(t, "agentgatewaypolicy", sliceGatewayNS, gp.GetName())
	if cs, _ := condsIn(t, sliceGatewayNS, "agentgatewaypolicy", gp.GetName()); cs["Attached"] != "True" {
		t.Fatalf("the Gateway-level policy did not attach: %v", cs)
	}

	agent := agentName("gwpol")
	route, _ := compiler.ServingRouteName(agent)
	host := sliceHost(agent)
	if err := apply(t, routeOn(route, gwName, host, "")); err != nil {
		t.Fatal(err)
	}
	deleteLater(t, "httproute", sliceNS, route)
	// The Gateway's own key reaching the missing backend (500) is the sign the
	// route is programmed under the Gateway's policy. A 404 is a route not yet
	// attached, and the wait goes on past it. A new Gateway's proxy that is not
	// yet listening is gatewayAddress's to wait out, so no answer at all fails
	// here, as does anything else.
	awaitCode(t, gw, servingPort, host, cardPath, keyGw, 500, []int{404}, 2*time.Minute,
		"the Gateway's own key on the prepared route: 500, authorised by the Gateway's policy and "+
			"then no backend, is the sign the route is under that policy")
	if got := codes(t, 3, gw, servingPort, host, ""); !all(got, 401) {
		t.Errorf("an anonymous request on a prepared route, with only a Gateway-level auth policy, "+
			"got %v. 401 is what makes §3.3.3's MINOR 5 real: `Create`'s probe would take it as "+
			"<agent>-auth enforcing. If this is 500 now, the Gateway's policy no longer reaches a "+
			"route with no backend, and the probe is not fooled by it", got)
	}

	if err := apply(t, routeOn(route, gwName, host, "conf-rev1")); err != nil {
		t.Fatal(err)
	}
	awaitCode(t, gw, servingPort, host, cardPath, keyGw, 200, []int{500}, 2*time.Minute,
		"with only the Gateway-level policy, the Gateway's key on the published route: the control "+
			"needs it admitted, or the Gateway's policy is not enforcing")
	// The Gateway's policy lives in the Gateway's namespace, and the route's
	// key is stored only in the route's. §3.4.4 reads this as a second
	// namespace the selector did not reach.
	if got := codes(t, 3, gw, servingPort, host, keyTeam); !all(got, 401) {
		t.Errorf("with only the Gateway-level policy, a key stored only in the route's namespace got "+
			"%v; want 401. Anything else means the Gateway's selector read a key set outside its "+
			"own namespace, and §3.4.4's measured scope is wrong", got)
	}

	p := authPolicy(t, agent)
	applyObject(t, p)
	deleteLater(t, "agentgatewaypolicy", sliceNS, p.GetName())
	requireAttached(t, p.GetName())
	// Attached can precede enforcement, so this waits for the Gateway's key to
	// go from 200 to 401 rather than taking whatever it gets first.
	awaitCode(t, gw, servingPort, host, cardPath, keyGw, 401, []int{200}, 2*time.Minute,
		"with <agent>-auth on the route, the Gateway-level policy's key: 200 that never turns to "+
			"401 means the Gateway's rule still admits beside the route's, and §3.2's route-level "+
			"detection is not enough")
	for _, c := range []struct {
		key  string
		want int
		why  string
	}{
		{"", 401, "anonymous"},
		{keyTeam, 200, "a key in the route policy's group: the Gateway's rule, which does not admit it, is not applied too"},
		{keyRogue, 403, "a valid key in another group, refused by the route's rule"},
	} {
		if got := codes(t, 3, gw, servingPort, host, c.key); !all(got, c.want) {
			t.Errorf("%s got %v; want %d", c.why, got, c.want)
		}
	}
}

// ---- design 03 A75: a Gateway-level Allow rule beside -auth ----------------

// TestSliceAGatewayLevelAllowRuleWidensTheRoute pins what case 7 could not
// tell apart for authorization. The CRD says authorization rules applied "at
// the same or different attachment points" are merged. Case 7's Gateway rule
// admitted a group whose key only the Gateway's key set held, so that key
// failed authentication on the route under either reading. Here the
// Gateway-level rule admits "rogue", the group of keyRogue, which the
// ROUTE's key set holds and the route's rule refuses with 403.
//
// Measured on 1.5.0 (2026-09-13): keyRogue gets 200, in both shapes. The
// rules merge, and a Gateway-level Allow widens who the route admits. Design
// 03 A75's W1 and ADR-0034 Amendment 5 rest on it, so this case asserts the
// merge: an agentgateway that stops merging fails it, and they are revisited.
//
// Two shapes: authorization alone, and case 7's (API-key authentication and
// authorization). Each is shown to be enforcing on the Gateway first, by a
// canary route with no -auth whose anonymous answer moves off 200 when it
// lands, and only then is keyRogue sampled.
func TestSliceAGatewayLevelAllowRuleWidensTheRoute(t *testing.T) {
	sliceFixture(t)
	const gwName = "conf-slice-gwallow"
	const keyGwAllow = "conf-gwallow-key"
	if err := apply(t, gatewayYAML(gwName)+"\n---\n"+
		keySet(sliceGatewayNS, "conf-gwallow-keys", map[string]string{keyGwAllow: "rogue"})); err != nil {
		t.Fatal(err)
	}
	deleteAndWaitLater(t, "gateway", sliceGatewayNS, gwName)
	deleteLater(t, "configmap", sliceGatewayNS, "conf-gwallow-keys")
	gw := gatewayAddress(t, gwName)

	agent, canary := agentName("gwallow"), agentName("gwallow-canary")
	route, _ := compiler.ServingRouteName(agent)
	canaryRoute, _ := compiler.ServingRouteName(canary)
	host, canaryHost := sliceHost(agent), sliceHost(canary)
	if err := apply(t, routeOn(route, gwName, host, "conf-rev1")+"\n---\n"+
		routeOn(canaryRoute, gwName, canaryHost, "conf-rev1")); err != nil {
		t.Fatal(err)
	}
	deleteLater(t, "httproute", sliceNS, route)
	deleteLater(t, "httproute", sliceNS, canaryRoute)
	p := authPolicy(t, agent)
	applyObject(t, p)
	deleteLater(t, "agentgatewaypolicy", sliceNS, p.GetName())
	requireAttached(t, p.GetName())
	awaitCode(t, gw, servingPort, host, cardPath, keyRogue, 403, []int{404, 200}, 2*time.Minute,
		"keyRogue on the route under <agent>-auth alone: 403, the route's rule refusing its group")
	expectCode(t, gw, servingPort, host, cardPath, keyTeam, 200, "keyTeam on the route under <agent>-auth alone")
	awaitCode(t, gw, servingPort, canaryHost, cardPath, "", 200, []int{404}, 2*time.Minute,
		"the canary route, with no policy on it or on its Gateway: 200")

	gp := authPolicy(t, agentName("gwallow-gw"))
	gp.SetNamespace(sliceGatewayNS)
	gp.SetName("conf-gwallow-" + runID)
	if err := unstructured.SetNestedSlice(gp.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": gwName}}, "spec", "targetRefs"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(gp.Object, []string{`apiKey.group == "rogue"`},
		"spec", "traffic", "authorization", "policy", "matchExpressions"); err != nil {
		t.Fatal(err)
	}
	deleteLater(t, "agentgatewaypolicy", sliceGatewayNS, gp.GetName())
	for _, shape := range []struct {
		name  string
		authn bool
	}{{"authorization alone", false}, {"case 7's shape", true}} {
		obj := gp.DeepCopy()
		if !shape.authn {
			unstructured.RemoveNestedField(obj.Object, "spec", "traffic", "apiKeyAuthentication")
		}
		applyObject(t, obj)
		if cs, _ := condsIn(t, sliceGatewayNS, "agentgatewaypolicy", obj.GetName()); cs["Attached"] != "True" {
			t.Fatalf("%s: the Gateway-level policy did not attach: %v", shape.name, cs)
		}
		landed := awaitOffCode(t, gw, canaryHost, 200, 2*time.Minute,
			shape.name+": the canary route's anonymous answer, once the Gateway-level policy enforces")
		t.Logf("%s: the canary's anonymous answer went from 200 to %d, so the Gateway-level policy enforces",
			shape.name, landed)
		got := codes(t, 5, gw, servingPort, host, keyRogue)
		t.Logf("%s: keyRogue on the route, under <agent>-auth and a Gateway-level Allow for its group: %v",
			shape.name, got)
		if !all(got, 200) {
			t.Errorf("%s: keyRogue got %v on a route whose <agent>-auth refuses its group, beside a "+
				"Gateway-level Allow for it. On 1.5.0 it got 200: authorization rules merge across "+
				"attachment points, and design 03 A75's W1 rests on that. Anything else means agentgateway "+
				"stopped merging: revisit design 03 A75 and ADR-0034 Amendment 5, rather than change this "+
				"assertion", shape.name, got)
		}
		if got := codes(t, 3, gw, servingPort, host, keyTeam); !all(got, 200) {
			t.Errorf("%s: keyTeam, which the route admits, got %v", shape.name, got)
		}
		// Off again, and seen off on the canary, before the next shape lands.
		if out, err := kubectl(t, "delete", "agentgatewaypolicy", obj.GetName(), "-n", sliceGatewayNS,
			"--wait=true"); err != nil {
			t.Fatalf("remove the Gateway-level policy: %v: %s", err, out)
		}
		awaitCode(t, gw, servingPort, canaryHost, cardPath, "", 200, []int{landed}, 2*time.Minute,
			shape.name+": the canary back to 200 once the Gateway-level policy is removed")
	}
}

// awaitOffCode waits until an anonymous request to host gets something other
// than from, requires it to be a refusal, 401 or 403, twice more in a row,
// and returns it. Any other code fails: a canary that moves to 500 or 404 did
// not measure a policy.
func awaitOffCode(t *testing.T, gw, host string, from int, timeout time.Duration, why string) int {
	t.Helper()
	start := time.Now()
	for time.Since(start) < timeout {
		got := send(t, gw, servingPort, host, cardPath, "").code
		if got == from {
			time.Sleep(time.Second)
			continue
		}
		if got != 401 && got != 403 {
			t.Fatalf("%s: got HTTP %d, which is not a refusal", why, got)
		}
		for i := 0; i < 2; i++ {
			if again := send(t, gw, servingPort, host, cardPath, "").code; again != got {
				t.Fatalf("%s: got %d, then %d", why, got, again)
			}
		}
		return got
	}
	t.Fatalf("%s: still %d after %s", why, from, timeout)
	return 0
}

// TestSliceAGatewayLevelOverridePolicyTakesTheRoute measures what design 03
// A75's W1 takes from the CRD's description of strategy.inheritance:
// Override, that "this policy blocks traffic policies at more-specific
// attachment points from being included in the effective policy". A
// Gateway-level policy of case 7's shape, admitting "gwgroup" from a key set
// in the Gateway's namespace, sets Override beside the route's <agent>-auth.
//
//   - Override takes the route: the Gateway's key, which only the Gateway's
//     key set holds, gets 200 on it, and keyTeam, which only the route's
//     holds, gets 401.
//   - Override is ignored: keyTeam 200, and the Gateway's key 401.
func TestSliceAGatewayLevelOverridePolicyTakesTheRoute(t *testing.T) {
	sliceFixture(t)
	const gwName = "conf-slice-gwover"
	const keyGwOver = "conf-gwover-key"
	if err := apply(t, gatewayYAML(gwName)+"\n---\n"+
		keySet(sliceGatewayNS, "conf-gwover-keys", map[string]string{keyGwOver: "gwgroup"})); err != nil {
		t.Fatal(err)
	}
	deleteAndWaitLater(t, "gateway", sliceGatewayNS, gwName)
	deleteLater(t, "configmap", sliceGatewayNS, "conf-gwover-keys")
	gw := gatewayAddress(t, gwName)

	agent, canary := agentName("gwover"), agentName("gwover-canary")
	route, _ := compiler.ServingRouteName(agent)
	canaryRoute, _ := compiler.ServingRouteName(canary)
	host, canaryHost := sliceHost(agent), sliceHost(canary)
	if err := apply(t, routeOn(route, gwName, host, "conf-rev1")+"\n---\n"+
		routeOn(canaryRoute, gwName, canaryHost, "conf-rev1")); err != nil {
		t.Fatal(err)
	}
	deleteLater(t, "httproute", sliceNS, route)
	deleteLater(t, "httproute", sliceNS, canaryRoute)
	p := authPolicy(t, agent)
	applyObject(t, p)
	deleteLater(t, "agentgatewaypolicy", sliceNS, p.GetName())
	requireAttached(t, p.GetName())
	awaitCode(t, gw, servingPort, host, cardPath, keyGwOver, 401, []int{404, 200}, 2*time.Minute,
		"the Gateway's key on the route under <agent>-auth alone: 401, not in the route's key set")
	expectCode(t, gw, servingPort, host, cardPath, keyTeam, 200, "keyTeam on the route under <agent>-auth alone")
	awaitCode(t, gw, servingPort, canaryHost, cardPath, "", 200, []int{404}, 2*time.Minute,
		"the canary route, with no policy on it or on its Gateway: 200")

	gp := authPolicy(t, agentName("gwover-gw"))
	gp.SetNamespace(sliceGatewayNS)
	gp.SetName("conf-gwover-" + runID)
	if err := unstructured.SetNestedSlice(gp.Object, []any{map[string]any{
		"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": gwName}}, "spec", "targetRefs"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(gp.Object, []string{`apiKey.group == "gwgroup"`},
		"spec", "traffic", "authorization", "policy", "matchExpressions"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(gp.Object, "Override", "spec", "strategy", "inheritance"); err != nil {
		t.Fatal(err)
	}
	applyObject(t, gp)
	deleteLater(t, "agentgatewaypolicy", sliceGatewayNS, gp.GetName())
	if cs, _ := condsIn(t, sliceGatewayNS, "agentgatewaypolicy", gp.GetName()); cs["Attached"] != "True" {
		t.Fatalf("the Gateway-level Override policy did not attach: %v", cs)
	}
	landed := awaitOffCode(t, gw, canaryHost, 200, 2*time.Minute,
		"the canary route's anonymous answer, once the Gateway-level Override policy enforces")
	t.Logf("the canary's anonymous answer went from 200 to %d, so the Override policy enforces", landed)
	over := codes(t, 5, gw, servingPort, host, keyGwOver)
	team := codes(t, 5, gw, servingPort, host, keyTeam)
	t.Logf("beside <agent>-auth and a Gateway-level Override policy: the Gateway's key %v, keyTeam %v", over, team)
	if !all(over, 200) || !all(team, 401) {
		t.Errorf("Override did not take the route: the Gateway's key got %v and keyTeam %v, where the CRD's "+
			"description predicts 200 and 401. Design 03 A75's W1 flags an Override policy on a served "+
			"Agent on that description: revisit it", over, team)
	}
}
