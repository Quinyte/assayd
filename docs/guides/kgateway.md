# Use kgateway as an optional A2A edge

Use this pattern if your cluster already uses kgateway for ingress and you want it to front assayd's A2A endpoint. **Keep agentgateway as the assayd policy gateway.** kgateway forwards requests; agentgateway still authenticates them and selects the serving revision. The operator does not manage the edge route or use kgateway's status to judge policy.

```text
Client → kgateway HTTPRoute → agentgateway Service (8080)
                             → assayd-managed A2A route → serving revision
```

## What was verified

[Spike #277](https://github.com/Quinyte/assayd/issues/277) ran on one disposable kind cluster with Kubernetes v1.37.0, kgateway v2.5.0, agentgateway 1.8.1, and a single standard Gateway API v1.7.0 CRD bundle. Both GatewayClasses were accepted, and installing kgateway did not change the shared CRD specs or UIDs. Through the edge, a valid API key completed an A2A task (`200`), an anonymous request got `401`, and an unmatched hostname got `404`. A failed candidate left the old revision serving. Promotion and an admitted rollback changed the responding revision without changing the edge route.

This is an optional, measured configuration, not a new minimum or a change to [assayd's default install](../install.md). The test used plain HTTP and one proxy per gateway. It did not measure TLS, HA, public exposure, or MCP. Do not forward the MCP listener (8081) using this recipe; an extra proxy can change which source address agentgateway sees for per-IP rate limits.

## Install on a disposable cluster

From the repository root, run the [quickstart](../../examples/README.md) with the measured Gateway API override. Its default agentgateway version is 1.8.1 for the measured assayd checkout. Pick an unused cluster name. The quickstart creates a private kubeconfig and leaves a good echo revision serving with a failed candidate held.

```bash
export CLUSTER=assayd-kgw-edge-demo
export KUBECONFIG="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}/kubeconfig"
(
  set -eu
  GWAPI_VERSION=v1.7.0 ./hack/quickstart.sh
  test -s "$KUBECONFIG"
  test "$(kubectl config current-context)" = "kind-${CLUSTER}"
  helm upgrade --install kgateway-crds \
    oci://cr.kgateway.dev/kgateway-dev/charts/kgateway-crds \
    --version v2.5.0 --namespace kgateway-system --create-namespace
  helm upgrade --install kgateway \
    oci://cr.kgateway.dev/kgateway-dev/charts/kgateway \
    --version v2.5.0 --namespace kgateway-system --wait --timeout 5m
  kubectl wait gatewayclass kgateway agentgateway --for=condition=Accepted --timeout=90s
)
```

The quickstart installs the shared Gateway API bundle once. The two Helm commands install kgateway and its own CRDs, not a second Gateway API bundle. On an existing cluster, coordinate the shared bundle version with the owners of **all** Gateway API controllers before making any upgrade. See the [kgateway Helm installation guide](https://kgateway.dev/docs/envoy/latest/install/helm/).

## Forward only the A2A hostname

**Apply the example below only on the disposable kind cluster, after the install block succeeds.** The kgateway proxy Service defaults to `LoadBalancer`. On a cloud cluster this can provision a public, plaintext HTTP listener. For port-forward-only use outside this demo, configure a `ClusterIP` proxy Service via [kgateway's GatewayParameters](https://kgateway.dev/docs/envoy/latest/setup/customize/gateway/) before creating the Gateway.

Create the edge Gateway and route in the same namespace as the agentgateway Service. This example uses the quickstart's `assayd-gateway` namespace and `assayd` Service. If those differ in your install, identify the backend Service and its A2A port first. Use the hostname from the **committed A2A route**, and do not rewrite it: agentgateway uses that hostname to choose the assayd-managed route.

```bash
(
set -eu
test -s "${KUBECONFIG:?Use the demo kubeconfig from the install step}"
test "$(kubectl config current-context)" = "kind-${CLUSTER:?Use the demo cluster name}"
A2A_HOST=$(kubectl -n assayd-run-default get httproute echo-serving \
  -o jsonpath='{.spec.hostnames[0]}')
test -n "$A2A_HOST"
kubectl apply -f - <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: kgw-edge
  namespace: assayd-gateway
spec:
  gatewayClassName: kgateway
  listeners:
  - name: a2a
    protocol: HTTP
    port: 8080
    hostname: ${A2A_HOST}
    allowedRoutes:
      namespaces:
        from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: echo-kgw-edge
  namespace: assayd-gateway
spec:
  parentRefs:
  - name: kgw-edge
    sectionName: a2a
  hostnames:
  - ${A2A_HOST}
  rules:
  - backendRefs:
    - name: assayd
      port: 8080
EOF
)
```

This does not restrict access to the agentgateway Service. If kgateway must be the sole public edge, review Service exposure and network controls independently; this HTTPRoute does not make the inner Gateway private.

## Verify the edge

Wait for the edge Gateway to be `Programmed`, verify the edge route reports `Accepted=True` and `ResolvedRefs=True` from `kgateway.dev/kgateway`, and wait for the **edge proxy Pod** to be Ready. In the spike, the Gateway reported `Programmed=True` before the proxy Pod could accept a port-forward.

```bash
kubectl -n assayd-gateway wait gateway kgw-edge --for=condition=Programmed --timeout=3m
kubectl -n assayd-gateway get httproute echo-kgw-edge -o yaml
kubectl -n assayd-gateway rollout status deployment/kgw-edge --timeout=3m
kubectl -n assayd-gateway port-forward --address 127.0.0.1 svc/kgw-edge 18080:8080
```

In another shell, use the A2A request printed by the quickstart, changing its destination to `http://127.0.0.1:18080/message:send` and retaining its original `Host`, `A2A-Version`, and authorization headers. Add `-i` to `curl` so you can read the HTTP status as well as the response body. Expect `200` and `echo: hello` even though the candidate is held. Remove the authorization header and expect `401`. Set an unmatched `Host` and expect `404`. These checks distinguish a working forwarding path from a programmed but unusable one.

When done, stop the port-forward and run `CLUSTER=assayd-kgw-edge-demo ./hack/quickstart.sh --delete` to delete only the demo cluster.
