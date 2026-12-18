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

public_github_json() {
  local response
  # Only the fixed public origin, without curlrc, credentials, proxy/TLS
  # overrides, or redirects. Reject non-200 responses even if they have JSON.
  if ! response=$(env -i PATH="$PATH" LC_ALL=C curl -qfsS --connect-timeout 10 --max-time 30 --proto '=https' \
    --header 'Accept: application/vnd.github+json' --header 'X-GitHub-Api-Version: 2022-11-28' \
    --header 'Cache-Control: no-cache' --write-out '\n%{http_code}' "https://api.github.com/repos/Quinyte/assayd/$1"); then
    return 1
  fi
  [[ "$response" == *$'\n200' ]] || return 1
  printf '%s\n' "${response%$'\n200'}"
}

public_git_target() {
  jq -ers --arg key "$2" --arg expected "$3" '
    select(length == 1) | .[0]
    | select(.[$key] == $expected) | .object
    | select(.type == "commit" or .type == "tag")
    | select(.sha | strings | test("\\A[0-9a-f]{40}\\z"))
    | [.type, .sha] | @tsv' <<< "$1" 2>/dev/null
}

public_tag_commit() {
  local tag="$1" ref target type sha hops=0
  if ! release_tag_valid "$tag"; then
    release_record_error 'invalid release tag'
    return 1
  fi
  # The singular Git Database ref endpoint, not the release's target_commitish
  # or a prefix match, binds the public ref to its immutable object.
  if ! ref=$(public_github_json "git/ref/tags/$tag") ||
     ! target=$(public_git_target "$ref" ref "refs/tags/$tag"); then
    release_record_error "could not resolve exact public tag $tag"
    return 1
  fi
  read -r type sha <<< "$target"
  while [ "$type" = tag ]; do
    if [ "$hops" -ge 4 ]; then
      release_record_error "annotated public tag chain exceeds four objects for $tag"
      return 1
    fi
    hops=$((hops + 1))
    # Follow only validated SHAs on the same origin, never response URLs.
    if ! ref=$(public_github_json "git/tags/$sha") || ! target=$(public_git_target "$ref" sha "$sha"); then
      release_record_error "invalid annotated public tag object for $tag: $sha"
      return 1
    fi
    read -r type sha <<< "$target"
  done
  printf '%s\n' "$sha"
}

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
  commit=$(public_tag_commit "$tag") || return 1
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
