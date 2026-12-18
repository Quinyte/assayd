// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"

	"github.com/yuin/goldmark/ast"
)

var backendLocation = recipeLocation{"Approving a tool Backend", "Backend approval procedure"}

// Backend setup expectations only. A later executor must resolve both slots
// from the install, read the username (not its groups) and current token from
// that cluster, and submit identical objects for the dry run and create.
type backendSetupData struct {
	ContextSlot string             `json:"context_slot"`
	Writer      backendWriter      `json:"writer"`
	Attestation backendAttestation `json:"attestation"`
	Backend     backendObject      `json:"backend"`
	CreateOrder [2]string          `json:"create_order"`
}

type backendWriter struct {
	APIVersion       string    `json:"api_version"`
	Kind             string    `json:"kind"`
	UsernamePath     [3]string `json:"username_path"`
	ValuesPath       [3]string `json:"values_path"`
	Groups           [0]string `json:"groups"`
	UsernamePattern  string    `json:"username_pattern"`
	ReservedPrefixes [2]string `json:"reserved_prefixes"`
}

type backendAttestation struct {
	APIVersion     string `json:"api_version"`
	Kind           string `json:"kind"`
	NamespaceSlot  string `json:"namespace_slot"`
	Name           string `json:"name"`
	TokenKey       string `json:"token_key"`
	LossPendingKey string `json:"loss_pending_key"`
	TokenPattern   string `json:"token_pattern"`
}

type backendObject struct {
	APIVersion       string        `json:"api_version"`
	Kind             string        `json:"kind"`
	Namespace        string        `json:"namespace"`
	Name             string        `json:"name"`
	AttestationLabel string        `json:"attestation_label"`
	SessionRouting   string        `json:"session_routing"`
	StaticTarget     backendTarget `json:"static_target"`
}

type backendTarget struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

func newBackendSetup() backendSetupData {
	return backendSetupData{
		ContextSlot: "CONTEXT",
		Writer: backendWriter{
			APIVersion: "authentication.k8s.io/v1", Kind: "SelfSubjectReview",
			UsernamePath:     [3]string{"status", "userInfo", "username"},
			ValuesPath:       [3]string{"admission", "backendWriters", "users"},
			UsernamePattern:  `\A[A-Za-z0-9][A-Za-z0-9._@:+/-]*\z`,
			ReservedPrefixes: [2]string{"system:", "kubeadm:"},
		},
		Attestation: backendAttestation{
			APIVersion: "v1", Kind: "ConfigMap", NamespaceSlot: "OPERATOR_NS",
			Name: "assayd-tool-attestation", TokenKey: "token", LossPendingKey: "lossPending",
			// Kubernetes UUID plus the operator's unpadded base32 encoding of
			// 128 bits. The last character has two zero padding bits.
			TokenPattern: `\A[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[a-z2-7]{25}[aeimquy4]\z`,
		},
		Backend: backendObject{
			APIVersion: "agentgateway.dev/v1alpha1", Kind: "AgentgatewayBackend",
			Namespace: "assayd-gateway", Name: "mcp-tools", AttestationLabel: "assayd.dev/tool-backend",
			SessionRouting: "Stateless", StaticTarget: backendTarget{
				Name: "mcpserver", Host: "mcpserver.assayd-gateway.svc.cluster.local", Port: 8080,
			},
		},
		CreateOrder: [2]string{"server-dry-run", "create"},
	}
}

// Render the checked human instructions from trusted data, never the reverse.
// None of these fences is a generic argv recipe or runs during preflight.
func (b backendSetupData) recipes() []recipeSpec {
	w, a, o := b.Writer, b.Attestation, b.Backend
	return []recipeSpec{
		{id: "backend-writer", file: installDoc, location: backendLocation,
			before: "Before installing or upgrading, use the same kubeconfig and explicit `CONTEXT` as the install. Run this block as the trusted identity that will create the Backend; do not impersonate another user. It accepts one nonempty username with the characters shown below and rejects reserved `system:` and `kubeadm:` identities. Stop on failure; do not substitute a group.",
			after:  "Merge the printed JSON (also valid YAML) into your reviewed `VALUES_FILE`, not in place of your other overrides. This single-writer example sets `admission.backendWriters.users` to just the observed username and clears `admission.backendWriters.groups`, replacing the chart's default `system:masters` allowlist. Review the impact before replacing an existing writer list. Do not copy the reported groups or change `admission.toolRouteWriters` or `admission.apiKeyWriters`. The overrides grant no Backend write RBAC.",
			body: fmt.Sprintf(`(
  set -o pipefail
  values=$(
    kubectl --context "${%s:?}" auth whoami -o json |
      jq -es 'select(length == 1) | .[0] |
        select(.apiVersion == %q and .kind == %q) |
        .%s.%s.%s | strings |
        select(test(%q) and
          (startswith(%q) or startswith(%q) | not)) |
        {%s: {%s: {%s: [.], groups: []}}}'
  ) || { echo 'Could not determine a narrow Backend writer: stop here' >&2; exit 1; }
  builtin printf '%%s\n' "$values"
)
`, b.ContextSlot, w.APIVersion, w.Kind, w.UsernamePath[0], w.UsernamePath[1], w.UsernamePath[2],
				w.UsernamePattern, w.ReservedPrefixes[0], w.ReservedPrefixes[1], w.ValuesPath[0], w.ValuesPath[1], w.ValuesPath[2])},
		{id: "backend-attestation", file: installDoc, location: backendLocation,
			before: "After the operator is ready, define this helper in the same Bash session. Keep the same kubeconfig, explicit `CONTEXT`, and writer identity. Set `OPERATOR_NS` to the namespace where the installed operator runs. The helper reads the current binding UID and epoch together from the named ConfigMap. If the read fails, the token is missing or malformed, or `lossPending` is present, stop and investigate. After a pending loss, wait for the operator to recover and then read again.",
			body: fmt.Sprintf(`read_backend_token() (
  set -o pipefail
  kubectl --context "${%s:?}" -n "${%s:?}" get configmap %s -o json |
    jq -ers --arg ns "${%s:?}" 'select(length == 1) | .[0] |
      select(.apiVersion == %q and .kind == %q and
        .metadata.namespace == $ns and .metadata.name == %q) |
      .data | objects | select(has(%q) | not) |
      .%s | strings | select(test(%q))'
)
`, b.ContextSlot, a.NamespaceSlot, a.Name, a.NamespaceSlot, a.APIVersion, a.Kind, a.Name,
				a.LossPendingKey, a.TokenKey, a.TokenPattern)},
		{id: "backend-create", file: installDoc, location: backendLocation,
			before: "This Path A example assumes an existing MCP Service `mcpserver` in `assayd-gateway`, exposing port 8080 with `appProtocol: agentgateway.dev/mcp`. For another Gateway namespace or MCP Service, review the namespace, literal Service DNS name and port before running the block. Use exactly one static target with `sessionRouting: Stateless` ([design 30](designs/30-native-tool-policy.md#destination-authority)). The operator refuses selector targets, backend references, multiple targets and Stateful routing with `ToolBackendNotApproved`.",
			after:  "The real create runs only after the server-side dry run succeeds on the same object and context. A refusal may mean the reviewed writer list has not taken effect yet or that the identity lacks RBAC. Check the actual error before retrying. A successful create alone does not prove approval or MCP traffic.",
			body: fmt.Sprintf(`(
  set +x +v +a
  unset TOKEN BACKEND_MANIFEST || exit 1
  TOKEN=$(read_backend_token) || { echo 'No current Backend attestation: stop here' >&2; exit 1; }
  BACKEND_MANIFEST=$(cat <<EOF
apiVersion: %s
kind: %s
metadata:
  name: %s
  namespace: %s
  labels:
    %s: "${TOKEN:?}"
spec:
  mcp:
    sessionRouting: %s
    targets:
    - name: %s
      static:
        host: %s
        port: %d
EOF
  ) || exit 1
  kubectl --context "${%s:?}" create --dry-run=server -f - <<< "$BACKEND_MANIFEST" >/dev/null &&
    kubectl --context "${%s:?}" create -f - <<< "$BACKEND_MANIFEST"
)
`, o.APIVersion, o.Kind, o.Name, o.Namespace, o.AttestationLabel, o.SessionRouting,
				o.StaticTarget.Name, o.StaticTarget.Host, o.StaticTarget.Port, b.ContextSlot, b.ContextSlot)},
	}
}

func (doc recipeDoc) checkBackendScope(owned map[ast.Node]bool) error {
	for _, entry := range doc.nodes {
		if entry.location[0] != backendLocation[0] || owned[entry.Node] {
			continue
		}
		if entry.location[1] == backendLocation[1] {
			if heading, ok := entry.Node.(*ast.Heading); ok && heading.Level == 3 {
				continue
			}
			return fmt.Errorf("docs/%s: unowned Backend procedure content in %s", installDoc, backendLocation[1])
		}
		// Allow the RBAC explanation preceding the procedure, not an
		// alternative command or manifest elsewhere in the parent section.
		if err := ast.Walk(entry.Node, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
			if entering {
				switch node.(type) {
				case *ast.FencedCodeBlock, *ast.CodeBlock, *ast.HTMLBlock, *ast.RawHTML:
					return ast.WalkStop, fmt.Errorf("docs/%s: competing code in Backend approval", installDoc)
				case *ast.CodeSpan:
					switch inlineText(node, doc.source) {
					case "AgentgatewayBackend", "assayd-gateway-backends", "admission.backendWriters", "backendWriters",
						"create", "update", "patch", "delete", "get", "agentgatewaybackends", "assayd-tool-attestation",
						"ConfigMap/assayd-tool-attestation", "ConfigMap/assayd-tool-admission-expected":
					default:
						return ast.WalkStop, fmt.Errorf("docs/%s: unapproved inline code in Backend approval", installDoc)
					}
				}
			}
			return ast.WalkContinue, nil
		}); err != nil {
			return err
		}
	}
	return nil
}
