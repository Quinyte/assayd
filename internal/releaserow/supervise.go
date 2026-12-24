// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package releaserow supervises one terminal row in the trusted launcher's scratch.
package releaserow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

const (
	rowDeadline = 60 * time.Minute
	// A cancelled row can still be inside kind create (8 minutes), then
	// inspect, remove and confirm owned nodes (up to 3m30s plus wait delays).
	cleanupGrace  = 12 * time.Minute
	forceDeadline = 30 * time.Second
)

type limits struct {
	row, grace, force time.Duration
}

// Run supervises a row in the current launcher-owned directory.
func Run(row string, rowArgs ...string) int {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "release row: determine launcher scratch directory: %v\n", err)
		return 1
	}
	return supervise(row, dir, limits{row: rowDeadline, grace: cleanupGrace, force: forceDeadline}, rowArgs...)
}

func supervise(row, dir string, limit limits, rowArgs ...string) int {
	// Register before starting the child so cancellation racing with Start
	// cannot leave an unsupervised row. No cluster command is started here.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := enableProcessTree(); err != nil {
		fmt.Fprintf(os.Stderr, "release row: cannot supervise %s before start: %v\n", row, err)
		return releasable(dir, 1)
	}
	receipt, report, err := os.Pipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "release row: create disposal channel: %v\n", err)
		return releasable(dir, 1)
	}
	defer func() { _ = receipt.Close() }()
	args := []string{row, filepath.Join(dir, "verified")}
	if row == "upgrade" {
		args = append(args, filepath.Join(dir, "baseline"))
	}
	cmd := exec.Command(filepath.Join(dir, "bin", "release-floor"), append(args, rowArgs...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "TMPDIR="+dir, disposalFDEnv+"="+strconv.Itoa(disposalFD))
	cmd.ExtraFiles = []*os.File{report}
	startErr := cmd.Start()
	// After Start the child is the only possible writer.
	_ = report.Close()
	if startErr != nil {
		fmt.Fprintf(os.Stderr, "release row: start %s: %v\n", row, startErr)
		return releasable(dir, 1)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.NewTimer(limit.row)
	defer deadline.Stop()
	var sig os.Signal
	select {
	case err := <-done:
		return finishRow(dir, row, receipt, err, false, false, limit.force)
	case sig = <-signals:
	case <-deadline.C:
		fmt.Fprintf(os.Stderr, "release row: %s reached the %s deadline\n", row, limit.row)
		sig = syscall.SIGTERM
	}

	// The executor, not its tool process groups, owns graceful cancellation.
	// Its retained kind create must settle before it inspects ownership.
	if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
		fmt.Fprintf(os.Stderr, "release row: signal %s: %v\n", row, err)
	}
	grace := time.NewTimer(limit.grace)
	defer grace.Stop()
	select {
	case err := <-done:
		return finishRow(dir, row, receipt, err, true, false, limit.force)
	case <-grace.C:
		fmt.Fprintf(os.Stderr, "release row: %s exceeded the %s cleanup grace\n", row, limit.grace)
	}

	// Stop the row first so it cannot start more tools. Its remaining
	// descendants are adopted by this supervisor, not by the ambient shell.
	bound := time.Now().Add(limit.force)
	if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		fmt.Fprintf(os.Stderr, "release row: kill %s: %v\n", row, err)
	}
	timer := time.NewTimer(time.Until(bound))
	defer timer.Stop()
	select {
	case err := <-done:
		return finishRow(dir, row, receipt, err, true, true, time.Until(bound))
	case <-timer.C:
		fmt.Fprintf(os.Stderr, "release row: could not reap %s after hard stop; local and Docker daemon-side cleanup unproven\n", row)
		return 1
	}
}

func finishRow(dir, row string, receipt *os.File, exitErr error, cancelled, forced bool, remaining time.Duration) int {
	ctx, cancel := context.WithTimeout(context.Background(), remaining)
	defer cancel()
	hadLive, err := drainProcessTree(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "release row: cannot prove local process tree reaped for %s; Docker daemon-side cleanup unproven: %v\n", row, err)
		return 1
	}
	var exit *exec.ExitError
	if forced || hadLive || (errors.As(exitErr, &exit) && exit.ExitCode() < 0) {
		fmt.Fprintln(os.Stderr, "release row: local row process tree stopped and reaped; Docker daemon-side cleanup unproven")
		return 1
	}
	deadline, _ := ctx.Deadline()
	if err := readDisposalReceipt(receipt, deadline); err != nil {
		fmt.Fprintf(os.Stderr, "release row: local row process tree stopped and reaped; Docker daemon-side cleanup unproven: %v\n", err)
		if exit != nil {
			return exit.ExitCode()
		}
		return 1
	}
	if cancelled {
		if exitErr != nil {
			fmt.Fprintf(os.Stderr, "release row: %s exit after cancellation: %v\n", row, exitErr)
		}
		return releasable(dir, 1)
	}
	if exitErr == nil {
		return releasable(dir, 0)
	}
	if exit != nil {
		return releasable(dir, exit.ExitCode())
	}
	fmt.Fprintf(os.Stderr, "release row: wait for %s: %v\n", row, exitErr)
	return 1
}

// Missing this acknowledgment makes Bash retain the private tree. After a
// row starts, both local reaping and the independent disposal receipt gate it.
func releasable(dir string, status int) int {
	if err := os.WriteFile(filepath.Join(dir, "row.releasable"), nil, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "release row: acknowledge scratch release: %v\n", err)
		return 1
	}
	return status
}
