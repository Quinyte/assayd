{{/*
Guard rails, evaluated at render time rather than discovered at runtime.
*/}}

{{- define "assayd.validate" -}}
{{- if not (has .Values.tier (list "core" "plus")) -}}
{{- fail (printf "tier must be core or plus, got %q" .Values.tier) -}}
{{- end -}}
{{- if eq .Values.tier "plus" -}}
{{- fail "tier: plus is not implemented yet — it adds Argo Workflows, Phoenix, OpenFGA and eval runner images, none of which are built. Rendering it as if it worked would be worse than refusing." -}}
{{- end -}}
{{- if not (has .Values.profile (list "prod" "local")) -}}
{{- fail (printf "profile must be prod or local, got %q" .Values.profile) -}}
{{- end -}}
{{- if not .Values.operator.image.tag -}}
{{- fail "operator.image.tag is required and must not float: a rollout that cannot be reproduced is not a rollout" -}}
{{- end -}}
{{- if eq .Values.operator.image.tag "latest" -}}
{{- fail "operator.image.tag: latest is refused. Pin a version, or a digest where it matters." -}}
{{- end -}}
{{- /*
The default image tag matches appVersion, which is NOT published to the default
registry. A released chart sets operator.image.digest, so it pulls by digest.
A checkout install must override the tag (--set operator.image.tag=...) or build
locally. A private registry with the same tag is allowed (e.g. mirrored image).
This fails early instead of letting helm install pull an image that does not exist.
*/ -}}
{{- $defaultRepo := "ghcr.io/quinyte/assayd-operator" -}}
{{- if and (not .Values.operator.image.digest) (eq .Values.operator.image.repository $defaultRepo) (eq .Values.operator.image.tag .Chart.AppVersion) -}}
{{- fail (printf "operator.image.tag %q (the chart's appVersion) is not published to %s. This chart was checked out from source, not installed from a release. Either:\n  - Build the operator locally: see docs/install.md 'Path B: From a checkout'\n  - Set an explicit tag: --set operator.image.tag=<your-tag>\n  - Install a released chart: helm install assayd oci://ghcr.io/quinyte/charts/assayd" .Values.operator.image.tag $defaultRepo) -}}
{{- end -}}
{{- /*
Every emitted route's hostname ends in gateway.hostnameSuffix, and the HTTPRoute
CRD refuses a hostname that is not a lowercase DNS name. With gateway.enabled the
operator refuses such a suffix at startup; refused here, the install fails with
the value named instead of crash-looping. assayd-gateway-routes compares hostnames
against the same string. `--set` types a bare number or boolean, so the value is
read as its string, as operator.yaml renders it.

The suggestion is the value trimmed and lower-cased when that is valid, and the
operator's default otherwise, so it never repeats a value that would be refused.
*/ -}}
{{- $dns := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" -}}
{{- $suffix := (.Values.gateway | default dict).hostnameSuffix | default "" | toString -}}
{{- if and $suffix (or (gt (len $suffix) 253) (not (regexMatch $dns $suffix))) -}}
{{- $hint := trim $suffix | trimAll ".-" | lower -}}
{{- if or (gt (len $hint) 253) (not (regexMatch $dns $hint)) -}}
{{- $hint = "assayd.internal" -}}
{{- end -}}
{{- fail (printf "gateway.hostnameSuffix %q is not a lowercase DNS name. Every emitted route's hostname ends in it, and the HTTPRoute CRD refuses one that is not lowercase; with gateway.enabled, the operator also refuses it at startup. Use lowercase letters, digits, '-' and '.', such as %q" $suffix $hint) -}}
{{- end -}}
{{- /*
Validate gateway identifiers on BOTH paths (managed and unmanaged).
The unmanaged (bring-your-own Gateway) path uses standard DNS-1123 rules:
  - Namespaces: label (≤63 chars, no dots)
  - Gateway names: subdomain (≤253 chars, dots allowed, e.g. edge.prod)
The managed path uses stricter letter-first rules to avoid YAML coercion.
*/ -}}
{{- if .Values.gateway.enabled -}}
{{- /* DNS-1123 label: Kubernetes namespace grammar (allows digit-first) */ -}}
{{- $dns1123Label := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" -}}
{{- /* DNS-1123 subdomain: Gateway name grammar (allows dots, e.g. edge.prod) */ -}}
{{- $dns1123Subdomain := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" -}}
{{- /* Type checks BEFORE defaulting: refuse non-strings explicitly set */ -}}
{{- $gwNSRaw := .Values.gateway.namespace -}}
{{- $opNS := .Values.namespace -}}
{{- $gwName := .Values.gateway.name -}}
{{- /* Validate gateway.namespace if explicitly set and not a string.
       ne $gwNSRaw nil catches booleans and numbers; kindIs "string" must follow. */ -}}
{{- if and (ne $gwNSRaw nil) (not (kindIs "string" $gwNSRaw)) -}}
{{- fail (printf "gateway.namespace is %T, not a string. Use --set-string gateway.namespace=... instead of --set." $gwNSRaw) -}}
{{- end -}}
{{- if not (kindIs "string" $gwName) -}}
{{- fail (printf "gateway.name is %T, not a string. Use --set-string gateway.name=... instead of --set." $gwName) -}}
{{- end -}}
{{- if not (kindIs "string" $opNS) -}}
{{- fail (printf "namespace is %T, not a string. Use --set-string namespace=... instead of --set." $opNS) -}}
{{- end -}}
{{- /* Resolve gateway namespace: explicit string or fallback to operator's */ -}}
{{- $gwNS := "" -}}
{{- if and (kindIs "string" $gwNSRaw) (ne $gwNSRaw "") -}}
{{- $gwNS = $gwNSRaw -}}
{{- else -}}
{{- $gwNS = $opNS -}}
{{- end -}}
{{- /* Validate gateway.namespace (or the fallback) with DNS-1123 label */ -}}
{{- if or (eq $gwNS "") (gt (len $gwNS) 63) (not (regexMatch $dns1123Label $gwNS)) -}}
{{- fail (printf "gateway.namespace %q is not a valid DNS-1123 label (lowercase alphanumeric and hyphens, 1-63 chars). A value with trailing whitespace or uppercase would render differently in the operator flag and RBAC than in the admission CEL." $gwNS) -}}
{{- end -}}
{{- /* Validate gateway.name with DNS-1123 subdomain (dots allowed for BYO names like edge.prod) */ -}}
{{- if or (eq $gwName "") (gt (len $gwName) 253) (not (regexMatch $dns1123Subdomain $gwName)) -}}
{{- fail (printf "gateway.name %q is not a valid DNS-1123 subdomain (lowercase alphanumeric, hyphens and dots, 1-253 chars). A value with trailing whitespace or uppercase would render differently in the operator flag and RBAC than in the admission CEL." $gwName) -}}
{{- end -}}
{{- end -}}
{{- /* Design 07 A10: validate ingress policy configuration */ -}}
{{- $ingress := (.Values.gateway | default dict).ingressPolicy | default dict -}}
{{- if not (kindIs "map" $ingress) -}}
{{- fail "gateway.ingressPolicy must be a map" -}}
{{- end -}}
{{- if and (hasKey $ingress "enabled") (not (kindIs "bool" $ingress.enabled)) -}}
{{- fail "gateway.ingressPolicy.enabled must be a boolean" -}}
{{- end -}}
{{- if $ingress.enabled -}}
{{- if not .Values.gateway.enabled -}}
{{- fail "gateway.ingressPolicy.enabled=true requires gateway.enabled=true" -}}
{{- end -}}
{{- if or (not (kindIs "map" $ingress.gatewayPodLabels)) (not $ingress.gatewayPodLabels) -}}
{{- fail "gateway.ingressPolicy.enabled=true requires a non-empty map in gateway.ingressPolicy.gatewayPodLabels" -}}
{{- end -}}
{{- $label := `^[A-Za-z0-9]([-_.A-Za-z0-9]*[A-Za-z0-9])?$` -}}
{{- $dnsSubdomain := `^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$` -}}
{{- range $key, $value := $ingress.gatewayPodLabels -}}
{{- $parts := splitList "/" $key -}}
{{- $name := last $parts -}}
{{- $prefix := first $parts -}}
{{- if or (gt (len $parts) 2) (gt (len $name) 63) (not (regexMatch $label $name)) (and (eq (len $parts) 2) (or (gt (len $prefix) 253) (not (regexMatch $dnsSubdomain $prefix)))) -}}
{{- fail (printf "invalid Kubernetes label key %q in gateway.ingressPolicy.gatewayPodLabels" $key) -}}
{{- end -}}
{{- if not (kindIs "string" $value) -}}
{{- fail (printf "gateway.ingressPolicy.gatewayPodLabels[%q] must be a string" $key) -}}
{{- end -}}
{{- if and (ne $value "") (or (gt (len $value) 63) (not (regexMatch $label $value))) -}}
{{- fail (printf "invalid Kubernetes label value for gateway.ingressPolicy.gatewayPodLabels[%q]" $key) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{- define "assayd.name" -}}assayd{{- end -}}
{{- define "assayd.operator.name" -}}assayd-agent-operator{{- end -}}

{{- define "assayd.labels" -}}
app.kubernetes.io/name: {{ include "assayd.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: assayd
assayd.dev/tier: {{ .Values.tier }}
assayd.dev/profile: {{ .Values.profile }}
{{- end -}}

{{- define "assayd.operator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "assayd.name" . }}
app.kubernetes.io/component: agent-operator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
The operator image reference.

A digest wins when set, and the tag is dropped rather than carried alongside it:
`repo:tag@digest` is legal, but the digest decides and the tag then reads as
though it mattered. assayd's own admission requires agent images to be
digest-pinned (CEL on spec.runtime.image), and the release workflow pins this
image to the digest it published and signed, so the platform meets that bar for
itself. It does NOT require them to be cosign-signed — this comment said it did,
which is the same false claim the CRD comment on spec.runtime.image was
corrected for. No AGENT image's signature is verified anywhere in this
repository, at admission or after it: CEL cannot, and the chart ships no policy
that does. That arrives with the Sigstore policy-controller binding design 07 A2
chose. assayd's OWN released artifacts are a different matter and are signed and
verified — the release workflow runs cosign verify against what it publishes,
which docs/supply-chain.md documents and bounds.
*/}}
{{- define "assayd.operator.image" -}}
{{- $img := .Values.operator.image -}}
{{- if $img.digest -}}
{{ $img.repository }}@{{ $img.digest }}
{{- else -}}
{{ $img.repository }}:{{ $img.tag }}
{{- end -}}
{{- end -}}

{{/*
The effective Gateway namespace: gateway.namespace if set, otherwise the
operator's namespace. This helper is used by operator.yaml, rbac.yaml, and
admission.yaml so all three resolve to the same value. assayd.validate checks
it only when gateway.enabled is true; with the gateway off it is still rendered,
unvalidated, into the operator's --gateway-namespace flag and the admission
policies.
*/}}
{{- define "assayd.gatewayNamespace" -}}
{{- .Values.gateway.namespace | default .Values.namespace -}}
{{- end -}}

{{/*
Build the spec for assayd-gateway-backends ValidatingAdmissionPolicy.
Used ONCE: rendered to YAML in admission.yaml, rendered to JSON in the
expected ConfigMap. The two cannot drift because they share this source.
*/}}
{{- define "assayd.gatewayBackendsPolicy.spec" -}}
{{- $operators := list (printf "system:serviceaccount:%s:%s" .Values.namespace (include "assayd.operator.name" .)) -}}
{{- range .Values.admission.extraOperators }}{{ $operators = append $operators . }}{{ end -}}
{{- $operators = without $operators "" -}}
{{- $backendWriters := .Values.admission.backendWriters | default dict -}}
{{- /* Empty names are dropped here as in rbac.yaml: `--set x={}` yields [""],
       and an empty user or group must never be admitted as a writer. */ -}}
{{- $backendUsers := without (concat $operators ($backendWriters.users | default list)) "" -}}
{{- /* values.yaml supplies system:masters; rbac.yaml reads the same list, so
       admission and the token reader binding name the same writers. */ -}}
{{- $backendGroups := without ($backendWriters.groups | default list) "" -}}
failurePolicy: Fail
matchConstraints:
  resourceRules:
    - apiGroups: ["agentgateway.dev"]
      apiVersions: ["*"]
      operations: ["CREATE", "UPDATE", "DELETE"]
      resources: ["agentgatewaybackends"]
variables:
  # Design 07 A11: a DELETE carries no new object, so `object` is null and
  # the stored object (`oldObject`) is what is deleted. A DELETE in a
  # terminating namespace is the namespace controller's teardown, and is
  # admitted for anyone: whoever made the namespace terminate already
  # removes everything in it.
  - name: deleting
    expression: "request.operation == 'DELETE'"
  - name: released
    expression: "variables.deleting && namespaceObject != null && has(namespaceObject.metadata.deletionTimestamp)"
  # The garbage collector deletes a dependent whose owner went. An
  # ownerReference hands DELETE to whoever may delete the owner, so only a
  # writer may add one, and none survives adoption (design 07 A11).
  - name: collected
    expression: "variables.deleting && has(oldObject.metadata.ownerReferences) && size(oldObject.metadata.ownerReferences) > 0 && request.userInfo.username in ['system:serviceaccount:kube-system:generic-garbage-collector', 'system:kube-controller-manager']"
  - name: writer
    expression: {{ printf "request.userInfo.username in %s || (has(request.userInfo.groups) && request.userInfo.groups.exists(g, g in %s))" (toJson $backendUsers) (toJson $backendGroups) | quote }}
  - name: addedFinalizer
    expression: "has(object.metadata.finalizers) && object.metadata.finalizers.exists(f, oldObject == null || !has(oldObject.metadata.finalizers) || !(f in oldObject.metadata.finalizers))"
  - name: addedOwner
    expression: "has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, oldObject == null || !has(oldObject.metadata.ownerReferences) || !oldObject.metadata.ownerReferences.exists(p, p.uid == o.uid && p.apiVersion == o.apiVersion && p.kind == o.kind && p.name == o.name))"
  - name: touched
    expression: "variables.deleting ? !(variables.released || variables.collected) : (oldObject == null || object.spec != oldObject.spec || (has(object.metadata.labels) ? object.metadata.labels : {}) != (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) || (has(object.metadata.annotations) ? object.metadata.annotations : {}) != (has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {}) || variables.addedFinalizer || variables.addedOwner)"
validations:
  - expression: "!variables.touched || variables.writer"
    message: "AgentgatewayBackends can name any in-cluster Service as a static host, an Agent's revision Service included, so writing them is reserved to the assayd operator and to admission.backendWriters (design 07 A8)"
    reason: Forbidden
{{- end -}}

{{/*
Build the spec for assayd-gateway-backends ValidatingAdmissionPolicyBinding.
*/}}
{{- define "assayd.gatewayBackendsBinding.spec" -}}
policyName: assayd-gateway-backends
validationActions: ["Deny"]
{{- end -}}

{{/*
Build the spec for assayd-tool-objects ValidatingAdmissionPolicy.
*/}}
{{- define "assayd.toolObjectsPolicy.spec" -}}
{{- $operators := list (printf "system:serviceaccount:%s:%s" .Values.namespace (include "assayd.operator.name" .)) -}}
{{- range .Values.admission.extraOperators }}{{ $operators = append $operators . }}{{ end -}}
{{- $operators = without $operators "" -}}
{{- $gwNS := include "assayd.gatewayNamespace" . -}}
{{- $suffix := .Values.gateway.hostnameSuffix | default "assayd.internal" | toString -}}
failurePolicy: Fail
matchConstraints:
  namespaceSelector:
    matchExpressions:
      - key: kubernetes.io/metadata.name
        operator: In
        values: [{{ $gwNS | quote }}]
  resourceRules:
    - apiGroups: ["gateway.networking.k8s.io"]
      apiVersions: ["*"]
      operations: ["CREATE", "UPDATE", "DELETE"]
      resources: ["httproutes", "grpcroutes"]
    - apiGroups: ["agentgateway.dev"]
      apiVersions: ["*"]
      operations: ["CREATE", "UPDATE", "DELETE"]
      resources: ["agentgatewaypolicies"]
variables:
  # Design 07 A11: a DELETE carries no new object, so `object` is null and
  # the stored object (`oldObject`) is what is deleted. A DELETE in a
  # terminating namespace is the namespace controller's teardown, and is
  # admitted for anyone: whoever made the namespace terminate already
  # removes everything in it.
  - name: deleting
    expression: "request.operation == 'DELETE'"
  - name: released
    expression: "variables.deleting && namespaceObject != null && has(namespaceObject.metadata.deletionTimestamp)"
  # The garbage collector deletes a dependent whose owner went. An
  # ownerReference hands DELETE to whoever may delete the owner, so only a
  # writer may add one, and none survives adoption (design 07 A11).
  - name: collected
    expression: "variables.deleting && has(oldObject.metadata.ownerReferences) && size(oldObject.metadata.ownerReferences) > 0 && request.userInfo.username in ['system:serviceaccount:kube-system:generic-garbage-collector', 'system:kube-controller-manager']"
  - name: operator
    expression: {{ printf "request.userInfo.username in %s" (toJson $operators) | quote }}
  - name: managedNamePattern
    expression: "'^[a-z0-9-]{1,46}-[0-9a-f]{10}-tools$'"
  - name: isManagedName
    expression: "request.kind.kind in ['HTTPRoute', 'AgentgatewayPolicy'] && object != null && object.metadata.name.matches(variables.managedNamePattern)"
  - name: wasManagedName
    expression: "request.kind.kind in ['HTTPRoute', 'AgentgatewayPolicy'] && oldObject != null && oldObject.metadata.name.matches(variables.managedNamePattern)"
  - name: toolsSuffix
    expression: {{ printf "'.tools.%s'" $suffix | quote }}
  - name: hasToolsHostname
    expression: "request.kind.kind in ['HTTPRoute', 'GRPCRoute'] && object != null && has(object.spec.hostnames) && object.spec.hostnames.exists(h, h.endsWith(variables.toolsSuffix))"
  - name: hadToolsHostname
    expression: "request.kind.kind in ['HTTPRoute', 'GRPCRoute'] && oldObject != null && has(oldObject.spec.hostnames) && oldObject.spec.hostnames.exists(h, h.endsWith(variables.toolsSuffix))"
  - name: uidLabelKey
    expression: "'assayd.dev/agent-uid'"
  - name: newHasUidLabel
    expression: "request.kind.kind in ['HTTPRoute', 'AgentgatewayPolicy'] && object != null && has(object.metadata.labels) && variables.uidLabelKey in object.metadata.labels"
  - name: oldHasUidLabel
    expression: "request.kind.kind in ['HTTPRoute', 'AgentgatewayPolicy'] && oldObject != null && has(oldObject.metadata.labels) && variables.uidLabelKey in oldObject.metadata.labels"
  - name: newUidLabel
    expression: "variables.newHasUidLabel ? object.metadata.labels[variables.uidLabelKey] : ''"
  - name: oldUidLabel
    expression: "variables.oldHasUidLabel ? oldObject.metadata.labels[variables.uidLabelKey] : ''"
  - name: uidLabelTouched
    expression: "variables.newHasUidLabel != variables.oldHasUidLabel || variables.newUidLabel != variables.oldUidLabel"
  - name: targetsManagedRoute
    expression: "request.kind.kind == 'AgentgatewayPolicy' && object != null && has(object.spec.targetRefs) && object.spec.targetRefs.exists(r, r.kind == 'HTTPRoute' && r.name.matches(variables.managedNamePattern))"
  - name: targetedManagedRoute
    expression: "request.kind.kind == 'AgentgatewayPolicy' && oldObject != null && has(oldObject.spec.targetRefs) && oldObject.spec.targetRefs.exists(r, r.kind == 'HTTPRoute' && r.name.matches(variables.managedNamePattern))"
  - name: managedLabelKeys
    expression: "['assayd.dev/agent-uid', 'assayd.dev/agent-namespace', 'assayd.dev/agent']"
  - name: selectorCouldMatchManaged
    expression: >-
      request.kind.kind == 'AgentgatewayPolicy' && object != null && has(object.spec.targetSelectors) && object.spec.targetSelectors.exists(s,
        s.kind == 'HTTPRoute' && (
          !has(s.matchLabels) || size(s.matchLabels) == 0 ||
          s.matchLabels.all(k, k in variables.managedLabelKeys)
        )
      )
  - name: selectorMatchedManaged
    expression: >-
      request.kind.kind == 'AgentgatewayPolicy' && oldObject != null && has(oldObject.spec.targetSelectors) && oldObject.spec.targetSelectors.exists(s,
        s.kind == 'HTTPRoute' && (
          !has(s.matchLabels) || size(s.matchLabels) == 0 ||
          s.matchLabels.all(k, k in variables.managedLabelKeys)
        )
      )
  - name: isManagedObject
    expression: "variables.isManagedName || variables.wasManagedName || variables.hasToolsHostname || variables.hadToolsHostname || variables.uidLabelTouched || variables.targetsManagedRoute || variables.targetedManagedRoute || variables.selectorCouldMatchManaged || variables.selectorMatchedManaged"
  - name: addedFinalizer
    expression: "has(object.metadata.finalizers) && object.metadata.finalizers.exists(f, oldObject == null || !has(oldObject.metadata.finalizers) || !(f in oldObject.metadata.finalizers))"
  - name: addedOwner
    expression: "has(object.metadata.ownerReferences) && object.metadata.ownerReferences.exists(o, oldObject == null || !has(oldObject.metadata.ownerReferences) || !oldObject.metadata.ownerReferences.exists(p, p.uid == o.uid && p.apiVersion == o.apiVersion && p.kind == o.kind && p.name == o.name))"
  - name: touched
    expression: "variables.deleting ? !(variables.released || variables.collected) : (oldObject == null || object.spec != oldObject.spec || (has(object.metadata.labels) ? object.metadata.labels : {}) != (has(oldObject.metadata.labels) ? oldObject.metadata.labels : {}) || (has(object.metadata.annotations) ? object.metadata.annotations : {}) != (has(oldObject.metadata.annotations) ? oldObject.metadata.annotations : {}) || variables.addedFinalizer || variables.addedOwner)"
validations:
  - expression: "!variables.touched || !variables.isManagedObject || variables.operator"
    message: "managed tool routes and policies are authored by the assayd operator only (design 07 A9, design 30)"
    reason: Forbidden
{{- end -}}

{{/*
Build the spec for assayd-tool-objects ValidatingAdmissionPolicyBinding.
*/}}
{{- define "assayd.toolObjectsBinding.spec" -}}
policyName: assayd-tool-objects
validationActions: ["Deny"]
{{- end -}}
