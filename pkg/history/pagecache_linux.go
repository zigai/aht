package history

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const coldPageCacheAge = 5 * time.Minute

func dropPageCache(file *os.File) {
	if file == nil {
		return
	}

	info, err := file.Stat()
	if err != nil || time.Since(info.ModTime()) < coldPageCacheAge {
		return
	}

	_ = unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED)
}
