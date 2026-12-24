// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const baselineHistory = `# Changelog

## [Unreleased]

## [0.6.0] - 2026-12-11

## [0.8.0-rc.2]

## [0.9.0]

## [0.7.0]

## [0.8.0]

## [0.7.1-rc.1]

`

func TestPublishedBaselineSelection(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "release-pin")
	if out, err := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-o", bin, "../../hack/release-pin").CombinedOutput(); err != nil {
		t.Fatalf("release-pin unavailable: %v\n%s", err, out)
	}
	const examples = "<!--\n## [0.7.9]\n##[0.7.9]\n-->\n\n```text\n## [0.7.8]\n##[0.7.8]\n```\n\n> ## [0.7.7]\n> ##[0.7.7]\n\n### [0.7.6]\n\n"
	for _, tc := range []struct{ name, target, doc, want, diagnostic string }{
		{"RC target skips current base, future stable and earlier-base RC", modernTag, baselineHistory, "v0.7.0", ""},
		{"final target", "v0.8.0", baselineHistory, "v0.7.0", ""},
		{"numeric comparison, not lexical, input order or integer width", "v0.184467440737095516160.0", "## [0.10.0]\n\n## [0.9.99]\n", "v0.10.0", ""},
		{"examples do not select releases", modernTag, baselineHistory + examples, "v0.7.0", ""},
		{"inline multiline comment does not select a release", modernTag, "Notes <!--\n##[0.7.1]\n-->\n\n## [0.7.0]\n", "v0.7.0", ""},
		{"indented example in a comment nested in emphasis", modernTag, "*Notes <!--\n  ##[0.7.1]\n--> end*\n\n## [0.7.0]\n", "v0.7.0", ""},
		{"root paragraph resumes after inline comment", modernTag, "Notes <!--\n##[0.7.1]\n-->\n##[0.7.2]\n\n## [0.7.0]\n", "", "CHANGELOG.md:4: invalid release heading"},
		{"other inline HTML is not a comment", modernTag, "Notes <span title=\"\n##[0.7.1]\n\">Example</span>\n\n## [0.7.0]\n", "", "CHANGELOG.md:2: invalid release heading"},
		{"no eligible stable", modernTag, "## [0.7.1-rc.1]\n\n## [0.8.0]\n\n" + examples, "", "no previous stable release"},
		{"duplicate release", modernTag, baselineHistory + "## [0.7.0] - 2026-12-13\n", "", "duplicate release heading"},
		{"invalid heading cannot silently select an older release", modernTag, baselineHistory + "## [0.07.1]\n", "", "invalid release heading"},
		{"missing heading separator cannot silently select an older release", modernTag, baselineHistory + "##[0.7.1]\n", "", "invalid release heading"},
		{"missing separator on a root paragraph continuation", modernTag, baselineHistory + "Release notes\n ##[0.7.1]\n", "", "invalid release heading"},
		{"unsupported prerelease heading", modernTag, baselineHistory + "## [0.7.1-beta.1]\n", "", "invalid release heading"},
		{"empty release heading", modernTag, baselineHistory + "##\n", "", "invalid release heading"},
		{"invalid target tag", "v0.8.0-rc.01", baselineHistory, "", "invalid target release tag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeReleaseFixture(t, dir, "CHANGELOG.md", tc.doc)
			var stderr bytes.Buffer
			cmd := exec.Command(bin, "previous-stable", filepath.Join(dir, "CHANGELOG.md"), tc.target)
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if tc.diagnostic != "" {
				if err == nil || len(out) != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
					t.Fatalf("wanted refusal %q with no candidate: %v stdout=%q stderr=%q", tc.diagnostic, err, out, stderr.String())
				}
			} else if err != nil || string(out) != tc.want+"\n" {
				t.Fatalf("wanted %s: %v stdout=%q stderr=%q", tc.want, err, out, stderr.String())
			}
		})
	}
}

func TestVerifyPublishedBaseline(t *testing.T) {
	const targetRead = "refs/tags/" + modernTag + "\n"
	const changelogRead = "init fetch rev-parse ls-tree cat-file "
	for _, tc := range []struct {
		name, previous, doc, tree, targetRef, fetched, fault, diagnostic string
		lastOCI, gitCalls                                                string
	}{
		{name: "legacy baseline", previous: "v0.7.0", gitCalls: changelogRead, lastOCI: ociCalls},
		{name: "modern baseline", previous: "v0.7.2", doc: baselineHistory + "## [0.7.2] - 2026-12-14\n", gitCalls: changelogRead, lastOCI: ociCalls},
		{name: "candidate missing no fallback", previous: "v0.7.0", fault: "missing-release", diagnostic: "could not read public release v0.7.0", gitCalls: changelogRead},
		{name: "wrong metadata tag", previous: "v0.7.2", doc: baselineHistory + "## [0.7.2]\n", fault: "wrong-metadata-tag", diagnostic: "invalid release metadata for v0.7.2", gitCalls: changelogRead},
		{name: "record commit differs from exact ref", previous: "v0.7.2", doc: baselineHistory + "## [0.7.2]\n", fault: "wrong-previous-record-commit", diagnostic: "invalid release record", gitCalls: changelogRead},
		{name: "record chart digest controls OCI", previous: "v0.7.2", doc: baselineHistory + "## [0.7.2]\n", fault: "wrong-previous-chart", diagnostic: "chart-digest-mismatch: tag pull", gitCalls: changelogRead, lastOCI: "chart-tag "},
		{name: "record image digest controls OCI", previous: "v0.7.2", doc: baselineHistory + "## [0.7.2]\n", fault: "wrong-record-image", diagnostic: "image-digest-mismatch: tag manifest", gitCalls: changelogRead, lastOCI: "chart-tag chart-signature chart-digest token image-tag "},
		{name: "second pull must match digest", previous: "v0.7.0", fault: "digest-pull-mismatch", diagnostic: "chart-digest-mismatch: digest pull", gitCalls: changelogRead, lastOCI: "chart-tag chart-signature chart-digest "},
		{name: "baseline signature wrong commit", previous: "v0.7.0", fault: "wrong-baseline-signer", diagnostic: "certificate workflow SHA mismatch", gitCalls: changelogRead, lastOCI: "chart-tag chart-signature "},
		{name: "no eligible release from fetched bytes", doc: "## [0.7.0-rc.1]\n\n## [0.8.0]\n", diagnostic: "no previous stable release", gitCalls: changelogRead},
		{name: "moved target tag", targetRef: otherCommit, diagnostic: "tag-commit-mismatch"},
		{name: "wrong fetched target commit", fetched: otherCommit, diagnostic: "fetched-commit-mismatch", gitCalls: "init fetch rev-parse "},
		{name: "symlink changelog", tree: "120000", diagnostic: "CHANGELOG.md is not a regular tracked file", gitCalls: "init fetch rev-parse ls-tree "},
		{name: "missing changelog", tree: "missing", diagnostic: "CHANGELOG.md is not a regular tracked file", gitCalls: "init fetch rev-parse ls-tree "},
		{name: "invalid target tag", fault: "bad-target-tag", diagnostic: "invalid tagged inputs"},
		{name: "invalid target commit", fault: "bad-target-commit", diagnostic: "invalid baseline target record"},
		{name: "newline cannot normalize invalid target commit", fault: "newline-target-commit", diagnostic: "invalid baseline target record"},
		{name: "target record names a different tag", fault: "bad-target-record", diagnostic: "invalid baseline target record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, fetched := tc.targetRef, tc.fetched
			if ref == "" {
				ref = recordCommit
			}
			if fetched == "" {
				fetched = recordCommit
			}
			dir := verifyGitFixture(t, modernTag, ref, fetched, "file", "touch poisoned\n")
			mode := tc.tree
			if mode == "" {
				mode = "100755" // executable at the tag, but read only as blob data
			}
			entry := fmt.Sprintf("%s blob %s\tCHANGELOG.md\n", mode, changelogBlob)
			if mode == "missing" {
				entry = ""
			}
			writeReleaseFixture(t, dir, "changelog.tree", entry)
			doc := tc.doc
			if doc == "" {
				doc = baselineHistory
			}
			writeReleaseFixture(t, dir, "changelog.doc", "$(touch poisoned)\n\n"+doc)
			// A tempting checkout candidate cannot substitute for the tagged blob.
			writeReleaseFixture(t, dir, "CHANGELOG.md", "## [0.7.99]\n")
			writeReleaseFixture(t, dir, "oci.calls", "")
			calls, tagCalls := "", targetRead
			var expected, image, child string
			if tc.previous != "" {
				writeReleaseFixture(t, dir, "previous-tag", tc.previous)
				calls += "releases/tags/" + tc.previous + "\n"
				signer := otherCommit
				if tc.fault == "wrong-baseline-signer" {
					signer = recordCommit
				}
				image, child = ociFixtureFor(t, dir, tc.fault, tc.previous, signer)
				status, metadataTag, chart, commit := 200, tc.previous, chartDigest, otherCommit
				switch tc.fault {
				case "missing-release":
					status = 404
				case "wrong-metadata-tag":
					metadataTag = "v0.7.0"
				case "wrong-previous-record-commit":
					commit = recordCommit
				case "wrong-previous-chart":
					chart = imageDigest
				}
				expected = fmt.Sprintf(`{"chart_digest":%q,"commit":%q,"image_digest":%q,"repository":"Quinyte/assayd","run_id":"42","schema":1,"tag":%q}`, chart, commit, image, tc.previous)
				body := "```assayd-release-record-v1\n" + expected + "\n```\n"
				if tc.previous == "v0.7.0" {
					expected = strings.Replace(expected, `"run_id":"42"`, `"run_id":null`, 1)
					body = "Verified on 2026-12-13 against the published artifacts.\n\n| Artifact | Digest |\n|---|---|\n" +
						"| Chart `oci://ghcr.io/quinyte/charts/assayd` 0.7.0 | `" + chart + "` |\n" +
						"| Operator image `ghcr.io/quinyte/assayd-operator` (pinned by the chart) | `" + image + "` |\n"
				}
				writePublicResponse(t, dir, "previous-release", status, fmt.Sprintf(`{"tag_name":%q,"draft":false,"prerelease":false,"body":%q}`, metadataTag, body))
				writeReleaseFixture(t, dir, "previous.commit", otherCommit)
				if status == 200 && metadataTag == tc.previous {
					tagCalls += "refs/tags/" + tc.previous + "\n"
				}
			}
			tag, record := modernTag, expectedRecord(modernTag, `"88"`)
			switch tc.fault {
			case "bad-target-tag":
				tag, tagCalls = "v0.8.0-rc.01", ""
				record = expectedRecord(tag, `"88"`)
			case "bad-target-commit":
				record, tagCalls = strings.Replace(record, recordCommit, "HEAD", 1), ""
			case "newline-target-commit":
				record, tagCalls = strings.Replace(record, recordCommit, recordCommit+`\n`, 1), ""
			case "bad-target-record":
				record, tagCalls = expectedRecord("v0.8.0", `"88"`), ""
			}
			output := "baseline"
			if tc.name == "modern baseline" {
				output = "baseline with spaces"
			}
			if tc.fault == "missing-release" {
				writeBaselineSibling(t, dir, "baseline.keep")
			}
			got, err := runVerifier(t, dir, `source "$VERIFIER"; verify_published_baseline "$TAG" "$RECORD" "./$OUTPUT_DIR"`,
				append(hostileGitEnv, "TAG="+tag, "RECORD="+record, "OUTPUT_DIR="+output)...)
			if tc.fault == "missing-release" {
				checkBaselineSibling(t, dir, "baseline.keep")
			}
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(got, tc.diagnostic) {
					t.Fatalf("wanted refusal %q: %v\n%s", tc.diagnostic, err, got)
				}
				if _, err := os.Lstat(filepath.Join(dir, output)); !os.IsNotExist(err) {
					t.Fatalf("failure left baseline inputs: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("baseline refused: %v\n%s", err, got)
				}
				checkBaselineHandoff(t, dir, output, tc.previous, expected, image, child)
			}
			if calls == "" {
				if _, err := os.Stat(filepath.Join(dir, "curl.calls")); !os.IsNotExist(err) {
					t.Fatalf("invalid input reached public lookup: %v", err)
				}
			} else if seen := readReleaseFixture(t, dir, "curl.calls"); seen != calls {
				t.Fatalf("public routes=%q, want exact %q", seen, calls)
			}
			if seen := readReleaseFixture(t, dir, "tag.calls"); seen != tagCalls {
				t.Fatalf("public Git tag fetches=%q, want exact %q", seen, tagCalls)
			}
			if seen := readReleaseFixture(t, dir, "git.calls"); seen != tc.gitCalls {
				t.Fatalf("Git calls=%q, want exact %q", seen, tc.gitCalls)
			}
			if seen := readReleaseFixture(t, dir, "oci.calls"); seen != tc.lastOCI {
				t.Fatalf("OCI commands=%q, want exact %q", seen, tc.lastOCI)
			}
			if _, err := os.Stat(filepath.Join(dir, "poisoned")); !os.IsNotExist(err) {
				t.Fatalf("tagged data was executed: %v", err)
			}
		})
	}
}

func TestPublishedBaselineOutputDirectory(t *testing.T) {
	for _, tc := range []struct{ name, arg, diagnostic string }{
		{"trailing newline preserves sibling", `$'./baseline\n'`, "baseline output directory must be nonempty and contain no control characters"},
		{"tab preserves sibling", `$'./baseline\t'`, "baseline output directory must be nonempty and contain no control characters"},
		{"existing destination is not owned", `./baseline`, "File exists"},
		{"resolved parent contains newline", `./link/baseline`, "baseline output directory must be nonempty and contain no control characters"},
		{"cannot resolve missing parent", `./absent/baseline`, "No such file or directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", "not used")
			writeBaselineSibling(t, dir, "baseline")
			if err := os.Mkdir(filepath.Join(dir, "parent\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("parent\n", filepath.Join(dir, "link")); err != nil {
				t.Fatal(err)
			}
			writeReleaseFixture(t, dir, "mkdir", `#!/bin/sh
printf '%s\n' "$*" >> "$(dirname "$0")/mkdir.calls"
exec /bin/mkdir "$@"
`)
			got, err := runVerifier(t, dir, `source "$VERIFIER"; verify_published_baseline "$TAG" "$RECORD" `+tc.arg,
				"TAG="+modernTag, "RECORD="+expectedRecord(modernTag, `"88"`), "LC_ALL=C")
			checkBaselineSibling(t, dir, "baseline")
			if tc.arg != "./baseline" {
				if _, err := os.Stat(filepath.Join(dir, "mkdir.calls")); !os.IsNotExist(err) {
					t.Errorf("invalid output path reached mkdir: %v", err)
				}
			}
			for _, path := range []string{"baseline\n", "baseline\t", "link/baseline", "absent", "curl.calls"} {
				if _, err := os.Lstat(filepath.Join(dir, path)); !os.IsNotExist(err) {
					t.Errorf("refused path reached lookup or left %q: %v", path, err)
				}
			}
			if err == nil || !strings.Contains(got, tc.diagnostic) {
				t.Fatalf("wanted refusal %q: %v\n%s", tc.diagnostic, err, got)
			}
		})
	}
}

func writeBaselineSibling(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, filepath.Join(name, "caller-data"), "untouched")
}

func checkBaselineSibling(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, name))
	if err != nil || len(entries) != 1 || entries[0].Name() != "caller-data" {
		t.Fatalf("caller-owned directory %q was removed or changed: %v %v", name, entries, err)
	}
	if got := readReleaseFixture(t, dir, filepath.Join(name, "caller-data")); got != "untouched" {
		t.Fatalf("caller data was changed: %q", got)
	}
}

func checkBaselineHandoff(t *testing.T, dir, output, tag, record, index, child string) {
	t.Helper()
	var data struct {
		Record     json.RawMessage `json:"record"`
		ReleaseURL string          `json:"release_url"`
		Archive    string          `json:"verified_chart"`
		ArchiveSHA string          `json:"archive_sha256"`
		AMD64      string          `json:"image_linux_amd64_digest"`
		Recipes    json.RawMessage `json:"recipes"`
	}
	if err := json.Unmarshal([]byte(readReleaseFixture(t, dir, filepath.Join(output, "consumer.json"))), &data); err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(output, "oci/by-digest/other name.tgz")
	if want := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(readReleaseFixture(t, dir, archive)))); data.ArchiveSHA != want {
		t.Fatalf("private baseline archive SHA-256 = %q, want hash of exact tgz bytes %q", data.ArchiveSHA, want)
	}
	if string(data.Record) != record || data.ReleaseURL != "https://github.com/Quinyte/assayd/releases/tag/"+tag ||
		data.AMD64 != child || data.Archive != filepath.Join(physical, archive) || data.Recipes != nil ||
		readReleaseFixture(t, dir, archive) != readReleaseFixture(t, dir, "built.tgz") {
		t.Fatalf("handoff must bind the exact previous record, digest-pulled archive and verified child, without recipes: %+v\n%s", data, data.Record)
	}
	for _, file := range []string{output, filepath.Join(output, "consumer.json"), archive} {
		if info, err := os.Lstat(filepath.Join(dir, file)); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("handoff input %s not private: %v, %v", file, info, err)
		}
	}
	operatorKubectlFixture(t, dir, operatorObjects(index, child))
	got, err := runVerifier(t, dir, `source "$VERIFIER"; here=$(pwd -P); assert_operator_identity "$here/$OUTPUT_DIR" "$here/kubeconfig" kind-a3-private assayd-evidence`,
		"OUTPUT_DIR="+output)
	if err != nil || !strings.Contains(got, `"tag":"`+tag+`"`) || !strings.Contains(got, ociImage+"@"+child) {
		t.Fatalf("existing identity checker could not use baseline handoff against fixture pods: %v\n%s", err, got)
	}
}
