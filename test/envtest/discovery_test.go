// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"

	"github.com/Quinyte/assayd/internal/controller"
)

// Whether the EvalSuite CRD is installed decides whether rollouts are eval-gated
// (ADR-0006). B1 was that this arrived as a struct field an operator author had
// to remember; it must be DISCOVERED from the cluster instead.
//
// The hard part is staleness. A cached "absent" that survives the CRD being
// installed means agents keep promoting ungated after an operator installed the
// thing whose whole purpose is to gate them — the fail-open direction, and
// exactly the class B1 was.

func TestEvalSuiteDetectorSeesTheCRDAppear(t *testing.T) {
	ctx := context.Background()
	d, err := controller.NewEvalSuiteDetector(cfg, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("build detector: %v", err)
	}

	// A CRD is cluster-scoped, so this test must establish its own precondition
	// rather than assume one. Asserting "not installed" without ensuring it made
	// the test order-dependent and non-repeatable: `go test -count=2` failed.
	ensureEvalSuiteAbsent(t)
	if d.Installed() {
		t.Fatal("the detector reports installed after the CRD was removed")
	}

	crd := evalSuiteCRD("v1alpha1")
	if err := k8s.Create(ctx, crd); err != nil {
		t.Fatalf("install CRD: %v", err)
	}
	t.Cleanup(func() { restoreGeneratedEvalSuiteCRD(t) })

	// The detector must notice within its refresh window. A cached absent that
	// never expires would keep every agent promoting ungated after the gate
	// controller was installed.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d.Installed() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the detector never saw the EvalSuite CRD appear: a stale 'absent' keeps " +
		"agents promoting ungated after the gate controller is installed")
}

// The safe direction on error is "installed", which holds. An operator that
// cannot reach discovery must not conclude that nothing needs gating.
func TestEvalSuiteDetectorHoldsWhenDiscoveryFails(t *testing.T) {
	broken := *cfg
	broken.Host = "https://127.0.0.1:1" // nothing listening
	broken.Timeout = time.Second

	d, err := controller.NewEvalSuiteDetector(&broken, time.Millisecond)
	if err != nil {
		t.Fatalf("build detector: %v", err)
	}
	if !d.Installed() {
		t.Error("an unreachable API server was read as 'no EvalSuite CRD', which promotes " +
			"every agent ungated. Holding is recoverable; ungated promotion is not.")
	}
}

// A cold failure must respect failureBackoff: without it, every reconcile on a
// cold start repeats the failed discovery call while holding the mutex, turning
// the promised 5 s cooldown into a lie.
//
// Mutation (#237 A3): remove the retryAfter check; set retryAfter to time.Time{};
// change cold-backoff return to false.
func TestEvalSuiteDetectorColdFailureRespectsBackoff(t *testing.T) {
	// Count requests to a stub server that fails initially, then succeeds.
	var calls atomic.Int32
	var succeed atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if succeed.Load() {
			// Return a valid discovery response with NO EvalSuite CRD.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
			return
		}
		http.Error(w, "injected failure", http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfgCopy := rest.Config{
		Host: srv.URL,
		TLSClientConfig: rest.TLSClientConfig{
			Insecure: true, // accept the test server's self-signed cert
		},
		Timeout: time.Second,
	}

	d, err := controller.NewEvalSuiteDetector(&cfgCopy, time.Millisecond)
	if err != nil {
		t.Fatalf("build detector: %v", err)
	}
	// Use a tiny backoff so the test can wait past it.
	d.FailureBackoff = 20 * time.Millisecond

	// First call: hits the stub server, fails.
	got := d.Installed()
	// On a cold failure the fallback is "installed" (true) so agents hold.
	if !got {
		t.Error("cold failure should return true (hold), not false (promote ungated)")
	}
	callsAfterFirst := calls.Load()
	if callsAfterFirst == 0 {
		t.Fatal("first call did not reach the server")
	}

	// Second through sixth calls: should NOT hit the server (within the backoff),
	// and must all return true (the cold-failure fallback).
	for i := 0; i < 5; i++ {
		if got := d.Installed(); !got {
			t.Errorf("call %d during backoff returned false; cold-backoff must return true", i+2)
		}
	}
	if c := calls.Load(); c != callsAfterFirst {
		t.Errorf("5 calls after the first made %d extra requests; the backoff is not respected "+
			"on a cold failure. Every reconcile would retry the discovery call", c-callsAfterFirst)
	}

	// Wait past the backoff, make the stub succeed, and verify a new query happens.
	time.Sleep(25 * time.Millisecond)
	succeed.Store(true)
	callsBeforeRetry := calls.Load()
	got = d.Installed()
	if calls.Load() == callsBeforeRetry {
		t.Error("after the backoff expired, no new query was made")
	}
	// The stub now returns no EvalSuite CRD, so Installed() should return false.
	if got {
		t.Error("after the stub started succeeding with no CRD, Installed() still returns true; " +
			"the new answer is not being used")
	}
}

func evalSuiteCRD(version string) *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "evalsuites.assayd.dev"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "assayd.dev",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: "evalsuites", Singular: "evalsuite", Kind: "EvalSuite", ListKind: "EvalSuiteList",
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type:                   "object",
						XPreserveUnknownFields: &preserve,
					},
				},
			}},
		},
	}
}

// B3 — detection asked for a GROUP-VERSION, so it was pinned to v1alpha1. When
// EvalSuite ships at v1beta1 the call still succeeds (Agent lives in v1alpha1),
// EvalSuite is simply absent from that version's list, and the detector returns
// a confident, cached "not installed". Every agent with declared gates then
// promotes ungated while the condition asserts EvalSuiteCRDAbsent.
//
// v1alpha1 -> v1beta1 is not hypothetical for an API in this repo; design 16
// pins no version.
func TestEvalSuiteDetectorFindsTheCRDAtAnyVersion(t *testing.T) {
	ctx := context.Background()
	ensureEvalSuiteAbsent(t)
	// Served at v1beta1 only — the shape this API will actually take.
	crd := evalSuiteCRD("v1beta1")
	if err := k8s.Create(ctx, crd); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("install CRD: %v", err)
	}
	t.Cleanup(func() { restoreGeneratedEvalSuiteCRD(t) })

	d, err := controller.NewEvalSuiteDetector(cfg, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("build detector: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if d.Installed() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("the detector did not find EvalSuite served at v1beta1. Version-pinned " +
		"detection fails OPEN on an API bump: every gated agent promotes ungated while " +
		"the condition claims the CRD is absent.")
}

// restoreGeneratedEvalSuiteCRD puts back the CRD envtest installed from
// config/crd, which a detector test replaced with a hand-built one of the same
// name. Leaving it absent made every later test that needs the generated
// schema depend on running before this one.
func restoreGeneratedEvalSuiteCRD(t *testing.T) {
	t.Helper()
	ensureEvalSuiteAbsent(t)
	installGeneratedEvalSuiteCRD(t)
}

// ensureEvalSuiteAbsent deletes the EvalSuite CRD and waits for discovery to
// stop reporting it. Deletion is asynchronous and discovery is cached by the
// API server, so returning as soon as Delete succeeds would leave the next test
// racing a CRD that is still being torn down.
func ensureEvalSuiteAbsent(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "evalsuites.assayd.dev"},
	}
	if err := k8s.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete EvalSuite CRD: %v", err)
	}
	probe, err := controller.NewEvalSuiteDetector(cfg, time.Nanosecond)
	if err != nil {
		t.Fatalf("build probe detector: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if !probe.Installed() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the EvalSuite CRD was still discoverable 30s after deletion")
}
