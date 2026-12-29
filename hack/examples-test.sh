#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Follows examples/echo.md, examples/my-agent/README.md,
# examples/google-adk/README.md and examples/agent-to-agent/README.md on the
# cluster `make quickstart` made, and holds the pages to what happens: each
# command must be on the page, and each output a page shows must be what the
# command printed.
# test/examples/pages_test.go holds it to running every command that
# examples/README.md and those pages give, except my-agent's.
#
# It needs a cluster as the quickstart left it. It edits the agents as their
# pages say to, and puts them back at the end.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

COPY=examples/weather
if [[ -e "${COPY}" ]]; then
  echo "error: ${COPY} exists. The page's copy goes there, so move yours away first." >&2
  exit 1
fi
BACKUP="$(mktemp -d)"
cp -R examples/my-agent examples/google-adk examples/agent-to-agent "${BACKUP}/"
FORWARD=""
cleanup() {
  [[ -z "${FORWARD}" ]] || kill "${FORWARD}" 2>/dev/null || true
  cp -R "${BACKUP}/." examples/
  rm -rf "${BACKUP}" "${COPY}"
}
trap cleanup EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

# follow STATUS COMMAND: runs a command the page gives, which must exit STATUS.
PAGE=""
OUTPUT=""
says() { grep -qF -- "$1" "${PAGE}" || fail "${PAGE} does not say: $1"; }
follow() {
  local want="$1" command="$2" got=0
  says "${command}"
  echo "\$ ${command}"
  OUTPUT="$(bash -c "${command}" 2>&1)" || got=$?
  printf '%s\n' "${OUTPUT}"
  [[ "${got}" == "${want}" ]] || fail "it exited ${got}, want ${want}: ${command}"
}

# shown N: the last output must hold the page's Nth output block, whole.
shown() {
  local block
  block="$(awk -v n="$1" '/^```text$/ {i++; on = (i == n); next} /^```$/ {on = 0} on' "${PAGE}")"
  [[ -n "${block}" && "${OUTPUT}" == *"${block}"* ]] || fail "the output is not what ${PAGE} shows in output block $1:
${block}"
}

# edit FILE FROM TO: what the page asks the reader to change by hand.
edit() {
  grep -qF -- "$2" "$1" || fail "$1 does not hold '$2', which the page has the reader change"
  sed -i.bak "s/$2/$3/" "$1"
  rm -f "$1.bak"
}

# until_shows SECONDS TEXT COMMAND: a command that is not on a page, run until it
# prints TEXT.
until_shows() {
  local seconds="$1" text="$2" command="$3"
  SECONDS=0
  until OUTPUT="$(bash -c "${command}" 2>&1)" && [[ "${OUTPUT}" == *"${text}"* ]]; do
    [[ ${SECONDS} -lt ${seconds} ]] || fail "not within ${seconds} seconds: ${text}. The last output:
${OUTPUT}"
    sleep 1
  done
}

# setting COMMAND: an `export` the page gives, made here for the commands after it.
setting() { says "$1"; eval "$1"; }

PAGE=examples/echo.md

setting 'export KUBECONFIG="${TMPDIR:-/tmp}/assayd-quickstart-assayd-quickstart/kubeconfig"'

# 1. See what is held. The page's two codes are the ones a reader gets only until
# the image or the operator changes, so the row is held to its shape.
follow 0 'kubectl --context kind-assayd-quickstart get agents'
COLUMNS_SHOWN="$(grep '^NAME ' "${PAGE}")" || fail "${PAGE} does not show the columns"
[[ "${OUTPUT}" == "${COLUMNS_SHOWN}"* ]] || fail "the columns are not the ones ${PAGE} shows"
HELD='echo   Held    [0-9a-f]{10}   [0-9a-f]{10}   0/1 '
grep -qE "^${HELD}" "${PAGE}" || fail "${PAGE} does not show echo held"
grep -qE "^${HELD}" <<<"${OUTPUT}" || fail "echo is not held as ${PAGE} shows"

# 2. See why
follow 0 "kubectl --context kind-assayd-quickstart get agent echo -o jsonpath='{range .status.eval.cases[*]}{.id}: {.outcome}, {.reason}{\"\\n\"}{end}'"
shown 2

# 3. Put it right, then bring the bad version back
follow 0 'kubectl --context kind-assayd-quickstart apply -f examples/echo-agent.yaml'
until_shows 30 'Ready//' "kubectl --context kind-assayd-quickstart get agent echo \
  -o jsonpath='{.status.phase}/{.status.candidateRevision}/'"
follow 0 'kubectl --context kind-assayd-quickstart apply -f examples/bad-revision.yaml'
until_shows 30 'Held/EvalPairAlreadyFailed//' "kubectl --context kind-assayd-quickstart get agent echo \
  -o jsonpath='{.status.phase}/{.status.conditions[?(@.type==\"GatesPassed\")].reason}/{.status.eval.score}/'"

# 4. Call it yourself
says 'kubectl --context kind-assayd-quickstart -n assayd-gateway port-forward svc/assayd 18080:8080'
kubectl --context kind-assayd-quickstart -n assayd-gateway port-forward svc/assayd 18080:8080 >/dev/null &
FORWARD=$!
# The key is made here only to be used here, but a job log is public.
follow_with_key() {
  says "$1"
  echo "\$ $1"
  OUTPUT="$(bash -c "$1" 2>&1)" || fail "it failed: $1
$(sed -E 's/[0-9a-f]{64}/<key>/g' <<<"${OUTPUT}")"
  CALL="$(sed -n '/^  curl /,/ -d /p' <<<"${OUTPUT}")"
  [[ "${CALL}" == *Bearer* ]] || fail "it printed no curl command that uses the key"
}
follow_with_key './examples/api-key.sh --context kind-assayd-quickstart --namespace default --agent echo --gateway-url http://localhost:18080'
until_shows 120 'echo: hello' "${CALL}"
says 'until then the gateway answers `authentication failed`'
until_shows 5 'authentication failed' "${CALL/Bearer /Bearer not-}"

# On your own cluster: this one stands in for it
says 'export CONTEXT=my-cluster'
export CONTEXT=kind-assayd-quickstart
setting 'export NAMESPACE=echo-demo'
follow 0 'kubectl --context "$CONTEXT" create namespace "$NAMESPACE"'
follow 0 'kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/echo-suite.yaml'
follow 0 'kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/echo-agent.yaml'
follow 0 "kubectl --context \"\$CONTEXT\" -n \"\$NAMESPACE\" wait agent echo --for=jsonpath='{.status.auth.mode}'=apikey --timeout=10m"
follow_with_key './examples/api-key.sh --context "$CONTEXT" --namespace "$NAMESPACE" --agent echo --gateway-url http://localhost:18080'
follow 0 'kubectl --context "$CONTEXT" -n "$NAMESPACE" wait agent echo --for=condition=Ready --timeout=5m'
until_shows 120 'echo: hello' "${CALL}"
follow 0 'kubectl --context "$CONTEXT" -n "$NAMESPACE" apply -f examples/bad-revision.yaml'
follow 0 "kubectl --context \"\$CONTEXT\" -n \"\$NAMESPACE\" wait agent echo --for=jsonpath='{.status.eval.verdict}'=Failed --timeout=5m"
follow 0 'kubectl --context "$CONTEXT" delete namespace "$NAMESPACE"'
kubectl --context "${CONTEXT}" wait --for=delete "namespace/assayd-run-${NAMESPACE}" --timeout=2m || fail "the run namespace stayed"
kill "${FORWARD}" 2>/dev/null || fail "the way in to the gateway closed by itself"
FORWARD=""
# examples/try.sh needs no setting from the reader.
unset KUBECONFIG
echo "PASS: ${PAGE} does what it says"

PAGE=examples/my-agent/README.md

# 1. Run it
follow 0 './examples/try.sh examples/my-agent'
shown 1
follow 0 './examples/try.sh examples/my-agent "Grace"'
[[ "${OUTPUT}" == *"Hello, Grace!"* ]] || fail "it did not answer the question it was asked"

# 2. Break it: held, and the version before it still answers
edit examples/my-agent/agent.py Hello Goodbye
follow 1 './examples/try.sh examples/my-agent'
shown 2
# Changed back, it is the version that serves
edit examples/my-agent/agent.py Goodbye Hello
follow 0 './examples/try.sh examples/my-agent'
[[ "${OUTPUT}" == *"this version already serves"*"Hello, Ada!"* ]] || fail "the version that serves was not taken for one"
edit examples/my-agent/agent.py Hello Goodbye
follow 1 './examples/try.sh examples/my-agent'
# Changing the question instead lets the held version through. The bound is well
# under the five minutes assayd takes to look at the question again by itself.
edit examples/my-agent/agent.yaml 'Hello, Ada' 'Goodbye, Ada'
SECONDS=0
follow 0 './examples/try.sh examples/my-agent'
[[ "${OUTPUT}" == *"passed: 1/1 right"*"Goodbye, Ada!"* ]] || fail "the held version did not pass its corrected question"
[[ ${SECONDS} -lt 60 ]] || fail "it took ${SECONDS} seconds to ask the corrected question"
# Go back to an earlier version: with its question, the first one takes over again
edit examples/my-agent/agent.py Goodbye Hello
edit examples/my-agent/agent.yaml 'Goodbye, Ada' 'Hello, Ada'
follow 0 './examples/try.sh examples/my-agent'
[[ "${OUTPUT}" == *"passed: 1/1 right"*"Hello, Ada!"* ]] || fail "the earlier version did not take over"

# 3. Make it yours: the copy is an agent of its own, beside the first
follow 0 'cp -r examples/my-agent examples/weather'
follow 0 "sed -i.bak 's/my-agent/weather/' examples/weather/agent.*"
edit "${COPY}/agent.py" 'Hello, {question}!' 'It rains in {question}.'
edit "${COPY}/agent.yaml" 'Hello, Ada' 'rains in Ada'
follow 0 './examples/try.sh examples/weather'
[[ "${OUTPUT}" == *"passed: 1/1 right"*"It rains in Ada."* ]] || fail "the copy did not answer"

echo "PASS: ${PAGE} does what it says"

PAGE=examples/google-adk/README.md

follow 0 './examples/google-adk/tool-server.sh'
follow 0 './examples/try.sh examples/google-adk'
shown 1
follow 0 './examples/try.sh examples/google-adk "use echo_text: hello"'
shown 2
follow 0 './examples/try.sh examples/google-adk "use delete_everything: x"'
shown 3
# The page has the reader add this line below the last one in the file.
[[ "$(tail -1 examples/google-adk/agent.yaml)" == '        - echo_text' ]] || fail "agent.yaml does not end with the list of tools"
says '        - delete_everything'
echo '        - delete_everything' >> examples/google-adk/agent.yaml
follow 0 './examples/try.sh examples/google-adk "use delete_everything: x"'
shown 4
cp "${BACKUP}/google-adk/agent.yaml" examples/google-adk/agent.yaml
follow 0 './examples/try.sh examples/google-adk "use delete_everything: x"'
[[ "${OUTPUT}" == *"unknown resource"* ]] || fail "the tool was not refused again"

echo "PASS: ${PAGE} does what it says"

PAGE=examples/agent-to-agent/README.md
ORDERS=examples/agent-to-agent/orders/agent.yaml

# list NAME: what the page has the reader add below the last caller in the file.
list() {
  [[ "$(tail -1 "${ORDERS}")" == '        - name: helpdesk' ]] || fail "${ORDERS} does not end with the list of callers"
  says "        - name: $1"
  echo "        - name: $1" >> "${ORDERS}"
}
serving() { kubectl --kubeconfig "${TMPDIR:-/tmp}/assayd-quickstart-assayd-quickstart/kubeconfig" get agent orders -o jsonpath='{.status.activeRevision}'; }

# 1. Run it: the listed agent gets the answer, the other is refused
follow 0 './examples/agent-to-agent/run.sh'
shown 1
shown 2
FIRST="$(serving)"
follow 0 './examples/try.sh examples/agent-to-agent/helpdesk "Where is order 1043?"'
shown 3

# 2. Let the other one in, with no new version of orders. The answer looked for
# is newsletter's: helpdesk gets the same one.
list newsletter
follow 0 './examples/agent-to-agent/run.sh'
OUTPUT="${OUTPUT##*=== 3 of 3}"
shown 4
[[ -n "${FIRST}" && "$(serving)" == "${FIRST}" ]] || fail "the change to the list made a new version of orders"
cp "${BACKUP}/agent-to-agent/orders/agent.yaml" "${ORDERS}"
follow 0 './examples/agent-to-agent/run.sh'
shown 2

# 3. Use it in your own agent: a copy made as my-agent's page says, with the
# answer() that this page shows
rm -r "${COPY}"
cp -r examples/my-agent examples/weather
sed -i.bak 's/my-agent/weather/' examples/weather/agent.*
list weather
follow 0 './examples/try.sh examples/agent-to-agent/orders'
says '  agents:'
says '    - name: orders'
printf '  agents:\n    - name: orders\n' >> "${COPY}/agent.yaml"
HELPDESK=examples/agent-to-agent/helpdesk/agent.py
{
  grep -E '^(import|from) ' "${HELPDESK}"
  grep '^NAME = ' "${COPY}/agent.py"
  awk '/^```python$/ {on = 1; next} /^```$/ {on = 0} on' "${PAGE}"
  sed -n '/^def ask(/,/^# The rest is/p' "${HELPDESK}"
  sed '1,/^# The rest is/d' "${COPY}/agent.py"
} > "${COPY}/new.py"
mv "${COPY}/new.py" "${COPY}/agent.py"
follow 0 './examples/try.sh examples/weather'
shown 5

# If it does not work
follow 0 "kubectl --kubeconfig \"\${TMPDIR:-/tmp}/assayd-quickstart-assayd-quickstart/kubeconfig\" get agent orders -o jsonpath='{.status.conditions[?(@.type==\"AgentCallersApplied\")].message}'"
[[ "${OUTPUT}" == *"may call this one"*"helpdesk, weather" ]] || fail "it does not say who may call orders"

echo "PASS: ${PAGE} does what it says"
