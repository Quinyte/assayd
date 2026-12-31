// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/revision"
)

// The recorded published v0.10.0 image index and its linux/amd64 child.
const (
	upgradeBaselineImage = "sha256:42db422b853e9d21b1cade2fb2fc3a145cf51d1aca9e9eb2867634df8882687c"
	upgradeBaselineAMD64 = "sha256:7e2bd5cf88c059560871e163fffcf64aab47839f7a31d33d7dd10956f2f6e4f7"
)

func upgradeHandoffs(t *testing.T, fixture string, compiled compiledFloorRecipes, scenario string) (target, baseline, targetArchive, baselineArchive string) {
	t.Helper()
	baseline = filepath.Join(fixture, "baseline")
	baselineArchive = filepath.Join(baseline, "oci", "by-digest", "assayd-0.10.0.tgz")
	if err := os.MkdirAll(filepath.Dir(baselineArchive), 0o700); err != nil {
		t.Fatal(err)
	}
	oldBytes := floorChart(t, "0.10.0")
	writeFloorFile(t, baselineArchive, oldBytes, 0o600)
	// The exact canonical v0.10.0 record from read_public_release_record.
	// Only the archive bytes and their local SHA-256 are hermetic stand-ins.
	oldRecord := map[string]any{
		"schema": 1, "repository": "Quinyte/assayd", "tag": "v0.10.0", "run_id": "52262006217",
		"commit": "b1f6d3ba4f79c4600f079d2ad683c19fa8d68ce4", "image_digest": upgradeBaselineImage,
		"chart_digest": "sha256:65fd48a14067b2a80461431a50b5f0ccb5cab770f4f9ebe9683e4561ea172f20",
	}
	switch scenario {
	case "other-baseline":
		oldRecord["tag"], oldRecord["run_id"] = "v0.9.0", "99"
	case "baseline-null-legacy-tag", "target-null-legacy-tag":
		oldRecord["tag"], oldRecord["run_id"] = "v0.7.0", nil
	case "baseline-null-modern-tag":
		oldRecord["run_id"] = nil
	case "baseline-wrong-schema":
		oldRecord["schema"] = 2
	case "baseline-run-id-missing":
		delete(oldRecord, "run_id")
	case "baseline-run-id-empty":
		oldRecord["run_id"] = ""
	case "baseline-run-id-number":
		oldRecord["run_id"] = 99
	case "baseline-run-id-bool":
		oldRecord["run_id"] = false
	case "baseline-run-id-object":
		oldRecord["run_id"] = map[string]any{"id": 99}
	case "baseline-run-id-array":
		oldRecord["run_id"] = []int{99}
	case "baseline-run-id-null-string":
		oldRecord["run_id"] = "null"
	case "same-image":
		oldRecord["image_digest"] = "sha256:" + strings.Repeat("a", 64)
	}
	old, err := json.Marshal(map[string]any{
		"record": oldRecord, "release_url": "https://github.com/Quinyte/assayd/releases/tag/" + oldRecord["tag"].(string),
		"verified_chart": baselineArchive, "archive_sha256": fmt.Sprintf("sha256:%x", sha256.Sum256(oldBytes)),
		"image_linux_amd64_digest": upgradeBaselineAMD64,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeFloorFile(t, filepath.Join(baseline, "consumer.json"), old, 0o600)
	target, targetArchive = floorInstallHandoff(t, fixture, scenario, func(m map[string]any) {
		archive := m["verified_chart"].(string)
		switch scenario {
		case "other-series":
			m["record"].(map[string]any)["tag"] = "v0.10.0-rc.1"
			m["release_url"] = "https://github.com/Quinyte/assayd/releases/tag/v0.10.0-rc.1"
		case "target-null-modern-tag":
			m["record"].(map[string]any)["run_id"] = nil
		case "target-null-legacy-tag":
			m["record"] = oldRecord
			m["release_url"] = "https://github.com/Quinyte/assayd/releases/tag/v0.7.0"
		}
		m["path_a"], m["smoke_auth"], m["backend_setup"] = compiled.PathA, compiled.SmokeAuth, compiled.BackendSetup
		recipes := m["recipes"].(map[string]any)
		for id, data := range map[string]json.RawMessage{"upgrade-render": compiled.Recipes.Render, "upgrade": compiled.Recipes.Upgrade} {
			bound := strings.ReplaceAll(string(data), `"{ASSAYD_CHART_FILE}"`, fmt.Sprintf("%q", archive))
			if id == "upgrade" {
				switch scenario {
				case "foreign-archive":
					bound = strings.ReplaceAll(bound, fmt.Sprintf("%q", archive), fmt.Sprintf("%q", baselineArchive))
				case "unknown-option":
					bound = strings.ReplaceAll(bound, `"--reset-values"`, `"--reuse-values"`)
				}
			} else if scenario == "history-other-release" {
				bound = strings.ReplaceAll(bound, `"history","assayd"`, `"history","other"`)
			}
			recipes[id] = json.RawMessage(bound)
		}
	})
	if scenario == "baseline-swap" {
		writeFloorFile(t, baselineArchive, []byte("not the verified bytes"), 0o600)
	}
	return
}

func TestPublishedUpgradeRejectsWrongInputsBeforeTools(t *testing.T) {
	tools := t.TempDir()
	for _, tool := range []string{"release-floor", "release-pin"} {
		buildFloorTool(t, tools, tool)
	}
	compiled := floorInstallRecipes(t, tools)
	const invalid = "missing or invalid release provenance"
	const invalidBaseline = "read verified upgrade baseline: " + invalid
	for _, tc := range []struct{ scenario, want string }{
		{"other-baseline", "upgrade baseline: expected v0.10.0, got v0.9.0"},
		{"other-series", "upgrade supports the v0.11.0 release series, got v0.10.0-rc.1"},
		{"baseline-null-legacy-tag", invalidBaseline},
		{"baseline-null-modern-tag", invalidBaseline},
		{"baseline-wrong-schema", invalidBaseline},
		{"baseline-run-id-missing", invalidBaseline},
		{"baseline-run-id-empty", invalidBaseline},
		{"baseline-run-id-number", invalidBaseline},
		{"baseline-run-id-bool", invalidBaseline},
		{"baseline-run-id-object", invalidBaseline},
		{"baseline-run-id-array", invalidBaseline},
		{"baseline-run-id-null-string", invalidBaseline},
		{"target-null-modern-tag", invalid},
		{"target-null-legacy-tag", invalid},
		{"same-image", "distinct verified"},
		{"baseline-swap", "archive SHA-256 mismatch"},
		{"foreign-archive", "invalid upgrade recipe"},
		{"unknown-option", "invalid upgrade recipe"},
		{"history-other-release", "invalid upgrade-render recipe"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			target, baseline, _, _ := upgradeHandoffs(t, fixture, compiled, tc.scenario)
			cmd := exec.CommandContext(t.Context(), filepath.Join(tools, "release-floor"), "upgrade", target, baseline, fixture, filepath.Join(fixture, "not-a-socket"))
			cmd.Env = []string{"PATH=" + fixture, "TMPDIR=" + fixture}
			out, err := cmd.Output()
			exit, ok := err.(*exec.ExitError)
			if len(out) != 0 || !ok || !strings.Contains(string(exit.Stderr), tc.want) {
				t.Fatalf("expected failure for %q before tool lookup: %v stdout=%q stderr=%q", tc.want, err, out, func() []byte {
					if ok {
						return exit.Stderr
					}
					return nil
				}())
			}
		})
	}
}

// The row's release series and baseline are reviewed by hand, and a release run
// is the first place that a stale pair would show. Hold them to the changelog,
// whose predecessor of the newest release is what the launcher verifies.
func TestTheUpgradeRowMatchesTheChangelog(t *testing.T) {
	tools := t.TempDir()
	for _, tool := range []string{"release-floor", "release-pin"} {
		buildFloorTool(t, tools, tool)
	}
	changelog := filepath.Join(repoRoot(t), "CHANGELOG.md")
	data, err := os.ReadFile(changelog)
	if err != nil {
		t.Fatal(err)
	}
	heading := regexp.MustCompile(`(?m)^## \[([0-9][^\]]*)\]`).FindSubmatch(data)
	if heading == nil {
		t.Fatal("CHANGELOG.md names no release")
	}
	newest := "v" + string(heading[1])
	out, err := exec.CommandContext(t.Context(), filepath.Join(tools, "release-pin"), "previous-stable", changelog, newest).Output()
	if err != nil {
		t.Fatalf("select the release before %s: %v", newest, err)
	}
	previous := strings.TrimSpace(string(out))
	fixture, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The same image in both is refused right after the series and the baseline
	// are accepted, and before any tool runs.
	target, baseline, _, _ := upgradeHandoffs(t, fixture, floorInstallRecipes(t, tools), "same-image")
	for dir, tag := range map[string]string{target: newest, baseline: previous} {
		file := filepath.Join(dir, "consumer.json")
		var handoff map[string]any
		if err := json.Unmarshal(readMCPTestFile(t, file), &handoff); err != nil {
			t.Fatal(err)
		}
		handoff["record"].(map[string]any)["tag"] = tag
		handoff["release_url"] = "https://github.com/Quinyte/assayd/releases/tag/" + tag
		edited, err := json.Marshal(handoff)
		if err != nil {
			t.Fatal(err)
		}
		writeFloorFile(t, file, edited, 0o600)
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(tools, "release-floor"), "upgrade", target, baseline, fixture, filepath.Join(fixture, "not-a-socket"))
	cmd.Env = []string{"PATH=" + fixture, "TMPDIR=" + fixture}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), "distinct verified") {
		t.Fatalf("the upgrade row does not accept %s after %s: move Series and BaselineTag in internal/releaseversion/version.go: %v %s", newest, previous, err, stderr.String())
	}
}

func TestPublishedUpgrade(t *testing.T) {
	tools := t.TempDir()
	for _, tool := range []string{"release-floor", "release-pin", "release-operator"} {
		buildFloorTool(t, tools, tool)
	}
	compiled := floorInstallRecipes(t, tools)
	for _, tc := range []struct {
		scenario, diagnostic string
		apply, upgrade       bool
	}{
		{"complete", "", true, true},
		{"wrong-baseline-runtime", "verify running upgrade operator for v0.10.0: operator-image-id: exit status 1", false, false},
		{"history-pending", "latest deployed assayd Helm revision 1", false, false},
		{"namespace-omitted", "omits stored Namespace extra-owned", false, false},
		{"empty-stored", "namespace gate stored release", false, false},
		{"list-stored", "manifest contains an unsupported List", false, false},
		{"rendered-old-image", "rendered operator does not pin", false, false},
		{"next-namespace-omitted", "next revision omits stored Namespace extra-owned", false, false},
		{"next-old-image", "namespace gate next revision: rendered operator does not pin", false, false},
		{"dry-run-wrong-revision", "invalid next Helm revision dry-run receipt", false, false},
		{"dry-run-error", "preview next Helm upgrade revision", false, false},
		{"missing-crd", "two-CRD upgrade inventory", false, false},
		{"no-managed-fields", "missing server-side apply transition", true, false},
		{"crd-schema-drift", "live CRD spec does not match", true, false},
		{"crd-old-schema", "live CRD spec does not match", true, false},
		{"helm-revision-not-advanced", "latest deployed assayd Helm revision 2", true, true},
		{"stale-pod", "did not replace the current ReplicaSet, Ready operator Pod", true, true},
		{"old-pod-left", "prove old operator Pod deletion", true, true},
		{"agent-recreated", "unexpected gated MCP Agent binding", true, true},
		{"active-digest-drift", "expected current Ready", true, true},
		{"wrong-auth-before", "before upgrade: auth probe wrong_group", false, false},
		{"wrong-auth-after", "after upgrade: auth probe wrong_group", true, true},
		{"wrong-mcp-after", "after upgrade: proxied MCP fixture delete_everything", true, true},
		{"keys-recreated", "original upgrade API-key source changed", true, true},
		{"tool-route-recreated", "upgrade changed the original MCP Tool Route or Policy UID", true, true},
		{"tool-policy-recreated", "upgrade changed the original MCP Tool Route or Policy UID", true, true},
		{"serving-route-recreated", "upgrade changed the original A2A serving Route, active-revision Service or auth Policy UID", true, true},
		{"serving-service-recreated", "upgrade changed the original A2A serving Route, active-revision Service or auth Policy UID", true, true},
		{"auth-policy-recreated", "upgrade changed the original A2A serving Route, active-revision Service or auth Policy UID", true, true},
		{"auth-policy-rotated-during-probes", "A2A serving or auth publication changed across probes", true, true},
		{"serving-backend-unbound", "unexpected A2A serving Route, active revision reference or Gateway attachment", false, false},
		{"serving-route-stale", "unexpected A2A serving Route, active revision reference or Gateway attachment", false, false},
		{"serving-service-selector", "unexpected A2A active-revision Service or selector", false, false},
		{"serving-service-unrecorded", "serving Service is not recorded for this Agent's active revision", false, false},
		{"auth-policy-unattached", "unexpected A2A auth Policy or Gateway attachment", false, false},
		{"auth-policy-unrecorded", "attached A2A auth Policy does not match the Agent's applied digest", false, false},
		{"cleanup-id-present", "verify absence of owned kind node", true, true},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			fixture, scratch, checkout, socket, docker := mcpFixtureSetup(t, tc.scenario)
			target, baseline, targetArchive, oldArchive := upgradeHandoffs(t, fixture, compiled, tc.scenario)
			upgradeToolStubs(t, fixture, targetArchive, oldArchive, tc.scenario)
			if tc.scenario == "wrong-baseline-runtime" {
				path := filepath.Join(fixture, "old-pods.json")
				pods := readMCPTestFile(t, path)
				writeFloorFile(t, path, bytes.Replace(pods, []byte(upgradeBaselineAMD64), []byte("sha256:"+strings.Repeat("c", 64)), 1), 0o600)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(tools, "release-floor"), "upgrade", target, baseline, checkout, socket)
			cmd.Env = []string{"PATH=" + fixture + string(os.PathListSeparator) + tools, "TMPDIR=" + scratch, "DOCKER_HOST=" + docker,
				"GH_TOKEN=ambient-private-token", "KUBECONFIG=/ambient"}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			log := string(readMCPTestFile(t, filepath.Join(fixture, "calls")))
			if tc.diagnostic == "" {
				out := stdout.String()
				if err != nil || stderr.Len() != 0 || strings.Count(out, "PASS a3:") != 1 || !strings.HasSuffix(out, "PASS a3:upgrade\n") ||
					!strings.Contains(out, "before: Helm revision 1; operator Pod UID=pod-1") || !strings.Contains(out, "after: Helm revision 2; operator Pod UID=pod-2") ||
					strings.Count(out, "none=401 allowed=200 wrong_group=403") != 2 || strings.Count(out, "ToolPolicyApplied=True/ToolBindingComplete") != 2 {
					t.Fatal("expected complete upgrade evidence and no stderr")
				}
				for file, n := range map[string]int{"proxy-rpcs": 10, "auth-before": 3, "auth-after": 3} {
					if lines := bytes.Count(readMCPTestFile(t, filepath.Join(fixture, file)), []byte("\n")); lines != n {
						t.Fatalf("%s contains %d calls, want %d", file, lines, n)
					}
				}
			} else if err == nil || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Fatalf("expected failure for %q without verdict", tc.diagnostic)
			}
			if strings.Contains(stdout.String()+stderr.String()+log, floorBackendToken) || strings.Contains(stdout.String()+stderr.String(), "ambient-private-token") ||
				strings.Contains(stdout.String()+stderr.String(), "private-dry-run-output") ||
				strings.Contains(stdout.String()+stderr.String(), "private-real-upgrade-output") {
				t.Fatal("private subprocess output escaped")
			}
			if apply := strings.Contains(log, "\tapply\t--server-side\t--force-conflicts\t-f\t"); apply != tc.apply {
				t.Fatalf("CRD apply attempted=%v, want %v", apply, tc.apply)
			}
			var dry, upgrade string
			for _, line := range strings.Split(log, "\n") {
				if !strings.Contains(line, "\tupgrade\tassayd\t"+targetArchive+"\t--reset-values\t") {
					continue
				}
				if common, ok := strings.CutSuffix(line, "\t--dry-run=server\t"); ok {
					dry = common + "\t"
				} else {
					upgrade = line
				}
			}
			if (upgrade != "") != tc.upgrade || (tc.upgrade && dry != upgrade) {
				t.Fatalf("target upgrade attempted=%v, want %v; dry-run and upgrade must share argv", upgrade != "", tc.upgrade)
			}
			if strings.HasSuffix(tc.scenario, "-recreated") && tc.scenario != "keys-recreated" && tc.scenario != "agent-recreated" {
				if got := bytes.Count(readMCPTestFile(t, filepath.Join(fixture, "auth-after")), []byte("\n")); got != 3 {
					t.Fatalf("replacement should still serve A2A traffic, got %d probes", got)
				}
				if got := bytes.Count(readMCPTestFile(t, filepath.Join(fixture, "proxy-rpcs")), []byte("\n")); got != 10 {
					t.Fatalf("replacement should still serve MCP traffic, got %d calls", got)
				}
			}
			if tc.scenario == "auth-policy-rotated-during-probes" && bytes.Count(readMCPTestFile(t, filepath.Join(fixture, "proxy-rpcs")), []byte("\n")) != 5 {
				t.Fatal("A2A identity drift was not rejected before the next MCP sequence")
			}
			if strings.Count(log, "kind\tcreate\tcluster\t") != 1 || strings.Count(log, "\tinstall\tassayd\t"+oldArchive+"\t") != 1 ||
				strings.Count(log, "\tapply\t-f\t-\t") != 1 || !strings.Contains(log, "docker\tcontainer\trm\t--force\t--volumes\t") {
				t.Fatal("expected one cluster, one Gateway, one old install and immutable ID disposal")
			}
		})
	}
}

const upgradeCases = `  'helm '*' install assayd '*)
    [[ "$5" == "$(<"$fixture/old-archive")" ]] || exit 71
    /bin/cp "$9" "$fixture/used-values" || exit 71
    [[ $(<"$fixture/used-values") == *'"profile":"local"'* && $(<"$fixture/used-values") != *'"image"'* ]] || exit 71 ;;
  'helm '*' history assayd -n default --max 1 -o json')
    [[ -f "$fixture/proxy-last-rpc" && -f "$fixture/auth-before" ]] || exit 71
    version=0.10.0 revision=1 status=deployed
    if [[ -f "$fixture/upgraded" ]]; then
      version=0.11.0-rc.2 revision=2
      if [[ "$scenario" == helm-revision-not-advanced ]]; then revision=1; fi
    elif [[ "$scenario" == history-pending ]]; then status=pending-upgrade; fi
    printf '[{"chart":"assayd-%s","app_version":"%s","revision":%s,"status":"%s"}]' "$version" "$version" "$revision" "$status" ;;
  'helm template assayd '*)
    [[ "$3" == "$(<"$fixture/target-archive")" && "${*:4:7}" == '--is-upgrade --kube-version v1.35.0 -n default -f '"$HOME/values.yaml" ]] || exit 71
    /usr/bin/cmp -s "$HOME/values.yaml" "$fixture/used-values" || exit 71
    : > "$fixture/render-called"
    /bin/cat "$fixture/rendered.yaml" ;;
  'helm '*' get manifest assayd -n default --revision 1')
    : > "$fixture/stored-called"
    /bin/cat "$fixture/stored.yaml" ;;
  'helm show crds '*) [[ "$3" == "$(<"$fixture/target-archive")" ]] && /bin/cat "$fixture/crds.yaml" ;;
  'kubectl '*' get crd agents.assayd.dev evalsuites.assayd.dev --show-managed-fields -o json')
    if [[ -f "$fixture/crds-applied" ]]; then /bin/cat "$fixture/crds-after.json"; else /bin/cat "$fixture/crds-before.json"; fi ;;
  'kubectl '*' apply --server-side --force-conflicts -f '*)
    [[ "${@: -1}" == "$HOME/upgrade-crds.yaml" && -e "$fixture/previewed" ]] || exit 71
    /usr/bin/cmp -s "${@: -1}" "$fixture/crds.yaml" || exit 71
    : > "$fixture/crds-applied" ;;
  'helm '*' upgrade assayd '*' -o json --dry-run=server')
    [[ "$5" == "$(<"$fixture/target-archive")" && "${*:6:7}" == '--reset-values -n default -f '"$HOME/values.yaml"' --timeout 5m' && $# == 15 && -e "$fixture/render-called" && -e "$fixture/stored-called" && ! -e "$fixture/crds-applied" && ! -e "$fixture/upgraded" ]] || exit 71
    /usr/bin/cmp -s "$HOME/values.yaml" "$fixture/used-values" || exit 71
    if [[ "$scenario" == dry-run-error ]]; then
      printf 'private-dry-run-output'; printf 'private-dry-run-output' >&2; exit 7
    fi
    : > "$fixture/previewed"
    /bin/cat "$fixture/dry-run.json" ;;
  'helm '*' upgrade assayd '*' -o json')
    [[ "$5" == "$(<"$fixture/target-archive")" && "${*:6:7}" == '--reset-values -n default -f '"$HOME/values.yaml"' --timeout 5m' && -f "$fixture/crds-applied" ]] || exit 71
    /usr/bin/cmp -s "$HOME/values.yaml" "$fixture/used-values" || exit 71
    : > "$fixture/upgraded"
    printf 'private-real-upgrade-output' ;;
  'kubectl '*' -n assayd-system rollout status deployment/assayd-agent-operator --timeout=300s') [[ -f "$fixture/upgraded" ]] ;;
  'kubectl '*' -n assayd-system wait pod/operator-ready --for=delete --timeout=120s') [[ -f "$fixture/upgraded" && "$scenario" != old-pod-left ]] ;;
  'kubectl '*' -n demo wait namespace/assayd-run-demo --for=create --timeout=120s') [[ -f "$fixture/agent-create" ]] ;;
  'kubectl '*' get ns -l assayd.dev/agent-namespace=demo -o json') printf '{"kind":"List","items":[{"metadata":{"name":"assayd-run-demo"}}]}' ;;
  'kubectl '*' -n assayd-gateway get svc -l gateway.networking.k8s.io/gateway-name=assayd -o json') printf '{"kind":"List","items":[{"metadata":{"name":"assayd","namespace":"assayd-gateway"}}]}' ;;
  'kubectl '*' -n assayd-run-demo create -f - -o json')
    [[ ! -f "$fixture/mcp-keys" ]] || exit 71
    /bin/cat > "$fixture/mcp-keys"
    /usr/bin/sed 's/"name":"demo-api-keys"/"name":"demo-api-keys","uid":"upgrade-keys-uid"/' "$fixture/mcp-keys" ;;
  'kubectl '*' -n assayd-run-demo get configmap/demo-api-keys -o json')
    uid=upgrade-keys-uid
    if [[ "$scenario" == keys-recreated && -f "$fixture/upgraded" ]]; then uid=replacement-keys; fi
    /usr/bin/sed 's/"name":"demo-api-keys"/"name":"demo-api-keys","uid":"'"$uid"'"/' "$fixture/mcp-keys" ;;
  'kubectl '*' -n assayd-gateway get httproutes.gateway.networking.k8s.io/release-mcp-2a2a929681-tools -o json')
    if [[ "$scenario" == tool-route-recreated && -e "$fixture/upgraded" ]]; then
      proxy route | /usr/bin/sed 's/"route-uid"/"new-route-uid"/'
    else proxy route; fi ;;
  'kubectl '*' -n assayd-gateway get agentgatewaypolicies.agentgateway.dev/release-mcp-2a2a929681-tools -o json')
    if [[ "$scenario" == tool-policy-recreated && -e "$fixture/upgraded" ]]; then
      proxy policy | /usr/bin/sed 's/"policy-uid"/"new-policy-uid"/'
    else proxy policy; fi ;;
  'kubectl '*' -n assayd-run-demo get httproutes.gateway.networking.k8s.io/release-mcp-serving -o json')
    if [[ "$scenario" == serving-route-recreated && -e "$fixture/upgraded" ]]; then
      /usr/bin/sed 's/"serving-route-uid"/"new-serving-route-uid"/' "$fixture/serving-route.json"
    else /bin/cat "$fixture/serving-route.json"; fi ;;
  'kubectl '*' -n assayd-run-demo get service/release-mcp-'*' -o json')
    [[ "${9#service/}" == "$(<"$fixture/serving-service-name")" ]] || exit 71
    if [[ "$scenario" == serving-service-recreated && -e "$fixture/upgraded" ]]; then
      /usr/bin/sed 's/"serving-service-uid"/"new-serving-service-uid"/' "$fixture/serving-service.json"
    else /bin/cat "$fixture/serving-service.json"; fi ;;
  'kubectl '*' -n assayd-run-demo get agentgatewaypolicies.agentgateway.dev/release-mcp-auth -o json')
    if [[ "$scenario" == auth-policy-recreated && -e "$fixture/upgraded" || "$scenario" == auth-policy-rotated-during-probes && -e "$fixture/auth-after" ]]; then
      /usr/bin/sed 's/"auth-policy-uid"/"new-auth-policy-uid"/' "$fixture/serving-policy.json"
    else /bin/cat "$fixture/serving-policy.json"; fi ;;
  'kubectl '*' -n assayd-gateway wait pod/assayd-upgrade-'*' --for=condition=Ready --timeout=120s') [[ -f "$fixture/proxy-client" ]] ;;
  'kubectl '*' -n assayd-gateway get pod/assayd-upgrade-'*' -o json')
    proxy client | /usr/bin/sed 's/assayd-mcp-proxy/'"${9#pod/}"'/g' ;;
  'kubectl '*' -n assayd-gateway exec -i assayd-upgrade-'*' -- curl '*)
    phase=${10#assayd-upgrade-}
    while [[ "$1" != -- ]]; do shift; done; shift
    exec "$(<"$fixture/test-executable")" -test.run='^TestUpgradeAuthProbeChild$' -- "$fixture" "$phase" "$@" ;;
  'kubectl '*' -n assayd-gateway exec -i pod/assayd-upgrade-'*' -c curl -- curl '*)
    while [[ "$1" != -- ]]; do shift; done; shift
    if [[ "$scenario" == wrong-mcp-after && -f "$fixture/upgraded" && "$*" == *delete_everything* ]]; then
       printf 'wrong private response'; exit 0
    fi
    proxy rpc "$@" ;;
`

func upgradeToolStubs(t *testing.T, fixture, targetArchive, oldArchive, scenario string) {
	t.Helper()
	floorInstallStubs(t, fixture, scenario)
	mcpProxyStubs(t, fixture)
	stub := string(readMCPTestFile(t, filepath.Join(fixture, "kubectl")))
	stub = strings.Replace(stub, `case "$tool $*" in`+"\n", `case "$tool $*" in`+"\n"+upgradeCases, 1)
	stub = strings.NewReplacer(
		"kindest/node:v1.33.7@sha256:d26ef333bdb2cbe9862a0f7c3803ecc7b4303d8cea8e814b481b09949d353040", "kindest/node:v1.35.0@sha256:452d707d4862f52530247495d180205e029056831160e22870e37e3f6c1ac31f",
		"v1.33.13", "v1.35.0", "v1.33.7", "v1.35.0", `"groups":["ignored"]`, `"groups":["kubeadm:cluster-admins"]`,
		`/bin/cat "$fixture/deployment.json"`, `operator_state deployment`, `/bin/cat "$fixture/sets.json"`, `operator_state sets`, `/bin/cat "$fixture/pods.json"`, `operator_state pods`,
		`proxy client
`, `phase=before
        if [[ -f "$fixture/upgraded" ]]; then phase=after; fi
        proxy client | /usr/bin/sed 's/assayd-mcp-proxy/assayd-upgrade-'"$phase"'/g'
`,
		`proxy agent ;;`, `if [[ "$scenario" == agent-recreated && -f "$fixture/upgraded" ]]; then
       proxy agent | /usr/bin/sed 's/agent-uid/new-agent-uid/g'
    elif [[ "$scenario" == active-digest-drift && -f "$fixture/upgraded" && -f "$fixture/auth-after" ]]; then
       proxy agent | /usr/bin/sed 's/"activeRevisionDigest":"[[:xdigit:]]*"/"activeRevisionDigest":"different"/'
    else
       status=$(<"$fixture/serving-agent-status")
       edit="s/\"status\":{/\"status\":{$status,/"
       if [[ -e "$fixture/upgraded" ]]; then
         case "$scenario" in
           tool-route-recreated) edit+=';s/"route-uid"/"new-route-uid"/' ;;
           tool-policy-recreated) edit+=';s/"policy-uid"/"new-policy-uid"/' ;;
           serving-service-recreated) edit+=';s/"serving-service-uid"/"new-serving-service-uid"/' ;;
         esac
       fi
       proxy agent | /usr/bin/sed "$edit"
    fi ;;`,
	).Replace(stub)
	// Match pod identity and runtime transition independently of Helm output.
	stub = strings.Replace(stub, "if [[ \"$tool\" == kubectl && \"$1\" == --kubeconfig=* ]]; then", `operator_state() {
  stage=old
  if [[ -f "$fixture/upgraded" ]]; then stage=new; fi
  /bin/cat "$fixture/$stage-$1.json"
}
if [[ "$tool" == kubectl && "$1" == --kubeconfig=* ]]; then`, 1)
	for _, tool := range []string{"docker", "kind", "buildctl", "helm", "kubectl"} {
		writeFloorFile(t, filepath.Join(fixture, tool), []byte(stub), 0o700)
	}
	for _, kind := range []string{"deployment", "sets", "pods"} {
		raw := string(readMCPTestFile(t, filepath.Join(fixture, kind+".json")))
		old := strings.NewReplacer("sha256:"+strings.Repeat("a", 64), upgradeBaselineImage,
			"sha256:"+strings.Repeat("b", 64), upgradeBaselineAMD64).Replace(raw)
		if kind == "pods" {
			raw, old = trackedUpgradePod(raw, "d"), trackedUpgradePod(old, "e")
		}
		next := strings.NewReplacer(`"generation":1`, `"generation":2`, `"observedGeneration":1`, `"observedGeneration":2`,
			`"resourceVersion":"30"`, `"resourceVersion":"31"`, `"rs-1"`, `"rs-2"`).Replace(raw)
		if scenario != "stale-pod" {
			next = strings.NewReplacer(`"pod-1"`, `"pod-2"`, `"operator-ready"`, `"operator-ready-new"`).Replace(next)
		}
		writeFloorFile(t, filepath.Join(fixture, "old-"+kind+".json"), []byte(old), 0o600)
		writeFloorFile(t, filepath.Join(fixture, "new-"+kind+".json"), []byte(next), 0o600)
	}
	writeFloorFile(t, filepath.Join(fixture, "target-archive"), []byte(targetArchive), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "old-archive"), []byte(oldArchive), 0o600)
	const ns = "---\napiVersion: v1\nkind: Namespace\nmetadata: {name: assayd-system}\n"
	stored, image := ns, strings.Repeat("a", 64)
	switch scenario {
	case "namespace-omitted":
		stored += strings.Replace(ns, "assayd-system", "extra-owned", 1)
	case "empty-stored":
		stored = "# no stored manifest\n"
	case "list-stored":
		stored += `---
apiVersion: v1
kind: List
metadata: {name: extra-namespaces}
items:
  - apiVersion: v1
    kind: Namespace
    metadata: {name: extra-owned}
`
	case "rendered-old-image":
		image = strings.TrimPrefix(upgradeBaselineImage, "sha256:")
	}
	rendered := ns + `---
apiVersion: apps/v1
kind: Deployment
metadata: {name: assayd-agent-operator, namespace: assayd-system}
spec:
  template:
    spec:
      containers:
        - name: operator
          image: ghcr.io/quinyte/assayd-operator@sha256:` + image + "\n"
	next, nextRevision := rendered, 2
	switch scenario {
	case "next-namespace-omitted":
		extra := strings.Replace(ns, "assayd-system", "extra-owned", 1)
		stored += extra
		rendered += extra
	case "next-old-image":
		next = strings.Replace(rendered, "sha256:"+strings.Repeat("a", 64), upgradeBaselineImage, 1)
	case "dry-run-wrong-revision":
		nextRevision = 1
	}
	writeFloorFile(t, filepath.Join(fixture, "stored.yaml"), []byte(stored), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "rendered.yaml"), []byte(rendered), 0o600)
	writeFloorFile(t, filepath.Join(fixture, "dry-run.json"), upgradeTestJSON(t, map[string]any{
		"name": "assayd", "namespace": "default", "version": nextRevision, "manifest": next,
		"config": map[string]string{"private": "private-dry-run-output"},
	}), 0o600)
	upgradeServingFixtures(t, fixture, scenario)
	upgradeCRDFixtures(t, fixture, scenario)
}

func trackedUpgradePod(raw, id string) string {
	return strings.Replace(raw, `"state":{"running":{}}`, `"containerID":"containerd://`+strings.Repeat(id, 64)+`", "state":{"running":{"startedAt":"2026-12-14T00:00:00Z"}}`, 1)
}

func upgradeCRDFixtures(t *testing.T, fixture, scenario string) {
	t.Helper()
	var stream bytes.Buffer
	var before, after []json.RawMessage
	for _, kind := range []string{"agents", "evalsuites"} {
		data := readMCPTestFile(t, filepath.Join(repoRoot(t), "charts", "assayd", "crds", "assayd.dev_"+kind+".yaml"))
		raw, err := yaml.YAMLToJSONStrict(data)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		var spec map[string]json.RawMessage
		if err := json.Unmarshal(obj["spec"], &spec); err != nil {
			t.Fatal(err)
		}
		// An optional schema property distinguishes the verified next archive
		// from the old schema without invalidating any existing object.
		oldVersions := spec["versions"]
		if kind == "agents" {
			seen := []byte(`"properties":{"apiVersion":`)
			spec["versions"] = bytes.Replace(oldVersions, seen, []byte(`"properties":{"upgradeWitness":{"type":"string"},"apiVersion":`), 1)
			if bytes.Equal(spec["versions"], oldVersions) {
				t.Fatal("optional target schema property was not added")
			}
		}
		obj["spec"] = upgradeTestJSON(t, spec)
		if kind == "agents" || scenario != "missing-crd" {
			stream.WriteString("---\n")
			stream.Write(upgradeTestJSON(t, obj))
			stream.WriteByte('\n')
		}
		spec["conversion"] = json.RawMessage(`{"strategy":"None"}`)
		targetVersions := spec["versions"]
		spec["versions"] = oldVersions
		obj["spec"] = upgradeTestJSON(t, spec)
		obj["metadata"] = json.RawMessage(fmt.Sprintf(`{"name":%q,"uid":%q,"resourceVersion":"3"}`, kind+".assayd.dev", kind+"-uid"))
		before = append(before, upgradeTestJSON(t, obj))
		if scenario != "crd-old-schema" {
			spec["versions"] = targetVersions
		}
		obj["spec"] = upgradeTestJSON(t, spec)
		managed := `,"managedFields":[{"manager":"kubectl","operation":"Apply","apiVersion":"apiextensions.k8s.io/v1","fieldsType":"FieldsV1","fieldsV1":{"f:spec":{"f:versions":{}}}}]`
		if scenario == "no-managed-fields" {
			managed = ""
		}
		if scenario == "crd-schema-drift" {
			obj["spec"] = bytes.Replace(obj["spec"], []byte(`"type":"object"`), []byte(`"type":"string"`), 1)
		}
		obj["metadata"] = json.RawMessage(fmt.Sprintf(`{"name":%q,"uid":%q,"resourceVersion":"4"%s}`, kind+".assayd.dev", kind+"-uid", managed))
		after = append(after, upgradeTestJSON(t, obj))
	}
	writeFloorFile(t, filepath.Join(fixture, "crds.yaml"), stream.Bytes(), 0o600)
	for state, items := range map[string][]json.RawMessage{"before": before, "after": after} {
		writeFloorFile(t, filepath.Join(fixture, "crds-"+state+".json"), upgradeTestJSON(t, map[string]any{"apiVersion": "v1", "kind": "List", "items": items}), 0o600)
	}
}

func upgradeTestJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestUpgradeAuthProbeChild(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	fixture, phase, args := os.Args[i+1], os.Args[i+2], os.Args[i+3:]
	if (phase != "before" && phase != "after") || args[len(args)-1] != "http://assayd.assayd-gateway.svc.cluster.local:8080/message:send" ||
		!slices.Contains(args, "Host: release-mcp.demo.assayd.internal") {
		t.Fatal("auth probe not bound to the reviewed host and endpoint")
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`^write-out = "\\\\n(assayd-smoke:[0-9a-f]{32}:)%\{http_code\}:%\{exitcode\}"\n(?:header = "Authorization: Bearer ([0-9a-f]{64})"\n)?$`).FindSubmatch(in)
	if len(match) != 3 {
		t.Fatal("invalid private auth input")
	}
	var keys struct{ Data map[string]string }
	if json.Unmarshal(readMCPTestFile(t, filepath.Join(fixture, "mcp-keys")), &keys) != nil {
		t.Fatal("invalid key input")
	}
	code, body := 401, "authentication failed"
	if len(match[2]) != 0 {
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(match[2]))
		switch {
		case strings.Contains(keys.Data["demo-client"], hash):
			code, body = 200, `{"task":{"id":"task","contextId":"context","status":{"state":"TASK_STATE_COMPLETED"},"metadata":{"agent":"release-mcp"},"artifacts":[{"artifactId":"echo","parts":[{"text":"echo: hello"}]}]}}`
		case strings.Contains(keys.Data["other-client"], hash):
			code, body = 403, "authorization failed"
		default:
			t.Fatal("did not use original key set")
		}
	}
	scenario := string(readMCPTestFile(t, filepath.Join(fixture, "scenario")))
	if code == 403 && scenario == "wrong-auth-"+phase {
		code, body = 401, "authentication failed"
	}
	f, err := os.OpenFile(filepath.Join(fixture, "auth-"+phase), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintln(f, code); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("%s\n%s%d:0", body, match[1], code)
	os.Exit(0)
}

// Fixtures model separate live publications, not just carried Agent status.
// Replacement scenarios keep specs, conditions and traffic responses valid.
func upgradeServingFixtures(t *testing.T, fixture, scenario string) {
	t.Helper()
	type object = map[string]any
	const (
		gwAPI     = "gateway.networking.k8s.io"
		runNS     = "assayd-run-demo"
		name      = "release-mcp"
		routeName = "release-mcp-serving"
	)
	var spec assaydv1alpha1.AgentSpec
	if err := json.Unmarshal([]byte(proxyAgentSpec), &spec); err != nil {
		t.Fatal(err)
	}
	digest := revision.MustDigest(spec)
	rev := digest[:10]
	service := name + "-" + rev
	wantLabels := object{"assayd.dev/agent": name, "assayd.dev/agent-namespace": "demo", "assayd.dev/agent-uid": "agent-uid"}
	labels := object{"assayd.dev/agent": name, "assayd.dev/agent-namespace": "demo", "assayd.dev/agent-uid": "agent-uid", "assayd.dev/revision": rev}
	metadata := func(name, uid string, labels object) object {
		return object{"name": name, "uid": uid, "namespace": runNS, "labels": labels, "generation": 1,
			"annotations": object{"assayd.dev/revision-digest": digest}}
	}
	condition := func(typ, reason string) object {
		return object{"type": typ, "status": "True", "observedGeneration": 1, "reason": reason}
	}
	reference, recordedUID, attached := service, "serving-service-uid", condition("Attached", "Attached")
	if scenario == "serving-backend-unbound" {
		reference = "release-mcp-different-revision"
	}
	if scenario == "serving-service-unrecorded" {
		recordedUID = "different-serving-service-uid"
	}
	if scenario == "auth-policy-unattached" {
		attached["status"] = "False"
	}
	resolved := condition("ResolvedRefs", "ResolvedRefs")
	if scenario == "serving-route-stale" {
		resolved["observedGeneration"] = 0
	}
	selector := object{"assayd.dev/agent": name, "assayd.dev/revision": rev}
	if scenario == "serving-service-selector" {
		selector["assayd.dev/revision"] = "different-revision"
	}
	parent := object{"group": gwAPI, "kind": "Gateway", "name": "assayd", "namespace": "assayd-gateway"}
	listener := object{"group": gwAPI, "kind": "Gateway", "name": "assayd", "namespace": "assayd-gateway", "sectionName": "http"}
	route := object{"apiVersion": gwAPI + "/v1", "kind": "HTTPRoute", "metadata": metadata(routeName, "serving-route-uid", labels),
		"spec": object{"parentRefs": []object{listener}, "hostnames": []string{"release-mcp.demo.assayd.internal"}, "rules": []object{{
			"matches":     []object{{"path": object{"type": "PathPrefix", "value": "/"}}},
			"backendRefs": []object{{"group": "", "kind": "Service", "name": reference, "port": 8080, "weight": 100}},
		}}}, "status": object{"parents": []object{{"parentRef": parent, "controllerName": "agentgateway.dev/agentgateway",
			"conditions": []object{condition("Accepted", "Accepted"), resolved}}}}}
	svc := object{"apiVersion": "v1", "kind": "Service", "metadata": metadata(service, "serving-service-uid", labels),
		"spec": object{"type": "ClusterIP", "clusterIP": "10.96.0.10", "internalTrafficPolicy": "Cluster",
			"selector": selector,
			"ports":    []object{{"name": "a2a", "protocol": "TCP", "port": 8080, "targetPort": "a2a"}}}}
	policy := object{"apiVersion": "agentgateway.dev/v1alpha1", "kind": "AgentgatewayPolicy", "metadata": metadata("release-mcp-auth", "auth-policy-uid", wantLabels),
		"spec": object{"targetRefs": []object{{"group": gwAPI, "kind": "HTTPRoute", "name": routeName}}, "traffic": object{
			"apiKeyAuthentication": object{"mode": "Strict", "configMapSelector": object{"matchLabels": object{"assayd.dev/api-keys": "true"}}},
			"authorization":        object{"action": "Allow", "policy": object{"matchExpressions": []string{`apiKey.group == "demo"`}}},
		}}, "status": object{"ancestors": []object{{"ancestorRef": parent, "controllerName": "agentgateway.dev/agentgateway",
			"conditions": []object{condition("Accepted", "Valid"), attached}}}}}
	canonicalAuth := upgradeTestJSON(t, object{"apiVersion": policy["apiVersion"], "kind": policy["kind"], "spec": policy["spec"],
		"metadata": object{"name": "release-mcp-auth", "namespace": runNS, "labels": wantLabels}})
	authDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(canonicalAuth))
	if scenario == "auth-policy-unrecorded" {
		authDigest = "sha256:" + strings.Repeat("9", 64)
	}
	status := upgradeTestJSON(t, object{"auth": object{"mode": "apikey", "appliedDigest": authDigest},
		"revisionServices": []object{{"revision": rev, "revisionDigest": digest, "uid": recordedUID}}})
	writeFloorFile(t, filepath.Join(fixture, "serving-agent-status"), status[1:len(status)-1], 0o600)
	writeFloorFile(t, filepath.Join(fixture, "serving-service-name"), []byte(service), 0o600)
	for file, data := range map[string]object{"route": route, "service": svc, "policy": policy} {
		writeFloorFile(t, filepath.Join(fixture, "serving-"+file+".json"), upgradeTestJSON(t, data), 0o600)
	}
}
