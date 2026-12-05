#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 Quinyte
# SPDX-License-Identifier: Apache-2.0
#
# Generates a random API key, writes a labelled ConfigMap of sha256 hashes to
# the agent's namespace, and prints the key with a ready curl command. The key
# is never written to disk — only its hash is stored.
#
# Usage: ./api-key.sh --context <context> --namespace <namespace> [--gateway-url <url>]
#
# The ConfigMap is what agentgateway reads for API-key authentication (design
# 03 §3.4.4). It carries the product's label `assayd.dev/api-keys: "true"`,
# which every emitted `-auth` policy selects. Each entry is JSON:
#   {"keyHash":"sha256:<hex>","metadata":{"group":"<namespace>"}}
# where the group must match the agent's namespace for the caller to be
# admitted (design 03's group authorization).
#
# The script never uses the ambient kube context (AGENTS.md rule). It refuses
# to run without an explicit --context.

set -euo pipefail

usage() {
  cat >&2 <<EOF
Usage: $0 --context <context> --namespace <namespace> [--gateway-url <url>]

  --context      REQUIRED. The kubectl context to use.
  --namespace    REQUIRED. The namespace where the Agent runs.
  --gateway-url  Optional. The gateway URL for the curl example (default: http://localhost:8080).
EOF
  exit 1
}

CONTEXT=""
NAMESPACE=""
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

# Generate a random key (32 bytes, hex-encoded = 64 characters).
KEY=$(openssl rand -hex 32)

# Compute the sha256 hash in the format agentgateway expects: sha256:<hex>.
HASH="sha256:$(echo -n "$KEY" | openssl dgst -sha256 | awk '{print $NF}')"

# The entry JSON: keyHash and metadata.group matching the namespace.
ENTRY=$(printf '{"keyHash":"%s","metadata":{"group":"%s"}}' "$HASH" "$NAMESPACE")

# A unique entry name based on the first 8 hex of the hash.
ENTRY_NAME="key-${HASH:7:8}"

# The ConfigMap name. Multiple runs append entries rather than overwriting, so
# the same key set can hold several keys.
CONFIGMAP_NAME="assayd-api-keys"

# Check if the ConfigMap exists.
if kubectl --context "$CONTEXT" -n "$NAMESPACE" get configmap "$CONFIGMAP_NAME" &>/dev/null; then
  # Patch to add the new entry.
  kubectl --context "$CONTEXT" -n "$NAMESPACE" patch configmap "$CONFIGMAP_NAME" \
    --type merge -p "{\"data\":{\"$ENTRY_NAME\":$ENTRY}}"
  echo "Added key to existing ConfigMap $CONFIGMAP_NAME"
else
  # Create a new ConfigMap with the label agentgateway requires.
  kubectl --context "$CONTEXT" -n "$NAMESPACE" create configmap "$CONFIGMAP_NAME" \
    --from-literal="$ENTRY_NAME=$ENTRY"
  kubectl --context "$CONTEXT" -n "$NAMESPACE" label configmap "$CONFIGMAP_NAME" \
    assayd.dev/api-keys=true
  echo "Created ConfigMap $CONFIGMAP_NAME with the assayd.dev/api-keys=true label"
fi

echo ""
echo "API Key (save this — it is not stored anywhere):"
echo "  $KEY"
echo ""
echo "Example curl command to call the echo agent through the gateway:"
echo "  curl -X POST '${GATEWAY_URL}/message:send' \\"
echo "    -H 'Content-Type: application/json' \\"
echo "    -H 'Host: echo.${NAMESPACE}.agents.assayd.dev' \\"
echo "    -H 'A2A-Version: 1.0' \\"
echo "    -H 'Authorization: Bearer $KEY' \\"
echo "    -d '{\"message\":{\"messageId\":\"1\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"hello\"}]}}'"
