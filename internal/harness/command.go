package harness

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/command"
)

// ErrCommandMissing matches errors caused by a harness executable that is not
// on PATH, such as after the harness was uninstalled.
var ErrCommandMissing = errors.New("harness executable is missing")

type commandMissingError struct{ executable string }

func (err commandMissingError) Error() string {
	return fmt.Sprintf("executable %q was not found", err.executable)
}

func (commandMissingError) Is(target error) bool {
	return target == ErrCommandMissing
}

// NewCommandMissingError returns an error matching [ErrCommandMissing] that names the
// missing executable.
func NewCommandMissingError(executable string) error {
	return commandMissingError{executable: executable}
}

// RunCommand executes a command with bounded output and a caller-specified timeout.
// It never returns a partial successful response when the output budget is exceeded.
func RunCommand(
	ctx context.Context,
	timeout time.Duration,
	outputLimit int,
	executable string,
	args ...string,
) ([]byte, error) {
	output, err := command.RunWithLimits(ctx, timeout, outputLimit, executable, nil, args...)
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail != "" {
			return nil, fmt.Errorf("%w: %s", err, detail)
		}

		return nil, fmt.Errorf("harness command: %w", err)
	}

	return output, nil
}
