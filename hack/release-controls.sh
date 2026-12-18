#!/bin/bash -p
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0

# This is a terminal manual diagnostic, not a sourceable or reusable gate.
[[ ${BASH_SOURCE[0]} == "$0" ]] || return 1

_control_exit() {
  trap 'interrupted=true' INT TERM
  trap - EXIT
  local status=$1
  # Wait for the owned removal even when the signal targets the whole group.
  # A failed removal takes precedence over a pending cancellation or verdict.
  if [ -n "$scratch" ] && ! (trap '' INT TERM; exec rm -rf -- "$scratch"); then
    result='release controls: control-setup: could not remove private scratch'
    status=2
  elif [ "$interrupted" = true ]; then
    result='release controls: control-setup: interrupted'
    status=2
  fi
  [ -z "$result" ] || builtin printf '%s\n' "$result" >&2
  exit "$status"
}

_control_setup() {
  result="release controls: control-setup: $*"
  exit 2
}

scratch='' interrupted=false result=''
trap '_control_exit "$?"' EXIT

# Only direct execution or explicit /bin/bash -p protects startup. Checking
# current mode cannot undo a startup hook in an unsupported invocation.
[[ $- == *p* ]] || _control_setup 'use direct execution or /bin/bash -p'
builtin unset BASH_ENV ENV
set -euo pipefail
export LC_ALL=C

if [ "$#" -ne 2 ]; then
  _control_setup 'expected {stale-doc-pin|wrong-digest} TAG'
fi
control=$1 tag=$2
case "$control" in
  stale-doc-pin|wrong-digest) ;;
  *) _control_setup 'unknown seeded control' ;;
esac

if [[ ${GITHUB_EVENT_NAME:-} != workflow_dispatch || ${GITHUB_REPOSITORY:-} != Quinyte/assayd ||
      ${GITHUB_REF:-} != refs/heads/main || -n ${CALL_RECORD:-} ||
      ${GITHUB_WORKFLOW_REF:-} != Quinyte/assayd/.github/workflows/verify-release.yml@refs/heads/main ]]; then
  _control_setup 'requires the manual verification workflow on main, without a caller record'
fi
case ":${PATH-}:" in
  *::*|*:[!/]*) _control_setup 'PATH requires only nonempty absolute directories' ;;
esac

script=${BASH_SOURCE[0]}
[[ ! -L "$script" ]] || _control_setup 'control script must not be a symlink'
case "$script" in
  */*) sibling=${script%/*} ;;
  *) sibling=. ;;
esac
# shellcheck source=hack/release-verify.sh
source "$sibling/release-verify.sh" || _control_setup 'could not bind the trusted verifier'
if ! [[ "$tag" =~ ^v(0\.([89]|[1-9][0-9]+)\.|[1-9][0-9]*\.) ]] || ! release_tag_valid "$tag"; then
  _control_setup 'requires an exact modern tag (v0.8.0 or newer, including RCs)'
fi

# Match the exact fence body already accepted by the ordinary recipe checker.
# Use byte-preserving prefix/suffix copies (including CRLF and trailing LFs),
# and refuse rather than reserialize if Bash could not represent the input.
_seed_install_pin() {
  local doc=$1 version=$2 source pattern start pin end span before after lines
  source=$(cat -- "$doc" && printf '.') || return 1
  source=${source%.}
  pattern=$'(\n<!-- assayd-release:chart-pin -->\r?\n```bash\r?\nhelm pull oci://ghcr\\.io/quinyte/charts/assayd --version )([0-9.rc-]+)(\r?\n```\r?\n)'
  [[ "$source" =~ $pattern ]] || return 1
  span=${BASH_REMATCH[0]} start=${BASH_REMATCH[1]} pin=${BASH_REMATCH[2]} end=${BASH_REMATCH[3]}
  [ "$pin" = "$version" ] || return 1
  before=${source%%"$span"*} after=${source#*"$span"}
  printf '%s%s%s%s%s' "$before" "$start" "$pin" "$end" "$after" | cmp -s -- "$doc" - || return 1
  lines=$(printf '%s%s' "$before" "$start" | wc -l) || return 1
  printf '%s%s0.6.0%s%s' "$before" "$start" "$end" "$after" > "$doc" || return 1
  printf '%s\n' "$((lines + 1))"
}

_control_refusal() {
  local status=$1 diagnostic=$2 expected=$3 guard=$4
  if [ "$status" -eq 0 ]; then
    result="release controls: control-survived: $guard accepted the seeded input"
    exit 3
  fi
  if [ "$status" -ne 1 ] || [ "$diagnostic" != "$expected" ]; then
    # Do not relay arbitrary tool output as a control witness.
    _control_setup "$guard failed without the exact seeded mismatch (exit $status)"
  fi
  result=${expected%$'\nexit status 1'}
  exit "$status"
}

parent=${TMPDIR:-/tmp}
if [[ "$parent" != /* || "$parent" == *[[:cntrl:]]* ]]; then
  _control_setup 'scratch parent must be absolute without control characters'
fi
parent=$(CDPATH='' cd -P -- "$parent" && printf '%s.' "$PWD") || _control_setup 'could not resolve scratch parent'
parent=${parent%.}
[[ "$parent" != *[[:cntrl:]]* ]] || _control_setup 'physical scratch parent must not contain control characters'
umask 077
allocation_error='' prefix="${parent%/}/assayd-control."
trap 'interrupted=true' INT TERM
# A foreground group signal also reaches mktemp. Protect only the allocator
# until it can hand off its path; the outer traps still record the signal.
if candidate=$(trap '' INT TERM; mktemp -d "${prefix}XXXXXXXX"); then
  if [[ "$candidate" == "$prefix"* && ${candidate#"$prefix"} =~ ^[a-zA-Z0-9]{8}$ &&
        -d "$candidate" && ! -L "$candidate" ]]; then
    scratch=$candidate
  else
    allocation_error='invalid private scratch allocation'
  fi
else
  allocation_error='could not create private scratch'
fi
# If a signal arrives before the EXIT handler has armed its own deferral,
# finish cleanup directly rather than exiting from an already-running EXIT trap.
trap 'interrupted=true; _control_exit 2' INT TERM
[ "$interrupted" = false ] || exit 2
[ -z "$allocation_error" ] || _control_setup "$allocation_error"
verified=$scratch/verified seeded=$scratch/seeded
mkdir -- "$verified" || _control_setup 'could not prepare baseline directory'

# No record argument: the worker itself reads the anonymous exact public
# Release, fetches its immutable docs, and verifies the unseeded OCI pair.
status=0
_release_preflight_worker "$verified" "$tag" > /dev/null 2> "$scratch/baseline.stderr" || status=$?
[ "$status" -eq 0 ] || _control_setup "unseeded source/record/OCI preflight failed (exit $status)"
printf 'release controls: unseeded source/record/OCI preflight passed for %s\n' "$tag" >&2

# Nothing from the seeded copy returns to the ordinary handoff or the gate.
if ! mkdir -- "$seeded" || ! cp -R -- "$verified/target" "$seeded/target" ||
   ! jq -ceS '.record' "$verified/consumer.json" > "$seeded/record.json"; then
  _control_setup 'could not copy checked inputs'
fi
# Keep the source identity anchored to the acquired tree, not the seeded record.
commit=$(jq -er '.record.commit' "$verified/consumer.json") || _control_setup 'could not read the verified commit'
if [ "$control" = stale-doc-pin ]; then
  version=${tag#v}
  line=$(_seed_install_pin "$seeded/target/docs/install.md" "$version") || _control_setup 'could not change only the tagged chart-pin literal'
  printf 'release controls: seeded docs/install.md:%s: %s -> 0.6.0\n' "$line" "$version" >&2
  expected="docs/install.md:$line: stale-install-pin: found 0.6.0, expected $version"$'\nexit status 1'
  guard='Path A recipe guard'
else
  # OCI manifest digest of the real v0.6.0 chart, not its archive SHA-256.
  old_chart=sha256:01b20bc598a084dc1b620c6bd10bede4fedc7b0ad2ece0e4c4869d8b6b8fcf2f
  chart=$(jq -er '.record.chart_digest' "$verified/consumer.json") || _control_setup 'could not read the verified chart digest'
  if ! jq -ceS --arg digest "$old_chart" '.chart_digest = $digest' "$seeded/record.json" > "$seeded/record.tmp" ||
     ! mv -- "$seeded/record.tmp" "$seeded/record.json"; then
    _control_setup 'could not change the copied expected chart digest'
  fi
  printf 'release controls: seeded expected chart digest: %s -> %s\n' "$chart" "$old_chart" >&2
  expected="release verify: chart-digest-mismatch: tag pull yielded $chart, expected $old_chart"
  guard='tag chart digest guard'
fi

record=$(cat -- "$seeded/record.json") || _control_setup 'could not read the seeded record'
status=0
diagnostic=$(_release_preflight_check "$seeded" "$tag" "$commit" "$record" "$seeded/target" 2>&1 >/dev/null) || status=$?
_control_refusal "$status" "$diagnostic" "$expected" "$guard"
