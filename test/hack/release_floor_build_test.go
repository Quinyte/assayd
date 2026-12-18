// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type floorToolBuildKey struct {
	name, root, goPath, env string
}

var floorToolBuilds struct {
	sync.Mutex
	dir   string
	paths map[floorToolBuildKey]string
}

func TestMain(m *testing.M) {
	code := m.Run()
	if floorToolBuilds.dir != "" {
		if err := os.RemoveAll(floorToolBuilds.dir); err != nil {
			fmt.Fprintf(os.Stderr, "remove floor tool build cache: %v\n", err)
			os.Exit(1)
		}
	}
	os.Exit(code)
}

// buildFloorTool shares only the fixed, non-overlay builds from the same
// checkout and build environment. Overlay fixtures build separately.
func buildFloorTool(t *testing.T, dir, name string) {
	t.Helper()
	if err := copyFloorTool(t.Context(), cachedFloorTool(t, name), filepath.Join(dir, name)); err != nil {
		t.Fatalf("copy private %s: %v", name, err)
	}
}

func copyFloorTool(ctx context.Context, source, target string) (err error) {
	stage, err := os.MkdirTemp(filepath.Dir(target), ".copy-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(stage)) }()
	staged := filepath.Join(stage, "tool")
	// A parallel fork can inherit a writable FD until exec, even with
	// CLOEXEC. Only the copy subprocess may open the executable for writing.
	if out, err := exec.CommandContext(ctx, "/bin/cp", "--", source, staged).CombinedOutput(); err != nil {
		return fmt.Errorf("copy: %w\n%s", err, out)
	}
	if err := os.Chmod(staged, 0o700); err != nil {
		return err
	}
	// Publish the completed private inode without replacing an existing path.
	return os.Link(staged, target)
}

func cachedFloorTool(t *testing.T, name string) string {
	t.Helper()
	cmd := exec.Command("go", "build", "-buildvcs=false")
	cmd.Dir = repoRoot(t)
	cmd.Env = cmd.Environ()
	key := floorToolBuildKey{name: name, root: cmd.Dir, goPath: cmd.Path, env: strings.Join(cmd.Env, "\x00")}

	floorToolBuilds.Lock()
	defer floorToolBuilds.Unlock()
	if path, ok := floorToolBuilds.paths[key]; ok {
		return path
	}
	if floorToolBuilds.dir == "" {
		dir, err := os.MkdirTemp("", "assayd-floor-tools-")
		if err != nil {
			t.Fatal(err)
		}
		floorToolBuilds.dir = dir
		floorToolBuilds.paths = make(map[floorToolBuildKey]string)
	}
	dir, err := os.MkdirTemp(floorToolBuilds.dir, "build-")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	cmd.Args = append(cmd.Args, "-o", path, "./hack/"+name)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, out)
	}
	floorToolBuilds.paths[key] = path
	return path
}

func TestBuildFloorToolReusesMatchingBuilds(t *testing.T) {
	stub := t.TempDir()
	log := filepath.Join(stub, "builds")
	t.Setenv("PATH", stub+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FLOOR_BUILD_LOG", log)
	t.Setenv("GOFLAGS", "-tags=first")
	writeFloorFile(t, filepath.Join(stub, "go"), []byte(`#!/bin/sh
set -eu
printf '%s %s\n' "$5" "$GOFLAGS" >> "$FLOOR_BUILD_LOG"
printf '#!/bin/sh\necho "%s %s"\n' "$5" "$GOFLAGS" > "$4"
/bin/chmod 700 "$4"
`), 0o700)

	const floor = "release-floor"
	const first = "./hack/release-floor -tags=first\n"
	dirs := []string{t.TempDir(), t.TempDir()}
	t.Run("same profile", func(t *testing.T) {
		for _, dir := range dirs {
			t.Run("build", func(t *testing.T) {
				t.Parallel()
				buildFloorTool(t, dir, floor)
				checkFloorBuildOutput(t, filepath.Join(dir, floor), first)
			})
		}
	})

	// An in-place overwrite would also change a hard link or a symlink's
	// target. Neither an existing sibling nor a later copy may see it.
	writeFloorFile(t, filepath.Join(dirs[0], floor), []byte("changed"), 0o700)
	checkFloorBuildOutput(t, filepath.Join(dirs[1], floor), first)
	fresh := t.TempDir()
	buildFloorTool(t, fresh, floor)
	checkFloorBuildOutput(t, filepath.Join(fresh, floor), first)

	buildFloorTool(t, fresh, "release-pin")
	checkFloorBuildOutput(t, filepath.Join(fresh, "release-pin"), "./hack/release-pin -tags=first\n")
	t.Setenv("GOFLAGS", "-tags=second")
	other := t.TempDir()
	buildFloorTool(t, other, floor)
	checkFloorBuildOutput(t, filepath.Join(other, floor), "./hack/release-floor -tags=second\n")

	builds, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if want := first + "./hack/release-pin -tags=first\n./hack/release-floor -tags=second\n"; string(builds) != want {
		t.Fatalf("want exactly one build per tool and profile:\n got %q\nwant %q", builds, want)
	}
}

func TestCopyFloorToolDoesNotExposeInProgressExecutable(t *testing.T) {
	source := filepath.Join(t.TempDir(), "stream")
	if err := syscall.Mkfifo(source, 0o600); err != nil {
		t.Fatal(err)
	}
	// Open both ends so setup never waits for the copier; use a pollable FD
	// even on Darwin, where os.OpenFile does not poll FIFOs.
	fd, err := syscall.Open(source, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	writer := os.NewFile(uintptr(fd), source)
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := writer.SetWriteDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "tool")
	result := make(chan error, 1)
	go func() { result <- copyFloorTool(ctx, source, target) }()
	// More than a pipe buffer: success means the copy has started draining
	// the stream, but it cannot finish until we close the writer below.
	payload := "#!/bin/sh\necho copied\n" + strings.Repeat("# padding\n", 1<<18)
	if _, err := writer.WriteString(payload); err != nil {
		t.Errorf("feed copy: %v", err)
	} else {
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			t.Errorf("executable published before copy finished: %v", err)
		}
		// A copier that buffers the stream would leave no inode to probe
		// until EOF, making a descriptor check alone vacuous.
		checkFloorCopyDescriptors(t, dir, target)
	}
	if err := writer.Close(); err != nil {
		t.Error(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	checkFloorCopyStageRemoved(t, dir, "successful publication")
	checkFloorBuildOutput(t, target, "copied\n")
}

// Match inodes rather than paths: a staged copy with an inherited write FD
// can still hit ETXTBSY after it is moved to its final name.
func checkFloorCopyDescriptors(t *testing.T, dir, target string) {
	t.Helper()
	var staged string
	var stagedStat *syscall.Stat_t
	if err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && path != target && info.Mode().IsRegular() && info.Size() > 0 {
			staged, stagedStat = path, info.Sys().(*syscall.Stat_t)
			return filepath.SkipAll
		}
		return err
	}); err != nil {
		t.Error(err)
		return
	}
	if stagedStat == nil {
		t.Error("no nonempty staged regular file before FIFO EOF")
		return
	}

	fds, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Error(err)
		return
	}
	for _, entry := range fds {
		fd, err := strconv.Atoi(entry.Name())
		if err != nil {
			t.Error(err)
			continue
		}
		var stat syscall.Stat_t
		if err := syscall.Fstat(fd, &stat); err != nil {
			if err != syscall.EBADF { // Directory enumeration itself opens an FD.
				t.Error(err)
			}
			continue
		}
		if stat.Dev == stagedStat.Dev && stat.Ino == stagedStat.Ino {
			t.Errorf("Go process owns copy FD %d (%s), which a sibling fork could inherit", fd, staged)
		}
	}
}

func TestCopyFloorToolDoesNotReplaceExistingExecutable(t *testing.T) {
	dir := t.TempDir()
	source, target := filepath.Join(dir, "source"), filepath.Join(dir, "tool")
	writeFloorFile(t, source, []byte("#!/bin/sh\necho wrong\n"), 0o700)
	writeFloorFile(t, target, []byte("#!/bin/sh\necho original\n"), 0o700)
	if err := copyFloorTool(t.Context(), source, target); !errors.Is(err, os.ErrExist) {
		t.Errorf("copy over existing executable: got %v, want already exists", err)
	}
	checkFloorCopyStageRemoved(t, dir, "target-exists failure")
	checkFloorBuildOutput(t, target, "original\n")
}

func checkFloorCopyStageRemoved(t *testing.T, dir, after string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Errorf("staging directory remains after %s: %s", after, entry.Name())
		}
	}
}

func checkFloorBuildOutput(t *testing.T, file, want string) {
	t.Helper()
	info, err := os.Lstat(file)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("%s is not a regular executable: %s", file, info.Mode())
	}
	out, err := exec.Command(file).CombinedOutput()
	if err != nil || string(out) != want {
		t.Fatalf("execute %s: %v, got %q, want %q", file, err, out, want)
	}
}
