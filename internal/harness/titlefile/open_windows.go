//go:build windows

package titlefile

import (
	"errors"
	"fmt"
	"os"
)

func openRegularFile(path string) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect title source: %w", err)
	}

	if !info.Mode().IsRegular() {
		return nil, errSourceNotRegular
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open title source: %w", err)
	}

	openedInfo, err := file.Stat()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("inspect title source: %w", err), file.Close())
	}

	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, errors.Join(errSourceNotRegular, file.Close())
	}

	return file, nil
}
