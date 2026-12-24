#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Sourced by the release jobs and verifier. Public reads take no credentials.

# A file symlink does not bind the parser to the checkout of the script it ran.
if [[ -L ${BASH_SOURCE[0]} ]]; then
  printf 'release record: record script must not be a symlink\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
# Bind the parser to its checkout, preserving newlines until validation.
if ! _release_record_checkout=$(
  _release_record_dir=$(dirname -- "${BASH_SOURCE[0]}" && printf '.') || exit 1
  CDPATH='' cd -P -- "${_release_record_dir%$'\n.'}/.." && printf '%s.' "$PWD"
); then
  printf 'release record: could not resolve sourced repository root\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
_release_record_checkout=${_release_record_checkout%.}
if (LC_ALL=C; [[ "$_release_record_checkout" == *[[:cntrl:]]* || "$_release_record_checkout" == *$'\302'[$'\200'-$'\237']* ]]); then
  printf 'release record: record checkout must not contain control characters\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
if [[ $(builtin declare -p _release_record_root 2>/dev/null) =~ ^declare\ -[a-z]*r[a-z]*\ _release_record_root= ]]; then
  if [[ ${_release_record_root:-} != "$_release_record_checkout" ]]; then
    printf 'release record: release record helper already bound to a different checkout\n' >&2
    if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
    return 1
  fi
else
  readonly _release_record_root="$_release_record_checkout"
fi
unset _release_record_checkout

release_tag_valid() {
  local number='(0|[1-9][0-9]*)'
  [[ "$1" =~ ^v${number}\.${number}\.${number}(-rc\.${number})?$ ]]
}

release_digest_valid() {
  [[ "$1" =~ ^sha256:[0-9a-f]{64}$ ]]
}

release_record_error() {
  printf 'release record: %s\n' "$*" >&2
  return 1
}

helm_push_digest() {
  # Match the OCI manifest digest from Helm itself, not any hash in its log.
  if ! awk '
    /^Digest:/ { count++; digest = $0 }
    END {
      if (count != 1 || digest !~ /^Digest: sha256:[0-9a-f]+$/ || length(digest) != 79) exit 1
      print substr(digest, 9)
    }' "$1"; then
    release_record_error 'expected exactly one valid Digest line from helm push'
  fi
}

make_release_record() {
  local record
  record=$(jq -cnS --arg tag "$1" --arg commit "$2" --arg chart "$3" --arg image "$4" --arg run "$5" '
    {schema:1, repository:"Quinyte/assayd", tag:$tag, commit:$commit,
     chart_digest:$chart, image_digest:$image, run_id:$run}') || return 1
  validate_release_record "$record" "$1" "$2"
}

validate_release_record() {
  local json="$1" tag="$2" commit="$3"
  if ! release_tag_valid "$tag" || ! [[ "$commit" =~ ^[0-9a-f]{40}$ ]]; then
    release_record_error 'invalid release record: invalid expected tag or commit'
    return 1
  fi
  # Plain jq object parsing keeps only the last duplicate key. Require one
  # scalar leaf at each expected path before reconstructing the object.
  if ! jq --stream -nceS --arg tag "$tag" --arg commit "$commit" '
    [inputs] as $stream
    | select(([$stream[] | select(length == 2) | .[0]] | sort) ==
      [["chart_digest"],["commit"],["image_digest"],["repository"],["run_id"],["schema"],["tag"]])
    | [fromstream($stream[])] | select(length == 1) | .[0]
    | select(.schema == 1 and .repository == "Quinyte/assayd" and .tag == $tag and .commit == $commit
      and (.run_id | strings | test("\\A[0-9]+\\z"))
      and (.chart_digest | strings | test("\\Asha256:[0-9a-f]{64}\\z"))
      and (.image_digest | strings | test("\\Asha256:[0-9a-f]{64}\\z")))' <<< "$json" 2>/dev/null; then
    release_record_error 'invalid release record: schema, identity, or digest mismatch'
  fi
}

# Print the body GitHub gives for a fixed public path, then a line with the HTTP
# status and rate-limit headers. An anonymous read counts against its source
# address, 60 an hour, and hosted runners share those, so GitHub can refuse one
# that spent nothing itself. Ask again only after a timeout, a server error, or
# the 403 or 429 GitHub uses for its rate limits: three attempts, and 65 minutes
# of waiting between them at most. Any other answer is the caller's to judge at
# once.
public_github_read() {
  local attempt response status answer reason asked delay waited=0
  for attempt in 1 2 3; do
    status=0
    # Only the fixed public origin, without curlrc, credentials, proxy/TLS
    # overrides, or redirects.
    response=$(env -i PATH="$PATH" LC_ALL=C curl -qsS --connect-timeout 10 --max-time 30 --proto '=https' \
      --header 'Accept: application/vnd.github+json' --header 'X-GitHub-Api-Version: 2022-11-28' \
      --header 'Cache-Control: no-cache' \
      --write-out '\n%{http_code} x-ratelimit-remaining=%header{x-ratelimit-remaining} x-ratelimit-reset=%header{x-ratelimit-reset} retry-after=%header{retry-after}' \
      "https://api.github.com/repos/Quinyte/assayd/$1") || status=$?
    answer=${response##*$'\n'}
    case "$status ${answer%% *}" in
      '28 '*) reason='timed out' ;; # whatever part of an answer arrived
      '0 403' | '0 429' | '0 5'??) reason="got HTTP $answer" ;;
      '0 '*) printf '%s\n' "$response"; return ;;
      *) return 1 ;;
    esac
    reason="attempt $attempt of 3 to read $1 $reason"
    # Wait a minute, or longer if a used-up hourly quota resets later than that
    # or GitHub asks for more seconds.
    delay=60
    if [[ "$answer" =~ \ x-ratelimit-remaining=0\ x-ratelimit-reset=([1-9][0-9]{0,11})\  ]]; then
      asked=$((BASH_REMATCH[1] - $(date +%s) + 5))
      [ "$asked" -le "$delay" ] || delay=$asked
    fi
    if [[ "$answer" =~ \ retry-after=([1-9][0-9]{0,11})$ ]]; then
      [ "${BASH_REMATCH[1]}" -le "$delay" ] || delay=${BASH_REMATCH[1]}
    fi
    [ "$attempt" -lt 3 ] || break
    if [ "$((waited + delay))" -gt 3900 ]; then
      reason+="; waiting ${delay}s more would pass the 3900s limit"
      break
    fi
    printf 'release record: %s; retrying in %ss\n' "$reason" "$delay" >&2
    sleep "$delay"
    waited=$((waited + delay))
  done
  release_record_error "$reason; giving up after waiting ${waited}s"
}

public_github_json() {
  local response answer
  response=$(public_github_read "$1") || return 1
  # Reject non-200 responses even if they have JSON.
  answer=${response##*$'\n'}
  if [ "${answer%% *}" != 200 ]; then
    release_record_error "expected HTTP 200 for $1, got HTTP ${answer%% *}"
    return 1
  fi
  printf '%s\n' "${response%$'\n'*}"
}

# The calling step has exactly one monitor-mode worker. Its Git timeout
# has a separate, bounded group; killing the shell group stops all progress
# beyond an in-flight fetch. The caller's EXIT trap owns the private parent.
_release_cancel_lookup() {
  trap '' INT TERM
  local pid
  pid=$(jobs -p)
  if [ -n "$pid" ]; then
    kill -KILL -- "-$pid" 2>/dev/null || :
    wait "$pid" 2>/dev/null || :
  fi
  exit "$1"
}

_release_run_lookup() {
  set -m
  (set +m; "$@") &
  local worker=$!
  set +m
  wait "$worker"
}

# Unlike lookup workers, terminal launchers own their own cleanup. Signal
# just the launcher (not its group), then let it dispose of what it owns.
_release_cancel_launcher() {
  trap '' INT TERM
  local pid
  pid=$(jobs -p)
  if [ -n "$pid" ]; then
    kill -s "$1" -- "$pid" 2>/dev/null || :
    wait "$pid" 2>/dev/null || :
  fi
  exit "$2"
}

_release_run_launcher() {
  local status=0
  trap '_release_cancel_launcher INT 130' INT
  trap '_release_cancel_launcher TERM 143' TERM
  _release_run_lookup exec "$@" || status=$?
  trap 'exit 130' INT
  trap 'exit 143' TERM
  return "$status"
}

# The caller owns the private parent of the repository and Git home, even
# when it has to kill the lookup shell without running its EXIT trap.
public_tag_commit() (
  local tag="${1:-}" lookup deadline version ref oid kind header declared='' hops=0 status=0
  local tag_header=$'^object ([0-9a-f]{40})\ntype (tag|commit)\n$'
  local -a isolated git
  if ! release_tag_valid "$tag"; then
    release_record_error 'invalid release tag'
    return 1
  fi
  if [ "$#" -ne 2 ] || ! CDPATH='' cd -P -- "$2" || [[ "$PWD" == *:* ]]; then
    release_record_error 'could not enter private public tag scratch'
    return 1
  fi
  lookup="$PWD/tag-lookup"
  umask 077
  if ! mkdir -- "$lookup"; then
    release_record_error 'could not reserve private public tag scratch'
    return 1
  fi
  trap 'rm -rf -- ./tag-lookup' EXIT
  mkdir -- "$lookup/repo" "$lookup/home" || return 1
  isolated=(env -i PATH="$PATH" LC_ALL=C HOME="$lookup/home" XDG_CONFIG_HOME="$lookup/home"
    GIT_CEILING_DIRECTORIES="$lookup" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0)
  git=(git -C "$lookup/repo" -c credential.helper= -c http.followRedirects=false
    -c protocol.allow=never -c protocol.https.allow=always)
  if ! deadline=$(command -v gtimeout || command -v timeout) ||
     ! version=$("${isolated[@]}" "$deadline" --version 2>/dev/null) || [[ "$version" != *'(GNU coreutils)'* ]]; then
    release_record_error 'GNU coreutils timeout is required for the public Git tag lookup (gtimeout on macOS)'
    return 1
  fi
  if ! "${isolated[@]}" "${git[@]}" init --quiet --bare --template= --object-format=sha1 >/dev/null 2>&1; then
    release_record_error 'could not initialize private public tag repository'
    return 1
  fi
  # Even a fully spelled source ref can be DWIM-expanded by Git fetch. Exclude
  # its refs/, heads/, tags/ and remotes/ aliases, including remote HEAD.
  # Do not use --foreground: the hard stop covers Git and its HTTPS helper.
  ref="refs/tags/$tag"
  { "${isolated[@]}" "$deadline" --signal=KILL 15s "${git[@]}" fetch --quiet --depth=1 --no-tags --no-recurse-submodules \
    --no-auto-maintenance --no-write-fetch-head https://github.com/Quinyte/assayd.git "$ref:$ref" \
    "^refs/$ref" "^refs/*/$ref" "^refs/remotes/$ref/HEAD" || status=$?; } >/dev/null 2>&1
  if [ "$status" -ne 0 ] ||
     ! oid=$("${isolated[@]}" "${git[@]}" show-ref --verify --hash "$ref" 2>/dev/null); then
    release_record_error "could not resolve exact public tag $tag"
    return 1
  fi
  while [[ "$oid" =~ ^[0-9a-f]{40}$ ]]; do
    kind=$("${isolated[@]}" "${git[@]}" cat-file -t "$oid" 2>/dev/null) || break
    if [[ -n "$declared" && "$declared" != "$kind" ]]; then break; fi
    case "$kind" in
      commit)
        rm -rf -- "$lookup" || return 1
        trap - EXIT
        printf '%s\n' "$oid"
        return ;;
      tag)
        if [ "$hops" -ge 4 ]; then
          release_record_error "annotated public tag chain exceeds four objects for $tag"
          return 1
        fi
        hops=$((hops + 1))
        # A successful NUL-delimited read found a NUL before the header ended.
        if ! "${isolated[@]}" "${git[@]}" cat-file tag "$oid" > "$lookup/object" 2>/dev/null ||
           IFS= read -r -d '' header < <(head -n 2 -- "$lookup/object") ||
           ! [[ "$header" =~ $tag_header ]]; then
          break
        fi
        oid=${BASH_REMATCH[1]} declared=${BASH_REMATCH[2]} ;;
      *) break ;;
    esac
  done
  release_record_error "exact public tag $tag does not point to a commit"
)

read_public_release_record() {
  local tag="$1" release notes commit payload chart image prerelease=false
  if ! release_tag_valid "$tag"; then
    release_record_error 'invalid release tag'
    return 1
  fi
  if [ ! -r "$_release_record_root/hack/release-notes.go" ]; then
    release_record_error 'release notes parser unavailable in the sourced repository'
    return 1
  fi
  [[ "$tag" != *-rc.* ]] || prerelease=true
  if ! release=$(public_github_json "releases/tags/$tag"); then
    release_record_error "could not read public release $tag"
    return 1
  fi
  if ! notes=$(jq -ers --arg tag "$tag" --argjson prerelease "$prerelease" '
    select(length == 1) | .[0]
    | select(.tag_name == $tag and .draft == false and .prerelease == $prerelease)
    | .body | strings | select(contains("\u0000") | not)' <<< "$release" 2>/dev/null); then
    release_record_error "invalid release metadata for $tag"
    return 1
  fi
  commit=$(public_tag_commit "$tag" "$2") || return 1
  # Both note formats go through the same top-level Markdown parser. It is
  # needed only when consuming published notes, not for the record producer.
  payload=$(go -C "$_release_record_root" run -mod=readonly ./hack/release-notes.go "$tag" <<< "$notes") || return 1
  case "$payload" in
    modern$'\n'*) validate_release_record "${payload#modern$'\n'}" "$tag" "$commit"; return ;;
    legacy$'\n'*) read -r chart image <<< "${payload#legacy$'\n'}" ;;
    *) release_record_error 'invalid release notes parser output'; return 1 ;;
  esac
  # This is the only source of null run_id. Do not accept null in v1 input.
  jq -cnS --arg tag "$tag" --arg commit "$commit" --arg chart "$chart" --arg image "$image" '
    {schema:1, repository:"Quinyte/assayd", tag:$tag, commit:$commit,
     chart_digest:$chart, image_digest:$image, run_id:null}'
}
