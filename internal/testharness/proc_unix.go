//go:build !windows

package testharness

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func configureBuildCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}

		if err != nil {
			return fmt.Errorf("kill build process group: %w", err)
		}

		return nil
	}
}
