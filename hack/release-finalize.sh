#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0

# The image job sources only the absence guard. Executing this file is the
# sole writer path and requires the separately bound same-run verdict.
# shellcheck source=hack/release-record.sh
if ! source "$(dirname -- "${BASH_SOURCE[0]}")/release-record.sh"; then
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi

require_no_published_release() {
  local tag="$1" status
  release_tag_valid "$tag" || { release_record_error 'invalid release tag'; return 1; }
  # Do not use --fail: only an actual, successfully read 404 is absence.
  # Exact published Release lookups on this public repository need no token.
  if ! status=$(env -i PATH="$PATH" LC_ALL=C curl -qsS --connect-timeout 10 --max-time 30 --proto '=https' \
    --header 'Accept: application/vnd.github+json' --header 'X-GitHub-Api-Version: 2022-11-28' \
    --header 'Cache-Control: no-cache' --output /dev/null --write-out '%{http_code}' \
    "https://api.github.com/repos/Quinyte/assayd/releases/tags/$tag"); then
    release_record_error "could not check for an exact-tag Release for $tag"
    return 1
  fi
  case "$status" in
    404) return 0 ;;
    200) release_record_error "an exact-tag Release already exists for $tag" ;;
    *) release_record_error "could not confirm absence of an exact-tag Release for $tag (expected HTTP 404)" ;;
  esac
}

# Sourcing this script never exposes a release creation entry point.
if [ "${BASH_SOURCE[0]}" != "$0" ]; then return 0; fi

finalize_digest() {
  local artifact="$1" repo="$2" version="$3" expected="$4" media="$5" scratch="$6" token hash
  # Compare the digest of the raw tag response, not a digest table, header
  # or platform-specific manifest selected by a local Docker client.
  if ! _release_oci_get "$scratch/token.json" "https://ghcr.io/token?service=ghcr.io&scope=repository:$repo:pull" ||
     ! token=$(jq -ers 'select(length == 1) | .[0].token | strings | select(test("\\A[A-Za-z0-9._~+/-]+=*\\z"))' "$scratch/token.json") ||
     ! _release_oci_get "$scratch/manifest.json" "https://ghcr.io/v2/$repo/manifests/$version" \
       --header 'Cache-Control: no-cache' --header "Accept: $media" --header @- <<< "Authorization: Bearer $token"; then
    release_record_error "could not resolve current $artifact tag in GHCR"
    return 1
  fi
  hash=$(sha256sum < "$scratch/manifest.json") || return 1
  if [ "sha256:${hash%% *}" != "$expected" ]; then
    release_record_error "$artifact-digest-mismatch: GHCR tag yielded sha256:${hash%% *}, expected $expected"
  fi
}

finalize_release() {
  set -euo pipefail
  if [ "$#" -ne 6 ]; then
    release_record_error 'usage: release-finalize.sh PRODUCED_JSON VERIFIED_JSON EXPECTED_TAG EXPECTED_SHA RUN_ID NOTES_PATH'
    exit 2
  fi
  local produced="$1" verified="$2" tag="$3" sha="$4" run_id="$5" reviewed_notes="$6"
  if [ -z "$produced" ] || [ "$produced" != "$verified" ]; then
    release_record_error 'producer record does not exactly match the verifier verdict'
    exit 1
  fi
  local canonical
  canonical=$(validate_release_record "$produced" "$tag" "$sha")
  if [ "$produced" != "$canonical" ]; then
    release_record_error 'verified record is not canonical JSON'
    exit 1
  fi
  if [ "${GITHUB_REPOSITORY:-}" != Quinyte/assayd ] || [ "${GITHUB_REF:-}" != "refs/tags/$tag" ]; then
    release_record_error 'caller repository or ref does not match the verified release'
    exit 1
  fi
  if [ "$(jq -er '.run_id' <<< "$canonical")" != "$run_id" ]; then
    release_record_error 'verified record does not match caller run ID'
    exit 1
  fi
  if [ "$(git -C "$_release_record_root" rev-parse --verify HEAD)" != "$sha" ]; then
    release_record_error 'finalizer checkout does not match the verified commit'
    exit 1
  fi
  local gh_token="${GH_TOKEN:?finalizer requires the runner token}"
  unset GH_TOKEN

  # shellcheck source=hack/release-verify.sh
  source "$_release_record_root/hack/release-verify.sh"
  umask 077
  # The scratch path is deliberately not local. An errexit exit unwinds this
  # function's locals before the EXIT trap runs, and the trap must still see
  # the path to remove it.
  _release_finalize_scratch=''
  local pending_cancel='' allocation_status=0 scratch notes parsed chart image
  trap 'if [ -n "$_release_finalize_scratch" ]; then (trap "" INT TERM; rm -rf -- "$_release_finalize_scratch"); fi' EXIT
  trap 'pending_cancel=130' INT
  trap 'pending_cancel=143' TERM
  _release_finalize_scratch=$(trap '' INT TERM; mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/assayd-finalize.XXXXXXXX") || allocation_status=$?
  trap 'exit 130' INT
  trap 'exit 143' TERM
  [ -z "$pending_cancel" ] || exit "$pending_cancel"
  [ "$allocation_status" -eq 0 ] || exit "$allocation_status"
  scratch=$_release_finalize_scratch
  notes="$scratch/notes.md"
  local -a latest=(--latest)
  if [[ "$tag" == *-rc.* ]]; then
    latest=(--prerelease --latest=false)
  fi
  if [ "$reviewed_notes" != "docs/release-notes/$tag.md" ]; then
    release_record_error 'notes path must name the reviewed notes for the exact tag'
    exit 1
  fi
  local entry regular='^100(644|755) blob ([0-9a-f]{40})'$'\t''(.+)$'
  entry=$(git -C "$_release_record_root" ls-tree --full-tree "$sha" -- "$reviewed_notes")
  if [[ "$entry" =~ $regular && "${BASH_REMATCH[3]}" == "$reviewed_notes" ]]; then
    git -C "$_release_record_root" cat-file blob "${BASH_REMATCH[2]}" > "$notes"
  elif [ -n "$entry" ]; then
    release_record_error 'expected regular tracked notes at the verified commit'
    exit 1
  elif [[ "$tag" == *-rc.* ]]; then
    printf 'Release candidate %s.\n' "$tag" > "$notes"
  else
    release_record_error 'stable release requires reviewed notes from the tagged checkout'
    exit 1
  fi
  chart=$(jq -er '.chart_digest' <<< "$canonical")
  image=$(jq -er '.image_digest' <<< "$canonical")
  # shellcheck disable=SC2016 # Backticks are Markdown, not shell syntax.
  {
    printf '\n\n### Verified artifacts\n\nCommit: `%s` · Release workflow run: `%s`\n\n' "$sha" "$run_id"
    printf -- '- Chart `oci://ghcr.io/quinyte/charts/assayd`: `%s`\n' "$chart"
    printf -- '- Operator `ghcr.io/quinyte/assayd-operator`: `%s`\n\n' "$image"
    printf '```assayd-release-record-v1\n%s\n```\n' "$verified"
  } >> "$notes"
  # Verify that reviewed prose did not hide or add a record block. This is
  # the same Markdown parser the public reader uses, not a marker grep.
  if ! parsed=$(_release_verify_offline go -C "$_release_record_root" run -mod=readonly ./hack/release-notes.go "$tag" < "$notes") ||
     [ "$parsed" != "modern"$'\n'"$verified" ]; then
    release_record_error 'notes do not contain the one verified record block'
    exit 1
  fi

  trap '_release_cancel_lookup 130' INT
  trap '_release_cancel_lookup 143' TERM
  if ! _release_run_lookup public_tag_commit "$tag" "$scratch" > "$scratch/public-commit"; then
    release_record_error 'could not resolve live public tag'
    exit 1
  fi
  if [ "$(<"$scratch/public-commit")" != "$sha" ]; then
    release_record_error 'live public tag does not match the verified commit'
    exit 1
  fi
  trap 'exit 130' INT
  trap 'exit 143' TERM
  finalize_digest chart quinyte/charts/assayd "${tag#v}" "$chart" application/vnd.oci.image.manifest.v1+json "$scratch"
  finalize_digest image quinyte/assayd-operator "${tag#v}" "$image" application/vnd.oci.image.index.v1+json "$scratch"
  require_no_published_release "$tag"

  # This is not an atomic transaction across GitHub and GHCR. Verify-tag
  # checks existence before POST, not concurrent tag changes. No asset, draft or edit.
  local created
  if ! created=$(GH_TOKEN="$gh_token" GH_HOST=github.com GH_PROMPT_DISABLED=1 GH_CONFIG_DIR="$scratch/gh" \
    gh release create "$tag" --repo Quinyte/assayd --verify-tag --title "$tag" --notes-file "$notes" "${latest[@]}") ||
     [ "$created" != "https://github.com/Quinyte/assayd/releases/tag/$tag" ]; then
    release_record_error "create did not confirm success; inspect the exact-tag Release for $tag before any recovery"
    exit 1
  fi
  printf '%s\n' "$created"
  exit 0
}

finalize_release "$@"
