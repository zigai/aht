//go:build windows

package history

import "os"

func dropPageCache(_ *os.File) {}
