//go:build !windows

package history

import "golang.org/x/sys/unix"

func readable(path string) bool {
	return unix.Faccessat(unix.AT_FDCWD, path, unix.R_OK, unix.AT_EACCESS) == nil
}
