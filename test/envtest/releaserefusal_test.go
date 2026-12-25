// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/releaserow"
	"github.com/Quinyte/assayd/internal/revision"
)

// releaseRefusalCreate refuses one Deployment create with the error the release
// gate's own admission policy produces.
type releaseRefusalCreate struct {
	client.Client
	at types.NamespacedName
}

func (c releaseRefusalCreate) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if dep, ok := obj.(*appsv1.Deployment); ok && client.ObjectKeyFromObject(dep) == c.at {
		return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, dep.Name,
			fmt.Errorf("ValidatingAdmissionPolicy '%s' with binding '%s' denied request: %s",
				releaserow.RefusalPolicyName, releaserow.RefusalBindingName, releaserow.RefusalPolicyMessage))
	}
	return c.Client.Create(ctx, obj, opts...)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) contents() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.buf.Bytes())
}

// TestTheReleaseGateReadsThisOperatorsRefusal feeds the release gate what this
// operator logs and reports for a refused Deployment. The gate itself runs only
// on a pushed tag. Its own tests use a written copy of the log line, so they
// stayed green when the operator's wording changed and v0.9.0-rc.1 failed there.
func TestTheReleaseGateReadsThisOperatorsRefusal(t *testing.T) {
	ns := newNamespace(t)
	a := noneAgent(t, ns, releaserow.RefusalAgentName)
	key := types.NamespacedName{Namespace: runNS(ns),
		Name: controller.WorkloadName(a.Name, revision.MustHash(a.Spec))}

	logs := &lockedBuffer{}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)},
		Cache:      testCache(t),
		// The operator binary's logger, which writes JSON.
		Logger: zap.New(zap.UseFlagOptions(&zap.Options{Development: false}), zap.WriteTo(logs)),
	})
	if err != nil {
		t.Fatal(err)
	}
	r, err := controller.NewAgentReconciler(releaseRefusalCreate{Client: mgr.GetClient(), at: key}, mgr.GetAPIReader(),
		mgr.GetScheme(), operatorNamespace, func() bool { return false }, labelAuthorityPresent,
		controller.InjectedEnvConfig{}, controller.GatewayConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	startStoppable(t, mgr)

	// The gate accepts only its own fixture's namespace, which a second run of
	// this test could not create again.
	asFixture := func(data []byte) []byte {
		return bytes.ReplaceAll(data, []byte(`"namespace":"`+ns+`"`), []byte(`"namespace":"`+releaserow.RefusalAgentNamespace+`"`))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	refused := false
	_, err = releaserow.WitnessWorkloadRefusal(ctx, a.UID, a.Generation,
		func(ctx context.Context) (s releaserow.WorkloadRefusalSample, err error) {
			var live assaydv1alpha1.Agent
			if err := k8s.Get(ctx, client.ObjectKeyFromObject(a), &live); err != nil {
				return s, err
			}
			live.SetGroupVersionKind(assaydv1alpha1.GroupVersion.WithKind("Agent"))
			if refused {
				// Only a gate that recognized the refusal compares the Agent with
				// the one it saw then, so this ends the test without its minute of
				// observation.
				live.ResourceVersion += "0"
			}
			c := condition(&live, assaydv1alpha1.CondReady)
			refused = c != nil && c.Reason == "WorkloadRejected"
			if s.Agent, err = json.Marshal(&live); err != nil {
				return s, err
			}
			s.Agent = asFixture(s.Agent)
			s.Deployments = []byte(`{"kind":"DeploymentList","apiVersion":"apps/v1","metadata":{},"items":[]}`)
			s.OperatorLog = asFixture(logs.contents())
			return s, nil
		},
		func(context.Context) error { return fmt.Errorf("lifted a refusal that was not observed") },
		func(context.Context) (releaserow.WorkloadRefusalSample, error) {
			return releaserow.WorkloadRefusalSample{}, fmt.Errorf("read a recovery that did not start")
		})
	if err == nil || !strings.Contains(err.Error(), "refused Agent changed during observation") {
		t.Fatalf("the release gate does not recognize this operator's refused Deployment (%v); update "+
			"internal/releaserow with the operator's log line and conditions. Operator log:\n%s", err, logs.contents())
	}
}
