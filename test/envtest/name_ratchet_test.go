// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Quinyte/assayd/internal/controller"
)

// A1 (issue #237): An Agent stored with a dotted name (e.g. `legacy.agent`)
// before the DNS-1035 shape rule was added must still be finalizable and
// deletable once the refusing CRD is installed.
//
// The name-shape rule is a TRANSITION rule (optionalOldSelf=true) that checks
// only on creates, so updates to legacy objects are exempt. This allows the
// operator to remove its finalizer and delete the Agent.
//
// The CRD is swapped inside the shared control plane. No envtest here runs in
// parallel, and t.Cleanup reinstalls the current CRD and waits until it refuses
// a dotted name again, so no other case sees the older schema.
func TestAnAgentStoredWithADottedNameCanStillBeFinalized(t *testing.T) {
	ctx := context.Background()
	ns := newNamespace(t)

	var installed apiextensionsv1.CustomResourceDefinition
	if err := k8s.Get(ctx, client.ObjectKey{Name: "agents.assayd.dev"}, &installed); err != nil {
		t.Fatalf("get the Agent CRD: %v", err)
	}
	current := installed.Spec.DeepCopy()

	// The substring that the name-shape rule's refusal contains.
	const nameShapeRefusedMessage = "DNS-1035 label"

	// installCRD writes spec and waits until the API server both reports the CRD
	// Established and applies the name-shape rule as asked.
	installCRD := func(spec *apiextensionsv1.CustomResourceDefinitionSpec, dottedAdmitted bool) {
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
			// Probe with a dotted name to see if the shape rule is in effect.
			probe := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "assayd.dev/v1alpha1",
				"kind":       "Agent",
				"metadata":   map[string]any{"name": "probe.dotted", "namespace": ns},
				"spec":       map[string]any{"runtime": map[string]any{"image": admissionImage}},
			}}
			err := k8s.Create(ctx, probe, client.DryRunAll)
			if dottedAdmitted {
				return established && err == nil
			}
			// Refused FOR THE NAME SHAPE, not merely refused.
			return established && err != nil && strings.Contains(err.Error(), nameShapeRefusedMessage)
		})
	}
	t.Cleanup(func() { installCRD(current, false) })

	// The CRD as it was before A83: the same schema without the name-shape rule.
	before := current.DeepCopy()
	removed := 0
	for i := range before.Versions {
		root := before.Versions[i].Schema.OpenAPIV3Schema
		// The name-shape rule is on the root (Agent type), not on spec.
		kept := root.XValidations[:0]
		for _, v := range root.XValidations {
			if strings.Contains(v.Rule, "matches(") && strings.Contains(v.Rule, "[a-z]") {
				removed++
				continue
			}
			kept = append(kept, v)
		}
		root.XValidations = kept
	}
	if removed == 0 {
		t.Fatal("the installed Agent CRD has no name-shape rule, so there is nothing to ratchet past")
	}
	installCRD(before, true)

	// Store an Agent with a dotted name and a finalizer before the refusal.
	// Written UNSTRUCTURED to match what `kubectl apply` would store.
	legacy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "assayd.dev/v1alpha1",
		"kind":       "Agent",
		"metadata": map[string]any{
			"name":       "legacy.agent",
			"namespace":  ns,
			"finalizers": []any{controller.Finalizer},
		},
		"spec": map[string]any{
			"runtime": map[string]any{"image": admissionImage},
		},
	}}
	if err := k8s.Create(ctx, legacy); err != nil {
		t.Fatalf("store legacy.agent under the pre-A83 CRD: %v", err)
	}

	// Restore the current CRD with the name-shape rule.
	installCRD(current, false)

	// Assert: a CREATE of a dotted name is still refused under the restored CRD.
	newDotted := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "assayd.dev/v1alpha1",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "new.dotted", "namespace": ns},
		"spec":       map[string]any{"runtime": map[string]any{"image": admissionImage}},
	}}
	if err := k8s.Create(ctx, newDotted); err == nil {
		t.Error("a CREATE of a dotted name must be refused under the current CRD")
	} else if !strings.Contains(err.Error(), nameShapeRefusedMessage) {
		t.Errorf("the error must mention the name-shape rule: %v", err)
	}

	// Assert: the legacy Agent can have its finalizer removed.
	var got unstructured.Unstructured
	got.SetAPIVersion("assayd.dev/v1alpha1")
	got.SetKind("Agent")
	if err := k8s.Get(ctx, client.ObjectKey{Name: "legacy.agent", Namespace: ns}, &got); err != nil {
		t.Fatalf("get legacy.agent: %v", err)
	}
	got.SetFinalizers(nil)
	if err := k8s.Update(ctx, &got); err != nil {
		t.Fatalf("remove finalizer from legacy.agent: %v\n"+
			"An Agent stored before the name-shape rule cannot be finalized.", err)
	}

	// Assert: the legacy Agent can be deleted.
	if err := k8s.Delete(ctx, &got); err != nil {
		t.Fatalf("delete legacy.agent: %v", err)
	}
	eventually(t, "legacy.agent to be gone", func() bool {
		var check unstructured.Unstructured
		check.SetAPIVersion("assayd.dev/v1alpha1")
		check.SetKind("Agent")
		err := k8s.Get(ctx, client.ObjectKey{Name: "legacy.agent", Namespace: ns}, &check)
		return apierrors.IsNotFound(err)
	})
}
