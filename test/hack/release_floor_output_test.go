// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	floorOutputLimit = 1 << 20
	floorLimitChild  = "ASSAYD_TEST_FLOOR_FILE_LIMIT_CHILD"
)

func TestPublishedFloorVerdictWriteFailure(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	buildFloorTool(t, bin, "release-operator")
	for _, row := range []string{"below-floor", "floor-install"} {
		t.Run(row, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			control, controlCalls := floorVerdictFixture(t, ctx, bin, row)
			out, err := control.Output()
			if err != nil {
				t.Fatalf("unlimited fixture: %v\n%s", err, out)
			}
			evidence, found := bytes.CutSuffix(out, []byte("PASS a3:"+row+"\n"))
			if !found || len(evidence) == 0 || len(evidence) >= floorOutputLimit {
				t.Fatalf("expected nonempty evidence before the unlimited verdict, got %q", out)
			}

			limited, limitedCalls := floorVerdictFixture(t, ctx, bin, row)
			got, stderr, err := runFloorAtOutputLimit(t, ctx, limited, len(evidence))
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
				!strings.Contains(stderr, "write PASS verdict to stdout:") || !strings.Contains(stderr, syscall.EFBIG.Error()) {
				t.Errorf("expected named PASS write failure (EFBIG, exit 1), got %v, stderr %q", err, stderr)
			}
			if bytes.Contains(got, []byte("PASS a3:")) || strings.Contains(stderr, "PASS a3:") {
				t.Errorf("failed verdict write emitted PASS: stdout %q, stderr %q", got, stderr)
			}
			// Match all evidence except the separately observed per-run kind name.
			want := bytes.ReplaceAll(evidence, floorCallCluster(t, controlCalls), floorCallCluster(t, limitedCalls))
			if !bytes.Equal(got, want) {
				t.Errorf("expected all evidence and nothing else on stdout:\n got %q\nwant %q", got, want)
			}
		})
	}
}

func floorVerdictFixture(t *testing.T, ctx context.Context, bin, row string) (*exec.Cmd, string) {
	t.Helper()
	fixture, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const scenario = "witness"
	calls := filepath.Join(fixture, "calls")
	var verified string
	if row == "floor-install" {
		verified, _ = floorInstallHandoff(t, fixture, scenario, nil)
		floorInstallStubs(t, fixture, scenario)
	} else {
		verified, _ = floorHandoff(t, fixture, scenario)
		for _, tool := range []string{"helm", "kind", "kubectl", "docker"} {
			writeFloorFile(t, filepath.Join(fixture, tool), []byte(floorToolStub), 0o700)
		}
		writeFloorFile(t, filepath.Join(fixture, "scenario"), []byte(scenario), 0o600)
		writeFloorFile(t, calls, nil, 0o600)
	}
	cmd := exec.CommandContext(ctx, filepath.Join(bin, "release-floor"), row, verified)
	cmd.Env = append(os.Environ(), "PATH="+fixture+string(os.PathListSeparator)+bin, "TMPDIR="+fixture,
		"DOCKER_HOST=unix:///fixture/docker.sock")
	return cmd, calls
}

func floorCallCluster(t *testing.T, calls string) []byte {
	t.Helper()
	log, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	for line := range bytes.Lines(log) {
		if rest, ok := bytes.CutPrefix(line, []byte("kind\tcreate\tcluster\t--name\t")); ok {
			if name, _, ok := bytes.Cut(rest, []byte("\t")); ok && len(name) != 0 {
				return name
			}
		}
	}
	t.Fatalf("fixture did not create a named cluster:\n%s", log)
	return nil
}

func runFloorAtOutputLimit(t *testing.T, ctx context.Context, cmd *exec.Cmd, evidenceBytes int) ([]byte, string, error) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	// Start near the limit so it constrains stdout without truncating the
	// fixture's much smaller call log or other files written by its children.
	offset := int64(floorOutputLimit - evidenceBytes)
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-test.run=^TestFloorFileLimitChild$", "--"}, cmd.Args...)
	child := exec.CommandContext(ctx, self, args...)
	child.Env = append(cmd.Environ(), floorLimitChild+"=1")
	var stderr bytes.Buffer
	child.Stdout, child.Stderr = file, &stderr
	runErr := child.Run()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	stdout, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return stdout, stderr.String(), runErr
}

// Limits and signal disposition apply only to this fixture subprocess. Exec
// replaces it with release-floor, preserving the limit and ignored SIGXFSZ so
// the regular-file write returns EFBIG instead of killing the CLI by signal.
func TestFloorFileLimitChild(t *testing.T) {
	if os.Getenv(floorLimitChild) != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 || len(os.Args[i+1:]) != 3 {
		t.Fatal("expected release-floor, row and verified fixture directory")
	}
	args := os.Args[i+1:]
	if !filepath.IsAbs(args[0]) || filepath.Base(args[0]) != "release-floor" ||
		(args[1] != "below-floor" && args[1] != "floor-install") {
		t.Fatal("expected absolute release-floor fixture executable and known row")
	}
	signal.Ignore(syscall.SIGXFSZ)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: floorOutputLimit, Max: floorOutputLimit}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Exec(args[0], args, os.Environ()); err != nil {
		t.Fatal(err)
	}
}
