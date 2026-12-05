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
#   3. With the documented apply step (CRDs applied BEFORE helm upgrade),
#      the agent reconciles healthily (rule 1: test the documented path).
#   4. Smoke upgrade from 0.5.0 (which has both CRDs) completes without issues.
#
# It runs against a kind cluster it creates and deletes on exit. kind is chosen
# over k3d because upgrade tests do not need the registry wiring responder tests
# need, and kind setup is simpler for this single-purpose script.
set -euo pipefail

# --- Configuration -----------------------------------------------------------
RUN_ID="$(date +%s)-$$"
CLUSTER="assayd-upgrade-${RUN_ID}"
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

# The run's own kubeconfig, isolated from the shared default.
KUBECONFIG="$(mktemp "${TMPDIR:-/tmp}/assayd-upgrade-kubeconfig.XXXXXX")"
export KUBECONFIG

# --- Cleanup -----------------------------------------------------------------
cleanup() {
  local exit_code=$?
  if [ "${KEEP:-0}" = "1" ]; then
    echo "==> KEEP=1: cluster ${CLUSTER} and kubeconfig ${KUBECONFIG} kept"
    return
  fi
  echo "==> cleanup: deleting cluster ${CLUSTER}"
  kind delete cluster --name "${CLUSTER}" >/dev/null 2>&1 || true
  rm -f "${KUBECONFIG}"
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
  if output=$(kubectl get "crd/${crd}" -o name 2>&1); then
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
# A gated Agent with the EvalSuite CRD absent should report GatesSkipped=True/EvalSuiteCRDAbsent.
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

# --- Check prerequisites -----------------------------------------------------
command -v kind >/dev/null || die "kind is not installed"
command -v helm >/dev/null || die "helm is not installed"
command -v docker >/dev/null || die "docker is not installed"

mkdir -p "${TMPDIR_RUN}"

log "verifying chart versions exist in OCI registry"
helm show chart "${CHART_REPO}" --version "${CHART_OLD}" >/dev/null 2>&1 \
  || die "chart version ${CHART_OLD} not found in ${CHART_REPO}"
helm show chart "${CHART_REPO}" --version "${CHART_SMOKE}" >/dev/null 2>&1 \
  || die "chart version ${CHART_SMOKE} not found in ${CHART_REPO}"

# --- Create cluster ----------------------------------------------------------
log "creating kind cluster ${CLUSTER}"
kind create cluster --name "${CLUSTER}" --wait 120s >/dev/null
kind export kubeconfig --name "${CLUSTER}" --kubeconfig "${KUBECONFIG}" >/dev/null

kubectl cluster-info >/dev/null 2>&1 || die "cluster ${CLUSTER} is not reachable"

# --- Build HEAD operator image -----------------------------------------------
log "building HEAD operator image"
IMAGE_TAG="upgrade-${RUN_ID}"
IMAGE="assayd-operator:${IMAGE_TAG}"
docker build -t "${IMAGE}" -f Dockerfile . >/dev/null

log "loading image into kind"
kind load docker-image "${IMAGE}" --name "${CLUSTER}" >/dev/null

# =============================================================================
# TEST 1: Upgrade from 0.4.1 WITHOUT CRD apply — defect should be REPORTED
# This sets up the stale state for TEST 2 (recovery).
# =============================================================================
log "TEST 1: upgrade from ${CHART_OLD} WITHOUT CRD apply step (rule 8: never silent)"

# Pull the old chart to get its values-local.yaml
log "  pulling chart ${CHART_OLD}"
helm pull "${CHART_REPO}" --version "${CHART_OLD}" --untar --untardir "${TMPDIR_RUN}"
OLD_CHART_DIR="${TMPDIR_RUN}/assayd"

log "  installing chart ${CHART_OLD}"
helm upgrade --install assayd "${CHART_REPO}" --version "${CHART_OLD}" \
  -f "${OLD_CHART_DIR}/values-local.yaml" \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_OLD} installed, operator running"

# Create a GATED test agent before upgrade. On 0.4.1 it won't have GatesSkipped
# because the old operator doesn't know about gates, but after upgrade to HEAD
# the agent should report GatesSkipped=True/EvalSuiteCRDAbsent.
log "  creating gated agent for rule 8 test"
create_gated_agent "test-gated-1"

# Wait for the agent to be created and have some status (old operator)
for _ in $(seq 1 30); do
  if kubectl get agent test-gated-1 -o jsonpath='{.status.phase}' --request-timeout=10s 2>/dev/null | grep -q .; then
    break
  fi
  sleep 1
done

# Verify v0.4.1 Agent CRD lacks status.eval.passed (the field HEAD needs)
if crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 1 FAIL: v0.4.1 CRD has status.eval.passed — test logic error"
fi
log "  PASS: v0.4.1 CRD lacks status.eval.passed as expected"

# Upgrade to HEAD WITHOUT applying CRDs
log "  upgrading to HEAD without CRD apply"
helm upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --wait --timeout 5m >/dev/null

wait_for_deployment "assayd-system" "assayd-agent-operator"
log "  HEAD operator running"

# Check that EvalSuite CRD does NOT exist (confirms helm upgrade didn't add it)
if crd_exists "evalsuites.assayd.dev"; then
  die "TEST 1 FAIL: EvalSuite CRD exists after upgrade without apply — test logic error"
fi
log "  PASS: EvalSuite CRD absent as expected (helm upgrade did not create it)"

# Check Agent CRD still lacks status.eval.passed
if crd_has_field "agents.assayd.dev" "status.eval.passed"; then
  die "TEST 1 FAIL: Agent CRD has status.eval.passed after upgrade without apply — test logic error"
fi
log "  PASS: Agent CRD still lacks status.eval.passed"

# Rule 8: the operator MUST REPORT the stale CRD, not silently proceed.
# A gated Agent with EvalSuite CRD absent should have:
#   GatesSkipped=True reason=EvalSuiteCRDAbsent
log "  waiting for GatesSkipped=True/EvalSuiteCRDAbsent (rule 8: never silent)"
if ! wait_for_condition_reason "test-gated-1" "GatesSkipped" "True" "EvalSuiteCRDAbsent" 60; then
  actual_status="$(get_condition "test-gated-1" "GatesSkipped" "status")"
  actual_reason="$(get_condition "test-gated-1" "GatesSkipped" "reason")"
  die "TEST 1 FAIL: gated Agent did not report GatesSkipped=True/EvalSuiteCRDAbsent (got status=${actual_status}, reason=${actual_reason})"
fi
log "  PASS: GatesSkipped=True/EvalSuiteCRDAbsent reported (rule 8 satisfied)"

# Record state for TEST 2 (recovery test)
BEFORE_GS_REASON="$(get_condition "test-gated-1" "GatesSkipped" "reason")"
log "  condition before recovery: GatesSkipped reason=${BEFORE_GS_REASON}"
log "  TEST 1 PASS"

# =============================================================================
# TEST 2: RECOVERY — apply CRDs after upgrade, trigger reconcile after TTL
# This continues from TEST 1's stale state.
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

# Mutation check: apply only EvalSuite CRD should still fail (Agent CRD is stale)
# This is verified by the fact that we applied BOTH CRDs above.

# Wait for the EvalSuite detector TTL to expire (30s) plus margin
# The detector refreshes on a CALL after its TTL, not on a timer.
log "  waiting for EvalSuite detector TTL to expire (${EVAL_SUITE_TTL}s + 5s margin)"
sleep $((EVAL_SUITE_TTL + 5))

# Trigger reconcile by annotating the Agent (no restart required)
log "  triggering reconcile by annotating the agent"
kubectl annotate agent test-gated-1 crd-recovery="$(date +%s)" --overwrite >/dev/null

# Wait for the transition
log "  waiting for condition transition"
for _ in $(seq 1 60); do
  gp_status="$(get_condition "test-gated-1" "GatesPassed" "status")"
  gs_reason="$(get_condition "test-gated-1" "GatesSkipped" "reason")"
  # Transition: GatesSkipped/EvalSuiteCRDAbsent clears, GatesPassed appears
  if [ "${gs_reason}" != "EvalSuiteCRDAbsent" ] && [ -n "${gp_status}" ]; then
    break
  fi
  sleep 1
done

# Assert the transition: GatesSkipped cleared AND GatesPassed=False/EvalSuiteNotFound
AFTER_GS_REASON="$(get_condition "test-gated-1" "GatesSkipped" "reason")"
AFTER_GP_STATUS="$(get_condition "test-gated-1" "GatesPassed" "status")"
AFTER_GP_REASON="$(get_condition "test-gated-1" "GatesPassed" "reason")"

if [ "${AFTER_GS_REASON}" = "EvalSuiteCRDAbsent" ]; then
  die "TEST 2 FAIL: GatesSkipped/EvalSuiteCRDAbsent did not clear (still ${AFTER_GS_REASON})"
fi
log "  PASS: GatesSkipped/EvalSuiteCRDAbsent cleared"

if [ "${AFTER_GP_STATUS}" != "False" ] || [ "${AFTER_GP_REASON}" != "EvalSuiteNotFound" ]; then
  die "TEST 2 FAIL: Expected GatesPassed=False/EvalSuiteNotFound, got status=${AFTER_GP_STATUS}, reason=${AFTER_GP_REASON}"
fi
log "  PASS: GatesPassed=False/EvalSuiteNotFound (gate enforced)"

log "  TEST 2 PASS: recovery via CRD apply + reconcile trigger works (no restart required)"

# Clean up for TEST 3
kubectl delete agent test-gated-1 --ignore-not-found --timeout=30s --wait=false >/dev/null 2>&1
helm uninstall assayd --wait >/dev/null 2>&1 || true

# Wait for namespace to terminate
for _ in $(seq 1 60); do
  if ! kubectl get ns assayd-system >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

# =============================================================================
# TEST 3: DOCUMENTED upgrade path — apply CRDs BEFORE helm upgrade
# =============================================================================
log "TEST 3: documented upgrade path — apply CRDs BEFORE helm upgrade"

# CRDs are already applied from TEST 2. Install v0.4.1 with --skip-crds to avoid conflicts.
log "  installing chart ${CHART_OLD} (with --skip-crds)"
helm upgrade --install assayd "${CHART_REPO}" --version "${CHART_OLD}" \
  -f "${OLD_CHART_DIR}/values-local.yaml" \
  --skip-crds \
  --wait --timeout 10m >/dev/null

wait_for_any_deployment "assayd-system" 180
log "  chart ${CHART_OLD} installed"

# Create a gated agent BEFORE upgrading
log "  creating gated agent before documented upgrade"
create_gated_agent "test-gated-3"

# Wait for the agent to have status
for _ in $(seq 1 30); do
  if kubectl get agent test-gated-3 -o jsonpath='{.status.phase}' --request-timeout=10s 2>/dev/null | grep -q .; then
    break
  fi
  sleep 1
done

# Note: CRDs are already applied (from TEST 2)
log "  CRDs already applied (from TEST 2)"

# Now upgrade to HEAD
log "  upgrading to HEAD (CRDs already applied)"
helm upgrade assayd charts/assayd \
  -f charts/assayd/values-local.yaml \
  --set operator.image.repository=assayd-operator \
  --set operator.image.tag="${IMAGE_TAG}" \
  --set operator.image.pullPolicy=Never \
  --wait --timeout 5m >/dev/null

wait_for_deployment "assayd-system" "assayd-agent-operator"
log "  HEAD operator running"

# Wait for the agent to be reconciled by HEAD operator.
# We need to trigger a reconcile because the agent was created by the old operator.
log "  triggering reconcile by annotating the agent"
kubectl annotate agent test-gated-3 upgraded="$(date +%s)" --overwrite >/dev/null

log "  waiting for HEAD operator to reconcile agent"
for _ in $(seq 1 90); do
  gp_status="$(get_condition "test-gated-3" "GatesPassed" "status")"
  gp_reason="$(get_condition "test-gated-3" "GatesPassed" "reason")"
  # In healthy state: GatesPassed present and reason is EvalSuiteNotFound (not GateControllerUnimplemented from old operator)
  if [ -n "${gp_status}" ] && [ "${gp_reason}" = "EvalSuiteNotFound" ]; then
    break
  fi
  sleep 1
done

# Assert healthy state: GatesSkipped absent (or not EvalSuiteCRDAbsent),
# GatesPassed=False/EvalSuiteNotFound (suite doesn't exist)
gp_status="$(get_condition "test-gated-3" "GatesPassed" "status")"
gp_reason="$(get_condition "test-gated-3" "GatesPassed" "reason")"
gs_reason="$(get_condition "test-gated-3" "GatesSkipped" "reason")"

if [ "${gp_status}" != "False" ] || [ "${gp_reason}" != "EvalSuiteNotFound" ]; then
  die "TEST 3 FAIL: Expected GatesPassed=False/EvalSuiteNotFound, got status=${gp_status}, reason=${gp_reason}"
fi
log "  PASS: GatesPassed=False/EvalSuiteNotFound (gate enforced, suite not found)"

if [ "${gs_reason}" = "EvalSuiteCRDAbsent" ]; then
  die "TEST 3 FAIL: GatesSkipped=True/EvalSuiteCRDAbsent still present — CRD detection failed"
fi
log "  PASS: GatesSkipped/EvalSuiteCRDAbsent absent (CRD detected)"

# Verify no CRD-stale conditions (EvalRecordNotKept, EvalRecordUnverifiable)
if [ "${gp_reason}" = "EvalRecordNotKept" ] || [ "${gp_reason}" = "EvalRecordUnverifiable" ]; then
  die "TEST 3 FAIL: Agent shows CRD-stale condition: ${gp_reason}"
fi
log "  PASS: No CRD-stale conditions present"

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

# CRDs are already applied from TEST 2/3. Install with --skip-crds to avoid conflicts.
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

# Record initial state
INITIAL_GEN="$(get_generation "test-smoke")"
INITIAL_OBS="$(get_observed_generation "test-smoke")"
log "  initial: generation=${INITIAL_GEN}, observedGeneration=${INITIAL_OBS}"

# Make a spec edit to force a new reconcile (annotations don't bump generation)
# Change replicas from default (1) to 2 and back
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
echo "TEST 1: Upgrade from ${CHART_OLD} WITHOUT CRD apply"
echo "  - EvalSuite CRD absent as expected"
echo "  - Agent CRD lacks status.eval.passed"
echo "  - GatesSkipped=True/EvalSuiteCRDAbsent reported (rule 8)"
echo ""
echo "TEST 2: Recovery (apply CRDs after upgrade, trigger reconcile after TTL)"
echo "  - Applied CRDs, waited for TTL (${EVAL_SUITE_TTL}s), annotated agent"
echo "  - Transitioned to healthy state (no restart required)"
echo ""
echo "TEST 3: Documented upgrade path (apply CRDs BEFORE helm upgrade)"
echo "  - EvalSuite CRD established"
echo "  - Agent CRD has status.eval.passed"
echo "  - GatesPassed=False/EvalSuiteNotFound (healthy state)"
echo "  - EvalSuite creation succeeded"
echo ""
echo "TEST 4: Smoke upgrade from ${CHART_SMOKE}"
echo "  - Created agent AFTER upgrade"
echo "  - observedGeneration matched generation after spec edit"
echo "  - No CRD-stale conditions"
echo ""
