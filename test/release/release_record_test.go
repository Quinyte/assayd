// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
	return dir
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
				stubPublicREST(t, dir, modernTag)
				switch {
				case tc.wantError == "":
					writePublicResponse(t, dir, "ref", 200, refResponse(modernTag, "tag", otherCommit))
					writePublicResponse(t, dir, "object-"+otherCommit, 200, objectResponse(otherCommit, "commit", tc.remote))
				case tc.remote == "":
					writePublicResponse(t, dir, "ref", 404, "")
				default:
					writePublicResponse(t, dir, "ref", 200, refResponse(modernTag, "commit", tc.remote))
				}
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
	writeReleaseFixture(t, dir, "git", `#!/bin/sh
if [ "$*" = 'rev-parse --verify HEAD' ] && [ -n "$HEAD_COMMIT" ]; then
  printf '%s\n' "$HEAD_COMMIT"; exit
fi
printf '%s\n' "$*" >> "$(dirname "$0")/git.calls"
echo 'unexpected public lookup with git' >&2; exit 6
`)
	writeReleaseFixture(t, dir, "curl", `#!/bin/sh
fixture=$(dirname "$0")
keys=$(env | cut -d= -f1 | grep -Ev '^(PWD|SHLVL|_)$' | sort | tr '\n' ' ')
[ "$keys" = 'LC_ALL PATH ' ] && [ "$LC_ALL" = C ] || {
  echo 'unexpected inherited curl environment' >&2; exit 6;
}
base=https://api.github.com/repos/Quinyte/assayd
prefix="-qfsS --connect-timeout 10 --max-time 30 --proto =https --header Accept: application/vnd.github+json --header X-GitHub-Api-Version: 2022-11-28 --header Cache-Control: no-cache --write-out \n%{http_code} $base/"
args="$*"
case "$args" in
"$prefix"*) route=${args#"$prefix"} ;;
*) echo 'unexpected curl invocation' >&2; exit 6 ;;
esac
printf '%s\n' "$route" >> "$fixture/curl.calls"
tag=$(cat "$fixture/tag")
case "$route" in
"releases/tags/$tag") response=release ;;
"git/ref/tags/$tag") response=ref ;;
releases/tags/*|git/ref/tags/*)
  previous=$(cat "$fixture/previous-tag") || exit 6
  case "$route" in
  "releases/tags/$previous") response=previous-release ;;
  "git/ref/tags/$previous") response=previous-ref ;;
  *) echo 'unexpected curl route' >&2; exit 6 ;;
  esac ;;
git/tags/*) response=object-"${route##*/}" ;;
*) echo 'unexpected curl route' >&2; exit 6 ;;
esac
[ -f "$fixture/$response.status" ] || { echo 'unexpected curl response request' >&2; exit 6; }
if [ -f "$fixture/hold-$response" ]; then
  touch "$fixture/entered-$response"
  while [ ! -f "$fixture/resume-$response" ]; do sleep 0.02; done
fi
status=$(cat "$fixture/$response.status")
case "$status" in
  28) cat "$fixture/$response"; printf '\n200'; echo 'curl: operation timed out' >&2; exit 28 ;;
  4??) echo "curl: HTTP $status" >&2; exit 22 ;;
esac
cat "$fixture/$response"
printf '\n%s' "$status"
`)
}

func writePublicResponse(t *testing.T, dir, name string, status int, body string) {
	t.Helper()
	writeReleaseFixture(t, dir, name, body)
	writeReleaseFixture(t, dir, name+".status", fmt.Sprint(status))
}

func refResponse(tag, kind, sha string) string {
	return fmt.Sprintf(`{"ref":%q,"object":{"type":%q,"sha":%q,"url":"https://sentinel.invalid/ignored"}}`, "refs/tags/"+tag, kind, sha)
}

func objectResponse(sha, kind, target string) string {
	return fmt.Sprintf(`{"sha":%q,"object":{"type":%q,"sha":%q,"url":"https://sentinel.invalid/ignored"}}`, sha, kind, target)
}

func runPublicFixture(t *testing.T, dir, tag, function string, extraEnv ...string) (string, string, error) {
	t.Helper()
	writeReleaseFixture(t, dir, ".netrc", "machine api.github.com login sentinel password sentinel\n")
	writeReleaseFixture(t, dir, ".curlrc", "user = sentinel:sentinel\n")
	env := []string{"TAG=" + tag, "NETRC=" + filepath.Join(dir, ".netrc"), "CURL_HOME=" + dir,
		"GH_TOKEN=sentinel", "GITHUB_TOKEN=sentinel", "HTTPS_PROXY=http://sentinel.invalid:1234", "CURL_CA_BUNDLE=sentinel"}
	cmd := recordScriptCommand(dir, `source hack/release-record.sh; `+function+` "$TAG"`, append(env, extraEnv...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if _, err := os.Stat(filepath.Join(dir, "git.calls")); !os.IsNotExist(err) {
		t.Errorf("public path invoked Git (expected curl only): %v", err)
	}
	return stdout.String(), stderr.String(), err
}

func TestPublicTagCommitREST(t *testing.T) {
	annotated := refResponse(modernTag, "tag", otherCommit)
	otherTag := strings.Repeat("a", 40)
	cases := []struct {
		name, ref, want, diagnostic string
		status                      int
		objects                     map[string]string
		calls                       []string
	}{
		{"lightweight", refResponse(modernTag, "commit", recordCommit), recordCommit, "", 200, nil, nil},
		{"annotated", annotated, recordCommit, "", 200,
			map[string]string{otherCommit: objectResponse(otherCommit, "commit", recordCommit)}, []string{otherCommit}},
		{"nested annotated", annotated, recordCommit, "", 200,
			map[string]string{otherCommit: objectResponse(otherCommit, "tag", otherTag), otherTag: objectResponse(otherTag, "commit", recordCommit)}, []string{otherCommit, otherTag}},
		{"wrong exact ref", refResponse(modernTag+"0", "commit", recordCommit), "", "exact public tag", 200, nil, nil},
		{"nested ref", refResponse("x/"+modernTag, "commit", recordCommit), "", "exact public tag", 200, nil, nil},
		{"multiple ref documents", annotated + "\n" + annotated, "", "exact public tag", 200, nil, nil},
		{"prefix matches array", "[" + annotated + "]", "", "exact public tag", 200, nil, nil},
		{"wrong ref object type", refResponse(modernTag, "tree", recordCommit), "", "exact public tag", 200, nil, nil},
		{"nonhex tag object SHA", refResponse(modernTag, "tag", "../"+otherCommit), "", "exact public tag", 200, nil, nil},
		{"missing ref", "", "", "exact public tag", 404, nil, nil},
		{"rate limit", "", "", "exact public tag", 403, nil, nil},
		{"bounded timeout", refResponse(modernTag, "commit", recordCommit), "", "exact public tag", 28, nil, nil},
		{"JSON redirect", refResponse(modernTag, "commit", recordCommit), "", "exact public tag", 301, nil, nil},
		{"wrong annotated object SHA", annotated, "", "invalid annotated public tag object", 200,
			map[string]string{otherCommit: objectResponse(otherTag, "commit", recordCommit)}, []string{otherCommit}},
		{"annotated object is not a commit or tag", annotated, "", "invalid annotated public tag object", 200,
			map[string]string{otherCommit: objectResponse(otherCommit, "blob", recordCommit)}, []string{otherCommit}},
		{"annotated commit SHA has trailing newline", annotated, "", "invalid annotated public tag object", 200,
			map[string]string{otherCommit: objectResponse(otherCommit, "commit", recordCommit+"\n")}, []string{otherCommit}},
		{"annotations stop after four requests", annotated, "", "chain exceeds four objects", 200,
			map[string]string{otherCommit: objectResponse(otherCommit, "tag", otherCommit)}, []string{otherCommit, otherCommit, otherCommit, otherCommit}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			stubPublicREST(t, dir, modernTag)
			writePublicResponse(t, dir, "ref", tc.status, tc.ref)
			for sha, body := range tc.objects {
				writePublicResponse(t, dir, "object-"+sha, 200, body)
			}
			out, stderr, err := runPublicFixture(t, dir, modernTag, "public_tag_commit")
			if tc.diagnostic != "" {
				if err == nil || out != "" || !strings.Contains(stderr, tc.diagnostic) || strings.Contains(stderr, "unexpected ") {
					t.Errorf("want failure naming %q without stdout: %v stdout=%q stderr=%q", tc.diagnostic, err, out, stderr)
				}
			} else if err != nil || out != tc.want+"\n" {
				t.Errorf("expected exact commit %s: %v stdout=%q stderr=%q", tc.want, err, out, stderr)
			}
			want := "git/ref/tags/" + modernTag + "\n"
			for _, sha := range tc.calls {
				want += "git/tags/" + sha + "\n"
			}
			if calls := readReleaseFixture(t, dir, "curl.calls"); calls != want {
				t.Errorf("unexpected public requests: got %q want %q", calls, want)
			}
		})
	}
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
		{"tag moved", modernTag, block(strings.Replace(record, recordCommit, otherCommit, 1)), "invalid release record", 200, nil},
		{"invalid tag before any read", "v0.8.0/../latest", "", "invalid release tag", 200, nil},
	}

	cacheEnv := releaseNotesCacheEnv(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			stubPublicREST(t, dir, tc.tag)
			copyReleaseNotesFixture(t, dir)
			writePublicResponse(t, dir, "ref", 200, refResponse(tc.tag, "commit", recordCommit))
			if tc.tag == old {
				writePublicResponse(t, dir, "ref", 200, refResponse(tc.tag, "tag", otherCommit))
				writePublicResponse(t, dir, "object-"+otherCommit, 200, objectResponse(otherCommit, "commit", recordCommit))
			}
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
			stubPublicREST(t, dir, modernTag)
			writePublicResponse(t, dir, "ref", 200, refResponse(modernTag, "commit", recordCommit))
			writeReleaseFixture(t, dir, "mktemp", `#!/bin/sh
set -eu
[ "$#" = 1 ] && [ "$1" = "$TMPDIR/assayd-release-tag.XXXXXXXX" ] || exit 6
touch "$STUB_DIR/mktemp.called"
if [ -n "$ALLOC_SIGNAL" ]; then
  path="$TMPDIR/assayd-release-tag.fixture"
  (set -C; : > "$path")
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
			for _, name := range []string{"curl.calls", "output", "release-record.json", "summary"} {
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
			stubPublicREST(t, dir, modernTag)
			writePublicResponse(t, dir, "ref", 200, refResponse(modernTag, "tag", otherCommit))
			writePublicResponse(t, dir, "object-"+otherCommit, 200, objectResponse(otherCommit, "commit", recordCommit))
			writeReleaseFixture(t, dir, "hold-ref", "")
			out, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = out.Close() }()
			defer func() { _ = writer.Close() }()
			cmd := recordScriptCommand(dir, s.Run, "REPOSITORY=Quinyte/assayd", "REF=refs/tags/"+modernTag, "HEAD_COMMIT="+recordCommit,
				"COMMIT="+recordCommit, "VERSION=0.8.0-rc.1", "RUN_ID=42", "CHART_DIGEST="+chartDigest, "IMAGE_DIGEST="+imageDigest, "TMPDIR="+scratch)
			// Pass the pipe directly so Wait observes the step's exit, not
			// inherited descriptors that an orphaned lookup still holds.
			cmd.Stdout, cmd.Stderr = writer, writer
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Errorf("close parent copy of step output: %v", err)
			}
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			resume := filepath.Join(dir, "resume-ref")
			t.Cleanup(func() { _ = os.WriteFile(resume, nil, 0o600) })
			deadline := time.Now().Add(4 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, "entered-ref")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatal("record step did not initiate the ref lookup")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := cmd.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-waited:
				exit, ok := err.(*exec.ExitError)
				if !ok || (exit.ExitCode() != 128+int(signal) && exit.Sys().(syscall.WaitStatus).Signal() != signal) {
					t.Errorf("caller did not preserve %s cancellation: %v", signal, err)
				}
			case <-time.After(4 * time.Second):
				_ = cmd.Process.Kill()
				t.Error("caller did not exit while its current request was still held")
			}
			// Give an in-flight request its normal response *after* the caller
			// exits, then drain every descendant before counting requests.
			writeReleaseFixture(t, dir, "resume-ref", "")
			if err := out.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if log, err := io.ReadAll(out); err != nil {
				t.Fatalf("lookup descendants did not drain: %v\n%s", err, log)
			}
			if calls := readReleaseFixture(t, dir, "curl.calls"); calls != "git/ref/tags/"+modernTag+"\n" {
				t.Errorf("cancelled caller started a follow-on request: %q", calls)
			}
			for _, name := range []string{"output", "release-record.json", "summary"} {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("cancelled caller wrote %s: %v", name, err)
				}
			}
			if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
				t.Errorf("cancelled caller left lookup scratch: %v, %v", files, err)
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
			writePublicResponse(t, dir, "ref", 200, refResponse(modernTag, "commit", recordCommit))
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
