// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	json "encoding/json/v2"
	"fmt"
	"slices"
)

const pathAGateway = `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: assayd
  namespace: assayd-gateway
spec:
  gatewayClassName: agentgateway
  listeners:
  - name: http
    port: 8080
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Selector
        selector:
          matchLabels:
            assayd.dev/run-namespace: "true"
  - name: tools
    port: 8081
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
`

type gatewayValues struct {
	Enabled    bool   `json:"enabled"`
	Managed    *bool  `json:"managed"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	ServingURL string `json:"servingUrl"`
	URL        string `json:"url"`
}

type operatorReady struct {
	Namespace      string `json:"namespace"`
	Selector       string `json:"selector"`
	Condition      string `json:"condition"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	PollSeconds    int    `json:"poll_seconds"`
}

type pathAStep struct {
	Argv  []string `json:"argv"`
	Stdin string   `json:"stdin"`
}

type pathA struct {
	ContextSlot     string        `json:"context_slot"`
	ReleaseNS       string        `json:"release_namespace"`
	Setup           []pathAStep   `json:"setup"`
	GatewayManifest string        `json:"gateway_manifest"`
	GatewayValues   gatewayValues `json:"gateway_values"`
	OperatorReady   operatorReady `json:"operator_ready"`
}

// Recognize only the single launcher contract compiled by release-pin. In
// particular, no handoff field can select a new command, flag or manifest.
func (c consumer) readPathA() (pathA, error) {
	var p pathA
	if err := json.Unmarshal(c.PathA, &p, json.RejectUnknownMembers(true)); err != nil || p.ContextSlot != "CONTEXT" || p.ReleaseNS != "default" {
		return p, fmt.Errorf("invalid Path A data: require the explicit context slot and default release namespace")
	}
	var index, manifest string
	if json.Unmarshal(c.Record.ImageDigest, &index) != nil || json.Unmarshal(c.AMD64Digest, &manifest) != nil ||
		!digest.MatchString(index) || !digest.MatchString(manifest) {
		return p, fmt.Errorf("missing or invalid verified image descriptors")
	}
	if p.GatewayManifest != pathAGateway {
		return p, fmt.Errorf("invalid Path A Gateway fixture")
	}
	const gatewayHost = "http://assayd.assayd-gateway.svc.cluster.local"
	v := p.GatewayValues
	if !v.Enabled || v.Managed == nil || *v.Managed || v.Namespace != "assayd-gateway" || v.Name != "assayd" ||
		v.ServingURL != gatewayHost+":8080" || v.URL != gatewayHost+":8081" {
		return p, fmt.Errorf("invalid Path A Gateway values")
	}
	if p.OperatorReady != (operatorReady{"assayd-system", "app.kubernetes.io/component=agent-operator", "Ready", 300, 2}) {
		return p, fmt.Errorf("invalid Path A operator readiness rule")
	}
	const ctx = "{CONTEXT}"
	want := []pathAStep{
		{Argv: []string{"kubectl", "--context", ctx, "apply", "-f", "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.6.3/standard-install.yaml"}},
		{Argv: []string{"helm", "--kube-context", ctx, "upgrade", "--install", "agentgateway-crds", "oci://ghcr.io/agentgateway/charts/agentgateway-crds", "--version", "1.8.1", "-n", "agentgateway", "--create-namespace"}},
		{Argv: []string{"helm", "--kube-context", ctx, "upgrade", "--install", "agentgateway", "oci://ghcr.io/agentgateway/charts/agentgateway", "--version", "1.8.1", "-n", "agentgateway", "--wait", "--timeout", "5m"}},
		{Argv: []string{"kubectl", "--context", ctx, "create", "namespace", "assayd-gateway"}},
		{Argv: []string{"kubectl", "--context", ctx, "label", "namespace", "assayd-gateway", "pod-security.kubernetes.io/enforce=baseline", "pod-security.kubernetes.io/enforce-version=latest"}},
		{Argv: []string{"kubectl", "--context", ctx, "apply", "-f", "-"}, Stdin: "gateway_manifest"},
		{Argv: []string{"kubectl", "--context", ctx, "-n", "assayd-gateway", "wait", "--for=condition=Programmed", "gateway/assayd", "--timeout=180s"}},
		{Argv: []string{"kubectl", "--context", ctx, "-n", "assayd-gateway", "wait", "--for=create", "deploy/assayd", "--timeout=120s"}},
		{Argv: []string{"kubectl", "--context", ctx, "-n", "assayd-gateway", "rollout", "status", "deploy/assayd", "--timeout=300s"}},
	}
	if len(p.Setup) != len(want) {
		return p, fmt.Errorf("invalid Path A setup: expected %d ordered steps", len(want))
	}
	for i, step := range p.Setup {
		if step.Stdin != want[i].Stdin || !slices.Equal(step.Argv, want[i].Argv) {
			return p, fmt.Errorf("invalid Path A setup step %d", i+1)
		}
	}
	return p, nil
}
