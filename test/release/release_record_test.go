// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const (
	recordCommit = "ce4fe37a7cc2be0d4fe77332f31baa7654789971"
	otherCommit  = "3ccfd5d5db8a9f40a13a63a7e87efd498aab42c0"
	chartDigest  = "sha256:49afd329e1136dcfeb3be777724d99e5442c6d11bc58a92a97201ce641488f70"
	imageDigest  = "sha256:a4a69425cba5ee57e4f95e76ac6cb3fa33f3d0784119595bc53a224694a2c638"
	modernTag    = "v0.8.0-rc.1"
)

func releaseFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	data, err := os.ReadFile("../../hack/release-record.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "hack"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hack/release-record.sh"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	stubReleaseClock(t, dir)
	return dir
}

// Record the waits between attempts at a public read instead of serving
// them, and move a fixed clock on by each. The fixtures' own shorter sleeps
// are real.
func stubReleaseClock(t *testing.T, dir string) {
	t.Helper()
	writeReleaseFixture(t, dir, "sleep", `#!/bin/sh
[ "${1%%.*}" -ge 60 ] || exec /bin/sleep "$@"
fixture=$(dirname "$0")
printf '%s\n' "$1" >> "$fixture/sleep.calls"
[ ! -f "$fixture/hold-wait" ] || exec /bin/sleep 30
`)
	writeReleaseFixture(t, dir, "date", `#!/bin/sh
[ "$*" = +%s ] || exec /bin/date "$@"
now=1798136951
for wait in $(cat "$(dirname "$0")/sleep.calls" 2>/dev/null); do now=$((now + wait)); done
echo "$now"
`)
}

func writeReleaseFixture(t *testing.T, dir, name, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readReleaseFixture(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Expose only the discovered tools, not their directories. Put them ahead of
// the system utilities so a distro Go cannot shadow the setup-go binary.
func releaseFixtureToolPath(t *testing.T, systemPath string, tools ...string) string {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range tools {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("could not resolve fixture %s executable: %v", tool, err)
		}
		if !filepath.IsAbs(path) {
			t.Fatalf("fixture %s executable is not absolute: %q", tool, path)
		}
		if err := os.Symlink(path, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return bin + ":" + systemPath
}

func TestReleaseFixtureToolPath(t *testing.T) {
	setup, system := t.TempDir(), t.TempDir()
	writeReleaseFixture(t, setup, "go", "#!/bin/sh\necho setup-go\n")
	writeReleaseFixture(t, setup, "ambient-helper", "#!/bin/sh\nexit 0\n")
	writeReleaseFixture(t, system, "go", "#!/bin/sh\necho system-go\n")
	writeReleaseFixture(t, system, "system-helper", "#!/bin/sh\necho system-helper\n")
	t.Setenv("PATH", setup+":"+system)
	path := releaseFixtureToolPath(t, system, "go")

	cmd := exec.Command("/bin/sh", "-ec", "go; system-helper")
	cmd.Env = []string{"PATH=" + path}
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "setup-go\nsystem-helper\n" {
		t.Errorf("fixture did not prefer discovered Go and retain basic system tools: %v\n%s", err, out)
	}
	cmd = exec.Command("/bin/sh", "-c", "command -v ambient-helper")
	cmd.Env = []string{"PATH=" + path}
	if out, err := cmd.CombinedOutput(); err == nil || len(out) != 0 {
		t.Errorf("fixture exposed a tool from the discovered Go's directory: %v\n%s", err, out)
	}
}

func recordScriptCommand(dir, script string, env ...string) *exec.Cmd {
	// Actions' default shell is bash -e. Adding pipefail here would hide its
	// removal from the Helm push step, letting a failed push yield a digest.
	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + dir + ":" + os.Getenv("PATH"), "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null",
		"STUB_DIR=" + dir, "GITHUB_OUTPUT=" + filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY=" + filepath.Join(dir, "summary")}, env...)
	return cmd
}

func runRecordScript(t *testing.T, dir, script string, env ...string) (string, error) {
	t.Helper()
	out, err := recordScriptCommand(dir, script, env...).CombinedOutput()
	return string(out), err
}

func releaseStep(t *testing.T, j job, label string) (step, int) {
	t.Helper()
	for i, s := range j.Steps {
		if s.Name == label || s.ID == label || strings.HasPrefix(s.Uses, label+"@") {
			return s, i
		}
	}
	t.Fatalf("workflow has no %q step", label)
	return step{}, -1
}

func expectedRecord(tag, runID string) string {
	return fmt.Sprintf(`{"chart_digest":%q,"commit":%q,"image_digest":%q,"repository":"Quinyte/assayd","run_id":%s,"schema":1,"tag":%q}`,
		chartDigest, recordCommit, imageDigest, runID, tag)
}

func TestReleaseRecordFromPublisherOutputs(t *testing.T) {
	w := load(t)
	chart := w.Jobs["chart"]
	push, pushIndex := releaseStep(t, chart, "package and push")
	t.Run("workflow handoff", func(t *testing.T) {
		pin, pinIndex := releaseStep(t, chart, "pin the chart to the published digest")
		if w.Jobs["image"].Outputs["digest"] != "${{ steps.push.outputs.digest }}" ||
			!maps.Equal(pin.Env, map[string]string{"VERSION": "${{ needs.image.outputs.version }}", "DIGEST": "${{ needs.image.outputs.digest }}"}) || pinIndex >= pushIndex {
			t.Error("the chart must pin the image buildx actually pushed before packaging")
		}
		if push.ID == "" || chart.Outputs["digest"] != "${{ steps."+push.ID+".outputs.digest }}" {
			t.Error("chart job digest does not come from its Helm push step")
		}
		r, ok := w.Jobs["record"]
		if !ok {
			t.Fatal("successful image and chart jobs do not yet emit a release record")
		}
		if !slices.Equal(r.Needs, []string{"image", "chart"}) || r.If != "" || continues(r.ContinueOnError) ||
			!maps.Equal(r.Permissions, map[string]string{"contents": "read"}) {
			t.Fatalf("record job should need both successful publishers and be read-only: needs=%v if=%q permissions=%v", r.Needs, r.If, r.Permissions)
		}
		s, i := releaseStep(t, r, "record")
		checkout, checkoutIndex := releaseStep(t, r, "actions/checkout")
		if checkoutIndex >= i || checkout.With["persist-credentials"] != false {
			t.Fatal("record writer needs a credential-free checkout of the trigger commit first")
		}
		want := map[string]string{
			"REF": "${{ github.ref }}", "COMMIT": "${{ github.sha }}", "REPOSITORY": "${{ github.repository }}",
			"RUN_ID": "${{ github.run_id }}", "VERSION": "${{ needs.image.outputs.version }}",
			"CHART_DIGEST": "${{ needs.chart.outputs.digest }}", "IMAGE_DIGEST": "${{ needs.image.outputs.digest }}",
		}
		if !maps.Equal(s.Env, want) || r.Outputs["record"] != "${{ steps.record.outputs.record }}" || s.If != "" || continues(s.ContinueOnError) {
			t.Fatalf("record producer wiring: env=%v outputs=%v if=%q", s.Env, r.Outputs, s.If)
		}
		upload, at := releaseStep(t, r, "actions/upload-artifact")
		if at <= i || upload.If != "" || continues(upload.ContinueOnError) || !maps.Equal(upload.With, map[string]any{
			"name": "release-record-${{ github.run_id }}-${{ github.run_attempt }}", "path": "release-record.json", "if-no-files-found": "error",
		}) {
			t.Errorf("upload must follow record creation and archive the run/attempt record: %#v", upload)
		}
	})

	for _, tc := range []struct{ name, log, status, want string }{
		{"push stderr owns the digest", "note " + imageDigest + "\nPushed: ghcr.io/quinyte/charts/assayd:0.8.0-rc.1\nDigest: " + chartDigest + "\n", "0", chartDigest},
		{"unlabelled digest", "other result " + chartDigest + "\n", "0", ""},
		{"digest label is not anchored", "not Digest: " + chartDigest + "\n", "0", ""},
		{"extra digest characters", "Digest: " + chartDigest + "abc\n", "0", ""},
		{"duplicate digest line", "Digest: " + chartDigest + "\nDigest: " + imageDigest + "\n", "0", ""},
		{"valid plus malformed digest", "Digest: " + chartDigest + "\nDigest: unavailable\n", "0", ""},
		{"push fails after printing digest", "Digest: " + chartDigest + "\n", "1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			writeReleaseFixture(t, dir, "output", "")
			writeReleaseFixture(t, dir, "helm", `#!/bin/sh
case "$1" in
registry) cat >/dev/null ;;
package) test "$2" = charts/assayd || exit 6 ;;
push)
  test "$2" = ./assayd-0.8.0-rc.1.tgz && test "$3" = oci://ghcr.io/quinyte/charts || exit 6
  touch "$STUB_DIR/pushed"
  printf '%s' "$PUSH_LOG" >&2
  exit "$PUSH_STATUS" ;;
*) exit 6 ;;
esac
`)
			script := strings.NewReplacer("${{ secrets.GITHUB_TOKEN }}", "fixture-token", "${{ github.actor }}", "fixture-actor", "/tmp/", "./").Replace(push.Run)
			got, err := runRecordScript(t, dir, script, "VERSION=0.8.0-rc.1", "REGISTRY=ghcr.io", "CHART_REPO=quinyte/charts", "PUSH_LOG="+tc.log, "PUSH_STATUS="+tc.status)
			if _, statErr := os.Stat(filepath.Join(dir, "pushed")); statErr != nil {
				t.Fatalf("Helm push stub was never reached: %v\n%s", err, got)
			}
			out := readReleaseFixture(t, dir, "output")
			if tc.want == "" {
				if err == nil || out != "" {
					t.Fatalf("unusable Helm push supplied a digest: exit=%v output=%q log=%s", err, out, got)
				}
				return
			}
			if err != nil || out != "digest="+tc.want+"\n" || readReleaseFixture(t, dir, "chart.digest") != tc.want+"\n" {
				t.Fatalf("push did not pass its exact Digest line to signing and the chart output: exit=%v output=%q log=%s", err, out, got)
			}
		})
	}

	t.Run("chart pin rejects bad Buildx output", func(t *testing.T) {
		pin, _ := releaseStep(t, chart, "pin the chart to the published digest")
		for _, digest := range []string{imageDigest, "", "sha512:" + strings.Repeat("a", 64)} {
			dir := releaseFixture(t)
			writeReleaseFixture(t, dir, "yq", "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$STUB_DIR/yq.calls\"\n")
			if err := os.MkdirAll(filepath.Join(dir, "charts/assayd"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeReleaseFixture(t, dir, "charts/assayd/values.yaml", "tag:\n")
			got, err := runRecordScript(t, dir, pin.Run, "DIGEST="+digest, "VERSION=0.8.0-rc.1")
			if digest != imageDigest {
				if _, statErr := os.Stat(filepath.Join(dir, "yq.calls")); err == nil || !os.IsNotExist(statErr) || !strings.Contains(got, "image digest") {
					t.Fatalf("bad Buildx digest %q reached chart editing or lacked its diagnostic: %v\n%s", digest, err, got)
				}
			} else if err != nil || !strings.Contains(readReleaseFixture(t, dir, "yq.calls"), `.operator.image.digest = "`+digest+`"`) {
				t.Fatalf("valid Buildx digest was not used: %v\n%s", err, got)
			}
		}
	})

	t.Run("record content checks actual checkout and public tag", func(t *testing.T) {
		s, _ := releaseStep(t, w.Jobs["record"], "record")
		for _, tc := range []struct{ name, repo, ref, head, remote, wantError string }{
			{"success", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, recordCommit, ""},
			{"wrong repository", "someone/assayd", "refs/tags/" + modernTag, recordCommit, recordCommit, "repository"},
			{"wrong ref", "Quinyte/assayd", "refs/heads/" + modernTag, recordCommit, recordCommit, "ref"},
			{"wrong checkout", "Quinyte/assayd", "refs/tags/" + modernTag, otherCommit, recordCommit, "checkout"},
			{"tag moved", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, otherCommit, "public tag"},
			{"public lookup failed", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "", "could not resolve exact public tag"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := releaseFixture(t)
				scratch := t.TempDir()
				stubTagGit(t, dir, modernTag, tc.remote)
				got, err := runRecordScript(t, dir, s.Run, "REPOSITORY="+tc.repo, "REF="+tc.ref, "HEAD_COMMIT="+tc.head,
					"COMMIT="+recordCommit, "VERSION=0.8.0-rc.1", "RUN_ID=42", "CHART_DIGEST="+chartDigest, "IMAGE_DIGEST="+imageDigest, "TMPDIR="+scratch)
				if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
					t.Errorf("record step left lookup scratch: %v, %v", files, err)
				}
				if tc.wantError != "" {
					if err == nil || !strings.Contains(got, tc.wantError) {
						t.Fatalf("expected refusal naming %q: %v\n%s", tc.wantError, err, got)
					}
					for _, name := range []string{"output", "release-record.json", "summary"} {
						if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
							t.Errorf("refusal wrote %s", name)
						}
					}
					return
				}
				if err != nil {
					t.Fatalf("record step: %v\n%s", err, got)
				}
				want := expectedRecord(modernTag, `"42"`) + "\n"
				if readReleaseFixture(t, dir, "output") != "record="+want || readReleaseFixture(t, dir, "release-record.json") != want ||
					!strings.Contains(readReleaseFixture(t, dir, "summary"), want) {
					t.Error("artifact, job output, and summary must contain the same exact record")
				}
			})
		}
	})
}

func TestReleaseRecordSchema(t *testing.T) {
	dir := releaseFixture(t)
	const syntax = `source hack/release-record.sh; validate_release_record "$RECORD" "$TAG" "$COMMIT"`
	record := expectedRecord(modernTag, `"42"`)
	for _, tc := range []struct{ name, record, tag, commit string }{
		{"valid canonical record", record, modernTag, recordCommit},
		{"wrong schema", strings.Replace(record, `"schema":1`, `"schema":"1"`, 1), modernTag, recordCommit},
		{"wrong repository casing", strings.Replace(record, "Quinyte", "quinyte", 1), modernTag, recordCommit},
		{"wrong expected tag", record, "v0.8.0", recordCommit},
		{"wrong expected commit", record, modernTag, otherCommit},
		{"invalid matching tag", strings.Replace(record, modernTag, "v0.08.0", 1), "v0.08.0", recordCommit},
		{"invalid matching commit", strings.Replace(record, recordCommit, strings.ToUpper(recordCommit), 1), modernTag, strings.ToUpper(recordCommit)},
		{"unknown field", strings.Replace(record, `"schema":1`, `"schema":1,"extra":0`, 1), modernTag, recordCommit},
		{"missing field", strings.Replace(record, `"run_id":"42",`, "", 1), modernTag, recordCommit},
		{"duplicate field", strings.Replace(record, `"schema":1`, `"schema":0,"schema":1`, 1), modernTag, recordCommit},
		{"two JSON values", "{}\n" + record, modernTag, recordCommit},
		{"numeric run ID", strings.Replace(record, `"run_id":"42"`, `"run_id":42`, 1), modernTag, recordCommit},
		{"nondigit run ID", strings.Replace(record, `"run_id":"42"`, `"run_id":"4x"`, 1), modernTag, recordCommit},
		{"run ID with trailing newline", strings.Replace(record, `"run_id":"42"`, `"run_id":"42\n"`, 1), modernTag, recordCommit},
		{"null modern run ID at legacy tag", expectedRecord("v0.7.0", "null"), "v0.7.0", recordCommit},
		{"wrong chart digest type", strings.Replace(record, chartDigest, strings.Replace(chartDigest, "sha256:", "sha512:", 1), 1), modernTag, recordCommit},
		{"uppercase image digest", strings.Replace(record, imageDigest, strings.ToUpper(imageDigest), 1), modernTag, recordCommit},
		{"image digest with newline", strings.Replace(record, imageDigest, imageDigest+`\n`, 1), modernTag, recordCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := runRecordScript(t, dir, syntax, "RECORD="+tc.record, "TAG="+tc.tag, "COMMIT="+tc.commit)
			if tc.name == "valid canonical record" {
				if err != nil || got != record+"\n" {
					t.Fatalf("valid JSON rejected: %v\n%s", err, got)
				}
			} else if err == nil || !strings.Contains(got, "invalid release record") {
				t.Fatalf("invalid JSON was not diagnosed: %v\n%s", err, got)
			}
		})
	}
}

func stubPublicREST(t *testing.T, dir, tag string) {
	t.Helper()
	writeReleaseFixture(t, dir, "tag", tag)
	writeReleaseFixture(t, dir, "curl", `#!/bin/sh
fixture=$(dirname "$0")
keys=$(env | cut -d= -f1 | grep -Ev '^(PWD|SHLVL|_)$' | sort | tr '\n' ' ')
[ "$keys" = 'LC_ALL PATH ' ] && [ "$LC_ALL" = C ] || {
  echo 'unexpected inherited curl environment' >&2; exit 6;
}
base=https://api.github.com/repos/Quinyte/assayd
prefix="`+publicRESTArgs+` $base/"
args="$*"
case "$args" in
"$prefix"*) route=${args#"$prefix"} ;;
*) echo 'unexpected curl invocation' >&2; exit 6 ;;
esac
printf '%s\n' "$route" >> "$fixture/curl.calls"
tag=$(cat "$fixture/tag")
case "$route" in
"releases/tags/$tag") response=release ;;
releases/tags/*)
  previous=$(cat "$fixture/previous-tag") || exit 6
  case "$route" in
  "releases/tags/$previous") response=previous-release ;;
  *) echo 'unexpected curl route' >&2; exit 6 ;;
  esac ;;
*) echo 'unexpected curl route' >&2; exit 6 ;;
esac
[ -f "$fixture/$response.status" ] || { echo 'unexpected curl response request' >&2; exit 6; }
if [ -f "$fixture/hold-$response" ]; then
  touch "$fixture/entered-$response"
  while [ ! -f "$fixture/resume-$response" ]; do sleep 0.02; done
fi
`+publicRESTAnswer+`
`)
}

// The one REST request both public Release readers may make.
const publicRESTArgs = `-qsS --connect-timeout 10 --max-time 30 --proto =https --header Accept: application/vnd.github+json --header X-GitHub-Api-Version: 2022-11-28 --header Cache-Control: no-cache --write-out \n%{http_code} x-ratelimit-remaining=%header{x-ratelimit-remaining} x-ratelimit-reset=%header{x-ratelimit-reset} retry-after=%header{retry-after}`

// Answer the Nth request for $route with line N of the status file, then keep
// repeating its last line. STATUS@N adds the headers of a used-up quota that
// resets N seconds from now, or with an unusable reset when N is not a number.
// STATUS~N and STATUS@N~N add a Retry-After. A status below 100 is a curl exit
// code: the transfer failed after a complete answer that must not be used, a
// 404 unless the fixture has a body.
const publicRESTAnswer = `status=$(head -n "$(grep -cxF -- "$route" "$fixture/curl.calls")" "$fixture/$response.status" | tail -n 1)
after=
case "$status" in *~*) after=${status#*~}; status=${status%~*} ;; esac
quota='x-ratelimit-remaining=41 x-ratelimit-reset=1798139999'
case "$status" in
  *@*[!0-9]*) quota="x-ratelimit-remaining=0 x-ratelimit-reset=${status#*@}" ;;
  *@*) quota="x-ratelimit-remaining=0 x-ratelimit-reset=$(($("$fixture/date" +%s) + ${status#*@}))" ;;
esac
quota="$quota retry-after=$after"
status=${status%@*}
code=0
if [ "$status" -lt 100 ]; then
  code=$status; status=404
  if [ -s "$fixture/$response" ]; then status=200; fi
  echo "curl: ($code) fixture transport failure" >&2
fi
cat "$fixture/$response"
printf '\n%s %s' "$status" "$quota"
exit "$code"`

func releaseWaits(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "sleep.calls"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func writePublicResponse(t *testing.T, dir, name string, status int, body string) {
	t.Helper()
	writeReleaseFixture(t, dir, name, body)
	writeReleaseFixture(t, dir, name+".status", fmt.Sprint(status))
}

func runPublicFixture(t *testing.T, dir, tag, function string, extraEnv ...string) (string, string, error) {
	t.Helper()
	writeReleaseFixture(t, dir, ".netrc", "machine api.github.com login sentinel password sentinel\n")
	writeReleaseFixture(t, dir, ".curlrc", "user = sentinel:sentinel\n")
	env := []string{"SCRATCH=" + t.TempDir(), "TAG=" + tag, "NETRC=" + filepath.Join(dir, ".netrc"), "CURL_HOME=" + dir,
		"GH_TOKEN=sentinel", "GITHUB_TOKEN=sentinel", "HTTPS_PROXY=http://sentinel.invalid:1234", "CURL_CA_BUNDLE=sentinel"}
	cmd := recordScriptCommand(dir, `source hack/release-record.sh; `+function+` "$TAG" "$SCRATCH"`, append(env, extraEnv...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func copyReleaseNotesFixture(t *testing.T, dir string) {
	t.Helper()
	for _, file := range []string{"go.mod", "go.sum", "hack/release-notes.go"} {
		b, err := os.ReadFile(filepath.Join("../..", file))
		if err != nil {
			t.Fatal(err)
		}
		writeReleaseFixture(t, dir, file, string(b))
	}
}

func releaseNotesCacheEnv(t *testing.T) []string {
	t.Helper()
	// Use the real parser and pinned module without recompiling its
	// dependencies into a new cache for every isolated fixture HOME.
	cache, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	dirs := strings.Split(strings.TrimSuffix(string(cache), "\n"), "\n")
	return []string{"GOCACHE=" + dirs[0], "GOMODCACHE=" + dirs[1]}
}

// Both readers of public Release metadata ask again only when GitHub timed out,
// failed, or refused for its rate limit. They wait a minute, or longer when a
// used-up quota or GitHub needs it, and stop at three attempts or 65 minutes of
// waiting.
func TestPublicReleaseReadsRetryOnlyWhenGitHubGaveNoAnswer(t *testing.T) {
	const read = "release record: attempt %d of 3 to read releases/tags/" + modernTag + " %s\n"
	const other = "x-ratelimit-remaining=41 x-ratelimit-reset=1798139999 retry-after="
	cacheEnv := releaseNotesCacheEnv(t)
	for _, tc := range []struct {
		name, statuses string
		attempts       int
		waits          string
		answer         int // the HTTP status the reader refuses, 1 for the one it wants, or 0 for none
		log            string
	}{
		{"quota resets", "403@136 $", 2, "141\n", 1, fmt.Sprintf(read, 1, "got HTTP 403 x-ratelimit-remaining=0 x-ratelimit-reset=1798137087 retry-after=; retrying in 141s")},
		{"quota is about to reset", "403@3 $", 2, "60\n", 1, "retrying in 60s"},
		{"quota reset is unusable", "403@1798137000+99 $", 2, "60\n", 1, "retrying in 60s"},
		{"asked to wait", "403~600 $", 2, "600\n", 1, "x-ratelimit-remaining=41 x-ratelimit-reset=1798139999 retry-after=600; retrying in 600s"},
		{"asked to wait a second", "429~1 $", 2, "60\n", 1, "retrying in 60s"},
		{"asked to wait less than the reset", "403@1800~70 $", 2, "1805\n", 1, "retrying in 1805s"},
		{"asked to wait past the reset", "403@136~600 $", 2, "600\n", 1, "retrying in 600s"},
		{"longest wait", "429@3895 $", 2, "3900\n", 1, "retrying in 3900s"},
		{"reset is too far away", "403@3896 $", 1, "", 0, fmt.Sprintf(read, 1, "got HTTP 403 x-ratelimit-remaining=0 x-ratelimit-reset=1798140847 retry-after=; waiting 3901s more would pass the 3900s limit; giving up after waiting 0s")},
		{"quota is used up again", "403@3600 403@3600 $", 2, "3605\n", 0, "; waiting 3605s more would pass the 3900s limit; giving up after waiting 3605s\n"},
		{"too many requests then timeout", "429 28 $", 3, "60\n60\n", 1, fmt.Sprintf(read, 2, "timed out; retrying in 60s")},
		{"still refused", "403 403 403 $", 3, "60\n60\n", 0, fmt.Sprintf(read, 3, "got HTTP 403 "+other+"; giving up after waiting 120s")},
		{"still timing out", "28 28 28 $", 3, "60\n60\n", 0, fmt.Sprintf(read, 3, "timed out; giving up after waiting 120s")},
		{"still failing", "500 503 599 $", 3, "60\n60\n", 0, fmt.Sprintf(read, 3, "got HTTP 599 "+other+"; giving up after waiting 120s")},
		{"retry is not authorized", "502 401 $", 2, "60\n", 401, ""},
		{"unauthorized", "401 $", 1, "", 401, ""},
		{"redirect", "301 $", 1, "", 301, ""},
		{"connection refused", "7 $", 1, "", 0, "curl: (7) fixture transport failure\n"},
		{"the wrong answer", "? $", 1, "", -1, ""},
	} {
		for _, reader := range []struct {
			name, function, want, wrong, unread string
		}{
			{"record", "read_public_release_record", "200", "404", "could not read public release"},
			{"absence", "source hack/release-finalize.sh; require_no_published_release", "404", "200", "could not check for an exact-tag Release for"},
		} {
			t.Run(reader.name+"/"+tc.name, func(t *testing.T) {
				dir := releaseFixture(t)
				copyHostedScript(t, dir, "release-finalize.sh")
				copyReleaseNotesFixture(t, dir)
				stubTagGit(t, dir, modernTag, recordCommit)
				stubPublicREST(t, dir, modernTag)
				body := ""
				if reader.name == "record" {
					record := "```assayd-release-record-v1\n" + expectedRecord(modernTag, `"42"`) + "\n```"
					body = fmt.Sprintf(`{"tag_name":%q,"draft":false,"prerelease":true,"body":%q}`, modernTag, record)
				}
				writeReleaseFixture(t, dir, "release", body)
				statuses := strings.NewReplacer("$", reader.want, "?", reader.wrong, " ", "\n").Replace(tc.statuses)
				writeReleaseFixture(t, dir, "release.status", statuses+"\n")
				out, stderr, err := runPublicFixture(t, dir, modernTag, reader.function, cacheEnv...)
				if (err == nil) != (tc.answer == 1) || (err != nil && out != "") {
					t.Errorf("unexpected verdict: %v stdout=%q", err, out)
				}
				want := tc.log
				switch {
				case tc.answer > 1:
					want = fmt.Sprintf("HTTP %d", tc.answer)
				case tc.answer == 0:
					want += "release record: " + reader.unread + " " + modernTag + "\n"
				}
				if !strings.Contains(stderr, want) || strings.Contains(stderr, "unexpected ") {
					t.Errorf("stderr does not say %q:\n%s", want, stderr)
				}
				if got := readReleaseFixture(t, dir, "curl.calls"); got != strings.Repeat("releases/tags/"+modernTag+"\n", tc.attempts) {
					t.Errorf("want %d attempts, got %q", tc.attempts, got)
				}
				if got := releaseWaits(t, dir); got != tc.waits {
					t.Errorf("waits = %q, want %q", got, tc.waits)
				}
			})
		}
	}
}

// A job that reads public Release metadata must outlast the 65 minutes that read
// may wait, or GitHub cancels it with no reason in the log.
func TestReleaseJobsOutlastARateLimitWait(t *testing.T) {
	release, verify := load(t), loadWorkflow(t, verifierWorkflowPath)
	for _, tc := range []struct {
		name string
		job  job
		work int // the job's own minutes
	}{
		{"finalize", release.Jobs["finalize"], 10},
		{"resolve", verify.Jobs["resolve"], 15},
		{"exercise", verify.Jobs["exercise"], 100},
	} {
		if got := tc.job.TimeoutMinutes; got < 65+tc.work {
			t.Errorf("%s stops after %d minutes, want at least 65 to wait and %d to work", tc.name, got, tc.work)
		}
	}
	// GitHub's own default is 360 minutes.
	if got := release.Jobs["image"].TimeoutMinutes; got != 0 && got < 65 {
		t.Errorf("image stops after %d minutes, before its wait can end", got)
	}
}

func TestReadPublicReleaseRecord(t *testing.T) {
	const old = "v0.7.0"
	const chart = "| Chart `oci://ghcr.io/quinyte/charts/assayd` 0.7.0 | `" + chartDigest + "` |\n"
	const legacy = "# Notes\n\nVerified on 2026-12-13 with empty registry credentials, against the `v0.7.0` tag (commit `ce4fe37`) and release run 49067098004:\n\n" +
		"| Artifact | Digest |\n|---|---|\n" + chart +
		"| Operator image `ghcr.io/quinyte/assayd-operator` (pinned by the chart) | `" + imageDigest + "` |\n\n" +
		"```\nchart 0.7.0 OCI digest: " + chartDigest + "\n```"
	record := expectedRecord(modernTag, `"42"`)
	block := func(value string) string { return "```assayd-release-record-v1\n" + value + "\n```" }
	body := block(record)
	cases := []struct {
		name, tag, body, wantError string
		status                     int
		alter                      func(map[string]any)
	}{
		{"legacy official table", old, legacy, "", 200, nil},
		{"legacy ignores comments and fenced lookalikes", old, "<!--\n" + legacy + "\n-->\n\n  ~~~~text\n" + legacy + "\n  ~~~~\n\n" + legacy, "", 200, nil},
		{"fenced legacy transcript is not a table", old, "````text\n" + legacy + "\n````", "legacy digest table", 200, nil},
		{"HTML comment is not a legacy table", old, "<!--\n" + legacy + "\n-->", "legacy digest table", 200, nil},
		{"legacy table is not an HTML pre block", old, "<pre>\n" + legacy + "\n</pre>", "legacy digest table", 200, nil},
		{"legacy table without verification intro", old, strings.Replace(legacy, "Verified on ", "Example from ", 1), "legacy digest table", 200, nil},
		{"legacy duplicate chart row", old, strings.Replace(legacy, chart, chart+chart, 1), "legacy digest table", 200, nil},
		{"legacy missing image row", old, strings.Replace(legacy, "| Operator image", "| Another image", 1), "legacy digest table", 200, nil},
		{"legacy wrong chart repo", old, strings.Replace(legacy, "charts/assayd", "charts/another", 1), "legacy digest table", 200, nil},
		{"legacy wrong image repo", old, strings.Replace(legacy, "assayd-operator", "wrong-operator", 1), "legacy digest table", 200, nil},
		{"legacy malformed modern record never falls back", old, legacy + "\n" + block("invalid"), "invalid release record", 200, nil},
		{"legacy hidden marker never falls back", old, legacy + "\n<!--\n" + block(expectedRecord(old, `"42"`)) + "\n-->", "record block", 200, nil},
		{"modern lightweight tag", modernTag, block("\n  " + record), "", 200, nil},
		{"four backtick example is not a record", modernTag, "````text\n" + body + "\n````", "record block", 200, nil},
		{"HTML comment is not a record", modernTag, "<!--\n" + body + "\n-->", "record block", 200, nil},
		{"standalone record follows a longer indented example", modernTag, "  ~~~~text\n```json\nexample\n```\n   ~~~~~ \t\n\n" + body, "", 200, nil},
		{"tilde fence ignores mismatched and short closers", modernTag, "  ~~~~text\n`````\n~~~\n" + body + "\n~~~~", "record block", 200, nil},
		{"nested block quote", modernTag, "> " + strings.ReplaceAll(body, "\n", "\n> "), "record block", 200, nil},
		{"backtick inside info string is not a fence", modernTag, "````not`a-fence\n\n" + body, "", 200, nil},
		{"noncanonical record opening", modernTag, strings.Replace(body, "```assayd", "``` assayd", 1), "record block", 200, nil},
		{"noncanonical record closing", modernTag, body + "`", "record block", 200, nil},
		{"missing record", modernTag, "notes", "missing release record", 200, nil},
		{"legacy body on a modern tag", modernTag, legacy, "missing release record", 200, nil},
		{"two records", modernTag, body + "\n" + body, "record block", 200, nil},
		{"unclosed record", modernTag, strings.TrimSuffix(body, "```"), "record block", 200, nil},
		{"tag name differs", modernTag, body, "release metadata", 200, func(m map[string]any) { m["tag_name"] = old }},
		{"draft", modernTag, body, "release metadata", 200, func(m map[string]any) { m["draft"] = true }},
		{"RC marked stable", modernTag, body, "release metadata", 200, func(m map[string]any) { m["prerelease"] = false }},
		{"stable marked prerelease", old, legacy, "release metadata", 200, func(m map[string]any) { m["prerelease"] = true }},
		{"404", modernTag, "", "could not read public release", 404, nil},
		{"403", modernTag, "", "could not read public release", 403, nil},
		{"redirect with matching metadata", modernTag, body, "could not read public release", 301, nil},
		{"transport fails after valid metadata", modernTag, body, "could not read public release", 28, nil},
		{"tag moved", modernTag, block(strings.Replace(record, recordCommit, otherCommit, 1)), "invalid release record", 200, nil},
		{"invalid tag before any read", "v0.8.0/../latest", "", "invalid release tag", 200, nil},
	}

	cacheEnv := releaseNotesCacheEnv(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			stubPublicREST(t, dir, tc.tag)
			copyReleaseNotesFixture(t, dir)
			stubTagGit(t, dir, tc.tag, recordCommit)
			m := map[string]any{"tag_name": tc.tag, "draft": false, "prerelease": tc.tag == modernTag, "target_commitish": otherCommit, "body": tc.body}
			if tc.alter != nil {
				tc.alter(m)
			}
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			writePublicResponse(t, dir, "release", tc.status, string(b))
			out, stderr, err := runPublicFixture(t, dir, tc.tag, "read_public_release_record", cacheEnv...)
			wantGit := "refs/tags/" + tc.tag + "\n"
			if tc.status != 200 || tc.wantError == "release metadata" || tc.wantError == "invalid release tag" {
				wantGit = ""
			}
			if got := readReleaseFixture(t, dir, "tag.calls"); got != wantGit {
				t.Errorf("Git tag lookups = %q, want %q", got, wantGit)
			}
			if tc.wantError != "invalid release tag" {
				attempts := 1
				if tc.status == 403 || tc.status == 28 {
					attempts = 3
				}
				if got := readReleaseFixture(t, dir, "curl.calls"); got != strings.Repeat("releases/tags/"+tc.tag+"\n", attempts) {
					t.Errorf("expected only exact Release metadata from REST, %d times, got %q", attempts, got)
				}
			}
			if tc.wantError != "" {
				if err == nil || out != "" || !strings.Contains(stderr, tc.wantError) || strings.Contains(stderr, "unexpected ") {
					t.Errorf("public release did not fail for %q without stdout: %v stdout=%q stderr=%q", tc.wantError, err, out, stderr)
				}
				if tc.wantError == "invalid release tag" {
					if _, err := os.Stat(filepath.Join(dir, "curl.calls")); !os.IsNotExist(err) {
						t.Errorf("malformed tag reached public API: %v", err)
					}
				}
				return
			}
			want := record
			if tc.tag == old {
				want = expectedRecord(old, "null")
			}
			if err != nil || out != want+"\n" {
				t.Errorf("got %q (%v, %q), want %q", out, err, stderr, want)
			}
		})
	}
}

func TestRecordStepScratchAllocation(t *testing.T) {
	s, _ := releaseStep(t, load(t).Jobs["record"], "record")
	for _, tc := range []struct {
		name, signal, status string
		want                 int
	}{
		{"interrupt after create", "INT", "0", 130},
		{"terminate after create", "TERM", "0", 143},
		{"terminated allocator reports failure", "TERM", "7", 143},
		{"allocation fails", "", "7", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			scratch := t.TempDir()
			stubTagGit(t, dir, modernTag, recordCommit)
			writeReleaseFixture(t, dir, "mktemp", `#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$1" = -d ] && [ "$2" = "$TMPDIR/assayd-release-tag.XXXXXXXX" ] || exit 6
touch "$STUB_DIR/mktemp.called"
if [ -n "$ALLOC_SIGNAL" ]; then
  path="$TMPDIR/assayd-release-tag.fixture"
  mkdir "$path"
  kill -s "$ALLOC_SIGNAL" "$RECORD_STEP_PID"
  sleep 0.1
  printf '%s\n' "$path"
fi
exit "$ALLOC_STATUS"
`)
			// Signal the step's actual Bash, not the command substitution
			// or allocator, before the allocator reports its path.
			got, err := runRecordScript(t, dir, "export RECORD_STEP_PID=$$\n"+s.Run,
				"REPOSITORY=Quinyte/assayd", "REF=refs/tags/"+modernTag, "HEAD_COMMIT="+recordCommit,
				"COMMIT="+recordCommit, "VERSION=0.8.0-rc.1", "RUN_ID=42", "CHART_DIGEST="+chartDigest, "IMAGE_DIGEST="+imageDigest,
				"TMPDIR="+scratch, "ALLOC_SIGNAL="+tc.signal, "ALLOC_STATUS="+tc.status)
			if _, err := os.Stat(filepath.Join(dir, "mktemp.called")); err != nil {
				t.Fatalf("step did not reach the scratch allocator: %v\n%s", err, got)
			}
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != tc.want {
				t.Errorf("scratch allocation exit: got %v, want status %d\n%s", err, tc.want, got)
			}
			if got != "" {
				t.Errorf("interrupted or failed allocation wrote to the step log: %q", got)
			}
			if got := readReleaseFixture(t, dir, "tag.calls"); got != "" {
				t.Errorf("interrupted or failed allocation started Git: %q", got)
			}
			for _, name := range []string{"output", "release-record.json", "summary"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("interrupted or failed allocation reached %s: %v", name, err)
				}
			}
			if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
				t.Errorf("scratch allocation left a file: %v, %v", files, err)
			}
		})
	}
}

func TestRecordStepCancelsPublicTagLookup(t *testing.T) {
	s, _ := releaseStep(t, load(t).Jobs["record"], "record")
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(signal.String(), func(t *testing.T) {
			dir := releaseFixture(t)
			scratch := t.TempDir()
			stubTagGit(t, dir, modernTag, recordCommit)
			cmd := recordScriptCommand(dir, s.Run, "REPOSITORY=Quinyte/assayd", "REF=refs/tags/"+modernTag, "HEAD_COMMIT="+recordCommit,
				"COMMIT="+recordCommit, "VERSION=0.8.0-rc.1", "RUN_ID=42", "CHART_DIGEST="+chartDigest, "IMAGE_DIGEST="+imageDigest, "TMPDIR="+scratch)
			cancelHeldTagFetch(t, cmd, dir, scratch, modernTag, signal)
			for _, name := range []string{"output", "release-record.json", "summary"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("cancelled caller wrote %s: %v", name, err)
				}
			}
		})
	}
}

func TestReleaseNotesParserUsesSourcedRoot(t *testing.T) {
	record := expectedRecord(modernTag, `"42"`)
	cacheEnv := releaseNotesCacheEnv(t)
	for _, tc := range []struct {
		name    string
		missing bool
	}{{"changed directory", false}, {"sourced root unavailable", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			other := releaseFixture(t)
			stubPublicREST(t, dir, modernTag)
			stubTagGit(t, dir, modernTag, recordCommit)
			body, err := json.Marshal(map[string]any{"tag_name": modernTag, "draft": false, "prerelease": true,
				"body": "```assayd-release-record-v1\n" + record + "\n```"})
			if err != nil {
				t.Fatal(err)
			}
			writePublicResponse(t, dir, "release", 200, string(body))
			copyReleaseNotesFixture(t, dir)
			copyReleaseNotesFixture(t, other)
			writeReleaseFixture(t, other, "hack/release-notes.go", fmt.Sprintf("package main\nimport \"fmt\"\nfunc main() { fmt.Print(%q) }\n",
				"modern\n"+expectedRecord(modernTag, `"43"`)))
			env := append([]string{"OTHER=" + other, "CDPATH=" + other}, cacheEnv...)
			script := `cd "$OTHER"; `
			if tc.missing {
				// Move the actual bound root out of the way, not just its
				// parser, while retaining the fixtures on PATH elsewhere.
				moved := filepath.Join(t.TempDir(), "moved-root")
				env = append(env, "MOVED="+moved)
				script += `mv "$STUB_DIR" "$MOVED"; PATH="$MOVED:$PATH"; `
			}
			out, stderr, err := runPublicFixture(t, dir, modernTag, script+`read_public_release_record`, env...)
			if tc.missing {
				if err == nil || out != "" || !strings.Contains(stderr, "release notes parser unavailable") {
					t.Errorf("unavailable source root did not fail closed: %v stdout=%q stderr=%q", err, out, stderr)
				}
			} else if err != nil || out != record+"\n" {
				t.Errorf("parser did not use sourced root: %v stdout=%q stderr=%q", err, out, stderr)
			}
		})
	}
}
