// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const floorToolStub = `#!/bin/bash
set -euo pipefail
fixture=${0%/*}
tool=${0##*/}
scenario=$(<"$fixture/scenario")
printf '%s\t' "$tool" "$@" >> "$fixture/calls"
printf '\n' >> "$fixture/calls"
# Bash 3.2 does not exit on a failed standalone [[ ]] with set -e.
[[ "$KUBECONFIG" != /ambient-kubeconfig && "$HOME" != /ambient-home && "$DOCKER_CONFIG" != /ambient-docker ]] || exit 64
[[ "$HELM_REGISTRY_CONFIG" != /ambient-registry && ! -e "$HELM_REGISTRY_CONFIG" ]] || exit 64
[[ -z "${GH_TOKEN+x}${DOCKER_AUTH_CONFIG+x}${DOCKER_CONTEXT+x}${HELM_DRIVER+x}${HELM_KUBEAPISERVER+x}${HTTPS_PROXY+x}" ]] || exit 64
[[ "$DOCKER_HOST" == unix:///fixture/docker.sock && "$KIND_EXPERIMENTAL_PROVIDER" == docker ]] || exit 64
[[ -L "$PATH/docker" && "$PATH" != "$fixture" && ! -x "$PATH/docker-credential-secret" ]] || exit 64
[[ "$DOCKER_CONFIG" == "${KUBECONFIG%/*}/docker" && "$HELM_REGISTRY_CONFIG" == "${KUBECONFIG%/*}/registry.json" ]] || exit 64
cluster=${KUBECONFIG%/*}
cluster=${cluster##*/}
cluster=${cluster%.*}
if [[ "$tool" == kubectl ]]; then
  [[ "$1" == --kubeconfig && "$2" == "$KUBECONFIG" && "$3" == --context && "$4" == "kind-$cluster" && -s "$KUBECONFIG" ]] || exit 64
fi
if [[ "$tool" == helm && "$1" == --kube-context ]]; then
  [[ "$2" == "kind-$cluster" && -s "$KUBECONFIG" ]] || exit 64
fi
owned_id=$(printf 'a%.0s' {1..64})
foreign_id=$(printf 'b%.0s' {1..64})
replace_archive() {
  local target="$fixture/verified/oci/by-digest/assayd archive.tgz"
  (umask 077; /bin/cp "$fixture/replacement.tgz" "$target.swap")
  /bin/mv "$target.swap" "$target"
}
phase=before
[[ ! -f "$fixture/attempted" ]] || phase=after
case "$tool $*" in
  'kind version')
    if [[ "$scenario" == archive-swap-before-show ]]; then replace_archive; fi
    if [[ "$scenario" == wrong-kind ]]; then printf 'kind v0.33.0 go1.27.0 linux/amd64\n'; else printf 'kind v0.31.0 go1.25.5 linux/amd64\n'; fi ;;
  'helm version '*)
    case "$scenario" in wrong-helm) printf 'v4.3.3' ;; *) printf 'v3.19.4' ;; esac ;;
  'helm show crds '*)
    case "$scenario" in
      crd-show-fail) exit 1 ;;
      no-inventory) exit 0 ;;
      bad-inventory) printf 'apiVersion: [broken\n'; exit 0 ;;
      foreign-inventory) groups=(other.dev) ;;
      *) groups=(assayd.dev assayd.dev) ;;
    esac
    names=(agents evalsuites)
    case "$scenario" in
      duplicate-inventory) names=(agents agents) ;;
      inventory-witness) names=(agents otherplural) ;;
    esac
    for i in "${!groups[@]}"; do
      printf '%s\n' '---' 'apiVersion: apiextensions.k8s.io/v1' 'kind: CustomResourceDefinition' 'metadata:' "  name: ${names[$i]}.${groups[$i]}" 'spec:' "  group: ${groups[$i]}" "  names: {plural: ${names[$i]}}"
    done
    if [[ "$scenario" == archive-swap-before-create ]]; then replace_archive; fi ;;
  'kind get clusters')
    printf 'unrelated-cluster\n'
    if [[ -f "$fixture/owned" || "$scenario" == collision ]]; then printf '%s\n' "$cluster"; fi ;;
  'kind create cluster '*)
    [[ "$scenario" != create-fail ]] || exit 2
    case "$scenario" in
      interrupt-create) kill -TERM "$PPID"; /bin/sleep 0.2 ;;
      create-killed) kill -KILL "$$" ;;
      row-killed-during-create) : > "$fixture/owned"; kill -KILL "$PPID"; exec /bin/sleep 15 ;;
      create-collision) : > "$fixture/foreign"; exit 2 ;;
      create-mixed) : > "$fixture/owned"; : > "$fixture/foreign"; exit 2 ;;
      create-residue|create-residue-delete-fail|create-residue-delete-leftover|create-residue-no-proof|create-residue-bad-dest|create-residue-bad-label|create-residue-bad-role|create-residue-bad-kind|create-residue-rw|create-residue-bad-inspect|create-residue-bad-list|create-residue-bad-id|create-residue-inspect-missing|create-residue-inspect-wrong-id)
        : > "$fixture/owned"; exit 2 ;;
    esac
    if [[ "$scenario" == public-config ]]; then umask 022; else umask 077; fi
    printf 'private kind config\n' > "$KUBECONFIG"
    : > "$fixture/owned"
    if [[ "$scenario" == create-success-mixed ]]; then : > "$fixture/foreign"; fi ;;
  'docker container ls '*)
    [[ "$*" == "container ls --all --quiet --no-trunc --filter label=io.x-k8s.kind.cluster=$cluster" ]] || exit 65
    [[ "$scenario" != create-residue-bad-list ]] || exit 2
    if [[ "$scenario" == delete-read-fail && -f "$fixture/removed" ]]; then exit 2; fi
    if [[ -f "$fixture/owned" ]]; then
      if [[ "$scenario" == create-residue-bad-id ]]; then printf '%s\n' "${owned_id:0:12}"; else printf '%s\n' "$owned_id"; fi
    fi
    if [[ -f "$fixture/foreign" ]]; then printf '%s\n' "$foreign_id"; fi ;;
  'docker container inspect '*)
    shift 2
    [[ "$scenario" != create-residue-bad-inspect ]] || exit 2
    config=$(<"$HOME/kind.yaml")
    [[ "$config" == *"hostPath: \"$HOME/owner-token\""* && "$config" == *'containerPath: "/a3-floor-owner"'* && "$config" == *'readOnly: true'* && -f "$HOME/owner-token" ]] || exit 65
    if [[ "$scenario" == create-residue-inspect-missing ]]; then printf '[]\n'; exit 0; fi
    printf '['
    sep=''
    for id; do
      src="$HOME/owner-token" dst=/a3-floor-owner cl="$cluster" rw=false role=control-plane type=bind
      if [[ "$id" == "$foreign_id" || "$scenario" == create-residue-no-proof ]]; then src="$HOME/not-owned"; fi
      if [[ "$scenario" == create-residue-inspect-wrong-id ]]; then id="$foreign_id"; fi
      if [[ "$scenario" == create-residue-bad-dest ]]; then dst=/not-the-owner; fi
      if [[ "$scenario" == create-residue-bad-label ]]; then cl=unrelated-cluster; fi
      if [[ "$scenario" == create-residue-rw ]]; then rw=true; fi
      if [[ "$scenario" == create-residue-bad-role ]]; then role=worker; fi
      if [[ "$scenario" == create-residue-bad-kind ]]; then type=volume; fi
      printf '%s{"Id":"%s","Config":{"Labels":{"io.x-k8s.kind.cluster":"%s","io.x-k8s.kind.role":"%s"}},"Mounts":[{"Type":"%s","Source":"%s","Destination":"%s","RW":%s}]}' "$sep" "$id" "$cl" "$role" "$type" "$src" "$dst" "$rw"
      sep=,
    done
    printf ']\n' ;;
  'docker container rm '*)
    [[ "$*" == "container rm --force --volumes $owned_id" && -f "$fixture/owned" && ! -f "$fixture/foreign" ]] || exit 65
    case "$scenario" in delete-fail|create-residue-delete-fail) exit 3 ;; delete-leftover|create-residue-delete-leftover) ;; *) /bin/rm "$fixture/owned"; : > "$fixture/removed" ;; esac ;;
  'kind delete cluster '*) /bin/rm -f "$fixture/owned" "$fixture/foreign" ;;
  'kubectl '*'/version')
    case "$scenario" in
      version-read-fail) exit 2 ;;
      wrong-version) printf '{"gitVersion":"v1.33.7"}\n' ;;
      *) printf '{"gitVersion":"v1.32.11"}\n' ;;
    esac ;;
  'kubectl '*'/readyz')
    if [[ "$scenario" == archive-swap-before-install ]]; then replace_archive; fi
    case "$scenario" in api-not-ready) exit 1 ;; api-bad-body) printf 'still starting' ;; *) printf 'ok' ;; esac ;;
  'kubectl '*' wait '*)
    [[ "$scenario" != node-not-ready ]] || exit 1 ;;
  'helm '*' list '*)
    case "$phase:$scenario" in
      before:dirty-release|after:post-release) printf '[{"name":"assayd","status":"failed"}]\n' ;;
      before:helm-baseline-fail|after:helm-post-fail) printf '[]\n'; exit 1 ;;
      after:helm-post-invalid) printf 'null\n' ;;
      *) printf '[]\n' ;;
    esac ;;
  'kubectl '*'/apis/apiextensions.k8s.io/v1/customresourcedefinitions')
    crds=''
    case "$phase:$scenario" in
      before:crd-baseline-fail|after:crd-post-fail) printf '{"kind":"CustomResourceDefinitionList","items":[]}'; exit 2 ;;
      after:crd-post-invalid) printf '{"kind":"Status","items":[]}'; exit 0 ;;
      before:preinstalled-crd) crds='{"metadata":{"name":"agents.assayd.dev"}}' ;;
      before:changed-unrelated|before:witness) crds='{"metadata":{"name":"things.other.dev"}}' ;;
      after:missing-crd) crds='{"metadata":{"name":"agents.assayd.dev"}}' ;;
      after:*)
        crds='{"metadata":{"name":"agents.assayd.dev"}},{"metadata":{"name":"evalsuites.assayd.dev"}}'
        case "$scenario" in
          extra-crd) crds+=',{"metadata":{"name":"unexpected.other.dev"}}' ;;
          extra-assayd-crd) crds+=',{"metadata":{"name":"unexpected.assayd.dev"}}' ;;
          duplicate-crd) crds+=',{"metadata":{"name":"agents.assayd.dev"}}' ;;
          witness) crds+=',{"metadata":{"name":"things.other.dev"}}' ;;
          inventory-witness) crds='{"metadata":{"name":"agents.assayd.dev"}},{"metadata":{"name":"otherplural.assayd.dev"}}' ;;
        esac ;;
    esac
    printf '{"kind":"CustomResourceDefinitionList","items":[%s]}\n' "$crds" ;;
  'kubectl '*' get '*)
    objects='{"kind":"Namespace","metadata":{"name":"default"}},{"kind":"Deployment","metadata":{"name":"coredns","namespace":"kube-system"}}'
    case "$phase:$scenario" in
      before:object-baseline-fail|after:object-post-fail) printf '{"kind":"List","items":[]}'; exit 2 ;;
      after:object-post-invalid) printf '{"kind":"List","items":null}'; exit 0 ;;
      before:no-default-namespace) objects='{"kind":"Namespace","metadata":{"name":"kube-system"}}' ;;
      before:dirty-helm-secret|after:post-helm-secret) objects+=',{"kind":"Secret","type":"helm.sh/release.v1","metadata":{"name":"sh.helm.release.v1.assayd.v1","namespace":"outside-default","labels":{"owner":"helm","name":"assayd","status":"unknown"}}}' ;;
      before:dirty-helm-secret-wrong-label|after:post-helm-secret-wrong-label) objects+=',{"kind":"Secret","type":"helm.sh/release.v1","metadata":{"name":"sh.helm.release.v1.assayd.v2","namespace":"outside-default","labels":{"owner":"helm","name":"other","status":"unknown"}}}' ;;
      before:dirty-helm-secret-no-labels|after:post-helm-secret-no-labels) objects+=',{"kind":"Secret","type":"helm.sh/release.v1","metadata":{"name":"sh.helm.release.v1.assayd.v3","namespace":"outside-default"}}' ;;
      before:witness|after:witness)
        objects+=',{"kind":"Secret","type":"helm.sh/release.v1","metadata":{"name":"sh.helm.release.v1.other.v1","namespace":"kube-system","labels":{"owner":"helm","name":"other","status":"unknown"}}}'
        objects+=',{"kind":"Secret","type":"Opaque","metadata":{"name":"sh.helm.release.v1.assayd.v1","namespace":"kube-system","labels":{"owner":"helm","name":"assayd"}}}'
        objects+=',{"kind":"Secret","type":"helm.sh/release.v1","metadata":{"name":"sh.helm.release.v1.assayd.v1.backup","namespace":"kube-system","labels":{"owner":"helm","name":"assayd"}}}' ;;
      before:dirty-namespace|after:post-namespace) objects+=',{"kind":"Namespace","metadata":{"name":"assayd-system"}}' ;;
      before:dirty-workload|after:post-workload) objects+=',{"kind":"Deployment","metadata":{"name":"other-name","namespace":"default","labels":{"app.kubernetes.io/component":"agent-operator"}}}' ;;
      after:post-instance-label) objects+=',{"kind":"ConfigMap","metadata":{"name":"other-name","namespace":"default","labels":{"app.kubernetes.io/instance":"assayd"}}}' ;;
      after:post-namespaced) objects+=',{"kind":"RoleBinding","metadata":{"name":"assayd-agent-operator-gateway-labels","namespace":"default"}}' ;;
      after:post-cluster-policy) objects+=',{"kind":"ValidatingAdmissionPolicy","metadata":{"name":"assayd-evalsuite-writers"}}' ;;
    esac
    printf '{"kind":"List","items":[%s]}\n' "$objects" ;;
  'helm '*' install '*)
    values=$(<"$9")
    [[ "$values" == $'gateway:\n  enabled: true\n  namespace: assayd-gateway\n  servingUrl: http://assayd.assayd-gateway.svc.cluster.local:8080\n  url: http://assayd.assayd-gateway.svc.cluster.local:8081' ]] || exit 64
    : > "$fixture/attempted"
    refusal='Error: INSTALLATION FAILED: chart requires kubeVersion: >=1.33.0-0 which is incompatible with Kubernetes v1.32.11'
    case "$scenario" in
      successful-install) printf '%s\n' "$refusal" >&2; exit 0 ;;
      different-error) printf 'Error: INSTALLATION FAILED: failed to install CRD: Forbidden\n' >&2; exit 1 ;;
      wrong-floor) printf '%s\n' "${refusal/1.33.0/1.34.0}" >&2; exit 1 ;;
      wrong-diagnostic-version) printf '%s\n' "${refusal/1.32.11/1.32.1}" >&2; exit 1 ;;
      mixed-error) printf 'Unauthorized\n%s\n' "$refusal" >&2; exit 1 ;;
      wrong-stream) printf '%s\n' "$refusal"; exit 1 ;;
      wrong-rc) printf '%s\n' "$refusal" >&2; exit 137 ;;
      *) printf '%s\n' "$refusal" >&2; exit 1 ;;
    esac ;;
  *) printf 'Unexpected %s: %s\n' "$tool" "$*" >&2; exit 65 ;;
esac
`

func TestPublishedFloorRequiresHelmKubeVersionRefusal(t *testing.T) {
	root := repoRoot(t)
	if _, err := os.Stat(filepath.Join(root, "hack/release-floor/main.go")); os.IsNotExist(err) {
		t.Fatal("below-floor verifier did not execute a typed install or produce a below-floor witness: executable is missing")
	}
	dir := t.TempDir()
	buildFloorTool(t, dir, "release-floor")
	bin := filepath.Join(dir, "release-floor")

	for _, tc := range []struct {
		name, diagnostic string
		attempt, cleanup bool
	}{
		{"witness", "", true, true},
		{"unwritable-stdout", "write evidence to stdout", true, true},
		{"inventory-witness", "", true, true},
		{"unknown-row", "usage:", false, false},
		{"remote-docker", "local Docker socket", false, false},
		{"unsafe-bind-path", "not suitable for a kind Docker bind mount", false, false},
		{"recipe-exec", "install recipe", false, false},
		{"recipe-added-flag", "install recipe", false, false},
		{"recipe-extra-step", "install recipe", false, false},
		{"recipe-other-slot", "install recipe", false, false},
		{"recipe-extra-field", "install recipe", false, false},
		{"recipe-wrong-archive", "install recipe", false, false},
		{"archive-symlink", "digest-pulled archive", false, false},
		{"archive-swap", "archive SHA-256 mismatch", false, false},
		{"archive-sha-missing", "missing or invalid archive SHA-256", false, false},
		{"archive-sha-oci", "archive SHA-256 mismatch", false, false},
		{"archive-swap-before-show", "archive SHA-256 mismatch", false, false},
		{"archive-swap-before-create", "archive SHA-256 mismatch", false, false},
		{"archive-swap-before-install", "archive SHA-256 mismatch", false, true},
		{"record-untrusted", "release provenance", false, false},
		{"handoff-public", "private consumer.json", false, false},
		{"wrong-helm", "expected Helm v3.19.4", false, false},
		{"wrong-kind", "expected kind v0.31.0", false, false},
		{"crd-show-fail", "read bundled CRDs", false, false},
		{"no-inventory", "bundled CRD inventory", false, false},
		{"bad-inventory", "bundled CRD inventory", false, false},
		{"duplicate-inventory", "bundled CRD inventory", false, false},
		{"foreign-inventory", "bundled CRD inventory", false, false},
		{"collision", "already exists", false, false},
		{"create-fail", "create kind cluster", false, false},
		{"create-residue", "create kind cluster", false, true},
		{"create-residue-delete-fail", "delete owned kind cluster", false, true},
		{"create-residue-delete-leftover", "owned kind cluster still exists", false, true},
		{"create-collision", "unverified kind cluster ownership", false, false},
		{"create-mixed", "unverified kind cluster ownership", false, false},
		{"create-success-mixed", "unverified kind cluster ownership", false, false},
		{"create-residue-no-proof", "unverified kind cluster ownership", false, false},
		{"create-residue-bad-dest", "unverified kind cluster ownership", false, false},
		{"create-residue-bad-label", "unverified kind cluster ownership", false, false},
		{"create-residue-bad-role", "unverified kind cluster ownership", false, false},
		{"create-residue-bad-kind", "unverified kind cluster ownership", false, false},
		{"create-residue-bad-id", "invalid container ID list", false, false},
		{"create-residue-inspect-missing", "unverified kind cluster ownership", false, false},
		{"create-residue-inspect-wrong-id", "unverified kind cluster ownership", false, false},
		{"create-residue-rw", "unverified kind cluster ownership", false, false},
		{"create-residue-bad-inspect", "inspect kind cluster containers", false, false},
		{"create-residue-bad-list", "list kind cluster containers", false, false},
		{"interrupt-create", "context canceled", false, true},
		{"public-config", "did not create a private kubeconfig", false, true},
		{"version-read-fail", "read Kubernetes version", false, true},
		{"wrong-version", "expected Kubernetes v1.32.11", false, true},
		{"api-not-ready", "API readiness", false, true},
		{"api-bad-body", "API readiness", false, true},
		{"node-not-ready", "Ready node", false, true},
		{"dirty-release", "before install: assayd Helm release", false, true},
		{"dirty-helm-secret", "before install: found assayd Helm storage Secret", false, true},
		{"dirty-helm-secret-wrong-label", "before install: found assayd Helm storage Secret outside-default/sh.helm.release.v1.assayd.v2", false, true},
		{"dirty-helm-secret-no-labels", "before install: found assayd Helm storage Secret outside-default/sh.helm.release.v1.assayd.v3", false, true},
		{"helm-baseline-fail", "before install: read Helm releases", false, true},
		{"dirty-namespace", "before install: found assayd Namespace", false, true},
		{"no-default-namespace", "expected default release namespace", false, true},
		{"dirty-workload", "before install: found assayd Deployment", false, true},
		{"object-baseline-fail", "before install: read Kubernetes objects", false, true},
		{"crd-baseline-fail", "before install: read live CRDs", false, true},
		{"preinstalled-crd", "pre-existing assayd CRD", false, true},
		{"successful-install", "unexpected success from Helm install", true, true},
		{"different-error", "not the exact kubeVersion refusal", true, true},
		{"wrong-floor", "not the exact kubeVersion refusal", true, true},
		{"wrong-diagnostic-version", "not the exact kubeVersion refusal", true, true},
		{"mixed-error", "not the exact kubeVersion refusal", true, true},
		{"wrong-stream", "not the exact kubeVersion refusal", true, true},
		{"wrong-rc", "not the exact kubeVersion refusal", true, true},
		{"post-release", "after install: assayd Helm release", true, true},
		{"post-helm-secret", "after install: found assayd Helm storage Secret", true, true},
		{"post-helm-secret-wrong-label", "after install: found assayd Helm storage Secret outside-default/sh.helm.release.v1.assayd.v2", true, true},
		{"post-helm-secret-no-labels", "after install: found assayd Helm storage Secret outside-default/sh.helm.release.v1.assayd.v3", true, true},
		{"helm-post-fail", "after install: read Helm releases", true, true},
		{"helm-post-invalid", "after install: invalid Helm release list", true, true},
		{"post-namespace", "after install: found assayd Namespace", true, true},
		{"post-workload", "after install: found assayd Deployment", true, true},
		{"post-namespaced", "after install: found assayd RoleBinding", true, true},
		{"post-cluster-policy", "after install: found assayd ValidatingAdmissionPolicy", true, true},
		{"post-instance-label", "after install: found assayd ConfigMap", true, true},
		{"object-post-fail", "after install: read Kubernetes objects", true, true},
		{"object-post-invalid", "after install: invalid Kubernetes object list", true, true},
		{"crd-post-fail", "after install: read live CRDs", true, true},
		{"crd-post-invalid", "after install: invalid live CRD list", true, true},
		{"missing-crd", "CRD inventory differs", true, true},
		{"extra-crd", "CRD inventory differs", true, true},
		{"extra-assayd-crd", "CRD inventory differs", true, true},
		{"changed-unrelated", "CRD inventory differs", true, true},
		{"duplicate-crd", "after install: invalid live CRD list", true, true},
		{"delete-fail", "delete owned kind cluster", true, true},
		{"delete-leftover", "owned kind cluster still exists", true, true},
		{"delete-read-fail", "verify cleanup of owned kind cluster", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"helm", "kind", "kubectl", "docker", "docker-credential-secret"} {
				if err := os.WriteFile(filepath.Join(fixture, tool), []byte(floorToolStub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(fixture, "scenario"), []byte(tc.name), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixture, "calls"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			verified, archive := floorHandoff(t, fixture, tc.name)
			row := "below-floor"
			if tc.name == "unknown-row" {
				row = "floor-smoke"
			}
			cmd := exec.Command(bin, row, verified)
			dockerHost := "unix:///fixture/docker.sock"
			if tc.name == "remote-docker" {
				dockerHost = "tcp://ambient.invalid:2375"
			}
			scratch := fixture
			if tc.name == "unsafe-bind-path" {
				scratch = filepath.Join(fixture, "unsupported:docker-volume-separator")
				if err := os.Mkdir(scratch, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cmd.Env = append(os.Environ(), "PATH="+fixture, "TMPDIR="+scratch,
				"KUBECONFIG=/ambient-kubeconfig", "HOME=/ambient-home", "DOCKER_CONFIG=/ambient-docker", "HELM_REGISTRY_CONFIG=/ambient-registry",
				"DOCKER_HOST="+dockerHost, "GH_TOKEN=secret", "DOCKER_AUTH_CONFIG=secret", "DOCKER_CONTEXT=ambient",
				"HELM_DRIVER=memory", "HELM_KUBEAPISERVER=https://ambient.invalid", "HTTPS_PROXY=https://ambient.invalid")
			var out []byte
			if tc.name == "unwritable-stdout" {
				out, err = runFloorWithReadOnlyStdout(t, cmd)
			} else {
				out, err = cmd.CombinedOutput()
			}
			calls, readErr := os.ReadFile(filepath.Join(fixture, "calls"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.diagnostic == "" {
				wantCRDs := "agents.assayd.dev, evalsuites.assayd.dev"
				if tc.name == "inventory-witness" {
					wantCRDs = "agents.assayd.dev, otherplural.assayd.dev"
				}
				if err != nil || !strings.HasSuffix(string(out), "PASS a3:below-floor\n") || !strings.Contains(string(out), wantCRDs) {
					t.Fatalf("exact refusal and inventory should pass after cleanup: %v\n%s\n%s", err, out, calls)
				}
			} else if err == nil || strings.Contains(string(out), "PASS a3:") || !strings.Contains(string(out), tc.diagnostic) {
				t.Fatalf("expected refusal %q without PASS, got %v\n%s\n%s", tc.diagnostic, err, out, calls)
			}
			if slices.Contains([]string{"archive-swap", "archive-sha-missing", "archive-sha-oci"}, tc.name) && len(calls) != 0 {
				t.Fatalf("invalid handoff reached a tool: %s", calls)
			}
			if tc.name == "archive-swap-before-show" && strings.Contains(string(calls), "helm\tshow\tcrds") {
				t.Fatalf("substituted bytes reached Helm show: %s", calls)
			}
			checkFloorCalls(t, fixture, archive, string(calls), tc.attempt, tc.cleanup, strings.HasPrefix(tc.name, "create-") || tc.cleanup, tc.diagnostic == "")
		})
	}
}

// Pass an actual O_RDONLY file descriptor as stdout. A shell pipe can hide
// the child's exit status or substitute SIGPIPE for a normal write error.
func runFloorWithReadOnlyStdout(t *testing.T, cmd *exec.Cmd) ([]byte, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "read-only-stdout")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	err = cmd.Run()
	if data, readErr := os.ReadFile(path); readErr != nil || len(data) != 0 {
		t.Fatalf("read-only stdout changed: %v: %q", readErr, data)
	}
	return stderr.Bytes(), err
}

func floorHandoff(t *testing.T, fixture, scenario string) (string, string) {
	t.Helper()
	verified := filepath.Join(fixture, "verified")
	archive := filepath.Join(verified, "oci", "by-digest", "assayd archive.tgz")
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		t.Fatal(err)
	}
	archiveFile := archive
	if scenario == "archive-symlink" {
		archiveFile = filepath.Join(fixture, "not-verified.tgz")
		if err := os.Symlink(archiveFile, archive); err != nil {
			t.Fatal(err)
		}
	}
	archiveBytes := floorChart(t, "0.11.0-rc.2")
	if err := os.WriteFile(archiveFile, archiveBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	step := map[string]any{"argv": []string{"helm", "--kube-context", "{CONTEXT}", "install", "assayd", archive,
		"-n", "{RELEASE_NS}", "-f", "{VALUES_FILE}", "--timeout", "5m"}}
	argv := step["argv"].([]string)
	steps := []any{step}
	url := "https://github.com/Quinyte/assayd/releases/tag/v0.11.0-rc.2"
	switch scenario {
	case "recipe-exec":
		argv[0] = "sh"
	case "recipe-added-flag":
		step["argv"] = append(argv, "--skip-crds")
	case "recipe-extra-step":
		steps = append(steps, step)
	case "recipe-other-slot":
		argv[9] = "{STORED_MANIFEST}"
	case "recipe-extra-field":
		step["stdout"] = "{VALUES_FILE}"
	case "recipe-wrong-archive":
		argv[5] = filepath.Join(verified, "oci", "by-tag", "assayd archive.tgz")
	case "record-untrusted":
		url = "https://example.org/"
	}
	handoff := map[string]any{
		"record": map[string]any{"schema": 1, "repository": "Quinyte/assayd", "tag": "v0.11.0-rc.2",
			"commit": strings.Repeat("b", 40), "run_id": "100", "chart_digest": digest, "image_digest": digest},
		"release_url": url, "verified_chart": archive, "image_linux_amd64_digest": digest,
		"archive_sha256": fmt.Sprintf("sha256:%x", sha256.Sum256(archiveBytes)),
		"recipes":        map[string]any{"install": map[string]any{"steps": steps}, "upgrade": map[string]any{"steps": []any{"not this row"}}},
	}
	if scenario == "archive-sha-missing" {
		delete(handoff, "archive_sha256")
	}
	if scenario == "archive-sha-oci" {
		handoff["archive_sha256"] = digest
	}
	data, err := json.Marshal(handoff)
	if err != nil {
		t.Fatal(err)
	}
	mode := os.FileMode(0o600)
	if scenario == "handoff-public" {
		mode = 0o644
	}
	if err := os.WriteFile(filepath.Join(verified, "consumer.json"), data, mode); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(scenario, "archive-swap") {
		replacement := filepath.Join(fixture, "replacement.tgz")
		if err := os.WriteFile(replacement, floorChart(t, "0.7.0"), 0o600); err != nil {
			t.Fatal(err)
		}
		if scenario == "archive-swap" {
			if err := os.Rename(replacement, archive); err != nil {
				t.Fatal(err)
			}
		}
	}
	return verified, archive
}

func floorChart(t *testing.T, version string) []byte {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	data := []byte("apiVersion: v2\nname: assayd\nversion: " + version + "\nkubeVersion: '>=1.33.0-0'\n")
	if err := tw.WriteHeader(&tar.Header{Name: "assayd/Chart.yaml", Mode: 0o644, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func checkFloorCalls(t *testing.T, fixture, archive, log string, attempt, cleanup, create, witness bool) {
	t.Helper()
	var cluster, kubeconfig string
	var installs, deletes, before, after int
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		args := strings.Split(strings.TrimSuffix(line, "\t"), "\t")
		switch {
		case strings.HasPrefix(line, "kind\tcreate\tcluster\t"):
			const pin = "kindest/node:v1.32.11@sha256:5fc52d52a7b9574015299724bd68f183702956aa4a2116ae75a63cb574b35af8"
			if cluster != "" || len(args) != 14 || args[3] != "--name" || !strings.HasPrefix(args[4], "a3-floor-") ||
				args[5] != "--kubeconfig" || !strings.HasPrefix(args[6], fixture+"/") ||
				!reflect.DeepEqual(args[7:], []string{"--image", pin, "--wait", "5m", "--config", filepath.Join(filepath.Dir(args[6]), "kind.yaml"), "--retain"}) {
				t.Fatalf("unbounded kind create argv: %q", line)
			}
			cluster, kubeconfig = args[4], args[6]
		case strings.HasPrefix(line, "kind\tdelete\tcluster\t"):
			t.Fatalf("unscoped kind deletion: %q", args)
		case strings.HasPrefix(line, "docker\tcontainer\trm\t"):
			deletes++
			if !reflect.DeepEqual(args, []string{"docker", "container", "rm", "--force", "--volumes", strings.Repeat("a", 64)}) {
				t.Fatalf("cleanup did not target only the created kind cluster: %q", args)
			}
		case strings.Contains(line, "\tinstall\t"):
			installs++
			want := []string{"helm", "--kube-context", "kind-" + cluster, "install", "assayd", archive,
				"-n", "default", "-f", filepath.Join(filepath.Dir(kubeconfig), "values.yaml"), "--timeout", "5m"}
			if !reflect.DeepEqual(args, want) {
				t.Fatalf("not the exact typed install argv\ngot  %q\nwant %q", args, want)
			}
		case strings.HasPrefix(line, "helm\tshow\tcrds\t"):
			if !reflect.DeepEqual(args, []string{"helm", "show", "crds", archive}) {
				t.Fatalf("did not read the CRD inventory from the verified archive: %q", args)
			}
		case strings.Contains(line, "\tlist\t") || strings.Contains(line, "\tget\t") && strings.HasPrefix(line, "kubectl\t") &&
			!strings.HasSuffix(line, "\t/version\t") && !strings.HasSuffix(line, "\t/readyz\t"):
			if args[0] == "helm" {
				want := []string{"helm", "--kube-context", "kind-" + cluster, "list", "--all-namespaces", "--all", "--filter", "^assayd$", "-o", "json"}
				if !reflect.DeepEqual(args, want) {
					t.Fatalf("did not list all states and namespaces for the assayd release: %q", args)
				}
			} else if args[7] != "--raw" {
				kinds := strings.Split(args[7], ",")
				for _, want := range []string{"namespaces", "deployments.apps", "pods", "secrets", "rolebindings.rbac.authorization.k8s.io", "validatingadmissionpolicies.admissionregistration.k8s.io"} {
					if !slices.Contains(kinds, want) || !reflect.DeepEqual(args[8:], []string{"-A", "-o", "json"}) {
						t.Fatalf("did not list %s across namespaces: %q", want, args)
					}
				}
			}
			if installs == 0 {
				before++
			} else {
				after++
			}
		}
	}
	if installs != boolCount(attempt) || deletes != boolCount(cleanup) || (cluster != "") != create || witness && (before != 3 || after != 3) {
		t.Fatalf("wrong transition: installs=%d creates=%q deletes=%d baseline reads=%d post reads=%d:\n%s",
			installs, cluster, deletes, before, after, log)
	}
	if witness {
		if _, err := os.Stat(filepath.Dir(kubeconfig)); !os.IsNotExist(err) {
			t.Fatalf("private runner state was not removed: %v", err)
		}
	}
}

func boolCount(v bool) int {
	if v {
		return 1
	}
	return 0
}
