//go:build windows

package manage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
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

	var overlapped windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK,
		0,
		1,
		0,
		&overlapped,
	); err != nil {
		return fmt.Errorf("lock pause state: %w", err)
	}

	fnErr := fn()

	unlockErr := windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
	if unlockErr != nil {
		return errors.Join(fnErr, fmt.Errorf("unlock pause state: %w", unlockErr))
	}

	return fnErr
}

func syncPauseStateDir(string) error {
	return nil
}
