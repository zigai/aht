//go:build windows

package fakeprovidercli

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
)

func (app *application) newStartCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "start <harness> [prompt]",
		Short: "Start a harness session against fakeprovider (unsupported on Windows)",
		RunE: func(_ *cobra.Command, _ []string) error {
			return fmt.Errorf(
				"fakeprovider start requires tmux and is not supported on Windows: %w",
				errors.ErrUnsupported,
			)
		},
	}
}
