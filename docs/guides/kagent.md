# Govern one kagent A2A route with assayd

Use this pattern to put API-key authentication and group authorization on one kagent agent's JSON-RPC endpoint. The administrator owns the `HTTPRoute` and `AgentgatewayPolicy`; assayd does not register the agent or gate its revisions. Requests that reach kagent directly are outside this policy. See [Design 29, option A](../designs/29-kagent-interop.md).

## What was measured

On 2026-12-24 UTC, [one GitHub Actions run](https://github.com/Quinyte/assayd/actions/runs/51648536802) ran this guide's commands on two disposable kind clusters, Kubernetes v1.35.0 and v1.37.0. Both ran kagent v1.1.1 with Substrate v1.1.0, agentgateway 1.8.1, and Gateway API v1.7.1. The assayd checkout used the chart-managed `tools` listener. A direct task completed against kagent with a local deterministic model, with no external model credential. The gateway requests used the JSON-RPC 2.0 envelope for A2A 1.0. Every row below had the same result on both clusters.

| Route policy | Gateway credential | Observed |
|---|---|---|
| Authentication and authorization | Valid key, allowed group | `200`, completed task with `assayd-kagent-interop-ok` |
| Authentication and authorization | No key | `401` |
| Authentication and authorization | Valid key, wrong group | `403` |
| Authentication only | Valid key, wrong group | `200`, completed task with marker |
| Authentication only | No key | `401` |
| Remaining policy removed | No key | `200`, completed task with marker |

In all rows, kagent's lab identity stayed fixed. This is not a public deployment recipe: kagent's default insecure mode trusts `X-User-Id`, and the lab uses plain HTTP. This test did not verify production upstream authentication, TLS, HA, gRPC, or edge exposure. The exact route does not serve the card at `/agents/kagent/test-agent/.well-known/agent-card.json`: with a valid key, that path returned `404`.

The first measurement, on 2026-12-10, used kagent v1.0.1, Substrate v1.0.0 and Gateway API v1.6.0, and had the same six results.

## Prepare a disposable lab

Use a dedicated Bash shell and a kubeconfig containing **only** the disposable cluster you created. Do not bind a public listener or use real user identities or API keys. The policy-removal steps below deliberately disable controls.

1. Create the lab with `kind create cluster`. Give it a unique `--name` and an explicit `--kubeconfig` pointing to a new private file.

   - **Kubernetes v1.37.0** needs no extra settings. It was measured with kind v0.33.0; kind v0.31.0 could not start that node image.
   - **Kubernetes v1.35.0** needs the certificate settings below, passed with `--config`. Without them `kagent install` timed out, because Substrate's certificate controller kept crashing. It was measured with kind v0.31.0. kagent v1.1.1's own [kind configuration](https://github.com/kagent-dev/kagent/blob/v1.1.1/scripts/kind/kind-config.yaml) no longer carries these settings, because it defaults to v1.37.0.

   ```yaml
   kind: Cluster
   apiVersion: kind.x-k8s.io/v1alpha4
   featureGates:
     ClusterTrustBundle: true
     ClusterTrustBundleProjection: true
     PodCertificateRequest: true
   runtimeConfig:
     "api/alpha": "false"
     "certificates.k8s.io/v1beta1": "true"
   ```
2. Use the [v1.1.1 kagent CLI](https://github.com/kagent-dev/kagent/releases/tag/v1.1.1) to provision Substrate, development PostgreSQL, and kagent together. The Helm chart alone does not provision Substrate or PostgreSQL (see the [tagged installation notes](https://github.com/kagent-dev/kagent/blob/v1.1.1/helm/README.md#postgresql)). Put Helm 3.18.0 on this shell's `PATH` under the name `helm`; Helm 4.2.3 failed to resolve the rendered controller's ServiceAccount with kagent v1.0.1, and was not tried again with v1.1.1. Replace the path and name below with the ones you passed to kind. The installer reads `KUBECONFIG` and resolves `helm` from `PATH`, so a flag on a separate `kubectl` command is not enough.

   ```bash
   export KUBECONFIG=/absolute/private/path/to/lab.kubeconfig
   lab_cluster=your-unique-kind-cluster-name
   [[ -f "$KUBECONFIG" && $(kubectl config current-context) == "kind-$lab_cluster" ]] || exit 1
   [[ $(helm version --short) == v3.18.0+* ]] || exit 1
   OPENAI_API_KEY=throwaway-lab-placeholder kagent install --provider OpenAI --timeout 10m
   ```

   The placeholder is required by the installer; the fixture uses a separate `ModelConfig` pointing to an in-cluster Service. Do not invoke the default model.
3. Install [Gateway API v1.7.1](../install.md#1-install-gateway-api-crds) and [agentgateway 1.8.1](../install.md#2-install-agentgateway) separately. Then follow the **“On any cluster”** steps in [install Path B](../install.md#path-b-from-a-checkout-managed-gateway) **on this same lab cluster**. Do not run `make quickstart`, which creates another cluster. Store the Helm release in `default` (`-n default`), and let the chart create `assayd-system` and `assayd-gateway`; do not precreate either namespace. Keep the `assayd` Gateway and its `tools` listener, and add `--set 'admission.toolRouteWriters.users={kagent-route-author}'` to the install command. This is an admission allowlist, not RBAC. The lab below grants separate namespaced RBAC and creates the route using admin-authorized impersonation.
4. From the repository root, deploy the [local model and agent fixture](fixtures/kagent-model.yaml):

   ```bash
   kubectl apply -f docs/guides/fixtures/kagent-model.yaml
   kubectl -n kagent rollout status deploy/interop-model --timeout=120s
   kubectl -n kagent wait agent.api.kagent.dev/test-agent --for=condition=Ready --timeout=120s
   ```

The rest of this guide assumes a private Bash shell with that same kubeconfig and `curl`, `jq`, `openssl`, and `uuidgen` available.

## Configure the route and policy

As a kagent namespace administrator, apply this `ReferenceGrant`. It admits references from HTTPRoutes in `assayd-gateway` to the named Service, not to arbitrary Services in `kagent`. It cannot restrict those references by HTTPRoute name.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: ReferenceGrant
metadata:
  name: allow-gateway-to-kagent
  namespace: kagent
spec:
  from:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      namespace: assayd-gateway
  to:
    - group: ""
      kind: Service
      name: kagent-controller
```

Save the following manifest as `tool-route.yaml`. The `tools` listener accepts routes from the Gateway namespace. The host must not match a managed Agent serving hostname, and the path matches just this named kagent agent's JSON-RPC endpoint.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: kagent-test-agent
  namespace: assayd-gateway
spec:
  parentRefs:
    - name: assayd
      namespace: assayd-gateway
      sectionName: tools
  hostnames: [meas-kagent.tools.internal]
  rules:
    - matches:
        - path:
            type: Exact
            value: /agents/kagent/test-agent
      backendRefs:
        - name: kagent-controller
          namespace: kagent
          port: 8083
```

In this lab, the cluster administrator can grant exactly the permission the author needs for the create command:

```bash
kubectl -n assayd-gateway create role kagent-route-author \
  --verb=create --resource=httproutes.gateway.networking.k8s.io
kubectl -n assayd-gateway create rolebinding kagent-route-author \
  --role=kagent-route-author --user=kagent-route-author
```

As an administrator, provision the test hashes and policy **before** creating the route. Keep the raw keys in the shell for probes; do not print them. The extra selector label narrows selection to key sources carrying both labels. Protect writes to those ConfigMaps with RBAC: assayd's API-key writer admission covers run namespaces, not this Gateway namespace.

```bash
valid_key=$(openssl rand -hex 32)
wrong_key=$(openssl rand -hex 32)
valid_hash=$(printf '%s' "$valid_key" | openssl dgst -sha256 | awk '{print $NF}')
wrong_hash=$(printf '%s' "$wrong_key" | openssl dgst -sha256 | awk '{print $NF}')
kubectl apply -f - <<EOF_KEYS
apiVersion: v1
kind: ConfigMap
metadata:
  name: kagent-api-keys
  namespace: assayd-gateway
  labels:
    assayd.dev/api-keys: "true"
    example.assayd.dev/key-set: kagent-test-agent
data:
  valid-client: '{"keyHash":"sha256:${valid_hash}","metadata":{"group":"valid-group"}}'
  wrong-client: '{"keyHash":"sha256:${wrong_hash}","metadata":{"group":"wrong-group"}}'
EOF_KEYS
```

Save this as `gateway-policy.yaml` and apply it with `kubectl apply -f gateway-policy.yaml`:

```yaml
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata:
  name: kagent-auth
  namespace: assayd-gateway
spec:
  targetRefs:
    - group: gateway.networking.k8s.io
      kind: HTTPRoute
      name: kagent-test-agent
  traffic:
    apiKeyAuthentication:
      configMapSelector:
        matchLabels:
          assayd.dev/api-keys: "true"
          example.assayd.dev/key-set: kagent-test-agent
      mode: Strict
    authorization:
      action: Allow
      policy:
        matchExpressions:
          - apiKey.group == "valid-group"
```

```bash
kubectl --as=kagent-route-author create -f tool-route.yaml
kubectl -n assayd-gateway get httproute kagent-test-agent -o yaml
kubectl -n assayd-gateway get agentgatewaypolicy kagent-auth -o yaml
```

Check that the intended Gateway parent reports `Accepted=True` and `ResolvedRefs=True` for the route's current generation. Inspect the policy's ancestor status for the intended Gateway. Status is not a dataplane probe; keep the lab private throughout setup and verification.

## Verify the task and both controls

In a second shell with the same private kubeconfig, run this loopback-only port-forward. Wait for `Forwarding from 127.0.0.1:19081` and leave it running through all checks:

```bash
kubectl -n assayd-gateway port-forward --address 127.0.0.1 svc/assayd 19081:8081
```

In the original shell, use a Bash helper that sends a fresh message ID on every call. Keep the `A2A-Version: 1.0` header: without it kagent reads the request as A2A 0.3 and answers `200` with JSON-RPC error `-32009`. `X-User-Id` is a fixed **lab-only** kagent identity. “No key” means no gateway credential, not an unauthenticated kagent identity.

```bash
umask 077
probe_dir=$(mktemp -d)
probe() {
  local key=${1-} id
  id=$(uuidgen | tr '[:upper:]' '[:lower:]') || return
  jq -n --arg id "$id" '{jsonrpc:"2.0", id:$id, method:"SendMessage",
    params:{message:{messageId:$id, role:"ROLE_USER",
    parts:[{text:"Return the fixture marker."}]}}}' > "$probe_dir/request.json" || return
  {
    if [[ -n "$key" ]]; then printf 'header = "Authorization: Bearer %s"\n' "$key"; fi
  } | curl -q --config - --silent --show-error --noproxy '*' --max-time 120 \
      -H 'Host: meas-kagent.tools.internal' -H 'A2A-Version: 1.0' \
      -H 'X-User-Id: interop-lab' -H 'Content-Type: application/json' \
      --data-binary "@$probe_dir/request.json" -o "$probe_dir/response.json" \
      -w '%{http_code}\n' http://127.0.0.1:19081/agents/kagent/test-agent
}
completed() {
  jq -e '(.error == null) and
    (.result.task.status.state == "TASK_STATE_COMPLETED") and
    any(.result.task.artifacts[]?.parts[]?; .text == "assayd-kagent-interop-ok")' \
    "$probe_dir/response.json"
}

expect() {
  local label=$1 expected=$2 actual
  if ! actual=$(probe "${3-}"); then
    printf '%s: request failed (expected HTTP %s)\n' "$label" "$expected" >&2
    return 1
  fi
  printf '%s: expected HTTP %s, got %s\n' "$label" "$expected" "$actual"
  [[ "$actual" == "$expected" ]] || return 1
  if [[ "$expected" == 200 ]] && ! completed; then
    printf '%s: HTTP 200 did not contain the completed fixture task\n' "$label" >&2
    return 1
  fi
}

expect 'allowed group' 200 "$valid_key" &&
  expect 'no key' 401 &&
  expect 'wrong group' 403 "$wrong_key"
```

Continue only if this block exits successfully. A JSON-RPC error can have HTTP status `200`; only `completed` proves that kagent returned the expected task. If status is still converging, rerun the checks rather than treating an initial result as proof.

**On the disposable lab only**, remove authorization, confirm only API-key authentication remains in the live policy, then repeat the two probes. Allow a convergence delay before evaluating the results.

```bash
kubectl -n assayd-gateway patch agentgatewaypolicy kagent-auth --type=json \
  -p='[{"op":"remove","path":"/spec/traffic/authorization"}]' &&
  kubectl -n assayd-gateway get agentgatewaypolicy kagent-auth -o json |
    jq -e '.spec.traffic | has("apiKeyAuthentication") and (has("authorization") | not)'
```

After verifying that live policy and allowing it to converge, run both probes:

```bash
expect 'wrong group without authorization' 200 "$wrong_key" &&
  expect 'no key with authentication still active' 401
```

Do not delete the remaining API-key policy unless both probes passed. Then confirm the policy is absent and repeat without the gateway key. The fixed upstream lab identity stays on the request.

```bash
kubectl -n assayd-gateway delete agentgatewaypolicy kagent-auth &&
  remaining=$(kubectl -n assayd-gateway get agentgatewaypolicy kagent-auth --ignore-not-found -o name) &&
  [[ -z "$remaining" ]] &&
  expect 'no key without the policy' 200
```

Restore the original using `kubectl apply -f gateway-policy.yaml` if the lab will remain running, and verify the original `200`/`401`/`403` row again. Otherwise stop the port-forward with Ctrl-C, delete the disposable kind cluster, and remove its private kubeconfig. Remove the local probe directory (`rm -r -- "$probe_dir"`) and unset the test keys and hashes.
