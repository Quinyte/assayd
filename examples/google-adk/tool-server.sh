#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Starts this example's tool server on the quickstart cluster and approves it,
# which is an administrator's part: the gateway sends agents' tool calls only to
# approved tool servers.
#
#   1. Builds test/mcpserver and pushes the image to the local registry
#   2. Applies tool-server.yaml with that image in place of TOOL_IMAGE
#   3. Applies tool-backend.yaml with the label that approves it
#
# Usage: ./examples/google-adk/tool-server.sh
#
# It works only with the cluster `make quickstart` creates, through that
# cluster's private kubeconfig. It NEVER touches ~/.kube/config. Running it
# again is safe.
set -euo pipefail

CLUSTER="${CLUSTER:-assayd-quickstart}"
STATE_DIR="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}"
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

fail() {
  echo "error: $1" >&2
  shift
  local hint
  for hint in "$@"; do
    echo "       ${hint}" >&2
  done
  exit 1
}

if [[ $# -gt 0 ]]; then
  echo "Usage: $0" >&2
  exit 2
fi
for tool in docker kubectl jq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required but was not found."
done
if [[ -L "${STATE_DIR}" || ! -f "${STATE_DIR}/kubeconfig" || ! -f "${STATE_DIR}/registry-address" ]]; then
  fail "no finished quickstart found for cluster '${CLUSTER}' (looked in ${STATE_DIR})." \
    "Run it first: make quickstart"
fi
KUBECONFIG="${STATE_DIR}/kubeconfig"
export KUBECONFIG
k() { kubectl --context "kind-${CLUSTER}" "$@"; }
IMAGE="$(cat "${STATE_DIR}/registry-address")/assayd-mcpserver"

k --request-timeout=10s get --raw /readyz >/dev/null || fail "the quickstart cluster does not answer." \
  "If you just started Docker, wait a minute and try again." \
  "Otherwise make a new cluster: make quickstart-clean, then make quickstart"

echo "==> building the tool server (test/mcpserver)"
if ! LOG="$(BUILDX_NO_DEFAULT_ATTESTATIONS=1 docker build -t "${IMAGE}:dev" -f test/mcpserver/Dockerfile . 2>&1 &&
  docker push "${IMAGE}:dev" 2>&1)"; then
  echo "${LOG}" >&2
  fail "the tool server's image did not build, or did not reach the local registry."
fi
DIGEST="$(docker image inspect -f '{{range .RepoDigests}}{{println .}}{{end}}' "${IMAGE}:dev" | grep "^${IMAGE}@" | head -1)" ||
  fail "Docker gave no digest for ${IMAGE}:dev."

echo "==> starting it"
sed "s|TOOL_IMAGE$|${DIGEST}|" "examples/google-adk/tool-server.yaml" | k apply -f -
k -n assayd-gateway rollout status deployment/mcpserver --timeout=120s

echo "==> approving it"
# The token is the operator's sign that the rule reserving Backends to the listed
# administrators is in force. It changes if that stops, and then this must run
# again.
TOKEN="$(k -n assayd-system get configmap assayd-tool-attestation -o json |
  jq -er '.data | select(has("lossPending") | not) | .token')" ||
  fail "assayd has no approval token to give right now." "Wait a minute and run this again."
BACKEND="$(k create --dry-run=client -o json -f examples/google-adk/tool-backend.yaml |
  jq --arg token "${TOKEN}" '.metadata.labels["assayd.dev/tool-backend"] = $token')"
k apply -f - <<<"${BACKEND}" ||
  fail "the cluster did not accept the approval." \
    "A cluster made before this script existed does not: make quickstart-clean, then make quickstart"
echo "The tool server is running, and agents can be given its tools."
