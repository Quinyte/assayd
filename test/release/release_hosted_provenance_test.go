// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHostedProvenanceGraph(t *testing.T) {
	w := loadWorkflow(t, verifierWorkflowPath)
	resolve := w.Jobs["resolve"]
	checkout, checkoutAt := releaseStep(t, resolve, "actions/checkout")
	cosign, cosignAt := releaseStep(t, resolve, "sigstore/cosign-installer")
	_, resolveAt := releaseStep(t, resolve, "resolve")
	proof, proofAt := releaseStep(t, resolve, "provenance")
	if checkoutAt >= cosignAt || cosignAt >= resolveAt || resolveAt >= proofAt ||
		checkout.With["persist-credentials"] != false || checkout.With["ref"] != nil ||
		cosign.Uses != "sigstore/cosign-installer@881c63bd87e38389154debd8331404ce7ca8a3ab" || cosign.With["cosign-release"] != "v3.1.5" ||
		proof.If != "" || continues(proof.ContinueOnError) || !maps.Equal(proof.Env, map[string]string{"RECORD": "${{ steps.resolve.outputs.record }}"}) ||
		resolve.Outputs["provenance_record"] != "${{ steps.provenance.outputs.record }}" {
		t.Fatal("provenance must use the trusted installer and run after successful resolution of the exact record")
	}
	for _, name := range []string{"exercise", "gate"} {
		j := w.Jobs[name]
		check, at := releaseStep(t, j, "require SLSA provenance")
		wantNeeds := []string{"resolve"}
		if name == "gate" {
			wantNeeds = append(wantNeeds, "exercise")
		}
		if !slices.Equal(j.Needs, wantNeeds) || j.If != "" || continues(j.ContinueOnError) ||
			check.If != "" || continues(check.ContinueOnError) || at != 0 || !maps.Equal(check.Env, map[string]string{
			"RECORD": "${{ needs.resolve.outputs.record }}", "PROVENANCE_RECORD": "${{ needs.resolve.outputs.provenance_record }}",
		}) {
			t.Errorf("%s must require successful prerequisites and the exact provenance handoff before setup or verdict", name)
		}
	}
}

func TestHostedProvenanceBindsExactResolvedRecord(t *testing.T) {
	proof, _ := releaseStep(t, loadWorkflow(t, verifierWorkflowPath).Jobs["resolve"], "provenance")
	// Deliberately differ from the captured v0.7.0 envelope, runner identity,
	// and chart digest. A modern manual dispatch uses the record of the exact
	// published Release, not the dispatch branch SHA or current run ID.
	digest := "sha256:" + strings.Repeat("b", 64)
	record := strings.NewReplacer(recordCommit, otherCommit, imageDigest, digest).Replace(expectedRecord(modernTag, `"42"`))
	marker := "PASS: public SLSA provenance (" + modernTag + " " + otherCommit + " " + slsaImage + "@" + digest + ")\n"
	cache := releaseNotesCacheEnv(t)
	launcherPath := "/usr/bin:/bin"
	for _, tool := range []string{"go", "jq"} {
		path, err := exec.LookPath(tool)
		if err != nil || !filepath.IsAbs(path) {
			t.Fatalf("could not resolve fixture %s executable: %v", tool, err)
		}
		launcherPath += ":" + filepath.Dir(path)
	}
	for _, tc := range []struct{ name, marker, mode, want string }{
		{"matching public SLSA", "", "", ""},
		{"wrong SLSA identity", "", "wrong-identity", "workflow"},
		{"cosign fails with credentials in stderr", "", "cosign-error", "Cosign"},
		{"missing marker", "", "fake", "exact scoped"},
		{"marker for the historical release", strings.Replace(marker, modernTag, slsaTag, 1), "fake", "exact scoped"},
		{"marker for another commit", strings.Replace(marker, otherCommit, recordCommit, 1), "fake", "exact scoped"},
		{"marker for the chart digest", strings.Replace(marker, digest, chartDigest, 1), "fake", "exact scoped"},
		{"duplicate marker", marker + marker, "fake", "exact scoped"},
		{"marker plus trailing blank", marker + "\n", "fake", "exact scoped"},
		{"no terminal newline", strings.TrimSuffix(marker, "\n"), "fake", "exact scoped"},
		{"nonzero despite exact marker", marker, "fake-error", "exited 17"},
		{"noncanonical record", marker, "bad-record", "not canonical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			env := append(slices.Clone(cache), "RUNNER_TEMP="+filepath.Join(dir, "runner scratch"),
				"GITHUB_REF=refs/heads/main", "GITHUB_SHA="+slsaCommit, "GITHUB_RUN_ID=43", "GITHUB_RUN_ATTEMPT=2",
				"GH_TOKEN=fixture-secret", "GITHUB_TOKEN=fixture-secret")
			tmp := filepath.Join(dir, "runner scratch")
			if err := os.Mkdir(tmp, 0o700); err != nil {
				t.Fatal(err)
			}
			input := record
			if tc.mode == "bad-record" {
				input += "\n"
			}
			if tc.marker != "" || tc.mode == "fake" {
				// Stub only the helper boundary to simulate a malformed or
				// missing success message after the helper returned.
				writeReleaseFixture(t, dir, "hack/release-provenance.sh", `#!/bin/bash -p
[[ $- == *p* ]] || exit 6
: > "$STUB_DIR/helper.called"
printf '%s' "$FIXTURE_MARKER"
exit "$FIXTURE_STATUS"
`)
				status := "0"
				if tc.mode == "fake-error" {
					status = "17"
				}
				env = append(env, "FIXTURE_MARKER="+tc.marker, "FIXTURE_STATUS="+status)
			} else {
				copyReleaseNotesFixture(t, dir)
				copyHostedScript(t, dir, "release-verify.sh")
				copyHostedScript(t, dir, "release-provenance.sh")
				if err := os.Mkdir(filepath.Join(dir, "hack/release-provenance"), 0o755); err != nil {
					t.Fatal(err)
				}
				copyHostedScript(t, dir, "release-provenance/main.go")
				envelope := publicSLSAEnvelope(t, func(payload string) string {
					if tc.mode == "wrong-identity" {
						payload = strings.Replace(payload, slsaPath, ".github/workflows/wrong.yml", 1)
					}
					return strings.NewReplacer(slsaTag, modernTag, slsaCommit, otherCommit, slsaDigest[7:], digest[7:]).Replace(payload)
				})
				tools := publicSLSAFixture(t, envelope, tc.mode, modernTag, otherCommit, digest)
				env = append(env, "PATH="+tools+":"+launcherPath)
				t.Cleanup(func() {
					if calls := readReleaseFixture(t, tools, "calls"); calls != "version\nverify-attestation\n" {
						t.Errorf("hosted step did not verify public provenance via the real helper: %q", calls)
					}
				})
			}
			out, err := runRecordScript(t, dir, proof.Run, append(env, "RECORD="+input)...)
			if strings.Contains(out, "fixture-secret") {
				t.Fatal("hosted provenance leaked raw tool diagnostics")
			}
			if tc.want != "" {
				if err == nil || !strings.Contains(out, tc.want) || strings.Contains(out, "PASS: public SLSA provenance") {
					t.Fatalf("expected %q with no success evidence: %v\n%s", tc.want, err, out)
				}
				if tc.mode == "fake-error" {
					if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 17 {
						t.Errorf("lost provenance helper's exit status: %v", err)
					}
				}
				if _, err := os.Stat(filepath.Join(dir, "output")); !os.IsNotExist(err) {
					t.Fatalf("provenance failure emitted a record: %v", err)
				}
				if tc.mode == "bad-record" {
					if _, err := os.Stat(filepath.Join(dir, "helper.called")); !os.IsNotExist(err) {
						t.Errorf("noncanonical record reached the helper: %v", err)
					}
				}
				return
			}
			if err != nil || readReleaseFixture(t, dir, "output") != "record="+record+"\n" ||
				!strings.Contains(readReleaseFixture(t, dir, "summary"), marker) ||
				!strings.Contains(readReleaseFixture(t, dir, "summary"), "43, attempt 2") {
				t.Fatalf("verified provenance did not hand off the exact record with scoped run evidence: %v\n%s", err, out)
			}
		})
	}
}

func TestHostedProvenanceHandoffRequired(t *testing.T) {
	w := loadWorkflow(t, verifierWorkflowPath)
	record := expectedRecord(modernTag, `"42"`)
	otherDigest := "sha256:" + strings.Repeat("e", 64)
	for _, job := range []struct{ name, next, evidence, want string }{
		{"exercise", "prepare trusted Go dependencies", "setup.calls", "version\nmod download\n"},
		{"gate", "verdict", "output", "verified_record=" + record + "\n"},
	} {
		j := w.Jobs[job.name]
		check, checkAt := releaseStep(t, j, "require SLSA provenance")
		next, nextAt := releaseStep(t, j, job.next)
		if checkAt >= nextAt || next.If != "" {
			t.Fatalf("%s must run after a successful %s provenance handoff check", job.next, job.name)
		}
		for _, tc := range []struct{ name, record, proof string }{
			{"exact handoff", record, record}, {"missing proof", record, ""}, {"missing record and proof", "", ""},
			{"other commit's proof", record, strings.Replace(record, recordCommit, otherCommit, 1)},
			{"other run's proof", record, strings.Replace(record, `"42"`, `"43"`, 1)},
			{"chart-digest-only", record, strings.Replace(record, chartDigest, otherDigest, 1)},
			{"image-digest-only", record, strings.Replace(record, imageDigest, otherDigest, 1)},
		} {
			t.Run(job.name+"/"+tc.name, func(t *testing.T) {
				dir := releaseFixture(t)
				// Run the actual guard and downstream script in workflow order,
				// replacing only the Go tool that would prepare dependencies.
				if job.name == "exercise" {
					writeReleaseFixture(t, dir, "go", `#!/bin/sh
printf '%s\n' "$*" >> "$STUB_DIR/setup.calls"
`)
				}
				out, err := runRecordScript(t, dir, check.Run+"\n"+next.Run, "RECORD="+tc.record, "PROVENANCE_RECORD="+tc.proof,
					"GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=2")
				if tc.name == "exact handoff" {
					if err != nil || readReleaseFixture(t, dir, job.evidence) != job.want {
						t.Fatalf("exact provenance handoff did not allow %s: %v\n%s", job.next, err, out)
					}
					return
				}
				if _, stat := os.Stat(filepath.Join(dir, job.evidence)); !os.IsNotExist(stat) {
					t.Errorf("absent or wrong handoff reached %s (%s stat: %v)", job.next, job.evidence, stat)
				}
				if err == nil || !strings.Contains(out, "provenance handoff") {
					t.Errorf("expected proof refusal before %s: %v\n%s", job.next, err, out)
				}
			})
		}
	}
}
