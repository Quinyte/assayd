#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Quickstart: brings up a full assayd install on a kind cluster, deploys an
# example agent, and demonstrates the eval gate.
#
# In under 10 minutes:
#   1. Creates a kind cluster (refuses if it exists)
#   2. Installs Gateway API and agentgateway
#   3. Builds and loads the operator image
#   4. Installs the chart with the quickstart values
#   5. Deploys the echo example and creates an API key
#   6. Shows a working curl and a held bad revision
#
# Usage:
#   ./hack/quickstart.sh           # run the quickstart
#   ./hack/quickstart.sh --delete  # delete the cluster
#   make quickstart                # same as the first
#   make quickstart-clean          # same as the second
#
# NEVER touches ~/.kube/config. All kubectl/helm/kind calls use an explicit
# kubeconfig file this script creates and owns.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/lib.sh
source "${SCRIPT_DIR}/lib.sh"

# Configuration with defaults.
CLUSTER="${CLUSTER:-assayd-quickstart}"
NAMESPACE="${NAMESPACE:-default}"
IMAGE_TAG="${IMAGE_TAG:-quickstart-$(date +%s)}"
IMAGE="assayd-operator:${IMAGE_TAG}"

# Pinned versions (can override lib.sh defaults).
GWAPI_VERSION="${GWAPI_VERSION:-v1.6.0}"
AGW_VERSION="${AGW_VERSION:-1.5.0}"
GATEWAY_NS="${GATEWAY_NS:-assayd-gateway}"

# The script's own private kubeconfig. NEVER the default ~/.kube/config.
KCFG="${TMPDIR:-/tmp}/assayd-quickstart-kubeconfig-${CLUSTER}.yaml"
export KUBECONFIG="${KCFG}"

# Track elapsed time.
START_TIME="${EPOCHSECONDS:-$(date +%s)}"

# Check for required tools.
check_tools() {
  local missing=()
  for tool in docker kind kubectl helm jq openssl; do
    if ! command -v "$tool" &>/dev/null; then
      missing+=("$tool")
    fi
  done
  if [[ ${#missing[@]} -gt 0 ]]; then
    echo "error: required tools not found: ${missing[*]}" >&2
    echo "       Install them and try again." >&2
    exit 1
  fi
}

# Print how to delete the cluster.
print_delete_instructions() {
  echo ""
  echo "To delete the cluster:"
  echo "  ./hack/quickstart.sh --delete"
  echo "  # or: make quickstart-clean"
  echo "  # or manually: kind delete cluster --name ${CLUSTER} --kubeconfig \"${KCFG}\" && rm -f \"${KCFG}\""
}

# Cleanup trap: on failure, print delete instructions.
cleanup_on_failure() {
  local exit_code=$?
  if [[ $exit_code -ne 0 ]]; then
    echo ""
    echo "==> quickstart FAILED (exit code ${exit_code})"
    print_delete_instructions
  fi
}
trap cleanup_on_failure EXIT

# Delete the cluster and exit.
delete_cluster() {
  echo "==> deleting kind cluster ${CLUSTER}"
  if kind get clusters 2>/dev/null | grep -qx "${CLUSTER}"; then
    kind delete cluster --name "${CLUSTER}" --kubeconfig "${KCFG}" 2>/dev/null || true
    rm -f "${KCFG}"
    echo "    cluster deleted, kubeconfig removed"
  else
    echo "    cluster ${CLUSTER} does not exist"
    rm -f "${KCFG}"
  fi
  exit 0
}

# Check if --delete was passed.
if [[ "${1:-}" == "--delete" ]]; then
  delete_cluster
fi

check_tools

# Refuse to run if the cluster already exists.
if kind get clusters 2>/dev/null | grep -qx "${CLUSTER}"; then
  echo "error: kind cluster '${CLUSTER}' already exists." >&2
  echo "       Delete it first: ./hack/quickstart.sh --delete" >&2
  exit 1
fi

echo "==> assayd quickstart"
echo "    cluster: ${CLUSTER}"
echo "    kubeconfig: ${KCFG} (private, never ~/.kube/config)"
echo ""

# Create the kind cluster.
echo "==> creating kind cluster ${CLUSTER}"
kind create cluster --name "${CLUSTER}" --kubeconfig "${KCFG}" --wait 5m

# Pre-load agentgateway images to speed up install.
preload_agw_images kind "${CLUSTER}"

# Install Gateway API and agentgateway.
install_gwapi_and_agw

# Build the operator image.
build_operator_image "${IMAGE}"

# Load the operator image into kind.
kind_load_operator "${IMAGE}" "${CLUSTER}"

# Apply the CRDs (server-side apply to handle upgrades).
apply_crds

# Create the Gateway namespace and Gateway object.
# The chart with gateway.managed=true will do this, but we need to wait for
# the Gateway to be ready before helm --wait completes.
echo "==> installing the chart with quickstart values"

# kind's admin is kubernetes-admin in group kubeadm:cluster-admins, not
# system:masters. The chart's assayd-api-keys admission policy denies writes
# to the key ConfigMap unless we list the writer. Setting this in the helm
# install command rather than values-quickstart.yaml because:
# 1. It's specific to kind (other distros may have different admin groups)
# 2. The quickstart values file is meant to be reusable across distros
# 3. We're explicitly documenting the kind behavior here in the script
helm upgrade --install assayd charts/assayd \
  -f charts/assayd/values-quickstart.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --set "admission.apiKeyWriters.groups={kubeadm:cluster-admins}" \
  --wait --timeout 5m

# Wait for the Gateway to be programmed and its data plane up.
wait_gateway_ready assayd "${GATEWAY_NS}"

echo ""
echo "==> deploying the echo example"
# Apply the EvalSuite first (must exist before the Agent).
kubectl -n "${NAMESPACE}" apply -f examples/echo-suite.yaml

# Apply the Agent.
kubectl -n "${NAMESPACE}" apply -f examples/echo-agent.yaml

# Wait for the Agent to be gated (GatesPassed condition appears).
echo "    waiting for the eval to run (~30s)..."
kubectl -n "${NAMESPACE}" wait agent echo \
  --for=jsonpath='{.status.conditions[?(@.type=="GatesPassed")].status}'=True \
  --timeout=120s

echo "    agent passed its eval"

# Create an API key. We use the examples/api-key.sh script but we need to
# provide the context from our kubeconfig.
CONTEXT=$(kubectl config current-context)

echo ""
echo "==> creating an API key"
# Run the api-key script and capture the key.
API_KEY_OUTPUT=$(examples/api-key.sh --context "${CONTEXT}" --namespace "${NAMESPACE}" --agent echo)
echo "${API_KEY_OUTPUT}"

# Extract the API key from the output.
API_KEY=$(echo "${API_KEY_OUTPUT}" | grep -A1 "API Key" | tail -1 | tr -d ' ')

# Wait for the Agent to become Ready.
echo ""
echo "==> waiting for the agent to become Ready"
kubectl -n "${NAMESPACE}" wait agent echo --for=condition=Ready --timeout=120s

# Get the hostname from the HTTPRoute.
RUN_NAMESPACE="assayd-run-${NAMESPACE}"
HOST=$(kubectl -n "${RUN_NAMESPACE}" get httproute echo-serving \
  -o jsonpath='{.spec.hostnames[0]}')

# Port-forward the gateway in the background.
echo ""
echo "==> port-forwarding the gateway"
kubectl -n "${GATEWAY_NS}" port-forward svc/assayd 8080:8080 &
PF_PID=$!
# Give port-forward a moment to establish.
sleep 2

# Test the agent through the gateway.
echo ""
echo "==> testing the agent through the gateway"
RESPONSE=$(curl -s -X POST 'http://localhost:8080/message:send' \
  -H 'Content-Type: application/json' \
  -H "Host: ${HOST}" \
  -H 'A2A-Version: 1.0' \
  -H "Authorization: Bearer ${API_KEY}" \
  -d '{"message":{"messageId":"1","role":"ROLE_USER","parts":[{"text":"hello"}]}}')

# Check if the response contains the expected output.
if echo "${RESPONSE}" | grep -q "echo: hello"; then
  echo "    SUCCESS: got 'echo: hello' response"
else
  echo "    ERROR: unexpected response:"
  echo "${RESPONSE}" | jq . 2>/dev/null || echo "${RESPONSE}"
  kill $PF_PID 2>/dev/null || true
  exit 1
fi

echo ""
echo "==> applying a bad revision to show the eval gate"
kubectl -n "${NAMESPACE}" apply -f examples/bad-revision.yaml

echo "    waiting for the bad revision to fail its eval (~30s)..."
kubectl -n "${NAMESPACE}" wait agent echo \
  --for=jsonpath='{.status.conditions[?(@.type=="GatesPassed")].reason}'=EvalFailed \
  --timeout=120s

# Check the phase is Held.
PHASE=$(kubectl -n "${NAMESPACE}" get agent echo -o jsonpath='{.status.phase}')
GATES_STATUS=$(kubectl -n "${NAMESPACE}" get agent echo \
  -o jsonpath='{.status.conditions[?(@.type=="GatesPassed")].status}/{.status.conditions[?(@.type=="GatesPassed")].reason}')

echo "    Agent phase: ${PHASE}"
echo "    GatesPassed: ${GATES_STATUS}"

if [[ "${PHASE}" != "Held" ]]; then
  echo "    ERROR: expected phase Held, got ${PHASE}"
  kill $PF_PID 2>/dev/null || true
  exit 1
fi

# Verify the old revision still serves.
echo ""
echo "==> verifying the old revision still serves through the gateway"
RESPONSE2=$(curl -s -X POST 'http://localhost:8080/message:send' \
  -H 'Content-Type: application/json' \
  -H "Host: ${HOST}" \
  -H 'A2A-Version: 1.0' \
  -H "Authorization: Bearer ${API_KEY}" \
  -d '{"message":{"messageId":"2","role":"ROLE_USER","parts":[{"text":"hello"}]}}')

if echo "${RESPONSE2}" | grep -q "echo: hello"; then
  echo "    SUCCESS: old revision still answers 'echo: hello'"
else
  echo "    ERROR: unexpected response from the old revision:"
  echo "${RESPONSE2}" | jq . 2>/dev/null || echo "${RESPONSE2}"
  kill $PF_PID 2>/dev/null || true
  exit 1
fi

# Stop the port-forward.
kill $PF_PID 2>/dev/null || true

# Calculate elapsed time.
END_TIME="${EPOCHSECONDS:-$(date +%s)}"
ELAPSED=$((END_TIME - START_TIME))
MINUTES=$((ELAPSED / 60))
SECONDS=$((ELAPSED % 60))

# Print summary.
echo ""
echo "============================================================"
echo "QUICKSTART COMPLETE in ${MINUTES}m${SECONDS}s"
echo "============================================================"
echo ""
echo "The echo agent is running and answers through the gateway."
echo "A bad revision was applied and held by its failing eval."
echo ""
echo "To re-run the curl yourself, start port-forwarding in another terminal:"
echo "  export KUBECONFIG=\"${KCFG}\""
echo "  kubectl -n ${GATEWAY_NS} port-forward svc/assayd 8080:8080"
echo ""
echo "Then:"
echo "  curl -X POST 'http://localhost:8080/message:send' \\"
echo "    -H 'Content-Type: application/json' \\"
echo "    -H 'Host: ${HOST}' \\"
echo "    -H 'A2A-Version: 1.0' \\"
echo "    -H 'Authorization: Bearer ${API_KEY}' \\"
echo "    -d '{\"message\":{\"messageId\":\"3\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"hello\"}]}}'"
echo ""
echo "To explore the cluster:"
echo "  export KUBECONFIG=\"${KCFG}\""
echo "  kubectl get agents"
echo "  kubectl describe agent echo"
echo ""
print_delete_instructions
echo ""

# Reset trap so we don't print failure instructions on success.
trap - EXIT
