// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	pathA         = "## 3. Install the chart\n\n### Path A: Published chart (bring-your-own Gateway)\n\n"
	pathB         = "\n### Path B: From a checkout\n\n"
	pinMarker     = "<!-- assayd-release:chart-pin -->\n"
	pinPull       = "helm pull oci://ghcr.io/quinyte/charts/assayd --version 0.8.0-rc.1"
	legacyInstall = "helm install assayd oci://ghcr.io/quinyte/charts/assayd --version 0.7.0"
)

func bashFence(body string) string { return "```bash\n" + body + "\n```\n" }

func runVerifier(t *testing.T, dir, script string, env ...string) (string, error) {
	t.Helper()
	path, err := filepath.Abs("../../hack/release-verify.sh")
	if err != nil {
		t.Fatal(err)
	}
	env = append(releaseNotesCacheEnv(t), env...)
	return runRecordScript(t, dir, script, append(env, "VERIFIER="+path)...)
}

func TestTagInputsAndInstallPin(t *testing.T) {
	modern := pathA + pinMarker + bashFence(pinPull)
	gateway := "## 2. Install agentgateway\n\n" + bashFence("helm pull oci://ghcr.io/agentgateway/charts/agentgateway --version 1.8.1") + "\n"
	for _, tc := range []struct{ name, tag, doc, diagnostic string }{
		{"marked exact RC pin", modernTag, modern, ""},
		{"version with equals and continuation", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, " --version ", " \\\n  --version=", 1)), ""},
		{"quoted literal version", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, "0.8.0-rc.1", "'0.8.0-rc.1'", 1)), ""},
		{"continuation inside a single-quoted version", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, "0.8.0-rc.1", "'0.8.\\\n0-rc.1'", 1)), "expected one literal assayd Helm pull"},
		{"continuation inside an unquoted version", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, "0.8.0-rc.1", "0.8.\\\n0-rc.1", 1)), "expected one literal assayd Helm pull"},
		{"marked wrong pin despite exact Gateway version", modernTag, gateway + strings.Replace(modern, "0.8.0-rc.1", "1.8.1", 1), "docs/install.md:13: stale-install-pin: found 1.8.1, expected 0.8.0-rc.1"},
		{"missing marker on modern tag", modernTag, pathA + bashFence(pinPull), "missing Path A chart-pin marker"},
		{"duplicate marker hidden in example", modernTag, modern + pathB + bashFence(pinMarker+pinPull), "ambiguous chart-pin marker"},
		{"marker after Path A", modernTag, pathA + pathB + pinMarker + bashFence(pinPull), "chart-pin marker must immediately precede a root-level bash fence in Path A"},
		{"marker in HTML comment", modernTag, pathA + "<!--\n" + pinMarker + bashFence(pinPull), "chart-pin marker must immediately precede a root-level bash fence in Path A"},
		{"marker nested in quote", modernTag, pathA + "> " + pinMarker + "> ```bash\n> " + pinPull + "\n> ```\n", "chart-pin marker must immediately precede a root-level bash fence in Path A"},
		{"intervening prose", modernTag, pathA + pinMarker + "Not part of this recipe.\n\n" + bashFence(pinPull), "chart-pin marker must immediately precede a root-level bash fence in Path A"},
		{"nonadjacent fence", modernTag, pathA + pinMarker + "\n" + bashFence(pinPull), "chart-pin marker must immediately precede a root-level bash fence in Path A"},
		{"two published headings", modernTag, modern + "\n### Path A: Published chart again\n\n", "expected exactly one published Path A"},
		{"unclosed fence", modernTag, strings.TrimSuffix(modern, "```\n"), "chart-pin requires a closed bash fence"},
		{"no pull in recipe", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, "helm pull", "helm template", 1)), "expected one literal assayd Helm pull"},
		{"two commands in recipe", modernTag, pathA + pinMarker + bashFence(pinPull+"\n"+pinPull), "expected one literal assayd Helm pull"},
		{"two versions in one pull", modernTag, pathA + pinMarker + bashFence(pinPull+" --version 0.8.0-rc.1"), "expected one literal assayd Helm pull"},
		{"nonliteral version", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, "0.8.0-rc.1", `"$VERSION"`, 1)), "expected one literal assayd Helm pull"},
		{"wrong OCI repository", modernTag, pathA + pinMarker + bashFence(strings.Replace(pinPull, "/quinyte/", "/other/", 1)), "expected one literal assayd Helm pull"},
		{"correct legacy pin is diagnostic only", "v0.7.0", pathA + bashFence(legacyInstall), "legacy v0.7.0 has no executable release recipe"},
		{"legacy physical line even with correct prose and Path B", "v0.7.0", pathA + "Example: `" + legacyInstall + "`\n\n" + bashFence(strings.Replace(legacyInstall, " --version 0.7.0", " \\\n  --version=0.6.0", 1)) + pathB + bashFence(legacyInstall), "docs/install.md:8: stale-install-pin: found 0.6.0, expected 0.7.0"},
		{"legacy command only in prose and Path B", "v0.7.0", pathA + legacyInstall + "\n" + pathB + bashFence(legacyInstall), "expected one Path A assayd Helm install"},
		{"legacy command in shell data", "v0.7.0", pathA + bashFence("cat <<'EXAMPLE'\n"+legacyInstall+"\nEXAMPLE") + "\n" + bashFence(strings.Replace(legacyInstall, "0.7.0", "0.6.0", 1)), "docs/install.md:12: stale-install-pin: found 0.6.0, expected 0.7.0"},
		{"legacy version appears only in shell comment", "v0.7.0", pathA + bashFence(strings.Replace(legacyInstall, "--version 0.7.0", "# sample --version 0.6.0", 1)), "expected one literal assayd Helm install version"},
		{"legacy single-quoted split is not a stale literal", "v0.7.0", pathA + bashFence(strings.Replace(legacyInstall, "0.7.0", "'0.6.\\\n0'", 1)), "expected one literal assayd Helm install version"},
		{"multiple legacy commands", "v0.7.0", pathA + bashFence(legacyInstall) + "\n" + bashFence(legacyInstall), "expected one Path A assayd Helm install"},
		{"malformed marker does not unlock legacy fallback", "v0.7.0", pathA + "<!-- assayd-release:chart-pin-->\n" + bashFence(legacyInstall), "chart-pin marker must immediately precede a root-level bash fence in Path A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeReleaseFixture(t, dir, "install.md", tc.doc)
			got, err := runVerifier(t, dir, `source "$VERIFIER"; check_install_pin ./install.md "$TAG"`, "TAG="+tc.tag)
			if tc.diagnostic == "" {
				if err != nil {
					t.Fatalf("valid literal pin was refused: %v\n%s", err, got)
				}
			} else if err == nil || !strings.Contains(got, tc.diagnostic) {
				t.Fatalf("wanted refusal naming %q, got %v\n%s", tc.diagnostic, err, got)
			}
		})
	}

	for _, tc := range []struct {
		name, tag, commit, ref, fetched, tree, diagnostic string
		gitCalls                                          string
	}{
		{"load exact blobs without checkout", modernTag, recordCommit, recordCommit, recordCommit, "file", "", "init fetch rev-parse ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree cat-file "},
		{"legacy fetches only the diagnostic guide", "v0.7.0", recordCommit, recordCommit, recordCommit, "file", "", "init fetch rev-parse ls-tree cat-file "},
		{"supply chain symlink cannot supply docs", modernTag, recordCommit, recordCommit, recordCommit, "supply-symlink", "docs/supply-chain.md is not a regular tracked file", "init fetch rev-parse ls-tree cat-file ls-tree "},
		{"suite symlink cannot supply a fixture", modernTag, recordCommit, recordCommit, recordCommit, "suite-symlink", "examples/echo-suite.yaml is not a regular tracked file", "init fetch rev-parse ls-tree cat-file ls-tree cat-file ls-tree "},
		{"agent directory cannot supply a fixture", modernTag, recordCommit, recordCommit, recordCommit, "agent-directory", "examples/echo-agent.yaml is not a regular tracked file", "init fetch rev-parse ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree "},
		{"missing suite cannot fall back to checkout", modernTag, recordCommit, recordCommit, recordCommit, "suite-absent", "examples/echo-suite.yaml is not a regular tracked file", "init fetch rev-parse ls-tree cat-file ls-tree cat-file ls-tree "},
		{"bad tag refused before public reads", "v0.8.0-rc.01", recordCommit, recordCommit, recordCommit, "file", "invalid tagged inputs", ""},
		{"bad commit refused before public reads", modernTag, "HEAD", recordCommit, recordCommit, "file", "invalid tagged inputs", ""},
		{"moved tag refused before Git fetch", modernTag, recordCommit, otherCommit, recordCommit, "file", "tag-commit-mismatch", ""},
		{"wrong fetched commit cannot supply docs", modernTag, recordCommit, recordCommit, otherCommit, "file", "fetched-commit-mismatch", "init fetch rev-parse "},
		{"executable tracked blob still loads as non executable data", modernTag, recordCommit, recordCommit, recordCommit, "executable", "", "init fetch rev-parse ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree cat-file ls-tree cat-file "},
		{"install symlink cannot supply docs", modernTag, recordCommit, recordCommit, recordCommit, "symlink", "docs/install.md is not a regular tracked file", "init fetch rev-parse ls-tree "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, tc.tag, tc.ref, tc.fetched, tc.tree, modern)
			got, err := runVerifier(t, dir, `source "$VERIFIER"; load_tagged_inputs "$TAG" "$COMMIT" "$PWD/target"`, append(hostileGitEnv, "TAG="+tc.tag, "COMMIT="+tc.commit)...)
			if tc.diagnostic == "" {
				if err != nil || readReleaseFixture(t, dir, "target/docs/install.md") != modern {
					t.Fatalf("exact input not materialized: %v\n%s", err, got)
				}
				if tc.tag != "v0.7.0" && readReleaseFixture(t, dir, "target/docs/supply-chain.md") != completeSupplyRecipes() {
					t.Fatal("supply-chain recipe did not come from the exact input")
				}
				for _, path := range []string{echoSuite, echoAgent, badRevision} {
					if tc.tag == "v0.7.0" {
						if _, err := os.Stat(filepath.Join(dir, "target", path)); !os.IsNotExist(err) {
							t.Fatalf("legacy loaded a modern fixture %s: %v", path, err)
						}
					} else if readReleaseFixture(t, dir, "target/"+path) != readReleaseFixture(t, "../..", path) {
						t.Fatalf("%s did not come from the exact commit's blob", path)
					}
				}
				info, err := os.Stat(filepath.Join(dir, "target/docs/install.md"))
				if err != nil || info.Mode().Perm()&0o111 != 0 {
					t.Fatalf("materialized Markdown is not plain non-executable data: %v, %v", info, err)
				}
			} else {
				if err == nil || !strings.Contains(got, tc.diagnostic) {
					t.Fatalf("wanted refusal naming %q, got %v\n%s", tc.diagnostic, err, got)
				}
				if _, err := os.Stat(filepath.Join(dir, "target")); !os.IsNotExist(err) {
					t.Fatalf("failed source selection left target inputs: %v", err)
				}
			}
			if got := readReleaseFixture(t, dir, "git.calls"); got != tc.gitCalls {
				t.Errorf("Git calls=%q, want %q", got, tc.gitCalls)
			}
			if tc.gitCalls == "" && !strings.Contains(tc.diagnostic, "mismatch") {
				if _, err := os.Stat(filepath.Join(dir, "curl.calls")); !os.IsNotExist(err) {
					t.Errorf("invalid input wasn't rejected locally: %v", err)
				}
			}
		})
	}
}

const (
	changelogBlob = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	echoSuiteBlob = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	echoAgentBlob = "cccccccccccccccccccccccccccccccccccccccc"
	candidateBlob = "dddddddddddddddddddddddddddddddddddddddd"
)

var hostileGitEnv = []string{
	"GH_TOKEN=sentinel", "GITHUB_TOKEN=sentinel", "HTTPS_PROXY=http://sentinel.invalid",
	"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=!echo sentinel",
	"GIT_ASKPASS=/sentinel", "GIT_SSL_NO_VERIFY=1",
}

func verifyGitFixture(t *testing.T, tag, ref, fetched, tree, doc string) string {
	t.Helper()
	dir := t.TempDir()
	stubPublicREST(t, dir, tag)
	stubTagGit(t, dir, tag, ref)
	writeReleaseFixture(t, dir, "source.commit", fetched)
	writeReleaseFixture(t, dir, "source.doc", doc)
	writeReleaseFixture(t, dir, "git.calls", "")
	mode := "100644"
	switch tree {
	case "symlink":
		mode = "120000"
	case "executable":
		mode = "100755"
	}
	writeReleaseFixture(t, dir, "source.tree", fmt.Sprintf("%s blob %s\tdocs/install.md\n", mode, otherCommit))
	supplyMode := "100644"
	if tree == "supply-symlink" {
		supplyMode = "120000"
	}
	writeReleaseFixture(t, dir, "supply.tree", fmt.Sprintf("%s blob %s\tdocs/supply-chain.md\n", supplyMode, recordCommit))
	writeReleaseFixture(t, dir, "supply.doc", completeSupplyRecipes())
	suiteMode, suiteKind, agentMode, agentKind := "100644", "blob", "100644", "blob"
	if tree == "suite-symlink" {
		suiteMode = "120000"
	}
	if tree == "agent-directory" {
		agentMode, agentKind = "040000", "tree"
	}
	suiteTree := fmt.Sprintf("%s %s %s\t%s\n", suiteMode, suiteKind, echoSuiteBlob, echoSuite)
	if tree == "suite-absent" {
		suiteTree = ""
	}
	writeReleaseFixture(t, dir, "echo-suite.tree", suiteTree)
	writeReleaseFixture(t, dir, "echo-agent.tree", fmt.Sprintf("%s %s %s\t%s\n", agentMode, agentKind, echoAgentBlob, echoAgent))
	writeReleaseFixture(t, dir, "echo-suite.doc", readReleaseFixture(t, "../..", echoSuite))
	writeReleaseFixture(t, dir, "echo-agent.doc", readReleaseFixture(t, "../..", echoAgent))
	candidateMode := "100644"
	if tree == "candidate-symlink" {
		candidateMode = "120000"
	}
	candidateTree := fmt.Sprintf("%s blob %s\t%s\n", candidateMode, candidateBlob, badRevision)
	if tree == "candidate-absent" {
		candidateTree = ""
	}
	writeReleaseFixture(t, dir, "bad-revision.tree", candidateTree)
	writeReleaseFixture(t, dir, "bad-revision.doc", readReleaseFixture(t, "../..", badRevision))
	writeReleaseFixture(t, dir, "git", `#!/bin/sh
set -eu
fixture=$(dirname "$0")
case "${2:-}" in */tag-lookup/repo) exec "$fixture/tag-git" "$@" ;; esac
keys=$(env | cut -d= -f1 | grep -Ev '^(PWD|SHLVL|_)$' | sort | tr '\n' ' ')
[ "$keys" = 'GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_TERMINAL_PROMPT HOME LC_ALL PATH XDG_CONFIG_HOME ' ] &&
  [ "$GIT_CONFIG_GLOBAL" = /dev/null ] && [ "$GIT_CONFIG_NOSYSTEM" = 1 ] && [ "$GIT_TERMINAL_PROMPT" = 0 ] &&
  [ "$HOME" != "$fixture" ] && [ "$XDG_CONFIG_HOME" = "$HOME" ] && [ "$(ls -A "$HOME")" = '' ] || {
    echo 'Git inherited launcher configuration or credentials' >&2; exit 6;
  }
[ "$1" = '-C' ] && [ "$2" != "$fixture" ] && [ -d "$2" ] || exit 6
shift 2
[ "$1 $2 $3 $4 $5 $6 $7 $8" = '-c credential.helper= -c http.followRedirects=false -c protocol.allow=never -c protocol.https.allow=always' ] || exit 6
shift 8
printf '%s ' "$1" >> "$fixture/git.calls"
case "$*" in
'init --quiet --bare --template=') ;;
'fetch --quiet --depth=1 --no-tags --no-recurse-submodules --no-auto-maintenance https://github.com/Quinyte/assayd.git `+recordCommit+`')
  if [ -f "$fixture/stall-fetch" ]; then
    trap '' TERM
    sleep 20 & wait
  elif [ -f "$fixture/kill-fetch-early" ]; then
    sh -c 'kill -KILL "$1"' _ "$$"
  fi ;;
'rev-parse --verify FETCH_HEAD^{commit}') cat "$fixture/source.commit" ;;
'ls-tree --full-tree `+recordCommit+` -- docs/install.md') cat "$fixture/source.tree" ;;
'ls-tree --full-tree `+recordCommit+` -- docs/supply-chain.md') cat "$fixture/supply.tree" ;;
'ls-tree --full-tree `+recordCommit+` -- `+echoSuite+`') cat "$fixture/echo-suite.tree" ;;
'ls-tree --full-tree `+recordCommit+` -- `+echoAgent+`') cat "$fixture/echo-agent.tree" ;;
'cat-file blob `+echoSuiteBlob+`') cat "$fixture/echo-suite.doc" ;;
'cat-file blob `+echoAgentBlob+`') cat "$fixture/echo-agent.doc" ;;
'ls-tree --full-tree `+recordCommit+` -- `+badRevision+`') cat "$fixture/bad-revision.tree" ;;
'cat-file blob `+candidateBlob+`') cat "$fixture/bad-revision.doc" ;;
'ls-tree --full-tree `+recordCommit+` -- CHANGELOG.md') cat "$fixture/changelog.tree" ;;
'cat-file blob `+changelogBlob+`') cat "$fixture/changelog.doc" ;;
'cat-file blob `+otherCommit+`') cat "$fixture/source.doc" ;;
'cat-file blob `+recordCommit+`') cat "$fixture/supply.doc" ;;
*) echo 'unexpected Git command' >&2; exit 6 ;;
esac
`)
	return dir
}

func TestTaggedFetchHasHardDeadline(t *testing.T) {
	deadline, err := exec.LookPath("gtimeout")
	if err != nil {
		deadline, err = exec.LookPath("timeout")
		if err != nil {
			t.Fatal("GNU coreutils timeout is required by the verifier test")
		}
	}
	// GNU timeout reports either its invocation path or its basename.
	timerSignal := regexp.MustCompile(`(?m)^(?:` + regexp.QuoteMeta(deadline) + `|` +
		regexp.QuoteMeta(filepath.Base(deadline)) + `): sending signal KILL to command 'git'$`)
	for _, tc := range []struct {
		name, fixture string
		timerFires    bool
	}{
		{"stall", "stall-fetch", true},
		{"early external kill", "kill-fetch-early", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", pathA+pinMarker+bashFence(pinPull))
			writeReleaseFixture(t, dir, tc.fixture, "")
			writeReleaseFixture(t, dir, "real-timeout", deadline)
			writeReleaseFixture(t, dir, "gtimeout", `#!/bin/sh
set -eu
fixture=$(dirname "$0")
if [ "$1" = --verbose ]; then
  printf '%s\n' "$@" > "$fixture/timeout.args"
fi
exec "$(cat "$fixture/real-timeout")" "$@"
`)
			start := time.Now()
			got, err := runVerifier(t, dir, `source "$VERIFIER"; load_tagged_inputs "$TAG" "$COMMIT" "$PWD/target"`, "TAG="+modernTag, "COMMIT="+recordCommit)
			elapsed := time.Since(start)
			t.Logf("fetch ended after %s: %v\n%s", elapsed, err, got)
			if err == nil || !strings.Contains(got, "fetch was killed (exit 137; cause unconfirmed)") || strings.Contains(got, "15s deadline") {
				t.Errorf("exit 137 must refuse without attributing its cause, got %v\n%s", err, got)
			}
			if timerSignal.MatchString(got) != tc.timerFires || (!tc.timerFires && strings.Contains(got, "sending signal")) {
				t.Errorf("wanted timer KILL witness=%t, got\n%s", tc.timerFires, got)
			}
			if tc.timerFires && (elapsed < 14*time.Second || elapsed > 19*time.Second) {
				t.Errorf("stalled fetch should hit the 15s hard deadline, took %s", elapsed)
			}
			if _, err := os.Stat(filepath.Join(dir, "target")); !os.IsNotExist(err) {
				t.Errorf("killed fetch supplied tagged inputs: %v", err)
			}
			if calls := readReleaseFixture(t, dir, "git.calls"); calls != "init fetch " {
				t.Errorf("killed fetch should not reach verification, Git calls: %q", calls)
			}
			if args := readReleaseFixture(t, dir, "timeout.args"); !strings.HasPrefix(args, "--verbose\n--signal=KILL\n15s\ngit\n") {
				t.Errorf("unexpected timeout args:\n%s", args)
			}
		})
	}
}

func TestTaggedFetchRequiresGNUDeadline(t *testing.T) {
	dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", "install guide")
	// Reject the source timer after the independent public tag lookup.
	deadline, err := exec.LookPath("gtimeout")
	if err != nil {
		deadline, err = exec.LookPath("timeout")
		if err != nil {
			t.Fatal(err)
		}
	}
	writeReleaseFixture(t, dir, "gtimeout", `#!/bin/sh
if [ "$1" = --version ] && [ -f "${0%/*}/tag.validation" ]; then
  printf '%s\n' 'incompatible timeout'; exit
fi
exec "`+deadline+`" "$@"
`)
	got, err := runVerifier(t, dir, `source "$VERIFIER"; load_tagged_inputs "$TAG" "$COMMIT" "$PWD/target"`, "TAG="+modernTag, "COMMIT="+recordCommit)
	if err == nil || !strings.Contains(got, "GNU coreutils timeout is required") {
		t.Errorf("without a compatible deadline the Git fetch must not start, got %v\n%s", err, got)
	}
	if calls := readReleaseFixture(t, dir, "git.calls"); calls != "init " {
		t.Errorf("Git fetch attempted without a compatible deadline: %q", calls)
	}
}

func TestReleaseParserOfflineEnvironment(t *testing.T) {
	dir := t.TempDir()
	got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_verify_offline env`,
		"GITHUB_TOKEN=sentinel", "HTTPS_PROXY=http://sentinel.invalid", "GOPRIVATE=github.com/yuin/goldmark",
		"GOENV=/sentinel", "GOAUTH=netrc", "GOFLAGS=-toolexec=/sentinel", "GOPROXY=direct",
		"GONOPROXY=*", "GOVCS=*:all", "GOSUMDB=sentinel", "GOTOOLCHAIN=auto", "GOWORK=/sentinel")
	if err != nil {
		t.Fatalf("offline environment rejected installed or cached Go: %v\n%s", err, got)
	}
	actual := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		key, value, _ := strings.Cut(line, "=")
		actual[key] = value
	}
	for key, want := range map[string]string{
		"GOENV": "off", "GOAUTH": "off", "GOFLAGS": "-buildvcs=false", "GOPROXY": "off", "GONOPROXY": "none",
		"GOVCS": "*:off", "GOSUMDB": "off", "GOTOOLCHAIN": "local", "GOWORK": "off",
	} {
		if actual[key] != want {
			t.Errorf("%s=%q in offline parser, want %q", key, actual[key], want)
		}
	}
	for _, key := range []string{"GITHUB_TOKEN", "HTTPS_PROXY", "GOPRIVATE"} {
		if _, ok := actual[key]; ok {
			t.Errorf("offline parser inherited %s", key)
		}
	}
}

func TestReleaseParserRejectsWrongGoToolchain(t *testing.T) {
	dir := t.TempDir()
	pin := readReleaseFixture(t, "../..", "go.mod")
	_, pin, _ = strings.Cut(pin, "\ntoolchain ")
	pin, _, _ = strings.Cut(pin, "\n")
	if pin == "" {
		t.Fatal("verifier checkout has no toolchain pin")
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "go", "#!/bin/sh\nprintf '%s\\n' '"+fmt.Sprintf(`{"GOVERSION":%q,"GOROOT":%q}`, pin, dir)+"'\n")
	writeReleaseFixture(t, dir, "bin/go", "#!/bin/sh\nprintf '%s\\n' go0.0.0\n")
	got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_verify_offline true`)
	if err == nil || !strings.Contains(got, "Go toolchain mismatch: found go0.0.0, expected "+pin) {
		t.Fatalf("discovered Go location was accepted without matching its actual version: %v\n%s", err, got)
	}
}

func TestReleaseParsersFailOfflineWithColdModuleCache(t *testing.T) {
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, script string }{
		{"install pin", `source "$VERIFIER"; check_install_pin ./install.md "$TAG"`},
		{"public release notes", `bash "$VERIFIER" preflight "$TAG"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			stubPublicREST(t, dir, modernTag)
			body := "```assayd-release-record-v1\n" + expectedRecord(modernTag, `"42"`) + "\n```\n"
			writePublicResponse(t, dir, "release", 200, fmt.Sprintf(`{"tag_name":%q,"draft":false,"prerelease":true,"body":%q}`, modernTag, body))
			stubTagGit(t, dir, modernTag, recordCommit)
			writeReleaseFixture(t, dir, "install.md", pathA+pinMarker+bashFence(pinPull))
			writeReleaseFixture(t, dir, "git", `#!/bin/sh
case "${2:-}" in */tag-lookup/repo) exec "${0%/*}/tag-git" "$@" ;; esac
printf 'Git must not run for an offline parser\n' >> "$(dirname "$0")/git.calls"
exit 6
`)
			writeReleaseFixture(t, dir, "poisoned-go-env", "GOPRIVATE=github.com/yuin/goldmark\nGOVCS=*:all\n")
			if err := os.Symlink(filepath.Join(strings.TrimSpace(string(root)), "bin/go"), filepath.Join(dir, "go")); err != nil {
				t.Fatal(err)
			}
			got, err := runVerifier(t, dir, tc.script, "TAG="+modernTag, "GOMODCACHE="+t.TempDir(),
				"GOENV="+filepath.Join(dir, "poisoned-go-env"), "GOFLAGS=-toolexec=/sentinel", "GOTOOLCHAIN=auto",
				"GOPRIVATE=github.com/yuin/goldmark", "GONOPROXY=github.com/yuin/goldmark", "GOVCS=*:all", "GH_TOKEN=sentinel")
			if err == nil || !strings.Contains(got, "module lookup disabled by GOPROXY=off") || strings.Contains(got, "OCI verification") {
				t.Errorf("cold offline parser should fail for a missing cached module, got %v\n%s", err, got)
			}
			if _, err := os.Stat(filepath.Join(dir, "git.calls")); !os.IsNotExist(err) {
				t.Errorf("offline parser invoked Git: %v", err)
			}
		})
	}
}

func TestReleasePreflightRefusesInvalidInputsBeforeOCI(t *testing.T) {
	for _, tc := range []struct{ name, doc, record, diagnostic string }{
		{"stale pin stops before OCI", strings.Replace(completeInstallRecipes(t), pinPull, strings.Replace(pinPull, "0.8.0-rc.1", "0.6.0", 1), 1), expectedRecord(modernTag, `"42"`), "stale-install-pin"},
		{"mismatched record tag", pathA + pinMarker + bashFence(pinPull), expectedRecord("v0.8.0", `"42"`), "invalid release record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", tc.doc)
			ociFixture(t, dir, "success")
			writeReleaseFixture(t, dir, "input.json", tc.record)
			got, err := runVerifier(t, dir, `bash "$VERIFIER" preflight "$TAG" input.json`, "TAG="+modernTag)
			if err == nil || !strings.Contains(got, tc.diagnostic) {
				t.Fatalf("wanted preflight to refuse with %q, got %v\n%s", tc.diagnostic, err, got)
			}
			if calls := readReleaseFixture(t, dir, "oci.calls"); calls != "" {
				t.Errorf("invalid inputs reached OCI operations: %q", calls)
			}
		})
	}
}
