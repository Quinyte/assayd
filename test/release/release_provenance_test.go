// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	slsaTag    = "v0.7.0"
	slsaCommit = "ce4fe37a7cc2be0d4fe77332f31baa7654789971"
	slsaDigest = "sha256:a4a69425cba5ee57e4f95e76ac6cb3fa33f3d0784119595bc53a224694a2c638"
	slsaImage  = "ghcr.io/quinyte/assayd-operator"
	slsaRepo   = "https://github.com/Quinyte/assayd"
	slsaPath   = ".github/workflows/release.yml"
)

// Captured stdout of checksum-verified Cosign 3.1.5 verifying v0.7.0
// anonymously. Fixtures exercise the verifier's contract, not cryptography.
func publicSLSAEnvelope(t *testing.T, change func(string) string) string {
	t.Helper()
	body := readReleaseFixture(t, "testdata", "v0.7.0-cosign-slsa.dsse.json")
	if change == nil {
		return body
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &envelope); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err := json.Unmarshal(envelope["payload"], &payload); err != nil {
		t.Fatal(err)
	}
	changed := change(string(payload))
	if changed == string(payload) {
		t.Fatal("fixture change missed the captured statement")
	}
	old := base64.StdEncoding.EncodeToString(payload)
	return strings.Replace(body, old, base64.StdEncoding.EncodeToString([]byte(changed)), 1)
}

func publicSLSAFixture(t *testing.T, envelope, mode, tag, commit, digest string) string {
	t.Helper()
	dir := t.TempDir()
	for file, value := range map[string]string{
		"envelope": envelope, "mode": mode, "calls": "", "tag": tag, "commit": commit, "digest": digest,
	} {
		writeReleaseFixture(t, dir, file, value)
	}
	writeReleaseFixture(t, dir, "gtimeout", `#!/bin/sh
set -eu
fixture=$(/usr/bin/dirname "$0")
mode=$(/bin/cat "$fixture/mode")
if [ "$1" = --version ]; then
  if [ "$mode" = bad-timeout ]; then echo 'another timeout'; else echo 'timeout (GNU coreutils) fixture'; fi
  if [ "$mode" = stalled-timeout ]; then
    printf 'entered\n' > "$fixture/probe"
    exec /bin/sleep 6
  fi
  exit 0
fi
[ "$1 $2 $3" = "--signal=KILL 90s $fixture/cosign" ] || exit 6
printf '%s\n' "$4" >> "$fixture/calls"
shift 2
if [ "$mode" = timeout ] && [ "$2" = verify-attestation ]; then exit 137; fi
exec "$@"
`)
	writeReleaseFixture(t, dir, "cosign", `#!/bin/sh
set -eu
fixture=$(/usr/bin/dirname "$0")
keys=$(/usr/bin/env | /usr/bin/cut -d= -f1 | /usr/bin/grep -Ev '^(PWD|SHLVL|_)$' | /usr/bin/sort | /usr/bin/tr '\n' ' ')
[ "$keys" = 'DOCKER_CONFIG HELM_REGISTRY_CONFIG HOME KUBECONFIG LC_ALL PATH TMPDIR XDG_CACHE_HOME XDG_CONFIG_HOME XDG_DATA_HOME ' ] &&
  [ "$LC_ALL" = C ] && [ -d "$HOME" ] && [ "$HOME" != "$fixture" ] &&
  [ "$HOME" = "$PWD/home" ] && [ "$TMPDIR" = "$PWD" ] &&
  [ "$PATH" = "$PWD/no-helpers" ] && [ -d "$PATH" ] && [ "$(/bin/ls -A "$PATH")" = '' ] &&
  [ "$DOCKER_CONFIG" = "$HOME/docker" ] && [ "$HELM_REGISTRY_CONFIG" = "$HOME/helm-registry.json" ] &&
  [ "$KUBECONFIG" = "$HOME/kubeconfig" ] && [ "$XDG_CONFIG_HOME" = "$HOME/config" ] &&
  [ "$XDG_CACHE_HOME" = "$HOME/cache" ] && [ "$XDG_DATA_HOME" = "$HOME/data" ] &&
  [ "$(/bin/ls -A "$HOME")" = '' ] || exit 6
printf '%s\n' "$PWD" > "$fixture/scratch"
mode=$(/bin/cat "$fixture/mode")
if [ "$*" = 'version --json' ]; then
  if [ "$mode" = wrong-version ]; then echo '{"gitVersion":"v3.1.6"}'; else echo '{"gitVersion":"v3.1.5"}'; fi
  exit 0
fi
[ "$#" = 11 ] && [ "$1 $2 $3 $4 $5" = 'verify-attestation --type slsaprovenance1 --check-claims=true --certificate-identity' ] &&
  [ "$6" = "`+slsaRepo+`/`+slsaPath+`@refs/tags/$(/bin/cat "$fixture/tag")" ] &&
  [ "$7 $8 $9" = '--certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha' ] &&
  [ "${10}" = "$(/bin/cat "$fixture/commit")" ] && [ "${11}" = "`+slsaImage+`@$(/bin/cat "$fixture/digest")" ] || exit 6
/bin/cat "$fixture/envelope"
case "$mode" in
  cosign-error) printf '\033[31mfixture-secret\n' >&2; exit 17 ;;
  cosign-signaled) printf '\033[31mfixture-secret\n' >&2; kill -KILL "$$" ;;
  hold-stdout) /bin/sleep 2 & exit 0 ;;
  huge) /bin/dd if=/dev/zero bs=1024 count=65 2>/dev/null ;;
  *) exit 0 ;;
esac
`)
	return dir
}

func assertPublicSLSARun(t *testing.T, cmd *exec.Cmd, dir, want, calls, tag, commit, digest string) {
	t.Helper()
	cmd.Env = append(append([]string{"PATH=" + dir}, cmd.Env...), "HOME="+dir, "DOCKER_CONFIG=/ambient",
		"GH_TOKEN=fixture-secret", "GITHUB_TOKEN=fixture-secret", "COSIGN_REPOSITORY=fixture-secret",
		"SIGSTORE_ROOT_FILE=/ambient", "TUF_ROOT=/ambient", "REGISTRY_AUTH_FILE=/ambient", "XDG_CACHE_HOME=/ambient",
		"HTTP_PROXY=http://ambient", "SSL_CERT_FILE=/ambient", "TMPDIR="+dir, "GIT_CONFIG_GLOBAL=/dev/null")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if want == "" {
		if expected := "PASS: public SLSA provenance (" + tag + " " + commit + " " + slsaImage + "@" + digest + ")\n"; err != nil || string(stdout) != expected || stderr.Len() != 0 {
			t.Errorf("wanted only scoped provenance evidence, got %v\nstdout: %s\nstderr: %s", err, stdout, &stderr)
		}
	} else if err == nil || len(stdout) != 0 || !strings.Contains(stderr.String(), want) ||
		strings.Contains(stderr.String(), "fixture-secret") || strings.ContainsAny(stderr.String(), "\x1b\x00") {
		t.Errorf("wanted refusal %q without evidence or raw tool output, got %v\nstdout: %s\nstderr: %s", want, err, stdout, &stderr)
	}
	if got := readReleaseFixture(t, dir, "calls"); got != calls {
		t.Errorf("tool calls: got %q, want %q", got, calls)
	}
	if strings.HasPrefix(calls, "version\n") {
		if path := readReleaseFixture(t, dir, "scratch"); path == "" {
			t.Error("Cosign did not observe private scratch")
		} else if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("scratch not removed: %s (%v)", path, err)
		}
	}
}

func TestPublicSLSA(t *testing.T) {
	replace := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	duplicate := func(first, last string) func(string) string { return replace(last, first+","+last) }
	real := publicSLSAEnvelope(t, nil)
	tests := []struct {
		name, want string
		change     func(string) string
	}{
		{"historical", "", nil},
		{"statement-type", "SLSA v1 statement", replace("Statement/v1", "Statement/v0.1")},
		{"predicate-type", "SLSA v1 statement", replace("provenance/v1", "provenance/v0.2")},
		{"subject-name", "subject", replace(slsaImage, slsaImage+"-other")},
		{"subject-digest", "subject", replace(slsaDigest[7:], strings.Repeat("b", 64))},
		{"extra-subject", "subject", func(s string) string {
			_, subjects, _ := strings.Cut(s, `"subject":[`)
			one, _, _ := strings.Cut(subjects, "]")
			return strings.Replace(s, one, one+","+one, 1)
		}},
		{"other-subject-digest-algorithm", "malformed", replace(`"sha256":`, `"sha512":"oops","sha256":`)},
		{"build-type", "build type", replace("buildtypes/workflow/v1", "buildtypes/workflow/v2")},
		{"workflow-repo", "workflow", replace(slsaRepo, slsaRepo+"-other")},
		{"workflow-path", "workflow", replace(slsaPath, ".github/workflows/check.yml")},
		{"workflow-tag", "workflow", replace("refs/tags/v0.7.0", "refs/heads/main")},
		{"dependency-uri", "git dependency", replace("git+"+slsaRepo, "git+"+slsaRepo+"-other")},
		{"dependency-ref", "git dependency", replace("git+"+slsaRepo+"@refs/tags/"+slsaTag, "git+"+slsaRepo+"@refs/heads/main")},
		{"dependency-commit", "git dependency", replace(slsaCommit, strings.Repeat("2", 40))},
		{"extra-dependency", "git dependency", func(s string) string {
			_, deps, _ := strings.Cut(s, `"resolvedDependencies":[`)
			one, _, _ := strings.Cut(deps, "]")
			return strings.Replace(s, one, one+","+one, 1)
		}},
		{"builder-id", "builder", replace(slsaRepo+"/"+slsaPath, slsaRepo+"/.github/workflows/check.yml")},
		{"duplicate-key", "malformed", duplicate(`"gitCommit":"wrong"`, `"gitCommit":"`+slsaCommit+`"`)},
		{"case-alias", "malformed", duplicate(`"GitCommit":"wrong"`, `"gitCommit":"`+slsaCommit+`"`)},
		{"bad-statement-json", "malformed", func(s string) string { return s + "{}" }},
		{"null-predicate", "build type", func(s string) string { return strings.Split(s, `"predicate":`)[0] + `"predicate":null}` }},
	}
	retry := strings.Replace(real, `"sig":"ME`, `"sig":"AE`, 1)
	if retry == real {
		t.Fatal("fixture retry must have a different signature")
	}
	wrongCommit := publicSLSAEnvelope(t, replace(slsaCommit, strings.Repeat("2", 40)))
	wrongDigest := publicSLSAEnvelope(t, replace(slsaDigest[7:], strings.Repeat("b", 64)))
	badStatement := publicSLSAEnvelope(t, duplicate(`"gitCommit":"wrong"`, `"gitCommit":"`+slsaCommit+`"`))
	badEnvelope := strings.Replace(real, `"payloadType":`, `"payloadType":"bogus","payloadType":`, 1)
	bin := buildPublicSLSA(t)
	const verifiedCalls = "version\nverify-attestation\n"
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := publicSLSAEnvelope(t, tc.change)
			dir := publicSLSAFixture(t, body, "", slsaTag, slsaCommit, slsaDigest)
			assertPublicSLSARun(t, exec.Command(bin, slsaTag, slsaCommit, slsaDigest), dir, tc.want, verifiedCalls, slsaTag, slsaCommit, slsaDigest)
		})
	}
	for _, tc := range []struct{ name, body, mode, want, calls string }{
		{"cosign-failed-after-writing", real, "cosign-error", "verify with Cosign: failed (exit 17)", verifiedCalls},
		{"deadline-exit", real, "timeout", "verify with Cosign: failed (exit 137)", verifiedCalls},
		{"cosign-signaled", real, "cosign-signaled", "verify with Cosign: terminated by signal killed\n", verifiedCalls},
		{"stdout-held-after-exit", real, "hold-stdout", "verify with Cosign: could not run tool or read its output", verifiedCalls},
		{"bad-deadline-tool", real, "bad-timeout", "GNU coreutils timeout", ""},
		{"wrong-tool-version", real, "wrong-version", "expected Cosign v3.1.5", "version\n"},
		{"no-output", "", "", "expected at least one verified DSSE envelope", verifiedCalls},
		{"whitespace-output", " \r\n\t", "", "expected at least one verified DSSE envelope", verifiedCalls},
		{"two-valid-envelopes", real + retry, "", "", verifiedCalls},
		{"trailing-output", real + "ignored", "", "malformed verified DSSE envelope 2", verifiedCalls},
		{"truncated-later-envelope", real + `{"payload":`, "", "malformed verified DSSE envelope 2", verifiedCalls},
		{"null-later-envelope", real + "null", "", "verified DSSE envelope 2: invalid DSSE payload or signature", verifiedCalls},
		{"wrong-first-envelope-commit", wrongCommit + real, "", "verified DSSE envelope 1: provenance git dependency", verifiedCalls},
		{"wrong-later-envelope-commit", real + wrongCommit, "", "verified DSSE envelope 2: provenance git dependency", verifiedCalls},
		{"wrong-later-envelope-digest", real + wrongDigest, "", "verified DSSE envelope 2: provenance subject", verifiedCalls},
		{"malformed-later-statement", real + badStatement, "", "verified DSSE envelope 2: malformed GitHub provenance statement", verifiedCalls},
		{"duplicate-envelope-key", badEnvelope + real, "", "malformed verified DSSE envelope 1", verifiedCalls},
		{"duplicate-later-envelope-key", real + badEnvelope, "", "malformed verified DSSE envelope 2", verifiedCalls},
		{"noncanonical-later-envelope-key", real + strings.Replace(real, `"payloadType":`, `"PayloadType":"bogus","payloadType":`, 1), "", "malformed verified DSSE envelope 2", verifiedCalls},
		{"wrong-payload-type", strings.Replace(real, "application/vnd.in-toto+json", "application/json", 1), "", "invalid DSSE payload or signature", verifiedCalls},
		{"bad-base64", strings.Replace(real, `"payload":"ey`, `"payload":"!y`, 1), "", "malformed verified DSSE envelope 1", verifiedCalls},
		{"empty-payload", `{"payloadType":"application/vnd.in-toto+json","payload":"","signatures":[{"sig":"eA=="}]}`, "", "invalid DSSE payload or signature", verifiedCalls},
		{"missing-signature", strings.Split(real, `,"signatures":`)[0] + `,"signatures":[]}`, "", "invalid DSSE payload or signature", verifiedCalls},
		{"empty-signature", strings.Split(real, `,"signatures":`)[0] + `,"signatures":[{"sig":""}]}`, "", "invalid DSSE payload or signature", verifiedCalls},
		{"oversized", real, "huge", "verify with Cosign: output exceeds 65536 bytes", verifiedCalls},
		{"oversized-verified-stream", strings.Repeat(real, 65536/len(real)+1), "", "verify with Cosign: output exceeds 65536 bytes", verifiedCalls},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := publicSLSAFixture(t, tc.body, tc.mode, slsaTag, slsaCommit, slsaDigest)
			assertPublicSLSARun(t, exec.Command(bin, slsaTag, slsaCommit, slsaDigest), dir, tc.want, tc.calls, slsaTag, slsaCommit, slsaDigest)
		})
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"missing-argument", []string{slsaTag, slsaCommit}},
		{"extra-argument", []string{slsaTag, slsaCommit, slsaDigest, "extra"}},
		{"invalid-tag", []string{"v0.07.0", slsaCommit, slsaDigest}},
		{"invalid-commit", []string{slsaTag, "HEAD", slsaDigest}},
		{"invalid-digest", []string{slsaTag, slsaCommit, "sha256:" + strings.Repeat("A", 64)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := publicSLSAFixture(t, real, "", slsaTag, slsaCommit, slsaDigest)
			assertPublicSLSARun(t, exec.Command(bin, tc.args...), dir, "expected TAG COMMIT IMAGE_DIGEST", "", "", "", "")
		})
	}
}

func TestPublicSLSATimeoutVersionProbe(t *testing.T) {
	bin := buildPublicSLSA(t)
	dir := publicSLSAFixture(t, publicSLSAEnvelope(t, nil), "stalled-timeout", slsaTag, slsaCommit, slsaDigest)
	start := time.Now()
	assertPublicSLSARun(t, exec.Command(bin, slsaTag, slsaCommit, slsaDigest), dir,
		"GNU coreutils timeout version probe exceeded its 2s deadline", "", "", "", "")
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Errorf("the version probe was not interrupted before the fixture completed (elapsed %s)", elapsed)
	}
	if got := readReleaseFixture(t, dir, "probe"); got != "entered\n" {
		t.Errorf("the stalling version probe did not start: %q", got)
	}
}

func TestPublicSLSAProducer(t *testing.T) {
	body, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatal(err)
	}
	// The usual workflow decoder does not keep workflow or job env; both
	// can change what the producer's subject-name expression resolves to.
	var w struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Env   map[string]string `yaml:"env"`
			Steps []step            `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(body, &w); err != nil {
		t.Fatal(err)
	}
	j := w.Jobs["image"]
	imageJob := job{Steps: j.Steps}
	provenance, provenanceIndex := releaseStep(t, imageJob, "SLSA provenance")
	builder, builderIndex := releaseStep(t, imageJob, "push")
	if provenance.Uses != "actions/attest-build-provenance@4d101475d8b20a2381f78447822ac1eab6504dd8" {
		t.Errorf("provenance producer pin changed: %q", provenance.Uses)
	}
	if provenance.If != "github.event.repository.visibility == 'public'" || continues(provenance.ContinueOnError) {
		t.Error("provenance must run for public repositories only and must not ignore a failure")
	}
	const subject = "${{ env.REGISTRY }}/${{ env.IMAGE_NAME }}"
	if !maps.Equal(provenance.With, map[string]any{
		"subject-name": subject, "subject-digest": "${{ steps.push.outputs.digest }}", "push-to-registry": true,
	}) {
		t.Errorf("expected registry-pushed provenance for the exact image and Buildx digest, got with=%v", provenance.With)
	}
	tags, _ := builder.With["tags"].(string)
	if builderIndex >= provenanceIndex || builder.ID != "push" || !strings.HasPrefix(builder.Uses, "docker/build-push-action@") ||
		builder.With["push"] != true || strings.TrimSpace(tags) != subject+":${{ steps.version.outputs.version }}" {
		t.Error("the subject digest must come from the preceding Buildx push of the canonical release image")
	}
	if builder.If != "" || continues(builder.ContinueOnError) || builder.With["context"] != "." {
		t.Error("Buildx must run unconditionally from the release checkout and must not ignore a failure")
	}
	registry, name, _ := strings.Cut(slsaImage, "/")
	for key, want := range map[string]string{"REGISTRY": registry, "IMAGE_NAME": name} {
		if w.Env[key] != want {
			t.Errorf("workflow %s = %q, want %q", key, w.Env[key], want)
		}
		for origin, env := range map[string]map[string]string{"image job": j.Env, "Buildx": builder.Env, "provenance": provenance.Env} {
			if got, ok := env[key]; ok && got != want {
				t.Errorf("%s overrides %s with %q, want %q", origin, key, got, want)
			}
		}
	}
}

func buildPublicSLSA(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "release-provenance")
	cmd := exec.Command("go", "-C", "../..", "build", "-p=2", "-mod=readonly", "-buildvcs=false", "-o", bin, "./hack/release-provenance")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GOPROXY=off", "GOSUMDB=off", "GOTOOLCHAIN=local", "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build provenance verifier: %v\n%s", err, out)
	}
	return bin
}

func TestPublicSLSAEntrypoints(t *testing.T) {
	script, err := filepath.Abs("../../hack/release-provenance.sh")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("relative-path", func(t *testing.T) {
		dir := t.TempDir()
		writeReleaseFixture(t, dir, "dirname", "#!/bin/sh\nprintf x > unexpected-tool\nexit 7\n")
		cmd := exec.Command(script, slsaTag, slsaCommit, slsaDigest)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=.:/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null"}
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "nonempty absolute directories") {
			t.Errorf("wanted PATH refusal before lookup, got %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "unexpected-tool")); !os.IsNotExist(err) {
			t.Errorf("looked up a tool on the relative PATH: %v", err)
		}
	})
	launcherPath := "/usr/bin:/bin"
	for _, tool := range []string{"go", "jq"} {
		path, err := exec.LookPath(tool)
		if err != nil || !filepath.IsAbs(path) {
			t.Fatalf("could not resolve fixture %s executable: %v", tool, err)
		}
		launcherPath += ":" + filepath.Dir(path)
	}
	const tag = "v0.8.0-rc.1"
	commit, digest := strings.Repeat("c", 40), "sha256:"+strings.Repeat("d", 64)
	body := publicSLSAEnvelope(t, strings.NewReplacer(slsaTag, tag, slsaCommit, commit, slsaDigest[7:], digest[7:]).Replace)
	for _, tc := range []struct {
		name, path string
		args       []string
	}{
		{"executable", script, []string{tag, commit, digest}},
		{"sourceable", "/bin/bash", []string{"-ec", `source "$1"; shift; verify_public_provenance "$@"`, "provenance-fixture", script, tag, commit, digest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := publicSLSAFixture(t, body, "", tag, commit, digest)
			cmd := exec.Command(tc.path, tc.args...)
			cmd.Dir = dir
			cmd.Env = append(releaseNotesCacheEnv(t), "PATH="+dir+":"+launcherPath)
			assertPublicSLSARun(t, cmd, dir, "", "version\nverify-attestation\n", tag, commit, digest)
		})
	}
}

func TestPublicSLSABootstrap(t *testing.T) {
	const filename = "release-provenance.sh"
	script := readReleaseFixture(t, "../../hack", filename)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "checkout")
	other := filepath.Join(dir, "other-checkout")
	for _, checkout := range []string{root, other, root + "\n", root + "\t", root + "\u0085"} {
		if err := os.MkdirAll(filepath.Join(checkout, "hack"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeReleaseFixture(t, checkout, "hack/"+filename, script)
		writeReleaseFixture(t, checkout, "hack/release-verify.sh", `printf 'helper %s\n' "${BASH_SOURCE[0]}" >> "$TRACE"
_release_verify_offline() { "$@"; }
`)
	}
	// A control can also be in the physical script path below a clean root.
	if err := os.Mkdir(filepath.Join(root, "hack\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, root, "hack\n/"+filename, script)
	writeReleaseFixture(t, root, "hack/"+filename+"\t", script)

	link := func(target, name string) string {
		t.Helper()
		alias := filepath.Join(dir, name)
		if err := os.Symlink(target, alias); err != nil {
			t.Fatal(err)
		}
		return alias
	}
	safe := link(filepath.Join(root, "hack"), "entry")
	// The two lexical spellings resolve to different physical checkouts. If
	// dirname's trailing newline is stripped, the bad alias selects the safe
	// sibling and the good alias selects the bad sibling.
	bad := link(filepath.Join(root+"\n", "hack"), "entry\n")
	link(filepath.Join(root+"\n", "hack"), "other")
	good := link(filepath.Join(root, "hack"), "other\n")
	fileLink := link(filepath.Join(root+"\n", "hack", filename), "checkout/hack/provenance-link.sh")

	writeReleaseFixture(t, dir, "go", `#!/bin/sh
printf 'build %s\n' "$2" >> "$TRACE"
cosign
`)
	writeReleaseFixture(t, dir, "cosign", "#!/bin/sh\nprintf 'cosign\\n' >> \"$TRACE\"\n")
	const badPhysical = "release provenance: physical verifier path must not contain control characters\n"
	const sourced = `entry=$1; shift
status=0; source "$entry" || status=$?
printf 'source returned %s\n' "$status"
if [ "$status" -eq 0 ]; then verify_public_provenance "$@" || status=$?; fi
exit "$status"`
	for _, tc := range []struct{ name, entry, diagnostic string }{
		{"clean-directory-alias", filepath.Join(safe, filename), ""},
		{"safe-lexical-newline-alias", filepath.Join(good, filename), ""},
		{"dirname-sibling", filepath.Join(bad, filename), badPhysical},
		{"physical-root-newline", filepath.Join(root+"\n", "hack", filename), badPhysical},
		{"physical-root-tab", filepath.Join(root+"\t", "hack", filename), badPhysical},
		{"physical-root-c1", filepath.Join(root+"\u0085", "hack", filename), badPhysical},
		{"physical-script-directory", filepath.Join(root, "hack\n", filename), badPhysical},
		{"physical-filename", filepath.Join(root, "hack", filename+"\t"), badPhysical},
		{"file-symlink", fileLink, "release provenance: verifier script must not be a symlink\n"},
	} {
		for _, mode := range []string{"direct", "explicit-bash", "source"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				trace := filepath.Join(t.TempDir(), "trace")
				args := []string{slsaTag, slsaCommit, slsaDigest}
				var cmd *exec.Cmd
				switch mode {
				case "direct":
					cmd = exec.Command(tc.entry, args...)
				case "explicit-bash":
					cmd = exec.Command("/bin/bash", append([]string{"-p", tc.entry}, args...)...)
				case "source":
					cmd = exec.Command("/bin/bash", append([]string{"-c", sourced, "provenance-fixture", tc.entry}, args...)...)
				}
				cmd.Dir = dir
				cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TRACE=" + trace, "GIT_CONFIG_GLOBAL=/dev/null"}
				var stderr strings.Builder
				cmd.Stderr = &stderr
				stdout, err := cmd.Output()
				wantStatus, wantStdout := 0, ""
				if tc.diagnostic != "" {
					wantStatus = 1
				}
				if mode == "source" {
					if wantStatus == 0 {
						wantStdout = "source returned 0\n"
					} else {
						wantStdout = "source returned 1\n"
					}
				}
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != wantStatus || string(stdout) != wantStdout || stderr.String() != tc.diagnostic {
					t.Errorf("wanted status %d, stdout %q, stderr %q; got %v, stdout %q, stderr %q", wantStatus, wantStdout, tc.diagnostic, err, stdout, &stderr)
				}
				got, err := os.ReadFile(trace)
				if wantStatus != 0 {
					if !os.IsNotExist(err) {
						t.Errorf("helper, build or Cosign executed through unsupported entry: %q (%v)", got, err)
					}
				} else if want := "helper " + filepath.Join(root, "hack/release-verify.sh") + "\nbuild " + root + "\ncosign\n"; err != nil || string(got) != want {
					t.Errorf("alias did not bind the expected physical checkout: got %q (%v), want %q", got, err, want)
				}
			})
		}
	}

	// Observe actual source statuses without errexit. A readonly assignment
	// error alone is not a refusal: a later successful command can mask it.
	t.Run("unassigned-readonly-root", func(t *testing.T) {
		const unassigned = `readonly _release_provenance_root
source "$1"; status=$?
printf 'source returned %s: %s\n' "$status" "${_release_provenance_root-<unset>}"
if builtin declare -F verify_public_provenance >/dev/null; then printf 'verifier function defined\n'; fi
exit "$status"`
		trace := filepath.Join(t.TempDir(), "trace")
		cmd := exec.Command("/bin/bash", "-c", unassigned, "provenance-fixture", filepath.Join(root, "hack", filename))
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TRACE=" + trace, "GIT_CONFIG_GLOBAL=/dev/null"}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		stdout, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || string(stdout) != "source returned 1: <unset>\n" ||
			stderr.String() != "release provenance: could not bind verifier checkout\n" {
			t.Errorf("wanted a failed source with no bound root or verifier function, got %v, stdout %q, stderr %q", err, stdout, &stderr)
		}
		if got, err := os.ReadFile(trace); !os.IsNotExist(err) {
			t.Errorf("helper, build or Cosign executed after failed binding: %q (%v)", got, err)
		}
	})

	const rebind = `first=$1; second=$2; shift 2
source "$first"; status=$?
printf 'first returned %s: %s\n' "$status" "${_release_provenance_root-<unset>}"
[ "$status" -eq 0 ] || exit "$status"
verify_public_provenance "$@" || exit $?
source "$second"; status=$?
printf 'second returned %s: %s\n' "$status" "${_release_provenance_root-<unset>}"
if [ "$status" -eq 0 ]; then verify_public_provenance "$@" || exit $?; fi
exit "$status"`
	upper := filepath.Join(dir, "CHECKOUT")
	for _, tc := range []struct {
		name, second, diagnostic string
		status, runs             int
	}{
		{"same-bound-root", filepath.Join(safe, filename), "", 0, 2},
		{"same-bound-root-alternate-case", filepath.Join(upper, "hack", filename), "", 0, 2},
		{"different-bound-root", filepath.Join(other, "hack", filename), "release provenance: verifier already bound to a different checkout\n", 1, 1},
		{"same-root-with-physical-control", filepath.Join(root, "hack\n", filename), badPhysical, 1, 1},
		{"same-root-with-file-symlink", fileLink, "release provenance: verifier script must not be a symlink\n", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "same-bound-root-alternate-case" {
				lowerInfo, err := os.Stat(root)
				if err != nil {
					t.Fatal(err)
				}
				upperInfo, err := os.Stat(upper)
				if os.IsNotExist(err) {
					t.Skip("fixture volume is case-sensitive")
				}
				if err != nil || !os.SameFile(lowerInfo, upperInfo) {
					t.Fatalf("fixture did not resolve to the same directory: %v", err)
				}
			}
			trace := filepath.Join(t.TempDir(), "trace")
			cmd := exec.Command("/bin/bash", "-c", rebind, "provenance-fixture", filepath.Join(root, "hack", filename), tc.second, slsaTag, slsaCommit, slsaDigest)
			cmd.Dir = dir
			// A mutable inherited setting must not count as an actual binding.
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "TRACE=" + trace, "GIT_CONFIG_GLOBAL=/dev/null", "_release_provenance_root=" + other}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			wantStdout := fmt.Sprintf("first returned 0: %s\nsecond returned %d: %s\n", root, tc.status, root)
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.status || string(stdout) != wantStdout || stderr.String() != tc.diagnostic {
				t.Errorf("wanted status %d, stdout %q, stderr %q; got %v, stdout %q, stderr %q", tc.status, wantStdout, tc.diagnostic, err, stdout, &stderr)
			}
			wantTrace := strings.Repeat("helper "+filepath.Join(root, "hack/release-verify.sh")+"\nbuild "+root+"\ncosign\n", tc.runs)
			if got, err := os.ReadFile(trace); err != nil || string(got) != wantTrace {
				t.Errorf("unexpected helper/build/Cosign trace: got %q (%v), want %q", got, err, wantTrace)
			}
		})
	}
}
