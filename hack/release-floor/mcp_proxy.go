// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	stdjson "encoding/json"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/controller"
	"github.com/Quinyte/assayd/internal/releaserow"
	"github.com/Quinyte/assayd/internal/revision"
)

const (
	mcpToolNamespace     = "demo"
	mcpToolAgentName     = "release-mcp"
	mcpAllowedTool       = "echo_text"
	mcpProxyClient       = "assayd-mcp-proxy"
	mcpToolsPort         = 8081
	mcpAttestationWindow = 2 * time.Minute
	mcpPublicationWindow = 5 * time.Minute
	mcpInitializeWindow  = 15 * time.Second
	mcpConvergencePoll   = 2 * time.Second
)

type mcpToolAgent struct {
	agent  assaydv1alpha1.Agent
	suite  assaydv1alpha1.EvalSuite
	eval   evalSuiteExpectation
	digest string
}

func runFloorMCPProxy(ctx context.Context, dir, checkout, socket string, supervised bool) (string, error) {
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
	a, err := c.readSmokeAuth()
	if err != nil {
		return "", err
	}
	tool, err := reviewedMCPToolAgent(a)
	if err != nil {
		return "", err
	}
	return runMCP(ctx, checkout, socket, supervised, &mcpFloorInstall{consumer: c, path: p, argv: argv, proxy: &tool})
}

func reviewedMCPToolAgent(a smokeAuth) (mcpToolAgent, error) {
	var tool mcpToolAgent
	var err error
	tool.eval, err = reviewedEvalSuite(a.Fixtures[0])
	if err != nil {
		return tool, err
	}
	if yaml.UnmarshalStrict([]byte(a.Fixtures[0].Manifest), &tool.suite) != nil ||
		yaml.UnmarshalStrict([]byte(a.Fixtures[1].Manifest), &tool.agent) != nil || tool.agent.Spec.Runtime == nil {
		return tool, fmt.Errorf("decode reviewed MCP Agent fixtures")
	}
	// Only the good pinned runtime and suite are reused. The standalone MCP
	// diagnostic never touches the echo Agent, its candidate or its key set.
	tool.suite.Namespace = mcpToolNamespace
	tool.agent.Namespace = mcpToolNamespace
	tool.agent.Name = mcpToolAgentName
	runtime := tool.agent.Spec.Runtime
	runtime.Port, runtime.Replicas = 8080, 1
	runtime.Env = []corev1.EnvVar{{Name: "AGENT_NAME", Value: mcpToolAgentName}}
	tool.agent.Spec.Tools = []assaydv1alpha1.ToolBinding{{
		Name: "mcp", BackendRef: &assaydv1alpha1.ToolBackendRef{Name: backendName}, AllowedTools: []string{mcpAllowedTool},
	}}
	tool.digest, err = revision.Digest(tool.agent.Spec, revision.Resolved{})
	return tool, err
}

// Suppress all child output. A named projection handles the initially absent
// ConfigMap or token; only after it signals publication do we take the full
// snapshot. No operator log, list/watch permission, or retry of an invalid
// snapshot/dry run is needed.
func (r runner) waitMCPAttestation(ctx context.Context, ns string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpAttestationWindow)
	defer cancel()
	for {
		signal, err := r.mcpKube(ctx, ns, "wait for Backend attestation publication", readTimeout, nil,
			"get", "configmap", backendAttestationCM, "--ignore-not-found", "-o", "jsonpath={.data.token}")
		if err != nil {
			return "", err
		}
		if len(signal) != 0 {
			snapshot, err := r.mcpKube(ctx, ns, "read Backend attestation", readTimeout, nil,
				"get", "configmap", backendAttestationCM, "-o", "json")
			if err != nil {
				return "", err
			}
			return parseBackendToken(snapshot, ns)
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("wait for Backend attestation publication: %w", ctx.Err())
		case <-time.After(mcpConvergencePoll):
		}
	}
}

// The bracket rechecks compare only the current token and absence of the
// loss marker. They never refresh the full snapshot used for the Backend write.
func (r runner) checkMCPAttestation(ctx context.Context, ns, token string) error {
	const projection = `go-template={{range $key, $value := .data}}{{if eq $key "token"}}{{$value}}{{else if eq $key "lossPending"}}!{{end}}{{end}}`
	out, err := r.mcpKube(ctx, ns, "recheck MCP Backend attestation", readTimeout, nil,
		"get", "configmap", backendAttestationCM, "-o", projection)
	if err != nil {
		return err
	}
	if string(out) != token {
		return fmt.Errorf("MCP Backend attestation changed or lossPending appeared")
	}
	return nil
}

const mcpBackendResource = "agentgatewaybackends.agentgateway.dev/" + backendName

type mcpAttestedBackend struct {
	uid   types.UID
	token string
}

func (r runner) createMCPBackend(ctx context.Context, operatorNS, ns string) (mcpAttestedBackend, error) {
	var approved mcpAttestedBackend
	token, err := r.waitMCPAttestation(ctx, operatorNS)
	if err != nil {
		return approved, err
	}
	manifest := backendManifest(ns, token)
	if _, err := r.mcpKube(ctx, ns, "Backend server dry run", readTimeout, strings.NewReader(manifest), "create", "--dry-run=server", "-f", "-"); err != nil {
		return approved, err
	}
	data, err := r.mcpKube(ctx, ns, "create Backend", readTimeout, strings.NewReader(manifest), "create", "-f", "-", "-o", "json")
	if err != nil {
		return approved, err
	}
	// Bind to the create receipt, not to a later same-name object.
	var result unstructured.Unstructured
	if json.Unmarshal(data, &result) != nil {
		return approved, fmt.Errorf("invalid Backend creation receipt")
	}
	approved = mcpAttestedBackend{uid: result.GetUID(), token: token}
	if err := approved.check(ns, result); err != nil {
		return mcpAttestedBackend{}, err
	}
	return approved, nil
}

var mcpBackendSpec = map[string]any{"mcp": map[string]any{
	"sessionRouting": backendSession,
	"targets": []any{map[string]any{"name": backendTargetName, "static": map[string]any{
		"host": backendTargetHost, "port": int64(backendTargetPort),
	}}},
}}

func (b mcpAttestedBackend) check(ns string, live unstructured.Unstructured) error {
	if !mcpUnstructuredMatches(live, backendVersion, backendKind, ns, backendName, b.uid) || live.GetGeneration() != 1 ||
		live.GetLabels()[backendLabel] != b.token || !reflect.DeepEqual(live.Object["spec"], mcpBackendSpec) {
		return fmt.Errorf("unexpected attested MCP Backend binding")
	}
	return nil
}

func mcpUnstructuredMatches(o unstructured.Unstructured, version, kind, ns, name string, uid types.UID) bool {
	return o.GetAPIVersion() == version && o.GetKind() == kind && o.GetNamespace() == ns && o.GetName() == name &&
		uid != "" && o.GetUID() == uid && o.GetDeletionTimestamp() == nil
}

func (tool mcpToolAgent) create(ctx context.Context, r runner, demoSuiteApplied bool) (types.UID, error) {
	// Preserve optional numeric fields as absent so the CRD can default
	// them (in particular the EvalSuite case timeout, which must be >=1).
	omitZero := json.OmitZeroStructFields(true)
	// Full smoke has already applied this exact suite in demo for auth/eval.
	// Reuse it without another write; MCP still checks its canonical digest.
	if !demoSuiteApplied {
		if _, err := r.mcpKube(ctx, mcpToolNamespace, "create MCP Agent namespace", readTimeout, nil, "create", "namespace", mcpToolNamespace); err != nil {
			return "", err
		}
		if _, err := r.createMCPObject(ctx, "MCP EvalSuite", tool.suite.TypeMeta, tool.suite.ObjectMeta, &tool.suite, omitZero); err != nil {
			return "", err
		}
	}
	return r.createMCPObject(ctx, "gated MCP Agent", tool.agent.TypeMeta, tool.agent.ObjectMeta, &tool.agent, omitZero)
}

// The default A2A API-key policy withholds Ready while its source is empty
// (ApiKeySourceEmpty). Give this diagnostic a random, hash-only entry with
// no known bearer. This is a readiness prerequisite, not an A2A witness,
// and does not configure a key source on the tools listener.
func (r runner) createMCPReadinessKeySource(ctx context.Context) error {
	const runNamespace = "assayd-run-demo"
	const resource = "namespace/" + runNamespace
	if _, err := r.mcpKube(ctx, mcpToolNamespace, "wait for MCP Agent run namespace", 130*time.Second, nil,
		"wait", "--for=create", resource, "--timeout=120s"); err != nil {
		return err
	}
	out, err := r.mcpKube(ctx, mcpToolNamespace, "read MCP Agent run namespace", readTimeout, nil, "get", resource, "-o", "json")
	if err != nil {
		return err
	}
	var ns corev1.Namespace
	if json.Unmarshal(out, &ns) != nil || ns.APIVersion != "v1" || ns.Kind != "Namespace" ||
		!mcpObjectMatches(ns.ObjectMeta, "", runNamespace, ns.UID) || ns.Status.Phase != corev1.NamespaceActive ||
		ns.Labels[controller.LabelRunNamespace] != "true" || ns.Labels[controller.LabelAgentNamespace] != mcpToolNamespace {
		return fmt.Errorf("unexpected MCP Agent run namespace binding")
	}
	var keyHash [32]byte
	rand.Read(keyHash[:])
	keySource := corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "assayd-mcp-ready-keys", Namespace: runNamespace,
			Labels: map[string]string{"assayd.dev/api-keys": "true"}},
		Data: map[string]string{"unused": fmt.Sprintf(`{"keyHash":"sha256:%x","metadata":{"group":"%s"}}`, keyHash, mcpToolNamespace)},
	}
	_, err = r.createMCPObject(ctx, "MCP readiness key source", keySource.TypeMeta, keySource.ObjectMeta, &keySource)
	return err
}

func (tool mcpToolAgent) read(ctx context.Context, r runner, uid types.UID) (assaydv1alpha1.Agent, error) {
	var live assaydv1alpha1.Agent
	out, err := r.mcpKube(ctx, tool.agent.Namespace, "read gated MCP Agent", readTimeout, nil, "get", "agents.assayd.dev/"+tool.agent.Name, "-o", "json")
	if err != nil {
		return live, err
	}
	if json.Unmarshal(out, &live) != nil || live.TypeMeta != tool.agent.TypeMeta ||
		!mcpObjectMatches(live.ObjectMeta, tool.agent.Namespace, tool.agent.Name, uid) || live.Generation != 1 ||
		!reflect.DeepEqual(live.Spec, tool.agent.Spec) {
		return live, fmt.Errorf("unexpected gated MCP Agent binding")
	}
	return live, nil
}

func (tool mcpToolAgent) ready(a assaydv1alpha1.Agent) bool {
	return evalBaseline(a, tool.eval) == nil && a.Status.ActiveRevisionDigest == tool.digest && a.Status.ActiveRevision == tool.digest[:revision.HashLength] &&
		evalCondition(a, assaydv1alpha1.CondToolPolicyApplied, metav1.ConditionTrue, controller.ReasonToolBindingComplete)
}

func (tool mcpToolAgent) wait(ctx context.Context, r runner, uid types.UID) (assaydv1alpha1.Agent, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpPublicationWindow)
	defer cancel()
	for {
		live, err := tool.read(ctx, r, uid)
		if err != nil || tool.ready(live) {
			return live, err
		}
		select {
		case <-ctx.Done():
			return live, fmt.Errorf("wait for current Ready, passed gate and applied MCP ToolPolicy: %w", ctx.Err())
		case <-time.After(mcpConvergencePoll):
		}
	}
}

type mcpGatewayIdentity struct {
	gateway, service types.UID
	serviceIP        string
}

func (r runner) mcpGatewayTools(ctx context.Context, g controller.GatewayConfig) (mcpGatewayIdentity, error) {
	var identity mcpGatewayIdentity
	out, err := r.mcpKube(ctx, g.Namespace, "read MCP Gateway", readTimeout, nil, "get", "gateways.gateway.networking.k8s.io/"+g.Name, "-o", "json")
	if err != nil {
		return identity, err
	}
	var gw gatewayv1.Gateway
	const version = "gateway.networking.k8s.io/v1"
	if json.Unmarshal(out, &gw) != nil || gw.APIVersion != version || gw.Kind != "Gateway" ||
		!mcpObjectMatches(gw.ObjectMeta, g.Namespace, g.Name, gw.UID) || gw.Generation != 1 || gw.Spec.GatewayClassName != "agentgateway" {
		return identity, fmt.Errorf("unexpected MCP Gateway binding")
	}
	programmed := meta.FindStatusCondition(gw.Status.Conditions, "Programmed")
	if programmed == nil || programmed.Status != metav1.ConditionTrue || programmed.ObservedGeneration != gw.Generation {
		return identity, fmt.Errorf("MCP Gateway not currently Programmed")
	}
	var tools int
	for _, l := range gw.Spec.Listeners {
		if l.Name == controller.ToolsListenerName || l.Port == mcpToolsPort {
			if l.Name != controller.ToolsListenerName || l.Port != mcpToolsPort || l.Protocol != gatewayv1.HTTPProtocolType || l.Hostname != nil || l.TLS != nil ||
				l.AllowedRoutes == nil || l.AllowedRoutes.Namespaces == nil || l.AllowedRoutes.Namespaces.From == nil ||
				*l.AllowedRoutes.Namespaces.From != gatewayv1.NamespacesFromSame {
				return identity, fmt.Errorf("unexpected MCP Gateway tools listener")
			}
			tools++
		}
	}
	if tools != 1 {
		return identity, fmt.Errorf("expected one MCP Gateway tools listener")
	}
	out, err = r.mcpKube(ctx, g.Namespace, "read MCP Gateway Service", readTimeout, nil, "get", "service/"+g.Name, "-o", "json")
	if err != nil {
		return identity, err
	}
	var svc corev1.Service
	const gatewayName = "gateway.networking.k8s.io/gateway-name"
	wantSelector := map[string]string{"app.kubernetes.io/name": g.Name, "app.kubernetes.io/instance": g.Name, gatewayName: g.Name}
	if json.Unmarshal(out, &svc) != nil || svc.APIVersion != "v1" || svc.Kind != "Service" ||
		!mcpObjectMatches(svc.ObjectMeta, g.Namespace, g.Name, svc.UID) || !mcpControllerMatches(svc.ObjectMeta, version, "Gateway", g.Name, gw.UID) ||
		svc.Labels[gatewayName] != g.Name || !maps.Equal(svc.Spec.Selector, wantSelector) || !mcpIPv4(svc.Spec.ClusterIP) ||
		svc.Spec.Type != corev1.ServiceTypeLoadBalancer || svc.Spec.PublishNotReadyAddresses {
		return identity, fmt.Errorf("unexpected MCP Gateway Service binding")
	}
	// The pinned controller names the Service port by number, not after
	// the listener: GenerateListenerNameFromPort then SanitizePortName.
	const servicePortName = "listener-8081"
	tools = 0
	for _, p := range svc.Spec.Ports {
		if p.Name == servicePortName || p.Port == mcpToolsPort {
			if p.Name != servicePortName || p.Port != mcpToolsPort || p.Protocol != corev1.ProtocolTCP || p.TargetPort != intstr.FromInt32(mcpToolsPort) {
				return identity, fmt.Errorf("unexpected MCP Gateway Service binding for tools port")
			}
			tools++
		}
	}
	if tools != 1 {
		return identity, fmt.Errorf("expected one MCP Gateway Service tools port")
	}
	return mcpGatewayIdentity{gateway: gw.UID, service: svc.UID, serviceIP: svc.Spec.ClusterIP}, nil
}

// Compare the controller's canonical checksum encoding, not raw response order.
func mcpSpecChecksum(spec any) string {
	data, err := stdjson.Marshal(spec)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type mcpPublication struct {
	status                            assaydv1alpha1.ToolPolicyStatus
	routeGeneration, policyGeneration int64
	gateway                           mcpGatewayIdentity
}

func (r runner) mcpToolPublication(ctx context.Context, gw controller.GatewayConfig, a assaydv1alpha1.Agent, b mcpAttestedBackend) (mcpPublication, error) {
	var result mcpPublication
	name := controller.ToolManagedName(a.Name, a.Namespace)
	tp := a.Status.ToolPolicy
	if tp == nil || tp.RouteNamespace != gw.Namespace || tp.RouteName != name || tp.RouteUID == "" ||
		tp.PolicyName != name || tp.PolicyUID == "" || tp.BackendName != backendName || tp.BackendUID != b.uid ||
		tp.ServingDigest != a.Status.ActiveRevisionDigest || tp.BackendSpecChecksum != mcpSpecChecksum(mcpBackendSpec) {
		return result, fmt.Errorf("unexpected MCP publication coordinates on gated Agent")
	}
	out, err := r.mcpKube(ctx, gw.Namespace, "read attested MCP Backend", readTimeout, nil, "get", mcpBackendResource, "-o", "json")
	if err != nil {
		return result, err
	}
	var backend unstructured.Unstructured
	if json.Unmarshal(out, &backend) != nil {
		return result, fmt.Errorf("invalid MCP Backend response")
	}
	if err := b.check(gw.Namespace, backend); err != nil {
		return result, err
	}
	out, err = r.mcpKube(ctx, gw.Namespace, "read managed MCP tool route", readTimeout, nil, "get", "httproutes.gateway.networking.k8s.io/"+name, "-o", "json")
	if err != nil {
		return result, err
	}
	var route gatewayv1.HTTPRoute
	wantRoute := controller.RenderToolRoute(a.Name, a.Namespace, string(a.UID), gw, controller.ToolRoutePublished, backendName)
	wantRoute.Spec.Rules[0].BackendRefs[0].Weight = new(int32(1)) // Gateway API defaults this field.
	if json.Unmarshal(out, &route) != nil || route.APIVersion != "gateway.networking.k8s.io/v1" || route.Kind != "HTTPRoute" ||
		!mcpObjectMatches(route.ObjectMeta, gw.Namespace, name, tp.RouteUID) || route.Generation <= 0 ||
		!maps.Equal(route.Labels, wantRoute.Labels) {
		return result, fmt.Errorf("MCP tool route: identity-or-labels")
	}
	if !reflect.DeepEqual(route.Spec, wantRoute.Spec) {
		return result, fmt.Errorf("MCP tool route: expected-spec-mismatch")
	}
	if len(route.Status.Parents) != 1 {
		return result, fmt.Errorf("MCP tool route: status-parent-count")
	}
	// The exact spec already pins the tools attachment. Status may omit
	// either scope field, but an explicit value must agree with the listener.
	if parent := route.Status.Parents[0].ParentRef; (parent.SectionName != nil && *parent.SectionName != controller.ToolsListenerName) ||
		(parent.Port != nil && *parent.Port != mcpToolsPort) {
		return result, fmt.Errorf("MCP tool route: status-parent-scope")
	}
	if controller.CheckToolRouteStatus(&route, gw) != controller.ToolRouteConverged {
		return result, fmt.Errorf("MCP tool route: not-converged")
	}
	out, err = r.mcpKube(ctx, gw.Namespace, "read managed MCP ToolPolicy", readTimeout, nil, "get", "agentgatewaypolicies.agentgateway.dev/"+name, "-o", "json")
	if err != nil {
		return result, err
	}
	var policy unstructured.Unstructured
	wantPolicy := controller.RenderToolPolicy(a.Name, a.Namespace, string(a.UID), gw, []string{mcpAllowedTool}, 0, name)
	if json.Unmarshal(out, &policy) != nil || !mcpUnstructuredMatches(policy, backendVersion, "AgentgatewayPolicy", gw.Namespace, name, tp.PolicyUID) ||
		!maps.Equal(policy.GetLabels(), wantPolicy.GetLabels()) || !reflect.DeepEqual(policy.Object["spec"], wantPolicy.Object["spec"]) ||
		tp.PolicySpecChecksum != mcpSpecChecksum(wantPolicy.Object["spec"]) || controller.CheckToolPolicyStatus(&policy, gw) != controller.ToolPolicyConverged {
		return result, fmt.Errorf("unexpected MCP ToolPolicy binding or current status")
	}
	gateway, err := r.mcpGatewayTools(ctx, gw)
	if err != nil {
		return result, err
	}
	return mcpPublication{*tp, route.Generation, policy.GetGeneration(), gateway}, nil
}

func (r runner) exerciseMCPProxy(ctx context.Context, path pathA, nodeID string, tool mcpToolAgent, demoSuiteApplied bool, checkFixture func(context.Context) error) (string, error) {
	gw := controller.GatewayConfig{Namespace: path.GatewayValues.Namespace, Name: path.GatewayValues.Name, HostnameSuffix: "assayd.internal"}
	backend, err := r.createMCPBackend(ctx, path.OperatorReady.Namespace, gw.Namespace)
	if err != nil {
		return "", err
	}
	agentUID, err := tool.create(ctx, r, demoSuiteApplied)
	if err != nil {
		return "", err
	}
	if err := r.createMCPReadinessKeySource(ctx); err != nil {
		return "", err
	}
	if _, err := tool.wait(ctx, r, agentUID); err != nil {
		return "", err
	}
	checkClient, err := r.readyMCPClient(ctx, gw.Namespace, mcpProxyClient)
	if err != nil {
		return "", err
	}
	observe := func(ctx context.Context) (mcpPublication, error) {
		var empty mcpPublication
		if err := r.checkMCPNode(ctx, nodeID); err != nil {
			return empty, err
		}
		if err := r.checkMCPAttestation(ctx, path.OperatorReady.Namespace, backend.token); err != nil {
			return empty, err
		}
		a, err := tool.read(ctx, r, agentUID)
		if err != nil {
			return empty, err
		}
		if !tool.ready(a) {
			return empty, fmt.Errorf("gated MCP Agent no longer currently Ready with a passed gate and applied ToolPolicy")
		}
		publication, err := r.mcpToolPublication(ctx, gw, a, backend)
		if err != nil {
			return empty, err
		}
		if err := checkClient(ctx); err != nil {
			return empty, err
		}
		return publication, checkFixture(ctx)
	}
	before, err := observe(ctx)
	if err != nil {
		return "", fmt.Errorf("pre-proxy: %w", err)
	}
	wire, err := releaserow.ProxiedMCPFixtureWitness(ctx, r.mcpCurl(gw.Namespace, mcpProxyClient), mcpInitializeWindow, func(ctx context.Context) error {
		current, err := observe(ctx)
		if err != nil {
			return fmt.Errorf("retry-proxy: %w", err)
		}
		if current != before {
			return fmt.Errorf("MCP publication identity changed before proxy retry")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	after, err := observe(ctx)
	if err != nil {
		return "", fmt.Errorf("post-proxy: %w", err)
	}
	if before != after {
		return "", fmt.Errorf("MCP publication identity changed across proxy calls")
	}
	return "release floor: gated demo/release-mcp, attested Backend, owned ToolPolicy, Gateway and original fixture binding agreed at both proxy brackets\n" + wire, nil
}
