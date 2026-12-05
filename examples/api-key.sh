#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Generates a random API key, writes a labelled ConfigMap of sha256 hashes to
# the agent's RUN namespace, and prints the key with a ready curl command. The
# key is never written to disk — only its hash is stored.
#
# Usage: ./api-key.sh --context <context> --namespace <namespace> --agent <name> [--gateway-url <url>]
#
# The ConfigMap is what agentgateway reads for API-key authentication (design
# 03 §3.4.4). It must be in the RUN namespace (assayd-run-<agent-namespace>),
# not the Agent's namespace. It carries the product's label
# `assayd.dev/api-keys: "true"`, which every emitted `-auth` policy selects.
# Each entry is JSON:
#   {"keyHash":"sha256:<hex>","metadata":{"group":"<agent-namespace>"}}
# where the group must match the agent's namespace for the caller to be
# admitted (design 03's group authorization).
#
# The script never uses the ambient kube context (AGENTS.md rule). It refuses
# to run without an explicit --context.
#
# ADMISSION: on stock kind the admin identity is `kubernetes-admin` in group
# `kubeadm:cluster-admins`, not system:masters, so the chart's assayd-api-keys
# admission policy denies the write. The install must list the writer:
#   --set admission.apiKeyWriters.groups='{kubeadm:cluster-admins}'
# (or add users). hack/quickstart.sh (#193) will set this.

set -euo pipefail

# Check for required external tools before any other work.
for tool in kubectl openssl jq; do
  if ! command -v "$tool" &>/dev/null; then
    echo "error: $tool is required but not found in PATH." >&2
    exit 1
  fi
done

usage() {
  cat >&2 <<EOF
Usage: $0 --context <context> --namespace <namespace> --agent <name> [--gateway-url <url>]

  --context      REQUIRED. The kubectl context to use.
  --namespace    REQUIRED. The namespace where the Agent CR lives.
  --agent        REQUIRED. The Agent name (to read its HTTPRoute hostname).
  --gateway-url  Optional. The gateway URL for the curl example (default: http://localhost:8080).
EOF
  exit 1
}

CONTEXT=""
NAMESPACE=""
AGENT=""
GATEWAY_URL="http://localhost:8080"

while [[ $# -gt 0 ]]; do
  case $1 in
    --context)
      CONTEXT="$2"
      shift 2
      ;;
    --namespace)
      NAMESPACE="$2"
      shift 2
      ;;
    --agent)
      AGENT="$2"
      shift 2
      ;;
    --gateway-url)
      GATEWAY_URL="$2"
      shift 2
      ;;
    -h|--help)
      usage
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage
      ;;
  esac
done

if [[ -z "$CONTEXT" ]]; then
  echo "error: --context is required. This script never uses the ambient kube context." >&2
  exit 1
fi

if [[ -z "$NAMESPACE" ]]; then
  echo "error: --namespace is required." >&2
  exit 1
fi

if [[ -z "$AGENT" ]]; then
  echo "error: --agent is required." >&2
  exit 1
fi

# The run namespace where workloads and policies live (design 02 A42).
RUN_NAMESPACE="assayd-run-${NAMESPACE}"

# Generate a random key (32 bytes, hex-encoded = 64 characters).
KEY=$(openssl rand -hex 32)

# Compute the sha256 hash in the format agentgateway expects: sha256:<hex>.
HASH="sha256:$(echo -n "$KEY" | openssl dgst -sha256 | awk '{print $NF}')"

# The entry JSON: keyHash and metadata.group matching the AGENT's namespace
# (not the run namespace). The entry value must be a JSON string.
ENTRY_JSON=$(printf '{"keyHash":"%s","metadata":{"group":"%s"}}' "$HASH" "$NAMESPACE")

# A unique entry name based on the first 8 hex of the hash.
ENTRY_NAME="key-${HASH:7:8}"

# The ConfigMap name. Multiple runs append entries rather than overwriting, so
# the same key set can hold several keys.
CONFIGMAP_NAME="assayd-api-keys"

# Check if the ConfigMap exists in the RUN namespace.
if kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" get configmap "$CONFIGMAP_NAME" &>/dev/null; then
  # Patch to add the new entry. The entry value must be JSON-encoded as a string.
  kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" patch configmap "$CONFIGMAP_NAME" \
    --type merge -p "{\"data\":{\"$ENTRY_NAME\":$(printf '%s' "$ENTRY_JSON" | jq -Rs .)}}"
  echo "Added key to existing ConfigMap $CONFIGMAP_NAME in $RUN_NAMESPACE"
else
  # Create a new ConfigMap with the label agentgateway requires.
  kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" create configmap "$CONFIGMAP_NAME" \
    --from-literal="$ENTRY_NAME=$ENTRY_JSON"
  kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" label configmap "$CONFIGMAP_NAME" \
    assayd.dev/api-keys=true
  echo "Created ConfigMap $CONFIGMAP_NAME with the assayd.dev/api-keys=true label in $RUN_NAMESPACE"
fi

# Read the hostname from the emitted HTTPRoute (the route name is <agent>-serving).
HOST=$(kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" get httproute "${AGENT}-serving" \
  -o jsonpath='{.spec.hostnames[0]}' 2>/dev/null) || HOST=""

if [[ -z "$HOST" ]]; then
  echo ""
  echo "WARNING: Could not read hostname from HTTPRoute ${AGENT}-serving in $RUN_NAMESPACE."
  echo "         The Agent may not be Ready yet, or the HTTPRoute may not exist."
  echo "         Wait for the Agent to be Ready, then read the hostname with:"
  echo "         kubectl --context $CONTEXT -n $RUN_NAMESPACE get httproute ${AGENT}-serving -o jsonpath='{.spec.hostnames[0]}'"
  HOST="<hostname-from-httproute>"
fi

echo ""
echo "API Key (save this — it is not stored anywhere):"
echo "  $KEY"
echo ""
echo "Example curl command to call the ${AGENT} agent through the gateway:"
echo "  curl -X POST '${GATEWAY_URL}/message:send' \\"
echo "    -H 'Content-Type: application/json' \\"
echo "    -H 'Host: ${HOST}' \\"
echo "    -H 'A2A-Version: 1.0' \\"
echo "    -H 'Authorization: Bearer $KEY' \\"
echo "    -d '{\"message\":{\"messageId\":\"1\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"hello\"}]}}'"
echo ""
echo "To clean up:"
echo "  kubectl --context $CONTEXT -n $RUN_NAMESPACE delete configmap $CONFIGMAP_NAME"
