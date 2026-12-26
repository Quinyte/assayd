// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

const (
	testIssuer = "https://kubernetes.default.svc"
	testJWKS   = `{"keys":[{"kty":"RSA","kid":"a","n":"n1","e":"AQAB"}]}`
)

func testCallerCheck() ToolCallerCheck {
	return ToolCallerCheck{
		ToolCallerKeySet: ToolCallerKeySet{Issuer: testIssuer, JWKS: testJWKS},
		Subject:          "system:serviceaccount:run-ns:assayd-agent-agent1",
		Audience:         "agent1.ns1.tools.test.local",
	}
}

// The whole traffic block, compared as one value, because each part of it
// closes a different way in (design 32 §3).
func TestAddToolCallerCheckRendersTheWholeCheck(t *testing.T) {
	schema := loadAgentgatewayPolicyCRDSchema(t)
	for _, limit := range []int32{0, 100} {
		policy := RenderToolPolicy("agent1", "ns1", "uid-123", gwConfigForTest(), []string{"echo"}, limit, "route-name")
		before := policy.DeepCopy()
		AddToolCallerCheck(policy, testCallerCheck())
		validateAgainstSchema(t, schema, policy)

		traffic, _, _ := unstructured.NestedMap(policy.Object, "spec", "traffic")
		wantJWT := map[string]any{
			"mode": "Strict",
			"providers": []any{map[string]any{
				"issuer":    testIssuer,
				"audiences": []any{"agent1.ns1.tools.test.local"},
				"jwks":      map[string]any{"inline": testJWKS},
			}},
		}
		if !reflect.DeepEqual(traffic["jwtAuthentication"], wantJWT) {
			t.Errorf("limit %d: token check is %v, want %v", limit, traffic["jwtAuthentication"], wantJWT)
		}
		wantAuthz := map[string]any{
			"action": "Require",
			"policy": map[string]any{"matchExpressions": []any{
				`jwt.iss == "https://kubernetes.default.svc" && ` +
					`jwt.sub == "system:serviceaccount:run-ns:assayd-agent-agent1" && ` +
					`"agent1.ns1.tools.test.local" in jwt.aud`,
			}},
		}
		if !reflect.DeepEqual(traffic["authorization"], wantAuthz) {
			t.Errorf("limit %d: caller rule is %v, want %v", limit, traffic["authorization"], wantAuthz)
		}

		// Nothing else moved: without the two fields the policy is the old one.
		unstructured.RemoveNestedField(policy.Object, "spec", "traffic", "jwtAuthentication")
		unstructured.RemoveNestedField(policy.Object, "spec", "traffic", "authorization")
		if limit == 0 {
			unstructured.RemoveNestedField(policy.Object, "spec", "traffic")
		}
		if !reflect.DeepEqual(policy.Object, before.Object) {
			t.Errorf("limit %d: the check changed other parts of the policy: %v, want %v", limit, policy.Object, before.Object)
		}
	}
}

type fakeCallerKeys struct {
	keys    ToolCallerKeySet
	current bool
}

func (f fakeCallerKeys) Current() (ToolCallerKeySet, bool) { return f.keys, f.current }

func TestResolveToolCaller(t *testing.T) {
	keys := ToolCallerKeySet{Issuer: testIssuer, JWKS: testJWKS}
	old := ToolCallerKeySet{Issuer: testIssuer, JWKS: `{"keys":[{"kty":"RSA","kid":"old"}]}`}
	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "agent1", Namespace: "ns1", UID: "uid-123"}}
	checked := &assaydv1alpha1.ToolBinding{
		Name: "mcp", AllowedTools: []string{"echo"}, CallerAuth: assaydv1alpha1.ToolCallerServiceAccountToken,
	}
	plain := &assaydv1alpha1.ToolBinding{Name: "mcp", AllowedTools: []string{"echo"}}

	publishedWith := func(set ToolCallerKeySet) (*unstructured.Unstructured, *assaydv1alpha1.ToolPolicyStatus) {
		policy := RenderToolPolicy("agent1", "ns1", "uid-123", gwConfigForTest(), []string{"echo"}, 0, "route-name")
		policy.SetUID("policy-uid")
		if set != (ToolCallerKeySet{}) {
			check := testCallerCheck()
			check.ToolCallerKeySet = set
			AddToolCallerCheck(policy, check)
		}
		sum, err := toolPolicySpecChecksum(policy.Object["spec"])
		if err != nil {
			t.Fatal(err)
		}
		return policy, &assaydv1alpha1.ToolPolicyStatus{PolicyUID: "policy-uid", PolicySpecChecksum: sum}
	}
	recorded, recordedStatus := publishedWith(old)
	unchecked, uncheckedStatus := publishedWith(ToolCallerKeySet{})
	edited := recorded.DeepCopy()
	AddToolCallerCheck(edited, ToolCallerCheck{ToolCallerKeySet: ToolCallerKeySet{Issuer: "https://evil.example", JWKS: testJWKS}})
	replaced := recorded.DeepCopy()
	replaced.SetUID("another-uid")

	const stale = "no fresh read"
	for _, tc := range []struct {
		name     string
		binding  *assaydv1alpha1.ToolBinding
		provider ToolCallerKeys
		policy   *unstructured.Unstructured
		status   *assaydv1alpha1.ToolPolicyStatus
		ok       bool
		want     ToolCallerKeySet
		says     string
		notSays  string
	}{
		{name: "not opted in", binding: plain, provider: fakeCallerKeys{keys, true}, policy: recorded, status: recordedStatus,
			ok: true, says: "the caller is not checked"},
		{name: "keys just read", binding: checked, provider: fakeCallerKeys{keys, true}, policy: recorded, status: recordedStatus,
			ok: true, want: keys, says: "only ServiceAccount run-ns/assayd-agent-agent1 may call", notSays: stale},
		{name: "a later read failed", binding: checked, provider: fakeCallerKeys{keys, false}, policy: NewAgentgatewayPolicy(),
			ok: true, want: keys, says: stale},
		{name: "restarted without keys", binding: checked, provider: fakeCallerKeys{}, policy: recorded, status: recordedStatus,
			ok: true, want: old, says: stale},
		{name: "no reader at all", binding: checked, policy: recorded, status: recordedStatus, ok: true, want: old, says: stale},
		{name: "never read, nothing published", binding: checked, provider: fakeCallerKeys{}, policy: NewAgentgatewayPolicy()},
		{name: "never read, published without a check", binding: checked, provider: fakeCallerKeys{}, policy: unchecked, status: uncheckedStatus},
		{name: "never read, published policy edited", binding: checked, provider: fakeCallerKeys{}, policy: edited, status: recordedStatus},
		{name: "never read, published policy replaced", binding: checked, provider: fakeCallerKeys{}, policy: replaced, status: recordedStatus},
		{name: "never read, policy not recorded", binding: checked, provider: fakeCallerKeys{}, policy: recorded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &AgentReconciler{Gateway: gwConfigForTest(), ToolCallerKeys: tc.provider}
			got, ok := r.resolveToolCaller(agent, "run-ns", tc.binding, tc.status, tc.policy)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			var want *ToolCallerCheck
			if tc.want != (ToolCallerKeySet{}) {
				check := testCallerCheck()
				check.ToolCallerKeySet = tc.want
				want = &check
			}
			if !reflect.DeepEqual(got.check, want) {
				t.Errorf("check = %+v, want %+v", got.check, want)
			}
			if !strings.Contains(got.report, tc.says) || (tc.notSays != "" && strings.Contains(got.report, tc.notSays)) {
				t.Errorf("report = %q; want it to say %q and not %q", got.report, tc.says, tc.notSays)
			}
		})
	}
}

func TestToolCallerConflicts(t *testing.T) {
	gw := makeTestGateway("test-gw", "gw-ns", []gatewayv1.Listener{{Name: "tools", Port: 8080}, {Name: "agents", Port: 8081}})
	cfg := GatewayConfig{Name: "test-gw", Namespace: "gw-ns"}
	onListener := func(section string) map[string]any {
		spec := gwPolicyTarget("test-gw")
		spec["targetRefs"].([]any)[0].(map[string]any)["sectionName"] = section
		return spec
	}
	authz := map[string]any{"authorization": map[string]any{"action": "Allow"}}
	jwt := map[string]any{"jwtAuthentication": map[string]any{"mode": "Strict"}}
	for _, tc := range []struct {
		name                  string
		target                map[string]any
		traffic               map[string]any
		inheritance, phase    string
		overrides, tokenCheck bool
	}{
		{name: "override on the Gateway", target: gwPolicyTarget("test-gw"), traffic: authz, inheritance: "Override", overrides: true},
		{name: "override on the tools listener", target: onListener("tools"), traffic: authz, inheritance: "Override", overrides: true},
		{name: "override on this route", target: routePolicyTarget("managed-route"), traffic: authz, inheritance: "Override", overrides: true},
		{name: "override on another listener", target: onListener("agents"), traffic: authz, inheritance: "Override"},
		{name: "override on another route", target: routePolicyTarget("other-route"), traffic: authz, inheritance: "Override"},
		{name: "override before routing", target: gwPolicyTarget("test-gw"), traffic: authz, inheritance: "Override", phase: "PreRouting"},
		{name: "default authorization on the Gateway", target: gwPolicyTarget("test-gw"), traffic: authz},
		{name: "default authorization on this route", target: routePolicyTarget("managed-route"), traffic: authz, inheritance: "Default"},
		{name: "token check on this route", target: routePolicyTarget("managed-route"), traffic: jwt, tokenCheck: true},
		{name: "token check on another route", target: routePolicyTarget("other-route"), traffic: jwt},
		{name: "default token check on the Gateway", target: gwPolicyTarget("test-gw"), traffic: jwt},
		{name: "overriding token check on the Gateway", target: gwPolicyTarget("test-gw"), traffic: jwt, inheritance: "Override", tokenCheck: true},
		{name: "token check before routing", target: gwPolicyTarget("test-gw"), traffic: jwt, phase: "PreRouting", tokenCheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := tc.target
			spec["traffic"] = runtimeCopy(tc.traffic)
			if tc.phase != "" {
				spec["traffic"].(map[string]any)["phase"] = tc.phase
			}
			if tc.inheritance != "" {
				spec["strategy"] = map[string]any{"inheritance": tc.inheritance}
			}
			policies := []unstructured.Unstructured{makeTestPolicy("foreign", "gw-ns", spec)}
			overriding, tokenChecks := toolCallerConflicts(gw, cfg, policies, "managed-policy", "agent-uid", "managed-route", nil)
			want := func(found bool) []string {
				if found {
					return []string{"gw-ns/foreign"}
				}
				return nil
			}
			if !reflect.DeepEqual(overriding, want(tc.overrides)) {
				t.Errorf("overriding = %v, want %v", overriding, want(tc.overrides))
			}
			if !reflect.DeepEqual(tokenChecks, want(tc.tokenCheck)) {
				t.Errorf("token checks = %v, want %v", tokenChecks, want(tc.tokenCheck))
			}
		})
	}

	// The managed policy checks tokens on the route itself. It is known by its
	// name and UID label together: a foreign object under that name still counts.
	own := makeTestPolicy("managed-policy", "gw-ns", routePolicyTarget("managed-route"))
	own.Object["spec"].(map[string]any)["traffic"] = jwt
	for uid, want := range map[string]int{"agent-uid": 0, "another-uid": 1} {
		own.SetLabels(map[string]string{LabelAgentUID: uid})
		_, tokenChecks := toolCallerConflicts(gw, cfg, []unstructured.Unstructured{own}, "managed-policy", "agent-uid", "managed-route", nil)
		if len(tokenChecks) != want {
			t.Errorf("a policy under the managed name with UID label %q gives %v, want %d", uid, tokenChecks, want)
		}
	}
}

func runtimeCopy(in map[string]any) map[string]any {
	return (&unstructured.Unstructured{Object: in}).DeepCopy().Object
}

// The recorded intent is compared by checksum across an upgrade, so one written
// before the field existed must keep its value, and opting in must change it.
func TestToolIntentChecksumWithCallerAuth(t *testing.T) {
	binding := assaydv1alpha1.ToolBinding{
		Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "backend"}, AllowedTools: []string{"echo"},
	}
	// Computed at v0.8.0 (ffc0d6b).
	const before = "8044b3d3b14d186dbb1eee3512a031501b78cc4d3eec7b655202abbe6b2e7299"
	if got := toolIntentChecksum([]assaydv1alpha1.ToolBinding{binding}); got != before {
		t.Errorf("without callerAuth the checksum is %s, want %s", got, before)
	}
	binding.CallerAuth = assaydv1alpha1.ToolCallerServiceAccountToken
	if toolIntentChecksum([]assaydv1alpha1.ToolBinding{binding}) == before {
		t.Error("callerAuth is not in the recorded intent")
	}
}

// apiServer answers the two paths the reader fetches.
type apiServer struct {
	discovery, jwks string
	err             error
}

func (s *apiServer) get(_ context.Context, path string) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	return []byte(map[string]string{
		"/.well-known/openid-configuration": s.discovery,
		"/openid/v1/jwks":                   s.jwks,
	}[path]), nil
}

const testDiscovery = `{"issuer":"https://kubernetes.default.svc","jwks_uri":"https://10.0.0.1/openid/v1/jwks"}`

func TestToolCallerKeyReaderRefusesUnusableAnswers(t *testing.T) {
	rsa := `{"kty":"RSA","kid":"a","n":"n1","e":"AQAB"}`
	for _, tc := range []struct{ name, discovery, jwks, want string }{
		{"no issuer", `{}`, testJWKS, "issuer of 0 characters"},
		{"an issuer the policy cannot hold", `{"issuer":"` + strings.Repeat("x", 257) + `"}`, testJWKS, "issuer of 257 characters"},
		{"discovery is not JSON", `<html>`, testJWKS, "decode /.well-known/openid-configuration"},
		{"key set is not JSON", testDiscovery, `<html>`, "decode key set"},
		{"no keys", testDiscovery, `{"keys":[]}`, "empty"},
		{"a symmetric key", testDiscovery, `{"keys":[` + rsa + `,{"kty":"oct","kid":"s","k":"c2VjcmV0"}]}`, `type "oct"`},
		{"a key type the gateway may not know", testDiscovery, `{"keys":[{"kty":"OKP","kid":"o","x":"x"}]}`, `type "OKP"`},
		{"a key without an ID", testDiscovery, `{"keys":[{"kty":"RSA","n":"n1","e":"AQAB"}]}`, "no kid"},
		{"more than a policy holds", testDiscovery, `{"keys":[{"kty":"RSA","kid":"a","e":"AQAB","n":"` + strings.Repeat("x", 65536) + `"}]}`, "at most 65536"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := &apiServer{discovery: tc.discovery, jwks: tc.jwks}
			k := NewToolCallerKeyReader(server.get)
			if keys, err := k.read(context.Background()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("read = %+v, %v; want an error with %q", keys, err, tc.want)
			}
			k.Refresh(context.Background())
			if keys, current := k.Current(); keys != (ToolCallerKeySet{}) || current {
				t.Errorf("Current = %+v, %v after a refused answer; want nothing", keys, current)
			}
		})
	}
}

// The API server may list the same keys in another order, or add members. A
// policy must not change for that: every change interrupts the Agent's tools.
// Nothing but public members may reach it.
func TestCanonicalJWKS(t *testing.T) {
	want := `{"keys":[{"kty":"RSA","kid":"a","alg":"RS256","use":"sig","n":"n1","e":"AQAB"},` +
		`{"kty":"EC","kid":"b","crv":"P-256","x":"x1","y":"y1"}]}`
	for _, in := range []string{
		`{"keys":[{"use":"sig","kty":"RSA","kid":"a","alg":"RS256","n":"n1","e":"AQAB"},{"kty":"EC","kid":"b","crv":"P-256","x":"x1","y":"y1"}]}`,
		`{"keys":[{"kty":"EC","kid":"b","crv":"P-256","x":"x1","y":"y1","d":"PRIVATE"},{"kty":"RSA","kid":"a","alg":"RS256","use":"sig","n":"n1","e":"AQAB","p":"PRIVATE"}],"more":1}`,
	} {
		if got, err := canonicalJWKS([]byte(in)); err != nil || got != want {
			t.Errorf("canonicalJWKS(%s)\n = %s, %v\nwant %s", in, got, err, want)
		}
	}
}

func TestToolCallerKeyReaderKeepsGoodKeysAndSaysWhatChanged(t *testing.T) {
	ctx := context.Background()
	server := &apiServer{discovery: testDiscovery, jwks: testJWKS}
	k := NewToolCallerKeyReader(server.get)
	changed := func() bool {
		select {
		case <-k.Changed():
			return true
		default:
			return false
		}
	}
	step := func(name string, wantKeys ToolCallerKeySet, wantCurrent, wantChanged bool) {
		t.Helper()
		k.Refresh(ctx)
		if keys, current := k.Current(); keys != wantKeys || current != wantCurrent {
			t.Errorf("%s: Current = %+v, %v; want %+v, %v", name, keys, current, wantKeys, wantCurrent)
		}
		if got := changed(); got != wantChanged {
			t.Errorf("%s: changed = %v, want %v", name, got, wantChanged)
		}
	}
	first := ToolCallerKeySet{Issuer: testIssuer, JWKS: testJWKS}
	step("first read", first, true, true)
	step("same keys", first, true, false)
	server.err = errors.New("refused")
	step("read fails", first, false, true)
	step("read still fails", first, false, false)
	server.err = nil
	step("read works again", first, true, true)
	server.jwks = strings.ReplaceAll(testJWKS, `"a"`, `"b"`)
	step("keys rotated", ToolCallerKeySet{Issuer: testIssuer, JWKS: server.jwks}, true, true)

	// Two changes that nobody has collected yet do not block the reader.
	server.jwks = testJWKS
	k.Refresh(ctx)
	server.err = errors.New("refused")
	k.Refresh(ctx)
	if !changed() || changed() {
		t.Error("two uncollected changes should leave exactly one event")
	}
}

// Design 37 D7: a running operator reads the keys again by itself. Without that,
// a rotated key would stay unknown until a restart.
// Mutation: return from Start after the first Refresh, or ignore Interval.
func TestToolCallerKeyReaderReadsAgainOnItsInterval(t *testing.T) {
	var rotated atomic.Bool
	after := strings.ReplaceAll(testJWKS, `"a"`, `"b"`)
	k := NewToolCallerKeyReader(func(_ context.Context, path string) ([]byte, error) {
		jwks := testJWKS
		if rotated.Load() {
			jwks = after
		}
		return (&apiServer{discovery: testDiscovery, jwks: jwks}).get(context.Background(), path)
	})
	k.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- k.Start(ctx) }()

	for _, want := range []string{testJWKS, after} {
		select {
		case <-k.Changed():
		case <-time.After(10 * time.Second):
			t.Fatalf("the reader never reported the key set %s", want)
		}
		if keys, current := k.Current(); keys.JWKS != want || !current {
			t.Errorf("Current = %+v, %v; want the key set %s, freshly read", keys, current, want)
		}
		rotated.Store(true)
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Errorf("Start returned %v when it was stopped", err)
	}
}

// Design 32: the token's file is named only beside a tool host.
func TestToolTokenFileIsInjected(t *testing.T) {
	agent := func(auth assaydv1alpha1.ToolCallerAuth, approval bool) *assaydv1alpha1.Agent {
		return &assaydv1alpha1.Agent{
			ObjectMeta: metav1.ObjectMeta{Name: "agent1", Namespace: "ns1"},
			Spec: assaydv1alpha1.AgentSpec{Tools: []assaydv1alpha1.ToolBinding{{
				Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "b"}, AllowedTools: []string{"echo"},
				CallerAuth: auth, RequiresApproval: approval,
			}}},
		}
	}
	const sat = assaydv1alpha1.ToolCallerServiceAccountToken
	for _, tc := range []struct {
		name  string
		url   string
		agent *assaydv1alpha1.Agent
		want  string
	}{
		{"opted in", "http://gw", agent(sat, false), "/var/run/secrets/assayd.dev/tool-token/token"},
		{"not opted in", "http://gw", agent("", false), ""},
		{"no gateway address", "", agent(sat, false), ""},
		{"no tool host", "http://gw", agent(sat, true), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &AgentReconciler{Gateway: gwConfigForTest(), InjectedEnv: InjectedEnvConfig{GatewayURL: tc.url}}
			var got string
			for _, e := range withInjectedEnv(nil, r.injectedEnvFor(tc.agent)) {
				if e.Name == EnvToolTokenFile {
					got = e.Value
				}
			}
			if got != tc.want {
				t.Errorf("%s = %q, want %q", EnvToolTokenFile, got, tc.want)
			}
		})
	}
}
