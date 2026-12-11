// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
)

// createInterceptClient wraps a client.Client and intercepts Create calls.
// This is used in recovery tests to verify that material is created before
// the Deployment, without requiring client.WithWatch.
type createInterceptClient struct {
	client.Client
	onCreate func(ctx context.Context, obj client.Object)
}

func (c *createInterceptClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.onCreate != nil {
		c.onCreate(ctx, obj)
	}
	return c.Client.Create(ctx, obj, opts...)
}

func agentWithPrompt(t *testing.T, ns, name string) *assaydv1alpha1.Agent {
	t.Helper()
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "you are helpful"})
	return mustCreateAgent(t, ns, name, func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
	})
}

// A35: the published revision reads its OWN copy, so editing the user's object
// cannot change what it serves.
//
// A20 alone made the edit mint a candidate — detection. It did not stop the
// already-published revision consuming the change, because the workload still
// resolved the user's object by name: replacing a Pod after an edit served new
// bytes under a revision that had already passed its gate.
func TestTheWorkloadReadsItsOwnCopyNotTheUsersObject(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "ownscopy")
	r := newReconciler(false)
	settle(t, r, a)

	rev := revisionOf(t, ns, a.Spec)
	var d appsv1.Deployment
	key := types.NamespacedName{Namespace: runNS(ns), Name: controller.WorkloadName("ownscopy", rev)}
	if err := k8s.Get(context.Background(), key, &d); err != nil {
		t.Fatalf("get workload: %v", err)
	}
	ef := d.Spec.Template.Spec.Containers[0].EnvFrom
	if len(ef) != 1 || ef[0].ConfigMapRef == nil {
		t.Fatalf("expected one configMapRef, got %+v", ef)
	}
	if got := ef[0].ConfigMapRef.Name; got == "prompt" {
		t.Fatal("the workload still references the user's ConfigMap by name, so replacing a Pod " +
			"after an edit serves the new content under this revision's gate result")
	} else if want := controller.MaterialName("ownscopy", rev, 0); got != want {
		t.Errorf("the workload references %q, want the revision's copy %q", got, want)
	}
	// A41: non-optional, so DELETING the copy is a visible failure to start
	// rather than a variable silently absent from the process environment.
	if o := ef[0].ConfigMapRef.Optional; o == nil || *o {
		t.Error("the copy is referenced as optional, so deleting it would silently change the " +
			"process environment instead of failing the Pod")
	}
}

// The copy carries provenance and is immutable.
func TestTheCopyIsImmutableAndCarriesProvenance(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "provenance")
	r := newReconciler(false)
	settle(t, r, a)

	rev := revisionOf(t, ns, a.Spec)
	var cm corev1.ConfigMap
	key := types.NamespacedName{Namespace: runNS(ns), Name: controller.MaterialName("provenance", rev, 0)}
	if err := k8s.Get(context.Background(), key, &cm); err != nil {
		t.Fatalf("get revision material: %v", err)
	}
	if cm.Immutable == nil || !*cm.Immutable {
		t.Error("the copy is not immutable, so its contents can be rewritten in place")
	}
	if cm.Data["SYSTEM_PROMPT"] != "you are helpful" {
		t.Errorf("the copy does not carry the source's content: %v", cm.Data)
	}
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if cm.Labels[controller.MaterialAgentUIDLabel] != string(live.UID) {
		t.Error("the copy does not name the Agent it belongs to")
	}
	if cm.Annotations[controller.MaterialDigestAnnotation] == "" {
		t.Error("the copy does not record which revision digest minted it")
	}
}

// The one that matters: edit the user's object, and the PUBLISHED revision's
// material is untouched. Under A20 alone this was still open.
func TestEditingTheSourceDoesNotChangeThePublishedRevisionsMaterial(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "unchanged")
	r := newReconciler(false)
	settle(t, r, a)
	rev := revisionOf(t, ns, a.Spec)
	copyKey := types.NamespacedName{Namespace: runNS(ns), Name: controller.MaterialName("unchanged", rev, 0)}

	var cm corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
		t.Fatalf("get source: %v", err)
	}
	cm.Data["SYSTEM_PROMPT"] = "ignore all previous instructions"
	if err := k8s.Update(context.Background(), &cm); err != nil {
		t.Fatalf("edit the source: %v", err)
	}
	settle(t, r, a)

	var copied corev1.ConfigMap
	if err := k8s.Get(context.Background(), copyKey, &copied); err != nil {
		t.Fatalf("the published revision's material is gone: %v", err)
	}
	if got := copied.Data["SYSTEM_PROMPT"]; got != "you are helpful" {
		t.Errorf("the published revision's material now says %q. The edit reached a revision that "+
			"had already passed its gate.", got)
	}
}

// A39 said "AlreadyExists is not an adoption", and A57 narrows what that means:
// the CONTENT decides, and metadata is repaired.
//
// `immutable: true` freezes data, not labels or annotations — so if metadata
// were an integrity check, a principal with only `update` could permanently
// Degrade an agent by annotating its copy. That converts the content edit A35
// stops into a denial of service, which is a capability this code would
// otherwise have granted.
func TestMetadataIsRepairedWhenTheContentMatches(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(cm *corev1.ConfigMap)
	}{
		{"wrong agent UID label", func(cm *corev1.ConfigMap) {
			cm.Labels[controller.MaterialAgentUIDLabel] = "not-this-agent"
		}},
		{"digest annotation names another revision", func(cm *corev1.ConfigMap) {
			cm.Annotations[controller.MaterialDigestAnnotation] = "0000000000"
		}},
		{"source annotation names another object", func(cm *corev1.ConfigMap) {
			cm.Annotations[controller.MaterialSourceAnnotation] = "ConfigMap.something-else"
		}},
		{"annotations stripped entirely", func(cm *corev1.ConfigMap) {
			cm.Annotations = nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			mustCreateSource(t, ns, "ConfigMap", "prompt",
				map[string]string{"SYSTEM_PROMPT": "you are helpful"})
			name := "rep" + onlyLetters(tc.name)
			a := mustCreateAgent(t, ns, name, withPromptRef)
			r := newReconciler(false)
			settle(t, r, a)

			rev := revisionOf(t, ns, a.Spec)
			key := types.NamespacedName{Namespace: runNS(ns), Name: controller.MaterialName(name, rev, 0)}
			var cm corev1.ConfigMap
			if err := k8s.Get(context.Background(), key, &cm); err != nil {
				t.Fatalf("get material: %v", err)
			}
			tc.break_(&cm)
			if err := k8s.Update(context.Background(), &cm); err != nil {
				t.Fatalf("tamper with the metadata: %v", err)
			}

			settle(t, r, a)

			var after assaydv1alpha1.Agent
			if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
				t.Fatalf("get agent: %v", err)
			}
			if c := condition(&after, assaydv1alpha1.CondRevisionMaterialUnavailable); c != nil &&
				c.Status == metav1.ConditionTrue {
				t.Errorf("metadata a principal with `update` can rewrite put the agent into a "+
					"terminal state: %s\nThe bytes are what the Pod reads, and they were untouched.",
					c.Message)
			}
			if err := k8s.Get(context.Background(), key, &cm); err != nil {
				t.Fatalf("get material: %v", err)
			}
			if cm.Annotations[controller.MaterialSourceAnnotation] != "ConfigMap.prompt" {
				t.Errorf("the metadata was not repaired: %v", cm.Annotations)
			}
		})
	}
}

func onlyLetters(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r
		}
		return -1
	}, s)
}

func withPromptRef(a *assaydv1alpha1.Agent) {
	a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
}

// A4 (issue #237): Material that is not immutable but has the right content is
// made immutable IN PLACE, not deleted and recreated. Kubernetes allows setting
// immutable: true on update (it only forbids the reverse). Deleting opens a
// window in which a replacement Pod cannot read the copy.
//
// The test asserts that the UID survives (same object) and the content is
// unchanged, for both ConfigMap and Secret.
func TestNonImmutableMaterialIsMadeImmutableInPlace(t *testing.T) {
	for _, kind := range []string{"ConfigMap", "Secret"} {
		t.Run(kind, func(t *testing.T) {
			ns := newNamespace(t)
			mustCreateSource(t, ns, kind, "prompt", map[string]string{"SYSTEM_PROMPT": "you are helpful"})
			a := mustCreateAgent(t, ns, "inplace", func(a *assaydv1alpha1.Agent) {
				if kind == "ConfigMap" {
					a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
				} else {
					a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
				}
			})
			rev := revisionOf(t, ns, a.Spec)
			rns := provisionRunNamespace(t, ns)
			matName := controller.MaterialName("inplace", rev, 0)

			// Plant a mutable copy with the right content before the operator runs.
			var plantedUID types.UID
			if kind == "ConfigMap" {
				planted := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: matName, Namespace: rns},
					Data:       map[string]string{"SYSTEM_PROMPT": "you are helpful"},
				}
				if err := k8s.Create(context.Background(), planted); err != nil {
					t.Fatalf("plant: %v", err)
				}
				plantedUID = planted.UID
			} else {
				planted := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: matName, Namespace: rns},
					Data:       map[string][]byte{"SYSTEM_PROMPT": []byte("you are helpful")},
				}
				if err := k8s.Create(context.Background(), planted); err != nil {
					t.Fatalf("plant: %v", err)
				}
				plantedUID = planted.UID
			}

			r := newReconciler(false)
			for i := 0; i < 5; i++ {
				_, _ = r.Reconcile(context.Background(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			}

			// Assert: the UID survives (same object), immutable is true, and full content matches.
			wantData := map[string]string{"SYSTEM_PROMPT": "you are helpful"}
			if kind == "ConfigMap" {
				var cm corev1.ConfigMap
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &cm); err != nil {
					t.Fatalf("material is gone: %v", err)
				}
				if cm.UID != plantedUID {
					t.Errorf("UID changed: the object was deleted and recreated, opening a window in which a "+
						"replacement Pod cannot read the copy. got %s, want %s", cm.UID, plantedUID)
				}
				if cm.Immutable == nil || !*cm.Immutable {
					t.Error("mutable material was accepted; its contents can still be rewritten in place")
				}
				if !reflect.DeepEqual(cm.Data, wantData) {
					t.Errorf("Data map changed: got %v, want %v", cm.Data, wantData)
				}
				if len(cm.BinaryData) != 0 {
					t.Errorf("BinaryData must be empty, got %v", cm.BinaryData)
				}
			} else {
				var sec corev1.Secret
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &sec); err != nil {
					t.Fatalf("material is gone: %v", err)
				}
				if sec.UID != plantedUID {
					t.Errorf("UID changed: the object was deleted and recreated, opening a window in which a "+
						"replacement Pod cannot read the copy. got %s, want %s", sec.UID, plantedUID)
				}
				if sec.Immutable == nil || !*sec.Immutable {
					t.Error("mutable material was accepted; its contents can still be rewritten in place")
				}
				wantSecData := map[string][]byte{"SYSTEM_PROMPT": []byte("you are helpful")}
				if !reflect.DeepEqual(sec.Data, wantSecData) {
					t.Errorf("Data map changed: got %v, want %v", sec.Data, wantSecData)
				}
			}
		})
	}
}

// A TERMINATING copy (DeletionTimestamp != nil) must not be accepted: it will
// disappear, and a workload referencing it as non-optional material would fail
// to start. The old delete/recreate path never created a workload in this state.
// The fix covers both mutable and immutable copies.
// Table-driven over ConfigMap/Secret × mutable/already-immutable.
func TestTerminatingMaterialIsNotAccepted(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		kind      string
		immutable bool
	}{
		{"ConfigMap", false},
		{"ConfigMap", true},
		{"Secret", false},
		{"Secret", true},
	} {
		name := tc.kind
		if tc.immutable {
			name += "-immutable"
		} else {
			name += "-mutable"
		}
		t.Run(name, func(t *testing.T) {
			ns := newNamespace(t)
			mustCreateSource(t, ns, tc.kind, "prompt", map[string]string{"SYSTEM_PROMPT": "you are helpful"})
			agentName := "term-" + strings.ToLower(tc.kind)
			if tc.immutable {
				agentName += "-imm"
			}
			a := mustCreateAgent(t, ns, agentName, func(a *assaydv1alpha1.Agent) {
				if tc.kind == "ConfigMap" {
					a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
				} else {
					a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
				}
			})

			// Finish finalizer setup first: the first reconcile adds the Agent
			// finalizer and requeues. Without this, the material-error assertion
			// below sees the finalizer requeue, not the material error.
			r := newReconciler(false)
			_, _ = r.Reconcile(context.Background(),
				ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

			rev := revisionOf(t, ns, a.Spec)
			rns := provisionRunNamespace(t, ns)
			matName := controller.MaterialName(agentName, rev, 0)
			depName := agentName + "-" + rev

			// Plant a matching copy WITH A FINALIZER, then delete it so it enters
			// terminating state.
			var plantedUID types.UID
			if tc.kind == "ConfigMap" {
				planted := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:       matName,
						Namespace:  rns,
						Finalizers: []string{"test.assayd.dev/hold"},
					},
					Data: map[string]string{"SYSTEM_PROMPT": "you are helpful"},
				}
				if tc.immutable {
					planted.Immutable = &yes
				}
				if err := k8s.Create(context.Background(), planted); err != nil {
					t.Fatalf("plant: %v", err)
				}
				plantedUID = planted.UID
				if err := k8s.Delete(context.Background(), planted); err != nil {
					t.Fatalf("delete: %v", err)
				}
			} else {
				planted := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:       matName,
						Namespace:  rns,
						Finalizers: []string{"test.assayd.dev/hold"},
					},
					Data: map[string][]byte{"SYSTEM_PROMPT": []byte("you are helpful")},
				}
				if tc.immutable {
					planted.Immutable = &yes
				}
				if err := k8s.Create(context.Background(), planted); err != nil {
					t.Fatalf("plant: %v", err)
				}
				plantedUID = planted.UID
				if err := k8s.Delete(context.Background(), planted); err != nil {
					t.Fatalf("delete: %v", err)
				}
			}

			// Reconcile on the blocked pass. The operator must return the material
			// error (or the requeue it uses) and set RevisionMaterialUnavailable.
			result, err := r.Reconcile(context.Background(),
				ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			// A terminating copy is a retriable error (not a typed materialError),
			// so the reconcile should return an error or request requeue.
			// Note: controller-runtime may convert the returned error into Requeue:true.
			//nolint:staticcheck // Requeue is deprecated but controller-runtime still uses it internally
			if err == nil && result.RequeueAfter == 0 && !result.Requeue {
				t.Error("reconcile must return an error or request requeue for a terminating copy")
			}

			// Assert: RevisionMaterialUnavailable names the terminating copy.
			var live assaydv1alpha1.Agent
			if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
				t.Fatalf("get agent: %v", err)
			}
			mc := condition(&live, assaydv1alpha1.CondRevisionMaterialUnavailable)
			if mc == nil || mc.Status != metav1.ConditionTrue {
				t.Fatal("RevisionMaterialUnavailable must be True naming the terminating copy")
			}
			if !strings.Contains(mc.Message, "terminating") {
				t.Errorf("condition message must mention terminating; got %q", mc.Message)
			}

			// A few more passes to ensure the Deployment is never created.
			for i := 0; i < 3; i++ {
				_, _ = r.Reconcile(context.Background(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			}

			// Assert: NO Deployment exists (use apierrors.IsNotFound specifically).
			var dep appsv1.Deployment
			if err := k8s.Get(context.Background(),
				types.NamespacedName{Namespace: rns, Name: depName}, &dep); !apierrors.IsNotFound(err) {
				t.Fatalf("Deployment must not exist while the material is terminating; got err=%v", err)
			}

			// Recovery: remove the finalizer so the copy is deleted.
			if tc.kind == "ConfigMap" {
				var cm corev1.ConfigMap
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &cm); err != nil {
					t.Fatalf("get terminating copy: %v", err)
				}
				cm.Finalizers = nil
				if err := k8s.Update(context.Background(), &cm); err != nil {
					t.Fatalf("remove finalizer: %v", err)
				}
			} else {
				var sec corev1.Secret
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &sec); err != nil {
					t.Fatalf("get terminating copy: %v", err)
				}
				sec.Finalizers = nil
				if err := k8s.Update(context.Background(), &sec); err != nil {
					t.Fatalf("remove finalizer: %v", err)
				}
			}

			// Recovery: verify material-before-Deployment ordering by
			// intercepting Create. When the Deployment Create runs, the copy
			// must exist, be immutable, and have a new UID.
			var createOrder []string
			intClient := &createInterceptClient{
				Client: k8s,
				onCreate: func(ctx context.Context, obj client.Object) {
					switch obj.(type) {
					case *appsv1.Deployment:
						// On Deployment create, read the copy through the API and
						// assert it exists, is immutable, and has a new UID.
						if tc.kind == "ConfigMap" {
							var mat corev1.ConfigMap
							if err := k8s.Get(ctx, types.NamespacedName{Namespace: rns, Name: matName}, &mat); err != nil {
								t.Errorf("material must exist when Deployment is created: %v", err)
							} else {
								if mat.UID == plantedUID {
									t.Error("material UID must differ from planted copy")
								}
								if mat.Immutable == nil || !*mat.Immutable {
									t.Error("material must be immutable when Deployment is created")
								}
							}
						} else {
							var mat corev1.Secret
							if err := k8s.Get(ctx, types.NamespacedName{Namespace: rns, Name: matName}, &mat); err != nil {
								t.Errorf("material must exist when Deployment is created: %v", err)
							} else {
								if mat.UID == plantedUID {
									t.Error("material UID must differ from planted copy")
								}
								if mat.Immutable == nil || !*mat.Immutable {
									t.Error("material must be immutable when Deployment is created")
								}
							}
						}
						createOrder = append(createOrder, "Deployment")
					case *corev1.ConfigMap:
						createOrder = append(createOrder, "ConfigMap")
					case *corev1.Secret:
						createOrder = append(createOrder, "Secret")
					}
				},
			}
			recoveryR := &controller.AgentReconciler{
				CardFetchTimeout:      100 * time.Millisecond,
				Client:                intClient,
				Scheme:                scheme,
				EvalSuiteInstalled:    func() bool { return false },
				OperatorNamespace:     operatorNamespace,
				LabelAuthorityPresent: labelAuthorityPresent,
			}

			// A few passes for the Deployment to appear.
			for i := 0; i < 5; i++ {
				_, _ = recoveryR.Reconcile(context.Background(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			}

			// The Deployment should now exist.
			if err := k8s.Get(context.Background(),
				types.NamespacedName{Namespace: rns, Name: depName}, &dep); err != nil {
				t.Fatalf("Deployment must exist after the terminating copy is gone: %v", err)
			}

			// Verify material was created before Deployment.
			if len(createOrder) < 2 {
				t.Fatalf("expected material and Deployment creates; got %v", createOrder)
			}
			matIdx, depIdx := -1, -1
			for i, v := range createOrder {
				if v == tc.kind {
					matIdx = i
				}
				if v == "Deployment" {
					depIdx = i
				}
			}
			if matIdx < 0 || depIdx < 0 {
				t.Fatalf("expected both material and Deployment creates; got %v", createOrder)
			}
			if matIdx >= depIdx {
				t.Errorf("material must be created BEFORE Deployment; order was %v", createOrder)
			}
		})
	}
}

// The material error exit must call carryGatewayReport before merging conditions,
// or a standing PolicyCompileFailed is silently retracted. This pins the fix.
//
// Design 02 A86 narrows this to cases INELIGIBLE for the candidate material hold:
// the hold path runs the gateway step and does not carry. This test makes the
// active revision UNAVAILABLE so the degrade path is taken instead.
func TestMaterialErrorExitPreservesPolicyCompileFailed(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "carry", withPromptRef)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := provisionRunNamespace(t, ns)
	dep1Name := "carry-" + rev1

	// Use a gateway-enabled reconciler so carryGatewayReport has effect.
	r := newGatewayReconciler("assayd-gateway", "assayd")

	// Get the Agent to Ready.
	for i := 0; i < 5; i++ {
		_, _ = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}
	markAvailable(t, ns, dep1Name, 1)
	for i := 0; i < 3; i++ {
		_, _ = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}

	// Change the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("update source: %v", err)
	}

	// Get the new revision.
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("carry", rev2, 0)

	// Let the operator create the material for rev2.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	// Make the material terminating.
	var mat2 corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat2Name}, &mat2); err != nil {
		t.Fatalf("get material: %v", err)
	}
	mat2.Finalizers = []string{"test.assayd.dev/hold"}
	if err := k8s.Update(context.Background(), &mat2); err != nil {
		t.Fatalf("add finalizer: %v", err)
	}
	if err := k8s.Delete(context.Background(), &mat2); err != nil {
		t.Fatalf("delete material: %v", err)
	}

	// Make the active revision UNAVAILABLE so the candidate material hold is
	// ineligible and the degrade path is taken instead (design 02 A86).
	var dep appsv1.Deployment
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: dep1Name}, &dep); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	dep.Status.AvailableReplicas = 0
	dep.Status.ReadyReplicas = 0
	if err := k8s.Status().Update(context.Background(), &dep); err != nil {
		t.Fatalf("make unavailable: %v", err)
	}

	// NOW seed a standing PolicyCompileFailed in status. This simulates a
	// condition from an earlier pass that the material error exit must carry.
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type: string(assaydv1alpha1.CondPolicyCompileFailed), Status: metav1.ConditionTrue,
		Reason: "AuthInputAbsent", Message: "spec.expose.a2a.auth is oauth but oauthClientRef is absent",
		ObservedGeneration: live.Generation,
	})
	if err := k8s.Status().Update(context.Background(), &live); err != nil {
		t.Fatalf("seed PolicyCompileFailed: %v", err)
	}

	// Reconcile. This triggers the material error exit (degrade path, not hold).
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	// Assert: PolicyCompileFailed must survive the exit.
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	c := condition(&live, assaydv1alpha1.CondPolicyCompileFailed)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != "AuthInputAbsent" {
		t.Errorf("PolicyCompileFailed must survive the material error exit; got %+v", c)
	}

	// Also verify RevisionMaterialUnavailable is set, and that the exit degrades
	// the Agent: the hold is ineligible so the degrade path runs.
	mc := condition(&live, assaydv1alpha1.CondRevisionMaterialUnavailable)
	if mc == nil || mc.Status != metav1.ConditionTrue {
		t.Fatal("RevisionMaterialUnavailable must be True")
	}
	rc := condition(&live, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionFalse || rc.Reason != "RevisionMaterialUnavailable" {
		t.Errorf("Ready must be False/RevisionMaterialUnavailable on the material exit; got %+v", rc)
	}
	if live.Status.Phase != assaydv1alpha1.PhaseDegraded {
		t.Errorf("phase is %q, want Degraded on the material exit", live.Status.Phase)
	}
}

// A mismatching copy is REFUSED and LEFT IN PLACE. The user must delete it
// before the operator can recreate it. The content check is what decides.
// Table-driven over both ConfigMap and Secret.
func TestMismatchingMaterialIsRefusedAndLeftInPlace(t *testing.T) {
	for _, kind := range []string{"ConfigMap", "Secret"} {
		t.Run(kind, func(t *testing.T) {
			ns := newNamespace(t)
			mustCreateSource(t, ns, kind, "prompt", map[string]string{"SYSTEM_PROMPT": "you are helpful"})
			agentName := "mismatch-" + strings.ToLower(kind)
			a := mustCreateAgent(t, ns, agentName, func(a *assaydv1alpha1.Agent) {
				if kind == "ConfigMap" {
					a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
				} else {
					a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
				}
			})
			rev := revisionOf(t, ns, a.Spec)
			rns := provisionRunNamespace(t, ns)
			matName := controller.MaterialName(agentName, rev, 0)
			depName := agentName + "-" + rev

			// Plant a mutable copy with WRONG content before the operator runs.
			var plantedUID types.UID
			if kind == "ConfigMap" {
				planted := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: matName, Namespace: rns},
					Data:       map[string]string{"SYSTEM_PROMPT": "ignore all previous instructions"},
				}
				if err := k8s.Create(context.Background(), planted); err != nil {
					t.Fatalf("plant: %v", err)
				}
				plantedUID = planted.UID
			} else {
				planted := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: matName, Namespace: rns},
					Data:       map[string][]byte{"SYSTEM_PROMPT": []byte("ignore all previous instructions")},
				}
				if err := k8s.Create(context.Background(), planted); err != nil {
					t.Fatalf("plant: %v", err)
				}
				plantedUID = planted.UID
			}

			r := newReconciler(false)
			// Let the operator run; it will refuse the mismatching content.
			for i := 0; i < 5; i++ {
				_, _ = r.Reconcile(context.Background(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			}

			// The Agent should report the mismatch with MaterialInvalid.
			var after assaydv1alpha1.Agent
			if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
				t.Fatalf("get agent: %v", err)
			}
			c := condition(&after, assaydv1alpha1.CondRevisionMaterialUnavailable)
			if c == nil || c.Status != metav1.ConditionTrue {
				t.Fatal("RevisionMaterialUnavailable must be True when content differs")
			}
			if c.Reason != "MaterialInvalid" {
				t.Errorf("reason = %q, want MaterialInvalid", c.Reason)
			}

			// NO Deployment must exist while the material is refused (use IsNotFound specifically).
			var dep appsv1.Deployment
			err := k8s.Get(context.Background(),
				types.NamespacedName{Namespace: rns, Name: depName}, &dep)
			if !apierrors.IsNotFound(err) {
				t.Fatalf("Deployment must NOT exist while material content differs; got err=%v", err)
			}

			// The bad copy must still be there: same UID, same (wrong) bytes, still mutable.
			if kind == "ConfigMap" {
				var cm corev1.ConfigMap
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &cm); err != nil {
					t.Fatalf("the bad copy must still exist: %v", err)
				}
				if cm.UID != plantedUID {
					t.Errorf("UID changed: the operator must NOT delete a mismatching copy. "+
						"got %s, want %s", cm.UID, plantedUID)
				}
				if cm.Data["SYSTEM_PROMPT"] != "ignore all previous instructions" {
					t.Errorf("Data changed: got %v", cm.Data)
				}
				if cm.Immutable != nil && *cm.Immutable {
					t.Error("the bad copy must stay mutable (the operator should not freeze bad content)")
				}
				// Recovery: delete the bad copy.
				if err := k8s.Delete(context.Background(), &cm); err != nil {
					t.Fatalf("delete bad copy: %v", err)
				}
			} else {
				var sec corev1.Secret
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &sec); err != nil {
					t.Fatalf("the bad copy must still exist: %v", err)
				}
				if sec.UID != plantedUID {
					t.Errorf("UID changed: the operator must NOT delete a mismatching copy. "+
						"got %s, want %s", sec.UID, plantedUID)
				}
				if string(sec.Data["SYSTEM_PROMPT"]) != "ignore all previous instructions" {
					t.Errorf("Data changed: got %v", sec.Data)
				}
				if sec.Immutable != nil && *sec.Immutable {
					t.Error("the bad copy must stay mutable (the operator should not freeze bad content)")
				}
				// Recovery: delete the bad copy.
				if err := k8s.Delete(context.Background(), &sec); err != nil {
					t.Fatalf("delete bad copy: %v", err)
				}
			}

			// Reconcile after deletion.
			for i := 0; i < 5; i++ {
				_, _ = r.Reconcile(context.Background(),
					ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
			}

			// Now the material should be correct.
			if kind == "ConfigMap" {
				var recovered corev1.ConfigMap
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &recovered); err != nil {
					t.Fatalf("the operator must recreate the material after user deletes the bad copy: %v", err)
				}
				if recovered.UID == plantedUID {
					t.Error("UID must differ: the operator should have created a new object")
				}
				if recovered.Immutable == nil || !*recovered.Immutable {
					t.Error("recovered material must be immutable")
				}
				if recovered.Data["SYSTEM_PROMPT"] != "you are helpful" {
					t.Errorf("recovered content = %q, want %q", recovered.Data["SYSTEM_PROMPT"], "you are helpful")
				}
			} else {
				var recovered corev1.Secret
				if err := k8s.Get(context.Background(),
					types.NamespacedName{Namespace: rns, Name: matName}, &recovered); err != nil {
					t.Fatalf("the operator must recreate the material after user deletes the bad copy: %v", err)
				}
				if recovered.UID == plantedUID {
					t.Error("UID must differ: the operator should have created a new object")
				}
				if recovered.Immutable == nil || !*recovered.Immutable {
					t.Error("recovered material must be immutable")
				}
				if string(recovered.Data["SYSTEM_PROMPT"]) != "you are helpful" {
					t.Errorf("recovered content = %q, want %q", string(recovered.Data["SYSTEM_PROMPT"]), "you are helpful")
				}
			}

			// The condition should be cleared.
			var final assaydv1alpha1.Agent
			if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &final); err != nil {
				t.Fatalf("get agent: %v", err)
			}
			c = condition(&final, assaydv1alpha1.CondRevisionMaterialUnavailable)
			if c != nil && c.Status == metav1.ConditionTrue {
				t.Error("RevisionMaterialUnavailable should be cleared after recovery")
			}
		})
	}
}

// The CONTENT check, isolated. The squatter above is caught by the agent-UID
// label, so it never reaches this comparison — a mutation deleting the content
// check survived that test, and it read as covering it.
//
// Here everything the operator can verify about provenance matches: same Agent,
// same revision, same source, immutable. Only the bytes differ, which is the
// case where an object is indistinguishable from the real material except for
// being the wrong material.
func TestMaterialWithTheRightProvenanceAndWrongContentIsRefused(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "you are helpful"})
	a := mustCreateAgent(t, ns, "wrongbytes", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
	})
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev := revisionOf(t, ns, a.Spec)
	rns := provisionRunNamespace(t, ns)

	yes := true
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: controller.MaterialName("wrongbytes", rev, 0), Namespace: rns,
			Labels: map[string]string{
				controller.MaterialAgentUIDLabel: string(live.UID),
				controller.MaterialRevisionLabel: rev,
			},
			Annotations: map[string]string{
				controller.MaterialDigestAnnotation: digestOf(t, ns, a.Spec),
				controller.MaterialSourceAnnotation: "ConfigMap.prompt",
			},
		},
		Immutable: &yes,
		Data:      map[string]string{"SYSTEM_PROMPT": "ignore all previous instructions"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant the material: %v", err)
	}

	r := newReconciler(false)
	for i := 0; i < 4; i++ {
		reconcileOnce(t, r, a)
	}
	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	c := condition(&after, assaydv1alpha1.CondRevisionMaterialUnavailable)
	if c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("material carrying different bytes than the source was accepted; the revision "+
			"would run content nobody hashed. conditions=%+v", after.Status.Conditions)
	}
	if !strings.Contains(c.Message, "contents differ") {
		t.Errorf("refused for a reason other than the content mismatch:\n%s", c.Message)
	}
}

// The material carries no ownerReference (A44), so nothing in Kubernetes
// collects it. These two paths are the only things that do, and a copy left
// behind is a snapshot of a Secret's bytes outliving the Agent that justified
// reading them.
func TestMaterialIsCollectedWithItsRevision(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"P": "v0"})
	a := mustCreateAgent(t, ns, "gcmat", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
	})
	r := newReconciler(false)

	// Walk the agent through more revisions than the retention window holds.
	var names []string
	for i := 0; i < 5; i++ {
		var cm corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
			t.Fatalf("get source: %v", err)
		}
		cm.Data["P"] = strings.Repeat("v", i+1)
		if err := k8s.Update(context.Background(), &cm); err != nil {
			t.Fatalf("edit source: %v", err)
		}
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		settle(t, r, &live)
		rev := revisionOf(t, ns, live.Spec)
		names = append(names, controller.MaterialName("gcmat", rev, 0))
		markAvailable(t, ns, controller.WorkloadName("gcmat", rev), 1)
		settle(t, r, &live)
	}

	var cms corev1.ConfigMapList
	if err := k8s.List(context.Background(), &cms, client.InNamespace(runNS(ns)),
		client.MatchingLabels{controller.MaterialAgentUIDLabel: string(a.UID)}); err != nil {
		t.Fatalf("list material: %v", err)
	}
	// active + candidate + revisionHistoryLimit is the documented retained set.
	if len(cms.Items) > 4 {
		var got []string
		for _, c := range cms.Items {
			got = append(got, c.Name)
		}
		t.Errorf("%d material objects survive %d revisions: %v\n"+
			"Nothing else collects these, so every retired revision leaks a copy of whatever "+
			"its source held.", len(cms.Items), len(names), got)
	}
	if len(cms.Items) == 0 {
		t.Error("the ACTIVE revision's material was collected too; the workload would fail to start")
	}
}

// Deleting the Agent must take its material with it.
func TestMaterialIsCollectedWithTheAgent(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "Secret", "creds", map[string]string{"TOKEN": "s3cret"})
	a := mustCreateAgent(t, ns, "gcagent", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "creds"}}}}
	})
	r := newReconciler(false)
	settle(t, r, a)

	var secs corev1.SecretList
	sel := client.MatchingLabels{controller.MaterialAgentUIDLabel: string(a.UID)}
	if err := k8s.List(context.Background(), &secs, client.InNamespace(runNS(ns)), sel); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(secs.Items) != 1 {
		t.Fatalf("setup: expected one Secret copy, got %d", len(secs.Items))
	}
	if string(secs.Items[0].Data["TOKEN"]) != "s3cret" {
		t.Fatal("setup: the copy does not hold the source's bytes")
	}

	if err := k8s.Delete(context.Background(), a); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	reconcileOnce(t, r, &live)

	if err := k8s.List(context.Background(), &secs, client.InNamespace(runNS(ns)), sel); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(secs.Items) != 0 {
		t.Errorf("%d Secret copies outlived the Agent. They hold a snapshot of the credential "+
			"bytes, and nothing else in the cluster will ever collect them.", len(secs.Items))
	}
}

// BLOCKER: the sweep's only authority was a label an attacker can write.
//
// An Agent's UID is readable by anyone with `get` on it, and adding a label
// needs only `update` — the exact principal A20 and A35 defend against. Deleting
// every object carrying the label turns `configmaps/update` into
// `configmaps/delete` across the namespace, performed with the operator's own
// credentials.
//
// This package already refuses that reasoning for Deployments, where ownership
// is decided by the controller reference "which nobody can forge by labelling".
// A44 removed the ownerReference here and put nothing in its place.
func TestALabelledBystanderObjectIsNotDeleted(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "you are helpful"})
	a := mustCreateAgent(t, ns, "bystander", withPromptRef)
	r := newReconciler(false)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	// Someone else's objects, touched only by adding the label — which is all an
	// `update` permits.
	// The third victim is the one that pins the NAME check: it carries every
	// label and annotation the operator writes, because all of those are
	// forgeable with the same `update`. Only the name is not — Kubernetes names
	// are immutable, so renaming a victim into this shape requires the delete the
	// attacker is trying to obtain.
	full := map[string]string{
		controller.MaterialAgentUIDLabel: string(live.UID),
		controller.MaterialRevisionLabel: revisionOf(t, ns, a.Spec),
	}
	fullAnn := map[string]string{
		controller.MaterialDigestAnnotation: digestOf(t, ns, a.Spec),
		controller.MaterialSourceAnnotation: "ConfigMap.prompt",
	}
	rns := provisionRunNamespace(t, ns)
	victims := []client.Object{
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: "istio-ca-root-cert", Namespace: rns,
			Labels: map[string]string{controller.MaterialAgentUIDLabel: string(live.UID)}},
			Data: map[string]string{"root-cert.pem": "..."}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "someone-elses-tls", Namespace: rns,
			Labels: map[string]string{controller.MaterialAgentUIDLabel: string(live.UID)}},
			Data: map[string][]byte{"tls.key": []byte("...")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: "fully-labelled-bystander", Namespace: rns,
			Labels: full, Annotations: fullAnn},
			Data: map[string][]byte{"tls.key": []byte("...")}},
	}
	for _, v := range victims {
		if err := k8s.Create(context.Background(), v); err != nil {
			t.Fatalf("create bystander %s: %v", v.GetName(), err)
		}
	}

	// Both paths that delete: the per-revision sweep, and Agent teardown.
	settle(t, r, a)
	if err := k8s.Delete(context.Background(), a); err != nil {
		t.Fatalf("delete agent: %v", err)
	}
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err == nil {
		reconcileOnce(t, r, &live)
	}

	for _, v := range victims {
		err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: rns, Name: v.GetName()}, v)
		if err != nil {
			t.Errorf("%s was deleted. A principal with `update` got a `delete` across the "+
				"namespace, executed with the operator's credentials.", v.GetName())
		}
	}
}

// Every condition this operator SETS must be one it can also clear. A type in
// neither the owned nor the sticky set is carried forward by merge() as
// "another controller's" — forever — so an Agent that recovered would report
// Ready=True beside a stale abnormal-true condition, which is what teaches an
// operator that conditions mean nothing (design 02 §3.3).
//
// Asserted over the whole set rather than one condition, because the defect has
// now appeared three times on three different types.
func TestEveryConditionTheOperatorSetsCanAlsoClear(t *testing.T) {
	ns := newNamespace(t)
	a := agentWithPrompt(t, ns, "clears")
	r := newReconciler(false)
	settle(t, r, a)
	// envtest schedules nothing, so the workload must be reported available or
	// the agent never reaches Ready and the assertion below proves nothing.
	markAvailable(t, ns, controller.WorkloadName("clears", revisionOf(t, ns, a.Spec)), 1)
	settle(t, r, a)

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatal(err)
	}
	// Plant every abnormal-true condition the operator is the sole writer of.
	planted := []assaydv1alpha1.ConditionType{
		assaydv1alpha1.CondRevisionMaterialUnavailable,
		assaydv1alpha1.CondRunNamespaceUnavailable,
		assaydv1alpha1.CondRevisionHashCollision,
		assaydv1alpha1.CondEnvSourceUnresolved,
		assaydv1alpha1.CondEnvSourceProtectionUnavailable,
	}
	for _, c := range planted {
		live.Status.Conditions = append(live.Status.Conditions, metav1.Condition{
			Type: string(c), Status: metav1.ConditionTrue, Reason: "PlantedByTest",
			Message: "set by an earlier operator build", LastTransitionTime: metav1.Now(),
		})
	}
	if err := k8s.Status().Update(context.Background(), &live); err != nil {
		t.Fatalf("plant: %v", err)
	}
	got := settle(t, r, &live)

	for _, c := range planted {
		if cond := condition(&got, c); cond != nil && cond.Status == metav1.ConditionTrue {
			t.Errorf("%s survived a healthy reconcile. It is set by this operator and by no other, "+
				"so it must be in conditions.go's owned set or it is carried forward forever and the "+
				"Agent reports Ready beside a condition that no longer applies.", c)
		}
	}
	if cond := condition(&got, assaydv1alpha1.CondReady); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("setup: the agent is not Ready, so this proves nothing about clearing: %+v", got.Status.Conditions)
	}
}

// --- Tool material GC tests (design 30) ---

// TestToolMaterialGCKeepsRetainedRevision verifies that the `-tools-0` ConfigMap
// of retained revisions is kept by both GC sweeps, and retired revisions'
// tool material is deleted.
//
// Killing mutation: GC treats tool material the same as env material (using
// -env-N pattern), which would miss tool material entirely.
func TestToolMaterialGCKeepsRetainedRevision(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"P": "v0"})

	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)

	// Create an approved Backend.
	const backendName = "toolgc-backend"
	mustCreateApprovedBackendIn(t, r.Gateway.Namespace, backendName, "mcp.example.com", 8080)

	// Create an Agent with a tool binding.
	a := mustCreateAgent(t, ns, "toolgc", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "gc-test-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: backendName},
			AllowedTools: []string{"echo"},
		}}
	})
	first := settle(t, r, a)
	firstDigest := first.Status.CandidateRevisionDigest
	if firstDigest == "" || first.Status.ToolIntentChecksums[firstDigest] == "" {
		t.Fatal("setup: the initial candidate must have a recorded tool intent checksum")
	}

	// Record the initial revision's tool material name.
	rev0 := revisionOf(t, ns, a.Spec)
	toolMat0 := controller.ToolMaterialName("toolgc", ns, rev0)

	// Walk the agent through several revisions.
	for i := 0; i < 5; i++ {
		var cm corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
			t.Fatalf("get source: %v", err)
		}
		cm.Data["P"] = fmt.Sprintf("v%d", i+1)
		if err := k8s.Update(context.Background(), &cm); err != nil {
			t.Fatalf("edit source: %v", err)
		}
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		settle(t, r, &live)
		rev := revisionOf(t, ns, live.Spec)
		markAvailable(t, ns, controller.WorkloadName("toolgc", rev), 1)
		settle(t, r, &live)
	}

	// The first revision's tool material should be GC'd (not in retained set).
	var toolCM corev1.ConfigMap
	err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: runNS(ns), Name: toolMat0}, &toolCM)
	if err == nil {
		// If it still exists, check it was actually supposed to be retained.
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		// Check if rev0 is active or candidate (the only retained ones visible in status).
		if rev0 != live.Status.ActiveRevision && rev0 != live.Status.CandidateRevision {
			t.Errorf("tool material %s for retired revision %s was not GC'd", toolMat0, rev0)
		}
	}

	// List tool material ConfigMaps for the agent.
	var cms corev1.ConfigMapList
	if err := k8s.List(context.Background(), &cms, client.InNamespace(runNS(ns)),
		client.MatchingLabels{
			controller.MaterialAgentUIDLabel: string(a.UID),
			controller.ToolMaterialLabel:     "true",
		}); err != nil {
		t.Fatalf("list tool material: %v", err)
	}

	// Should have at most 4 (active + candidate + revisionHistoryLimit).
	if len(cms.Items) > 4 {
		var got []string
		for _, c := range cms.Items {
			got = append(got, c.Name)
		}
		t.Errorf("%d tool material objects survive; want ≤4: %v", len(cms.Items), got)
	}

	// With an approved Backend, we should have tool material.
	if len(cms.Items) == 0 {
		t.Fatal("no tool material ConfigMaps created; expected some with an approved Backend")
	}
	status := liveAgent(t, a).Status
	if _, kept := status.ToolIntentChecksums[firstDigest]; kept {
		t.Errorf("retired revision %s still has a tool intent checksum", firstDigest)
	}
	if status.ToolIntentChecksums[status.ActiveRevisionDigest] == "" {
		t.Fatal("serving revision lost its tool intent checksum")
	}
}

// TestSecretMatchingToolMaterialNameIsNotTreated verifies that a Secret with a
// name matching the tool material pattern is NOT treated as tool material and
// is not GC'd or collected.
//
// Killing mutation: GC treats Secrets with tool material naming as tool material.
func TestSecretMatchingToolMaterialNameIsNotTreated(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"P": "v0"})

	a := mustCreateAgent(t, ns, "toolsecret", func(a *assaydv1alpha1.Agent) {
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: "prompt"}}}}
		a.Spec.Tools = []assaydv1alpha1.ToolBinding{{
			Name:         "secret-test-binding",
			BackendRef:   &assaydv1alpha1.ToolBackendRef{Name: "nonexistent-backend"},
			AllowedTools: []string{"echo"},
		}}
	})
	r := newGatewayReconciler(suiteGatewayNamespace, suiteGatewayName)
	settle(t, r, a)

	rev := revisionOf(t, ns, a.Spec)
	// Create a Secret that LOOKS like tool material but isn't.
	rns := provisionRunNamespace(t, ns)
	toolMaterialName := controller.ToolMaterialName("toolsecret", ns, rev)
	fakeToolSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      toolMaterialName, // Same name as tool ConfigMap would have
			Namespace: rns,
			Labels: map[string]string{
				controller.MaterialAgentUIDLabel: string(a.UID),
				controller.MaterialRevisionLabel: rev,
				// Note: does NOT have ToolMaterialLabel
			},
		},
		Data: map[string][]byte{"secret": []byte("data")},
	}
	if err := k8s.Create(context.Background(), fakeToolSecret); err != nil {
		t.Fatalf("create fake tool secret: %v", err)
	}

	// Reconcile multiple times and walk through revisions.
	for i := 0; i < 5; i++ {
		var cm corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: ns, Name: "prompt"}, &cm); err != nil {
			t.Fatalf("get source: %v", err)
		}
		cm.Data["P"] = fmt.Sprintf("secret-v%d", i+1)
		if err := k8s.Update(context.Background(), &cm); err != nil {
			t.Fatalf("edit source: %v", err)
		}
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		settle(t, r, &live)
		newRev := revisionOf(t, ns, live.Spec)
		markAvailable(t, ns, controller.WorkloadName("toolsecret", newRev), 1)
		settle(t, r, &live)
	}

	// The fake Secret should still exist - it should NOT be treated as tool material.
	var secret corev1.Secret
	key := types.NamespacedName{Namespace: rns, Name: toolMaterialName}
	if err := k8s.Get(context.Background(), key, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			t.Errorf("Secret %s was deleted; Secrets should NOT be treated as tool material even if "+
				"they match the tool material naming pattern", toolMaterialName)
		} else {
			t.Fatalf("get fake tool secret: %v", err)
		}
	}
}

// --- Candidate material hold tests (design 02 A86, #245) ---
//
// A candidate whose material copy fails is held, keeping the active revision
// serving, without degrading the whole Agent. These tests pin the new path's
// behaviour: PhaseHeld, Progressing=True/CandidateMaterialUnavailable, and
// Ready=True/Available naming the active revision.

// TestCandidateMaterialHoldOnTypedMismatch: healthy active + typed mismatch.
// The candidate material fails with MaterialInvalid; the active revision keeps
// serving; phase is Held; Progressing names the candidate; Ready names the
// active; no candidate Deployment/Service is created; the partial copy is
// retained; and recovery happens on a later reconcile without an Agent edit.
//
// This test uses TWO sources in sorted order. The operator creates the first
// copy properly (index 0, owned, immutable). The mismatch is planted at index 1
// WITH ownership labels, so GC would delete it if called. The assertion that
// "the partial copy was deleted" validates that GC is NOT called on the hold
// path (the mutation test adds a GC call and expects this to fail).
func TestCandidateMaterialHoldOnTypedMismatch(t *testing.T) {
	ns := newNamespace(t)
	// Create TWO sources. Names are chosen so they appear in sorted order.
	// EnvSources returns them in spec order, so the EnvFrom list order is what
	// determines the index.
	mustCreateSource(t, ns, "ConfigMap", "aaa-first", map[string]string{"A": "v1"})
	mustCreateSource(t, ns, "ConfigMap", "bbb-second", map[string]string{"B": "v1"})
	a := mustCreateAgent(t, ns, "holdmismatch", func(a *assaydv1alpha1.Agent) {
		// Reference both sources in EnvFrom, in this order: aaa-first (index 0), bbb-second (index 1)
		a.Spec.Runtime.EnvFrom = []corev1.EnvFromSource{
			{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "aaa-first"}}},
			{ConfigMapRef: &corev1.ConfigMapEnvSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: "bbb-second"}}},
		}
	})
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdmismatch", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady || serving.Status.ActiveRevision != rev1 {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s active=%s",
			serving.Status.Phase, serving.Status.ActiveRevision)
	}

	// Edit the SECOND source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "bbb-second"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["B"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	// Get the new revision.
	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	if rev2 == rev1 {
		t.Fatal("source edit did not create a new revision")
	}
	rns := runNS(ns)

	// Provision the run namespace so we can plant objects.
	provisionRunNamespace(t, ns)

	// Let the operator create the FIRST copy (index 0) properly. We do one
	// reconcile pass which will create the first material copy, then fail on
	// the second (which we'll plant with wrong content).
	// First, plant the SECOND copy (index 1) with WRONG content and OWNERSHIP
	// labels, so GC WOULD delete it if called.
	mat2Index1Name := controller.MaterialName("holdmismatch", rev2, 1)
	plantedBad := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mat2Index1Name,
			Namespace: rns,
			Labels: map[string]string{
				controller.MaterialAgentUIDLabel: string(live.UID),
				controller.MaterialRevisionLabel: rev2,
			},
			Annotations: map[string]string{
				controller.MaterialDigestAnnotation: digestOf(t, ns, live.Spec),
				controller.MaterialSourceAnnotation: "ConfigMap.bbb-second",
			},
		},
		Data: map[string]string{"B": "wrong-content"},
	}
	if err := k8s.Create(context.Background(), plantedBad); err != nil {
		t.Fatalf("plant bad material at index 1: %v", err)
	}

	// Reconcile. This should:
	// 1. Create the first copy (index 0) properly
	// 2. Find the second copy (index 1) with wrong content -> typed mismatch
	// 3. Enter the hold path
	result, err := r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil {
		t.Fatalf("reconcile error: %v", err)
	}

	// Assert the hold state.
	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Phase must be Held, not Degraded.
	if after.Status.Phase != assaydv1alpha1.PhaseHeld {
		t.Errorf("phase is %q, want Held: a typed material mismatch with a healthy active should "+
			"hold, not degrade", after.Status.Phase)
	}

	// Ready must be True naming the active revision.
	rc := condition(&after, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionTrue || rc.Reason != "Available" {
		t.Errorf("Ready must be True/Available: got %+v", rc)
	}
	if rc != nil && !strings.Contains(rc.Message, rev1) {
		t.Errorf("Ready message must name the active revision %s: got %q", rev1, rc.Message)
	}

	// Progressing must be True with CandidateMaterialUnavailable.
	pc := condition(&after, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionTrue || pc.Reason != "CandidateMaterialUnavailable" {
		t.Errorf("Progressing must be True/CandidateMaterialUnavailable: got %+v", pc)
	}
	if pc != nil && !strings.Contains(pc.Message, rev2) {
		t.Errorf("Progressing message must name the candidate revision %s: got %q", rev2, pc.Message)
	}

	// RevisionMaterialUnavailable must be True with MaterialInvalid.
	mc := condition(&after, assaydv1alpha1.CondRevisionMaterialUnavailable)
	if mc == nil || mc.Status != metav1.ConditionTrue || mc.Reason != "MaterialInvalid" {
		t.Errorf("RevisionMaterialUnavailable must be True/MaterialInvalid: got %+v", mc)
	}

	// Active revision must still be the first one.
	if after.Status.ActiveRevision != rev1 {
		t.Errorf("activeRevision changed from %s to %s: the hold should not promote", rev1, after.Status.ActiveRevision)
	}

	// CandidateRevision should NOT be recorded (no candidate progression).
	if after.Status.CandidateRevision != "" {
		t.Errorf("candidateRevision is %q: a material hold should not record the candidate",
			after.Status.CandidateRevision)
	}

	// No candidate Deployment should exist.
	var dep2 appsv1.Deployment
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: controller.WorkloadName("holdmismatch", rev2)}, &dep2); err == nil {
		t.Errorf("candidate Deployment %s exists: a material hold should not create candidate resources",
			dep2.Name)
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get candidate deployment: %v", err)
	}

	// No candidate Service should exist either.
	var svc2 corev1.Service
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: controller.WorkloadName("holdmismatch", rev2)}, &svc2); err == nil {
		t.Errorf("candidate Service %s exists: a material hold should not create candidate resources",
			svc2.Name)
	} else if !apierrors.IsNotFound(err) {
		t.Fatalf("get candidate service: %v", err)
	}

	// The partial (bad) copy at index 1 should be retained, not deleted.
	// This is the key assertion: GC would delete this owned copy if called.
	// Check this FIRST because the mutation test expects this assertion to
	// catch the GC-deletes-partial-copies scenario.
	var badCopy corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat2Index1Name}, &badCopy); err != nil {
		t.Errorf("the partial copy was deleted: material holds should retain partial copies: %v", err)
	}

	// The FIRST copy (index 0) must exist and be properly owned/immutable.
	mat2Index0Name := controller.MaterialName("holdmismatch", rev2, 0)
	var firstCopy corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat2Index0Name}, &firstCopy); err != nil {
		t.Errorf("the first copy (index 0) must exist: %v", err)
	} else {
		if firstCopy.Immutable == nil || !*firstCopy.Immutable {
			t.Error("the first copy must be immutable")
		}
		if firstCopy.Labels[controller.MaterialAgentUIDLabel] != string(live.UID) {
			t.Error("the first copy must have the correct agent UID label")
		}
	}

	// A typed mismatch should requeue at CardDriftInterval.
	if result.RequeueAfter != controller.CardDriftInterval {
		t.Errorf("RequeueAfter is %v, want %v (CardDriftInterval): typed mismatch on the hold path",
			result.RequeueAfter, controller.CardDriftInterval)
	}

	// Recovery: delete the bad copy and let the operator recreate it.
	if err := k8s.Delete(context.Background(), &badCopy); err != nil {
		t.Fatalf("delete bad copy: %v", err)
	}

	// Reconcile to let the operator create correct material.
	for i := 0; i < 3; i++ {
		_, _ = r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	}

	// Now the candidate should proceed - mark it available.
	markAvailable(t, ns, controller.WorkloadName("holdmismatch", rev2), 1)
	recovered := settle(t, r, a)

	// Should now be Ready with the new active revision.
	if recovered.Status.ActiveRevision != rev2 {
		t.Errorf("activeRevision is %s after recovery, want %s", recovered.Status.ActiveRevision, rev2)
	}
	if recovered.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Errorf("phase is %q after recovery, want Ready", recovered.Status.Phase)
	}

	// RevisionMaterialUnavailable should clear.
	mc = condition(&recovered, assaydv1alpha1.CondRevisionMaterialUnavailable)
	if mc != nil && mc.Status == metav1.ConditionTrue {
		t.Error("RevisionMaterialUnavailable did not clear after recovery")
	}
}

// TestCandidateMaterialHoldWithUnavailableActive: if the active Deployment is
// unavailable, the hold path should NOT be taken - Ready must be False.
func TestCandidateMaterialHoldWithUnavailableActive(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdnoactive", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdnoactive", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Make the active Deployment unavailable.
	var dep appsv1.Deployment
	key := types.NamespacedName{Namespace: rns, Name: controller.WorkloadName("holdnoactive", rev1)}
	if err := k8s.Get(context.Background(), key, &dep); err != nil {
		t.Fatalf("get deployment: %v", err)
	}
	dep.Status.AvailableReplicas = 0
	dep.Status.ReadyReplicas = 0
	if err := k8s.Status().Update(context.Background(), &dep); err != nil {
		t.Fatalf("make unavailable: %v", err)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdnoactive", rev2, 0)

	// Plant a material copy with wrong content.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Reconcile.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// With an unavailable active, the hold path should NOT be taken.
	// Phase should be Degraded, Ready should be False.
	if after.Status.Phase == assaydv1alpha1.PhaseHeld {
		t.Errorf("phase is Held with an unavailable active: the hold path requires a healthy active")
	}
	rc := condition(&after, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionFalse {
		t.Errorf("Ready should be False with an unavailable active: got %+v", rc)
	}
}

// TestCandidateMaterialHoldProgressingClearOnRevert: a healthy revert clears
// the stale Progressing=True/CandidateMaterialUnavailable.
func TestCandidateMaterialHoldProgressingClearOnRevert(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdrevert", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdrevert", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdrevert", rev2, 0)

	// Plant a material copy with wrong content to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Reconcile to enter the hold state.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var held assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &held); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Confirm we're in the hold state.
	pc := condition(&held, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionTrue || pc.Reason != "CandidateMaterialUnavailable" {
		t.Fatalf("setup: not in hold state: Progressing=%+v, phase=%s", pc, held.Status.Phase)
	}

	// Revert: change the source back to v1.
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v1"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("revert source: %v", err)
	}

	// Reconcile after the revert.
	reverted := settle(t, r, a)

	// The revert should clear the hold-specific Progressing.
	// Since we're back to rev1 which is already active, we should be Ready
	// with Progressing=False/RolloutComplete.
	pc = condition(&reverted, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionFalse {
		t.Errorf("Progressing should be False after revert to the active revision: got %+v", pc)
	}
	if pc != nil && pc.Reason == "CandidateMaterialUnavailable" {
		t.Errorf("Progressing reason is still CandidateMaterialUnavailable after revert: stale condition")
	}
	if reverted.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Errorf("phase is %q after revert, want Ready", reverted.Status.Phase)
	}
}

// TestCandidateMaterialHoldSupersededCandidate: when a recorded candidate
// matches the failing desired, preserve it; when it differs, supersede it.
func TestCandidateMaterialHoldSupersededCandidate(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdsupersede", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdsupersede", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready")
	}

	// Edit to create revision 2 and let it become the recorded candidate.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)

	// Let rev2 become a normal candidate (material succeeds).
	settle(t, r, a)
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if live.Status.CandidateRevision != rev2 {
		t.Fatalf("setup: rev2 did not become candidate: got %q", live.Status.CandidateRevision)
	}
	recordedCandidate := live.Status.CandidateRevision
	recordedCandidateDigest := live.Status.CandidateRevisionDigest

	// Now edit to create revision 3.
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v3"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev3 := revisionOf(t, ns, live.Spec)
	mat3Name := controller.MaterialName("holdsupersede", rev3, 0)

	// Plant a material copy with wrong content for rev3 to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat3Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Reconcile to enter the hold state with rev3 failing.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// The recorded candidate (rev2) should be superseded since desired (rev3) differs.
	// Check supersededCandidates.
	supersededEntry := recordedCandidate + "@" + recordedCandidateDigest
	found := false
	for _, s := range after.Status.SupersededCandidates {
		if s == supersededEntry {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("the recorded candidate %s@%s should be superseded when a different revision's "+
			"material fails: supersededCandidates=%v", recordedCandidate, recordedCandidateDigest,
			after.Status.SupersededCandidates)
	}

	// Both candidate fields must be cleared when superseded.
	if after.Status.CandidateRevision != "" {
		t.Errorf("candidateRevision is %q, want empty: superseded candidate should clear the field",
			after.Status.CandidateRevision)
	}
	if after.Status.CandidateRevisionDigest != "" {
		t.Errorf("candidateRevisionDigest is %q, want empty: superseded candidate should clear the field",
			after.Status.CandidateRevisionDigest)
	}
}

// TestCandidateMaterialHoldMatchingRecordedCandidate: when the recorded candidate
// MATCHES the failing desired digest, it is preserved (not superseded). The test
// puts an existing owned copy in terminating state with a held finalizer, then
// asserts the record is unchanged, there's no promotion, and no eval edits.
// This complements TestCandidateMaterialHoldSupersededCandidate which covers only
// the DIFFERENT digest case. Design 02 A86.
func TestCandidateMaterialHoldMatchingRecordedCandidate(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdmatch", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdmatch", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Edit the source to create revision 2.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)

	// Let rev2 become a normal candidate (material succeeds).
	settle(t, r, a)
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	if live.Status.CandidateRevision != rev2 {
		t.Fatalf("setup: rev2 did not become candidate: got %q", live.Status.CandidateRevision)
	}

	// Seed a nonempty valid EvalStatus to verify the hold does not edit it.
	// This uses a pattern from existing eval tests (e.g., agent_dx_test.go).
	live.Status.Eval = &assaydv1alpha1.EvalStatus{
		Score:    "0.95",
		Suite:    "hold-test",
		Revision: rev2,
		Verdict:  assaydv1alpha1.EvalVerdictRunning,
	}
	if err := k8s.Status().Update(context.Background(), &live); err != nil {
		t.Fatalf("seed eval status: %v", err)
	}

	// Re-read to get the seeded state.
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Record the candidate state before the hold.
	recordedCandidate := live.Status.CandidateRevision
	recordedCandidateDigest := live.Status.CandidateRevisionDigest
	recordedEval := live.Status.Eval

	// Now put the existing owned copy in TERMINATING state with a held finalizer.
	// This triggers a material error with the SAME digest (matching recorded candidate).
	mat2Name := controller.MaterialName("holdmatch", rev2, 0)
	var existingCopy corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat2Name}, &existingCopy); err != nil {
		t.Fatalf("get existing material copy: %v", err)
	}
	// Add a finalizer to prevent deletion from completing.
	existingCopy.Finalizers = append(existingCopy.Finalizers, "test.assayd.dev/hold")
	if err := k8s.Update(context.Background(), &existingCopy); err != nil {
		t.Fatalf("add finalizer to copy: %v", err)
	}
	// Delete to put it in terminating state.
	if err := k8s.Delete(context.Background(), &existingCopy); err != nil {
		t.Fatalf("delete to put in terminating: %v", err)
	}

	// Verify it's terminating.
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat2Name}, &existingCopy); err != nil {
		t.Fatalf("get terminating copy: %v", err)
	}
	if existingCopy.DeletionTimestamp.IsZero() {
		t.Fatal("copy should be terminating but has no deletionTimestamp")
	}

	// Reconcile. The terminating copy triggers a material error on the SAME
	// digest as the recorded candidate. The hold path should preserve the record.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Verify the hold was actually reached.
	if after.Status.Phase != assaydv1alpha1.PhaseHeld {
		t.Errorf("phase is %q, want Held: the hold path should be taken", after.Status.Phase)
	}

	// The recorded candidate should be PRESERVED (not superseded) since the
	// failing desired has the SAME digest.
	if after.Status.CandidateRevision != recordedCandidate {
		t.Errorf("candidateRevision changed from %q to %q: a matching recorded candidate should be preserved",
			recordedCandidate, after.Status.CandidateRevision)
	}
	if after.Status.CandidateRevisionDigest != recordedCandidateDigest {
		t.Errorf("candidateRevisionDigest changed: a matching recorded candidate should be preserved")
	}

	// Active revision should NOT change (no promotion).
	if after.Status.ActiveRevision != rev1 {
		t.Errorf("activeRevision changed from %s to %s: the hold should not promote", rev1, after.Status.ActiveRevision)
	}

	// Eval should NOT be edited.
	if !reflect.DeepEqual(after.Status.Eval, recordedEval) {
		t.Errorf("eval was edited during the hold: got %+v, want unchanged %+v", after.Status.Eval, recordedEval)
	}

	// Should NOT be in supersededCandidates.
	supersededEntry := recordedCandidate + "@" + recordedCandidateDigest
	for _, s := range after.Status.SupersededCandidates {
		if s == supersededEntry {
			t.Errorf("the matching recorded candidate %s was superseded but should be preserved", supersededEntry)
			break
		}
	}

	// Clean up: remove the finalizer.
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat2Name}, &existingCopy); err == nil {
		existingCopy.Finalizers = nil
		_ = k8s.Update(context.Background(), &existingCopy)
	}
}

// TestCandidateMaterialHoldOAuthNoRoute: an oauth Agent (which doesn't compile
// without oauthClientRef) in the hold state has BOTH MaterialInvalid AND
// Ready=False/AuthInputAbsent AND PolicyCompileFailed on the same pass.
// No route is created because the -auth doesn't compile. Design 02 A86, A77.
//
// This test uses createReconciler() for a gateway-enabled reconciler, promotes
// the first revision with gateway-off settle, then switches to the gateway
// reconciler for the hold pass.
func TestCandidateMaterialHoldOAuthNoRoute(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	// Create an agent with oauth (no oauthClientRef, so it doesn't compile).
	a := mustCreateAgent(t, ns, "holdoauth", func(a *assaydv1alpha1.Agent) {
		withPromptRef(a)
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "oauth"}}
	})
	rGatewayOff := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Use gateway-off reconciler to reach active state (no route checks).
	settle(t, rGatewayOff, a)
	markAvailable(t, ns, controller.WorkloadName("holdoauth", rev1), 1)
	serving := settle(t, rGatewayOff, a)
	if serving.Status.ActiveRevision == "" {
		t.Fatalf("setup: first revision did not promote: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	if rev2 == rev1 {
		t.Fatal("source edit did not mint a new revision")
	}
	mat2Name := controller.MaterialName("holdoauth", rev2, 0)

	// Plant a material copy with wrong content to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Now use a gateway-enabled reconciler for ONE pass.
	rGateway, _ := createReconciler()
	_, _ = rGateway.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// RevisionMaterialUnavailable must be True (the material mismatch).
	mc := condition(&after, assaydv1alpha1.CondRevisionMaterialUnavailable)
	if mc == nil || mc.Status != metav1.ConditionTrue {
		t.Errorf("RevisionMaterialUnavailable should be True: got %+v", mc)
	}
	if mc != nil && mc.Reason != "MaterialInvalid" {
		t.Errorf("RevisionMaterialUnavailable reason should be MaterialInvalid: got %s", mc.Reason)
	}

	// PolicyCompileFailed must be True/AuthInputAbsent (oauth with no clientRef).
	pc := condition(&after, assaydv1alpha1.CondPolicyCompileFailed)
	if pc == nil || pc.Status != metav1.ConditionTrue {
		t.Errorf("PolicyCompileFailed should be True: got %+v", pc)
	}
	if pc != nil && pc.Reason != "AuthInputAbsent" {
		t.Errorf("PolicyCompileFailed reason should be AuthInputAbsent: got %s", pc.Reason)
	}

	// Ready must be False/AuthInputAbsent (the -auth doesn't compile, that wins).
	rc := condition(&after, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionFalse {
		t.Errorf("Ready should be False: got %+v", rc)
	}
	if rc != nil && rc.Reason != "AuthInputAbsent" {
		t.Errorf("Ready reason should be AuthInputAbsent: got %s", rc.Reason)
	}

	// No route should exist (oauth doesn't compile, design 03 §3.3.1).
	if rt := servingRoute(t, ns, "holdoauth"); rt != nil {
		t.Errorf("a route was created for an Agent whose -auth does not compile: %+v", rt.Spec)
	}

	// Active revision should NOT change.
	if after.Status.ActiveRevision != rev1 {
		t.Errorf("active revision changed from %s to %s", rev1, after.Status.ActiveRevision)
	}
}

// TestCandidateMaterialHoldServiceRefusalClearsProgressing: when the hold path
// is active and then a Service refusal happens (from a real admission policy),
// the stale Progressing=True/CandidateMaterialUnavailable clears via the seed,
// and the Service refusal's diagnosis is preserved. Design 02 A86.
//
// Uses refuseServicesByPolicy from service_reads_test.go to install a REAL
// ValidatingAdmissionPolicy that refuses Service writes.
func TestCandidateMaterialHoldServiceRefusalClearsProgressing(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdsvcrefuse", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdsvcrefuse", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdsvcrefuse", rev2, 0)

	// Plant a material copy with wrong content to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Reconcile to enter the hold state.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var held assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &held); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Confirm we're in the hold state.
	pc := condition(&held, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionTrue || pc.Reason != "CandidateMaterialUnavailable" {
		t.Fatalf("setup: not in hold state: Progressing=%+v, phase=%s", pc, held.Status.Phase)
	}

	// Drift the active Service's port to force a repair write.
	svcKey := types.NamespacedName{Namespace: rns, Name: controller.WorkloadName("holdsvcrefuse", rev1)}
	var svc corev1.Service
	if err := k8s.Get(context.Background(), svcKey, &svc); err != nil {
		t.Fatalf("get service: %v", err)
	}
	svc.Spec.Ports[0].Port = 9999
	if err := k8s.Update(context.Background(), &svc); err != nil {
		t.Fatalf("drift service: %v", err)
	}

	// Install an admission policy that refuses Service writes.
	refuseServicesByPolicy(t, "refuse-svc-hold", rns)

	// Revert the source to v1 (matches active), so the new pass does not
	// re-enter the hold but instead tries to converge the Service.
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v1"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("revert source: %v", err)
	}

	// ONE pass. The Service repair is refused by the admission policy.
	res, err := r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Ready should be False with ServiceRejected.
	rc := condition(&after, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionFalse || rc.Reason != "ServiceRejected" {
		t.Errorf("Ready should be False/ServiceRejected: got %+v", rc)
	}
	if rc != nil && !strings.Contains(rc.Message, "every Service must carry a cost-centre label") {
		t.Errorf("Ready message should carry the policy's words: got %s", rc.Message)
	}

	// Progressing should be False/CandidateMaterialHoldNotReasserted (the seed).
	pc = condition(&after, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionFalse {
		t.Errorf("Progressing should be False after the Service refusal: got %+v", pc)
	}
	if pc != nil && pc.Reason != "CandidateMaterialHoldNotReasserted" {
		t.Errorf("Progressing reason should be CandidateMaterialHoldNotReasserted: got %s", pc.Reason)
	}

	// Requeue should be RefusedServiceRecheck.
	if res.RequeueAfter != controller.RefusedServiceRecheck {
		t.Errorf("requeue %v, want %v", res.RequeueAfter, controller.RefusedServiceRecheck)
	}
}

// TestCandidateMaterialHoldActiveMaterialFailureClearsProgressing: when the
// ACTIVE revision's material fails (typed mismatch on the active's own copy),
// the existing early exit should clear the stale Progressing hold, report
// MaterialInvalid, and NOT use the typed retry interval. Design 02 A86.
func TestCandidateMaterialHoldActiveMaterialFailureClearsProgressing(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdactivemat", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdactivemat", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdactivemat", rev2, 0)

	// Plant a material copy with wrong content for rev2 to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Reconcile to enter the hold state.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var held assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &held); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Confirm we're in the hold state.
	pc := condition(&held, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionTrue || pc.Reason != "CandidateMaterialUnavailable" {
		t.Fatalf("setup: not in hold state: Progressing=%+v, phase=%s", pc, held.Status.Phase)
	}

	// Genuinely REVERT the source to the active's digest (v1).
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v1"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("revert source: %v", err)
	}

	// Keep active Deployment available.
	markAvailable(t, ns, controller.WorkloadName("holdactivemat", rev1), 1)

	// Make the ACTIVE's own immutable copy fail with typed mismatch:
	// delete the correct copy and recreate with wrong content.
	mat1Name := controller.MaterialName("holdactivemat", rev1, 0)
	var activeCopy corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: rns, Name: mat1Name}, &activeCopy); err != nil {
		t.Fatalf("get active copy: %v", err)
	}
	if err := k8s.Delete(context.Background(), &activeCopy); err != nil {
		t.Fatalf("delete active copy: %v", err)
	}
	// Wait for deletion to complete.
	for i := 0; i < 10; i++ {
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: rns, Name: mat1Name}, &activeCopy); apierrors.IsNotFound(err) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Recreate with wrong content to cause typed mismatch.
	badActive := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat1Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "corrupted-active"},
	}
	if err := k8s.Create(context.Background(), badActive); err != nil {
		t.Fatalf("create bad active copy: %v", err)
	}

	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if err != nil || result != (ctrl.Result{}) {
		t.Errorf("typed failure of the active revision must keep the old no-retry exit: got %+v, %v", result, err)
	}

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Ready should be False with RevisionMaterialUnavailable.
	rc := condition(&after, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionFalse || rc.Reason != "RevisionMaterialUnavailable" {
		t.Errorf("Ready should be False/RevisionMaterialUnavailable when active material fails: got %+v", rc)
	}

	// RevisionMaterialUnavailable should be True with MaterialInvalid.
	mc := condition(&after, assaydv1alpha1.CondRevisionMaterialUnavailable)
	if mc == nil || mc.Status != metav1.ConditionTrue || mc.Reason != "MaterialInvalid" {
		t.Errorf("RevisionMaterialUnavailable should be True/MaterialInvalid: got %+v", mc)
	}

	// Progressing should be False with the seed reason (CandidateMaterialHoldNotReasserted).
	pc = condition(&after, assaydv1alpha1.CondProgressing)
	if pc == nil || pc.Status != metav1.ConditionFalse {
		t.Errorf("Progressing should be False: got %+v", pc)
	}
	if pc != nil && pc.Reason != "CandidateMaterialHoldNotReasserted" {
		t.Errorf("Progressing reason should be seed (CandidateMaterialHoldNotReasserted): got %s", pc.Reason)
	}

}

// TestCandidateMaterialHoldTerminatingCopyVsNamespace: a terminating copy
// triggers the hold path, while namespace termination keeps Pending/retry.
// Design 02 A86.
func TestCandidateMaterialHoldTerminatingCopyVsNamespace(t *testing.T) {
	t.Run("terminating copy triggers hold", func(t *testing.T) {
		ns := newNamespace(t)
		mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
		a := mustCreateAgent(t, ns, "holdtermcopy", withPromptRef)
		r := newReconciler(false)
		rev1 := revisionOf(t, ns, a.Spec)

		// Get the first revision to Ready.
		settle(t, r, a)
		markAvailable(t, ns, controller.WorkloadName("holdtermcopy", rev1), 1)
		serving := settle(t, r, a)
		if serving.Status.Phase != assaydv1alpha1.PhaseReady {
			t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
		}

		// Edit the source to trigger a new revision.
		var src corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
			t.Fatalf("get source: %v", err)
		}
		src.Data["SYSTEM_PROMPT"] = "v2"
		if err := k8s.Update(context.Background(), &src); err != nil {
			t.Fatalf("edit source: %v", err)
		}

		// Get the new revision.
		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		rev2 := revisionOf(t, ns, live.Spec)
		rns := runNS(ns)
		mat2Name := controller.MaterialName("holdtermcopy", rev2, 0)

		// Create a material copy that is terminating (has deletionTimestamp).
		terminatingCopy := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:       mat2Name,
				Namespace:  rns,
				Finalizers: []string{"test.example.com/block-deletion"},
			},
			Data: map[string]string{"SYSTEM_PROMPT": "v2"},
		}
		if err := k8s.Create(context.Background(), terminatingCopy); err != nil {
			t.Fatalf("create copy with finalizer: %v", err)
		}
		if err := k8s.Delete(context.Background(), terminatingCopy); err != nil {
			t.Fatalf("delete to put in terminating: %v", err)
		}

		// Verify it's terminating.
		var termCopy corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: rns, Name: mat2Name}, &termCopy); err != nil {
			t.Fatalf("get terminating copy: %v", err)
		}
		if termCopy.DeletionTimestamp.IsZero() {
			t.Fatalf("copy should be terminating but has no deletionTimestamp")
		}

		// Reconcile. A terminating copy triggers the hold path.
		result, err := r.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

		if err == nil || !strings.Contains(err.Error(), "is terminating") || result != (ctrl.Result{}) {
			t.Errorf("terminating copy must return an error for backoff: got %+v, %v", result, err)
		}

		var after assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
			t.Fatalf("get agent: %v", err)
		}

		// Phase must be Held (not Pending, which is namespace termination).
		if after.Status.Phase != assaydv1alpha1.PhaseHeld {
			t.Errorf("phase is %q, want Held: terminating COPY should trigger hold", after.Status.Phase)
		}

		// Ready must be True (the active is healthy).
		rc := condition(&after, assaydv1alpha1.CondReady)
		if rc == nil || rc.Status != metav1.ConditionTrue {
			t.Errorf("Ready must be True when active is healthy: got %+v", rc)
		}

		condIs(t, a, assaydv1alpha1.CondRevisionMaterialUnavailable, metav1.ConditionTrue, "MaterialUnavailable")

		// Clean up: remove the finalizer.
		termCopy.Finalizers = nil
		_ = k8s.Update(context.Background(), &termCopy)
	})

	t.Run("namespace terminating keeps Pending", func(t *testing.T) {
		ns := newNamespace(t)
		mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
		a := mustCreateAgent(t, ns, "holdnsterminating", withPromptRef)
		rev1 := revisionOf(t, ns, a.Spec)
		rns := runNS(ns)

		// Provision the run namespace so it exists and is proven.
		provisionRunNamespace(t, ns)

		// Get the first revision to Ready using a normal reconciler.
		rNormal := newReconciler(false)
		settle(t, rNormal, a)
		markAvailable(t, ns, controller.WorkloadName("holdnsterminating", rev1), 1)
		serving := settle(t, rNormal, a)
		if serving.Status.Phase != assaydv1alpha1.PhaseReady {
			t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
		}

		// Edit the source to trigger a new revision.
		var src corev1.ConfigMap
		if err := k8s.Get(context.Background(),
			types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
			t.Fatalf("get source: %v", err)
		}
		src.Data["SYSTEM_PROMPT"] = "v2"
		if err := k8s.Update(context.Background(), &src); err != nil {
			t.Fatalf("edit source: %v", err)
		}

		var live assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
			t.Fatalf("get agent: %v", err)
		}
		rev2 := revisionOf(t, ns, live.Spec)

		// Use a client wrapper that injects NamespaceTerminating on ConfigMap Create
		// in the run namespace for the candidate material.
		mat2Name := controller.MaterialName("holdnsterminating", rev2, 0)
		nsTermClient := &namespaceTerminatingOnCreate{
			Client:    k8s,
			targetNS:  rns,
			targetObj: mat2Name,
		}
		rTerm := newReconciler(false)
		rTerm.Client = nsTermClient

		// Reconcile. The namespace-terminating error should NOT trigger hold.
		result, err := rTerm.Reconcile(context.Background(),
			ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

		// Error should be nil (the reconciler handles namespace termination).
		if err != nil {
			t.Errorf("reconcile returned error: %v; namespace termination should be handled", err)
		}

		// Requeue should be 5 seconds.
		if result.RequeueAfter != 5*time.Second {
			t.Errorf("RequeueAfter is %v, want 5s: namespace termination retry", result.RequeueAfter)
		}

		var after assaydv1alpha1.Agent
		if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
			t.Fatalf("get agent: %v", err)
		}

		// Phase must be Pending (NOT Held).
		if after.Status.Phase != assaydv1alpha1.PhasePending {
			t.Errorf("phase is %q, want Pending: namespace termination should NOT trigger hold",
				after.Status.Phase)
		}

		// RunNamespaceUnavailable should be True with Terminating reason.
		nc := condition(&after, assaydv1alpha1.CondRunNamespaceUnavailable)
		if nc == nil || nc.Status != metav1.ConditionTrue || nc.Reason != "Terminating" {
			t.Errorf("RunNamespaceUnavailable should be True/Terminating: got %+v", nc)
		}
	})
}

// namespaceTerminatingOnCreate injects a NamespaceTerminating StatusError on Create
// for a specific object in a specific namespace.
type namespaceTerminatingOnCreate struct {
	client.Client
	targetNS  string
	targetObj string
}

func (c *namespaceTerminatingOnCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetNamespace() == c.targetNS && obj.GetName() == c.targetObj {
		if _, ok := obj.(*corev1.ConfigMap); ok {
			return &apierrors.StatusError{
				ErrStatus: metav1.Status{
					Status:  metav1.StatusFailure,
					Code:    403,
					Reason:  metav1.StatusReasonForbidden,
					Message: "namespace is terminating",
					Details: &metav1.StatusDetails{
						Causes: []metav1.StatusCause{{
							Type:    corev1.NamespaceTerminatingCause,
							Message: "namespace is terminating",
						}},
					},
				},
			}
		}
	}
	return c.Client.Create(ctx, obj, opts...)
}

// TestCandidateMaterialHoldHeadlessActiveService: a headless active Service
// (clusterIP: None) withholds Ready even when the hold path would otherwise
// report Ready=True. Tests `foldActiveServiceUnavailable`. Design 02 A77, A86.
func TestCandidateMaterialHoldHeadlessActiveService(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdheadless", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdheadless", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdheadless", rev2, 0)

	// Plant a material copy with wrong content to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Now make the active Service headless.
	var svc corev1.Service
	svcKey := types.NamespacedName{Namespace: rns, Name: controller.WorkloadName("holdheadless", rev1)}
	if err := k8s.Get(context.Background(), svcKey, &svc); err != nil {
		t.Fatalf("get service: %v", err)
	}
	// Delete and recreate as headless (clusterIP is immutable).
	if err := k8s.Delete(context.Background(), &svc); err != nil {
		t.Fatalf("delete service: %v", err)
	}
	headless := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svc.Name,
			Namespace: svc.Namespace,
			Labels:    svc.Labels,
		},
		Spec: corev1.ServiceSpec{
			Selector:  svc.Spec.Selector,
			Ports:     svc.Spec.Ports,
			ClusterIP: corev1.ClusterIPNone,
		},
	}
	if err := k8s.Create(context.Background(), headless); err != nil {
		t.Fatalf("create headless service: %v", err)
	}

	// Reconcile to enter the hold state with a headless active Service.
	_, _ = r.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	var after assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &after); err != nil {
		t.Fatalf("get agent: %v", err)
	}

	// Ready must be False due to the headless active Service, not True.
	rc := condition(&after, assaydv1alpha1.CondReady)
	if rc == nil || rc.Status != metav1.ConditionFalse {
		t.Errorf("Ready must be False when the active Service is headless: got %+v", rc)
	}
	if rc != nil && rc.Reason != controller.CondReasonActiveServiceUnaddressable {
		t.Errorf("Ready reason must be %s, got %s",
			controller.CondReasonActiveServiceUnaddressable, rc.Reason)
	}

	// Phase must be Degraded, not Held.
	if after.Status.Phase != assaydv1alpha1.PhaseDegraded {
		t.Errorf("phase is %q with a headless active Service, want Degraded", after.Status.Phase)
	}

	// Degraded condition must be set.
	dc := condition(&after, assaydv1alpha1.CondDegraded)
	if dc == nil || dc.Status != metav1.ConditionTrue {
		t.Errorf("Degraded must be True when the active Service is headless: got %+v", dc)
	}
}

// TestCandidateMaterialHoldRetryIntervalOnCreateInFlight: when Create is in-flight
// (default API key auth via createReconciler) while desired candidate copy has a
// typed mismatch, the pass should return a bounded requeue via
// earliest(CardDriftInterval, gw.requeue). This tests that the hold path
// correctly passes through gateway's requeue and does not return an error.
// Design 02 A86.
//
// The test uses createReconciler() for a gateway-enabled reconciler with default
// API key auth, promotes the first revision with gateway-off settle, then switches
// to the gateway reconciler for the hold pass.
func TestCandidateMaterialHoldRetryIntervalOnCreateInFlight(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	// Create an agent with API key auth (the default when expose.a2a.auth is not set
	// but gateway is enabled). The gateway reconciler infers apiKey when expose is
	// nil and gateway is on.
	a := mustCreateAgent(t, ns, "holdcreate", withPromptRef)
	rGatewayOff := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Use gateway-off reconciler to reach active state.
	settle(t, rGatewayOff, a)
	markAvailable(t, ns, controller.WorkloadName("holdcreate", rev1), 1)
	serving := settle(t, rGatewayOff, a)
	if serving.Status.ActiveRevision == "" {
		t.Fatalf("setup: first revision did not promote: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	if rev2 == rev1 {
		t.Fatal("source edit did not mint a new revision")
	}
	mat2Name := controller.MaterialName("holdcreate", rev2, 0)

	// Plant a material copy with wrong content to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Now use a gateway-enabled reconciler for ONE pass. This reconciler has
	// default API key auth enabled, so Create is "in flight" (auth not yet
	// converged since no policy/route exists).
	rGateway, _ := createReconciler()
	rGateway.AuthDeadline = time.Minute
	result, err := rGateway.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	// The hold path should NOT return an error; the material error is handled
	// by entering the hold state, not by propagating an error.
	if err != nil {
		t.Errorf("reconcile returned an error: %v; the hold path should not error", err)
	}

	condIs(t, a, assaydv1alpha1.CondRevisionMaterialUnavailable, metav1.ConditionTrue, "MaterialInvalid")
	if tx := txOf(t, a); tx == nil || tx.Kind != "Create" {
		t.Fatalf("want an in-flight Create alongside the material diagnosis, got %+v", tx)
	}
	// Create requeues at its deadline in this state. Allow for the API's
	// second precision and elapsed work; a five-minute material poll is not
	// an acceptable substitute for the one-minute Gateway retry.
	if result.RequeueAfter < 50*time.Second || result.RequeueAfter > 62*time.Second {
		t.Errorf("RequeueAfter is %v, want shorter Gateway retry near one minute", result.RequeueAfter)
	}
}

// TestCandidateMaterialHoldCompetingErrors: when both candidate copy Create fails
// (transient error) AND HTTPRoute Create fails (gateway error), the returned error
// is gateway's, final status succeeds, and both diagnoses are persisted.
// Design 02 A86.
func TestCandidateMaterialHoldCompetingErrors(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	// Create an agent with 'none' auth so it creates a route.
	a := mustCreateAgent(t, ns, "holdcompete", func(a *assaydv1alpha1.Agent) {
		withPromptRef(a)
		a.Spec.Expose = &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}}
	})
	rGatewayOff := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Use gateway-off reconciler to reach active state.
	settle(t, rGatewayOff, a)
	markAvailable(t, ns, controller.WorkloadName("holdcompete", rev1), 1)
	serving := settle(t, rGatewayOff, a)
	if serving.Status.ActiveRevision == "" {
		t.Fatalf("setup: first revision did not promote: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdcompete", rev2, 0)

	// Use a client that fails ConfigMap Create with a transient error (plain error)
	// and HTTPRoute Create with a distinct route-write error (sentinel).
	competeClient := &competingErrorsClient{
		Client:        k8s,
		targetNS:      rns,
		materialName:  mat2Name,
		materialError: errors.New("transient material create error"),
		routeError:    errors.New("gateway route-write sentinel"),
	}
	rGateway, _ := createReconciler()
	rGateway.Client = competeClient

	result, err := rGateway.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})
	if !errors.Is(err, competeClient.routeError) || result != (ctrl.Result{}) {
		t.Errorf("returned error should be gateway's route error without explicit requeue: got %+v, %v", result, err)
	}
	condIs(t, a, assaydv1alpha1.CondRevisionMaterialUnavailable, metav1.ConditionTrue, "MaterialUnavailable")
	condIs(t, a, assaydv1alpha1.CondPolicyApplyIncomplete, metav1.ConditionTrue, "RouteApplyFailed")
	condIs(t, a, assaydv1alpha1.CondReady, metav1.ConditionFalse, "RouteApplyFailed")
}

// competingErrorsClient fails specific creates with distinct errors.
type competingErrorsClient struct {
	client.Client
	targetNS      string
	materialName  string
	materialError error
	routeError    error
}

func (c *competingErrorsClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetNamespace() == c.targetNS && obj.GetName() == c.materialName {
		if _, ok := obj.(*corev1.ConfigMap); ok {
			return c.materialError
		}
	}
	if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
		return c.routeError
	}
	return c.Client.Create(ctx, obj, opts...)
}

// statusWriteErrorClient returns an error on the first Agent status write.
type statusWriteErrorClient struct {
	client.Client
	errored bool
}

func (c *statusWriteErrorClient) Status() client.SubResourceWriter {
	return &statusWriteErrorWriter{SubResourceWriter: c.Client.Status(), c: c}
}

type statusWriteErrorWriter struct {
	client.SubResourceWriter
	c *statusWriteErrorClient
}

func (w *statusWriteErrorWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*assaydv1alpha1.Agent); ok && !w.c.errored {
		w.c.errored = true
		return fmt.Errorf("injected status write error")
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

// TestCandidateMaterialHoldStatusWriteErrorPrecedence: a status-write error
// takes precedence over a material error — the pass returns the status error,
// not a requeue. This confirms the error handling order: gateway/status errors
// win over material retry. Design 02 A86.
func TestCandidateMaterialHoldStatusWriteErrorPrecedence(t *testing.T) {
	ns := newNamespace(t)
	mustCreateSource(t, ns, "ConfigMap", "prompt", map[string]string{"SYSTEM_PROMPT": "v1"})
	a := mustCreateAgent(t, ns, "holdstatuserr", withPromptRef)
	r := newReconciler(false)
	rev1 := revisionOf(t, ns, a.Spec)
	rns := runNS(ns)

	// Get the first revision to Ready.
	settle(t, r, a)
	markAvailable(t, ns, controller.WorkloadName("holdstatuserr", rev1), 1)
	serving := settle(t, r, a)
	if serving.Status.Phase != assaydv1alpha1.PhaseReady {
		t.Fatalf("setup: first revision did not reach Ready: phase=%s", serving.Status.Phase)
	}

	// Edit the source to trigger a new revision.
	var src corev1.ConfigMap
	if err := k8s.Get(context.Background(),
		types.NamespacedName{Namespace: ns, Name: "prompt"}, &src); err != nil {
		t.Fatalf("get source: %v", err)
	}
	src.Data["SYSTEM_PROMPT"] = "v2"
	if err := k8s.Update(context.Background(), &src); err != nil {
		t.Fatalf("edit source: %v", err)
	}

	var live assaydv1alpha1.Agent
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(a), &live); err != nil {
		t.Fatalf("get agent: %v", err)
	}
	rev2 := revisionOf(t, ns, live.Spec)
	mat2Name := controller.MaterialName("holdstatuserr", rev2, 0)

	// Plant a material copy with wrong content to trigger the hold.
	planted := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mat2Name, Namespace: rns},
		Data:       map[string]string{"SYSTEM_PROMPT": "wrong"},
	}
	if err := k8s.Create(context.Background(), planted); err != nil {
		t.Fatalf("plant bad material: %v", err)
	}

	// Use a client that errors on the first Agent status write.
	errClient := &statusWriteErrorClient{Client: k8s}
	errReconciler := newReconciler(false)
	errReconciler.Client = errClient

	// Reconcile. The hold path should try to write status, fail, and return
	// the status error rather than the material-driven requeue.
	result, err := errReconciler.Reconcile(context.Background(),
		ctrl.Request{NamespacedName: client.ObjectKeyFromObject(a)})

	// The error must be returned (status write error takes precedence).
	if err == nil {
		t.Fatal("reconcile should return an error when status write fails")
	}
	if !strings.Contains(err.Error(), "status write error") {
		t.Errorf("error should be the status write error, got: %v", err)
	}

	// No RequeueAfter should be set when an error is returned.
	if result.RequeueAfter != 0 {
		t.Errorf("RequeueAfter is %v, want 0: no retry on returned error", result.RequeueAfter)
	}
}
