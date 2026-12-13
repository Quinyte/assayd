# Installing assayd

This guide takes a fresh cluster to a working assayd install with the gateway enabled. For a walkthrough that shows the eval gate holding a bad revision, see [examples/README.md](../examples/README.md). If you already use kgateway, see the [optional A2A edge guide](guides/kgateway.md); agentgateway remains the assayd policy gateway. For routing kagent-managed agents through the gateway, see [guides/kagent.md](guides/kagent.md). For agentgateway diagnostics and route ownership, see [guides/agentgateway.md](guides/agentgateway.md).

**What you get:** authentication, the eval gate and, optionally, native tool policy. The operator emits each **new** API-key Agent's route and `AgentgatewayPolicy`; a route published before the compiler, or whose status was lost, has no new policy written and authentication is not guaranteed—it is reported as `Adopt` (see [status.md](status.md)). On an Agent that declares a gate, new candidates are held until they pass; a revision already serving is never re-evaluated. The gate has three exceptions:

- **No gate declared** (or the gate removed): `GatesSkipped=True/NoGatesDeclared`.
- **EvalSuite CRD absent**: `GatesSkipped=True/EvalSuiteCRDAbsent`.
- **Admitted rollback pin**: `GatesBypassed=True/PinnedRollback` — unless the eval record already says Passed for that revision, in which case the pin serves without a bypass message.

Check the gate status before relying on it; see [status.md § Gate exceptions](status.md#gate-exceptions). From v0.6.0, with the gateway enabled, the operator also publishes a tool allowlist and an optional per-minute rate limit. It does so for the serving revision's complete `spec.tools` binding, with `requiresApproval` unset or false, against an [approved Backend](#approving-a-tool-backend). `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy. The operator attaches the tool route to the Gateway's `tools` listener from the Gateway namespace. On a bring-your-own Gateway, that listener must exist and admit routes from the Gateway namespace; the managed Gateway's `tools` listener does. The policy covers only calls an agent sends through the gateway, to the base URL in `gateway.url` with the tool host the [Agent contract](agent-contract.md#calling-an-mcp-tool) names, because agent egress is not restricted. No budget is enforced. Ingress NetworkPolicy is [opt-in](#optional-ingress-networkpolicy). See [Not shipped today](#9-not-shipped-today).

## Prerequisites

| Component | Version | Source |
|-----------|---------|--------|
| Kubernetes | `>=1.33.0-0` (chart 0.7.0 and checkout; published charts up to 0.6.0 declare `>=1.30.0-0`) | `charts/assayd/Chart.yaml` |
| Gateway API CRDs | `v1.6.3`, standard channel | `hack/lib.sh` |
| agentgateway | `1.8.1` | `hack/lib.sh` |
| Helm | 3.x | — |

Chart 0.7.0 and the checkout chart require Kubernetes 1.33 or later ([ADR-0037](decisions/0037-kubernetes-floor-1-33.md)). CI measures that floor in the `envtest (Kubernetes 1.33)` and `e2e (k3d, Kubernetes 1.33)` lanes. Published charts up to 0.6.0 declare 1.30, but the API server on 1.30 refuses `TLSRoute`'s `isIP()` validation rule, measured with Gateway API v1.6.0. The v1.6.3 standard CRDs in this guide have the same schema.

**CI lanes** (skipped on docs-only PRs):

- `e2e (k3d)` — installs Gateway API and agentgateway, runs the full gateway tests
- `e2e (kind)` — no gateway, skips gateway-dependent tests (and the NetworkPolicy check; kind's default CNI does not enforce it)
- `quickstart (kind)` — installs the gateway stack on kind through `hack/quickstart.sh`
- `upgrade (kind)` — tests CRD upgrades from prior releases
- `envtest (Kubernetes 1.33)` and `e2e (k3d, Kubernetes 1.33)` — the envtest and e2e suites, gateway included, at the chart's floor

For the current jobs, see [`.github/workflows/ci.yml`](../.github/workflows/ci.yml). [Status history § Build state](research/status-history-2026-12.md#build-state) is a dated snapshot that predates the floor lanes.

## 1. Install Gateway API CRDs

```bash
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.6.3/standard-install.yaml
```

## 2. Install agentgateway

```bash
helm upgrade --install agentgateway-crds oci://ghcr.io/agentgateway/charts/agentgateway-crds \
  --version 1.8.1 -n agentgateway --create-namespace
helm upgrade --install agentgateway oci://ghcr.io/agentgateway/charts/agentgateway \
  --version 1.8.1 -n agentgateway --wait --timeout 5m
```

## 3. Install the chart

Use the **published chart** for a released operator image, or install **from a checkout** to test a local build.

<!-- Keep these anchors for existing links to Path A. -->
<a name="path-a-published-chart-050-bring-your-own-gateway"></a>
<a name="path-a-published-chart-060-bring-your-own-gateway"></a>

### Path A: Published chart 0.7.0 (bring-your-own Gateway)

Chart 0.7.0 can render a Gateway with `gateway.managed: true` and the [managed Gateway settings in Path B](#path-b-from-a-checkout-managed-gateway). This example creates a Gateway outside Helm. If you already manage a Gateway, check it against the [Gateway requirements](troubleshooting.md#appendix-gateway-requirements) instead of replacing it.

**Create the Gateway namespace and Gateway:**

```bash
kubectl create namespace assayd-gateway
kubectl label namespace assayd-gateway \
  pod-security.kubernetes.io/enforce=baseline \
  pod-security.kubernetes.io/enforce-version=latest
```

```bash
kubectl apply -f - <<'EOF'
apiVersion: gateway.networking.k8s.io/v1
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
EOF
```

**Wait for the Gateway and its data plane.** A `Programmed` Gateway can still have no endpoints; wait for the rollout too:

```bash
kubectl -n assayd-gateway wait --for=condition=Programmed gateway/assayd --timeout=180s
kubectl -n assayd-gateway rollout status deploy/assayd --timeout=300s
```

**Install the chart.** On kind, add the `kubeadm:cluster-admins` group to `apiKeyWriters`. The chart renders the operator namespace (`assayd-system` by default), so no `--create-namespace` is needed; the `-n` flag sets where Helm stores the **release record**:

```bash
RELEASE_NS=default        # where Helm stores the release record; must already exist
OPERATOR_NS=assayd-system # where the operator runs (.Values.namespace); the chart creates it

helm install assayd oci://ghcr.io/quinyte/charts/assayd --version 0.7.0 \
  -n "${RELEASE_NS:?set RELEASE_NS}" \
  --set gateway.enabled=true \
  --set gateway.namespace=assayd-gateway \
  --set gateway.servingUrl="http://assayd.assayd-gateway.svc.cluster.local:8080" \
  --set gateway.url="http://assayd.assayd-gateway.svc.cluster.local:8081" \
  --set 'admission.apiKeyWriters.groups={system:masters,kubeadm:cluster-admins}' \
  --timeout 5m
```

**`gateway.namespace` is load-bearing.** An admission policy reserves route authorship by comparing a route's `parentRef` namespace to this value. Point it at the wrong namespace and the reservation matches nothing.

**Wait for the operator.** Under the `prod` profile (the default), two replicas run and only the leader is ever Ready—the standby waits for the lease. On a fresh install, wait until at least one pod is Ready:

```bash
ready=""
for _ in $(seq 1 150); do   # up to 5 minutes
  if kubectl -n "${OPERATOR_NS:?}" get pods -l app.kubernetes.io/component=agent-operator \
      -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' \
      | grep -qx True; then ready=1; break; fi
  sleep 2
done
if [ -n "$ready" ]; then echo "Operator ready"; else
  echo "No operator pod became Ready within 5 minutes:"
  kubectl -n "${OPERATOR_NS:?}" describe pods -l app.kubernetes.io/component=agent-operator | tail -30
fi
```

**If a previous operator exists** (reinstall after `helm uninstall`, or an upgrade—see §6), use the upgrade wait instead: it waits for a pod from the NEW ReplicaSet, not just any Ready pod.

If it hangs, check pod events:

```bash
kubectl -n "${OPERATOR_NS:?}" describe pods -l app.kubernetes.io/component=agent-operator
```

### Path B: From a checkout (managed Gateway)

Use the checkout's quickstart values to render the Gateway and its namespace while testing an operator build. Outside kind, build the operator image and push it to a registry your cluster can pull from.

**CRDValidationRatcheting:** the Agent CRD's transition rules (`optionalOldSelf=true`) rely on validation ratcheting, which is GA from Kubernetes 1.33, the chart's floor.

**On kind:** run `make quickstart` (`hack/quickstart.sh`). It creates its own kind cluster, builds and loads the operator image, installs the chart with the quickstart values, and applies `examples/`. `make quickstart-clean` removes it.

**On any cluster:**

1. Build and push the operator image to a registry your cluster can pull:
   ```bash
   IMAGE_TAG="local-$(date +%s)"
   docker build -t "your-registry/assayd-operator:${IMAGE_TAG}" -f Dockerfile .
   docker push "your-registry/assayd-operator:${IMAGE_TAG}"
   ```

2. Apply CRDs and install. The chart renders the operator namespace, so no `--create-namespace` is needed:
   ```bash
   RELEASE_NS=default        # where Helm stores the release record; must already exist
   OPERATOR_NS=assayd-system # where the operator runs (.Values.namespace); the chart creates it

   kubectl apply --server-side --force-conflicts -f charts/assayd/crds/
   helm install assayd charts/assayd \
     -n "${RELEASE_NS:?set RELEASE_NS}" \
     -f charts/assayd/values-quickstart.yaml \
     --set operator.image.repository=your-registry/assayd-operator \
     --set "operator.image.tag=${IMAGE_TAG}" \
     --set 'admission.apiKeyWriters.groups={system:masters,kubeadm:cluster-admins}' \
     --timeout 5m
   ```

`values-quickstart.yaml` sets `profile: local` (one replica), `gateway.managed: true`, `gateway.enabled: true`, and `gateway.servingUrl`.

**Wait for the operator** (profile local runs one replica):

```bash
kubectl -n "${OPERATOR_NS:?}" wait pod \
  -l app.kubernetes.io/component=agent-operator \
  --for=condition=Ready --timeout=120s
```

**Verify the managed Gateway:**

```bash
kubectl -n assayd-gateway get gateway assayd
kubectl -n assayd-gateway rollout status deploy/assayd --timeout=300s
```

### Optional ingress NetworkPolicy

On a CNI that enforces Kubernetes NetworkPolicy, set these chart values on a
gateway-enabled install:

```yaml
gateway:
  enabled: true
  ingressPolicy:
    enabled: true
    gatewayPodLabels:
      gateway.networking.k8s.io/gateway-name: assayd  # Example only; verify on your dataplane Pods.
```

Use stable labels that identify only the **serving Gateway proxy Pods** in
`gateway.namespace`. Check the serving Service's selector and its Pods; don't
select the Gateway controller or use the Gateway object's own labels. A wrong
selector can block traffic even while Kubernetes accepts the policy. The chart
derives the operator Pod selector from its Deployment for direct Agent Card
reads and candidate evals. Restrict who can create Pods or change Pod labels
in both source namespaces: these selectors match labels, not ServiceAccounts.

The operator writes `NetworkPolicy/assayd-ingress` in each managed run
namespace. It restricts **ingress** only and does not replace authentication.
Kubernetes combines allow rules from all policies selecting a Pod; audit other
policies and verify permitted Gateway traffic and blocked direct traffic on
your CNI. The default kind CNI does not enforce this policy.

Disabling the flag or rolling back the chart does **not** remove policies
already written. To intentionally restore direct access after disabling, have
a cluster administrator verify and delete `assayd-ingress` by name in each
intended run namespace. Do not delete other policies. Uninstalling while
retaining run namespaces also retains their ingress policies.

### Restricting agent egress (not managed by assayd)

assayd creates **no egress policy**. An agent Pod can call an MCP server, or
any other endpoint, directly, bypassing the gateway's tool policy. An
operator-managed egress policy was designed and then deferred
([design 31](designs/31-egress-policy.md), [#296](https://github.com/Quinyte/assayd/issues/296)).

A cluster administrator can write one by hand. Put it in the **actual run
namespace** of each managed Agent workload. That is usually
`assayd-run-<agent-namespace>`, but long namespace names are truncated and
given a hash suffix, so read the name from the workload. If assayd recreates
that namespace, apply the policy again.

Set `spec.policyTypes: [Egress]` explicitly. A policy that has egress rules
and no `policyTypes` also isolates ingress. Unless another ingress policy
allows them, that can block serving traffic, card reads and evals. In the
usual topology all of those originate outside the run namespace, and replies
to them need no egress rule.

Allow egress to:

- **the Gateway's dataplane Pods**, for agents that call tools through
  `gateway.url`. That URL must be reachable from the Agent Pod. The gateway's
  in-cluster Service is recommended, because whether an external load balancer
  address matches a Pod peer depends on where your CNI evaluates traffic
  relative to address translation;
- **cluster DNS**, on ports 53/UDP and 53/TCP. CoreDNS is commonly labelled
  `k8s-app: kube-dns` in `kube-system`; verify the labels on your cluster;
- **every other destination your agents legitimately need**, such as model
  providers. For in-cluster workloads, use namespace and Pod selectors: some
  CNIs, GKE Dataplane V2 among them, do not match Pod traffic with `ipBlock`.
  Use `ipBlock` for external CIDRs. Whether an `ipBlock` matches a Service
  ClusterIP also depends on the CNI.

This project has **not measured** such a policy. assayd neither writes,
repairs nor checks it. In particular:

- Enforcement depends on your CNI, and NetworkPolicy is additive: another
  policy that selects the same Pods can allow more.
- Coverage of host-network Pods depends on the CNI. Traffic to and from the
  Pod's own node is a documented NetworkPolicy exception, so the policy cannot
  isolate the local node. A rule for the CoreDNS Pods does not
  make a NodeLocal DNSCache resolver reachable. The policy does not
  authenticate tool calls ([#81](https://github.com/Quinyte/assayd/issues/81)).
- An empty `podSelector` also selects Pods the operator does not create in
  that namespace.
- Do not name it `assayd-ingress`. When ingress management is enabled, the
  operator treats a non-terminating policy of that name without its Namespace
  owner reference as a collision. The Agent reads `RunNamespaceUnavailable`
  with reason `IngressPolicyCollision`, and managed workload convergence
  pauses. The operator leaves existing workloads in place.

Verify on a test workload before relying on it:

- from the **actual Agent Pod**, a fresh connection to one ready IP and port
  that the policy does not allow succeeds before the policy, fails after it
  takes effect (a timeout counts), and succeeds again once the policy is
  removed;
- the agent's tool call through the gateway still completes;
- DNS resolves through the Pod's configured resolver;
- required outbound dependencies still work, and so does serving traffic.

## 4. API keys

An Agent with no `expose` block, or with `spec.expose.a2a.auth: apikey`, is served under API keys. Callers send `Authorization: Bearer <key>`. The operator writes the policy; you write the keys.

**Two layers of access control:**

1. **Admission allowlist** (`admission.apiKeyWriters`): the chart's `assayd-api-keys` ValidatingAdmissionPolicy, scoped to run namespaces only, guards `ConfigMap`s carrying the `assayd.dev/api-keys` label. It admits the assayd operator, any identity in `admission.extraOperators`, and any user or group in `admission.apiKeyWriters`. Everyone else is refused any CREATE of a labelled `ConfigMap`, and any UPDATE where the old or the new object carries the label (so removing the label is guarded too) and the write changes `data`, `binaryData`, `labels`, `immutable`, or adds a finalizer or ownerReference. Default: `apiKeyWriters.groups: ["system:masters"]`. On kind, the admin is in `kubeadm:cluster-admins`, not `system:masters`; list it with `--set admission.apiKeyWriters.groups='{kubeadm:cluster-admins}'`. Check your identity with `kubectl auth whoami`.

2. **RBAC:** even if the admission policy allows the write, the caller needs Kubernetes RBAC grants. See [examples/README.md Prerequisites](../examples/README.md#prerequisites) for the complete permission list required by `api-key.sh`: namespace list (cluster-scoped), ConfigMap get/create/patch, and HTTPRoute get.

### Admission identities

On kind, add `kubeadm:cluster-admins` to `admission.backendWriters.groups` only if that group should write Backends. This allowlist applies in every namespace. The operator writes native tool routes without `admission.toolRouteWriters`. Leave that list empty unless you need hand-authored integration routes. These writer settings do not grant permission to write routes or Backends; use separate RBAC.

**Never list a broad group** (such as `system:authenticated` or `system:serviceaccounts`) in `admission.apiKeyWriters`, `admission.toolRouteWriters`, or `admission.backendWriters`. `system:serviceaccounts` covers all service accounts, not just the operator's. Identities matching these groups, given RBAC on the resource, pass the writer check in the admission policy. For tool routes, the policy's listener and hostname checks and the Gateway's `allowedRoutes` still apply (see [troubleshooting § route refused by admission](troubleshooting.md#route-refused-by-admission)), but for key sets and backends those are the only guardrails. Keep these lists to explicit administrators and automation identities.

**Where to write them:** a `ConfigMap` in the run namespace (`assayd-run-<agent-namespace>`), labelled `assayd.dev/api-keys: "true"`. Each `data` entry is JSON:

```json
{"keyHash":"sha256:<hex>","metadata":{"group":"<agent-namespace>"}}
```

`<hex>` is the lowercase hex SHA-256 of the key's bytes, with no trailing newline. agentgateway reads `data` only—`binaryData` entries are ignored. See [examples/api-key.sh](../examples/api-key.sh).

**Key propagation:** agentgateway reads key sets live. A new key takes effect within seconds to two minutes.

**One hash, one source:** each key’s hash must appear in exactly one labelled `ConfigMap`. If the same hash appears in two `ConfigMap`s with different groups, agentgateway 1.8.1 resolves it to the source that sorts last by namespace/name and assayd reports nothing. That is an administrator error, not a supported configuration.

Until you write a key, every API-key Agent reads `Ready=False`, reason `ApiKeySourceEmpty`.

## 5. First Agent and auth smoke test

Run these commands from the repository root. The examples use a public digest-pinned echo image—no build needed.

**Create the Agent:**

```bash
kubectl create namespace demo
kubectl apply -f examples/echo-suite.yaml -n demo
kubectl apply -f examples/echo-agent.yaml -n demo
```

**Wait for auth and registration separately.** The card fetch retries every 15 seconds and can lag the auth wait:

```bash
kubectl -n demo wait agent/echo --for=jsonpath='{.status.auth.mode}'=apikey --timeout=10m
kubectl -n demo wait agent/echo --for=condition=Registered --timeout=2m
```

**Write a key:**

```bash
RUN_NS=$(kubectl get ns -l assayd.dev/agent-namespace=demo -o jsonpath='{.items[0].metadata.name}')
PERMITTED=$(openssl rand -hex 32)
OTHER=$(openssl rand -hex 32)

PERMITTED_HASH=$(printf '%s' "$PERMITTED" | shasum -a 256 | cut -d' ' -f1)
OTHER_HASH=$(printf '%s' "$OTHER" | shasum -a 256 | cut -d' ' -f1)

kubectl apply -f - <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-api-keys
  namespace: ${RUN_NS}
  labels:
    assayd.dev/api-keys: "true"
data:
  demo-client: '{"keyHash":"sha256:${PERMITTED_HASH}","metadata":{"group":"demo"}}'
  other-client: '{"keyHash":"sha256:${OTHER_HASH}","metadata":{"group":"other"}}'
EOF
```

**Wait for Ready:**

```bash
kubectl -n demo wait agent/echo --for=condition=Ready --timeout=2m
```

**Run the auth smoke test.** Find the Gateway Service and test three cases:

```bash
GW_SVC=$(kubectl -n assayd-gateway get svc \
  -l gateway.networking.k8s.io/gateway-name=assayd \
  -o jsonpath='{.items[0].metadata.name}')
GW_URL="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8080"
BODY='{"message":{"messageId":"test-1","role":"ROLE_USER","parts":[{"text":"hello"}]}}'

# No key: expect 401
kubectl run test-nokey --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -w '\n%{http_code}\n' -X POST "${GW_URL}/message:send" \
  -H 'Host: echo.demo.assayd.internal' -H 'Content-Type: application/json' \
  -H 'A2A-Version: 1.0' -d "$BODY"

# Permitted key: expect 200
kubectl run test-permitted --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -w '\n%{http_code}\n' -X POST "${GW_URL}/message:send" \
  -H 'Host: echo.demo.assayd.internal' -H 'Content-Type: application/json' \
  -H 'A2A-Version: 1.0' -H "Authorization: Bearer ${PERMITTED}" -d "$BODY"

# Wrong group: expect 403
kubectl run test-wronggroup --rm -i --restart=Never --quiet --image=curlimages/curl:8.11.1 -- \
  curl -sS -w '\n%{http_code}\n' -X POST "${GW_URL}/message:send" \
  -H 'Host: echo.demo.assayd.internal' -H 'Content-Type: application/json' \
  -H 'A2A-Version: 1.0' -H "Authorization: Bearer ${OTHER}" -d "$BODY"
```

Expected: `401` (no key), `200` with task completed (permitted key), `403` (valid key, wrong group).

**Security note:** this shortcut passes keys on the `kubectl run` command line, so they appear in the Pod spec readable by anyone who can read Pods in `default`. Do not do this with keys you intend to keep.

## 6. Upgrading

**`helm upgrade` never updates `crds/`.** Apply them before every upgrade, after confirming the release below.

**Check the cluster version first.** Chart 0.7.0 refuses an install or upgrade on Kubernetes earlier than 1.33. Upgrade the cluster before the chart.

```bash
CONTEXT=my-cluster   # your kube context
kubectl --context "${CONTEXT:?}" version
helm list -A --kube-context "${CONTEXT:?}" | grep assayd
CANDIDATE_NS=        # the NAMESPACE column for assayd in the output above
```

**Confirm the release, and read the operator's namespace from the release itself.** This sets `RELEASE_NS` and `OPERATOR_NS` only when the release exists and owns exactly one operator Deployment. Do not continue until both are set.

```bash
read_operator_namespace() {
  local release_ns="${1:?set the release namespace}" manifest rows owned
  if ! manifest=$(helm --kube-context "${CONTEXT:?}" get manifest assayd -n "$release_ns"); then
    echo "could not read release 'assayd' in '${release_ns}': stop" >&2
    return 1
  fi
  # Each live Deployment the release renders: namespace, then Helm's ownership annotations.
  if ! rows=$(printf '%s\n' "$manifest" | kubectl --context "${CONTEXT:?}" get -f - --ignore-not-found \
      -o go-template='{{range .items}}{{if eq .kind "Deployment"}}{{printf "%q %q %q\n" .metadata.namespace (index .metadata.annotations "meta.helm.sh/release-name") (index .metadata.annotations "meta.helm.sh/release-namespace")}}{{end}}{{end}}'); then
    echo "could not read the release's objects: stop" >&2
    return 1
  fi
  # Every value is Go-quoted, so a newline, NUL or space inside one cannot
  # pass for an exact match. A missing annotations map makes kubectl fail
  # above; a missing key prints an empty value, which never matches.
  owned=$(printf '%s\n' "$rows" | awk -v want="\"assayd\" \"$release_ns\"" \
    'NF == 3 && ($2 " " $3) == want {gsub(/"/, "", $1); print $1}')
  if [ "$(printf '%s\n' "$rows" | grep -c .)" != 1 ] || [ "$(printf '%s\n' "$owned" | grep -c .)" != 1 ]; then
    echo "expected exactly one operator Deployment owned by release assayd in ${release_ns}; got: '${rows}': stop" >&2
    return 1
  fi
  printf '%s\n' "$owned"
}

unset RELEASE_NS OPERATOR_NS
if OPERATOR_NS=$(read_operator_namespace "${CANDIDATE_NS:?set CANDIDATE_NS}"); then
  RELEASE_NS=$CANDIDATE_NS
  echo "confirmed: release in ${RELEASE_NS}, operator in ${OPERATOR_NS}"
fi
```

### Path A: Upgrading from the published chart

This example upgrades a published 0.6.0 release with a bring-your-own Gateway to 0.7.0. Keep the Gateway and put your reviewed release overrides in a values file. If you used a managed Gateway, keep `gateway.managed: true` and its existing settings. Drop or update any `operator.image.digest` or `operator.image.tag` override. An old digest takes precedence over the chart's release image pin. Use `--reset-values` with the reviewed overrides, never `--reuse-values`.

Run this block from a fresh scratch directory. Set `VALUES_FILE` to the absolute path to your reviewed overrides and `KUBE_VERSION` to the server version reported above:

```bash
helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.7.0 --untar --untardir assayd-chart &&
helm template assayd ./assayd-chart/assayd --is-upgrade \
  --kube-version "${KUBE_VERSION:?set KUBE_VERSION to the server version}" \
  -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?set VALUES_FILE to your reviewed overrides}" > assayd-rendered.yaml
```

Stop if the render fails. Check that the operator Deployment in `assayd-rendered.yaml` uses the intended image, not the old release's digest. Compare the rendered Namespaces with the stored release manifest. If the chart stops rendering a Namespace you need, follow [Changing namespace settings](#changing-namespace-settings-on-an-existing-release) first.

Apply the CRDs server-side before upgrading, even though they are byte-identical to 0.6.0's. Use the same overrides you rendered:

```bash
: "${OPERATOR_NS:?confirm the release first}" "${RELEASE_NS:?confirm the release first}" "${VALUES_FILE:?}" &&
kubectl --context "${CONTEXT:?}" apply --server-side --force-conflicts -f assayd-chart/assayd/crds/ &&
helm --kube-context "${CONTEXT:?}" upgrade assayd oci://ghcr.io/quinyte/charts/assayd --version 0.7.0 \
  --reset-values -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" --timeout 5m
```

The upgrade does not change a bring-your-own Gateway. If you already use native tool policy, keep its configuration and approved Backends. Otherwise, check these requirements before enabling it:

- **A `tools` listener that admits routes from the Gateway namespace.** The operator writes its tool routes there. A Gateway with only `http` cannot serve them. A `tools` listener that admits only another namespace cannot either; the retired 0.5.0 walkthrough's admitted only `demo-tools`. If needed, change it to `from: Same`, as in [Path A](#path-a-published-chart-070-bring-your-own-gateway). Before that, delete the hand-written routes it served, or migrate them together with the Backend and policy they reference, and verify them. Moving only an `HTTPRoute` breaks its namespace-local Backend reference.
- **`gateway.url`** in your reviewed Helm overrides, set to that listener's in-cluster URL.
- **An approved Backend** for each MCP server, written by an operator or a trusted identity listed in `admission.backendWriters`. The writer also needs RBAC. `admission.toolRouteWriters` is not needed for the operator's routes. See [Admission identities](#admission-identities) and [Approving a tool Backend](#approving-a-tool-backend).

### Path B: Upgrading from a checkout

If you installed via Path B (from a checkout with `gateway.managed: true`), **do NOT switch to a published chart older than 0.6.0, or to any chart or values that stop rendering the managed Gateway**. Either would remove the Gateway. Upgrade with your existing chart directory and values:

```bash
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" apply --server-side --force-conflicts -f charts/assayd/crds/
helm --kube-context "${CONTEXT:?}" upgrade assayd charts/assayd \
  -n "${RELEASE_NS:?set RELEASE_NS to your release namespace}" \
  -f charts/assayd/values-quickstart.yaml \
  --set operator.image.repository=your-registry/assayd-operator \
  --set "operator.image.tag=${IMAGE_TAG}" \
  --set 'admission.apiKeyWriters.groups={system:masters,kubeadm:cluster-admins}' \
  --timeout 5m
```

Keep the same `operator.image.*` overrides you used at install. If you built a new image, set `IMAGE_TAG` to its tag.

### Check the upgraded operator

After a successful upgrade, read the operator namespace again using the function from the confirmation block. The old namespace may still exist even if the operator moved. For Path A, check that the live Deployment uses the image you checked in the render. For Path B, check that it uses the intended local build.

```bash
OPERATOR_NS=$(read_operator_namespace "${RELEASE_NS:?confirm the release first}") &&
kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get deploy assayd-agent-operator \
  -o jsonpath='{.spec.template.spec.containers[?(@.name=="operator")].image}{"\n"}'
```

Stop if either command fails or the image is not the one you expected.

### Changing namespace settings on an existing release

On an upgrade, Helm deletes every object the previous release revision rendered and the new revision does not, unless the **live** object carries `helm.sh/resource-policy: keep`. That includes Namespaces. (On uninstall, Helm reads `keep` from the stored manifest instead.) Chart 0.6.0 and later render the operator Namespace and the managed Gateway Namespace with `keep`. A Namespace from an older chart may not have it, and **the chart does not check** the live annotation.

Before you set `createNamespace=false`, change `namespace` or `gateway.namespace`, or turn `gateway.managed` off on an existing release:

1. Find the revision Helm compares against:
   ```bash
   helm --kube-context "${CONTEXT:?}" history assayd -n "${RELEASE_NS:?}"
   ```
   The upgrade baseline is the latest revision whose status is `deployed`. If none is `deployed`, stop: the baseline is not clear, and this procedure does not cover it.

2. List the Namespaces that revision rendered (the manifest read must succeed):
   ```bash
   REV=1  # the deployed revision from step 1
   if manifest=$(helm --kube-context "${CONTEXT:?}" get manifest assayd -n "${RELEASE_NS:?}" --revision "${REV:?}"); then
     echo "$manifest" | grep -A2 '^kind: Namespace'
   else
     echo "could not read the manifest: stop here" >&2
   fi
   ```
   A Namespace that is not listed is not at risk. If the read failed, stop: an empty list is not proof that nothing is at risk.

3. Mark every listed Namespace that your change stops rendering, directly on the cluster:
   ```bash
   NS=assayd-system  # each namespace from step 2
   : "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" annotate namespace "${NS:?}" helm.sh/resource-policy=keep --overwrite
   ```
   Helm checks the live object, so this is enough; no extra upgrade is needed. If you are unsure which Namespaces the change stops rendering, mark every listed one: `keep` only stops Helm deleting it.

4. Check each one:
   ```bash
   kubectl --context "${CONTEXT:?}" get namespace "${NS:?}" -o jsonpath='{.metadata.annotations.helm\.sh/resource-policy}'
   # Expected: keep
   ```

5. Then upgrade with the change.

A listed Namespace without a live `keep` is deleted, with everything in it, by the upgrade that stops rendering it.

### Wait for the operator

**Chart versions after 0.5.0** (containing #229): the operator Deployment uses `RollingUpdate` with `maxUnavailable: 100%` under the `prod` profile. Kubernetes can scale down all old replicas without waiting for a replacement to be Ready; a replacement can start while an old pod is terminating and takes the lease once it is released or expires. This causes a short reconciliation pause during the upgrade (typically seconds); agents keep serving because the operator is not on the data path.

**`helm --wait` can return with zero Ready operator Pods.** Helm waits for `replicas − maxUnavailable` Ready (Helm v3.19 `ready.go` lines 290–307), which is zero. Helm still waits for the ReplicaSet and observed generations; other resources can still block `--wait`, and `--atomic` does not roll back merely because no operator Pod became Ready. Use the snippet below.

**Chart 0.5.0 and earlier**: the upgrade can stall with the OLD leader still running (#229). The simple "any Ready pod" check would print success while the new pods are stuck.

Paste this AFTER `helm install` or `helm upgrade`. For an upgrade, [check the upgraded operator](#check-the-upgraded-operator) first to refresh `OPERATOR_NS`:

```bash
# Wait for the operator Deployment to have a Ready pod of the CURRENT template.
# Works for first installs and upgrades. These four together prove readiness:
#   observedGeneration == generation, updatedReplicas == replicas,
#   replicas == spec.replicas (no ACTIVE old-RS pods; FilterActivePods excludes
#   deletion-timestamped Pods), readyReplicas >= 1.
: "${CONTEXT:?}" "${OPERATOR_NS:?read the operator namespace first}"
DEPLOY=assayd-agent-operator
ready=""; err="no read attempted"; errf=$(mktemp) && errok=1 || { errf=/dev/null; errok=""; }
end=$((SECONDS + 180))  # starts no new read after 3 minutes
while :; do
  t=$(( end - SECONDS )); [ "$t" -le 0 ] && break; [ "$t" -gt 5 ] && t=5
  if out=$(kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get deploy "$DEPLOY" --request-timeout="${t}s" \
      -o jsonpath='{.metadata.generation}|{.status.observedGeneration}|{.spec.replicas}|{.status.updatedReplicas}|{.status.replicas}|{.status.readyReplicas}' 2>"$errf"); then
    err=""; IFS='|' read -r gen obs spec upd rep rdy <<<"$out"
    if [ "$obs" = "$gen" ] && [ "${upd:-0}" = "$spec" ] && [ "${rep:-0}" = "$spec" ] && [ "${rdy:-0}" -ge 1 ]; then
      echo "Operator ready (replicas=$spec, ready=$rdy)"; ready=1; break
    fi
  else
    if [ -n "$errok" ]; then err=$(cat "$errf"); [ -n "$err" ] || err="kubectl failed and printed no error"
    else err="kubectl failed; its error was not captured because mktemp failed"; fi
  fi
  sleep 2
done
[ -z "$errok" ] || rm -f "$errf"
if [ -z "$ready" ]; then
  if [ -n "$err" ]; then echo "Could not read the Deployment, so readiness is unknown: $err"
  else echo "Operator not ready within 3 minutes."; fi
fi
```

**If it stalls (chart 0.5.0 and earlier)**: the old leader keeps running, the new pods stay unready. Scale the Deployment to 0 and back. This is a short reconcile pause; serving traffic is unaffected:

```bash
REPLICAS=$(kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get deploy assayd-agent-operator -o jsonpath='{.spec.replicas}')
kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" scale deploy assayd-agent-operator --replicas=0
kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" scale deploy assayd-agent-operator --replicas="$REPLICAS"
# Then re-run the wait loop above
```

**If you skip the CRD step on an older install** (for example, upgrading from 0.4.x), missing CRDs or status fields can leave gated Agents at `GatesSkipped=True/EvalSuiteCRDAbsent` or `GatesPassed=False/EvalRecordNotKept`, or gateway-enabled Agents at `PolicyApplyIncomplete=True/AuthRecordNotKept`. An install already using 0.6.0's CRDs has the same schema as 0.7.0. If you left older CRDs in place, apply the target CRDs, wait the configurable `evalSuiteCheckInterval` (default 30 s), then trigger a reconcile:

```bash
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" annotate agent -n demo echo assayd.dev/refresh-requested="$(date +%s)" --overwrite
```

**CRD validation after upgrade:** As in 0.6.0, `spec.card.path` refuses paths with `?`, `#`, `%`, spaces or non-ASCII bytes. CRD validation ratcheting preserves stored values that no longer pass: status writes and unrelated spec edits succeed while the invalid path is **unchanged**; changing the path to another invalid value is refused.

**Admission policies after upgrade:** These two policies were already in 0.6.0:

- `assayd-gateway-backends`: reserves `AgentgatewayBackend` creates and protected updates, including label changes, to operators and `admission.backendWriters` (default: `groups: ["system:masters"]`). Use `backendWriters` for identities that author Backends — a Backend's static host can name any in-cluster Service.
- `assayd-run-namespace-routes`: reserves HTTPRoute and GRPCRoute in run namespaces to operators only. Routes in a run namespace can reach an Agent's revision Service with no `<agent>-auth`. Tool route authors (via `toolRouteWriters`) attach to the `tools` listener, not to run namespaces; adding them to `backendWriters` does not help here and grants unrelated Backend access.

**Audit existing resources:** these policies do not retroactively check existing Backends or routes, nor do they check whether existing destinations are safe. Before updating hand-authored Backends, ensure the authoring identity is in `backendWriters` or is an operator. Routes in run namespaces by non-operators must be migrated before updating.

## Approving a tool Backend

An `AgentgatewayBackend` names an MCP server destination. For the operator to route traffic to it, the Backend must be **approved**: labelled with the current attestation token.

The chart's `assayd-gateway-backends` admission policy ([design 07 A8](designs/07-umbrella-chart-ci.md#a8-2026-12-07-176--agentgatewaybackend-and-run-namespace-routes-reserved-to-operators)) reserves creating or labelling a Backend to operators and identities in `admission.backendWriters`. See [Admission identities](#admission-identities). The writer still needs Kubernetes RBAC for the write.

To opt in a trusted admin group, add it to `admission.backendWriters.groups` in your reviewed Helm values, or use this flag when installing or [upgrading](#6-upgrading):

```bash
--set 'admission.backendWriters.groups={system:masters,your-backend-admin-group}'
```

Name your own admin group; do not copy a group from another cluster. This flag replaces the list, so include any existing groups you still trust. Admission changes can take a few seconds to apply, so retry a denial from `assayd-gateway-backends` just after `helm upgrade`.

**Approved Backend shape (design 30):** exactly ONE `static` target with a literal `host` (the MCP server's cluster DNS name) and an explicit `port`. `sessionRouting: Stateless`. No `selector` targets, `backendRef` targets, multiple targets, or Stateful routing. Example:

```yaml
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: my-mcp-backend
  namespace: assayd-gateway  # the gateway.namespace
  labels:
    assayd.dev/tool-backend: "<token>"  # from the approval procedure below
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: my-mcpserver
      static:
        host: mcpserver.my-namespace.svc.cluster.local
        port: 8080
```

Backend shapes outside this approval set are refused with `ToolBackendNotApproved`.

**Two RBAC fences, which assayd does not verify.** The approval scheme assumes both; configure them yourself, through install and through any repair:

1. **Only reserved writers write Backends in the Gateway namespace.** Grant `create`, `update`, `patch` and `delete` on `agentgatewaybackends` there only to the identities in `admission.backendWriters` (and the operator). The admission policy `assayd-gateway-backends` refuses other identities' new writes, but it cannot take away an RBAC grant, and objects written before it existed are not re-checked.
2. **Only the operator creates, mutates or deletes the attestation ConfigMaps.** Grant `create`, `update`, `patch` and `delete` on `ConfigMap/assayd-tool-attestation` in the operator namespace to the operator alone; the operator creates it on startup and recreates it after deletion. Grant `create`, `update`, `patch` and `delete` on `ConfigMap/assayd-tool-admission-expected` to the operator plus whoever runs Helm for this release (Helm creates it at install). Anyone who can edit the first can mint an approval; anyone who can edit the second can redefine what "effective" admission means.

The chart also grants `get` on `assayd-tool-attestation` to the `backendWriters` users and groups, so they can read the token. That is a convenience for the procedure below, not a fence.

**Procedure:**

1. Read the current attestation token:
   ```bash
   CONTEXT=my-cluster         # your kube context
   OPERATOR_NS=assayd-system  # where the operator runs
   if TOKEN=$(kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get configmap assayd-tool-attestation -o jsonpath='{.data.token}') && [ -n "$TOKEN" ]; then
     echo "Token: $TOKEN"
   else
     unset TOKEN
     echo "No attestation token: stop here" >&2
   fi
   ```
   Do not prepare `backend.yaml` if the read failed or no token was returned. If `lossPending` is set, wait for the operator to finish recovering before retrying.

2. For a new Backend, save the YAML above as `backend.yaml`, with your Gateway namespace, target and current token in place of the example values. Test admission with a server-side dry run. If it is refused, nothing is created; check the writer identity and its RBAC before retrying.
   ```bash
   : "${TOKEN:?read the current attestation token first}" &&
   kubectl --context "${CONTEXT:?}" create --dry-run=server -f backend.yaml &&
   kubectl --context "${CONTEXT:?}" create -f backend.yaml
   ```

   If the Backend already exists, label it with the token instead:
   ```bash
   GATEWAY_NS=assayd-gateway  # the gateway.namespace
   BACKEND=my-mcp-backend     # your Backend name
   kubectl --context "${CONTEXT:?}" -n "${GATEWAY_NS:?}" label agentgatewaybackend "${BACKEND:?}" assayd.dev/tool-backend="${TOKEN:?}" --overwrite
   ```

**Re-attestation:** if the admission binding is recreated (deleted and re-created), or if the operator observes its authority has lapsed, every existing approval is invalidated. Backends must be re-labelled with the new token. The operator reports `ToolBackendNotReattested` for Backends whose label does not match the current token.

## 7. Uninstalling

```bash
CONTEXT=my-cluster   # your kube context
helm list -A --kube-context "${CONTEXT:?}" | grep assayd
CANDIDATE_NS=        # the NAMESPACE column for assayd in the output above
```

**Confirm the release, and read the operator's namespace from the release itself.** This sets `RELEASE_NS` and `OPERATOR_NS` only when the release exists and owns exactly one operator Deployment. Every command below that changes the cluster refuses to run while either is unset.

```bash
unset RELEASE_NS OPERATOR_NS
if manifest=$(helm --kube-context "${CONTEXT:?}" get manifest assayd -n "${CANDIDATE_NS:?set CANDIDATE_NS}"); then
  # Each live Deployment the release renders: namespace, then Helm's ownership annotations.
  if rows=$(printf '%s\n' "$manifest" | kubectl --context "$CONTEXT" get -f - --ignore-not-found \
      -o go-template='{{range .items}}{{if eq .kind "Deployment"}}{{printf "%q %q %q\n" .metadata.namespace (index .metadata.annotations "meta.helm.sh/release-name") (index .metadata.annotations "meta.helm.sh/release-namespace")}}{{end}}{{end}}'); then
    # Every value is Go-quoted, so a newline, NUL or space inside one cannot
    # pass for an exact match. A missing annotations map makes kubectl fail
    # above; a missing key prints an empty value, which never matches.
    owned=$(printf '%s\n' "$rows" | awk -v want="\"assayd\" \"$CANDIDATE_NS\"" \
      'NF == 3 && ($2 " " $3) == want {gsub(/"/, "", $1); print $1}')
    if [ "$(printf '%s\n' "$rows" | grep -c .)" = 1 ] && [ "$(printf '%s\n' "$owned" | grep -c .)" = 1 ]; then
      RELEASE_NS=$CANDIDATE_NS OPERATOR_NS=$owned
      echo "confirmed: release in ${RELEASE_NS}, operator in ${OPERATOR_NS}"
    else
      echo "expected exactly one operator Deployment owned by release assayd in ${CANDIDATE_NS}; got: '${rows}': stop" >&2
    fi
  else
    echo "could not read the release's objects: stop" >&2
  fi
else
  echo "no release 'assayd' in '${CANDIDATE_NS}': stop" >&2
fi
```

**Take a cluster-wide inventory first** (this command must succeed):

```bash
kubectl --context "${CONTEXT:?set CONTEXT to your kube context}" get agents,evalsuites -A -o wide
```

If this command fails, stop: you do not have an inventory.

If any Agent or EvalSuite you are **not** deleting still needs this operator, stop: its workloads will lose reconciliation, its finalizer will block the CRD purge, and leftover run namespaces will stay orphaned. Uninstall only after every resource you intend to remove is deleted **and gone** (no finalizers pending).

**Choose exactly ONE option below.** After a scoped deletion, skip to [Before uninstalling](#before-uninstalling-check-which-namespaces-will-survive).

### Option 1: Scoped deletion (specific namespaces, then skip to uninstall)

Delete Agents and EvalSuites from chosen namespaces while the operator is running—it clears finalizers and collects cross-namespace workloads:

```bash
NS=demo  # namespace to delete from
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" delete agents -n "${NS:?set NS to namespace}" --all
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" delete evalsuites -n "${NS:?}" --all
```

Repeat for each namespace. Wait until gone:

```bash
kubectl --context "${CONTEXT:?}" get agents,evalsuites -n "${NS:?}" 2>&1 | grep -q 'No resources'
```

**After scoped deletion, skip Option 2 and proceed to [Before uninstalling](#before-uninstalling-check-which-namespaces-will-survive).**

### Option 2: Whole-cluster deletion (all Agents and EvalSuites, then uninstall)

**This deletes every Agent and EvalSuite in the cluster.** Run only if you intend to remove the operator entirely and have no other Agents to keep:

```bash
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" delete agents --all-namespaces --all
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" delete evalsuites --all-namespaces --all
```

Wait until every resource is gone:

```bash
kubectl --context "${CONTEXT:?}" get agents,evalsuites -A
# Expected: No resources found
```

### Before uninstalling, check which Namespaces will survive

`helm uninstall` deletes every Namespace the release rendered unless the release's **stored** manifest marks it `helm.sh/resource-policy: keep`. A live annotation added with `kubectl annotate` does not count here. Read `helm --kube-context "${CONTEXT:?}" get manifest assayd -n "${RELEASE_NS:?}"` and look for `helm.sh/resource-policy: keep` in the annotations of each `kind: Namespace` document. Chart 0.6.0 marks the operator Namespace and, if enabled, the managed Gateway Namespace. Chart 0.5.0 does not mark the operator Namespace and renders no Gateway Namespace. If a Namespace you need to keep is not marked, stop, and upgrade the release to this chart first by following [Changing namespace settings on an existing release](#changing-namespace-settings-on-an-existing-release). Its steps work from the deployed revision and mark each at-risk Namespace live, so the upgrade does not delete those Namespaces. (Other objects the new values stop rendering, such as the managed Gateway when `gateway.managed` is turned off, are still removed.) Then check the stored manifest again: a Namespace it still lists now carries `keep`, and one it no longer lists is not touched by uninstall.

Then uninstall:

```bash
helm --kube-context "${CONTEXT:?}" uninstall assayd -n "${RELEASE_NS:?confirm the release first}"
```

This removes the operator and admission policies, and every rendered Namespace not marked `keep`.

To delete retained namespaces intentionally:

```bash
kubectl --context "${CONTEXT:?}" delete namespace "${OPERATOR_NS:?confirm the release first}"
# only if gateway.managed was true; set GATEWAY_NS to gateway.namespace (default assayd-gateway)
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" delete namespace "${GATEWAY_NS:?set GATEWAY_NS to the retained Gateway namespace}"
```

**`createNamespace=false`:** Skips rendering the operator Namespace. Use when the namespace already exists and was not created by this release. It does not adopt the namespace or affect the managed Gateway namespace. On an existing release, follow [Changing namespace settings on an existing release](#changing-namespace-settings-on-an-existing-release) first.

### Whole-cluster CRD purge

CRDs remain after `helm uninstall`. To remove them:

```bash
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" delete crd agents.assayd.dev evalsuites.assayd.dev
```

**This deletes all stored Agents and EvalSuites cluster-wide.** Leftover run namespaces (`assayd-run-*`) from incomplete deletions must be deleted manually; the operator normally deletes a run namespace when its last Agent is gone.

## 8. Verifying artifacts

Verify the published v0.7.0 chart using the OCI digest recorded in the [GitHub release](https://github.com/Quinyte/assayd/releases/tag/v0.7.0), not the mutable tag. Pull that same digest after verifying its signature:

```bash
CHART=ghcr.io/quinyte/charts/assayd
CHART_DIGEST=sha256:49afd329e1136dcfeb3be777724d99e5442c6d11bc58a92a97201ce641488f70

cosign verify "${CHART}@${CHART_DIGEST}" \
  --certificate-identity 'https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/v0.7.0' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' &&
helm pull "oci://${CHART}@${CHART_DIGEST}"
```

Read `operator.image.digest` from the verified chart. See [Verify a release](supply-chain.md#verify-a-release) for the operator image signature and attestations.

## 9. Not shipped today

See [docs/roadmap/v0.6.md §5](roadmap/v0.6.md#5-out-of-scope-for-v06):

- Budgets at the gateway (`spec.budget` is refused at admission). The tool allowlist and rate limit are operator-compiled for one `spec.tools` binding; see [Approving a tool Backend](#approving-a-tool-backend)
- More than one tool binding or target per Agent, and per-caller tool isolation
- Egress NetworkPolicy (the [opt-in policy](#optional-ingress-networkpolicy) restricts ingress only)
- Card/image signature verification (`ImageSignatureUnverified` is True when reported, not guaranteed to be reported)
- Paging on degraded conditions
- SPIRE integration

## Troubleshooting

See [troubleshooting.md](troubleshooting.md).
