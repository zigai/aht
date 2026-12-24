//go:build windows

package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const storeLockRetryInterval = 10 * time.Millisecond

type storeLock struct {
	file *os.File
}

func openStoreLock(ctx context.Context, path string, onContention ...func()) (*storeLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening store lock: %w", err)
	}

	var cb func()
	if len(onContention) > 0 {
		cb = onContention[0]
	}

	if err := acquireStoreLock(ctx, file, cb); err != nil {
		if closeErr := file.Close(); closeErr != nil {
			return nil, errors.Join(
				fmt.Errorf("locking store: %w", err),
				fmt.Errorf("closing store lock: %w", closeErr),
			)
		}

		return nil, fmt.Errorf("locking store: %w", err)
	}

	return &storeLock{file: file}, nil
}

func openExistingStoreLock(ctx context.Context, path string) (*storeLock, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return &storeLock{file: nil}, nil
	}

	if err != nil {
		return nil, fmt.Errorf("opening store lock: %w", err)
	}

	if err := acquireStoreLock(ctx, file, nil); err != nil {
		return nil, errors.Join(fmt.Errorf("locking store: %w", err), file.Close())
	}

	return &storeLock{file: file}, nil
}

func acquireStoreLock(ctx context.Context, file *os.File, onContention func()) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("waiting for store lock: %w", err)
		}

		err := tryLockFile(file)
		if err == nil {
			return nil
		}

		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return fmt.Errorf("acquiring file lock: %w", err)
		}

		if onContention != nil {
			onContention()
			onContention = nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for store lock: %w", ctx.Err())
		case <-time.After(storeLockRetryInterval):
		}
	}
}

func (l *storeLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}

	var overlapped windows.Overlapped
	unlockErr := windows.UnlockFileEx(windows.Handle(l.file.Fd()), 0, 1, 0, &overlapped)
	closeErr := l.file.Close()

	if unlockErr != nil {
		return fmt.Errorf("unlocking store: %w", unlockErr)
	}

	if closeErr != nil {
		return fmt.Errorf("closing store lock: %w", closeErr)
	}

	return nil
}

func openOwnerLock(path string) (*storeLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening owner lock: %w", err)
	}

	if err := tryLockFile(file); err != nil {
		closeErr := file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			if closeErr != nil {
				return nil, fmt.Errorf("closing contended owner lock: %w", closeErr)
			}

			return nil, ErrStoreOwned
		}

		return nil, errors.Join(fmt.Errorf("locking owner: %w", err), closeErr)
	}

	return &storeLock{file: file}, nil
}

func tryLockFile(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&overlapped,
	)
}
