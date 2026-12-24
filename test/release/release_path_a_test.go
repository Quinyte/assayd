// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestPublishedPathAPrerequisites(t *testing.T) {
	install := completeInstallRecipes(t)
	const programmed = `kubectl --context "${CONTEXT:?}" -n assayd-gateway wait --for=condition=Programmed gateway/assayd --timeout=180s &&` + "\n"
	const creation = `kubectl --context "${CONTEXT:?}" -n assayd-gateway wait --for=create deploy/assayd --timeout=120s &&` + "\n"
	for _, tc := range []struct{ name, old, replacement, diagnostic string }{
		{"Gateway CRD pin", "/v1.7.1/standard-install.yaml", "/v1.7.0/standard-install.yaml", "gateway-api: recipe differs"},
		{"Gateway CRD channel", "/standard-install.yaml", "/experimental-install.yaml", "gateway-api: recipe differs"},
		{"agentgateway CRD pin", "--version 1.8.1 -n agentgateway --create-namespace", "--version 1.8.0 -n agentgateway --create-namespace", "agentgateway: recipe differs"},
		{"agentgateway controller pin", "--version 1.8.1 -n agentgateway --wait", "--version 1.8.0 -n agentgateway --wait", "agentgateway: recipe differs"},
		{"namespace label", "pod-security.kubernetes.io/enforce=baseline", "pod-security.kubernetes.io/enforce=privileged", "gateway-namespace: recipe differs"},
		{"run selector", `assayd.dev/run-namespace: "true"`, `assayd.dev/other: "true"`, "gateway: recipe differs"},
		{"tools routes", "from: Same", "from: All", "gateway: recipe differs"},
		{"HTTP port", "port: 8080", "port: 8081", "gateway: recipe differs"},
		{"serving URL", "svc.cluster.local:8080", "svc.cluster.local:8081", "gateway-values: recipe differs"},
		{"tool URL", "svc.cluster.local:8081", "svc.cluster.local:8080", "gateway-values: recipe differs"},
		{"managed Gateway", "managed: false", "managed: true", "gateway-values: recipe differs"},
		{"missing Programmed", "wait --for=condition=Programmed", "wait --for=condition=Accepted", "gateway-ready: recipe differs"},
		{"missing creation wait", creation, "", "gateway-ready: recipe differs"},
		{"creation before Programmed", programmed + creation, creation + programmed, "gateway-ready: recipe differs"},
		{"creation timeout", "--for=create deploy/assayd --timeout=120s", "--for=create deploy/assayd --timeout=0s", "gateway-ready: recipe differs"},
		{"missing rollout", " &&\nkubectl --context \"${CONTEXT:?}\" -n assayd-gateway rollout status deploy/assayd --timeout=300s", "", "gateway-ready: recipe differs"},
		{"wrong context", `kubectl --context "${CONTEXT:?}" apply -f https://`, `kubectl --context other apply -f https://`, "gateway-api: recipe differs"},
		{"wrong install namespaces", "(`default` in this example)", "(`kube-system` in this example)", "gateway-values: procedure instructions differ"},
		{"wrong setup context prose", "Keep that same kubeconfig and `CONTEXT`", "Switch kubeconfig and `CONTEXT`", "gateway-api: procedure instructions differ"},
		{"wrong install context prose", "Use the same explicit `CONTEXT` here.", "Use the default context here.", "Path A setup link or context instructions differ"},
		{"wrong readiness context", `kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get pods`, `kubectl -n "${OPERATOR_NS:?}" get pods`, "operator-ready: recipe differs"},
		{"wrong operator readiness test", "grep -qx True", "grep -qx False", "operator-ready: recipe differs"},
		{"shell injection inside heredoc", "<<'EOF'", "<<EOF\n$(touch poisoned)", "gateway: recipe differs"},
		{"setup code shadow", "### Prepare the Gateway for Path A\n\n", "### Prepare the Gateway for Path A\n\n> ```bash\n> kubectl apply -f other.yaml\n> ```\n\n", "competing code block"},
		{"setup prose alternative", "## 2. Install agentgateway\n\n", "## 2. Install agentgateway\n\nUse the current context instead.\n\n", "unowned Path A prerequisite content"},
		{"setup wrong fragment", "(#prepare-the-gateway-for-path-a)", "(#path-b-from-a-checkout)", "Path A setup link or context instructions differ"},
		{"setup cross-fragment shadow", pathB, pathB + "<a name=\"prepare-the-gateway-for-path-a\"></a>\n\n", "ambiguous recipe fragment #prepare-the-gateway-for-path-a"},
		{"install cross-fragment shadow", pathB, pathB + "### Install this version\n\nThat is not the primary procedure.\n", "ambiguous recipe fragment #install-this-version"},
		{"setup heading shadow", "## 1. Install Gateway API CRDs\n", "## 1. Install Gateway API CRDs\n\n## **1. Install Gateway API CRDs**\n", "gateway-api: ambiguous recipe section"},
		{"missing Gateway marker", "<!-- assayd-release:gateway -->\n", "", "missing gateway recipe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(install, tc.old) {
				t.Fatalf("live documentation mutation lacks input %q", tc.old)
			}
			dir := t.TempDir()
			writeSmokeTagTree(t, dir, strings.Replace(install, tc.old, tc.replacement, 1), completeSupplyRecipes())
			got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_recipe_data "$PWD" "$TAG" "$COMMIT" "$CHART" "$IMAGE" > consumer.json`,
				"TAG="+modernTag, "COMMIT="+recordCommit, "CHART="+chartDigest, "IMAGE="+imageDigest)
			if data := readReleaseFixture(t, dir, "consumer.json"); err == nil || !strings.Contains(got, tc.diagnostic) || data != "" {
				t.Fatalf("wanted %q and no handoff, got %v\n%s\n%s", tc.diagnostic, err, got, data)
			}
			if _, err := os.Stat(filepath.Join(dir, "poisoned")); !os.IsNotExist(err) {
				t.Fatalf("tagged shell ran: %v", err)
			}
		})
	}
}

func checkPathAContract(t *testing.T, data json.RawMessage) {
	t.Helper()
	var plan struct {
		ContextSlot     string `json:"context_slot"`
		ReleaseNS       string `json:"release_namespace"`
		GatewayManifest string `json:"gateway_manifest"`
		GatewayValues   struct {
			Enabled, Managed                 *bool
			Namespace, Name, ServingURL, URL string
		} `json:"gateway_values"`
		Setup []struct {
			Argv  []string
			Stdin string
		}
		OperatorReady struct {
			Namespace, Selector, Condition string
			TimeoutSeconds                 int `json:"timeout_seconds"`
			PollSeconds                    int `json:"poll_seconds"`
		} `json:"operator_ready"`
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatalf("missing or invalid Path A handoff: %v\n%s", err, data)
	}
	if plan.ContextSlot != "CONTEXT" || plan.ReleaseNS != "default" || plan.OperatorReady.Namespace != "assayd-system" ||
		plan.OperatorReady.Selector != "app.kubernetes.io/component=agent-operator" || plan.OperatorReady.Condition != "Ready" ||
		plan.OperatorReady.TimeoutSeconds != 300 || plan.OperatorReady.PollSeconds != 2 {
		t.Errorf("unexpected selected context, namespaces, or operator readiness: %s", data)
	}
	values := plan.GatewayValues
	if values.Enabled == nil || !*values.Enabled || values.Managed == nil || *values.Managed || values.Namespace != "assayd-gateway" || values.Name != "assayd" ||
		values.ServingURL != "http://assayd.assayd-gateway.svc.cluster.local:8080" || values.URL != "http://assayd.assayd-gateway.svc.cluster.local:8081" {
		t.Errorf("unexpected BYO Gateway values: %+v", values)
	}
	const manifest = `apiVersion: gateway.networking.k8s.io/v1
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
	if plan.GatewayManifest != manifest {
		t.Errorf("unexpected compiled Gateway manifest: %q", plan.GatewayManifest)
	}
	const ctx = "{CONTEXT}"
	want := [][]string{
		{"kubectl", "--context", ctx, "apply", "-f", "https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml"},
		{"helm", "--kube-context", ctx, "upgrade", "--install", "agentgateway-crds", "oci://ghcr.io/agentgateway/charts/agentgateway-crds", "--version", "1.8.1", "-n", "agentgateway", "--create-namespace"},
		{"helm", "--kube-context", ctx, "upgrade", "--install", "agentgateway", "oci://ghcr.io/agentgateway/charts/agentgateway", "--version", "1.8.1", "-n", "agentgateway", "--wait", "--timeout", "5m"},
		{"kubectl", "--context", ctx, "create", "namespace", "assayd-gateway"},
		{"kubectl", "--context", ctx, "label", "namespace", "assayd-gateway", "pod-security.kubernetes.io/enforce=baseline", "pod-security.kubernetes.io/enforce-version=latest"},
		{"kubectl", "--context", ctx, "apply", "-f", "-"},
		{"kubectl", "--context", ctx, "-n", "assayd-gateway", "wait", "--for=condition=Programmed", "gateway/assayd", "--timeout=180s"},
		{"kubectl", "--context", ctx, "-n", "assayd-gateway", "wait", "--for=create", "deploy/assayd", "--timeout=120s"},
		{"kubectl", "--context", ctx, "-n", "assayd-gateway", "rollout", "status", "deploy/assayd", "--timeout=300s"},
	}
	if len(plan.Setup) != len(want) {
		t.Fatalf("expected %d ordered setup steps, got %+v", len(want), plan.Setup)
	}
	for i, step := range plan.Setup {
		stdin := ""
		if i == 5 {
			stdin = "gateway_manifest"
		}
		if !reflect.DeepEqual(step.Argv, want[i]) || step.Stdin != stdin {
			t.Errorf("setup step %d = %+v, want %v stdin %q", i, step, want[i], stdin)
		}
	}
}
