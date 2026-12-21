//go:build !windows

package broker

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// MaxSocketPathBytes is the maximum length of a Unix domain socket path
// (sizeof(sockaddr_un.sun_path) - 1 for the terminating NUL).
//
//nolint:exhaustruct_v5 // reads only the array length
const MaxSocketPathBytes = len(syscall.RawSockaddrUnix{}.Path) - 1

const privateDirAccessMask = os.FileMode(0o077)

func shortSocketDir(name string, getenv func(string) string) string {
	runtimeDir := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if isSafePrivateDir(runtimeDir) && len(filepath.Join(runtimeDir, name)) <= MaxSocketPathBytes {
		return runtimeDir
	}

	base := shortSocketBaseDir()
	userDir := filepath.Join(base, fmt.Sprintf("aht-%d", os.Getuid()))

	if len(filepath.Join(userDir, name)) <= MaxSocketPathBytes {
		return userDir
	}

	return base
}

func shortSocketBaseDir() string {
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		return "/tmp"
	}

	return os.TempDir()
}

func isSafePrivateDir(dir string) bool {
	if dir == "" || !filepath.IsAbs(dir) {
		return false
	}

	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}

	if info.Mode().Perm()&privateDirAccessMask != 0 {
		return false
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}

	uid := os.Getuid()

	return uid >= 0 && int64(stat.Uid) == int64(uid)
}
