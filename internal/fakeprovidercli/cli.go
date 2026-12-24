package fakeprovidercli

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/zigai/naja"
)

const (
	exitCodeGeneral     = 1
	exitCodeUsage       = 2
	exitCodeInterrupted = 130
	exitCodeTerminated  = 143
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"

	errTerminated = errors.New("terminated")
)

type application struct {
	stdout     io.Writer
	outputJSON bool
	jsonErrors bool
}

type detail struct {
	label string
	value string
}

type usageError struct {
	err error
}

func (e usageError) Error() string { return e.err.Error() }

func (e usageError) Unwrap() error { return e.err }

func Execute() {
	ctx, cancel := context.WithCancelCause(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)

	done := make(chan struct{})

	go func() {
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGTERM {
				cancel(errTerminated)
			} else {
				cancel(context.Canceled)
			}
		case <-done:
		}
	}()

	code := execute(ctx, os.Args[1:], os.Stdout, os.Stderr)

	signal.Stop(sigCh)
	close(done)

	if code == 0 && ctx.Err() != nil {
		if errors.Is(context.Cause(ctx), errTerminated) {
			code = exitCodeTerminated
		} else {
			code = exitCodeInterrupted
		}
	} else if code == exitCodeInterrupted && errors.Is(context.Cause(ctx), errTerminated) {
		code = exitCodeTerminated
	}

	cancel(nil)

	if code != 0 {
		os.Exit(code)
	}
}

func execute(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) int {
	app := &application{stdout: stdout, outputJSON: false, jsonErrors: hasJSONFlag(args)}
	//nolint:contextcheck // The command tree is built before ExecuteContext receives the context.
	root := app.newRootCommand()
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)

	cmd, err := root.ExecuteContextC(ctx)
	if err == nil {
		return 0
	}

	if errors.Is(err, naja.ErrSubcommandRequired) {
		_ = cmd.Help()

		return exitCodeUsage
	}

	if errors.Is(err, context.Canceled) {
		if errors.Is(context.Cause(ctx), errTerminated) {
			return exitCodeTerminated
		}

		return exitCodeInterrupted
	}

	code := exitCodeGeneral
	errCode := naja.CodeInternalError

	var usage usageError
	if _, ok := errors.AsType[*naja.UsageError](err); ok || errors.As(err, &usage) ||
		isUsageErrorMessage(err) {
		code = exitCodeUsage
		errCode = naja.CodeInvalidArgument
	}

	if err.Error() != "" {
		app.printError(stderr, errCode, err.Error())
	}

	return code
}

func isUsageErrorMessage(err error) bool {
	if err == nil {
		return false
	}

	message := err.Error()
	for _, prefix := range []string{
		"unknown flag",
		"unknown shorthand flag",
		"flag needs an argument",
		"invalid argument",
		"unknown command",
	} {
		if strings.HasPrefix(message, prefix) {
			return true
		}
	}

	return (strings.Contains(message, "accepts ") || strings.Contains(message, "requires at least")) &&
		strings.Contains(message, " arg")
}

func (app *application) printError(stderr io.Writer, errCode string, message string) {
	if app.outputJSON || app.jsonErrors {
		payload := map[string]any{"error": map[string]string{"code": errCode, "message": message}}
		if err := json.MarshalWrite(stderr, payload); err == nil {
			_, _ = fmt.Fprintln(stderr)

			return
		}
	}

	_, _ = fmt.Fprintln(stderr, message)
}

func hasJSONFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}

		if arg == "--json" || arg == "--json=true" {
			return true
		}
	}

	return false
}

func (app *application) newRootCommand() *cobra.Command {
	var showVersion bool

	root := &cobra.Command{
		Use:           "fakeprovider",
		Short:         "Serve a scripted fake model provider and launch coding-agent harnesses against it",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if showVersion {
				if app.outputJSON {
					return app.writeJSON(map[string]string{
						"version": version,
						"commit":  commit,
						"built":   date,
					})
				}

				return app.writef(
					"fakeprovider %s (commit: %s, built: %s)\n",
					version,
					commit,
					date,
				)
			}

			return naja.ErrSubcommandRequired
		},
	}
	root.PersistentFlags().
		BoolVar(&app.outputJSON, "json", false, "emit JSON (JSON Lines for streams)")
	root.PersistentFlags().Bool("help", false, "show help")
	root.Flags().BoolVarP(&showVersion, "version", "V", false, "print version")
	root.AddCommand(app.newServeCommand(), app.newStartCommand())
	naja.OrderBuiltins(root, nil)
	naja.Apply(root)

	return root
}

func (app *application) writeJSON(value any) error {
	if err := json.MarshalWrite(app.stdout, value, jsontext.WithIndent("  ")); err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}

	return app.writef("\n")
}

func (app *application) writeJSONLine(value any) error {
	if err := json.MarshalWrite(app.stdout, value); err != nil {
		return fmt.Errorf("write JSON line: %w", err)
	}

	return app.writef("\n")
}

func (app *application) writef(format string, args ...any) error {
	if _, err := fmt.Fprintf(app.stdout, format, args...); err != nil {
		return fmt.Errorf("write output: %w", err)
	}

	return nil
}

func (app *application) writeDetails(details []detail) error {
	width := 0
	for _, d := range details {
		width = max(width, len(d.label)+1)
	}

	for _, d := range details {
		if err := app.writef("%-*s  %s\n", width, d.label+":", d.value); err != nil {
			return err
		}
	}

	return nil
}

func joinCleanupError(runErr error, cleanupErr error) error {
	switch {
	case cleanupErr == nil:
		return runErr
	case runErr == nil || errors.Is(runErr, context.Canceled):
		return cleanupErr
	default:
		return errors.Join(runErr, cleanupErr)
	}
}
