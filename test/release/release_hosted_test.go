// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const verifierWorkflowPath = "../../.github/workflows/verify-release.yml"

func TestPublishedReleaseGraph(t *testing.T) {
	publisher := load(t)
	verifier := loadWorkflow(t, verifierWorkflowPath)
	read := map[string]string{"contents": "read"}
	if !maps.Equal(publisher.Permissions, read) || !maps.Equal(verifier.Permissions, read) {
		t.Fatal("both workflow defaults must be contents: read only")
	}
	if publisher.Concurrency.Group != "release-${{ github.ref }}" || publisher.Concurrency.CancelInProgress.Value != "false" {
		t.Error("publishers for an exact ref must serialize without canceling a running publisher")
	}
	pubJobs := map[string][]string{
		"image": nil, "chart": {"image"}, "record": {"image", "chart"},
		"verify": {"image", "chart", "record"}, "finalize": {"image", "chart", "record", "verify"},
	}
	verifyJobs := map[string][]string{"resolve": nil, "exercise": {"resolve"}, "gate": {"resolve", "exercise"}}
	for _, wf := range []struct {
		w    workflow
		jobs map[string][]string
	}{{publisher, pubJobs}, {verifier, verifyJobs}} {
		if len(wf.w.Jobs) != len(wf.jobs) {
			t.Error("unexpected publish/verify job set")
		}
		for name, needs := range wf.jobs {
			j, exists := wf.w.Jobs[name]
			if !exists || !slices.Equal(j.Needs, needs) {
				t.Errorf("%s must directly need %v; got %v (exists %t)", name, needs, j.Needs, exists)
			}
			if j.If != "" || continues(j.ContinueOnError) {
				t.Errorf("%s must use ordinary success semantics", name)
			}
			for _, s := range j.Steps {
				if statusFunc.MatchString(s.If) || continues(s.ContinueOnError) {
					t.Errorf("%s/%s can mask or run after a failed prerequisite", name, s.label())
				}
				if name != "finalize" && strings.Contains(s.Run, "release create") {
					t.Errorf("%s/%s can create a Release outside the finalizer", name, s.label())
				}
			}
			switch name {
			case "finalize":
				if !maps.Equal(j.Permissions, map[string]string{"contents": "write"}) {
					t.Error("the sole writer must have contents: write and no other grant")
				}
			case "resolve", "exercise", "gate", "verify", "record":
				if !maps.Equal(j.Permissions, read) {
					t.Errorf("%s must have contents: read and no other grant: %v", name, j.Permissions)
				}
			default:
				if j.Permissions["contents"] == "write" {
					t.Errorf("%s must not have Releases write permission", name)
				}
			}
		}
	}
	if len(publisher.On) != 2 || publisher.On["push"] == nil || publisher.On["workflow_dispatch"] == nil {
		t.Error("publisher must remain tag-push/tag-bound dispatch only")
	}
	verify := publisher.Jobs["verify"]
	if verify.Uses != "./.github/workflows/verify-release.yml" || verify.Secrets.Kind != 0 || !maps.Equal(verify.With, map[string]string{
		"record": "${{ needs.record.outputs.record }}",
	}) {
		t.Error("verifier must receive only the same-run record with no inherited secrets")
	}
	if len(verifier.On) != 2 || verifier.On["workflow_dispatch"] == nil || verifier.On["workflow_call"] == nil {
		t.Fatal("verifier must support read-only dispatch and workflow_call only")
	}
	call := verifier.On["workflow_call"]
	inputs, _ := call["inputs"].(map[string]any)
	outputs, _ := call["outputs"].(map[string]any)
	record, _ := inputs["record"].(map[string]any)
	verified, _ := outputs["verified_record"].(map[string]any)
	if len(inputs) != 1 || record["required"] != true || record["type"] != "string" || len(outputs) != 1 || verified["value"] != "${{ jobs.gate.outputs.verified_record }}" {
		t.Error("caller can pass only its required record, and receive only the gate verdict")
	}

	image := publisher.Jobs["image"]
	guard, guardIndex := releaseStep(t, image, "reject existing release")
	_, versionIndex := versionStep(t, publisher)
	_, pushIndex := releaseStep(t, image, "push")
	if guardIndex != versionIndex+1 || guardIndex >= pushIndex || guard.If != "" || guard.Env["VERSION"] != "${{ steps.version.outputs.version }}" {
		t.Error("exact-Release guard must run unconditionally just after the version guard and before package writes")
	}
	final, _ := releaseStep(t, publisher.Jobs["finalize"], "create release")
	if final.If != "" || !maps.Equal(final.Env, map[string]string{
		"GH_TOKEN": "${{ github.token }}", "PRODUCED": "${{ needs.record.outputs.record }}",
		"VERIFIED": "${{ needs.verify.outputs.verified_record }}", "VERSION": "${{ needs.image.outputs.version }}",
	}) || !strings.Contains(final.Run, `hack/release-finalize.sh "$PRODUCED" "$VERIFIED" "$tag" "$GITHUB_SHA" "$GITHUB_RUN_ID"`) {
		t.Error("finalizer must bind the producer/verifier outputs to separate caller identity before the sole create")
	}

	exercise := verifier.Jobs["exercise"]
	if exercise.RunsOn != "ubuntu-24.04" || exercise.Strategy.FailFast == nil || *exercise.Strategy.FailFast {
		t.Error("every row must run independently on native Linux/amd64")
	}
	matrix := exercise.Strategy.Matrix.Include
	wantRows := []map[string]string{
		{"row": "below-floor", "kubectl": "v1.33.13"},
		{"row": "floor-smoke", "kubectl": "v1.33.13"},
		{"row": "upgrade", "kubectl": "v1.35.0"},
	}
	if !slices.EqualFunc(matrix, wantRows, maps.Equal[map[string]string, map[string]string]) {
		t.Errorf("expected the fixed required row set and kubectl pins; got %v", matrix)
	}
	kind, _ := releaseStep(t, exercise, "helm/kind-action")
	if kind.If != "" || kind.With["install_only"] != true || kind.With["version"] != "v0.31.0" || kind.With["kubectl_version"] != "${{ matrix.kubectl }}" {
		t.Error("the launcher, not the kind installer, must own all clusters")
	}
	_, dockerIndex := releaseStep(t, exercise, "bind the local Docker socket and report versions")
	network, networkIndex := releaseStep(t, exercise, "provision the hosted kind network")
	buildkit, buildkitIndex := releaseStep(t, exercise, "install BuildKit")
	const mcpRows = "matrix.row == 'floor-smoke' || matrix.row == 'upgrade'"
	if buildkit.If != mcpRows {
		t.Error("only MCP fixture rows may install BuildKit")
	}
	row, rowIndex := releaseStep(t, exercise, "exercise row")
	if network.If != mcpRows || dockerIndex >= networkIndex || networkIndex >= buildkitIndex || buildkitIndex >= rowIndex {
		t.Error("only MCP rows may provision the kind network, after Docker binding and before BuildKit and the row")
	}
	if row.If != "" || row.Env["ROW"] != "${{ matrix.row }}" || row.Env["RECORD"] != "${{ needs.resolve.outputs.record }}" {
		t.Error("every row must exercise the same resolved record under its fixed name")
	}
	resolve := verifier.Jobs["resolve"]
	r, _ := releaseStep(t, resolve, "resolve")
	if r.If != "" || resolve.Outputs["record"] != "${{ steps.resolve.outputs.record }}" || r.Env["CALL_RECORD"] != "${{ inputs.record }}" {
		t.Error("resolve must check the call record before it can reach a row")
	}
	gate := verifier.Jobs["gate"]
	slsa, si := releaseStep(t, gate, "require SLSA provenance")
	verdict, vi := releaseStep(t, gate, "verdict")
	if si >= vi || slsa.If != "" || verdict.If != "" || gate.Outputs["verified_record"] != "${{ steps.verdict.outputs.verified_record }}" || verdict.Env["RECORD"] != "${{ needs.resolve.outputs.record }}" {
		t.Error("the gate must publish the resolved record only after the required SLSA check and all rows")
	}
	if slsa.Env["PROVENANCE_RECORD"] != "${{ needs.resolve.outputs.provenance_record }}" ||
		slsa.Env["RECORD"] != "${{ needs.resolve.outputs.record }}" {
		t.Error("the final gate must compare the resolved record with the exact provenance handoff")
	}
	if out, err := runRecordScript(t, releaseFixture(t), slsa.Run, "PROVENANCE_RECORD=", "RECORD="+expectedRecord(modernTag, `"42"`)); err == nil || !strings.Contains(out, "missing or mismatched public SLSA provenance handoff") {
		t.Fatalf("missing SLSA handoff must fail closed: %v\n%s", err, out)
	}
}

func copyHostedScript(t *testing.T, dir, name string) {
	t.Helper()
	rel := "hack/" + name
	b, err := os.ReadFile("../../" + rel)
	if err != nil {
		t.Fatalf("implementation script %s is unavailable: %v", name, err)
	}
	writeReleaseFixture(t, dir, rel, string(b))
}

func stubHostedReads(t *testing.T, dir, tag string) {
	t.Helper()
	stubPublicREST(t, dir, tag)
	if err := os.Rename(filepath.Join(dir, "curl"), filepath.Join(dir, "curl-public")); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "curl", `#!/bin/bash
set -eu
fixture=$(dirname "$0")
case "${*: -1}" in
  https://api.github.com/repos/Quinyte/assayd/releases/tags/*)
    [ "${*: -1}" = "https://api.github.com/repos/Quinyte/assayd/releases/tags/$(cat "$fixture/tag")" ] || exit 6
    case "$*" in *" --output /dev/null "*) ;; *) exit 6 ;; esac
    printf 'check-release\n' >> "$fixture/reads"
    status=$(cat "$fixture/release.status")
    if [ "$status" = 28 ]; then printf 404; exit 28; fi
    printf %s "$status"
    ;;
  https://api.github.com/repos/Quinyte/assayd/git/*)
    printf 'check-tag\n' >> "$fixture/reads"
    exec "$fixture/curl-public" "$@"
    ;;
  https://ghcr.io/*)
    [ -z "${GH_TOKEN:-}" ] || exit 6
    url=${*: -1}
    args=$*
    out=''
    while [ "$#" -gt 1 ]; do
      if [ "$1" = --output ]; then out=$2; shift; fi
      shift
    done
    tag=$(cat "$fixture/tag")
    case "$url" in
      'https://ghcr.io/token?service=ghcr.io&scope=repository:quinyte/charts/assayd:pull'|'https://ghcr.io/token?service=ghcr.io&scope=repository:quinyte/assayd-operator:pull')
        printf '{"token":"public-token"}\n' > "$out" ;;
      "https://ghcr.io/v2/quinyte/charts/assayd/manifests/${tag#v}")
        [[ "$args" == *'--header Cache-Control: no-cache '* ]] || exit 6
        [ "$(cat)" = 'Authorization: Bearer public-token' ] || exit 6
        printf 'check-chart\n' >> "$fixture/reads"
        cat "$fixture/chart.bytes" > "$out" ;;
      "https://ghcr.io/v2/quinyte/assayd-operator/manifests/${tag#v}")
        [[ "$args" == *'--header Cache-Control: no-cache '* ]] || exit 6
        [ "$(cat)" = 'Authorization: Bearer public-token' ] || exit 6
        printf 'check-image\n' >> "$fixture/reads"
        cat "$fixture/image.bytes" > "$out" ;;
      *) exit 6 ;;
    esac
    printf 200
    ;;
  *) exit 6 ;;
esac
`)
}

func TestPublishedReleasePrePushGuard(t *testing.T) {
	guard, _ := releaseStep(t, load(t).Jobs["image"], "reject existing release")
	for _, status := range []int{404, 200, 401, 403, 429, 301, 500, 28} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			dir := releaseFixture(t)
			copyHostedScript(t, dir, "release-finalize.sh")
			stubHostedReads(t, dir, modernTag)
			writePublicResponse(t, dir, "release", status, "")
			out, err := runRecordScript(t, dir, guard.Run+"\n: > would-push", "VERSION=0.8.0-rc.1")
			_, touched := os.Stat(filepath.Join(dir, "would-push"))
			if status == 404 {
				if err != nil || touched != nil {
					t.Fatalf("confirmed absent tag cannot proceed: %v, %v\n%s", err, touched, out)
				}
			} else if err == nil || !os.IsNotExist(touched) || !strings.Contains(out, "exact-tag Release") {
				t.Fatalf("HTTP %d must stop before a push: %v, %v\n%s", status, err, touched, out)
			}
			if got := readReleaseFixture(t, dir, "reads"); got != "check-release\n" {
				t.Fatalf("guard did not query the exact-tag release: %q", got)
			}
		})
	}
}

func TestFinalizeRequiresExactlyTheVerifiedRecord(t *testing.T) {
	const chartBytes, imageBytes = "chart manifest bytes\n", "image index bytes\n"
	cache := releaseNotesCacheEnv(t)
	for _, tc := range []struct {
		name, issue, diagnostic string
	}{
		{"stable", "", ""}, {"RC", "rc", ""},
		{"empty record", "empty", "exactly match"}, {"empty verdict", "no-verdict", "exactly match"},
		{"RC verdict for stable", "wrong-verdict", "exactly match"},
		{"equal but noncanonical", "noncanonical", "canonical"}, {"record or verdict newline", "newline", "exactly match"},
		{"wrong ref", "ref", "caller repository or ref"}, {"wrong repository", "repo", "caller repository or ref"},
		{"wrong caller SHA", "sha", "invalid release record"}, {"wrong run", "run", "caller run ID"},
		{"tag moved", "moved", "public tag"}, {"tag lookup failed", "missing-tag", "public tag"},
		{"chart tag moved", "chart", "chart-digest-mismatch"}, {"image tag moved", "image", "image-digest-mismatch"},
		{"published Release", "exists", "exact-tag Release"}, {"ambiguous Release lookup", "http", "exact-tag Release"},
		{"transport produced a 404", "timeout", "exact-tag Release"},
		{"no reviewed stable notes", "no-notes", "reviewed notes"}, {"embedded marker", "notes", "verified record block"},
		{"reviewed path is a symlink in Git", "notes-symlink", "regular tracked notes"},
		{"unexpected notes path", "notes-path", "notes path must name"},
		{"create response failed", "create", "inspect the exact-tag Release"},
		{"create success with ambiguous URL", "create-url", "inspect the exact-tag Release"},
		{"wrong checkout", "checkout", "finalizer checkout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			copyHostedScript(t, dir, "release-finalize.sh")
			copyHostedScript(t, dir, "release-verify.sh")
			copyReleaseNotesFixture(t, dir)
			tag, sha, ref, repo, runID := "v0.8.0", recordCommit, "refs/tags/v0.8.0", "Quinyte/assayd", "42"
			if tc.issue == "rc" {
				tag, ref = modernTag, "refs/tags/"+modernTag
			}
			chart := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(chartBytes)))
			image := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(imageBytes)))
			produced := strings.NewReplacer(chartDigest, chart, imageDigest, image).Replace(expectedRecord(tag, `"42"`))
			verified, remote, releaseStatus, tagStatus := produced, recordCommit, 404, 200
			notes := "## Reviewed release notes\n\nA backwards-compatible fix.\n"
			chartManifest, imageManifest := chartBytes, imageBytes
			switch tc.issue {
			case "empty":
				produced = ""
			case "no-verdict":
				verified = ""
			case "wrong-verdict":
				verified = strings.Replace(verified, tag, modernTag, 1)
			case "noncanonical":
				produced, verified = " "+produced, " "+verified
			case "newline":
				verified += "\n"
			case "ref":
				ref = "refs/heads/" + tag
			case "repo":
				repo = "someone/assayd"
			case "sha":
				sha = otherCommit
			case "run":
				runID = "43"
			case "moved":
				remote = otherCommit
			case "missing-tag":
				tagStatus = 404
			case "chart":
				chartManifest += "altered\n"
			case "image":
				imageManifest += "altered\n"
			case "exists":
				releaseStatus = 200
			case "http":
				releaseStatus = 429
			case "timeout":
				releaseStatus = 28
			case "notes":
				notes = "```assayd-release-record-v1\nforged record\n```\n"
			}
			stubHostedReads(t, dir, tag)
			writePublicResponse(t, dir, "ref", tagStatus, refResponse(tag, "commit", remote))
			writePublicResponse(t, dir, "release", releaseStatus, "")
			writeReleaseFixture(t, dir, "chart.bytes", chartManifest)
			writeReleaseFixture(t, dir, "image.bytes", imageManifest)
			if tc.issue != "rc" && tc.issue != "no-notes" {
				writeReleaseFixture(t, dir, "reviewed.blob", notes)
			}
			reviewedPath := "docs/release-notes/" + tag + ".md"
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, reviewedPath)), 0o755); err != nil {
				t.Fatal(err)
			}
			writeReleaseFixture(t, dir, reviewedPath, "Not reviewed: untrusted working tree changes\n")
			writeReleaseFixture(t, dir, "gh", `#!/bin/bash
set -eu
printf '%s\n' "$*" >> "$STUB_DIR/gh.calls"
[ "$GH_TOKEN" = fixture-token ] && [ "$GH_HOST" = github.com ] || exit 6
[ "$1 $2" = 'release create' ] || exit 6
[ "$9" = --notes-file ] || exit 6
cp -- "${10}" "$STUB_DIR/sent.md"
case "$ISSUE" in
  create) echo 'HTTP 500 / unknown state' >&2; exit 1 ;;
  create-url) printf 'unexpected URL\n' ;;
  *) printf 'https://github.com/Quinyte/assayd/releases/tag/%s\n' "$3" ;;
esac
`)
			writeReleaseFixture(t, dir, "git", `#!/bin/sh
[ "$1" = -C ] && [ "$2" = "$(cd -- "$STUB_DIR" && pwd -P)" ] || exit 6
shift 2
blob=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
case "$*" in
  'rev-parse --verify HEAD') printf '%s\n' "$HEAD_COMMIT" ;;
  "ls-tree --full-tree $SHA -- docs/release-notes/$TAG.md")
    if [ -f "$STUB_DIR/reviewed.blob" ]; then
      mode=100644
      if [ "$ISSUE" = notes-symlink ]; then mode=120000; fi
      printf '%s blob %s\tdocs/release-notes/%s.md\n' "$mode" "$blob" "$TAG"
    fi ;;
  "cat-file blob $blob") cat "$STUB_DIR/reviewed.blob" ;;
  *) exit 6 ;;
esac
`)
			head := recordCommit
			if tc.issue == "checkout" {
				head = otherCommit
			}
			notesPath := reviewedPath
			if tc.issue == "notes-path" {
				notesPath = "docs/install.md"
			}
			env := append(slices.Clone(cache), "ISSUE="+tc.issue, "PRODUCED="+produced, "VERIFIED="+verified, "TAG="+tag,
				"SHA="+sha, "RUN_ID="+runID, "GITHUB_REPOSITORY="+repo, "GITHUB_REF="+ref, "GH_TOKEN=fixture-token", "HEAD_COMMIT="+head, "NOTES_PATH="+notesPath)
			out, err := runRecordScript(t, dir, `hack/release-finalize.sh "$PRODUCED" "$VERIFIED" "$TAG" "$SHA" "$RUN_ID" "$NOTES_PATH"`, env...)
			if tc.diagnostic != "" && (err == nil || !strings.Contains(out, tc.diagnostic)) {
				t.Fatalf("want refusal naming %q: %v\n%s", tc.diagnostic, err, out)
			}
			if tc.diagnostic != "" && !strings.HasPrefix(tc.issue, "create") {
				if _, err := os.Stat(filepath.Join(dir, "gh.calls")); !os.IsNotExist(err) {
					t.Fatalf("refusal attempted a Release call: %v", err)
				}
				return
			}
			if tc.diagnostic == "" && err != nil {
				t.Fatalf("finalizer: %v\n%s", err, out)
			}
			calls := readReleaseFixture(t, dir, "gh.calls")
			args := strings.Fields(calls)
			want := strings.Fields("release create " + tag + " --repo Quinyte/assayd --verify-tag --title " + tag + " --notes-file NOTES --latest")
			if tc.issue == "rc" {
				want = append(want[:len(want)-1], "--prerelease", "--latest=false")
			}
			if len(args) != len(want) || strings.Count(calls, "\n") != 1 {
				t.Fatalf("expected one guarded create, no other operations; got %q", calls)
			}
			args[9] = "NOTES"
			if !slices.Equal(args, want) {
				t.Fatalf("wrong create args: got %q, want %q", args, want)
			}
			sent := readReleaseFixture(t, dir, "sent.md")
			wantNotes := notes
			if tc.issue == "rc" {
				wantNotes = "Release candidate " + modernTag + ".\n"
			}
			if !strings.HasSuffix(sent, "```assayd-release-record-v1\n"+verified+"\n```\n") || !strings.Contains(sent, chart) || !strings.Contains(sent, image) ||
				!strings.HasPrefix(sent, wantNotes) {
				t.Errorf("posted notes must carry the original vetted notes and exact verified JSON:\n%s", sent)
			}
			if reads := readReleaseFixture(t, dir, "reads"); reads != "check-tag\ncheck-chart\ncheck-image\ncheck-release\n" {
				t.Errorf("create was not preceded by all live checks and a final absence check: %q", reads)
			}
		})
	}
}

func TestHostedResolveBindsCallerAndPreservesHistoricalControl(t *testing.T) {
	s, _ := releaseStep(t, loadWorkflow(t, verifierWorkflowPath).Jobs["resolve"], "resolve")
	const record = `"42"`
	for _, tc := range []struct{ name, input, tag, control, repo, ref, sha, runID, worker, want string }{
		{"tag caller", "call", "", "", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "42", "0", ""},
		{"call without inputs", "", "", "", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "42", "0", "no release record or exact tag"},
		{"call from branch", "call", "", "", "Quinyte/assayd", "refs/heads/" + modernTag, recordCommit, "42", "0", "caller repository or ref"},
		{"other repository", "call", "", "", "other/assayd", "refs/tags/" + modernTag, recordCommit, "42", "0", "caller repository or ref"},
		{"wrong caller commit", "call", "", "", "Quinyte/assayd", "refs/tags/" + modernTag, otherCommit, "42", "0", "invalid release record"},
		{"different run record", "call", "", "", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "43", "0", "caller run ID"},
		{"worker fails", "call", "", "", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "42", "7", "candidate worker failure"},
		{"worker hands back another record", "call", "", "", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "42", "drift", "preflight handoff"},
		{"manual reads exact public tag", "", modernTag, "none", "Quinyte/assayd", "refs/heads/main", otherCommit, "43", "0", ""},
		{"untouched historical preflight", "", "v0.7.0", "none", "Quinyte/assayd", "refs/heads/main", otherCommit, "43", "0", "docs/install.md:110: stale-install-pin"},
		{"seed is not a gate input", "call", "", "wrong-digest", "Quinyte/assayd", "refs/tags/" + modernTag, recordCommit, "42", "0", "invalid inputs to reusable resolve"},
		{"manual stale documentation control", "", modernTag, "stale-doc-pin", "Quinyte/assayd", "refs/heads/main", otherCommit, "43", "0", "stale-install-pin: seeded"},
		{"manual wrong digest control", "", modernTag, "wrong-digest", "Quinyte/assayd", "refs/heads/main", otherCommit, "43", "0", "chart-digest-mismatch: seeded"},
		{"manual control unexpectedly succeeds", "", modernTag, "wrong-digest", "Quinyte/assayd", "refs/heads/main", otherCommit, "43", "seed-zero", "seeded control unexpectedly exited zero"},
		{"path in manual tag", "", modernTag + "/../latest", "none", "Quinyte/assayd", "refs/heads/main", otherCommit, "43", "0", "invalid release tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			writeReleaseFixture(t, dir, "hack/release-verify.sh", `#!/bin/bash -p
if [ "$0" = "${BASH_SOURCE[0]}" ]; then
  [ "$#" -eq 2 ] && [ "$1 $2" = 'preflight v0.7.0' ] || exit 6
  printf '%s\n' 'docs/install.md:110: stale-install-pin' >&2
  exit 1
fi
source hack/release-record.sh
_release_read_public_record() {
  [ "$1" = 'v0.8.0-rc.1' ] || return 6
  printf 'exact read: %s\n' "$1" >> "$STUB_DIR/preflight.calls"
  printf '%s\n' "$FIXTURE_RECORD"
}
_release_preflight_worker() {
  [ "$#" -eq 3 ] && [ "$2" = 'v0.8.0-rc.1' ] && [ "$(cat -- "$3")" = "$FIXTURE_RECORD" ] || return 6
  printf 'worker: %s\n' "$2" >> "$STUB_DIR/preflight.calls"
  if [ "$WORKER" = 7 ]; then echo 'candidate worker failure' >&2; return 7; fi
  payload=$FIXTURE_RECORD
  if [ "$WORKER" = drift ]; then payload=${payload/42/99}; fi
  printf '{"record":%s}\n' "$payload" > "$1/consumer.json"
}
`)
			writeReleaseFixture(t, dir, "hack/release-controls.sh", `#!/bin/bash
[ "$(set -o | awk '$1 == "privileged" { print $2 }')" = on ] || exit 7
[ "$#" -eq 2 ] && [ "$2" = v0.8.0-rc.1 ] || exit 6
[ "$WORKER" != seed-zero ] || exit 0
case "$1" in
  stale-doc-pin) printf '%s\n' 'stale-install-pin: seeded' >&2 ;;
  wrong-digest) printf '%s\n' 'chart-digest-mismatch: seeded' >&2 ;;
  *) exit 6 ;;
esac
exit 1
`)
			input := ""
			if tc.input != "" {
				input = expectedRecord(modernTag, record)
			}
			out, err := runRecordScript(t, dir, s.Run, "CALL_RECORD="+input, "INPUT_TAG="+tc.tag, "CONTROL="+tc.control,
				"GITHUB_REPOSITORY="+tc.repo, "GITHUB_REF="+tc.ref, "GITHUB_SHA="+tc.sha, "GITHUB_RUN_ID="+tc.runID,
				"GITHUB_EVENT_NAME=workflow_dispatch", "GITHUB_RUN_ATTEMPT=2", "RUNNER_TEMP="+dir,
				"FIXTURE_RECORD="+expectedRecord(modernTag, record), "WORKER="+tc.worker)
			if tc.want != "" {
				if err == nil || !strings.Contains(out, tc.want) {
					t.Fatalf("want resolve refusal naming %q: %v\n%s", tc.want, err, out)
				}
				if _, err := os.Stat(filepath.Join(dir, "output")); !os.IsNotExist(err) {
					t.Error("failed resolve still emitted a record output")
				}
				wantStatus := 0
				switch {
				case tc.worker == "7":
					wantStatus = 7
				case tc.worker == "seed-zero":
					wantStatus = 2
				case tc.input == "" && tc.tag == modernTag && tc.control != "none":
					wantStatus = 1
				}
				if wantStatus != 0 {
					if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != wantStatus {
						t.Errorf("resolve lost the refusal status %d: %v\n%s", wantStatus, err, out)
					}
				}
				if tc.worker == "0" || tc.worker == "seed-zero" {
					if _, err := os.Stat(filepath.Join(dir, "preflight.calls")); !os.IsNotExist(err) {
						t.Error("invalid input reached the modern preflight worker or public read")
					}
				}
				return
			}
			if err != nil || readReleaseFixture(t, dir, "output") != "record="+expectedRecord(modernTag, record)+"\n" {
				t.Fatalf("resolve did not emit exactly the exercised canonical record: %v\n%s", err, out)
			}
			wantCalls := "worker: " + modernTag + "\n"
			if tc.tag != "" {
				wantCalls = "exact read: " + modernTag + "\n" + wantCalls
			}
			if calls := readReleaseFixture(t, dir, "preflight.calls"); calls != wantCalls {
				t.Errorf("unexpected resolution path: got %q want %q", calls, wantCalls)
			}
		})
	}
}

func TestHostedExerciseRequiresExitAndNamedTerminalMarker(t *testing.T) {
	s, _ := releaseStep(t, loadWorkflow(t, verifierWorkflowPath).Jobs["exercise"], "exercise row")
	for _, tc := range []struct{ name, row, marker, status, want string }{
		{"floor", "below-floor", "PASS a3:below-floor\n", "0", ""},
		{"smoke", "floor-smoke", "PASS a3:floor-smoke\n", "0", ""},
		{"upgrade", "upgrade", "PASS a3:upgrade\n", "0", ""},
		{"nonzero despite marker", "upgrade", "PASS a3:upgrade\n", "17", "launcher exited 17"},
		{"narrative is not the marker", "below-floor", "not PASS a3:below-floor\n", "0", "exactly one terminal PASS"},
		{"install is not smoke", "floor-smoke", "PASS a3:floor-install\n", "0", "exactly one terminal PASS"},
		{"marker followed by more output", "below-floor", "PASS a3:below-floor\ntrailing\n", "0", "exactly one terminal PASS"},
		{"two markers", "upgrade", "PASS a3:below-floor\nPASS a3:upgrade\n", "0", "exactly one terminal PASS"},
		{"unknown row", "floor-install", "PASS a3:floor-install\n", "0", "invalid hosted release row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			writeReleaseFixture(t, dir, "hack/release-verify.sh", `#!/bin/bash -p
[ "$-" != "${-//p/}" ] && [ "$#" -eq 4 ] && [ "$1 $2 $3" = "exercise-row $ROW v0.8.0-rc.1" ] || exit 6
cmp -s "$4" "$STUB_DIR/record.json" || exit 6
printf 'launcher\n' >> "$STUB_DIR/launcher.calls"
cat "$STUB_DIR/marker"
exit "$LAUNCHER_STATUS"
`)
			record := expectedRecord(modernTag, `"42"`)
			writeReleaseFixture(t, dir, "record.json", record+"\n")
			writeReleaseFixture(t, dir, "marker", tc.marker)
			out, err := runRecordScript(t, dir, s.Run, "ROW="+tc.row, "RECORD="+record, "RUNNER_TEMP="+dir,
				"LAUNCHER_STATUS="+tc.status, "GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=2")
			if tc.want != "" {
				if err == nil || !strings.Contains(out, tc.want) || strings.Contains(out, "\nPASS a3:") {
					t.Fatalf("want row refusal naming %q without a success marker: %v\n%s", tc.want, err, out)
				}
				return
			}
			if err != nil || out != tc.marker || readReleaseFixture(t, dir, "launcher.calls") != "launcher\n" {
				t.Fatalf("row did not produce its exact marker from the launcher: %v\n%s", err, out)
			}
			if summary := readReleaseFixture(t, dir, "summary"); !strings.Contains(summary, record) || !strings.Contains(summary, "42, attempt 2") || !strings.Contains(summary, tc.row) {
				t.Errorf("row evidence missing binding: %q", summary)
			}
		})
	}
}
