// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPublishedFloorSmokeDisposalCustody(t *testing.T) {
	tools := t.TempDir()
	for _, name := range []string{"release-floor", "release-operator", "release-pin"} {
		buildFloorTool(t, tools, name)
	}
	compiled := floorInstallRecipes(t, tools)
	for _, tc := range []struct {
		scenario, primary, disposal, remove, prove string
	}{
		{"cancel-absent", "context canceled", "", "a", "a"},
		{"cancel-present", "context canceled", "verify absence of owned kind node", "a", "a"},
		{"cancel-lookup-failed", "context canceled", "verify absence of owned kind node", "a", "a"},
		{"cancel-multiple", "context canceled", "verify absence of owned kind node", "ac", "ac"},
		{"cancel-remove-failed", "context canceled", "delete owned kind cluster", "a", "a"},
		{"cancel-label-failed", "context canceled", "verify cleanup of owned kind cluster", "a", "a"},
		{"cancel-shared-deadline", "context canceled", "context deadline exceeded", "ac", "ac"},
		{"cancel-mixed", "context canceled", "unverified kind cluster ownership", "", "a"},
		{"cancel-inspect-extra", "context canceled", "unverified kind cluster ownership", "", "a"},
		{"cancel-inspect-short", "context canceled", "unverified kind cluster ownership", "", "a"},
		{"cancel-inspect-duplicate", "context canceled", "unverified kind cluster ownership", "", "c"},
		{"cancel-inspect-duplicate-reversed", "context canceled", "unverified kind cluster ownership", "", "c"},
		{"cancel-inspect-bad-id", "context canceled", "unverified kind cluster ownership", "", "a"},
		{"cancel-inspect-unlisted-id", "context canceled", "unverified kind cluster ownership", "", "a"},
		{"cancel-inspect-bad-mount", "context canceled", "unverified kind cluster ownership", "", "a"},
		{"cancel-inspect-invalid-json", "context canceled", "unverified kind cluster ownership", "", ""},
		{"cancel-list-duplicate", "context canceled", "invalid container ID list", "", ""},
		{"cancel-no-id", "context canceled", "no verified node ID after successful kind create", "", ""},
		{"failed-no-id", "create kind cluster", "", "", ""},
		{"killed-create", "kind create did not report normal termination", "docker daemon-side cleanup unproven", "a", "a"},
		{"original-duplicate", "private kubeconfig", "", "a", "a"},
		{"original-present", "private kubeconfig", "verify absence of owned kind node", "c", "ac"},
		{"original-new-present", "private kubeconfig", "verify absence of owned kind node", "c", "ac"},
		{"original-multiple", "expected one owned kind control plane", "verify absence of owned kind node", "", "ac"},
		{"mixed-original-present", "unverified kind cluster ownership", "still listed", "c", "ac"},
		{"mixed-original-reversed-present", "unverified kind cluster ownership", "still listed", "c", "ac"},
		{"mixed-original-uncheckable", "unverified kind cluster ownership", "exit status 9", "c", "ac"},
		{"mixed-original-reversed-uncheckable", "unverified kind cluster ownership", "exit status 9", "c", "ac"},
		{"mixed-original-absent", "unverified kind cluster ownership", "", "c", "ac"},
		{"mixed-original-reversed-absent", "unverified kind cluster ownership", "", "c", "ac"},
		{"mixed-original-partial-present", "inspect kind cluster containers", "still listed", "c", "ac"},
		{"mixed-original-reversed-partial-uncheckable", "inspect kind cluster containers", "exit status 9", "c", "ac"},
		{"mixed-original-partial-absent", "inspect kind cluster containers", "", "c", "ac"},
		{"cancel-inspect-partial", "context canceled", "inspect kind cluster containers", "", "a"},
		{"cancel-inspect-nonzero-complete", "context canceled", "inspect kind cluster containers", "", "a"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			fixture, scratch, checkout, socket, docker := mcpFixtureSetup(t, tc.scenario)
			dir, _ := floorInstallHandoff(t, fixture, tc.scenario, func(m map[string]any) {
				m["path_a"], m["backend_setup"], m["smoke_auth"], m["eval_hold"] = compiled.PathA, compiled.BackendSetup, compiled.SmokeAuth, compiled.EvalHold
			})
			mcpDirectStubs(t, fixture)
			floorSmokeCustodyStubs(t, fixture)
			bin := filepath.Join(tools, "release-floor")
			if tc.scenario == "cancel-shared-deadline" {
				bin = buildFloorOverlay(t, "main.go", "readTimeout = 30 * time.Second", "readTimeout = 3 * time.Second")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "floor-smoke", dir, checkout, socket)
			cmd.Env = []string{"PATH=" + fixture + string(os.PathListSeparator) + tools, "TMPDIR=" + scratch, "DOCKER_HOST=" + docker,
				"GIT_CONFIG_GLOBAL=/dev/null", "ASSAYD_FLOOR_DISPOSAL_FD=3"}
			ackRead, ackWrite, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ackRead.Close(); _ = ackWrite.Close() }()
			cmd.ExtraFiles = []*os.File{ackWrite}
			var out, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			_ = ackWrite.Close()
			err = cmd.Wait()
			if ctx.Err() != nil || err == nil || cmd.ProcessState.ExitCode() != 1 || out.Len() != 0 || !strings.Contains(stderr.String(), tc.primary) {
				t.Errorf("expected %q, exit 1, and no stdout: %v stdout=%q stderr=%q", tc.primary, err, &out, &stderr)
			}
			wantReceipt := "disposed\n"
			if tc.disposal != "" {
				wantReceipt = ""
				for _, want := range []string{tc.disposal, "retaining private row directory"} {
					if !strings.Contains(stderr.String(), want) {
						t.Errorf("missing diagnostic %q in %s", want, &stderr)
					}
				}
			} else if strings.Contains(stderr.String(), "retaining private row directory") {
				t.Errorf("disposal was proved but custody remained unproved: %s", &stderr)
			}
			if got, err := io.ReadAll(ackRead); err != nil || string(got) != wantReceipt {
				t.Errorf("receipt got %q (%v), want %q", got, err, wantReceipt)
			}
			entries, err := os.ReadDir(scratch)
			if err != nil || len(entries) != 1 {
				t.Fatalf("supervised row released custody: %v, %v", entries, err)
			}
			cluster := string(floorCallCluster(t, filepath.Join(fixture, "calls")))
			work := filepath.Join(scratch, entries[0].Name())
			if token := string(readMCPTestFile(t, filepath.Join(work, "owner-token"))); token != cluster+"\n" ||
				!bytes.Contains(readMCPTestFile(t, filepath.Join(work, "kind.yaml")), []byte("hostPath: \""+filepath.Join(work, "owner-token")+"\"")) {
				t.Fatal("lost original token or bind configuration")
			}
			trace := floorSmokeCalls(t, fixture)
			if strings.Count(trace, "kind\tcreate\tcluster\t") != 1 || strings.Contains(trace, "kubectl\t--kubeconfig") || strings.Contains(trace, "kind\tdelete\t") {
				t.Errorf("did not stop before using the cluster")
			}
			const rm = "docker\tcontainer\trm\t--force\t--volumes\t"
			const list = "docker\tcontainer\tls\t--all\t--quiet\t--no-trunc\t--filter\t"
			i, j := strings.Index(trace, rm), strings.LastIndex(trace, list+"label=")
			wantLabelRead := tc.remove != "" && tc.scenario != "cancel-remove-failed"
			if strings.HasPrefix(tc.scenario, "cancel-") {
				wantReads := 1 // cleanup discovery, not a post-create ownership read
				if wantLabelRead {
					wantReads++
				}
				if strings.Count(trace, list+"label=") != wantReads {
					t.Errorf("cancellation did not leave ownership discovery to cleanup")
				}
			}
			if tc.remove == "" {
				if i >= 0 {
					t.Error("deleted an unproved node")
				}
			} else {
				var ids strings.Builder
				for _, id := range tc.remove {
					ids.WriteString(strings.Repeat(string(id), 64) + "\t")
				}
				if strings.Count(trace, rm) != 1 || !strings.Contains(trace, rm+ids.String()+"\n") || (j > i) != wantLabelRead {
					t.Error("expected exact owned removal and a label read after successful removal")
				}
			}
			var proved []string
			for line := range strings.SplitSeq(trace, "\n") {
				if id, ok := strings.CutPrefix(line, list+"id="); ok {
					if strings.Index(trace, line) <= max(i, j) {
						t.Error("immutable lookup preceded completion of removal or label cleanup")
					}
					proved = append(proved, strings.TrimSpace(id))
				}
			}
			var wantProved []string
			for _, id := range tc.prove {
				wantProved = append(wantProved, strings.Repeat(string(id), 64))
			}
			slices.Sort(proved)
			if !slices.Equal(proved, wantProved) {
				t.Errorf("immutable ID lookups got %v, want %v", proved, wantProved)
			}
		})
	}
}

func floorSmokeCustodyStubs(t *testing.T, fixture string) {
	t.Helper()
	kind := filepath.Join(fixture, "kind")
	stub := string(readMCPTestFile(t, kind))
	stub = strings.Replace(stub, `    : > "$fixture/owned"`, `    case "$scenario" in
      original-*) /bin/chmod 0644 "$KUBECONFIG" ;;
      cancel-*) kill -TERM "$PPID"; /bin/sleep 0.15 ;;
      failed-no-id) : > "$fixture/kind-returning"; exit 5 ;;
    esac
    : > "$fixture/kind-returning"
    : > "$fixture/owned"`, 1)
	writeFloorFile(t, kind, []byte(stub), 0o700)
	docker := filepath.Join(fixture, "docker")
	stub = string(readMCPTestFile(t, docker))
	stub = strings.Replace(stub, "case \"$tool $*\" in\n", `other=$(printf 'c%.0s' {1..64})
inspect_node() {
  printf '{"Id":%s,"Config":{"Labels":{"io.x-k8s.kind.cluster":"%s","io.x-k8s.kind.role":"control-plane"}},"Mounts":%s}' "$1" "$cluster" "$2"
}
owner_mount='[{"Type":"bind","Source":"'"$HOME"'/owner-token","Destination":"/a3-floor-owner","RW":false}]'
foreign_mount='[{"Type":"bind","Source":"'"$fixture"'/foreign-token","Destination":"/a3-floor-owner","RW":false}]'
case "$tool $*" in
  'docker container ls --all --quiet --no-trunc --filter label='*)
    [[ -f "$fixture/kind-returning" && "$*" == "container ls --all --quiet --no-trunc --filter label=io.x-k8s.kind.cluster=$cluster" ]] || exit 67
    if [[ -f "$fixture/removed" ]]; then
      if [[ "$scenario" == cancel-label-failed ]]; then exit 7; fi
      exit 0
    fi
    case "$scenario" in
      cancel-no-id|failed-no-id) : ;;
      cancel-mixed|cancel-inspect-short|cancel-inspect-bad-id|cancel-inspect-unlisted-id|cancel-inspect-bad-mount|cancel-inspect-invalid-json|cancel-inspect-partial)
        printf '%s\n' "$owned" "$foreign" ;;
      cancel-multiple|cancel-shared-deadline|cancel-inspect-duplicate*) printf '%s\n' "$owned" "$other" ;;
      cancel-list-duplicate) printf '%s\n' "$owned" "$owned" ;;
      mixed-original-*)
        if [[ -f "$fixture/initial-list" ]]; then printf '%s\n' "$other"; else printf '%s\n' "$owned" "$foreign"; fi ;;
      original-multiple)
        if [[ ! -f "$fixture/initial-list" ]]; then printf '%s\n' "$owned" "$other"; fi ;;
      original-duplicate) printf '%s\n' "$owned" ;;
      original-*)
        if [[ ! -f "$fixture/initial-list" ]]; then printf '%s\n' "$owned"; else printf '%s\n' "$other"; fi ;;
      *) printf '%s\n' "$owned" ;;
    esac
    : > "$fixture/initial-list" ;;
  'docker container inspect '*)
    shift 2
    if [[ "$scenario" == mixed-original-reversed-* && "$#" == 2 ]]; then set -- "$2" "$1"; fi
    printf '['; sep=''
    for id; do
      mount=$owner_mount
      id_json=\"$id\"
      if [[ "$id" == "$foreign" ]]; then
        mount=$foreign_mount
        case "$scenario" in
          cancel-inspect-short|cancel-inspect-partial|mixed-original-*partial-*) continue ;;
          cancel-inspect-bad-id) id_json='"bad-id"'; mount=$owner_mount ;;
          cancel-inspect-unlisted-id) id_json=\"$other\"; mount=$owner_mount ;;
          cancel-inspect-bad-mount) mount=123 ;;
        esac
      fi
      if [[ "$id" == "$owned" ]]; then
        case "$scenario" in
          cancel-inspect-duplicate|cancel-inspect-duplicate-reversed)
            first=$owner_mount; second=$foreign_mount
            if [[ "$scenario" == *-reversed ]]; then first=$foreign_mount; second=$owner_mount; fi
            inspect_node "$id_json" "$first"; printf ','; mount=$second ;;
        esac
      fi
      printf '%s' "$sep"; inspect_node "$id_json" "$mount"
      sep=,
    done
    if [[ "$scenario" == cancel-inspect-extra ]]; then printf ','; inspect_node \"$foreign\" "$foreign_mount"; fi
    if [[ "$scenario" != cancel-inspect-invalid-json ]]; then printf ']\n'; fi
    case "$scenario:$#" in
      mixed-original-*partial-*:2|cancel-inspect-partial:*|cancel-inspect-nonzero-complete:*) exit 1 ;;
    esac ;;
  'docker container rm --force --volumes '*)
    if [[ "$scenario" == cancel-remove-failed ]]; then exit 6; fi
    : > "$fixture/removed" ;;
  'docker container ls --all --quiet --no-trunc --filter id='*)
    [[ -f "$fixture/removed" || "$scenario" == original-multiple || "$scenario" == cancel-remove-failed ||
       "$scenario" == cancel-mixed || "$scenario" == cancel-inspect-* ]] || exit 68
    case "$scenario:$*" in
      cancel-shared-deadline:*) /bin/sleep 1.75 ;;
      cancel-lookup-failed:*|mixed-original*-uncheckable:*id="$owned") exit 9 ;;
      cancel-present:*id="$owned"|original-present:*id="$owned"|mixed-original*-present:*id="$owned") printf '%s\n' "$owned" ;;
      cancel-multiple:*id="$other"|original-new-present:*id="$other"|original-multiple:*id="$other") printf '%s\n' "$other" ;;
    esac ;;
`, 1)
	writeFloorFile(t, docker, []byte(stub), 0o700)
}
