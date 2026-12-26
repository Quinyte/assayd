#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Shared install helpers for hack/e2e.sh and hack/quickstart.sh.
#
# This file is SOURCED, not executed. It assumes the caller has set:
#   - KUBECONFIG (the caller's private kubeconfig file)
#   - GWAPI_VERSION (Gateway API version)
#   - AGW_VERSION (agentgateway version)
#   - GATEWAY_NS (the namespace for the Gateway)
#   - set -euo pipefail
#
# It provides:
#   - install_gwapi_and_agw: installs Gateway API CRDs and agentgateway
#   - preload_agw_images: pulls agentgateway images and imports them into a cluster
#   - wait_gateway_ready: waits for a Gateway to be programmed and its data plane up
#   - apply_crds: applies the CRDs from charts/assayd/crds/
#   - build_operator_image: builds the operator image
#   - kind_load_operator: loads the operator image into a kind cluster

# The one place these are pinned. A caller may override them from the
# environment; scripts that source this file must not set their own defaults,
# or the two copies drift (e2e once ran 1.5.0 while claiming 1.8.1).
: "${GWAPI_VERSION:=v1.7.1}"
: "${AGW_VERSION:=1.8.1}"
: "${GATEWAY_NS:=assayd-gateway}"

# install_gwapi_and_agw: installs Gateway API CRDs and agentgateway.
# Requires: GWAPI_VERSION, AGW_VERSION, KUBECONFIG set.
install_gwapi_and_agw() {
  echo "==> installing Gateway API ${GWAPI_VERSION} + agentgateway ${AGW_VERSION}"
  kubectl --kubeconfig "${KUBECONFIG:?set private kubeconfig}" --request-timeout=60s apply -f "https://github.com/kubernetes-sigs/gateway-api/releases/download/${GWAPI_VERSION}/standard-install.yaml" >/dev/null
  helm --kubeconfig "${KUBECONFIG}" upgrade --install agentgateway-crds \
    oci://ghcr.io/agentgateway/charts/agentgateway-crds --version "${AGW_VERSION}" \
    -n agentgateway --create-namespace >/dev/null
  helm --kubeconfig "${KUBECONFIG}" upgrade --install agentgateway \
    oci://ghcr.io/agentgateway/charts/agentgateway --version "${AGW_VERSION}" \
    -n agentgateway --wait --timeout 5m >/dev/null
}

# preload_agw_images: pulls agentgateway images on the host and imports them
# into the cluster. This avoids slow pulls from inside a fresh k3d/kind node.
#
# Arguments:
#   $1 - distro: "k3d" or "kind"
#   $2 - cluster name
# Requires: AGW_VERSION, KUBECONFIG set.
preload_agw_images() {
  local distro="$1"
  local cluster="$2"
  local agw_arch agw_tar agw_img agw_err

  agw_arch="$(docker version --format '{{.Server.Arch}}' 2>/dev/null || echo amd64)"
  agw_tar="$(mktemp "${TMPDIR:-/tmp}/assayd-agw.XXXXXX")"

  for agw_img in "cr.agentgateway.dev/controller:v${AGW_VERSION}" "cr.agentgateway.dev/agentgateway:v${AGW_VERSION}"; do
    if ! agw_err="$(docker pull -q --platform "linux/${agw_arch}" "${agw_img}" 2>&1)"; then
      echo "WARNING: could not pull ${agw_img} on the host (${agw_err##*$'\n'}); the node will pull it" >&2
      continue
    fi
    # Docker's `save` may or may not support --platform; try both.
    docker save --platform "linux/${agw_arch}" -o "${agw_tar}" "${agw_img}" >/dev/null 2>&1 \
      || docker save -o "${agw_tar}" "${agw_img}" >/dev/null 2>&1 || true

    case "${distro}" in
      k3d)
        agw_err="$(k3d image import "${agw_tar}" -c "${cluster}" 2>&1)" || true
        if ! docker exec "k3d-${cluster}-server-0" crictl inspecti "${agw_img}" >/dev/null 2>&1; then
          echo "WARNING: ${agw_img} is not on the node after import ($(printf '%s' "${agw_err}" | grep -iE 'erro|fail' | tail -1)); the node will pull it" >&2
        fi
        ;;
      kind)
        if ! agw_err="$(kind load image-archive "${agw_tar}" --name "${cluster}" 2>&1)"; then
          echo "WARNING: could not load ${agw_img} into kind (${agw_err##*$'\n'}); the node will pull it" >&2
        fi
        ;;
    esac
  done
  rm -f "${agw_tar}"
}

# wait_gateway_ready: waits for a Gateway to be programmed and its data plane up.
# Arguments:
#   $1 - gateway name
#   $2 - gateway namespace (optional, defaults to GATEWAY_NS)
wait_gateway_ready() {
  local gw_name="$1"
  local gw_ns="${2:-${GATEWAY_NS}}"

  echo "==> waiting for Gateway ${gw_ns}/${gw_name} to be programmed"
  kubectl --kubeconfig "${KUBECONFIG:?set private kubeconfig}" -n "${gw_ns}" wait --for=condition=Programmed "gateway/${gw_name}" --timeout=180s >/dev/null
  # Programmed is NOT enough: the Service may have zero endpoints. Wait for the
  # data plane the Service routes to. Programmed does not mean the controller
  # has created that Deployment yet: CI saw `rollout status` fail NotFound
  # straight after Programmed (PR #309, upgrade (kind)). So wait, bounded, for
  # the Deployment to exist first, and say so if it never does.
  local deadline=$((SECONDS + 120))
  until kubectl --kubeconfig "${KUBECONFIG:?set private kubeconfig}" -n "${gw_ns}" get "deploy/${gw_name}" >/dev/null 2>&1; do
    if [ "${SECONDS}" -ge "${deadline}" ]; then
      echo "ERROR: Gateway ${gw_ns}/${gw_name} is Programmed, but its data-plane Deployment ${gw_ns}/${gw_name} did not appear within 120s" >&2
      return 1
    fi
    sleep 2
  done
  kubectl --kubeconfig "${KUBECONFIG:?set private kubeconfig}" -n "${gw_ns}" rollout status "deploy/${gw_name}" --timeout=600s >/dev/null
}

# apply_crds: applies the CRDs from charts/assayd/crds/ using server-side apply.
# This ensures a reused cluster gets the current CRD schema.
apply_crds() {
  local crd_dir="${1:-charts/assayd/crds/}"
  echo "==> applying CRDs from ${crd_dir}"
  kubectl apply --server-side --force-conflicts -f "${crd_dir}" >/dev/null
}

# build_operator_image: builds the operator Docker image.
# Arguments:
#   $1 - image name:tag
build_operator_image() {
  local image="$1"
  echo "==> building the operator image: ${image}"
  docker build ${DOCKER_BUILD_NETWORK:+--network "${DOCKER_BUILD_NETWORK}"} \
    -t "${image}" -f Dockerfile .
}

# kind_load_operator: loads the operator image into a kind cluster.
# Arguments:
#   $1 - image name:tag
#   $2 - cluster name
kind_load_operator() {
  local image="$1"
  local cluster="$2"
  echo "==> loading ${image} into kind cluster ${cluster}"
  kind load docker-image "${image}" --name "${cluster}"
}

# k3d_load_operator: loads the operator image into a k3d cluster.
# Arguments:
#   $1 - image name:tag
#   $2 - cluster name
k3d_load_operator() {
  local image="$1"
  local cluster="$2"
  echo "==> loading ${image} into k3d cluster ${cluster}"
  k3d image import "${image}" -c "${cluster}"
}

# assert_server_minor prints the current context's Kubernetes version and, when
# its argument (a minor such as 1.33) is non-empty, fails unless the server
# runs that minor. hack/e2e.sh calls it with EXPECT_SERVER_MINOR, so CI's
# floor lane (ADR-0037) and its 1.37 lane cannot report a pass measured on
# another version.
assert_server_minor() {
  local want="$1"
  local raw got
  if ! raw="$(kubectl get --raw /version 2>&1)"; then
    if [ -z "${want}" ]; then
      echo "WARNING: could not read the server version (${raw}); continuing, since no minor is required" >&2
      return 0
    fi
    echo "ERROR: could not read the server version to check it is ${want}.x: ${raw}" >&2
    return 1
  fi
  got="$(printf '%s\n' "${raw}" | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p')"
  echo "==> the cluster runs Kubernetes ${got:-<unknown>}"
  [ -z "${want}" ] && return 0
  case "${got}" in
  "v${want}".*) return 0 ;;
  esac
  echo "ERROR: expected Kubernetes ${want}.x, but the cluster runs ${got:-<unknown>}." >&2
  return 1
}
