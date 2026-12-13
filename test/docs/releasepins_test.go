// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	releaseVersion     = `\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.+-]+)?`
	gatewayChartPrefix = "oci://ghcr.io/agentgateway/charts/"
)

var (
	releasedHeading = regexp.MustCompile(`(?m)^## \[(` + releaseVersion + `)\]`)
	agwDefault      = regexp.MustCompile(`(?m)^[ \t]*:[ \t]+"\$\{AGW_VERSION:=(` + releaseVersion + `)\}"(?:[ \t]+#[^\r\n]*)?[ \t]*\r?$`)
	versionLiteral  = regexp.MustCompile(`^` + releaseVersion + `$`)
	gatewayChart    = regexp.QuoteMeta(gatewayChartPrefix) + `[A-Za-z0-9_.-]+`
	// The separator is either = alone or a run with at least one space or tab after continuations are removed.
	releasePin = regexp.MustCompile(`--version(?:=|(?:\\\r?\n)*[ \t](?:[ \t]|\\\r?\n)*)?|` +
		`\b(?:charts/assayd:|refs/tags/v|releases/tag/v|` + gatewayChart + `:)([^ \t\r\n"'\x60)\]>]*)`)
	publishedChart = regexp.MustCompile(`(oci://ghcr\.io/quinyte/charts/assayd|` + gatewayChart + `)([^A-Za-z0-9_./-]|$)`)
)

func TestInstallReleasePins(t *testing.T) {
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, problem := range checkReleasePins(read("CHANGELOG.md"), read("docs/install.md"), read("hack/lib.sh")) {
		t.Error(problem)
	}
}

func TestReleasePinFixtures(t *testing.T) {
	const changelog = "## [Unreleased]\n\n## [0.7.0] - 2026-12-13\n\n## [0.6.0]\n"
	const lib = `: "${AGW_VERSION:=1.8.1}"` + "\n"
	const wantFlag = ": want assayd 0.7.0 or agentgateway 1.8.1"
	const wantOwnLine = ": put each published-chart command on its own logical line (found 2 on one)"
	for _, tc := range []struct {
		name, install, want string
		changelog, lib      string
	}{
		{name: "prose trailing period is not a version literal", install: "To pin the published chart, use --version 0.7.0.",
			want: `docs/install.md:1: unrecognized --version pin "0.7.0."`},
		{name: "quoted trailing period is not a version literal", install: `--version "0.7.0."`,
			want: `docs/install.md:1: unrecognized --version pin "0.7.0."`},
		{name: "prose code span is not exempt", install: "`--version 0.7.0`",
			want: "docs/install.md:1: unrecognized --version pin \"0.7.0`\""},
		{name: "backtick in fenced bash is not a terminator", install: "```bash\nhelm pull chart `--version 0.7.0`\n```",
			want: "docs/install.md:2: unrecognized --version pin \"0.7.0`\""},
		{name: "space after equals leaves an empty value", install: "--version= 0.7.0",
			want: `docs/install.md:1: unrecognized --version pin ""`},
		{name: "continuation with no space joins the flag and value", install: "--version\\\n0.7.0",
			want: `docs/install.md:1: unrecognized --version pin ""`},
		{name: "indent after continuation separates flag and value", install: "--version\\\n  0.7.0"},
		{name: "extra component in chart tag", install: "charts/assayd:0.7.0.1",
			want: `docs/install.md:1: unrecognized release pin "charts/assayd:0.7.0.1"`},
		{name: "extra component in tag ref", install: "refs/tags/v0.7.0.1",
			want: `docs/install.md:1: unrecognized release pin "refs/tags/v0.7.0.1"`},
		{name: "trailing period in release link", install: "releases/tag/v0.7.0.",
			want: `docs/install.md:1: unrecognized release pin "releases/tag/v0.7.0."`},
		{name: "underscore suffix in tag ref", install: "refs/tags/v0.7.0_rc.1",
			want: `docs/install.md:1: unrecognized release pin "refs/tags/v0.7.0_rc.1"`},
		{name: "underscore suffix in chart tag", install: "charts/assayd:0.7.0_build.1",
			want: `docs/install.md:1: unrecognized release pin "charts/assayd:0.7.0_build.1"`},
		{name: "closing parenthesis delimits release link", install: "releases/tag/v0.7.0)"},
		{name: "single quote delimits tag ref", install: "refs/tags/v0.7.0'"},
		{name: "flag joined to a version without a separator", install: "--version0.7.0",
			want: `docs/install.md:1: unrecognized --version pin ""`},
		{name: "non-breaking space is part of the value", install: "--version 0.7.0\u00a0-rc.1",
			want: `docs/install.md:1: unrecognized --version pin "0.7.0\u00a0-rc.1"`},
		{name: "escape is not a version literal", install: `--version 0\.7.0`,
			want: `docs/install.md:1: unrecognized --version pin "0\\.7.0"`},
		{name: "unspaced separator is not a version literal", install: `--version 0.7.0&&`,
			want: `docs/install.md:1: unrecognized --version pin "0.7.0&&"`},
		{name: "bare prose flag", install: "The --version flag sets a version.",
			want: `docs/install.md:1: unrecognized --version pin "flag"`},
		{name: "bare flag at end of file", install: "--version 0.7.0\ngit --version",
			want: `docs/install.md:2: unrecognized --version pin ""`},
		{name: "published chart on continued command needs a version", install: "helm install assayd oci://ghcr.io/quinyte/charts/assayd \\\n  -n x",
			want: "docs/install.md:1: published chart oci://ghcr.io/quinyte/charts/assayd has no --version pin"},
		{name: "published chart pinned on a continuation", install: "helm install assayd oci://ghcr.io/quinyte/charts/assayd \\\n  --version 0.7.0"},
		{name: "agentgateway reference on a continuation needs its own command pin",
			install: "helm pull \\\n  oci://ghcr.io/agentgateway/charts/agentgateway-crds\nhelm pull other --version 1.8.1",
			want:    "docs/install.md:2: published chart oci://ghcr.io/agentgateway/charts/agentgateway-crds has no --version pin"},
		{name: "digest-pinned chart does not need a flag", install: "helm pull oci://ghcr.io/quinyte/charts/assayd@sha256:abc\nreleases/tag/v0.7.0"},
		{name: "tag-pinned chart does not need a flag", install: "helm pull oci://ghcr.io/quinyte/charts/assayd:0.7.0"},
		{name: "second chained chart cannot borrow the first chart's flag",
			install: "helm upgrade --install agentgateway-crds oci://ghcr.io/agentgateway/charts/agentgateway-crds --version 1.8.1 && \\\n  helm upgrade --install agentgateway oci://ghcr.io/agentgateway/charts/agentgateway",
			want:    "docs/install.md:2" + wantOwnLine},
		{name: "chained charts without flags still need separate lines",
			install: "helm pull oci://ghcr.io/quinyte/charts/assayd && helm pull oci://ghcr.io/agentgateway/charts/agentgateway && \\\n  helm pull oci://ghcr.io/agentgateway/charts/agentgateway-crds",
			want: "docs/install.md:1: put each published-chart command on its own logical line (found 3 on one)\n" +
				"docs/install.md:1: published chart oci://ghcr.io/quinyte/charts/assayd has no --version pin\n" +
				"docs/install.md:1: published chart oci://ghcr.io/agentgateway/charts/agentgateway has no --version pin\n" +
				"docs/install.md:2: published chart oci://ghcr.io/agentgateway/charts/agentgateway-crds has no --version pin"},
		{name: "tag and digest references do not count as unpinned",
			install: "helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.7.0 && helm pull oci://ghcr.io/agentgateway/charts/agentgateway:1.8.1 && helm pull oci://ghcr.io/agentgateway/charts/agentgateway-crds@sha256:abc"},
		{name: "stale agentgateway chart tag", install: "oci://ghcr.io/agentgateway/charts/agentgateway:1.5.0",
			want: "docs/install.md:1: oci://ghcr.io/agentgateway/charts/agentgateway:1.5.0: want 1.8.1"},
		{name: "current agentgateway chart tag", install: "oci://ghcr.io/agentgateway/charts/agentgateway:1.8.1"},
		{name: "unrecognized agentgateway chart tag", install: "oci://ghcr.io/agentgateway/charts/agentgateway-crds:1.8.1_rc.1",
			want: `docs/install.md:1: unrecognized release pin "oci://ghcr.io/agentgateway/charts/agentgateway-crds:1.8.1_rc.1"`},
		{name: "agentgateway", install: "helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1"},
		{name: "agentgateway default with trailing comment", install: "--version 1.8.1",
			lib: `: "${AGW_VERSION:=1.8.1}"  # agentgateway release` + "\n"},
		{name: "stale agentgateway", install: "helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.5.0",
			want: "docs/install.md:1: --version 1.5.0" + wantFlag},
		{name: "chart URL in comment", install: "helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.6.0 # oci://ghcr.io/agentgateway/charts/agentgateway",
			want: "docs/install.md:1" + wantOwnLine + "\ndocs/install.md:1: --version 0.6.0" + wantFlag},
		{name: "chart URL in description", install: `helm install assayd oci://ghcr.io/quinyte/charts/assayd --description 'oci://ghcr.io/agentgateway/charts/agentgateway' --version 0.6.0`,
			want: "docs/install.md:1" + wantOwnLine + "\ndocs/install.md:1: --version 0.6.0" + wantFlag},
		{name: "mixed commands on a continuation",
			install: "helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1 && \\\n  helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.6.0",
			want:    "docs/install.md:2" + wantOwnLine + "\ndocs/install.md:2: --version 0.6.0" + wantFlag},
		{name: "quoted fragment and suffix", install: `--version="0.7.0"-rc.1`,
			want: "docs/install.md:1: --version 0.7.0-rc.1" + wantFlag},
		{name: "quoted and continued flags", install: "--version=0.7.0\n--version '0.7.0'\n--version=\"0.7.0\"\n--version \\\n  0.7.0"},
		{name: "variable is not a literal pin", install: `--version "${VAR}"`,
			want: `docs/install.md:1: unrecognized --version pin "${VAR}"`},
		{name: "space inside quoted word is not a separator", install: `--version "0.7.0 rc.1"`,
			want: `docs/install.md:1: unrecognized --version pin "0.7.0 rc.1"`},
		{
			name:    "all pin forms at their physical lines",
			install: "--version=0.6.0\n--version \\\n  '0.6.1'\ncharts/assayd:0.7.0-rc.2+build.2\nrefs/tags/v0.7.0-rc.3 releases/tag/v1.8.1\n--version 0.7.0+build.4",
			want: "docs/install.md:1: --version 0.6.0" + wantFlag + "\n" +
				"docs/install.md:2: --version 0.6.1" + wantFlag + "\n" +
				"docs/install.md:4: charts/assayd:0.7.0-rc.2+build.2: want 0.7.0\n" +
				"docs/install.md:5: refs/tags/v0.7.0-rc.3: want 0.7.0\n" +
				"docs/install.md:5: releases/tag/v1.8.1: want 0.7.0\n" +
				"docs/install.md:6: --version 0.7.0+build.4" + wantFlag,
		},
		{name: "new release with build suffix", changelog: "## [Unreleased]\n\n## [0.8.0+build.1]\n\n## [0.7.0]\n",
			install: "--version 0.7.0\nreleases/tag/v0.7.0",
			want:    "docs/install.md:1: --version 0.7.0: want assayd 0.8.0+build.1 or agentgateway 1.8.1\ndocs/install.md:2: releases/tag/v0.7.0: want 0.8.0+build.1"},
		{name: "new prerelease", changelog: "## [0.8.0-rc.1]\n" + changelog, install: "--version 0.8.0-rc.1"},
		{name: "no release heading", changelog: "## [Unreleased]\n\n### [0.7.0]\n\n[0.7.0]: https://example.com\n",
			install: "charts/assayd:0.7.0", want: "CHANGELOG.md:1: no released version heading (want ## [X.Y.Z])"},
		{name: "missing agentgateway default", lib: "# AGW_VERSION is not set\n", install: "--version 0.7.0",
			want: "hack/lib.sh:1: no literal AGW_VERSION default"},
		{name: "ambiguous versions", changelog: "## [1.8.1]\n", install: "--version 1.8.1",
			want: "CHANGELOG.md:1: newest assayd release and hack/lib.sh AGW_VERSION both equal 1.8.1; --version check is ambiguous"},
		{name: "no pins", install: "# Installing assayd", want: "docs/install.md:1: no release pins found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.changelog == "" {
				tc.changelog = changelog
			}
			if tc.lib == "" {
				tc.lib = lib
			}
			if got := strings.Join(checkReleasePins(tc.changelog, tc.install, tc.lib), "\n"); got != tc.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

func checkReleasePins(changelog, install, lib string) []string {
	// The changelog is newest first. [Unreleased] does not match.
	heading, agw := releasedHeading.FindStringSubmatch(changelog), agwDefault.FindStringSubmatch(lib)
	if heading == nil {
		return []string{"CHANGELOG.md:1: no released version heading (want ## [X.Y.Z])"}
	}
	if agw == nil {
		return []string{"hack/lib.sh:1: no literal AGW_VERSION default"}
	}
	latest, gateway := heading[1], agw[1]
	if latest == gateway {
		return []string{fmt.Sprintf("CHANGELOG.md:1: newest assayd release and hack/lib.sh AGW_VERSION both equal %s; --version check is ambiguous", latest)}
	}

	problems := missingPublishedChartPins(install)
	pins := releasePin.FindAllStringSubmatchIndex(install, -1)
	if len(pins) == 0 && len(problems) == 0 {
		return []string{"docs/install.md:1: no release pins found"}
	}
	for _, pin := range pins {
		line := 1 + strings.Count(install[:pin[0]], "\n")
		if pin[2] >= 0 {
			ref, version := install[pin[0]:pin[1]], install[pin[2]:pin[3]]
			want := latest
			if strings.HasPrefix(ref, gatewayChartPrefix) {
				want = gateway
			}
			if !versionLiteral.MatchString(version) {
				problems = append(problems, fmt.Sprintf("docs/install.md:%d: unrecognized release pin %q", line, ref))
			} else if version != want {
				problems = append(problems, fmt.Sprintf("docs/install.md:%d: %s: want %s", line, ref, want))
			}
			continue
		}
		version := ""
		if pin[1]-pin[0] > len("--version") {
			version = pinArgument(install[pin[1]:])
		}
		if !versionLiteral.MatchString(version) {
			problems = append(problems, fmt.Sprintf("docs/install.md:%d: unrecognized --version pin %q", line, version))
		} else if version != latest && version != gateway {
			problems = append(problems, fmt.Sprintf("docs/install.md:%d: --version %s: want assayd %s or agentgateway %s", line, version, latest, gateway))
		}
	}
	return problems
}

// missingPublishedChartPins groups physical lines by trailing backslashes,
// retaining the line where each reference appears for the diagnostic.
func missingPublishedChartPins(install string) []string {
	type chartRef struct {
		line int
		ref  string
	}
	var problems []string
	var pending []chartRef
	hasVersion := false
	lines := strings.Split(install, "\n")
	for i, line := range lines {
		hasVersion = hasVersion || strings.Contains(line, "--version")
		for _, ref := range publishedChart.FindAllStringSubmatch(line, -1) {
			if ref[2] == "@" || ref[2] == ":" {
				continue
			}
			pending = append(pending, chartRef{line: i + 1, ref: ref[1]})
		}
		if i+1 < len(lines) && strings.HasSuffix(strings.TrimSuffix(line, "\r"), "\\") {
			continue
		}
		if len(pending) > 1 {
			problems = append(problems, fmt.Sprintf("docs/install.md:%d: put each published-chart command on its own logical line (found %d on one)", pending[1].line, len(pending)))
		}
		if !hasVersion {
			for _, chart := range pending {
				problems = append(problems, fmt.Sprintf("docs/install.md:%d: published chart %s has no --version pin", chart.line, chart.ref))
			}
		}
		pending = pending[:0]
		hasVersion = false
	}
	return problems
}

// pinArgument reads one literal word, joining adjacent quoted and unquoted fragments.
func pinArgument(text string) string {
	var word strings.Builder
	var quote rune
	for _, r := range text {
		if quote == 0 && strings.ContainsRune(" \t\r\n", r) {
			break
		}
		switch {
		case r == quote && quote != 0:
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		default:
			word.WriteRune(r)
		}
	}
	if quote != 0 {
		return ""
	}
	return word.String()
}
