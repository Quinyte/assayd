// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
)

const (
	backendWriterPattern      = `\A[A-Za-z0-9][A-Za-z0-9._@:+/-]*\z`
	backendReviewVersion      = "authentication.k8s.io/v1"
	backendReviewKind         = "SelfSubjectReview"
	backendAttestationCM      = "assayd-tool-attestation"
	backendAttestationKey     = "token"
	backendAttestationPending = "lossPending"
	backendTokenPattern       = `\A[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[a-z2-7]{25}[aeimquy4]\z`
	backendVersion            = "agentgateway.dev/v1alpha1"
	backendKind               = "AgentgatewayBackend"
	backendName               = "mcp-tools"
	backendLabel              = "assayd.dev/tool-backend"
	backendSession            = "Stateless"
	backendTargetName         = "mcpserver"
	backendTargetHost         = "mcpserver.assayd-gateway.svc.cluster.local"
	backendTargetPort         = 8080
)

var (
	backendWriterName = regexp.MustCompile(backendWriterPattern)
	backendToken      = regexp.MustCompile(backendTokenPattern)
)

type backendSetup struct {
	ContextSlot string        `json:"context_slot"`
	Writer      backendWriter `json:"writer"`
	Attestation backendAttest `json:"attestation"`
	Backend     backendObject `json:"backend"`
	CreateOrder [2]string     `json:"create_order"`
}

type backendWriter struct {
	APIVersion       string    `json:"api_version"`
	Kind             string    `json:"kind"`
	UsernamePath     [3]string `json:"username_path"`
	ValuesPath       [3]string `json:"values_path"`
	Groups           []string  `json:"groups"`
	UsernamePattern  string    `json:"username_pattern"`
	ReservedPrefixes [2]string `json:"reserved_prefixes"`
}

type backendAttest struct {
	APIVersion     string `json:"api_version"`
	Kind           string `json:"kind"`
	NamespaceSlot  string `json:"namespace_slot"`
	Name           string `json:"name"`
	TokenKey       string `json:"token_key"`
	LossPendingKey string `json:"loss_pending_key"`
	TokenPattern   string `json:"token_pattern"`
}

type backendObject struct {
	APIVersion       string        `json:"api_version"`
	Kind             string        `json:"kind"`
	Namespace        string        `json:"namespace"`
	Name             string        `json:"name"`
	AttestationLabel string        `json:"attestation_label"`
	SessionRouting   string        `json:"session_routing"`
	StaticTarget     backendTarget `json:"static_target"`
}

type backendTarget struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// The handoff describes the checked procedure; it never supplies the program.
// Every member is required, including a present (not null) empty groups list.
func (c consumer) checkBackendSetup(p pathA) error {
	want := backendSetup{
		ContextSlot: p.ContextSlot,
		Writer: backendWriter{
			APIVersion: backendReviewVersion, Kind: backendReviewKind,
			UsernamePath: [3]string{"status", "userInfo", "username"},
			ValuesPath:   [3]string{"admission", "backendWriters", "users"},
			Groups:       []string{}, UsernamePattern: backendWriterPattern,
			ReservedPrefixes: [2]string{"system:", "kubeadm:"},
		},
		Attestation: backendAttest{
			APIVersion: "v1", Kind: "ConfigMap", NamespaceSlot: "OPERATOR_NS",
			Name: backendAttestationCM, TokenKey: backendAttestationKey, LossPendingKey: backendAttestationPending,
			TokenPattern: backendTokenPattern,
		},
		Backend: backendObject{
			APIVersion: backendVersion, Kind: backendKind, Namespace: p.GatewayValues.Namespace, Name: backendName,
			AttestationLabel: backendLabel, SessionRouting: backendSession,
			StaticTarget: backendTarget{backendTargetName, backendTargetHost, backendTargetPort},
		},
		CreateOrder: [2]string{"server-dry-run", "create"},
	}
	var got backendSetup
	if err := json.Unmarshal(c.BackendSetup, &got, json.RejectUnknownMembers(true)); err != nil || !reflect.DeepEqual(got, want) {
		return fmt.Errorf("invalid backend_setup: require the reviewed Backend procedure for Path A")
	}
	return nil
}

func runFloorBackend(ctx context.Context, dir string, supervised bool) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	p, err := c.readPathA()
	if err != nil {
		return "", err
	}
	if err := c.checkBackendSetup(p); err != nil {
		return "", err
	}
	return runOnFloor(ctx, c, p, argv, supervised, floorInstallStages{
		bindBackendWriter: true,
		afterInstall: func(r runner) (string, error) {
			return r.exerciseBackend(ctx, p.OperatorReady.Namespace, p.GatewayValues.Namespace)
		},
	})
}

func (r runner) readBackendWriter(ctx context.Context) (string, error) {
	const stage = "check Backend writer"
	out, err := r.authKube(ctx, stage, readTimeout, nil, "auth", "whoami", "-o", "json")
	if err != nil {
		return "", err
	}
	var review authv1.SelfSubjectReview
	if json.Unmarshal(out, &review) != nil || review.APIVersion != backendReviewVersion || review.Kind != backendReviewKind {
		return "", fmt.Errorf("%s: invalid SelfSubjectReview", stage)
	}
	user := review.Status.UserInfo.Username
	if !backendWriterName.MatchString(user) || strings.HasPrefix(user, "system:") || strings.HasPrefix(user, "kubeadm:") {
		return "", fmt.Errorf("%s: invalid SelfSubjectReview username for a narrow Backend writer", stage)
	}
	return user, nil
}

func (r runner) readBackendToken(ctx context.Context, ns string) (string, error) {
	const stage = "read Backend attestation"
	out, err := r.authKube(ctx, stage, readTimeout, nil, "-n", ns, "get", "configmap", backendAttestationCM, "-o", "json")
	if err != nil {
		return "", err
	}
	return parseBackendToken(out, ns)
}

func parseBackendToken(out []byte, ns string) (string, error) {
	const stage = "read Backend attestation"
	var cm corev1.ConfigMap
	if json.Unmarshal(out, &cm) != nil || cm.APIVersion != "v1" || cm.Kind != "ConfigMap" ||
		cm.Namespace != ns || cm.Name != backendAttestationCM {
		return "", fmt.Errorf("%s: invalid attestation ConfigMap", stage)
	}
	if _, pending := cm.Data[backendAttestationPending]; pending {
		return "", fmt.Errorf("%s: lossPending is present", stage)
	}
	token := cm.Data[backendAttestationKey]
	if !backendToken.MatchString(token) {
		return "", fmt.Errorf("%s: missing or malformed token", stage)
	}
	return token, nil
}

func (r runner) exerciseBackend(ctx context.Context, operatorNS, gatewayNS string) (string, error) {
	token, err := r.readBackendToken(ctx, operatorNS)
	if err != nil {
		return "", err
	}
	manifest := backendManifest(gatewayNS, token)
	// Neither write returns a manifest or kubectl diagnostic to the caller.
	if _, err := r.authKube(ctx, "Backend server dry run", readTimeout, strings.NewReader(manifest), "create", "--dry-run=server", "-f", "-"); err != nil {
		return "", err
	}
	if _, err := r.authKube(ctx, "create Backend", readTimeout, strings.NewReader(manifest), "create", "-f", "-"); err != nil {
		return "", err
	}
	return fmt.Sprintf("release floor: server dry run and create succeeded for Backend %s/%s; readiness and MCP traffic not checked\n", gatewayNS, backendName), nil
}

func backendManifest(gatewayNS, token string) string {
	return fmt.Sprintf(`apiVersion: %s
kind: %s
metadata:
  name: %s
  namespace: %s
  labels:
    %s: %q
spec:
  mcp:
    sessionRouting: %s
    targets:
    - name: %s
      static:
        host: %s
        port: %d
`, backendVersion, backendKind, backendName, gatewayNS, backendLabel, token,
		backendSession, backendTargetName, backendTargetHost, backendTargetPort)
}
