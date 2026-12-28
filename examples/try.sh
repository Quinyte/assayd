#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Runs an agent from a folder on the quickstart cluster. Change the folder's
# files and run it again: assayd checks the new version before it takes over.
#
#   1. Builds the folder's Dockerfile and pushes the image to the local registry
#   2. Applies agent.yaml with that image in place of AGENT_IMAGE
#   3. Waits for assayd to ask the questions in agent.yaml
#   4. Asks the agent a question through the gateway, as a caller would
#
# Usage: ./examples/try.sh FOLDER [QUESTION]
#
# It works only with the cluster `make quickstart` creates, through that
# cluster's private kubeconfig. It NEVER touches ~/.kube/config.
#
# Exit codes: 0 the version passed and answered, 1 it was held or something
# failed, 2 wrong usage.
set -euo pipefail

CLUSTER="${CLUSTER:-assayd-quickstart}"
STATE_DIR="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}"
# The quickstart installs one gateway, and its examples live in `default`.
NAMESPACE="default"
RUN_NAMESPACE="assayd-run-${NAMESPACE}"
GATEWAY_NAMESPACE="assayd-gateway"
VERDICT_SECONDS=180
TOOLS_SECONDS=30

WORK_DIR=""
PF_PID=""
cleanup() {
  if [[ -n "${PF_PID}" ]]; then
    kill "${PF_PID}" 2>/dev/null || true
    wait "${PF_PID}" 2>/dev/null || true
  fi
  if [[ -n "${WORK_DIR}" ]]; then
    rm -rf "${WORK_DIR}"
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

usage() {
  cat <<EOF
Usage: $0 FOLDER [QUESTION]

  FOLDER      A folder with a Dockerfile and an agent.yaml,
              for example examples/my-agent.
  QUESTION    What to ask the agent once it runs.
              Without it, the first question in agent.yaml.

Environment:
  CLUSTER     The quickstart's cluster name (default: assayd-quickstart).
EOF
}

# fail MESSAGE [HINT...]: one error line, then what to do about it.
fail() {
  echo "error: $1" >&2
  shift
  local hint
  for hint in "$@"; do
    echo "       ${hint}" >&2
  done
  exit 1
}

k() { kubectl --context "kind-${CLUSTER}" -n "${NAMESPACE}" "$@"; }

# indent: four spaces before every line of stdin.
indent() { sed 's/^/    /'; }

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
esac
if [[ $# -lt 1 || $# -gt 2 ]]; then
  usage >&2
  exit 2
fi
FOLDER="${1%/}"
QUESTION="${2:-}"

for tool in docker kubectl jq openssl curl; do
  command -v "${tool}" >/dev/null || fail "${tool} is required but was not found."
done
for file in Dockerfile agent.yaml; do
  [[ -f "${FOLDER}/${file}" ]] || fail "${FOLDER}/${file} does not exist." \
    "Give the folder of an agent, for example: $0 examples/my-agent"
done
if [[ -L "${STATE_DIR}" || ! -f "${STATE_DIR}/kubeconfig" || ! -f "${STATE_DIR}/registry-address" ]]; then
  fail "no finished quickstart found for cluster '${CLUSTER}' (looked in ${STATE_DIR})." \
    "Run it first: make quickstart" \
    "If it failed, or you ran it before this script existed: make quickstart-clean, then make quickstart"
fi
REGISTRY="$(cat "${STATE_DIR}/registry-address")"
KUBECONFIG="${STATE_DIR}/kubeconfig"
export KUBECONFIG
WORK_DIR="$(mktemp -d "${STATE_DIR}/try.XXXXXX")"

docker info >/dev/null 2>"${WORK_DIR}/err" || fail "Docker does not answer: $(cat "${WORK_DIR}/err")" \
  "Start Docker and try again."
k --request-timeout=10s get --raw /readyz >/dev/null 2>"${WORK_DIR}/err" ||
  fail "the quickstart cluster does not answer: $(tail -1 "${WORK_DIR}/err")" \
    "If you just started Docker, wait a minute and try again." \
    "Otherwise make a new cluster: make quickstart-clean, then make quickstart"

# Read agent.yaml before building, so that a mistake in it shows at once.
OBJECTS="$(k create --dry-run=client --validate=false -o json -f "${FOLDER}/agent.yaml" |
  jq -s '[.[] | if .kind == "List" then .items[] else . end]')" ||
  fail "could not read ${FOLDER}/agent.yaml."
of_kind() { jq -c --arg kind "$1" '[.[] | select(.kind == $kind)]' <<<"${OBJECTS}"; }
[[ "$(of_kind Agent | jq length)" == 1 && "$(of_kind EvalSuite | jq length)" == 1 ]] ||
  fail "${FOLDER}/agent.yaml must hold one Agent and one EvalSuite."
NAME="$(of_kind Agent | jq -r '.[0].metadata.name')"
SUITE="$(of_kind EvalSuite | jq -r '.[0].metadata.name')"
[[ "$(of_kind Agent | jq -r '.[0].spec.runtime.image')" == AGENT_IMAGE ]] ||
  fail "the Agent in ${FOLDER}/agent.yaml must say 'image: AGENT_IMAGE'." \
    "This script puts the image it builds there."
[[ "$(of_kind Agent | jq -r '.[0].spec.gates[0].evalSuiteRef')" == "${SUITE}" ]] ||
  fail "the Agent in ${FOLDER}/agent.yaml must name the EvalSuite '${SUITE}' in spec.gates." \
    "Without it, assayd checks nothing before the agent takes traffic."
if [[ -z "${QUESTION}" ]]; then
  QUESTION="$(of_kind EvalSuite | jq -r '.[0].spec.dataset.cases[0].message')"
fi

echo "==> building ${FOLDER}"
# No attestations: they carry the time, so the same files would give a new
# image, and with it a new version, at every run.
if ! BUILDX_NO_DEFAULT_ATTESTATIONS=1 docker build -t "${REGISTRY}/${NAME}:dev" "${FOLDER}" >"${WORK_DIR}/log" 2>&1; then
  cat "${WORK_DIR}/log" >&2
  fail "the image did not build."
fi
if ! docker push "${REGISTRY}/${NAME}:dev" >"${WORK_DIR}/log" 2>&1; then
  cat "${WORK_DIR}/log" >&2
  fail "could not push to the quickstart's registry, ${REGISTRY}."
fi
# The digest names these exact bytes, which is what assayd runs.
IMAGE="$(docker image inspect -f '{{range .RepoDigests}}{{println .}}{{end}}' "${REGISTRY}/${NAME}:dev" |
  grep "^${REGISTRY}/${NAME}@" | head -1)" || fail "Docker gave no digest for ${REGISTRY}/${NAME}:dev."

# suite_spec: the stored suite's content, whatever order its cases are in, or
# nothing if there is no such suite.
suite_spec() { k get evalsuite "${SUITE}" --ignore-not-found -o json | jq -cS '.spec | .dataset.cases |= sort_by(.id)'; }
BEFORE="$(k get agent "${NAME}" --ignore-not-found -o json)"
BEFORE="${BEFORE:-null}"
jq -e '.metadata.deletionTimestamp == null' <<<"${BEFORE}" >/dev/null ||
  fail "the agent ${NAME} is still being deleted. Run this again when it is gone, in a minute or two."
SUITE_BEFORE="$(suite_spec)"

echo "==> applying ${FOLDER}/agent.yaml"
jq --arg image "${IMAGE}" '{apiVersion: "v1", kind: "List", items: map(
    if .kind == "Agent" then .spec.runtime.image = $image else . end)}' <<<"${OBJECTS}" |
  k apply -f - | indent

SUITE_CHANGED=false
USES_SOURCES=false
if [[ "${BEFORE}" != null ]]; then
  [[ "$(suite_spec)" == "${SUITE_BEFORE}" ]] || SUITE_CHANGED=true
  USES_SOURCES="$(of_kind Agent | jq '.[0].spec.runtime | has("envFrom") or any(.env[]?; has("valueFrom"))')"
fi
if [[ "${SUITE_CHANGED}" == true || "${USES_SOURCES}" == true ]]; then
  # assayd looks again at the questions, and at a Secret or ConfigMap the agent
  # reads, only every five minutes, and at once when the Agent changes. The
  # annotation is such a change, and makes no new version.
  k annotate agent "${NAME}" --overwrite "tried-at=$(date +%s)" >/dev/null
fi

# The verdict on what was just applied. It is "unseen" while the status is
# about the Agent as it was before. The generation tells when agent.yaml or the
# image changed. Nothing tells when a Secret or ConfigMap did, so for an agent
# that reads one, a status like the one before this run counts only after ten
# looks. When only the questions changed, a version that was held keeps its old
# verdict until assayd has seen them, so that one is not taken for the new one.
# ApiKeySourceEmpty is what a passed version says before its first API key,
# which `ask` makes. A card that cannot be fetched is normal while the agent
# starts; one the agent answers with a 404 is not. Registered speaks of the
# version before until assayd has tried to read the new one's card, and
# EvalFailed stays while a Secret is missing.
# shellcheck disable=SC2016 # $agent and the rest are jq's
VERDICT='
  def seen: .status | [.activeRevision, .candidateRevision,
    (.conditions[]? | select(.type == "GatesPassed" or .type == "Ready") | .type, .status, .reason, .message)];
  def gate_message: first(.status.conditions[]? | select(.type == "GatesPassed")).message // "";
  .metadata.generation as $generation |
  def condition($type): first(.status.conditions[]? |
    select(.type == $type and .observedGeneration == $generation)) // {};
  condition("GatesPassed") as $gates |
  (.status | .candidateRevisionDigest as $digest | any(.cards[]?; .revisionDigest == $digest)) as $card_read |
  if .status.observedGeneration != $generation or ($uses_sources and $looks < 10 and seen == ($before | seen)) then "unseen"
  elif condition("Ready").reason == "EnvSourceUnresolved" then "unresolved"
  elif ($gates.reason == "EvalFailed" or $gates.reason == "EvalPairAlreadyFailed") then
    if $suite_changed and $gates.message == ($before | gate_message) then "waiting" else "held" end
  elif $gates.reason == "EvalPassed" and (.status.candidateRevision // "") == ""
    and (condition("Ready") | .status == "True" or .reason == "ApiKeySourceEmpty") then "passed"
  elif $gates.reason == "EvalBindingUnsupported" or ($card_read and (condition("Registered") | .status == "False"
    and (.reason != "CardUnreachable" or (.message | test("status 4"))))) then "refused"
  else "waiting" end'

# pod_failure: why the version under test cannot start, or nothing.
pod_failure() {
  local revision="$1"
  [[ -n "${revision}" ]] || return 0
  k -n "${RUN_NAMESPACE}" get pods -l "assayd.dev/agent=${NAME},assayd.dev/revision=${revision}" -o json |
    jq -r 'first(.items[].status.containerStatuses[]?.state.waiting // empty |
      select(.reason == "CrashLoopBackOff" or .reason == "ImagePullBackOff" or .reason == "CreateContainerConfigError") |
      .reason + ": " + (.message // ""))'
}
# revision_log REVISION [true]: its last lines, or those of the run before.
revision_log() {
  k -n "${RUN_NAMESPACE}" logs -l "assayd.dev/agent=${NAME},assayd.dev/revision=$1" --tail=20 --previous="${2:-false}" 2>/dev/null
}

echo "==> waiting for the verdict: assayd asks a version the questions in agent.yaml before it gets any traffic"
STATE=unseen
AGENT=null
LOOKS=0
TOOLS_DEADLINE=""
DEADLINE=$(($(date +%s) + VERDICT_SECONDS))
while [[ ("${STATE}" == unseen || "${STATE}" == waiting) && $(date +%s) -lt ${DEADLINE} ]]; do
  sleep 1
  AGENT="$(k get agent "${NAME}" -o json)"
  LOOKS=$((LOOKS + 1))
  STATE="$(jq -r --argjson before "${BEFORE}" --argjson suite_changed "${SUITE_CHANGED}" \
    --argjson uses_sources "${USES_SOURCES}" --argjson looks "${LOOKS}" "${VERDICT}" <<<"${AGENT}")"
  if [[ "${STATE}" == waiting ]]; then
    REVISION="$(jq -r '.status.candidateRevision // ""' <<<"${AGENT}")"
    FAILURE="$(pod_failure "${REVISION}")"
    if [[ -n "${FAILURE}" ]]; then
      echo "The new version does not start. It gets no traffic." >&2
      indent <<<"${FAILURE}" >&2
      # A container that is starting again has its error in the run before.
      { revision_log "${REVISION}" true || revision_log "${REVISION}" || true; } | indent >&2
      exit 1
    fi
    # A version is asked nothing until its own tools are there. That takes a
    # moment, or for ever if nobody approved its tool server.
    if jq -e 'any(.status.conditions[]?; .type == "GatesPassed" and .reason == "EvalWaitingForTools")' <<<"${AGENT}" >/dev/null; then
      TOOLS_DEADLINE="${TOOLS_DEADLINE:-$(($(date +%s) + TOOLS_SECONDS))}"
      [[ $(date +%s) -lt ${TOOLS_DEADLINE} ]] || STATE=toolless
    else
      TOOLS_DEADLINE=""
    fi
  fi
done

# through_gateway PATH [CURL_ARGUMENT...]: one request as a caller sends it. The
# status goes to CODE and the body to ${WORK_DIR}/answer. The gateway takes a
# moment to learn a new key, and answers 401 until then.
through_gateway() {
  local path="$1"
  shift
  rm -f "${WORK_DIR}/answer"
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    CODE="$(curl -s -o "${WORK_DIR}/answer" -w '%{http_code}' --max-time 60 \
      -H "Host: ${HOST}" -H @"${STATE_DIR}/try-api-key" -H 'A2A-Version: 1.0' "$@" "http://localhost:${PORT}${path}")" || true
    [[ "${CODE}" == 401 ]] || break
    sleep 1
  done
}
no_answer() {
  echo "    HTTP ${CODE}: $(cat "${WORK_DIR}/answer" 2>/dev/null)" >&2
  if [[ "${CODE}" == 401 ]]; then
    rm -f "${STATE_DIR}/try-api-key"
    fail "the gateway does not know the API key this script kept." "Run this again: it makes a new one."
  fi
  fail "$1"
}

# Where to send a question, and in which of A2A's two bindings: the choice
# assayd makes to ask its own (internal/evalclient/endpoint.go).
# shellcheck disable=SC2016 # $path is jq's
ENDPOINT='
  [.supportedInterfaces[] | select(.protocolVersion == "1.0")] |
  (first(.[] | select(.protocolBinding == "HTTP+JSON")) // first(.[] | select(.protocolBinding == "JSONRPC"))) |
  (.url | sub("^[^/]*//[^/]*"; "")) as $path |
  if .protocolBinding == "JSONRPC" then "JSONRPC " + $path
  else "HTTP+JSON " + ($path | rtrimstr("/")) + "/message:send" end'

# TOOL_HELP: what to look at when a version cannot have its tools.
TOOL_HELP=("spec.tools in ${FOLDER}/agent.yaml names the tool servers. Each must run and be approved first."
  "The example's own: ./examples/google-adk/tool-server.sh")

# wait_for_tools: a version that has just taken over gets its own list on the
# tool servers that the version before used too, and a tool server can lose its
# approval at any time. Without its tools an agent would still answer, but a
# question that needs one gets whatever it makes of that. For a moment after a version takes over, the condition still speaks of the tools of
# the one before, so the published list has to be this version's too.
wait_for_tools() {
  local deadline=$(($(date +%s) + TOOLS_SECONDS)) tools
  [[ "$(of_kind Agent | jq '.[0].spec.tools // [] | length')" != 0 ]] || return 0
  while true; do
    tools="$(k get agent "${NAME}" -o json | jq -r '.metadata.generation as $generation |
      .status.activeRevisionDigest as $active |
      ([.status.toolPolicy // empty, .status.toolPolicies[]?] | all(.servingDigest == $active)) as $current |
      first(.status.conditions[]? | select(.type == "ToolPolicyApplied" and .observedGeneration == $generation)) |
      if .status != "True" then "\(.reason): \(.message)"
      elif $current then "applied"
      else "The gateway still has the list of tools of the version before." end')"
    [[ "${tools}" != applied ]] || return 0
    [[ $(date +%s) -lt ${deadline} ]] || break
    sleep 1
  done
  indent <<<"${tools:-assayd has not said anything about its tools yet.}" >&2
  fail "the version passed, but it cannot use its tools, so this script did not ask it anything." "${TOOL_HELP[@]}"
}

# ask QUESTION: asks through the gateway, with an API key, and prints the answer.
CODE=""
HOST=""
PORT=""
ask() {
  local header="${STATE_DIR}/try-api-key" key endpoint text
  # assayd deletes the keys with the last agent, and then the one kept is dead.
  if jq -e 'any(.status.conditions[]; .type == "Ready" and .reason == "ApiKeySourceEmpty")' <<<"${AGENT}" >/dev/null; then
    rm -f "${header}"
  fi
  if [[ ! -f "${header}" ]]; then
    # One key, kept with the cluster's other files, for every agent you try.
    key="$("$(dirname "${BASH_SOURCE[0]}")/api-key.sh" --context "kind-${CLUSTER}" --namespace "${NAMESPACE}" --agent "${NAME}" |
      grep -A1 'API Key' | tail -1 | tr -d ' ')"
    [[ "${key}" =~ ^[0-9a-f]{64}$ ]] || fail "could not read the key examples/api-key.sh made."
    (umask 077 && printf 'Authorization: Bearer %s' "${key}" > "${WORK_DIR}/key")
    mv "${WORK_DIR}/key" "${header}"
  fi
  if [[ "${STATE}" == passed ]]; then
    wait_for_tools
  fi
  HOST="$(k -n "${RUN_NAMESPACE}" get httproute "${NAME}-serving" -o jsonpath='{.spec.hostnames[0]}')"

  # Not through k: the process to stop would then be a shell's, not kubectl's.
  kubectl --context "kind-${CLUSTER}" -n "${GATEWAY_NAMESPACE}" port-forward svc/assayd :8080 >"${WORK_DIR}/port-forward" 2>&1 &
  PF_PID=$!
  while [[ -z "${PORT}" ]]; do
    kill -0 "${PF_PID}" 2>/dev/null || fail "could not reach the gateway: $(cat "${WORK_DIR}/port-forward")"
    sleep 0.2
    PORT="$(sed -n 's/^Forwarding from 127\.0\.0\.1:\([0-9][0-9]*\) -> 8080$/\1/p' "${WORK_DIR}/port-forward" | head -1)"
  done

  through_gateway "$(jq -r '.spec.card.path // "/.well-known/agent-card.json"' <<<"${AGENT}")"
  endpoint="$(jq -er "${ENDPOINT}" "${WORK_DIR}/answer" 2>/dev/null)" || no_answer "could not read the agent's card through the gateway."
  jq -n --arg text "$1" --arg binding "${endpoint%% *}" '
    {message: {messageId: "1", role: "ROLE_USER", parts: [{text: $text}]}} |
    if $binding == "JSONRPC" then {jsonrpc: "2.0", id: "1", method: "SendMessage", params: .} else . end' >"${WORK_DIR}/request"
  through_gateway "${endpoint#* }" -H 'Content-Type: application/json' --data-binary @"${WORK_DIR}/request"
  text="$(jq -er 'if has("jsonrpc") then .result else . end |
    if .task.status.state == "TASK_STATE_COMPLETED" then [.task.artifacts[]?.parts[]?]
    elif .message then [.message.parts[]?] else empty end |
    map(.text // empty) | join(" ")' "${WORK_DIR}/answer" 2>/dev/null)" || no_answer "the agent gave no answer through the gateway."
  indent <<<"${text}"
}

case "${STATE}" in
  passed)
    if jq -e --argjson before "${BEFORE}" '.status.activeRevision != $before.status.activeRevision' <<<"${AGENT}" >/dev/null; then
      jq -r '"    passed: \(.status.eval.score) right"' <<<"${AGENT}"
    else
      echo "    this version already serves: assayd checked it before it took over"
      if [[ "${SUITE_CHANGED}" == true ]]; then
        echo "    NOTE: you changed the questions. They are asked of the next version, NOT of this one."
      fi
    fi
    echo "==> asking it through the gateway: ${QUESTION}"
    ask "${QUESTION}"
    ;;

  held)
    REVISION="$(jq -r '.status.candidateRevision' <<<"${AGENT}")"
    echo "HELD: this version got a question wrong, so it gets no traffic."
    # EvalFailed is what a version with its answers on record says.
    jq -r --argjson objects "${OBJECTS}" '
      (first($objects[] | select(.kind == "EvalSuite")).spec.dataset.cases) as $cases |
      if any(.status.conditions[]; .type == "GatesPassed" and .reason == "EvalFailed") then
        .status.eval.cases[] | select(.outcome != "Passed") | .id as $id | .reason as $reason |
        first($cases[] | select(.id == $id)) |
        "    \($id) (\($reason // "no reason given"))\n      asked:    \(.message)\n      expected: \(.expect | to_entries | map("\(.key) \"\(.value)\"") | join(", "))"
      else "    You ran this version before. It got a question wrong then, so assayd does not ask it again." end' <<<"${AGENT}"
    echo "    The version's own log:"
    revision_log "${REVISION}" | sed 's/^/      /' || true
    if [[ -n "$(jq -r '.status.activeRevision // empty' <<<"${AGENT}")" ]]; then
      echo "==> the version before it still answers: ${QUESTION}"
      ask "${QUESTION}"
    else
      echo "    No version of ${NAME} has passed yet, so nothing answers callers."
    fi
    echo "Fix the agent or the question in ${FOLDER}, then run this again."
    exit 1
    ;;

  unresolved)
    jq -r '.status.conditions[] | select(.type == "Ready").message' <<<"${AGENT}" | indent >&2
    fail "${FOLDER}/agent.yaml names a Secret or ConfigMap that is not in the namespace '${NAMESPACE}'." \
      "Create it, or correct the name, then run this again."
    ;;

  toolless)
    jq -r '.status.conditions[] | select(.type == "ToolPolicyApplied" and .status == "False") |
      "\(.reason): \(.message)"' <<<"${AGENT}" | indent >&2
    fail "this version has no tools yet, so assayd asked it nothing and it gets no traffic." "${TOOL_HELP[@]}"
    ;;

  refused)
    jq -r '[.status.conditions[] | select((.type == "Registered" or .type == "GatesPassed") and .status == "False")] |
      max_by(.type) | "\(.reason): \(.message)"' <<<"${AGENT}" | indent >&2
    fail "assayd cannot ask this version anything, so it gets no traffic." \
      "Every agent describes itself at /.well-known/agent-card.json, and assayd cannot use what this one says there." \
      "The name in it must be the one in ${FOLDER}/agent.yaml. The other rules are in docs/agent-contract.md."
    ;;

  *)
    jq -r '.status.conditions[]? | select(.status == "False" and .type != "GovernanceSkipped") |
      "\(.type) (\(.reason)): \(.message)"' <<<"${AGENT}" | indent >&2
    fail "assayd reached no verdict in ${VERDICT_SECONDS} seconds." \
      "To look closer:" \
      "  export KUBECONFIG=\"${KUBECONFIG}\"" \
      "  kubectl describe agent ${NAME}" \
      "  kubectl -n ${RUN_NAMESPACE} get pods -l assayd.dev/agent=${NAME}"
    ;;
esac
