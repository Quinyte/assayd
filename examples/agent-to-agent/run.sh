#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Runs this example's agents on the quickstart cluster, and has two of them ask
# the third the same question.
#
#   1. orders, which lists helpdesk as the one agent that may call it
#   2. helpdesk, which asks orders and gets an answer
#   3. newsletter, which asks orders and is refused. It is helpdesk under another
#      name: this script copies helpdesk's folder and changes the name in it
#
# Usage: ./examples/agent-to-agent/run.sh
#
# Each agent goes through examples/try.sh, so this works only with the cluster
# `make quickstart` creates, and NEVER touches ~/.kube/config. Running it again
# is safe.
set -euo pipefail

CLUSTER="${CLUSTER:-assayd-quickstart}"
STATE_DIR="${TMPDIR:-/tmp}/assayd-quickstart-${CLUSTER}"
QUESTION="Where is order 1042?"
LIST_SECONDS=60
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

if [[ $# -gt 0 ]]; then
  echo "Usage: $0" >&2
  exit 2
fi

WORK_DIR=""
trap '[[ -z "${WORK_DIR}" ]] || rm -rf "${WORK_DIR}"' EXIT

echo "=== 1 of 3: orders, the agent that gets asked"
./examples/try.sh examples/agent-to-agent/orders

# The list applies to calls from other agents once the gateway has it.
callers() {
  local agent
  agent="$(kubectl --kubeconfig "${STATE_DIR}/kubeconfig" --context "kind-${CLUSTER}" --request-timeout=10s \
    -n default get agent orders -o json)" || { echo "the cluster did not answer"; return; }
  jq -r '.metadata.generation as $generation |
    first(.status.conditions[]? | select(.type == "AgentCallersApplied" and .observedGeneration == $generation)) |
    if .status == "True" then "applied" else "\(.reason): \(.message)" end' <<<"${agent}"
}
DEADLINE=$(($(date +%s) + LIST_SECONDS))
until LIST="$(callers)" && [[ "${LIST}" == applied ]]; do
  if [[ $(date +%s) -ge ${DEADLINE} ]]; then
    echo "    ${LIST:-assayd has not said anything about the list yet.}" >&2
    echo "error: orders' list of callers was not in force after ${LIST_SECONDS} seconds." >&2
    exit 1
  fi
  sleep 1
done

echo
echo "=== 2 of 3: helpdesk asks orders"
./examples/try.sh examples/agent-to-agent/helpdesk "${QUESTION}"

echo
echo "=== 3 of 3: newsletter asks orders. It is helpdesk under another name"
WORK_DIR="$(mktemp -d "${STATE_DIR}/run.XXXXXX")"
cp -R examples/agent-to-agent/helpdesk "${WORK_DIR}/newsletter"
sed -i.bak 's/helpdesk/newsletter/' "${WORK_DIR}"/newsletter/agent.*
./examples/try.sh "${WORK_DIR}/newsletter" "${QUESTION}"
