#!/bin/bash -p
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
# Public provenance only; does not run preflight or authorize a release.

case ":${PATH-}:" in
  *::*|*:[!/]* )
    printf 'release provenance: PATH requires only nonempty absolute directories\n' >&2
    if [[ ${BASH_SOURCE[0]} == "$0" ]]; then exit 1; fi
    return 1 ;;
esac

# A file symlink can put this script in one checkout and its helper in another.
if [[ -L ${BASH_SOURCE[0]} ]]; then
  printf 'release provenance: verifier script must not be a symlink\n' >&2
  if [[ ${BASH_SOURCE[0]} == "$0" ]]; then exit 1; fi
  return 1
fi
# Preserve trailing newlines in both captures so neither can select a sibling.
if ! _release_provenance_dir=$(
  _release_provenance_entry=$(dirname -- "${BASH_SOURCE[0]}" && printf '.') || exit 1
  CDPATH='' cd -P -- "${_release_provenance_entry%$'\n.'}" && printf '%s.' "$PWD"
); then
  printf 'release provenance: could not resolve verifier checkout\n' >&2
  if [[ ${BASH_SOURCE[0]} == "$0" ]]; then exit 1; fi
  return 1
fi
_release_provenance_dir=${_release_provenance_dir%.}
if (LC_ALL=C; [[ "$_release_provenance_dir/${BASH_SOURCE[0]##*/}" == *[[:cntrl:]]* ||
                 "$_release_provenance_dir/${BASH_SOURCE[0]##*/}" == *$'\302'[$'\200'-$'\237']* ]]); then
  unset _release_provenance_dir
  printf 'release provenance: physical verifier path must not contain control characters\n' >&2
  if [[ ${BASH_SOURCE[0]} == "$0" ]]; then exit 1; fi
  return 1
fi
_release_provenance_checkout=${_release_provenance_dir%/*}
_release_provenance_checkout=${_release_provenance_checkout:-/}
unset _release_provenance_dir
if [[ $(builtin declare -p _release_provenance_root 2>/dev/null) =~ ^declare\ -[a-z]*r[a-z]*\ _release_provenance_root= ]]; then
  # Directory identity can match even when the physical paths differ in case.
  if ! [[ ${_release_provenance_root:-} -ef "$_release_provenance_checkout" ]]; then
    unset _release_provenance_checkout
    printf 'release provenance: verifier already bound to a different checkout\n' >&2
    if [[ ${BASH_SOURCE[0]} == "$0" ]]; then exit 1; fi
    return 1
  fi
elif ! builtin readonly _release_provenance_root="$_release_provenance_checkout" 2>/dev/null; then
  unset _release_provenance_checkout
  printf 'release provenance: could not bind verifier checkout\n' >&2
  if [[ ${BASH_SOURCE[0]} == "$0" ]]; then exit 1; fi
  return 1
fi
unset _release_provenance_checkout

# Use the already validated record's TAG COMMIT IMAGE_DIGEST. Cosign v3.1.5
# must have been provisioned and checksum-verified by the caller.
verify_public_provenance() (
  if [[ ${_release_verify_root:-} != "$_release_provenance_root" ]]; then
    # shellcheck source=hack/release-verify.sh
    source "$_release_provenance_root/hack/release-verify.sh" || return 1
  fi
  _release_verify_offline go -C "$_release_provenance_root" run -mod=readonly ./hack/release-provenance "$@"
)

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  verify_public_provenance "$@"
fi
