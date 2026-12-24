//go:build !windows

package titlefile

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func openRegularFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, errSourceNotRegular
		}

		return nil, fmt.Errorf("open title source: %w", err)
	}

	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("inspect title source: %w", err), file.Close())
	}

	if !info.Mode().IsRegular() {
		return nil, errors.Join(errSourceNotRegular, file.Close())
	}

	return file, nil
}
