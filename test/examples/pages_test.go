// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package examples

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every file and folder in examples/ has a row in the front page's table, so an
// example added without one is not left for a reader to find by accident.
func TestFrontPageListsEveryExample(t *testing.T) {
	page := string(readFile(t, "README.md"))
	// Git's list, not the directory's: examples/my-agent/README.md has a reader
	// copy that folder to one of their own.
	cmd := exec.Command("git", "ls-files")
	cmd.Dir = examplesDir(t)
	files, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, file := range strings.Fields(string(files)) {
		name, _, isDir := strings.Cut(file, "/")
		if isDir {
			name += "/"
		}
		if name != "README.md" {
			names = append(names, name)
		}
	}
	names = slices.Compact(names)
	if len(names) == 0 {
		t.Fatal("git lists no examples")
	}
	for _, name := range names {
		target := name
		if strings.HasSuffix(name, "/") {
			target = name + "README.md"
		}
		if row := "\n| [`" + name + "`](" + target + ") | "; !strings.Contains(page, row) {
			t.Errorf("examples/README.md has no row for %s; want one that starts %q", name, strings.TrimSpace(row))
		}
	}
}

// `says` holds the page to a command that the script then runs in its own way:
// in the background, or with the quickstart's cluster standing in for the
// reader's.
var ran = regexp.MustCompile(`(?m)^(?:follow 0|follow_with_key|setting|says) (?:'([^'\n]*)'|"([^\n]*)")$`)

// Every command block on the front page, the echo page and the page about tools
// holds only commands CI runs, so none can come to give one nobody has tried.
// hack/examples-test.sh holds the other direction: it runs only what is on a
// page. Neither checks that the script keeps the page's order.
func TestEveryCommandOnThePagesIsRun(t *testing.T) {
	script, err := os.ReadFile(filepath.Join(repoRoot(t), "hack", "examples-test.sh"))
	if err != nil {
		t.Fatal(err)
	}
	workflow, err := os.ReadFile(filepath.Join(repoRoot(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, job, found := strings.Cut(string(workflow), "\n  quickstart:\n")
	if !found {
		t.Fatal("ci.yml has no quickstart job")
	}

	run := map[string]bool{}
	for _, line := range strings.Split(job, "\n") {
		run[strings.TrimPrefix(strings.TrimSpace(line), "run: ")] = true
	}
	if !run["./hack/examples-test.sh"] {
		t.Fatal("CI's quickstart job does not run hack/examples-test.sh")
	}
	for _, m := range ran.FindAllStringSubmatch(string(script), -1) {
		run[m[1]+strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`).Replace(m[2])] = true
	}

	for _, name := range []string{"README.md", "echo.md", "google-adk/README.md"} {
		commands := 0
		bash := false
		for _, line := range strings.Split(string(readFile(t, name)), "\n") {
			switch {
			case strings.Contains(line, "```"):
				if !slices.Contains([]string{"```bash", "```text", "```yaml", "```"}, line) {
					t.Errorf("examples/%s has a code block this test cannot read: %q", name, line)
				}
				bash = line == "```bash"
			case bash:
				commands++
				if !run[line] {
					t.Errorf("examples/%s gives a command that neither hack/examples-test.sh nor CI's quickstart job runs: %s", name, line)
				}
			}
		}
		if commands == 0 {
			t.Errorf("found no commands in examples/%s", name)
		}
	}
}
