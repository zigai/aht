//go:build windows

package claude

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func stampTitleSource(info os.FileInfo) (titleSourceStamp, error) {
	stat, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok {
		return titleSourceStamp{}, fmt.Errorf(
			"inspect Claude transcript identity: %w",
			errors.ErrUnsupported,
		)
	}

	return titleSourceStamp{
		Device: "windows",
		Inode:  0,
		Size:   info.Size(),
		Mtime:  info.ModTime().UnixNano(),
		Ctime:  stat.CreationTime.Nanoseconds(),
	}, nil
}
