//go:build windows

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

	"golang.org/x/sys/windows"

	"github.com/zigai/aht/v2/pkg/broker"
)

const staleSocketProbeTimeout = 100 * time.Millisecond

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

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, fmt.Errorf("creating broker directory: %w", err)
	}

	listener, err := new(net.ListenConfig).Listen(ctx, "unix", path)
	if err != nil && isAddrInUse(err) {
		probeCtx, cancel := context.WithTimeout(ctx, staleSocketProbeTimeout)
		connection, dialErr := new(net.Dialer).DialContext(probeCtx, "unix", path)
		cancel()

		if dialErr == nil {
			_ = connection.Close()
			return nil, nil, ErrAlreadyRunning
		}

		if !isConnRefused(dialErr) {
			return nil, nil, fmt.Errorf(
				"%w: existing broker socket probe failed: %w",
				ErrAlreadyRunning,
				dialErr,
			)
		}

		if removeErr := removeStaleSocket(path); removeErr != nil {
			return nil, nil, removeErr
		}

		listener, err = new(net.ListenConfig).Listen(ctx, "unix", path)
	}

	if err != nil {
		return nil, nil, fmt.Errorf("listening on broker socket %s: %w", path, err)
	}

	if unixListener, ok := listener.(*net.UnixListener); ok {
		unixListener.SetUnlinkOnClose(false)
	}

	boundInfo, err := os.Lstat(path)
	if err != nil {
		_ = listener.Close()
		_ = os.Remove(path)

		return nil, nil, fmt.Errorf("inspecting bound broker socket: %w", err)
	}

	return listener, boundInfo, nil
}

func isAddrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, windows.WSAEADDRINUSE)
}

func isConnRefused(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, windows.WSAECONNREFUSED) ||
		errors.Is(err, os.ErrNotExist)
}

func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}

		return fmt.Errorf("inspecting stale broker socket: %w", err)
	}

	// Only unlink Windows AF_UNIX socket reparse points; never remove ordinary
	// files, directories, or unrelated symlinks/junctions.
	if info.IsDir() || info.Mode().IsRegular() || !isAFUnixSocket(path) {
		return fmt.Errorf("%w: %s", errPathNotSocket, path)
	}

	if err := os.Remove(path); err != nil {
		return fmt.Errorf("removing stale broker socket: %w", err)
	}

	return nil
}

const ioReparseTagAFUnix = 0x80000023

func isAFUnixSocket(path string) bool {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}

	var data windows.Win32finddata
	handle, err := windows.FindFirstFile(ptr, &data)
	if err != nil {
		return false
	}
	_ = windows.FindClose(handle)

	return data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 &&
		data.Reserved0 == ioReparseTagAFUnix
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
