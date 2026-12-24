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

# Discover the run namespace from the cluster. The operator labels run
# namespaces with assayd.dev/agent-namespace=<agent-namespace>. This is safer
# than concatenating "assayd-run-" + NAMESPACE because long namespace names are
# hashed by the operator (internal/controller/runnamespace.go:~113-137).
#
# This requires cluster-scoped namespace list permission. See docs/install.md
# and examples/README.md for the required RBAC.
# Capture stdout and stderr separately so a kubectl warning on stderr
# does not corrupt the namespace list.
RUN_NS_STDERR=$(mktemp)
RUN_NS_OUTPUT=""
if ! RUN_NS_OUTPUT=$(kubectl --context "$CONTEXT" get namespace \
  -l "assayd.dev/agent-namespace=$NAMESPACE" \
  -o jsonpath='{.items[*].metadata.name}' 2>"$RUN_NS_STDERR"); then
  echo "error: failed to list namespaces with label assayd.dev/agent-namespace=$NAMESPACE:" >&2
  cat "$RUN_NS_STDERR" >&2
  rm -f "$RUN_NS_STDERR"
  exit 1
fi
rm -f "$RUN_NS_STDERR"
RUN_NAMESPACES="$RUN_NS_OUTPUT"

# Count matches (space-separated names become newline-separated for wc).
RUN_NS_COUNT=0
if [[ -n "$RUN_NAMESPACES" ]]; then
  RUN_NS_COUNT=$(echo "$RUN_NAMESPACES" | tr ' ' '\n' | grep -c .)
fi

if [[ $RUN_NS_COUNT -eq 0 ]]; then
  echo "error: no run namespace found with label assayd.dev/agent-namespace=$NAMESPACE." >&2
  echo "       The Agent may not have been reconciled yet. Create the Agent first." >&2
  exit 1
elif [[ $RUN_NS_COUNT -gt 1 ]]; then
  echo "error: found $RUN_NS_COUNT run namespaces for agent-namespace=$NAMESPACE:" >&2
  echo "       $RUN_NAMESPACES" >&2
  echo "       Expected exactly one. This is an operator bug; report it." >&2
  exit 1
fi

RUN_NAMESPACE="$RUN_NAMESPACES"

# Generate a random key (32 bytes, hex-encoded = 64 characters).
KEY=$(openssl rand -hex 32)

# Compute the sha256 hash in the format agentgateway expects: sha256:<hex>.
HASH="sha256:$(echo -n "$KEY" | openssl dgst -sha256 | awk '{print $NF}')"

# The entry JSON: keyHash and metadata.group matching the AGENT's namespace
# (not the run namespace). The entry value must be a JSON string.
ENTRY_JSON=$(printf '{"keyHash":"%s","metadata":{"group":"%s"}}' "$HASH" "$NAMESPACE")

# Pre-encode the entry as a YAML-safe JSON string. This catches jq failures
# BEFORE any write, so we don't create/patch a ConfigMap with an empty value.
ENTRY_ENCODED=$(printf '%s' "$ENTRY_JSON" | jq -Rs .) || {
  echo "error: failed to JSON-encode the key entry (is jq installed and working?)" >&2
  exit 1
}

# A unique entry name based on the first 8 hex of the hash.
ENTRY_NAME="key-${HASH:7:8}"

# The ConfigMap name. Multiple runs append entries rather than overwriting, so
# the same key set can hold several keys.
CONFIGMAP_NAME="assayd-api-keys"

# Check if the ConfigMap exists in the RUN namespace. Distinguish NotFound
# from other errors (e.g. Forbidden) so we don't silently create when we lack
# read permission. Capture stderr separately so warnings don't corrupt output.
CM_STDERR=$(mktemp)
CM_OUTPUT=""
CM_EXISTS=false
if CM_OUTPUT=$(kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" get configmap "$CONFIGMAP_NAME" -o jsonpath='{.metadata.labels.assayd\.dev/api-keys}' 2>"$CM_STDERR"); then
  CM_EXISTS=true
  HAS_LABEL="$CM_OUTPUT"
  rm -f "$CM_STDERR"
elif grep -q "NotFound" "$CM_STDERR"; then
  CM_EXISTS=false
  rm -f "$CM_STDERR"
else
  # Forbidden, network error, etc. — surface the real error.
  echo "error: failed to read ConfigMap $CONFIGMAP_NAME in $RUN_NAMESPACE:" >&2
  cat "$CM_STDERR" >&2
  rm -f "$CM_STDERR"
  exit 1
fi

if $CM_EXISTS; then
  # Verify the existing ConfigMap has the required label. A map without
  # assayd.dev/api-keys=true is ignored by agentgateway; writing to it would
  # silently fail to authorize the key.
  if [[ "$HAS_LABEL" != "true" ]]; then
    echo "error: ConfigMap $CONFIGMAP_NAME exists in $RUN_NAMESPACE but lacks the" >&2
    echo "       assayd.dev/api-keys=true label. Keys written to it will not be read" >&2
    echo "       by agentgateway. Delete the ConfigMap and retry, or add the label if it" >&2
    echo "       has no ownerReferences (admission refuses the label on an owned ConfigMap)." >&2
    exit 1
  fi
  # Patch to add the new entry. Use the pre-encoded value.
  kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" patch configmap "$CONFIGMAP_NAME" \
    --type merge -p "{\"data\":{\"$ENTRY_NAME\":$ENTRY_ENCODED}}"
  echo "Added key to existing ConfigMap $CONFIGMAP_NAME in $RUN_NAMESPACE"
else
  # Create a new ConfigMap with the label agentgateway requires, in one write.
  # Use create (not apply) so a concurrent second invocation gets AlreadyExists
  # and re-reads rather than overwriting the first key.
  CREATE_OUTPUT=""
  if CREATE_OUTPUT=$(kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" create -f - 2>&1 <<EOF
apiVersion: v1
kind: ConfigMap
metadata:
  name: $CONFIGMAP_NAME
  labels:
    assayd.dev/api-keys: "true"
data:
  "$ENTRY_NAME": $ENTRY_ENCODED
EOF
); then
    echo "Created ConfigMap $CONFIGMAP_NAME with the assayd.dev/api-keys=true label in $RUN_NAMESPACE"
  elif echo "$CREATE_OUTPUT" | grep -q "AlreadyExists"; then
    # Race: another invocation created the map between our read and write.
    # Re-read to verify the label, then patch to append our key.
    REREAD_STDERR=$(mktemp)
    if ! HAS_LABEL=$(kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" get configmap "$CONFIGMAP_NAME" \
      -o jsonpath='{.metadata.labels.assayd\.dev/api-keys}' 2>"$REREAD_STDERR"); then
      echo "error: failed to re-read ConfigMap $CONFIGMAP_NAME after AlreadyExists:" >&2
      cat "$REREAD_STDERR" >&2
      rm -f "$REREAD_STDERR"
      exit 1
    fi
    rm -f "$REREAD_STDERR"
    if [[ "$HAS_LABEL" != "true" ]]; then
      echo "error: ConfigMap $CONFIGMAP_NAME exists in $RUN_NAMESPACE but lacks the" >&2
      echo "       assayd.dev/api-keys=true label. Keys written to it will not be read" >&2
      echo "       by agentgateway. Delete the ConfigMap and retry, or add the label if it" >&2
      echo "       has no ownerReferences (admission refuses the label on an owned ConfigMap)." >&2
      exit 1
    fi
    kubectl --context "$CONTEXT" -n "$RUN_NAMESPACE" patch configmap "$CONFIGMAP_NAME" \
      --type merge -p "{\"data\":{\"$ENTRY_NAME\":$ENTRY_ENCODED}}"
    echo "Added key to existing ConfigMap $CONFIGMAP_NAME in $RUN_NAMESPACE"
  else
    echo "error: failed to create ConfigMap $CONFIGMAP_NAME in $RUN_NAMESPACE:" >&2
    echo "       $CREATE_OUTPUT" >&2
    exit 1
  fi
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
echo "To revoke this key (removes only this entry, not other keys):"
printf '  kubectl --context %q -n %q patch configmap %q \\
' "$CONTEXT" "$RUN_NAMESPACE" "$CONFIGMAP_NAME"
printf '    --type=json -p '\''[{"op":"remove","path":"/data/%s"}]'\''\n' "$ENTRY_NAME"
