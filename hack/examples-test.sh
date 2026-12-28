#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Follows examples/my-agent/README.md on the cluster `make quickstart` made, and
# holds the page to what happens: each command must be on the page, and each
# output the page shows must be what the command printed.
#
# It edits examples/my-agent as the page says to, and puts it back at the end.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

PAGE=examples/my-agent/README.md
COPY=examples/weather
if [[ -e "${COPY}" ]]; then
  echo "error: ${COPY} exists. The page's copy goes there, so move yours away first." >&2
  exit 1
fi
BACKUP="$(mktemp -d)"
cp -R examples/my-agent/. "${BACKUP}/"
trap 'cp -R "${BACKUP}/." examples/my-agent/; rm -rf "${BACKUP}" "${COPY}"' EXIT

fail() { echo "FAIL: $1" >&2; exit 1; }

# follow STATUS COMMAND: runs a command the page gives, which must exit STATUS.
OUTPUT=""
follow() {
  local want="$1" command="$2" got=0
  grep -qF -- "${command}" "${PAGE}" || fail "${PAGE} does not say: ${command}"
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

# 3. Make it yours: the copy is an agent of its own, beside the first
follow 0 'cp -r examples/my-agent examples/weather'
follow 0 "sed -i.bak 's/my-agent/weather/' examples/weather/agent.*"
edit "${COPY}/agent.py" 'Goodbye, {question}!' 'It rains in {question}.'
edit "${COPY}/agent.yaml" 'Goodbye, Ada' 'rains in Ada'
follow 0 './examples/try.sh examples/weather'
[[ "${OUTPUT}" == *"passed: 1/1 right"*"It rains in Ada."* ]] || fail "the copy did not answer"

echo "PASS: ${PAGE} does what it says"
