//go:build windows

package observer

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func openObserverLock(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening observer lock: %w", err)
	}

	var overlapped windows.Overlapped
	if err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&overlapped,
	); err != nil {
		return nil, errors.Join(fmt.Errorf("locking observer: %w", err), file.Close())
	}

	return file, nil
}

func closeObserverLock(file *os.File) error {
	if file == nil {
		return nil
	}

	var overlapped windows.Overlapped
	unlockErr := windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
	closeErr := file.Close()

	if unlockErr != nil {
		unlockErr = fmt.Errorf("unlocking observer: %w", unlockErr)
	}

	if closeErr != nil {
		closeErr = fmt.Errorf("closing observer lock: %w", closeErr)
	}

	return errors.Join(unlockErr, closeErr)
}
