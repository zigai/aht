//go:build windows

package history

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(info os.FileInfo) (string, string) {
	stat, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return "", ""
	}

	// Windows os.FileInfo exposes creation/last-write times but not the NTFS
	// file index without reopening by handle; use creation and last-write times
	// as the change stamp.
	return fmt.Sprintf("%d", stat.CreationTime.Nanoseconds()), fmt.Sprintf(
		"%d:%d",
		stat.LastWriteTime.Nanoseconds(),
		info.Size(),
	)
}
