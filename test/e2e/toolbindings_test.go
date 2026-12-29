// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// Design 35: an Agent with several tool bindings, on the pinned gateway with
// the installed operator. The fixture has two MCP servers, each behind its own
// Backend. Both servers offer both tools, so what separates the bindings is the
// gateway: `echo_text` is allowed on the binding without a hostPrefix, and
// `delete_everything` on the one with the hostPrefix `files`.
const (
	filesPrefix  = "files"
	filesServer  = "mcpserver-files"
	filesBackend = "mcp-files"

	// The gateway's answer for a host that no route has.
	noToolRoute = 404
	// Its answer for a host whose route is withdrawn and still there.
	noToolBackend = 500
)

type toolBindingsFixture struct {
	*toolCallers
	img string
}

func newToolBindings(t *testing.T, ctx context.Context, probe string) *toolBindingsFixture {
	t.Helper()
	f, img, mcpImg := newToolCallers(t, ctx, probe)
	deployMCPServerAs(t, ctx, f.gwNS, filesServer, mcpImg)
	token := os.Getenv("ASSAYD_E2E_TOOL_TOKEN")
	if token == "" {
		t.Fatal("ASSAYD_E2E_TOOL_TOKEN unset; the harness reads it to approve a tool Backend")
	}
	backend := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "agentgateway.dev/v1alpha1", "kind": "AgentgatewayBackend",
		"metadata": map[string]any{"name": filesBackend, "namespace": f.gwNS,
			"labels": map[string]any{"assayd.dev/tool-backend": token}},
		"spec": map[string]any{"mcp": map[string]any{"sessionRouting": "Stateless", "targets": []any{map[string]any{
			"name": "mcpserver", "static": map[string]any{
				"host": filesServer + "." + f.gwNS + ".svc.cluster.local", "port": int64(8080)}}}}},
	}}
	_ = k8s.Delete(ctx, backend.DeepCopy())
	if err := k8s.Create(ctx, backend); err != nil {
		t.Fatalf("create the second tool Backend: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), backend) })
	return &toolBindingsFixture{toolCallers: f, img: img}
}

func plainBinding() assaydv1alpha1.ToolBinding {
	return assaydv1alpha1.ToolBinding{Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: "mcp-tools"},
		AllowedTools: []string{"echo_text"}}
}

func filesBinding() assaydv1alpha1.ToolBinding {
	return assaydv1alpha1.ToolBinding{Name: "mcp", HostPrefix: filesPrefix,
		BackendRef: &assaydv1alpha1.ToolBackendRef{Name: filesBackend}, AllowedTools: []string{"delete_everything"}}
}

func optedIn(b assaydv1alpha1.ToolBinding) assaydv1alpha1.ToolBinding {
	b.CallerAuth = assaydv1alpha1.ToolCallerServiceAccountToken
	return b
}

func (f *toolBindingsFixture) create(t *testing.T, ctx context.Context, name string, bindings ...assaydv1alpha1.ToolBinding) {
	t.Helper()
	a := callerAgent(name, f.img)
	a.Spec.Tools = bindings
	_ = k8s.Delete(ctx, a.DeepCopy())
	waitAgentGone(t, ctx, callerNS, name)
	if err := k8s.Create(ctx, a); err != nil {
		t.Fatalf("create agent %s: %v", name, err)
	}
	t.Cleanup(func() { _ = k8s.Delete(context.Background(), a) })
}

func (f *toolBindingsFixture) bindingHost(agent, hostPrefix string) string {
	if hostPrefix == "" {
		return f.host(agent)
	}
	return controller.ToolBindingHostname(agent, callerNS, hostPrefix, f.suffix)
}

// ownToken is a token of the Agent's ServiceAccount for one of its hosts.
func (f *toolBindingsFixture) ownToken(t *testing.T, ctx context.Context, agent, hostPrefix string) string {
	t.Helper()
	return f.token(t, ctx, f.runNS, controller.ToolCallerAccountName(agent), f.bindingHost(agent, hostPrefix), 3600)
}

// serves requires one host to list its own tool alone, to run it on its own
// server, and to refuse the other's tool to the same caller. It returns the
// server's log line for the call that ran.
func (f *toolBindingsFixture) serves(t *testing.T, ctx context.Context, agent, hostPrefix, token string) string {
	t.Helper()
	host, tool, other, server, otherServer := f.bindingHost(agent, hostPrefix), "echo_text", "delete_everything", "mcpserver", filesServer
	if hostPrefix != "" {
		tool, other, server, otherServer = other, tool, otherServer, server
	}
	call := func(tool, marker string) toolAnswer {
		return f.sendTo(t, ctx, host, token, "tools/call", map[string]any{"name": tool, "arguments": map[string]any{"text": marker}})
	}
	f.hostSettles(t, ctx, host, token, 200, host+" is served")
	if names := f.sendTo(t, ctx, host, token, "tools/list", nil).tools(); !slices.Equal(names, []string{tool}) {
		t.Errorf("%s lists %v; want %s alone", host, names, tool)
	}
	refused := fmt.Sprintf("refused-%d", time.Now().UnixNano())
	if got := call(other, refused); got.err != nil || !strings.Contains(got.body, "unknown resource") {
		t.Errorf("%s did not refuse the other binding's tool: %s", host, got)
	}
	marker := fmt.Sprintf("ran-%d", time.Now().UnixNano())
	if got := call(tool, marker); got.err != nil || got.code != 200 || strings.Contains(got.body, `"error"`) {
		t.Errorf("%s did not run its own tool: %s", host, got)
	}
	// The call that ran is the later one, so once its server has logged it, a
	// call that was let through before it would be in a log too.
	line := f.waitServerLogged(t, ctx, server, marker)
	if wrong := f.serverLogged(t, ctx, otherServer, marker); wrong != "" {
		t.Errorf("%s's call also reached %s: %q", host, otherServer, wrong)
	}
	for _, s := range []string{server, otherServer} {
		if wrong := f.serverLogged(t, ctx, s, refused); wrong != "" {
			t.Errorf("%s's refused call reached %s: %q", host, s, wrong)
		}
	}
	return line
}

func (f *toolBindingsFixture) agent(t *testing.T, ctx context.Context, name string) *assaydv1alpha1.Agent {
	t.Helper()
	var a assaydv1alpha1.Agent
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: callerNS, Name: name}, &a); err != nil {
		t.Fatalf("read Agent %s: %v", name, err)
	}
	return &a
}

func (f *toolBindingsFixture) edit(t *testing.T, ctx context.Context, name string, change func(*assaydv1alpha1.AgentSpec)) {
	t.Helper()
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		a := f.agent(t, ctx, name)
		change(&a.Spec)
		return k8s.Update(ctx, a)
	}); err != nil {
		t.Fatalf("edit Agent %s: %v", name, err)
	}
}

// waitFor polls the Agent until ok accepts it at its current generation.
func (f *toolBindingsFixture) waitFor(t *testing.T, ctx context.Context, name, what string, ok func(*assaydv1alpha1.Agent, metav1.Condition) bool) *assaydv1alpha1.Agent {
	t.Helper()
	var a *assaydv1alpha1.Agent
	var cond metav1.Condition
	for deadline := time.Now().Add(4 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		a = f.agent(t, ctx, name)
		cond = metav1.Condition{}
		for _, c := range a.Status.Conditions {
			if c.Type == string(assaydv1alpha1.CondToolPolicyApplied) {
				cond = c
			}
		}
		if cond.ObservedGeneration == a.Generation && ok(a, cond) {
			return a
		}
	}
	t.Fatalf("%s: never saw %s; serving %s, ToolPolicyApplied=%s/%s (generation %d of %d): %s", name, what,
		a.Status.ActiveRevision, cond.Status, cond.Reason, cond.ObservedGeneration, a.Generation, cond.Message)
	return nil
}

func (f *toolBindingsFixture) waitComplete(t *testing.T, ctx context.Context, name string) *assaydv1alpha1.Agent {
	t.Helper()
	return f.waitFor(t, ctx, name, "every binding applied", func(_ *assaydv1alpha1.Agent, c metav1.Condition) bool {
		return c.Status == metav1.ConditionTrue && c.Reason == controller.ReasonToolBindingComplete
	})
}

// T1, T4, T5 and T6 of design 35.
func TestSeveralToolBindingsAreKeptApart(t *testing.T) {
	ctx := context.Background()
	f := newToolBindings(t, ctx, "probe-bindings")
	const both, mixed = "multitool", "mixedtool"

	limit := int32(5)
	limited := func(b assaydv1alpha1.ToolBinding) assaydv1alpha1.ToolBinding { b.RateLimitPerMinute = &limit; return b }
	f.create(t, ctx, both, optedIn(plainBinding()), optedIn(filesBinding()))
	f.create(t, ctx, mixed, limited(plainBinding()), limited(optedIn(filesBinding())))
	ensureRunNamespace(t, ctx)
	ensureAPIKeys(t, ctx)
	f.waitComplete(t, ctx, both)
	f.waitComplete(t, ctx, mixed)

	t.Run("each host has its own tools, server and token", func(t *testing.T) {
		for _, prefix := range []string{"", filesPrefix} {
			if line := f.serves(t, ctx, both, prefix, f.ownToken(t, ctx, both, prefix)); !strings.Contains(line, "authorization=false") {
				t.Errorf("the MCP server was sent the caller's credential: %q", line)
			}
		}
		f.hostAnswers(t, ctx, f.bindingHost(both, ""), f.ownToken(t, ctx, both, filesPrefix), 401, "the prefixed host's token at the other host")
		f.hostAnswers(t, ctx, f.bindingHost(both, filesPrefix), f.ownToken(t, ctx, both, ""), 401, "the other host's token at the prefixed host")
		f.hostAnswers(t, ctx, f.bindingHost(both, filesPrefix), "", 401, "no token at the prefixed host")
	})

	t.Run("the Agent finds both hosts and both tokens", func(t *testing.T) {
		f.assertRunsAsItself(t, ctx, both)
		ask := f.bindingAsker(t, ctx, both)
		for _, use := range []struct{ prefix, tool, server string }{
			{"", "echo_text", "mcpserver"}, {filesPrefix, "delete_everything", filesServer},
		} {
			marker := fmt.Sprintf("agent-%d", time.Now().UnixNano())
			if got := ask(use.prefix, use.tool, marker); got.State != "TASK_STATE_COMPLETED" {
				t.Errorf("the Agent could not use %s through hostPrefix %q: %+v", use.tool, use.prefix, got)
				continue
			}
			f.waitServerLogged(t, ctx, use.server, marker)
		}
	})

	t.Run("one binding opts in alone", func(t *testing.T) {
		f.hostSettles(t, ctx, f.bindingHost(mixed, ""), "", 200, "the binding that did not opt in needs no token")
		f.hostSettles(t, ctx, f.bindingHost(mixed, filesPrefix), f.ownToken(t, ctx, mixed, filesPrefix), 200, "the one that did admits the Agent")
		f.hostAnswers(t, ctx, f.bindingHost(mixed, filesPrefix), "", 401, "and nobody without a token")
	})

	t.Run("a rate limit is one binding's own", func(t *testing.T) {
		// The limit is per source, so a Pod that has sent nothing yet. The whole
		// row has to fit in the limiter's minute.
		const source = "probe-bindings-rate"
		t.Cleanup(func() {
			_ = k8s.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: callerNS, Name: source}})
		})
		fresh := *f.toolCallers
		fresh.probe = startProbePod(t, ctx, source)
		filesToken := f.ownToken(t, ctx, mixed, filesPrefix)
		call := func(prefix, token, tool string) toolAnswer {
			return fresh.sendTo(t, ctx, f.bindingHost(mixed, prefix), token, "tools/call",
				map[string]any{"name": tool, "arguments": map[string]any{"text": "x"}})
		}
		limited := func(a toolAnswer) bool { return strings.Contains(a.body, "rate limit exceeded") }
		began := time.Now()
		for i := 1; i <= 6; i++ {
			if got := call("", "", "echo_text"); got.err != nil || limited(got) != (i == 6) {
				t.Fatalf("call %d of the first binding, whose limit is 5: %s", i, got)
			}
		}
		for i := 1; i <= 6; i++ {
			if got := call(filesPrefix, filesToken, "delete_everything"); got.err != nil || limited(got) != (i == 6) {
				t.Fatalf("call %d of the other binding, whose own limit is 5: %s", i, got)
			}
		}
		if took := time.Since(began); took > 30*time.Second {
			t.Fatalf("the calls took %s, too long to be sure that they shared a limiter's minute", took)
		}
	})
}

// T2 of design 35. A candidate that can never start holds promotion, so that
// the first revision goes on serving while its bindings are taken away.
func TestARemovedToolBindingStopsAlone(t *testing.T) {
	ctx := context.Background()
	f := newToolBindings(t, ctx, "probe-removed")
	const name = "droptool"
	repo, _, _ := strings.Cut(f.img, "@")
	neverStarts := repo + "@sha256:" + strings.Repeat("0", 64)

	f.create(t, ctx, name, plainBinding(), filesBinding())
	serving := f.waitComplete(t, ctx, name).Status.ActiveRevisionDigest
	if serving == "" {
		t.Fatal("no revision serves")
	}
	f.serves(t, ctx, name, "", "")
	f.serves(t, ctx, name, filesPrefix, "")
	stillServing := func(t *testing.T, digest string) {
		t.Helper()
		if got := f.agent(t, ctx, name).Status.ActiveRevisionDigest; got != digest {
			t.Errorf("the revision that serves changed to %s; want %s", got, digest)
		}
	}

	t.Run("the prefixed one", func(t *testing.T) {
		// Without the gateway's controller nothing accepts the withdrawal.
		start := f.stopDeployment(t, ctx, client.ObjectKey{Namespace: "agentgateway", Name: "agentgateway"})
		f.edit(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
			s.Tools, s.Runtime.Image = []assaydv1alpha1.ToolBinding{plainBinding()}, neverStarts
		})
		held := func(a *assaydv1alpha1.Agent, c metav1.Condition) bool {
			return c.Status == metav1.ConditionFalse && strings.Contains(c.Message, "hostPrefix "+filesPrefix+": ") &&
				len(a.Status.ToolPolicies) == 1
		}
		f.waitFor(t, ctx, name, "the held withdrawal reported", held)
		time.Sleep(10 * time.Second)
		f.waitFor(t, ctx, name, "the held withdrawal still reported", held)
		start()

		f.hostSettles(t, ctx, f.bindingHost(name, filesPrefix), "", noToolRoute, "the removed binding's host")
		if a := f.waitComplete(t, ctx, name); len(a.Status.ToolPolicies) != 0 {
			t.Errorf("the removed binding still has a record: %+v", a.Status.ToolPolicies)
		}
		f.serves(t, ctx, name, "", "")
		stillServing(t, serving)
	})

	t.Run("the one without a prefix", func(t *testing.T) {
		f.edit(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) { s.Tools = []assaydv1alpha1.ToolBinding{filesBinding()} })
		f.hostSettles(t, ctx, f.bindingHost(name, ""), "", noToolRoute, "the removed binding's host")
		f.serves(t, ctx, name, filesPrefix, "")
		if a := f.waitComplete(t, ctx, name); a.Status.ToolPolicy != nil {
			t.Errorf("the removed binding still has a record: %+v", a.Status.ToolPolicy)
		}
		stillServing(t, serving)
	})

	t.Run("one the pinned revision did not have", func(t *testing.T) {
		const name = "pintool"
		f.create(t, ctx, name, plainBinding())
		alone := f.waitComplete(t, ctx, name).Status.ActiveRevisionDigest
		f.edit(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
			s.Tools = []assaydv1alpha1.ToolBinding{plainBinding(), filesBinding()}
		})
		if both := f.waitComplete(t, ctx, name).Status.ActiveRevisionDigest; both == alone || alone == "" {
			t.Fatalf("adding a binding made no new revision: %q and %q", alone, both)
		}
		f.serves(t, ctx, name, "", "")
		f.serves(t, ctx, name, filesPrefix, "")
		f.edit(t, ctx, name, func(s *assaydv1alpha1.AgentSpec) {
			s.Release = &assaydv1alpha1.ReleaseSpec{TargetRevisionDigest: alone}
		})
		f.waitFor(t, ctx, name, "the pinned revision serving without the prefixed binding", func(a *assaydv1alpha1.Agent, c metav1.Condition) bool {
			return a.Status.ActiveRevisionDigest == alone && c.Status == metav1.ConditionFalse &&
				c.Reason == controller.ReasonToolPolicyPending
		})
		f.hostSettles(t, ctx, f.bindingHost(name, filesPrefix), "", noToolBackend, "the host of a binding the pinned revision did not have")
		f.serves(t, ctx, name, "", "")
	})
}
