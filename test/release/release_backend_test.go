// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const backendHeading = "## Approving a tool Backend\n"

func TestPublishedBackendRecipe(t *testing.T) {
	// Mutate the actual guide. The old group-based guide must not compile,
	// either as the primary procedure or as an alternative in its scope.
	install := completeInstallRecipes(t)
	const writer = "<!-- assayd-release:backend-writer -->"
	for _, tc := range []struct{ name, old, replacement, diagnostic string }{
		{name: "reviewed"},
		{"wrong context", `kubectl --context "${CONTEXT:?}" auth whoami -o json |` + "\n      jq -es", `kubectl auth whoami -o json |` + "\n      jq -es", "backend-writer: recipe differs"},
		{"infra group grant", "users: [.], groups: []", `users: [], groups: ["system:authenticated"]`, "backend-writer: recipe differs"},
		{"wrong writer values path", "{admission: {backendWriters:", "{admission: {toolRouteWriters:", "backend-writer: recipe differs"},
		{"missing writer marker", writer, "", "missing backend-writer recipe"},
		{"shadowed anchor", pathB, pathB + "#### Approving a tool Backend\n\nUse the default context instead.\n\n", "ambiguous recipe fragment #approving-a-tool-backend"},
		{"shadowed procedure anchor", pathB, pathB + "<a name=\"backend-approval-procedure\"></a>\n\n", "ambiguous recipe fragment #backend-approval-procedure"},
		{"duplicate marker", pathB, pathB + writer + "\n\n", "duplicate backend-writer recipe"},
		{"alternate command", "### Backend approval procedure\n\n", "### Backend approval procedure\n\n> ```bash\n> touch poisoned\n> ```\n\n", "unowned Backend procedure content"},
		{"alternate prose", "### Backend approval procedure\n\n", "### Backend approval procedure\n\nSwitch to the default context.\n\n", "unowned Backend procedure content"},
		{"alternate recipe outside subsection", backendHeading, backendHeading + "\n```bash\nhelm upgrade assayd --set 'admission.backendWriters.groups={system:authenticated}'\n```\n", "competing code in Backend approval"},
		{"alternate inline override", backendHeading, backendHeading + "\nUse `admission.backendWriters.groups={system:authenticated}`.\n\n", "unapproved inline code in Backend approval"},
		{"wrong ConfigMap", "get configmap assayd-tool-attestation -o json", "get configmap assayd-tool-admission-expected -o json", "backend-attestation: recipe differs"},
		{"wrong token key", ".token | strings", ".epoch | strings", "backend-attestation: recipe differs"},
		{"ignore pending loss", `select(has("lossPending") | not)`, `select(true)`, "backend-attestation: recipe differs"},
		{"wrong label", `assayd.dev/tool-backend: "${TOKEN:?}"`, `assayd.dev/other: "${TOKEN:?}"`, "backend-create: recipe differs"},
		{"wrong Backend name", "name: mcp-tools", "name: demo-tools", "backend-create: recipe differs"},
		{"wrong Gateway namespace", "  name: mcp-tools\n  namespace: assayd-gateway", "  name: mcp-tools\n  namespace: default", "backend-create: recipe differs"},
		{"stateful prose", "`sessionRouting: Stateless`", "`sessionRouting: Stateful`", "backend-create: procedure instructions differ"},
		{"stateful", "    sessionRouting: Stateless", "    sessionRouting: Stateful", "backend-create: recipe differs"},
		{"not static", "        host: mcpserver.assayd-gateway.svc.cluster.local", "        selector: {matchLabels: {app: mcpserver}}", "backend-create: recipe differs"},
		{"wrong port", "        port: 8080", "        port: 8081", "backend-create: recipe differs"},
		{"no server dry run", "create --dry-run=server -f -", "create --dry-run=client -f -", "backend-create: recipe differs"},
		{"dry run does not gate create", ` >/dev/null &&` + "\n    kubectl --context", " >/dev/null\n    kubectl --context", "backend-create: recipe differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := install
			if tc.old != "" {
				at := strings.LastIndex(source, tc.old)
				if at < 0 {
					t.Fatalf("missing Backend test input %q", tc.old)
				}
				source = source[:at] + tc.replacement + source[at+len(tc.old):]
			}
			dir := t.TempDir()
			writeSmokeTagTree(t, dir, source, completeSupplyRecipes())
			got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_recipe_data "$PWD" "$TAG" "$COMMIT" "$CHART" "$IMAGE" > data.json`,
				"TAG="+modernTag, "COMMIT="+recordCommit, "CHART="+chartDigest, "IMAGE="+imageDigest)
			data := readReleaseFixture(t, dir, "data.json")
			if tc.diagnostic == "" {
				if err != nil {
					t.Fatalf("want reviewed procedure, got %v\n%s", err, got)
				}
				checkBackendSetupHandoff(t, []byte(data))
			} else if err == nil || !strings.Contains(got, tc.diagnostic) || data != "" {
				t.Fatalf("want %q and no data, got %v\n%s\n%s", tc.diagnostic, err, got, data)
			}
			if _, err := os.Stat(filepath.Join(dir, "poisoned")); !os.IsNotExist(err) {
				t.Fatalf("tagged shell ran: %v", err)
			}
		})
	}
}

func checkBackendSetupHandoff(t *testing.T, data []byte) {
	t.Helper()
	var handoff struct {
		Backend json.RawMessage `json:"backend_setup"`
	}
	if err := json.Unmarshal(data, &handoff); err != nil {
		t.Fatal(err)
	}
	// Compare the full projection: no raw YAML, runtime identity, token,
	// shell template, arbitrary command/argv or re-attestation operation.
	const want = `{
  "context_slot": "CONTEXT",
  "writer": {
    "api_version": "authentication.k8s.io/v1", "kind": "SelfSubjectReview",
    "username_path": ["status", "userInfo", "username"],
    "values_path": ["admission", "backendWriters", "users"], "groups": [],
    "username_pattern": "\\A[A-Za-z0-9][A-Za-z0-9._@:+/-]*\\z",
    "reserved_prefixes": ["system:", "kubeadm:"]
  },
  "attestation": {
    "api_version": "v1", "kind": "ConfigMap", "namespace_slot": "OPERATOR_NS",
    "name": "assayd-tool-attestation", "token_key": "token", "loss_pending_key": "lossPending",
    "token_pattern": "\\A[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[a-z2-7]{25}[aeimquy4]\\z"
  },
  "backend": {
    "api_version": "agentgateway.dev/v1alpha1", "kind": "AgentgatewayBackend",
    "namespace": "assayd-gateway", "name": "mcp-tools", "attestation_label": "assayd.dev/tool-backend",
    "session_routing": "Stateless", "static_target": {
      "name": "mcpserver", "host": "mcpserver.assayd-gateway.svc.cluster.local", "port": 8080
    }
  },
  "create_order": ["server-dry-run", "create"]
}`
	var actual, expected any
	if err := json.Unmarshal(handoff.Backend, &actual); err != nil {
		t.Fatalf("missing or invalid typed Backend setup: %v", err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("Backend setup differs from the narrow reviewed contract: %s", handoff.Backend)
	}
}

// Exercise only the reviewed checkout commands, never a tagged/fetched block.
// A restricted PATH contains no real kubectl, Helm, or other cluster client.
func backendDocCommand(t *testing.T, script string, env ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"jq", "cat"} {
		bin, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(bin, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseFixture(t, dir, "kubectl", `#!/bin/bash
set -eu
case "$*" in
  '--context verify-context auth whoami -o json') printf '%s' "$REPLY"; exit "$READ_EXIT" ;;
  '--context verify-context -n verify-operator get configmap assayd-tool-attestation -o json')
    echo read >> calls; printf '%s' "$REPLY"; exit "$READ_EXIT" ;;
  '--context verify-context create --dry-run=server -f -')
    echo dry-run >> calls; cat > dry-run.yaml; exit "$DRY_RUN_EXIT" ;;
  '--context verify-context create -f -')
    echo create >> calls; cat > create.yaml ;;
  *) printf 'unexpected kubectl call: %s\n' "$*" >&2; exit 90 ;;
esac
`)
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + dir, "CONTEXT=verify-context", "OPERATOR_NS=verify-operator"}, env...)
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "unexpected kubectl call") {
		t.Fatal(string(out))
	}
	return string(out), dir, err
}

func backendDocBlock(t *testing.T, id string) string {
	t.Helper()
	source := readReleaseFixture(t, "../../docs", "install.md")
	_, body, ok := strings.Cut(source, "<!-- assayd-release:"+id+" -->\n```bash\n")
	body, _, closed := strings.Cut(body, "\n```\n")
	if !ok || !closed {
		t.Fatalf("missing checkout Backend block %s", id)
	}
	return body
}

func TestBackendWriterWalkthrough(t *testing.T) {
	writer := backendDocBlock(t, "backend-writer")
	const current = `{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","metadata":{"creationTimestamp":null},"status":{"userInfo":{"username":"kubernetes-admin","groups":["kubeadm:cluster-admins","system:authenticated","system:masters"]}}}`
	for _, tc := range []struct{ name, response, status string }{
		{"narrow kind user", current, "0"},
		{"blank", strings.Replace(current, "kubernetes-admin", "", 1), "0"},
		{"space", strings.Replace(current, "kubernetes-admin", " ", 1), "0"},
		{"group not user", strings.Replace(current, `"username":"kubernetes-admin",`, "", 1), "0"},
		{"system group as user", strings.Replace(current, "kubernetes-admin", "system:authenticated", 1), "0"},
		{"kind group as user", strings.Replace(current, "kubernetes-admin", "kubeadm:cluster-admins", 1), "0"},
		{"anonymous identity", strings.Replace(current, "kubernetes-admin", "system:anonymous", 1), "0"},
		{"wrong API", strings.Replace(current, "v1", "v1beta1", 1), "0"},
		{"wrong kind", strings.Replace(current, "SelfSubjectReview", "TokenReview", 1), "0"},
		{"multiple reviews", current + "\n" + current, "0"},
		{"failed whoami with valid bytes", current, "9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := backendDocCommand(t, writer, "REPLY="+tc.response, "READ_EXIT="+tc.status)
			if tc.name == "narrow kind user" {
				var value map[string]map[string]map[string][]string
				want := map[string]map[string]map[string][]string{"admission": {"backendWriters": {"users": {"kubernetes-admin"}, "groups": {}}}}
				if err != nil || json.Unmarshal([]byte(out), &value) != nil || !reflect.DeepEqual(value, want) {
					t.Fatalf("want one username and no group or other overrides, got %v\n%s", err, out)
				}
			} else if err == nil || strings.Contains(out, `"backendWriters"`) {
				t.Fatalf("unsafe whoami returned a writer override: %v\n%s", err, out)
			}
		})
	}
}

func TestBackendCreateWalkthrough(t *testing.T) {
	script := backendDocBlock(t, "backend-attestation") + "\n" + backendDocBlock(t, "backend-create")
	// A Kubernetes binding UUID followed by the product's 128-bit base32
	// epoch (all 0xff bytes), not a real attestation value.
	const token = "c43bdb48-f9e4-4a4a-ab8e-8896bac0aaf6-77777777777777777777777774"
	const current = `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"namespace":"verify-operator","name":"assayd-tool-attestation"},"data":{"token":"` + token + `"}}`
	for _, tc := range []struct{ name, response, readExit, dryRunExit, calls string }{
		{"create after dry run", current, "0", "0", "read\ndry-run\ncreate\n"},
		{"server refusal", current, "0", "1", "read\ndry-run\n"},
		{"failed read with valid bytes", current, "1", "0", "read\n"},
		{"wrong namespace", strings.Replace(current, "verify-operator", "other", 1), "0", "0", "read\n"},
		{"wrong ConfigMap", strings.Replace(current, "assayd-tool-attestation", "default-attestation", 1), "0", "0", "read\n"},
		{"wrong kind", strings.Replace(current, "ConfigMap", "Secret", 1), "0", "0", "read\n"},
		{"wrong API version", strings.Replace(current, `"v1"`, `"v2"`, 1), "0", "0", "read\n"},
		{"no token", strings.Replace(current, token, "", 1), "0", "0", "read\n"},
		{"invalid binding UID", strings.Replace(current, "c43bdb48", "not-a-uid", 1), "0", "0", "read\n"},
		{"invalid epoch", strings.Replace(current, token, strings.TrimSuffix(token, "4")+"7", 1), "0", "0", "read\n"},
		{"trailing token newline", strings.Replace(current, token, token+`\n`, 1), "0", "0", "read\n"},
		{"loss pending even with token", strings.Replace(current, `"data":{`, `"data":{"lossPending":"true",`, 1), "0", "0", "read\n"},
		{"multiple objects", current + "\n" + current, "0", "0", "read\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, dir, err := backendDocCommand(t, script, "REPLY="+tc.response, "READ_EXIT="+tc.readExit, "DRY_RUN_EXIT="+tc.dryRunExit,
				"TOKEN=do-not-reuse", "BACKEND_MANIFEST=do-not-reuse")
			if got := readReleaseFixture(t, dir, "calls"); got != tc.calls {
				t.Fatalf("got kubectl order %q, want %q (%v: %s)", got, tc.calls, err, out)
			}
			if strings.Contains(out, token) {
				t.Fatal("attestation token printed")
			}
			if tc.name != "create after dry run" {
				if err == nil {
					t.Fatal("failed read or dry run returned success")
				}
				return
			}
			const want = `apiVersion: agentgateway.dev/v1alpha1
kind: AgentgatewayBackend
metadata:
  name: mcp-tools
  namespace: assayd-gateway
  labels:
    assayd.dev/tool-backend: "` + token + `"
spec:
  mcp:
    sessionRouting: Stateless
    targets:
    - name: mcpserver
      static:
        host: mcpserver.assayd-gateway.svc.cluster.local
        port: 8080
`
			if err != nil || readReleaseFixture(t, dir, "create.yaml") != want || readReleaseFixture(t, dir, "dry-run.yaml") != want {
				t.Fatalf("dry run and create must submit the same reviewed object with the fresh token: %v\n%s", err, out)
			}
		})
	}
}
