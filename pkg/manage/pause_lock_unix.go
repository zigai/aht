//go:build !windows

package manage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func withPauseStateLock(statePath string, fn func() error) error {
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, pauseStateDirMode); err != nil {
		return fmt.Errorf("create pause state directory: %w", err)
	}

	lockPath := statePath + ".lock"

	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, pauseStateFileMode)
	if err != nil {
		return fmt.Errorf("open pause state lock: %w", err)
	}
	defer func() { _ = file.Close() }()

	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}

	if err != nil {
		return fmt.Errorf("lock pause state: %w", err)
	}

	fnErr := fn()

	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	if unlockErr != nil {
		return errors.Join(fnErr, fmt.Errorf("unlock pause state: %w", unlockErr))
	}

	return fnErr
}

func syncPauseStateDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open pause state directory: %w", err)
	}

	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return fmt.Errorf("sync pause state directory: %w", err)
	}

	return nil
}
