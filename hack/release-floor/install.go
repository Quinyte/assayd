// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/Quinyte/assayd/hack/release-operator/diagnostic"
	"github.com/Quinyte/assayd/internal/releaserow"
)

const (
	floorServer  = "v1.33.7"
	floorImage   = "kindest/node:v1.33.7@sha256:d26ef333bdb2cbe9862a0f7c3803ecc7b4303d8cea8e814b481b09949d353040"
	floorKubectl = "v1.33.13"
)

func runFloorInstall(ctx context.Context, dir string, supervised bool) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	p, err := c.readPathA()
	if err != nil {
		return "", err
	}
	return runOnFloor(ctx, c, p, argv, supervised, floorInstallStages{})
}

type floorInstallStages struct {
	bindBackendWriter bool
	afterInstall      func(runner) (string, error)
}

func runOnFloor(ctx context.Context, c consumer, p pathA, argv []string, supervised bool, stages floorInstallStages) (string, error) {
	return withRunner(supervised, func(r *runner) (string, error) {
		identity, err := r.prepareFloorInstall(ctx)
		if err != nil {
			return "", err
		}
		return r.withCluster(ctx, floorImage, c.checkArchive, func(nodeID string) (string, error) {
			if _, err := r.checkFloorCluster(ctx, nodeID); err != nil {
				return "", err
			}
			var writer string
			if stages.bindBackendWriter {
				writer, err = r.readBackendWriter(ctx)
				if err != nil {
					return "", err
				}
			}
			installed, err := r.exerciseFloorInstall(ctx, c, p, argv, identity, writer)
			if err != nil {
				return "", err
			}
			var additional string
			if stages.afterInstall != nil {
				additional, err = stages.afterInstall(*r)
				if err != nil {
					return "", err
				}
			}
			return installed + additional + fmt.Sprintf("release floor: confirmed kind cluster %s absent after cleanup\n", r.name), nil
		})
	})
}

func (r runner) prepareFloorInstall(ctx context.Context) (string, error) {
	return r.preparePositiveInstall(ctx, floorKubectl)
}

func (r runner) preparePositiveInstall(ctx context.Context, kubectlVersion string) (string, error) {
	if err := r.checkTools(ctx); err != nil {
		return "", err
	}
	if err := r.checkKubectl(ctx, kubectlVersion); err != nil {
		return "", err
	}
	identity, err := localTool("release-operator")
	if err != nil {
		return "", err
	}
	// The checker starts kubectl by name. Give it only the same pinned
	// kubectl we use, not the launcher's search path or credentials.
	if err := os.Symlink(r.kubectl, filepath.Join(r.workdir, "bin", "kubectl")); err != nil {
		return "", err
	}
	return identity, nil
}

func (r runner) checkFloorCluster(ctx context.Context, nodeID string) (releaserow.KindAPITarget, error) {
	target, err := r.kindAPITarget(ctx, nodeID)
	if err != nil {
		return target, err
	}
	return target, r.checkServer(ctx, floorServer)
}

func (r runner) checkKubectl(ctx context.Context, want string) error {
	out, err := r.command(ctx, readTimeout, r.kubectl, "version", "--client", "-o", "json")
	if err != nil {
		return fmt.Errorf("read kubectl client version: %w", err)
	}
	var version struct {
		ClientVersion struct {
			GitVersion string `json:"gitVersion"`
		} `json:"clientVersion"`
	}
	if err := json.Unmarshal(out, &version); err != nil || version.ClientVersion.GitVersion != want {
		return fmt.Errorf("expected kubectl %s", want)
	}
	return nil
}

// The pinned kind Docker provider publishes the API on its single control
// plane's loopback port. Validate the exported context and endpoint before
// either Kubernetes client gets to use that kubeconfig. Do not log its data.
func (r runner) kindAPITarget(ctx context.Context, nodeID string) (releaserow.KindAPITarget, error) {
	out, err := r.command(ctx, readTimeout, r.docker, "container", "port", nodeID, "6443/tcp")
	if err != nil {
		return releaserow.KindAPITarget{}, fmt.Errorf("read owned kind API port: %w", err)
	}
	addr, err := netip.ParseAddrPort(strings.TrimSpace(string(out)))
	if err != nil {
		return releaserow.KindAPITarget{}, fmt.Errorf("expected one loopback API port on the owned kind node")
	}
	return releaserow.ReadKindAPITarget(r.kubeconfig, "kind-"+r.name, addr)
}

func (r runner) setupPathA(ctx context.Context, p pathA) error {
	// Durations include client startup, API discovery and the documented wait.
	stages := [...]struct {
		name    string
		seconds int
	}{
		{"apply Gateway API CRDs", 90}, {"install agentgateway CRDs", 360}, {"install agentgateway controller", 360},
		{"create Gateway namespace", 30}, {"label Gateway namespace", 30}, {"apply Gateway", 30},
		{"wait for Gateway Programmed", 190}, {"wait for Gateway Deployment creation", 130}, {"wait for Gateway Deployment rollout", 310},
	}
	for i, step := range p.Setup {
		stage := stages[i]
		var stdin io.Reader
		if step.Stdin == "gateway_manifest" {
			stdin = strings.NewReader(p.GatewayManifest)
		}
		binary, args := r.kubectl, append(r.kubeArgs(fmt.Sprintf("%ds", stage.seconds)), step.Argv[3:]...)
		if step.Argv[0] == "helm" {
			binary, args = r.helm, append([]string{"--kube-context", "kind-" + r.name}, step.Argv[3:]...)
		}
		if _, err := r.commandWithInput(ctx, time.Duration(stage.seconds)*time.Second, stdin, binary, args...); err != nil {
			return fmt.Errorf("%s: %w", stage.name, err)
		}
	}
	return nil
}

func (r runner) exerciseFloorInstall(ctx context.Context, c consumer, p pathA, argv []string, identity, backendWriter string) (string, error) {
	result, err := r.installVerifiedOperator(ctx, c, p, argv, identity, backendWriter, false)
	if err != nil {
		return "", err
	}
	return floorInstallEvidence(c, result), nil
}

func floorInstallEvidence(c consumer, result []byte) string {
	return fmt.Sprintf("release floor: installed %s %s on %s; Gateway rolled out\noperator identity: %s\n",
		c.Record.Tag, c.Record.ChartDigest, floorServer, bytes.TrimSpace(result))
}

func reviewedInstallValues(gateway gatewayValues, backendWriter, profile string) ([]byte, error) {
	admission := map[string]map[string][]string{
		"apiKeyWriters": {"groups": {floorSystemWriterGroup, floorKindWriterGroup}},
	}
	if backendWriter != "" {
		admission["backendWriters"] = map[string][]string{"users": {backendWriter}, "groups": {}}
	}
	return json.Marshal(struct {
		Gateway   gatewayValues                  `json:"gateway"`
		Profile   string                         `json:"profile,omitempty"`
		Admission map[string]map[string][]string `json:"admission"`
	}{gateway, profile, admission})
}

func (r runner) installVerifiedOperator(ctx context.Context, c consumer, p pathA, argv []string, identity, backendWriter string, trackContainer bool) ([]byte, error) {
	values, err := reviewedInstallValues(p.GatewayValues, backendWriter, "")
	if err != nil {
		return nil, fmt.Errorf("encode reviewed values: %w", err)
	}
	if err := r.setupPathA(ctx, p); err != nil {
		return nil, err
	}
	args, err := r.installArgs(c, argv, p.ReleaseNS, string(values))
	if err != nil {
		return nil, err
	}
	if _, err := r.command(ctx, 6*time.Minute, r.helm, args...); err != nil {
		return nil, fmt.Errorf("install verified chart: %w", err)
	}
	if err := r.checkDeployed(ctx, c, p.ReleaseNS); err != nil {
		return nil, err
	}
	if err := r.waitOperator(ctx, p.OperatorReady); err != nil {
		return nil, err
	}
	result, err := r.readOperatorIdentity(ctx, identity, c.dir, p.OperatorReady.Namespace, trackContainer)
	if err != nil {
		return nil, fmt.Errorf("verify running operator identity: %w", err)
	}
	return result, nil
}

func (r runner) readOperatorIdentity(ctx context.Context, identity, dir, namespace string, trackContainer bool) ([]byte, error) {
	args := []string{dir, r.kubeconfig, "kind-" + r.name, namespace, "--owned-kubeconfig-dir"}
	if trackContainer {
		args = append(args, "--track-container")
	}
	out, err := r.command(ctx, 65*time.Second, identity, args...)
	// Only this launcher-built helper uses the failure line. Never forward
	// raw stderr, including when the helper fails outside its identity checks.
	var exit *exec.ExitError
	if len(out) == 0 && errors.As(err, &exit) && exit.ExitCode() == 1 {
		if category, ok := diagnostic.ParseStderr(exit.Stderr); ok {
			err = fmt.Errorf("%s: %w", category, err)
		}
	}
	return out, err
}

func (r runner) checkDeployed(ctx context.Context, c consumer, ns string) error {
	data, err := r.command(ctx, readTimeout, r.helm, "--kube-context", "kind-"+r.name,
		"list", "--all-namespaces", "--all", "--filter", "^assayd$", "-o", "json")
	if err != nil {
		return fmt.Errorf("read deployed assayd release: %w", err)
	}
	type release struct {
		Name       string `json:"name"`
		Namespace  string `json:"namespace"`
		Status     string `json:"status"`
		Chart      string `json:"chart"`
		Revision   string `json:"revision"`
		AppVersion string `json:"app_version"`
	}
	var list []release
	version := strings.TrimPrefix(c.Record.Tag, "v")
	want := release{Name: "assayd", Namespace: ns, Status: "deployed", Chart: "assayd-" + version, Revision: "1", AppVersion: version}
	if err := json.Unmarshal(data, &list); err != nil || len(list) != 1 || list[0] != want {
		return fmt.Errorf("expected one deployed assayd release in %s at revision 1 with chart and app version %s", ns, version)
	}
	return nil
}

func (r runner) waitOperator(ctx context.Context, rule operatorReady) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(rule.TimeoutSeconds)*time.Second)
	defer cancel()
	for {
		data, err := r.kube(ctx, "-n", rule.Namespace, "get", "pods", "-l", rule.Selector, "-o", "json")
		if err != nil {
			return fmt.Errorf("read operator readiness: %w", err)
		}
		var pods corev1.PodList
		if err := json.Unmarshal(data, &pods); err != nil || (pods.Kind != "List" && pods.Kind != "PodList") || pods.Items == nil {
			return fmt.Errorf("read operator readiness: invalid Pod list")
		}
		for _, pod := range pods.Items {
			if pod.Namespace != rule.Namespace || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
				continue
			}
			count, ready := 0, false
			for _, condition := range pod.Status.Conditions {
				if string(condition.Type) == rule.Condition {
					count++
					ready = condition.Status == corev1.ConditionTrue
				}
			}
			if count == 1 && ready {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for Ready operator: %w", ctx.Err())
		case <-time.After(time.Duration(rule.PollSeconds) * time.Second):
		}
	}
}
