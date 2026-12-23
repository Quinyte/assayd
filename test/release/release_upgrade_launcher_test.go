// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const upgradePredecessor = "v0.7.2"

func seedLauncherUpgrade(t *testing.T, dir, ociFault, fault string) {
	t.Helper()
	previous := filepath.Join(dir, "previous")
	if err := os.Mkdir(previous, 0o700); err != nil {
		t.Fatal(err)
	}
	image, _ := ociFixtureFor(t, previous, ociFault, upgradePredecessor, otherCommit)
	// Give the predecessor a different index and chart digest as well as a
	// different tag, commit, run ID and chart archive from the target.
	index := readReleaseFixture(t, previous, "index.json") + "\n"
	oldImage, chart := bytesDigest(index), bytesDigest("baseline chart fixture")
	writeReleaseFixture(t, previous, "index.json", index)
	writeReleaseFixture(t, previous, "oci.index-hash", oldImage)
	writeReleaseFixture(t, previous, "oci.image", oldImage)
	makeOCIArchive(t, previous, readReleaseFixture(t, previous, "chart-meta"),
		strings.ReplaceAll(readReleaseFixture(t, previous, "chart-values"), image, oldImage), ociFault)
	for _, tool := range []string{"helm", "cosign"} {
		writeReleaseFixture(t, previous, tool, strings.ReplaceAll(readReleaseFixture(t, previous, tool), chartDigest, chart))
	}
	baseline := fmt.Sprintf(`{"chart_digest":%q,"commit":%q,"image_digest":%q,"repository":"Quinyte/assayd","run_id":"83","schema":1,"tag":%q}`,
		chart, otherCommit, oldImage, upgradePredecessor)
	writeReleaseFixture(t, dir, "previous-tag", upgradePredecessor)
	writeReleaseFixture(t, dir, "previous-record.json", baseline)
	writeReleaseFixture(t, dir, "baseline-handoff-fault", fault)
	writeReleaseFixture(t, dir, "target-record.json", readReleaseFixture(t, dir, "input.json"))
	writeReleaseFixture(t, dir, "changelog.tree", "100644 blob "+changelogBlob+"\tCHANGELOG.md\n")
	writeReleaseFixture(t, dir, "changelog.doc", baselineHistory+"## [0.7.2]\n")
	writeReleaseFixture(t, dir, "CHANGELOG.md", "## [0.7.99]\n")
	status := 200
	if fault == "missing predecessor" {
		status = 404
	}
	body := "```assayd-release-record-v1\n" + baseline + "\n```\n"
	writePublicResponse(t, dir, "previous-release", status, fmt.Sprintf(`{"tag_name":%q,"draft":false,"prerelease":false,"body":%q}`, upgradePredecessor, body))
	writeReleaseFixture(t, dir, "previous.commit", otherCommit)

	// Route both full OCI checks through the existing isolated tool fixtures.
	// Their independently pinned tag and digest arguments must both match.
	for _, tool := range []string{"helm", "cosign", "curl"} {
		if err := os.Rename(filepath.Join(dir, tool), filepath.Join(dir, "target-"+tool)); err != nil {
			t.Fatal(err)
		}
		writeReleaseFixture(t, dir, tool, `#!/bin/sh
set -eu
fixture=$(/usr/bin/dirname "$0")
case "${HOME:-}:${13:-}" in
  */baseline/oci/*) exec "$fixture/previous/`+tool+`" "$@" ;;
esac
exec "$fixture/target-`+tool+`" "$@"
`)
	}
	writeReleaseFixture(t, dir, "mv", `#!/bin/sh
set -eu
fixture=$(/usr/bin/dirname "$0")
case "${2:-}" in
  */baseline/consumer.tmp)
    printf 'fixture baseline stdout\n'
    if [ "$(cat "$fixture/baseline-handoff-fault")" = 'missing handoff' ]; then exit 0; fi ;;
  */consumer.tmp)
    # Once the target is verified, the caller's file is no longer an input.
    printf '%s\n' 'not the verified target record' > "$fixture/input.json" ;;
esac
exec /bin/mv "$@"
`)
}

func TestExerciseUpgradeRequiresExactVerifiedTargetAndBaseline(t *testing.T) {
	const targetRef = "refs/tags/" + modernTag + "\n"
	const previousRelease = "releases/tags/" + upgradePredecessor + "\n"
	const previousRef = "refs/tags/" + upgradePredecessor + "\n"
	const baselineLookups = targetRef + targetRef + previousRef
	for _, tc := range []struct {
		name, targetOCI, baselineOCI, fault, rowFault, lookups, baselineCalls, diagnostic string
		status                                                                            int
		ran                                                                               bool
	}{
		{name: "success", lookups: baselineLookups, baselineCalls: ociCalls, ran: true},
		{name: "unverified target stops before baseline", targetOCI: "image-sbom", lookups: targetRef, diagnostic: "signature: image SPDX SBOM", status: 1},
		{name: "missing predecessor never falls back", fault: "missing predecessor", lookups: targetRef + targetRef, diagnostic: "could not read public release " + upgradePredecessor, status: 1},
		{name: "unverified baseline stops before launch", baselineOCI: "image-sbom", lookups: baselineLookups, baselineCalls: ociCalls, diagnostic: "signature: image SPDX SBOM", status: 1},
		{name: "absent baseline handoff stops before launch", fault: "missing handoff", lookups: baselineLookups, baselineCalls: ociCalls, diagnostic: "missing verified baseline handoff", status: 1},
		{name: "no success without a marker", rowFault: "absent-marker", lookups: baselineLookups, baselineCalls: ociCalls, diagnostic: "expected exactly one terminal row marker for upgrade", status: 1, ran: true},
		{name: "no success with another row's marker", rowFault: "wrong-marker", lookups: baselineLookups, baselineCalls: ociCalls, diagnostic: "expected exactly one terminal row marker for upgrade", status: 1, ran: true},
		{name: "marker cannot replace a zero exit", rowFault: "failed-with-marker", lookups: baselineLookups, baselineCalls: ociCalls, diagnostic: "upgrade exited 19", status: 19, ran: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), tc.targetOCI, tc.rowFault)
			seedLauncherUpgrade(t, dir, tc.baselineOCI, tc.fault)
			env := launcherRowEnv(t, dir, scratch, "upgrade")
			env = append(env, hostileGitEnv...)
			env = append(env, "DOCKER_CONFIG=/sentinel", "REGISTRY_AUTH_FILE=/sentinel", "HELM_REGISTRY_CONFIG=/sentinel", "CURL_HOME=/sentinel")
			out, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row upgrade `+modernTag+` input.json`, hostileLauncherState(t, dir, env)...)
			if tc.status == 0 {
				wantLog := launcherProvenance(t, dir) + launcherProvenance(t, filepath.Join(dir, "previous"))
				if err != nil || out != launcherEvidence+"PASS a3:upgrade\n" || stderr != wantLog {
					t.Errorf("wanted only terminal upgrade evidence: %v\nstdout: %q\nstderr: %q", err, out, stderr)
				}
			} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.status || out != "" || !strings.HasSuffix(stderr, tc.diagnostic+"\n") {
				t.Errorf("wanted exit %d, no stdout and diagnostic %q: %v\nstdout: %q\nstderr: %q", tc.status, tc.diagnostic, err, out, stderr)
			}
			if got := readReleaseFixture(t, dir, "tag.calls"); got != tc.lookups {
				t.Errorf("public tag lookups = %q, want %q", got, tc.lookups)
			}
			if tc.lookups == targetRef {
				if _, err := os.Stat(filepath.Join(dir, "curl.calls")); !os.IsNotExist(err) {
					t.Errorf("unverified target reached Release metadata: %v", err)
				}
			} else if got := readReleaseFixture(t, dir, "curl.calls"); got != previousRelease {
				t.Errorf("expected only the predecessor Release metadata, got %q", got)
			}
			if got := readReleaseFixture(t, dir, "oci.calls"); got != ociCalls {
				t.Errorf("target OCI calls = %q, want %q", got, ociCalls)
			}
			if got := readReleaseFixture(t, filepath.Join(dir, "previous"), "oci.calls"); got != tc.baselineCalls {
				t.Errorf("baseline OCI calls = %q, want %q", got, tc.baselineCalls)
			}
			for _, name := range []string{"build.args", "row.args"} {
				_, err := os.Stat(filepath.Join(dir, name))
				if (tc.ran && err != nil) || (!tc.ran && !os.IsNotExist(err)) {
					t.Errorf("expected %s present=%v, got %v", name, tc.ran, err)
				}
			}
			if tc.status == 0 {
				if got := readReleaseFixture(t, dir, "input.json"); got != "not the verified target record\n" {
					t.Errorf("fixture did not replace the caller's record after target verification: %q", got)
				}
				root, err := filepath.EvalSymlinks("../..")
				if err == nil {
					root, err = filepath.Abs(root)
				}
				if err != nil {
					t.Fatal(err)
				}
				args := strings.Split(strings.TrimSuffix(readReleaseFixture(t, dir, "row.args"), "\n"), "\n")
				if len(args) != 5 || args[0] != "upgrade" || filepath.Base(args[1]) != "verified" || filepath.Dir(filepath.Dir(args[1])) != scratch ||
					args[2] != filepath.Join(filepath.Dir(args[1]), "baseline") || args[3] != root || args[4] != readReleaseFixture(t, dir, "expected-buildkit") {
					t.Errorf("unexpected upgrade executor argv: %q", args)
				}
			}
			assertLauncherScratchEmpty(t, scratch)
		})
	}
}

func TestExerciseUpgradeCancellationDuringBaselineLookup(t *testing.T) {
	dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "")
	seedLauncherUpgrade(t, dir, "success", "")
	writeReleaseFixture(t, dir, "hold-previous-release", "")
	verifier, err := filepath.Abs("../../hack/release-verify.sh")
	if err != nil {
		t.Fatal(err)
	}
	env := append(releaseNotesCacheEnv(t), launcherRowEnv(t, dir, scratch, "upgrade")...)
	cmd := recordScriptCommand(dir, `exec "$VERIFIER" exercise-row upgrade `+modernTag+` input.json`, append(env, "VERIFIER="+verifier)...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait(); close(waited) }()
	t.Cleanup(func() {
		writeReleaseFixture(t, dir, "resume-previous-release", "")
		select {
		case err := <-waited:
			if err != nil {
				t.Logf("launcher exit during fixture teardown: %v", err)
			}
		case <-time.After(3 * time.Second):
			_ = cmd.Process.Kill()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		if _, err := os.Stat(filepath.Join(dir, "entered-previous-release")); err == nil {
			break
		}
		select {
		case err := <-waited:
			t.Fatalf("launcher exited before waiting on the predecessor: %v\n%s", err, stderr.String())
		case <-ctx.Done():
			t.Fatal("predecessor record lookup did not start")
		case <-poll.C:
		}
	}
	paths, err := filepath.Glob(filepath.Join(scratch, "*", "verified", "consumer.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("baseline lookup started before the target handoff was published: %v, %v", paths, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waited:
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 143 || stdout.Len() != 0 || stderr.String() != launcherProvenance(t, dir) {
			t.Errorf("wanted baseline cancellation with no row evidence: %v\nstdout: %q\nstderr: %q", err, stdout.String(), stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("launcher did not exit while baseline lookup was still held")
	}
	for _, name := range []string{"build.args", "row.args"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("baseline cancellation reached %s: %v", name, err)
		}
	}
	assertLauncherScratchEmpty(t, scratch)
}

func TestExerciseUpgradeCancelsBackpressuredOutputBeforeMarker(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "large-evidence")
			seedLauncherUpgrade(t, dir, "success", "")
			// Exceed the kernel pipe capacity even when it grows. Do not read
			// beyond the first byte until after signalling the launcher PID.
			const fullEvidence = 2 << 20
			stub := readReleaseFixture(t, dir, "row-stub")
			writeReleaseFixture(t, dir, "row-stub", strings.Replace(stub, "%131072s", fmt.Sprintf("%%%ds", fullEvidence), 1))
			verifier, err := filepath.Abs("../../hack/release-verify.sh")
			if err != nil {
				t.Fatal(err)
			}
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close(); _ = w.Close() }()
			stderr, err := os.Create(filepath.Join(dir, "launcher.stderr"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stderr.Close() }()
			env := append(releaseNotesCacheEnv(t), launcherRowEnv(t, dir, scratch, "upgrade")...)
			cmd := recordScriptCommand(dir, `exec "$VERIFIER" exercise-row upgrade `+modernTag+` input.json`, append(env, "VERIFIER="+verifier)...)
			cmd.Stdout, cmd.Stderr = w, stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait(); close(waited) }()
			t.Cleanup(func() {
				select {
				case err := <-waited:
					if err != nil {
						t.Logf("launcher exit during fixture teardown: %v", err)
					}
				case <-time.After(3 * time.Second):
					_ = cmd.Process.Kill()
				}
			})
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if err := r.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var first [1]byte
			if _, err := io.ReadFull(r, first[:]); err != nil || first[0] != ' ' {
				t.Fatalf("did not begin copying buffered evidence: %q, %v\n%s", first, err, readReleaseFixture(t, dir, "launcher.stderr"))
			}
			assertLauncherScratchEmpty(t, scratch)
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			var waitErr error
			exited := false
			select {
			case waitErr = <-waited:
				exited = true
			case <-time.After(3 * time.Second):
				t.Error("launcher did not exit while stdout was blocked")
			}
			// Drain even on the regression so the failure shows whether PASS
			// escaped after the reader freed capacity and the trap finally ran.
			if err := r.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			out, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("launcher left a writer attached to stdout: %v", err)
			}
			if strings.Contains(string(out), "PASS a3:") || len(out) >= fullEvidence {
				t.Errorf("cancellation did not stop evidence before the marker: copied %d bytes, marker present=%v", len(out)+1, strings.Contains(string(out), "PASS a3:"))
			}
			if !exited {
				select {
				case waitErr = <-waited:
				case <-time.After(3 * time.Second):
					t.Fatal("launcher did not exit after stdout drained")
				}
			}
			if exit, ok := waitErr.(*exec.ExitError); !ok || exit.ExitCode() != 128+int(sig) {
				t.Errorf("wanted cancellation by %s, got %v\n%s", sig, waitErr, readReleaseFixture(t, dir, "launcher.stderr"))
			}
		})
	}
}

func TestExerciseUpgradeDoesNotPublishMarkerAfterCopyFailure(t *testing.T) {
	dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "")
	seedLauncherUpgrade(t, dir, "success", "")
	// Inject a failed read without breaking stdout: a misplaced marker
	// write would still reach the consumer.
	writeReleaseFixture(t, dir, "head", `#!/bin/sh
case "$#:$1" in
2:-c) printf 'partial evidence\n'; exit 29 ;;
esac
exec /usr/bin/head "$@"
`)
	out, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row upgrade `+modernTag+` input.json`, launcherRowEnv(t, dir, scratch, "upgrade")...)
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 29 || out != "partial evidence\n" || !strings.HasSuffix(stderr, "release verify: could not copy verified row evidence\n") {
		t.Errorf("wanted a copy error without a marker: %v\nstdout: %q\nstderr: %q", err, out, stderr)
	}
	assertLauncherScratchEmpty(t, scratch)
}

func TestExerciseUpgradePreservesExactMarkerBytes(t *testing.T) {
	for _, tc := range []struct{ name, format, want string }{
		{"marker only", `printf 'PASS a3:%s\n' "$1"`, "PASS a3:upgrade\n"},
		{"no final newline", `printf 'fixture row evidence\nPASS a3:%s' "$1"`, launcherEvidence + "PASS a3:upgrade"},
		{"NUL before repeated suffix", `printf 'fixture row evidence\nPASS a3:%s\000PASS a3:%s\n' "$1" "$1"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "")
			seedLauncherUpgrade(t, dir, "success", "")
			stub := readReleaseFixture(t, dir, "row-stub")
			writeReleaseFixture(t, dir, "row-stub", strings.Replace(stub, `printf 'fixture row evidence\nPASS a3:%s\n' "$1"`, tc.format, 1))
			out, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row upgrade `+modernTag+` input.json`, launcherRowEnv(t, dir, scratch, "upgrade")...)
			if tc.want != "" {
				if err != nil || out != tc.want {
					t.Errorf("did not preserve the checked bytes: %v, stdout=%q, stderr=%q", err, out, stderr)
				}
			} else if err == nil || out != "" || !strings.HasSuffix(stderr, "release verify: expected exactly one terminal row marker for upgrade\n") {
				t.Errorf("wanted refusal of a malformed terminal marker: %v, stdout=%q, stderr=%q", err, out, stderr)
			}
			assertLauncherScratchEmpty(t, scratch)
		})
	}
}

// Fill a test-owned pipe, then leave exactly reserve bytes at the write end.
// In particular, don't just read reserve bytes from a full pipe: Linux can
// require an entire page to be read before it makes any write space available.
func fillUpgradeOutputPipe(t *testing.T, r, w *os.File, reserve int) string {
	t.Helper()
	fd := int(w.Fd())
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags); err != nil {
			t.Fatal(err)
		}
	}()
	chunk := []byte(strings.Repeat("x", 64<<10))
	filled := 0
	for p := chunk; ; {
		n, err := unix.Write(fd, p)
		if n > 0 {
			filled += n
		}
		if err == unix.EAGAIN {
			if len(p) == 1 {
				break
			}
			p = p[:1]
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if filled < reserve || filled == 0 {
		t.Fatalf("cannot exercise marker with %d bytes of pipe capacity", filled)
	}
	if reserve == 0 {
		return strings.Repeat("x", filled)
	}
	if _, err := io.CopyN(io.Discard, r, int64(filled)); err != nil {
		t.Fatal(err)
	}
	prefix := strings.Repeat("x", filled-reserve)
	for p := []byte(prefix); len(p) != 0; {
		n, err := unix.Write(fd, p)
		if err != nil || n <= 0 {
			t.Fatalf("cannot prefill pipe up to the evidence: %d, %v", n, err)
		}
		p = p[n:]
	}
	return prefix
}

func TestExerciseUpgradeBlockedMarkerIsCancellableAndBounded(t *testing.T) {
	for _, tc := range []struct {
		name, evidence string
		markerSlack    int
		signal         syscall.Signal
		status         int
	}{
		{"marker only TERM", "", 0, syscall.SIGTERM, 143},
		{"evidence fills pipe INT", launcherEvidence, 0, syscall.SIGINT, 130},
		{"room for a fragment, not a marker", "", len("PASS a3:upgrade\n") - 1, syscall.SIGTERM, 143},
		{"no reader deadline", "", 0, 0, 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "")
			seedLauncherUpgrade(t, dir, "success", "")
			stub := readReleaseFixture(t, dir, "row-stub")
			if tc.evidence == "" {
				writeReleaseFixture(t, dir, "row-stub", strings.Replace(stub, `printf 'fixture row evidence\nPASS a3:%s\n'`, `printf 'PASS a3:%s\n'`, 1))
			}
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close(); _ = w.Close() }()
			prefix := fillUpgradeOutputPipe(t, r, w, len(tc.evidence)+tc.markerSlack)
			fd := w.Fd()
			originalFlags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
			if err != nil {
				t.Fatal(err)
			}
			verifier, err := filepath.Abs("../../hack/release-verify.sh")
			if err != nil {
				t.Fatal(err)
			}
			stderr, err := os.Create(filepath.Join(dir, "launcher.stderr"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stderr.Close() }()
			env := append(releaseNotesCacheEnv(t), launcherRowEnv(t, dir, scratch, "upgrade")...)
			cmd := recordScriptCommand(dir, `exec "$VERIFIER" exercise-row upgrade `+modernTag+` input.json`, append(env, "VERIFIER="+verifier)...)
			cmd.Stdout, cmd.Stderr = w, stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait(); close(waited) }()
			t.Cleanup(func() {
				select {
				case err := <-waited:
					if err != nil {
						t.Logf("launcher exit during fixture teardown: %v", err)
					}
				case <-time.After(3 * time.Second):
					_ = cmd.Process.Kill()
				}
			})
			bystander := exec.Command("/bin/sleep", "30")
			bystander.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: cmd.Process.Pid}
			if err := bystander.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = bystander.Process.Kill(); _ = bystander.Wait() })
			timerPID, writerPID := waitForUpgradeMarkerWriter(t, dir, cmd.Process.Pid, waited)
			assertLauncherScratchEmpty(t, scratch)
			// No reader drains the pipe between the live writer and the
			// expected exit. Signal the launcher PID, never a process group.
			maxWait := 9 * time.Second
			if tc.signal != 0 {
				if err := cmd.Process.Signal(tc.signal); err != nil {
					t.Fatal(err)
				}
				maxWait = 2 * time.Second
			}
			var waitErr error
			exited := false
			select {
			case waitErr = <-waited:
				exited = true
			case <-time.After(maxWait):
				t.Error("launcher did not exit while the marker was backpressured")
			}
			if flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0); err != nil || flags != originalFlags {
				t.Errorf("launcher changed the caller's stdout flags: before=%d after=%d err=%v", originalFlags, flags, err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			if err := r.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			out, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("marker writer left stdout open: %v", err)
			}
			if string(out) != prefix+tc.evidence {
				t.Errorf("wanted only the pipe fill and %d bytes of evidence; got %d extra bytes, PASS present=%v", len(tc.evidence), len(out)-len(prefix+tc.evidence), strings.Contains(string(out), "PASS a3:"))
			}
			if !exited {
				select {
				case waitErr = <-waited:
				case <-time.After(3 * time.Second):
					t.Fatal("launcher did not exit after stdout drained")
				}
			}
			if exit, ok := waitErr.(*exec.ExitError); !ok || exit.ExitCode() != tc.status {
				t.Errorf("wanted exit %d, got %v\n%s", tc.status, waitErr, readReleaseFixture(t, dir, "launcher.stderr"))
			}
			if tc.signal == 0 && !strings.HasSuffix(readReleaseFixture(t, dir, "launcher.stderr"), "release verify: terminal row marker write timed out\n") {
				t.Error("marker deadline was not diagnosed")
			}
			liveBystander := false
			for _, proc := range ociProcesses(t) {
				if proc.pid == timerPID || proc.pid == writerPID {
					t.Errorf("launcher did not reap the marker job: %+v", proc)
				}
				if proc.pid == bystander.Process.Pid && proc.group == cmd.Process.Pid && !strings.Contains(proc.state, "Z") {
					liveBystander = true
				}
			}
			if !liveBystander {
				t.Error("the unrelated member of the launcher's process group did not survive")
			}
		})
	}
}

func waitForUpgradeMarkerWriter(t *testing.T, dir string, launcherPID int, waited <-chan error) (int, int) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		if pid, err := os.ReadFile(filepath.Join(dir, "marker-timer.pid")); err == nil {
			if timer, err := strconv.Atoi(strings.TrimSpace(string(pid))); err == nil {
				processes := ociProcesses(t)
				for _, wrapper := range processes {
					if wrapper.pid != timer || wrapper.parent != launcherPID {
						continue
					}
					for _, writer := range processes {
						if writer.parent == timer && !strings.Contains(writer.state, "Z") {
							return timer, writer.pid
						}
					}
				}
			}
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case err := <-waited:
			t.Fatalf("launcher exited before the marker writer started: %v\n%s", err, readReleaseFixture(t, dir, "launcher.stderr"))
		case <-deadline.C:
			t.Fatalf("launcher did not start the marker writer\n%s", readReleaseFixture(t, dir, "launcher.stderr"))
		case <-poll.C:
		}
	}
}
