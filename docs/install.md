# Installing assayd

This guide takes a fresh cluster to a working assayd install with the gateway enabled. For a hands-on walkthrough that creates an agent and shows the eval gate, see [examples/README.md](../examples/README.md).

**What you get:** authentication and the eval gate. The operator emits each Agent's route and, for API-key agents, an `AgentgatewayPolicy` that checks the caller's key and group. Revisions that declare an `EvalSuite` gate are held until they pass. No budget, rate limit or tool filter is enforced, and no NetworkPolicy is created. See [Not supported in v0.6](#8-not-supported-in-v06).

## Prerequisites

| Component | Version | Source |
|-----------|---------|--------|
| Kubernetes | `>=1.30.0` | `charts/assayd/Chart.yaml` |
| Gateway API CRDs | `v1.6.0`, standard channel | `hack/e2e.sh` |
| agentgateway | `1.5.0` | `hack/e2e.sh` |
| Helm | 3.x | — |

The chart requires Kubernetes 1.30+ for ValidatingAdmissionPolicy. The gateway tests run on k3d; kind skips them because its default CNI does not enforce NetworkPolicy.

## 1. Install Gateway API CRDs

```bash
kubectl apply -f https://github.com/kubernetes-sigs/gateway-api/releases/download/v1.6.0/standard-install.yaml
```

Verify:

```bash
kubectl get crd gateways.gateway.networking.k8s.io
```

## 2. Install agentgateway

Both the CRDs and the controller:

```bash
helm upgrade --install agentgateway-crds oci://ghcr.io/agentgateway/charts/agentgateway-crds \
  --version 1.5.0 -n agentgateway --create-namespace
helm upgrade --install agentgateway oci://ghcr.io/agentgateway/charts/agentgateway \
  --version 1.5.0 -n agentgateway --wait --timeout 5m
```

Verify the controller is running:

```bash
kubectl -n agentgateway get pods
```

## 3. Install the chart

Two paths: quickstart (the chart creates the Gateway) or production (you create the Gateway).

### Quickstart (managed Gateway)

The quickstart values ship a Gateway the chart creates. This is the fastest path for local development.

```bash
helm install assayd oci://ghcr.io/quinyte/charts/assayd --version <version> \
  -f values-quickstart.yaml \
  --wait --timeout 5m
```

`values-quickstart.yaml` sets:
- `profile: local` — one operator replica, so `--wait` completes
- `gateway.managed: true` — the chart renders the Gateway and its namespace (`assayd-gateway`)
- `gateway.enabled: true` — the operator emits routes to it
- `gateway.servingUrl` — where the operator's anonymous probe reaches the Gateway

On stock kind, the admin is in `kubeadm:cluster-admins`, not `system:masters`, so add:

```bash
--set 'admission.apiKeyWriters.groups={kubeadm:cluster-admins}'
```

Verify:

```bash
kubectl -n assayd-system get pods                 # operator running
kubectl -n assayd-gateway get gateway assayd      # Gateway Programmed
kubectl -n assayd-gateway get svc assayd          # Gateway Service
```

### Production (bring-your-own Gateway)

Create the Gateway namespace with PodSecurity `baseline` (agentgateway sets no `seccompProfile`, so `restricted` refuses it):

```bash
kubectl create namespace assayd-gateway
kubectl label namespace assayd-gateway \
  pod-security.kubernetes.io/enforce=baseline \
  pod-security.kubernetes.io/enforce-version=latest
```

Create the Gateway. The operator requires:
- **Name:** `assayd` (or set `gateway.name`)
- **Listener named `http`:** emitted routes attach to it
- **`allowedRoutes`:** must admit namespaces labelled `assayd.dev/run-namespace: "true"`
- **No `spec.allowedListeners`:** leave it unset (defaults to `from: None`)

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
EOF
```

Wait for the Gateway:

```bash
kubectl -n assayd-gateway wait --for=condition=Programmed gateway/assayd --timeout=180s
```

Find the Gateway's Service:

```bash
GW_SVC=$(kubectl -n assayd-gateway get svc \
  -l gateway.networking.k8s.io/gateway-name=assayd \
  -o jsonpath='{.items[0].metadata.name}')
echo "Gateway service: $GW_SVC"
```

Install the chart:

```bash
helm install assayd oci://ghcr.io/quinyte/charts/assayd --version <version> \
  --set gateway.enabled=true \
  --set gateway.namespace=assayd-gateway \
  --set gateway.servingUrl="http://$GW_SVC.assayd-gateway.svc.cluster.local:8080" \
  --timeout 5m
```

Under the `prod` profile (the default), two operator replicas run. Only the leader is ever Ready — the standby waits for the lease, by design. So `--wait` never completes. Wait for one Ready pod instead:

```bash
until kubectl -n assayd-system get pods \
    -l app.kubernetes.io/component=agent-operator \
    -o jsonpath='{range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' \
    | grep -qx True; do
  sleep 5
done
```

**`gateway.namespace` is load-bearing.** An admission policy reserves route authorship by comparing a route's `parentRef` namespace to this value. Point it at the wrong namespace and the reservation matches nothing.

## 4. API keys

An Agent with no `expose` block, or with `spec.expose.a2a.auth: apikey`, is served under API keys. Callers send a key as `Authorization: Bearer <key>`. The operator writes the policy that checks the key; you write the keys themselves.

**Who may write keys:** identities in `admission.apiKeyWriters` (default: `system:masters`). Check your groups:

```bash
kubectl auth whoami
```

On kind, the admin is in `kubeadm:cluster-admins`, not `system:masters`. Add it to the chart value or you cannot write key sets.

**Where to write them:** a `ConfigMap` in the Agent's run namespace (`assayd-run-<agent-namespace>`), labelled `assayd.dev/api-keys: "true"`. Find the run namespace:

```bash
kubectl get ns -l assayd.dev/agent-namespace=<agent-namespace>
```

Each entry under `data` is a JSON object:

```json
{"keyHash":"sha256:<hex>","metadata":{"group":"<agent-namespace>"}}
```

`<hex>` is the lowercase hex SHA-256 of the key's bytes, with no trailing newline. agentgateway reads `data` only — entries under `binaryData` are ignored and not counted.

**Until you write a key,** every served API-key Agent reads `Ready=False`, reason `ApiKeySourceEmpty`, phase `Degraded`. Nothing is withdrawn; it clears on the next reconcile after a key set appears.

See [examples/api-key.sh](../examples/api-key.sh) for a script that generates a key and writes it. Each key you add can authenticate any caller in the group it names. Each identity in `admission.apiKeyWriters` can mint keys for any group.

**What a key set costs you:**
- A key is a shared bearer secret. Whoever holds it is the principal.
- Nothing expires or rotates a key. Rotating one means editing every `ConfigMap` that holds it.
- agentgateway reads the key set live. Adding an entry admits a caller at once, with no revision and no gate.

## 5. First Agent

See [examples/README.md](../examples/README.md) for a complete walkthrough that:
1. Creates an EvalSuite with one case
2. Creates an Agent gated by it
3. Writes an API key
4. Shows a passing revision promoted and a failing one held

The walkthrough uses the echo responder (`test/responder`), which must be built and pushed to a registry your cluster can pull from.

## 6. Upgrading

**`helm upgrade` never updates the chart's `crds/` directory.** A cluster keeps the Agent CRD it was first installed with. Apply the new chart's CRDs before every upgrade:

```bash
helm pull oci://ghcr.io/quinyte/charts/assayd --version <version> --untar --untardir assayd-chart
kubectl apply --server-side --force-conflicts -f assayd-chart/assayd/crds/
helm upgrade assayd oci://ghcr.io/quinyte/charts/assayd --version <version> \
  <same --set flags as your install> --timeout 5m
```

Under `profile=local`, add `--wait`. Under `prod`, drop it and wait for one Ready operator pod.

`--server-side --force-conflicts` lets the apply take over fields the first `helm install` set. It is the command the harness runs before each install (`hack/e2e.sh`). `hack/upgrade-test.sh` exercises the upgrade from older chart versions with and without the apply step.

**If you skip the CRD step:**
- A gated Agent reads `GatesSkipped=True/EvalSuiteCRDAbsent` or `GatesPassed=False/EvalRecordNotKept`
- An Agent with the gateway enabled reads `PolicyApplyIncomplete=True/AuthRecordNotKept`

Apply the CRDs. The operator re-reads them at most every 30 seconds, only when an Agent is reconciled. Wait that interval, then trigger a reconcile:

```bash
kubectl annotate agent <name> assayd.dev/refresh-requested="$(date +%s)" --overwrite
```

Or restart the operator to refresh at once.

**What changes with the CRD update:** `spec.card.path` gains validation. It must start with `/`, use only unreserved characters, sub-delimiters, `:` and `@`, and be at most 1024 characters. Paths with `?`, `#`, `%`, spaces or non-ASCII bytes are refused on your next re-apply of that Agent. Existing Agents keep working (CRD validation ratcheting) until their spec is edited.

## 7. Uninstalling

```bash
helm uninstall assayd
```

This removes the operator, admission policies, and (with `gateway.managed: true`) the Gateway namespace. It leaves:

- **CRDs** — delete them manually if no Agents remain:
  ```bash
  kubectl delete crd agents.assayd.dev evalsuites.assayd.dev
  ```
- **Run namespaces** (`assayd-run-*`) — delete them manually
- **Agents and EvalSuites** — delete them before deleting the CRDs, or they become orphaned

## 8. Not supported in v0.6

The following are out of scope for v0.6.0 and planned for later releases. See [docs/roadmap/v0.6.md §5](roadmap/v0.6.md#5-out-of-scope-for-v06) for the full list.

- Budget, rate limiting and tool allowlisting at the gateway
- NetworkPolicy (agents can be reached directly, bypassing the gateway)
- Card signature verification
- Image signature verification (the `ImageSignatureUnverified` condition is always True)
- Paging on degraded conditions
- SPIRE integration

## Troubleshooting

See [troubleshooting.md](troubleshooting.md) for symptoms and fixes.
