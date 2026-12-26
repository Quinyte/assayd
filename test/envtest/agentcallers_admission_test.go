// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

// Design 37's list is refused wherever it would look like a restriction and
// restrict nothing. LITERAL messages, so that a rewording is a test failure.
func TestAgentCallersAdmission(t *testing.T) {
	list := func(n int) string {
		var names []string
		for i := range n {
			names = append(names, fmt.Sprintf("{name: a%d}", i))
		}
		return "[" + strings.Join(names, ", ") + "]"
	}
	expose := func(auth, callers string) string {
		return admissionAgent("callee", "expose", "{a2a: {auth: "+auth+", agentCallers: "+callers+"}}")
	}
	for _, tc := range []struct{ name, doc, refusal string }{
		{"one caller", expose("apikey", "[{name: orders}]"), ""},
		{"the most callers", expose("apikey", list(64)), ""},
		{"too many callers", expose("apikey", list(65)), "must have at most 64 items"},
		{"an empty list", expose("apikey", "[]"), "should have at least 1 items"},
		{"the same caller twice", expose("apikey", "[{name: orders}, {name: orders}]"), "Duplicate value"},
		{"a caller without a name", expose("apikey", "[{}]"), "agentCallers[0].name"},
		{"a name no Agent can have", expose("apikey", "[{name: Orders}]"), "agentCallers[0].name"},
		{"a name longer than an Agent's", expose("apikey", "[{name: "+strings.Repeat("a", 64)+"}]"), "agentCallers[0].name"},
		{"itself", expose("apikey", "[{name: orders}, {name: callee}]"),
			"spec.expose.a2a.agentCallers names other Agents: an Agent may not list itself"},
		{"auth none", expose("none", "[{name: orders}]"), "spec.expose.a2a.agentCallers requires auth: apikey"},
		{"auth oauth", expose("oauth", "[{name: orders}]"), "spec.expose.a2a.agentCallers requires auth: apikey"},
		{"an external Agent", "apiVersion: assayd.dev/v1alpha1\nkind: Agent\nmetadata: {name: callee}\n" +
			"spec:\n  external: {endpoint: \"https://a.example.com\"}\n" +
			"  expose: {a2a: {auth: apikey, agentCallers: [{name: orders}]}}\n",
			"spec.expose.a2a.agentCallers cannot be set with spec.external"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Untyped, because the Go type leaves an empty list out.
			u := &unstructured.Unstructured{}
			if err := yaml.Unmarshal([]byte(tc.doc), &u.Object); err != nil {
				t.Fatal(err)
			}
			u.SetNamespace(newNamespace(t))
			err := k8s.Create(context.Background(), u)
			switch {
			case tc.refusal == "" && err != nil:
				t.Errorf("refused: %v", err)
			case tc.refusal != "" && err == nil:
				t.Error("admitted")
			case tc.refusal != "" && !strings.Contains(err.Error(), tc.refusal):
				t.Errorf("refused with %v, want %q in it", err, tc.refusal)
			}
		})
	}
}
