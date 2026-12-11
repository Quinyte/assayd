// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ADR-0037: hack/e2e.sh's floor guard, assert_server_minor in hack/lib.sh,
// against a stub kubectl that reports a server version. The floor lane passes
// only on the minor it names, and a cluster on another minor fails before any
// test runs.
func TestAssertServerMinorRefusesAnotherMinor(t *testing.T) {
	root := repoRoot(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}
	// The API server's /version body, pretty-printed as kubectl prints it.
	run := func(t *testing.T, gitVersion, want string) (string, error) {
		t.Helper()
		dir := t.TempDir()
		stub := "#!/bin/sh\nprintf '{\\n  \"major\": \"1\",\\n  \"gitVersion\": \"" + gitVersion +
			"\",\\n  \"platform\": \"linux/amd64\"\\n}\\n'\n"
		if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bash, "-c", `source "$1"; assert_server_minor "$2"`, "bash",
			filepath.Join(root, "hack", "lib.sh"), want)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	for _, tc := range []struct {
		name, server, want string
		ok                 bool
	}{
		{"the named minor", "v1.33.13+k3s2", "1.33", true},
		{"another minor", "v1.35.5+k3s1", "1.33", false},
		{"a minor that shares the prefix", "v1.330.0", "1.33", false},
		{"no minor named", "v1.35.5+k3s1", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(t, tc.server, tc.want)
			if (err == nil) != tc.ok {
				t.Fatalf("server %s, want %q: err=%v, want success=%v\n%s", tc.server, tc.want, err, tc.ok, out)
			}
			if !strings.Contains(out, "runs Kubernetes "+tc.server) {
				t.Errorf("the guard did not print the server version %s:\n%s", tc.server, out)
			}
		})
	}
}
