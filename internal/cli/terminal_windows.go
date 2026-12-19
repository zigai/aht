//go:build windows

package cli

import (
	"os"

	"golang.org/x/term"
)

func terminalWidth(w any) int {
	f, ok := w.(*os.File)
	if !ok || f == nil {
		return 0
	}

	width, _, err := term.GetSize(int(f.Fd()))
	if err != nil || width <= 0 {
		return 0
	}

	return width
}
