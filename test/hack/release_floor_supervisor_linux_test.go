// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFloorSupervisorRequiresDockerDisposal(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	buildFloorTool(t, bin, "release-row")
	const dockerHost = "unix:///fixture/docker.sock"
	buildFloorTool(t, bin, "release-operator")
	const retainFloor = "\ndocker daemon-side cleanup unproven; retaining private row directory: ROW_DIR\n"
	const noReceipt = "release row: local row process tree stopped and reaped; Docker daemon-side cleanup unproven: missing or invalid disposal receipt\n"
	for _, tc := range []struct {
		scenario, row, diagnostic string
		retain                    bool
	}{
		{"witness", "below-floor", "", false},
		{"wrong-helm", "below-floor", "release floor: expected Helm v3.19.4\n", false},
		{"create-fail", "below-floor", "release floor: create kind cluster CLUSTER: exit status 2\n", false},
		{"create-residue", "below-floor", "release floor: create kind cluster CLUSTER: exit status 2\n", false},
		{"wrong-version", "below-floor", "release floor: expected Kubernetes v1.32.11, got \"v1.33.7\"\n", false},
		{"interrupt-create", "floor-install", "release floor: list kind cluster containers for CLUSTER: context canceled\n", false},
		{"create-mixed", "below-floor", "release floor: create kind cluster CLUSTER: exit status 2\nunverified kind cluster ownership for CLUSTER" + retainFloor + noReceipt, true},
		{"create-residue-bad-list", "below-floor", "release floor: create kind cluster CLUSTER: exit status 2\nlist kind cluster containers for CLUSTER: exit status 2" + retainFloor + noReceipt, true},
		{"delete-fail", "below-floor", "release floor: delete owned kind cluster CLUSTER: exit status 3" + retainFloor + noReceipt, true},
		{"delete-read-fail", "below-floor", "release floor: verify cleanup of owned kind cluster CLUSTER: list kind cluster containers for CLUSTER: exit status 2" + retainFloor + noReceipt, true},
		{"delete-leftover", "below-floor", "release floor: owned kind cluster still exists or name was reused: CLUSTER" + retainFloor + noReceipt, true},
		{"create-killed", "below-floor", "release floor: kind create did not report normal termination for CLUSTER: signal: killed" + retainFloor + noReceipt, true},
		{"row-killed-during-create", "below-floor", "release row: local row process tree stopped and reaped; Docker daemon-side cleanup unproven\n", true},
	} {
		t.Run(tc.row+"/"+tc.scenario, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			scratch := filepath.Join(fixture, "launcher-scratch")
			var verified string
			if tc.row == "floor-install" {
				verified, _ = floorInstallHandoff(t, scratch, tc.scenario, nil)
				floorInstallStubs(t, fixture, tc.scenario)
			} else {
				verified, _ = floorHandoff(t, scratch, tc.scenario)
				writeFloorFile(t, filepath.Join(fixture, "scenario"), []byte(tc.scenario), 0o600)
				writeFloorFile(t, filepath.Join(fixture, "calls"), nil, 0o600)
				// Use Linux procfs to check that a real tool cannot inherit the
				// acknowledgment channel even when its parent can send a receipt.
				stub := strings.Replace(floorToolStub, "set -euo pipefail\n", "set -euo pipefail\n[[ ! -e /proc/$$/fd/3 ]] || exit 67\n", 1)
				for _, tool := range []string{"helm", "kind", "kubectl", "docker"} {
					writeFloorFile(t, filepath.Join(fixture, tool), []byte(stub), 0o700)
				}
			}
			calls := filepath.Join(fixture, "calls")
			if err := os.Symlink(bin, filepath.Join(scratch, "bin")); err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(verified, "consumer.json")
			before, err := os.ReadFile(input)
			if err != nil {
				t.Fatal(err)
			}
			ambient := filepath.Join(fixture, "not-row-scratch")
			if err := os.Mkdir(ambient, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, filepath.Join(bin, "release-row"), tc.row)
			cmd.Dir = scratch
			cmd.Env = []string{"PATH=" + fixture + ":" + bin, "TMPDIR=" + ambient, "DOCKER_HOST=" + dockerHost}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err = cmd.Run()
			work, globErr := filepath.Glob(filepath.Join(scratch, "a3-floor-*"))
			if globErr != nil {
				t.Fatal(globErr)
			}
			if tc.diagnostic == "" {
				cluster := string(floorCallCluster(t, calls))
				want := "release floor: v0.10.0-rc.1 sha256:" + strings.Repeat("a", 64) + " on v1.32.11\n" +
					"Error: INSTALLATION FAILED: chart requires kubeVersion: >=1.33.0-0 which is incompatible with Kubernetes v1.32.11\n" +
					"release floor: no assayd release or scoped workload before or after; created CRDs: agents.assayd.dev, evalsuites.assayd.dev\n" +
					"release floor: confirmed kind cluster " + cluster + " absent after cleanup\nPASS a3:below-floor\n"
				if err != nil || stdout.String() != want || stderr.Len() != 0 {
					t.Errorf("want exact floor witness and empty stderr, got %v\nstdout: %q\nstderr: %q", err, stdout.String(), stderr.String())
				}
			} else {
				want := tc.diagnostic
				if strings.Contains(want, "CLUSTER") {
					want = strings.ReplaceAll(want, "CLUSTER", string(floorCallCluster(t, calls)))
				}
				if len(work) == 1 {
					want = strings.ReplaceAll(want, "ROW_DIR", work[0])
				}
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || stdout.Len() != 0 || stderr.String() != want {
					t.Errorf("want failure %q and empty stdout, got %v\nstdout: %q\nstderr: %q", want, err, stdout.String(), stderr.String())
				}
			}
			if data, err := os.ReadFile(input); err != nil || !bytes.Equal(data, before) {
				t.Errorf("verified inputs changed: %v", err)
			}
			if entries, err := os.ReadDir(ambient); err != nil || len(entries) != 0 {
				t.Errorf("terminal row reached ambient TMPDIR: %v, %v", entries, err)
			}
			_, released := os.Stat(filepath.Join(scratch, "row.releasable"))
			if !tc.retain {
				if released != nil {
					t.Errorf("proven disposal/no provision did not authorize scratch release: %v", released)
				}
				// The supervisor can authorize deletion, but only the waiting
				// launcher may remove custody. Otherwise the row could die after
				// erasing the token, but before reporting what it proved.
				if len(work) != 1 {
					t.Errorf("floor executor released scratch before the launcher could: %v", work)
				} else if tc.scenario != "wrong-helm" {
					assertFloorCustody(t, work[0], string(floorCallCluster(t, calls)))
				}
				if _, err := os.Stat(filepath.Join(fixture, "owned")); !os.IsNotExist(err) {
					t.Errorf("proved disposal/no provision left a node: %v", err)
				}
				return
			}
			if !os.IsNotExist(released) || len(work) != 1 {
				t.Fatalf("unproved Docker disposal did not retain the row: ack=%v work=%v stderr=%q", released, work, stderr.String())
			}
			assertFloorCustody(t, work[0], string(floorCallCluster(t, calls)))
		})
	}
}

func assertFloorCustody(t *testing.T, work, cluster string) {
	t.Helper()
	if token, err := os.ReadFile(filepath.Join(work, "owner-token")); err != nil || string(token) != cluster+"\n" {
		t.Errorf("lost genuine owner token: %q, %v", token, err)
	}
	if config, err := os.ReadFile(filepath.Join(work, "kind.yaml")); err != nil ||
		!bytes.Contains(config, []byte(fmt.Sprintf("hostPath: %q", filepath.Join(work, "owner-token")))) {
		t.Errorf("lost actual kind bind configuration: %q, %v", config, err)
	}
}
