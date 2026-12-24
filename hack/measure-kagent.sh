#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# TEMPORARY, with .github/workflows/measure-kagent.yml. Runs the fenced blocks
# of docs/guides/kagent.md as they are written, so the result is about the
# guide and not about a copy of it.
set -uo pipefail
work="$(mktemp -d)"; umask 077
export KUBECONFIG="$work/kubeconfig" lab_cluster="kagent-lab-$RANDOM"
export CONTEXT="kind-$lab_cluster"
say() { printf '\n=== %s\n' "$*"; }
diag() {
  say "diagnostics"
  kubectl get pods -A -o wide
  kubectl -n kagent get agents.api.kagent.dev,modelconfigs.api.kagent.dev -o yaml | tail -150
  kubectl get events -A --sort-by=.lastTimestamp | tail -60
  kubectl -n kagent logs deploy/kagent-controller --tail=80
}
die() { printf 'FAILED: %s\n' "$*" >&2; diag; exit 1; }
trap 'kill $(jobs -p) 2>/dev/null; kind delete cluster --name "$lab_cluster" --kubeconfig "$KUBECONFIG"' EXIT

# One guide block, chosen by a string only it contains.
block() {
  python3 - "$1" <<'PY'
import re, sys, textwrap
doc = open('docs/guides/kagent.md').read()
hits = [textwrap.dedent(m.group(2)) for m in re.finditer(r'(?ms)^( *)```(?:bash|yaml)\n(.*?)^ *```', doc) if sys.argv[1] in m.group(2)]
if len(hits) != 1:
    sys.exit(f'{len(hits)} guide blocks contain {sys.argv[1]!r}')
print(hits[0])
PY
}

say "cluster"
{ echo 'kind: Cluster'; echo 'apiVersion: kind.x-k8s.io/v1alpha4'
  if [ "$KIND_CONFIG" = gates ]; then cat <<'Y'
featureGates:
  ClusterTrustBundle: true
  ClusterTrustBundleProjection: true
  PodCertificateRequest: true
runtimeConfig:
  "api/alpha": "false"
  "certificates.k8s.io/v1beta1": "true"
Y
  fi; } > "$work/kind.yaml"
cat "$work/kind.yaml"
kind create cluster --name "$lab_cluster" --kubeconfig "$KUBECONFIG" --image "$NODE_IMAGE" --config "$work/kind.yaml" --wait 180s || die "kind"
kubectl version; helm version --short; kagent version
kubectl api-versions | grep certificates

say "kagent install, from the guide"
block 'kagent install' | sed '/^export KUBECONFIG=/d; /^lab_cluster=/d' > "$work/install.sh"; cat "$work/install.sh"
( . "$work/install.sh" ) || die "kagent install"
kubectl -n kagent get pods; kubectl -n ate-system get pods
helm list -A

say "Gateway API and agentgateway"
export GATEWAY_NS=assayd-gateway
( set -euo pipefail; . hack/lib.sh; install_gwapi_and_agw; echo "$GWAPI_VERSION $AGW_VERSION" ) || die "gateway install"

say "assayd, install guide Path B"
docker build -q -t example.invalid/assayd-operator:lab -f Dockerfile . || die "operator image"
kind load docker-image example.invalid/assayd-operator:lab --name "$lab_cluster" || die "load"
kubectl apply --server-side --force-conflicts -f charts/assayd/crds/ || die "crds"
helm install assayd charts/assayd -n default -f charts/assayd/values-quickstart.yaml \
  --set operator.image.repository=example.invalid/assayd-operator --set operator.image.tag=lab \
  --set 'admission.apiKeyWriters.groups={system:masters,kubeadm:cluster-admins}' \
  --set 'admission.toolRouteWriters.users={kagent-route-author}' --timeout 5m || die "chart"
kubectl -n assayd-system wait pod -l app.kubernetes.io/component=agent-operator --for=condition=Ready --timeout=180s || die "operator"
( set -euo pipefail; . hack/lib.sh; wait_gateway_ready assayd ) || die "gateway"

say "model and agent fixture, from the guide"
block 'docs/guides/fixtures/kagent-model.yaml' > "$work/fixture.sh"
( set -e; . "$work/fixture.sh" ) || die "fixture"

say "route and policy, from the guide"
block 'kind: ReferenceGrant' | kubectl apply -f - || die "grant"
block 'create role kagent-route-author' > "$work/role.sh"; ( set -e; . "$work/role.sh" ) || die "role"
block 'valid_key=$(openssl' > "$work/keys.sh"; . "$work/keys.sh" || die "keys"
repo=$PWD
block 'name: kagent-test-agent
  namespace: assayd-gateway' > "$work/tool-route.yaml"
block 'kind: AgentgatewayPolicy' > "$work/gateway-policy.yaml"
kubectl apply -f "$work/gateway-policy.yaml" || die "policy"
block 'create -f tool-route.yaml' > "$work/route.sh"; ( set -e; cd "$work"; . ./route.sh ) || die "route"

say "direct task against kagent"
kubectl -n kagent port-forward --address 127.0.0.1 svc/kagent-controller 18083:8083 >/dev/null & 
kubectl -n assayd-gateway port-forward --address 127.0.0.1 svc/assayd 19081:8081 >/dev/null &
sleep 5
direct() {
  local id; id=$(uuidgen | tr '[:upper:]' '[:lower:]')
  jq -n --arg id "$id" '{jsonrpc:"2.0",id:$id,method:"SendMessage",params:{message:{messageId:$id,role:"ROLE_USER",parts:[{text:"Return the fixture marker."}]}}}' |
    curl -q -sS --max-time 120 "$@" -H 'X-User-Id: interop-lab' -H 'Content-Type: application/json' \
      --data-binary @- -w '\nHTTP %{http_code}\n' http://127.0.0.1:18083/agents/kagent/test-agent
}
direct -H 'A2A-Version: 1.0' | tee "$work/direct"
grep -q assayd-kagent-interop-ok "$work/direct" && grep -q TASK_STATE_COMPLETED "$work/direct" || die "direct task"
say "the same request with no A2A-Version header"; direct

# The guide says to rerun while status converges. Every attempt is printed.
until_ok() {
  local n
  for n in $(seq 1 12); do
    echo "-- attempt $n"
    . "$1" && return 0
    sleep 5
  done
  return 1
}
block "expect 'allowed group' 200" > "$work/full.sh"
block "patch agentgatewaypolicy kagent-auth" > "$work/patch.sh"
block "expect 'wrong group without authorization'" > "$work/authn.sh"
block "delete agentgatewaypolicy kagent-auth" > "$work/delete.sh"

say "authentication and authorization"; until_ok "$work/full.sh" || die "full policy rows"
say "the card through the exact route"
printf 'header = "Authorization: Bearer %s"\n' "$valid_key" | curl -q --config - -sS -o /dev/null -w 'card: HTTP %{http_code}\n' \
  -H 'Host: meas-kagent.tools.internal' http://127.0.0.1:19081/agents/kagent/test-agent/.well-known/agent-card.json
say "authentication only"; . "$work/patch.sh" || die "patch"; until_ok "$work/authn.sh" || die "authentication-only rows"
say "no policy"; . "$work/delete.sh" || { sleep 10; expect 'no key without the policy' 200 || die "no-policy row"; }

say "versions"
date -u +%FT%TZ
kubectl version -o json | jq -r .serverVersion.gitVersion
kubectl get crd httproutes.gateway.networking.k8s.io -o json | jq -r '.metadata.annotations["gateway.networking.k8s.io/bundle-version"]'
kubectl get pods -A -o json | jq -r '.items[]|.spec.containers[].image' | sort -u
echo "MEASURED: all six rows"
