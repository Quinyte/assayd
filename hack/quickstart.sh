#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Quickstart: brings up a full assayd install on a kind cluster, deploys an
# example agent, and demonstrates the eval gate.
#
# Target: under 10 minutes (measured 1m23s–2m on various machines).
#   1. Creates a kind cluster (refuses if it exists), and a local image
#      registry it can pull from, for examples/try.sh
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
# kubeconfig file this script creates and owns in an isolated state directory.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/lib.sh
source "${SCRIPT_DIR}/lib.sh"

# Configuration with defaults.
CLUSTER="${CLUSTER:-assayd-quickstart}"

# NAMESPACE, IMAGE_TAG and GATEWAY_NS are internal constants, not overrides.
# Earlier versions exposed these as environment overrides, but they were only
# half-wired: the values changed where the script waits, not where Helm installs
# (values-quickstart.yaml has fixed values), and custom IMAGE_TAG values could
# fall outside the cleanup's prefix check. Making them fixed keeps install and
# cleanup consistent.
NAMESPACE="default"
IMAGE_TAG="quickstart-$(date +%s)-$$"
IMAGE="assayd-operator:${IMAGE_TAG}"

# The local registry: a container of this name on kind's Docker network, which
# the cluster's nodes pull `localhost:<port>/...` images from. An Agent's image
# is pinned by digest and pulled at every Pod start, so `kind load` is not
# enough for an agent you built yourself.
REGISTRY_NAME="${CLUSTER}-registry"
REGISTRY_IMAGE="docker.io/library/registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"

# GWAPI_VERSION and AGW_VERSION are pinned in lib.sh.
GATEWAY_NS="assayd-gateway"

# The script's own private state directory. NEVER the default ~/.kube/config.
# Created atomically with mktemp -d to prevent symlink attacks. The kubeconfig
# lives inside it, isolated from any pre-existing path.
STATE_DIR=""
KCFG=""
PF_PID=""

# Track elapsed time.
START_TIME="${EPOCHSECONDS:-$(date +%s)}"

# Check for required tools.
check_tools() {
  local missing=()
  for tool in docker kind kubectl helm jq openssl curl; do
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

# Stop before anything is created when Docker is installed but its daemon does
# not answer (#347). check_tools only proves the client is on PATH. Without
# this the run got as far as the state directory, failed in `kind create
# cluster`, and left that directory behind, so the next run refused to start
# until it was removed by hand.
#
# `docker info` is the same probe the --delete path uses. It fails for any
# reason the daemon cannot be reached (stopped, wrong context, no permission on
# the socket), so docker's own message is printed and not replaced by a guess.
check_docker_running() {
  local err
  if err="$(docker info 2>&1 >/dev/null)"; then
    return 0
  fi
  echo "error: Docker is installed but not running, or cannot be reached." >&2
  if [[ -n "${err}" ]]; then
    echo "       docker info said: ${err}" >&2
  fi
  echo "       Start Docker and try again. Nothing was created." >&2
  # Nothing exists to delete, so the failure trap's delete instructions would
  # send the reader to clean up a cluster that was never made.
  trap - EXIT
  exit 1
}

# Print how to delete the cluster.
print_delete_instructions() {
  echo ""
  echo "To delete the cluster and cleanup:"
  echo "  ./hack/quickstart.sh --delete"
  echo "  # or: make quickstart-clean"
  if [[ -n "${KCFG}" ]]; then
    echo "  # or manually:"
    echo "  #   kind delete cluster --name ${CLUSTER} --kubeconfig \"${KCFG}\""
    echo "  #   docker rm -f -v ${REGISTRY_NAME}"
    echo "  #   docker rmi ${IMAGE} 2>/dev/null || true"
    echo "  #   rm -rf \"${STATE_DIR}\""
  fi
}

# Temp files to clean up on exit. These are curl response files and the auth
# header file. We preserve the kubeconfig and owner records that --delete needs.
CLEANUP_FILES=()

# Cleanup: stop port-forward, remove temp files, optionally print delete instructions.
# Called on EXIT, INT, TERM. Preserves the original exit code.
cleanup() {
  local exit_code=$?

  # Stop port-forward if running.
  if [[ -n "${PF_PID}" ]]; then
    kill "${PF_PID}" 2>/dev/null || true
    wait "${PF_PID}" 2>/dev/null || true
    PF_PID=""
  fi

  # Clean up temp files (response files, auth header). These are not needed
  # for --delete and should not leak credentials or partial responses.
  if [[ ${#CLEANUP_FILES[@]} -gt 0 ]]; then
    for f in "${CLEANUP_FILES[@]}"; do
      rm -f "$f" 2>/dev/null || true
    done
  fi

  # On failure, print instructions. Do NOT delete anything automatically on
  # failure — the user may want to inspect the state.
  if [[ $exit_code -ne 0 ]]; then
    echo ""
    echo "==> quickstart FAILED (exit code ${exit_code})"
    print_delete_instructions
  fi

  exit "$exit_code"
}

# Arm traps for EXIT, INT, TERM. INT and TERM exit with their conventional
# codes so the EXIT trap fires.
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# kind_nodes prints the sorted container IDs of a kind cluster's nodes.
kind_nodes() {
  docker ps -a --no-trunc --filter "label=io.x-k8s.kind.cluster=$1" --format '{{.ID}}' | sort
}

# start_registry runs the local registry, tells every node where it is, and
# sets REGISTRY_ADDRESS.
# Requires: STATE_DIR with the cluster's owner record, and kind's Docker
# network, so it runs after `kind create cluster`.
#
# The port is one of a fixed ten and not one Docker picks: Docker picks a new
# one each time the container starts, and the images the cluster runs are named
# by the port. 5000 is not among them because macOS listens there.
start_registry() {
  local port id node err=""
  echo "==> starting a local image registry (${REGISTRY_NAME})"
  for port in 5001 5002 5003 5004 5005 5006 5007 5008 5009 5010; do
    # Create, record, then start: --delete removes only what is recorded.
    id="$(docker create --name "${REGISTRY_NAME}" --network kind --restart=unless-stopped \
      -p "127.0.0.1:${port}:5000" "${REGISTRY_IMAGE}")"
    printf '%s\n' "${id}" > "${STATE_DIR}/registry"
    if err="$(docker start "${id}" 2>&1 >/dev/null)"; then
      while read -r node; do
        docker exec -i "${node}" sh -c 'mkdir -p "$1" && cat > "$1/hosts.toml"' \
          sh "/etc/containerd/certs.d/localhost:${port}" <<EOF
[host."http://${REGISTRY_NAME}:5000"]
EOF
      done < "${STATE_DIR}/owner"
      REGISTRY_ADDRESS="localhost:${port}"
      echo "    images pushed to localhost:${port} can run in the cluster"
      return 0
    fi
    # Most likely the port is taken; the next one may not be.
    docker rm -f -v "${id}" >/dev/null
    rm -f "${STATE_DIR}/registry"
  done
  echo "ERROR: could not start the local registry on any port from 5001 to 5010. Docker said:" >&2
  echo "       ${err}" >&2
  return 1
}

# Delete the cluster, registry, image, and state directory -- only for a cluster this
# script created, as recorded in its (non-symlinked) state directory.
delete_cluster() {
  local state_dir="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}"
  if [[ -L "${state_dir}" ]]; then
    echo "error: ${state_dir} is a symlink; refusing to use it" >&2
    exit 1
  fi
  local recorded current
  if [[ -d "${state_dir}" && -f "${state_dir}/owner" && ! -L "${state_dir}/owner" ]]; then
    recorded="$(cat "${state_dir}/owner")"
  fi
  if ! current="$(kind_nodes "${CLUSTER}")"; then
    echo "error: could not list docker containers; nothing deleted" >&2
    exit 1
  fi
  # A run that never finished creating its cluster recorded no nodes; then only
  # the state dir and image are ours, and a same-named cluster is left alone.
  # After a partial delete, the surviving nodes are a SUBSET of recorded IDs:
  # accept if every current ID is in recorded (refuse any unrecorded ID), and
  # delete only the intersection (observed recorded IDs).
  if [[ ! -d "${state_dir}" ]]; then
    echo "error: no quickstart record for cluster '${CLUSTER}' in ${state_dir}." >&2
    echo "       This script deletes only clusters it created. If you are sure, delete it yourself:" >&2
    echo "         kind delete cluster --name ${CLUSTER} --kubeconfig \"\$(mktemp)\"" >&2
    exit 1
  fi
  # Check that every current ID is in recorded (no unrecorded IDs).
  local id unrecorded=""
  while read -r id; do
    [[ -n "${id}" ]] || continue
    if ! grep -qxF "${id}" <<<"${recorded:-}"; then
      unrecorded+="  ${id:0:12}\n"
    fi
  done <<<"${current}"
  if [[ -n "${unrecorded}" ]]; then
    echo "error: found unrecorded node container(s) for cluster '${CLUSTER}':" >&2
    printf "%b" "${unrecorded}" >&2
    echo "       These were not created by this quickstart. If you are sure, delete them yourself." >&2
    exit 1
  fi

  local del_error=0 images
  echo "==> deleting kind cluster ${CLUSTER}"
  if [[ -z "${current}" ]]; then
    # No nodes in the snapshot: there is nothing of ours to delete, and a
    # same-named cluster created after the snapshot is not ours, so kind is
    # not asked to delete anything by name.
    echo "    cluster ${CLUSTER} does not exist"
  else
    # Delete exactly the OBSERVED nodes that are in the recorded set (the
    # intersection): after a partial delete, only surviving recorded nodes are
    # deleted. With its own kubeconfig file, quickstart leaves nothing else of
    # kind's to clean.
    while read -r id; do
      [[ -n "${id}" ]] || continue
      # Only delete if it's in the current set (observed and recorded).
      if ! grep -qxF "${id}" <<<"${current}"; then
        continue
      fi
      if docker rm -f -v "${id}" >/dev/null; then
        echo "    removed node container ${id:0:12}"
      else
        echo "ERROR: failed to remove node container ${id:0:12}" >&2
        del_error=1
      fi
    done <<<"${recorded}"
  fi

  # Remove the local registry, by the ID the run recorded. A container of the
  # same name with another ID is not ours.
  local registry_id="" registry_found
  if [[ -f "${state_dir}/registry" && ! -L "${state_dir}/registry" ]]; then
    registry_id="$(head -1 "${state_dir}/registry")"
  fi
  if [[ -n "${registry_id}" ]]; then
    echo "==> deleting the local registry"
    if ! registry_found="$(docker ps -a --no-trunc --filter "id=${registry_id}" --format '{{.ID}}')"; then
      echo "ERROR: could not list docker containers; registry ${registry_id:0:12} not removed" >&2
      del_error=1
    elif [[ -z "${registry_found}" ]]; then
      echo "    registry ${registry_id:0:12} does not exist"
    elif docker rm -f -v "${registry_id}" >/dev/null; then
      echo "    removed registry container ${registry_id:0:12}"
    else
      echo "ERROR: failed to remove registry container ${registry_id:0:12}" >&2
      del_error=1
    fi
  fi

  # Remove the operator image the run built, as recorded in its state dir.
  local run_image=""
  if [[ -f "${state_dir}/image" && ! -L "${state_dir}/image" ]]; then
    run_image="$(head -1 "${state_dir}/image")"
  fi
  if [[ "${run_image}" == assayd-operator:quickstart-* ]]; then
    echo "==> removing operator image ${run_image}"
    if ! docker info >/dev/null 2>&1; then
      echo "ERROR: docker is not reachable; image ${run_image} not removed" >&2
      del_error=1
    elif ! images="$(docker images --format '{{.Repository}}:{{.Tag}}')"; then
      echo "ERROR: could not list docker images; ${run_image} not checked" >&2
      del_error=1
    elif ! grep -qxF "${run_image}" <<<"${images}"; then
      echo "    image not present"
    elif docker rmi "${run_image}" >/dev/null; then
      echo "    image removed"
    else
      echo "ERROR: failed to remove image ${run_image}" >&2
      del_error=1
    fi
  else
    echo "==> no recorded operator image for ${CLUSTER}; leaving images alone"
  fi

  if [[ $del_error -ne 0 ]]; then
    echo "" >&2
    echo "ERROR: cleanup incomplete. State kept in ${state_dir}; re-run --delete once fixed." >&2
    exit 1
  fi
  rm -rf "${state_dir}"
  echo "==> removed state directory ${state_dir}"

  # Disable the EXIT trap so we don't print failure instructions.
  trap - EXIT
  exit 0
}

# Parse arguments. Exactly 0 args provisions, exactly 1 arg must be
# --delete/-h/--help, anything else (including an empty string) is usage + exit 2.
usage_quickstart() {
  cat <<EOF
Usage: $0 [--delete | -h | --help]

  (no args)   Run the quickstart: create a kind cluster, install assayd,
              deploy the echo example, demonstrate the eval gate.
  --delete    Delete the cluster this script created (by ID, from its state
              directory).
  -h, --help  Show this help.

Environment:
  CLUSTER     Kind cluster name (default: assayd-quickstart).
EOF
}

if [[ $# -eq 0 ]]; then
  # No arguments: proceed with provisioning.
  :
elif [[ $# -eq 1 ]]; then
  case "$1" in
    --delete)
      delete_cluster
      ;;
    -h|--help)
      usage_quickstart
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage_quickstart >&2
      exit 2
      ;;
  esac
else
  echo "error: too many arguments: $*" >&2
  usage_quickstart >&2
  exit 2
fi

check_tools
check_docker_running

# Refuse to run if the cluster already exists.
if kind get clusters 2>/dev/null | grep -qx "${CLUSTER}"; then
  echo "error: kind cluster '${CLUSTER}' already exists." >&2
  echo "       Delete it first: ./hack/quickstart.sh --delete" >&2
  exit 1
fi

# Refuse before anything is created if the registry's name is taken, for example
# by a run whose state directory was removed by hand.
if docker container inspect "${REGISTRY_NAME}" >/dev/null 2>&1; then
  echo "error: a Docker container named '${REGISTRY_NAME}' already exists." >&2
  echo "       If an earlier quickstart left it, remove it first: docker rm -f -v ${REGISTRY_NAME}" >&2
  exit 1
fi

# Create the state directory atomically. This prevents symlink attacks where a
# pre-existing symlink at the kubeconfig path could redirect writes to an
# attacker-controlled location.
STATE_DIR="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}"
if [[ -e "${STATE_DIR}" || -L "${STATE_DIR}" ]]; then
  echo "error: state directory already exists or is a symlink: ${STATE_DIR}" >&2
  echo "       Remove it first: rm -rf \"${STATE_DIR}\"" >&2
  exit 1
fi
# mkdir without -p fails if the path exists (a symlink included), so the
# check above and this create cannot be raced into following a link.
mkdir -m 700 "${STATE_DIR}"
KCFG="${STATE_DIR}/kubeconfig"
# Record this run's image so --delete removes the image this run built, not
# one named for the moment --delete runs.
printf '%s\n' "${IMAGE}" > "${STATE_DIR}/image"
export KUBECONFIG="${KCFG}"

# send_a2a_request: sends an A2A message through the gateway with security best
# practices (API key via header file, temp files in STATE_DIR, hard timeout).
# Arguments: $1=message_id, $2=message_text
# Requires: LOCAL_PORT, HOST, STATE_DIR, API_KEY_FILE set.
# Returns: 0 on HTTP 200 with TASK_STATE_COMPLETED and expected text; non-zero otherwise.
# Sets: RESPONSE (body), HTTP_CODE, TASK_STATE, ARTIFACT_TEXT.
send_a2a_request() {
  local msg_id="$1" msg_text="$2"
  local resp_file="${STATE_DIR}/response-${msg_id}.json"

  # Register for cleanup on any exit (timeout, signal, error).
  CLEANUP_FILES+=("${resp_file}")

  # Build the request body.
  local body
  body="$(printf '{"message":{"messageId":"%s","role":"ROLE_USER","parts":[{"text":"%s"}]}}' "${msg_id}" "${msg_text}")"

  # Send the request with a hard timeout. The API key is read from a header file
  # (mode 600 in STATE_DIR) rather than passed on the command line.
  HTTP_CODE=$(curl -s -w '%{http_code}' -o "${resp_file}" --max-time 30 \
    -X POST "http://localhost:${LOCAL_PORT}/message:send" \
    -H 'Content-Type: application/json' \
    -H "Host: ${HOST}" \
    -H 'A2A-Version: 1.0' \
    -H @"${API_KEY_FILE}" \
    -d "${body}")
  RESPONSE=$(cat "${resp_file}")
  rm -f "${resp_file}"

  # Parse the response.
  TASK_STATE=$(echo "${RESPONSE}" | jq -r '.task.status.state // empty' 2>/dev/null || true)
  ARTIFACT_TEXT=$(echo "${RESPONSE}" | jq -r '.task.artifacts[0].parts[0].text // empty' 2>/dev/null || true)
}

echo "==> assayd quickstart"
echo "    cluster: ${CLUSTER}"
echo "    state dir: ${STATE_DIR}"
echo "    kubeconfig: ${KCFG} (private, never ~/.kube/config)"
echo ""

# Create the kind cluster.
echo "==> creating kind cluster ${CLUSTER}"
# The patch has containerd read start_registry's hosts.toml. Before 2.2, which
# is in kind's node image for Kubernetes 1.35, it reads none by default.
kind create cluster --name "${CLUSTER}" --kubeconfig "${KCFG}" --wait 5m --config - <<'EOF'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
EOF
# The ownership record --delete requires: the node containers this run
# created, written only after the create succeeded, so a same-named cluster
# someone else created first is never recorded as ours.
kind_nodes "${CLUSTER}" > "${STATE_DIR}/owner" || { echo "ERROR: could not record the cluster's nodes" >&2; exit 1; }
[[ -s "${STATE_DIR}/owner" ]] || { echo "ERROR: kind created no node containers for ${CLUSTER}" >&2; exit 1; }

start_registry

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
#
# backendWriters names the same administrator by user name, so that
# examples/google-adk/tool-server.sh can approve a tool server. docs/install.md
# asks for one user there, and never a kubeadm: group.
helm upgrade --install assayd charts/assayd \
  -f charts/assayd/values-quickstart.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --set "admission.apiKeyWriters.groups={kubeadm:cluster-admins}" \
  --set "admission.backendWriters.users={kubernetes-admin}" \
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
# The helper's own curl example assumes a port-forward this script has not
# started yet, so print only the key; the verified commands come at the end.
API_KEY_OUTPUT=$(examples/api-key.sh --context "${CONTEXT}" --namespace "${NAMESPACE}" --agent echo)

# Extract the API key from the output.
API_KEY=$(echo "${API_KEY_OUTPUT}" | grep -A1 "API Key" | tail -1 | tr -d ' ')
if [[ ! "${API_KEY}" =~ ^[0-9a-f]{64}$ ]]; then
  echo "    ERROR: could not read the API key from examples/api-key.sh output" >&2
  exit 1
fi
# In GitHub Actions, keep the generated key out of the job log.
if [[ -n "${GITHUB_ACTIONS:-}" ]]; then
  echo "::add-mask::${API_KEY}"
fi
# Write the API key to a header file (mode 600) so curl reads it from there
# instead of from argv, where `ps` would expose it. Register for cleanup
# BEFORE writing so an interrupted write still triggers removal.
API_KEY_FILE="${STATE_DIR}/auth-header"
CLEANUP_FILES+=("${API_KEY_FILE}")
printf 'Authorization: Bearer %s' "${API_KEY}" > "${API_KEY_FILE}"
chmod 600 "${API_KEY_FILE}"
echo "    API key created; its hash is in the run namespace's key set"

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
# ":8080" lets kubectl pick a free local port, so a service already on 8080
# (common on laptops) neither blocks the quickstart nor answers in its place.
PF_LOG="${STATE_DIR}/port-forward.log"
kubectl -n "${GATEWAY_NS}" port-forward svc/assayd :8080 >"${PF_LOG}" 2>&1 &
PF_PID=$!

# The forward is ready when kubectl reports the local port it bound.
echo "    waiting for port-forward to bind..."
LOCAL_PORT=""
for _ in $(seq 1 30); do
  LOCAL_PORT="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) -> 8080$/\1/p' "${PF_LOG}" | head -1)"
  [[ -n "${LOCAL_PORT}" ]] && break
  if ! kill -0 "${PF_PID}" 2>/dev/null; then
    echo "    ERROR: port-forward process died:" >&2
    cat "${PF_LOG}" >&2
    PF_PID=""
    exit 1
  fi
  sleep 1
done
if [[ -z "${LOCAL_PORT}" ]]; then
  echo "    ERROR: port-forward did not bind within 30s:" >&2
  cat "${PF_LOG}" >&2
  exit 1
fi
echo "    port-forward ready on localhost:${LOCAL_PORT}"

# Test the agent through the gateway. Require HTTP 200 AND valid A2A response.
echo ""
echo "==> testing the agent through the gateway"
send_a2a_request "1" "hello"

# Verify HTTP 200.
if [[ "${HTTP_CODE}" != "200" ]]; then
  echo "    ERROR: expected HTTP 200, got ${HTTP_CODE}" >&2
  echo "    Response: ${RESPONSE}" >&2
  exit 1
fi

# Verify the A2A response: task state should be completed and artifact text
# should contain "echo: hello".
if [[ "${TASK_STATE}" != "TASK_STATE_COMPLETED" ]]; then
  echo "    ERROR: expected task state 'TASK_STATE_COMPLETED', got '${TASK_STATE}'" >&2
  echo "    Response:" >&2
  echo "${RESPONSE}" | jq . 2>/dev/null || echo "${RESPONSE}" >&2
  exit 1
fi

if [[ "${ARTIFACT_TEXT}" != *"echo: hello"* ]]; then
  echo "    ERROR: expected artifact text to contain 'echo: hello', got '${ARTIFACT_TEXT}'" >&2
  echo "    Response:" >&2
  echo "${RESPONSE}" | jq . 2>/dev/null || echo "${RESPONSE}" >&2
  exit 1
fi

echo "    SUCCESS: HTTP 200, task completed, artifact contains 'echo: hello'"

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
  echo "    ERROR: expected phase Held, got ${PHASE}" >&2
  exit 1
fi
if [[ "${GATES_STATUS}" != "False/EvalFailed" ]]; then
  echo "    ERROR: expected GatesPassed False/EvalFailed, got ${GATES_STATUS}" >&2
  exit 1
fi

# Verify the old revision still serves. Same rigorous check as above.
echo ""
echo "==> verifying the old revision still serves through the gateway"
send_a2a_request "2" "hello"

if [[ "${HTTP_CODE}" != "200" ]]; then
  echo "    ERROR: expected HTTP 200, got ${HTTP_CODE}" >&2
  echo "    Response: ${RESPONSE}" >&2
  exit 1
fi

if [[ "${TASK_STATE}" != "TASK_STATE_COMPLETED" ]] || [[ "${ARTIFACT_TEXT}" != *"echo: hello"* ]]; then
  echo "    ERROR: old revision not serving correctly" >&2
  echo "    Response:" >&2
  echo "${RESPONSE}" | jq . 2>/dev/null || echo "${RESPONSE}" >&2
  exit 1
fi

echo "    SUCCESS: old revision still answers HTTP 200 with 'echo: hello'"

# Stop the port-forward.
kill "${PF_PID}" 2>/dev/null || true
wait "${PF_PID}" 2>/dev/null || true
PF_PID=""

# Written last: examples/try.sh takes it to mean that the quickstart finished.
printf '%s\n' "${REGISTRY_ADDRESS}" > "${STATE_DIR}/registry-address"

# Calculate elapsed time.
END_TIME="${EPOCHSECONDS:-$(date +%s)}"
ELAPSED=$((END_TIME - START_TIME))
MINUTES=$((ELAPSED / 60))
SECONDS_REM=$((ELAPSED % 60))

# Print summary.
echo ""
echo "============================================================"
echo "QUICKSTART COMPLETE in ${MINUTES}m${SECONDS_REM}s"
echo "============================================================"
echo ""
echo "The echo agent is running and answers through the gateway."
echo "It was then given a bad version, which got its question wrong. assayd held"
echo "that version back, so echo reads Held. That is meant to happen: the good"
echo "version still answers every caller. examples/echo.md shows how to look at it."
echo ""
echo "Next, run an agent of your own. This one is a small Python file you can change:"
echo "  ./examples/try.sh examples/my-agent"
echo ""
echo "To re-run the curl yourself, start port-forwarding in another terminal:"
echo "  export KUBECONFIG=\"${KCFG}\""
echo "  kubectl -n ${GATEWAY_NS} port-forward svc/assayd 18080:8080   # any free local port"
echo ""
echo "Then:"
echo "  curl -X POST 'http://localhost:18080/message:send' \\"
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

# The EXIT trap remains armed: it cleans up temp files (auth-header, response
# files) while preserving kubeconfig/owner/image that --delete needs.
