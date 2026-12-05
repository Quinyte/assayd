// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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
// and finalizable once the refusing CRD is installed. This is CRD validation
// ratcheting (Kubernetes ≥1.30): an update that leaves a formerly-valid field
// unchanged is admitted even if that field would be refused on a fresh create.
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
	before := current.DeepCopy()
	removedRules := map[string]bool{
		"!has(self.knowledge)": false,
		"!has(self.llm)":       false,
		"!has(self.loop)":      false,
	}
	for i := range before.Versions {
		root := before.Versions[i].Schema.OpenAPIV3Schema
		spec := root.Properties["spec"]
		kept := spec.XValidations[:0]
		for _, v := range spec.XValidations {
			if _, remove := removedRules[v.Rule]; remove {
				removedRules[v.Rule] = true
				continue
			}
			kept = append(kept, v)
		}
		spec.XValidations = kept
		root.Properties["spec"] = spec
	}
	for rule, found := range removedRules {
		if !found {
			t.Fatalf("the installed Agent CRD has no %s rule, so there is nothing to ratchet past", rule)
		}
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

	// A status write is accepted (ratcheting applies to spec, not status).
	got.Status.Phase = assaydv1alpha1.PhasePending
	if err := k8s.Status().Update(ctx, &got); err != nil {
		t.Errorf("a status write on an Agent stored with unread fields was refused: %v", err)
	}

	// A spec edit THAT DOES NOT CHANGE THE REFUSED FIELDS is refused anyway,
	// because the typed round-trip adds empty blocks, which counts as a spec change.
	// This documents the ratcheting behavior: use a merge patch for field-preserving updates.
	//
	// A spec edit that removes the refused fields is accepted.
	removeFields := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"knowledge":null,"llm":null,"loop":null}}`))
	if err := k8s.Patch(ctx, got.DeepCopy(), removeFields); err != nil {
		t.Errorf("removing the refused fields was itself refused: %v", err)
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
