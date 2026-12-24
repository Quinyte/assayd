// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Only the transport is replaced in the real-Git cases. The resolver must
// still issue the production HTTPS request with an empty home and environment.
func stubTagGit(t *testing.T, dir, tag, commit string) {
	t.Helper()
	writeReleaseFixture(t, dir, "tag", tag)
	writeReleaseFixture(t, dir, "tag.commit", commit)
	writeReleaseFixture(t, dir, "tag.calls", "")
	writeReleaseFixture(t, dir, "tag-git", `#!/bin/sh
set -eu
fixture=${0%/*}
case "${11:-}" in show-ref|cat-file) printf '%s\n' "${11}" >> "$fixture/tag.validation" ;; esac
keys=$(env | cut -d= -f1 | grep -Ev '^(PWD|SHLVL|_)$' | sort | tr '\n' ' ')
[ "$keys" = 'GIT_CEILING_DIRECTORIES GIT_CONFIG_GLOBAL GIT_CONFIG_NOSYSTEM GIT_TERMINAL_PROMPT HOME LC_ALL PATH XDG_CONFIG_HOME ' ] &&
  [ "$GIT_CONFIG_GLOBAL" = /dev/null ] && [ "$GIT_CONFIG_NOSYSTEM" = 1 ] && [ "$GIT_TERMINAL_PROMPT" = 0 ] && [ "$LC_ALL" = C ] &&
  [ "$XDG_CONFIG_HOME" = "$HOME" ] && [ "$(ls -A "$HOME")" = '' ] || exit 6
[ "$1" = -C ] && [ "$2" = "$GIT_CEILING_DIRECTORIES/repo" ] && [ "$HOME" = "$GIT_CEILING_DIRECTORIES/home" ] || exit 6
repo=$2
[ -d "$repo" ] && [ "$HOME" != "$fixture" ] || exit 6
shift 2
[ "$1 $2 $3 $4 $5 $6 $7 $8" = '-c credential.helper= -c http.followRedirects=false -c protocol.allow=never -c protocol.https.allow=always' ] || exit 6
shift 8
case "$1" in
fetch)
  [ "$#" -ge 9 ] && [ "$2 $3 $4 $5 $6 $7 $8" = '--quiet --depth=1 --no-tags --no-recurse-submodules --no-auto-maintenance --no-write-fetch-head https://github.com/Quinyte/assayd.git' ] || exit 6
  ref=${9%%:*}
  [ "$9" = "$ref:$ref" ] || exit 6
  case "$ref" in
    "refs/tags/$(cat "$fixture/tag")") commit_file="$fixture/tag.commit" ;;
    "refs/tags/$(cat "$fixture/previous-tag" 2>/dev/null || :)") commit_file="$fixture/previous.commit" ;;
    *) exit 6 ;;
  esac
  printf '%s\n' "$ref" >> "$fixture/tag.calls"
  if [ -f "$fixture/trace-tag-read" ]; then printf '%s\n' check-tag >> "$fixture/reads"; fi
  if [ -f "$fixture/hold-tag-fetch" ]; then
    touch "$fixture/entered-tag-fetch"
    while [ ! -f "$fixture/resume-tag-fetch" ]; do sleep 0.02; done
    # A still-live resolver has a valid commit to consume. A canceled
    # resolver's caller may already have removed the private repository.
    if [ -d "$repo" ]; then printf '%s' "$commit_file" > "$repo/fixture-commit"; fi
    exit 0
  fi
  if [ -f "$fixture/stall-tag-fetch" ]; then
    (trap '' TERM; sleep 16; touch "$fixture/escaped-tag-child") &
    trap '' TERM
    wait
  fi
  if [ -f "$fixture/tag.remote" ]; then
    shift 8
    exec "$(cat "$fixture/real-git")" -C "$repo" -c protocol.file.allow=always fetch --quiet --depth=1 --no-tags --no-recurse-submodules --no-auto-maintenance --no-write-fetch-head "file://$(cat "$fixture/tag.remote")" "$@"
  fi
  [ "$#" = 12 ] && [ "${10}" = "^refs/$ref" ] && [ "${11}" = "^refs/*/$ref" ] && [ "${12}" = "^refs/remotes/$ref/HEAD" ] || exit 6
  if [ ! -s "$commit_file" ]; then
    printf '%s\n' 'untrusted-fetch-stdout'
    printf '%s\n' 'untrusted-fetch-stderr' >&2
    exit 128
  fi
  printf '%s' "$commit_file" > "$repo/fixture-commit"
  ;;
init)
  [ "$*" = 'init --quiet --bare --template= --object-format=sha1' ] || exit 6
  if [ -f "$fixture/real-git" ]; then exec "$(cat "$fixture/real-git")" -C "$repo" "$@"; fi
  ;;
show-ref|cat-file)
  if [ -f "$fixture/real-git" ]; then exec "$(cat "$fixture/real-git")" -C "$repo" "$@"; fi
  commit=$(cat "$(cat "$repo/fixture-commit")")
  case "$*" in
    'show-ref --verify --hash refs/tags/'*) printf '%s\n' "$commit" ;;
    "cat-file -t $commit")
      if [ -f "$fixture/tag.raw" ]; then echo tag; else echo commit; fi ;;
    "cat-file tag $commit") cat "$fixture/tag.raw" ;;
    'cat-file -t `+otherCommit+`') echo commit ;;
    *) exit 6 ;;
  esac
  ;;
*) exit 6 ;;
esac
`)
	writeReleaseFixture(t, dir, "git", `#!/bin/sh
if [ "$*" = 'rev-parse --verify HEAD' ] && [ -n "${HEAD_COMMIT:-}" ]; then
  printf '%s\n' "$HEAD_COMMIT"; exit
fi
exec "${0%/*}/tag-git" "$@"
`)
}

func fixtureGit(t *testing.T, git, repo string, args ...string) string {
	t.Helper()
	cmd := exec.Command(git, append([]string{"-C", repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.com", "-c", "advice.nestedTag=false"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + repo, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "LC_ALL=C"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture Git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPublicTagCommitGit(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	const exact = "refs/tags/" + modernTag
	for _, tc := range []struct {
		name, ref, object, diagnostic string
		hops                          int
	}{
		{"lightweight", exact, "HEAD", "", 0},
		{"annotated", exact, "HEAD", "", 1},
		{"four annotations", exact, "HEAD", "", 4},
		{"five annotations", exact, "HEAD", "chain exceeds four objects", 5},
		{"tree", exact, "HEAD^{tree}", "does not point to a commit", 0},
		{"annotated tree", exact, "HEAD^{tree}", "does not point to a commit", 1},
		{"prefix tag", exact + "0", "HEAD", "could not resolve exact public tag", 0},
		{"same named branch", "refs/heads/" + modernTag, "HEAD", "could not resolve exact public tag", 0},
		{"DWIM branch alias", "refs/heads/" + exact, "HEAD", "could not resolve exact public tag", 0},
		{"DWIM nested tag alias", "refs/tags/" + exact, "HEAD", "could not resolve exact public tag", 0},
		{"DWIM refs alias", "refs/" + exact, "HEAD", "could not resolve exact public tag", 0},
		{"DWIM remote HEAD alias", "refs/remotes/" + exact + "/HEAD", "HEAD", "could not resolve exact public tag", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, repo, scratch := releaseFixture(t), t.TempDir(), t.TempDir()
			stubTagGit(t, dir, modernTag, "")
			writeReleaseFixture(t, dir, "real-git", git)
			writeReleaseFixture(t, dir, "tag.remote", repo)
			writeReleaseFixture(t, dir, "curl", "#!/bin/sh\ntouch \"${0%/*}/curl.called\"\nexit 22\n")
			fixtureGit(t, git, repo, "init", "--quiet", "--template=", "--object-format=sha1")
			fixtureGit(t, git, repo, "commit", "--quiet", "--allow-empty", "-m", "fixture")
			want := fixtureGit(t, git, repo, "rev-parse", "HEAD")
			object := tc.object
			for i := 0; i < tc.hops; i++ {
				name := "annotation-" + strings.Repeat("a", i)
				fixtureGit(t, git, repo, "tag", "-a", "-m", "fixture", name, object)
				object = "refs/tags/" + name
			}
			fixtureGit(t, git, repo, "update-ref", tc.ref, object)
			cmd := recordScriptCommand(dir, `source hack/release-record.sh; public_tag_commit "$TAG" "$SCRATCH"`,
				append(hostileGitEnv, "TAG="+modernTag, "SCRATCH="+scratch)...)
			var out, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &stderr
			err := cmd.Run()
			if tc.diagnostic == "" {
				if err != nil || out.String() != want+"\n" || stderr.Len() != 0 {
					t.Errorf("wanted exact Git commit %s: stdout=%q stderr=%q err=%v", want, &out, &stderr, err)
				}
			} else if err == nil || out.Len() != 0 || !strings.Contains(stderr.String(), tc.diagnostic) {
				t.Errorf("wanted refusal naming %q: stdout=%q stderr=%q err=%v", tc.diagnostic, &out, &stderr, err)
			}
			if got := readReleaseFixture(t, dir, "tag.calls"); got != exact+"\n" {
				t.Errorf("expected one Git fetch of the exact tag, got %q", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "curl.called")); !os.IsNotExist(err) {
				t.Error("tag resolver attempted REST")
			}
			if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
				t.Errorf("tag lookup left scratch: %v, %v", files, err)
			}
		})
	}
}

func cancelHeldTagFetch(t *testing.T, cmd *exec.Cmd, dir, scratch, tag string, signal syscall.Signal, holdOwnedCleanup ...bool) string {
	t.Helper()
	writeReleaseFixture(t, dir, "hold-tag-fetch", "")
	out, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	defer func() { _ = writer.Close() }()
	// Wait observes the caller's exit; fd 3 drains even descendants whose
	// stdout and stderr the lookup intentionally suppresses.
	cmd.Stdout, cmd.Stderr = writer, writer
	cmd.ExtraFiles = []*os.File{writer}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Errorf("close parent copy of output: %v", err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	resume := filepath.Join(dir, "resume-tag-fetch")
	cleanupResume := filepath.Join(dir, "owned-cleanup-resume")
	t.Cleanup(func() {
		_ = os.WriteFile(resume, nil, 0o600)
		_ = os.WriteFile(cleanupResume, nil, 0o600)
	})
	deadline := time.Now().Add(4 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "entered-tag-fetch")); err == nil {
			break
		}
		select {
		case err := <-waited:
			_ = out.SetReadDeadline(time.Now().Add(time.Second))
			log, _ := io.ReadAll(out)
			t.Fatalf("caller exited before the ref lookup: %v\n%s", err, log)
		default:
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("caller did not initiate the ref lookup")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(signal); err != nil {
		t.Fatal(err)
	}
	if len(holdOwnedCleanup) != 0 && holdOwnedCleanup[0] {
		deadline := time.Now().Add(4 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(dir, "owned-cleanup-entered")); err == nil {
				break
			}
			select {
			case err := <-waited:
				t.Fatalf("hosted step exited without waiting for owned launcher cleanup: %v", err)
			default:
			}
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatal("PID-only cancellation did not reach owned cleanup while fetch was held")
			}
			time.Sleep(10 * time.Millisecond)
		}
		second := syscall.SIGTERM
		if signal == second {
			second = syscall.SIGINT
		}
		if err := cmd.Process.Signal(second); err != nil {
			t.Fatalf("hosted step no longer waited while owned launcher cleanup was held: %v", err)
		}
		select {
		case err := <-waited:
			t.Fatalf("hosted step exited while owned cleanup was held: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		writeReleaseFixture(t, dir, "owned-cleanup-resume", "")
	}

	select {
	case err := <-waited:
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 128+int(signal) {
			t.Errorf("caller did not preserve %s cancellation: %v", signal, err)
		}
	case <-time.After(4 * time.Second):
		_ = cmd.Process.Kill()
		t.Error("caller did not exit while its current request was still held")
	}
	// A request already inside the deadline group may finish. Give it a
	// successful exit only after the caller stopped, then drain all children.
	writeReleaseFixture(t, dir, "resume-tag-fetch", "")
	if err := out.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	log, err := io.ReadAll(out)
	if err != nil {
		t.Fatalf("lookup descendants did not drain: %v\n%s", err, log)
	}
	if calls := readReleaseFixture(t, dir, "tag.calls"); calls != "refs/tags/"+tag+"\n" {
		t.Errorf("cancelled caller started a follow-on fetch: %q", calls)
	}
	if _, err := os.Stat(filepath.Join(dir, "tag.validation")); !os.IsNotExist(err) {
		t.Errorf("cancelled caller progressed to local validation: %v", err)
	}
	if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
		t.Errorf("cancelled caller left lookup scratch: %v, %v", files, err)
	}
	return string(log)
}

func TestPreflightCancelsPublicTagLookup(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(signal.String(), func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", "unused")
			scratch := t.TempDir()
			verifier, err := filepath.Abs("../../hack/release-verify.sh")
			if err != nil {
				t.Fatal(err)
			}
			writeReleaseFixture(t, dir, "record.json", expectedRecord(modernTag, `"42"`))
			cmd := recordScriptCommand(dir, `exec "$VERIFIER" preflight "$TAG" record.json`, "VERIFIER="+verifier, "TAG="+modernTag, "TMPDIR="+scratch)
			cancelHeldTagFetch(t, cmd, dir, scratch, modernTag, signal)
			if got := readReleaseFixture(t, dir, "git.calls"); got != "" {
				t.Errorf("cancelled preflight started a source Git fetch: %q", got)
			}
		})
	}
}

func TestPublicTagGitFailures(t *testing.T) {
	for _, tc := range []struct {
		name, tag, commit, diagnostic string
		setup                         func(*testing.T, string)
		fetch                         bool
	}{
		{"invalid grammar", modernTag + "/../v0.8.0", recordCommit, "invalid release tag", nil, false},
		{"missing GNU timeout", modernTag, recordCommit, "GNU coreutils timeout is required", func(t *testing.T, dir string) {
			writeReleaseFixture(t, dir, "gtimeout", "#!/bin/sh\necho 'not GNU' >&2\n")
		}, false},
		{"untrusted fetch output", modernTag, "", "could not resolve exact public tag", nil, true},
		{"invalid object ID", modernTag, "HEAD", "does not point to a commit", nil, true},
		{"declared type differs from object type", modernTag, recordCommit, "does not point to a commit", func(t *testing.T, dir string) {
			writeReleaseFixture(t, dir, "tag.raw", "object "+otherCommit+"\ntype tag\n")
		}, true},
		{"NUL in annotation header", modernTag, recordCommit, "does not point to a commit", func(t *testing.T, dir string) {
			writeReleaseFixture(t, dir, "tag.raw", "obj\x00ect "+otherCommit+"\ntype commit\n")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := releaseFixture(t)
			stubTagGit(t, dir, tc.tag, tc.commit)
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			out, stderr, err := runPublicFixture(t, dir, tc.tag, "public_tag_commit")
			if err == nil || out != "" || !strings.Contains(stderr, tc.diagnostic) || strings.Contains(stderr, "untrusted-fetch-") || strings.Contains(stderr, "not GNU") {
				t.Errorf("wanted only refusal %q, stdout=%q stderr=%q err=%v", tc.diagnostic, out, stderr, err)
			}
			if got := readReleaseFixture(t, dir, "tag.calls"); (got != "") != tc.fetch {
				t.Errorf("unexpected fetch count: %q", got)
			}
		})
	}
}

func TestPublicTagGitFetchHardDeadline(t *testing.T) {
	dir := releaseFixture(t)
	stubTagGit(t, dir, modernTag, recordCommit)
	writeReleaseFixture(t, dir, "stall-tag-fetch", "")
	start := time.Now()
	out, stderr, err := runPublicFixture(t, dir, modernTag, "public_tag_commit")
	if elapsed := time.Since(start); elapsed < 14*time.Second || elapsed > 18*time.Second || err == nil || out != "" || !strings.Contains(stderr, "could not resolve exact public tag") {
		t.Errorf("wanted a hard 15s refusal; elapsed=%s stdout=%q stderr=%q err=%v", elapsed, out, stderr, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tag.validation")); !os.IsNotExist(err) {
		t.Errorf("stalled fetch supplied an object: %v", err)
	}
	// The TERM-resistant grandchild would leave evidence at 16s if only
	// the immediate Git command were killed. Allow it time to do so.
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(filepath.Join(dir, "escaped-tag-child")); !os.IsNotExist(err) {
		t.Errorf("deadline allowed a Git descendant to outlive the fetch: %v", err)
	}
}
