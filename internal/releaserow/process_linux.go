// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func enableProcessTree() error {
	pid := os.Getpid()
	// The supervisor owns only its own descendants. Do not run as the PID
	// namespace's init or use a procfs for a different PID numbering space.
	if self, err := os.Readlink("/proc/self"); pid == 1 || err != nil || self != strconv.Itoa(pid) {
		return fmt.Errorf("requires matching Linux procfs and a supervisor other than PID 1")
	}
	if _, err := os.ReadFile("/proc/thread-self/children"); err != nil {
		return fmt.Errorf("requires Linux procfs child lists: %w", err)
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return fmt.Errorf("open Linux process handle: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.PidfdSendSignal(fd, 0, nil, 0); err != nil {
		return fmt.Errorf("check Linux process-handle signaling: %w", err)
	}
	var info unix.Siginfo
	if err := unix.Waitid(unix.P_PIDFD, fd, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT|unix.WALL, nil); !errors.Is(err, unix.ECHILD) {
		return fmt.Errorf("requires Linux waitid(P_PIDFD) ownership checks (self check returned %v)", err)
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("enable Linux child subreaper: %w", err)
	}
	return nil
}

// The direct row has already been waited for by os/exec. Its remaining
// descendants become our children as their parents exit, regardless of
// sessions/process groups. Only ECHILD proves the subtree drained: procfs
// child lists can omit living entries while a child is exiting.
func drainProcessTree(ctx context.Context) (hadLive bool, err error) {
	for {
		if err := ctx.Err(); err != nil {
			return hadLive, err
		}
		pid, err := unix.Wait4(-1, nil, unix.WNOHANG|unix.WALL, nil)
		switch {
		case errors.Is(err, unix.ECHILD):
			return hadLive, nil
		case errors.Is(err, unix.EINTR), err == nil && pid > 0:
			continue
		case err != nil:
			return hadLive, fmt.Errorf("reap adopted row children: %w", err)
		}
		hadLive = true
		if err := killAdoptedChildren(ctx); err != nil {
			return hadLive, err
		}
		select {
		case <-ctx.Done():
			return hadLive, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func killAdoptedChildren(ctx context.Context) error {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return fmt.Errorf("list supervisor threads: %w", err)
	}
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := os.ReadFile(filepath.Join("/proc/self/task", task.Name(), "children"))
		if errors.Is(err, os.ErrNotExist) {
			continue // A runtime thread can exit while listing our own tasks.
		}
		if err != nil {
			return fmt.Errorf("read supervisor's child list: %w", err)
		}
		for _, field := range strings.Fields(string(data)) {
			if err := ctx.Err(); err != nil {
				return err
			}
			pid, err := strconv.Atoi(field)
			if err != nil || pid <= 0 {
				return fmt.Errorf("invalid PID in supervisor's child list")
			}
			if err := killAdoptedChild(pid); err != nil {
				return err
			}
		}
	}
	return nil
}

func killAdoptedChild(pid int) error {
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open adopted child process handle: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	// Reestablish parentage on this fd, not just on the numeric PID from
	// procfs. A stale listing or recycled PID cannot authorize a signal.
	var info unix.Siginfo
	if err := unix.Waitid(unix.P_PIDFD, fd, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT|unix.WALL, nil); err != nil {
		if errors.Is(err, unix.ECHILD) || errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EINTR) {
			return nil
		}
		return fmt.Errorf("confirm adopted child ownership: %w", err)
	}
	if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("stop adopted child: %w", err)
	}
	return nil
}
