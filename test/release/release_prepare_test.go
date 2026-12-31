// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Quinyte/assayd/internal/releaseversion"
)

func TestPublishedReleasePreparationBeforePackageWrites(t *testing.T) {
	w := load(t)
	image := w.Jobs["image"]
	step, index := releaseStep(t, image, "check exact release preparation")
	_, guardIndex := releaseStep(t, image, "reject existing release")
	_, setupIndex := releaseStep(t, image, "actions/setup-go")
	_, buildIndex := releaseStep(t, image, "docker/setup-buildx-action")
	_, pushIndex := releaseStep(t, image, "push")
	if !(guardIndex < setupIndex && setupIndex < index && index < buildIndex && index < pushIndex) ||
		step.If != "" || continues(step.ContinueOnError) || step.Shell != "" ||
		image.Defaults.Run.Shell != "" || w.Defaults.Run.Shell != "" ||
		!maps.Equal(step.Env, map[string]string{"VERSION": "${{ steps.version.outputs.version }}", "GOTOOLCHAIN": "local"}) {
		t.Fatal("exact release preparation must run with ordinary Bash success semantics and exact tag before any image/package writes")
	}
	const command = "set -euo pipefail\ngo run -mod=readonly ./hack/release-pin prepare . \"v$VERSION\" \"$GITHUB_SHA\" > /dev/null"
	if strings.TrimSpace(step.Run) != command {
		t.Fatal("publisher must run the checked local preparation command against its exact tag and SHA")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	changelog := readReleaseFixture(t, root, "CHANGELOG.md")
	heading := regexp.MustCompile(`(?m)^## \[([0-9][^\]]*)\]`).FindStringSubmatch(changelog)
	if heading == nil {
		t.Fatal("missing newest release heading")
	}
	version := heading[1]
	docs := readReleaseFixture(t, root, "docs/install.md")
	supply := readReleaseFixture(t, root, "docs/supply-chain.md")
	// Actual publisher step, actual compiler and actual checkout docs, in
	// private fixture copies. A marker models the first following package write.
	// No GitHub, registry, token or network is consulted by these tests.
	for _, tc := range []struct{ name, tag, log, install, verify, want string }{
		{"exact candidate", version, changelog, docs, supply, ""},
		{"stale rc1-style docs", version, changelog, strings.ReplaceAll(docs, version, strings.TrimPrefix(releaseversion.BaselineTag, "v")), supply, "chart-pin"},
		{"stale supply-chain pin", version, changelog, docs, strings.ReplaceAll(supply, version, strings.TrimPrefix(releaseversion.BaselineTag, "v")), "image-verify"},
		{"wrong tag", version + "0", changelog, docs, supply, "newest release heading"},
		{"wrong series", "99.0.0-rc.1", strings.Replace(changelog, "## ["+version+"]", "## [99.0.0-rc.1]", 1), docs, supply, "upgrade supports"},
		{"wrong baseline", version, strings.Replace(changelog, "## ["+strings.TrimPrefix(releaseversion.BaselineTag, "v")+"]", "", 1), docs, supply, "upgrade baseline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, path := range []string{"hack/release-pin", "internal/docanchor", "internal/releaseversion"} {
				dest := filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.CopyFS(dest, os.DirFS(filepath.Join(root, path))); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{"docs", "examples"} {
				if err := os.Mkdir(filepath.Join(dir, path), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{"go.mod", "go.sum", "examples/echo-suite.yaml", "examples/echo-agent.yaml", "examples/bad-revision.yaml"} {
				writeReleaseFixture(t, dir, path, readReleaseFixture(t, root, path))
			}
			writeReleaseFixture(t, dir, "CHANGELOG.md", tc.log)
			writeReleaseFixture(t, dir, "docs/install.md", tc.install)
			writeReleaseFixture(t, dir, "docs/supply-chain.md", tc.verify)
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-e", "-c", step.Run+"\n: > would-push")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "VERSION="+tc.tag, "GITHUB_SHA="+recordCommit, "GOTOOLCHAIN=local", "GOWORK=off", "GOFLAGS=-buildvcs=false", "GOPROXY=off", "GOSUMDB=off")
			out, err := cmd.CombinedOutput()
			_, touched := os.Stat(filepath.Join(dir, "would-push"))
			if tc.want == "" {
				if err != nil || touched != nil || !strings.Contains(string(out), "exact tagged recipes and upgrade pair checked") {
					t.Fatalf("valid candidate must reach following step: %v %v\n%s", err, touched, out)
				}
			} else if err == nil || !os.IsNotExist(touched) || !strings.Contains(string(out), tc.want) {
				t.Fatalf("bad candidate must stop before package writes with %q: %v %v\n%s", tc.want, err, touched, out)
			}
		})
	}
}
