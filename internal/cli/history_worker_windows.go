//go:build windows

package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func detachHistoryCommand(command *exec.Cmd) error {
	command.SysProcAttr = &windows.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	return nil
}

func setHistoryPriority() error {
	handle := windows.CurrentProcess()
	if err := windows.SetPriorityClass(handle, windows.IDLE_PRIORITY_CLASS); err != nil {
		return fmt.Errorf("set history refresh priority: %w", err)
	}

	return nil
}

func lockHistoryRefresh() (*os.File, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("locate history refresh guard: %w", err)
	}

	path := filepath.Join(cache, "aht", "history-v1.sqlite.refresh.lock")
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create history refresh guard directory: %w", err)
	}

	guard, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open history refresh guard: %w", err)
	}

	var overlapped windows.Overlapped
	if err = windows.LockFileEx(
		windows.Handle(guard.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&overlapped,
	); err != nil {
		_ = guard.Close()

		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errHistoryRefreshRunning
		}

		return nil, fmt.Errorf("lock history refresh guard: %w", err)
	}

	return guard, nil
}
