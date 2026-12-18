// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"
)

const (
	disposalFDEnv = "ASSAYD_FLOOR_DISPOSAL_FD"
	disposalFD    = 3 // first exec.Cmd.ExtraFiles descriptor
	disposed      = "disposed\n"
)

// DisposalReceipt opens the row's private supervisor channel, if supervised.
// It returns a nil acknowledgment for standalone runs. A supervised row may
// acknowledge only after proving no provisioning or disposal.
func DisposalReceipt() (acknowledge func() error, err error) {
	value, set := os.LookupEnv(disposalFDEnv)
	if !set {
		return nil, nil
	}
	if value != strconv.Itoa(disposalFD) {
		return nil, fmt.Errorf("invalid supervisor disposal descriptor")
	}
	// Kind, Docker, and all other tools must not inherit the receipt channel.
	syscall.CloseOnExec(disposalFD)
	pipe := os.NewFile(disposalFD, "floor disposal receipt")
	info, err := pipe.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil, fmt.Errorf("supervisor disposal descriptor is not a pipe")
	}
	return func() error {
		_, err := pipe.WriteString(disposed)
		return err
	}, nil
}

func readDisposalReceipt(pipe *os.File, deadline time.Time) error {
	if err := pipe.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("set disposal receipt deadline: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(pipe, int64(len(disposed)+1)))
	if err != nil {
		return fmt.Errorf("read disposal receipt: %w", err)
	}
	if string(data) != disposed {
		return fmt.Errorf("missing or invalid disposal receipt")
	}
	return nil
}
