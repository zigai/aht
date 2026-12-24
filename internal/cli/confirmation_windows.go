//go:build windows

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

func (app *application) confirmAction(
	ctx context.Context,
	in io.Reader,
	prompt string,
	correctiveFlag string,
) (bool, error) {
	if app.outputJSON {
		return false, exitCode(
			fmt.Errorf(
				"%w in --json mode; use %s to confirm non-interactively",
				errTerminalRequired,
				correctiveFlag,
			),
			exitCodeUsage,
		)
	}

	if in == nil {
		in = app.stdin
	}

	if in == nil {
		in = os.Stdin
	}

	file, isFile := in.(*os.File)
	if !isFile || !term.IsTerminal(int(file.Fd())) {
		return false, exitCode(
			fmt.Errorf(
				"%w; use %s to confirm non-interactively",
				errTerminalRequired,
				correctiveFlag,
			),
			exitCodeUsage,
		)
	}

	out := app.stderr
	if out == nil {
		out = os.Stderr
	}

	if _, err := fmt.Fprint(out, prompt); err != nil {
		return false, fmt.Errorf("writing confirmation prompt: %w", err)
	}

	return readConfirmationLine(ctx, file)
}

func readConfirmationLine(ctx context.Context, file *os.File) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, exitCode(err, exitCodeInterrupted)
	}

	type readResult struct {
		line string
		err  error
	}

	results := make(chan readResult, 1)
	go func() {
		line, err := bufio.NewReader(file).ReadString('\n')
		results <- readResult{line: line, err: err}
	}()

	select {
	case <-ctx.Done():
		return false, exitCode(context.Canceled, exitCodeInterrupted)
	case result := <-results:
		if result.err != nil {
			if errors.Is(result.err, io.EOF) {
				return false, nil
			}

			return false, fmt.Errorf("reading confirmation: %w", result.err)
		}

		ans := strings.ToLower(strings.TrimSpace(result.line))
		return ans == "y" || ans == "yes", nil
	}
}
