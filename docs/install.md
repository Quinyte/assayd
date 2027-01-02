# Installing assayd

This guide is pinned to v0.11.0. Use Path A only once the [verified GitHub release](https://github.com/Quinyte/assayd/releases/tag/v0.11.0) exists with its exact tag and digest record. Until then, use the [v0.10.0 install guide](https://github.com/Quinyte/assayd/blob/v0.10.0/docs/install.md) for a stable installation. This guide takes a fresh cluster to a working assayd install with the gateway enabled. For a walkthrough that shows the eval gate holding a bad revision, see [the echo agent](../examples/echo.md). If you already use kgateway, see the [optional A2A edge guide](guides/kgateway.md); agentgateway remains the assayd policy gateway. For routing kagent-managed agents through the gateway, see [guides/kagent.md](guides/kagent.md). For agentgateway diagnostics and route ownership, see [guides/agentgateway.md](guides/agentgateway.md).

**What you get:** authentication, the eval gate and, optionally, native tool policy. The operator emits each **new** API-key Agent's route and `AgentgatewayPolicy`; a route published before the compiler, or whose status was lost, has no new policy written and authentication is not guaranteed—it is reported as `Adopt` (see [status.md](status.md)). On an Agent that declares a gate, new candidates are held until they pass; a revision already serving is never re-evaluated. The gate has three exceptions:

- **No gate declared** (or the gate removed): `GatesSkipped=True/NoGatesDeclared`.
- **EvalSuite CRD absent**: `GatesSkipped=True/EvalSuiteCRDAbsent`.
- **Admitted rollback pin**: `GatesBypassed=True/PinnedRollback` — unless the eval record already says Passed for that revision, in which case the pin serves without a bypass message. A pin to a revision with no recorded pass is refused, so after you add a gate there is nothing to roll back to until two revisions have passed.

Check the gate status before relying on it; see [status.md § Gate exceptions](status.md#gate-exceptions). From v0.6.0, with the gateway enabled, the operator also publishes a tool allowlist and an optional per-minute rate limit. It does so for each complete `spec.tools` binding of the serving revision, and of a revision at the gate on the tool hosts that the serving one does not use (see [Evals and tools](#evals-and-tools)), with `requiresApproval` unset or false, against an [approved Backend](#approving-a-tool-backend). `ToolPolicyApplied=True` reports control-plane convergence, not enforcement on every proxy. The operator attaches the tool route to the Gateway's `tools` listener from the Gateway namespace. On a bring-your-own Gateway, that listener must exist and admit routes from the Gateway namespace; the managed Gateway's `tools` listener does. The policy covers only calls an agent sends through the gateway, to the base URL in `gateway.url` with the tool host the [Agent contract](agent-contract.md#calling-an-mcp-tool) names, because agent egress is not restricted. No budget is enforced. Ingress NetworkPolicy is [opt-in](#optional-ingress-networkpolicy). See [Not shipped today](#9-not-shipped-today).

## Prerequisites

| Component | Version | Source |
|-----------|---------|--------|
| Kubernetes | `>=1.33.0-0` (chart 0.11.0 and checkout; published charts up to 0.6.0 declare `>=1.30.0-0`) | `charts/assayd/Chart.yaml` |
| Gateway API CRDs | `v1.7.1`, standard channel | `hack/lib.sh` |
| agentgateway | `1.8.1` | `hack/lib.sh` |
| Helm | 3.x | — |

Chart 0.11.0 and the checkout chart require Kubernetes 1.33 or later ([ADR-0037](decisions/0037-kubernetes-floor-1-33.md)). CI measures that floor in the `envtest (Kubernetes 1.33)` and `e2e (k3d, Kubernetes 1.33)` lanes. Published charts up to 0.6.0 declare 1.30, but the API server on 1.30 refuses `TLSRoute`'s `isIP()` validation rule, measured with Gateway API v1.6.0. The v1.7.1 standard CRDs in this guide keep that rule.

Gateway API CRDs are shared by every Gateway API controller in the cluster, so agree the version with their owners first. The standard bundle also installs the `safe-upgrades.gateway.networking.k8s.io` ValidatingAdmissionPolicy. From v1.7.0 it refuses Gateway API CRDs older than v1.7.0, so going back to an earlier bundle means removing that policy first.

**CI lanes** (skipped on docs-only PRs):

- `e2e (k3d)` — installs Gateway API and agentgateway, runs the full gateway tests
- `e2e (kind)` — no gateway, skips gateway-dependent tests (and the NetworkPolicy check; kind's default CNI does not enforce it)
- `quickstart (kind)` — installs the gateway stack on kind through `hack/quickstart.sh`, then follows [examples/echo.md](../examples/echo.md) and [examples/my-agent](../examples/my-agent/) on it
- `upgrade (kind)` — tests CRD upgrades from prior releases
- `envtest (Kubernetes 1.33)` and `e2e (k3d, Kubernetes 1.33)` — the envtest and e2e suites, gateway included, at the chart's floor
- `e2e (k3d, Kubernetes 1.37)` — the e2e suite, gateway included, on the highest Kubernetes minor CI tests

For the current jobs, see [`.github/workflows/ci.yml`](../.github/workflows/ci.yml). [Status history § Build state](research/status-history-2026-12.md#build-state) is a dated snapshot that predates the floor lanes.

## 1. Install Gateway API CRDs

Set `CONTEXT` to the intended kube context before setup. Keep that same kubeconfig and `CONTEXT` for Gateway setup, installation, operator readiness, and the shared walkthrough. Stop if a setup command fails.

<!-- assayd-release:gateway-api -->
```bash
kubectl --context "${CONTEXT:?}" apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.7.1/standard-install.yaml
```

## 2. Install agentgateway

<!-- assayd-release:agentgateway -->
```bash
helm --kube-context "${CONTEXT:?}" upgrade --install agentgateway-crds oci://ghcr.io/agentgateway/charts/agentgateway-crds \
  --version 1.8.1 -n agentgateway --create-namespace &&
helm --kube-context "${CONTEXT:?}" upgrade --install agentgateway oci://ghcr.io/agentgateway/charts/agentgateway \
  --version 1.8.1 -n agentgateway --wait --timeout 5m
```

## 3. Install the chart

Use the **published chart** for a released operator image, or install **from a checkout** to test a local build.

<!-- Keep these anchors for existing links to Path A. -->
<a name="path-a-published-chart-050-bring-your-own-gateway"></a>
<a name="path-a-published-chart-060-bring-your-own-gateway"></a>
<a name="path-a-published-chart-0110-rc2-bring-your-own-gateway"></a>

### Prepare the Gateway for Path A

The chart can render a Gateway with `gateway.managed: true` and the [managed Gateway settings in Path B](#path-b-from-a-checkout-managed-gateway). This example creates a Gateway outside Helm. If you already manage a Gateway, check it against the [Gateway requirements](troubleshooting.md#appendix-gateway-requirements) instead of replacing it. For a fresh Gateway, create and label its namespace, then create the Gateway.

<!-- assayd-release:gateway-namespace -->
```bash
kubectl --context "${CONTEXT:?}" create namespace assayd-gateway &&
kubectl --context "${CONTEXT:?}" label namespace assayd-gateway \
  pod-security.kubernetes.io/enforce=baseline \
  pod-security.kubernetes.io/enforce-version=latest
```

<!-- assayd-release:gateway -->
```bash
kubectl --context "${CONTEXT:?}" apply -f - <<'EOF'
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

**Wait for the Gateway and its data plane.** A `Programmed` Gateway can still have no endpoints, and its data-plane Deployment may not exist yet. Wait for the Deployment to be created before checking its rollout. Do not install the chart unless all three checks pass:

<!-- assayd-release:gateway-ready -->
```bash
kubectl --context "${CONTEXT:?}" -n assayd-gateway wait --for=condition=Programmed gateway/assayd --timeout=180s &&
kubectl --context "${CONTEXT:?}" -n assayd-gateway wait --for=create deploy/assayd --timeout=120s &&
kubectl --context "${CONTEXT:?}" -n assayd-gateway rollout status deploy/assayd --timeout=300s
```

Set `RELEASE_NS` to an existing namespace (`default` in this example), and `OPERATOR_NS` to the operator namespace (`assayd-system` unless you change `.Values.namespace`). The chart creates the operator namespace; `-n` is where Helm stores the **release record**. Set `VALUES_FILE` to the absolute path to your reviewed overrides. For the Gateway above, start with:

<!-- assayd-release:gateway-values -->
```yaml
gateway:
  enabled: true
  managed: false
  namespace: assayd-gateway
  name: assayd
  servingUrl: http://assayd.assayd-gateway.svc.cluster.local:8080
  url: http://assayd.assayd-gateway.svc.cluster.local:8081
```

On kind, include `kubeadm:cluster-admins` in `admission.apiKeyWriters.groups` alongside `system:masters`. On other clusters, use the identities described in [Admission identities](#admission-identities). Do not override the chart's pinned operator image. If this install will use tool Backends, [select a Backend writer](#backend-approval-procedure) before installing.

### Path A: Published chart 0.11.0 (bring-your-own Gateway)

For the published chart, [prepare the Gateway and your values](#prepare-the-gateway-for-path-a) first. Use the same explicit `CONTEXT` here.

#### Check the published version

Pull the published version in an empty scratch directory. Stop unless Helm reports the chart OCI manifest digest from [Verifying artifacts](#8-verifying-artifacts). Do not install this tag-pulled archive.

<!-- assayd-release:chart-pin -->
```bash
helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.11.0
```

#### Install this version

Use the absolute `ASSAYD_CHART_FILE` selected in [Verifying artifacts](#8-verifying-artifacts). Do not use the archive from the version pull.

<!-- assayd-release:install -->
```bash
helm --kube-context "${CONTEXT:?}" install assayd "${ASSAYD_CHART_FILE:?}" \
  -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" --timeout 5m
```

**`gateway.namespace` is load-bearing.** An admission policy reserves route authorship by comparing a route's `parentRef` namespace to this value. Point it at the wrong namespace and the reservation matches nothing.

### Check operator readiness for Path A

**Wait for the operator.** Under the `prod` profile (the default), two replicas run and only the leader is ever Ready—the standby waits for the lease. On a fresh install, wait until at least one pod is Ready. Do not continue to the walkthrough if no pod becomes Ready:

<!-- assayd-release:operator-ready -->
```bash
ready=""
for _ in $(seq 1 150); do   # retry with a two-second delay
  if kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get pods -l app.kubernetes.io/component=agent-operator \
      -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' \
      | grep -qx True; then ready=1; break; fi
  sleep 2
done
if [ -n "$ready" ]; then echo "Operator ready"; else
  echo "No operator pod became Ready during polling:"
  kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" describe pods -l app.kubernetes.io/component=agent-operator | tail -30
fi
```

**If a previous operator exists** (reinstall after `helm uninstall`, or an upgrade—see §6), use the upgrade wait instead: it waits for a pod from the NEW ReplicaSet, not just any Ready pod.

If it hangs, check pod events:

<!-- assayd-release:operator-diagnostics -->
```bash
kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" describe pods -l app.kubernetes.io/component=agent-operator
```

### Path B: From a checkout (managed Gateway)

Use the checkout's quickstart values to render the Gateway and its namespace while testing an operator build. Outside kind, build the operator image and push it to a registry your cluster can pull from.

**CRDValidationRatcheting:** the Agent CRD's transition rules (`optionalOldSelf=true`) rely on validation ratcheting, which is GA from Kubernetes 1.33, the chart's floor.

**On kind:** run `make quickstart` (`hack/quickstart.sh`). It creates its own kind cluster, builds and loads the operator image, installs the chart with the quickstart values, and applies `examples/`. It also runs an image registry in Docker, reachable only from your machine, so that `examples/try.sh` can run [an agent of your own](../examples/my-agent/README.md). `make quickstart-clean` removes both.

Quickstart does not change your shell's kubeconfig. Before continuing to §4 (API keys), set the private `KUBECONFIG` and `CONTEXT` in your shell. Use the exact path from the `export KUBECONFIG=...` line printed by quickstart:

```bash
export KUBECONFIG="/path/printed/by/quickstart"
CONTEXT=kind-assayd-quickstart
```

If you overrode `CLUSTER`, set `CONTEXT` to `kind-<CLUSTER>` instead (for example, `CONTEXT=kind-my-demo`).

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

   kubectl --context "${CONTEXT:?}" apply --server-side --force-conflicts -f charts/assayd/crds/
   helm --kube-context "${CONTEXT:?}" install assayd charts/assayd \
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
kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" wait pod \
  -l app.kubernetes.io/component=agent-operator \
  --for=condition=Ready --timeout=120s
```

**Verify the managed Gateway:**

```bash
kubectl --context "${CONTEXT:?}" -n assayd-gateway get gateway assayd
kubectl --context "${CONTEXT:?}" -n assayd-gateway rollout status deploy/assayd --timeout=300s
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

1. **Admission allowlist** (`admission.apiKeyWriters`): the chart's `assayd-api-keys` ValidatingAdmissionPolicy, scoped to run namespaces only, guards `ConfigMap`s carrying the `assayd.dev/api-keys` label. It admits the assayd operator, any identity in `admission.extraOperators`, and any user or group in `admission.apiKeyWriters`. Everyone else is refused any CREATE of a labelled `ConfigMap`, any UPDATE where the old or the new object carries the label (so removing the label is guarded too) and the write changes `data`, `binaryData`, `labels`, `immutable`, or adds a finalizer or ownerReference, and any DELETE of a labelled `ConfigMap`, except while its namespace is being deleted. Default: `apiKeyWriters.groups: ["system:masters"]`. On kind, the admin is in `kubeadm:cluster-admins`, not `system:masters`; list it with `--set admission.apiKeyWriters.groups='{kubeadm:cluster-admins}'`.

2. **RBAC:** even if the admission policy allows the write, the caller needs Kubernetes RBAC grants. See [What api-key.sh needs](../examples/echo.md#what-api-keysh-needs) for the complete permission list required by `api-key.sh`: namespace list (cluster-scoped), ConfigMap get/create/patch, and HTTPRoute get. Cleanup in the auth smoke test also needs `get` and `delete` on ConfigMap `demo-api-keys` in `assayd-run-demo` and Pod `assayd-auth-probe` in `demo`. Deleting the key set also needs the identity to pass the admission allowlist above, as writing it does. To prove their removal, the separate `kubectl wait --for=delete` also needs `list` and `watch` for the respective resource types and namespaces, with a field selector for each object's name.

Check the identity that will write the keys on your install context:

```bash
kubectl --context "${CONTEXT:?}" auth whoami
```

### Admission identities

For a single trusted Backend writer, use the [Backend approval procedure](#backend-approval-procedure). The Backend writer allowlist applies in every namespace. The operator writes native tool routes without `admission.toolRouteWriters`. Leave that list empty unless you need hand-authored integration routes. These writer settings do not grant permission to write routes or Backends; use separate RBAC.

**Deletes are reserved too.** Since 0.8.0 each of these policies refuses a DELETE from an identity it would not let write the object: key sets, tool routes on any listener but `http`, and Backends can be deleted by the operator and by the identities in the matching writer list, and the operator's own routes and policies by the operator alone. A cluster administrator outside those lists is refused, unless it impersonates the operator, which `cluster-admin` can: the reservation bounds delegated `delete` rights, not a cluster administrator. A DELETE in a namespace that is being deleted is admitted for anyone, so deleting a namespace still empties it, and the garbage collector may delete one that carries an ownerReference once its owner is gone. An ownerReference on a key set or tool route therefore lets whoever may delete its owner delete it; for that reason a ConfigMap or route that already carries one cannot be labelled as a key set or attached to the Gateway until the reference is removed. To remove an operator-owned object by hand, delete it as the operator's identity, for example `kubectl --as=system:serviceaccount:assayd-system:assayd-agent-operator delete ...`, or delete the Agent that owns it.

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

Use Bash from the repository root, with the same kubeconfig and explicit `CONTEXT` as your install. For a published install, use the fixtures from the exact release tag, not from the default branch. Review both fixtures before applying them. The echo image is digest-pinned; no build is needed. Use a fresh, disposable demo namespace. Stop if any block fails.

<!-- assayd-release:smoke-fixtures -->
```bash
kubectl --context "${CONTEXT:?}" create namespace demo &&
kubectl --context "${CONTEXT:?}" -n demo apply -f examples/echo-suite.yaml &&
kubectl --context "${CONTEXT:?}" -n demo apply -f examples/echo-agent.yaml
```

**Wait for auth and registration separately.** The card fetch retries every 15 seconds and can lag the auth wait.

<!-- assayd-release:smoke-register -->
```bash
kubectl --context "${CONTEXT:?}" -n demo wait agent/echo --for=jsonpath='{.status.auth.mode}'=apikey --timeout=10m &&
kubectl --context "${CONTEXT:?}" -n demo wait agent/echo --for=condition=Registered --timeout=2m
```

**Run the auth smoke test.** Use the API-key writer identity configured in §4. Run the whole block in one go with no shell or session recording. Only hashes go into the ConfigMap. The disposable bearer keys stay in the local subshell and go to curl through stdin on an already-running, digest-pinned client Pod. Do not put them in Pod fields, command arguments, or diagnostic logs. The Gateway listener in this example is HTTP inside the cluster; do not use production keys. A successful `kubectl exec` alone is not a successful transfer: each response must end with curl’s write-out for that probe, including a fresh random marker, the expected HTTP status, and a zero curl exit code. The marker is not sent to the Gateway.

<!-- assayd-release:smoke-auth -->
```bash
(
  set +x +v +a
  set -o pipefail
  unset SMOKE_ALLOWED_KEY SMOKE_OTHER_KEY SMOKE_NONCE SMOKE_RESPONSE SMOKE_TRAILER SMOKE_ALLOWED || exit 1

  kubectl --context "${CONTEXT:?}" auth whoami -o json |
    jq -es 'select(length == 1) | .[0] |
      select(.apiVersion == "authentication.k8s.io/v1" and .kind == "SelfSubjectReview") |
      .status.userInfo | select((.username | strings | test("\\S")) and
        (if has("groups") then (.groups | if type == "array" then all(.[];
          if type == "string" then test("\\S") else false end) else false end) else true end)) |
      {username, groups}' || { echo 'Could not confirm API-key writer identity' >&2; exit 1; }

  RUN_NS=$(kubectl --context "${CONTEXT:?}" get ns -l assayd.dev/agent-namespace=demo -o json |
    jq -ers 'select(length == 1) | .[0].items | select(length == 1) |
      .[0].metadata.name | select(. == "assayd-run-demo")') || exit 1
  GW_SVC=$(kubectl --context "${CONTEXT:?}" -n assayd-gateway get svc \
    -l gateway.networking.k8s.io/gateway-name=assayd -o json |
    jq -ers 'select(length == 1) | .[0].items | select(length == 1) |
      .[0].metadata.name | strings | select(test("\\A[a-z][a-z0-9-]{0,62}\\z"))') || exit 1
  GW_URL="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8080"

  SMOKE_ALLOWED_KEY=$(openssl rand -hex 32) && SMOKE_OTHER_KEY=$(openssl rand -hex 32) || exit 1
  [[ $SMOKE_ALLOWED_KEY =~ ^[a-f0-9]{64}$ && $SMOKE_OTHER_KEY =~ ^[a-f0-9]{64}$ &&
     $SMOKE_ALLOWED_KEY != "$SMOKE_OTHER_KEY" ]] || exit 1
  ALLOWED_HASH=$(builtin printf '%s' "$SMOKE_ALLOWED_KEY" | shasum -a 256 | cut -d' ' -f1) &&
  OTHER_HASH=$(builtin printf '%s' "$SMOKE_OTHER_KEY" | shasum -a 256 | cut -d' ' -f1) || exit 1

  kubectl --context "${CONTEXT:?}" create -f - <<EOF || exit 1
apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-api-keys
  namespace: ${RUN_NS}
  labels:
    assayd.dev/api-keys: "true"
data:
  demo-client: '{"keyHash":"sha256:${ALLOWED_HASH}","metadata":{"group":"demo"}}'
  other-client: '{"keyHash":"sha256:${OTHER_HASH}","metadata":{"group":"other"}}'
EOF

  kubectl --context "${CONTEXT:?}" -n demo wait agent/echo --for=condition=Ready --timeout=2m || exit 1
  kubectl --context "${CONTEXT:?}" -n demo run assayd-auth-probe --restart=Never \
    --image=curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69 \
    --command -- sleep 300 || exit 1
  kubectl --context "${CONTEXT:?}" -n demo wait pod/assayd-auth-probe --for=condition=Ready --timeout=2m || exit 1

  RUN_ID=$(openssl rand -hex 16) || exit 1
  [[ $RUN_ID =~ ^[a-f0-9]{32}$ ]] || exit 1
  probe() {
    {
      case "$1" in
        none) : ;;
        allowed) builtin printf 'header = "Authorization: Bearer %s"\n' "$SMOKE_ALLOWED_KEY" ;;
        wrong-group) builtin printf 'header = "Authorization: Bearer %s"\n' "$SMOKE_OTHER_KEY" ;;
        *) return 1 ;;
      esac
    } | kubectl --context "${CONTEXT:?}" -n demo exec -i --request-timeout=20s assayd-auth-probe -- \
      curl -q --config - --noproxy '*' -sS --max-time 8 --max-filesize 16384 -w "\nassayd-smoke:$2:%{http_code}:%{exitcode}" \
      -H 'Host: echo.demo.assayd.internal' -H 'A2A-Version: 1.0' -H 'Content-Type: application/json' \
      --data "{\"message\":{\"messageId\":\"${RUN_ID}-$1\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"hello\"}]}}" \
      "${GW_URL}/message:send"
  }

  capture_probe() {
    local SMOKE_NONCE SMOKE_RESPONSE SMOKE_TRAILER read_status=0
    SMOKE_NONCE=$(openssl rand -hex 16 2>/dev/null) || return
    [[ $SMOKE_NONCE =~ ^[a-f0-9]{32}$ ]] || return 1
    SMOKE_TRAILER=$'\n'assayd-smoke:"$SMOKE_NONCE:$2:0"
    # pipefail requires kubectl to succeed as well as the raw byte check.
    probe "$1" "$SMOKE_NONCE" 2>/dev/null | {
      # EOF returns 1; reaching a NUL or the byte limit returns 0.
      LC_ALL=C IFS= read -r -d '' -n "$((16384 + ${#SMOKE_TRAILER} + 1))" SMOKE_RESPONSE || read_status=$?
      [[ $read_status == 1 && $SMOKE_RESPONSE == *"$SMOKE_TRAILER" ]] || return 1
      builtin printf '%s' "${SMOKE_RESPONSE%"$SMOKE_TRAILER"}"
    }
  }
  if ! { capture_probe none 401 >/dev/null && SMOKE_ALLOWED=$(capture_probe allowed 200) &&
         capture_probe wrong-group 403 >/dev/null; }; then
    echo 'Auth smoke request failed: expected curl write-out and HTTP 401/200/403' >&2
    exit 1
  fi
  if jq -es 'length == 1 and (.[0].task |
       .status.state == "TASK_STATE_COMPLETED" and .metadata.agent == "echo" and
       .artifacts[0].parts[0].text == "echo: hello")' >/dev/null 2>&1 <<< "$SMOKE_ALLOWED"; then
    echo 'Auth smoke: HTTP 401/200/403 and completed A2A echo'
  else
    echo 'Auth smoke failed: expected HTTP 401/200/403 and completed A2A echo' >&2
    exit 1
  fi
)
```

**Remove the demo key set and client that the walkthrough created, even if the probe fails.** Use the [cleanup permissions](#4-api-keys) above. The block requests each deletion with `--wait=false` and then separately proves absence with `kubectl wait --for=delete`, including when the object was already absent. It attempts cleanup of both resources, reports the failed stage and exit code, and returns the last nonzero status if either cleanup fails. The expected observations are HTTP 401 with no key, HTTP 200 with a completed A2A task and the text “echo: hello” for the permitted key, and HTTP 403 for the key in the wrong group. A Ready condition alone is not a smoke pass. The Gateway can take longer than the Agent to observe the new key set; this can make the probe fail even when the Agent is Ready.

<!-- assayd-release:smoke-cleanup -->
```bash
(
  cleanup() {
    local stage=delete rc=0
    if kubectl --context "${CONTEXT:?}" -n "$1" delete "$2" --wait=false --ignore-not-found --request-timeout=20s >/dev/null 2>&1; then
      stage='prove deletion of'
      kubectl --context "${CONTEXT:?}" -n "$1" wait "$2" --for=delete --timeout="$3" --request-timeout="$4" >/dev/null 2>&1 || rc=$?
    else
      rc=$?
    fi
    if (( rc != 0 )); then
      builtin printf 'Auth smoke cleanup: %s %s failed (exit %d)\n' "$stage" "$2" "$rc" >&2
    fi
    return "$rc"
  }
  status=0
  cleanup assayd-run-demo configmap/demo-api-keys 20s 30s || status=$?
  cleanup demo pod/assayd-auth-probe 60s 70s || status=$?
  exit "$status"
)
```

## 6. Upgrading

**`helm upgrade` never updates `crds/`.** Apply them before every upgrade, after confirming the release below.

**Check the cluster version first.** Chart 0.11.0 refuses an install or upgrade on Kubernetes earlier than 1.33. Upgrade the cluster before the chart.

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

This example upgrades a published 0.10.0 release with a bring-your-own Gateway to 0.11.0. Keep the Gateway and put your reviewed release overrides in a values file. If you used a managed Gateway, keep `gateway.managed: true` and its existing settings. Drop or update any `operator.image.digest` or `operator.image.tag` override. An old digest takes precedence over the chart's release image pin. Use `--reset-values` with the reviewed overrides, never `--reuse-values`.

#### Render and read the stored manifest

Follow the [published version check](#check-the-published-version) for the target release. Set `VALUES_FILE` to the absolute path to your reviewed overrides and `KUBE_VERSION` to the server version reported above. Set `RENDERED_FILE`, `STORED_MANIFEST`, and `CRDS_FILE` to separate new output paths in a private scratch directory.

Use the absolute `ASSAYD_CHART_FILE` selected in [Verifying artifacts](#8-verifying-artifacts) for the target release and the same overrides for rendering and upgrading. Run `helm --kube-context "${CONTEXT:?}" history assayd -n "${RELEASE_NS:?}"` and set `DEPLOYED_REVISION` to the latest revision only if it is deployed. Stop if the history read fails, the revision is ambiguous, or the latest revision is not deployed.

<!-- assayd-release:upgrade-render -->
```bash
helm template assayd "${ASSAYD_CHART_FILE:?}" --is-upgrade \
  --kube-version "${KUBE_VERSION:?}" -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" > "${RENDERED_FILE:?}" &&
helm --kube-context "${CONTEXT:?}" get manifest assayd -n "${RELEASE_NS:?}" \
  --revision "${DEPLOYED_REVISION:?}" > "${STORED_MANIFEST:?}"
```

Stop if either command fails. Check that the rendered operator Deployment uses the intended image, not the old release's digest.

#### Compare Namespaces and upgrade

Apply the custom resource definitions (CRDs) server-side before upgrading. The Agent CRD has new fields since 0.9.0, listed in [Compatibility](compatibility.md#api). Use the same verified archive and overrides you rendered.

Before applying CRDs or upgrading, compare the Namespace names in `STORED_MANIFEST` and `RENDERED_FILE` from the preceding step. Stop if either manifest cannot be read or parsed, contains no objects, or if any stored Namespace is absent from the render. Resolve omissions using [Changing namespace settings](#changing-namespace-settings-on-an-existing-release) before using a separate, reviewed migration procedure.

<!-- assayd-release:upgrade -->
```bash
: "${OPERATOR_NS:?}" "${CONTEXT:?}" "${RELEASE_NS:?}" "${VALUES_FILE:?}" &&
helm show crds "${ASSAYD_CHART_FILE:?}" > "${CRDS_FILE:?}" &&
kubectl --context "${CONTEXT:?}" apply --server-side --force-conflicts -f "${CRDS_FILE:?}" &&
helm --kube-context "${CONTEXT:?}" upgrade assayd "${ASSAYD_CHART_FILE:?}" \
  --reset-values -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" --timeout 5m
```

The upgrade does not change a bring-your-own Gateway. If you already use native tool policy, keep its configuration and approved Backends. Otherwise, check these requirements before enabling it:

- **A `tools` listener that admits routes from the Gateway namespace.** The operator writes its tool routes there. A Gateway with only `http` cannot serve them. A `tools` listener that admits only another namespace cannot either; the retired 0.5.0 walkthrough's admitted only `demo-tools`. If needed, change it to `from: Same`, as in [Path A](#path-a-published-chart-0110-bring-your-own-gateway). Before that, delete the hand-written routes it served, or migrate them together with the Backend and policy they reference, and verify them. From 0.8.0 the delete is reserved: delete a route as an identity in `admission.toolRouteWriters` and a Backend as one in `admission.backendWriters`, or as the operator. Moving only an `HTTPRoute` breaks its namespace-local Backend reference.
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

**Coming from a chart older than 0.9.0, the operator needs new permissions:** `get`, `create` and `delete` on `serviceaccounts`, and `get` on the non-resource URLs `/.well-known/openid-configuration` and `/openid/v1/jwks`. The chart's ClusterRole grants them. If you manage that role yourself, add them before you upgrade: deleting any Agent now looks for its ServiceAccount.

**New in v0.11.0:** after 0.10.0 the operator also needs `list` and `watch` on `pods`, in the whole cluster and read only. The chart's ClusterRole grants them. If you manage that role yourself, add them before you upgrade: without them the operator logs `pods is forbidden`, reconciles nothing and exits after 2 minutes. See [compatibility](compatibility.md#what-v0110-changes).

**Agent Pods restart once on an upgrade from a chart older than 0.8.0.** An upgrade from 0.8.0, 0.9.0 or 0.10.0 with the same values and Agents does not by itself restart them. An otherwise unrelated rollout (including a newly eligible rollback pin) can still change which revision serves. Their pod template's `terminationGracePeriodSeconds` has been `operator.drainDeadline` plus 30 seconds since 0.8.0 (330 at the default), so each Agent's desired revision rolls out again, and again whenever you change `operator.drainDeadline`. A revision kept only for rollback is not re-rendered. Since 0.8.0 the operator also needs `get` and `list` on `replicasets`, and `create` and `patch` on `events.k8s.io` events, which the chart's ClusterRole grants. An upgrade with `--reuse-values` from an older chart has no `operator.drainDeadline`, so the chart leaves the flag out and the operator uses its own default of `5m`.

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

**If you skip the CRD step on an older install** (for example, upgrading from 0.4.x), missing CRDs or status fields can leave gated Agents at `GatesSkipped=True/EvalSuiteCRDAbsent` or `GatesPassed=False/EvalRecordNotKept`, or gateway-enabled Agents at `PolicyApplyIncomplete=True/AuthRecordNotKept`. The CRDs of 0.6.0, 0.7.0 and 0.8.0 have one schema, and 0.9.0 and 0.10.0 each add fields to it. If you skip 0.10.0's CRDs on 0.9.0, the API server drops `agentCallers` and `spec.agents`. With CRDs older than 0.9.0's it also drops `hostPrefix` and `callerAuth`, and refuses a second binding. If you left older CRDs in place, apply the target CRDs, wait the configurable `evalSuiteCheckInterval` (default 30 s), then trigger a reconcile:

```bash
: "${OPERATOR_NS:?confirm the release first}" && kubectl --context "${CONTEXT:?}" annotate agent -n demo echo assayd.dev/refresh-requested="$(date +%s)" --overwrite
```

**CRD validation after upgrade:** As in 0.6.0, `spec.card.path` refuses paths with `?`, `#`, `%`, spaces or non-ASCII bytes. CRD validation ratcheting preserves stored values that no longer pass: status writes and unrelated spec edits succeed while the invalid path is **unchanged**; changing the path to another invalid value is refused.

**Admission policies after upgrade:** These two policies were already in 0.6.0:

- `assayd-gateway-backends`: reserves `AgentgatewayBackend` creates and protected updates, including label changes, to operators and `admission.backendWriters` (default: `groups: ["system:masters"]`). Use `backendWriters` for identities that author Backends — a Backend's static host can name any in-cluster Service.
- `assayd-run-namespace-routes`: reserves HTTPRoute and GRPCRoute in run namespaces to operators only. Routes in a run namespace can reach an Agent's revision Service with no `<agent>-auth`. Tool route authors (via `toolRouteWriters`) attach to the `tools` listener, not to run namespaces; adding them to `backendWriters` does not help here and grants unrelated Backend access.

**Audit existing resources:** these policies do not retroactively check existing Backends or routes, nor do they check whether existing destinations are safe. Before updating hand-authored Backends, ensure the authoring identity is in `backendWriters` or is an operator. Routes in run namespaces by non-operators must be migrated before updating.

**Deletes after upgrading from a chart older than 0.8.0:** these policies, and the others under [Admission identities](#admission-identities), also refuse a DELETE from an identity they would not let write the object. Deleting a hand-authored Backend needs an identity in `backendWriters` or an operator, and removing a legacy route from a run namespace needs the operator's identity (`kubectl --as=system:serviceaccount:<operator namespace>:assayd-agent-operator`), unless the namespace is being deleted.

## Approving a tool Backend

An `AgentgatewayBackend` names an MCP server destination. For the operator to route traffic to it, the Backend must be **approved**: labelled with the current attestation token.

The chart's `assayd-gateway-backends` admission policy ([design 07 A8](designs/07-umbrella-chart-ci.md#a8-2026-12-07-176--agentgatewaybackend-and-run-namespace-routes-reserved-to-operators)) reserves creating or labelling a Backend to operators and identities in `admission.backendWriters`. See [Admission identities](#admission-identities). The writer still needs Kubernetes RBAC for the write.

**Two RBAC fences, which assayd does not verify.** The approval scheme assumes both; configure them yourself, through install and through any repair:

1. **Only reserved writers write Backends in the Gateway namespace.** Grant `create`, `update`, `patch` and `delete` on `agentgatewaybackends` there only to the identities in `admission.backendWriters` (and the operator). The admission policy `assayd-gateway-backends` refuses other identities' new writes, but it cannot take away an RBAC grant, and objects written before it existed are not re-checked.
2. **Only the operator creates, mutates or deletes the attestation ConfigMaps.** Grant `create`, `update`, `patch` and `delete` on `ConfigMap/assayd-tool-attestation` in the operator namespace to the operator alone; the operator creates it on startup and recreates it after deletion. Grant `create`, `update`, `patch` and `delete` on `ConfigMap/assayd-tool-admission-expected` to the operator plus whoever runs Helm for this release (Helm creates it at install). Anyone who can edit the first can mint an approval; anyone who can edit the second can redefine what "effective" admission means.

The chart also grants `get` on `assayd-tool-attestation` to the `backendWriters` users and groups, so they can read the token. That is a convenience for the procedure below, not a fence.

### Backend approval procedure

Before installing or upgrading, use the same kubeconfig and explicit `CONTEXT` as the install. Run this block as the trusted identity that will create the Backend; do not impersonate another user. It accepts one nonempty username with the characters shown below and rejects reserved `system:` and `kubeadm:` identities. Stop on failure; do not substitute a group.

<!-- assayd-release:backend-writer -->
```bash
(
  set -o pipefail
  values=$(
    kubectl --context "${CONTEXT:?}" auth whoami -o json |
      jq -es 'select(length == 1) | .[0] |
        select(.apiVersion == "authentication.k8s.io/v1" and .kind == "SelfSubjectReview") |
        .status.userInfo.username | strings |
        select(test("\\A[A-Za-z0-9][A-Za-z0-9._@:+/-]*\\z") and
          (startswith("system:") or startswith("kubeadm:") | not)) |
        {admission: {backendWriters: {users: [.], groups: []}}}'
  ) || { echo 'Could not determine a narrow Backend writer: stop here' >&2; exit 1; }
  builtin printf '%s\n' "$values"
)
```

Merge the printed JSON (also valid YAML) into your reviewed `VALUES_FILE`, not in place of your other overrides. This single-writer example sets `admission.backendWriters.users` to just the observed username and clears `admission.backendWriters.groups`, replacing the chart's default `system:masters` allowlist. Review the impact before replacing an existing writer list. Do not copy the reported groups or change `admission.toolRouteWriters` or `admission.apiKeyWriters`. The overrides grant no Backend write RBAC.

After the operator is ready, define this helper in the same Bash session. Keep the same kubeconfig, explicit `CONTEXT`, and writer identity. Set `OPERATOR_NS` to the namespace where the installed operator runs. The helper reads the current binding UID and epoch together from the named ConfigMap. If the read fails, the token is missing or malformed, or `lossPending` is present, stop and investigate. After a pending loss, wait for the operator to recover and then read again.

<!-- assayd-release:backend-attestation -->
```bash
read_backend_token() (
  set -o pipefail
  kubectl --context "${CONTEXT:?}" -n "${OPERATOR_NS:?}" get configmap assayd-tool-attestation -o json |
    jq -ers --arg ns "${OPERATOR_NS:?}" 'select(length == 1) | .[0] |
      select(.apiVersion == "v1" and .kind == "ConfigMap" and
        .metadata.namespace == $ns and .metadata.name == "assayd-tool-attestation") |
      .data | objects | select(has("lossPending") | not) |
      .token | strings | select(test("\\A[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[a-z2-7]{25}[aeimquy4]\\z"))'
)
```

This Path A example assumes an existing MCP Service `mcpserver` in `assayd-gateway`, exposing port 8080 with `appProtocol: agentgateway.dev/mcp`. For another Gateway namespace or MCP Service, review the namespace, literal Service DNS name and port before running the block. Use exactly one static target with `sessionRouting: Stateless` ([design 30](designs/30-native-tool-policy.md#destination-authority)). The operator refuses selector targets, backend references, multiple targets and Stateful routing with `ToolBackendNotApproved`.

<!-- assayd-release:backend-create -->
```bash
(
  set +x +v +a
  unset TOKEN BACKEND_MANIFEST || exit 1
  TOKEN=$(read_backend_token) || { echo 'No current Backend attestation: stop here' >&2; exit 1; }
  BACKEND_MANIFEST=$(cat <<EOF
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: mcp-tools
  namespace: assayd-gateway
  labels:
    assayd.dev/tool-backend: "${TOKEN:?}"
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: mcpserver
      static:
        host: mcpserver.assayd-gateway.svc.cluster.local
        port: 8080
EOF
  ) || exit 1
  kubectl --context "${CONTEXT:?}" create --dry-run=server -f - <<< "$BACKEND_MANIFEST" >/dev/null &&
    kubectl --context "${CONTEXT:?}" create -f - <<< "$BACKEND_MANIFEST"
)
```

The real create runs only after the server-side dry run succeeds on the same object and context. A refusal may mean the reviewed writer list has not taken effect yet or that the identity lacks RBAC. Check the actual error before retrying. A successful create alone does not prove approval or MCP traffic.

## Re-attesting an existing Backend

For an existing Backend, read the current token with the helper above and update the approval label instead. Use the same kubeconfig and context, and name the actual Backend and Gateway namespace. Do not run this with shell tracing or session recording.

```bash
(
  set +x +v +a
  unset TOKEN || exit 1
  GATEWAY_NS=assayd-gateway  # the gateway.namespace
  BACKEND=mcp-tools          # your Backend name
  TOKEN=$(read_backend_token) &&
    kubectl --context "${CONTEXT:?}" -n "${GATEWAY_NS:?}" label agentgatewaybackend "${BACKEND:?}" assayd.dev/tool-backend="${TOKEN:?}" --overwrite
)
```

**Re-attestation:** if the admission binding is recreated (deleted and re-created), or if the operator observes its authority has lapsed, every existing approval is invalidated. Backends must be re-labelled with the new token. The operator reports `ToolBackendNotReattested` for Backends whose label does not match the current token.

## Evals and tools

**A gated revision is evaluated with its own tools on every tool host that the serving revision does not use** ([design 39](designs/39-evals-under-own-tool-policy.md)). Each binding has a host of its own, so what an eval reaches depends on the binding:

| Binding of the revision under test | What its evals reach there |
|---|---|
| Any binding of the Agent's **first** revision, or of one that replaces it before any has served | **Its own** allowlist, Backend and caller check |
| A binding that a later revision **adds under a new `hostPrefix`**, when the serving revision has a tool already | **Its own**, while the serving revision's hosts do not change |
| A binding on a host that the serving revision uses, with a **changed list** or Backend | The **serving** revision's. The change applies at the promotion, untested |
| The **first tool** of an Agent that already serves without any | **Its own**, once the operator has recorded that the serving revision has no tools. [Without that record](#the-first-tool-of-an-agent-that-serves-without-any), nothing: the host answers `404` until the promotion |

**Five things to know before you rely on it:**

- **A revision that has not passed yet can call its real tools.** Whoever can edit a gated Agent can open a tool host with any list, on any Backend that an administrator approved, before any pass. A revision that failed keeps its hosts until another replaces it, so that you can fix the suite and run it again. Without `callerAuth`, any Pod that reaches the gateway can call them, as with every tool host.
- **A revision whose tools cannot come up waits.** No case is sent until each of its own hosts is up. `GatesPassed` says `EvalWaitingForTools` and names the binding, and `ToolPolicyApplied` says why, most often that its [Backend is not approved](#approving-a-tool-backend). Nothing times this out. Get the Backend approved, take the binding out, or remove the gate. A revision that serves already is not affected.
- **A revision also waits for a host that an earlier one left behind.** If you take away the list or the binding that a revision under test had, its host is closed first, and no case is sent until the gateway reports that. Nothing waits for a gateway that is gone. `GatesPassed` says `EvalWaitingForTools` and names the host. If a promotion finds such a host and cannot close it, the revision is not promoted until it can. `ToolPolicyApplied` then says `ToolPolicyUnverifiable`, with the route and the error.
- **To take a tool away, remove its binding.** This cuts the host **at once**, for the revision that serves too. If you only leave out `allowedTools`, a revision that is promoted that way can go on serving with the earlier list. `ToolPolicyApplied` then says `ToolBindingIncomplete`.
- **A changed list on a tool in use is tested with the old list.** To test the new one, use a second binding, as below.

**To have a changed list or Backend evaluated:**

1. Add it as a second binding with a new `hostPrefix`, and have the agent use that binding's variables: `ASSAYD_TOOL_HOST_<PREFIX>`, and with `callerAuth` also `ASSAYD_TOOL_TOKEN_FILE_<PREFIX>`. It takes one of the eight bindings.
2. Let that revision pass and be promoted.
3. Remove the old binding. This cuts the old host **at once**, for the revision that serves too, whether or not the new one then passes.

A rollback to a revision from before step 1 needs the old binding back in the spec beside the pin. Without it, that revision serves with no tools.

### The first tool of an Agent that serves without any

Its revision is tested with that tool only if the operator has recorded that the serving one has none. It records that while the serving revision is the one in the spec, with no rollback pin, so in most cases it is already there, also for an Agent from before the upgrade. To see it:

```bash
kubectl get agent NAME -o json | jq -r '.status | .toolIntentChecksums[.activeRevisionDigest // ""] // "not recorded"'
```

`none` is that record. It can say `not recorded` when:

- the spec had moved on from the serving revision before this release was installed;
- a rollback pin brought the serving revision back, and this release never saw it in the spec without a pin;
- the Agent's status was lost, and the spec changed right after;
- something that the serving revision reads, such as a Secret, has been missing since before the upgrade. Put that back.

A checksum there means that the serving revision has a tool already.

**If it says `not recorded`, put the serving revision's spec back first**, without a pin. Wait for `none`, then add the tool. **If the revision with the tool already has a verdict, change its suite or its spec too.** A verdict is final for that pair: a revision that passed without its tool would be promoted again with no case sent, and one that failed would stay held. If the serving revision lists a binding that is not complete, such as one with no `backendRef`, putting its spec back is not enough: promote a revision that lists no tools first.

**You can also publish the first tool once without the gate**, untested:

1. [Approve its Backend](#approving-a-tool-backend) first.
2. Add the `spec.tools` binding and remove `spec.gates` in one edit. **This revision serves without an evaluation, even if it has failed one**, and reports `GatesSkipped=True/NoGatesDeclared`.
3. Wait for `ToolPolicyApplied=True`. If it stays `False` with a message that it waits for a serving route, the cause is on `Ready`, `PolicyCompileFailed` or `PolicyApplyIncomplete`. Otherwise its own reason and message say what is wrong.
4. Add `spec.gates` again. The serving revision keeps serving and is not evaluated: it reports `GatesPassed=False/ActiveRevisionNotEvaluated`. The next revision is held until it passes, with these tools.

`GatesPassed` states the limit for an Agent with the gateway enabled and at least one complete binding (`backendRef`, `allowedTools` and no `requiresApproval`), under the reasons `EvalRunning`, `EvalFailed`, `EvalPairAlreadyFailed` and `EvalPassed`. It does not say which hosts a past pass covered, because nothing records that; a pass from before this release covered none. It says nothing while `status.activeRevision` is empty but the Agent's route exists, as after a status lost in a backup restore: an earlier revision may still be serving there. **Do not remove the gate in that state.** If the spec now names a different revision, that one would serve unevaluated in its place.

## Several tool servers for one Agent

An Agent can have up to 8 bindings in `spec.tools`, one for each MCP server it needs ([design 35](designs/35-multiple-tool-bindings.md), [#316](https://github.com/Quinyte/assayd/issues/316)). It is new in 0.9.0.

```yaml
spec:
  tools:
  - name: search                 # keeps the Agent's own tool host
    backendRef:
      name: search-mcp
    allowedTools: [search_docs]
  - name: tickets
    hostPrefix: tickets          # gets a host of its own
    backendRef:
      name: tickets-mcp
    allowedTools: [create_ticket]
    rateLimitPerMinute: 30       # each binding has its own limit
    callerAuth: ServiceAccountToken   # and its own caller check
```

Each binding has its own host, route, policy and caller check, and an allowlist applies only at its own host:

| Binding | Tool host | The agent finds it in |
|---|---|---|
| Without `hostPrefix`, at most one | `<agent>.<namespace>.tools.<suffix>` | `ASSAYD_TOOL_HOST` |
| `hostPrefix: tickets` | `tickets.<agent>.<namespace>.tools.<suffix>` | `ASSAYD_TOOL_HOST_TICKETS` |

**Before you add one:**

1. **Apply the new CRDs.** The older CRD refuses a second binding. From a lone binding it drops `hostPrefix`, which is then served at the Agent's own host. `kubectl` refuses the unknown field by default; other clients may not.
2. [Approve each Backend](#approving-a-tool-backend). Every binding needs `backendRef` and `allowedTools`, and none may set `requiresApproval`.
3. **Change the agent.** It opens one MCP connection per binding: see [the agent contract](agent-contract.md#when-the-agent-has-several-tool-bindings-design-35).

**What a change does:**

- **Adding a binding under a new `hostPrefix`** makes a new revision. With a gate, its host comes up before the evals, with the new revision's own policy, and stays up if that revision fails. Without a gate it answers `404` until that revision serves.
- **Adding the first binding of an Agent that already serves without any** is the same as a new `hostPrefix`, once the operator has [recorded that the serving revision has no tools](#the-first-tool-of-an-agent-that-serves-without-any). Without that record its host answers `404` until the new revision serves, with or without a gate, and `ToolPolicyApplied` is `False/ToolPolicyUnverifiable` meanwhile.
- **Removing a binding cuts its tools off at once**, before the new revision is gated. The revision that still serves loses them, and does not get them back if the new one fails its gate. The other bindings stay. To avoid the gap, first promote an agent that no longer uses the tool.
- **Changing, adding or dropping a `hostPrefix`** is a removal and an addition: the old host is cut at once, for the revision that still serves too, and the new one comes up as above.
- **Rolling back** to a revision from before a binding was added withdraws that binding.
- **Every promotion briefly interrupts each tool route that the old and the new revision both use**, as it does for a single one. A host that already carries the new revision's own policy is not interrupted.

`ToolPolicyApplied` is `True` only when every binding is applied and nothing is left of a removed one. Otherwise it carries the reason of the first binding that fails, and its message gives the state of each, with the only Backend that the host of one that is not applied can reach. It leaves that Backend out where it cannot know: when another object has replaced the binding's route, which it names, or when the tool admission policy cannot be read. One that fails does not stop the others, unless what failed is shared, like the Gateway.

### What several bindings do not do

- **They do not limit what an Agent can do to one server.** Two bindings may name the same Backend, or two Backends one server. The Agent then has both allowlists, each with its own rate limit.
- **They do not merge tool lists**, and one binding still reaches one server.
- **An agent must send each token only to its own host.** Without `callerAuth` on the other host, the gateway passes the token on, and that server could use it on the first binding until it expires.
- **A candidate still talks to the serving revision's servers.** If a revision changes which server a host stands for, its calls during the gate reach the old one. Add a binding instead of repointing one.
- Without `callerAuth`, any Pod that reaches the gateway and knows a binding's host may use it.

### Going back to chart 0.8.0

Operator 0.8.0 knows one binding. It leaves the routes of the others forwarding and never withdraws them, and it cannot read what this version recorded for an Agent with a `hostPrefix`. Before you go back, for every such Agent:

1. Remove every binding that has a `hostPrefix`.
2. Wait until `status.toolPolicies` is empty.
3. Wait until the revision without them serves: `status.activeRevision` has changed and `status.candidateRevision` is empty.

This lists the Agents that are not ready to go back:

```bash
kubectl --context "${CONTEXT:?}" get agents -A -o json | jq -r '.items[] |
  select(any(.spec.tools[]?; .hostPrefix) or ((.status.toolPolicies // []) != []) or
    .status.toolPolicy.intentFormat == "assayd.dev/tool-intent-list/v1" or
    ((.status.candidateRevision // "") != "")) |
  "\(.metadata.namespace)/\(.metadata.name)"'
```

## Checking who calls a tool

By default, any Pod that reaches the gateway and knows an Agent's tool host gets that Agent's tools. `callerAuth` makes the Agent the only caller the gateway accepts on its own tool route ([design 32](designs/32-tool-caller-identity.md), [#81](https://github.com/Quinyte/assayd/issues/81)). It is off unless an Agent asks for it, and it is new in 0.9.0.

```yaml
spec:
  tools:
  - name: search
    backendRef:
      name: my-mcp-backend
    allowedTools: [echo_text]
    callerAuth: ServiceAccountToken
```

Turn it on in this order:

1. **Apply the new CRDs first.** An API server with the older CRD drops the field, and nothing is checked. `kubectl` prints an `unknown field` warning.
2. **Change the agent to send its token.** See [the agent contract](agent-contract.md#when-the-agent-must-prove-who-it-is-design-32).
3. **Set `callerAuth`, and leave `backendRef` as it is.** Until the new revision serves, its calls go through the old policy, which passes the token on to the old MCP server. Change the Backend in a later revision.
4. **Read the message on `ToolPolicyApplied`.** It names the ServiceAccount that may call, or says `the caller is not checked`.

The Agent then runs as its own ServiceAccount, `assayd-agent-<name>` in the run namespace, instead of `default`. That ServiceAccount has no RoleBinding, and image pull secrets attached to `default` do not apply to it.

### What the check does not do

- **It needs a change in the agent.** An agent that does not send the token gets `401` from its tools. The evals catch this before promotion only at a host that the serving revision does not use, which is every host of a first revision, and only if a case needs the tool. If you add `callerAuth` to a binding that already serves, test it another way first.
- **The token can be copied.** The `tools` listener is plain HTTP. Whoever copies the token can act as that Agent for up to an hour plus 60 seconds. Deleting the Pod does not stop it. Neither does deleting the Agent, if one of the same name is made again.
- **It trusts the run namespace.** Anyone who can create Pods or request tokens there can act as its Agents.
- **It protects one Agent's route, not the MCP server.** If an Agent without `callerAuth` uses the same Backend, its route is still open to any Pod.
- **It does not stop an agent going around the gateway** ([#296](https://github.com/Quinyte/assayd/issues/296)), or say which user an agent acts for.
- **It starts after the switch, not with it.** Agent traffic moves to the new revision first, and the unchecked tool route is replaced on a later pass.
- **Changing the cluster's signing keys interrupts the Agent's tools briefly.** The operator re-reads the keys every 60 seconds and publishes the route again when they change. A key removed from the cluster stays trusted until then. It also stays trusted for as long as the operator is down, or cannot read the keys or the tool admission authority. API servers that serve different keys during a change can make this repeat until they agree.
- **It does not survive a downgrade.** Operator 0.8.0 ignores the field and publishes the route without the check.
- `ToolPolicyApplied=True` is still a control-plane report. It does not prove that every proxy applied the policy.

## Letting Agents call each other

New in 0.10.0 ([design 37](designs/37-agent-to-agent-identity.md), [#342](https://github.com/Quinyte/assayd/issues/342)). Without it, an Agent that calls another needs an API key, and the gateway cannot tell which Agent is calling. With it, the called Agent lists its callers and the gateway admits only them, by their Kubernetes ServiceAccount tokens, at a second address: `<agent>.<namespace>.agents.<suffix>`.

[An example](../examples/agent-to-agent/README.md) shows it on the quickstart's cluster with one command.

Both Agents say so, and both are in the same namespace:

```yaml
# The called Agent, "billing"
spec:
  expose:
    a2a:
      auth: apikey
      agentCallers:
      - name: front-desk
---
# The calling Agent, "front-desk"
spec:
  agents:
  - name: billing
```

1. **Apply the new CRDs first.** An API server with the older CRD drops both fields.
2. **Change the calling agent to send its token.** See [the agent contract](agent-contract.md#calling-another-agent-design-37).
3. **Set the list on the called Agent** and wait for `AgentCallersApplied=True`. Its message names the Agents that may call. A list edit makes no new revision. Adding an `expose` block to an Agent that had none does, once.
4. **Set `spec.agents` on the calling Agent.** This makes a new revision, which goes through its evals like any other.

```bash
kubectl -n "${NS:?}" get agent "${CALLED:?}" \
  -o jsonpath='{range .status.conditions[?(@.type=="AgentCallersApplied")]}{.status} {.reason}: {.message}{"\n"}{end}'
```

The calling Agent then runs as its own ServiceAccount, `assayd-agent-<name>`, as with `callerAuth`. Image pull secrets attached to `default` do not apply to it.

Before going back to an older chart, remove both fields, as in [Going back to chart 0.9.0](#going-back-to-chart-090).

### What it does not do

- **It does not close the API-key address.** An Agent that also holds a key still gets in there. To admit Agents only, write one key and give it to nobody. With no key in the namespace, every API-key Agent there reads `Ready=False`, `ApiKeySourceEmpty`.
- **It needs a change in the calling agent**, and a client that follows the called Agent's card uses the wrong address.
- **The token can be copied.** The listener is plain HTTP. Whoever copies a token can act as the calling Agent for up to an hour plus 60 seconds, even after its Pod is gone.
- **It trusts the run namespace.** Anyone who can create Pods or request tokens there can act as its Agents.
- **An Agent that is deleted and made again under the same name is the same caller.**
- **The called agent is not told who called**, so it cannot keep one caller's tasks from another. Nothing says which user is behind a call.
- **It does not stop a Pod going around the gateway** ([#296](https://github.com/Quinyte/assayd/issues/296)).
- **Changing the list interrupts every calling Agent briefly**, and so does a change of the cluster's signing keys. API-key callers are not affected. Removing a caller stops its new calls. A stream that is already open runs on (measured on the gateway alone).
- **It needs the operator running.** While the operator is stopped, a caller you remove and an old cluster signing key stay admitted.
- **No status compares the two lists.** If only one side lists the other, the calls get `403` or `404`, or the caller holds no token.
- `AgentCallersApplied=True` is a control-plane report. It does not prove that every proxy applied the policy.

### Going back to chart 0.10.0

A pin to a retained revision whose Secret or ConfigMap list differs from the current spec can serve in v0.11.0 while v0.10.0 refuses it. An already-serving pin may keep serving with `Degraded=ReleasePinUnresolvable` on v0.10.0. Review [Rollback pins](compatibility.md#rollback-pins) before either upgrade or rollback and clear pins that should not serve, knowing that clearing a pin lets the current spec roll out. The older operator also evaluates a first revision without its new tool hosts and does not apply the new Pod availability diagnostics or 10-second readiness window. Do not rely on candidate tool evaluation when returning to 0.10.0. Keep reviewed deployment overrides, the newer CRDs, and the namespace preservation procedure. Verify the old signed release by digest, not by retagging this release.

### Going back to chart 0.9.0

Operator 0.9.0 does not know `agentCallers` or `spec.agents`, and it checks less of a rollback pin. Before you go back:

1. **Remove both fields from every Agent**, and wait until `status.agentCallers` is empty on each called one. Operator 0.9.0 would leave the second address in place with its last list, and never clean it up. It also does not see `spec.agents`, so it would give each calling Agent a new revision without the tokens.
2. **Clear every refused `spec.release.targetRevisionDigest`.** Operator 0.9.0 can serve a pin that this version refuses, such as one to a revision with no recorded pass or with a Secret value from before a rotation. Without the pin, the current spec rolls out, so first make sure that it is the version you want to serve.

This lists the Agents that need a look, and why:

```bash
kubectl --context "${CONTEXT:?}" get agents -A -o json | jq -r '.items[] |
  [ (if ((.spec.agents // []) != []) then "spec.agents" else empty end),
    (if ((.spec.expose.a2a.agentCallers // []) != []) then "agentCallers" else empty end),
    (if .status.agentCallers then "status.agentCallers" else empty end),
    (if (.spec.release.targetRevisionDigest // "") != "" and
        .spec.release.targetRevisionDigest != .status.activeRevisionDigest then "pin not serving" else empty end) ] as $why |
  select($why != []) | "\(.metadata.namespace)/\(.metadata.name): \($why | join(", "))"'
```

A pin that already serves is not listed, and can stay. When nothing is listed, run `helm upgrade` to chart 0.9.0 with your values, and keep the newer CRDs. To go back further, follow [Going back to chart 0.8.0](#going-back-to-chart-080) as well.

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

**Deleting an Agent takes up to the drain deadline.** Since 0.8.0 the operator first withdraws the Agent's route at the Gateway and waits for the Gateway to confirm it, then deletes the workload and lets its Pods finish what they hold for up to `operator.drainDeadline` (default `5m`, `0` to `1h`; `0` skips the wait). Only then does it remove the rest and release the finalizer, so `kubectl delete agent` can take that long to return. If the Gateway never confirms the withdrawal, the Agent stays, reports `Degraded=True` with reason `FinalizationStalled` after 2 minutes, and keeps its finalizer and Pods until it does; see the [condition reference](reference/conditions.md). Deletion does not cut an Agent's access at once. Its Pods and tool route stay through the drain ([design 02 §3.7](designs/02-agent-crd-operator.md)).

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

### Verify and select the chart archive

Use Helm 3.19.4 and cosign 3.1.5.

Set `TAG` to `v0.11.0` and `RELEASE_COMMIT` to the full commit SHA at that tag. Set `CHART_DIGEST` to the chart OCI manifest digest from the [exact GitHub release](https://github.com/Quinyte/assayd/releases/tag/v0.11.0), not a tag lookup or an archive hash. Verify and pull by digest into a second empty scratch directory, separate from the version pull.

<!-- assayd-release:chart-verify -->
```bash
cosign verify-attestation --type https://sigstore.dev/cosign/sign/v1 --check-claims=true \
  --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/${TAG:?}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha "${RELEASE_COMMIT:?}" \
  "ghcr.io/quinyte/charts/assayd@${CHART_DIGEST:?}" &&
helm pull "oci://ghcr.io/quinyte/charts/assayd@${CHART_DIGEST:?}"
```

Stop if verification or the digest pull fails, Helm reports a different digest, or the second directory does not contain exactly one regular `.tgz` file. Set `ASSAYD_CHART_FILE` to the absolute path of that digest-pulled file, not the archive from the version pull. Use it unchanged for install, upgrade render, CRDs, and upgrade.

Read `operator.image.digest` from the verified chart. See [Verify a release](supply-chain.md#verify-a-release) for the operator image signature and software bill of materials (SBOM).

The `assayd-release` markers identify the published chart pull, install, upgrade and artifact checks. The verifier checks those command blocks as text and constructs its own arguments; it never runs tagged shell. The check does not prove that the guide ran on a cluster.

## 9. Not shipped today

See [docs/roadmap/v0.6.md §5](roadmap/v0.6.md#5-out-of-scope-for-v06):

- Budgets at the gateway (`spec.budget` is refused at admission). The tool allowlist and rate limit are operator-compiled from `spec.tools`; see [Approving a tool Backend](#approving-a-tool-backend)
- More than one MCP server behind one tool binding. One Agent can have [several bindings](#several-tool-servers-for-one-agent)
- Egress NetworkPolicy (the [opt-in policy](#optional-ingress-networkpolicy) restricts ingress only)
- Card/image signature verification (`ImageSignatureUnverified` is True when reported, not guaranteed to be reported)
- Paging on degraded conditions
- SPIRE integration

## Troubleshooting

See [troubleshooting.md](troubleshooting.md).
