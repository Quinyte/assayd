#!/bin/bash -p
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0

# Supported entry is direct execution or explicit /bin/bash -p. This guard
# checks current mode before any lookup, not startup: a BASH_ENV hook in an
# unsupported invocation may already have run and enabled -p.
if [[ ${BASH_SOURCE[0]} == "$0" && ${1:-} == exercise-row ]]; then
  if [[ $- != *p* ]]; then
    builtin printf 'release verify: exercise-row supports only direct execution or /bin/bash -p; current Bash is not in privileged mode\n' >&2
    exit 1
  fi
  builtin unset BASH_ENV ENV
  case ":${PATH-}:" in
    *::*|*:[!/]*)
      builtin printf 'release verify: row launcher PATH requires only nonempty absolute directories\n' >&2
      exit 1 ;;
  esac
fi

# A file symlink can put the verifier in one checkout and its helper in another.
if [[ -L ${BASH_SOURCE[0]} ]]; then
  printf 'release verify: verifier script must not be a symlink\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
if [[ $(builtin declare -p _release_verify_root 2>/dev/null) =~ ^declare\ -[a-z]*r[a-z]*\ _release_verify_root= ]]; then
  printf 'release verify: verifier already bound to a checkout\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
# Preserve trailing newlines at both path captures so neither can select a sibling.
if ! _release_verify_checkout=$(
  _release_verify_dir=$(dirname -- "${BASH_SOURCE[0]}" && printf '.') || exit 1
  CDPATH='' cd -P -- "${_release_verify_dir%$'\n.'}/.." && printf '%s.' "$PWD"
); then
  printf 'release verify: could not resolve verifier checkout\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
_release_verify_checkout=${_release_verify_checkout%.}
if (LC_ALL=C; [[ "$_release_verify_checkout" == *[[:cntrl:]]* || "$_release_verify_checkout" == *$'\302'[$'\200'-$'\237']* ]]); then
  printf 'release verify: verifier checkout must not contain control characters\n' >&2
  if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
  return 1
fi
# A sourced caller can reuse a loaded helper only from the same physical root.
_release_verify_record_loaded=false
if [[ $(builtin declare -p _release_record_root 2>/dev/null) =~ ^declare\ -[a-z]*r[a-z]*\ _release_record_root= ]]; then
  if [[ ${_release_record_root:-} != "$_release_verify_checkout" ]]; then
    printf 'release verify: release record helper already bound to a different checkout\n' >&2
    if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
    return 1
  fi
  _release_verify_record_loaded=true
fi
if [[ ${BASH_SOURCE[0]} != "$0" && $_release_verify_record_loaded == true ]]; then
  if ! builtin declare -F validate_release_record >/dev/null; then
    printf 'release verify: already-loaded release record helper is incomplete\n' >&2
    return 1
  fi
else
  if [[ -L "$_release_verify_checkout/hack/release-record.sh" ]]; then
    printf 'release verify: release record helper must not be a symlink\n' >&2
    if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
    return 1
  fi
  # shellcheck source=hack/release-record.sh
  if ! source "$_release_verify_checkout/hack/release-record.sh"; then
    if [ "${BASH_SOURCE[0]}" = "$0" ]; then exit 1; fi
    return 1
  fi
fi
readonly _release_verify_root="$_release_verify_checkout"
readonly _release_fetch_deadline=15s
unset _release_verify_checkout _release_verify_record_loaded

_release_verify_error() {
  printf 'release verify: %s\n' "$*" >&2
  return 1
}

_release_verify_git() {
  local repo="$1" home="$2" operation="$3" deadline version
  shift 2
  set -- git -C "$repo" -c credential.helper= -c http.followRedirects=false \
    -c protocol.allow=never -c protocol.https.allow=always "$@"
  if [ "$operation" = fetch ]; then
    if ! deadline=$(command -v gtimeout || command -v timeout) ||
       ! version=$("$deadline" --version) || [[ "$version" != *'(GNU coreutils)'* ]]; then
      _release_verify_error 'GNU coreutils timeout is required for the public Git fetch (gtimeout on macOS)'
      return 1
    fi
    # Do not use --foreground: the hard deadline covers Git and its HTTPS
    # helper in the same process group, even if either ignores TERM.
    # The timer reports its own signal; exit 137 alone cannot say who sent it.
    set -- "$deadline" --verbose --signal=KILL "$_release_fetch_deadline" "$@"
  fi
  env -i PATH="$PATH" LC_ALL=C HOME="$home" XDG_CONFIG_HOME="$home" \
    GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 "$@"
}

# Callers select only fixed repository paths. Read raw blobs from the exact
# public commit, never checking out code or applying archive attributes/filters.
_release_fetch_tagged_files() (
  local tag="$1" commit="$2" dir="$3" resolved scratch fetched file entry blob out status=0
  local regular='^100(644|755) blob ([0-9a-f]{40})'$'\t''(.+)$'
  shift 3
  if ! release_tag_valid "$tag" || ! [[ "$commit" =~ ^[0-9a-f]{40}$ ]]; then
    _release_verify_error 'invalid tagged inputs: expected an exact release tag and full commit SHA'
    return 1
  fi
  umask 077
  scratch=$(mktemp -d "${TMPDIR:-/tmp}/assayd-tag.XXXXXXXX") || return 1
  # Capture the path before the function locals go out of scope.
  # shellcheck disable=SC2064
  trap "rm -rf -- $(printf '%q' "$scratch")" EXIT
  # Hold the exact-ref lookup below the caller-owned source scratch.
  resolved=$(public_tag_commit "$tag" "$scratch") || return 1
  if [ "$resolved" != "$commit" ]; then
    _release_verify_error "tag-commit-mismatch: $tag resolves to $resolved, expected $commit"
    return 1
  fi

  mkdir -- "$scratch/git" "$scratch/home" || return 1
  _release_verify_git "$scratch/git" "$scratch/home" init --quiet --bare --template= || return 1
  _release_verify_git "$scratch/git" "$scratch/home" fetch --quiet --depth=1 --no-tags --no-recurse-submodules \
    --no-auto-maintenance https://github.com/Quinyte/assayd.git "$commit" || status=$?
  case "$status" in
    0) ;;
    137) _release_verify_error "fetch was killed (exit 137; cause unconfirmed): public commit $commit for $tag"; return 1 ;;
    *) _release_verify_error "could not fetch public commit $commit for $tag (exit $status)"; return 1 ;;
  esac
  fetched=$(_release_verify_git "$scratch/git" "$scratch/home" rev-parse --verify 'FETCH_HEAD^{commit}') || return 1
  if [ "$fetched" != "$commit" ]; then
    _release_verify_error "fetched-commit-mismatch: fetched $fetched, expected $commit"
    return 1
  fi
  for file in "$@"; do
    entry=$(_release_verify_git "$scratch/git" "$scratch/home" ls-tree --full-tree "$commit" -- "$file") || return 1
    if ! [[ "$entry" =~ $regular && "${BASH_REMATCH[3]}" == "$file" ]]; then
      _release_verify_error "$file is not a regular tracked file at $commit"
      return 1
    fi
    blob=${BASH_REMATCH[2]}
    out="$scratch/files/$file"
    mkdir -p -- "${out%/*}" || return 1
    _release_verify_git "$scratch/git" "$scratch/home" cat-file blob "$blob" > "$out" || return 1
  done
  mkdir -- "$dir" || return 1
  if ! cp -R -- "$scratch/files/." "$dir"; then
    rm -rf -- "$dir"
    return 1
  fi
)

load_tagged_inputs() {
  local -a files=(docs/install.md)
  # The historical control only needs the stale install pin to refuse.
  if [ "$1" != v0.7.0 ]; then
    files+=(docs/supply-chain.md examples/echo-suite.yaml examples/echo-agent.yaml examples/bad-revision.yaml)
  fi
  _release_fetch_tagged_files "$1" "$2" "$3" "${files[@]}"
}

# The parsers use the launcher's trusted, pre-populated Go caches. A missing
# dependency or toolchain is a setup error, never a reason to contact a proxy,
# checksum service, or VCS. Select the pinned local binary before running Go.
_release_verify_offline() (
  local pinned info current bin actual
  local -a offline=(GOENV=off GOAUTH=off 'GOFLAGS=-buildvcs=false' GOPROXY=off GONOPROXY=none 'GOVCS=*:off'
    GOSUMDB=off GOWORK=off GOTOOLCHAIN=local CGO_ENABLED=0 GIT_CONFIG_GLOBAL=/dev/null LC_ALL=C
    "HOME=${HOME:-/dev/null}" "GOMODCACHE=${GOMODCACHE:-}" "GOCACHE=${GOCACHE:-}")
  pinned=$(awk '/^toolchain go[0-9]+\.[0-9]+\.[0-9]+$/ { print $2 }' "$_release_verify_root/go.mod") || return 1
  if ! [[ "$pinned" =~ ^go[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    _release_verify_error 'no exact Go toolchain pin in the verifier checkout'
    return 1
  fi
  info=$(env -i "${offline[@]}" PATH="$PATH" go -C "$_release_verify_root" env -json \
    GOVERSION GOROOT GOHOSTOS GOHOSTARCH GOMODCACHE) || return 1
  current=$(jq -er '.GOVERSION' <<< "$info") || return 1
  if [ "$current" = "$pinned" ]; then
    bin=$(jq -er '.GOROOT + "/bin"' <<< "$info") || return 1
  else
    bin=$(jq -er --arg pin "$pinned" '
      .GOMODCACHE + "/golang.org/toolchain@v0.0.1-" + $pin + "." + .GOHOSTOS + "-" + .GOHOSTARCH + "/bin"' <<< "$info") || return 1
  fi
  if [ ! -x "$bin/go" ]; then
    _release_verify_error "Go $pinned is not installed or cached; prepare it before preflight"
    return 1
  fi
  actual=$(env -i "${offline[@]}" PATH="$bin:$PATH" "$bin/go" env GOVERSION) || return 1
  if [ "$actual" != "$pinned" ]; then
    _release_verify_error "Go toolchain mismatch: found $actual, expected $pinned"
    return 1
  fi
  env -i "${offline[@]}" PATH="$bin:$PATH" "$@"
)

check_install_pin() {
  local doc="$1"
  [[ "$doc" == /* ]] || doc="$PWD/$doc"
  if ! release_tag_valid "$2"; then
    _release_verify_error 'invalid release tag for install pin'
    return 1
  fi
  _release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-pin "$doc" "$2"
}

_release_recipe_data() {
  local tree="$1"
  shift
  [[ "$tree" == /* ]] || tree="$PWD/$tree"
  _release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-pin recipes "$tree" "$@"
}

_release_helm_stderr() {
  # Only report fixed categories from the bounded stderr prefix. Even an
  # otherwise recognizable Helm error can include credentials or terminal codes.
  LC_ALL=C head -c 4096 -- "$1" | LC_ALL=C awk '
    /401 Unauthorized|403 Forbidden|insufficient_scope/ { print "registry denied access"; found = 1; exit }
    /context deadline exceeded|i\/o timeout|TLS handshake timeout/ { print "network timeout"; found = 1; exit }
    /x509:|certificate signed by unknown authority/ { print "TLS certificate rejection"; found = 1; exit }
    END { if (!found) print "no recognized stderr diagnostic" }'
}

_release_chart_pull() (
  local dir="$1" expected="$2" stage="$3" seen status=0 diagnostic
  shift 3
  cd -- "$dir" || return 1
  "$@" > ../pull.stdout 2> ../pull.stderr || status=$?
  if [ "$status" -ne 0 ]; then
    diagnostic=$(_release_helm_stderr ../pull.stderr) || diagnostic='could not classify Helm stderr'
    _release_verify_error "Helm pull failed: $stage (exit $status; $diagnostic)"
    return 1
  fi
  if ! seen=$(awk '
    /^Digest:/ { count++; digest = $0 }
    END {
      if (count != 1 || digest !~ /^Digest: sha256:[0-9a-f]+$/ || length(digest) != 79) exit 1
      print substr(digest, 9)
    }' ../pull.stdout ../pull.stderr); then
    _release_verify_error "expected exactly one valid Digest line: $stage"
    return 1
  fi
  if [ "$seen" != "$expected" ]; then
    _release_verify_error "chart-digest-mismatch: $stage yielded $seen, expected $expected"
    return 1
  fi
  shopt -s nullglob dotglob
  local -a entries=(*)
  if [ "${#entries[@]}" -ne 1 ] || [[ "${entries[0]}" != *.tgz || ! -f "${entries[0]}" || -L "${entries[0]}" ]]; then
    _release_verify_error "expected exactly one regular chart archive: $stage"
    return 1
  fi
  printf '%s/%s\n' "$dir" "${entries[0]}"
)

_release_oci_get() {
  local out="$1" url="$2" status
  shift 2
  status=$(env -i PATH="$PATH" LC_ALL=C curl -qfsS --connect-timeout 10 --max-time 30 --max-filesize 1048576 \
    --proto '=https' --write-out '%{http_code}' --output "$out" "$@" "$url") || return 1
  if [ "$status" != 200 ]; then
    _release_verify_error "GHCR returned HTTP $status; expected 200"
  fi
}

_release_image_manifest() {
  local ref="$1" out="$2" expected="$3" media="$4" stage="$5" token="$6" hash
  # Fixed origin and pull scope; never follow a challenge/redirect URL or put
  # the anonymous pull token in argv. Hash exact bytes, including line endings.
  if ! _release_oci_get "$out" "https://ghcr.io/v2/quinyte/assayd-operator/manifests/$ref" \
    --header "Accept: $media" --header @- <<< "Authorization: Bearer $token"; then
    _release_verify_error "image-lookup: GHCR manifest $ref ($stage)"
    return 1
  fi
  hash=$(sha256sum < "$out") || return 1
  if [ "sha256:${hash%% *}" != "$expected" ]; then
    _release_verify_error "image-digest-mismatch: $stage yielded sha256:${hash%% *}, expected $expected"
  fi
}

# Launcher-only artifact check. All expected inputs come from the release
# record. The caller owns DIR's parent and its cleanup. On success stdout
# contains the verified archive path and linux/amd64 manifest digest as JSON.
# The index digest already lives in the exact release record.
verify_oci() (
  if [ "$#" -ne 5 ] || ! release_tag_valid "$1" || ! [[ "$2" =~ ^[0-9a-f]{40}$ ]] ||
     ! release_digest_valid "$3" || ! release_digest_valid "$4"; then
    _release_verify_error 'invalid OCI input: expected tag, commit, chart digest, image digest and output directory'
    return 1
  fi
  local tag="$1" commit="$2" chart_digest="$3" image_digest="$4" dir="$5" version="${1#v}"
  local chart=ghcr.io/quinyte/charts/assayd image=ghcr.io/quinyte/assayd-operator
  local index_media=application/vnd.oci.image.index.v1+json manifest_media=application/vnd.oci.image.manifest.v1+json
  local signing_type=https://sigstore.dev/cosign/sign/v1
  local helm cosign deadline tool_version home by_tag by_digest archive_sha token
  local descriptor amd64 amd64_size received_size config config_size
  if ! helm=$(command -v helm) || ! cosign=$(command -v cosign) || ! [[ "$helm" == /* && "$cosign" == /* ]]; then
    _release_verify_error 'OCI tools helm and cosign must resolve to launcher executables on an absolute PATH'
    return 1
  fi
  if ! deadline=$(command -v gtimeout || command -v timeout) || ! [[ "$deadline" == /* ]] ||
     ! tool_version=$("$deadline" --version) || [[ "$tool_version" != *'(GNU coreutils)'* ]]; then
    _release_verify_error 'GNU coreutils timeout is required for OCI tools (gtimeout on macOS)'
    return 1
  fi
  umask 077
  mkdir -- "$dir" || return 1
  dir=$(CDPATH='' cd -P -- "$dir" && pwd -P) || return 1
  home="$dir/home"
  mkdir -- "$home" "$dir/no-helpers" "$dir/by-tag" "$dir/by-digest" || return 1
  # Empty HOME alone does not prevent Helm from discovering a native Docker
  # credential helper. Resolve trusted binaries first, then give them no helpers.
  local -a isolated=(env -i "PATH=$dir/no-helpers" LC_ALL=C "HOME=$home" "DOCKER_CONFIG=$home/docker"
    "HELM_REGISTRY_CONFIG=$home/helm-registry.json" "XDG_CONFIG_HOME=$home/config" "XDG_CACHE_HOME=$home/cache"
    "XDG_DATA_HOME=$home/data" "KUBECONFIG=$home/kubeconfig" "$deadline" --signal=KILL 90s)
  local -a identity=(--check-claims=true
    --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/$tag"
    --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha "$commit")

  by_tag=$(_release_chart_pull "$dir/by-tag" "$chart_digest" 'tag pull' \
    "${isolated[@]}" "$helm" pull "oci://$chart" --version "$version") || return 1
  if ! "${isolated[@]}" "$cosign" verify-attestation --type "$signing_type" "${identity[@]}" "$chart@$chart_digest" >/dev/null; then
    _release_verify_error 'signature: chart'
    return 1
  fi
  by_digest=$(_release_chart_pull "$dir/by-digest" "$chart_digest" 'digest pull' \
    "${isolated[@]}" "$helm" pull "oci://$chart@$chart_digest") || return 1
  archive_sha=$(_release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-chart \
    "$by_tag" "$by_digest" "$version" "$image" "$image_digest") || return 1

  if ! _release_oci_get "$dir/token.json" 'https://ghcr.io/token?service=ghcr.io&scope=repository:quinyte/assayd-operator:pull'; then
    _release_verify_error 'image-lookup: anonymous GHCR pull token'
    return 1
  fi
  if ! token=$(jq -ers 'select(length == 1) | .[0].token | strings | select(test("\\A[A-Za-z0-9._~+/-]+=*\\z"))' "$dir/token.json"); then
    _release_verify_error 'invalid anonymous GHCR pull token'
    return 1
  fi
  _release_image_manifest "$version" "$dir/tag.json" "$image_digest" "$index_media" 'tag manifest' "$token" || return 1
  _release_image_manifest "$image_digest" "$dir/index.json" "$image_digest" "$index_media" 'index manifest' "$token" || return 1
  descriptor=$(_release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-descriptor \
    amd64 "$dir/index.json") || return 1
  read -r amd64 amd64_size <<< "$descriptor"
  _release_image_manifest "$amd64" "$dir/amd64.json" "$amd64" "$manifest_media" 'linux/amd64 manifest' "$token" || return 1
  received_size=$(wc -c < "$dir/amd64.json") || return 1
  if [ "$received_size" -ne "$amd64_size" ]; then
    _release_verify_error "image-size-mismatch: linux/amd64 manifest yielded ${received_size//[[:space:]]/} bytes, expected $amd64_size"
    return 1
  fi
  descriptor=$(_release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-descriptor \
    config "$dir/amd64.json") || return 1
  read -r config config_size <<< "$descriptor"
  if ! "${isolated[@]}" "$cosign" verify-attestation --type "$signing_type" "${identity[@]}" "$image@$image_digest" >/dev/null; then
    _release_verify_error 'signature: image'
    return 1
  fi
  if ! "${isolated[@]}" "$cosign" verify-attestation --type spdxjson "${identity[@]}" "$image@$image_digest" >/dev/null; then
    _release_verify_error 'signature: image SPDX SBOM'
    return 1
  fi
  # Helm can save its archive with mode 0644 despite the private directory's
  # umask. Check the same bytes on the fd used to normalize the mode before
  # handing out the path. archive_sha is not the registry manifest digest.
  _release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-chart \
    private-archive "$by_digest" "$archive_sha" || return 1
  printf 'release verify: image index=%s linux/amd64=%s config=%s (manifest bytes=%s, declared config bytes=%s)\n' \
    "$image_digest" "$amd64" "$config" "$amd64_size" "$config_size" >&2
  jq -cn --arg archive "$by_digest" --arg archive_sha "$archive_sha" --arg amd64 "$amd64" \
    '{verified_chart: $archive, archive_sha256: $archive_sha, image_linux_amd64_digest: $amd64}'
)

_release_read_public_record() {
  local helper="$_release_verify_root/hack/release-record.sh"
  if [[ -L "$helper" ]]; then
    _release_verify_error 'release record helper must not be a symlink'
    return 1
  fi
  # The trusted notes parser runs with the same offline policy as the recipe parser.
  # shellcheck disable=SC2016 # Positional arguments belong to the child Bash.
  _release_verify_offline bash -c 'source "$1" && read_public_release_record "$2" "$3"' _ "$helper" "$1" "$2"
}

# RECORD has already been validated by the trusted launcher. Only its target
# tag and commit select the changelog. DIR must be new, with a caller-owned
# parent and no control characters. Keep it intact after success.
verify_published_baseline() (
  if [ "$#" -ne 3 ]; then
    _release_verify_error 'baseline requires target tag, validated target record and new output directory'
    return 1
  fi
  local tag="$1" record="$2" dir="$3" parent leaf physical commit previous baseline chart_digest image_digest oci complete=false
  if [[ -z "$dir" || "$dir" == *[[:cntrl:]]* ]]; then
    _release_verify_error 'baseline output directory must be nonempty and contain no control characters'
    return 1
  fi
  if ! commit=$(jq -ers --arg tag "$tag" '
    select(length == 1) | .[0] | select(.tag == $tag)
    | .commit | strings | select(test("\\A[0-9a-f]{40}\\z"))' <<< "$record"); then
    _release_verify_error 'invalid baseline target record: expected target tag and commit'
    return 1
  fi
  # Resolve the parent before creating anything. The sentinel preserves a
  # trailing newline in the physical path so it is rejected, not stripped.
  parent=$(dirname -- "$dir") && leaf=$(basename -- "$dir") || return 1
  physical=$(CDPATH='' cd -P -- "$parent" && printf '%s.' "$PWD") || return 1
  physical=${physical%.}
  dir="${physical%/}/$leaf"
  if [[ "$dir" == *[[:cntrl:]]* ]]; then
    _release_verify_error 'baseline output directory must be nonempty and contain no control characters'
    return 1
  fi
  umask 077
  mkdir -- "$dir" || return 1
  trap 'if [ "$complete" = false ]; then rm -rf -- "$dir"; fi' EXIT
  TMPDIR="$dir" _release_fetch_tagged_files "$tag" "$commit" "$dir/target" CHANGELOG.md || return 1
  previous=$(_release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-pin \
    previous-stable "$dir/target/CHANGELOG.md" "$tag") || return 1
  rm -rf -- "$dir/target" || return 1
  baseline=$(_release_read_public_record "$previous" "$dir") || return 1
  commit=$(jq -er '.commit' <<< "$baseline") || return 1
  chart_digest=$(jq -er '.chart_digest' <<< "$baseline") || return 1
  image_digest=$(jq -er '.image_digest' <<< "$baseline") || return 1
  oci=$(verify_oci "$previous" "$commit" "$chart_digest" "$image_digest" "$dir/oci") || return 1
  jq -ce --argjson record "$baseline" --arg url "https://github.com/Quinyte/assayd/releases/tag/$previous" \
    '. + {record: $record, release_url: $url}' <<< "$oci" > "$dir/consumer.tmp" || return 1
  mv -- "$dir/consumer.tmp" "$dir/consumer.json" || return 1
  complete=true
)

_release_preflight_worker() {
  local scratch="$1" tag="$2" record commit
  shift
  if [ "$#" -eq 2 ]; then
    record=$(cat -- "$2") || return 1
    if ! commit=$(jq -er '.commit | strings' <<< "$record"); then
      _release_verify_error 'invalid release record: no commit in the supplied record'
      return 1
    fi
  else
    record=$(_release_read_public_record "$tag" "$scratch") || return 1
    commit=$(jq -er '.commit' <<< "$record") || return 1
    # Only the public historical lookup can supply a legacy record without a run_id.
    if [ "$tag" = v0.7.0 ]; then
      _release_preflight_historical "$scratch" "$tag" "$commit"
      return "$?"
    fi
  fi
  _release_preflight_check "$scratch" "$tag" "$commit" "$record"
}

_release_preflight_historical() {
  local scratch="$1" tag="$2" commit="$3"
  TMPDIR="$scratch" load_tagged_inputs "$tag" "$commit" "$scratch/target" || return 1
  check_install_pin "$scratch/target/docs/install.md" "$tag" || return 1
  _release_verify_error 'v0.7.0 is diagnostic only'
}

# The optional tree is a private copy from a completed preflight at the
# expected tag and commit. Replay checks its bytes rather than refetching them.
_release_preflight_check() {
  local scratch="$1" tag="$2" commit="$3" record="$4" target="${5:-}" chart_digest image_digest recipes oci
  record=$(validate_release_record "$record" "$tag" "$commit") || return 1
  if [ "$tag" = v0.7.0 ]; then
    _release_preflight_historical "$scratch" "$tag" "$commit"
    return "$?"
  fi
  if [ -z "$target" ]; then
    target="$scratch/target"
    TMPDIR="$scratch" load_tagged_inputs "$tag" "$commit" "$target" || return 1
  fi
  chart_digest=$(jq -er '.chart_digest' <<< "$record") || return 1
  image_digest=$(jq -er '.image_digest' <<< "$record") || return 1
  recipes=$(_release_recipe_data "$target" "$tag" "$commit" "$chart_digest" "$image_digest") || return 1
  oci=$(verify_oci "$tag" "$commit" "$chart_digest" "$image_digest" "$scratch/oci") || return 1
  # Bind ASSAYD_CHART_FILE to the actual digest-pulled path, not a filename
  # from the docs. The private handoff is never published.
  (umask 077; jq -e --argjson oci "$oci" --argjson record "$record" '
    (.recipes[].steps[] | select(has("argv")) | .argv) |=
      map(if . == "{ASSAYD_CHART_FILE}" then $oci.verified_chart else . end)
    | . + $oci + {record: $record}' \
    <<< "$recipes" > "$scratch/consumer.tmp" && mv -- "$scratch/consumer.tmp" "$scratch/consumer.json")
}

# Sourceable identity check with the same private directory
# and cluster bindings used for installation. No independent expected digests.
assert_operator_identity() {
  if [ "$#" -ne 4 ] || [[ "$1" != /* || "$2" != /* ]]; then
    _release_verify_error 'operator identity requires absolute verified run directory and private kubeconfig, context and namespace'
    return 1
  fi
  _release_verify_offline go -C "$_release_verify_root" run -mod=readonly ./hack/release-operator "$@"
}

_release_record_signal() {
  # Keep the first cancellation across worker, publication and EXIT traps.
  _release_cli_pending=${_release_cli_pending:-$1}
}

_release_defer_signals() {
  trap '_release_record_signal 130' INT
  trap '_release_record_signal 143' TERM
}

_release_exit_on_signal() {
  _release_record_signal "$1"
  exit "$_release_cli_pending"
}

_release_cancel_preflight() {
  _release_record_signal "$1"
  trap '' INT TERM
  # The CLI owns one worker group. Kill the shell and its substitutions so
  # they cannot start the next operation; a GNU timeout group already running
  # a Helm/cosign/Git command still has its own hard deadline.
  if [ "$(jobs -p)" = "$_release_cli_worker" ]; then
    kill -KILL -- "-$_release_cli_worker" 2>/dev/null || :
  fi
  wait "$_release_cli_worker" 2>/dev/null || :
  exit "$_release_cli_pending"
}

_release_build_row_tools() {
  local bin="$1/bin" tool
  mkdir -- "$bin" || return 1
  if ! _release_verify_offline go -C "$_release_verify_root" build -mod=readonly -o "$bin/" \
    ./hack/release-floor ./hack/release-operator ./hack/release-row; then
    _release_verify_error 'could not build trusted row tools offline'
    return 1
  fi
  for tool in release-floor release-operator release-row; do
    if [[ ! -f "$bin/$tool" || ! -x "$bin/$tool" ]]; then
      _release_verify_error "missing trusted row executable: $tool"
      return 1
    fi
  done
}

_release_row_diagnostics() {
  # A diagnostic on stderr is never a row marker, even if the text matches.
  LC_ALL=C sed 's/^/release row stderr: /' "$_release_cli_scratch/row.stderr" >&2
}

_release_cancel_row() {
  _release_record_signal "$1"
  trap '' INT TERM
  local signal=TERM
  if [ "$_release_cli_pending" -eq 130 ]; then signal=INT; fi
  if [ "$(jobs -pr)" = "$_release_cli_worker" ]; then
    kill -s "$signal" -- "$_release_cli_worker" 2>/dev/null || :
  fi
  wait "$_release_cli_worker" 2>/dev/null || :
  _release_row_diagnostics || :
  exit "$_release_cli_pending"
}

_release_cleanup_cli() {
  local scratch="$_release_cli_scratch"
  if [ -z "$scratch" ]; then return 0; fi
  if [ "$_release_cli_row_started" = true ] && [ "$_release_cli_released_scratch" != "$scratch" ]; then
    if [ ! -f "$scratch/row.releasable" ]; then
      printf 'release verify: retaining private row inputs (check cleanup): %s\n' "$scratch" >&2
      return 1
    fi
    # The first removal can unlink the receipt before failing. Latch its
    # authority only for this scratch path so EXIT can finish that removal.
    _release_cli_released_scratch=$scratch
  fi
  # The launcher records a foreground-group signal while only the owned
  # removal ignores it. Cancellation does not replace disposal proof.
  if ! (trap '' INT TERM; exec rm -rf -- "$scratch"); then
    _release_verify_error 'could not remove private row inputs' || :
    return 1
  fi
  _release_cli_scratch=''
  _release_cli_released_scratch=''
}

_release_exit_cli() {
  local status="$1"
  _release_defer_signals
  trap - EXIT
  _release_cleanup_cli || :
  exit "${_release_cli_pending:-$status}"
}

_release_cancel_output() {
  _release_record_signal "$1"
  trap '' INT TERM
  # Only the tracked shell job, never a bare PID or the foreground group.
  if [ -n "$_release_cli_worker" ] && [ "$(jobs -p)" = "$_release_cli_worker" ]; then
    kill -s "$2" %% 2>/dev/null || :
  fi
}

_release_wait_output() {
  local status=0
  _release_cli_worker=$1
  if [ -n "$_release_cli_pending" ]; then _release_cancel_output "$_release_cli_pending" "$2"; fi
  wait "$_release_cli_worker" 2>/dev/null || status=$?
  if [ -n "$_release_cli_pending" ]; then
    wait "$_release_cli_worker" 2>/dev/null || :
    status=$_release_cli_pending
  fi
  _release_cli_worker=''
  return "$status"
}

_release_publish_row_output() {
  local marker_bytes="$1" evidence_bytes="$2" deadline="$3" status=0 stop=KILL
  _release_cli_worker=''
  trap '_release_cancel_output 130 "$stop"' INT
  trap '_release_cancel_output 143 "$stop"' TERM
  # Wait in Bash so PID-only signals interrupt the wait. Keep the jobs in the
  # foreground group (e.g. for TOSTOP) but signal only the tracked job.
  if [ "$evidence_bytes" -gt 0 ]; then
    LC_ALL=C head -c "$evidence_bytes" <&0 3<&- &
    _release_wait_output "$!" "$stop" || status=$?
    [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"
    if [ "$status" -ne 0 ]; then
      _release_verify_error 'could not copy verified row evidence' || :
      return "$status"
    fi
  fi
  [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"

  # The single dd block is smaller than PIPE_BUF: the actual pipe write
  # commits PASS. Cancellation racing a successful write cannot undo it.
  # TERM asks GNU timeout to stop and reap its one direct writer; the local
  # write budget also bounds backpressure with no cancellation or reader.
  stop=TERM
  (
    [ -z "$_release_cli_pending" ] || exit "$_release_cli_pending"
    exec "$deadline" --foreground --signal=TERM --kill-after=1s 5s \
      /bin/dd bs="$marker_bytes" count=1 iflag=fullblock status=none
  ) <&3 3<&- &
  _release_wait_output "$!" "$stop" || status=$?
  [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"
  case "$status" in
    0) ;;
    124) _release_verify_error 'terminal row marker write timed out' || : ;;
    *) _release_verify_error "terminal row marker write failed (exit $status)" || : ;;
  esac
  return "$status"
}

_release_exercise_row() {
  local row="$1" status=0 marker="PASS a3:$1" output size ending evidence_bytes boundary='' deadline version marker_file
  : > "$_release_cli_scratch/row.stdout" || return "$?"
  : > "$_release_cli_scratch/row.stderr" || return "$?"
  [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"
  # From here on, only the supervisor can acknowledge safe scratch removal,
  # including if the next exec fails or the supervisor is itself killed.
  _release_cli_row_started=true
  # A new job group keeps the caller's foreground signal off the row and its
  # supervisor. Forward to the supervisor only, then wait for it to reap.
  set -m
  (
    set +m
    CDPATH='' cd -P -- "$_release_cli_scratch" || exit 1
    exec env -i PATH="$PWD/bin:$PATH" LC_ALL=C TMPDIR="$PWD" DOCKER_HOST="${DOCKER_HOST:-}" \
      "$PWD/bin/release-row" "$@"
  ) </dev/null >> "$_release_cli_scratch/row.stdout" 2>> "$_release_cli_scratch/row.stderr" &
  _release_cli_worker=$!
  # The job keeps its own group. Do not create one for foreground tools:
  # Bash's redundant parent/child setpgid calls can race on Darwin.
  set +m
  trap '_release_cancel_row 130' INT
  trap '_release_cancel_row 143' TERM
  [ -z "$_release_cli_pending" ] || _release_cancel_row "$_release_cli_pending"
  wait "$_release_cli_worker" || status=$?
  trap '_release_exit_on_signal 130' INT
  trap '_release_exit_on_signal 143' TERM
  _release_row_diagnostics || return "$?"
  if [ "$status" -ne 0 ]; then
    _release_verify_error "$row exited $status" || :
    return "$status"
  fi
  if [ ! -f "$_release_cli_scratch/row.releasable" ]; then
    _release_verify_error 'terminal supervisor did not acknowledge scratch release' || :
    return 1
  fi
  output="$_release_cli_scratch/row.stdout"
  size=$(LC_ALL=C wc -c < "$output") || return "$?"
  ending=$(LC_ALL=C tail -c 1 -- "$output" && printf '.') || return "$?"
  if [ "$ending" = $'\n.' ]; then marker+=$'\n'; fi
  evidence_bytes=$((size - ${#marker}))
  if [ "$evidence_bytes" -gt 0 ]; then boundary=$'\n'; fi
  # awk counts markers; compare the raw suffix before splitting, since some
  # awks truncate a record at NUL. The marker must start at a line boundary.
  if ! LC_ALL=C awk -v marker="PASS a3:$row" '
    /^PASS a3:/ { count++; if ($0 == marker) matched = NR }
    END { exit !(count == 1 && matched == NR) }' "$output" ||
     ! LC_ALL=C tail -c "$((${#marker} + ${#boundary}))" -- "$output" |
       cmp -s - <(builtin printf '%s%s' "$boundary" "$marker"); then
    _release_verify_error "expected exactly one terminal row marker for $row" || :
    return 1
  fi
  if ! deadline=$(command -v gtimeout || command -v timeout) || [[ "$deadline" != /* ]] ||
     ! version=$("$deadline" --version) || [[ "$version" != *'(GNU coreutils)'* ]]; then
    _release_verify_error 'GNU coreutils timeout is required for the terminal row marker' || :
    return 1
  fi
  marker_file="$_release_cli_scratch/row.marker"
  builtin printf '%s' "$marker" > "$marker_file" || return "$?"
  # Keep both inputs open across unlink, but publish nothing until cleanup
  # succeeds without cancellation. The marker file holds the checked line.
  _release_defer_signals
  {
    _release_cleanup_cli || status=$?
    [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"
    [ "$status" -eq 0 ] || return "$status"
    _release_publish_row_output "${#marker}" "$evidence_bytes" "$deadline"
  } < "$output" 3< "$marker_file" || return "$?"
}

_release_verify_buildkit_socket() {
  local socket="$1" parent LC_ALL=C
  # Check ASCII and UTF-8 C1 controls independently of the shell's locale.
  [[ "$socket" == /* && "$socket" != *//* && "$socket" != *[[:cntrl:]?#%]* &&
     "$socket" != *$'\302'[$'\200'-$'\237']* && -S "$socket" && ! -L "$socket" ]] || return 1
  # Compare to the physical parent, not a silently normalized user path.
  parent=$(CDPATH='' cd -P -- "${socket%/*}/" && printf '%s.' "$PWD") || return 1
  parent=${parent%.}
  [[ "$socket" == "${parent%/}/${socket##*/}" ]]
}

# Run in the actual CLI Bash so signal traps own the worker and allocation.
_release_verify_cli() {
  local row="$1" status=0 scratch_parent="${TMPDIR:-/tmp}" prefix candidate socket verified target_record baseline
  local -a row_args=("$row")
  shift
  if ! release_tag_valid "$1"; then
    _release_verify_error 'invalid release tag' || :
    return 1
  fi
  if [ -n "$row" ] && [ "$1" = v0.7.0 ]; then
    _release_verify_error 'v0.7.0 is diagnostic only; use preflight' || :
    return 1
  fi
  if [[ "$row" == floor-smoke || "$row" == upgrade ]]; then
    socket=${ASSAYD_RELEASE_BUILDKIT_SOCKET:-}
    if ! _release_verify_buildkit_socket "$socket"; then
      _release_verify_error "$row requires ASSAYD_RELEASE_BUILDKIT_SOCKET to be an absolute canonical local Unix socket" || :
      return 1
    fi
    row_args+=("$_release_verify_root" "$socket")
  fi
  if [[ -n "$row" && "$scratch_parent" != /* ]]; then
    _release_verify_error 'row launcher TMPDIR must be absolute' || :
    return 1
  fi
  if ! scratch_parent=$(CDPATH='' cd -P -- "$scratch_parent" && printf '%s.' "$PWD"); then
    _release_verify_error 'could not resolve physical row scratch parent' || :
    return 1
  fi
  scratch_parent=${scratch_parent%.}
  prefix="${scratch_parent%/}/assayd-preflight."
  umask 077
  _release_defer_signals
  # A foreground group signal also reaches the command substitution and
  # mktemp. Protect just the allocator until it can hand its path back for
  # cleanup; the launcher still records INT/TERM in its deferred traps.
  if candidate=$(trap '' INT TERM; mktemp -d "${prefix}XXXXXXXX"); then
    # Only successful mktemp establishes custody. Check that its result
    # names a real directory directly under the physical parent.
    if [[ "$candidate" == "$prefix"* && ${candidate#"$prefix"} =~ ^[a-zA-Z0-9]{8}$ &&
          -d "$candidate" && ! -L "$candidate" ]]; then
      _release_cli_scratch=$candidate
    else
      _release_verify_error 'invalid private scratch allocation' || :
      status=1
    fi
  else
    status=$?
  fi
  [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"
  [ "$status" -eq 0 ] || return "$status"

  # Monitor mode puts the one background worker in its own process group.
  # Disable it within the child so nested shell work stays in that group.
  set -m
  (
    set +m
    verified=$_release_cli_scratch
    if [ -n "$row" ]; then
      # Keep the verified handoff beside live row scratch, not above it.
      verified="$_release_cli_scratch/verified"
      # A parent default ACL can override umask.
      if ! mkdir -m 0700 -- "$verified"; then
        _release_verify_error 'could not create private verified row directory' || :
        exit 1
      fi
    fi
    _release_preflight_worker "$verified" "$@"
    if [ "$row" = upgrade ]; then
      # The caller's record file is no longer an input. The supervisor derives
      # the baseline path within the same private tree as this target handoff.
      target_record=$(jq -ce '.record | objects' "$verified/consumer.json") || exit 1
      baseline="$_release_cli_scratch/baseline"
      verify_published_baseline "$1" "$target_record" "$baseline" >/dev/null || exit 1
      if [ ! -f "$baseline/consumer.json" ]; then
        _release_verify_error 'missing verified baseline handoff' || :
        exit 1
      fi
    fi
    if [ -n "$row" ]; then _release_build_row_tools "$_release_cli_scratch"; fi
  ) </dev/null &
  _release_cli_worker=$!
  set +m
  trap '_release_cancel_preflight 130' INT
  trap '_release_cancel_preflight 143' TERM
  [ -z "$_release_cli_pending" ] || _release_cancel_preflight "$_release_cli_pending"
  wait "$_release_cli_worker" || status=$?
  [ "$status" -eq 0 ] || return "$status"
  if [ -n "$row" ]; then
    # Defer signals during the transition so the preflight hard-kill trap
    # never owns the terminal row job, even if a signal arrives at startup.
    _release_defer_signals
    [ -z "$_release_cli_pending" ] || return "$_release_cli_pending"
    _release_exercise_row "${row_args[@]}"
    return "$?"
  fi
  printf 'PASS: OCI artifacts only (%s); tagged recipe data checked, not executed\n' "$1"
  _release_verify_error 'preflight incomplete: no consumer cluster run or running operator identity verification' || :
  return 1
}

if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  set -euo pipefail
  # Reset in script scope: errexit can unwind function locals before EXIT.
  _release_cli_scratch=''
  _release_cli_released_scratch=''
  _release_cli_row_started=false
  _release_cli_pending=''
  _release_cli_worker=''
  trap '_release_exit_cli "$?"' EXIT
  if [[ ${1:-} == preflight && $# -ge 2 && $# -le 3 ]]; then
    shift
    _release_verify_cli '' "$@"
  elif [[ ${1:-} == exercise-row && $# -eq 4 && ( "$2" == below-floor || "$2" == floor-install || "$2" == floor-smoke || "$2" == upgrade ) ]]; then
    shift
    _release_verify_cli "$@"
  else
    printf 'usage: %s preflight TAG [RECORD_FILE]\n       %s exercise-row {below-floor|floor-install|floor-smoke|upgrade} TAG RECORD_FILE (internal; direct or /bin/bash -p)\n' "$0" "$0" >&2
    exit 2
  fi
fi
