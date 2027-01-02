# Compatibility in v0.11.0

This release gives the eval gate a revision's own tools on unused tool hosts, improves Pod startup diagnostics, and serves rollback pins after changes to Secret and ConfigMap references. It needs one new cluster-wide read-only permission. The Kubernetes floor remains 1.33. See the [release notes](release-notes/v0.11.0.md) and [Upgrading](#upgrading). Check the [exact GitHub release](https://github.com/Quinyte/assayd/releases/tag/v0.11.0) before installing.

## API

`Agent` and `EvalSuite` use `apiVersion: assayd.dev/v1alpha1`. The project is pre-1.0 and the API is alpha. A minor release can change accepted fields, defaults, validation or status conditions, so version equality alone is not an upgrade guarantee. Treat condition messages as diagnostics, not as a machine-readable interface. If automation depends on particular condition types or reasons, check the [condition reference](reference/conditions.md) for the release you are deploying.

Deprecations and breaking changes are announced in the [changelog](../CHANGELOG.md) and in the corresponding release notes, with the migration or replacement when one exists. For a deprecated field, the notice also belongs in its CRD field description, surfaced by `kubectl explain`. There is no fixed number of releases between notice and removal in this alpha API. See the [v0.7.0 upgrade notes](release-notes/v0.7.0.md#before-you-upgrade) for concrete examples.

v0.9.0 adds `spec.tools[].hostPrefix`, `spec.tools[].callerAuth` and `status.toolPolicies` to the Agent CRD, and allows 8 entries in `spec.tools` instead of one. It removes no field, and a binding that v0.8.0 accepted needs no edit. An Agent whose served auth policy is no longer the one the operator recorded now reads `Ready=False` with the reason `AuthPolicyNotAsServed`, including in cases v0.8.0 did not report.

v0.10.0 adds to the Agent CRD the optional fields `spec.expose.a2a.agentCallers`, `spec.agents` and `status.agentCallers`, and the condition `AgentCallersApplied`. An Agent with `spec.agents` gets two new variables, `ASSAYD_AGENT_GATEWAY_URL` and `ASSAYD_AGENT_TOKEN_DIR`, and runs as its own ServiceAccount. No field is removed and no Agent needs an edit. An Agent that sets neither field keeps its revision and Pods, and its routes and policies apart from the cases in the [release notes](release-notes/v0.10.0.md#before-you-upgrade). The operator needs no new permission. Apply the CRDs before you set either: an API server with the older CRD drops them. Before going back to v0.9.0, [remove both and wait](install.md#going-back-to-chart-090): its operator would leave the Agents' route in place with its last list ([setup and limits](install.md#letting-agents-call-each-other), [design 37](designs/37-agent-to-agent-identity.md)).

v0.7.0 changes no CRD schema: its `crds/` are byte-identical to v0.6.0's. It does change one status behaviour. The existing reason `WorkloadRejected` now covers every non-transient create or update refusal the API server returns, not only `Invalid` ones; before, other refusals (such as a `Forbidden` from RBAC, an admission policy or a webhook) wrote no status. Transient errors still return for retry. The one exception is a `Forbidden` create carrying `NamespaceTerminatingCause` that a live read confirms: it reads `Pending/RunNamespaceUnavailable`. See the [condition reference](reference/conditions.md).

## Platform and integrations

| Surface | v0.11.0 scope |
|---|---|
| Kubernetes | The chart declares **1.33.0** as its floor ([ADR-0037](decisions/0037-kubernetes-floor-1-33.md)), so Helm refuses 1.30–1.32. CI measures the floor on every code change: `envtest (Kubernetes 1.33)` and `e2e (k3d, Kubernetes 1.33)` are required checks. The k3d and kind lanes run **1.35.x**. CI also runs the whole k3d e2e suite, gateway included, on **1.37.x**: `e2e (k3d, Kubernetes 1.37)`. That lane is new since v0.9.0, whose published artifacts it never ran. No e2e lane runs 1.34 or 1.36. Validation ratcheting, which the Agent CRD's transition rules rely on, is GA from 1.33. |
| Gateway | Optional and off by default. The tested stack is standard Gateway API **v1.7.1** and agentgateway **1.8.1**; v0.8.0 was tested with Gateway API v1.6.3. These are test pins, not a guarantee about other combinations. Install the gateway controller and its CRDs separately; see [install prerequisites](install.md#prerequisites). The agentgateway contract checks (`make conformance-cluster`) run in CI weekly and on pull requests that change the pins. |
| Ingress NetworkPolicy | Opt-in. Enforcement depends on the CNI: k3d verifies it, and kind's default CNI leaves it unverified. Policies are additive. assayd's policy does not restrict egress, and assayd writes no egress policy; see [Restricting agent egress](install.md#restricting-agent-egress-not-managed-by-assayd). |
| Operator artifact | The release workflow builds Linux amd64 and arm64 and pins the published chart to the image digest. It verifies its own signatures against the exact tag identity. Verify the published artifacts with the [supply-chain procedure](supply-chain.md#verify-a-release). |
| kagent | One manually governed route was measured with kagent **v1.1.1** and Substrate **v1.1.0**, on Kubernetes 1.35 and 1.37. This is not external Agent registration or revision gating. See the [kagent guide](guides/kagent.md). |

## Admission

v0.9.0 and v0.10.0 change no admission policy. v0.8.0 refuses operations that v0.7.0 admitted: if you upgrade from a chart older than 0.8.0, check any automation that performs them first.

| Newly refused | Who is refused | Who is still admitted |
|---|---|---|
| DELETE of an object the chart's admission policies reserve: labelled API-key `ConfigMap`s, `HTTPRoute`s and `GRPCRoute`s and `AgentgatewayPolicies` in run namespaces, routes attached to the assayd Gateway, the operator's managed tool routes and policies, and `AgentgatewayBackends` ([design 07 A11](designs/07-umbrella-chart-ci.md), #177). `deletecollection` is judged item by item. | Any identity the same policy does not let write the object, a cluster administrator outside the writer lists included, even with RBAC to delete it. A cluster administrator can still delete as the operator with `kubectl --as`, so the reservation bounds delegated `delete` rights, not `cluster-admin`. | The operator; the identities in `admission.apiKeyWriters`, `admission.toolRouteWriters` (routes off the `http` listener) and `admission.backendWriters` for the objects each may write; the garbage collector, for an object that carries an ownerReference; and anyone deleting inside a namespace that is being deleted, so namespace deletion still empties it. |
| An UPDATE that adds the `assayd.dev/api-keys` label to a ConfigMap in a run namespace, or attaches a route to the assayd Gateway, while the object keeps an ownerReference it already had ([design 07 A11](designs/07-umbrella-chart-ci.md)). The reference would let whoever may delete its owner delete the reserved object through the garbage collector. | Every identity, the operator and the writer lists included. | The same UPDATE when it also removes those ownerReferences, and a CREATE of the object already labelled or attached. |

<a name="what-the-v0110-rc2-candidate-changes"></a>

## What v0.11.0 changes

| Change | What it means for you |
|---|---|
| The operator's ClusterRole gains `list` and `watch` on `pods` ([design 02](designs/02-agent-crd-operator.md) A94) | **It covers every Pod in the cluster**, because the namespaces Agents run in are created at run time and RBAC cannot select by label. It is read only: no `get`, no logs, no `exec` and no write. The operator asks only for Pods that carry the label `assayd.dev/agent-uid`, and keeps no environment values and no error texts of them; that is its own code and not something RBAC enforces. The chart grants it. If you manage the role yourself, add it before you upgrade: without it the operator reconciles nothing and exits after 2 minutes |
| The operator sets `minReadySeconds: 10` on revision Deployments, including retained ones on upgrade, without restarting their Pods. With the window in place, a revision counts as available after about 10 seconds of running | A new version normally takes over about 10 seconds later than in v0.10.0, and a gated one starts its evals that much later. With the window in place, a version that exits before 9 seconds no longer replaces the one that serves. An Agent whose only Pod is lost reads `Ready=False` for up to 10 seconds more. If the API server refuses the window-only write, the operator logs the refusal and that revision is not held to the window |

## Rollback pins

These pins are newly refused from v0.10.0 ([design 38](designs/38-rollback-check.md)). A refused pin rolls nothing back: the active revision keeps serving, and `Degraded` names the reason. Its route and auth policy go on following the spec, which v0.9.0 did not do: a change from `auth: none` to `apikey` that waited behind a refused pin applies when you upgrade. **An Agent that already serves by a pin when you upgrade keeps serving it.**

| Newly refused `spec.release.targetRevisionDigest` | Reason | The way out |
|---|---|---|
| On an Agent with `spec.gates`: a retained revision with no recorded `Passed` verdict in `status.eval`. That includes one that served before the gate was added, one whose evals never finished, and every revision while the Agent CRD is too old to keep `status.eval` | `PinnedRevisionNotEligible` | Clear the pin and revert the spec, so that the gate evaluates the result. Or leave the pin in place and remove `spec.gates`: the pinned revision then serves without a gate |
| On every Agent: a retained revision that reads a Secret value which has changed since, or whose key or Secret is gone | `PinnedSecretChanged` | Clear the pin and revert the spec, which mints a revision with today's Secret. Or put the old value back, if it is still good |
| On every Agent: a retained revision whose Deployment reads a copy that is gone, of a Secret or ConfigMap the current spec no longer names | `ReleasePinUnresolvable` | Clear the pin and revert the spec |

This list comes from the operator's rules. It cannot say which of your Agents have a rollback target now. `status.eval.passed[]` keeps at most 10 earlier passes, and a retained revision must also still exist.

To see what a gated Agent has a recorded pass for:

```bash
kubectl -n <namespace> get agent <agent> -o jsonpath='{.status.eval.verdict}{" "}{.status.eval.revisionDigest}{"\n"}{range .status.eval.passed[*]}{"Passed "}{.revisionDigest}{"\n"}{end}'
```

**Newly served in v0.11.0, not in v0.10.0** ([#412](https://github.com/Quinyte/assayd/issues/412)): a pin to a retained revision that read other Secrets or ConfigMaps than the current spec does. v0.10.0 refuses it with `ReleasePinUnresolvable`, unless the only difference is that the spec has dropped the last ones in the operator's sorted list. **A pin that stands refused for this alone takes effect when you upgrade, with no edit: the Agent's calls move to the pinned revision.** Before you upgrade, list the pins that are not serving, with the reason, and clear each one that you do not want served. If you go back to v0.10.0 afterwards, a pin that serves this way keeps serving there, under `Degraded=ReleasePinUnresolvable`.

```bash
kubectl get agents -A -o json | jq -r '.items[]
  | (.spec.release.targetRevisionDigest // "") as $pin
  | select($pin != "" and $pin != .status.activeRevisionDigest)
  | "\(.metadata.namespace)/\(.metadata.name) \($pin) \([.status.conditions[]? | select(.type == "Degraded" and .status == "True") | .reason] | join(","))"'
```

## Upgrading

Follow [the upgrade procedure](install.md#6-upgrading) for your current chart and namespace setup. When upgrading to v0.11.0, check the published chart with the `--version 0.11.0` pull, then verify and pull its release digest. Use that same local archive for the render, CRDs and `helm upgrade`; do not resolve the chart by version again. Carry forward the reviewed deployment settings for your release rather than copying the sample settings, but drop or update any `operator.image.digest` or `operator.image.tag` override. The chart pins its release's image, and a carried-over digest takes precedence, which would leave the old operator running. Render the chart and check the operator image before upgrading. Run `helm upgrade` with `--reset-values` and the same reviewed overrides you rendered. Without new values Helm reuses the previous release's values, and `--reuse-values` reuses them explicitly, either of which can keep an old image digest. After the upgrade, check the live operator Deployment's image.

**Check your cluster version first.** Chart 0.11.0 refuses to install or upgrade on Kubernetes earlier than 1.33. Upgrade the cluster before the chart.

**From a chart older than 0.9.0, the operator needs new permissions.** From v0.9.0 its ClusterRole has `get`, `create` and `delete` on `serviceaccounts`, and `get` on `/.well-known/openid-configuration` and `/openid/v1/jwks`. The chart grants them. If you manage the role yourself, add them before you upgrade.

**An Agent whose tools did not come back after it was deleted and created again may recover on upgrade.** One that reads `ToolPolicyUnverifiable` for this reason gets its tool routes back by itself, if its spec has not changed since and no rollback pin stands ([design 30 A3](designs/30-native-tool-policy.md), [#394](https://github.com/Quinyte/assayd/issues/394)).

**From a chart older than 0.9.0, an agent that speaks only JSON-RPC may be evaluated on upgrade.** A candidate held with `EvalBindingUnsupported` for that reason is sent its suite automatically, with whatever model spend and tool calls its cases cause.

**From a chart older than 0.8.0, Agent deletion now drains and Agent Pods restart once.** From v0.8.0 deleting an Agent withdraws its route, waits for the Gateway to confirm, then drains its Pods for up to `operator.drainDeadline` (default `5m`) before the Agent is gone, and a withdrawal that is never confirmed holds the Agent with `FinalizationStalled` ([design 02 A88](designs/02-agent-crd-operator.md), #183). Automation that expects `kubectl delete agent` to return in seconds should allow for the deadline, or set it lower. The agent pod template's grace changes with the deadline, so that upgrade restarts each Agent's desired revision once. In v0.8.0 the operator's ClusterRole gained `get` and `list` on `replicasets`, and `create` and `patch` on `events.k8s.io` events for the two Warning Events teardown emits.

Render the target chart with your overrides and compare its Namespaces with the stored manifest of the deployed revision. Stop before applying CRDs or upgrading if the render omits any stored Namespace. Use [the namespace preservation procedure](install.md#changing-namespace-settings-on-an-existing-release) to plan a separate migration; otherwise Helm can delete that Namespace and its contents. Apply the new CRDs explicitly before `helm upgrade`, because Helm does not update the CRDs in `crds/`. v0.10.0's Agent CRD has new fields, so without this step the API server drops `agentCallers` and `spec.agents`. With CRDs older than v0.9.0's it also drops `hostPrefix` and `callerAuth`, and refuses a second binding. The release verification gate requires the upgrade from the published v0.10.0 chart before publication of this release. To go back, follow [Going back to chart 0.10.0](install.md#going-back-to-chart-0100) first. The earlier v0.9.0 rollback advice still applies when going back further.

For the current limits of the gateway, eval gate and workload trust model, see [project status](status.md) and [security policy](../SECURITY.md). This document does not promise a maintenance or backport schedule.
