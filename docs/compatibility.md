# Compatibility in v0.6.0

## API

`Agent` and `EvalSuite` use `apiVersion: assayd.dev/v1alpha1`. The project is pre-1.0 and the API is alpha: a minor release can change accepted fields, defaults, validation, or status conditions. Version equality alone is not an upgrade guarantee. Treat condition messages as diagnostics, not a machine-readable interface. If automation depends on particular condition types or reasons, check the [condition reference](reference/conditions.md) for the release you are deploying.

Deprecations and breaking changes are announced in the [changelog](../CHANGELOG.md) and the corresponding release notes, with the migration or replacement when one exists. For a deprecated field, the notice also belongs in its CRD field description, surfaced by `kubectl explain`. There is no fixed number of releases between notice and removal in this alpha API. See the [v0.6.0 upgrade notes](release-notes/v0.6.0.md#before-you-upgrade) for concrete examples.

## Platform and integrations

| Surface | v0.6.0 scope |
|---|---|
| Kubernetes | The v0.6.0 chart declares **1.30.0** as its floor. `CRDValidationRatcheting` must be enabled on 1.30–1.32 for the Agent CRD's transition rules; it is on by default and GA from 1.33. The tested Gateway API v1.6.0 CRDs do not install on 1.30, as measured on 2026-12-11. From the next release the floor is **1.33.0** ([ADR-0037](decisions/0037-kubernetes-floor-1-33.md)). CI runs envtest and the full k3d e2e at 1.33, and the k3d and kind lanes at **1.35.x**. |
| Gateway | Optional and off by default. The v0.6.0 release was tested on standard Gateway API **v1.6.0** and agentgateway **1.8.1**; the checkout now tests Gateway API **v1.6.3**, whose standard CRD schemas match v1.6.0's. These are test pins, not a guarantee about other combinations. Install the gateway controller and its CRDs separately. See [install prerequisites](install.md#prerequisites). |
| Ingress NetworkPolicy | Opt-in. Enforcement depends on the CNI; k3d verifies it and kind's default CNI leaves it unverified. Policies are additive, and assayd's policy does not restrict egress. See [optional ingress NetworkPolicy](install.md#optional-ingress-networkpolicy). |
| Operator artifact | The release workflow builds Linux amd64 and arm64 and pins the published chart to the image digest. Verify the published artifacts with the [supply-chain procedure](supply-chain.md#verify-a-release). |
| kagent | One manually governed route was measured with kagent **v1.0.1** and Substrate **v1.0.0**. This is not external Agent registration or revision gating. See the [kagent guide](guides/kagent.md). |

## Upgrading

Follow [the upgrade procedure](install.md#6-upgrading) for your current chart and namespace setup. The published-chart example upgrades to 0.6.0. Carry forward the reviewed overrides for your release instead of copying the sample settings. Render the target chart with those overrides and compare its Namespaces with the stored release manifest. If the upgrade stops rendering any Namespace you need to keep, follow [the namespace preservation procedure](install.md#changing-namespace-settings-on-an-existing-release) before proceeding. Otherwise Helm can delete that Namespace and its contents. Inspect the new CRDs and apply them explicitly before `helm upgrade`; Helm does not update the CRDs in `crds/`. A successful Helm upgrade by itself is not evidence that the API server recognizes new fields or that new validation is active.

For this release, the new rules for `spec.knowledge`, `spec.llm`, `spec.loop`, and Agent names are transition rules. They prevent new use without blocking finalization of objects stored under the previous schema. Remove the unsupported fields from manifests before creating new Agents; successful updates of legacy objects do not mean those fields were ever enforced.

For the current limits of the gateway, eval gate and workload trust model, see [project status](status.md) and [security policy](../SECURITY.md). This document does not promise a maintenance or backport schedule.
