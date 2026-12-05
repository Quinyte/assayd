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
#   4. Smoke upgrade from 0.5.0 (which has both CRDs) completes without issues.
#
# TEST 3 runs on a separate cluster because TEST 2's teardown leaves
# assayd-run-default and HEAD CRDs, which would make TEST 3's install inherit
# the wrong schema and cause RunNamespaceUnavailable/NotCreatedByOperator.
#
# It runs against kind clusters it creates and deletes on exit. kind is chosen
# over k3d because upgrade tests do not need the registry wiring responder tests
# need, and kind setup is simpler for this single-purpose script.
set -euo pipefail

# --- Configuration -----------------------------------------------------------
RUN_ID="$(date +%s)-$$"
CLUSTER_1="assayd-upgrade-${RUN_ID}-1"
CLUSTER_2="assayd-upgrade-${RUN_ID}-2"
TMPDIR_RUN="/tmp/assayd-upgrade-${RUN_ID}"

# Chart versions. 0.4.1 has status.auth and status.eval, but lacks the newer
# status.eval subfields (passed[], blocked, blockedFor, etc.). It has no
# EvalSuite CRD. 0.5.0 has both CRDs with all current fields.
CHART_OLD="0.4.1"
CHART_SMOKE="0.5.0"
CHART_REPO="oci://ghcr.io/quinyte/charts/assayd"

# TTL for the EvalSuite detector cache (matches DefaultEvalRecordCheckTTL).
# The detector refreshes on a CALL after this TTL, not on a timer.
EVAL_SUITE_TTL=30

# Kubeconfigs, isolated from the shared default.
KUBECONFIG_1="$(mktemp "${TMPDIR:-/tmp}/assayd-upgrade-kubeconfig-1.XXXXXX")"
KUBECONFIG_2="$(mktemp "${TMPDIR:-/tmp}/assayd-upgrade-kubeconfig-2.XXXXXX")"

# --- Cleanup -----------------------------------------------------------------
cleanup() {
  local exit_code=$?
  if [ "${KEEP:-0}" = "1" ]; then
    echo "==> KEEP=1: clusters and kubeconfigs kept"
    echo "    CLUSTER_1=${CLUSTER_1} KUBECONFIG_1=${KUBECONFIG_1}"
    echo "    CLUSTER_2=${CLUSTER_2} KUBECONFIG_2=${KUBECONFIG_2}"
    return
  fi
  echo "==> cleanup: deleting clusters"
  kind delete cluster --name "${CLUSTER_1}" >/dev/null 2>&1 || true
  kind delete cluster --name "${CLUSTER_2}" >/dev/null 2>&1 || true
  rm -f "${KUBECONFIG_1}" "${KUBECONFIG_2}"
  rm -rf "${TMPDIR_RUN}"
  exit "${exit_code}"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# --- Helpers -----------------------------------------------------------------
log() { echo "==> $*"; }
die() { echo "ERROR: $*" >&2; exit 1; }

# wait_for_deployment waits for a deployment to be available.
wait_for_deployment() {
  local ns="$1" name="$2" timeout="${3:-180}"
  kubectl -n "${ns}" rollout status "deploy/${name}" --timeout="${timeout}s" >/dev/null
}

# wait_for_any_deployment waits for any deployment in namespace to be available.
wait_for_any_deployment() {
  local ns="$1" timeout="${2:-180}"
  local name
  for _ in $(seq 1 "${timeout}"); do
    name=$(kubectl -n "${ns}" get deploy -o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
    if [ -n "${name}" ]; then
      if kubectl -n "${ns}" rollout status "deploy/${name}" --timeout=1s >/dev/null 2>&1; then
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
  kubectl wait --for=condition=Established "crd/${crd}" --timeout="${timeout}s" >/dev/null 2>&1
}

# crd_exists checks if a CRD exists, distinguishing NotFound from API errors.
crd_exists() {
  local crd="$1"
  local output
  if output=$(kubectl get "crd/${crd}" -o name --request-timeout=10s 2>&1); then
    return 0  # exists
  elif echo "${output}" | grep -q "NotFound"; then
    return 1  # NotFound
  else
    die "API error checking CRD ${crd}: ${output}"
  fi
}

# crd_has_field checks if a CRD's schema has a specific field path.
# Usage: crd_has_field agents.assayd.dev status.eval.passed
crd_has_field() {
  local crd="$1" field_path="$2"
  local jq_path
  # Convert dotted path to jsonpath: status.eval.passed -> .properties.status.properties.eval.properties.passed
  jq_path="${field_path//./.properties.}"
  jq_path=".properties.${jq_path}"
  kubectl get "crd/${crd}" -o jsonpath="{.spec.versions[0].schema.openAPIV3Schema${jq_path}}" --request-timeout=10s 2>/dev/null | grep -q .
}

# create_gated_agent creates a GATED Agent (with spec.gates) for testing conditions.
create_gated_agent() {
  local name="$1" ns="${2:-default}"
  local pause_image="gcr.io/google-containers/pause@sha256:1ff6c18fbef2045af6b9c16bf034cc421a29027b800e4f9b68ae9b1cb3e9ae07"
  kubectl apply -f - <<EOF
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
  kubectl apply -f - <<EOF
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
  kubectl get agent "${name}" -o jsonpath="{.status.conditions[?(@.type=='${condition}')].${field}}" --request-timeout=10s 2>/dev/null || echo ""
}

# get_observed_generation gets the observedGeneration from an Agent.
get_observed_generation() {
  local name="$1"
  kubectl get agent "${name}" -o jsonpath='{.status.observedGeneration}' --request-timeout=10s 2>/dev/null || echo ""
}

# get_generation gets the generation from an Agent.
get_generation() {
  local name="$1"
  kubectl get agent "${name}" -o jsonpath='{.metadata.generation}' --request-timeout=10s 2>/dev/null || echo ""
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
  if ! json=$(kubectl get agent "${name}" -o json --request-timeout=10s 2>&1); then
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

# create_kind_cluster creates a kind cluster with the given name and kubeconfig.
create_kind_cluster() {
  local cluster="$1" kubeconfig="$2"
  log "creating kind cluster ${cluster}"
  kind create cluster --name "${cluster}" --wait 120s >/dev/null
  kind export kubeconfig --name "${cluster}" --kubeconfig "${kubeconfig}" >/dev/null
  export KUBECONFIG="${kubeconfig}"
  kubectl cluster-info >/dev/null 2>&1 || die "cluster ${cluster} is not reachable"
}

# load_head_image builds and loads the HEAD operator image into kind.
load_head_image() {
  local cluster="$1" tag="$2"
  local image="assayd-operator:${tag}"
  
  log "building HEAD operator image"
  docker build -t "${image}" -f Dockerfile . >/dev/null
  
  log "loading image into kind"
  kind load docker-image "${image}" --name "${cluster}" >/dev/null
}

# --- Check prerequisites -----------------------------------------------------
command -v kind >/dev/null || die "kind is not installed"
command -v helm >/dev/null || die "helm is not installed"
command -v docker >/dev/null || die "docker is not installed"
command -v jq >/dev/null || die "jq is not installed"

mkdir -p "${TMPDIR_RUN}"

log "verifying chart versions exist in OCI registry"
helm show chart "${CHART_REPO}" --version "${CHART_OLD}" >/dev/null 2>&1 \
  || die "chart version ${CHART_OLD} not found in ${CHART_REPO}"
helm show chart "${CHART_REPO}" --version "${CHART_SMOKE}" >/dev/null 2>&1 \
  || die "chart version ${CHART_SMOKE} not found in ${CHART_REPO}"

# =============================================================================
# CLUSTER 1: TEST 1 (stale state) and TEST 2 (recovery)
# =============================================================================

create_kind_cluster "${CLUSTER_1}" "${KUBECONFIG_1}"

IMAGE_TAG_1="upgrade-${RUN_ID}-1"
load_head_image "${CLUSTER_1}" "${IMAGE_TAG_1}"

# Pull the old chart to get its values-local.yaml
log "pulling chart ${CHART_OLD}"
helm pull "${CHART_REPO}" --version "${CHART_OLD}" --untar --untardir "${TMPDIR_RUN}"
OLD_CHART_DIR="${TMPDIR_RUN}/assayd"

# =============================================================================
# TEST 1: Upgrade from 0.4.1 WITHOUT CRD apply — defect should be REPORTED
# =============================================================================
log "TEST 1: upgrade from ${CHART_OLD} WITHOUT CRD apply step (rule 8: never silent)"

log "  installing chart ${CHART_OLD}"
helm upgrade --install assayd "${CHART_REPO}" --version "${CHART_OLD}" \
  -f "${OLD_CHART_DIR}/values-local.yaml" \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_OLD} installed, operator running"

# Create a GATED test agent before upgrade
log "  creating gated agent for rule 8 test"
create_gated_agent "test-gated-1"

# Wait for the agent to be created and have some status (old operator)
for _ in $(seq 1 30); do
  if kubectl get agent test-gated-1 -o jsonpath='{.status.phase}' --request-timeout=10s 2>/dev/null | grep -q .; then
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
helm upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG_1}" \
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
kubectl apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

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
kubectl annotate agent test-gated-1 assayd.dev/crd-recovery="$(date +%s)" --overwrite >/dev/null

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
# CLUSTER 2: TEST 3 (documented path) and TEST 4 (smoke)
# A fresh cluster avoids inheriting HEAD CRDs and assayd-run-default from CLUSTER 1.
# =============================================================================

log "creating second cluster for documented upgrade path test"
create_kind_cluster "${CLUSTER_2}" "${KUBECONFIG_2}"

IMAGE_TAG_2="upgrade-${RUN_ID}-2"
load_head_image "${CLUSTER_2}" "${IMAGE_TAG_2}"

# =============================================================================
# TEST 3: DOCUMENTED upgrade path — apply CRDs BEFORE helm upgrade
# This runs on a FRESH cluster with its own (old) CRDs.
# =============================================================================
log "TEST 3: documented upgrade path — apply CRDs BEFORE helm upgrade (fresh cluster)"

# Install v0.4.1 normally (its own CRDs)
log "  installing chart ${CHART_OLD}"
helm upgrade --install assayd "${CHART_REPO}" --version "${CHART_OLD}" \
  -f "${OLD_CHART_DIR}/values-local.yaml" \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_OLD} installed"

# Create a gated agent BEFORE applying CRDs or upgrading
log "  creating gated agent before documented upgrade"
create_gated_agent "test-gated-3"

# Wait for the agent to have status
for _ in $(seq 1 30); do
  if kubectl get agent test-gated-3 -o jsonpath='{.status.phase}' --request-timeout=10s 2>/dev/null | grep -q .; then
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
kubectl apply --server-side --force-conflicts -f charts/assayd/crds/ >/dev/null

# Verify CRDs established
wait_for_crd "evalsuites.assayd.dev" 30 || die "EvalSuite CRD not established"
log "  PASS: EvalSuite CRD established"

if ! crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 3 FAIL: Agent CRD lacks status.eval.passed after apply"
fi
log "  PASS: Agent CRD now has status.eval.passed"

# Now upgrade to HEAD
log "  upgrading to HEAD (after CRD apply)"
helm upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG_2}" \
  --set operator.image.pullPolicy=Never \
  --wait --timeout 5m >/dev/null

wait_for_deployment "assayd-system" "assayd-agent-operator"
log "  HEAD operator running"

# Trigger reconcile by annotating the Agent
log "  triggering reconcile by annotating the agent"
kubectl annotate agent test-gated-3 assayd.dev/upgraded="$(date +%s)" --overwrite >/dev/null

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
kubectl apply -f - <<EOF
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
kubectl get evalsuite test-suite >/dev/null 2>&1 || die "TEST 3 FAIL: EvalSuite not created"
log "  PASS: EvalSuite creation succeeded"

log "  TEST 3 PASS: documented upgrade path works correctly"

# Clean up for TEST 4
kubectl delete agent test-gated-3 --ignore-not-found --timeout=30s --wait=false >/dev/null 2>&1
kubectl delete evalsuite test-suite --ignore-not-found --timeout=30s --wait=false >/dev/null 2>&1
helm uninstall assayd --wait >/dev/null 2>&1 || true

# Wait for namespace to terminate
for _ in $(seq 1 60); do
  if ! kubectl get ns assayd-system >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

# =============================================================================
# TEST 4: Smoke upgrade from 0.5.0 (which has both CRDs)
# =============================================================================
log "TEST 4: smoke upgrade from ${CHART_SMOKE}"

# Pull the smoke chart to get its values-local.yaml
log "  pulling chart ${CHART_SMOKE}"
helm pull "${CHART_REPO}" --version "${CHART_SMOKE}" --untar --untardir "${TMPDIR_RUN}/smoke"
SMOKE_CHART_DIR="${TMPDIR_RUN}/smoke/assayd"

# CRDs are already applied from TEST 3. Use --skip-crds to avoid conflicts.
log "  installing chart ${CHART_SMOKE} (with --skip-crds)"
helm upgrade --install assayd "${CHART_REPO}" --version "${CHART_SMOKE}" \
  -f "${SMOKE_CHART_DIR}/values-local.yaml" \
  --skip-crds \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_SMOKE} installed"

log "  upgrading to HEAD"
helm upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG_2}" \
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

# Record initial state
INITIAL_GEN="$(get_generation "test-smoke")"
INITIAL_OBS="$(get_observed_generation "test-smoke")"
log "  initial: generation=${INITIAL_GEN}, observedGeneration=${INITIAL_OBS}"

# Make a spec edit to force a new reconcile (annotations don't bump generation)
log "  making spec edit to force reconcile"
kubectl patch agent test-smoke --type=merge -p '{"spec":{"runtime":{"replicas":2}}}' >/dev/null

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

# Verify no CRD-related issues
reason="$(get_condition "test-smoke" "GatesSkipped" "reason")"
if [ "${reason}" = "EvalSuiteCRDAbsent" ] || [ "${reason}" = "EvalRecordNotKept" ] || [ "${reason}" = "EvalRecordUnverifiable" ]; then
  die "TEST 4 FAIL: Agent shows CRD-stale condition after smoke upgrade: ${reason}"
fi
log "  PASS: smoke upgrade completed without CRD-stale conditions (GatesSkipped reason=${reason})"

# Clean up
kubectl delete agent test-smoke --ignore-not-found --timeout=30s --wait=false >/dev/null 2>&1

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
echo "TEST 4: Smoke upgrade from ${CHART_SMOKE} (cluster 2)"
echo "  - Created agent AFTER upgrade"
echo "  - observedGeneration matched generation after spec edit"
echo "  - No CRD-stale conditions"
echo ""
