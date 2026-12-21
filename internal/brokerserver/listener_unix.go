//go:build !windows

package brokerserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zigai/aht/v2/pkg/broker"
)

const (
	staleSocketProbeTimeout = 100 * time.Millisecond
	brokerLockRetryInterval = 5 * time.Millisecond
	privateDirAccessMask    = os.FileMode(0o077)
)

var errUnsafeSocketDir = errors.New("broker socket directory has unsafe ownership or permissions")

func listenLocal(ctx context.Context, path string) (net.Listener, os.FileInfo, error) {
	if len(path) > broker.MaxSocketPathBytes {
		return nil, nil, fmt.Errorf(
			"%w: %d bytes exceeds %d-byte limit (%d-byte sockaddr_un); set %s to a shorter path",
			errSocketPathTooLong,
			len(path),
			broker.MaxSocketPathBytes,
			broker.MaxSocketPathBytes+1,
			broker.SocketPathEnv,
		)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("creating broker directory: %w", err)
	}

	if err := verifyUserSocketDir(dir); err != nil {
		return nil, nil, err
	}

	lockFile, err := acquireBrokerLock(ctx, path+".lock")
	if err != nil {
		return nil, nil, err
	}
	defer releaseBrokerLock(lockFile)

	listener, err := listenUnixOrRecoverStale(ctx, path)
	if err != nil {
		return nil, nil, err
	}

	if unixListener, ok := listener.(*net.UnixListener); ok {
		unixListener.SetUnlinkOnClose(false)
	}

	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)

		return nil, nil, fmt.Errorf("setting broker socket permissions: %w", err)
	}

	boundInfo, err := os.Lstat(path)
	if err != nil {
		_ = listener.Close()
		_ = os.Remove(path)

		return nil, nil, fmt.Errorf("inspecting bound broker socket: %w", err)
	}

	return listener, boundInfo, nil
}

func listenUnixOrRecoverStale(ctx context.Context, path string) (net.Listener, error) {
	listener, err := new(net.ListenConfig).Listen(ctx, "unix", path)
	if err == nil || !errors.Is(err, syscall.EADDRINUSE) {
		if err != nil {
			return nil, fmt.Errorf("listening on broker socket %s: %w", path, err)
		}

		return listener, nil
	}

	staleInfo, statErr := os.Lstat(path)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspecting existing broker socket: %w", statErr)
	}

	if probeErr := probeExistingSocket(ctx, path); probeErr != nil {
		return nil, probeErr
	}

	if statErr == nil {
		if removeErr := removeStaleSocket(path, staleInfo); removeErr != nil {
			return nil, removeErr
		}
	}

	listener, err = new(net.ListenConfig).Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening on broker socket %s: %w", path, err)
	}

	return listener, nil
}

func probeExistingSocket(ctx context.Context, path string) error {
	probeCtx, cancel := context.WithTimeout(ctx, staleSocketProbeTimeout)
	connection, dialErr := new(net.Dialer).DialContext(probeCtx, "unix", path)

	cancel()

	if dialErr == nil {
		_ = connection.Close()
		return ErrAlreadyRunning
	}

	if !errors.Is(dialErr, syscall.ECONNREFUSED) {
		return fmt.Errorf(
			"%w: existing broker socket probe failed: %w",
			ErrAlreadyRunning,
			dialErr,
		)
	}

	return nil
}

func acquireBrokerLock(ctx context.Context, lockPath string) (*os.File, error) {
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening broker lock %s: %w", lockPath, err)
	}

	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("waiting for broker lock: %w", err)
		}

		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("locking broker socket: %w", err)
		}

		timer := time.NewTimer(brokerLockRetryInterval)

		select {
		case <-ctx.Done():
			timer.Stop()

			_ = file.Close()

			return nil, fmt.Errorf("waiting for broker lock: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func releaseBrokerLock(file *os.File) {
	if file == nil {
		return
	}

	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_ = file.Close()
}

func removeStaleSocket(path string, staleInfo os.FileInfo) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("inspecting stale broker socket: %w", err)
	}

	if staleInfo != nil && !os.SameFile(staleInfo, info) {
		return ErrAlreadyRunning
	}

	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%w: %s", errPathNotSocket, path)
	}

	if err := os.Remove(path); err != nil {
		return fmt.Errorf("removing stale broker socket: %w", err)
	}

	return nil
}

func cleanupLocal(path string, listener net.Listener, boundInfo os.FileInfo) {
	_ = listener.Close()

	if boundInfo == nil {
		return
	}

	current, err := os.Lstat(path)
	if err == nil && os.SameFile(boundInfo, current) {
		_ = os.Remove(path)
	}
}

func verifyUserSocketDir(dir string) error {
	if filepath.Base(dir) != fmt.Sprintf("aht-%d", os.Getuid()) {
		return nil
	}

	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("inspecting broker socket directory: %w", err)
	}

	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 ||
		info.Mode().Perm()&privateDirAccessMask != 0 {
		return fmt.Errorf("%w: %s", errUnsafeSocketDir, dir)
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	uid := os.Getuid()

	if !ok || uid < 0 || int64(stat.Uid) != int64(uid) {
		return fmt.Errorf("%w: %s", errUnsafeSocketDir, dir)
	}

	return nil
}
