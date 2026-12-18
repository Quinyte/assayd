// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"

	"github.com/yuin/goldmark/ast"
)

var smokeLocation = recipeLocation{"5. First Agent and auth smoke test"}

const (
	echoSuitePath  = "examples/echo-suite.yaml"
	echoAgentPath  = "examples/echo-agent.yaml"
	curlProbeImage = "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69"
)

// Treat each marked human recipe as text, never as a shell program. The
// separate data below cannot carry tagged commands or runtime key material.
func smokeAuthRecipes() []recipeSpec {
	return []recipeSpec{
		{id: "smoke-fixtures", file: installDoc, location: smokeLocation,
			before: "Use Bash from the repository root, with the same kubeconfig and explicit `CONTEXT` as your install. For a published install, use the fixtures from the exact release tag, not from the default branch. Review both fixtures before applying them. The echo image is digest-pinned; no build is needed. Use a fresh, disposable demo namespace. Stop if any block fails.",
			body: `kubectl --context "${CONTEXT:?}" create namespace demo &&
kubectl --context "${CONTEXT:?}" -n demo apply -f ` + echoSuitePath + ` &&
kubectl --context "${CONTEXT:?}" -n demo apply -f ` + echoAgentPath + `
`},
		{id: "smoke-register", file: installDoc, location: smokeLocation,
			before: "**Wait for auth and registration separately.** The card fetch retries every 15 seconds and can lag the auth wait.",
			body: `kubectl --context "${CONTEXT:?}" -n demo wait agent/echo --for=jsonpath='{.status.auth.mode}'=apikey --timeout=10m &&
kubectl --context "${CONTEXT:?}" -n demo wait agent/echo --for=condition=Registered --timeout=2m
`},
		{id: "smoke-auth", file: installDoc, location: smokeLocation,
			before: "**Run the auth smoke test.** Use the API-key writer identity configured in §4. Run the whole block in one go with no shell or session recording. Only hashes go into the ConfigMap. The disposable bearer keys stay in the local subshell and go to curl through stdin on an already-running, digest-pinned client Pod. Do not put them in Pod fields, command arguments, or diagnostic logs. The Gateway listener in this example is HTTP inside the cluster; do not use production keys. A successful `kubectl exec` alone is not a successful transfer: each response must end with curl’s write-out for that probe, including a fresh random marker, the expected HTTP status, and a zero curl exit code. The marker is not sent to the Gateway.",
			body: `(
  set +x +v +a
  set -o pipefail
  unset SMOKE_ALLOWED_KEY SMOKE_OTHER_KEY SMOKE_NONCE SMOKE_RESPONSE SMOKE_TRAILER SMOKE_ALLOWED || exit 1

  kubectl --context "${CONTEXT:?}" auth whoami -o json |
    jq -es 'select(length == 1) | .[0] |
      select(.apiVersion == "authentication.k8s.io/v1" and .kind == "SelfSubjectReview") |
      .status.userInfo | select((.username | strings | test("\\S")) and
        (if has("groups") then (.groups | if type == "array" then all(.[];
          if type == "string" then test("\\S") else false end) else false end) else true end)) |
      {username, groups}' || { echo 'Could not confirm API-key writer identity' >&2; exit 1; }

  RUN_NS=$(kubectl --context "${CONTEXT:?}" get ns -l assayd.dev/agent-namespace=demo -o json |
    jq -ers 'select(length == 1) | .[0].items | select(length == 1) |
      .[0].metadata.name | select(. == "assayd-run-demo")') || exit 1
  GW_SVC=$(kubectl --context "${CONTEXT:?}" -n assayd-gateway get svc \
    -l gateway.networking.k8s.io/gateway-name=assayd -o json |
    jq -ers 'select(length == 1) | .[0].items | select(length == 1) |
      .[0].metadata.name | strings | select(test("\\A[a-z][a-z0-9-]{0,62}\\z"))') || exit 1
  GW_URL="http://${GW_SVC}.assayd-gateway.svc.cluster.local:8080"

  SMOKE_ALLOWED_KEY=$(openssl rand -hex 32) && SMOKE_OTHER_KEY=$(openssl rand -hex 32) || exit 1
  [[ $SMOKE_ALLOWED_KEY =~ ^[a-f0-9]{64}$ && $SMOKE_OTHER_KEY =~ ^[a-f0-9]{64}$ &&
     $SMOKE_ALLOWED_KEY != "$SMOKE_OTHER_KEY" ]] || exit 1
  ALLOWED_HASH=$(builtin printf '%s' "$SMOKE_ALLOWED_KEY" | shasum -a 256 | cut -d' ' -f1) &&
  OTHER_HASH=$(builtin printf '%s' "$SMOKE_OTHER_KEY" | shasum -a 256 | cut -d' ' -f1) || exit 1

  kubectl --context "${CONTEXT:?}" create -f - <<EOF || exit 1
apiVersion: v1
kind: ConfigMap
metadata:
  name: demo-api-keys
  namespace: ${RUN_NS}
  labels:
    assayd.dev/api-keys: "true"
data:
  demo-client: '{"keyHash":"sha256:${ALLOWED_HASH}","metadata":{"group":"demo"}}'
  other-client: '{"keyHash":"sha256:${OTHER_HASH}","metadata":{"group":"other"}}'
EOF

  kubectl --context "${CONTEXT:?}" -n demo wait agent/echo --for=condition=Ready --timeout=2m || exit 1
  kubectl --context "${CONTEXT:?}" -n demo run assayd-auth-probe --restart=Never \
    --image=curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69 \
    --command -- sleep 300 || exit 1
  kubectl --context "${CONTEXT:?}" -n demo wait pod/assayd-auth-probe --for=condition=Ready --timeout=2m || exit 1

  RUN_ID=$(openssl rand -hex 16) || exit 1
  [[ $RUN_ID =~ ^[a-f0-9]{32}$ ]] || exit 1
  probe() {
    {
      case "$1" in
        none) : ;;
        allowed) builtin printf 'header = "Authorization: Bearer %s"\n' "$SMOKE_ALLOWED_KEY" ;;
        wrong-group) builtin printf 'header = "Authorization: Bearer %s"\n' "$SMOKE_OTHER_KEY" ;;
        *) return 1 ;;
      esac
    } | kubectl --context "${CONTEXT:?}" -n demo exec -i --request-timeout=20s assayd-auth-probe -- \
      curl -q --config - --noproxy '*' -sS --max-time 8 --max-filesize 16384 -w "\nassayd-smoke:$2:%{http_code}:%{exitcode}" \
      -H 'Host: echo.demo.assayd.internal' -H 'A2A-Version: 1.0' -H 'Content-Type: application/json' \
      --data "{\"message\":{\"messageId\":\"${RUN_ID}-$1\",\"role\":\"ROLE_USER\",\"parts\":[{\"text\":\"hello\"}]}}" \
      "${GW_URL}/message:send"
  }

  capture_probe() {
    local SMOKE_NONCE SMOKE_RESPONSE SMOKE_TRAILER read_status=0
    SMOKE_NONCE=$(openssl rand -hex 16 2>/dev/null) || return
    [[ $SMOKE_NONCE =~ ^[a-f0-9]{32}$ ]] || return 1
    SMOKE_TRAILER=$'\n'assayd-smoke:"$SMOKE_NONCE:$2:0"
    # pipefail requires kubectl to succeed as well as the raw byte check.
    probe "$1" "$SMOKE_NONCE" 2>/dev/null | {
      # EOF returns 1; reaching a NUL or the byte limit returns 0.
      LC_ALL=C IFS= read -r -d '' -n "$((16384 + ${#SMOKE_TRAILER} + 1))" SMOKE_RESPONSE || read_status=$?
      [[ $read_status == 1 && $SMOKE_RESPONSE == *"$SMOKE_TRAILER" ]] || return 1
      builtin printf '%s' "${SMOKE_RESPONSE%"$SMOKE_TRAILER"}"
    }
  }
  if ! { capture_probe none 401 >/dev/null && SMOKE_ALLOWED=$(capture_probe allowed 200) &&
         capture_probe wrong-group 403 >/dev/null; }; then
    echo 'Auth smoke request failed: expected curl write-out and HTTP 401/200/403' >&2
    exit 1
  fi
  if jq -es 'length == 1 and (.[0].task |
       .status.state == "TASK_STATE_COMPLETED" and .metadata.agent == "echo" and
       .artifacts[0].parts[0].text == "echo: hello")' >/dev/null 2>&1 <<< "$SMOKE_ALLOWED"; then
    echo 'Auth smoke: HTTP 401/200/403 and completed A2A echo'
  else
    echo 'Auth smoke failed: expected HTTP 401/200/403 and completed A2A echo' >&2
    exit 1
  fi
)
`},
		{id: "smoke-cleanup", file: installDoc, location: smokeLocation,
			before: "**Remove the demo key set and client that the walkthrough created, even if the probe fails.** Use the [cleanup permissions](#4-api-keys) above. The block requests each deletion with `--wait=false` and then separately proves absence with `kubectl wait --for=delete`, including when the object was already absent. It attempts cleanup of both resources, reports the failed stage and exit code, and returns the last nonzero status if either cleanup fails. The expected observations are HTTP 401 with no key, HTTP 200 with a completed A2A task and the text “echo: hello” for the permitted key, and HTTP 403 for the key in the wrong group. A Ready condition alone is not a smoke pass. The Gateway can take longer than the Agent to observe the new key set; this can make the probe fail even when the Agent is Ready.",
			body: `(
  cleanup() {
    local stage=delete rc=0
    if kubectl --context "${CONTEXT:?}" -n "$1" delete "$2" --wait=false --ignore-not-found --request-timeout=20s >/dev/null 2>&1; then
      stage='prove deletion of'
      kubectl --context "${CONTEXT:?}" -n "$1" wait "$2" --for=delete --timeout="$3" --request-timeout="$4" >/dev/null 2>&1 || rc=$?
    else
      rc=$?
    fi
    if (( rc != 0 )); then
      builtin printf 'Auth smoke cleanup: %s %s failed (exit %d)\n' "$stage" "$2" "$rc" >&2
    fi
    return "$rc"
  }
  status=0
  cleanup assayd-run-demo configmap/demo-api-keys 20s 30s || status=$?
  cleanup demo pod/assayd-auth-probe 60s 70s || status=$?
  exit "$status"
)
`},
	}
}

func (doc recipeDoc) checkSmokeAuthScope(owned map[ast.Node]bool) error {
	for _, entry := range doc.nodes {
		if entry.location[0] != smokeLocation[0] || owned[entry.Node] {
			continue
		}
		if heading, ok := entry.Node.(*ast.Heading); ok && heading.Level == 2 {
			continue
		}
		return fmt.Errorf("docs/%s: unowned smoke-auth content in %s", installDoc, smokeLocation[0])
	}
	return nil
}

type smokeFixture struct {
	Path     string `json:"path"`
	Manifest string `json:"manifest"`
}

type smokeWhoami struct {
	Kind       string `json:"kind"`
	APIVersion string `json:"api_version"`
}

type smokeKeySet struct {
	Namespace    string `json:"namespace"`
	Name         string `json:"name"`
	AllowedGroup string `json:"allowed_group"`
	WrongGroup   string `json:"wrong_group"`
}

type smokeClient struct {
	Pod             string `json:"pod"`
	Image           string `json:"image"`
	CredentialInput string `json:"credential_input"`
}

type smokeRequest struct {
	Host       string `json:"host"`
	Path       string `json:"path"`
	A2AVersion string `json:"a2a_version"`
	Text       string `json:"text"`
}

type smokeWitness struct {
	Credential string `json:"credential"`
	HTTPStatus int    `json:"http_status"`
	TaskState  string `json:"task_state,omitempty"`
	Echo       string `json:"echo,omitempty"`
}

// Expectations only, not a smoke verdict. A future executor must validate
// the whole handoff before writes, use the Path A context and kubeconfig,
// then require each real response, not merely Agent readiness.
type smokeAuthData struct {
	ContextSlot string          `json:"context_slot"`
	Namespace   string          `json:"namespace"`
	Agent       string          `json:"agent"`
	Fixtures    [2]smokeFixture `json:"fixtures"`
	Whoami      smokeWhoami     `json:"whoami"`
	KeySet      smokeKeySet     `json:"key_set"`
	Client      smokeClient     `json:"client"`
	Request     smokeRequest    `json:"request"`
	Expect      [3]smokeWitness `json:"expect"`
}

// These are exact byte pins of the two reviewed release fixtures. Treat all
// changes, even comments or reformatting, as requiring review. The manifests
// below are trusted projections, not writes of the tagged bytes. No YAML
// decoder, node merging, defaulting or tagged metadata enters the verifier.
func compileSmokeAuth(root string) (smokeAuthData, error) {
	fixtures := [...]struct {
		path, sha256, manifest string
	}{
		{echoSuitePath, "4ed3916b7966921a67306106fd3fc82c96ad4ed30784d60ef801aad1f72f0f0d", `apiVersion: assayd.dev/v1alpha1
kind: EvalSuite
metadata:
  name: echo-suite
spec:
  dataset:
    cases:
      - id: echo-hello
        message: "hello"
        expect:
          contains: "echo: hello"
`},
		{echoAgentPath, "956c003a4bc387604bb352792f58d795b93450e3487578248915476ec5159f5c", `apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: echo
spec:
  runtime:
    image: ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21
    env:
      - name: AGENT_NAME
        value: echo
  gates:
    - evalSuiteRef: echo-suite
`},
	}
	data := smokeAuthData{
		ContextSlot: contextSlot, Namespace: "demo", Agent: "echo",
		Whoami:  smokeWhoami{Kind: "SelfSubjectReview", APIVersion: "authentication.k8s.io/v1"},
		KeySet:  smokeKeySet{Namespace: "assayd-run-demo", Name: "demo-api-keys", AllowedGroup: "demo", WrongGroup: "other"},
		Client:  smokeClient{Pod: "assayd-auth-probe", Image: curlProbeImage, CredentialInput: "curl_config_stdin"},
		Request: smokeRequest{Host: "echo.demo.assayd.internal", Path: "/message:send", A2AVersion: "1.0", Text: "hello"},
		Expect: [3]smokeWitness{
			{Credential: "none", HTTPStatus: 401},
			{Credential: "allowed", HTTPStatus: 200, TaskState: "TASK_STATE_COMPLETED", Echo: "echo: hello"},
			{Credential: "wrong_group", HTTPStatus: 403},
		},
	}
	for i, fixture := range fixtures {
		path := filepath.Join(root, fixture.path)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return smokeAuthData{}, fmt.Errorf("%s: expected a regular smoke-auth fixture", fixture.path)
		}
		if info.Size() > 4096 {
			return smokeAuthData{}, fmt.Errorf("%s: smoke-auth fixture exceeds 4096 bytes", fixture.path)
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return smokeAuthData{}, fmt.Errorf("%s: read smoke-auth fixture: %w", fixture.path, err)
		}
		if fmt.Sprintf("%x", sha256.Sum256(source)) != fixture.sha256 {
			return smokeAuthData{}, fmt.Errorf("%s: differs from reviewed smoke-auth fixture", fixture.path)
		}
		data.Fixtures[i] = smokeFixture{Path: fixture.path, Manifest: fixture.manifest}
	}
	return data, nil
}
