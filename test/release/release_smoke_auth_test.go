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

const (
	smokeHeading = "## 5. First Agent and auth smoke test\n"
	echoSuite    = "examples/echo-suite.yaml"
	echoAgent    = "examples/echo-agent.yaml"
)

func TestSmokeAuthTaggedContract(t *testing.T) {
	install := completeInstallRecipes(t)
	_, smoke, _ := strings.Cut(install, smokeHeading+"\n")
	fixtures, rest, found := strings.Cut(smoke, "**Wait for auth and registration separately.**")
	registration, _, ended := strings.Cut("**Wait for auth and registration separately.**"+rest, "**Run the auth smoke test.**")
	if !found || !ended {
		t.Fatal("cannot locate the fixture and registration blocks in the actual guide")
	}
	for _, tc := range []struct{ name, old, replacement, diagnostic string }{
		{name: "checked walkthrough"},
		{"inline bearer argv", `curl -q --config -`, `curl -q -H "Authorization: Bearer $SMOKE_ALLOWED_KEY"`, "smoke-auth: recipe differs"},
		{"different fixture", "-f examples/echo-suite.yaml", "-f examples/bad-revision.yaml", "smoke-fixtures: recipe differs"},
		{"implicit context", `kubectl --context "${CONTEXT:?}" -n demo exec -i`, "kubectl -n demo exec -i", "smoke-auth: recipe differs"},
		{"unchecked whoami shape", `.kind == "SelfSubjectReview"`, "true", "smoke-auth: recipe differs"},
		{"mutable client image", "curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69", "curlimages/curl:8.11.1", "smoke-auth: recipe differs"},
		{"suite no longer first", "apply -f examples/echo-suite.yaml &&\nkubectl --context \"${CONTEXT:?}\" -n demo apply -f examples/echo-agent.yaml", "apply -f examples/echo-agent.yaml &&\nkubectl --context \"${CONTEXT:?}\" -n demo apply -f examples/echo-suite.yaml", "smoke-fixtures: recipe differs"},
		{"registration before fixtures", fixtures + registration, registration + fixtures, "smoke-register: recipe is out of order"},
		{"missing smoke marker", "<!-- assayd-release:smoke-auth -->\n", "", "missing smoke-auth recipe"},
		{"duplicate smoke marker", pathB, pathB + bashFence("<!-- assayd-release:smoke-auth -->") + "\n", "duplicate smoke-auth recipe"},
		{"real status weakened", `capture_probe wrong-group 403`, `capture_probe wrong-group 200`, "smoke-auth: recipe differs"},
		{"curl nonce removed", `assayd-smoke:$2:`, `assayd-smoke:`, "smoke-auth: recipe differs"},
		{"curl transfer status removed", `%{http_code}:%{exitcode}`, `%{http_code}`, "smoke-auth: recipe differs"},
		{"completed state weakened", `"TASK_STATE_COMPLETED"`, `"TASK_STATE_WORKING"`, "smoke-auth: recipe differs"},
		{"wrong echo", `== "echo: hello"`, `== "wrong: hello"`, "smoke-auth: recipe differs"},
		{"cleanup hides ConfigMap failure", "cleanup assayd-run-demo configmap/demo-api-keys 20s 30s || status=$?", "cleanup assayd-run-demo configmap/demo-api-keys 20s 30s || true", "smoke-cleanup: recipe differs"},
		{"cleanup skips explicit proof", `wait "$2" --for=delete`, `get "$2"`, "smoke-cleanup: recipe differs"},
		{"competing prose", smokeHeading, smokeHeading + "Send the bearer in a pod argument instead.\n\n", "unowned smoke-auth content"},
		{"competing shell", smokeHeading, smokeHeading + "\n" + bashFence("touch poisoned") + "\n", "unowned smoke-auth content"},
		{"shadowed fragment", "### Path B: From a checkout", "### 5. First Agent and auth smoke test\n\n### Path B: From a checkout", "ambiguous recipe fragment #5-first-agent-and-auth-smoke-test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := install
			if tc.old != "" {
				if !strings.Contains(doc, tc.old) {
					t.Fatalf("actual install guide does not contain %q", tc.old)
				}
				doc = strings.Replace(doc, tc.old, tc.replacement, 1)
			}
			dir := t.TempDir()
			writeSmokeTagTree(t, dir, doc, completeSupplyRecipes())
			compileSmokeTag(t, dir, tc.diagnostic)
		})
	}
}

func smokeCheckoutFence(t *testing.T, id string) string {
	t.Helper()
	// Only checkout docs are executed in these fixtures, with stub kubectl.
	guide := readReleaseFixture(t, "../..", "docs/install.md")
	_, rest, marked := strings.Cut(guide, "<!-- assayd-release:"+id+" -->\n```bash\n")
	body, _, closed := strings.Cut(rest, "\n```")
	if !marked || !closed {
		t.Fatalf("cannot locate checkout fence %s", id)
	}
	return body
}

func TestSmokeAuthWalkthroughRequiresTransferExit(t *testing.T) {
	body := smokeCheckoutFence(t, "smoke-auth")
	dir := t.TempDir()
	openssl, err := exec.LookPath("openssl")
	if err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "openssl", `#!/bin/bash
if [[ "$*" == 'rand -hex 16' ]]; then
  if [[ -f generated-run-id && "$FAIL_CRED" == nonce-rng ]]; then
    printf 'unexpected-child-data\n' >&2
    printf '%032d\n' 3
    exit 1
  fi
  : > generated-run-id
fi
exec "$REAL_OPENSSL" "$@"
`)
	writeReleaseFixture(t, dir, "kubectl", `#!/bin/bash
case "$*" in
  *' auth whoami -o json') printf '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"demo-admin"}}}' ;;
  *' get ns -l '*) printf '{"items":[{"metadata":{"name":"assayd-run-demo"}}]}' ;;
  *' get svc '*) printf '{"items":[{"metadata":{"name":"serving"}}]}' ;;
  *' create -f -') /bin/cat >/dev/null ;;
  *' wait '*|*' run '*) : ;;
  *' exec -i '*)
    cfg=$(/bin/cat)
    if [[ "$*" == *-wrong-group* ]]; then
      http=403; body='authorization failed'; cred=wrong-group
    elif [[ "$*" == *-allowed* ]]; then
      http=200; body='{"task":{"status":{"state":"TASK_STATE_COMPLETED"},"metadata":{"agent":"echo"},"artifacts":[{"parts":[{"text":"echo: hello"}]}]}}'; cred=allowed
    else
      http=401; body='authentication failed'; cred=none
    fi
    if [[ "$cred" != none && "$cfg" != 'header = "Authorization: Bearer '* ]]; then exit 99; fi
    if [[ "$cred" == none && -n "$cfg" ]]; then exit 99; fi
    for arg; do if [[ "$arg" == *'Authorization: Bearer'* ]]; then exit 99; fi; done
    curl_exit=0
    if [[ "$FAIL_CRED" == "$cred" ]]; then
      printf 'unexpected-child-data: %s\n' "$cfg" >&2
      curl_exit=18
    fi
    format=''
    args=("$@")
    while (($#)); do
      if [[ "$1" == -w ]]; then format=$2; break; fi
      shift
    done
    marker=${format%:%\{http_code\}:%\{exitcode\}}
    nonce=${marker#*assayd-smoke:}
    if [[ "$nonce" =~ ^[a-f0-9]{32}$ ]]; then
      for ((i=0; i<${#args[@]}; i++)); do
        if [[ "${args[i]}" == -w ]]; then ((i+=1)); continue; fi
        if [[ "${args[i]}" == *"$nonce"* ]]; then exit 96; fi
      done
      if [[ "$cfg" == *"$nonce"* || "$(/usr/bin/env)" == *"$nonce"* ]]; then exit 96; fi
    fi
    printf '%s\n' "$nonce" >> writeouts
    case "$FAIL_CRED:$cred" in
      forged-old:wrong-group) printf '%s\nassayd-smoke:403:0' "$body"; exit 0 ;;
      forged-nonce:wrong-group)
        wrong='11111111111111111111111111111111'
        if [[ "$nonce" == "$wrong" ]]; then wrong='22222222222222222222222222222222'; fi
        printf '%s\nassayd-smoke:%s:403:0' "$body" "$wrong"; exit 0 ;;
    esac
    format=${format//\%\{http_code\}/$http}
    format=${format//\%\{exitcode\}/$curl_exit}
    case "$FAIL_CRED:$cred" in
      body-nul:allowed) printf '%s:\000%s' "${body%%:*}" "${body#*:}" ;;
      max-body:allowed) printf '%*s%s' "$((16384 - ${#body}))" '' "$body" ;;
      oversized-body:allowed) printf '%*s%s' "$((16385 - ${#body}))" '' "$body" ;;
      *) printf '%s' "$body" ;;
    esac
    printf '%b' "$format"
    case "$FAIL_CRED:$cred" in
      trailer-nul:wrong-group) printf '\000' ;;
      trailer-newline:allowed) printf '\n' ;;
      kubectl:allowed) exit 7 ;;
    esac ;;
  *) exit 97 ;;
esac
`)
	for _, tc := range []struct{ name, fail, diagnostic string }{
		{"witness", "", ""},
		{"maximum body", "max-body", ""},
		{"oversized body", "oversized-body", "Auth smoke request failed"},
		{"lost allowed exit", "allowed", "Auth smoke request failed"},
		{"lost forbidden exit", "wrong-group", "Auth smoke request failed"},
		{"extra LF after trailer", "trailer-newline", "Auth smoke request failed"},
		{"NUL after trailer", "trailer-nul", "Auth smoke request failed"},
		{"NUL inside JSON", "body-nul", "Auth smoke request failed"},
		{"nonzero kubectl exit", "kubectl", "Auth smoke request failed"},
		{"forged old trailer", "forged-old", "Auth smoke request failed"},
		{"forged wrong nonce", "forged-nonce", "Auth smoke request failed"},
		{"nonce generator fails with tempting stdout", "nonce-rng", "Auth smoke request failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("/bin/bash", "-e", "-c", body)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + cmd.Dir, "CONTEXT=reviewed-context", "FAIL_CRED=" + tc.fail,
				"REAL_OPENSSL=" + openssl, "SMOKE_NONCE=ambient", "SMOKE_RESPONSE=ambient"}
			out, err := cmd.CombinedOutput()
			for _, private := range []string{"unexpected-child-data", "Bearer ", "TASK_STATE_COMPLETED", "authorization failed"} {
				if strings.Contains(string(out), private) {
					t.Fatal("probe leaked child diagnostics or a response body")
				}
			}
			raw, readErr := os.ReadFile(filepath.Join(cmd.Dir, "writeouts"))
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			if tc.fail == "nonce-rng" && !os.IsNotExist(readErr) {
				t.Fatal("failed nonce generation reached kubectl exec")
			}
			witness := strings.Contains(string(out), "Auth smoke: HTTP 401/200/403 and completed A2A echo")
			nonces := strings.Fields(string(raw))
			if witness && len(nonces) != 3 {
				t.Fatal("expected one distinct curl nonce per probe")
			}
			seen := map[string]bool{}
			for _, nonce := range nonces {
				if len(nonce) != 32 || seen[nonce] || strings.Contains(string(out), nonce) {
					t.Fatal("missing, reused or disclosed curl write-out nonce")
				}
				seen[nonce] = true
			}
			if tc.diagnostic == "" && (err != nil || !witness) || tc.diagnostic != "" && (err == nil || witness || !strings.Contains(string(out), tc.diagnostic)) {
				t.Fatalf("wrong smoke result: %v\n%s", err, out)
			}
		})
	}
}

func TestSmokeAuthCleanupAttemptsBothDeletions(t *testing.T) {
	cleanup := smokeCheckoutFence(t, "smoke-cleanup")
	const (
		configDelete = "--context reviewed-context -n assayd-run-demo delete configmap/demo-api-keys --wait=false --ignore-not-found --request-timeout=20s"
		configWait   = "--context reviewed-context -n assayd-run-demo wait configmap/demo-api-keys --for=delete --timeout=20s --request-timeout=30s"
		podDelete    = "--context reviewed-context -n demo delete pod/assayd-auth-probe --wait=false --ignore-not-found --request-timeout=20s"
		podWait      = "--context reviewed-context -n demo wait pod/assayd-auth-probe --for=delete --timeout=60s --request-timeout=70s"
	)
	dir := t.TempDir()
	writeReleaseFixture(t, dir, "kubectl", `#!/bin/sh
printf '%s\n' "$*" >> calls
case "$*" in
  *' delete configmap/demo-api-keys '*) if [ "$FAIL_DELETE" = cm ]; then printf 'unexpected-child-data: Forbidden\n' >&2; exit 17; fi ;;
  *' delete pod/assayd-auth-probe '*) if [ "$FAIL_DELETE" = pod ]; then printf 'unexpected-child-data: unavailable\n' >&2; exit 29; fi ;;
  *' wait configmap/demo-api-keys '*) if [ "$FAIL_WAIT" = cm ]; then printf 'unexpected-child-data: Forbidden\n' >&2; exit 19; fi ;;
  *' wait pod/assayd-auth-probe '*) if [ "$FAIL_WAIT" = pod ]; then printf 'unexpected-child-data: unavailable\n' >&2; exit 31; fi ;;
  *) exit 97 ;;
esac
`)
	for _, tc := range []struct {
		name, deleteFails, waitFails, diagnostics string
		calls                                     []string
		status                                    int
	}{
		{"both succeed", "", "", "", []string{configDelete, configWait, podDelete, podWait}, 0},
		{"ConfigMap DELETE Forbidden", "cm", "", "delete configmap/demo-api-keys failed (exit 17)\n", []string{configDelete, podDelete, podWait}, 17},
		{"ConfigMap proof Forbidden", "", "cm", "prove deletion of configmap/demo-api-keys failed (exit 19)\n", []string{configDelete, configWait, podDelete, podWait}, 19},
		{"Pod DELETE failed", "pod", "", "delete pod/assayd-auth-probe failed (exit 29)\n", []string{configDelete, configWait, podDelete}, 29},
		{"Pod proof unavailable", "", "pod", "prove deletion of pod/assayd-auth-probe failed (exit 31)\n", []string{configDelete, configWait, podDelete, podWait}, 31},
		{"both errors are reported", "cm", "pod", "delete configmap/demo-api-keys failed (exit 17)\nAuth smoke cleanup: prove deletion of pod/assayd-auth-probe failed (exit 31)\n", []string{configDelete, podDelete, podWait}, 31},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeReleaseFixture(t, dir, "calls", "")
			cmd := exec.Command("/bin/bash", "-e", "-c", cleanup)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + dir, "HOME=" + dir, "CONTEXT=reviewed-context", "FAIL_DELETE=" + tc.deleteFails, "FAIL_WAIT=" + tc.waitFails}
			out, err := cmd.CombinedOutput()
			want := tc.diagnostics
			if want != "" {
				want = "Auth smoke cleanup: " + want
			}
			if status := cmd.ProcessState.ExitCode(); status != tc.status || string(out) != want {
				t.Fatalf("cleanup exit %d (%v), want %d; diagnostics %q, want %q", status, err, tc.status, out, want)
			}
			got := readReleaseFixture(t, dir, "calls")
			if expected := strings.Join(tc.calls, "\n") + "\n"; got != expected {
				t.Fatalf("cleanup calls: got\n%s\nwant\n%s", got, expected)
			}
		})
	}
}

func TestSmokeAuthReviewedFixtures(t *testing.T) {
	install := completeInstallRecipes(t)
	for _, tc := range []struct{ name, path, old, replacement string }{
		{"malformed suite", echoSuite, `contains: "echo: hello"`, "contains: ["},
		{"multi-object suite", echoSuite, "", "\n---\napiVersion: v1\nkind: Secret\nmetadata: {name: unexpected}\n"},
		{"oversized fixture", echoSuite, "", "\n# " + strings.Repeat("x", 4096)},
		{"fixture comments also pinned", echoAgent, "# Apply this after echo-suite.yaml.", "# Reviewed instructions changed."},
		{"wrong eval expectation", echoSuite, "echo: hello\"", "wrong: hello\""},
		{"extra agent metadata", echoAgent, "  name: echo\n", "  name: echo\n  finalizers: [example.org/hold]\n"},
		{"duplicate image", echoAgent, "    env:\n", "    image: other.invalid/unreviewed:latest\n    env:\n"},
		{"fixture absent", echoAgent, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeSmokeTagTree(t, dir, install, completeSupplyRecipes())
			fixture := readReleaseFixture(t, dir, tc.path)
			diagnostic := tc.path + ": differs from reviewed smoke-auth fixture"
			switch {
			case tc.old == "" && tc.replacement == "":
				if err := os.Remove(filepath.Join(dir, tc.path)); err != nil {
					t.Fatal(err)
				}
				diagnostic = tc.path + ": expected a regular smoke-auth fixture"
			case tc.old == "":
				writeReleaseFixture(t, dir, tc.path, fixture+tc.replacement)
				if len(fixture+tc.replacement) > 4096 {
					diagnostic = tc.path + ": smoke-auth fixture exceeds 4096 bytes"
				}
			default:
				if !strings.Contains(fixture, tc.old) {
					t.Fatalf("actual fixture does not contain %q", tc.old)
				}
				writeReleaseFixture(t, dir, tc.path, strings.Replace(fixture, tc.old, tc.replacement, 1))
			}
			compileSmokeTag(t, dir, diagnostic)
		})
	}
}

func TestSmokeAuthPreflightRefusesChangedTaggedFixture(t *testing.T) {
	dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", completeInstallRecipes(t))
	// The valid checkout still exists. Only the tag's blob differs.
	writeReleaseFixture(t, dir, "echo-agent.doc", readReleaseFixture(t, dir, "echo-agent.doc")+"\n---\n{}\n")
	image, _ := ociFixture(t, dir, "success")
	writeReleaseFixture(t, dir, "input.json", strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1))
	scratch := t.TempDir()
	out, err := runVerifier(t, dir, `source "$VERIFIER"; _release_preflight_worker "$SCRATCH" "$TAG" input.json`,
		"SCRATCH="+scratch, "TAG="+modernTag)
	if err == nil || !strings.Contains(out, echoAgent+": differs from reviewed smoke-auth fixture") {
		t.Fatalf("tagged fixture drift was not refused: %v\n%s", err, out)
	}
	if calls := readReleaseFixture(t, dir, "oci.calls"); calls != "" {
		t.Errorf("bad tagged fixture reached OCI: %q", calls)
	}
	if _, err := os.Stat(filepath.Join(scratch, "consumer.json")); !os.IsNotExist(err) {
		t.Errorf("bad tagged fixture left a handoff: %v", err)
	}
}

func writeSmokeTagTree(t *testing.T, dir, install, supply string) {
	t.Helper()
	for _, subdir := range []string{"docs", "examples"} {
		if err := os.Mkdir(filepath.Join(dir, subdir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseFixture(t, dir, "docs/install.md", install)
	writeReleaseFixture(t, dir, "docs/supply-chain.md", supply)
	for _, path := range []string{echoSuite, echoAgent, badRevision} {
		writeReleaseFixture(t, dir, path, readReleaseFixture(t, "../..", path))
	}
}

func compileSmokeTag(t *testing.T, dir, diagnostic string) {
	t.Helper()
	got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_recipe_data "$PWD" "$TAG" "$COMMIT" "$CHART" "$IMAGE" > consumer.json`,
		"TAG="+modernTag, "COMMIT="+recordCommit, "CHART="+chartDigest, "IMAGE="+imageDigest)
	data := readReleaseFixture(t, dir, "consumer.json")
	if diagnostic != "" {
		if err == nil || !strings.Contains(got, diagnostic) || data != "" {
			t.Fatalf("want refusal %q and no data, got %v\n%s\n%s", diagnostic, err, got, data)
		}
		return
	}
	if err != nil {
		t.Fatalf("reviewed smoke-auth contract refused: %v\n%s", err, got)
	}
	checkSmokeAuthHandoff(t, []byte(data))
}

func checkSmokeAuthHandoff(t *testing.T, data []byte) {
	t.Helper()
	var handoff struct {
		SmokeAuth json.RawMessage `json:"smoke_auth"`
	}
	if err := json.Unmarshal(data, &handoff); err != nil {
		t.Fatal(err)
	}
	var contract map[string]any
	if err := json.Unmarshal(handoff.SmokeAuth, &contract); err != nil {
		t.Fatalf("no smoke-auth data: %v", err)
	}
	fixtures, ok := contract["fixtures"].([]any)
	if !ok || len(fixtures) != 2 {
		t.Fatalf("want exactly two ordered fixtures, got %v", contract["fixtures"])
	}
	for i, path := range []string{echoSuite, echoAgent} {
		fixture, ok := fixtures[i].(map[string]any)
		if !ok || len(fixture) != 2 || fixture["path"] != path {
			t.Fatalf("wrong fixture %d: %v, want %s", i, fixtures[i], path)
		}
		if manifest, ok := fixture["manifest"].(string); !ok || manifest != reviewedProjection(t, path) {
			t.Fatalf("generated manifest differs from the exact reviewed bytes in %s", path)
		}
	}
	delete(contract, "fixtures")
	var want map[string]any
	if err := json.Unmarshal([]byte(`{
  "context_slot":"CONTEXT", "namespace":"demo", "agent":"echo",
  "whoami":{"kind":"SelfSubjectReview","api_version":"authentication.k8s.io/v1"},
  "key_set":{"namespace":"assayd-run-demo","name":"demo-api-keys","allowed_group":"demo","wrong_group":"other"},
  "client":{"pod":"assayd-auth-probe","image":"curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69","credential_input":"curl_config_stdin"},
  "request":{"host":"echo.demo.assayd.internal","path":"/message:send","a2a_version":"1.0","text":"hello"},
  "expect":[{"credential":"none","http_status":401},{"credential":"allowed","http_status":200,"task_state":"TASK_STATE_COMPLETED","echo":"echo: hello"},{"credential":"wrong_group","http_status":403}]
}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(contract, want) {
		t.Fatalf("unexpected smoke-auth contract (no executable commands or runtime secrets permitted):\ngot  %+v\nwant %+v", contract, want)
	}
}

// Compare the whole projection, not just the first decoded YAML object.
// Only full-line comments are removed from the reviewed source.
func reviewedProjection(t *testing.T, path string) string {
	t.Helper()
	var want strings.Builder
	for _, line := range strings.SplitAfter(readReleaseFixture(t, "../..", path), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			want.WriteString(line)
		}
	}
	return want.String()
}
