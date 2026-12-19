//go:build windows

package terminal

import (
	"fmt"
	"os"
)

// CreateSocketDir creates a short temporary directory for a local socket. The caller owns cleanup.
func CreateSocketDir(prefix string) (string, error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", fmt.Errorf("create socket directory: %w", err)
	}

	return dir, nil
}
