//go:build windows

package broker

import (
	"os"

	"golang.org/x/sys/windows"
)

// MaxSocketPathBytes is the maximum length of a Windows AF_UNIX socket path
// (sizeof(sockaddr_un.sun_path) - 1 for the terminating NUL).
//
//nolint:exhaustruct_v5 // reads only the array length
const MaxSocketPathBytes = len(windows.RawSockaddrUnix{}.Path) - 1

func shortSocketDir(_ string, _ func(string) string) string {
	return os.TempDir()
}
