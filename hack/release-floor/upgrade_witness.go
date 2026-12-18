// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/releaserow"
)

type upgradeFixture struct {
	agentUID types.UID
	backend  mcpAttestedBackend
	keySet   corev1.ConfigMap
	keys     [3]string
}

func (install mcpFloorInstall) createUpgradeFixture(ctx context.Context, r runner) (upgradeFixture, error) {
	var f upgradeFixture
	p, a := install.path, install.upgrade.auth
	var err error
	f.backend, err = r.createMCPBackend(ctx, p.OperatorReady.Namespace, p.GatewayValues.Namespace)
	if err != nil {
		return f, err
	}
	f.agentUID, err = install.proxy.create(ctx, r, false)
	if err != nil {
		return f, err
	}
	if err := r.waitAuth(ctx, "wait for upgrade Agent run namespace", a.Namespace, "namespace/"+a.KeySet.Namespace, "create", 120); err != nil {
		return f, err
	}
	if err := r.checkKeyWriter(ctx, a.Whoami); err != nil {
		return f, err
	}
	service, err := r.authService(ctx, p.GatewayValues, a)
	if err != nil {
		return f, err
	}
	if service != p.GatewayValues.Name {
		return f, fmt.Errorf("serving Service does not match the reviewed Gateway")
	}
	var allowed, other [32]byte
	rand.Read(allowed[:])
	rand.Read(other[:])
	if allowed == other {
		return f, fmt.Errorf("generate two distinct upgrade API keys")
	}
	f.keys = [3]string{"", fmt.Sprintf("%x", allowed), fmt.Sprintf("%x", other)}
	body, err := a.hashKeySet(f.keys[1], f.keys[2])
	if err != nil {
		return f, err
	}
	if json.Unmarshal(body, &f.keySet) != nil {
		return f, fmt.Errorf("decode reviewed upgrade API-key source")
	}
	uid, err := r.createMCPObject(ctx, "upgrade API-key source", f.keySet.TypeMeta, f.keySet.ObjectMeta, &f.keySet)
	if err != nil {
		return f, err
	}
	f.keySet.UID = uid
	return f, nil
}

func (f upgradeFixture) checkKeys(ctx context.Context, r runner) error {
	want := f.keySet
	data, err := r.authKube(ctx, "read original upgrade API-key source", readTimeout, nil,
		"-n", want.Namespace, "get", "configmap/"+want.Name, "-o", "json")
	if err != nil {
		return err
	}
	var live corev1.ConfigMap
	if json.Unmarshal(data, &live) != nil || live.TypeMeta != want.TypeMeta || !mcpObjectMatches(live.ObjectMeta, want.Namespace, want.Name, want.UID) ||
		!maps.Equal(live.Data, want.Data) || !maps.Equal(live.Labels, want.Labels) || len(live.BinaryData) != 0 {
		return fmt.Errorf("original upgrade API-key source changed")
	}
	return nil
}

type upgradeSnapshot struct {
	agent       assaydv1alpha1.Agent
	publication mcpPublication
	serving     upgradeServingPublication
}

func (s upgradeSnapshot) sameAgent(other upgradeSnapshot) bool {
	a, b := s.agent, other.agent
	return a.UID == b.UID && a.Generation == b.Generation && reflect.DeepEqual(a.Spec, b.Spec) &&
		a.Status.ActiveRevisionDigest == b.Status.ActiveRevisionDigest
}

func (install mcpFloorInstall) exerciseUpgradeWitnesses(ctx context.Context, r runner, nodeID string, old releaserow.RefusalOperator, checkFixture func(context.Context) error) (string, error) {
	u, p := install.upgrade, install.path
	f, err := install.createUpgradeFixture(ctx, r)
	if err != nil {
		return "", err
	}
	before, oldTraffic, err := install.upgradeTraffic(ctx, r, nodeID, "before", u.baseline, old, f, checkFixture)
	if err != nil {
		return "", fmt.Errorf("before upgrade: %w", err)
	}
	beforeRevision, err := r.upgradeRevision(ctx, u.recipes, p.ReleaseNS, u.baseline, 1)
	if err != nil {
		return "", err
	}
	change, err := install.applyUpgrade(ctx, r, beforeRevision)
	if err != nil {
		return "", err
	}
	afterRevision, err := r.upgradeRevision(ctx, u.recipes, p.ReleaseNS, install.consumer, beforeRevision+1)
	if err != nil {
		return "", err
	}
	current, err := install.upgradeOperatorIdentity(ctx, r, install.consumer)
	if err != nil {
		return "", err
	}
	if !newUpgradeOperator(old, current) {
		return "", fmt.Errorf("upgrade did not replace the current ReplicaSet, Ready operator Pod and runtime image on the same Deployment")
	}
	// The rollout identity checker excludes terminating old Pods from its
	// verdict. Do not overlap the target's data-plane witnesses with one.
	if err := r.waitAuth(ctx, "prove old operator Pod deletion", p.OperatorReady.Namespace, "pod/"+old.Pod, "delete", 120); err != nil {
		return "", err
	}
	after, newTraffic, err := install.upgradeTraffic(ctx, r, nodeID, "after", install.consumer, current, f, checkFixture)
	if err != nil {
		return "", fmt.Errorf("after upgrade: %w", err)
	}
	if !before.sameAgent(after) || before.publication.gateway != after.publication.gateway {
		return "", fmt.Errorf("upgrade changed the original Agent UID/spec/generation/active digest or Gateway identity")
	}
	if before.publication.status.RouteUID != after.publication.status.RouteUID || before.publication.status.PolicyUID != after.publication.status.PolicyUID {
		return "", fmt.Errorf("upgrade changed the original MCP Tool Route or Policy UID")
	}
	if before.serving.identity != after.serving.identity {
		return "", fmt.Errorf("upgrade changed the original A2A serving Route, active-revision Service or auth Policy UID")
	}
	return fmt.Sprintf("release upgrade: %s -> %s on %s; same Gateway, Backend, hashed key set, A2A serving Route/Service/auth Policy, MCP Tool Route/Policy and Agent %s/%s UID=%s generation=%d activeRevisionDigest=%s\n"+
		"before: Helm revision %d; operator Pod UID=%s current RS UID=%s imageID=%s chart=%s\n%s%s"+
		"after: Helm revision %d; operator Pod UID=%s current RS UID=%s imageID=%s chart=%s\n%s",
		u.baseline.Record.Tag, install.consumer.Record.Tag, upgradeServer, before.agent.Namespace, before.agent.Name, before.agent.UID,
		before.agent.Generation, before.agent.Status.ActiveRevisionDigest,
		beforeRevision, old.PodUID, old.ReplicaSetUID, old.ImageID, u.baseline.Record.ChartDigest, oldTraffic, change,
		afterRevision, current.PodUID, current.ReplicaSetUID, current.ImageID, install.consumer.Record.ChartDigest, newTraffic), nil
}

func (install mcpFloorInstall) upgradeTraffic(ctx context.Context, r runner, nodeID, phase string, c consumer,
	op releaserow.RefusalOperator, f upgradeFixture, checkFixture func(context.Context) error,
) (upgradeSnapshot, string, error) {
	var empty upgradeSnapshot
	p, tool := install.path, *install.proxy
	gw := controller.GatewayConfig{Namespace: p.GatewayValues.Namespace, Name: p.GatewayValues.Name, HostnameSuffix: "assayd.internal"}
	if _, err := tool.wait(ctx, r, f.agentUID); err != nil {
		return empty, "", err
	}
	client := "assayd-upgrade-" + phase
	checkClient, err := r.readyMCPClient(ctx, gw.Namespace, client)
	if err != nil {
		return empty, "", err
	}
	observe := func(ctx context.Context) (upgradeSnapshot, error) {
		if err := r.checkMCPNode(ctx, nodeID); err != nil {
			return empty, err
		}
		if err := r.checkMCPAttestation(ctx, p.OperatorReady.Namespace, f.backend.token); err != nil {
			return empty, err
		}
		if err := f.checkKeys(ctx, r); err != nil {
			return empty, err
		}
		a, err := tool.read(ctx, r, f.agentUID)
		if err != nil {
			return empty, err
		}
		auth := a.Status.Auth
		if !tool.ready(a) || auth == nil || auth.Mode != "apikey" || auth.Transaction != nil || auth.KeySourceEmpty {
			return empty, fmt.Errorf("expected current Ready, passed gate, served API-key mode and applied ToolPolicy")
		}
		pub, err := r.mcpToolPublication(ctx, gw, a, f.backend)
		if err != nil {
			return empty, err
		}
		serving, err := r.upgradeServingPublication(ctx, gw, a)
		if err != nil {
			return empty, err
		}
		if err := checkClient(ctx); err != nil {
			return empty, err
		}
		return upgradeSnapshot{a, pub, serving}, checkFixture(ctx)
	}
	checkOperator := func() error {
		current, err := install.upgradeOperatorIdentity(ctx, r, c)
		if err != nil {
			return err
		}
		if current != op {
			return fmt.Errorf("verified operator container changed within the %s upgrade witness", phase)
		}
		return nil
	}
	if err := checkOperator(); err != nil {
		return empty, "", err
	}
	before, err := observe(ctx)
	if err != nil {
		return empty, "", err
	}
	check := func(ctx context.Context) error {
		current, err := observe(ctx)
		if err != nil {
			return err
		}
		if before.serving != current.serving {
			return fmt.Errorf("A2A serving or auth publication changed across probes")
		}
		if !before.sameAgent(current) || before.publication != current.publication {
			return fmt.Errorf("upgrade witness %s: Agent, Gateway or tool publication changed", phase)
		}
		return nil
	}
	a := install.upgrade.auth
	// The probe Pod lives in the Gateway namespace; the Host and the expected
	// echo name remain bound to the persisted Agent.
	a.Namespace, a.Client.Pod = gw.Namespace, client
	auth, err := r.probeAuth(ctx, a, p.GatewayValues.ServingURL+a.Request.Path, f.keys, 2*time.Minute)
	if err != nil {
		return empty, "", err
	}
	// Close the auth bracket before making tool RPCs. A same-name successor
	// that also returns 401/200/403 does not prove the original route served.
	if err := check(ctx); err != nil {
		return empty, "", err
	}
	wire, err := releaserow.ProxiedMCPFixtureWitness(ctx, r.mcpCurl(gw.Namespace, client), mcpInitializeWindow, check)
	if err != nil {
		return empty, "", err
	}
	if err := check(ctx); err != nil {
		return empty, "", err
	}
	if err := checkOperator(); err != nil {
		return empty, "", err
	}
	return before, auth + "ToolPolicyApplied=True/ToolBindingComplete; " + wire, nil
}
