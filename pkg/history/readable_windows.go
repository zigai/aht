//go:build windows

package history

import "os"

func readable(path string) bool {
	entries, err := os.Open(path)
	if err != nil {
		return false
	}

	_ = entries.Close()
	return true
}
