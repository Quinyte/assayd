// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
	src, err := os.Open(cachedFloorTool(t, name))
	if err != nil {
		t.Fatalf("open built %s: %v", name, err)
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatalf("create private %s: %v", name, err)
	}
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Close()); err != nil {
		t.Fatalf("copy private %s: %v", name, err)
	}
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
