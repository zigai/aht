//go:build windows

package claude

import (
	"errors"
	"fmt"
	"os"
)

func openRegularFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("stat title file: %w", err)
	}

	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("title file %q is not regular: %w", path, os.ErrInvalid)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open title file: %w", err)
	}

	openedInfo, err := file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}

	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, nil, errors.Join(
			fmt.Errorf("title file %q is not regular: %w", path, os.ErrInvalid),
			file.Close(),
		)
	}

	return file, openedInfo, nil
}
