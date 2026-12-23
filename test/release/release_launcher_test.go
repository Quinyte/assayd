// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const launcherEvidence = "fixture row evidence\n"

func runLauncher(t *testing.T, dir, script string, env ...string) (string, string, error) {
	t.Helper()
	verifier, err := filepath.Abs("../../hack/release-verify.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := recordScriptCommand(dir, script, append(append(releaseNotesCacheEnv(t), env...), "VERIFIER="+verifier)...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	return stdout.String(), stderr.String(), err
}

func launcherFixture(t *testing.T, doc, ociFault, rowFault string) (string, string) {
	t.Helper()
	dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", doc)
	image, amd64 := ociFixture(t, dir, ociFault)
	// The terminal write uses the same real GNU timeout as the verifier's
	// Git and OCI calls. Record its PID so pipe tests can see the live writer.
	deadline := readReleaseFixture(t, dir, "gtimeout")
	writeReleaseFixture(t, dir, "gtimeout", strings.Replace(deadline, "--verbose)", `--foreground)
  [ "$2 $3 $4 $5" = '--signal=TERM --kill-after=1s 5s /bin/dd' ] || exit 6
  printf '%s\n' "$$" > "$(dirname "$0")/marker-timer.pid" ;;
--verbose)`, 1))
	writeReleaseFixture(t, dir, "input.json", strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1))
	writeReleaseFixture(t, dir, "expected-amd64", amd64)
	writeReleaseFixture(t, dir, "row-fault", rowFault)
	scratch := filepath.Join(dir, "private runs")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := exec.Command("go", "env", "GOROOT", "GOVERSION").Output()
	if err != nil {
		t.Fatal(err)
	}
	goRoot, version, _ := strings.Cut(strings.TrimSpace(string(root)), "\n")
	writeReleaseFixture(t, dir, "real-go", filepath.Join(goRoot, "bin", "go"))
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "linux" && rowFault != "unsupported-supervisor" {
		// Exercise the real launcher and generic supervisor on Darwin, with a
		// stub for the Linux-only process-tree backend. Linux tests exercise
		// the unmodified kernel backend with real separate processes.
		backend, err := filepath.Abs("../../internal/releaserow/process_other.go")
		if err != nil {
			t.Fatal(err)
		}
		fake := filepath.Join(dir, "process_fixture.go")
		writeReleaseFixture(t, dir, "process_fixture.go", `package releaserow
import "context"
func enableProcessTree() error { return nil }
func drainProcessTree(context.Context) (bool, error) { return false, nil }
`)
		overlay, err := json.Marshal(struct{ Replace map[string]string }{map[string]string{backend: fake}})
		if err != nil {
			t.Fatal(err)
		}
		writeReleaseFixture(t, dir, "kernel-overlay.json", string(overlay))
	}
	// The Go shim delegates parser and supervisor code to the real pinned
	// toolchain. Replace the executor and, unless requested, the checker.
	writeReleaseFixture(t, dir, "go", fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' '%s'\n", fmt.Sprintf(`{"GOVERSION":%q,"GOROOT":%q}`, version, dir)))
	writeReleaseFixture(t, dir, "bin/go", `#!/bin/sh
set -eu
fixture=$(dirname "$(dirname "$0")")
real=$(cat "$fixture/real-go")
if [ "${3:-}" != build ]; then exec "$real" "$@"; fi
printf '%s\n' "$@" > "$fixture/build.args"
[ "$#" -eq 9 ] && [ "$1" = -C ] && [ -f "$2/hack/release-verify.sh" ] &&
[ "$4 $5" = '-mod=readonly -o' ] && [ "$7 $8 $9" = './hack/release-floor ./hack/release-operator ./hack/release-row' ] || exit 7
[ "$GOPROXY:$GOSUMDB:$GOTOOLCHAIN:$GOFLAGS:$GOENV:$CGO_ENABLED" = 'off:off:local:-buildvcs=false:off:0' ] &&
[ -z "${GH_TOKEN+x}${KUBECONFIG+x}${DOCKER_HOST+x}${ASSAYD_RELEASE_BUILDKIT_SOCKET+x}${BUILDKIT_HOST+x}" ] || exit 7
case $(cat "$fixture/row-fault") in
build-failure) exit 7 ;;
missing-executor) exit 0 ;;
esac
if [ -f "$fixture/kernel-overlay.json" ]; then
  "$real" -C "$2" build -mod=readonly -overlay "$fixture/kernel-overlay.json" -o "${6%/}/release-row" ./hack/release-row
else
  "$real" -C "$2" build -mod=readonly -o "${6%/}/release-row" ./hack/release-row
fi
case $(cat "$fixture/row-fault") in
unproved-zero|unproved-failure)
  fault=$(cat "$fixture/row-fault")
  cat > "${6%/}/release-row" <<'SH'
#!/bin/sh
set -eu
mkdir row-ownership
printf 'still needed\n' > row-ownership/owner-token
printf 'PASS a3:%s\n' "$1"
SH
  if [ "$fault" = unproved-failure ]; then printf 'exit 8\n' >> "${6%/}/release-row"; fi
  chmod 700 "${6%/}/release-row" ;;
esac
cp "$fixture/row-stub" "${6%/}/release-floor"
if [ "$(cat "$fixture/row-fault")" = real-operator ]; then
  "$real" -C "$2" build -mod=readonly -o "${6%/}/release-operator" ./hack/release-operator
else
  printf '#!/bin/sh\nexit 99\n' > "${6%/}/release-operator"
  chmod 700 "${6%/}/release-operator"
fi
`)
	writeReleaseFixture(t, dir, "row-stub", `#!/bin/sh
set -eu
fixture=${PATH#*:}
fixture=${fixture%%:*}
printf '%s\n' "$@" > "$fixture/row.args"
[ "$TMPDIR" = "$(pwd -P)" ] && [ "$2" = "$TMPDIR/verified" ] && [ "${PATH%%:*}" = "$TMPDIR/bin" ] &&
[ "$DOCKER_HOST" = unix:///launcher-owned.sock ] &&
[ -z "${KUBECONFIG+x}${GH_TOKEN+x}${GITHUB_TOKEN+x}${HELM_KUBECONTEXT+x}${ASSAYD_RELEASE_BUILDKIT_SOCKET+x}${ASSAYD_RELEASE_CHECKOUT+x}${BUILDKIT_HOST+x}" ] &&
[ -z "${DOCKER_CONFIG+x}${REGISTRY_AUTH_FILE+x}${HELM_REGISTRY_CONFIG+x}${CURL_HOME+x}${HTTPS_PROXY+x}" ] &&
[ "$(command -v release-operator)" = "$TMPDIR/bin/release-operator" ] &&
[ "$(cat "$fixture/oci.calls")" = '`+ociCalls+`' ] || exit 6
target_record="$fixture/input.json"
case "$1" in
floor-smoke)
  [ "$#" -eq 4 ] && [ "$3" = "$(sed -n '2p' "$fixture/build.args")" ] &&
  [ "$4" = "$(cat "$fixture/expected-buildkit")" ] && [ -S "$4" ] || exit 6 ;;
upgrade)
  [ "$#" -eq 5 ] && [ "$3" = "$TMPDIR/baseline" ] && [ "$4" = "$(sed -n '2p' "$fixture/build.args")" ] &&
  [ "$5" = "$(cat "$fixture/expected-buildkit")" ] && [ -S "$5" ] || exit 6
  target_record="$fixture/target-record.json" ;;
*) [ "$#" -eq 2 ] || exit 6 ;;
esac
check_inputs() {
  jq -e --arg dir "$2" --arg amd64 "$(cat "$fixture/expected-amd64")" --slurpfile record "$target_record" '
    .record == $record[0] and .image_linux_amd64_digest == $amd64 and
    .verified_chart == ($dir + "/oci/by-digest/other name.tgz") and
    .path_a.context_slot == "CONTEXT" and
    .recipes.install.steps == [{argv: ["helm", "--kube-context", "{CONTEXT}", "install", "assayd",
      .verified_chart, "-n", "{RELEASE_NS}", "-f", "{VALUES_FILE}", "--timeout", "5m"]}]' "$2/consumer.json" >/dev/null &&
  cmp "$2/oci/by-digest/other name.tgz" "$fixture/built.tgz" || return 6
  if [ "$1" = upgrade ]; then
    archive="$3/oci/by-digest/other name.tgz"
    sha=$(sha256sum < "$archive") || return 6
    jq -e --arg archive "$archive" --arg sha "sha256:${sha%% *}" \
      --arg amd64 "$(cat "$fixture/previous/oci.child-hash")" --slurpfile record "$fixture/previous-record.json" '
      .record == $record[0] and .image_linux_amd64_digest == $amd64 and
      .verified_chart == $archive and .archive_sha256 == $sha and
      .release_url == ("https://github.com/Quinyte/assayd/releases/tag/" + $record[0].tag)' "$3/consumer.json" >/dev/null &&
    cmp "$archive" "$fixture/previous/built.tgz"
  fi
}
check_inputs "$@"
mode=$(cat "$fixture/row-fault")
case "$mode" in
missing-disposal-receipt|failed-without-disposal-receipt) ;;
malformed-disposal-receipt) trap 'printf "disposed\nextra\n" >&3' EXIT ;;
*) trap 'printf "disposed\n" >&3' EXIT ;;
esac
case "$mode" in
unavailable-tool) echo 'release floor: kind unavailable' >&2; exit 9 ;;
wrong-marker)
  if [ "$1" = floor-smoke ]; then printf 'PASS a3:floor-install\n'; else printf 'PASS a3:floor-smoke\n'; fi
  exit 0 ;;
nonterminal-marker) printf 'PASS a3:%s\noutput after verdict\n' "$1"; exit 0 ;;
embedded-marker) printf 'prefix PASS a3:%s\n' "$1"; exit 0 ;;
trailing-marker) printf 'PASS a3:%s extra\n' "$1"; exit 0 ;;
duplicate-marker) printf 'PASS a3:%s\nPASS a3:%s\n' "$1" "$1"; exit 0 ;;
stderr-marker) printf 'PASS a3:%s\n' "$1" >&2; exit 0 ;;
absent-marker) printf 'no verdict\n'; exit 0 ;;
failed-without-disposal-receipt) exit 23 ;;
failed-with-marker) printf 'PASS a3:%s\n' "$1"; exit 19 ;;
large-evidence) printf '%131072s\n' 'tail of long witness' ;;
held)
  caught=''
  trap 'caught=INT' INT
  trap 'caught=TERM' TERM
  if [ "$1" = upgrade ]; then printf 'PASS a3:upgrade\n'; fi
  printf '%s\n' "$$" > "$fixture/row.pid"
  mv "$fixture/row.pid" "$fixture/row.ready"
  while [ -d "$fixture" ] && [ -z "$caught" ] && [ ! -e "$fixture/force-resume" ]; do sleep .02; done
  printf '%s\n' "$caught" > "$fixture/signal.tmp"
  mv "$fixture/signal.tmp" "$fixture/row.caught"
  while [ -d "$fixture" ] && [ ! -e "$fixture/finish-cleanup" ] && [ ! -e "$fixture/force-resume" ]; do sleep .02; done
  check_inputs "$@"
  printf 'checked original inputs during cleanup\n' > "$fixture/row.cleaned" ;;
esac
printf 'fixture row evidence\nPASS a3:%s\n' "$1"
`)
	// Neither a preinstalled row runner nor a tagged example is a substitute.
	writeReleaseFixture(t, dir, "release-floor", "#!/bin/sh\ntouch \"$(dirname \"$0\")/ambient-runner-called\"\nexit 0\n")
	if rowFault == "cleanup-failure" {
		writeReleaseFixture(t, dir, "rm", `#!/bin/sh
set -eu
fixture=$(dirname "$0")
if [ "$#" -eq 3 ] && [ -f "$3/row.stdout" ] && [ ! -e "$fixture/cleanup-failed" ]; then
  /bin/rm -- "$3/row.releasable"
  : > "$fixture/cleanup-failed"
  exit 7
fi
exec /bin/rm "$@"
`)
	}
	physical, err := filepath.EvalSymlinks(scratch)
	if err != nil {
		t.Fatal(err)
	}
	return dir, physical
}

func launcherEnv(dir, scratch string) []string {
	path := []string{dir}
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(entry) {
			path = append(path, entry)
		}
	}
	return []string{"PATH=" + strings.Join(path, string(os.PathListSeparator)), "TMPDIR=" + scratch, "DOCKER_HOST=unix:///launcher-owned.sock", "KUBECONFIG=/not-owned",
		"HELM_KUBECONTEXT=not-owned", "GH_TOKEN=not-for-row", "BUILDKIT_HOST=unix:///not-owned"}
}

func fixtureBuildKitSocket(t *testing.T, name string) string {
	t.Helper()
	// AF_UNIX paths are short; t.TempDir can exceed the limit on macOS.
	dir, err := os.MkdirTemp("/tmp", "assayd-launcher.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(physical, name)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	// No daemon or client: retain just the socket inode for the argv check.
	l.SetUnlinkOnClose(false)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return socket
}

func launcherRowEnv(t *testing.T, dir, scratch, row string) []string {
	t.Helper()
	socket := "invalid-ignored-for-other-rows"
	if row == "floor-smoke" || row == "upgrade" {
		socket = fixtureBuildKitSocket(t, "build kit.sock")
		writeReleaseFixture(t, dir, "expected-buildkit", socket)
	}
	return append(launcherEnv(dir, scratch), "ASSAYD_RELEASE_BUILDKIT_SOCKET="+socket)
}

func assertLauncherScratchEmpty(t *testing.T, scratch string) {
	t.Helper()
	if entries, err := os.ReadDir(scratch); err != nil || len(entries) != 0 {
		t.Errorf("launcher left private inputs: %v, %v", entries, err)
	}
}

func hostileLauncherState(t *testing.T, dir string, env []string) []string {
	t.Helper()
	sentinel := filepath.Join(dir, "assayd-preflight.abcdefgh")
	if err := os.Mkdir(sentinel, 0o700); err != nil {
		t.Fatal(err)
	}
	const contents = "not allocated by the verifier\n"
	writeReleaseFixture(t, sentinel, "sentinel", contents)
	t.Cleanup(func() {
		if got, err := os.ReadFile(filepath.Join(sentinel, "sentinel")); err != nil || string(got) != contents {
			t.Errorf("launcher changed unrelated directory: sentinel=%q, %v", got, err)
		}
	})
	return append(env, "scratch="+sentinel, "row_started=false", "_release_cli_scratch="+sentinel,
		"_release_cli_row_started=true", "_release_cli_pending=143", "_release_cli_worker=not-ours")
}

func TestExerciseRowRefusesBeforeLaunching(t *testing.T) {
	modern := completeInstallRecipes(t)
	stale := strings.Replace(modern, pinPull, strings.Replace(pinPull, "0.8.0-rc.1", "0.6.0", 1), 1)
	for _, tc := range []struct{ name, doc, fault, args, want, calls string }{
		{"only allowlisted rows", modern, "success", "floor-mcp " + modernTag + " input.json", "usage:", ""},
		{"no arbitrary verified directory", modern, "success", "below-floor " + modernTag + " input.json .", "usage:", ""},
		{"no arbitrary checkout or socket", modern, "success", "floor-smoke " + modernTag + " input.json . /not-owned.sock", "usage:", ""},
		{"upgrade takes no caller baseline", modern, "success", "upgrade " + modernTag + " input.json /not-owned", "usage:", ""},
		{"upgrade requires an expected record", modern, "success", "upgrade " + modernTag, "usage:", ""},
		{"no implicit expected record", modern, "success", "below-floor " + modernTag, "usage:", ""},
		{"bad tag", modern, "success", "below-floor HEAD input.json", "invalid release tag", ""},
		{"historical tag is preflight only", stale, "success", "below-floor v0.7.0 input.json", "v0.7.0 is diagnostic only", ""},
		{"bad expected record", modern, "success", "below-floor v0.8.0 input.json", "invalid release record", ""},
		{"stale tagged input", stale, "success", "below-floor " + modernTag + " input.json", "stale-install-pin", ""},
		{"late OCI failure", modern, "image-sbom", "floor-install " + modernTag + " input.json", "signature: image SPDX SBOM", ociCalls},
		{"floor smoke requires signed OCI", modern, "image-sbom", "floor-smoke " + modernTag + " input.json", "signature: image SPDX SBOM", ociCalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, scratch := launcherFixture(t, tc.doc, tc.fault, "")
			row, _, _ := strings.Cut(tc.args, " ")
			out, stderr, err := runLauncher(t, dir, `exec /bin/bash -p "$VERIFIER" exercise-row `+tc.args, hostileLauncherState(t, dir, launcherRowEnv(t, dir, scratch, row))...)
			if err == nil || !strings.Contains(stderr, tc.want) || out != "" {
				t.Errorf("wanted refusal %q on stderr and no stdout, got %v\nstdout: %q\nstderr: %q", tc.want, err, out, stderr)
			}
			if got := readReleaseFixture(t, dir, "oci.calls"); got != tc.calls {
				t.Errorf("OCI calls=%q, want %q", got, tc.calls)
			}
			for _, name := range []string{"build.args", "row.args", "ambient-runner-called"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("refused worker reached %s: %v", name, err)
				}
			}
			assertLauncherScratchEmpty(t, scratch)
		})
	}
}

func TestExerciseRowRefusesInvalidBuildKitBeforePreflight(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	socket := fixtureBuildKitSocket(t, "build kit.sock")
	socketParent := filepath.Dir(socket)
	leafAlias := filepath.Join(dir, "linked.sock")
	parentAlias := filepath.Join(dir, "linked-parent")
	for link, target := range map[string]string{leafAlias: socket, parentAlias: socketParent} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	regular := filepath.Join(dir, "not-a-socket")
	writeReleaseFixture(t, dir, filepath.Base(regular), "regular file\n")
	scratch := t.TempDir()
	for _, tool := range []string{"mktemp", "git", "curl", "jq", "go"} {
		writeReleaseFixture(t, dir, tool, "#!/bin/sh\n: > lookup.called\nexit 78\n")
	}
	for _, tc := range []struct{ name, value string }{
		{"unset", ""}, {"empty", ""}, {"relative", filepath.Base(socket)}, {"URL", "unix://" + socket},
		{"missing socket", filepath.Join(dir, "missing.sock")}, {"regular file", regular}, {"directory", dir},
		{"symlink socket", leafAlias}, {"symlink parent", filepath.Join(parentAlias, filepath.Base(socket))},
		{"dot component", socketParent + "/./" + filepath.Base(socket)}, {"extra separator", "/" + socket},
		{"URL metacharacter", fixtureBuildKitSocket(t, "build%kit.sock")},
		{"ASCII control", fixtureBuildKitSocket(t, "build\nkit.sock")},
		{"Unicode control", fixtureBuildKitSocket(t, "build\u0085kit.sock")},
	} {
		for _, row := range []string{"floor-smoke", "upgrade"} {
			t.Run(row+"/"+tc.name, func(t *testing.T) {
				env := launcherEnv(dir, scratch)
				if tc.name != "unset" {
					env = append(env, "ASSAYD_RELEASE_BUILDKIT_SOCKET="+tc.value)
				}
				out, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row `+row+` `+modernTag+` input.json`, env...)
				want := "release verify: " + row + " requires ASSAYD_RELEASE_BUILDKIT_SOCKET to be an absolute canonical local Unix socket\n"
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || out != "" || stderr != want {
					t.Errorf("wanted early socket refusal, got %v\nstdout: %q\nstderr: %q", err, out, stderr)
				}
				if _, err := os.Stat(filepath.Join(dir, "lookup.called")); !os.IsNotExist(err) {
					t.Errorf("invalid BuildKit socket reached the verifier worker or allocator: %v", err)
				}
				assertLauncherScratchEmpty(t, scratch)
			})
		}
	}
}

func TestHistoricalPreflightRefusesBeforeOCI(t *testing.T) {
	const tag = "v0.7.0"
	stale := pathA + bashFence(strings.Replace(legacyInstall, "0.7.0", "0.6.0", 1))
	dir := verifyGitFixture(t, tag, recordCommit, recordCommit, "file", stale)
	image, _ := ociFixtureFor(t, dir, "success", tag, recordCommit)
	body := "Verified on 2026-12-13 against the published artifacts.\n\n| Artifact | Digest |\n|---|---|\n" +
		"| Chart `oci://ghcr.io/quinyte/charts/assayd` 0.7.0 | `" + chartDigest + "` |\n" +
		"| Operator image `ghcr.io/quinyte/assayd-operator` (pinned by the chart) | `" + image + "` |\n"
	writePublicResponse(t, dir, "release", 200, fmt.Sprintf(`{"tag_name":%q,"draft":false,"prerelease":false,"body":%q}`, tag, body))
	scratch := t.TempDir()
	out, stderr, err := runLauncher(t, dir, `exec bash "$VERIFIER" preflight v0.7.0`, launcherRowEnv(t, dir, scratch, "")...)
	if err == nil || !strings.Contains(stderr, "stale-install-pin: found 0.6.0, expected 0.7.0") || out != "" {
		t.Errorf("wanted historical stale pin on stderr and no stdout, got %v\nstdout: %q\nstderr: %q", err, out, stderr)
	}
	if got := readReleaseFixture(t, dir, "git.calls"); got != "init fetch rev-parse ls-tree cat-file " {
		t.Errorf("historical stale pin must read only the install guide: %q", got)
	}
	if got := readReleaseFixture(t, dir, "oci.calls"); got != "" {
		t.Errorf("historical stale pin reached OCI: %q", got)
	}
	for _, path := range []string{"build.args", "row.args"} {
		if _, err := os.Stat(filepath.Join(dir, path)); !os.IsNotExist(err) {
			t.Errorf("historical stale pin reached %s: %v", path, err)
		}
	}
	assertLauncherScratchEmpty(t, scratch)
}

func TestExerciseRowOperatorScratchIsDisjoint(t *testing.T) {
	dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "real-operator")
	// Assert an explicit mode even on filesystems where umask alone happens
	// to work. On Linux a parent default ACL can override umask.
	writeReleaseFixture(t, dir, "mkdir", `#!/bin/sh
set -eu
for path; do :; done
case "${path:-}" in
  */assayd-preflight.????????/verified) printf '%s\n' "$@" > "${0%/*}/verified-mkdir.args" ;;
esac
exec /bin/mkdir "$@"
`)
	// Keep the actual launcher, supervisor and checker. Stand in for the
	// executor's runtime allocation (newRunner uses TMPDIR) and its cluster.
	writeReleaseFixture(t, dir, "row-stub", `#!/bin/sh
set -eu
trap 'printf "disposed\n" >&3' EXIT
if [ "$(find "$2" -prune -type d -perm 0700)" != "$2" ]; then
  printf 'verified directory must have mode 0700\n' >&2
  exit 1
fi
work=$(mktemp -d "$TMPDIR/a3-floor.XXXXXXXX")
(umask 077; : > "$work/kubeconfig")
status=0
operator_err=$(release-operator "$2" "$work/kubeconfig" kind-fixture assayd-system --owned-kubeconfig-dir --track-container 2>&1) || status=$?
if [ "$status" -ne 1 ] || [ "$operator_err" != 'operator identity: deployment-read' ]; then
  printf '%s\n' "$operator_err" >&2
  exit 1
fi
printf 'PASS a3:%s\n' "$1"
`)
	writeReleaseFixture(t, dir, "kubectl", `#!/bin/sh
set -eu
kubeconfig=${1#--kubeconfig=}
case "$HOME" in
  "${kubeconfig%/*}"/operator-kube.*) ;;
  *) exit 6 ;;
esac
[ -d "$HOME" ] && [ "$#" -eq 10 ] &&
[ "${6} ${7} ${8} ${9} ${10}" = 'get -o json deployments.apps assayd-agent-operator' ] || exit 6
printf 'deployment read\n' > "${0%/*}/operator.calls"
exit 1
`)
	out, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row floor-smoke `+modernTag+` input.json`, launcherRowEnv(t, dir, scratch, "floor-smoke")...)
	if err != nil || out != "PASS a3:floor-smoke\n" || stderr != launcherProvenance(t, dir) {
		t.Fatalf("checker must reach the deployment read instead of refusing row scratch: %v\nstdout: %q\nstderr: %q", err, out, stderr)
	}
	args := strings.Split(strings.TrimSuffix(readReleaseFixture(t, dir, "verified-mkdir.args"), "\n"), "\n")
	if len(args) != 4 || args[0] != "-m" || args[1] != "0700" || args[2] != "--" {
		t.Errorf("verified directory must be created with mkdir -m 0700 --: %q", args)
	}
	if got := readReleaseFixture(t, dir, "operator.calls"); got != "deployment read\n" {
		t.Errorf("expected a deployment read from the live directory, got %q", got)
	}
	assertLauncherScratchEmpty(t, scratch)
}

func TestExerciseRowRefusesUnownedVerifiedDirectory(t *testing.T) {
	dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "")
	writeReleaseFixture(t, dir, "sentinel", "outside the launcher tree\n")
	writeReleaseFixture(t, dir, "mkdir", `#!/bin/sh
set -eu
for path; do :; done
case "${path:-}" in
  */assayd-preflight.????????/verified) ln -s "${0%/*}" "$path" ;;
esac
exec /bin/mkdir "$@" 2>/dev/null
`)
	out, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row below-floor `+modernTag+` input.json`, launcherRowEnv(t, dir, scratch, "below-floor")...)
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || out != "" || stderr != "release verify: could not create private verified row directory\n" {
		t.Errorf("wanted early mkdir refusal: %v\nstdout: %q\nstderr: %q", err, out, stderr)
	}
	if got := readReleaseFixture(t, dir, "git.calls"); got != "" {
		t.Errorf("mkdir refusal reached Git: %q", got)
	}
	for _, name := range []string{"target", "consumer.json", "build.args", "row.args"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("mkdir refusal reached %s: %v", name, err)
		}
	}
	if got := readReleaseFixture(t, dir, "sentinel"); got != "outside the launcher tree\n" {
		t.Errorf("launcher changed unrelated directory: %q", got)
	}
	assertLauncherScratchEmpty(t, scratch)
}

func launcherProvenance(t *testing.T, dir string) string {
	t.Helper()
	return fmt.Sprintf("release verify: image index=%s linux/amd64=%s config=%s (manifest bytes=%d, declared config bytes=512)\n",
		readReleaseFixture(t, dir, "oci.index-hash"), readReleaseFixture(t, dir, "oci.child-hash"), imageDigest, len(readReleaseFixture(t, dir, "child.json")))
}

func TestExerciseRowRequiresExactEvidenceAndExit(t *testing.T) {
	const markerDiagnostic = "release verify: expected exactly one terminal row marker for "
	for _, tc := range []struct {
		row, fault, diagnostic string
		status                 int
	}{
		{"below-floor", "", "", 0},
		{"floor-install", "large-evidence", "", 0},
		{"floor-smoke", "", "", 0},
		{"floor-smoke", "wrong-marker", markerDiagnostic + "floor-smoke\n", 1},
		{"floor-smoke", "nonterminal-marker", markerDiagnostic + "floor-smoke\n", 1},
		{"floor-smoke", "duplicate-marker", markerDiagnostic + "floor-smoke\n", 1},
		{"floor-smoke", "failed-with-marker", "release verify: floor-smoke exited 19\n", 19},
		{"floor-smoke", "cleanup-failure", "release verify: could not remove private row inputs\n", 1},
		{"below-floor", "unavailable-tool", "release row stderr: release floor: kind unavailable\nrelease verify: below-floor exited 9\n", 9},
		{"floor-install", "build-failure", "release verify: could not build trusted row tools offline\n", 1},
		{"floor-install", "missing-executor", "release verify: missing trusted row executable: release-floor\n", 1},
		{"floor-install", "cleanup-failure", "release verify: could not remove private row inputs\n", 1},
		{"floor-install", "wrong-marker", markerDiagnostic + "floor-install\n", 1},
		{"floor-install", "embedded-marker", markerDiagnostic + "floor-install\n", 1},
		{"floor-install", "trailing-marker", markerDiagnostic + "floor-install\n", 1},
		{"floor-install", "duplicate-marker", markerDiagnostic + "floor-install\n", 1},
		{"floor-install", "stderr-marker", "release row stderr: PASS a3:floor-install\n" + markerDiagnostic + "floor-install\n", 1},
		{"below-floor", "absent-marker", markerDiagnostic + "below-floor\n", 1},
		{"below-floor", "failed-with-marker", "release verify: below-floor exited 19\n", 19},
	} {
		t.Run(tc.row+"/"+tc.fault, func(t *testing.T) {
			doc := completeInstallRecipes(t) + "\n## Unrelated example\n\n" + bashFence("echo tagged shell executed >&2")
			dir, scratch := launcherFixture(t, doc, "success", tc.fault)
			parent := scratch
			if tc.status == 0 && tc.row == "below-floor" {
				parent = filepath.Join(dir, "scratch-link")
				if err := os.Symlink(scratch, parent); err != nil {
					t.Fatal(err)
				}
			}
			root, err := filepath.Abs("../..")
			if err != nil {
				t.Fatal(err)
			}
			root, err = filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(dir, "launcher alias")
			if err := os.Symlink(root, alias); err != nil {
				t.Fatal(err)
			}
			observeForeground := (tc.row == "floor-smoke" && tc.fault == "failed-with-marker") || tc.fault == "build-failure"
			if observeForeground {
				observeLauncherForegroundGroups(t, dir)
			}
			env := launcherRowEnv(t, dir, parent, tc.row)
			env = append(env, "ENTRY="+filepath.Join(alias, "hack", "release-verify.sh"), "ASSAYD_RELEASE_CHECKOUT=/not-owned")
			out, stderr, err := runLauncher(t, dir, `exec /bin/bash -p "$ENTRY" exercise-row `+tc.row+` `+modernTag+` input.json`, hostileLauncherState(t, dir, env)...)
			wantStderr := launcherProvenance(t, dir) + tc.diagnostic
			if stderr != wantStderr {
				t.Errorf("wanted exact diagnostic stream %q, got %q", wantStderr, stderr)
			}
			if observeForeground {
				assertLauncherForegroundGroup(t, dir, "rm")
				if tc.fault == "failed-with-marker" {
					assertLauncherForegroundGroup(t, dir, "sed")
				}
			}
			if tc.status == 0 {
				expected := launcherEvidence + "PASS a3:" + tc.row + "\n"
				if tc.fault == "large-evidence" {
					expected = fmt.Sprintf("%131072s\n", "tail of long witness") + expected
				}
				if err != nil || out != expected {
					t.Fatalf("wanted exact %s evidence (%d stdout bytes), got %v (%d stdout bytes)", tc.row, len(expected), err, len(out))
				}
				build := strings.Split(readReleaseFixture(t, dir, "build.args"), "\n")
				if len(build) < 6 || build[1] != root || !strings.HasPrefix(build[5], scratch+string(os.PathSeparator)) {
					t.Errorf("build must use the physical checkout and scratch parent: %q", build)
				}
			} else if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.status || out != "" {
				t.Fatalf("wanted exit %d without row evidence, got %v\nstdout: %q\nstderr: %q", tc.status, err, out, stderr)
			}
			if strings.HasPrefix(tc.fault, "build-") || tc.fault == "missing-executor" {
				if _, err := os.Stat(filepath.Join(dir, "row.args")); !os.IsNotExist(err) {
					t.Errorf("ran an executor despite failed build: %v", err)
				}
			} else {
				args := strings.Split(strings.TrimSuffix(readReleaseFixture(t, dir, "row.args"), "\n"), "\n")
				if len(args) < 2 || args[0] != tc.row || filepath.Base(args[1]) != "verified" || filepath.Dir(filepath.Dir(args[1])) != scratch {
					t.Fatalf("wrong row or private input directory: %q", args)
				}
				if tc.row == "floor-smoke" {
					if len(args) != 4 || args[2] != root || args[3] != readReleaseFixture(t, dir, "expected-buildkit") {
						t.Errorf("wrong floor-smoke executor checkout/socket args: %q", args)
					}
				} else if len(args) != 2 {
					t.Errorf("unexpected arguments for %s: %q", tc.row, args)
				}
			}
			if strings.Contains(out+stderr, "tagged shell executed") {
				t.Error("launcher executed tagged shell")
			}
			for _, name := range []string{"ambient-runner-called", "output", "summary"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("launcher touched %s: %v", name, err)
				}
			}
			assertLauncherScratchEmpty(t, scratch)
		})
	}
}

// Observe the real launcher and tool groups, without trying to schedule
// the Darwin parent/child setpgid race itself on every test run.
func observeLauncherForegroundGroups(t *testing.T, dir string) {
	t.Helper()
	writeReleaseFixture(t, dir, "rm", `#!/bin/sh
set -eu
case "${3##*/}" in
  assayd-preflight.*) /bin/ps -o pgid= -p "$$,$PPID" > "${0%/*}/rm.groups" ;;
esac
exec /bin/rm "$@"
`)
	writeReleaseFixture(t, dir, "sed", `#!/bin/sh
set -eu
case "${2##*/}" in
  row.stderr) /bin/ps -o pgid= -p "$$,$PPID" > "${0%/*}/sed.groups" ;;
esac
exec /usr/bin/sed "$@"
`)
}

func assertLauncherForegroundGroup(t *testing.T, dir, tool string) {
	t.Helper()
	groups := strings.Fields(readReleaseFixture(t, dir, tool+".groups"))
	if len(groups) != 2 || groups[0] != groups[1] {
		t.Errorf("%s ran outside its launcher's foreground group: %q", tool, groups)
	}
}

func TestExerciseRowCancellationWaitsForOwnedCleanup(t *testing.T) {
	for _, tc := range []struct {
		row         string
		sig, second syscall.Signal
	}{
		{"floor-install", syscall.SIGINT, 0}, {"floor-install", syscall.SIGTERM, 0},
		{"floor-smoke", syscall.SIGINT, 0}, {"floor-smoke", syscall.SIGTERM, 0},
		{"upgrade", syscall.SIGINT, 0}, {"upgrade", syscall.SIGTERM, 0},
		{"floor-install", syscall.SIGINT, syscall.SIGTERM},
		{"floor-install", syscall.SIGTERM, syscall.SIGINT},
	} {
		sig := tc.sig
		name := tc.row + "/" + sig.String()
		if tc.second != 0 {
			name += " then " + tc.second.String()
		}
		t.Run(name, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "held")
			if tc.second != 0 {
				holdLauncherRemoval(t, dir)
			}
			if tc.row == "upgrade" {
				seedLauncherUpgrade(t, dir, "success", "")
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
			var stdout strings.Builder
			cmd := recordScriptCommand(dir, `exec /bin/bash -p "$VERIFIER" exercise-row `+tc.row+` `+modernTag+` input.json`,
				append(append(releaseNotesCacheEnv(t), launcherRowEnv(t, dir, scratch, tc.row)...), "VERIFIER="+verifier)...)
			cmd.Stdout, cmd.Stderr = &stdout, stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait(); close(waited) }()
			t.Cleanup(func() {
				writeReleaseFixture(t, dir, "force-resume", "")
				if tc.second != 0 {
					writeReleaseFixture(t, dir, "finish-removal", "")
				}
				select {
				case err := <-waited:
					if err != nil {
						t.Logf("launcher exit during fixture teardown: %v", err)
					}
				case <-time.After(3 * time.Second):
					_ = cmd.Process.Kill()
				}
			})
			// Offline builds precede this readiness witness. Keep their startup
			// budget separate from the promptly bounded cancellation assertions.
			startup := time.NewTimer(20 * time.Second)
			defer startup.Stop()
			poll := time.NewTicker(10 * time.Millisecond)
			defer poll.Stop()
			for {
				_, err := os.Stat(filepath.Join(dir, "row.ready"))
				if err == nil {
					break
				}
				if !os.IsNotExist(err) {
					t.Fatal(err)
				}
				select {
				case err := <-waited:
					t.Fatalf("launcher exited before row readiness: %v\n%s", err, readReleaseFixture(t, dir, "launcher.stderr"))
				case <-startup.C:
					t.Fatalf("launcher did not reach row readiness:\n%s", readReleaseFixture(t, dir, "launcher.stderr"))
				case <-poll.C:
				}
			}
			pid, err := strconv.Atoi(strings.TrimSpace(readReleaseFixture(t, dir, "row.ready")))
			if err != nil {
				t.Fatal(err)
			}
			rowGroup, supervisorGroup := 0, 0
			for _, proc := range ociProcesses(t) {
				if proc.pid == pid {
					rowGroup = proc.group
				}
				if proc.parent == cmd.Process.Pid && proc.pid == proc.group {
					supervisorGroup = proc.group
				}
			}
			if rowGroup == 0 || rowGroup != supervisorGroup {
				t.Errorf("row must run in the supervisor's separate group: row pgid=%d, supervisor pgid=%d", rowGroup, supervisorGroup)
			}
			if sig == syscall.SIGINT || tc.second != 0 {
				// Signal the test-owned foreground group, not the supervisor.
				err = syscall.Kill(-cmd.Process.Pid, sig)
			} else {
				err = cmd.Process.Signal(sig)
			}
			if err != nil {
				t.Fatal(err)
			}
			waitOCIFile(t, dir, "row.caught")
			expected := map[syscall.Signal]string{syscall.SIGINT: "INT\n", syscall.SIGTERM: "TERM\n"}
			if got := readReleaseFixture(t, dir, "row.caught"); got != expected[sig] {
				t.Errorf("wanted original signal %s, got %q", sig, got)
			}
			select {
			case err := <-waited:
				t.Fatalf("launcher exited while row cleanup was held: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			entries, err := os.ReadDir(scratch)
			if err != nil || len(entries) != 1 {
				t.Fatalf("expected still-intact verified directory while cleanup waits: %v, %v", entries, err)
			}
			run := filepath.Join(scratch, entries[0].Name())
			if _, err := os.Stat(filepath.Join(run, "verified", "consumer.json")); err != nil {
				t.Fatalf("cleanup lost verified handoff: %v", err)
			}
			wantLog := launcherProvenance(t, dir)
			if tc.row == "upgrade" {
				if _, err := os.Stat(filepath.Join(run, "baseline", "consumer.json")); err != nil {
					t.Fatalf("cleanup lost baseline handoff: %v", err)
				}
				if got := readReleaseFixture(t, run, "row.stdout"); got != "PASS a3:upgrade\n" {
					t.Fatalf("fixture did not stage the marker before cancelling: %q", got)
				}
				wantLog += launcherProvenance(t, filepath.Join(dir, "previous"))
			}
			writeReleaseFixture(t, dir, "finish-cleanup", "")
			if tc.second != 0 {
				// The supervisor saw the first signal above. Only send the
				// second once EXIT removal has unlinked the disposal receipt.
				waitOCIFile(t, dir, "receipt-unlinked")
				assertLauncherRemovalInForeground(t, dir, cmd.Process.Pid)
				if err := syscall.Kill(-cmd.Process.Pid, tc.second); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-waited:
					t.Fatalf("launcher exited during held EXIT removal: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
				writeReleaseFixture(t, dir, "finish-removal", "")
			}
			select {
			case err := <-waited:
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 128+int(sig) {
					t.Errorf("wanted signal exit, got %v\n%s", err, readReleaseFixture(t, dir, "launcher.stderr"))
				}
			case <-time.After(3 * time.Second):
				t.Fatal("launcher did not finish after releasing cleanup")
			}
			if _, err := os.Stat(filepath.Join(dir, "row.cleaned")); err != nil {
				t.Errorf("terminal row did not prove cleanup before the launcher exited: %v", err)
			}
			for _, proc := range ociProcesses(t) {
				if proc.pid == pid || proc.parent == cmd.Process.Pid {
					t.Errorf("cancelled launch did not reap row/supervisor: %+v", proc)
				}
			}
			if log := readReleaseFixture(t, dir, "launcher.stderr"); stdout.Len() != 0 || log != wantLog {
				t.Errorf("wanted no evidence and only verified OCI provenance after cancellation: stdout=%q stderr=%q", stdout.String(), log)
			}
			if tc.second != 0 {
				if got := readReleaseFixture(t, dir, "removal.calls"); got != "remove\n" {
					t.Errorf("wanted one completed removal, got %q", got)
				}
			}
			assertLauncherScratchEmpty(t, scratch)
		})
	}
}

func TestExerciseRowRejectsUnsafePathBeforeLookup(t *testing.T) {
	for _, pattern := range []string{"relative-tools:/usr/bin:/bin", "@boot@:relative-tools:/usr/bin:/bin", ":/usr/bin:/bin", "/usr/bin::/bin", "/usr/bin:/bin:", ""} {
		t.Run(pattern, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "relative-tools"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"bash", "dirname", "jq"} {
				for _, prefix := range []string{"", "relative-tools/"} {
					writeReleaseFixture(t, dir, prefix+name, "#!/bin/sh\nprintf '%s\\n' '"+name+"' >> lookup.called\nexit 78\n")
				}
			}
			boot := filepath.Join(dir, "boot")
			if err := os.Mkdir(boot, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/usr/bin/dirname", filepath.Join(boot, "dirname")); err != nil {
				t.Fatal(err)
			}
			writeReleaseFixture(t, dir, "record.json", expectedRecord(modernTag, `"42"`))
			path := strings.ReplaceAll(pattern, "@boot@", boot)
			got, stderr, err := runLauncher(t, dir, `exec "$VERIFIER" exercise-row below-floor `+modernTag+` record.json`,
				"PATH="+path, "TMPDIR="+dir)
			if err == nil || !strings.Contains(stderr, "row launcher PATH requires only nonempty absolute directories") || got != "" {
				t.Errorf("wanted early PATH refusal for %q, got %v\nstdout: %q\nstderr: %q", pattern, err, got, stderr)
			}
			if data, err := os.ReadFile(filepath.Join(dir, "lookup.called")); !os.IsNotExist(err) {
				t.Errorf("unsafe executable lookup: %q, %v", data, err)
			}
		})
	}
}

func TestExerciseRowRejectsRelativeScratchBeforeAllocation(t *testing.T) {
	dir := t.TempDir()
	writeReleaseFixture(t, dir, "mktemp", "#!/bin/sh\nprintf 'unsafe allocator invoked\\n' > mktemp.called\nexit 78\n")
	if err := os.Mkdir(filepath.Join(dir, "relative-scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, stderr, err := runLauncher(t, dir, `exec /bin/bash -p "$VERIFIER" exercise-row below-floor `+modernTag+` record.json`,
		launcherEnv(dir, "relative-scratch")...)
	if err == nil || !strings.Contains(stderr, "row launcher TMPDIR must be absolute") || got != "" {
		t.Errorf("wanted early TMPDIR refusal, got %v\nstdout: %q\nstderr: %q", err, got, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "mktemp.called")); !os.IsNotExist(err) {
		t.Errorf("allocated before validating TMPDIR: %v", err)
	}
	assertLauncherScratchEmpty(t, filepath.Join(dir, "relative-scratch"))
}

func TestExerciseRowDoesNotAdoptUnprovedAllocation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allocExit  int
		status     int
		diagnostic string
	}{
		{"failed allocator printed path", 17, 17, ""},
		{"lexical escape in returned path", 0, 1, "release verify: invalid private scratch allocation\n"},
		{"symlink in returned path", 0, 1, "release verify: invalid private scratch allocation\n"},
		{"wrong basename", 0, 1, "release verify: invalid private scratch allocation\n"},
		{"relative eight-character path", 0, 1, "release verify: invalid private scratch allocation\n"},
		{"nonexistent directory", 0, 1, "release verify: invalid private scratch allocation\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			parent := filepath.Join(dir, "scratch")
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			env := hostileLauncherState(t, dir, launcherEnv(dir, parent))
			sentinel := filepath.Join(dir, "assayd-preflight.abcdefgh")
			var candidate string
			exists := true
			switch tc.name {
			case "failed allocator printed path":
				candidate = sentinel
			case "lexical escape in returned path":
				candidate = parent + "/../" + filepath.Base(sentinel)
			case "symlink in returned path":
				candidate = filepath.Join(parent, filepath.Base(sentinel))
				if err := os.Symlink(sentinel, candidate); err != nil {
					t.Fatal(err)
				}
			case "wrong basename":
				candidate = filepath.Join(parent, "assayd-preflight.abcdefghi")
				if err := os.Mkdir(candidate, 0o700); err != nil {
					t.Fatal(err)
				}
			case "relative eight-character path":
				candidate = "abcdefgh"
				if err := os.Mkdir(filepath.Join(dir, candidate), 0o700); err != nil {
					t.Fatal(err)
				}
			case "nonexistent directory":
				candidate = filepath.Join(parent, "assayd-preflight.abcdefgh")
				exists = false
			}
			writeReleaseFixture(t, dir, "mktemp", fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$CANDIDATE\"\nexit %d\n", tc.allocExit))
			out, stderr, err := runLauncher(t, dir, `exec /bin/bash -p "$VERIFIER" exercise-row below-floor `+modernTag+` missing.json`, append(env, "CANDIDATE="+candidate)...)
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.status || out != "" || stderr != tc.diagnostic {
				t.Errorf("wanted allocator refusal %d / %q, got %v\nstdout: %q\nstderr: %q", tc.status, tc.diagnostic, err, out, stderr)
			}
			if !filepath.IsAbs(candidate) {
				candidate = filepath.Join(dir, candidate)
			}
			if _, err := os.Lstat(candidate); (exists && err != nil) || (!exists && !os.IsNotExist(err)) {
				t.Errorf("launcher changed an unproved allocation: want present=%t: %v", exists, err)
			}
		})
	}
}

func TestExerciseRowRetainsScratchWithoutSupervisorProof(t *testing.T) {
	for _, tc := range []struct {
		fault, diagnostic string
		status            int
	}{
		{"unproved-zero", "terminal supervisor did not acknowledge scratch release", 1},
		{"unproved-failure", "floor-install exited 8", 8},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", tc.fault)
			got, stderr, launchErr := runLauncher(t, dir, `exec /bin/bash -p "$VERIFIER" exercise-row floor-install `+modernTag+` input.json`,
				hostileLauncherState(t, dir, launcherEnv(dir, scratch))...)
			entries, err := os.ReadDir(scratch)
			if err != nil || len(entries) != 1 {
				t.Fatalf("lost unproved scratch: %v, %v\nstdout: %q\nstderr: %q", entries, err, got, stderr)
			}
			owned := filepath.Join(scratch, entries[0].Name())
			want := launcherProvenance(t, dir) + "release verify: " + tc.diagnostic + "\n" +
				"release verify: retaining private row inputs (check cleanup): " + owned + "\n"
			if exit, ok := launchErr.(*exec.ExitError); !ok || exit.ExitCode() != tc.status || got != "" || stderr != want {
				t.Errorf("wanted unproved cleanup to fail without evidence, got %v\nstdout: %q\nstderr: %q\nwant stderr: %q", launchErr, got, stderr, want)
			}
			for _, path := range []string{"verified/consumer.json", "row-ownership/owner-token"} {
				if _, err := os.Stat(filepath.Join(owned, path)); err != nil {
					t.Errorf("lost unproved ownership input %s: %v", path, err)
				}
			}
		})
	}
}

func TestExerciseRowRefusesUnsupportedSupervisorBeforeRow(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("fixture exercises production refusal on non-Linux platforms")
	}
	dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", "unsupported-supervisor")
	got, stderr, err := runLauncher(t, dir, `exec /bin/bash -p "$VERIFIER" exercise-row floor-install `+modernTag+` input.json`,
		launcherEnv(dir, scratch)...)
	if err == nil || !strings.Contains(stderr, "row supervision requires Linux child subreaper") || got != "" {
		t.Errorf("wanted platform refusal without evidence, got %v\nstdout: %q\nstderr: %q", err, got, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "row.args")); !os.IsNotExist(err) {
		t.Errorf("started terminal row on unsupported platform: %v", err)
	}
	assertLauncherScratchEmpty(t, scratch)
}

func TestExerciseRowBashStartupBoundary(t *testing.T) {
	path, err := filepath.Abs("../../hack/release-verify.sh")
	if err != nil {
		t.Fatal(err)
	}
	const pathRefusal = "row launcher PATH requires only nonempty absolute directories"
	const startupRefusal = "exercise-row supports only direct execution or /bin/bash -p; current Bash is not in privileged mode"
	for _, tc := range []struct {
		name                            string
		args                            []string
		want                            string
		absPath, hookRuns, hookSetsMode bool
	}{
		{"direct", []string{path}, pathRefusal, false, false, false},
		{"explicit privileged", []string{"/bin/bash", "-p", path}, pathRefusal, false, false, false},
		{"explicit privileged reaches row argument check", []string{"/bin/bash", "-p", path}, "invalid release tag", true, false, false},
		// Bash, not the script, controls what happens before unsupported startup.
		{"explicit unprivileged", []string{"/bin/bash", path}, startupRefusal, false, true, false},
		// A hook can change the current mode. The guard cannot attest to startup.
		{"unsupported startup enables privileged mode late", []string{"/bin/bash", path}, pathRefusal, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "fixture-bin"), 0o700); err != nil {
				t.Fatal(err)
			}
			hook := `printf 'startup hook ran\n' > hook.called` + "\n"
			if tc.hookSetsMode {
				hook += "set -p\n"
			}
			writeReleaseFixture(t, dir, "hook", hook)
			writeReleaseFixture(t, dir, "fixture-bin/dirname", "#!/bin/bash\nprintf 'lookup ran\\n' > lookup.called\nexec /usr/bin/dirname \"$@\"\n")
			path := "fixture-bin:/usr/bin:/bin"
			if tc.absPath {
				path = filepath.Join(dir, "fixture-bin") + ":/usr/bin:/bin"
			}
			args := append(tc.args, "exercise-row", "below-floor", "HEAD", "unused.json")
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + path, "TMPDIR=" + dir, "BASH_ENV=" + filepath.Join(dir, "hook")}
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || stdout.Len() != 0 || stderr.String() != "release verify: "+tc.want+"\n" {
				t.Errorf("want startup refusal %q, got %v\nstdout: %q\nstderr: %q", tc.want, err, stdout.String(), stderr.String())
			}
			for name, exists := range map[string]bool{"hook.called": tc.hookRuns, "lookup.called": tc.absPath} {
				_, err := os.Stat(filepath.Join(dir, name))
				if (exists && err != nil) || (!exists && !os.IsNotExist(err)) {
					t.Errorf("want %s present=%t: %v", name, exists, err)
				}
			}
		})
	}
}

func TestReleaseVerifierRejectsControlInPhysicalCheckoutBeforeLoadingHelper(t *testing.T) {
	verifier := readReleaseFixture(t, "../../hack", "release-verify.sh")
	for _, control := range []struct{ name, suffix string }{
		{"newline", "\n"}, {"tab", "\t"}, {"UTF-8 C1", "\u0085"},
	} {
		t.Run(control.name, func(t *testing.T) {
			dir := t.TempDir()
			sibling := filepath.Join(dir, "checkout")
			checkout := sibling + control.suffix
			for _, root := range []string{checkout, sibling} {
				if err := os.MkdirAll(filepath.Join(root, "hack"), 0o700); err != nil {
					t.Fatal(err)
				}
				writeReleaseFixture(t, root, "hack/release-record.sh", "printf '%s\\n' \"${BASH_SOURCE[0]}\" >> \"$TRACE\"\nrelease_tag_valid() { return 1; }\n")
			}
			writeReleaseFixture(t, checkout, "hack/release-verify.sh", verifier)
			alias := filepath.Join(dir, "entry")
			if err := os.Symlink(filepath.Join(sibling, "hack"), alias); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(checkout, "hack"), alias+"\n"); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct{ name, entry, script, stdout string }{
				{"direct", filepath.Join(checkout, "hack", "release-verify.sh"), `exec "$ENTRY" exercise-row floor-smoke HEAD unused.json`, ""},
				{"explicit Bash through dirname alias", filepath.Join(alias+"\n", "release-verify.sh"), `exec /bin/bash -p "$ENTRY" exercise-row floor-smoke HEAD unused.json`, ""},
				{"preflight CLI", filepath.Join(checkout, "hack", "release-verify.sh"), `exec /bin/bash "$ENTRY" preflight HEAD`, ""},
				{"sourceable preflight helper", filepath.Join(checkout, "hack", "release-verify.sh"),
					`status=0; source "$ENTRY" || status=$?; printf 'source returned %s\n' "$status"; exit "$status"`, "source returned 1\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					trace := filepath.Join(t.TempDir(), "helper.called")
					cmd := recordScriptCommand(dir, tc.script, append(launcherEnv(dir, dir), "ENTRY="+tc.entry, "TRACE="+trace)...)
					var stdout, stderr strings.Builder
					cmd.Stdout, cmd.Stderr = &stdout, &stderr
					err := cmd.Run()
					const want = "release verify: verifier checkout must not contain control characters\n"
					if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || stdout.String() != tc.stdout || stderr.String() != want {
						t.Errorf("wanted control-character refusal before source: %v\nstdout: %q\nstderr: %q", err, &stdout, &stderr)
					}
					if data, err := os.ReadFile(trace); !os.IsNotExist(err) {
						t.Errorf("executed a checkout helper before rejecting the root: %q, %v", data, err)
					}
				})
			}
		})
	}
}

func TestReleaseVerifierLoadsTrustedRecordHelper(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "hack"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "hack/release-verify.sh", readReleaseFixture(t, "../../hack", "release-verify.sh"))
	writeReleaseFixture(t, dir, "hack/release-record.sh", "printf 'loaded\\n' >> \"$TRACE\"\n"+readReleaseFixture(t, "../../hack", "release-record.sh"))
	const validate = `; validate_release_record "$RECORD" "$TAG" "$COMMIT" >/dev/null`
	for _, tc := range []struct {
		name, script, diagnostic, loads string
		status                          int
	}{
		{"direct with inherited root", `exec "$ENTRY" exercise-row floor-smoke HEAD unused.json`, "release verify: invalid release tag\n", "loaded\n", 1},
		{"source with inherited root", `source "$ENTRY"` + validate, "", "loaded\n", 0},
		{"source with inherited root and foreign validator", `validate_release_record() { return 79; }; source "$ENTRY"` + validate, "", "loaded\n", 0},
		{"source with genuinely loaded helper", `source hack/release-record.sh; source "$ENTRY"` + validate, "", "loaded\n", 0},
		{"source with missing loaded validator", `source hack/release-record.sh; unset -f validate_release_record; source "$ENTRY"`,
			"release verify: already-loaded release record helper is incomplete\n", "loaded\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := filepath.Join(t.TempDir(), "helper.called")
			env := append(launcherEnv(dir, dir), "ENTRY="+filepath.Join(dir, "hack", "release-verify.sh"), "TRACE="+trace,
				"_release_record_root="+dir, "RECORD="+expectedRecord(modernTag, `"42"`), "TAG="+modernTag, "COMMIT="+recordCommit)
			cmd := recordScriptCommand(dir, tc.script, env...)
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.status || stdout.Len() != 0 || stderr.String() != tc.diagnostic {
				t.Errorf("wanted exit %d, no stdout and diagnostic %q: %v\nstdout: %q\nstderr: %q", tc.status, tc.diagnostic, err, &stdout, &stderr)
			}
			if got, err := os.ReadFile(trace); err != nil || string(got) != tc.loads {
				t.Errorf("trusted helper loads: got %q (%v), want %q", got, err, tc.loads)
			}
		})
	}
}

type releaseBootstrap struct {
	dir, first, second, trace string
}

func releaseBootstrapFixture(t *testing.T, firstName string) releaseBootstrap {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := releaseBootstrap{dir, filepath.Join(dir, firstName), filepath.Join(dir, "checkout"), filepath.Join(dir, "helper.calls")}
	verifier := readReleaseFixture(t, "../../hack", "release-verify.sh")
	record := readReleaseFixture(t, "../../hack", "release-record.sh")
	for marker, root := range map[string]string{"first": f.first, "second": f.second} {
		if err := os.MkdirAll(filepath.Join(root, "hack"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeReleaseFixture(t, root, "hack/release-verify.sh", verifier)
		writeReleaseFixture(t, root, "hack/release-record.sh", record+fmt.Sprintf("\nprintf '%s\\n' >> \"$TRACE\"\n", marker))
	}
	return f
}

func (f releaseBootstrap) check(t *testing.T, script, entry, preload string, status int, wantOut, wantErr, wantTrace string) {
	t.Helper()
	// No errexit: observe the status actually returned by source, not a shell
	// exit from the first readonly-assignment diagnostic.
	cmd := exec.Command("/bin/bash", "-c", script)
	cmd.Dir = f.dir
	cmd.Env = append(launcherEnv(f.dir, f.dir), "GIT_CONFIG_GLOBAL=/dev/null", "ENTRY="+entry, "PRELOAD="+preload, "TRACE="+f.trace)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != status || stdout.String() != wantOut || stderr.String() != wantErr {
		t.Errorf("wanted exit %d, stdout=%q, stderr=%q: %v\nstdout: %q\nstderr: %q", status, wantOut, wantErr, err, &stdout, &stderr)
	}
	trace, err := os.ReadFile(f.trace)
	if wantTrace == "" {
		if !os.IsNotExist(err) {
			t.Errorf("unexpected checkout helper execution: %q, %v", trace, err)
		}
	} else if err != nil || string(trace) != wantTrace {
		t.Errorf("checkout helper execution: got %q (%v), want %q", trace, err, wantTrace)
	}
}

const sourceBootstrapRoot = `source "$ENTRY"; status=$?; printf '%s\n' "${_release_record_root-<unset>}"; exit "$status"`

func TestReleaseBootstrapRejectsScriptFileSymlinks(t *testing.T) {
	for _, tc := range []struct{ scriptFile, name, script, stdout, diagnostic string }{
		{"release-verify.sh", "direct", `exec "$ENTRY" exercise-row floor-smoke HEAD unused.json`, "", "release verify: verifier script must not be a symlink\n"},
		{"release-verify.sh", "explicit Bash", `exec /bin/bash -p "$ENTRY" exercise-row floor-smoke HEAD unused.json`, "", "release verify: verifier script must not be a symlink\n"},
		{"release-verify.sh", "source", sourceBootstrapRoot, "<unset>\n", "release verify: verifier script must not be a symlink\n"},
		{"release-record.sh", "direct Bash", `exec /bin/bash "$ENTRY"`, "", "release record: record script must not be a symlink\n"},
		{"release-record.sh", "source", sourceBootstrapRoot, "<unset>\n", "release record: record script must not be a symlink\n"},
	} {
		t.Run(tc.scriptFile+"/"+tc.name, func(t *testing.T) {
			f := releaseBootstrapFixture(t, "first")
			entry := filepath.Join(f.first, "hack", tc.scriptFile)
			if err := os.Remove(entry); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(f.second, "hack", tc.scriptFile), entry); err != nil {
				t.Fatal(err)
			}
			f.check(t, tc.script, entry, "", 1, tc.stdout, tc.diagnostic, "")
		})
	}
}

func TestReleaseVerifierDoesNotSourceLinkedRecordHelper(t *testing.T) {
	const diagnostic = "release verify: release record helper must not be a symlink\n"
	for _, tc := range []struct{ name, script, stdout, trace string }{
		{"CLI startup", `exec "$ENTRY" exercise-row floor-smoke HEAD unused.json`, "", ""},
		{"sourced startup", sourceBootstrapRoot, "<unset>\n", ""},
		{"public read worker", `source "$ENTRY" || exit $?; rm "$HELPER" && ln -s "$FOREIGN" "$HELPER" || exit $?;
_release_verify_offline() { "$@"; }; _release_read_public_record HEAD`, "", "first\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := releaseBootstrapFixture(t, "first")
			helper := filepath.Join(f.first, "hack", "release-record.sh")
			foreign := filepath.Join(f.second, "hack", "foreign-record.sh")
			writeReleaseFixture(t, f.second, "hack/foreign-record.sh", "printf 'foreign\\n' >> \"$TRACE\"\nrelease_tag_valid() { return 1; }\nread_public_release_record() { return 0; }\n")
			if tc.name != "public read worker" {
				if err := os.Remove(helper); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(foreign, helper); err != nil {
					t.Fatal(err)
				}
			}
			// Pass paths as data when simulating a later worker source.
			script := `HELPER="$PWD/first/hack/release-record.sh"; FOREIGN="$PWD/checkout/hack/foreign-record.sh"; ` + tc.script
			f.check(t, script, filepath.Join(f.first, "hack", "release-verify.sh"), "", 1, tc.stdout, diagnostic, tc.trace)
		})
	}
}

func TestReleaseRecordPreloadRejectsControlsWithoutSelectingSibling(t *testing.T) {
	const diagnostic = "release record: record checkout must not contain control characters\n"
	for _, tc := range []struct{ name, suffix, script, stdout string }{
		{"physical root newline", "\n", sourceBootstrapRoot, "<unset>\n"},
		{"physical root tab", "\t", sourceBootstrapRoot, "<unset>\n"},
		{"physical root C1", "\u0085", sourceBootstrapRoot, "<unset>\n"},
		{"direct Bash", "\n", `exec /bin/bash "$ENTRY"`, ""},
		{"preload through dirname alias", "\n", `source "$PRELOAD"; status=$?; if [ "$status" -eq 0 ]; then source "$ENTRY"; status=$?; fi;
printf '%s\n' "${_release_record_root-<unset>}"; exit "$status"`, "<unset>\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := releaseBootstrapFixture(t, "checkout"+tc.suffix)
			entry, preload := filepath.Join(f.first, "hack", "release-record.sh"), ""
			if tc.name == "preload through dirname alias" {
				alias := filepath.Join(f.dir, "entry")
				for link, root := range map[string]string{alias: f.second, alias + "\n": f.first} {
					if err := os.Symlink(filepath.Join(root, "hack"), link); err != nil {
						t.Fatal(err)
					}
				}
				entry, preload = filepath.Join(f.second, "hack", "release-verify.sh"), filepath.Join(alias+"\n", "release-record.sh")
			}
			f.check(t, tc.script, entry, preload, 1, tc.stdout, diagnostic, "")
		})
	}
}

func TestReleaseRecordPreloadKeepsPhysicalCheckout(t *testing.T) {
	for _, tc := range []struct{ name, file, verifyRoot, trace string }{
		{"verifier reuses the loaded helper", "release-verify.sh", "physical", "first\n"},
		{"record reload from the same checkout", "release-record.sh", "<unset>", "first\nfirst\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := releaseBootstrapFixture(t, "first")
			alias := filepath.Join(f.dir, "entry")
			for link, root := range map[string]string{alias: f.second, alias + "\n": f.first} {
				if err := os.Symlink(filepath.Join(root, "hack"), link); err != nil {
					t.Fatal(err)
				}
			}
			verifyRoot := tc.verifyRoot
			if verifyRoot == "physical" {
				verifyRoot = f.first
			}
			const script = `source "$PRELOAD" || exit $?; source "$ENTRY"; status=$?;
printf 'record=%s\nverifier=%s\n' "${_release_record_root-<unset>}" "${_release_verify_root-<unset>}"; exit "$status"`
			f.check(t, script, filepath.Join(f.first, "hack", tc.file), filepath.Join(alias+"\n", "release-record.sh"), 0,
				"record="+f.first+"\nverifier="+verifyRoot+"\n", "", tc.trace)
		})
	}
}

func TestReleaseBootstrapRefusesReadonlyRootFromAnotherCheckout(t *testing.T) {
	for _, tc := range []struct{ name, file, diagnostic string }{
		{"verifier", "release-verify.sh", "release verify: release record helper already bound to a different checkout\n"},
		{"record", "release-record.sh", "release record: release record helper already bound to a different checkout\n"},
		{"previous verifier", "release-verify.sh", "release verify: verifier already bound to a checkout\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := releaseBootstrapFixture(t, "first")
			if tc.name == "verifier" {
				// A rejection after source is too late, even if the real
				// second helper would also refuse the readonly mismatch.
				writeReleaseFixture(t, f.second, "hack/release-record.sh", "printf 'second\\n' >> \"$TRACE\"\n")
			}
			preload := "release-record.sh"
			verifyRoot := "<unset>"
			if tc.name == "previous verifier" {
				preload = "release-verify.sh"
				verifyRoot = f.first
			}
			const script = `source "$PRELOAD" || exit $?; source "$ENTRY"; status=$?;
printf 'record=%s\nverifier=%s\n' "${_release_record_root-<unset>}" "${_release_verify_root-<unset>}"; exit "$status"`
			f.check(t, script, filepath.Join(f.second, "hack", tc.file), filepath.Join(f.first, "hack", preload), 1,
				"record="+f.first+"\nverifier="+verifyRoot+"\n", tc.diagnostic, "first\n")
		})
	}
}

func TestReleaseRowRejectsWrongArityAndPartialRows(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "release-row")
	build := exec.Command("go", "build", "-mod=readonly", "-o", bin, "../../hack/release-row")
	build.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build release-row: %v\n%s", err, out)
	}
	for _, args := range [][]string{
		nil, {"floor-smoke"}, {"floor-smoke", "/checkout"}, {"floor-smoke", "/checkout", "/socket", "extra"},
		{"upgrade"}, {"upgrade", "/checkout"}, {"upgrade", "/baseline", "/checkout", "/socket"},
		{"below-floor", "/checkout", "/socket"}, {"floor-install", "/checkout", "/socket"}, {"unknown"},
		{"floor-auth"}, {"floor-eval"}, {"floor-backend"}, {"floor-admission"},
		{"mcp-fixture", "/checkout", "/socket"}, {"floor-mcp-direct", "/checkout", "/socket"}, {"floor-mcp", "/checkout", "/socket"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := exec.Command(bin, args...)
			cmd.Dir = t.TempDir()
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "release row: expected ") {
				t.Errorf("wanted argv refusal: %v, stdout=%q, stderr=%q", err, &stdout, &stderr)
			}
			if entries, err := os.ReadDir(cmd.Dir); err != nil || len(entries) != 0 {
				t.Errorf("refused argv reached row supervision: %v, %v", entries, err)
			}
		})
	}
}

func TestExerciseRowProcessExitIsNotDisposalProof(t *testing.T) {
	for _, tc := range []struct {
		row, fault string
		status     int
	}{
		{"below-floor", "missing-disposal-receipt", 1},
		{"below-floor", "malformed-disposal-receipt", 1},
		{"below-floor", "failed-without-disposal-receipt", 23},
		{"floor-smoke", "missing-disposal-receipt", 1},
		{"floor-smoke", "malformed-disposal-receipt", 1},
		{"upgrade", "missing-disposal-receipt", 1},
	} {
		t.Run(tc.row+"/"+tc.fault, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", tc.fault)
			if tc.row == "upgrade" {
				seedLauncherUpgrade(t, dir, "success", "")
			}
			out, stderr, err := runLauncher(t, dir, `exec /bin/bash -p "$VERIFIER" exercise-row `+tc.row+` `+modernTag+` input.json`, launcherRowEnv(t, dir, scratch, tc.row)...)

			paths, globErr := filepath.Glob(filepath.Join(scratch, "*", "verified", "consumer.json"))
			if globErr != nil || len(paths) != 1 {
				t.Fatalf("lost verified handoff: %v, %v", paths, globErr)
			}
			owned := filepath.Dir(filepath.Dir(paths[0]))
			want := launcherProvenance(t, dir)
			if tc.row == "upgrade" {
				baseline := filepath.Join(owned, "baseline", "consumer.json")
				if _, err := os.Stat(baseline); err != nil {
					t.Fatalf("lost baseline handoff without disposal proof: %v", err)
				}
				want += launcherProvenance(t, filepath.Join(dir, "previous"))
			}
			want += "release row stderr: release row: local row process tree stopped and reaped; Docker daemon-side cleanup unproven: missing or invalid disposal receipt\n" +
				fmt.Sprintf("release verify: %s exited %d\n", tc.row, tc.status) +
				"release verify: retaining private row inputs (check cleanup): " + owned + "\n"
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.status || out != "" || stderr != want {
				t.Errorf("an exact row marker and zero exit cannot replace disposal proof: %v\nstdout: %q\nstderr: %q\nwant stderr: %q", err, out, stderr, want)
			}
		})
	}
}

func TestExerciseRowGroupSignalAfterDisposalReceiptUnlink(t *testing.T) {
	for _, tc := range []struct {
		name, fault string
		signal      syscall.Signal
		removeError bool
	}{
		{"interrupt before publishing", "", syscall.SIGINT, false},
		{"terminate before publishing", "", syscall.SIGTERM, false},
		{"terminate during EXIT cleanup", "failed-with-marker", syscall.SIGTERM, false},
		{"terminate and retry partial removal", "", syscall.SIGTERM, true},
		{"terminate while EXIT removal fails", "failed-with-marker", syscall.SIGTERM, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, scratch := launcherFixture(t, completeInstallRecipes(t), "success", tc.fault)
			if tc.removeError {
				writeReleaseFixture(t, dir, "fail-first-removal", "")
			}
			holdLauncherRemoval(t, dir)
			verifier, err := filepath.Abs("../../hack/release-verify.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := recordScriptCommand(dir, `exec "$VERIFIER" exercise-row floor-install `+modernTag+` input.json`,
				append(append(releaseNotesCacheEnv(t), launcherRowEnv(t, dir, scratch, "floor-install")...), "VERIFIER="+verifier)...)
			var stdout, stderr strings.Builder
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait(); close(waited) }()
			t.Cleanup(func() {
				writeReleaseFixture(t, dir, "finish-removal", "")
				select {
				case err := <-waited:
					if err != nil {
						t.Logf("launcher exit during fixture teardown: %v", err)
					}
				case <-time.After(3 * time.Second):
					_ = cmd.Process.Kill()
				}
			})
			startup := time.NewTimer(30 * time.Second)
			defer startup.Stop()
			poll := time.NewTicker(10 * time.Millisecond)
			defer poll.Stop()
			for {
				if _, err := os.Stat(filepath.Join(dir, "receipt-unlinked")); err == nil {
					break
				} else if !os.IsNotExist(err) {
					t.Fatal(err)
				}
				select {
				case err := <-waited:
					t.Fatalf("launcher exited before removing the receipt: %v\n%s", err, stderr.String())
				case <-startup.C:
					t.Fatal("removal did not reach the partial-deletion witness")
				case <-poll.C:
				}
			}
			assertLauncherRemovalInForeground(t, dir, cmd.Process.Pid)
			if err := syscall.Kill(-cmd.Process.Pid, tc.signal); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-waited:
				t.Fatalf("launcher exited before verified removal finished: %v\n%s", err, stderr.String())
			case <-time.After(100 * time.Millisecond):
			}
			writeReleaseFixture(t, dir, "finish-removal", "")
			select {
			case err := <-waited:
				if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 128+int(tc.signal) {
					t.Errorf("wanted signal exit after removal, got %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("launcher did not finish after releasing removal")
			}
			wantLog, wantCalls := launcherProvenance(t, dir), "remove\n"
			if tc.fault != "" {
				wantLog += "release verify: floor-install exited 19\n"
			}
			if tc.removeError {
				wantLog += "release verify: could not remove private row inputs\n"
				if tc.fault == "" {
					wantCalls += "remove\n"
				}
			}
			if stdout.Len() != 0 || stderr.String() != wantLog {
				t.Errorf("wanted no stdout and exact diagnostics: stdout=%q, stderr=%q", stdout.String(), stderr.String())
			}
			if got := readReleaseFixture(t, dir, "removal.calls"); got != wantCalls {
				t.Errorf("removal attempts=%q, want %q", got, wantCalls)
			}
			if tc.removeError && tc.fault != "" {
				// An actual removal error during EXIT is diagnosed, not
				// retried indefinitely or mistaken for successful cleanup.
				paths, err := filepath.Glob(filepath.Join(scratch, "*", "verified", "consumer.json"))
				if err != nil || len(paths) != 1 {
					t.Errorf("expected remaining private inputs after EXIT removal error: %v, %v", paths, err)
				}
			} else {
				assertLauncherScratchEmpty(t, scratch)
			}
		})
	}
}

func holdLauncherRemoval(t *testing.T, dir string) {
	t.Helper()
	writeReleaseFixture(t, dir, "rm", `#!/bin/sh
set -eu
fixture=${0%/*}
case "${3##*/}" in
  assayd-preflight.*)
    printf 'remove\n' >> "$fixture/removal.calls"
    if [ ! -e "$fixture/receipt-unlinked" ]; then
      # With no protection, an actual foreground-group signal can kill
      # this command before it removes the rest of the tree.
      trap 'exit 77' INT TERM
      /bin/rm -- "$3/row.releasable"
      printf '%s\n' "$$" > "$fixture/removal.pid"
      /bin/mv "$fixture/removal.pid" "$fixture/receipt-unlinked"
      while [ ! -e "$fixture/finish-removal" ]; do sleep .02; done
      if [ -e "$fixture/fail-first-removal" ]; then exit 7; fi
    fi ;;
esac
exec /bin/rm "$@"
`)
}

func assertLauncherRemovalInForeground(t *testing.T, dir string, launcherPID int) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(readReleaseFixture(t, dir, "receipt-unlinked")))
	if err != nil {
		t.Fatal(err)
	}
	inGroup := false
	for _, proc := range ociProcesses(t) {
		if proc.pid == pid && proc.parent == launcherPID && proc.group == launcherPID {
			inGroup = true
		}
	}
	if !inGroup {
		t.Fatal("removal is not in the launcher's foreground group")
	}
}

func TestReleaseCleanupProofIsBoundToOwnedScratch(t *testing.T) {
	dir := t.TempDir()
	first, other := filepath.Join(dir, "verified"), filepath.Join(dir, "unverified")
	for _, scratch := range []string{first, other} {
		if err := os.Mkdir(scratch, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseFixture(t, first, "row.releasable", "")
	writeReleaseFixture(t, other, "owner-token", "keep custody\n")
	writeReleaseFixture(t, dir, "rm", `#!/bin/sh
set -eu
if [ -f "$3/row.releasable" ]; then
  /bin/rm -- "$3/row.releasable"
  exit 7
fi
exec /bin/rm "$@"
`)
	out, stderr, err := runLauncher(t, dir, `source "$VERIFIER"
_release_cli_row_started=true
_release_cli_released_scratch=''
_release_cli_scratch=$FIRST
if _release_cleanup_cli; then exit 8; fi
_release_cli_scratch=$OTHER
if _release_cleanup_cli; then exit 9; fi
_release_cli_scratch=$FIRST
_release_cleanup_cli
mkdir -- "$FIRST"
_release_cli_scratch=$FIRST
if _release_cleanup_cli; then exit 10; fi
`, "FIRST="+first, "OTHER="+other)
	want := "release verify: could not remove private row inputs\n" +
		"release verify: retaining private row inputs (check cleanup): " + other + "\n" +
		"release verify: retaining private row inputs (check cleanup): " + first + "\n"
	if err != nil || out != "" || stderr != want {
		t.Errorf("wanted only the original allocation to be disposed: %v\nstdout=%q\nstderr=%q", err, out, stderr)
	}
	if got := readReleaseFixture(t, other, "owner-token"); got != "keep custody\n" {
		t.Errorf("changed unproved scratch: %q", got)
	}
}
