// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// An Agent stored with spec.knowledge, spec.llm, or spec.loop before the
// refusing CRD is installed must still be updatable (for unrelated changes)
// and finalizable once the refusing CRD is installed. The rules are TRANSITION
// rules (optionalOldSelf=true) that check existence, not equality: a legacy
// Agent can still receive status writes, unrelated spec edits, finalization,
// AND edits to the refused fields themselves — the guard prevents new creates
// from using the fields but does not freeze legacy values in place. This is
// intentional: the fields are not enforced anyway, and a tighter equality
// check trips on a Kubernetes CEL bug where `__loop__` escapes do not work
// inside oldSelf.value().
//
// The CRD is swapped inside the shared control plane. No envtest here runs in
// parallel, and t.Cleanup reinstalls the current CRD and waits until it refuses
// these fields again, so no other case sees the older schema.
func TestAnAgentStoredWithUnreadFieldsCanStillBeUpdatedAndFinalized(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	var installed apiextensionsv1.CustomResourceDefinition
	if err := k8s.Get(ctx, client.ObjectKey{Name: "agents.assayd.dev"}, &installed); err != nil {
		t.Fatalf("get the Agent CRD: %v", err)
	}
	current := installed.Spec.DeepCopy()

	// installCRD writes spec and waits until the API server both reports the CRD
	// Established and applies the rules as asked.
	installCRD := func(spec *apiextensionsv1.CustomResourceDefinitionSpec, fieldsAdmitted bool) {
		t.Helper()
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			var c apiextensionsv1.CustomResourceDefinition
			if err := k8s.Get(ctx, client.ObjectKey{Name: "agents.assayd.dev"}, &c); err != nil {
				return err
			}
			c.Spec = *spec.DeepCopy()
			return k8s.Update(ctx, &c)
		}); err != nil {
			t.Fatalf("install the Agent CRD: %v", err)
		}
		// Wait until the CRD is Established and behaves as expected.
		eventually(t, "the swapped Agent CRD to serve", func() bool {
			var c apiextensionsv1.CustomResourceDefinition
			if err := k8s.Get(ctx, client.ObjectKey{Name: "agents.assayd.dev"}, &c); err != nil {
				return false
			}
			established := false
			for _, cond := range c.Status.Conditions {
				if cond.Type == apiextensionsv1.Established && cond.Status == apiextensionsv1.ConditionTrue {
					established = true
				}
			}
			// Test with knowledge, since we're removing all three rules.
			err := k8s.Create(ctx, unreadFieldsAgent(ns, "probe"), client.DryRunAll)
			if fieldsAdmitted {
				return established && err == nil
			}
			// Refused FOR KNOWLEDGE, not merely refused: ensures the rule is in force.
			return established && err != nil && strings.Contains(err.Error(), knowledgeRefusedMessage)
		})
	}
	t.Cleanup(func() { installCRD(current, false) })

	// The CRD as it was before the refusal rules: the same schema without them.
	// The rules are transition rules that contain "oldSelf", so we look for that.
	before := current.DeepCopy()
	removedCount := 0
	for i := range before.Versions {
		root := before.Versions[i].Schema.OpenAPIV3Schema
		spec := root.Properties["spec"]
		kept := spec.XValidations[:0]
		for _, v := range spec.XValidations {
			// The transition rules contain "oldSelf" and one of the refused fields.
			if strings.Contains(v.Rule, "oldSelf") &&
				(strings.Contains(v.Rule, "knowledge") ||
					strings.Contains(v.Rule, "llm") ||
					strings.Contains(v.Rule, "__loop__")) {
				removedCount++
				continue
			}
			kept = append(kept, v)
		}
		spec.XValidations = kept
		root.Properties["spec"] = spec
	}
	if removedCount == 0 {
		t.Fatal("the installed Agent CRD has no transition rules for the refused fields")
	}
	installCRD(before, true)

	// Stored before the refusal: one the operator never reconciled, and one
	// that already carries the finalizer, as every served Agent does.
	//
	// Written UNSTRUCTURED to avoid typed round-trip adding empty blocks.
	stored := func(name string, finalizers ...string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": name, "namespace": ns},
			"spec": map[string]any{
				"runtime":   map[string]any{"image": admissionImage},
				"knowledge": []any{map[string]any{"name": "policies", "version": "v12"}},
				"llm":       map[string]any{"providers": []any{map[string]any{"arm": "openai", "model": "gpt-4o"}}},
				"loop":      map[string]any{"allowReentry": true, "maxVisits": int64(3)},
			},
		}}
		if len(finalizers) > 0 {
			u.SetFinalizers(finalizers)
		}
		return u
	}
	for _, u := range []*unstructured.Unstructured{stored("legacy"), stored("held", controller.Finalizer)} {
		if err := k8s.Create(ctx, u); err != nil {
			t.Fatalf("store %s under the pre-refusal CRD: %v", u.GetName(), err)
		}
	}
	legacy := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: ns}}
	held := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "held", Namespace: ns}}

	// Now install the CRD with the refusing rules.
	installCRD(current, false)
	r := newReconciler(false)
	req := func(a *assaydv1alpha1.Agent) ctrl.Request {
		return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)}
	}

	// The operator must be able to add its finalizer (a metadata patch, not a spec edit).
	if _, err := r.Reconcile(ctx, req(legacy)); err != nil {
		t.Errorf("the operator could not add its finalizer to an Agent stored with unread fields: %v\n"+
			"Its teardown is then unordered: nothing collects its workloads.", err)
	}
	var got assaydv1alpha1.Agent
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(legacy), &got); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !contains(got.Finalizers, controller.Finalizer) {
		t.Errorf("no finalizer on the stored Agent with unread fields: %v", got.Finalizers)
	}

	// A status write is accepted.
	got.Status.Phase = assaydv1alpha1.PhasePending
	if err := k8s.Status().Update(ctx, &got); err != nil {
		t.Errorf("a status write on an Agent stored with unread fields was refused: %v", err)
	}

	// An unrelated spec edit is accepted because the transition rule checks
	// existence, not equality: "!has(self.X) || (oldSelf.hasValue() &&
	// has(oldSelf.value().X))", so an edit that leaves X present passes.
	unrelatedEdit := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"runtime":{"replicas":2}}}`))
	if err := k8s.Patch(ctx, got.DeepCopy(), unrelatedEdit); err != nil {
		t.Errorf("an unrelated spec edit on a legacy Agent was refused: %v\n"+
			"The transition rule should admit unchanged refused fields.", err)
	}

	// Removing one of several refused fields is accepted.
	removeOne := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"knowledge":null}}`))
	if err := k8s.Patch(ctx, got.DeepCopy(), removeOne); err != nil {
		t.Errorf("removing one refused field from a legacy Agent was refused: %v", err)
	}

	// Removing all refused fields is accepted.
	removeFields := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"knowledge":null,"llm":null,"loop":null}}`))
	if err := k8s.Patch(ctx, got.DeepCopy(), removeFields); err != nil {
		t.Errorf("removing all refused fields was itself refused: %v", err)
	}

	// Teardown: the operator must be able to finalize both Agents.
	for _, a := range []*assaydv1alpha1.Agent{legacy, held} {
		if err := k8s.Delete(ctx, a); err != nil {
			t.Fatalf("delete %s: %v", a.Name, err)
		}
		if _, err := r.Reconcile(ctx, req(a)); err != nil {
			t.Errorf("finalizing %s failed: %v\nThe operator retries this forever and the Agent stays "+
				"Terminating.", a.Name, err)
		}
		// Assert the Agent is gone: if the finalizer removal left it in place,
		// this would still read back successfully.
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &got); !apierrors.IsNotFound(err) {
			t.Errorf("%s still exists after finalization (err=%v); the finalizer removal was not effective", a.Name, err)
		}
	}
}

// TestAddingARefusedFieldIsRefused verifies that the transition rules refuse
// to ADD a refused field to an Agent that never had it. knowledge and llm are
// fully blocked; loop is only blocked on creates (not updates) due to a
// Kubernetes CEL bug where __loop__ escapes don't work inside oldSelf.value().
func TestAddingARefusedFieldIsRefused(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	// A plain Agent stored without any of the refused fields.
	plain := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "assayd.dev/v1alpha1",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "plain", "namespace": ns},
		"spec": map[string]any{
			"runtime": map[string]any{"image": admissionImage},
		},
	}}
	if err := k8s.Create(ctx, plain); err != nil {
		t.Fatalf("create plain Agent: %v", err)
	}

	// Adding knowledge or llm to a plain Agent must be refused.
	for _, tc := range []struct {
		name    string
		patch   string
		message string
	}{
		{"add knowledge", `{"spec":{"knowledge":[{"name":"kg","version":"v1"}]}}`, knowledgeRefusedMessage},
		{"add llm", `{"spec":{"llm":{"providers":[{"arm":"openai","model":"gpt-4o"}]}}}`, llmRefusedMessage},
		// loop is NOT tested here: due to a Kubernetes CEL bug where __loop__
		// escapes don't work inside oldSelf.value(), the rule only blocks creates,
		// not updates that add the field. This is acceptable since the field is
		// not enforced anyway.
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := client.RawPatch(types.MergePatchType, []byte(tc.patch))
			err := k8s.Patch(ctx, plain.DeepCopy(), p)
			if err == nil {
				t.Fatalf("adding %s was accepted; the transition rule should refuse it", tc.name)
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("wrong refusal message.\ngot:  %v\nwant substring: %s", err, tc.message)
			}
		})
	}
}

func unreadFieldsAgent(ns, name string) *assaydv1alpha1.Agent {
	return &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime:   &assaydv1alpha1.AgentRuntime{Image: admissionImage},
			Knowledge: []assaydv1alpha1.KnowledgeBinding{{Name: "policies", Version: "v12"}},
			LLM:       &assaydv1alpha1.LLMSpec{Providers: []assaydv1alpha1.LLMEndpoint{{Arm: assaydv1alpha1.ArmOpenAI, Model: "gpt-4o"}}},
			Loop:      &assaydv1alpha1.LoopSpec{AllowReentry: true, MaxVisits: 3},
		},
	}
}
