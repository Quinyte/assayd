// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

func bindingFor(hostPrefix, backend string) assaydv1alpha1.ToolBinding {
	return assaydv1alpha1.ToolBinding{Name: "mcp", HostPrefix: hostPrefix,
		BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backend}, AllowedTools: []string{"search"}}
}

func agentWithBindings(bindings ...assaydv1alpha1.ToolBinding) *assaydv1alpha1.Agent {
	return &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "agent1", Namespace: "ns1", Generation: 3},
		Spec: assaydv1alpha1.AgentSpec{Tools: bindings}}
}

// Design 35 T14. The name has to fit a label value, to be inside the pattern
// that the chart reserves, and to carry 26 hex digits, because a hostPrefix is
// free text and may be searched for one that takes another Agent's name.
func TestToolBindingObjectName(t *testing.T) {
	chart, err := os.ReadFile("../../charts/assayd/templates/_helpers.tpl")
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`name: managedNamePattern\s+expression: "'([^']+)'"`).FindSubmatch(chart)
	if found == nil {
		t.Fatal("the chart no longer has the managedNamePattern this test reads")
	}
	reserved := regexp.MustCompile(string(found[1]))
	digits := regexp.MustCompile(`-([0-9a-f]{16})-([0-9a-f]{10})-tools$`)
	for _, agent := range []string{"a", strings.Repeat("a", 28), strings.Repeat("a", 63)} {
		name := ToolBindingObjectName(agent, "ns", "docs")
		if len(name) > 62 {
			t.Errorf("%q is %d characters; want at most 62", name, len(name))
		}
		if !reserved.MatchString(name) {
			t.Errorf("%q is outside %s, the names the chart reserves", name, reserved)
		}
		if !digits.MatchString(name) {
			t.Errorf("%q does not carry 26 hex digits", name)
		}
	}
	if got, want := ToolBindingObjectName("agent1", "ns", ""), ToolManagedName("agent1", "ns"); got != want {
		t.Errorf("a binding without a hostPrefix is named %q; want today's %q", got, want)
	}
	seen := map[string]string{}
	long := strings.Repeat("a", 40)
	for _, id := range [][3]string{{"agent1", "ns", "docs"}, {"agent1", "ns", "tickets"}, {"agent1", "other", "docs"},
		{long + "x", "ns", "docs"}, {long + "y", "ns", "docs"}} {
		name := ToolBindingObjectName(id[0], id[1], id[2])
		if other, taken := seen[name]; taken {
			t.Errorf("%v and %s share the name %q", id, other, name)
		}
		seen[name] = strings.Join(id[:], " ")
	}
}

func TestToolBindingHostname(t *testing.T) {
	if got := ToolBindingHostname("agent1", "ns1", "docs", "test.local"); got != "docs.agent1.ns1.tools.test.local" {
		t.Errorf("the host is %q", got)
	}
	// 253 without the hostPrefix, so the hostPrefix alone makes it too long.
	suffix := strings.Repeat("x", maxHostnameLen-len("agent1.ns1.tools."))
	if host, tooLong := ToolHostnameTooLong("agent1", "ns1", "", suffix); tooLong {
		t.Errorf("a host of %d characters is reported too long", len(host))
	}
	if host, tooLong := ToolHostnameTooLong("agent1", "ns1", "d", suffix); !tooLong || !strings.HasPrefix(host, "d.agent1.") {
		t.Errorf("a host of %d characters is not reported too long, or is not the binding's: %q", len(host), host)
	}
}

// A lone binding without a hostPrefix is recorded as the releases before design
// 35 recorded it, byte for byte: they read it after a downgrade, and its
// checksum is in the status of every running Agent.
func TestToolIntentOfALoneBindingIsUnchanged(t *testing.T) {
	limit := int32(7)
	b := bindingFor("", "docs-mcp")
	b.AllowedTools, b.RateLimitPerMinute, b.CallerAuth = []string{"b", "a"}, &limit, assaydv1alpha1.ToolCallerServiceAccountToken
	bindings := []assaydv1alpha1.ToolBinding{b}
	want := `{"name":"mcp","backendRef":"docs-mcp","allowedTools":["a","b"],"rateLimitPerMinute":7,"callerAuth":"ServiceAccountToken"}`
	if got := string(encodeToolIntent(bindings)); got != want {
		t.Errorf("recorded\n%s\nwant\n%s", got, want)
	}
	if got := toolIntentFormatOf(bindings); got != "assayd.dev/tool-intent/v1" {
		t.Errorf("its format is %q", got)
	}
}

func TestToolIntentOfSeveralBindings(t *testing.T) {
	limit := int32(7)
	docs, tickets := bindingFor("docs", "docs-mcp"), bindingFor("tickets", "tickets-mcp")
	tickets.RateLimitPerMinute, tickets.CallerAuth = &limit, assaydv1alpha1.ToolCallerServiceAccountToken
	for name, want := range map[string][]assaydv1alpha1.ToolBinding{
		"one with a hostPrefix": {docs},
		"several":               {bindingFor("", "main-mcp"), docs, tickets},
	} {
		t.Run(name, func(t *testing.T) {
			data := encodeToolIntent(want)
			got, err := decodeToolIntent(data)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s reads back as %+v (%v); want %+v", data, got, err, want)
			}
			// What a release before design 35 makes of it: no backendRef, so
			// nothing it could publish.
			var old toolPolicyIntent
			if err := json.Unmarshal(data, &old); err != nil || old.BackendRef != "" {
				t.Errorf("an older release reads a backendRef from %s: %+v (%v)", data, old, err)
			}
			if got := toolIntentFormatOf(want); got != "assayd.dev/tool-intent-list/v1" {
				t.Errorf("its format is %q", got)
			}
			reversed := slices.Clone(want)
			slices.Reverse(reversed)
			if toolIntentChecksum(reversed) != toolIntentChecksum(want) {
				t.Error("the order of the list is in the recorded intent")
			}
		})
	}
}

func TestDecodeToolIntentRefusesWhatItCannotRead(t *testing.T) {
	for name, data := range map[string]string{
		"a later format":            `{"format":"assayd.dev/tool-intent-list/v2","bindings":[{"name":"a","backendRef":"b","allowedTools":["t"]}]}`,
		"a binding with no Backend": `{"format":"assayd.dev/tool-intent-list/v1","bindings":[{"name":"a","backendRef":"b","allowedTools":["t"]},{"name":"c","allowedTools":["t"]}]}`,
		"a binding with no tools":   `{"format":"assayd.dev/tool-intent-list/v1","bindings":[{"name":"a","backendRef":"b"}]}`,
		"not JSON":                  `{`,
	} {
		if got, err := decodeToolIntent([]byte(data)); err == nil {
			t.Errorf("%s: read as %+v", name, got)
		}
	}
}

// Design 35: each binding has its own host, token file and token audience.
func TestSeveralBindingsAreInjected(t *testing.T) {
	const sat = assaydv1alpha1.ToolCallerServiceAccountToken
	const dir = "/var/run/secrets/assayd.dev/tool-token/"
	with := func(b assaydv1alpha1.ToolBinding, auth assaydv1alpha1.ToolCallerAuth) assaydv1alpha1.ToolBinding {
		b.CallerAuth = auth
		return b
	}
	plainHost, docsHost, listHost := "agent1.ns1.tools.test.local", "docs-v2.agent1.ns1.tools.test.local", "tickets.agent1.ns1.tools.test.local"
	for name, tc := range map[string]struct {
		url      string
		bindings []assaydv1alpha1.ToolBinding
		env      map[string]string
		tokens   map[string]string
	}{
		"several, given in another order": {
			url:      "http://gw",
			bindings: []assaydv1alpha1.ToolBinding{bindingFor("tickets", "t"), with(bindingFor("docs-v2", "d"), sat), with(bindingFor("", "m"), sat)},
			env: map[string]string{
				"ASSAYD_TOOL_HOST": plainHost, "ASSAYD_TOOL_TOKEN_FILE": dir + "token",
				"ASSAYD_TOOL_HOST_DOCS_V2": docsHost, "ASSAYD_TOOL_TOKEN_FILE_DOCS_V2": dir + "bindings/docs-v2",
				"ASSAYD_TOOL_HOST_TICKETS": listHost,
			},
			tokens: map[string]string{"token": plainHost, "bindings/docs-v2": docsHost},
		},
		"only the one with a hostPrefix opts in": {
			url:      "http://gw",
			bindings: []assaydv1alpha1.ToolBinding{bindingFor("", "m"), with(bindingFor("docs-v2", "d"), sat)},
			env: map[string]string{"ASSAYD_TOOL_HOST": plainHost,
				"ASSAYD_TOOL_HOST_DOCS_V2": docsHost, "ASSAYD_TOOL_TOKEN_FILE_DOCS_V2": dir + "bindings/docs-v2"},
			tokens: map[string]string{"bindings/docs-v2": docsHost},
		},
		"no gateway address": {bindings: []assaydv1alpha1.ToolBinding{with(bindingFor("docs-v2", "d"), sat)}},
	} {
		t.Run(name, func(t *testing.T) {
			r := &AgentReconciler{Gateway: gwConfigForTest(), InjectedEnv: InjectedEnvConfig{GatewayURL: tc.url}}
			cfg := r.injectedEnvFor(agentWithBindings(tc.bindings...))
			env := map[string]string{}
			var names []string
			for _, e := range withInjectedEnv(nil, cfg) {
				if strings.HasPrefix(e.Name, "ASSAYD_TOOL_") {
					env[e.Name], names = e.Value, append(names, e.Name)
				}
			}
			if !maps.Equal(env, tc.env) || len(names) != len(tc.env) {
				t.Errorf("the Agent gets %v (%v); want %v", env, names, tc.env)
			}
			spec := corev1.PodSpec{Containers: []corev1.Container{{}}}
			withCallerTokens(&spec, "account", toolTokenVolume, toolTokenMountDir, cfg.toolTokens())
			tokens := map[string]string{}
			for _, v := range spec.Volumes {
				for _, s := range v.Projected.Sources {
					tokens[s.ServiceAccountToken.Path] = s.ServiceAccountToken.Audience
				}
			}
			if !maps.Equal(tokens, tc.tokens) {
				t.Errorf("the token files are for %v; want %v", tokens, tc.tokens)
			}
			// The same variables in the same order, or a reordered list would
			// roll the Pods.
			slices.Reverse(tc.bindings)
			if again := r.injectedEnvFor(agentWithBindings(tc.bindings...)); !reflect.DeepEqual(again, cfg) {
				t.Errorf("the reversed list injects %+v; want %+v", again, cfg)
			}
		})
	}
}

// ToolPolicyApplied for several bindings (design 35 §4).
func TestToolPassSummary(t *testing.T) {
	const ok, no = metav1.ConditionTrue, metav1.ConditionFalse
	type said struct {
		status  metav1.ConditionStatus
		reason  string
		message string
	}
	for name, tc := range map[string]struct {
		spec      []string
		reports   map[string]said
		published []string
		want      *said
	}{
		"a lone binding in its own words": {
			spec: []string{""}, reports: map[string]said{"": {ok, "Done", "it is applied"}},
			want: &said{ok, "Done", "it is applied"},
		},
		"a lone binding with a hostPrefix": {
			spec: []string{"docs"}, reports: map[string]said{"docs": {ok, "Done", "fine"}},
			want: &said{ok, "Done", "hostPrefix docs: fine"},
		},
		"the first that fails gives the reason, and every one its message": {
			spec: []string{"tickets", "docs", ""},
			reports: map[string]said{"": {ok, "Done", "fine"}, "docs": {no, "Second", "not approved"},
				"tickets": {no, "Third", "pending"}},
			want: &said{no, "Second", "without hostPrefix: fine | hostPrefix docs: not approved | hostPrefix tickets: pending"},
		},
		"the one without a hostPrefix comes first": {
			spec: []string{"docs", ""}, reports: map[string]said{"": {no, "First", "x"}, "docs": {no, "Second", "y"}},
			want: &said{no, "First", "without hostPrefix: x | hostPrefix docs: y"},
		},
		"one that is gone from the spec and not withdrawn": {
			spec: []string{""}, reports: map[string]said{"": {ok, "Done", "fine"}, "docs": {no, "Held", "still attached"}},
			want: &said{no, "Held", "without hostPrefix: fine | hostPrefix docs: still attached"},
		},
		"one that is gone from the spec and withdrawn": {
			spec: []string{""}, reports: map[string]said{"": {ok, "Done", "fine"}, "docs": {}},
			want: &said{ok, "Done", "fine"},
		},
		"one in the spec that said nothing": {
			spec: []string{"", "docs"}, reports: map[string]said{"": {ok, "Done", "fine"}},
		},
		"one that said nothing beside one that fails": {
			spec: []string{"", "docs"}, reports: map[string]said{"docs": {no, "Second", "y"}},
			want: &said{no, "Second", "without hostPrefix: not checked in this pass | hostPrefix docs: y"},
		},
		"nothing said": {spec: []string{""}},
		"one that is not applied names the Backend its host may still reach": {
			spec: []string{"docs", "tickets"}, published: []string{"", "docs", "tickets"},
			reports: map[string]said{"": {no, "First", "x"}, "tickets": {ok, "Done", "fine"}},
			want: &said{no, "First", "without hostPrefix: x (its host reaches Backend old- or nothing) | " +
				"hostPrefix docs: not checked in this pass (its host reaches Backend old-docs or nothing) | hostPrefix tickets: fine"},
		},
		"a lone binding does not": {
			spec: []string{""}, published: []string{""}, reports: map[string]said{"": {no, "First", "x"}}, want: &said{no, "First", "x"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var bindings []assaydv1alpha1.ToolBinding
			for _, hostPrefix := range tc.spec {
				bindings = append(bindings, bindingFor(hostPrefix, "b"))
			}
			p := newToolPass(agentWithBindings(bindings...))
			for hostPrefix, s := range tc.reports {
				p.report(hostPrefix)
				if s != (said{}) { // else its report was taken back
					p.report(hostPrefix).set(assaydv1alpha1.CondToolPolicyApplied, s.status, s.reason, s.message)
				}
			}
			conds := newConditionSet(3)
			conds.set(assaydv1alpha1.CondToolPolicyApplied, no, "Earlier", "from the step before")
			var status assaydv1alpha1.AgentStatus
			for _, hostPrefix := range tc.published {
				setToolRecord(&status, hostPrefix, &assaydv1alpha1.ToolPolicyStatus{BackendName: "old-" + hostPrefix})
			}
			p.summarize(&status, conds)
			got, reported := conds.get(assaydv1alpha1.CondToolPolicyApplied)
			if reported != (tc.want != nil) {
				t.Fatalf("reported %+v; want %+v", got, tc.want)
			}
			if tc.want != nil && (said{got.Status, got.Reason, got.Message}) != *tc.want {
				t.Errorf("reported %s/%s: %s\nwant %+v", got.Status, got.Reason, got.Message, *tc.want)
			}
		})
	}
}

// The notice about tools is there when the operator compiles a policy for any of
// the bindings, whichever place it has in the list.
func TestTheEvalToolNoticeLooksAtEveryBinding(t *testing.T) {
	incomplete := assaydv1alpha1.ToolBinding{Name: "mcp"}
	scheme := testScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	r := &AgentReconciler{Gateway: gwConfigForTest(), Client: fake.NewClientBuilder().WithScheme(scheme).Build()}
	for name, tc := range map[string]struct {
		bindings []assaydv1alpha1.ToolBinding
		want     bool
	}{
		"only the last is complete": {[]assaydv1alpha1.ToolBinding{incomplete, bindingFor("docs", "d")}, true},
		"none is":                   {[]assaydv1alpha1.ToolBinding{incomplete, incomplete}, false},
	} {
		if got := r.evalToolNotice(context.Background(), agentWithBindings(tc.bindings...), &assaydv1alpha1.AgentStatus{}); (got != "") != tc.want {
			t.Errorf("%s: the notice is %q", name, got)
		}
	}
}

// status.toolPolicies stays in hostPrefix order whatever order the records are
// written in, or a reordered spec would rewrite the Agent's status.
func TestToolRecordsStaySorted(t *testing.T) {
	var status assaydv1alpha1.AgentStatus
	for _, hostPrefix := range []string{"tickets", "", "docs", "claims", "docs"} {
		setToolRecord(&status, hostPrefix, &assaydv1alpha1.ToolPolicyStatus{RouteName: "r-" + hostPrefix})
	}
	if got, want := toolRecordPrefixes(&status), []string{"", "claims", "docs", "tickets"}; !slices.Equal(got, want) {
		t.Fatalf("the records are of %q; want %q", got, want)
	}
	for _, hostPrefix := range toolRecordPrefixes(&status) {
		if got := toolRecord(&status, hostPrefix).RouteName; got != "r-"+hostPrefix {
			t.Errorf("the record of %q names the route %q", hostPrefix, got)
		}
		setToolRecord(&status, hostPrefix, nil)
	}
	if status.ToolPolicy != nil || status.ToolPolicies != nil {
		t.Errorf("records are left after each was removed: %+v", status)
	}
}

// A change at the gateway reaches an Agent through any of its bindings, and
// through a record whose binding is gone from the spec.
func TestEveryBindingAndRecordIsWatched(t *testing.T) {
	record := func(backend string) assaydv1alpha1.ToolPolicyStatus {
		return assaydv1alpha1.ToolPolicyStatus{RouteName: "r", BackendName: backend}
	}
	bare, prefixed := record("old"), record("old-docs")
	recorded := agentWithBindings()
	recorded.Status.ToolPolicies = []assaydv1alpha1.PrefixedToolPolicyStatus{{HostPrefix: "docs", ToolPolicyStatus: prefixed}}
	both := agentWithBindings(bindingFor("", "a"), bindingFor("docs", "b"))
	both.Status.ToolPolicy, both.Status.ToolPolicies = &bare, recorded.Status.ToolPolicies
	for name, tc := range map[string]struct {
		agent    *assaydv1alpha1.Agent
		backends []string
	}{
		"no tools":                      {agentWithBindings(), nil},
		"a binding without a Backend":   {agentWithBindings(assaydv1alpha1.ToolBinding{Name: "mcp"}), nil},
		"only the second has a Backend": {agentWithBindings(assaydv1alpha1.ToolBinding{Name: "mcp"}, bindingFor("docs", "b")), []string{"b"}},
		"only a record with a prefix":   {recorded, []string{"old-docs"}},
		"bindings and records":          {both, []string{"a", "b", "old", "old-docs"}},
	} {
		if got := agentToolBackend(tc.agent); !slices.Equal(got, tc.backends) {
			t.Errorf("%s: indexed under %q; want %q", name, got, tc.backends)
		}
		if got := usesToolGateway(tc.agent); got != (tc.backends != nil) {
			t.Errorf("%s: usesToolGateway is %v", name, got)
		}
		r := &AgentReconciler{Client: fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(tc.agent).Build(),
			Gateway: gwConfigForTest()}
		gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: r.Gateway.Name, Namespace: r.Gateway.Namespace}}
		if got := r.gatewayToToolAgents(context.Background(), gw); (len(got) == 1) != (tc.backends != nil) {
			t.Errorf("%s: a Gateway change reaches %v", name, got)
		}
	}
}
