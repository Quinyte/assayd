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
# --kubeconfig to EVERY kind and kubectl call. It records the caller's default
# kubeconfig hash at start and fails if it changed at the end.

# --- Globals (declared here, initialized by init_config inside main) --------
# When sourcing for tests, callers may pre-set these before calling helpers.
# Use ${VAR:-default} to avoid overwriting caller values on source.
RUN_ID="${RUN_ID:-}"
CLUSTER_1="${CLUSTER_1:-}" CLUSTER_2="${CLUSTER_2:-}" CLUSTER_3="${CLUSTER_3:-}"
KUBECONFIG_1="${KUBECONFIG_1:-}" KUBECONFIG_2="${KUBECONFIG_2:-}" KUBECONFIG_3="${KUBECONFIG_3:-}"
TMPDIR_RUN="${TMPDIR_RUN:-}"
CALLER_KUBECONFIG="${CALLER_KUBECONFIG:-}" CALLER_KUBECONFIG_HASH="${CALLER_KUBECONFIG_HASH:-}"
ACTIVE_KUBECONFIG="${ACTIVE_KUBECONFIG:-}"
CLUSTER_1_CREATED="${CLUSTER_1_CREATED:-false}" CLUSTER_2_CREATED="${CLUSTER_2_CREATED:-false}" CLUSTER_3_CREATED="${CLUSTER_3_CREATED:-false}"
CLUSTER_1_DELETED="${CLUSTER_1_DELETED:-false}" CLUSTER_2_DELETED="${CLUSTER_2_DELETED:-false}" CLUSTER_3_DELETED="${CLUSTER_3_DELETED:-false}"
FAILED_DELETES="${FAILED_DELETES:-}"

# Constants (safe to set at source time).
CHART_OLD="0.4.1"
CHART_SMOKE="0.5.0"
CHART_REPO="oci://ghcr.io/quinyte/charts/assayd"
EVAL_SUITE_TTL=30

# init_config initializes run-specific state. Called by main(), not at source.
init_config() {
  RUN_ID="$(date +%s)-$$"
  CLUSTER_1="assayd-upgrade-${RUN_ID}-1"
  CLUSTER_2="assayd-upgrade-${RUN_ID}-2"
  CLUSTER_3="assayd-upgrade-${RUN_ID}-3"

  # B6c: Create the state directory atomically with mktemp -d to prevent symlink
  # attacks. The fixed path was racy: a symlink at the target could redirect
  # writes to an attacker-controlled location.
  TMPDIR_RUN=$(mktemp -d "${TMPDIR:-/tmp}/assayd-upgrade-${RUN_ID}-XXXXXX")
  KUBECONFIG_1="${TMPDIR_RUN}/kubeconfig-1"
  KUBECONFIG_2="${TMPDIR_RUN}/kubeconfig-2"
  KUBECONFIG_3="${TMPDIR_RUN}/kubeconfig-3"

  # Record the caller's default kubeconfig hash/mtime for safety check.
  CALLER_KUBECONFIG="${KUBECONFIG:-${HOME}/.kube/config}"
  CALLER_KUBECONFIG_HASH=""
  if [ -f "${CALLER_KUBECONFIG}" ]; then
    CALLER_KUBECONFIG_HASH=$(shasum -a 256 "${CALLER_KUBECONFIG}" | awk '{print $1}')
  fi

  ACTIVE_KUBECONFIG=""
  CLUSTER_1_CREATED=false CLUSTER_2_CREATED=false CLUSTER_3_CREATED=false
  CLUSTER_1_DELETED=false CLUSTER_2_DELETED=false CLUSTER_3_DELETED=false
  FAILED_DELETES=""
}

# --- Cleanup -----------------------------------------------------------------
cleanup() {
  local exit_code=$?
  if [ "${KEEP:-0}" = "1" ]; then
    # Report only clusters that were created and not deleted.
    local survivors=""
    if $CLUSTER_1_CREATED && ! $CLUSTER_1_DELETED; then
      survivors+="    CLUSTER_1=${CLUSTER_1} KUBECONFIG_1=${KUBECONFIG_1}\n"
    fi
    if $CLUSTER_2_CREATED && ! $CLUSTER_2_DELETED; then
      survivors+="    CLUSTER_2=${CLUSTER_2} KUBECONFIG_2=${KUBECONFIG_2}\n"
    fi
    if $CLUSTER_3_CREATED && ! $CLUSTER_3_DELETED; then
      survivors+="    CLUSTER_3=${CLUSTER_3} KUBECONFIG_3=${KUBECONFIG_3}\n"
    fi
    if [ -n "${survivors}" ]; then
      echo "==> KEEP=1: surviving clusters and kubeconfigs kept"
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
  echo "==> cleanup: deleting clusters this run created"
  # Only clusters this run created are deleted, so a failure before
  # provisioning (e.g. the image build) touches no cluster. Pass --kubeconfig
  # to each delete to avoid touching the caller's config.
  if $CLUSTER_1_CREATED; then kind delete cluster --name "${CLUSTER_1}" --kubeconfig "${KUBECONFIG_1}" >/dev/null 2>&1 || true; fi
  if $CLUSTER_2_CREATED; then kind delete cluster --name "${CLUSTER_2}" --kubeconfig "${KUBECONFIG_2}" >/dev/null 2>&1 || true; fi
  if $CLUSTER_3_CREATED; then kind delete cluster --name "${CLUSTER_3}" --kubeconfig "${KUBECONFIG_3}" >/dev/null 2>&1 || true; fi
  rm -rf "${TMPDIR_RUN}"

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
    name=$(kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" -n "${ns}" get deploy -o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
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
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" apply -f - <<EOF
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
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" apply -f - <<EOF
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

# create_kind_cluster creates a kind cluster with the given name and kubeconfig.
# IMPORTANT: Passes --kubeconfig to kind create to avoid writing to caller's config.
# Arguments: $1=cluster, $2=kubeconfig, $3=created_flag_var (name of variable to set)
create_kind_cluster() {
  local cluster="$1" kubeconfig="$2" created_var="$3"
  log "creating kind cluster ${cluster}"
  # Pass --kubeconfig to kind create cluster to write directly to our private file.
  kind create cluster --name "${cluster}" --kubeconfig "${kubeconfig}" --wait 120s >/dev/null
  # Mark creation immediately after kind create succeeds, before any check that
  # might fail. This ensures KEEP=1 reports the cluster even if cluster-info fails.
  printf -v "${created_var}" '%s' 'true'
  # Set the active kubeconfig for subsequent kubectl/helm calls.
  ACTIVE_KUBECONFIG="${kubeconfig}"
  kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" cluster-info >/dev/null 2>&1 || die "cluster ${cluster} is not reachable"
}

# load_operator_image loads an already-built operator image into kind.
# Arguments: $1=cluster name
# Requires: IMAGE (global, set by main before first cluster)
load_operator_image() {
  local cluster="$1"
  log "loading ${IMAGE} into kind cluster ${cluster}"
  kind load docker-image "${IMAGE}" --name "${cluster}" >/dev/null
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

create_kind_cluster "${CLUSTER_1}" "${KUBECONFIG_1}" CLUSTER_1_CREATED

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" annotate agent test-gated-1 assayd.dev/crd-recovery="$(date +%s)" --overwrite >/dev/null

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

log "creating second cluster for documented upgrade path test"
# One cluster at a time: three concurrent kind clusters starve a CI runner
# (measured: chart 0.5.0's operator never became Available on cluster 3).
log "deleting ${CLUSTER_1} (TESTs 1 and 2 are done)"
if kind delete cluster --name "${CLUSTER_1}" --kubeconfig "${KUBECONFIG_1}" >/dev/null 2>&1; then
  CLUSTER_1_DELETED=true
else
  FAILED_DELETES+="      ${CLUSTER_1}\n"
fi
create_kind_cluster "${CLUSTER_2}" "${KUBECONFIG_2}" CLUSTER_2_CREATED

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" annotate agent test-gated-3 assayd.dev/upgraded="$(date +%s)" --overwrite >/dev/null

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" apply -f - <<EOF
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

log "creating third cluster for smoke upgrade test"
log "deleting ${CLUSTER_2} (TEST 3 is done)"
if kind delete cluster --name "${CLUSTER_2}" --kubeconfig "${KUBECONFIG_2}" >/dev/null 2>&1; then
  CLUSTER_2_DELETED=true
else
  FAILED_DELETES+="      ${CLUSTER_2}\n"
fi
create_kind_cluster "${CLUSTER_3}" "${KUBECONFIG_3}" CLUSTER_3_CREATED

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" patch agent test-smoke --type=merge -p '{"spec":{"runtime":{"replicas":2}}}' >/dev/null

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
kubectl --kubeconfig "${ACTIVE_KUBECONFIG}" apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

# Install HEAD with prod profile (2 replicas) using an OLDER image first.
# We need something to upgrade FROM. Use a modified tag to simulate old.
OLD_IMAGE_TAG="upgrade-${RUN_ID}-old"
OLD_IMAGE="assayd-operator:${OLD_IMAGE_TAG}"
log "  tagging image as old: ${OLD_IMAGE}"
docker tag "${IMAGE}" "${OLD_IMAGE}" >/dev/null
kind load docker-image "${OLD_IMAGE}" --name "${CLUSTER_3}" >/dev/null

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

# =============================================================================
# Summary
# =============================================================================
echo ""
echo "========================================"
echo "All upgrade tests passed"
echo "========================================"
echo ""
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
}

# Source guard: when sourced for testing, only define functions; when run
# directly, execute main.
if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
