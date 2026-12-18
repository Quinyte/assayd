// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/yuin/goldmark/ast"
)

const (
	gatewayName      = "assayd"
	gatewayNamespace = "assayd-gateway"
	releaseNamespace = "default"
	operatorNS       = "assayd-system"
	operatorSelector = "app.kubernetes.io/component=agent-operator"
	operatorTimeout  = 300
	operatorPoll     = 2
	gatewayHost      = "http://assayd.assayd-gateway.svc.cluster.local"
	contextSlot      = "CONTEXT"
	contextArg       = "{" + contextSlot + "}"
	kubectlContext   = `kubectl --context "${CONTEXT:?}"`
	pathAIntro       = "For the published chart, [prepare the Gateway and your values](#prepare-the-gateway-for-path-a) first. Use the same explicit `CONTEXT` here."
)

var (
	gatewayAPILocation    = recipeLocation{"1. Install Gateway API CRDs"}
	agentgatewayLocation  = recipeLocation{"2. Install agentgateway"}
	gatewayLocation       = recipeLocation{"3. Install the chart", "Prepare the Gateway for Path A"}
	operatorReadyLocation = recipeLocation{"3. Install the chart", "Check operator readiness for Path A"}
)

const gatewayManifest = `apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: ` + gatewayName + `
  namespace: ` + gatewayNamespace + `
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

type pathAGatewayValues struct {
	Enabled    bool   `json:"enabled"`
	Managed    bool   `json:"managed"`
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	ServingURL string `json:"servingUrl"`
	URL        string `json:"url"`
}

type pathAOperatorReady struct {
	Namespace      string `json:"namespace"`
	Selector       string `json:"selector"`
	Condition      string `json:"condition"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	PollSeconds    int    `json:"poll_seconds"`
}

// The positive executor must validate the entire private handoff before any
// cluster write, use one launcher-owned kubeconfig and bind its one explicitly
// selected context everywhere. Run Setup in order, then recipes.install with
// reviewed values containing GatewayValues, then require OperatorReady before
// checking identity. Each deadline must bound the whole stage, including reads.
// This describes evidence to collect; it is not evidence that any step ran.
type pathAData struct {
	ContextSlot     string             `json:"context_slot"`
	ReleaseNS       string             `json:"release_namespace"`
	Setup           []recipeStep       `json:"setup"`
	GatewayManifest string             `json:"gateway_manifest"`
	GatewayValues   pathAGatewayValues `json:"gateway_values"`
	OperatorReady   pathAOperatorReady `json:"operator_ready"`
}

func newPathA() pathAData {
	return pathAData{
		ContextSlot: contextSlot, ReleaseNS: releaseNamespace, GatewayManifest: gatewayManifest,
		GatewayValues: pathAGatewayValues{Enabled: true, Namespace: gatewayNamespace, Name: gatewayName, ServingURL: gatewayHost + ":8080", URL: gatewayHost + ":8081"},
		OperatorReady: pathAOperatorReady{Namespace: operatorNS, Selector: operatorSelector, Condition: "Ready", TimeoutSeconds: operatorTimeout, PollSeconds: operatorPoll},
	}
}

func pathABootstrapRecipes() []recipeSpec {
	const apiCRDs = "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.6.3/standard-install.yaml"
	const agwChart = "oci://ghcr.io/agentgateway/charts/"
	const agwVersion = "1.8.1"
	kubectl := func(args ...string) []string { return append([]string{"kubectl", "--context", contextArg}, args...) }
	gateway := func(args ...string) [][]string {
		return [][]string{kubectl(append([]string{"-n", gatewayNamespace}, args...)...)}
	}
	values := newPathA().GatewayValues
	return []recipeSpec{
		{id: "gateway-api", file: installDoc, location: gatewayAPILocation,
			before:   "Set `CONTEXT` to the intended kube context before setup. Keep that same kubeconfig and `CONTEXT` for Gateway setup, installation, operator readiness, and the shared walkthrough. Stop if a setup command fails.",
			commands: []recipeCommand{{lines: [][]string{kubectl("apply", "-f", apiCRDs)}}}},
		{id: "agentgateway", file: installDoc, location: agentgatewayLocation,
			commands: []recipeCommand{
				{lines: [][]string{{"helm", "--kube-context", contextArg, "upgrade", "--install", "agentgateway-crds", agwChart + "agentgateway-crds"}, {"--version", agwVersion, "-n", "agentgateway", "--create-namespace"}}},
				{lines: [][]string{{"helm", "--kube-context", contextArg, "upgrade", "--install", "agentgateway", agwChart + "agentgateway"}, {"--version", agwVersion, "-n", "agentgateway", "--wait", "--timeout", "5m"}}},
			}},
		{id: "gateway-namespace", file: installDoc, location: gatewayLocation,
			before: "The chart can render a Gateway with `gateway.managed: true` and the [managed Gateway settings in Path B](#path-b-from-a-checkout-managed-gateway). This example creates a Gateway outside Helm. If you already manage a Gateway, check it against the [Gateway requirements](troubleshooting.md#appendix-gateway-requirements) instead of replacing it. For a fresh Gateway, create and label its namespace, then create the Gateway.",
			commands: []recipeCommand{
				{lines: [][]string{kubectl("create", "namespace", gatewayNamespace)}},
				{lines: [][]string{kubectl("label", "namespace", gatewayNamespace), {"pod-security.kubernetes.io/enforce=baseline"}, {"pod-security.kubernetes.io/enforce-version=latest"}}},
			}},
		{id: "gateway", file: installDoc, location: gatewayLocation,
			body:     kubectlContext + " apply -f - <<'EOF'\n" + gatewayManifest + "EOF\n",
			commands: []recipeCommand{{lines: [][]string{kubectl("apply", "-f", "-")}, stdin: "gateway_manifest"}}},
		{id: "gateway-ready", file: installDoc, location: gatewayLocation,
			before: "**Wait for the Gateway and its data plane.** A `Programmed` Gateway can still have no endpoints, and its data-plane Deployment may not exist yet. Wait for the Deployment to be created before checking its rollout. Do not install the chart unless all three checks pass:",
			commands: []recipeCommand{
				{lines: gateway("wait", "--for=condition=Programmed", "gateway/"+gatewayName, "--timeout=180s")},
				{lines: gateway("wait", "--for=create", "deploy/"+gatewayName, "--timeout=120s")},
				{lines: gateway("rollout", "status", "deploy/"+gatewayName, "--timeout=300s")},
			}},
		{id: "gateway-values", file: installDoc, location: gatewayLocation, language: "yaml",
			before: "Set `RELEASE_NS` to an existing namespace (`" + releaseNamespace + "` in this example), and `OPERATOR_NS` to the operator namespace (`" + operatorNS + "` unless you change `.Values.namespace`). The chart creates the operator namespace; `-n` is where Helm stores the **release record**. Set `VALUES_FILE` to the absolute path to your reviewed overrides. For the Gateway above, start with:",
			body: fmt.Sprintf("gateway:\n  enabled: %t\n  managed: %t\n  namespace: %s\n  name: %s\n  servingUrl: %s\n  url: %s\n",
				values.Enabled, values.Managed, values.Namespace, values.Name, values.ServingURL, values.URL),
			after: "On kind, include `kubeadm:cluster-admins` in `admission.apiKeyWriters.groups` alongside `system:masters`. On other clusters, use the identities described in [Admission identities](#admission-identities). Do not override the chart's pinned operator image. If this install will use tool Backends, [select a Backend writer](#backend-approval-procedure) before installing."},
	}
}

func pathAReadinessRecipes() []recipeSpec {
	const pods = kubectlContext + ` -n "${OPERATOR_NS:?}" `
	const describe = pods + "describe pods -l " + operatorSelector
	return []recipeSpec{
		{id: "operator-ready", file: installDoc, location: operatorReadyLocation,
			before: "**Wait for the operator.** Under the `prod` profile (the default), two replicas run and only the leader is ever Ready—the standby waits for the lease. On a fresh install, wait until at least one pod is Ready. Do not continue to the walkthrough if no pod becomes Ready:",
			body: fmt.Sprintf(`ready=""
for _ in $(seq 1 %d); do   # retry with a two-second delay
  if %sget pods -l %s \
      -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' \
      | grep -qx True; then ready=1; break; fi
  sleep %d
done
if [ -n "$ready" ]; then echo "Operator ready"; else
  echo "No operator pod became Ready during polling:"
  %s | tail -30
fi
`, operatorTimeout/operatorPoll, pods, operatorSelector, operatorPoll, describe),
			after: "**If a previous operator exists** (reinstall after `helm uninstall`, or an upgrade—see §6), use the upgrade wait instead: it waits for a pod from the NEW ReplicaSet, not just any Ready pod."},
		{id: "operator-diagnostics", file: installDoc, location: operatorReadyLocation,
			before: "If it hangs, check pod events:", body: describe + "\n"},
	}
}

// Close the recognized prerequisite sections to additional instructions, even
// if they contain no code. The published install retains its existing code
// scope and must open with the canonical link and context instruction.
func (doc recipeDoc) checkPathA(version string, scopes map[recipeLocation]bool, owned map[ast.Node]bool) error {
	install := recipeLocation{"3. Install the chart", publishedPath(version)}
	var intro ast.Node
	for _, entry := range doc.nodes {
		h, heading := entry.Node.(*ast.Heading)
		if heading && h.Level == 3 && entry.location == install {
			intro = h.NextSibling()
		}
		location := entry.location
		clear(location[2:])
		if !scopes[location] && !scopes[recipeLocation{location[0]}] {
			continue
		}
		if owned[entry.Node] || (heading && !entry.deeper && scopes[entry.location] &&
			((h.Level == 2 && entry.location[1] == "") || (h.Level == 3 && entry.location[1] != ""))) {
			continue
		}
		return fmt.Errorf("docs/%s: unowned Path A prerequisite content in %s / %s", installDoc, location[0], location[1])
	}
	if !doc.instruction(intro, pathAIntro) {
		return fmt.Errorf("docs/%s: Path A setup link or context instructions differ from the release contract", installDoc)
	}
	return nil
}
