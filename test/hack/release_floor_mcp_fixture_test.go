// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const mcpFixtureTool = `#!/bin/bash
set -euo pipefail
fixture=${0%/*}
scenario=$(<"$fixture/scenario")
tool=${0##*/}
printf '%s\t' "$tool" "$@" >> "$fixture/calls"
printf '\n' >> "$fixture/calls"
[[ "$PWD" == "$HOME" && "$DOCKER_CONFIG" == "$HOME/docker" && "$HOME" != /ambient && "$PATH" == "$HOME/bin" ]] || exit 64
[[ "$DOCKER_HOST" == "unix://$(<"$fixture/docker-socket-path")" && -z "${DOCKER_CONTEXT+x}${BUILDKIT_HOST+x}${HTTPS_PROXY+x}${DOCKER_AUTH_CONFIG+x}${GIT_DIR+x}" ]] || exit 64
cluster=${HOME##*/}
cluster=${cluster%.*}
ref=localhost/assayd-a3-mcpserver:$cluster
owned=$(printf 'a%.0s' {1..64})
foreign=$(printf 'b%.0s' {1..64})
ctr="container exec $owned ctr --namespace=k8s.io images"
cancel() { kill -TERM "$PPID"; exec /bin/sleep 15; }
case "$tool $*" in
  'kind version')
    if [[ "$scenario" == wrong-kind ]]; then printf 'kind v0.30.0 go1.25 linux/amd64\n'; else printf 'kind v0.31.0 go1.25 linux/amd64\n'; fi ;;
  'docker version --format {{.Server.Os}}/{{.Server.Arch}}')
    if [[ "$scenario" == docker-arm ]]; then printf 'linux/arm64\n'; else printf 'linux/amd64\n'; fi ;;
  'buildctl --version')
    version=v0.27.1 revision=5fbebf9d177edcc7af06c36c78728fdd357bf964
    if [[ "$scenario" == wrong-buildctl ]]; then version=v0.26.1; fi
    if [[ "$scenario" == wrong-buildctl-revision ]]; then revision=$foreign; fi
    printf 'buildctl github.com/moby/buildkit %s %s\n' "$version" "$revision" ;;
  "buildctl --addr "*" debug workers --format {{json .}}")
    [[ "$2" == "unix://$(<"$fixture/socket-path")" ]] || exit 64
    if [[ "$scenario" == cancel-workers ]]; then cancel; fi
    os=linux arch=amd64 version=v0.27.1 revision=5fbebf9d177edcc7af06c36c78728fdd357bf964
    if [[ "$scenario" == worker-arm ]]; then arch=arm64; fi
    if [[ "$scenario" == wrong-buildkit ]]; then version=v0.26.1; fi
    if [[ "$scenario" == wrong-worker-revision ]]; then revision=$foreign; fi
    worker='{"id":"worker","platforms":[{"os":"'"$os"'","architecture":"'"$arch"'"},{"os":"linux","architecture":"amd64"}],"buildkitVersion":{"package":"github.com/moby/buildkit","version":"'"$version"'","revision":"'"$revision"'"}}'
    if [[ "$scenario" == multi-worker ]]; then worker+=",$worker"; fi
    printf '[%s]\n' "$worker" ;;
  'buildctl --addr '*" build "*)
    [[ "$*" == "--addr unix://$(<"$fixture/socket-path") build --progress plain --no-cache --frontend dockerfile.v0 --local context=$HOME/mcp-context --local dockerfile=$HOME/mcp-context --opt filename=test/mcpserver/Dockerfile --opt platform=linux/amd64 --opt label:dev.assayd.a3.fixture-run=$cluster --output type=oci,tar=true,dest=-,name=$ref" ]] || exit 64
    : > "$fixture/build"
    if [[ "$scenario" == cancel-build || "$scenario" == build-error ]]; then
      printf 'partial archive'
      if [[ "$scenario" == cancel-build ]]; then cancel; fi
      exit 3
    fi
    if [[ "$scenario" == oversized-archive ]]; then exec /bin/dd if=/dev/zero bs=1048576 count=33; fi
    exec "$(<"$fixture/test-executable")" -test.run='^TestMCPFixtureArchiveChild$' -- "$fixture" "$HOME" "$cluster" "$ref" "$scenario" ;;
  'kind get clusters')
    if [[ "$scenario" == cluster-collision ]]; then printf '%s\n' "$cluster"; fi
    if [[ "$scenario" == swapped-archive ]]; then printf 'changed export' > "$HOME/mcp-fixture.oci.tar"; fi ;;
  'docker network ls --no-trunc --filter=name=^kind$ --format={{.ID}}')
    if [[ "$scenario" == kind-network-read-error ]]; then exit 2; fi
    if [[ "$scenario" == kind-network-absent ]]; then exit 0; fi
    if [[ "$scenario" == kind-network-bad-id ]]; then printf 'short-id\n'; exit 0; fi
    printf '%s\n' "$owned"
    if [[ "$scenario" == kind-network-duplicate ]]; then printf '%s\n' "$foreign"; fi ;;
  'kind create cluster '*)
    [[ "$*" == "create cluster --name $cluster --kubeconfig $KUBECONFIG --image kindest/node:v1.33.7@sha256:d26ef333bdb2cbe9862a0f7c3803ecc7b4303d8cea8e814b481b09949d353040 --wait 5m --config $HOME/kind.yaml --retain" ]] || exit 64
    [[ "$(<"$HOME/owner-token")" == "$cluster" ]] || exit 64
    config=$(<"$HOME/kind.yaml")
    [[ "$config" == *"hostPath: \"$HOME/owner-token\""* && "$config" == *'containerPath: "/a3-floor-owner"'* && "$config" == *'readOnly: true'* ]] || exit 64
    umask 077; printf 'private kind config\n' > "$KUBECONFIG"
    : > "$fixture/owned"
    if [[ "$scenario" == cancel-create ]]; then kill -TERM "$PPID"; /bin/sleep 0.15; fi
    if [[ "$scenario" == killed-create ]]; then kill -KILL "$$"; fi
    if [[ "$scenario" == mixed-owners ]]; then : > "$fixture/foreign"; fi
    ;;
  "docker container ls --all --quiet --no-trunc --filter label=io.x-k8s.kind.cluster=$cluster")
    if [[ "$scenario" == cleanup-label-error && -f "$fixture/removed" ]]; then exit 2; fi
    if [[ -f "$fixture/owned" ]]; then
      if [[ "$scenario" == changed-node && -f "$fixture/pre-import" ]]; then printf '%s\n' "$foreign"; else printf '%s\n' "$owned"; fi
    fi
    if [[ -f "$fixture/foreign" ]]; then printf '%s\n' "$foreign"; fi ;;
  "docker container ls --all --quiet --no-trunc --filter id=$owned")
    if [[ "$scenario" == cleanup-id-error ]]; then exit 2; fi
    if [[ "$scenario" == cleanup-id-present || -f "$fixture/owned" ]]; then printf '%s\n' "$owned"; fi ;;
  'docker container inspect '*)
    shift 2
    printf '['; sep=''
    for id; do
      src="$HOME/owner-token"
      if [[ "$scenario" == post-owner-swap && -f "$fixture/cri-read" && ! -f "$fixture/owner-swap-seen" ]]; then
        src="$fixture/foreign-token"; : > "$fixture/owner-swap-seen"
      fi
      if [[ "$id" == "$foreign" || "$scenario" == foreign-owner || ( "$scenario" == token-swap && -f "$fixture/pre-import" ) ]]; then src="$fixture/foreign-token"; fi
      printf '%s{"Id":"%s","Config":{"Labels":{"io.x-k8s.kind.cluster":"%s","io.x-k8s.kind.role":"control-plane"}},"Mounts":[{"Type":"bind","Source":"%s","Destination":"/a3-floor-owner","RW":false}]}' "$sep" "$id" "$cluster" "$src"
      sep=,
    done
    printf ']\n' ;;
  "docker $ctr ls --quiet name==$ref")
    : > "$fixture/pre-import"
    if [[ "$scenario" == ref-read-error ]]; then exit 2; fi
    if [[ "$scenario" == ref-collision ]]; then printf '%s\n' "$ref"; fi ;;
  "docker container exec $owned containerd config dump")
    [[ -f "$fixture/pre-import" && -f "$fixture/owned" ]] || exit 64
    : > "$fixture/snapshotter-read"
    if [[ "$scenario" == snapshotter-read-error ]]; then exit 2; fi
    if [[ "$scenario" == snapshotter-cancel ]]; then cancel; fi
    version=3 plugin="[plugins.'io.containerd.cri.v1.images']" snapshotter=overlayfs
    case "$scenario" in
      snapshotter-v2) version=2 plugin='[plugins."io.containerd.grpc.v1.cri".containerd]' ;;
      snapshotter-native) snapshotter=native ;;
      snapshotter-fuse) snapshotter=fuse-overlayfs ;;
      snapshotter-spaced) snapshotter="overlayfs " ;;
      snapshotter-version) version=4 ;;
      snapshotter-missing-version) version= ;;
      snapshotter-wrong-section) plugin="[plugins.'io.containerd.snapshotter.v1.overlayfs']" ;;
      snapshotter-unclosed-section) plugin="[plugins.'io.containerd.cri.v1.images'" ;;
      snapshotter-version-layout) version=2 ;;
    esac
    if [[ -n "$version" ]]; then printf 'version = %s\n' "$version"; fi
    if [[ "$scenario" == snapshotter-duplicate-version ]]; then printf 'version = 3\n'; fi
    printf '\n[plugins]\n  %s\n' "$plugin"
    if [[ "$scenario" == snapshotter-missing ]]; then exit 0; fi
    if [[ "$scenario" == snapshotter-v2 ]]; then
      printf '    snapshotter = "%s"\n' "$snapshotter"
    else
      printf "    snapshotter = '%s'\n" "$snapshotter"
    fi
    case "$scenario" in
      snapshotter-conflict) printf "  [plugins.'io.containerd.grpc.v1.cri'.containerd]\n    snapshotter = 'native'\n" ;;
      witness) printf "  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]\n    snapshotter = ''\n\n[proxy_plugins.fuse-overlayfs]\n  type = 'snapshot'\n" ;;
      snapshotter-two-layouts) printf "  [plugins.'io.containerd.grpc.v1.cri'.containerd]\n    snapshotter = 'overlayfs'\n" ;;
      snapshotter-duplicate) printf "    snapshotter = 'overlayfs'\n" ;;
      snapshotter-quoted-key) printf '    "snapshotter" = "native"\n' ;;
      snapshotter-runc-conflict) printf "  [plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runc]\n    snapshotter = 'native'\n" ;;
      snapshotter-runtime-conflict) printf "  [plugins.'io.containerd.cri.v1.images'.runtime_platforms.runc]\n    snapshotter = 'native'\n" ;;
      snapshotter-multiline) printf '    unrelated = """\n    """\n' ;;
    esac ;;
  "docker container exec --interactive $owned ctr --namespace=k8s.io images import --platform=linux/amd64 --snapshotter=overlayfs --base-name=localhost/assayd-a3-mcpserver -")
    [[ -f "$fixture/pre-import" && -f "$fixture/owned" ]] || exit 64
    [[ -f "$fixture/snapshotter-read" ]] || exit 64
    /usr/bin/cmp "$fixture/expected.tar" -
    : > "$fixture/import"
    case "$scenario" in cancel-import|cancel-import-no-cleanup) cancel;; import-error) exit 2;; esac ;;
  "docker $ctr ls name==$ref")
    [[ -f "$fixture/import" && -f "$fixture/owned" ]] || exit 64
    if [[ "$scenario" == manifest-error ]]; then exit 2; fi
    printf 'REF TYPE DIGEST SIZE PLATFORMS LABELS\n'
    if [[ "$scenario" == manifest-missing ]]; then exit 0; fi
    manifest=$(<"$fixture/manifest")
    if [[ "$scenario" == manifest-stale ]]; then manifest=sha256:$foreign; fi
    if [[ "$scenario" == manifest-wrong-ref ]]; then ref=localhost/unrelated:stale; fi
    printf '%s application/vnd.oci.image.manifest.v1+json %s 6.8MiB linux/amd64 -\n' "$ref" "$manifest" ;;
  "docker container exec $owned crictl --config=/dev/null --image-endpoint=unix:///run/containerd/containerd.sock inspecti --output=json --quiet $ref")
    [[ -f "$fixture/import" && -f "$fixture/owned" ]] || exit 64
    if [[ "$scenario" == cancel-status ]]; then cancel; fi
    first=false
    if [[ ! -f "$fixture/cri-read" ]]; then first=true; : > "$fixture/cri-read"; fi
    if [[ "$scenario" == cri-stalls-after-miss && "$first" == false ]]; then exec /bin/sleep 15; fi
    missing() { printf 'time="2026-12-16T01:32:07+05:30" level=fatal msg="no such image \\"%s\\" present"\n' "$1" >&2; }
    case "$scenario:$first" in
      cri-visible-after-miss:true|cri-stalls-after-miss:true|cri-persistent-miss:*) missing "$ref"; exit 1 ;;
      cri-notfound-for-other:*) missing localhost/unrelated:stale; exit 1 ;;
      cri-notfound-with-extra:*) printf 'unexpected transport warning\n' >&2; missing "$ref"; exit 1 ;;
      cri-notfound-stdout:*) printf '{"status":null}\n'; missing "$ref"; exit 1 ;;
      cri-notfound-wrong-exit:*) missing "$ref"; exit 2 ;;
      cri-notfound-bad-time:*) printf 'time="not-a-time" level=fatal msg="no such image \\"%s\\" present"\n' "$ref" >&2; exit 1 ;;
      cri-oversized-stderr:*) /bin/dd if=/dev/zero bs=65537 count=1 >&2; exit 1 ;;
      cri-transport:*) printf 'rpc error: code = Unavailable\n' >&2; exit 1 ;;
      cri-absent:true) printf '{"status":null}\n'; exit 0 ;;
      cri-malformed:true) printf '{"status":'; exit 0 ;;
    esac
    id=$(<"$fixture/config")
    if [[ "$scenario" == cri-wrong-id && "$first" == true ]]; then id=sha256:$foreign; fi
    if [[ "$scenario" == cri-wrong-ref && "$first" == true ]]; then ref=localhost/unrelated:stale; fi
    printf '{"status":{"id":"%s","repoTags":["%s"]}}\n' "$id" "$ref" ;;
  "docker container rm --force --volumes $owned")
    [[ -f "$fixture/owned" && ! -f "$fixture/foreign" ]] || exit 64
    case "$scenario" in cleanup-error|cancel-import-no-cleanup) exit 3;; esac
    /bin/rm "$fixture/owned"; : > "$fixture/removed" ;;
  *) printf 'Unexpected tool call: %s %s\n' "$tool" "$*" >&2; exit 65 ;;
esac
`

var mcpBuildPaths = []string{"go.mod", "go.sum", "test/mcpserver/Dockerfile", "test/mcpserver/main.go"}

func TestMCPFixtureArchiveChild(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args) != i+6 {
		return
	}
	fixture, home, run, ref, scenario := os.Args[i+1], os.Args[i+2], os.Args[i+3], os.Args[i+4], os.Args[i+5]
	contextDir := filepath.Join(home, "mcp-context")
	var files []string
	if err := filepath.WalkDir(contextDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(contextDir, path)
		if err != nil {
			return err
		}
		files = append(files, rel)
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return fmt.Errorf("context file not private regular: %s", rel)
		}
		source, err := os.ReadFile(filepath.Join(fixture, "checkout", rel))
		if err != nil {
			return err
		}
		copied, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(copied, source) {
			return fmt.Errorf("context file differs: %s", rel)
		}
		return nil
	}); err != nil || !reflect.DeepEqual(files, mcpBuildPaths) {
		t.Fatalf("fixture context = %v, %v", files, err)
	}
	archive, manifest, config := mcpTestArchive(t, run, ref, scenario)
	writeFloorFile(t, filepath.Join(fixture, "expected.tar"), archive, 0o600)
	writeFloorFile(t, filepath.Join(fixture, "manifest"), []byte(manifest), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "config"), []byte(config), 0o600)
	if _, err := os.Stdout.Write(archive); err != nil {
		t.Fatal(err)
	}
	os.Exit(0) // The harness needs only the archive, not go test's PASS line.
}

func mcpSHA(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

func mcpTestArchive(t *testing.T, run, ref, scenario string) ([]byte, string, string) {
	t.Helper()
	const manifestType = "application/vnd.oci.image.manifest.v1+json"
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, data []byte) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o444, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	asJSON := func(v any) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	blob := func(mediaType string, data []byte) map[string]any {
		t.Helper()
		digest := mcpSHA(data)
		written := data
		if scenario == "archive-corrupt-layer" && mediaType == "application/vnd.oci.image.layer.v1.tar+gzip" {
			written = append([]byte(nil), data...)
			written[0] ^= 1
		}
		add("blobs/sha256/"+strings.TrimPrefix(digest, "sha256:"), written)
		return map[string]any{"mediaType": mediaType, "digest": digest, "size": len(data)}
	}
	for _, dir := range []string{"blobs/", "blobs/sha256/"} {
		h := &tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755}
		if dir == "blobs/" && scenario == "archive-pax-metadata" {
			h.PAXRecords = map[string]string{"comment": "not emitted by the pinned exporter"}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	layout := `{"imageLayoutVersion":"1.0.0"}`
	if scenario == "archive-wrong-layout" {
		layout = `{"imageLayoutVersion":"3.0.0"}`
	}
	add("oci-layout", []byte(layout))
	arch, label, user, entrypoint := "amd64", run, "65532:65532", "/mcpserver"
	if scenario == "archive-arm" {
		arch = "arm64"
	}
	if scenario == "archive-stale" {
		label = "older-run"
	}
	if scenario == "archive-user" {
		user = "0"
	}
	if scenario == "archive-entrypoint" {
		entrypoint = "/other"
	}
	var layerTar, compressed bytes.Buffer
	layerWriter := tar.NewWriter(&layerTar)
	payload := []byte("synthetic fixture; never executed")
	if err := layerWriter.WriteHeader(&tar.Header{Name: "mcpserver", Mode: 0o755, Size: int64(len(payload))}); err != nil {
		t.Fatal(err)
	}
	if _, err := layerWriter.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := layerWriter.Close(); err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write(layerTar.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	zeroLayerLast := strings.HasPrefix(scenario, "archive-zero-layer-")
	layerType, layerBytes := "application/vnd.oci.image.layer.v1.tar+gzip", compressed.Bytes()
	var layer map[string]any
	if zeroLayerLast {
		// A complete uncompressed layer is itself a tar and already ends in two
		// zero blocks. Its bytes must not count toward the outer tar trailer.
		layerType, layerBytes = "application/vnd.oci.image.layer.v1.tar", layerTar.Bytes()
		layer = map[string]any{"mediaType": layerType, "digest": mcpSHA(layerBytes), "size": len(layerBytes)}
	} else {
		layer = blob(layerType, layerBytes)
	}
	config := blob("application/vnd.oci.image.config.v1+json", asJSON(map[string]any{
		"os": "linux", "architecture": arch,
		"rootfs": map[string]any{"type": "layers", "diff_ids": []string{mcpSHA(layerTar.Bytes())}},
		"config": map[string]any{"User": user, "Entrypoint": []string{entrypoint},
			"Labels": map[string]string{"dev.assayd.a3.fixture-run": label}},
	}))
	manifest := blob(manifestType, asJSON(map[string]any{
		"mediaType": manifestType, "schemaVersion": 2, "config": config, "layers": []any{layer},
	}))
	if scenario == "archive-wrong-ref" {
		ref = "localhost/unrelated:" + run
	}
	shortRef := run
	if scenario == "archive-short-ref" {
		shortRef = "other-tag"
	}
	manifest["annotations"] = map[string]string{"io.containerd.image.name": ref, "org.opencontainers.image.ref.name": shortRef}
	indexArch := "amd64"
	if scenario == "archive-index-arm" {
		indexArch = "arm64"
	}
	manifest["platform"] = map[string]string{"os": "linux", "architecture": indexArch}
	manifests := []any{manifest}
	if scenario == "archive-two-images" {
		manifests = append(manifests, manifest)
	}
	index := asJSON(map[string]any{"schemaVersion": 2, "mediaType": "application/vnd.oci.image.index.v1+json", "manifests": manifests})
	add("index.json", index)
	switch scenario {
	case "archive-extra-path":
		add("manifest.json", []byte(`[]`))
	case "archive-duplicate-path":
		add("index.json", index)
	case "archive-unreferenced-blob":
		blob("unused", []byte("unreferenced"))
	}
	if zeroLayerLast {
		blob(layerType, layerBytes)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	switch scenario {
	case "archive-trailing-data", "archive-zero-layer-extra":
		buf.Write(make([]byte, 512))
	case "archive-no-terminator", "archive-zero-layer-no-terminator":
		buf.Truncate(buf.Len() - 1024)
	case "archive-truncated-padding":
		pad := (512 - len(index)%512) % 512
		if pad == 0 {
			t.Fatal("test needs index padding to truncate")
		}
		buf.Truncate(buf.Len() - 1024 - 1)
	case "archive-zero-layer-extra-data":
		buf.WriteString("extra bytes")
	case "archive-zero-layer-truncated-data":
		buf.Truncate(buf.Len() - 1024 - 1)
	case "archive-zero-layer-one-block":
		buf.Truncate(buf.Len() - 512)
	case "archive-zero-layer-partial-block":
		buf.Truncate(buf.Len() - 1)
	case "archive-trailer-nonzero":
		buf.Bytes()[buf.Len()-1] = 1
	case "archive-no-trailer-after-hidden-pax", "archive-hidden-pax-before-entry":
		// An empty local PAX header is skipped by tar.Reader.Next; at the end
		// it can also hide a one-block (incomplete) terminator.
		var header bytes.Buffer
		twHeader := tar.NewWriter(&header)
		if err := twHeader.WriteHeader(&tar.Header{Name: "pax", Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		block := header.Bytes()
		block[156] = tar.TypeXHeader
		copy(block[148:156], "        ")
		var sum int
		for _, b := range block {
			sum += int(b)
		}
		copy(block[148:156], fmt.Sprintf("%06o\x00 ", sum))
		if scenario == "archive-no-trailer-after-hidden-pax" {
			copy(buf.Bytes()[buf.Len()-1024:], block)
		} else {
			data := append(append([]byte(nil), block...), buf.Bytes()...)
			return data, manifest["digest"].(string), config["digest"].(string)
		}
	}
	return buf.Bytes(), manifest["digest"].(string), config["digest"].(string)
}

func TestMCPFixtureCustody(t *testing.T) {
	tools := t.TempDir()
	buildFloorTool(t, tools, "release-floor")
	parent := t
	var deadlineTool string
	for _, tc := range []struct {
		name, diagnostic                        string
		build, create, imported, remove, retain bool
	}{
		{name: "witness", build: true, create: true, imported: true, remove: true},
		{name: "relative-root", diagnostic: "canonical launcher checkout"},
		{name: "symlink-root", diagnostic: "canonical launcher checkout"},
		{name: "symlink-parent", diagnostic: "regular launcher fixture directory"},
		{name: "symlink-input", diagnostic: "regular launcher fixture input go.mod"},
		{name: "drift-go.mod", diagnostic: "reviewed fixture hash: go.mod"},
		{name: "drift-go.sum", diagnostic: "reviewed fixture hash: go.sum"},
		{name: "drift-Dockerfile", diagnostic: "reviewed fixture hash: test/mcpserver/Dockerfile"},
		{name: "drift-main.go", diagnostic: "reviewed fixture hash: test/mcpserver/main.go"},
		{name: "missing-input", diagnostic: "regular launcher fixture input go.sum"},
		{name: "oversized-input", diagnostic: "read launcher fixture input within size limit: go.sum"},
		{name: "docker-unset", diagnostic: "explicit launcher-owned Docker Unix socket"},
		{name: "docker-noncanonical", diagnostic: "explicit launcher-owned Docker Unix socket"},
		{name: "socket-alias", diagnostic: "distinct Docker and BuildKit sockets"},
		{name: "bad-socket", diagnostic: "canonical local BuildKit Unix socket"},
		{name: "not-a-socket", diagnostic: "canonical local BuildKit Unix socket"},
		{name: "wrong-kind", diagnostic: "expected kind v0.31.0"},
		{name: "docker-arm", diagnostic: "Docker server must be linux/amd64"},
		{name: "wrong-buildctl", diagnostic: "expected buildctl v0.27.1"},
		{name: "wrong-buildctl-revision", diagnostic: "expected buildctl v0.27.1"},
		{name: "worker-arm", diagnostic: "expected one linux/amd64 BuildKit v0.27.1 worker"},
		{name: "wrong-buildkit", diagnostic: "expected one linux/amd64 BuildKit v0.27.1 worker"},
		{name: "wrong-worker-revision", diagnostic: "expected one linux/amd64 BuildKit v0.27.1 worker"},
		{name: "multi-worker", diagnostic: "expected one linux/amd64 BuildKit v0.27.1 worker"},
		{name: "cancel-workers", diagnostic: "read BuildKit workers: context canceled"},
		{name: "cancel-build", diagnostic: "build MCP fixture: context canceled", build: true, retain: true},
		{name: "build-error", diagnostic: "build MCP fixture: exit status 3", build: true, retain: true},
		{name: "oversized-archive", diagnostic: "MCP fixture output exceeds", build: true, retain: true},
		{name: "archive-arm", diagnostic: "MCP fixture image config", build: true},
		{name: "archive-user", diagnostic: "MCP fixture image config", build: true},
		{name: "archive-entrypoint", diagnostic: "MCP fixture image config", build: true},
		{name: "archive-index-arm", diagnostic: "MCP fixture index reference", build: true},
		{name: "archive-wrong-layout", diagnostic: "MCP fixture OCI layout version", build: true},
		{name: "archive-stale", diagnostic: "MCP fixture image config", build: true},
		{name: "archive-wrong-ref", diagnostic: "MCP fixture index reference", build: true},
		{name: "archive-short-ref", diagnostic: "MCP fixture index reference", build: true},
		{name: "archive-two-images", diagnostic: "MCP fixture index reference", build: true},
		{name: "archive-corrupt-layer", diagnostic: "MCP fixture blob digest", build: true},
		{name: "archive-extra-path", diagnostic: "unexpected MCP fixture archive entry", build: true},
		{name: "archive-duplicate-path", diagnostic: "unexpected MCP fixture archive entry", build: true},
		{name: "archive-unreferenced-blob", diagnostic: "unreferenced MCP fixture archive entries", build: true},
		{name: "archive-trailing-data", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-no-terminator", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-zero-layer-complete", build: true, create: true, remove: true, imported: true},
		{name: "archive-zero-layer-no-terminator", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-zero-layer-one-block", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-zero-layer-partial-block", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-trailer-nonzero", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-truncated-padding", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-zero-layer-extra-data", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-zero-layer-truncated-data", diagnostic: "unexpected MCP fixture archive entry", build: true},
		{name: "archive-zero-layer-extra", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-no-trailer-after-hidden-pax", diagnostic: "unexpected MCP fixture archive trailer", build: true},
		{name: "archive-hidden-pax-before-entry", diagnostic: "unexpected MCP fixture archive entry", build: true},
		{name: "archive-pax-metadata", diagnostic: "unexpected MCP fixture archive entry", build: true},
		{name: "swapped-archive", diagnostic: "private MCP fixture archive changed", build: true},
		{name: "cluster-collision", diagnostic: "already exists", build: true},
		{name: "cancel-create", diagnostic: "context canceled", build: true, create: true, remove: true},
		{name: "kind-network-read-error", diagnostic: "read existing kind network", build: true},
		{name: "kind-network-absent", diagnostic: "exactly one existing kind network", build: true},
		{name: "kind-network-bad-id", diagnostic: "exactly one existing kind network", build: true},
		{name: "kind-network-duplicate", diagnostic: "exactly one existing kind network", build: true},
		{name: "killed-create", diagnostic: "did not report normal termination", build: true, create: true, remove: true, retain: true},
		{name: "foreign-owner", diagnostic: "unverified kind cluster ownership", build: true, create: true, retain: true},
		{name: "mixed-owners", diagnostic: "unverified kind cluster ownership", build: true, create: true, retain: true},
		{name: "token-swap", diagnostic: "unverified kind cluster ownership", build: true, create: true, retain: true},
		{name: "changed-node", diagnostic: "unverified kind cluster ownership", build: true, create: true, retain: true},
		{name: "ref-read-error", diagnostic: "read MCP fixture reference baseline", build: true, create: true, remove: true},
		{name: "ref-collision", diagnostic: "MCP fixture reference already exists", build: true, create: true, remove: true},
		{name: "snapshotter-v2", build: true, create: true, remove: true, imported: true},
		{name: "snapshotter-native", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-fuse", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-spaced", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-missing", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-conflict", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-two-layouts", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-duplicate", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-duplicate-version", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-version", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-missing-version", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-version-layout", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-wrong-section", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-unclosed-section", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-quoted-key", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-runtime-conflict", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-runc-conflict", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-multiline", diagnostic: "expected effective MCP fixture snapshotter overlayfs", build: true, create: true, remove: true},
		{name: "snapshotter-read-error", diagnostic: "read effective MCP fixture snapshotter: exit status 2", build: true, create: true, remove: true},
		{name: "snapshotter-cancel", diagnostic: "read effective MCP fixture snapshotter: context canceled", build: true, create: true, remove: true},
		{name: "cancel-import", diagnostic: "import MCP fixture: context canceled", build: true, create: true, imported: true, remove: true},
		{name: "cancel-import-no-cleanup", diagnostic: "import MCP fixture: context canceled", build: true, create: true, imported: true, remove: true, retain: true},
		{name: "import-error", diagnostic: "import MCP fixture: exit status 2", build: true, create: true, imported: true, remove: true},
		{name: "manifest-error", diagnostic: "read imported MCP fixture manifest", build: true, create: true, imported: true, remove: true},
		{name: "manifest-missing", diagnostic: "imported MCP fixture manifest identity", build: true, create: true, imported: true, remove: true},
		{name: "manifest-stale", diagnostic: "imported MCP fixture manifest identity", build: true, create: true, imported: true, remove: true},
		{name: "manifest-wrong-ref", diagnostic: "imported MCP fixture manifest identity", build: true, create: true, imported: true, remove: true},
		{name: "cri-wrong-id", diagnostic: "imported MCP fixture CRI identity", build: true, create: true, imported: true, remove: true},
		{name: "cri-wrong-ref", diagnostic: "imported MCP fixture CRI identity", build: true, create: true, imported: true, remove: true},
		{name: "cri-visible-after-miss", build: true, create: true, remove: true, imported: true},
		{name: "cri-persistent-miss", diagnostic: "wait for imported MCP fixture CRI visibility: context deadline exceeded", build: true, create: true, remove: true, imported: true},
		{name: "cri-stalls-after-miss", diagnostic: "wait for imported MCP fixture CRI visibility: context deadline exceeded", build: true, create: true, remove: true, imported: true},
		{name: "cri-notfound-for-other", diagnostic: "read imported MCP fixture CRI status: exit status 1", build: true, create: true, remove: true, imported: true},
		{name: "cri-notfound-with-extra", diagnostic: "read imported MCP fixture CRI status: exit status 1", build: true, create: true, remove: true, imported: true},
		{name: "cri-notfound-stdout", diagnostic: "read imported MCP fixture CRI status: exit status 1", build: true, create: true, remove: true, imported: true},
		{name: "cri-notfound-wrong-exit", diagnostic: "read imported MCP fixture CRI status: exit status 2", build: true, create: true, remove: true, imported: true},
		{name: "cri-notfound-bad-time", diagnostic: "read imported MCP fixture CRI status: exit status 1", build: true, create: true, remove: true, imported: true},
		{name: "cri-oversized-stderr", diagnostic: "MCP fixture output exceeds", build: true, create: true, imported: true, remove: true},
		{name: "cri-transport", diagnostic: "read imported MCP fixture CRI status: exit status 1", build: true, create: true, remove: true, imported: true},
		{name: "cri-malformed", diagnostic: "imported MCP fixture CRI identity", build: true, create: true, remove: true, imported: true},
		{name: "cri-absent", diagnostic: "imported MCP fixture CRI identity", build: true, create: true, imported: true, remove: true},
		{name: "post-owner-swap", diagnostic: "unverified kind cluster ownership", build: true, create: true, imported: true, remove: true},
		{name: "cancel-status", diagnostic: "read imported MCP fixture CRI status: context canceled", build: true, create: true, imported: true, remove: true},
		{name: "cleanup-error", diagnostic: "delete owned kind cluster", build: true, create: true, imported: true, remove: true, retain: true},
		{name: "cleanup-label-error", diagnostic: "verify cleanup of owned kind cluster", build: true, create: true, imported: true, remove: true, retain: true},
		{name: "cleanup-id-error", diagnostic: "verify absence of MCP fixture node", build: true, create: true, imported: true, remove: true, retain: true},
		{name: "cleanup-id-present", diagnostic: "verify absence of MCP fixture node", build: true, create: true, imported: true, remove: true, retain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, scratch, checkout, socket, docker := mcpFixtureSetup(t, tc.name)
			bin := filepath.Join(tools, "release-floor")
			if tc.name == "cri-persistent-miss" || tc.name == "cri-stalls-after-miss" {
				if deadlineTool == "" {
					deadlineTool = buildFloorOverlay(parent, "mcp_fixture.go", "mcpVisibilityTimeout = 10 * time.Second",
						"mcpVisibilityTimeout = 1100 * time.Millisecond")
				}
				bin = deadlineTool
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "mcp-fixture", checkout, socket)
			cmd.Dir = fixture // Deliberately not the trusted checkout.
			cmd.Env = []string{"PATH=" + fixture, "TMPDIR=" + scratch, "DOCKER_HOST=" + docker,
				"HOME=/ambient", "DOCKER_CONFIG=/ambient", "BUILDKIT_HOST=tcp://ambient:1234", "DOCKER_CONTEXT=ambient",
				"DOCKER_AUTH_CONFIG=credential", "HTTPS_PROXY=ambient", "GIT_CONFIG_GLOBAL=/dev/null"}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if tc.diagnostic == "" {
				if err != nil || stderr.Len() != 0 || !strings.Contains(string(stdout), "MCP fixture import observed; owned node disposed") {
					t.Fatalf("expected bounded fixture evidence: %v\nstdout: %s\nstderr: %s", err, stdout, &stderr)
				}
				for _, path := range []string{"expected.tar", "manifest", "config"} {
					data := readMCPTestFile(t, filepath.Join(fixture, path))
					if path == "expected.tar" {
						data = []byte(mcpSHA(data))
					}
					if !bytes.Contains(stdout, data) {
						t.Fatalf("missing %s identity evidence: %s", path, stdout)
					}
				}
				for _, path := range mcpBuildPaths {
					d := mcpSHA(readMCPTestFile(t, filepath.Join(fixture, "checkout", path)))
					if !bytes.Contains(stdout, []byte(path+"="+d)) {
						t.Fatalf("missing build input evidence for %s: %s", path, stdout)
					}
				}
			} else if err == nil || len(stdout) != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Fatalf("expected refusal %q: %v\nstdout: %s\nstderr: %s", tc.diagnostic, err, stdout, &stderr)
			}
			if bytes.Contains(stdout, []byte("PASS a3:")) || stderr.Len() > 4096 || ctx.Err() != nil {
				t.Fatalf("unexpected verdict, diagnostics or deadline: %v\n%s\n%s", ctx.Err(), stdout, &stderr)
			}
			calls := string(readMCPTestFile(t, filepath.Join(fixture, "calls")))
			for stage, want := range map[string]bool{"\tbuild\t": tc.build, "kind\tcreate\t": tc.create,
				"\timport\t": tc.imported, "docker\tcontainer\trm\t": tc.remove} {
				if strings.Contains(calls, stage) != want {
					t.Fatalf("stage %q want %v\n%s", stage, want, calls)
				}
			}
			snapshotQueries := strings.Count(calls, "\tcontainerd\tconfig\tdump\t")
			switch {
			case tc.imported || strings.HasPrefix(tc.name, "snapshotter-"):
				before, _, _ := strings.Cut(calls, "\tcontainerd\tconfig\tdump\t")
				if snapshotQueries != 1 || strings.LastIndex(before, "docker\tcontainer\tinspect\t") <= strings.LastIndex(before, "\tname==") {
					t.Fatalf("want one effective snapshotter read after exact-node recheck and before import, got %d\n%s", snapshotQueries, calls)
				}
			default:
				if snapshotQueries != 0 {
					t.Fatalf("read snapshotter without reaching owned import prerequisite\n%s", calls)
				}
			}
			statusQueries := strings.Count(calls, "\tinspecti\t")
			switch tc.name {
			case "cri-visible-after-miss", "cri-stalls-after-miss":
				if statusQueries != 2 {
					t.Fatalf("want two CRI attempts, got %d\n%s", statusQueries, calls)
				}
			case "cri-persistent-miss":
				if statusQueries < 2 || !strings.Contains(calls, "\t--filter\tid=") {
					t.Fatalf("persistent CRI miss did not retry and prove owned node disposal\n%s", calls)
				}
			default:
				if strings.HasPrefix(tc.name, "cri-") && statusQueries != 1 {
					t.Fatalf("terminal CRI response retried or not read: %d\n%s", statusQueries, calls)
				}
			}
			for _, forbidden := range []string{"docker\timage\t", "docker\tsystem\t", "docker\tnetwork\tcreate\t", "docker\tnetwork\trm\t", "docker\tnetwork\tprune\t", "kind\tload\t", "kind\tdelete\t", "kubectl\t", "helm\t"} {
				if strings.Contains(calls, forbidden) {
					t.Fatalf("forbidden tool call %q\n%s", forbidden, calls)
				}
			}
			entries, err := os.ReadDir(scratch)
			if err != nil || (len(entries) == 1) != tc.retain || len(entries) > 1 {
				t.Fatalf("scratch custody: retained=%v, want %v, err=%v\n%s", entries, tc.retain, err, &stderr)
			}
			if tc.retain {
				dir := filepath.Join(scratch, entries[0].Name())
				for _, file := range []string{"mcp-build-inputs.json", "mcp-fixture.oci.tar"} {
					if info, err := os.Stat(filepath.Join(dir, file)); err != nil || info.Mode().Perm() != 0o600 {
						t.Fatalf("missing private retained evidence %s: %v", file, err)
					}
				}
				if tc.create && len(readMCPTestFile(t, filepath.Join(dir, "owner-token"))) == 0 {
					t.Fatal("lost owner token on unproved disposal")
				}
			}
		})
	}
}

func mcpFixtureSetup(t *testing.T, scenario string) (fixture, scratch, checkout, socket, docker string) {
	t.Helper()
	fixture, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scratch = filepath.Join(fixture, "scratch")
	checkout = filepath.Join(fixture, "checkout")
	for _, dir := range []string{scratch, filepath.Join(checkout, "test", "mcpserver")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range mcpBuildPaths {
		data := readMCPTestFile(t, filepath.Join(repoRoot(t), path))
		if scenario == "oversized-input" && path == "go.sum" {
			data = bytes.Repeat([]byte{'a'}, (1<<20)+1)
		}
		if scenario == "drift-"+filepath.Base(path) {
			data = append(data, '\n')
		}
		writeFloorFile(t, filepath.Join(checkout, path), data, 0o600)
	}
	for _, path := range []string{".dockerignore", "go.work", "test/mcpserver/extra.go", "test/mcpserver/main_test.go", "test/mcpserver/Dockerfile.dockerignore"} {
		writeFloorFile(t, filepath.Join(checkout, path), []byte("must not enter context"), 0o600)
	}
	for _, tool := range []string{"docker", "kind", "buildctl", "helm", "kubectl"} {
		writeFloorFile(t, filepath.Join(fixture, tool), []byte(mcpFixtureTool), 0o700)
	}
	writeFloorFile(t, filepath.Join(fixture, "calls"), nil, 0o600)
	writeFloorFile(t, filepath.Join(fixture, "scenario"), []byte(scenario), 0o600)
	testexe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	writeFloorFile(t, filepath.Join(fixture, "test-executable"), []byte(testexe), 0o600)
	// Keep the sockaddr path short even with Go's long per-test TMPDIR.
	socketDir, err := os.MkdirTemp("/tmp", "a3-mcp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socketDir, err = filepath.EvalSymlinks(socketDir)
	if err != nil {
		t.Fatal(err)
	}
	socket, dockerPath := filepath.Join(socketDir, "buildkit.sock"), filepath.Join(socketDir, "docker.sock")
	for _, path := range []string{socket, dockerPath} {
		listener, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
	}
	docker = "unix://" + dockerPath
	writeFloorFile(t, filepath.Join(fixture, "socket-path"), []byte(socket), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "docker-socket-path"), []byte(dockerPath), 0o600)
	switch scenario {
	case "relative-root":
		checkout = "checkout"
	case "symlink-root":
		link := filepath.Join(fixture, "link")
		if err := os.Symlink(checkout, link); err != nil {
			t.Fatal(err)
		}
		checkout = link
	case "symlink-parent", "symlink-input", "missing-input":
		path := filepath.Join(checkout, "go.mod")
		if scenario == "symlink-parent" {
			path = filepath.Join(checkout, "test")
		}
		if scenario == "missing-input" {
			path = filepath.Join(checkout, "go.sum")
		}
		if err := os.Rename(path, path+"-real"); err != nil {
			t.Fatal(err)
		}
		if scenario != "missing-input" {
			if err := os.Symlink(filepath.Base(path)+"-real", path); err != nil {
				t.Fatal(err)
			}
		}
	case "docker-unset":
		docker = ""
	case "docker-noncanonical":
		docker = "unix://" + filepath.Dir(dockerPath) + "/../" + filepath.Base(filepath.Dir(dockerPath)) + "/docker.sock"
	case "socket-alias":
		socket = dockerPath
	case "bad-socket":
		socket = "tcp://ambient:1234"
	case "not-a-socket":
		socket = filepath.Join(fixture, "scenario")
	}
	return fixture, scratch, checkout, socket, docker
}

func readMCPTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
