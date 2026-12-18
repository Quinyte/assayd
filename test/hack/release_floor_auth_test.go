// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestPublishedFloorAuthRejectsInvalidHandoff(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	buildFloorTool(t, bin, "release-pin")
	compiled := floorInstallRecipes(t, bin)
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing", nil},
		{"context", func(m map[string]any) { m["context_slot"] = "ambient" }},
		{"namespace", func(m map[string]any) { m["namespace"] = "default" }},
		{"agent", func(m map[string]any) { m["agent"] = "decoy" }},
		{"extra executable", func(m map[string]any) { m["argv"] = []string{"bash", "-c", "false"} }},
		{"extra nested field", func(m map[string]any) { m["client"].(map[string]any)["env"] = "not accepted" }},
		{"fixture order", func(m map[string]any) { s := m["fixtures"].([]any); s[0], s[1] = s[1], s[0] }},
		{"fixture manifest", func(m map[string]any) {
			f := m["fixtures"].([]any)[1].(map[string]any)
			f["manifest"] = f["manifest"].(string) + "---\nkind: Pod\n"
		}},
		{"whoami", func(m map[string]any) { m["whoami"].(map[string]any)["api_version"] = "authentication.k8s.io/v1beta1" }},
		{"key group", func(m map[string]any) { m["key_set"].(map[string]any)["wrong_group"] = "demo" }},
		{"client image", func(m map[string]any) { m["client"].(map[string]any)["image"] = "curlimages/curl:8.11.1" }},
		{"credential channel", func(m map[string]any) { m["client"].(map[string]any)["credential_input"] = "argv" }},
		{"request path", func(m map[string]any) { m["request"].(map[string]any)["path"] = "/not-message-send" }},
		{"witness status", func(m map[string]any) { m["expect"].([]any)[2].(map[string]any)["http_status"] = 200 }},
		{"witness extra", func(m map[string]any) { m["expect"] = append(m["expect"].([]any), m["expect"].([]any)[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := floorInstallHandoff(t, fixture, "valid-install", func(m map[string]any) {
				if tc.mutate != nil {
					var auth map[string]any
					if err := json.Unmarshal(compiled.SmokeAuth, &auth); err != nil {
						t.Fatal(err)
					}
					tc.mutate(auth)
					m["smoke_auth"] = auth
				}
			})
			for _, tool := range []string{"helm", "kind", "kubectl", "docker", "release-operator"} {
				writeFloorFile(t, filepath.Join(fixture, tool), []byte("#!/bin/bash\n: > \"${0%/*}/called\"\nexit 99\n"), 0o700)
			}
			cmd := exec.Command(filepath.Join(bin, "release-floor"), "floor-auth", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture, "TMPDIR="+fixture)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "smoke_auth") || strings.Contains(string(out), "PASS a3:") {
				t.Fatalf("expected smoke_auth rejection: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(fixture, "called")); !os.IsNotExist(err) {
				t.Fatalf("bad smoke_auth reached a subprocess: %v", err)
			}
		})
	}
}

// The fixture emits the reviewed responder's HTTP+JSON envelope and curl's
// actual stdout framing. Nonzero exec can also emit convincing stdout.
const floorAuthCases = `  'kubectl '*' create namespace demo') : ;;
  'kubectl '*' -n demo apply -f -') /bin/cat >> "$fixture/auth-fixtures" ;;
  'kubectl '*' -n demo wait agent/echo --for='*)
    if [[ "$scenario" == not-ready && "$*" == *--for=condition=Ready* ]]; then exit 2; fi ;;
  'kubectl '*' auth whoami -o json')
    case "$scenario" in
      wrong-whoami) printf '{"kind":"Status","status":{"userInfo":{"username":"admin","groups":["kubeadm:cluster-admins"]}}}'; exit 0 ;;
      wrong-writer) printf '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"admin","groups":["system:authenticated"]}}}'; exit 0 ;;
    esac
    printf '{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"admin","groups":["kubeadm:cluster-admins"]}}}' ;;
  'kubectl '*' get ns -l assayd.dev/agent-namespace=demo -o json')
    printf '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"assayd-run-demo"}}]}' ;;
  'kubectl '*' -n assayd-gateway get svc -l gateway.networking.k8s.io/gateway-name=assayd -o json')
    if [[ "$scenario" == bad-service ]]; then svc='bad.example'; else svc='discovered-assayd'; fi
    printf '{"apiVersion":"v1","kind":"List","items":[{"metadata":{"name":"%s","namespace":"assayd-gateway"}}]}' "$svc" ;;
  'kubectl '*' create -f -')
    /bin/cat > "$fixture/auth-keys.json"
    if [[ "$scenario" == key-create-fails ]]; then printf 'unexpected-child-data\n' >&2; exit 7; fi ;;
  'kubectl '*' -n demo run assayd-auth-probe '*)
    [[ "$*" == *' --image=curlimages/curl@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69 --command -- sleep '"${clientLifetime:-300}" ]] || exit 72 ;;
  'kubectl '*' -n demo wait pod/assayd-auth-probe --for=condition=Ready '*) : ;;
  'kubectl '*' -n assayd-run-demo wait configmap/demo-api-keys --for=delete --timeout=20s'|'kubectl '*' -n demo wait pod/assayd-auth-probe --for=delete --timeout=60s')
    case "$scenario:$*" in
      proof-key-forbidden:*configmap/demo-api-keys*) printf 'configmap/demo-api-keys condition met\n'; printf 'unexpected-child-data: Forbidden\n' >&2; exit 13 ;;
      proof-pod-unavailable:*pod/assayd-auth-probe*) printf 'pod/assayd-auth-probe condition met\n'; printf 'unexpected-child-data: unavailable\n' >&2; exit 23 ;;
      proof-pod-present:*pod/assayd-auth-probe*) printf 'unexpected-child-data: timed out waiting for deletion\n' >&2; exit 1 ;;
    esac
    if [[ "$scenario" != already-absent ]]; then printf 'resource deleted\n'; fi ;;
  'kubectl '*' -n assayd-run-demo delete configmap/demo-api-keys '*|'kubectl '*' -n demo delete pod/assayd-auth-probe '*)
    if [[ "$scenario" == already-absent ]]; then printf 'No resources found\n'; fi
    for arg; do [[ "$arg" != --ignore-not-found ]] || found=1; done
    [[ ${found:-0} == 1 ]] || exit 75
    if [[ "$scenario" == cleanup-keys && "$*" == *configmap/demo-api-keys* ]] || [[ "$scenario" == cleanup-pod && "$*" == *pod/assayd-auth-probe* ]]; then
      printf 'unexpected-child-data\n' >&2; exit 7
    fi ;;
  'kubectl '*' -n demo exec -i assayd-auth-probe -- curl '*)
    config=$(/bin/cat)
    # The first line is curl config syntax, not a shell argument. The doubled
    # slash becomes a single slash in curl's write-out format.
    IFS= read -r framing <<< "$config"
    pattern='^write-out = "\\\\nassayd-smoke:([a-f0-9]{32}):%\{http_code\}:%\{exitcode\}"$'
    [[ "$framing" =~ $pattern ]] || exit 76
    nonce=${BASH_REMATCH[1]}
    format="\nassayd-smoke:$nonce:%{http_code}:%{exitcode}"
    env=$(/usr/bin/env)
    [[ "$*" != *"$nonce"* && "$env" != *"$nonce"* ]] || exit 76
    # Keep only a hash in the trace for the fresh-marker assertion, never
    # the locally generated nonce or the private config that carried it.
    printf '%s' "$nonce" | /usr/bin/shasum -a 256 >> "$fixture/transfer-markers"
    cred=none key=''
    if [[ "$config" != "$framing" ]]; then
      header=${config#*$'\n'}
      key=${header#*Bearer }; key=${key%\"}
      [[ "$key" =~ ^[a-f0-9]{64}$ && "$header" == "header = \"Authorization: Bearer $key\"" ]] || exit 73
      [[ " $* " != *"$key"* && "$env" != *"$key"* ]] || exit 73
      keys=$(<"$fixture/auth-keys.json")
      [[ "$keys" != *"$key"* ]] || exit 73
      hash=$(printf '%s' "$key" | /usr/bin/shasum -a 256)
      case "$keys" in
        *"${hash%% *}"'\",\"metadata\":{\"group\":\"demo\"}}"'*) cred=allowed ;;
        *"${hash%% *}"'\",\"metadata\":{\"group\":\"other\"}}"'*) cred=wrong_group ;;
        *) exit 74 ;;
      esac
    fi
    old=''; if [[ -f "$fixture/auth-responses" ]]; then old=$(<"$fixture/auth-responses"); fi
    body='' curl_exit=0 exec_exit=0
    case "$cred" in
      none)
        code=401
        if [[ "$scenario" == convergence && -z "$old" ]]; then code=404; fi
        if [[ "$scenario" == anonymous-open ]]; then code=200; fi
        if [[ "$scenario" == anonymous-wrong ]]; then code=403; fi
        if [[ "$scenario" == route-flaps && "$old" == *allowed* ]]; then code=404; fi ;;
      allowed)
        code=200; body=$(<"$fixture/echo-response.json")
        if [[ ( "$scenario" == convergence || "$scenario" == route-flaps ) && "$old" != *allowed* ]]; then code=401; fi
        case "$scenario" in
          transport) exec_exit=7; printf 'unexpected-child-data: %s\n' "$key" >&2 ;;
          lost-exec-allowed) curl_exit=18; printf 'unexpected-child-data: %s\n' "$key" >&2 ;;
          deadline) code=401 ;;
          cancel) kill -TERM "$PPID"; exec /bin/sleep 5 ;;
          bad-framing) printf '%s 200' "$body"; exit 0 ;;
          oversized-body) printf '%16384s' ''; ;;
          no-http-status) code=000 ;;
          wrong-code) code=503 ;;
          malformed) body="unexpected-child-data: $key" ;;
          rpc) body="{\"jsonrpc\":\"2.0\",\"error\":{\"message\":\"unexpected-child-data: $key\"}}" ;;
          rpc-and-task) body="{\"error\":{},${body#\{}" ;;
          baseline-no-echo) if [[ "$old" == *wrong_group:403* ]]; then body='{}'; fi ;;
          wrong-echo) body=${body/echo: hello/echo: hello!} ;;
          wrong-agent) body=${body/\"agent\":\"echo\"/\"agent\":\"other\"} ;;
          nonterminal) body=${body/TASK_STATE_COMPLETED/TASK_STATE_WORKING} ;;
          missing-id) body=${body/\"id\":\"task-7\",/} ;;
          conflicting-part) body=${body/\"text\":/\"data\":{},\"text\":} ;;
          two-json) body="$body$body" ;;
          duplicate) body="${body%?},\"task\":null}" ;;
        esac ;;
      wrong_group)
        code=403
        if [[ "$scenario" == wrong-group-open ]]; then code=200; body=$(<"$fixture/echo-response.json"); fi
        if [[ "$scenario" == wrong-group-unknown ]]; then code=401; fi
        if [[ "$scenario" == wrong-group-transport ]]; then exec_exit=7; fi
        if [[ "$scenario" == lost-exec-forbidden ]]; then curl_exit=28; printf 'unexpected-child-data: %s\n' "$key" >&2; fi ;;
    esac
    if [[ -f "$fixture/candidate-applied" && "$cred" == allowed ]]; then
      : > "$fixture/candidate-probed"
      case "$scenario" in
        post-wrong-echo) body=${body/echo: hello/wrong: hello} ;;
        post-no-echo) body='{}' ;;
        post-no-trailer) printf '%s' "$body"; exit 0 ;;
        post-404) code=404 ;;
        post-403) code=403 ;;
        post-transport) exec_exit=7; printf 'unexpected-child-data: %s %s\n' "$key" "$nonce" >&2 ;;
      esac
    fi
    case "$code" in
      401) body='authentication failed' ;;
      403) body='authorization failed' ;;
      404) body='route not found' ;;
    esac
    case "$scenario:$cred" in
      malformed-route:none) if [[ -z "$old" ]]; then code=404; body='other HTTP 404'; fi ;;
      malformed-key:allowed) if [[ "$old" != *allowed* ]]; then code=401; body="{\"error\":\"unexpected-child-data: $key\"}"; fi ;;
      malformed-denial:wrong_group) body='';;
    esac
    if [[ "$exec_exit" == 0 ]]; then printf '%s:%s\n' "$cred" "$code" >> "$fixture/auth-responses"; fi
    marker=${format%:%\{http_code\}:%\{exitcode\}}
    format=${format//\%\{http_code\}/$code}
    format=${format//\%\{exitcode\}/$curl_exit}
    case "$scenario:$cred" in
      forged-old-trailer:wrong_group) printf '%s\nassayd-smoke:403:0' "$body"; exit 0 ;;
      forged-wrong-nonce:wrong_group)
        wrong='11111111111111111111111111111111'
        if [[ "$nonce" == "$wrong" ]]; then wrong='22222222222222222222222222222222'; fi
        printf '%s\nassayd-smoke:%s:403:0' "$body" "$wrong"; exit 0 ;;
      missing-exit:allowed) format="$marker:200:" ;;
      extra-stdout:allowed) format="$format\nunexpected-child-data: $key" ;;
      padded-exit:allowed) format="$marker:200:00" ;;
      trailing-newline:allowed) format="$format\n" ;;
    esac
    printf '%s' "$body"; printf '%b' "$format"
    exit "$exec_exit" ;;
`

func TestPublishedSmokeRequiresPositiveAndNegativeTraffic(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"release-floor", "release-operator", "release-pin"} {
		buildFloorTool(t, bin, name)
	}
	compiled := floorInstallRecipes(t, bin)
	for _, tc := range []struct {
		name, diagnostic, responses string
		cleanup                     bool
	}{
		{"witness", "", "none:401 allowed:200 wrong_group:403", true},
		{"convergence", "", "none:404 none:401 allowed:401 none:401 allowed:200 wrong_group:403", true},
		{"route-flaps", "none: HTTP 404", "none:401 allowed:401 none:404", true},
		{"malformed-route", "none: HTTP 404 without the expected Gateway response", "none:404", true},
		{"malformed-key", "allowed: HTTP 401 without the expected Gateway response", "none:401 allowed:401", true},
		{"malformed-denial", "wrong_group: HTTP 403 without the expected Gateway response", "none:401 allowed:200 wrong_group:403", true},
		{"anonymous-open", "none: HTTP 200", "none:200", true},
		{"anonymous-wrong", "none: HTTP 403", "none:403", true},
		{"wrong-group-open", "wrong_group: HTTP 200", "none:401 allowed:200 wrong_group:200", true},
		{"wrong-group-unknown", "wrong_group: HTTP 401", "none:401 allowed:200 wrong_group:401", true},
		{"wrong-group-transport", "wrong_group: exit 7", "none:401 allowed:200", true},
		{"wrong-code", "allowed: HTTP 503", "none:401 allowed:503", true},
		{"transport", "allowed: exit 7", "none:401", true},
		{"lost-exec-allowed", "allowed: curl exit 18 (HTTP 200)", "none:401 allowed:200", true},
		{"lost-exec-forbidden", "wrong_group: curl exit 28 (HTTP 403)", "none:401 allowed:200 wrong_group:403", true},
		{"forged-old-trailer", "wrong_group: invalid HTTP framing", "none:401 allowed:200 wrong_group:403", true},
		{"forged-wrong-nonce", "wrong_group: invalid HTTP framing", "none:401 allowed:200 wrong_group:403", true},
		{"deadline", "allowed: HTTP 401 while waiting for convergence: context deadline exceeded", "none:401 allowed:401", true},
		{"missing-exit", "allowed: invalid HTTP framing", "none:401 allowed:200", true},
		{"extra-stdout", "allowed: invalid HTTP framing", "none:401 allowed:200", true},
		{"padded-exit", "allowed: invalid HTTP framing", "none:401 allowed:200", true},
		{"trailing-newline", "allowed: invalid HTTP framing", "none:401 allowed:200", true},
		{"bad-framing", "allowed: invalid HTTP framing", "none:401", true},
		{"oversized-body", "allowed: invalid HTTP framing", "none:401 allowed:200", true},
		{"no-http-status", "allowed: invalid HTTP framing", "none:401 allowed:000", true},
		{"malformed", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"rpc", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"rpc-and-task", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"wrong-echo", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"wrong-agent", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"nonterminal", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"missing-id", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"conflicting-part", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"two-json", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"duplicate", "allowed: invalid completed A2A echo", "none:401 allowed:200", true},
		{"not-ready", "wait for Ready Agent: exit 2", "", true},
		{"key-create-fails", "create key set: exit 7", "", true},
		{"wrong-whoami", "check API-key writer", "", false},
		{"wrong-writer", "check API-key writer", "", false},
		{"bad-service", "discover serving Gateway Service", "", false},
		{"cleanup-keys", "delete key set: exit 7", "none:401 allowed:200 wrong_group:403", true},
		{"cleanup-pod", "delete client Pod: exit 7", "none:401 allowed:200 wrong_group:403", true},
		{"proof-key-forbidden", "prove key set deletion: exit 13", "none:401 allowed:200 wrong_group:403", true},
		{"proof-pod-unavailable", "prove client Pod deletion: exit 23", "none:401 allowed:200 wrong_group:403", true},
		{"proof-pod-present", "prove client Pod deletion: exit 1", "none:401 allowed:200 wrong_group:403", true},
		{"already-absent", "", "none:401 allowed:200 wrong_group:403", true},
		{"cancel", "allowed: context canceled", "none:401", true},
		{"delete-fail", "retaining private row directory", "none:401 allowed:200 wrong_group:403", true},
		{"wrong-runtime", "verify running operator identity", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, archive := floorInstallHandoff(t, fixture, tc.name, func(m map[string]any) { m["path_a"] = compiled.PathA; m["smoke_auth"] = compiled.SmokeAuth })
			floorInstallStubs(t, fixture, tc.name)
			installFloorAuthStub(t, fixture, "", "300")
			scratch := filepath.Join(fixture, "row-scratch")
			if err := os.Mkdir(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			tool := filepath.Join(bin, "release-floor")
			if tc.name == "deadline" {
				tool = buildFloorAuthDeadlineTool(t)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, tool, "floor-auth", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture+string(os.PathListSeparator)+bin, "TMPDIR="+scratch, "DOCKER_HOST=unix:///fixture/docker.sock")
			out, err := cmd.CombinedOutput()
			log, readErr := os.ReadFile(filepath.Join(fixture, "calls"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			trace := string(log)
			checkFloorAuthPrivacy(t, fixture, trace, out)
			if tc.diagnostic == "" {
				const witness = "auth smoke echo.demo.assayd.internal/message:send: none=401 allowed=200 wrong_group=403; echo TASK_STATE_COMPLETED: echo: hello\n"
				if err != nil || strings.Count(string(out), witness) != 1 || strings.Count(string(out), "PASS a3:") != 1 || !strings.HasSuffix(string(out), "PASS a3:floor-auth\n") {
					t.Fatalf("expected exactly one auth-only witness: %v\n%s\n%s", err, out, trace)
				}
			} else if err == nil || !strings.Contains(string(out), tc.diagnostic) || strings.Contains(string(out), "PASS a3:") || strings.Contains(string(out), "none=401 allowed=200") {
				t.Fatalf("expected %q without auth witness/PASS: %v\n%s\n%s", tc.diagnostic, err, out, trace)
			}
			// All private bearer strings are 64 lowercase hex digits. Evidence may
			// include verified SHA-256 digests (explicitly prefixed), but not bare keys.
			if strings.Contains(string(out), "unexpected-child-data") || regexp.MustCompile(`(^|[^a-zA-Z0-9:])[0-9a-f]{64}\b`).Match(out) {
				t.Fatal("child data or raw key escaped auth diagnostics")
			}
			responses, readErr := os.ReadFile(filepath.Join(fixture, "auth-responses"))
			if readErr != nil && !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			if got := strings.Join(strings.Fields(string(responses)), " "); got != tc.responses {
				t.Fatalf("wrong probe transitions: %q, want %q", got, tc.responses)
			}
			checkFloorAuthCalls(t, trace, archive, tc.cleanup, tc.name)
			if tc.name == "witness" {
				checkFloorAuthWrites(t, fixture, compiled.SmokeAuth)
			}
			entries, err := os.ReadDir(scratch)
			if err != nil {
				t.Fatal(err)
			}
			if (len(entries) != 0) != (tc.name == "delete-fail") {
				t.Fatalf("unexpected custody after %s: %v", tc.name, entries)
			}
		})
	}
}

// Pass a short budget through the internal seam while preserving the real CLI,
// subprocesses and cleanup. The overlay is build-only; production accepts no
// flag or environment variable that can change the convergence window.
func buildFloorAuthDeadlineTool(t *testing.T) string {
	t.Helper()
	return buildFloorOverlay(t, "auth.go", "return runFloorAuthWithin(ctx, dir, supervised, 2*time.Minute)",
		"return runFloorAuthWithin(ctx, dir, supervised, 1750*time.Millisecond)")
}

func buildFloorOverlay(t *testing.T, file, original, replacement string) string {
	t.Helper()
	root := repoRoot(t)
	source := filepath.Join(root, "hack", "release-floor", file)
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), original) != 1 {
		t.Fatalf("cannot locate the floor deadline seam in %s", file)
	}
	dir := t.TempDir()
	patched := filepath.Join(dir, file)
	writeFloorFile(t, patched, []byte(strings.Replace(string(data), original, replacement, 1)), 0o600)
	mapping, err := json.Marshal(map[string]map[string]string{"Replace": {source: patched}})
	if err != nil {
		t.Fatal(err)
	}
	overlay, bin := filepath.Join(dir, "overlay.json"), filepath.Join(dir, "release-floor")
	writeFloorFile(t, overlay, mapping, 0o600)
	cmd := exec.Command("go", "build", "-buildvcs=false", "-overlay", overlay, "-o", bin, "./hack/release-floor")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build release-floor with short deadline: %v\n%s", err, out)
	}
	return bin
}

func installFloorAuthStub(t *testing.T, fixture, extra, clientLifetime string) {
	t.Helper()
	kubectl := filepath.Join(fixture, "kubectl")
	stub, err := os.ReadFile(kubectl)
	if err != nil {
		t.Fatal(err)
	}
	marker := "case \"$tool $*\" in\n"
	// Put the auth/hold-specific cases before generic wait/apply replies.
	writeFloorFile(t, kubectl, []byte(strings.Replace(string(stub), marker, "clientLifetime="+clientLifetime+"\n"+marker+extra+floorAuthCases, 1)), 0o700)
	const echo = `{"task":{"id":"task-7","contextId":"ctx-7","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"artifactId":"artifact-7","name":"echo","parts":[{"text":"echo: hello"}]}],"metadata":{"agent":"echo","gateway":"http://assayd.assayd-gateway.svc.cluster.local:8081"}}}`
	writeFloorFile(t, filepath.Join(fixture, "echo-response.json"), []byte(echo+"\n"), 0o600)
}

func checkFloorAuthPrivacy(t *testing.T, fixture, trace string, out []byte) {
	t.Helper()
	if strings.Contains(trace, "assayd-smoke:") || strings.Contains(string(out), "assayd-smoke:") || strings.Contains(string(out), "unexpected-child-data") ||
		regexp.MustCompile(`(^|[^a-zA-Z0-9:])[0-9a-f]{64}\b`).Match(out) {
		t.Fatal("private transfer framing, child data or raw key escaped to args or diagnostics")
	}
	hashes, err := os.ReadFile(filepath.Join(fixture, "transfer-markers"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(hashes)), "\n") {
		if line == "" {
			continue
		}
		if seen[line] {
			t.Fatal("write-out nonce reused")
		}
		seen[line] = true
	}
}

func checkFloorAuthCalls(t *testing.T, trace, archive string, cleanup bool, scenario string) {
	t.Helper()
	stages := []string{"\trollout\tstatus\tdeploy/assayd\t", "\tinstall\tassayd\t" + archive + "\t-n\tdefault\t-f\t", "\tget\t-o\tjson\tnodes\ta3-node\t", "\tget\t-o\tjson\tdeployments.apps\tassayd-agent-operator\t", "\tcreate\tnamespace\tdemo\t"}
	if scenario == "wrong-runtime" {
		stages = stages[:3]
	}
	if cleanup {
		stages = append(stages, "\t-n\tdemo\tapply\t-f\t-\t", "\t-n\tdemo\tapply\t-f\t-\t",
			"\twait\tagent/echo\t--for=jsonpath={.status.auth.mode}=apikey\t--timeout=600s\t",
			"\twait\tagent/echo\t--for=condition=Registered\t--timeout=120s\t",
			"\tauth\twhoami\t-o\tjson\t", "\tget\tns\t-l\tassayd.dev/agent-namespace=demo\t",
			"\t-n\tassayd-gateway\tget\tsvc\t-l\tgateway.networking.k8s.io/gateway-name=assayd\t",
			"\tcreate\t-f\t-\t")
		if scenario != "key-create-fails" {
			stages = append(stages, "\twait\tagent/echo\t--for=condition=Ready\t--timeout=120s\t")
		}
		if scenario != "key-create-fails" && scenario != "not-ready" {
			stages = append(stages, "\trun\tassayd-auth-probe\t--restart=Never\t--image=", "\twait\tpod/assayd-auth-probe\t--for=condition=Ready\t--timeout=120s\t", "\texec\t-i\t")
		}
		stages = append(stages, "\t-n\tassayd-run-demo\tdelete\tconfigmap/demo-api-keys\t--wait=false\t--ignore-not-found\t")
		if scenario != "cleanup-keys" {
			stages = append(stages, "\t-n\tassayd-run-demo\twait\tconfigmap/demo-api-keys\t--for=delete\t--timeout=20s\t")
		}
		stages = append(stages, "\t-n\tdemo\tdelete\tpod/assayd-auth-probe\t--wait=false\t--ignore-not-found\t")
		if scenario != "cleanup-pod" {
			stages = append(stages, "\t-n\tdemo\twait\tpod/assayd-auth-probe\t--for=delete\t--timeout=60s\t")
		}
	}
	stages = append(stages, "docker\tcontainer\trm\t--force\t--volumes\t")
	if scenario != "delete-fail" {
		stages = append(stages, "docker\tcontainer\tls\t")
	}
	undone := trace
	for _, stage := range stages {
		_, rest, ok := strings.Cut(undone, stage)
		if !ok {
			t.Fatalf("missing ordered stage %q:\n%s", stage, trace)
		}
		undone = rest
	}
	if !cleanup && (strings.Contains(trace, "\tcreate\t-f\t-\t") || strings.Contains(trace, "\texec\t-i\t")) {
		t.Fatalf("failed prerequisites reached auth writes or probes:\n%s", trace)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(trace, "\n") {
		if !strings.Contains(line, "\texec\t-i\t") {
			continue
		}
		_, rest, ok := strings.Cut(line, "\t--data\t")
		if !ok {
			t.Fatal("missing A2A body")
		}
		body, url, _ := strings.Cut(rest, "\t")
		if url != "http://discovered-assayd.assayd-gateway.svc.cluster.local:8080/message:send\t" || !strings.Contains(line, "\tcurl\t-q\t--config\t-\t--noproxy\t*\t-sS\t--max-time\t8\t--max-filesize\t16384\t-H\tHost: echo.demo.assayd.internal\t-H\tA2A-Version: 1.0\t-H\tContent-Type: application/json\t--data\t") {
			t.Fatal("probe not scoped to reviewed route and curl settings")
		}
		var wire struct {
			Message struct {
				ID    string `json:"messageId"`
				Role  string
				Parts []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(body), &wire); err != nil || wire.Message.ID == "" || seen[wire.Message.ID] || wire.Message.Role != "ROLE_USER" || len(wire.Message.Parts) != 1 || wire.Message.Parts[0].Text != "hello" {
			t.Fatal("invalid or reused A2A request")
		}
		seen[wire.Message.ID] = true
	}
}

func checkFloorAuthWrites(t *testing.T, fixture string, compiled json.RawMessage) {
	t.Helper()
	var expected struct{ Fixtures []struct{ Manifest string } }
	if err := json.Unmarshal(compiled, &expected); err != nil || len(expected.Fixtures) != 2 {
		t.Fatalf("expected independently compiled fixture pair: %v", err)
	}
	manifests, err := os.ReadFile(filepath.Join(fixture, "auth-fixtures"))
	if err != nil || string(manifests) != expected.Fixtures[0].Manifest+expected.Fixtures[1].Manifest {
		t.Fatalf("did not apply the reviewed suite and Agent in order: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(fixture, "auth-keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		APIVersion, Kind string
		Metadata         struct {
			Name, Namespace string
			Labels          map[string]string
		}
		Data map[string]string
	}
	if err := json.Unmarshal(raw, &cm); err != nil || cm.APIVersion != "v1" || cm.Kind != "ConfigMap" ||
		cm.Metadata.Name != "demo-api-keys" || cm.Metadata.Namespace != "assayd-run-demo" || cm.Metadata.Labels["assayd.dev/api-keys"] != "true" || len(cm.Data) != 2 {
		t.Fatalf("bad key ConfigMap: %v", err)
	}
	var hashes []string
	for _, key := range []struct{ name, group string }{{"demo-client", "demo"}, {"other-client", "other"}} {
		pattern := regexp.MustCompile(`^\{"keyHash":"(sha256:[a-f0-9]{64})","metadata":\{"group":"` + key.group + `"\}\}$`)
		match := pattern.FindStringSubmatch(cm.Data[key.name])
		if len(match) != 2 {
			t.Fatalf("key set did not contain just the hash and group for %s", key.name)
		}
		hashes = append(hashes, match[1])
	}
	if hashes[0] == hashes[1] {
		t.Fatal("both principals used the same credential")
	}
}
