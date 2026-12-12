# agentgateway in assayd

[agentgateway](https://agentgateway.dev) is the proxy and policy engine that serves assayd's Agent routes. Install its CRDs and controller **separately** from the assayd chart. The [installation guide](../install.md) gives the tested pins (agentgateway 1.8.1, standard Gateway API v1.6.0) and two ways to provide a Gateway:

- **Chart-managed Gateway:** chart 0.6.0 and later render the Gateway and its namespace with `gateway.managed: true`. That also requires `gateway.enabled: true`, a `gateway.namespace` distinct from the operator namespace, and `gateway.servingUrl`; see the [managed Gateway settings](../install.md#path-b-from-a-checkout-managed-gateway). The chart does not install the agentgateway controller.
- **User-managed Gateway:** supply the Gateway and configure its namespace and URLs as shown in [install Path A](../install.md#path-a-published-chart-060-bring-your-own-gateway). A mismatched namespace can defeat the intended admission reservation; the serving URL must reach the `http` listener used for the operator's probes.

## Know who owns each route

| Chart-managed listener | Route owner | Policy owner |
|---|---|---|
| `http` on 8080 | assayd operator, for its managed Agents | assayd operator for API-key Agents; `auth: none` is not API-key authenticated |
| `tools` on 8081 | An administrator for hand-authored integration routes | The administrator for those routes |
| `tools` on 8081 | assayd operator for its supported native MCP tool policy | assayd operator for those routes |

Do not hand-edit operator-managed routes or attach a competing traffic policy. For a hand-authored route on the chart's `tools` listener, use the Gateway namespace, an explicit `sectionName: tools`, a non-serving hostname, and an identity in `admission.toolRouteWriters` with separate RBAC. The [kagent example](kagent.md) shows the complete attachment and verification path. It does not add an assayd release gate to that backend.

## Trace a failed request

1. **Check the Gateway.** `kubectl -n assayd-gateway get gateway assayd -o yaml` shows `Programmed` and listener status. Check the intended listener and confirm the Gateway Service has ready endpoints. Substitute your Gateway name and namespace if they differ.
2. **Check the route's parent status.** `kubectl -n <route-namespace> get httproute <route-name> -o yaml` shows `status.parents[].conditions`. Read the entry for the intended Gateway and listener, and compare `observedGeneration` to the route generation. For `Accepted=False`, check the parent, listener and permitted route namespace. For `ResolvedRefs=False`, read the reported reason; check the Service name and port, and the [ReferenceGrant](https://gateway-api.sigs.k8s.io/api-types/referencegrant/) for a cross-namespace backend. Resolved references do not guarantee that the Service has ready endpoints.
3. **Check the policy's attachment.** `kubectl -n <route-namespace> get agentgatewaypolicy <policy-name> -o yaml` shows its `targetRefs` and `status.ancestors`. Read the intended Gateway's `Accepted` and `Attached` conditions, including reason and message. For API keys, verify that the selected ConfigMaps are in the policy namespace and have usable entries in `data`; see [install: API keys](../install.md#4-api-keys). Status alone does not prove the proxy enforces the policy. Check the actual request with and without the relevant credentials.
4. **For an assayd-managed Agent, check Agent status too.** Inspect `kubectl -n <agent-namespace> get agent <agent-name> -o yaml` for `status.conditions` and `status.auth`. The [troubleshooting guide](../troubleshooting.md) covers a held route, a wrong serving URL, empty API-key sources, and competing policies. The [status document](../status.md#what-is-true-today) describes the limits of the operator's checks.

For upstream configuration, use the [agentgateway Kubernetes documentation](https://agentgateway.dev/docs/kubernetes/). To place a separate kgateway edge in front of assayd's A2A listener, see the [optional kgateway guide](kgateway.md); agentgateway stays the assayd policy gateway.
