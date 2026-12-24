// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	controlWorkflow = "Quinyte/assayd/.github/workflows/verify-release.yml@refs/heads/main"
	oldChartDigest  = "sha256:01b20bc598a084dc1b620c6bd10bede4fedc7b0ad2ece0e4c4869d8b6b8fcf2f"
)

func publishedControlCommand(t *testing.T, ctx context.Context, dir string, args []string, env ...string) *exec.Cmd {
	t.Helper()
	script, err := filepath.Abs("../../hack/release-controls.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", append([]string{"-p", script}, args...)...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	path := releaseFixtureToolPath(t, "/bin:/usr/bin", "go", "jq", "sha256sum")
	cmd.Env = append([]string{"PATH=" + dir + ":" + path, "HOME=" + dir,
		"TMPDIR=" + filepath.Join(dir, "private runs"), "GIT_CONFIG_GLOBAL=/dev/null",
		"GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_REPOSITORY=Quinyte/assayd",
		"GITHUB_REF=refs/heads/main", "GITHUB_WORKFLOW_REF=" + controlWorkflow,
		"GITHUB_OUTPUT=" + filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY=" + filepath.Join(dir, "summary")}, releaseNotesCacheEnv(t)...)
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

func runPublishedControl(t *testing.T, dir string, args []string, env ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := publishedControlCommand(t, ctx, dir, args, env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	status := 0
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || ctx.Err() != nil {
			t.Fatalf("control did not run to completion: %v\n%s", err, stderr.String())
		}
		status = exit.ExitCode()
	}
	return stdout.String(), stderr.String(), status
}

func publishedControlFixture(t *testing.T, install string) (string, string) {
	t.Helper()
	dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", install)
	image, _ := ociFixture(t, dir, "success")
	record := strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1)
	body, err := json.Marshal(map[string]any{
		"tag_name": modernTag, "draft": false, "prerelease": true,
		"body": "```assayd-release-record-v1\n" + record + "\n```\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	writePublicResponse(t, dir, "release", 200, string(body))
	if err := os.Mkdir(filepath.Join(dir, "private runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Observe both inputs at the cleanup boundary, without changing the way the
	// verifier loads the public record or checks the recipes and artifacts.
	writeReleaseFixture(t, dir, "rm", `#!/bin/sh
set -eu
fixture=$(dirname "$0")
if [ "${1:-} ${2:-}" = '-rf --' ] && [ -d "$3/seeded" ]; then
  [ ! "$3/verified/target/docs/install.md" -ef "$3/seeded/target/docs/install.md" ] || exit 6
  cp -R "$3/verified/target" "$fixture/original-tree"
  cp -R "$3/seeded/target" "$fixture/seeded-tree"
  cp "$3/verified/consumer.json" "$fixture/original-consumer.json"
  cp "$3/seeded/record.json" "$fixture/seeded-record.json"
  if [ -f "$fixture/hold-cleanup" ]; then
    [ -f "$3/seeded/target/docs/install.md" ] || exit 6
    : > "$fixture/cleanup-entered"
    while [ ! -e "$fixture/cleanup-resume" ]; do sleep 0.02; done
  fi
  if [ -f "$fixture/cleanup-fault" ]; then /bin/rm "$@"; exit 7; fi
fi
exec /bin/rm "$@"
`)
	for _, tool := range []string{"docker", "kind", "kubectl", "gh", "oras"} {
		writeReleaseFixture(t, dir, tool, "#!/bin/sh\nprintf '%s\\n' \"$0\" >> \"$(dirname \"$0\")/unexpected-tool\"\nexit 6\n")
	}
	return dir, record
}

func checkControlSideEffects(t *testing.T, dir string) {
	t.Helper()
	for _, file := range []string{"unexpected-tool", "output", "summary"} {
		if _, err := os.Stat(filepath.Join(dir, file)); !os.IsNotExist(err) {
			t.Errorf("control must not leave %s: %v", file, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, "private runs"))
	if err != nil || len(entries) != 0 {
		t.Errorf("control must dispose of private scratch: %v, %v", entries, err)
	}
}

func TestPublishedControlsAreIndependent(t *testing.T) {
	// Use CRLF and another mention of the active release outside the marked
	// literal. The seeded copy must change only the version token in that fence.
	install := strings.ReplaceAll(completeInstallRecipes(t), "\n", "\r\n")
	stale := strings.Replace(install, pinPull, strings.Replace(pinPull, "0.8.0-rc.1", "0.6.0", 1), 1)
	line := 1 + strings.Count(strings.SplitN(install, pinPull, 2)[0], "\n")
	for _, mode := range []string{"stale-doc-pin", "wrong-digest"} {
		t.Run(mode, func(t *testing.T) {
			dir, record := publishedControlFixture(t, install)
			releaseBody := readReleaseFixture(t, dir, "release")
			stdout, stderr, status := runPublishedControl(t, dir, []string{mode, modernTag}, hostileGitEnv...)
			wantInstall, wantRecord, wantCalls := stale, record, ociCalls
			wantSeed := fmt.Sprintf("seeded docs/install.md:%d: 0.8.0-rc.1 -> 0.6.0", line)
			wantFailure := fmt.Sprintf("docs/install.md:%d: stale-install-pin: found 0.6.0, expected 0.8.0-rc.1", line)
			if mode == "wrong-digest" {
				wantInstall = install
				wantRecord = strings.Replace(record, chartDigest, oldChartDigest, 1)
				wantSeed = "seeded expected chart digest: " + chartDigest + " -> " + oldChartDigest
				wantFailure = "release verify: chart-digest-mismatch: tag pull yielded " + chartDigest + ", expected " + oldChartDigest
				wantCalls += "chart-tag "
			}
			if status != 1 || stdout != "" || stderr != "release controls: unseeded source/record/OCI preflight passed for "+modernTag+"\nrelease controls: "+wantSeed+"\n"+wantFailure+"\n" {
				t.Fatalf("want only baseline, seed and exact named refusal; exit=%d stdout=%q stderr=%q", status, stdout, stderr)
			}
			if got := readReleaseFixture(t, dir, "oci.calls"); got != wantCalls {
				t.Errorf("OCI calls: got %q, want %q", got, wantCalls)
			}
			if got := readReleaseFixture(t, dir, "curl.calls"); got != "releases/tags/"+modernTag+"\n" {
				t.Errorf("wanted a single public Release read for unseeded preflight: %q", got)
			}
			if got := readReleaseFixture(t, dir, "tag.calls"); got != strings.Repeat("refs/tags/"+modernTag+"\n", 2) {
				t.Errorf("wanted two exact tag lookups for unseeded preflight: %q", got)
			}
			if got := readReleaseFixture(t, dir, "git.calls"); got != "init fetch rev-parse ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree cat-file " {
				t.Errorf("wanted one fetch of the target blobs: %q", got)
			}
			if readReleaseFixture(t, dir, "release") != releaseBody || readReleaseFixture(t, dir, "source.doc") != install {
				t.Error("control altered the source blobs or the public Release response")
			}
			for path, want := range map[string]string{
				"docs/install.md": install, "docs/supply-chain.md": completeSupplyRecipes(),
				echoSuite: readReleaseFixture(t, "../..", echoSuite), echoAgent: readReleaseFixture(t, "../..", echoAgent),
				badRevision: readReleaseFixture(t, "../..", badRevision),
			} {
				wantCopy := want
				if path == "docs/install.md" {
					wantCopy = wantInstall
				}
				if readReleaseFixture(t, dir, "original-tree/"+path) != want || readReleaseFixture(t, dir, "seeded-tree/"+path) != wantCopy {
					t.Errorf("control changed the wrong bytes in original or copied %s", path)
				}
			}
			var original struct{ Record json.RawMessage }
			if err := json.Unmarshal([]byte(readReleaseFixture(t, dir, "original-consumer.json")), &original); err != nil {
				t.Fatal(err)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, original.Record); err != nil || compact.String() != record {
				t.Errorf("control altered the record verified by the baseline: %s (%v)", original.Record, err)
			}
			if readReleaseFixture(t, dir, "seeded-record.json") != wantRecord+"\n" {
				t.Error("control did not preserve the other expected record fields")
			}
			checkControlSideEffects(t, dir)
		})
	}
}

func TestPublishedControlsRefuseMisuse(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  []string
	}{
		{name: "historical", args: []string{"stale-doc-pin", "v0.7.0"}},
		{name: "older", args: []string{"wrong-digest", "v0.6.0"}},
		{name: "future version alias", args: []string{"wrong-digest", "latest"}},
		{name: "noncanonical tag", args: []string{"wrong-digest", "v0.8.0-rc.01"}},
		{name: "traversal", args: []string{"stale-doc-pin", "v0.8.0/../v0.7.0"}},
		{name: "record file", args: []string{"wrong-digest", modernTag, "record.json"}},
		{name: "no control", args: []string{"none", modernTag}},
		{name: "wrong control", args: []string{"--wrong-digest", modernTag}},
		{name: "missing tag", args: []string{"wrong-digest"}},
		{name: "publication workflow", env: []string{"GITHUB_WORKFLOW_REF=Quinyte/assayd/.github/workflows/release.yml@refs/heads/main"}},
		{name: "reusable record on manual caller", env: []string{"CALL_RECORD={}"}},
		{name: "non-dispatch caller", env: []string{"GITHUB_EVENT_NAME=workflow_call"}},
		{name: "wrong ref", env: []string{"GITHUB_REF=refs/tags/" + modernTag}},
		{name: "wrong repo", env: []string{"GITHUB_REPOSITORY=foreign/assayd"}},
		{name: "relative tool path", env: []string{"PATH=.:/bin:/usr/bin"}},
		{name: "relative scratch parent", env: []string{"TMPDIR=."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _ := publishedControlFixture(t, completeInstallRecipes(t))
			args := tc.args
			if args == nil {
				args = []string{"wrong-digest", modernTag}
			}
			stdout, stderr, status := runPublishedControl(t, dir, args, tc.env...)
			if status != 2 || stdout != "" || !strings.HasPrefix(stderr, "release controls: control-setup:") || strings.Contains(stderr, "\nrelease controls: seeded ") {
				t.Errorf("wanted local setup refusal; exit=%d stdout=%q stderr=%q", status, stdout, stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "curl.calls")); !os.IsNotExist(err) || readReleaseFixture(t, dir, "oci.calls") != "" {
				t.Error("misuse must be rejected before public reads")
			}
			checkControlSideEffects(t, dir)
		})
	}
}

// A control must say that it is waiting for GitHub, and why it gave up.
func TestPublishedControlsReportRefusedReleaseReads(t *testing.T) {
	const attempt = "release record: attempt %d of 3 to read releases/tags/" + modernTag + " got HTTP 503 x-ratelimit-remaining=41 x-ratelimit-reset=1798139999 retry-after=; %s\n"
	dir, _ := publishedControlFixture(t, completeInstallRecipes(t))
	stubReleaseClock(t, dir)
	writeReleaseFixture(t, dir, "release.status", "503\n")
	stdout, stderr, status := runPublishedControl(t, dir, []string{"wrong-digest", modernTag})
	want := fmt.Sprintf(attempt, 1, "retrying in 60s") + fmt.Sprintf(attempt, 2, "retrying in 60s") +
		fmt.Sprintf(attempt, 3, "giving up after waiting 120s") +
		"release controls: control-setup: unseeded source/record/OCI preflight failed (exit 1)\n"
	if status != 2 || stdout != "" || stderr != want {
		t.Errorf("exit=%d stdout=%q stderr=%q, want exit 2 and %q", status, stdout, stderr, want)
	}
	checkControlSideEffects(t, dir)
}

// A wait can last an hour, so the log has to show the refusal while it runs.
func TestPublishedControlsReportARefusalBeforeTheWaitEnds(t *testing.T) {
	dir, _ := publishedControlFixture(t, completeInstallRecipes(t))
	stubReleaseClock(t, dir)
	writeReleaseFixture(t, dir, "release.status", "503\n")
	writeReleaseFixture(t, dir, "hold-wait", "")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := publishedControlCommand(t, ctx, dir, []string{"wrong-digest", modernTag})
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }()
	defer func() { _ = cmd.Process.Signal(syscall.SIGTERM) }()
	line, err := bufio.NewReader(stderr).ReadString('\n')
	if err != nil || !strings.HasSuffix(line, "; retrying in 60s\n") {
		t.Errorf("first line = %q, %v; want the refusal", line, err)
	}
	// The stubbed wait lasts 30 seconds, so a line this early came during it.
	if ctx.Err() != nil {
		t.Error("the refusal was not reported while the wait was running")
	}
}

func TestPublishedControlsScratchGroupCancellation(t *testing.T) {
	dir, _ := publishedControlFixture(t, completeInstallRecipes(t))
	writeReleaseFixture(t, dir, "mktemp", `#!/bin/sh
set -eu
fixture=$(dirname "$0")
path=$(/usr/bin/mktemp "$@")
: > "$fixture/allocator-created"
while [ ! -e "$fixture/allocator-resume" ]; do sleep 0.02; done
printf '%s\n' "$path"
`)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := publishedControlCommand(t, ctx, dir, []string{"wrong-digest", modernTag})
	// Signal the control and its allocator, not the Go harness or caller.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	}()
	defer func() { _ = os.WriteFile(filepath.Join(dir, "allocator-resume"), nil, 0o600) }()
	waitOCIFile(t, dir, "allocator-created")
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "allocator-resume", "")
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 143 || stdout.Len() != 0 || stderr.String() != "release controls: control-setup: interrupted\n" {
		t.Errorf("wanted interrupted setup; got %v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	assertPreflightAllocationStopped(t, dir)
	checkControlSideEffects(t, dir)
}

func TestPublishedControlsCleanupGroupCancellation(t *testing.T) {
	install := completeInstallRecipes(t)
	line := 1 + strings.Count(strings.SplitN(install, pinPull, 2)[0], "\n")
	progress := "release controls: unseeded source/record/OCI preflight passed for " + modernTag + "\n" +
		fmt.Sprintf("release controls: seeded docs/install.md:%d: 0.8.0-rc.1 -> 0.6.0\n", line)
	for _, tc := range []struct{ name, diagnostic string }{
		{"seeded-refusal", "interrupted"},
		{"exit-teardown", "interrupted"},
		{"removal-fails", "could not remove private scratch"},
	} {
		for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(tc.name+"/"+sig.String(), func(t *testing.T) {
				dir, _ := publishedControlFixture(t, install)
				writeReleaseFixture(t, dir, "hold-cleanup", "")
				switch tc.name {
				case "exit-teardown":
					stubSeededPinGuard(t, dir, "extra-diagnostic")
				case "removal-fails":
					writeReleaseFixture(t, dir, "cleanup-fault", "")
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				cmd := publishedControlCommand(t, ctx, dir, []string{"stale-doc-pin", modernTag})
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				log, err := os.Create(filepath.Join(dir, "control.stderr"))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = log.Close() }()
				var stdout strings.Builder
				cmd.Stdout, cmd.Stderr = &stdout, log
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				waited := make(chan error, 1)
				go func() { waited <- cmd.Wait(); close(waited) }()
				defer func() {
					_ = os.WriteFile(filepath.Join(dir, "cleanup-resume"), nil, 0o600)
					for range waited {
					}
				}()
				poll := time.NewTicker(10 * time.Millisecond)
				defer poll.Stop()
				for {
					if _, err := os.Stat(filepath.Join(dir, "cleanup-entered")); err == nil {
						break
					} else if !os.IsNotExist(err) {
						t.Fatal(err)
					}
					select {
					case err := <-waited:
						t.Fatalf("control exited before removal was held: %v\n%s", err, readReleaseFixture(t, dir, "control.stderr"))
					case <-ctx.Done():
						t.Fatal("control did not reach removal")
					case <-poll.C:
					}
				}
				if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
					t.Fatal(err)
				}
				select {
				case err = <-waited:
					t.Errorf("control exited while removal was held: %v", err)
				case <-time.After(100 * time.Millisecond):
					if got := readReleaseFixture(t, dir, "control.stderr"); got != progress {
						t.Errorf("control reported a result before removal: %q", got)
					}
					second := syscall.SIGTERM
					if sig == second {
						second = syscall.SIGINT
					}
					if signalErr := syscall.Kill(-cmd.Process.Pid, second); signalErr != nil {
						t.Fatal(signalErr)
					}
					writeReleaseFixture(t, dir, "cleanup-resume", "")
					select {
					case err = <-waited:
					case <-time.After(3 * time.Second):
						_ = cmd.Process.Kill()
						t.Fatal("control did not exit after releasing removal")
					}
				}
				var exit *exec.ExitError
				stderr := readReleaseFixture(t, dir, "control.stderr")
				if !errors.As(err, &exit) || exit.ExitCode() != 128+int(sig) || stdout.Len() != 0 ||
					stderr != progress+"release controls: control-setup: "+tc.diagnostic+"\n" {
					t.Errorf("wanted only %q after removal; got %v stdout=%q stderr=%q", tc.diagnostic, err, stdout.String(), stderr)
				}
				checkControlSideEffects(t, dir)
			})
		}
	}
}

func TestPublishedControlsDistinguishSetupAndSurvival(t *testing.T) {
	for _, tc := range []struct {
		name, mode, diagnostic, calls string
		status                        int
	}{
		{"missing-public-release", "wrong-digest", "control-setup: unseeded source/record/OCI preflight failed", "", 2},
		{"stale-unseeded-pin", "stale-doc-pin", "control-setup: unseeded source/record/OCI preflight failed", "", 2},
		{"wrong-unseeded-digest", "wrong-digest", "control-setup: unseeded source/record/OCI preflight failed", "chart-tag ", 2},
		{"seeded-missing-run-id", "wrong-digest", "control-setup: tag chart digest guard failed without the exact seeded mismatch", ociCalls, 2},
		{"seeded-mismatched-commit", "wrong-digest", "control-setup: tag chart digest guard failed without the exact seeded mismatch", ociCalls, 2},
		{"seeded-registry-404", "wrong-digest", "control-setup: tag chart digest guard failed without the exact seeded mismatch", ociCalls + "chart-tag ", 2},
		{"tag-digest-drift", "wrong-digest", "control-setup: tag chart digest guard failed without the exact seeded mismatch", ociCalls + "chart-tag ", 2},
		{"extra-diagnostic", "stale-doc-pin", "control-setup: Path A recipe guard failed without the exact seeded mismatch", ociCalls, 2},
		{"survives-pin-guard", "stale-doc-pin", "control-survived: Path A recipe guard accepted the seeded input", ociCalls + ociCalls, 3},
		{"failed-cleanup", "stale-doc-pin", "control-setup: could not remove private scratch", ociCalls, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			install := completeInstallRecipes(t)
			if tc.name == "stale-unseeded-pin" {
				install = strings.Replace(install, pinPull, strings.Replace(pinPull, "0.8.0-rc.1", "0.6.0", 1), 1)
			}
			dir, _ := publishedControlFixture(t, install)
			switch tc.name {
			case "missing-public-release":
				writePublicResponse(t, dir, "release", 404, "")
			case "wrong-unseeded-digest":
				body := strings.Replace(readReleaseFixture(t, dir, "release"), chartDigest, oldChartDigest, 1)
				writePublicResponse(t, dir, "release", 200, body)
			case "seeded-missing-run-id", "seeded-mismatched-commit":
				// Damage the already seeded bytes, before the replay reads the record.
				filter := `del(.run_id)`
				if tc.name == "seeded-mismatched-commit" {
					filter = fmt.Sprintf(`.commit = %q`, otherCommit)
				}
				writeReleaseFixture(t, dir, "mv", `#!/bin/sh
set -eu
case "${3:-}" in
*/seeded/record.json)
  jq -ceS '`+filter+`' "$2" > "$2.fault"
  /bin/mv -- "$2.fault" "$2" ;;
esac
exec /bin/mv "$@"
`)
			case "seeded-registry-404", "tag-digest-drift":
				if err := os.Rename(filepath.Join(dir, "helm"), filepath.Join(dir, "helm-fixture")); err != nil {
					t.Fatal(err)
				}
				writeReleaseFixture(t, dir, "second-pull-fault", tc.name)
				writeReleaseFixture(t, dir, "helm", `#!/bin/sh
set -eu
fixture=$(/usr/bin/dirname "$0")
case "$PWD" in
*/seeded/oci/by-tag)
  "$fixture/helm-fixture" "$@" >/dev/null 2>&1
  case $(/bin/cat "$fixture/second-pull-fault") in
  seeded-registry-404) printf 'registry: 404 Not Found\n' >&2; exit 42 ;;
  tag-digest-drift) printf 'Digest: `+imageDigest+`\n' >&2; exit 0 ;;
  *) exit 6 ;;
  esac ;;
esac
exec "$fixture/helm-fixture" "$@"
`)
			case "extra-diagnostic", "survives-pin-guard":
				stubSeededPinGuard(t, dir, tc.name)
			case "failed-cleanup":
				writeReleaseFixture(t, dir, "cleanup-fault", "")
			}
			stdout, stderr, status := runPublishedControl(t, dir, []string{tc.mode, modernTag})
			if stdout != "" || status != tc.status || !strings.Contains(stderr, "release controls: "+tc.diagnostic) ||
				strings.Contains(stderr, "stale-install-pin:") || strings.Contains(stderr, "chart-digest-mismatch:") {
				t.Errorf("wanted only %q, not a seeded mismatch; exit=%d stdout=%q stderr=%q", tc.diagnostic, status, stdout, stderr)
			}
			if calls := readReleaseFixture(t, dir, "oci.calls"); calls != tc.calls {
				t.Errorf("OCI calls: got %q, want %q", calls, tc.calls)
			}
			if strings.HasPrefix(tc.diagnostic, "control-setup: unseeded") {
				if strings.Contains(stderr, "preflight passed") || strings.Contains(stderr, "\nrelease controls: seeded ") {
					t.Error("failed baseline was treated as a verified input")
				}
			} else if readReleaseFixture(t, dir, "seeded-record.json") == "" {
				t.Error("fault did not exercise a seeded preflight")
			}
			checkControlSideEffects(t, dir)
		})
	}
}

// Send every ordinary Go invocation to the pinned compiler. Only the seeded
// recipe command sees the chosen tool fault, after the real baseline is done.
func stubSeededPinGuard(t *testing.T, dir, fault string) {
	t.Helper()
	goPath, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	version, err := exec.Command(goPath, "env", "GOVERSION").Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]string{"GOVERSION": strings.TrimSpace(string(version)), "GOROOT": dir})
	if err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "toolchain-info", string(data)+"\n")
	writeReleaseFixture(t, dir, "real-go", goPath)
	writeReleaseFixture(t, dir, "pin-fault", fault)
	writeReleaseFixture(t, dir, "go", `#!/bin/sh
exec cat "$(dirname "$0")/toolchain-info"
`)
	writeReleaseFixture(t, dir, "bin/go", `#!/bin/sh
set -eu
fixture=$(dirname "$(dirname "$0")")
real=$(cat "$fixture/real-go")
case "${3:-} ${5:-} ${6:-} ${7:-}" in
'run ./hack/release-pin recipes '*/seeded/target)
  case $(cat "$fixture/pin-fault") in
  survives-pin-guard)
    root=$2 target=${7%/seeded/target}/verified/target
    shift 7
    exec "$real" -C "$root" run -mod=readonly ./hack/release-pin recipes "$target" "$@" ;;
  extra-diagnostic)
    status=0
    "$real" "$@" || status=$?
    printf 'extra unexpected error\n' >&2
    exit "$status" ;;
  esac ;;
esac
exec "$real" "$@"
`)
}
