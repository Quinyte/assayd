// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	ociChart    = "ghcr.io/quinyte/charts/assayd"
	ociImage    = "ghcr.io/quinyte/assayd-operator"
	ociIndex    = "application/vnd.oci.image.index.v1+json"
	ociManifest = "application/vnd.oci.image.manifest.v1+json"
	ociConfig   = "application/vnd.oci.image.config.v1+json"
	ociCalls    = "chart-tag chart-signature chart-digest token image-tag image-index image-child image-signature image-sbom "
)

func bytesDigest(body string) string { return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body))) }

func changeGzipOS(data []byte) {
	// Change compressed bytes without changing the length, decoded tar or metadata.
	data[9] ^= 1
}

func makeOCIArchive(t *testing.T, dir, metadata, values, fault string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, data string, kind byte) {
		t.Helper()
		hdr := tar.Header{Name: name, Mode: 0o644, Typeflag: kind, Size: int64(len(data))}
		if kind == tar.TypeSymlink {
			hdr.Linkname = "templates/secret.yaml"
		}
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	// Nested chart metadata is deliberately unrelated and cannot supply a pin.
	add("assayd/", "", tar.TypeDir)
	add("assayd/charts/subchart/Chart.yaml", "apiVersion: v2\nname: subchart\nversion: 0.1.0\n", tar.TypeReg)
	add("assayd/charts/subchart/values.yaml", "operator: unrelated\n", tar.TypeReg)
	add("assayd/templates/example.yaml", "not parsed by the artifact check\n", tar.TypeReg)
	add("assayd/Chart.yaml", metadata, tar.TypeReg)
	switch fault {
	case "requirements-override":
		add("assayd/requirements.yaml", "kubeVersion: '>=1.32.0-0'\n", tar.TypeReg)
	case "duplicate-chart-entry":
		add("assayd/Chart.yaml", metadata, tar.TypeReg)
	case "linked-values-entry":
		add("assayd/values.yaml", "", tar.TypeSymlink)
	case "ambiguous-path":
		add("assayd/charts/../Chart.yaml", "name: misleading\n", tar.TypeReg)
	case "oversized-yaml":
		values = strings.Repeat("#", (1<<20)+1)
	case "too-many-members":
		for i := range 4096 {
			add(fmt.Sprintf("assayd/files/member-%04d", i), "", tar.TypeReg)
		}
	}
	if fault != "missing-top-level-values" && fault != "linked-values-entry" {
		add("assayd/values.yaml", values, tar.TypeReg)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	switch fault {
	case "too-much-plain-data":
		zeros := make([]byte, 1<<20)
		for range 64 {
			if _, err := gz.Write(zeros); err != nil {
				t.Fatal(err)
			}
		}
	case "extra-tar-data":
		if _, err := gz.Write([]byte("dangling tar payload")); err != nil {
			t.Fatal(err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	switch fault {
	case "extra-gzip-member":
		if err := gzip.NewWriter(&buf).Close(); err != nil {
			t.Fatal(err)
		}
	case "too-much-compressed-data":
		buf.Write(make([]byte, 16<<20))
	}
	writeReleaseFixture(t, dir, "built.tgz", buf.String())
}

func ociFixture(t *testing.T, dir, fault string) (string, string) {
	t.Helper()
	tag, signer := modernTag, recordCommit
	if fault == "second-identity" {
		tag, signer = "v0.8.0", otherCommit
	}
	return ociFixtureFor(t, dir, fault, tag, signer)
}

func ociFixtureFor(t *testing.T, dir, fault, tag, signer string) (string, string) {
	t.Helper()
	configSize := ",\"size\":512"
	switch fault {
	case "config-size-missing":
		configSize = ""
	case "config-size-invalid":
		configSize = ",\"size\":9223372036854775808"
	case "config-size-zero":
		configSize = ",\"size\":0"
	case "config-size-fraction":
		configSize = ",\"size\":1.00000000000000001"
	case "config-size-duplicated":
		configSize = ",\"size\":0,\"size\":512"
	case "config-size-wrong-case":
		configSize = ",\"SIZE\":512"
	case "config-size-case-alias":
		configSize += ",\"SIZE\":0"
	}
	child := fmt.Sprintf("{\"schemaVersion\":2,\"mediaType\":%q,\"config\":{\"mediaType\":%q,\"digest\":%q%s}}\n", ociManifest, ociConfig, imageDigest, configSize)
	if fault == "bad-config" {
		child = strings.Replace(child, imageDigest, "sha256:invalid", 1)
	}
	childHash := bytesDigest(child)
	childSize := fmt.Sprintf(",\"size\":%d", len(child))
	switch fault {
	case "child-size-missing":
		childSize = ""
	case "child-size-invalid":
		childSize = ",\"size\":\"512\""
	case "child-size-negative":
		childSize = ",\"size\":-1"
	case "child-size-fraction":
		childSize = fmt.Sprintf(",\"size\":%d.00000000000000001", len(child))
	case "child-size-mismatch":
		childSize = fmt.Sprintf(",\"size\":%d", len(child)+1)
	case "child-size-case-alias":
		childSize += ",\"SIZE\":0"
	}
	descriptor := fmt.Sprintf(`{"mediaType":%q,"digest":%q%s,"platform":{"os":"linux","architecture":"amd64"},"annotations":{"SIZE":"unrelated"}}`, ociManifest, childHash, childSize)
	descriptors := descriptor + "," + strings.Replace(descriptor, "amd64", "arm64", 1)
	switch fault {
	case "duplicate-amd64":
		descriptors += "," + descriptor
	case "no-amd64":
		descriptors = strings.ReplaceAll(descriptors, "amd64", "arm64")
	case "bad-child-ref":
		descriptors = strings.Replace(descriptors, childHash, "../sentinel", 1)
	case "platform-case-alias":
		descriptors = strings.Replace(descriptors, `"architecture":"amd64"`, `"architecture":"amd64","Architecture":"arm64"`, 1)
	}
	index := fmt.Sprintf("{\"schemaVersion\":2,\"mediaType\":%q,\"manifests\":[%s]}\n", ociIndex, descriptors)
	switch fault {
	case "wrong-index-type":
		index = strings.Replace(index, ociIndex, ociManifest, 1)
	case "index-case-alias":
		index = strings.Replace(index, `"schemaVersion":2`, `"schemaVersion":2,"SchemaVersion":1`, 1)
	}
	indexHash := bytesDigest(index)
	expectedImage := indexHash
	if fault == "wrong-record-image" {
		expectedImage = imageDigest
	}
	version := strings.TrimPrefix(tag, "v")
	metadata := fmt.Sprintf("apiVersion: v2\nname: assayd\nversion: %s\nappVersion: %s\nkubeVersion: '>=1.33.0-0'\n", version, version)
	switch fault {
	case "name":
		metadata = strings.Replace(metadata, "name: assayd", "name: other", 1)
	case "version":
		metadata = strings.Replace(metadata, "version: 0.8.0-rc.1", "version: 0.8.0", 1)
	case "app-version":
		metadata = strings.Replace(metadata, "appVersion: 0.8.0-rc.1", "appVersion: 0.8.0", 1)
	case "floor":
		metadata = strings.Replace(metadata, "1.33", "1.32", 1)
	}
	values := "operator:\n  image:\n    repository: " + ociImage + "\n    digest: " + expectedImage + "\n"
	switch fault {
	case "values-repo":
		values = strings.Replace(values, ociImage, ociImage+"-other", 1)
	case "values-digest":
		values = strings.Replace(values, expectedImage, imageDigest, 1)
	case "duplicate-yaml":
		values += "    digest: " + imageDigest + "\n"
	case "non-string-digest":
		values = strings.Replace(values, "digest: ", "digest: !custom ", 1)
	case "case-sensitive-values":
		values += "    Digest: sha256:unrelated\n  Image: unrelated\nOperator: unrelated\n"
	}
	rawMetadata := metadata
	switch fault {
	case "multi-yaml":
		rawMetadata += "---\nname: other\n"
	case "duplicate-chart-yaml":
		rawMetadata = "name: hidden\n" + rawMetadata
	case "floor-case-alias":
		rawMetadata += "kubeversion: '>=1.32.0-0'\n"
	case "app-version-case-alias":
		rawMetadata += "appversion: 0.6.0\n"
	case "name-case-alias":
		rawMetadata += "Name: other\n"
	case "version-case-alias":
		rawMetadata += "Version: 0.6.0\n"
	}
	makeOCIArchive(t, dir, rawMetadata, values, fault)
	if fault == "different-archive" {
		alternate := []byte(readReleaseFixture(t, dir, "built.tgz"))
		changeGzipOS(alternate)
		writeReleaseFixture(t, dir, "different.tgz", string(alternate))
	}
	for k, v := range map[string]string{
		"oci.calls": "", "oci.deadlines": "", "oci.cosign": "", "oci.fault": fault, "oci.image": expectedImage, "oci.index-hash": indexHash, "oci.child-hash": childHash,
		"chart-meta": metadata, "chart-values": values, "index.json": index, "child.json": child,
	} {
		writeReleaseFixture(t, dir, k, v)
	}
	deadline, err := exec.LookPath("gtimeout")
	if err != nil {
		deadline, err = exec.LookPath("timeout")
		if err != nil {
			t.Fatal("GNU timeout is required")
		}
	}
	writeReleaseFixture(t, dir, "gtimeout", `#!/bin/sh
set -eu
case "$1" in
--version) ;;
--verbose)
  [ "$2 $3" = '--signal=KILL 15s' ] || exit 6 ;;
--signal=KILL)
  case "$2 $3" in
    '15s git') ;;
    '90s '*) printf '%s\n' "${3##*/}" >> "$(/usr/bin/dirname "$0")/oci.deadlines" ;;
    *) exit 6 ;;
  esac ;;
*) exit 6 ;;
esac
exec "`+deadline+`" "$@"
`)
	isolated := `#!/bin/sh
set -eu
fixture=$(/usr/bin/dirname "$0")
[ -d "$PATH" ] && [ "$(/bin/ls -A "$PATH")" = '' ] &&
[ -d "$HOME" ] && [ "$HOME" != "$fixture" ] && [ "$DOCKER_CONFIG" = "$HOME/docker" ] &&
[ "$HELM_REGISTRY_CONFIG" = "$HOME/helm-registry.json" ] && [ "$XDG_CONFIG_HOME" = "$HOME/config" ] &&
[ "$XDG_CACHE_HOME" = "$HOME/cache" ] && [ "$XDG_DATA_HOME" = "$HOME/data" ] &&
[ "$KUBECONFIG" = "$HOME/kubeconfig" ] && [ "$LC_ALL" = C ] || exit 6
keys=$(/usr/bin/env | /usr/bin/cut -d= -f1 | /usr/bin/grep -Ev '^(PWD|SHLVL|_)$' | /usr/bin/sort | /usr/bin/tr '\n' ' ')
[ "$keys" = 'DOCKER_CONFIG HELM_REGISTRY_CONFIG HOME KUBECONFIG LC_ALL PATH XDG_CACHE_HOME XDG_CONFIG_HOME XDG_DATA_HOME ' ] || exit 6
fault=$(/bin/cat "$fixture/oci.fault")
`
	writeReleaseFixture(t, dir, "helm", isolated+`
case "$*" in
'pull oci://`+ociChart+` --version `+version+`') op=chart-tag; name='chosen name.tgz' ;;
'pull oci://`+ociChart+`@`+chartDigest+`') op=chart-digest; name='other name.tgz' ;;
'show chart '*/other\ name.tgz) op=chart-show ;;
'show values '*/other\ name.tgz) op=values-show ;;
*) echo 'unexpected Helm arguments' >&2; exit 6 ;;
esac
printf '%s ' "$op" >> "$fixture/oci.calls"
case "$op" in
chart-show|values-show)
  [ "$#" -eq 3 ] || exit 6
  if [ "$op" = chart-show ]; then /bin/cat "$fixture/chart-meta"; else /bin/cat "$fixture/chart-values"; fi
  exit ;;
esac
[ "$(/bin/ls -A)" = '' ] || { echo 'chart pull cwd not empty' >&2; exit 6; }
case "$fault:$op" in
missing-archive:chart-tag) ;;
symlink-archive:chart-tag) /bin/ln -s "$fixture/chart-meta" "$name" ;;
held-pull:chart-tag)
  printf '%s\n' "$$" > "$fixture/helm.pid"
  : > "$fixture/helm-entered"
  while [ ! -e "$fixture/helm-resume" ] && [ ! -e "$fixture/helm-abort" ]; do /bin/sleep 0.02; done
  if [ -e "$fixture/helm-abort" ]; then
    # Give the forced-cleanup test time to detect missing descendant drainage.
    if [ -e "$fixture/helm-delay-abort" ]; then /bin/sleep 0.25; fi
    : > "$fixture/helm-aborted"
    exit 42
  fi
  /bin/cp "$fixture/built.tgz" "$name" || :
  : > "$fixture/helm-returning" ;;
extra-archive:chart-digest) printf data > .another.tgz; /bin/cp "$fixture/built.tgz" "$name" ;;
different-archive:chart-digest) /bin/cp "$fixture/different.tgz" "$name" ;;
*) /bin/cp "$fixture/built.tgz" "$name" ;;
esac
# Helm 3.19.4 can publish this mode even under the verifier's umask 077.
if [ "$op" = chart-digest ]; then /bin/chmod 0644 "$name"; fi
case "$fault:$op" in
digest-pull-mismatch:chart-digest) printf '%s\n' 'Digest: `+imageDigest+`' ;;
no-digest:chart-tag) printf '%s\n' 'Not a Digest: `+chartDigest+`' ;;
duplicate-digest:chart-tag) printf '%s\n' 'Digest: `+chartDigest+`' 'Digest: `+chartDigest+`' ;;
malformed-digest:chart-tag) printf '%s\n' 'Digest: sha256:invalid' ;;
*) printf '%s\n' 'Digest: `+chartDigest+`' >&2 ;;
esac
case "$fault:$op" in
failed-pull:chart-tag)
  printf '%s\n' 'context deadline exceeded (stdout only)'
  printf '\033[31m403 Forbidden token=secret-passphrase\n' >&2
  exit 42 ;;
timeout-stderr:chart-tag)
  printf '%s\n' 'i/o timeout' >&2
  exit 1 ;;
tls-stderr:chart-tag)
  printf '%s\n' 'x509: certificate signed by unknown authority' >&2
  exit 1 ;;
killed-pull:chart-tag) exit 137 ;;
oversized-stderr:chart-tag)
  printf '%4096s\n%4096s\n' '' '' >&2
  printf '%s\n' '403 Forbidden token=secret-passphrase' >&2
  exit 41 ;;
esac
`)
	writeReleaseFixture(t, dir, "cosign", isolated+`
op=$1; shift
predicate=untyped
if [ "$op" = verify-attestation ]; then
  [ "$1" = --type ] || exit 6
  predicate=$2
  shift 2
fi
[ "$#" -eq 8 ] && [ "$1" = '--check-claims=true' ] && [ "$2" = --certificate-identity ] &&
[ "$4 $5 $6" = '--certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha' ] || exit 6
case "$op $predicate $8" in
'verify untyped `+ociChart+`@`+chartDigest+`'|'verify-attestation https://sigstore.dev/cosign/sign/v1 `+ociChart+`@`+chartDigest+`') role=chart-signature ;;
"verify untyped `+ociImage+`@$(/bin/cat "$fixture/oci.image")"|"verify-attestation https://sigstore.dev/cosign/sign/v1 `+ociImage+`@$(/bin/cat "$fixture/oci.image")") role=image-signature ;;
"verify-attestation spdxjson `+ociImage+`@$(/bin/cat "$fixture/oci.image")") role=image-sbom ;;
*) exit 6 ;;
esac
printf '%s ' "$role" >> "$fixture/oci.calls"
printf '%s %s\n' "$role" "$predicate" >> "$fixture/oci.cosign"
[ "$3" = https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/`+tag+` ] || { echo 'certificate identity mismatch' >&2; exit 7; }
[ "$7" = '`+signer+`' ] || { echo 'certificate workflow SHA mismatch' >&2; exit 7; }
# Untyped verify in cosign v3 accepts the available SPDX bundle. Only the
# typed signing predicate can prove that this particular bundle is missing.
if [ "$fault" = "$role-spdx-only" ] && [ "$predicate" != untyped ]; then
  echo 'no signing predicate (SPDX bundle exists)' >&2
  exit 7
fi
if [ "$role" = image-sbom ]; then
  archive="$HOME/../by-digest/other name.tgz"
  case "$fault" in
    normalization-missing) /bin/rm -- "$archive" ;;
    normalization-directory)
      /bin/rm -- "$archive"
      /bin/mkdir -- "$archive" ;;
    normalization-symlink)
      /bin/rm -- "$archive"
      /bin/ln -s "$fixture/normalize-target/other name.tgz" "$archive" ;;
    normalization-parent-symlink)
      /bin/mv -- "$HOME/../by-digest" "$HOME/../original-by-digest"
      /bin/ln -s "$fixture/normalize-target" "$HOME/../by-digest" ;;
    normalization-replacement)
      /bin/rm -- "$archive"
      /bin/cp -- "$fixture/normalize-target/other name.tgz" "$archive"
      /bin/chmod 0644 "$archive" ;;
    normalization-hardlink)
      /bin/rm -- "$archive"
      /bin/ln -- "$fixture/normalize-target/other name.tgz" "$archive" ;;
  esac
fi
[ "$fault" != "$role" ]
`)
	// Preserve the existing public GitHub REST fixture when testing preflight.
	p := filepath.Join(dir, "curl")
	if _, err := os.Stat(p); err == nil {
		if err := os.Rename(p, p+"-github"); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseFixture(t, dir, "curl", `#!/bin/sh
set -eu
fixture=$(dirname "$0")
case "$*" in *' https://api.github.com/'*) exec "$fixture/curl-github" "$@" ;; esac
keys=$(env | cut -d= -f1 | grep -Ev '^(PWD|SHLVL|_)$' | sort | tr '\n' ' ')
[ "$keys" = 'LC_ALL PATH ' ] && [ "$LC_ALL" = C ] || exit 6
[ "$1 $2 $3 $4 $5 $6 $7 $8 $9 ${10} ${11}" = '-qfsS --connect-timeout 10 --max-time 30 --max-filesize 1048576 --proto =https --write-out %{http_code}' ] &&
  [ "${12}" = --output ] || exit 6
out=${13}; shift 13
fault=$(cat "$fixture/oci.fault")
case "$*" in
'https://ghcr.io/token?service=ghcr.io&scope=repository:quinyte/assayd-operator:pull')
  op=token
  case "$fault" in bad-token) printf '%s\n' '{"token":"injected\nHeader"}' > "$out" ;; *) printf '%s\n' '{"token":"fixture-token"}' > "$out" ;; esac ;;
*)
  [ "$#" -eq 5 ] && [ "$1 $3 $4" = '--header --header @-' ] || exit 6
  IFS= read -r auth
  [ "$auth" = 'Authorization: Bearer fixture-token' ] || exit 6
  case "$2 $5" in
  'Accept: `+ociIndex+` https://ghcr.io/v2/quinyte/assayd-operator/manifests/`+version+`') op=image-tag; file=index ;;
  "Accept: `+ociIndex+` https://ghcr.io/v2/quinyte/assayd-operator/manifests/$(cat "$fixture/oci.index-hash")") op=image-index; file=index ;;
  "Accept: `+ociManifest+` https://ghcr.io/v2/quinyte/assayd-operator/manifests/$(cat "$fixture/oci.child-hash")") op=image-child; file=child ;;
  *) echo 'unexpected GHCR arguments' >&2; exit 6 ;;
  esac
  cat "$fixture/$file.json" > "$out"
  if [ "$fault" = "alter-$op" ]; then printf '\n' >> "$out"; fi ;;
esac
printf '%s ' "$op" >> "$fixture/oci.calls"
if [ "$fault:$op" = redirect:image-tag ]; then printf 302; else printf 200; fi
`)
	return expectedImage, childHash
}

func TestOCIChecks(t *testing.T) {
	for _, tc := range []struct{ name, diagnostic, last string }{
		{"success", "", "image-sbom"},
		{"second-identity", "", "image-sbom"},
		{"case-sensitive-values", "", "image-sbom"},
		{"wrong-record-chart", "chart-digest-mismatch: tag pull", "chart-tag"},
		{"no-digest", "expected exactly one valid Digest line", "chart-tag"},
		{"duplicate-digest", "expected exactly one valid Digest line", "chart-tag"},
		{"malformed-digest", "expected exactly one valid Digest line", "chart-tag"},
		{"failed-pull", "Helm pull failed: tag pull (exit 42; registry denied access)", "chart-tag"},
		{"oversized-stderr", "Helm pull failed: tag pull (exit 41; no recognized stderr diagnostic)", "chart-tag"},
		{"timeout-stderr", "Helm pull failed: tag pull (exit 1; network timeout)", "chart-tag"},
		{"tls-stderr", "Helm pull failed: tag pull (exit 1; TLS certificate rejection)", "chart-tag"},
		{"killed-pull", "Helm pull failed: tag pull (exit 137; no recognized stderr diagnostic)", "chart-tag"},
		{"missing-archive", "expected exactly one regular chart archive", "chart-tag"},
		{"symlink-archive", "expected exactly one regular chart archive", "chart-tag"},
		{"extra-archive", "expected exactly one regular chart archive", "chart-digest"},
		{"digest-pull-mismatch", "chart-digest-mismatch: digest pull", "chart-digest"},
		{"different-archive", "chart-archive-mismatch", "chart-digest"},
		{"wrong-commit", "certificate workflow SHA mismatch", "chart-signature"},
		{"chart-signature", "signature: chart", "chart-signature"},
		{"chart-signature-spdx-only", "no signing predicate (SPDX bundle exists)", "chart-signature"},
		{"image-signature-spdx-only", "no signing predicate (SPDX bundle exists)", "image-signature"},
		{"name", "chart-metadata-mismatch: name", "chart-digest"},
		{"version", "chart-metadata-mismatch: version", "chart-digest"},
		{"app-version", "chart-metadata-mismatch: appVersion", "chart-digest"},
		{"floor", "chart-metadata-mismatch: kubeVersion", "chart-digest"},
		{"multi-yaml", "expected one YAML document", "chart-digest"},
		{"duplicate-chart-yaml", "already defined", "chart-digest"},
		{"floor-case-alias", `noncanonical Chart.yaml field "kubeversion"`, "chart-digest"},
		{"app-version-case-alias", `noncanonical Chart.yaml field "appversion"`, "chart-digest"},
		{"name-case-alias", `noncanonical Chart.yaml field "Name"`, "chart-digest"},
		{"version-case-alias", `noncanonical Chart.yaml field "Version"`, "chart-digest"},
		{"requirements-override", "chart archive contains Helm metadata sidecar assayd/requirements.yaml", "chart-digest"},
		{"duplicate-chart-entry", "duplicate chart archive entry", "chart-digest"},
		{"linked-values-entry", "chart archive entry is not a regular file", "chart-digest"},
		{"ambiguous-path", "noncanonical chart archive path", "chart-digest"},
		{"missing-top-level-values", "missing assayd/values.yaml", "chart-digest"},
		{"oversized-yaml", "chart YAML entry exceeds", "chart-digest"},
		{"too-many-members", "chart archive exceeds 4096 entries", "chart-digest"},
		{"too-much-plain-data", "chart archive exceeds 67108864 uncompressed bytes", "chart-digest"},
		{"too-much-compressed-data", "at most 16777216 compressed bytes", "chart-digest"},
		{"extra-tar-data", "unexpected data after chart tar entries", "chart-digest"},
		{"extra-gzip-member", "unexpected data after chart gzip stream", "chart-digest"},
		{"values-repo", "chart-image-pin-mismatch: operator.image.repository", "chart-digest"},
		{"values-digest", "chart-image-pin-mismatch: operator.image.digest", "chart-digest"},
		{"duplicate-yaml", "already defined", "chart-digest"},
		{"non-string-digest", "chart-image-pin-mismatch: operator.image.digest", "chart-digest"},
		{"wrong-record-image", "image-digest-mismatch: tag manifest", "image-tag"},
		{"bad-token", "invalid anonymous GHCR pull token", "token"},
		{"redirect", "image-lookup: GHCR manifest", "image-tag"},
		{"alter-image-index", "image-digest-mismatch: index manifest", "image-index"},
		{"alter-image-child", "image-digest-mismatch: linux/amd64 manifest", "image-child"},
		{"wrong-index-type", "expected one valid linux/amd64 descriptor", "image-index"},
		{"duplicate-amd64", "expected one valid linux/amd64 descriptor", "image-index"},
		{"no-amd64", "expected one valid linux/amd64 descriptor", "image-index"},
		{"bad-child-ref", "expected one valid linux/amd64 descriptor", "image-index"},
		{"child-size-missing", "invalid linux/amd64 descriptor size", "image-index"},
		{"child-size-invalid", "invalid linux/amd64 descriptor size", "image-index"},
		{"child-size-negative", "invalid linux/amd64 descriptor size", "image-index"},
		{"child-size-fraction", "invalid linux/amd64 descriptor size", "image-index"},
		{"child-size-mismatch", "image-size-mismatch: linux/amd64 manifest", "image-child"},
		{"config-size-missing", "invalid linux/amd64 config descriptor size", "image-child"},
		{"config-size-invalid", "invalid linux/amd64 config descriptor size", "image-child"},
		{"config-size-zero", "invalid linux/amd64 config descriptor size", "image-child"},
		{"config-size-fraction", "invalid linux/amd64 config descriptor size", "image-child"},
		{"config-size-duplicated", `duplicate object member name "size"`, "image-child"},
		{"config-size-wrong-case", `noncanonical OCI field "SIZE"`, "image-child"},
		{"config-size-case-alias", `noncanonical OCI field "SIZE"`, "image-child"},
		{"child-size-case-alias", `noncanonical OCI field "SIZE"`, "image-index"},
		{"platform-case-alias", `noncanonical OCI field "Architecture"`, "image-index"},
		{"index-case-alias", `noncanonical OCI field "SchemaVersion"`, "image-index"},
		{"bad-config", "invalid linux/amd64 config descriptor", "image-child"},
		{"image-signature", "signature: image", "image-signature"},
		{"image-sbom", "signature: image SPDX SBOM", "image-sbom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			image, child := ociFixture(t, dir, tc.name)
			chart, commit, tag := chartDigest, recordCommit, modernTag
			switch tc.name {
			case "wrong-record-chart":
				chart = imageDigest
			case "wrong-commit":
				commit = otherCommit
			case "second-identity":
				tag, commit = "v0.8.0", otherCommit
			}
			got, err := runVerifier(t, dir, `source "$VERIFIER"; verify_oci "$TAG" "$COMMIT" "$CHART" "$IMAGE" "$PWD/oci" > oci-result.json`,
				append(hostileGitEnv, "TAG="+tag, "COMMIT="+commit, "CHART="+chart, "IMAGE="+image,
					"DOCKER_CONFIG=/sentinel", "HELM_REGISTRY_CONFIG=/sentinel", "REGISTRY_AUTH_FILE=/sentinel", "SIGSTORE_ROOT_FILE=/sentinel")...)
			result := readReleaseFixture(t, dir, "oci-result.json")
			if tc.diagnostic == "" {
				var artifact struct {
					Archive string `json:"verified_chart"`
					AMD64   string `json:"image_linux_amd64_digest"`
				}
				if decodeErr := json.Unmarshal([]byte(result), &artifact); decodeErr != nil {
					t.Fatalf("invalid verified OCI artifact JSON: %v (%q)\n%s", decodeErr, result, got)
				}
				realDir, dirErr := filepath.EvalSymlinks(dir)
				if dirErr != nil {
					t.Fatal(dirErr)
				}
				if err != nil || artifact.Archive != filepath.Join(realDir, "oci", "by-digest", "other name.tgz") || artifact.AMD64 != child ||
					!strings.Contains(got, "index="+image+" linux/amd64="+child+" config="+imageDigest) {
					t.Errorf("verified archive or descriptors missing: %v\n%s\n%s", err, result, got)
				}
				if got := readReleaseFixture(t, dir, "oci.cosign"); got != "chart-signature https://sigstore.dev/cosign/sign/v1\nimage-signature https://sigstore.dev/cosign/sign/v1\nimage-sbom spdxjson\n" {
					t.Errorf("wrong predicate order or type: %q", got)
				}
				if timers := readReleaseFixture(t, dir, "oci.deadlines"); timers != "helm\ncosign\nhelm\ncosign\ncosign\n" {
					t.Errorf("not every Helm and cosign operation had the hard deadline: %q", timers)
				}
			} else if err == nil || !strings.Contains(got, tc.diagnostic) || result != "" {
				t.Errorf("wanted refusal naming %q and no verified artifact output, got %v\n%s\n%s", tc.diagnostic, err, result, got)
			}
			if strings.ContainsAny(got, "\x1b\x00") || strings.Contains(got, "secret-passphrase") || strings.Contains(got, "stdout only") {
				t.Errorf("the verifier emitted raw Helm output: %q", got)
			}
			before, _, _ := strings.Cut(ociCalls, tc.last+" ")
			if calls := readReleaseFixture(t, dir, "oci.calls"); calls != before+tc.last+" " {
				t.Errorf("OCI operations reached the wrong boundary: %q (want stop after %s)", calls, tc.last)
			}
		})
	}
}

func TestOCIRefusesUntypedInputs(t *testing.T) {
	for _, tc := range []struct{ name, tag, commit, chart, image string }{
		{"tag", "../sentinel", recordCommit, chartDigest, imageDigest},
		{"commit", modernTag, "HEAD", chartDigest, imageDigest},
		{"chart", modernTag, recordCommit, "sha256:bad", imageDigest},
		{"image", modernTag, recordCommit, chartDigest, "../sentinel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ociFixture(t, dir, "success")
			got, err := runVerifier(t, dir, `source "$VERIFIER"; verify_oci "$TAG" "$COMMIT" "$CHART" "$IMAGE" "$PWD/oci"`,
				"TAG="+tc.tag, "COMMIT="+tc.commit, "CHART="+tc.chart, "IMAGE="+tc.image)
			if err == nil || !strings.Contains(got, "invalid OCI input") || readReleaseFixture(t, dir, "oci.calls") != "" {
				t.Errorf("invalid %s was not refused before OCI commands: %v\n%s", tc.name, err, got)
			}
		})
	}
}

func TestOCIPreflightDoesNotExecuteTaggedDataOrVerifyRelease(t *testing.T) {
	modern := completeInstallRecipes(t)
	for _, tc := range []struct{ name, doc, fault, diagnostic, calls string }{
		{"OCI pass is not a complete preflight", modern + "\n## Unrelated example\n\n" + bashFence("printf 'tagged shell executed\\n' >&2"), "success", "preflight incomplete", ociCalls},
		{"additional command in pin is refused", strings.Replace(modern, pinPull, pinPull+"\nprintf 'tagged shell executed\\n' >&2", 1), "success", "expected one literal assayd Helm pull", ""},
		{"wrong chart digest in the record", modern, "wrong-record-chart", "chart-digest-mismatch: tag pull", "chart-tag "},
		{"wrong image digest in the record", modern, "wrong-record-image", "image-digest-mismatch: tag manifest", "chart-tag chart-signature chart-digest token image-tag "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", tc.doc)
			image, _ := ociFixture(t, dir, tc.fault)
			record := strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1)
			if tc.fault == "wrong-record-chart" {
				record = strings.Replace(record, chartDigest, imageDigest, 1)
			}
			writeReleaseFixture(t, dir, "input.json", record)
			got, err := runVerifier(t, dir, `bash "$VERIFIER" preflight "$TAG" input.json`, "TAG="+modernTag)
			if err == nil || !strings.Contains(got, tc.diagnostic) || strings.Contains(got, "PASS: OCI artifacts only") != (tc.calls == ociCalls) || strings.Contains(got, "tagged shell executed") {
				t.Errorf("wanted only scoped OCI evidence with refusal naming %q, got %v\n%s", tc.diagnostic, err, got)
			}
			if calls := readReleaseFixture(t, dir, "oci.calls"); calls != tc.calls {
				t.Errorf("OCI operations: got %q want %q", calls, tc.calls)
			}
		})
	}
}

func TestOCILauncherHelmReadiness(t *testing.T) {
	t.Run("launcher exits early", func(t *testing.T) {
		dir := t.TempDir()
		cmd := recordScriptCommand(dir, `printf 'chart-tag ' > oci.calls; echo 'fixture exec failed' >&2; exit 37`)
		launcher := startOCILauncher(t, dir, cmd)
		err := launcher.waitForHelm(dir, 5*time.Second)
		for _, want := range []string{"exited before helm-entered: exit status 37", `launcher.log: "fixture exec failed\n"`, `oci.calls: "chart-tag "`} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("readiness error = %v; want %q", err, want)
			}
		}
	})

	for _, tc := range []struct {
		name, trap string
		exit       int
		signal     syscall.Signal
	}{
		{"launcher handles TERM", `trap '/bin/sleep 0.1; [ ! -e helm-abort ] || exit 22; exit 23' TERM`, 23, -1},
		{"launcher ignores TERM", `trap '' TERM`, -1, syscall.SIGKILL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var launcher *ociLauncher
			t.Run("setup timeout", func(t *testing.T) {
				dir := t.TempDir()
				cmd := recordScriptCommand(dir, tc.trap+`
: > launcher-entered
while :; do /bin/sleep 0.02; done`)
				writeReleaseFixture(t, dir, "oci.calls", "")
				writeReleaseFixture(t, dir, "oci.deadlines", "")
				writeReleaseFixture(t, dir, "git.calls", "init ")
				launcher = startOCILauncher(t, dir, cmd)
				waitOCIFile(t, dir, "launcher-entered")
				err := launcher.waitForHelm(dir, 0)
				for _, want := range []string{
					"timed out waiting for helm-entered", `launcher.log: ""`, `oci.calls: ""`, `oci.deadlines: ""`, `git.calls: "init "`,
				} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("readiness error = %v; want %q", err, want)
					}
				}
			})
			if launcher == nil {
				t.Fatal("fixture launcher did not start")
			}
			select {
			case <-launcher.done:
				if exit, ok := launcher.err.(*exec.ExitError); !ok || exit.ExitCode() != tc.exit ||
					exit.Sys().(syscall.WaitStatus).Signal() != tc.signal {
					t.Errorf("setup cleanup reaped launcher with %v, want exit %d / signal %d", launcher.err, tc.exit, tc.signal)
				}
			default:
				_ = launcher.cmd.Process.Kill()
				<-launcher.done
				t.Error("setup cleanup returned without reaping the launcher")
			}
		})
	}
}

func TestOCIPreflightForcedCleanup(t *testing.T) {
	fixture := newOCICancellationFixture(t)
	dir := fixture.dir
	writeReleaseFixture(t, dir, "helm-delay-abort", "")
	var worker, deadline int
	if !t.Run("stop launcher while Helm is held", func(t *testing.T) {
		launcher := fixture.start(t)
		cmd := launcher.cmd
		helm, err := strconv.Atoi(strings.TrimSpace(readReleaseFixture(t, dir, "helm.pid")))
		if err != nil {
			t.Fatal(err)
		}
		for _, proc := range ociProcesses(t) {
			if proc.parent == cmd.Process.Pid && proc.group == proc.pid {
				worker = proc.pid
			}
			if proc.pid == helm && proc.group == proc.parent {
				deadline = proc.group
			}
		}
		if worker == 0 || deadline == 0 || worker == deadline {
			t.Fatalf("expected separate worker and Helm timeout groups, got %d and %d", worker, deadline)
		}
		if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		until := time.Now().Add(3 * time.Second)
		for time.Now().Before(until) {
			for _, proc := range ociProcesses(t) {
				if proc.pid == cmd.Process.Pid && strings.HasPrefix(proc.state, "T") {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("did not observe the stopped launcher")
	}) {
		return
	}
	if fixture.launcher == nil {
		t.Fatal("fixture launcher did not start")
	}
	select {
	case <-fixture.launcher.done:
		exit, ok := fixture.launcher.err.(*exec.ExitError)
		if !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Errorf("teardown did not force the stopped launcher: %v", fixture.launcher.err)
		}
	default:
		t.Error("teardown did not reap the stopped launcher")
	}
	if _, err := os.Stat(filepath.Join(dir, "helm-aborted")); err != nil {
		t.Errorf("held Helm did not finish its abort before cleanup returned: %v", err)
	}
	var left []ociProcess
	for _, proc := range ociProcesses(t) {
		if (proc.group == worker || proc.group == deadline) && !strings.HasPrefix(proc.state, "Z") {
			left = append(left, proc)
		}
	}
	if len(left) != 0 {
		t.Errorf("cleanup returned with live fixture processes: %+v", left)
	}
	if got := readReleaseFixture(t, dir, "oci.calls"); got != "chart-tag " {
		t.Errorf("forced cleanup allowed follow-on OCI requests: %q", got)
	}
}

func TestOCIPreflightCancellation(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			fixture := newOCICancellationFixture(t)
			dir, scratch := fixture.dir, fixture.scratch
			launcher := fixture.start(t)
			cmd := launcher.cmd
			worker := 0
			for _, proc := range ociProcesses(t) {
				if proc.parent == cmd.Process.Pid && proc.group == proc.pid {
					worker = proc.pid
				}
			}
			if worker == 0 {
				t.Error("held preflight has no owned worker group")
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-launcher.done:
				if exit, ok := launcher.err.(*exec.ExitError); !ok || exit.ExitCode() != 128+int(sig) {
					t.Errorf("launcher did not preserve %s exit: %v", sig, launcher.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("launcher did not cancel while Helm was held")
			}
			// The launcher must have reaped the worker before reporting exit.
			// A separate, already-armed GNU timeout group may still be running
			// Helm: release it and give it a chance to return normally.
			for _, proc := range ociProcesses(t) {
				if worker != 0 && (proc.pid == worker || proc.group == worker && !strings.HasPrefix(proc.state, "Z")) {
					t.Errorf("cancelled launcher left worker %d (pid %d, state %s)", worker, proc.pid, proc.state)
				}
			}
			writeReleaseFixture(t, dir, "helm-resume", "")
			waitOCIFile(t, dir, "helm-returning")
			if got := readReleaseFixture(t, dir, "oci.calls"); got != "chart-tag " {
				t.Errorf("cancelled launcher started follow-on OCI requests: %q", got)
			}
			if got := readReleaseFixture(t, dir, "launcher.log"); strings.Contains(got, "PASS:") || strings.Contains(got, "preflight incomplete") {
				t.Errorf("cancelled launcher published a result: %s", got)
			}
			if got, err := os.ReadDir(scratch); err != nil || len(got) != 0 {
				t.Errorf("cancelled launcher left scratch: %v, %v", got, err)
			}
		})
	}
}

type ociCancellationFixture struct {
	dir, scratch string
	launcher     *ociLauncher
}

func newOCICancellationFixture(t *testing.T) *ociCancellationFixture {
	t.Helper()
	// Unlike t.TempDir, retain the live fixture and scratch on unproven teardown.
	root, err := os.MkdirTemp("", "assayd-oci-cancellation-")
	if err != nil {
		t.Fatal(err)
	}
	f := &ociCancellationFixture{dir: filepath.Join(root, "fixture"), scratch: filepath.Join(root, "scratch")}
	t.Cleanup(func() {
		if f.launcher != nil && !f.launcher.drained {
			t.Errorf("retaining fixture and scratch at %s: launcher or descendants not proven stopped", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	seed := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", completeInstallRecipes(t))
	if err := os.CopyFS(f.dir, os.DirFS(seed)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	image, _ := ociFixture(t, f.dir, "held-pull")
	writeReleaseFixture(t, f.dir, "input.json", strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1))
	return f
}

func (f *ociCancellationFixture) start(t *testing.T) *ociLauncher {
	t.Helper()
	path, err := filepath.Abs("../../hack/release-verify.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := recordScriptCommand(f.dir, `exec bash "$VERIFIER" preflight `+modernTag+` input.json`,
		append(releaseNotesCacheEnv(t), "VERIFIER="+path, "TMPDIR="+f.scratch)...)
	f.launcher = startOCILauncher(t, f.dir, cmd)
	// Tagged reads and the offline Go build precede the held pull. This
	// setup watchdog is separate from the cancellation bound.
	if err := f.launcher.waitForHelm(f.dir, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	return f.launcher
}

type ociLauncher struct {
	cmd     *exec.Cmd
	done    chan struct{}
	err     error
	drained bool
}

func startOCILauncher(t *testing.T, dir string, cmd *exec.Cmd) *ociLauncher {
	t.Helper()
	out, err := os.Create(filepath.Join(dir, "launcher.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	cmd.Stdout, cmd.Stderr = out, out
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = write.Close() }()
	// The shell worker and GNU timeout/Helm keep the inherited anonymous
	// writer until exit. Do not use a sampled PGID as signal authority.
	cmd.ExtraFiles = append(cmd.ExtraFiles, write)
	if err := cmd.Start(); err != nil {
		_ = read.Close()
		t.Fatal(err)
	}
	l := &ociLauncher{cmd: cmd, done: make(chan struct{})}
	go func() {
		l.err = cmd.Wait()
		close(l.done)
	}()
	t.Cleanup(func() {
		defer func() { _ = read.Close() }()
		if err := l.stop(dir, read); err != nil {
			t.Error(err)
		}
	})
	return l
}

func (l *ociLauncher) stop(dir string, lifeline *os.File) error {
	select {
	case <-l.done:
	default:
		// Give the launcher its production TERM path before forcing only
		// the direct child owned by exec.Cmd.
		_ = l.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-l.done:
		case <-time.After(3 * time.Second):
			_ = l.cmd.Process.Kill()
		}
	}
	// If a forced launcher never ran its trap, return a failed pull so
	// the still-owned timeout and worker unwind without follow-on calls.
	if err := os.WriteFile(filepath.Join(dir, "helm-abort"), nil, 0o600); err != nil {
		return fmt.Errorf("abort held Helm: %w", err)
	}
	if err := lifeline.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return fmt.Errorf("set fixture drainage deadline: %w", err)
	}
	var unused [1]byte
	if n, err := lifeline.Read(unused[:]); n != 0 || err != io.EOF {
		return fmt.Errorf("fixture lifeline did not reach EOF: read %d bytes, error %v", n, err)
	}
	select {
	case <-l.done:
	case <-time.After(3 * time.Second):
		return fmt.Errorf("fixture launcher was not reaped after lifeline EOF")
	}
	l.drained = true
	return nil
}

func (l *ociLauncher) waitForHelm(dir string, limit time.Duration) error {
	trace := func() string {
		var b strings.Builder
		for _, name := range []string{"launcher.log", "oci.calls", "oci.deadlines", "git.calls"} {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				fmt.Fprintf(&b, "\n%s: %v", name, err)
			} else {
				fmt.Fprintf(&b, "\n%s: %q", name, data)
			}
		}
		return b.String()
	}
	until := time.Now().Add(limit)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-l.done:
			return fmt.Errorf("launcher exited before helm-entered: %v%s", l.err, trace())
		default:
		}
		if _, err := os.Stat(filepath.Join(dir, "helm-entered")); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect helm-entered: %w%s", err, trace())
		}
		if !time.Now().Before(until) {
			return fmt.Errorf("timed out waiting for helm-entered after %s%s", limit, trace())
		}
		select {
		case <-l.done:
		case <-poll.C:
		}
	}
}

type ociProcess struct {
	pid, parent, group int
	state              string
}

func ociProcesses(t *testing.T) []ociProcess {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,stat=").Output()
	if err != nil {
		t.Fatal(err)
	}
	var result []ociProcess
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		cols := strings.Fields(line)
		if len(cols) != 4 {
			t.Fatalf("unexpected ps output: %q", line)
		}
		pid, e1 := strconv.Atoi(cols[0])
		parent, e2 := strconv.Atoi(cols[1])
		group, e3 := strconv.Atoi(cols[2])
		if e1 != nil || e2 != nil || e3 != nil {
			t.Fatalf("unexpected ps ids: %q", line)
		}
		result = append(result, ociProcess{pid, parent, group, cols[3]})
	}
	return result
}

func waitOCIFile(t *testing.T, dir, name string) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("did not observe %s", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOCIPreflightScratchAllocation(t *testing.T) {
	for _, tc := range []struct {
		name, signal, status string
		want                 int
	}{
		{"interrupt after create", "INT", "0", 130},
		{"terminate after create", "TERM", "0", 143},
		{"terminated allocation reports failure", "TERM", "7", 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", completeInstallRecipes(t))
			image, _ := ociFixture(t, dir, "success")
			writeReleaseFixture(t, dir, "input.json", strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1))
			scratch, candidate := preflightScratchFixture(t)
			const token = "not allocated by this invocation\n"
			if tc.status != "0" {
				// An allocator failure may print an existing path. Even a
				// correctly spelled candidate does not transfer ownership.
				if err := os.Mkdir(candidate, 0o700); err != nil {
					t.Fatal(err)
				}
				writeReleaseFixture(t, candidate, "owner-token", token)
			}
			writeReleaseFixture(t, dir, "mktemp", `#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$1" = -d ] && [ "$2" = "${ALLOC_PATH%/*}/assayd-preflight.XXXXXXXX" ] || exit 6
if [ "$ALLOC_STATUS" = 0 ]; then mkdir -- "$ALLOC_PATH"; fi
kill -s "$ALLOC_SIGNAL" "$LAUNCHER_PID"
sleep 0.1
printf '%s\n' "$ALLOC_PATH"
exit "$ALLOC_STATUS"
`)
			out, err := runVerifier(t, dir, `export LAUNCHER_PID=$$; exec bash "$VERIFIER" preflight "$TAG" input.json`,
				"TAG="+modernTag, "TMPDIR="+scratch, "ALLOC_PATH="+candidate, "ALLOC_SIGNAL="+tc.signal, "ALLOC_STATUS="+tc.status)
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.want || out != "" {
				t.Errorf("scratch cancellation: got %v %q, want exit %d and no output", err, out, tc.want)
			}
			assertPreflightAllocationStopped(t, dir)
			if tc.status != "0" {
				if got, err := os.ReadFile(filepath.Join(candidate, "owner-token")); err != nil || string(got) != token {
					t.Errorf("failed allocation changed the unowned token: got %q, %v", got, err)
				}
			} else if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
				t.Errorf("cancelled allocator left scratch: %v, %v", entries, err)
			}
		})
	}
}

func TestOCIPreflightScratchGroupCancellation(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", completeInstallRecipes(t))
			image, _ := ociFixture(t, dir, "success")
			writeReleaseFixture(t, dir, "input.json", strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1))
			scratch, candidate := preflightScratchFixture(t)
			writeReleaseFixture(t, dir, "mktemp", `#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$1" = -d ] && [ "$2" = "${ALLOC_PATH%/*}/assayd-preflight.XXXXXXXX" ] || exit 6
mkdir -- "$ALLOC_PATH"
: > "$STUB_DIR/allocator-created"
while [ ! -e "$STUB_DIR/allocator-resume" ]; do sleep 0.02; done
printf '%s\n' "$ALLOC_PATH"
`)
			path, err := filepath.Abs("../../hack/release-verify.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := recordScriptCommand(dir, `exec bash "$VERIFIER" preflight `+modernTag+` input.json`,
				"VERIFIER="+path, "TMPDIR="+scratch, "ALLOC_PATH="+candidate)
			// Simulate a foreground-job group signal without signaling the
			// Go harness or anyone else's foreground process group.
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var log bytes.Buffer
			cmd.Stdout, cmd.Stderr = &log, &log
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, "allocator-resume"), nil, 0o600) })
			waitOCIFile(t, dir, "allocator-created")
			if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
				t.Fatal(err)
			}
			writeReleaseFixture(t, dir, "allocator-resume", "")
			select {
			case err := <-waited:
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 128+int(sig) || log.Len() != 0 {
					t.Errorf("scratch group cancellation: got %v %q, want exit %d and no output", err, log.String(), 128+int(sig))
				}
			case <-time.After(3 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("launcher did not exit after releasing the allocator")
			}
			if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
				t.Errorf("cancelled allocator left scratch: %v, %v", entries, err)
			}
			assertPreflightAllocationStopped(t, dir)
		})
	}
}

func preflightScratchFixture(t *testing.T) (scratch, candidate string) {
	t.Helper()
	scratch = t.TempDir()
	// Darwin's temporary path can traverse a symlink. mktemp receives the
	// physical parent regardless of how the caller spells TMPDIR.
	physical, err := filepath.EvalSymlinks(scratch)
	if err != nil {
		t.Fatal(err)
	}
	return scratch, filepath.Join(physical, "assayd-preflight.fixture0")
}

func assertPreflightAllocationStopped(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "curl.calls")); !os.IsNotExist(err) {
		t.Errorf("cancelled allocator reached a public lookup: %v", err)
	}
	if calls := readReleaseFixture(t, dir, "git.calls"); calls != "" {
		t.Errorf("cancelled launcher started Git: %q", calls)
	}
	if calls := readReleaseFixture(t, dir, "oci.calls"); calls != "" {
		t.Errorf("cancelled launcher started OCI operations: %q", calls)
	}
}
