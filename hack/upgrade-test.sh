#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
# Chart upgrade test — verifies that CRD updates are reported and required.
#
# Design 07 A6.17 (#114): `helm upgrade` never updates crds/. This script
# measures both behaviours:
#   1. Without the documented apply step, the operator REPORTS the stale CRD
#      (rule 8: GatesSkipped=True/EvalSuiteCRDAbsent on a gated Agent).
#   2. Recovery: apply CRDs after the upgrade, trigger a reconcile after TTL,
#      and verify the transition (rule 1: a transition beats a value).
#   3. Documented path on a FRESH cluster: apply CRDs BEFORE helm upgrade,
#      then verify healthy state.
#   4. Smoke upgrade from 0.5.0 (which has both CRDs) on a FRESH cluster,
#      then verify workload creation after a spec edit.
#   5. Prod-profile rolling upgrade: verify leader handoff.
#   6. Upgrade the published 0.8.0 release with a live gated, API-key Agent
#      with tools, with and without applying the checkout's CRDs (#288). The
#      Agent did not opt in to the tool caller check, so the upgrade must leave
#      its revision, Pods, tool policy and tools alone, also under a Gateway
#      policy the check would withdraw an opted-in route for. Then it opts in
#      (design 32, #81).
#   7. Upgrade the published 0.9.0 release with two live API-key Agents, one of
#      which proves itself to its tools. The upgrade must change no revision,
#      Pod, route or policy. Then one lists the other as a caller, and only
#      then is it answered (design 37 D8, #382). The calls come from a copy of
#      the caller's Pod, with the token and address the operator injected. It
#      needs a Docker daemon that runs on this host, not in a VM. Last, with
#      the 0.9.0 chart put back, an Agent that is deleted and created again
#      loses its tools, and the upgrade brings them back (#394).
#   8. Upgrade the published 0.9.0 release with two gated Agents and an earlier
#      revision of each that was never evaluated. One already serves that
#      revision by a pin, and the upgrade must leave it alone. On the other, a
#      new pin to it is refused, and following the refusal's own advice serves
#      it. A third Agent has no gate, and serves its earlier revision by a pin
#      although the Secret that revision copied has changed since: the upgrade
#      must leave it alone too, and a new pin to it is refused (design 38, #178).
#   9. Upgrade the published 0.10.0 release with a first revision that waits at
#      its gate, and with a serving revision whose next one waits and adds a
#      tool. HEAD gives a waiting revision the tools that 0.10.0 kept from it
#      (design 39, #375). The upgrade must change no revision and no Pod, and
#      the serving revision's routes and policies must stay as they are. Then
#      both waiting revisions pass, on the Pods they had.
#
# TEST 3 runs on a separate cluster because TEST 2's teardown leaves
# assayd-run-default and HEAD CRDs, which would make TEST 3's install inherit
# the wrong schema and cause RunNamespaceUnavailable/NotCreatedByOperator.
# TEST 4 runs on a third cluster for the same reason.
#
# It runs against kind clusters it creates and deletes on exit. kind is chosen
# over k3d because upgrade tests do not need the registry wiring responder tests
# need, and kind setup is simpler for this single-purpose script.
#
# SAFETY: This script uses private kubeconfigs for each cluster and passes
# --kubeconfig to all kubectl and cluster create/delete calls. kind load has no
# --kubeconfig option and addresses its named cluster through Docker. The
# caller's default kubeconfig hash is checked on exit.

# --- Globals (declared here, initialized by init_config inside main) --------
# When sourcing for tests, callers may pre-set these before calling helpers.
# Use ${VAR:-default} to avoid overwriting caller values on source.
RUN_ID="${RUN_ID:-}"
CLUSTER_1="${CLUSTER_1:-}" CLUSTER_2="${CLUSTER_2:-}" CLUSTER_3="${CLUSTER_3:-}" CLUSTER_4="${CLUSTER_4:-}"
KUBECONFIG_1="${KUBECONFIG_1:-}" KUBECONFIG_2="${KUBECONFIG_2:-}" KUBECONFIG_3="${KUBECONFIG_3:-}" KUBECONFIG_4="${KUBECONFIG_4:-}"
TMPDIR_RUN="${TMPDIR_RUN:-}"
CALLER_KUBECONFIG="${CALLER_KUBECONFIG:-}" CALLER_KUBECONFIG_HASH="${CALLER_KUBECONFIG_HASH:-}"
ACTIVE_KUBECONFIG="${ACTIVE_KUBECONFIG:-}"
CLUSTER_1_CREATED="${CLUSTER_1_CREATED:-false}" CLUSTER_2_CREATED="${CLUSTER_2_CREATED:-false}" CLUSTER_3_CREATED="${CLUSTER_3_CREATED:-false}" CLUSTER_4_CREATED="${CLUSTER_4_CREATED:-false}"
CLUSTER_1_DELETED="${CLUSTER_1_DELETED:-false}" CLUSTER_2_DELETED="${CLUSTER_2_DELETED:-false}" CLUSTER_3_DELETED="${CLUSTER_3_DELETED:-false}" CLUSTER_4_DELETED="${CLUSTER_4_DELETED:-false}"
FAILED_DELETES="${FAILED_DELETES:-}"

# Constants (safe to set at source time).
CHART_OLD="0.4.1"
CHART_SMOKE="0.5.0"
CHART_080="0.8.0"
CHART_REPO="oci://ghcr.io/quinyte/charts/assayd"
EVAL_SUITE_TTL=30

# v0.8.0 chart and operator digests, pinned for reproducibility.
CHART_080_DIGEST="sha256:fa8475c45dd319f35254d734ad7d73360e47824a4103c3da907627cf2c26fd31"
OPERATOR_080_DIGEST="sha256:19f0cec046f07d4db63402a22f21c443ca9a75752cafc84f8f5d55e03c181330"

# v0.9.0's, from its GitHub release (TEST 7).
CHART_090="0.9.0"
CHART_090_DIGEST="sha256:4c866ad4438d46d8b3ccdd98d3900e54454c35b0cba196475e83bf47a886fd24"
OPERATOR_090_DIGEST="sha256:f1a4ecc26befc8fc59e67c7feb9612f26a59c55105f5111e77f30c5c42ce4816"

# v0.10.0's, from its GitHub release (TEST 9).
CHART_0100="0.10.0"
CHART_0100_DIGEST="sha256:65fd48a14067b2a80461431a50b5f0ccb5cab770f4f9ebe9683e4561ea172f20"
OPERATOR_0100_DIGEST="sha256:42db422b853e9d21b1cade2fb2fc3a145cf51d1aca9e9eb2867634df8882687c"

# The test and the Agent that the helpers TEST 6 to TEST 9 share work for.
UPGRADE_TEST="TEST 6"
UPGRADE_AGENT="upgrade-test"

# The echo responder image, pinned by digest.
ECHO_RESPONDER_IMAGE="ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21"
REGISTRY_IMAGE="docker.io/library/registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"

# KIND_NODE_IMAGE: multi-arch manifest list covering linux/amd64 and linux/arm64.
KIND_NODE_IMAGE="kindest/node:v1.35.0@sha256:452d707d4862f52530247495d180205e029056831160e22870e37e3f6c1ac31f"

# init_config initializes run-specific state. Called by main(), not at source.
init_config() {
  RUN_ID="$(date +%s)-$$"
  CLUSTER_1="assayd-upgrade-${RUN_ID}-1"
  CLUSTER_2="assayd-upgrade-${RUN_ID}-2"
  CLUSTER_3="assayd-upgrade-${RUN_ID}-3"
  CLUSTER_4="assayd-upgrade-${RUN_ID}-4"

  # B6c: Create the state directory atomically with mktemp -d to prevent symlink
  # attacks. The fixed path was racy: a symlink at the target could redirect
  # writes to an attacker-controlled location.
  TMPDIR_RUN=$(mktemp -d "${TMPDIR:-/tmp}/assayd-upgrade-${RUN_ID}-XXXXXX")
  KUBECONFIG_1="${TMPDIR_RUN}/kubeconfig-1"
  KUBECONFIG_2="${TMPDIR_RUN}/kubeconfig-2"
  KUBECONFIG_3="${TMPDIR_RUN}/kubeconfig-3"
  KUBECONFIG_4="${TMPDIR_RUN}/kubeconfig-4"

  # Record the caller's default kubeconfig hash/mtime for safety check.
  CALLER_KUBECONFIG="${KUBECONFIG:-${HOME}/.kube/config}"
  CALLER_KUBECONFIG_HASH=""
  if [ -f "${CALLER_KUBECONFIG}" ]; then
    CALLER_KUBECONFIG_HASH=$(shasum -a 256 "${CALLER_KUBECONFIG}" | awk '{print $1}')
  fi

  ACTIVE_KUBECONFIG=""
  CLUSTER_1_CREATED=false CLUSTER_2_CREATED=false CLUSTER_3_CREATED=false CLUSTER_4_CREATED=false
  CLUSTER_1_DELETED=false CLUSTER_2_DELETED=false CLUSTER_3_DELETED=false CLUSTER_4_DELETED=false
  FAILED_DELETES=""
}

# --- Cleanup -----------------------------------------------------------------
cleanup() {
  local exit_code=$?
  if [ "${KEEP:-0}" = "1" ]; then
    # Report only clusters that were created and not deleted.
    local survivors=""
    if $CLUSTER_1_CREATED && ! $CLUSTER_1_DELETED; then
      survivors+="    CLUSTER_1=${CLUSTER_1}"
      if [ -e "${KUBECONFIG_1}" ]; then survivors+=" KUBECONFIG_1=${KUBECONFIG_1}"; fi
      survivors+="\n"
    fi
    if $CLUSTER_2_CREATED && ! $CLUSTER_2_DELETED; then
      survivors+="    CLUSTER_2=${CLUSTER_2}"
      if [ -e "${KUBECONFIG_2}" ]; then survivors+=" KUBECONFIG_2=${KUBECONFIG_2}"; fi
      survivors+="\n"
    fi
    if $CLUSTER_3_CREATED && ! $CLUSTER_3_DELETED; then
      survivors+="    CLUSTER_3=${CLUSTER_3}"
      if [ -e "${KUBECONFIG_3}" ]; then survivors+=" KUBECONFIG_3=${KUBECONFIG_3}"; fi
      survivors+="\n"
    fi
    if $CLUSTER_4_CREATED && ! $CLUSTER_4_DELETED; then
      survivors+="    CLUSTER_4=${CLUSTER_4}"
      if [ -e "${KUBECONFIG_4}" ]; then survivors+=" KUBECONFIG_4=${KUBECONFIG_4}"; fi
      survivors+="\n"
    fi
    if [ -n "${survivors}" ]; then
      echo "==> KEEP=1: clusters this run claimed and may have created (a claim is made before kind runs); kubeconfigs listed where they exist"
      printf "%b" "${survivors}"
    else
      echo "==> KEEP=1: no clusters survived to keep"
    fi
    if [ -n "${FAILED_DELETES}" ]; then
      echo "    WARNING: these deletes failed during the run:"
      printf "%b" "${FAILED_DELETES}"
    fi
    echo "    State dir: ${TMPDIR_RUN}"
    return
  fi
  echo "==> cleanup: deleting clusters this run owns"
  local i cluster kubeconfig created deleted
  for i in 1 2 3 4; do
    cluster="CLUSTER_${i}" kubeconfig="KUBECONFIG_${i}"
    created="CLUSTER_${i}_CREATED" deleted="CLUSTER_${i}_DELETED"
    if ${!created} && ! ${!deleted}; then
      delete_kind_cluster "${!cluster}" "${!kubeconfig}" "${deleted}" || exit_code=1
    fi
  done
  if [ -z "${FAILED_DELETES}" ]; then
    rm -rf "${TMPDIR_RUN}"
  else
    echo "ERROR: retaining private kubeconfig state in ${TMPDIR_RUN} after a failed delete" >&2
    exit_code=1
  fi

  # Safety check: verify caller's kubeconfig was not touched.
  if [ -n "${CALLER_KUBECONFIG_HASH}" ]; then
    local current_hash
    if [ -f "${CALLER_KUBECONFIG}" ]; then
      current_hash=$(shasum -a 256 "${CALLER_KUBECONFIG}" | awk '{print $1}')
      if [ "${current_hash}" != "${CALLER_KUBECONFIG_HASH}" ]; then
        echo "ERROR: caller's kubeconfig ${CALLER_KUBECONFIG} was modified!" >&2
        exit 1
      fi
    else
      echo "ERROR: caller's kubeconfig ${CALLER_KUBECONFIG} was deleted!" >&2
      exit 1
    fi
  elif [ -f "${CALLER_KUBECONFIG}" ]; then
    echo "ERROR: caller's kubeconfig ${CALLER_KUBECONFIG} was created (did not exist before)!" >&2
    exit 1
  fi

  exit "${exit_code}"
}

# --- Helpers -----------------------------------------------------------------
log() { echo "==> $*"; }
die() { echo "ERROR: $*" >&2; exit 1; }

# wait_for_deployment waits for a deployment to be available.
wait_for_deployment() {
  local ns="$1" name="$2" timeout="${3:-180}"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n "${ns}" rollout status "deploy/${name}" --timeout="${timeout}s" >/dev/null
}

# wait_for_any_deployment waits for any deployment in namespace to be available.
wait_for_any_deployment() {
  local ns="$1" timeout="${2:-180}"
  local name
  for _ in $(seq 1 "${timeout}"); do
    name=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${ns}" get deploy -o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
    if [ -n "${name}" ]; then
      if kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n "${ns}" rollout status "deploy/${name}" --timeout=1s >/dev/null 2>&1; then
        return 0
      fi
    fi
    sleep 1
  done
  return 1
}

# wait_for_crd waits for a CRD to be established using kubectl wait.
wait_for_crd() {
  local crd="$1" timeout="${2:-60}"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" wait --for=condition=Established "crd/${crd}" --timeout="${timeout}s" >/dev/null 2>&1
}

# crd_exists checks if a CRD exists, distinguishing NotFound from API errors.
crd_exists() {
  local crd="$1"
  local output
  if output=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get "crd/${crd}" -o name --request-timeout=10s 2>&1); then
    return 0  # exists
  elif echo "${output}" | grep -q "NotFound"; then
    return 1  # NotFound
  else
    die "API error checking CRD ${crd}: ${output}"
  fi
}

# crd_has_field checks if a CRD's schema has a specific field path.
# Usage: crd_has_field agents.assayd.dev status.eval.passed
# B6a: Read the CRD once and fail on API errors, then inspect. Stderr is
# captured separately so a warning on stderr with empty stdout does not
# count as field-present. A NotFound for the CRD is an error (use crd_exists
# for optional CRDs).
crd_has_field() {
  local crd="$1" field_path="$2"
  local jq_path stdout_out stderr_out exit_code
  # Convert dotted path to jsonpath: status.eval.passed -> .properties.status.properties.eval.properties.passed
  jq_path="${field_path//./.properties.}"
  jq_path=".properties.${jq_path}"

  # Read the CRD once. Capture stdout and stderr separately so a warning
  # on stderr with empty stdout does not count as field-present.
  stderr_out=$(mktemp)
  stdout_out=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get "crd/${crd}" \
    -o jsonpath="{.spec.versions[0].schema.openAPIV3Schema${jq_path}}" \
    --request-timeout=10s 2>"${stderr_out}") && exit_code=0 || exit_code=$?
  local stderr_content
  stderr_content=$(cat "${stderr_out}")
  rm -f "${stderr_out}"

  if [ $exit_code -ne 0 ]; then
    # NotFound for a required CRD (this function is for required CRDs) is an error.
    die "API error reading CRD ${crd}: ${stderr_content}"
  fi

  # Field exists if the jsonpath returned any output on STDOUT (not stderr).
  [ -n "${stdout_out}" ]
}

# create_gated_agent creates a GATED Agent (with spec.gates) for testing conditions.
create_gated_agent() {
  local name="$1" ns="${2:-default}"
  local pause_image="gcr.io/google-containers/pause@sha256:1ff6c18fbef2045af6b9c16bf034cc421a29027b800e4f9b68ae9b1cb3e9ae07"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<EOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: ${name}
  namespace: ${ns}
spec:
  runtime:
    image: "${pause_image}"
  gates:
    - evalSuiteRef: test-suite
EOF
}

# create_ungated_agent creates an ungated Agent for smoke testing.
create_ungated_agent() {
  local name="$1" ns="${2:-default}"
  local pause_image="gcr.io/google-containers/pause@sha256:1ff6c18fbef2045af6b9c16bf034cc421a29027b800e4f9b68ae9b1cb3e9ae07"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<EOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: ${name}
  namespace: ${ns}
spec:
  runtime:
    image: "${pause_image}"
EOF
}

# get_condition reads a condition's status/reason/message from an Agent.
get_condition() {
  local name="$1" condition="$2" field="${3:-status}"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent "${name}" -o jsonpath="{.status.conditions[?(@.type=='${condition}')].${field}}" --request-timeout=10s 2>/dev/null || echo ""
}

# get_observed_generation gets the observedGeneration from an Agent.
get_observed_generation() {
  local name="$1"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent "${name}" -o jsonpath='{.status.observedGeneration}' --request-timeout=10s 2>/dev/null || echo ""
}

# get_generation gets the generation from an Agent.
get_generation() {
  local name="$1"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent "${name}" -o jsonpath='{.metadata.generation}' --request-timeout=10s 2>/dev/null || echo ""
}

# assert_ungated_agent verifies an Agent has GatesSkipped=True/NoGatesDeclared.
# Used in TEST 4 (smoke upgrade) and exposed for unit testing.
assert_ungated_agent() {
  local name="$1"
  local gs_status gs_reason
  gs_status="$(get_condition "${name}" "GatesSkipped" "status")"
  gs_reason="$(get_condition "${name}" "GatesSkipped" "reason")"
  if [ "${gs_status}" != "True" ] || [ "${gs_reason}" != "NoGatesDeclared" ]; then
    echo "ungated Agent ${name} should have GatesSkipped=True/NoGatesDeclared, got status=${gs_status}, reason=${gs_reason}" >&2
    return 1
  fi
  return 0
}

# wait_for_condition_reason waits for a condition to reach expected status AND reason.
wait_for_condition_reason() {
  local name="$1" condition="$2" expected_status="$3" expected_reason="$4" timeout="${5:-60}"
  local actual_status actual_reason
  for _ in $(seq 1 "${timeout}"); do
    actual_status="$(get_condition "${name}" "${condition}" "status")"
    actual_reason="$(get_condition "${name}" "${condition}" "reason")"
    if [ "${actual_status}" = "${expected_status}" ] && [ "${actual_reason}" = "${expected_reason}" ]; then
      return 0
    fi
    sleep 1
  done
  echo "TIMEOUT: ${name} ${condition} never reached ${expected_status}/${expected_reason}"
  echo "  last: status=${actual_status}, reason=${actual_reason}"
  return 1
}

# wait_for_observed_generation waits for observedGeneration to match generation.
wait_for_observed_generation() {
  local name="$1" timeout="${2:-60}"
  local gen obs_gen
  for _ in $(seq 1 "${timeout}"); do
    gen="$(get_generation "${name}")"
    obs_gen="$(get_observed_generation "${name}")"
    if [ -n "${gen}" ] && [ -n "${obs_gen}" ] && [ "${gen}" = "${obs_gen}" ]; then
      return 0
    fi
    sleep 1
  done
  echo "TIMEOUT: ${name} observedGeneration (${obs_gen}) never matched generation (${gen})"
  return 1
}

# assert_healthy_state performs ONE Agent read (via JSON) and asserts:
# - GatesSkipped is ABSENT
# - GatesPassed=False/EvalSuiteNotFound
# Fails on API error or missing conditions.
assert_healthy_state() {
  local name="$1"
  local json gs_status gs_reason gp_status gp_reason

  # One read as JSON, fail on API error
  if ! json=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent "${name}" -o json --request-timeout=10s 2>&1); then
    die "API error reading Agent ${name}: ${json}"
  fi

  # Extract conditions using jq (more reliable than YAML grep)
  gs_status=$(echo "${json}" | jq -r '.status.conditions[] | select(.type=="GatesSkipped") | .status // empty' 2>/dev/null)
  gs_reason=$(echo "${json}" | jq -r '.status.conditions[] | select(.type=="GatesSkipped") | .reason // empty' 2>/dev/null)
  gp_status=$(echo "${json}" | jq -r '.status.conditions[] | select(.type=="GatesPassed") | .status // empty' 2>/dev/null)
  gp_reason=$(echo "${json}" | jq -r '.status.conditions[] | select(.type=="GatesPassed") | .reason // empty' 2>/dev/null)

  # Assert GatesSkipped is absent
  if [ -n "${gs_status}" ]; then
    die "FAIL: GatesSkipped should be absent, but found status=${gs_status}, reason=${gs_reason}"
  fi

  # Assert GatesPassed=False/EvalSuiteNotFound
  if [ "${gp_status}" != "False" ] || [ "${gp_reason}" != "EvalSuiteNotFound" ]; then
    die "FAIL: Expected GatesPassed=False/EvalSuiteNotFound, got status=${gp_status}, reason=${gp_reason}"
  fi

  log "    PASS: GatesSkipped absent, GatesPassed=False/EvalSuiteNotFound"
}

# wait_for_workload waits for the revision Deployment to exist.
# Note: We only check that the deployment exists and the agent isn't reporting
# RunNamespaceUnavailable. We don't wait for available replicas because the
# pause image used in tests may not become ready.
wait_for_workload() {
  local name="$1" timeout="${2:-120}"
  local run_ns agent_ns deploy_name ready_reason
  agent_ns=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent "${name}" -o jsonpath='{.metadata.namespace}' --request-timeout=10s 2>/dev/null)
  run_ns="assayd-run-${agent_ns}"

  for _ in $(seq 1 "${timeout}"); do
    # Check the agent isn't reporting RunNamespaceUnavailable
    ready_reason=$(get_condition "${name}" "Ready" "reason")
    if [ "${ready_reason}" = "RunNamespaceUnavailable" ]; then
      sleep 1
      continue
    fi

    # Look for any deployment in the run namespace for this agent
    deploy_name=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n "${run_ns}" get deploy -l "assayd.dev/agent=${name}" -o jsonpath='{.items[0].metadata.name}' --request-timeout=10s 2>/dev/null) || true
    if [ -n "${deploy_name}" ]; then
      # Deployment exists - that's enough to prove reconciliation worked
      return 0
    fi
    sleep 1
  done
  echo "TIMEOUT: ${name} workload never created"
  echo "  ready_reason=${ready_reason}, deploy=${deploy_name:-<none>}"
  return 1
}

# Claim the unique name before calling kind. A signal can arrive after kind
# creates a node but before it returns, so success cannot establish ownership.
create_kind_cluster() {
  local cluster="$1" kubeconfig="$2" created_var="$3"
  shift 3
  log "creating kind cluster ${cluster}"
  printf -v "${created_var}" '%s' 'true'
  kind create cluster --name "${cluster}" --kubeconfig "${kubeconfig}" "$@" >/dev/null
  ACTIVE_KUBECONFIG="${kubeconfig}"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s cluster-info >/dev/null 2>&1 || die "cluster ${cluster} is not reachable"
}

delete_kind_cluster() {
  local cluster="$1" kubeconfig="$2" deleted_var="$3"
  if ! kind delete cluster --name "${cluster}" --kubeconfig "${kubeconfig}"; then
    FAILED_DELETES+="      ${cluster}\n"
    printf 'ERROR: could not delete %s; retry: kind delete cluster --name %q --kubeconfig %q\n' \
      "${cluster}" "${cluster}" "${kubeconfig}" >&2
    return 1
  fi
  printf -v "${deleted_var}" '%s' 'true'
}

# load_operator_image loads an already-built operator image into kind.
# Arguments: $1=cluster name
# Requires: IMAGE (global, set by main before first cluster)
load_operator_image() {
  local cluster="$1"
  log "loading ${IMAGE} into kind cluster ${cluster}"
  KUBECONFIG="${ACTIVE_KUBECONFIG}" kind load docker-image "${IMAGE}" --name "${cluster}" >/dev/null
}

# TEST 6 pins its node image for identical Kubernetes versions in CI and locally.
create_kind_cluster_with_image() {
  create_kind_cluster "$@" --image "${KIND_NODE_IMAGE}" --wait 180s
}

# wait_for_value polls a live value; the last observation is reported on timeout.
wait_for_value() {
  local expected="$1" timeout="$2" actual
  shift 2
  local deadline=$(( SECONDS + timeout ))
  while true; do
    if actual=$("$@") && [ "${actual}" = "${expected}" ]; then
      return 0
    fi
    if [ "${SECONDS}" -ge "${deadline}" ]; then
      echo "expected ${expected}, got ${actual:-<empty>}" >&2
      return 1
    fi
    sleep 2
  done
}

get_upgrade_agent_field() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o "jsonpath=$1"
}

get_upgrade_serving_state() {
  # Ready alone is not evidence of an API-key route or a revision that passed its gate.
  get_upgrade_agent_field '{.status.phase}/{.status.conditions[?(@.type=="Ready")].status}/{.status.auth.mode}/{.status.conditions[?(@.type=="GatesPassed")].status}'
}

get_active_revision_digest() {
  get_upgrade_agent_field '{.status.activeRevisionDigest}'
}

get_tool_policy_condition() {
  get_upgrade_agent_field "{.status.conditions[?(@.type=='ToolPolicyApplied')].$1}"
}

dump_upgrade_tool_policy() {
  local phase="$1"
  echo "ToolPolicyApplied ${phase} upgrade: status=$(get_tool_policy_condition status), reason=$(get_tool_policy_condition reason), message=$(get_tool_policy_condition message)" >&2
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system --request-timeout=10s logs \
    -l app.kubernetes.io/component=agent-operator --tail=60 --prefix >&2 || true
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s \
    get httproute,agentgatewaypolicy,agentgatewaybackend -A -o yaml >&2 || true
}

assert_upgrade_tool_policy() {
  local phase="$1" expected="$2"
  if ! wait_for_value "${expected}" 180 get_tool_policy_condition status; then
    dump_upgrade_tool_policy "${phase}"
    die "${UPGRADE_TEST} FAIL: ToolPolicyApplied did not reach ${expected} ${phase} upgrade"
  fi
  log "    PASS: ToolPolicyApplied=${expected} ${phase} upgrade ($(get_tool_policy_condition reason))"
}

get_running_operator() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system --request-timeout=10s get pods \
    -l app.kubernetes.io/name=assayd,app.kubernetes.io/component=agent-operator -o json |
    jq -er '[.items[] | select(.metadata.deletionTimestamp == null) |
      select(any(.status.containerStatuses[]?; .name == "operator" and .ready and .state.running))] |
      if length == 1 then .[0] else empty end'
}

# Every operator Pod counts, so that one that is still shutting down does too.
count_operator_pods() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system --request-timeout=10s get pods \
    -l app.kubernetes.io/name=assayd,app.kubernetes.io/component=agent-operator -o json | jq -er '.items | length'
}

get_operator_image() {
  get_running_operator | jq -er '.spec.containers[] | select(.name == "operator") | .image'
}

# Check this Agent's status and the replacement route together. Neither a
# carried-forward condition nor an unchanged object can satisfy the repair.
get_repaired_tool_route() {
  local route_ns="$1" route_name="$2" old_uid="$3" agent route
  agent=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json) || return 1
  route=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${route_ns}" \
    get httproute "${route_name}" --ignore-not-found -o json) || return 1
  jq -ner --argjson agent "${agent}" --argjson route "${route:-null}" --arg old "${old_uid}" '
    $agent.status.toolPolicy as $tp |
    select($route.metadata.uid != null and $route.metadata.uid != $old and
      $route.metadata.uid == $tp.routeUID and
      $route.metadata.labels["assayd.dev/agent-uid"] == $agent.metadata.uid and
      any($route.spec.rules[]?.backendRefs[]?; .kind == "AgentgatewayBackend" and .name == $tp.backendName)) |
    "repaired"'
}

# Prints "fresh" when ToolPolicyApplied is True with a lastTransitionTime
# later than $1, an RFC 3339 UTC time, which orders lexically.
get_fresh_tool_policy() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json |
    jq -er --arg old "$1" '.status.conditions[] | select(.type == "ToolPolicyApplied" and .status == "True" and .lastTransitionTime > $old) | "fresh"'
}

repair_080_tool_route() {
  local head_uid agent route_ns route_name old_uid old_transition
  # Rollout is complete. With one Ready operator, pin its identity across a
  # watched tool HTTPRoute deletion. A new UID recorded by this Agent, with
  # forwarding restored, proves HEAD reconciled it; it does not prove that
  # startup alone caused a reconcile or that an MCP request succeeded.
  head_uid=$(get_running_operator | jq -er --arg image "${IMAGE}" '
    select(any(.spec.containers[]; .name == "operator" and .image == $image)) | .metadata.uid') \
    || die "${UPGRADE_TEST} FAIL: no Ready HEAD operator to witness tool route repair"
  agent=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json)
  route_ns=$(jq -er '.status.toolPolicy.routeNamespace' <<< "${agent}")
  route_name=$(jq -er '.status.toolPolicy.routeName' <<< "${agent}")
  old_uid=$(jq -er '.status.toolPolicy.routeUID' <<< "${agent}")
  old_transition=$(jq -er '.status.conditions[] | select(.type == "ToolPolicyApplied" and .status == "True") | .lastTransitionTime' <<< "${agent}") \
    || die "${UPGRADE_TEST} FAIL: ToolPolicyApplied was not True before the repair witness"
  # As the operator: design 07 A11 reserves DELETE of a managed tool route to
  # it, so the kind administrator's delete is refused once HEAD's chart is in.
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${route_ns}" \
    --as=system:serviceaccount:assayd-system:assayd-agent-operator \
    delete httproute "${route_name}" --wait=false >/dev/null
  if ! wait_for_value repaired 90 get_repaired_tool_route "${route_ns}" "${route_name}" "${old_uid}"; then
    dump_upgrade_tool_policy after
    die "${UPGRADE_TEST} FAIL: HEAD did not restore this Agent's deleted tool HTTPRoute"
  fi
  # The condition must be re-derived, not carried: it reaches True again with
  # a lastTransitionTime later than the one it held before the deletion.
  if ! wait_for_value fresh 90 get_fresh_tool_policy "${old_transition}"; then
    dump_upgrade_tool_policy after-repair
    die "${UPGRADE_TEST} FAIL: ToolPolicyApplied was not re-derived to True after the route repair (still the transition of ${old_transition})"
  fi
  [ "$(get_running_operator | jq -er '.metadata.uid')" = "${head_uid}" ] \
    || die "${UPGRADE_TEST} FAIL: HEAD operator pod changed during tool route repair"
  log "    PASS: HEAD pod ${head_uid} restored the deleted tool HTTPRoute for ${UPGRADE_AGENT} and re-derived ToolPolicyApplied=True (transition after ${old_transition})"
}

# Pass the disposable key on curl's stdin, not in a Pod manifest, exec argv,
# or the log. Use the serving listener from a separate Pod in default.
probe_080_request() {
  local id="$1" key="$2"
  if [ -n "${key}" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "${key}"
  fi | kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=20s -n default \
    exec -i upgrade-probe -- curl --config - -sS --max-time 8 -w '\n%{http_code}' \
    -H "Host: ${UPGRADE_AGENT}.default.assayd.internal" -H 'A2A-Version: 1.0' \
    -H 'Content-Type: application/json' \
    --data "{\"message\":{\"messageId\":\"${id}\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"probe\"}]}}" \
    "${SERVING_URL}/message:send"
}

# assert_080_gateway_probe <phase> <anonymous HTTP status> [answer]
assert_080_gateway_probe() {
  local phase="$1" expected_anonymous="$2" answer="${3:-echo: probe}" deadline=$((SECONDS + 90)) attempt=0
  local keyed anonymous keyed_code anonymous_code keyed_body anonymous_body
  while true; do
    attempt=$((attempt + 1))
    if keyed=$(probe_080_request "keyed-${phase}-${attempt}" "${API_KEY}" 2>&1); then
      keyed_code="${keyed##*$'\n'}"; keyed_body="${keyed%$'\n'*}"
    else
      keyed_code=transport-error; keyed_body="${keyed}"
    fi
    if anonymous=$(probe_080_request "anonymous-${phase}-${attempt}" '' 2>&1); then
      anonymous_code="${anonymous##*$'\n'}"; anonymous_body="${anonymous%$'\n'*}"
    else
      anonymous_code=transport-error; anonymous_body="${anonymous}"
    fi
    if [ "${keyed_code}" = 200 ] && [ "${anonymous_code}" = "${expected_anonymous}" ] &&
      jq -e --arg agent "${UPGRADE_AGENT}" --arg answer "${answer}" '.task.status.state == "TASK_STATE_COMPLETED" and .task.metadata.agent == $agent and
        .task.artifacts[0].parts[0].text == $answer' >/dev/null 2>&1 <<< "${keyed_body}"; then
      log "    PASS: Gateway ${phase} upgrade: keyed HTTP ${keyed_code} TASK_STATE_COMPLETED (${UPGRADE_AGENT}, ${answer}); anonymous HTTP ${anonymous_code}"
      return 0
    fi
    if [ "${SECONDS}" -ge "${deadline}" ]; then
      printf 'Keyed HTTP %s body: %s\nAnonymous HTTP %s body: %s\n' \
        "${keyed_code}" "${keyed_body}" "${anonymous_code}" "${anonymous_body}" >&2
      die "${UPGRADE_TEST} FAIL: Gateway probe ${phase} upgrade expected a completed task with HTTP 200 and anonymous HTTP ${expected_anonymous}"
    fi
    sleep 2
  done
}

# Calls the Agent's allowed tool from the probe Pod, bearing $1 when it is not
# empty, and prints the HTTP status, or "served" for a 200 that carries the MCP
# server's answer. The token goes on curl's stdin, as in probe_080_request.
probe_080_tool() {
  local token="$1" out code
  out=$(if [ -n "${token}" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "${token}"
  fi | kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=20s -n default \
    exec -i upgrade-probe -- curl --config - -sS --max-time 8 -w '\n%{http_code}' \
    -H "Host: ${TOOL_HOST}" -H 'Content-Type: application/json' \
    -H 'Accept: application/json, text/event-stream' \
    --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo_text","arguments":{"text":"upgrade"}}}' \
    "${TOOLS_URL}/mcp") || { echo transport-error; return 0; }
  code="${out##*$'\n'}"
  if [ "${code}" = 200 ]; then
    [[ "${out}" == *'echo: upgrade'* ]] && code=served || code="200 without the tool's answer"
  fi
  echo "${code}"
}

# assert_080_tool <what> <expected> <token>
assert_080_tool() {
  wait_for_value "$2" 90 probe_080_tool "$3" || die "${UPGRADE_TEST} FAIL: $1: expected $2 from the tool route"
  log "    PASS: $1: $2"
}

# mint_080_token <namespace> <ServiceAccount> [audience]: a token from the API
# server, for a caller of the tool route. Never logged.
mint_080_token() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "$1" create token "$2" ${3:+--audience="$3"} | grep . \
    || die "${UPGRADE_TEST} FAIL: no token for ServiceAccount $1/$2"
}

# What the upgrade must not touch on an Agent that did not opt in: the active
# revision's Deployment, down to its writes, and its Pods. With $1, that
# revision's.
get_080_workload() {
  local active="${1:-}" selector deploy pods
  [ -n "${active}" ] || active=$(get_upgrade_agent_field '{.status.activeRevision}') || return 1
  [ -n "${active}" ] || return 1
  selector="assayd.dev/agent=${UPGRADE_AGENT},assayd.dev/revision=${active}"
  deploy=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get deploy -A -l "${selector}" -o json) || return 1
  pods=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get pods -A -l "${selector}" -o json) || return 1
  jq -encS --argjson d "${deploy}" --argjson p "${pods}" "${WRITES_BESIDES_WINDOW}"'
    if ($d.items | length) == 1 and ($p.items | length) > 0 then
      [($d.items[0] | deployment_snapshot), ([$p.items[].metadata.uid] | sort)]
    else empty end'
}

# The tool policy the gateway enforces: which object, and what it says.
get_080_tool_policy() {
  local name
  name=$(get_upgrade_agent_field '{.status.toolPolicy.routeName}') || return 1
  [ -n "${name}" ] || return 1
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${GATEWAY_NS}" \
    get agentgatewaypolicy "${name}" -o json | jq -ecS '[.metadata.uid, .spec]'
}

# What the operator recorded for the published tool policy: its status record,
# and the serving revision's intent. The route's UID is apart, because the
# repair witness deletes the route.
get_080_publication() {
  local record name intent
  record=$(get_upgrade_agent_field '{.status.toolPolicy}') || return 1
  name=$(jq -er '.materialName' <<< "${record}") || return 1
  intent=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get configmap "${name}" -o json) || return 1
  jq -ecS --argjson i "${intent}" '[del(.routeUID), $i.metadata.uid, ($i.data | select(length > 0))]' <<< "${record}"
}

get_080_route_uid() {
  local name
  name=$(get_upgrade_agent_field '{.status.toolPolicy.routeName}') || return 1
  [ -n "${name}" ] || return 1
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${GATEWAY_NS}" \
    get httproute "${name}" -o json | jq -er '.metadata.uid'
}

assert_080_unchanged() {
  [ -n "${PRE_UPGRADE_WORKLOAD}" ] && [ "$(get_080_workload)" = "${PRE_UPGRADE_WORKLOAD}" ] \
    || die "TEST 6 FAIL: the Agent's Deployment or Pods changed $1 upgrade: want ${PRE_UPGRADE_WORKLOAD}, got $(get_080_workload || true)"
  [ -n "${PRE_UPGRADE_TOOL_POLICY}" ] && [ "$(get_080_tool_policy)" = "${PRE_UPGRADE_TOOL_POLICY}" ] \
    || die "TEST 6 FAIL: the Agent's tool policy changed $1 upgrade: want ${PRE_UPGRADE_TOOL_POLICY}, got $(get_080_tool_policy || true)"
  [ -n "${PRE_UPGRADE_PUBLICATION}" ] && [ "$(get_080_publication)" = "${PRE_UPGRADE_PUBLICATION}" ] \
    || die "TEST 6 FAIL: the Agent's recorded tool publication changed $1 upgrade: want ${PRE_UPGRADE_PUBLICATION}, got $(get_080_publication || true)"
  log "    PASS: the Agent's Deployment, Pods, tool policy and recorded publication are unchanged $1 upgrade"
}

get_080_crd_versions() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get -f charts/assayd/crds/ -o json |
    jq -ec '.items | sort_by(.metadata.name) | map([.metadata.name, .metadata.resourceVersion])'
}

# Prints "<applied>/<total>": how many installed assayd CRDs carry a
# server-side apply by kubectl, out of how many the checkout ships. Helm
# installs CRDs with its own manager, so the v0.8.0 install reads 0/N and the
# with-apply branch must read N/N. A failed read or an empty inventory fails.
# --show-managed-fields: `kubectl get` omits managedFields without it, which
# would make every count 0 whatever was applied.
get_080_crd_apply_count() {
  local json
  json=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get -f charts/assayd/crds/ -o json --show-managed-fields) || return 1
  jq -er '.items | select(length > 0) |
    "\(map(select(any(.metadata.managedFields[]?; .manager == "kubectl" and .operation == "Apply"))) | length)/\(length)"' <<< "${json}"
}

# assert_crds_only_add <checkout> <published>: the checkout may add to the
# published CRDs and may change nothing they already say. That is the premise
# for expecting an Agent written for the published ones to be untouched.
# Three texts are excepted, each whole and word for word: the rule for at most
# one tool binding, which design 35 replaces with rules that accept every Agent
# it accepted; and two descriptions that design 38 makes untrue, of a rollback
# pin and of status.eval.passed[]. A description validates nothing.
assert_crds_only_add() {
  local changes removed left text
  local replaced=(
    "<                 - message: 'spec.tools holds at most one binding in this release (design
<                     30): native tool policy compiles one binding. Remove the extra
<                     bindings.'
<                   rule: self.size() <= 1"
    "<                       On an Agent that declares spec.gates, with the EvalSuite CRD installed, a
<                       pin to the candidate the gate is evaluating — the revision the current
<                       spec mints, with its env sources' content — is refused with
<                       Degraded=True/PinnedRevisionNotEligible and nothing is rolled back. So
<                       is a pin to a revision status.eval.failed[] records against the suite
<                       in force, except while that suite is missing or cannot be read, when
<                       there is nothing to check against and the pin is admitted; an Agent CRD
<                       too old to keep status.eval keeps no failed[], so there the pin is
<                       admitted too. Any other pin is served without evaluation, under
<                       GatesBypassed=True/PinnedRollback. A pin admitted and not yet serving is
<                       judged again on each pass, so a suite edited to one it failed refuses
<                       it. A pin to the revision already serving is never refused, and reads
<                       GatesBypassed only while status.eval's pair records no Passed verdict
<                       for it (design 16 Q5, A25.5)."
    "<                       Passed verdict is recorded for a revision, never to decide a promotion."
  )
  [ "$(cd "$1" && ls)" = "$(cd "$2" && ls)" ] \
    || die "TEST 6 FAIL: checkout CRD files differ from v0.8.0's; update the CRD expectation"
  changes=$(diff -r "$2" "$1" || true)
  removed=$(grep '^<' <<< "${changes}" || true)
  left=${removed}
  for text in "${replaced[@]}"; do
    left=${left/"${text}"/}
  done
  if [ -n "${left//$'\n'/}" ]; then
    printf '%s\n' "${changes}" >&2
    die "TEST 6 FAIL: checkout CRDs change or remove what v0.8.0's say; update the CRD expectation"
  fi
}

assert_080_before_upgrade() {
  log "  asserting pre-upgrade state"
  wait_for_value 'Ready/True/apikey/True' 300 get_upgrade_serving_state \
    || die "TEST 6 FAIL: Agent did not report Ready under API keys with its gate passed before upgrade"
  assert_080_gateway_probe before 401
  assert_upgrade_tool_policy before True
  assert_080_tool "the tool before upgrade" served ""
  PRE_UPGRADE_DIGEST=$(get_active_revision_digest)
  PRE_UPGRADE_WORKLOAD=$(get_080_workload)
  PRE_UPGRADE_TOOL_POLICY=$(get_080_tool_policy)
  PRE_UPGRADE_PUBLICATION=$(get_080_publication)
  PRE_UPGRADE_ROUTE_UID=$(get_080_route_uid)
}

assert_080_after_upgrade() {
  log "  asserting post-upgrade state without touching the Agent"
  wait_for_value "${IMAGE}" 60 get_operator_image \
    || die "TEST 6 FAIL: HEAD operator image not running after upgrade"
  log "    PASS: running operator is HEAD image: ${IMAGE}"
  wait_for_value 'Ready/True/apikey/True' 120 get_upgrade_serving_state \
    || die "TEST 6 FAIL: Agent did not report Ready under API keys with its gate passed after upgrade"
  assert_080_gateway_probe after 401
  assert_upgrade_tool_policy after True
  assert_080_tool "the tool after upgrade" served ""
  assert_080_digest_unchanged after
  assert_080_unchanged after
  [ -n "${PRE_UPGRADE_ROUTE_UID}" ] && [ "$(get_080_route_uid)" = "${PRE_UPGRADE_ROUTE_UID}" ] \
    || die "TEST 6 FAIL: the Agent's tool route was replaced by the upgrade: want ${PRE_UPGRADE_ROUTE_UID}, got $(get_080_route_uid || true)"
  log "    PASS: the Agent's tool route is the one that v0.8.0 made"
}

assert_080_digest_unchanged() {
  wait_for_value "${PRE_UPGRADE_DIGEST}" 120 get_active_revision_digest \
    || die "TEST 6 FAIL: activeRevisionDigest changed $1 upgrade"
  log "    PASS: activeRevisionDigest unchanged $1 upgrade: ${PRE_UPGRADE_DIGEST}"
}

# The API server drops a field its schema does not have. Without the CRD apply,
# asking for the check must be seen to do nothing, not taken for a check.
assert_080_opt_in_needs_the_crds() {
  patch_080_caller_auth >/dev/null 2>&1 || true
  [ -z "$(get_upgrade_agent_field '{.spec.tools[0].callerAuth}')" ] \
    || die "TEST 6 FAIL: the v0.8.0 CRDs kept callerAuth; the no-apply branch does not test what it says"
  [[ "$(get_tool_policy_condition message)" == *'the caller is not checked'* ]] \
    || die "TEST 6 FAIL: with callerAuth dropped by the old CRDs, ToolPolicyApplied does not say the caller is not checked: $(get_tool_policy_condition message)"
  log "    PASS: the v0.8.0 CRDs drop callerAuth, and ToolPolicyApplied says the caller is not checked"

  # Design 37 §4: the same for the two lists of calls between Agents.
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s patch agent upgrade-test --type=merge \
    -p '{"spec":{"agents":[{"name":"other"}],"expose":{"a2a":{"agentCallers":[{"name":"other"}]}}}}' >/dev/null 2>&1 \
    || die "TEST 6 FAIL: the v0.8.0 CRDs refused agents and agentCallers instead of dropping them"
  [ "$(get_080_agent_calls)" = none ] \
    || die "TEST 6 FAIL: with the v0.8.0 CRDs, the Agent has a list of Agents or reports on one: $(get_080_agent_calls)"
  log "    PASS: the v0.8.0 CRDs drop agents and agentCallers, and no condition reports on either"
}

# Prints "none" when the Agent holds neither list and reports on no callers.
get_080_agent_calls() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent upgrade-test -o json |
    jq -er 'if .spec.expose.a2a.auth != "apikey" then empty
      elif .spec.agents != null or .spec.expose.a2a.agentCallers != null or .status.agentCallers != null or
        any(.status.conditions[]; .type == "AgentCallersApplied") then "present"
      else "none" end'
}

patch_080_caller_auth() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s patch agent upgrade-test --type=json \
    -p '[{"op":"add","path":"/spec/tools/0/callerAuth","value":"ServiceAccountToken"}]'
}

get_080_caller_report() {
  local message
  message=$(get_tool_policy_condition message) || return 1
  [[ "${message}" == *"only ServiceAccount assayd-run-default/assayd-agent-upgrade-test may call"* ]] && echo checked
}

# Design 32 C8, second half. The published echo Agent sends no token, so this
# proves the route: the Agent using its own token is hack/e2e.sh's.
opt_in_080() {
  local own misdirected other
  log "  opting in to the tool caller check"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n "${GATEWAY_NS}" \
    delete agentgatewaypolicy upgrade-gateway-override >/dev/null
  patch_080_caller_auth >/dev/null
  if ! wait_for_value checked 240 get_080_caller_report || ! wait_for_value 'Ready/True/apikey/True' 240 get_upgrade_serving_state; then
    dump_upgrade_tool_policy opt-in
    die "TEST 6 FAIL: the Agent did not report its caller check after opting in"
  fi
  assert_upgrade_tool_policy opt-in True
  [ "$(get_active_revision_digest)" != "${PRE_UPGRADE_DIGEST}" ] \
    || die "TEST 6 FAIL: opting in did not make a new revision"
  own=$(mint_080_token assayd-run-default assayd-agent-upgrade-test "${TOOL_HOST}")
  other=$(mint_080_token assayd-run-default default "${TOOL_HOST}")
  misdirected=$(mint_080_token assayd-run-default assayd-agent-upgrade-test)
  assert_080_tool "the Agent's ServiceAccount after opting in" served "${own}"
  assert_080_tool "another ServiceAccount with a token for this Agent's tools" 403 "${other}"
  assert_080_tool "no token after opting in" 401 ""
  assert_080_tool "the Agent's token for the API server" 401 "${misdirected}"
}

# The published release that TEST 6 and TEST 7 start from, on a fresh cluster:
# the gateway, the chart, a tool server and its Backend, and the probe Pod.
# Arguments: the unpacked chart, and the digest of the operator it must run.
# Sets SERVING_URL, TOOLS_URL and VALUES_ARGS, which the caller declares.
install_published_release() {
  local chart_dir="$1" operator_image="ghcr.io/quinyte/assayd-operator@$2" GW_SVC WRITER VALUES_FILE TOOL_TOKEN
  create_kind_cluster_with_image "${CLUSTER_4}" "${KUBECONFIG_4}" CLUSTER_4_CREATED

  KUBECONFIG="${ACTIVE_KUBECONFIG}" kind load docker-image "${MCPSERVER_IMAGE}" --name "${CLUSTER_4}" >/dev/null
  load_operator_image "${CLUSTER_4}"

  KUBECONFIG="${ACTIVE_KUBECONFIG}" preload_agw_images kind "${CLUSTER_4}"
  KUBECONFIG="${ACTIVE_KUBECONFIG}" install_gwapi_and_agw

  # Same bring-your-own Gateway and listeners as hack/e2e.sh. Installing the
  # agentgateway controller does not create this Gateway or its data plane.
  log "  creating Gateway ${GATEWAY_NS}/assayd"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<GWEOF
apiVersion: v1
kind: Namespace
metadata:
  name: ${GATEWAY_NS}
  labels:
    pod-security.kubernetes.io/enforce: baseline
    pod-security.kubernetes.io/enforce-version: latest
---
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: assayd
  namespace: ${GATEWAY_NS}
spec:
  gatewayClassName: agentgateway
  listeners:
  - name: http
    port: 8080
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Selector
        selector:
          matchLabels:
            assayd.dev/run-namespace: "true"
  - name: tools
    port: 8081
    protocol: HTTP
    allowedRoutes:
      namespaces:
        from: Same
GWEOF
  KUBECONFIG="${ACTIVE_KUBECONFIG}" wait_gateway_ready assayd "${GATEWAY_NS}"
  GW_SVC=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${GATEWAY_NS}" get svc \
    -l gateway.networking.k8s.io/gateway-name=assayd -o jsonpath='{.items[0].metadata.name}')
  [ -n "${GW_SVC}" ] || die "${UPGRADE_TEST} FAIL: no Service for Gateway ${GATEWAY_NS}/assayd"
  SERVING_URL="http://${GW_SVC}.${GATEWAY_NS}.svc.cluster.local:8080"
  TOOLS_URL="http://${GW_SVC}.${GATEWAY_NS}.svc.cluster.local:8081"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n default run upgrade-probe \
    --image=curlimages/curl:8.11.1 --restart=Never --command -- sleep 3600 >/dev/null
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n default wait \
    --for=condition=Ready pod/upgrade-probe --timeout=120s >/dev/null

  WRITER=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s auth whoami -o jsonpath='{.status.userInfo.username}')
  [ -n "${WRITER}" ] || die "${UPGRADE_TEST} FAIL: could not determine the kind admin identity"
  VALUES_FILE="${TMPDIR_RUN}/upgrade-values.yaml"
  cat > "${VALUES_FILE}" <<VALUESEOF
gateway:
  enabled: true
  name: assayd
  namespace: ${GATEWAY_NS}
  hostnameSuffix: assayd.internal
  url: ${TOOLS_URL}
  servingUrl: ${SERVING_URL}
admission:
  toolRouteWriters:
    users: [assayd-e2e-tool-author]
  backendWriters:
    users: ["${WRITER}"]
  apiKeyWriters:
    users: ["${WRITER}"]
VALUESEOF
  VALUES_ARGS=(-f "${chart_dir}/values-local.yaml" -f "${VALUES_FILE}")

  log "  installing chart $(helm show chart "${chart_dir}" | awk '$1 == "version:" {print $2}')"
  helm --kubeconfig "${ACTIVE_KUBECONFIG}" install assayd "${chart_dir}" \
    "${VALUES_ARGS[@]}" --wait --timeout 5m >/dev/null
  wait_for_deployment assayd-system assayd-agent-operator 180
  wait_for_value "${operator_image}" 60 get_operator_image || die "${UPGRADE_TEST} FAIL: published operator image not running"
  log "    PASS: running published operator image: ${operator_image}"

  # Deploy mcpserver in gateway namespace
  log "  deploying mcpserver"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n "${GATEWAY_NS}" apply -f - <<MCPEOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: mcpserver
spec:
  replicas: 1
  selector:
    matchLabels:
      app: mcpserver
  template:
    metadata:
      labels:
        app: mcpserver
    spec:
      containers:
      - name: mcpserver
        image: ${MCPSERVER_IMAGE}
        imagePullPolicy: Never
        ports:
        - containerPort: 8080
        readinessProbe:
          httpGet:
            path: /healthz
            port: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: mcpserver
  labels:
    app: mcpserver
spec:
  selector:
    app: mcpserver
  ports:
  - port: 8080
    targetPort: 8080
    appProtocol: agentgateway.dev/mcp
MCPEOF
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n "${GATEWAY_NS}" rollout status deploy/mcpserver --timeout=120s >/dev/null
  log "    mcpserver running"

  # Wait for the attestation token ConfigMap and get the token
  log "  waiting for attestation token ConfigMap"
  TOOL_TOKEN=""
  for _ in $(seq 1 60); do
    TOOL_TOKEN=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get configmap assayd-tool-attestation \
      --request-timeout=5s -o jsonpath='{.data.token}' 2>/dev/null || true)
    if [ -n "${TOOL_TOKEN}" ]; then
      break
    fi
    sleep 2
  done
  if [ -z "${TOOL_TOKEN}" ]; then
    die "${UPGRADE_TEST} FAIL: ConfigMap assayd-system/assayd-tool-attestation never got a non-empty data.token"
  fi

  # Create the Backend with the real attestation label
  log "  creating AgentgatewayBackend"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<BKEOF
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: mcp-tools
  namespace: ${GATEWAY_NS}
  labels:
    assayd.dev/tool-backend: "${TOOL_TOKEN}"
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: mcpserver
      static:
        host: mcpserver.${GATEWAY_NS}.svc.cluster.local
        port: 8080
BKEOF
  log "    Backend: ${GATEWAY_NS}/mcp-tools"
}

# Sets API_KEY, which the caller declares.
create_upgrade_api_key() {
  local KEY_HASH
  # The operator creates the namespace when it first reconciles an Agent.
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" wait --for=create namespace/assayd-run-default --timeout=120s >/dev/null
  # A disposable key source for the default namespace's Agent, as in docs/install.md.
  API_KEY=$(openssl rand -hex 32)
  KEY_HASH=$(printf '%s' "${API_KEY}" | shasum -a 256 | awk '{print $1}')
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<KEYEOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: upgrade-api-keys
  namespace: assayd-run-default
  labels:
    assayd.dev/api-keys: "true"
data:
  upgrade: '{"keyHash":"sha256:${KEY_HASH}","metadata":{"group":"default"}}'
KEYEOF
}

# HEAD writes the 10-second window onto each revision's Deployment, once
# (design 02 A94). That write is expected and restarts no Pod, so a comparison
# across the upgrade counts the Deployment's other writes only. Also compare
# the spec without that field: one generation could contain both the window
# and an unrelated spec change.
# shellcheck disable=SC2016 # a jq program, not a shell expansion
WRITES_BESIDES_WINDOW='
  def writes: .metadata.generation - (if .spec.minReadySeconds == 10 then 1 else 0 end);
  def deployment_snapshot: [.metadata.uid, writes, (.spec // {} | del(.minReadySeconds))];'

# How many of the revisions' Deployments have the window, as "with/all". It
# fails when there is none, so an empty reading is no evidence.
get_windowed_deployments() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get deploy -o json |
    jq -er '.items | select(length > 0) | "\(map(select(.spec.minReadySeconds == 10)) | length)/\(length)"'
}

# assert_window_written <reading before the upgrade>: the published release
# gave no Deployment the window, and HEAD gives it to every one, the retained
# revisions' too.
assert_window_written() {
  local all="${1#0/}"
  [ -n "${all}" ] && [ "${all}" != "$1" ] \
    || die "${UPGRADE_TEST} FAIL: before the upgrade, '$1' of the revisions' Deployments had the 10-second window, so the upgrade shows nothing"
  wait_for_value "${all}/${all}" 180 get_windowed_deployments \
    || die "${UPGRADE_TEST} FAIL: HEAD did not write the 10-second window onto each of the ${all} Deployments"
  log "    PASS: HEAD wrote the 10-second window onto each of the ${all} Deployments"
}

upgrade_to_head() {
  log "  upgrading to HEAD chart with the same local and gateway values"
  helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade assayd charts/assayd \
    "${VALUES_ARGS[@]}" \
    --set operator.image.repository=assayd-operator \
    --set operator.image.tag="${IMAGE_TAG}" \
    --set operator.image.pullPolicy=Never \
    --wait --timeout 5m >/dev/null
  wait_for_deployment assayd-system assayd-agent-operator 180
}

# Verify effective values, not just the command lines. Only the operator
# image and its pull policy may differ.
assert_upgrade_values_unchanged() {
  local revision
  for revision in 1 2; do
    helm --kubeconfig "${ACTIVE_KUBECONFIG}" get values assayd --all --revision "${revision}" -o json |
      jq -eS 'del(.operator.image)' > "${TMPDIR_RUN}/values-${revision}.json"
  done
  diff -u "${TMPDIR_RUN}/values-1.json" "${TMPDIR_RUN}/values-2.json" \
    || die "${UPGRADE_TEST} FAIL: effective Helm values changed outside operator.image"
  log "    PASS: effective Helm values unchanged outside operator.image"
}

run_080_upgrade() {
  local apply_step="$1" API_KEY SERVING_URL TOOLS_URL TOOL_HOST windowed
  local PRE_UPGRADE_DIGEST="" PRE_UPGRADE_WORKLOAD="" PRE_UPGRADE_TOOL_POLICY="" PRE_UPGRADE_PUBLICATION="" PRE_UPGRADE_ROUTE_UID="" crd_versions crd_total
  local -a VALUES_ARGS
  log "  upgrade ${apply_step} CRD apply on ${CLUSTER_4}"
  install_published_release "${CHART_080_DIR}" "${OPERATOR_080_DIGEST}"

  log "  creating EvalSuite and gated API-key Agent with spec.tools"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<AGENTEOF
apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: upgrade-suite
spec:
  dataset:
    cases:
      - id: echo-hello
        message: "hello"
        expect:
          contains: "echo: hello"
---
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: upgrade-test
spec:
  runtime:
    image: ${ECHO_RESPONDER_IMAGE}
    env:
      - name: AGENT_NAME
        value: upgrade-test
  expose:
    a2a:
      auth: apikey
  gates:
    - evalSuiteRef: upgrade-suite
  tools:
    - name: mcp
      backendRef:
        name: mcp-tools
      allowedTools: [echo_text]
      rateLimitPerMinute: 60
AGENTEOF

  create_upgrade_api_key

  # A policy an opted-in route would be withdrawn for (design 32 §3). It admits
  # everyone, so v0.8.0 serves this Agent's tools under it, and so must HEAD.
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<OVERRIDEEOF
apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayPolicy
metadata:
  name: upgrade-gateway-override
  namespace: ${GATEWAY_NS}
spec:
  targetRefs:
  - group: gateway.networking.k8s.io
    kind: Gateway
    name: assayd
    sectionName: tools
  strategy:
    inheritance: Override
  traffic:
    authorization:
      action: Allow
      policy:
        matchExpressions: ["true"]
OVERRIDEEOF
  wait_for_value 'Ready/True/apikey/True' 300 get_upgrade_serving_state \
    || die "TEST 6 FAIL: Agent did not report Ready before upgrade"
  assert_upgrade_tool_policy before True
  TOOL_HOST=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${GATEWAY_NS}" \
    get httproute "$(get_upgrade_agent_field '{.status.toolPolicy.routeName}')" -o jsonpath='{.spec.hostnames[0]}')
  [ -n "${TOOL_HOST}" ] || die "TEST 6 FAIL: the Agent's tool route names no host"
  assert_080_before_upgrade
  # Require the witness at the upgrade boundary. An identical digest read
  # twice from HEAD cannot stand in for a baseline from the published operator.
  [ -n "${PRE_UPGRADE_DIGEST}" ] || die "TEST 6 FAIL: no baseline activeRevisionDigest captured before Helm upgrade"
  log "    activeRevisionDigest before upgrade: ${PRE_UPGRADE_DIGEST}"
  crd_versions=$(get_080_crd_versions)
  crd_total=$(find charts/assayd/crds -name '*.yaml' | wc -l | tr -d ' ')
  [ "$(get_080_crd_apply_count)" = "0/${crd_total}" ] \
    || die "TEST 6 FAIL: before the upgrade, expected 0/${crd_total} assayd CRDs with a kubectl server-side apply, read '$(get_080_crd_apply_count || true)'; the with-apply witness would prove nothing"

  if [ "${apply_step}" = with ]; then
    log "  applying checkout CRDs server-side"
    kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null
    [ "$(get_080_crd_apply_count)" = "${crd_total}/${crd_total}" ] \
      || die "TEST 6 FAIL: the with-apply branch left $(get_080_crd_apply_count || echo unreadable) assayd CRDs with a kubectl server-side apply, want ${crd_total}/${crd_total}"
    log "    PASS: with-apply branch applied the checkout CRDs server-side (managedFields: kubectl Apply)"
  else
    log "  leaving v0.8.0 CRDs installed (no CRD apply)"
  fi

  windowed=$(get_windowed_deployments) || die "${UPGRADE_TEST} FAIL: could not read the revisions' Deployments before the upgrade"
  upgrade_to_head
  assert_window_written "${windowed}"

  if [ "${apply_step}" = without ]; then
    [ "$(get_080_crd_versions)" = "${crd_versions}" ] \
      || die "TEST 6 FAIL: installed CRD resourceVersions changed in the no-apply branch"
    log "    PASS: no-apply branch preserved the installed CRD resourceVersions"
  fi

  assert_upgrade_values_unchanged

  # The upgraded state is judged first, as the upgrade left it. Only then is
  # the repair witness run, so a HEAD that cannot keep the existing v0.8.0
  # route working is not hidden behind one it re-created.
  assert_080_after_upgrade "${apply_step}"
  repair_080_tool_route
  # The repair forced a fresh reconcile by the HEAD pod, so these readings are
  # HEAD's own, not status carried forward from the published operator.
  assert_080_gateway_probe "after-repair" 401
  assert_upgrade_tool_policy after-repair True
  # The repair made HEAD reconcile this Agent; it must still serve the
  # revision the published operator served, not a re-minted one.
  assert_080_digest_unchanged after-repair
  assert_080_unchanged after-repair
  assert_080_tool "the tool after the repair" served ""
  if [ "${apply_step}" = with ]; then
    opt_in_080
  else
    assert_080_opt_in_needs_the_crds
  fi
  VERIFIED_080_PATH="${apply_step}"
}

# --- TEST 7: design 37 D8 ----------------------------------------------------

# What an upgrade must leave alone on Agents that use neither spec.agents nor
# agentCallers: their revisions, workloads, routes and policies. Anything
# missing fails, so two empty readings cannot match.
get_090_snapshot() {
  local agents deploys pods routes policies
  agents=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n default get agents -o json) || return 1
  deploys=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get deploy -o json) || return 1
  pods=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get pods -o json) || return 1
  routes=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get httproute -A -o json) || return 1
  policies=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agentgatewaypolicy -A -o json) || return 1
  jq -enS --argjson a "${agents}" --argjson d "${deploys}" --argjson p "${pods}" --argjson r "${routes}" --argjson g "${policies}" "${WRITES_BESIDES_WINDOW}"'
    def id: "\(.metadata.namespace)/\(.metadata.name)";
    {agents: ($a.items | map({key: id, value: [.metadata.uid, .status.activeRevision, .status.activeRevisionDigest]}) | from_entries),
     deployments: ($d.items | map({key: id, value: deployment_snapshot}) | from_entries),
     pods: ($p.items | map({key: id, value: .metadata.uid}) | from_entries),
     routes: ($r.items | map({key: id, value: {uid: .metadata.uid, generation: .metadata.generation, spec}}) | from_entries),
     policies: ($g.items | map({key: id, value: {uid: .metadata.uid, generation: .metadata.generation, spec}}) | from_entries)} |
    select((.agents | length) == 2 and (.deployments | length) == 2 and (.pods | length) == 2 and
      (.routes | length) == 4 and (.policies | length) == 4 and all(.agents[][]; . != null and . != ""))'
}

# The same without the UIDs and generations of the tool routes, which the repair
# witness deletes. Only the operator's tool routes are in the gateway's
# namespace.
get_090_snapshot_repaired() {
  get_090_snapshot | without_tool_route_identity
}

without_tool_route_identity() {
  jq -eS --arg ns "${GATEWAY_NS}/" '.routes |= with_entries(if .key | startswith($ns) then del(.value.uid, .value.generation) else . end)'
}

# assert_090_unchanged <when> <expected> <reading function>
assert_090_unchanged() {
  if ! wait_for_value "$2" 60 "$3" 2>/dev/null; then
    diff -u <(printf '%s\n' "$2") <("$3" || true) >&2 || true
    die "TEST 7 FAIL: Agents that use neither new field changed $1"
  fi
  log "    PASS: both Agents' revisions, Deployments, Pods, routes and policies are unchanged $1"
}

# Prints "none" when no Agent reports on callers it was not asked to admit.
get_090_caller_reports() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n default get agents -o json |
    jq -er 'if (.items | length) != 2 then empty
      elif any(.items[].status; .agentCallers != null or any(.conditions[]; .type == "AgentCallersApplied")) then "present"
      else "none" end'
}

# <phase>/<Ready>/<auth mode>/<AgentCallersApplied>
get_090_state() {
  get_upgrade_agent_field '{.status.phase}/{.status.conditions[?(@.type=="Ready")].status}/{.status.auth.mode}/{.status.conditions[?(@.type=="AgentCallersApplied")].status}'
}

assert_090_serving() {
  local UPGRADE_AGENT
  for UPGRADE_AGENT in upgrade-called upgrade-caller; do
    wait_for_value 'Ready/True/apikey/' 300 get_090_state \
      || die "TEST 7 FAIL: ${UPGRADE_AGENT} is not Ready under API keys $1 upgrade"
    assert_upgrade_tool_policy "$1" True
    assert_080_gateway_probe "$1" 401
  done
}

# Prints "new" when UPGRADE_AGENT is Ready on another revision than digest $1.
get_090_new_revision() {
  local digest
  digest=$(get_active_revision_digest) || return 1
  if [ "$(get_090_state)" = 'Ready/True/apikey/' ] && [ -n "${digest}" ] && [ "${digest}" != "$1" ]; then echo new; fi
}

list_090_caller() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n default patch agent upgrade-called --type=merge \
    -p "{\"spec\":{\"expose\":{\"a2a\":{\"agentCallers\":[{\"name\":\"$1\"}]}}}}" >/dev/null
}

# A Pod with everything the operator gave the calling Agent's own Pod, and a
# shell in place of the agent, which the published echo image does not have.
start_090_caller_copy() {
  local revision
  revision=$(UPGRADE_AGENT=upgrade-caller; get_upgrade_agent_field '{.status.activeRevision}')
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get deploy \
    -l "assayd.dev/agent=upgrade-caller,assayd.dev/revision=${revision}" -o json |
    jq -e 'if (.items | length) == 1 then .items[0].spec.template.spec else empty end |
      .restartPolicy = "Never" | .containers |= [.[0] |
        {name, env, volumeMounts, securityContext, image: "curlimages/curl:8.11.1", command: ["sleep", "3600"]} |
        .securityContext.runAsUser = 100] |
      {apiVersion: "v1", kind: "Pod", metadata: {name: "upgrade-caller-copy", namespace: "assayd-run-default"}, spec: .}' |
    kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s create -f - >/dev/null
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-run-default wait \
    --for=condition=Ready pod/upgrade-caller-copy --timeout=120s >/dev/null
}

# Calls upgrade-called as docs/agent-contract.md tells an agent to, with only
# the injected address and token directory. $1 is the credential: "own", "tool"
# for the one it uses at its tools, "none", or "stdin". Prints the HTTP status,
# "answered" for a completed task of the called Agent that was sent no token, or
# "answered, and was sent the token".
probe_090_call() {
  local out code
  # shellcheck disable=SC2016 # expanded in the Pod
  out=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=20s -n assayd-run-default \
    exec -i upgrade-caller-copy -- sh -c '
      set -eu
      set -- "$1" "${ASSAYD_AGENT_TOKEN_DIR}"/*
      [ $# = 2 ] && [ -f "$2" ] || { echo "want one token in ${ASSAYD_AGENT_TOKEN_DIR}" >&2; exit 1; }
      case "$1" in
        own) token=$(cat "$2") ;;
        tool) token=$(cat "${ASSAYD_TOOL_TOKEN_FILE}") ;;
        stdin) token=$(cat) ;;
        none) token= ;;
      esac
      [ "$1" = none ] || [ -n "${token}" ] || { echo "the $1 token is empty" >&2; exit 1; }
      { [ -z "${token}" ] || printf "header = \"Authorization: Bearer %s\"\n" "${token}"; } |
        curl --config - -sS --max-time 8 -w "\n%{http_code}" -H "Host: ${2##*/}" -H "A2A-Version: 1.0" \
          -H "Content-Type: application/json" \
          --data "{\"message\":{\"messageId\":\"call\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"call\"}]}}" \
          "${ASSAYD_AGENT_GATEWAY_URL}/message:send"' -- "$1") || { echo transport-error; return 0; }
  code="${out##*$'\n'}"
  if [ "${code}" = 200 ]; then
    code="200 without the called Agent's answer"
    if jq -e '.task.status.state == "TASK_STATE_COMPLETED" and .task.metadata.agent == "upgrade-called" and
      .task.artifacts[0].parts[0].text == "echo: call"' >/dev/null 2>&1 <<< "${out%$'\n'*}"; then
      case "$(jq -r .task.metadata.authorization <<< "${out%$'\n'*}")" in
        false) code=answered ;;
        true) code="answered, and was sent the token" ;;
      esac
    fi
  fi
  echo "${code}"
}

# assert_090_call <what> <expected> <credential>: waits for the route, but a call
# that is answered before it is refused is a failure.
assert_090_call() {
  local out deadline=$(( SECONDS + 120 ))
  while out=$(probe_090_call "$3" < /dev/null); [ "${out}" != "$2" ]; do
    if [[ "${out}" = answered* ]] || [ "${SECONDS}" -ge "${deadline}" ]; then
      kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n default get agents -o yaml >&2 || true
      die "TEST 7 FAIL: $1: expected $2 at the called Agent's address for Agents, got ${out}"
    fi
    sleep 2
  done
  log "    PASS: $1: $2"
}

# assert_090_call_now <what> <expected> <credential>: one call, once the route has
# settled, because a refusal that comes only after a while is a failure.
assert_090_call_now() {
  local out
  out=$(probe_090_call "$3")
  [ "${out}" = "$2" ] || die "TEST 7 FAIL: $1: expected $2 at the called Agent's address for Agents, got ${out}"
  log "    PASS: $1: $2"
}

# assert_090_minted_call <what> <expected> <audience, empty for the API server's>
assert_090_minted_call() {
  local token
  token=$(mint_080_token assayd-run-default assayd-agent-upgrade-caller "$3")
  assert_090_call_now "$1" "$2" stdin <<< "${token}"
}

# Both Agents run the checkout's responder from before the upgrade, because the
# published echo image cannot say whether it was sent a token. An Agent's image
# is always pulled, so it needs a registry: one on the node, which containerd
# reads at localhost over HTTP. Docker pushes to localhost over HTTP too, but the
# push goes to this host only when the Docker daemon runs on it, not in a VM.
load_090_responder() {
  local out="${TMPDIR_RUN}/registry-port" port="" built="assayd-responder:${RUN_ID}" pushed digest forward
  docker build -t "${built}" -f test/responder/Dockerfile . >/dev/null
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" run registry --image="${REGISTRY_IMAGE}" --port=5000 \
    --overrides='{"spec":{"hostNetwork":true}}' >/dev/null
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" wait pod/registry --for=condition=Ready --timeout=180s >/dev/null
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" port-forward pod/registry :5000 >"${out}" 2>&1 &
  forward=$!
  for _ in {1..30}; do
    port=$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9]*\) .*/\1/p' "${out}")
    [ -z "${port}" ] || break
    sleep 1
  done
  pushed="localhost:${port}/${built}"
  docker tag "${built}" "${pushed}" || true
  digest=$(docker push "${pushed}" 2>&1 | tee "${out}.push" | sed -n 's/^.*digest: \(sha256:[0-9a-f]\{64\}\) .*/\1/p') || true
  kill "${forward}" 2>/dev/null || true
  wait "${forward}" 2>/dev/null || true
  [ -n "${digest}" ] || die "${UPGRADE_TEST} FAIL: the responder was not pushed to the registry on the node, which needs a Docker daemon on this host: $(cat "${out}" "${out}.push")"
  RESPONDER_090_IMAGE="localhost:5000/assayd-responder@${digest}"
}

# Sends a message, with a credential, straight to the Pod of Agent $1 that
# serves, past the gateway. $2 is the message's metadata. Prints the task.
ask_090_pod() {
  local revision service
  revision=$(UPGRADE_AGENT=$1; get_upgrade_agent_field '{.status.activeRevision}') || return 1
  service=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get service \
    -l "assayd.dev/agent=$1,assayd.dev/revision=${revision}" -o json | jq -er '.items | select(length == 1) | .[0].metadata.name') || return 1
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n assayd-run-default exec upgrade-caller-copy -- \
    curl -sS --max-time 20 -H "Authorization: Bearer not-a-secret" -H "A2A-Version: 1.0" -H "Content-Type: application/json" \
    --data "{\"message\":{\"messageId\":\"ask\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"ask\"}],\"metadata\":$2}}" \
    "http://${service}:8080/message:send" | jq -e .task
}

# The caller's own Pod makes the call, and passes on the called Agent's answer,
# which says whether it was sent a token.
assert_090_token_stays() {
  local answer
  [ "$(ask_090_pod upgrade-called '{}' | jq -r .metadata.authorization)" = true ] \
    || die "TEST 7 FAIL: upgrade-called does not report a credential that it was sent, so its report proves nothing"
  answer=$(ask_090_pod upgrade-caller '{"callAgent":"upgrade-called"}' | jq -r '.artifacts[0].parts[0].text // .status') || true
  jq -e '.task.metadata.agent == "upgrade-called" and .task.metadata.authorization == "false"' >/dev/null 2>&1 <<< "${answer}" \
    || die "TEST 7 FAIL: a call by upgrade-caller's own Pod: want an answer of upgrade-called that saw no token, got ${answer}"
  log "    PASS: upgrade-caller's own Pod is answered, and upgrade-called was sent no token"
}

# D1 to D3 on Agents that lived through the upgrade.
call_between_090_agents() {
  local caller_digest called_digest called_workload
  log "  having upgrade-caller call upgrade-called"
  caller_digest=$(UPGRADE_AGENT=upgrade-caller; get_active_revision_digest)
  called_digest=$(UPGRADE_AGENT=upgrade-called; get_active_revision_digest)
  called_workload=$(UPGRADE_AGENT=upgrade-called; get_080_workload)
  list_090_caller upgrade-other
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n default patch agent upgrade-caller --type=merge \
    -p '{"spec":{"agents":[{"name":"upgrade-called"}]}}' >/dev/null
  (UPGRADE_AGENT=upgrade-caller; wait_for_value new 240 get_090_new_revision "${caller_digest}") \
    || die "TEST 7 FAIL: naming an Agent to call did not give upgrade-caller a Ready new revision"
  (UPGRADE_AGENT=upgrade-called; wait_for_value 'Ready/True/apikey/True' 240 get_090_state) \
    || die "TEST 7 FAIL: upgrade-called does not report AgentCallersApplied=True"
  start_090_caller_copy

  assert_090_call "an Agent that is not listed" 403 own
  list_090_caller upgrade-caller
  assert_090_call "the same Agent, once it is listed" answered own
  assert_090_token_stays
  assert_090_call_now "its token for its tools" 401 tool < /dev/null
  assert_090_call_now "no token" 401 none < /dev/null
  # The first token shows that one minted here is good, so the audience is what
  # the other two are refused for.
  assert_090_minted_call "its token for that Agent, minted by the API server" answered upgrade-called.default.agents.assayd.internal
  assert_090_minted_call "its token for another Agent" 401 upgrade-other.default.agents.assayd.internal
  assert_090_minted_call "its token for the API server" 401 ""

  local UPGRADE_AGENT=upgrade-called
  assert_080_gateway_probe "after listing callers, following the" 401
  [ "$(get_active_revision_digest)" = "${called_digest}" ] && [ -n "${called_workload}" ] && [ "$(get_080_workload)" = "${called_workload}" ] \
    || die "TEST 7 FAIL: listing its callers changed upgrade-called's revision or Pods"
  log "    PASS: listing its callers changed neither upgrade-called's revision nor its Pods"
}

# Prints the identity and generation of the called Agent's route for other
# Agents and of its policy, which have one name, $1.
get_090_agents_objects() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get \
    "httproute/$1" "agentgatewaypolicy/$1" -o json |
    jq -er '.items | select(length == 2) | map("\(.kind)/\(.metadata.uid)/\(.metadata.generation)") | join(" ")'
}

wait_090_observed() {
  local generation
  generation=$(get_upgrade_agent_field '{.metadata.generation}')
  wait_for_value "${generation}" 120 get_upgrade_agent_field '{.status.observedGeneration}' \
    || die "TEST 7 FAIL: the v0.9.0 operator did not reconcile upgrade-called"
}

# Design 37 §4, and why docs/install.md has both fields removed first: the
# older operator leaves the agents route as it is, with its last list, even
# once the list is gone.
put_090_operator_back() {
  local UPGRADE_AGENT=upgrade-called name objects
  name=$(get_upgrade_agent_field '{.status.agentCallers.routeName}')
  objects=$(get_090_agents_objects "${name}") || die "TEST 7 FAIL: no route and policy for other Agents before the rollback"
  log "  putting the v0.9.0 operator back with both fields still set"
  helm --kubeconfig "${ACTIVE_KUBECONFIG}" rollback assayd 1 --wait --timeout 5m >/dev/null
  wait_for_value "ghcr.io/quinyte/assayd-operator@${OPERATOR_090_DIGEST}" 60 get_operator_image \
    || die "TEST 7 FAIL: the v0.9.0 operator is not running after the rollback"
  # The other operator could still act on the edit below.
  wait_for_value 1 120 count_operator_pods || die "TEST 7 FAIL: more than one operator Pod after the rollback"
  list_090_caller upgrade-other
  wait_090_observed
  assert_090_call_now "with the v0.9.0 operator back, a caller that is no longer listed" answered own < /dev/null
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n default patch agent upgrade-called --type=merge \
    -p '{"spec":{"expose":{"a2a":{"agentCallers":null}}}}' >/dev/null
  wait_090_observed
  assert_090_call_now "the same caller, once the list is gone" answered own < /dev/null
  [ "$(get_090_agents_objects "${name}")" = "${objects}" ] \
    || die "TEST 7 FAIL: the v0.9.0 operator changed the route or policy for other Agents: want ${objects}, got $(get_090_agents_objects "${name}" || true)"
  log "    PASS: the v0.9.0 operator left the route for other Agents and its policy as they were"
}

apply_090_recreated_agent() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s -n default create -f - >/dev/null <<AGENTEOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: ${UPGRADE_AGENT}
spec:
  runtime:
    image: ${RESPONDER_090_IMAGE}
    env:
      - name: AGENT_NAME
        value: ${UPGRADE_AGENT}
  expose:
    a2a:
      auth: apikey
  tools:
    - name: mcp
      backendRef:
        name: mcp-tools
      allowedTools: [echo_text]
AGENTEOF
}

# Prints "refused" when UPGRADE_AGENT reports that the record of its tools in
# ConfigMap $1 is not its own.
get_090_tool_refusal() {
  local reason message
  reason=$(get_tool_policy_condition reason) || return 1
  message=$(get_tool_policy_condition message) || return 1
  if [ "${reason}" = ToolPolicyUnverifiable ] && [[ "${message}" == *"tool material $1 does not match"* ]]; then echo refused; fi
}

# The UID of the Agent that ConfigMap $1 says it belongs to.
get_090_tool_record_owner() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get configmap "$1" -o json |
    jq -er '.metadata.labels["assayd.dev/agent-uid"]'
}

# #394. v0.9.0 leaves the record of a deleted Agent's tools behind while its
# namespace has another Agent. The same Agent created again refuses the record
# and has no tools. The upgrade alone must bring them back.
recover_090_tools() {
  local UPGRADE_AGENT=upgrade-recreated TOOL_HOST record old_uid new_uid digest route
  log "  deleting an Agent with a tool on v0.9.0, and creating it again unchanged"
  apply_090_recreated_agent
  assert_upgrade_tool_policy "on v0.9.0, before it is deleted and before the" True
  record=$(get_upgrade_agent_field '{.status.toolPolicy.materialName}')
  old_uid=$(get_upgrade_agent_field '{.metadata.uid}')
  digest=$(get_active_revision_digest)
  [ -n "${record}" ] && [ -n "${old_uid}" ] && [ -n "${digest}" ] \
    || die "TEST 7 FAIL: ${UPGRADE_AGENT} records no tools, UID or revision on v0.9.0"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n default delete agent "${UPGRADE_AGENT}" --timeout=120s >/dev/null
  apply_090_recreated_agent
  new_uid=$(get_upgrade_agent_field '{.metadata.uid}')
  # Nothing in v0.9.0 replaces or deletes a record with another Agent's UID, so
  # this is where the Agent stays, not a state on the way.
  if ! wait_for_value refused 180 get_090_tool_refusal "${record}" || [ "$(get_090_tool_record_owner "${record}")" != "${old_uid}" ]; then
    dump_upgrade_tool_policy before
    die "TEST 7 FAIL: v0.9.0 did not refuse the record of the deleted Agent's tools, so there is nothing to recover from"
  fi
  log "    PASS: on v0.9.0 the Agent created again has no tools: ToolPolicyUnverifiable"

  upgrade_to_head
  wait_for_value "${IMAGE}" 60 get_operator_image || die "TEST 7 FAIL: HEAD operator image not running after the second upgrade"
  assert_upgrade_tool_policy "with no edit to the Agent created again, after the" True
  [ "$(get_upgrade_agent_field '{.metadata.uid}/{.metadata.generation}')" = "${new_uid}/1" ] && [ "$(get_active_revision_digest)" = "${digest}" ] \
    || die "TEST 7 FAIL: ${UPGRADE_AGENT} was edited or has another revision, so its recovery says nothing about the old record"
  [ "$(get_090_tool_record_owner "${record}")" = "${new_uid}" ] \
    || die "TEST 7 FAIL: the record of its tools still names the deleted Agent"
  route=$(get_upgrade_agent_field '{.status.toolPolicy.routeName}')
  TOOL_HOST=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${GATEWAY_NS}" \
    get httproute "${route}" -o jsonpath='{.spec.hostnames[0]}')
  [ -n "${TOOL_HOST}" ] || die "TEST 7 FAIL: ${UPGRADE_AGENT}'s tool route names no host"
  assert_080_tool "the tool of the Agent created again, after the upgrade" served ""
  VERIFIED_090_TOOLS=yes
}

# Design 37 D8. Two live Agents of v0.9.0, one that proves itself to its tools,
# must not notice the upgrade; then they use both new fields.
run_090_upgrade() {
  local API_KEY SERVING_URL TOOLS_URL RESPONDER_090_IMAGE before UPGRADE_AGENT windowed
  local -a VALUES_ARGS
  install_published_release "${CHART_090_DIR}" "${OPERATOR_090_DIGEST}"
  load_090_responder

  log "  creating two API-key Agents, one with callerAuth"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<AGENTSEOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: upgrade-called
spec:
  runtime:
    image: ${RESPONDER_090_IMAGE}
    env:
      - name: AGENT_NAME
        value: upgrade-called
  expose:
    a2a:
      auth: apikey
  tools:
    - name: mcp
      backendRef:
        name: mcp-tools
      allowedTools: [echo_text]
---
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: upgrade-caller
spec:
  runtime:
    image: ${RESPONDER_090_IMAGE}
    env:
      - name: AGENT_NAME
        value: upgrade-caller
  expose:
    a2a:
      auth: apikey
  tools:
    - name: mcp
      backendRef:
        name: mcp-tools
      allowedTools: [echo_text]
      callerAuth: ServiceAccountToken
AGENTSEOF
  create_upgrade_api_key
  assert_090_serving before
  before=$(get_090_snapshot) || die "TEST 7 FAIL: no complete reading of both Agents before the upgrade"

  log "  applying checkout CRDs server-side"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null
  windowed=$(get_windowed_deployments) || die "${UPGRADE_TEST} FAIL: could not read the revisions' Deployments before the upgrade"
  upgrade_to_head
  assert_window_written "${windowed}"
  assert_upgrade_values_unchanged
  wait_for_value "${IMAGE}" 60 get_operator_image || die "TEST 7 FAIL: HEAD operator image not running after upgrade"
  assert_090_serving after
  assert_090_unchanged "after the upgrade" "${before}" get_090_snapshot

  # HEAD has reconciled each Agent once it puts back a route that was deleted.
  # Until then, "unchanged" could mean "not looked at yet".
  for UPGRADE_AGENT in upgrade-called upgrade-caller; do repair_080_tool_route; done
  assert_090_serving after-repair
  assert_090_unchanged "after HEAD reconciled both" "$(without_tool_route_identity <<< "${before}")" get_090_snapshot_repaired
  [ "$(get_090_caller_reports)" = none ] \
    || die "TEST 7 FAIL: an Agent that lists no callers reports AgentCallersApplied or status.agentCallers"
  log "    PASS: neither Agent reports AgentCallersApplied"

  call_between_090_agents
  put_090_operator_back
  recover_090_tools
  VERIFIED_090=yes
}

# --- TEST 8: design 38 --------------------------------------------------------

# Create or edit UPGRADE_AGENT, ungated, so that its spec mints revision $1.
# upgrade-rotated also reads a Secret.
apply_rollback_agent() {
  local secret=""
  if [ "${UPGRADE_AGENT}" = upgrade-rotated ]; then
    secret='- {name: UPSTREAM_TOKEN, valueFrom: {secretKeyRef: {name: rollback-creds, key: token}}}'
  fi
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - >/dev/null <<AGENTEOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: ${UPGRADE_AGENT}
spec:
  runtime:
    image: ${ECHO_RESPONDER_IMAGE}
    env:
      - name: AGENT_NAME
        value: ${UPGRADE_AGENT}
      - name: RELEASE
        value: "$1"
      ${secret}
AGENTEOF
}

# write_rollback_secret <token>: the Secret that upgrade-rotated reads.
write_rollback_secret() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - >/dev/null <<SECRETEOF
apiVersion: v1
kind: Secret
metadata:
  name: rollback-creds
stringData:
  token: "$1"
SECRETEOF
}

patch_rollback_agent() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s patch agent "${UPGRADE_AGENT}" --type="$1" -p "$2" >/dev/null
}

# <active digest> <Ready> <reason, if Degraded is True, or none>. Prints
# nothing until the operator has reconciled the Agent's current generation, so
# what it says is never about the spec before the last edit.
get_rollback_state() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json |
    jq -er 'select(.status.observedGeneration == .metadata.generation) |
      (.status.conditions | map({key: .type, value: .}) | from_entries) as $c |
      [.status.activeRevisionDigest // "none", $c.Ready.status // "none",
       if $c.Degraded.status == "True" then $c.Degraded.reason else "none" end] | join(" ")'
}

# Prints the active digest once UPGRADE_AGENT is Ready, not Degraded, and on
# another revision than digest $1.
get_ready_revision_other_than() {
  local digest ready degraded
  read -r digest ready degraded <<< "$(get_rollback_state)"
  if [ "${ready} ${degraded}" = "True none" ] && [ "${digest}" != none ] && [ "${digest}" != "$1" ]; then
    echo "${digest}"
  fi
}

wait_for_ready_revision_other_than() {
  local deadline=$(( SECONDS + 300 )) digest
  while true; do
    digest=$(get_ready_revision_other_than "$1" || true)
    if [ -n "${digest}" ]; then echo "${digest}"; return 0; fi
    [ "${SECONDS}" -lt "${deadline}" ] || return 1
    sleep 2
  done
}

# The refusal has to say why, and both ways out (docs/troubleshooting.md).
assert_rollback_refusal_says() {
  local message words
  message=$(get_condition "${UPGRADE_AGENT}" Degraded message)
  for words in "no Passed verdict is recorded for it" "clear the pin and revert the spec" \
    "leave the pin in place and remove spec.gates"; do
    [[ "${message}" == *"${words}"* ]] \
      || die "TEST 8 FAIL: the refusal does not say \"${words}\": ${message:-<empty>}"
  done
  log "    PASS: the refusal says that no pass is recorded, and both ways out"
}

# assert_rollback_kept <digest> <workload>: HEAD has judged the pin that
# UPGRADE_AGENT brought from v0.9.0, and serves it as before.
assert_rollback_kept() {
  # An edit that mints no revision and does not move the pin. Once its
  # generation is observed, HEAD has judged this pin.
  patch_rollback_agent merge '{"spec":{"runtime":{"replicas":2}}}'
  wait_for_value "$1 True none" 120 get_rollback_state \
    || die "TEST 8 FAIL: HEAD does not keep serving the revision ${UPGRADE_AGENT} was already pinned to"
  [ "$(get_080_workload)" = "$2" ] \
    || die "TEST 8 FAIL: ${UPGRADE_AGENT}'s pinned Deployment or its Pods changed after the upgrade: want $2, got $(get_080_workload || true)"
  log "    PASS: ${UPGRADE_AGENT} still serves its pinned revision, on the same Deployment and Pods, and is Ready"
}

# Design 38 and #178. v0.9.0 let a gated Agent's pin serve a revision that had
# no recorded pass, and any Agent's pin serve one whose Secret has changed. An
# Agent already on such a pin keeps serving it; a new one is refused. No Agent
# has a gateway or a caller here: the e2e suite sends calls through a rollback.
run_rollback_upgrade() {
  local UPGRADE_AGENT pinned_old unpinned_old unpinned_new rotated_old rotated_new
  local workload unpinned_workload rotated_workload old new windowed
  local operator_image="ghcr.io/quinyte/assayd-operator@${OPERATOR_090_DIGEST}"
  local -a VALUES_ARGS=(-f "${CHART_090_DIR}/values-local.yaml")
  create_kind_cluster_with_image "${CLUSTER_4}" "${KUBECONFIG_4}" CLUSTER_4_CREATED
  load_operator_image "${CLUSTER_4}"
  log "  installing chart ${CHART_090}"
  helm --kubeconfig "${ACTIVE_KUBECONFIG}" install assayd "${CHART_090_DIR}" \
    "${VALUES_ARGS[@]}" --wait --timeout 5m >/dev/null
  wait_for_deployment assayd-system assayd-agent-operator 180
  wait_for_value "${operator_image}" 60 get_operator_image || die "TEST 8 FAIL: published operator image not running"

  log "  giving three ungated Agents a first and a second revision"
  write_rollback_secret before
  for UPGRADE_AGENT in upgrade-pinned upgrade-unpinned upgrade-rotated; do
    apply_rollback_agent first
    old=$(wait_for_ready_revision_other_than none) || die "TEST 8 FAIL: ${UPGRADE_AGENT}'s first revision never served: $(get_rollback_state || true)"
    apply_rollback_agent second
    new=$(wait_for_ready_revision_other_than "${old}") || die "TEST 8 FAIL: ${UPGRADE_AGENT}'s second revision never served: $(get_rollback_state || true)"
    case "${UPGRADE_AGENT}" in
      upgrade-pinned) pinned_old="${old}" ;;
      upgrade-unpinned) unpinned_old="${old}" unpinned_new="${new}" ;;
      upgrade-rotated) rotated_old="${old}" ;;
    esac
  done

  log "  pinning ${UPGRADE_AGENT}, which has no gate, to its first revision, and then changing its Secret"
  patch_rollback_agent merge "{\"spec\":{\"release\":{\"targetRevisionDigest\":\"${rotated_old}\"}}}"
  wait_for_value "${rotated_old} True none" 120 get_rollback_state \
    || die "TEST 8 FAIL: v0.9.0 did not serve ${UPGRADE_AGENT}'s pinned first revision, so there is nothing to upgrade"
  write_rollback_secret after
  rotated_workload=$(get_080_workload) || die "TEST 8 FAIL: no workload for ${UPGRADE_AGENT} before the upgrade"

  log "  gating the other two, and pinning one to its first revision, which no suite evaluated"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - >/dev/null <<SUITEEOF
apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: rollback-suite
spec:
  dataset:
    cases:
      - id: echo-hello
        message: "hello"
        expect:
          contains: "echo: hello"
SUITEEOF
  UPGRADE_AGENT=upgrade-unpinned
  patch_rollback_agent merge '{"spec":{"gates":[{"evalSuiteRef":"rollback-suite"}]}}'
  wait_for_value "${unpinned_new} True none" 120 get_rollback_state \
    || die "TEST 8 FAIL: ${UPGRADE_AGENT} did not stay on its second revision once gated"
  unpinned_workload=$(get_080_workload) || die "TEST 8 FAIL: no workload for ${UPGRADE_AGENT} before the upgrade"
  UPGRADE_AGENT=upgrade-pinned
  patch_rollback_agent merge "{\"spec\":{\"gates\":[{\"evalSuiteRef\":\"rollback-suite\"}],\"release\":{\"targetRevisionDigest\":\"${pinned_old}\"}}}"
  wait_for_value "${pinned_old} True none" 120 get_rollback_state \
    || die "TEST 8 FAIL: v0.9.0 did not serve the pinned first revision, so there is nothing to upgrade"
  workload=$(get_080_workload) || die "TEST 8 FAIL: no workload for ${UPGRADE_AGENT} before the upgrade"

  log "  applying checkout CRDs server-side"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null
  windowed=$(get_windowed_deployments) || die "${UPGRADE_TEST} FAIL: could not read the revisions' Deployments before the upgrade"
  upgrade_to_head
  assert_window_written "${windowed}"
  assert_upgrade_values_unchanged
  wait_for_value "${IMAGE}" 60 get_operator_image || die "TEST 8 FAIL: HEAD operator image not running after upgrade"

  assert_rollback_kept "${pinned_old}" "${workload}"
  UPGRADE_AGENT=upgrade-rotated
  assert_rollback_kept "${rotated_old}" "${rotated_workload}"

  # The same pin, made now, breaks the rule that the upgrade did not apply to it.
  patch_rollback_agent merge '{"spec":{"release":null}}'
  rotated_new=$(wait_for_ready_revision_other_than "${rotated_old}") \
    || die "TEST 8 FAIL: ${UPGRADE_AGENT} did not serve its own spec once the pin was cleared: $(get_rollback_state || true)"
  patch_rollback_agent merge "{\"spec\":{\"release\":{\"targetRevisionDigest\":\"${rotated_old}\"}}}"
  wait_for_value "${rotated_new} True PinnedSecretChanged" 120 get_rollback_state \
    || die "TEST 8 FAIL: a new pin to a revision whose Secret has changed was not refused with the active revision left Ready"
  log "    PASS: a new pin to the same revision is refused, because its Secret has changed since"

  UPGRADE_AGENT=upgrade-unpinned
  patch_rollback_agent merge "{\"spec\":{\"release\":{\"targetRevisionDigest\":\"${unpinned_old}\"}}}"
  wait_for_value "${unpinned_new} True PinnedRevisionNotEligible" 120 get_rollback_state \
    || die "TEST 8 FAIL: a new pin to a revision with no recorded pass was not refused with the active revision left Ready"
  [ "$(get_080_workload)" = "${unpinned_workload}" ] \
    || die "TEST 8 FAIL: the active Deployment or its Pods changed when the pin was refused: want ${unpinned_workload}, got $(get_080_workload || true)"
  log "    PASS: a new pin to a revision with no recorded pass is refused, and the active revision keeps serving"
  assert_rollback_refusal_says

  patch_rollback_agent json '[{"op":"remove","path":"/spec/gates"}]'
  wait_for_value "${unpinned_old} True none" 120 get_rollback_state \
    || die "TEST 8 FAIL: the same pin was not served once spec.gates was removed, as the refusal advises"
  log "    PASS: with spec.gates removed, as the refusal advises, the same pin is served"
  VERIFIED_ROLLBACK=yes
}

# --- TEST 9: design 39 --------------------------------------------------------

# apply_0100_suite <name>
apply_0100_suite() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - >/dev/null <<SUITEEOF
apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: $1
spec:
  dataset:
    cases:
      - id: echo-hello
        message: "hello"
        expect:
          contains: "echo: hello"
SUITEEOF
}

# apply_0100_agent <suite> [second]: create UPGRADE_AGENT with one tool, or give
# it a second revision, which adds one on a host of its own.
apply_0100_agent() {
  local added=""
  if [ "${2:-}" = second ]; then
    added='- {name: files, hostPrefix: files, backendRef: {name: mcp-tools}, allowedTools: [echo_text], rateLimitPerMinute: 600}'
  fi
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - >/dev/null <<AGENTEOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: ${UPGRADE_AGENT}
spec:
  runtime:
    image: ${ECHO_RESPONDER_IMAGE}
    env:
      - name: AGENT_NAME
        value: ${UPGRADE_AGENT}
  expose:
    a2a:
      auth: apikey
  gates:
    - evalSuiteRef: $1
  tools:
    - name: mcp
      backendRef:
        name: mcp-tools
      allowedTools: [echo_text]
      rateLimitPerMinute: 600
    ${added}
AGENTEOF
}

# apply_0100_toolless_agent [allowed tool]: create UPGRADE_AGENT with no tool, or
# add its first, with which its new revision answers. The published echo image
# calls no tool, so this Agent runs the checkout's responder.
apply_0100_toolless_agent() {
  local calls="" tools=""
  if [ -n "${1:-}" ]; then
    calls='- {name: ANSWER_TOOL, value: echo_text}'
    tools="tools: [{name: mcp, backendRef: {name: mcp-tools}, allowedTools: [$1], rateLimitPerMinute: 600}]"
  fi
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - >/dev/null <<AGENTEOF
apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: ${UPGRADE_AGENT}
spec:
  runtime:
    image: ${RESPONDER_090_IMAGE}
    env:
      - {name: AGENT_NAME, value: ${UPGRADE_AGENT}}
      ${calls}
  expose:
    a2a:
      auth: apikey
  gates:
    - evalSuiteRef: upgrade-gate
  ${tools}
AGENTEOF
}

# What UPGRADE_AGENT's status keeps of its serving revision's tools, or "nothing".
get_0100_kept_tools() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json |
    jq -er '.status | (.activeRevisionDigest | select(. != null and . != "")) as $serving | .toolIntentChecksums[$serving] // "nothing"'
}

# "<verdict> <reason of GatesPassed> <serving revision's digest>" once the
# candidate of UPGRADE_AGENT's current spec has a verdict, and its tool host
# carries that candidate's list: with no such host, its case fails as well.
get_0100_candidate_verdict() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json |
    jq -er 'select(.status.observedGeneration == .metadata.generation) | .status |
      select((.candidateRevisionDigest // "") != "" and .eval.revisionDigest == .candidateRevisionDigest) |
      select(.toolPolicy.servingDigest == .candidateRevisionDigest) |
      "\(.eval.verdict) \(.conditions[] | select(.type == "GatesPassed") | .reason) \(.activeRevisionDigest)"'
}

# get_0100_successor <digest>: "passed" once UPGRADE_AGENT serves the revision of
# its current spec, which is another one than <digest> and has passed.
get_0100_successor() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json |
    jq -er --arg before "$1" 'select(.status.observedGeneration == .metadata.generation) | .status |
      select(.activeRevisionDigest != $before and .eval.revisionDigest == .activeRevisionDigest and .eval.verdict == "Passed") | "passed"'
}

# assert_0100_first_tool: upgrade-toolless is given its first tool, with a list
# that lacks the tool its case needs, and then with one that has it.
assert_0100_first_tool() {
  local UPGRADE_AGENT=upgrade-toolless serving
  serving=$(get_active_revision_digest) || die "TEST 9 FAIL: could not read ${UPGRADE_AGENT}'s serving revision"
  log "  giving ${UPGRADE_AGENT} its first tool, with a list that lacks the one its case needs"
  apply_0100_toolless_agent delete_everything
  wait_for_value "Failed EvalFailed ${serving}" 300 get_0100_candidate_verdict \
    || die "TEST 9 FAIL: the wrong list of ${UPGRADE_AGENT}'s first tool did not fail its evals: $(get_condition "${UPGRADE_AGENT}" GatesPassed message)"
  log "    PASS: the wrong list failed its evals"
  assert_080_gateway_probe wrong-list 401
  apply_0100_toolless_agent echo_text
  wait_for_value passed 300 get_0100_successor "${serving}" \
    || die "TEST 9 FAIL: the right list of ${UPGRADE_AGENT}'s first tool did not pass its evals: $(get_condition "${UPGRADE_AGENT}" GatesPassed message)"
  log "    PASS: the right list passed its evals and serves"
  assert_080_gateway_probe first-tool 401 "tool echo_text: echo: probe"
}

# "waiting" once the operator has reconciled UPGRADE_AGENT's current spec, and
# its candidate runs and waits for a suite that does not exist.
get_0100_waiting() {
  local agent candidate
  agent=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json) || return 1
  candidate=$(jq -er 'select(.status.observedGeneration == .metadata.generation and
      any(.status.conditions[]; .type == "GatesPassed" and .status == "False" and .reason == "EvalSuiteNotFound")) |
    .status.candidateRevision | select(. != null and . != "")' <<< "${agent}") || return 1
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get deploy \
    -l "assayd.dev/agent=${UPGRADE_AGENT},assayd.dev/revision=${candidate}" -o json |
    jq -er 'select((.items | length) == 1 and .items[0].status.readyReplicas == 1) | "waiting"'
}

# What the upgrade must not touch: the Agents' revisions, and each of the four
# revisions' Deployment and Pod. Anything missing fails, so two empty readings
# cannot match.
get_0100_revisions() {
  local agents deploys pods
  agents=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n default get agents -o json) || return 1
  deploys=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get deploy -o json) || return 1
  pods=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n assayd-run-default get pods -o json) || return 1
  jq -enS --argjson a "${agents}" --argjson d "${deploys}" --argjson p "${pods}" "${WRITES_BESIDES_WINDOW}"'
    {agents: ($a.items | map({key: .metadata.name, value: (.status |
        [.activeRevision, .activeRevisionDigest, .candidateRevision, .candidateRevisionDigest] | map(. // ""))}) | from_entries),
     deployments: ($d.items | map({key: .metadata.name, value: deployment_snapshot}) | from_entries),
     pods: ($p.items | map({key: .metadata.name, value: .metadata.uid}) | from_entries)} |
    select((.deployments | length) == 4 and (.pods | length) == 4 and
      (.agents["upgrade-serving"] | length == 4 and all(. != "")) and
      (.agents["upgrade-toolless"] | length == 4 and .[0] != "" and .[2] == "") and
      (.agents["upgrade-waiting"] | length == 4 and .[0] == "" and .[2] != ""))'
}

# Every route and policy there is, by name.
get_0100_publication() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get httproute,agentgatewaypolicy -A -o json |
    jq -eS '.items | map({key: "\(.kind)/\(.metadata.namespace)/\(.metadata.name)",
      value: {uid: .metadata.uid, generation: .metadata.generation, spec}}) | from_entries'
}

# assert_0100_published_stays <before>: HEAD adds hosts for the two waiting
# revisions, and what v0.10.0 had published for the two serving ones stays.
assert_0100_published_stays() {
  local after
  after=$(get_0100_publication) || die "TEST 9 FAIL: could not read the routes and policies after the upgrade"
  jq -en --argjson b "$1" --argjson a "${after}" '($b | length) == 6 and all($b | to_entries[]; $a[.key] == .value)' >/dev/null || {
    diff -u <(printf '%s\n' "$1") <(printf '%s\n' "${after}") >&2 || true
    die "TEST 9 FAIL: the upgrade changed a route or a policy of a serving revision"
  }
  log "    PASS: the serving revisions' three routes and three policies are unchanged"
}

# Prints the name of the tool route recorded for UPGRADE_AGENT: the one without
# a hostPrefix, or the one with hostPrefix $1.
get_0100_tool_route() {
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json |
    jq -er --arg prefix "$1" 'if $prefix == "" then .status.toolPolicy else (.status.toolPolicies // [] | .[] | select(.hostPrefix == $prefix)) end | .routeName'
}

# assert_0100_no_tool <hostPrefix or ""> <whose>: before the upgrade, v0.10.0 has
# given that revision no tool host. A read that fails is a failure, not absence.
assert_0100_no_tool() {
  local agent
  agent=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s get agent "${UPGRADE_AGENT}" -o json) \
    || die "TEST 9 FAIL: could not read ${UPGRADE_AGENT} before the upgrade"
  jq -e --arg prefix "$1" 'if .kind != "Agent" then false
      elif $prefix == "" then .status.toolPolicy == null
      else all(.status.toolPolicies[]?; .hostPrefix != $prefix) end' <<<"${agent}" >/dev/null \
    || die "TEST 9 FAIL: v0.10.0 published $2 tool, so the upgrade shows nothing"
}

# assert_0100_tool <what> <hostPrefix or "">: UPGRADE_AGENT's tool answers at the
# address of that host.
assert_0100_tool() {
  local route TOOL_HOST deadline=$(( SECONDS + 180 ))
  until route=$(get_0100_tool_route "$2") && [ -n "${route}" ]; do
    [ "${SECONDS}" -lt "${deadline}" ] || { dump_upgrade_tool_policy after; die "TEST 9 FAIL: $1: ${UPGRADE_AGENT} was given no such tool host"; }
    sleep 2
  done
  TOOL_HOST=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s -n "${GATEWAY_NS}" \
    get httproute "${route}" -o jsonpath='{.spec.hostnames[0]}') || true
  [ -n "${TOOL_HOST}" ] || die "TEST 9 FAIL: $1: the tool route names no host"
  assert_080_tool "$1" served ""
}

# assert_0100_promoted <digest> <workload>: UPGRADE_AGENT serves the revision
# that waited over the upgrade, on the Deployment and the Pod it waited with.
assert_0100_promoted() {
  wait_for_value 'Ready/True/apikey/True' 180 get_upgrade_serving_state \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT} did not pass its gate after the upgrade: $(get_condition "${UPGRADE_AGENT}" GatesPassed message)"
  wait_for_value "$1" 60 get_active_revision_digest \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT} does not serve the revision that waited over the upgrade"
  [ "$(get_080_workload)" = "$2" ] \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT}'s Deployment or its Pod changed by its promotion: want $2, got $(get_080_workload || true)"
  assert_080_gateway_probe promoted-after 401
}

# Prints the workload of UPGRADE_AGENT's candidate, as get_080_workload does.
get_0100_waiting_workload() {
  local revision
  revision=$(get_upgrade_agent_field '{.status.candidateRevision}') || return 1
  get_080_workload "${revision}"
}

# Design 39 and #375. v0.10.0 kept a waiting revision's own tools from it: a
# first revision had none, and a later one had the serving revision's. HEAD
# gives them to it, and puts nothing new in the digest or on the Pod.
#
# #410. v0.10.0 kept nothing of a serving revision that lists no tools, so its
# next revision's first tool could not have a host. HEAD keeps that it has none.
run_0100_upgrade() {
  local UPGRADE_AGENT API_KEY SERVING_URL TOOLS_URL RESPONDER_090_IMAGE revisions published
  local first_digest first_workload next_digest next_workload windowed
  local -a VALUES_ARGS
  install_published_release "${CHART_0100_DIR}" "${OPERATOR_0100_DIGEST}"
  load_090_responder

  log "  creating a gated Agent that serves, and one whose first revision waits for its suite"
  apply_0100_suite upgrade-gate
  UPGRADE_AGENT=upgrade-serving
  apply_0100_agent upgrade-gate
  create_upgrade_api_key
  wait_for_value 'Ready/True/apikey/True' 300 get_upgrade_serving_state \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT} did not report Ready before the upgrade"
  assert_upgrade_tool_policy before True
  assert_080_gateway_probe before 401

  log "  creating a gated Agent that serves without any tool"
  UPGRADE_AGENT=upgrade-toolless
  apply_0100_toolless_agent
  wait_for_value 'Ready/True/apikey/True' 300 get_upgrade_serving_state \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT} did not report Ready before the upgrade"
  assert_080_gateway_probe before 401
  wait_for_value nothing 30 get_0100_kept_tools \
    || die "TEST 9 FAIL: v0.10.0 kept something of ${UPGRADE_AGENT}'s tools, so the upgrade shows nothing"

  UPGRADE_AGENT=upgrade-serving
  log "  giving ${UPGRADE_AGENT} a second revision, which adds a tool and waits for its suite"
  apply_0100_agent upgrade-later second
  wait_for_value waiting 180 get_0100_waiting \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT}'s second revision does not wait at the gate before the upgrade"
  assert_0100_no_tool files "the waiting revision's"
  next_digest=$(get_upgrade_agent_field '{.status.candidateRevisionDigest}')
  next_workload=$(get_0100_waiting_workload) || die "TEST 9 FAIL: no workload for ${UPGRADE_AGENT}'s waiting revision"

  UPGRADE_AGENT=upgrade-waiting
  apply_0100_agent upgrade-later
  wait_for_value waiting 180 get_0100_waiting \
    || die "TEST 9 FAIL: ${UPGRADE_AGENT}'s first revision does not wait at the gate before the upgrade"
  assert_0100_no_tool "" "the waiting first revision's"
  first_digest=$(get_upgrade_agent_field '{.status.candidateRevisionDigest}')
  first_workload=$(get_0100_waiting_workload) || die "TEST 9 FAIL: no workload for ${UPGRADE_AGENT}'s waiting revision"

  revisions=$(get_0100_revisions) || die "TEST 9 FAIL: could not read the Agents' revisions and Pods before the upgrade"
  published=$(get_0100_publication) || die "TEST 9 FAIL: could not read the routes and policies before the upgrade"

  log "  applying checkout CRDs server-side"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null
  windowed=$(get_windowed_deployments) || die "${UPGRADE_TEST} FAIL: could not read the revisions' Deployments before the upgrade"
  upgrade_to_head
  assert_window_written "${windowed}"
  assert_upgrade_values_unchanged
  wait_for_value "${IMAGE}" 60 get_operator_image || die "TEST 9 FAIL: HEAD operator image not running after upgrade"

  # Only HEAD gives these, so once they are there it has reconciled every Agent.
  UPGRADE_AGENT=upgrade-toolless
  wait_for_value none 180 get_0100_kept_tools \
    || die "TEST 9 FAIL: HEAD did not keep that ${UPGRADE_AGENT}'s serving revision has no tools"
  log "    PASS: ${UPGRADE_AGENT}'s serving revision is kept as one without tools"
  UPGRADE_AGENT=upgrade-waiting
  assert_0100_tool "the waiting first revision's own tool" ""
  UPGRADE_AGENT=upgrade-serving
  assert_0100_tool "the tool that the waiting second revision adds" files
  assert_0100_tool "the serving revision's tool" ""
  if [ "$(get_0100_revisions)" != "${revisions}" ]; then
    diff -u <(printf '%s\n' "${revisions}") <(get_0100_revisions || true) >&2 || true
    die "TEST 9 FAIL: the upgrade changed a revision, a Deployment or a Pod"
  fi
  log "    PASS: all four revisions are the same, on the same Deployments and Pods"
  assert_0100_published_stays "${published}"
  assert_080_gateway_probe after 401
  assert_0100_first_tool

  log "  creating the suite that both revisions wait for"
  apply_0100_suite upgrade-later
  # Nothing watches suites: a held Agent looks again after five minutes, or
  # when it changes. An annotation is no part of the revision.
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s annotate agent upgrade-serving upgrade-waiting -n default assayd-upgrade-test/suite=created >/dev/null \
    || die "TEST 9 FAIL: could not annotate the two Agents"
  assert_0100_promoted "${next_digest}" "${next_workload}"
  UPGRADE_AGENT=upgrade-waiting
  assert_0100_promoted "${first_digest}" "${first_workload}"
  VERIFIED_0100=yes
}

# --- Main --------------------------------------------------------------------
main() {
# Enable strict mode inside main, not at source time.
set -euo pipefail

# Initialize configuration (creates state dir, records caller's kubeconfig).
init_config

# Arm cleanup trap. Done inside main() so sourcing for tests doesn't trigger it.
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# --- Check prerequisites -----------------------------------------------------
command -v kind >/dev/null || die "kind is not installed"
command -v helm >/dev/null || die "helm is not installed"
command -v docker >/dev/null || die "docker is not installed"
command -v jq >/dev/null || die "jq is not installed"

log "verifying chart versions exist in OCI registry"
helm show chart "${CHART_REPO}" --version "${CHART_OLD}" >/dev/null 2>&1 \
  || die "chart version ${CHART_OLD} not found in ${CHART_REPO}"
helm show chart "${CHART_REPO}" --version "${CHART_SMOKE}" >/dev/null 2>&1 \
  || die "chart version ${CHART_SMOKE} not found in ${CHART_REPO}"

# The focused lanes omit the other upgrade cases, not either v0.8.0 path.
case "${UPGRADE_TESTS:-}" in
  '') ;;
  6|7|8|9) log "UPGRADE_TESTS=${UPGRADE_TESTS}: running only TEST ${UPGRADE_TESTS}" ;;
  *) die "UPGRADE_TESTS must be unset, 6, 7, 8 or 9" ;;
esac

# Build the operator image ONCE at start, then load it into each cluster.
# Until 2026-12 this built the image three times (once per cluster), which was
# wasteful and tripled the build time. The build runs outside any subshell so
# a failure exits the script immediately.
IMAGE_TAG="upgrade-${RUN_ID}"
IMAGE="assayd-operator:${IMAGE_TAG}"
log "building HEAD operator image: ${IMAGE}"
docker build -t "${IMAGE}" -f Dockerfile . >/dev/null

# =============================================================================
# CLUSTER 1: TEST 1 (stale state) and TEST 2 (recovery)
# =============================================================================
if [ -z "${UPGRADE_TESTS:-}" ]; then

create_kind_cluster "${CLUSTER_1}" "${KUBECONFIG_1}" CLUSTER_1_CREATED --wait 120s

load_operator_image "${CLUSTER_1}"

# Pull the old chart to get its values-local.yaml
log "pulling chart ${CHART_OLD}"
helm pull "${CHART_REPO}" --version "${CHART_OLD}" --untar --untardir "${TMPDIR_RUN}"
OLD_CHART_DIR="${TMPDIR_RUN}/assayd"

# =============================================================================
# TEST 1: Upgrade from 0.4.1 WITHOUT CRD apply — defect should be REPORTED
# =============================================================================
log "TEST 1: upgrade from ${CHART_OLD} WITHOUT CRD apply step (rule 8: never silent)"

log "  installing chart ${CHART_OLD}"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade --install assayd "${CHART_REPO}" --version "${CHART_OLD}" \
  -f "${OLD_CHART_DIR}/values-local.yaml" \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_OLD} installed, operator running"

# Create a GATED test agent before upgrade
log "  creating gated agent for rule 8 test"
create_gated_agent "test-gated-1"

# Wait for the agent to be created and have some status (old operator)
for _ in $(seq 1 30); do
  if kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent test-gated-1 -o jsonpath='{.status.phase}' --request-timeout=10s 2>/dev/null | grep -q .; then
    break
  fi
  sleep 1
done

# Verify v0.4.1 Agent CRD lacks status.eval.passed
if crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 1 FAIL: v0.4.1 CRD has status.eval.passed — test logic error"
fi
log "  PASS: v0.4.1 CRD lacks status.eval.passed as expected"

# Upgrade to HEAD WITHOUT applying CRDs
log "  upgrading to HEAD without CRD apply"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --wait --timeout 5m >/dev/null

wait_for_deployment "assayd-system" "assayd-agent-operator"
log "  HEAD operator running"

# Check that EvalSuite CRD does NOT exist
if crd_exists "evalsuites.assayd.dev"; then
  die "TEST 1 FAIL: EvalSuite CRD exists after upgrade without apply — test logic error"
fi
log "  PASS: EvalSuite CRD absent as expected (helm upgrade did not create it)"

# Check Agent CRD still lacks status.eval.passed
if crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 1 FAIL: Agent CRD has status.eval.passed after upgrade without apply — test logic error"
fi
log "  PASS: Agent CRD still lacks status.eval.passed"

# Rule 8: the operator MUST REPORT the stale CRD
log "  waiting for GatesSkipped=True/EvalSuiteCRDAbsent (rule 8: never silent)"
if ! wait_for_condition_reason "test-gated-1" "GatesSkipped" "True" "EvalSuiteCRDAbsent" 60; then
  actual_status="$(get_condition "test-gated-1" "GatesSkipped" "status")"
  actual_reason="$(get_condition "test-gated-1" "GatesSkipped" "reason")"
  die "TEST 1 FAIL: gated Agent did not report GatesSkipped=True/EvalSuiteCRDAbsent (got status=${actual_status}, reason=${actual_reason})"
fi
log "  PASS: GatesSkipped=True/EvalSuiteCRDAbsent reported (rule 8 satisfied)"

log "  TEST 1 PASS"

# =============================================================================
# TEST 2: RECOVERY — apply CRDs after upgrade, trigger reconcile after TTL
# =============================================================================
log "TEST 2: recovery — apply CRDs after upgrade, trigger reconcile after TTL"

# RECOVERY: Apply CRDs
log "  applying HEAD CRDs (recovery step)"
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

# Verify CRDs established
wait_for_crd "evalsuites.assayd.dev" 30 || die "EvalSuite CRD not established"
log "  PASS: EvalSuite CRD established"

if ! crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 2 FAIL: Agent CRD lacks status.eval.passed after apply"
fi
log "  PASS: Agent CRD has status.eval.passed"

# Wait for the EvalSuite detector TTL to expire (30s) plus margin
log "  waiting for EvalSuite detector TTL to expire (${EVAL_SUITE_TTL}s + 5s margin)"
sleep $((EVAL_SUITE_TTL + 5))

# Trigger reconcile by annotating the Agent (no restart required)
log "  triggering reconcile by annotating the agent"
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s annotate agent test-gated-1 assayd.dev/crd-recovery="$(date +%s)" --overwrite >/dev/null

# Wait for the transition
log "  waiting for condition transition"
for _ in $(seq 1 60); do
  gp_status="$(get_condition "test-gated-1" "GatesPassed" "status")"
  gp_reason="$(get_condition "test-gated-1" "GatesPassed" "reason")"
  gs_reason="$(get_condition "test-gated-1" "GatesSkipped" "reason")"
  # Transition: GatesSkipped/EvalSuiteCRDAbsent clears, GatesPassed=False/EvalSuiteNotFound
  if [ -z "${gs_reason}" ] || [ "${gs_reason}" != "EvalSuiteCRDAbsent" ]; then
    if [ "${gp_status}" = "False" ] && [ "${gp_reason}" = "EvalSuiteNotFound" ]; then
      break
    fi
  fi
  sleep 1
done

# Assert the transition with ONE Agent read
log "  asserting healthy state (one read)"
assert_healthy_state "test-gated-1"

log "  TEST 2 PASS: recovery via CRD apply + reconcile trigger works (no restart required)"

# =============================================================================
# CLUSTER 2: TEST 3 (documented path)
# A fresh cluster avoids inheriting HEAD CRDs and assayd-run-default from CLUSTER 1.
# =============================================================================
# Delete CLUSTER 1 if it was created (and we ran tests 1-2)
if $CLUSTER_1_CREATED && ! $CLUSTER_1_DELETED; then
  log "deleting ${CLUSTER_1} (TESTs 1 and 2 are done)"
  delete_kind_cluster "${CLUSTER_1}" "${KUBECONFIG_1}" CLUSTER_1_DELETED
fi

log "creating second cluster for documented upgrade path test"
create_kind_cluster "${CLUSTER_2}" "${KUBECONFIG_2}" CLUSTER_2_CREATED --wait 120s

load_operator_image "${CLUSTER_2}"

# =============================================================================
# TEST 3: DOCUMENTED upgrade path — apply CRDs BEFORE helm upgrade
# This runs on a FRESH cluster with its own (old) CRDs.
# =============================================================================
log "TEST 3: documented upgrade path — apply CRDs BEFORE helm upgrade (fresh cluster)"

# Install v0.4.1 normally (its own CRDs)
log "  installing chart ${CHART_OLD}"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade --install assayd "${CHART_REPO}" --version "${CHART_OLD}" \
  -f "${OLD_CHART_DIR}/values-local.yaml" \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_OLD} installed"

# Create a gated agent BEFORE applying CRDs or upgrading
log "  creating gated agent before documented upgrade"
create_gated_agent "test-gated-3"

# Wait for the agent to have status
for _ in $(seq 1 30); do
  if kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent test-gated-3 -o jsonpath='{.status.phase}' --request-timeout=10s 2>/dev/null | grep -q .; then
    break
  fi
  sleep 1
done

# Assert the stale schema: EvalSuite CRD absent, Agent CRD lacks status.eval.passed
if crd_exists "evalsuites.assayd.dev"; then
  die "TEST 3 FAIL: EvalSuite CRD exists on fresh cluster with 0.4.1 — test logic error"
fi
log "  PASS: EvalSuite CRD absent (stale schema)"

if crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 3 FAIL: Agent CRD has status.eval.passed on fresh cluster with 0.4.1 — test logic error"
fi
log "  PASS: Agent CRD lacks status.eval.passed (stale schema)"

# DOCUMENTED PATH: Apply HEAD CRDs BEFORE helm upgrade
log "  applying HEAD CRDs (documented step, BEFORE upgrade)"
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

# Verify CRDs established
wait_for_crd "evalsuites.assayd.dev" 30 || die "EvalSuite CRD not established"
log "  PASS: EvalSuite CRD established"

if ! crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 3 FAIL: Agent CRD lacks status.eval.passed after apply"
fi
log "  PASS: Agent CRD now has status.eval.passed"

# Now upgrade to HEAD
log "  upgrading to HEAD (after CRD apply)"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --wait --timeout 5m >/dev/null

wait_for_deployment "assayd-system" "assayd-agent-operator"
log "  HEAD operator running"

# Trigger reconcile by annotating the Agent
log "  triggering reconcile by annotating the agent"
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s annotate agent test-gated-3 assayd.dev/upgraded="$(date +%s)" --overwrite >/dev/null

# Wait for the agent to be reconciled by HEAD operator
log "  waiting for HEAD operator to reconcile agent"
for _ in $(seq 1 90); do
  gp_status="$(get_condition "test-gated-3" "GatesPassed" "status")"
  gp_reason="$(get_condition "test-gated-3" "GatesPassed" "reason")"
  if [ "${gp_status}" = "False" ] && [ "${gp_reason}" = "EvalSuiteNotFound" ]; then
    break
  fi
  sleep 1
done

# Assert healthy state with ONE Agent read
log "  asserting healthy state (one read)"
assert_healthy_state "test-gated-3"

# Create an EvalSuite to prove CRD is working
log "  creating EvalSuite to verify CRD is functional"
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply -f - <<EOF
apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: test-suite
spec:
  dataset:
    cases:
      - id: test1
        message: "what is 2+2?"
        expect:
          contains: "4"
EOF
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get evalsuite test-suite >/dev/null 2>&1 || die "TEST 3 FAIL: EvalSuite not created"
log "  PASS: EvalSuite creation succeeded"

log "  TEST 3 PASS: documented upgrade path works correctly"

# =============================================================================
# CLUSTER 3: TEST 4 (smoke upgrade from 0.5.0)
# A fresh cluster avoids inheriting assayd-run-default from previous tests.
# =============================================================================
# Delete CLUSTER 2 if it was created
if $CLUSTER_2_CREATED && ! $CLUSTER_2_DELETED; then
  log "deleting ${CLUSTER_2} (TEST 3 is done)"
  delete_kind_cluster "${CLUSTER_2}" "${KUBECONFIG_2}" CLUSTER_2_DELETED
fi

log "creating third cluster for smoke upgrade test"
create_kind_cluster "${CLUSTER_3}" "${KUBECONFIG_3}" CLUSTER_3_CREATED --wait 120s

load_operator_image "${CLUSTER_3}"

# =============================================================================
# TEST 4: Smoke upgrade from 0.5.0 (which has both CRDs)
# =============================================================================
log "TEST 4: smoke upgrade from ${CHART_SMOKE} (fresh cluster)"

# Pull the smoke chart to get its values-local.yaml
log "  pulling chart ${CHART_SMOKE}"
helm pull "${CHART_REPO}" --version "${CHART_SMOKE}" --untar --untardir "${TMPDIR_RUN}/smoke"
SMOKE_CHART_DIR="${TMPDIR_RUN}/smoke/assayd"

# Install 0.5.0 normally (its own CRDs)
log "  installing chart ${CHART_SMOKE}"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade --install assayd "${CHART_REPO}" --version "${CHART_SMOKE}" \
  -f "${SMOKE_CHART_DIR}/values-local.yaml" \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_SMOKE} installed"

log "  upgrading to HEAD"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --wait --timeout 5m >/dev/null

wait_for_deployment "assayd-system" "assayd-agent-operator"
log "  HEAD operator running"

# Create ungated test agent AFTER upgrade to ensure HEAD reconciles it
log "  creating ungated agent after upgrade"
create_ungated_agent "test-smoke"

# Wait for initial reconcile
log "  waiting for initial reconcile"
wait_for_observed_generation "test-smoke" 60 || die "Agent never reconciled"

# Wait for workload to be created (not just observedGeneration)
log "  waiting for workload to be created"
wait_for_workload "test-smoke" 120 || die "Agent workload never created"

# Record initial state
INITIAL_GEN="$(get_generation "test-smoke")"
INITIAL_OBS="$(get_observed_generation "test-smoke")"
log "  initial: generation=${INITIAL_GEN}, observedGeneration=${INITIAL_OBS}"

# Make a spec edit to force a new reconcile (annotations don't bump generation)
log "  making spec edit to force reconcile"
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=10s patch agent test-smoke --type=merge -p '{"spec":{"runtime":{"replicas":2}}}' >/dev/null

# Wait for the new generation to be observed
log "  waiting for observedGeneration to match new generation"
wait_for_observed_generation "test-smoke" 60 || die "Agent did not reconcile after edit"

FINAL_GEN="$(get_generation "test-smoke")"
FINAL_OBS="$(get_observed_generation "test-smoke")"
log "  final: generation=${FINAL_GEN}, observedGeneration=${FINAL_OBS}"

if [ "${FINAL_GEN}" = "${INITIAL_GEN}" ]; then
  die "TEST 4 FAIL: spec edit did not bump generation"
fi
if [ "${FINAL_OBS}" != "${FINAL_GEN}" ]; then
  die "TEST 4 FAIL: observedGeneration (${FINAL_OBS}) != generation (${FINAL_GEN})"
fi
log "  PASS: observedGeneration matches generation after edit"

# The edit asked for two replicas: HEAD must carry it into the workload, not
# only acknowledge the generation.
log "  waiting for the Deployment to carry spec.replicas=2"
smoke_run_ns="assayd-run-$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" get agent test-smoke -o jsonpath='{.metadata.namespace}' --request-timeout=10s)"
replicas_ok=""
for _ in $(seq 1 120); do
  r=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n "${smoke_run_ns}" get deploy -l "assayd.dev/agent=test-smoke" \
    -o jsonpath='{.items[0].spec.replicas}' --request-timeout=10s 2>/dev/null) || true
  if [ "${r}" = "2" ]; then replicas_ok=1; break; fi
  sleep 1
done
[ -n "${replicas_ok}" ] || die "TEST 4 FAIL: the Deployment never reached spec.replicas=2 after the edit (last: ${r:-none})"
log "  PASS: the Deployment carries spec.replicas=2"

# Verify workload still exists after edit (not RunNamespaceUnavailable)
ready_reason="$(get_condition "test-smoke" "Ready" "reason")"
if [ "${ready_reason}" = "RunNamespaceUnavailable" ]; then
  die "TEST 4 FAIL: Agent reports RunNamespaceUnavailable after edit"
fi
log "  PASS: Agent not reporting RunNamespaceUnavailable"

# This is a WORKLOAD smoke test, not a gate test. The agent is ungated
# (no spec.gates), so it gets GatesSkipped=True/NoGatesDeclared per
# internal/controller/agent_controller.go:~2121. Verify the expected condition.
if ! assert_ungated_agent "test-smoke"; then
  die "TEST 4 FAIL: $(assert_ungated_agent "test-smoke" 2>&1)"
fi
log "  PASS: GatesSkipped=True/NoGatesDeclared (ungated agent)"

# The workload test above (spec.replicas=2 propagates to the Deployment) is
# what this test verifies. The gated upgrade path is exercised by TESTs 1-3.
log "  PASS: workload smoke upgrade completed"

# Clean up
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" delete agent test-smoke --ignore-not-found --timeout=30s --wait=false >/dev/null 2>&1

# =============================================================================
# TEST 5: PROD-PROFILE upgrade (2 replicas, maxUnavailable 100%) (#229)
# Reuses CLUSTER_3 since TEST 4 cleaned up its test resources.
# =============================================================================
log "TEST 5: prod-profile upgrade (2 replicas, maxUnavailable 100%)"

# Uninstall the TEST 4 release to start fresh with prod profile.
# Foreground wait; fail if it fails (do not ignore errors).
log "  uninstalling TEST 4 release"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" uninstall assayd --wait --timeout 2m >/dev/null

# Assert no operator pods from the previous release remain (bounded, one snapshot).
log "  verifying no leftover pods"
LEFTOVER_DEADLINE=$((SECONDS + 30))
leftover_ok=""
any_read_succeeded=""
while [ $SECONDS -lt $LEFTOVER_DEADLINE ]; do
  remaining=$((LEFTOVER_DEADLINE - SECONDS))
  [ $remaining -le 0 ] && break
  timeout=$((remaining < 10 ? remaining : 10))
  pods_json=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get pods \
    -l app.kubernetes.io/component=agent-operator,app.kubernetes.io/instance=assayd \
    -o json --request-timeout="${timeout}s" 2>/dev/null) || { sleep 1; continue; }
  any_read_succeeded=1
  pod_count=$(echo "${pods_json}" | jq '.items | length')
  if [ "${pod_count}" = "0" ]; then
    leftover_ok=1
    break
  fi
  sleep 1
done
if [ -z "${any_read_succeeded}" ]; then
  die "TEST 5 FAIL: could not verify cleanup: every pod read failed"
fi
if [ -z "${leftover_ok}" ]; then
  die "TEST 5 FAIL: leftover pods from TEST 4 still present after uninstall"
fi
log "  PASS: no leftover pods"

# Apply CRDs (required for HEAD install)
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" --request-timeout=30s apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

# Install HEAD with prod profile (2 replicas) using an OLDER image first.
# We need something to upgrade FROM. Use a modified tag to simulate old.
OLD_IMAGE_TAG="upgrade-${RUN_ID}-old"
OLD_IMAGE="assayd-operator:${OLD_IMAGE_TAG}"
log "  tagging image as old: ${OLD_IMAGE}"
docker tag "${IMAGE}" "${OLD_IMAGE}" >/dev/null
KUBECONFIG="${ACTIVE_KUBECONFIG}" kind load docker-image "${OLD_IMAGE}" --name "${CLUSTER_3}" >/dev/null

# Install WITHOUT --wait: Helm's Ready threshold for the operator is 0 (2 - 100%),
# so --wait can return with zero Ready Pods. Use the "2 pods, 1 Ready" poll as
# the install gate instead.
log "  installing HEAD with prod profile (2 replicas) using old image"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade --install assayd charts/assayd \
  --set profile=prod \
  --set operator.replicas=2 \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${OLD_IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --timeout 5m >/dev/null

# Wait for 2 pods with exactly 1 Ready (the leader). This is the install gate.
log "  waiting for initial state: 2 pods, 1 Ready"
INSTALL_DEADLINE=$((SECONDS + 180))  # 3 minutes
install_ok=""
while [ $SECONDS -lt $INSTALL_DEADLINE ]; do
  remaining=$((INSTALL_DEADLINE - SECONDS))
  [ $remaining -le 0 ] && break
  timeout=$((remaining < 10 ? remaining : 10))
  pods_json=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get pods \
    -l app.kubernetes.io/component=agent-operator,app.kubernetes.io/instance=assayd \
    -o json --request-timeout="${timeout}s" 2>/dev/null) || { sleep 1; continue; }
  # Count only non-terminating Pods: a terminating Pod cannot be the baseline
  # whose handoff this test exercises.
  pod_count=$(echo "${pods_json}" | jq '[.items[] | select(.metadata.deletionTimestamp == null)] | length')
  ready_count=$(echo "${pods_json}" | jq '[.items[] | select(.metadata.deletionTimestamp == null) | select(any(.status.conditions[]?; .type=="Ready" and .status=="True"))] | length')
  all_count=$(echo "${pods_json}" | jq '.items | length')
  if [ "${all_count}" = "2" ] && [ "${pod_count}" = "2" ] && [ "${ready_count}" = "1" ]; then
    # Recheck deadline before accepting success
    if [ $SECONDS -lt $INSTALL_DEADLINE ]; then
      install_ok=1
      break
    fi
  fi
  sleep 1
done
if [ -z "${install_ok}" ]; then
  die "TEST 5 FAIL: install did not reach 2 non-terminating pods with 1 Ready within deadline (got ${pod_count:-?} non-terminating of ${all_count:-?}, ${ready_count:-?} Ready)"
fi
log "  PASS: 2 pods running, 1 Ready (leader)"

# Record the CURRENT ReplicaSet's revision and hash for the old image
OLD_REV=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get deploy assayd-agent-operator \
  -o jsonpath='{.metadata.annotations.deployment\.kubernetes\.io/revision}' --request-timeout=10s)
OLD_HASH=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get rs \
  -l app.kubernetes.io/component=agent-operator,app.kubernetes.io/instance=assayd \
  -o jsonpath="{range .items[?(@.metadata.annotations.deployment\.kubernetes\.io/revision==\"${OLD_REV}\")]}{.metadata.labels.pod-template-hash}{end}" \
  --request-timeout=10s)
log "  old deployment revision: ${OLD_REV}, hash: ${OLD_HASH}"

# Upgrade to the NEW image (the "real" HEAD image)
# No --wait: Helm's Ready threshold for the operator is 0 (2 - 100%), so --wait
# can return with zero Ready Pods.
log "  upgrading to HEAD image"
helm --kubeconfig "${ACTIVE_KUBECONFIG}" upgrade assayd charts/assayd \
  --set profile=prod \
  --set operator.replicas=2 \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --timeout 5m >/dev/null

# Poll until revision changed AND new pod-template-hash is non-empty.
# The rollout can publish the new observedGeneration before it assigns the new
# revision, so we poll both together under a deadline.
log "  waiting for new revision and pod-template-hash"
REV_DEADLINE=$((SECONDS + 60))
NEW_REV=""
NEW_HASH=""
while [ $SECONDS -lt $REV_DEADLINE ]; do
  remaining=$((REV_DEADLINE - SECONDS))
  [ $remaining -le 0 ] && break
  timeout=$((remaining < 10 ? remaining : 10))
  deploy_json=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get deploy assayd-agent-operator \
    -o json --request-timeout="${timeout}s" 2>/dev/null) || { sleep 1; continue; }
  gen=$(echo "${deploy_json}" | jq -r '.metadata.generation // empty')
  obs=$(echo "${deploy_json}" | jq -r '.status.observedGeneration // empty')
  rev=$(echo "${deploy_json}" | jq -r '.metadata.annotations["deployment.kubernetes.io/revision"] // empty')
  if [ -n "${gen}" ] && [ "${gen}" = "${obs}" ] && [ -n "${rev}" ] && [ "${rev}" != "${OLD_REV}" ]; then
    # Get the new ReplicaSet's pod-template-hash (capped timeout)
    rs_remaining=$((REV_DEADLINE - SECONDS))
    [ $rs_remaining -le 0 ] && break
    rs_timeout=$((rs_remaining < 10 ? rs_remaining : 10))
    hash=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get rs \
      -l app.kubernetes.io/component=agent-operator,app.kubernetes.io/instance=assayd \
      -o jsonpath="{range .items[?(@.metadata.annotations.deployment\.kubernetes\.io/revision==\"${rev}\")]}{.metadata.labels.pod-template-hash}{end}" \
      --request-timeout="${rs_timeout}s" 2>/dev/null) || true
    if [ -n "${hash}" ]; then
      # Recheck deadline before accepting success
      if [ $SECONDS -lt $REV_DEADLINE ]; then
        NEW_REV="${rev}"
        NEW_HASH="${hash}"
        break
      fi
    fi
  fi
  sleep 1
done
if [ -z "${NEW_REV}" ] || [ -z "${NEW_HASH}" ]; then
  die "TEST 5 FAIL: new revision or hash not assigned within 60s (rev=${NEW_REV:-?}, hash=${NEW_HASH:-?})"
fi
log "  new deployment revision: ${NEW_REV}, hash: ${NEW_HASH}"

# Wait for upgrade to complete: exactly TWO NON-TERMINATING new Pods (no
# deletionTimestamp), exactly ONE of them Ready, and zero old Pods of ANY state
# (terminating included). A terminating new Pod must not count.
# Take ONE pod-list snapshot per iteration and derive every assertion from it,
# under a wall-clock deadline (rule 7).
log "  waiting for upgrade to complete (2 non-terminating new pods, 1 Ready, no old pods)"
UPGRADE_DEADLINE=$((SECONDS + 180))  # 3 minutes
upgrade_ok=""
while [ $SECONDS -lt $UPGRADE_DEADLINE ]; do
  remaining=$((UPGRADE_DEADLINE - SECONDS))
  [ $remaining -le 0 ] && break
  timeout=$((remaining < 10 ? remaining : 10))
  # Single snapshot: all assertions derive from this one read
  pods_json=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n assayd-system get pods \
    -l app.kubernetes.io/component=agent-operator,app.kubernetes.io/instance=assayd \
    -o json --request-timeout="${timeout}s" 2>/dev/null) || { sleep 1; continue; }

  # Derive all counts from the snapshot using jq:
  # - new_active: new-hash pods WITHOUT deletionTimestamp (non-terminating)
  # - new_active_ready: Ready among non-terminating new pods
  # - old_any: old-hash pods of ANY state (terminating included)
  new_active=$(echo "${pods_json}" | jq --arg h "${NEW_HASH}" \
    '[.items[] | select(.metadata.labels["pod-template-hash"] == $h and .metadata.deletionTimestamp == null)] | length')
  new_active_ready=$(echo "${pods_json}" | jq --arg h "${NEW_HASH}" \
    '[.items[] | select(.metadata.labels["pod-template-hash"] == $h and .metadata.deletionTimestamp == null) | .status.conditions[]? | select(.type=="Ready" and .status=="True")] | length')
  old_any=$(echo "${pods_json}" | jq --arg h "${NEW_HASH}" \
    '[.items[] | select(.metadata.labels["pod-template-hash"] != $h)] | length')

  if [ "${new_active}" = "2" ] && [ "${new_active_ready}" = "1" ] && [ "${old_any}" = "0" ]; then
    # Recheck deadline before accepting success
    if [ $SECONDS -lt $UPGRADE_DEADLINE ]; then
      upgrade_ok=1
      break
    fi
  fi
  sleep 1
done

if [ -z "${upgrade_ok}" ]; then
  # No extra GET: derive debug from last snapshot (already captured)
  log "  DEBUG: new_active=${new_active:-?}, new_active_ready=${new_active_ready:-?}, old_any=${old_any:-?}"
  die "TEST 5 FAIL: upgrade did not complete within deadline"
fi
log "  PASS: 2 non-terminating new pods, 1 Ready, no old pods"

log "  TEST 5 PASS: prod-profile upgrade completed without stall"

fi # older upgrade cases

# =============================================================================
# CLUSTERS 4 AND 5: TEST 6 (upgrade from 0.8.0 with gateway and tool binding, #288)
# =============================================================================
# Delete CLUSTER 3 if it was created
if $CLUSTER_3_CREATED && ! $CLUSTER_3_DELETED; then
  log "deleting ${CLUSTER_3} (TESTs 4 and 5 are done)"
  delete_kind_cluster "${CLUSTER_3}" "${KUBECONFIG_3}" CLUSTER_3_DELETED
fi

# Source lib.sh for gateway install helpers
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/lib.sh
source "${SCRIPT_DIR}/lib.sh"

log "building mcpserver image"
MCPSERVER_IMAGE="mcpserver:test-${RUN_ID}"
docker build -t "${MCPSERVER_IMAGE}" -f test/mcpserver/Dockerfile . >/dev/null

if [ "${UPGRADE_TESTS:-6}" = 6 ]; then
log "TEST 6: upgrade from ${CHART_080} with gateway and tool binding (#288)"

# Pull once by the OCI digest in the v0.8.0 release notes. Both the CRD
# comparison and the install use that same artifact, never a second tag lookup.
CHART_080_DIR="${TMPDIR_RUN}/080/assayd"
helm pull "${CHART_REPO}@${CHART_080_DIGEST}" --untar --untardir "${TMPDIR_RUN}/080"
assert_crds_only_add charts/assayd/crds "${CHART_080_DIR}/crds"
log "    PASS: checkout CRDs only add to v0.8.0's"

# Each leg must return its post-upgrade verdict, not just finish Helm.
VERIFIED_080_PATH=""
run_080_upgrade with
[ "${VERIFIED_080_PATH}" = with ] || die "TEST 6 FAIL: no post-upgrade verification for the with-apply branch"
# Re-run from a fresh v0.8.0 install: Helm never changes existing CRDs, so
# this branch must not inherit the CRD apply from the first upgrade.
log "deleting ${CLUSTER_4} (TEST 6 with CRD apply is done)"
delete_kind_cluster "${CLUSTER_4}" "${KUBECONFIG_4}" CLUSTER_4_DELETED
CLUSTER_4_CREATED=false
CLUSTER_4_DELETED=false
CLUSTER_4="assayd-upgrade-${RUN_ID}-5"
KUBECONFIG_4="${TMPDIR_RUN}/kubeconfig-5"
VERIFIED_080_PATH=""
run_080_upgrade without
[ "${VERIFIED_080_PATH}" = without ] || die "TEST 6 FAIL: no post-upgrade verification for the no-apply branch"
log "  Without CRD apply: same result with the v0.8.0 CRDs"
log "  TEST 6 PASS: both upgrades from v0.8.0 preserved the gated Agent and its tool policy"
fi # TEST 6

# =============================================================================
# CLUSTER 6: TEST 7 (upgrade from 0.9.0, then calls between Agents, #382, #394)
# =============================================================================
if [ "${UPGRADE_TESTS:-7}" = 7 ]; then
if $CLUSTER_4_CREATED && ! $CLUSTER_4_DELETED; then
  log "deleting ${CLUSTER_4} (TEST 6 is done)"
  delete_kind_cluster "${CLUSTER_4}" "${KUBECONFIG_4}" CLUSTER_4_DELETED
fi
CLUSTER_4_CREATED=false
CLUSTER_4_DELETED=false
CLUSTER_4="assayd-upgrade-${RUN_ID}-6"
KUBECONFIG_4="${TMPDIR_RUN}/kubeconfig-6"
UPGRADE_TEST="TEST 7"
log "TEST 7: upgrade from ${CHART_090} with two live Agents, then calls between them, then tools that v0.9.0 lost (#382, #394)"
CHART_090_DIR="${TMPDIR_RUN}/090/assayd"
helm pull "${CHART_REPO}@${CHART_090_DIGEST}" --untar --untardir "${TMPDIR_RUN}/090"
VERIFIED_090=""
VERIFIED_090_TOOLS=""
run_090_upgrade
[ "${VERIFIED_090}" = yes ] || die "TEST 7 FAIL: no post-upgrade verification"
[ "${VERIFIED_090_TOOLS}" = yes ] || die "TEST 7 FAIL: the Agent created again was not checked"
log "  TEST 7 PASS: the upgrade from v0.9.0 changed nothing, the called Agent then answered only the Agent it lists, and an Agent created again got its tools back"
fi # TEST 7

# =============================================================================
# CLUSTER 7: TEST 8 (upgrade from 0.9.0 with a rollback in place, #178)
# =============================================================================
if [ "${UPGRADE_TESTS:-8}" = 8 ]; then
if $CLUSTER_4_CREATED && ! $CLUSTER_4_DELETED; then
  log "deleting ${CLUSTER_4} (TEST 7 is done)"
  delete_kind_cluster "${CLUSTER_4}" "${KUBECONFIG_4}" CLUSTER_4_DELETED
fi
CLUSTER_4_CREATED=false
CLUSTER_4_DELETED=false
CLUSTER_4="assayd-upgrade-${RUN_ID}-7"
KUBECONFIG_4="${TMPDIR_RUN}/kubeconfig-7"
UPGRADE_TEST="TEST 8"
log "TEST 8: upgrade from ${CHART_090} with Agents already rolled back to revisions that HEAD would refuse (#178)"
CHART_090_DIR="${TMPDIR_RUN}/090/assayd"
[ -d "${CHART_090_DIR}" ] || helm pull "${CHART_REPO}@${CHART_090_DIGEST}" --untar --untardir "${TMPDIR_RUN}/090"
VERIFIED_ROLLBACK=""
run_rollback_upgrade
[ "${VERIFIED_ROLLBACK}" = yes ] || die "TEST 8 FAIL: no post-upgrade verification"
log "  TEST 8 PASS: the upgrade from v0.9.0 kept both rollbacks in place, and refused new ones to a revision with no recorded pass or with a changed Secret"
fi # TEST 8

# =============================================================================
# CLUSTER 8: TEST 9 (upgrade from 0.10.0 with revisions at the gate, #375)
# =============================================================================
if [ "${UPGRADE_TESTS:-9}" = 9 ]; then
if $CLUSTER_4_CREATED && ! $CLUSTER_4_DELETED; then
  log "deleting ${CLUSTER_4} (TEST 8 is done)"
  delete_kind_cluster "${CLUSTER_4}" "${KUBECONFIG_4}" CLUSTER_4_DELETED
fi
CLUSTER_4_CREATED=false
CLUSTER_4_DELETED=false
CLUSTER_4="assayd-upgrade-${RUN_ID}-8"
KUBECONFIG_4="${TMPDIR_RUN}/kubeconfig-8"
UPGRADE_TEST="TEST 9"
log "TEST 9: upgrade from ${CHART_0100} with revisions that wait at the gate and get their own tools (#375)"
CHART_0100_DIR="${TMPDIR_RUN}/0100/assayd"
helm pull "${CHART_REPO}@${CHART_0100_DIGEST}" --untar --untardir "${TMPDIR_RUN}/0100"
VERIFIED_0100=""
run_0100_upgrade
[ "${VERIFIED_0100}" = yes ] || die "TEST 9 FAIL: no post-upgrade verification"
log "  TEST 9 PASS: the upgrade from v0.10.0 changed no revision and no Pod, the revisions at the gate got their own tools and passed, and so did the first tool of an Agent that served without any"
fi # TEST 9

# =============================================================================
# Summary
# =============================================================================
echo ""
echo "========================================"
echo "All selected upgrade tests passed"
echo "========================================"
echo ""
if [ -z "${UPGRADE_TESTS:-}" ]; then
echo "TEST 1: Upgrade from ${CHART_OLD} WITHOUT CRD apply (cluster 1)"
echo "  - EvalSuite CRD absent as expected"
echo "  - Agent CRD lacks status.eval.passed"
echo "  - GatesSkipped=True/EvalSuiteCRDAbsent reported (rule 8)"
echo ""
echo "TEST 2: Recovery (apply CRDs after upgrade, trigger reconcile) (cluster 1)"
echo "  - Applied CRDs, waited for TTL (${EVAL_SUITE_TTL}s), annotated agent"
echo "  - Transitioned to healthy state (no restart required)"
echo "  - Verified in one Agent read: GatesSkipped absent, GatesPassed=False/EvalSuiteNotFound"
echo ""
echo "TEST 3: Documented upgrade path (apply CRDs BEFORE upgrade) (cluster 2)"
echo "  - Fresh cluster with stale schema"
echo "  - Applied CRDs BEFORE helm upgrade"
echo "  - GatesPassed=False/EvalSuiteNotFound (healthy state)"
echo "  - EvalSuite creation succeeded"
echo ""
echo "TEST 4: Smoke upgrade from ${CHART_SMOKE} (cluster 3)"
echo "  - Fresh cluster with clean install"
echo "  - Created agent AFTER upgrade"
echo "  - observedGeneration matched generation after spec edit"
echo "  - Workload created, not RunNamespaceUnavailable"
echo "  - spec.replicas=2 propagated to Deployment"
echo "  - GatesSkipped=True/NoGatesDeclared (ungated agent)"
echo ""
echo "TEST 5: Prod-profile upgrade (cluster 3, reused)"
echo "  - Installed with prod profile (2 replicas) and old image"
echo "  - Upgraded to HEAD image"
echo "  - All pods from new ReplicaSet, 1 Ready (leader)"
echo "  - No pods from old ReplicaSet remain"
echo "  - maxUnavailable 100% prevents upgrade stall (#229)"
echo ""
fi
if [ "${UPGRADE_TESTS:-6}" = 6 ]; then
echo "TEST 6: Upgrade from ${CHART_080} with gateway and gated Agent (clusters 4 and 5, #288)"
echo "  - Installed v0.8.0 by OCI digest"
echo "  - Gateway stack: Gateway API ${GWAPI_VERSION}, agentgateway ${AGW_VERSION}"
echo "  - Gateway returned keyed HTTP 200 with a completed task and anonymous HTTP 401 before and after each upgrade"
echo "  - HEAD repaired the deleted tool HTTPRoute; ToolPolicyApplied=True before and after upgrade"
echo "  - Checkout CRDs applied server-side, then Helm upgrade to HEAD"
echo "  - Same activeRevisionDigest, Deployment, Pods and tool policy, and running HEAD operator image"
echo "  - The tool answered before and after, under a Gateway-level Override policy"
echo "  - After opting in: only the Agent's ServiceAccount token was admitted to its tool route"
echo "  - Separate upgrade without CRD apply: same result with the v0.8.0 CRDs, which drop callerAuth"
echo ""
fi
if [ "${UPGRADE_TESTS:-7}" = 7 ]; then
echo "TEST 7: Upgrade from ${CHART_090} with two live Agents, one with callerAuth (cluster 6, #382)"
echo "  - Installed v0.9.0 by OCI digest; applied the checkout CRDs, then Helm upgrade to HEAD"
echo "  - Same revisions, Deployments, Pods, routes and policies, and no AgentCallersApplied"
echo "  - HEAD repaired both Agents' deleted tool HTTPRoutes and changed nothing else"
echo "  - With spec.agents and agentCallers set, from a copy of the caller's Pod: 403 while another Agent was listed, answered once it was listed"
echo "  - The called Agent's policy does not pass the token on. That none arrives is shown by the e2e suite, not here"
echo "  - Its token for its tools, for another Agent and for the API server, and no token: 401. API-key callers were still served"
echo "  - With the v0.9.0 chart back, an Agent deleted and created again had no tools; after the upgrade its tool answered, with no edit (#394)"
echo ""
fi
if [ "${UPGRADE_TESTS:-8}" = 8 ]; then
echo "TEST 8: Upgrade from ${CHART_090} with two rollbacks in place (cluster 7, #178)"
echo "  - Two gated Agents, each with an earlier revision that no suite evaluated"
echo "  - One already pinned to it: still served after the upgrade, on the same Deployment and Pods"
echo "  - An Agent with no gate, already pinned to a revision whose Secret has changed since: the same, and then a new pin to it was refused"
echo "  - A new pin to the other's: refused, with the reason and both ways out, and the active revision kept serving"
echo "  - With spec.gates removed, as the refusal advises: the same pin was served"
echo "  - No calls are sent here. The e2e suite sends them through a rollback"
echo ""
fi
if [ "${UPGRADE_TESTS:-9}" = 9 ]; then
echo "TEST 9: Upgrade from ${CHART_0100} with revisions at the gate (cluster 8, #375, #410)"
echo "  - Installed v0.10.0 by OCI digest; applied the checkout CRDs, then Helm upgrade to HEAD"
echo "  - A first revision that waited, and a serving one whose next one waited and added a tool"
echo "  - Another Agent that served without any tool, on the checkout's responder"
echo "  - Same revisions, Deployments and Pods, and the serving revisions' routes and policies unchanged"
echo "  - HEAD gave both waiting revisions their own tools, which answered at their addresses"
echo "  - Once their suite existed, both passed and served on the Pods they had waited with"
echo "  - Their cases use no tool. The e2e suite runs evals that call one"
echo "  - HEAD kept that the third Agent's revision has no tools. Its first tool then failed its evals with the wrong list, while that revision answered, and passed and served with the right one"
echo ""
fi
}

# Source guard: when sourced for testing, only define functions; when run
# directly, execute main.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
