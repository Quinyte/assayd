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
		if gitVersion == "" {
			stub = "#!/bin/sh\necho 'the server is unreachable' >&2\nexit 1\n"
		}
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
		{"an unreadable version with a minor named", "", "1.33", false},
		{"an unreadable version with no minor named", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(t, tc.server, tc.want)
			if (err == nil) != tc.ok {
				t.Fatalf("server %s, want %q: err=%v, want success=%v\n%s", tc.server, tc.want, err, tc.ok, out)
			}
			if tc.server == "" {
				if !strings.Contains(out, "could not read the server version") ||
					!strings.Contains(out, "the server is unreachable") {
					t.Errorf("the guard did not name the failed version read and its cause:\n%s", out)
				}
				return
			}
			if !strings.Contains(out, "runs Kubernetes "+tc.server) {
				t.Errorf("the guard did not print the server version %s:\n%s", tc.server, out)
			}
		})
	}
}

// The guard is only a guard if hack/e2e.sh calls it before it builds or
// installs anything. On a kind cluster that reports another minor, the run
// stops with the guard's error and never reaches the image build.
func TestE2EStopsOnAnotherMinorBeforeBuilding(t *testing.T) {
	root := repoRoot(t)
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash not found: %v", err)
	}
	dir := t.TempDir()
	built := filepath.Join(dir, "built")
	stubs := map[string]string{
		"kind": "#!/bin/sh\nexit 0\n",
		"kubectl": `#!/bin/sh
if [ "$1" = get ]; then printf '{\n  "gitVersion": "v1.35.5",\n  "major": "1"\n}\n'; fi
exit 0
`,
		"docker": "#!/bin/sh\ntouch '" + built + "'\nexit 1\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bash, filepath.Join(root, "hack", "e2e.sh"))
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "DISTRO=kind",
		"CLUSTER=assayd-floor-test", "EXPECT_SERVER_MINOR=1.33")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("hack/e2e.sh succeeded against a 1.35 server with EXPECT_SERVER_MINOR=1.33:\n%s", out)
	}
	if !strings.Contains(string(out), "expected Kubernetes 1.33.x, but the cluster runs v1.35.5") {
		t.Errorf("hack/e2e.sh did not stop on the guard's error:\n%s", out)
	}
	if _, err := os.Stat(built); err == nil {
		t.Errorf("hack/e2e.sh reached the image build before the server-minor guard:\n%s", out)
	}
}
