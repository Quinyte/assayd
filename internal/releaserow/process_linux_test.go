// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const helperMode = "ASSAYD_TEST_ROW_PROCESS"

// The test binary is also a fixture executable. Only it recognizes these
// process modes or uses accelerated limits; the launcher has no test switch.
func TestMain(m *testing.M) {
	if mode := os.Getenv(helperMode); mode != "" {
		if err := rowProcess(mode); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(88)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func rowProcess(mode string) error {
	switch mode {
	case "supervisor":
		if err := os.Setenv(helperMode, "row"); err != nil {
			return err
		}
		os.Exit(supervise("below-floor", os.Getenv("TMPDIR"), limits{time.Minute, 350 * time.Millisecond, 3 * time.Second}))
	case "foreign":
		pid, err := strconv.Atoi(os.Getenv("FIXTURE_NONCHILD_PID"))
		if err != nil {
			return err
		}
		if err := enableProcessTree(); err != nil {
			return err
		}
		return killAdoptedChild(pid)
	case "row":
		if len(os.Args) != 3 || os.Args[1] != "below-floor" || os.Args[2] != filepath.Join(os.Getenv("TMPDIR"), "verified") {
			return fmt.Errorf("wrong supervisor argv: %q", os.Args)
		}
		if err := os.WriteFile("owner-token", []byte("test-owned node\n"), 0o600); err != nil {
			return err
		}
		return fixtureChild("tool", &syscall.SysProcAttr{Setpgid: true})
	case "tool":
		return fixtureChild("leaf", &syscall.SysProcAttr{Setsid: true})
	case "leaf":
		// Publish a distinct session as well as the original tool group. The
		// test holds pidfds for all three, not a scan of ambient processes.
		ids := strings.Join([]string{os.Getenv("FIXTURE_ROW_PID"), strconv.Itoa(os.Getppid()), strconv.Itoa(os.Getpid())}, " ")
		if err := os.WriteFile("ready.tmp", []byte(ids), 0o600); err != nil {
			return err
		}
		if err := os.Rename("ready.tmp", "ready"); err != nil {
			return err
		}
		time.Sleep(30 * time.Second)
		return errors.New("fixture leaf outlived cancellation")
	}
	return fmt.Errorf("unknown process mode %q", mode)
}

func fixtureChild(mode string, attr *syscall.SysProcAttr) error {
	cmd := exec.Command("bin/release-floor")
	cmd.SysProcAttr = attr
	cmd.Env = append(os.Environ(), helperMode+"="+mode)
	if mode == "tool" {
		cmd.Env = append(cmd.Env, fmt.Sprintf("FIXTURE_ROW_PID=%d", os.Getpid()))
	}
	return cmd.Run()
}

func TestForcedStopReapsStoppedRowAndSeparateToolSessions(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"bin", "verified"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, filepath.Join(dir, "bin/release-floor")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), helperMode+"=supervisor", "TMPDIR="+dir)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	var ready []byte
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		ready, err = os.ReadFile(filepath.Join(dir, "ready"))
		if err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("supervisor exited before fixture was ready: %v\n%s", err, output.String())
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	pids := strings.Fields(string(ready))
	if len(pids) != 3 {
		t.Fatalf("bad process witness: %q, %v", ready, err)
	}
	fds := make([]int, len(pids))
	for i, value := range pids {
		pid, err := strconv.Atoi(value)
		if err != nil {
			t.Fatal(err)
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			t.Fatal(err)
		}
		fds[i] = fd
		t.Cleanup(func() {
			_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
			_ = unix.Close(fd)
		})
	}
	if err := unix.PidfdSendSignal(fds[0], unix.SIGSTOP, nil, 0); err != nil {
		t.Fatal(err)
	}
	until = time.Now().Add(time.Second)
	for {
		stat, err := os.ReadFile("/proc/" + pids[0] + "/stat")
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(string(stat)[strings.LastIndexByte(string(stat), ')')+1:], " T ") {
			break
		}
		if time.Now().After(until) {
			t.Fatal("row did not enter SIGSTOP state")
		}
		time.Sleep(time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
			t.Fatalf("forced cancellation must fail: %v\n%s", err, output.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("forced supervisor did not finish within its bound")
	}
	for i, fd := range fds {
		if err := unix.PidfdSendSignal(fd, 0, nil, 0); !errors.Is(err, unix.ESRCH) {
			t.Errorf("owned process %s was not reaped: %v", pids[i], err)
		}
	}
	if !strings.Contains(output.String(), "local row process tree stopped and reaped; Docker daemon-side cleanup unproven") {
		t.Errorf("missing distinction between local reaping and daemon cleanup:\n%s", output.String())
	}
	if data, err := os.ReadFile(filepath.Join(dir, "owner-token")); err != nil || string(data) != "test-owned node\n" {
		t.Errorf("lost ownership marker after forced termination: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "row.releasable")); !os.IsNotExist(err) {
		t.Errorf("forced termination authorized scratch deletion: %v", err)
	}
}

func TestProcessHandleMustStillBelongToSupervisor(t *testing.T) {
	peer := exec.Command("/bin/sleep", "15")
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = peer.Process.Kill()
		_ = peer.Wait()
	})
	fd, err := unix.PidfdOpen(peer.Process.Pid, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(), helperMode+"=foreign", fmt.Sprintf("FIXTURE_NONCHILD_PID=%d", peer.Process.Pid))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ownership rejection should leave a nonchild alone: %v\n%s", err, out)
	}
	// pidfd polling notices an exit even when the peer is still a zombie
	// owned by this test process; signal 0 alone would not catch that case.
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	if n, err := unix.Poll(poll, 100); err != nil || n != 0 {
		t.Errorf("nonchild process was signaled: events=%d, %v", n, err)
	}
}
