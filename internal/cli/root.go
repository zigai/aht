package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/zigai/naja"

	"github.com/zigai/strata"

	"github.com/zigai/aht/v2/internal/config"
	"github.com/zigai/aht/v2/internal/logview"

	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/internal/service"

	"github.com/zigai/aht/v2/pkg/client"

	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	registryIDShortLength   = 8
	listCommandName         = "list"
	statusCommandName       = "status"
	installCommandName      = "install"
	sigpipeExitCode         = 141
	exitCodeGeneral         = 1
	exitCodeUsage           = 2
	exitCodeInterrupted     = 130
	exitCodeTerminated      = 143
	integrationsCommandName = "integrations"
	trackerCommandName      = "tracker"
	stateCommandName        = "state"
	hookCommandName         = "hook"
	hoursPerDay             = 24
	jsonIndent              = "  "
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
	dirty   = ""

	errUnknownCommand       = errors.New("unknown command")
	errUnknownHelpShorthand = errors.New("unknown shorthand flag: 'h' in -h")
	errSilentUsage          = errors.New("")
	errTerminated           = errors.New("terminated")
)

type application struct {
	//exhaustruct:optional
	storePath string
	//exhaustruct:optional
	configPath string
	//exhaustruct:optional
	noConfig bool
	//exhaustruct:optional
	cfgLoaded bool
	//exhaustruct:optional
	cfg config.Config
	//exhaustruct:optional
	cfgMeta *strata.Metadata
	//exhaustruct:optional
	resolvedConfigPath string
	//exhaustruct:optional
	cfgErr error
	//exhaustruct:optional
	outputJSON bool
	//exhaustruct:optional
	jsonErrors bool
	//exhaustruct:optional
	allowCleanSignalStop bool
	//exhaustruct:optional
	journalRunner logview.Runner
	//exhaustruct:optional
	logLocation *service.LogLocation
	//exhaustruct:optional
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
}

type exitCodeError struct {
	err  error
	code int
}

func (e *exitCodeError) Error() string {
	return e.err.Error()
}

func (e *exitCodeError) Unwrap() error {
	return e.err
}

func (e *exitCodeError) ExitCode() int {
	return e.code
}

func Execute() {
	ctx, cancel := context.WithCancelCause(context.Background())
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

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

	args := os.Args[1:]
	app := &application{
		stdin:      os.Stdin,
		stdout:     os.Stdout,
		stderr:     os.Stderr,
		jsonErrors: hasJSONFlag(args),
	}
	code := app.execute(ctx, args)

	signal.Stop(sigCh)
	close(done)

	if code == 0 && ctx.Err() != nil && !app.allowCleanSignalStop {
		code = signalExitCode(context.Cause(ctx))
	} else if code == exitCodeInterrupted && errors.Is(context.Cause(ctx), errTerminated) {
		code = exitCodeTerminated
	}

	cancel(nil)

	if code != 0 {
		os.Exit(code)
	}
}

func signalExitCode(cause error) int {
	if errors.Is(cause, errTerminated) {
		return exitCodeTerminated
	}

	return exitCodeInterrupted
}

func exitCode(err error, code int) error {
	if err == nil {
		return nil
	}

	return &exitCodeError{err: err, code: code}
}

func (app *application) newRootCommand() *cobra.Command {
	var showVersion bool

	root := &cobra.Command{
		Use:           "aht",
		Short:         "Discover, track, and search local coding-agent sessions",
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if showVersion {
				if app.outputJSON {
					meta := currentBuildMetadata()

					return app.writeJSON(map[string]string{
						"version": meta.version,
						"commit":  meta.commit,
						"built":   meta.built,
					})
				}

				return app.writef("%s\n", versionText())
			}

			if len(args) > 0 {
				return exitCode(
					fmt.Errorf("%w %q for %q", errUnknownCommand, args[0], cmd.Name()),
					exitCodeUsage,
				)
			}

			_ = cmd.Help()

			return exitCode(errSilentUsage, exitCodeUsage)
		},
	}
	root.SetOut(app.stdout)
	root.SetErr(app.stderr)

	if app.stdin != nil {
		root.SetIn(app.stdin)
	}

	root.PersistentFlags().StringVar(&app.storePath, "store", "", "registry state file path")
	root.PersistentFlags().StringVar(&app.configPath, "config", "", "config file path")
	naja.SetMetavar(root.PersistentFlags().Lookup("store"), "<path>")
	naja.SetMetavar(root.PersistentFlags().Lookup("config"), "<path>")
	root.PersistentFlags().
		BoolVar(&app.noConfig, "no-config", false, "bypass all configuration files")
	root.PersistentFlags().
		BoolVar(&app.outputJSON, "json", false, "emit JSON (JSON Lines for streams)")
	root.PersistentFlags().Bool("help", false, "show help")
	root.Flags().BoolVarP(&showVersion, "version", "V", false, "print version")

	root.AddCommand(
		app.newListCommand(),
		app.newSearchCommand(),
		app.newShowCommand(),
		app.newWatchCommand(),
		app.newWaitCommand(),
		app.newInfoCommand(),
		app.newCurrentCommand(),
		app.newPauseCommand(),
		app.newResumeCommand(),
		app.newStopCommand(),
		app.newManageCommand(),
		app.newHookCommand(),
		app.newReportCommand(),
		app.newLogsCommand(),
	)
	naja.OrderBuiltins(root, app.newDoctorCommand())
	naja.Apply(root)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		if errors.Is(err, pflag.ErrHelp) ||
			strings.Contains(err.Error(), "unknown shorthand flag: 'h'") {
			return exitCode(errUnknownHelpShorthand, exitCodeUsage)
		}

		return err
	})

	return root
}

func (app *application) newManageCommand() *cobra.Command {
	command := &cobra.Command{
		Use:           "manage",
		Short:         "Manage setup, integrations, tracking, and state",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_ = cmd.Help()
			return exitCode(errSilentUsage, exitCodeUsage)
		},
	}
	command.AddCommand(
		app.newSetupCommand(),
		app.newUpgradeCommand(),
		app.newIntegrationsCommand(),
		app.newTrackerCommand(),
		app.newStateCommand(),
		app.newCapabilitiesCommand(),
		app.newLocationsCommand(),
		app.newManageConfigCommand(),
		app.newDetectionCommand(),
		app.newHistoryCommand(),
	)

	return command
}

func executeCLI(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
) int {
	app := &application{
		stdin:      stdin,
		stdout:     stdout,
		stderr:     stderr,
		jsonErrors: hasJSONFlag(args),
	}

	return app.execute(ctx, args)
}

func (app *application) execute(ctx context.Context, args []string) int {
	//nolint:contextcheck // Command tree is built before ExecuteContext receives the context.
	root := app.newRootCommand()
	root.SetArgs(args)

	if app.stdin != nil {
		root.SetIn(app.stdin)
	}

	root.SetOut(app.stdout)
	root.SetErr(app.stderr)

	cmd, err := root.ExecuteContextC(ctx)
	if err != nil {
		if errors.Is(err, naja.ErrSubcommandRequired) {
			_ = cmd.Help()

			return exitCodeUsage
		}

		return app.handleError(err)
	}

	return 0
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

func (app *application) handleError(err error) int {
	if errors.Is(err, syscall.EPIPE) {
		return sigpipeExitCode
	}

	var exitCoder interface{ ExitCode() int }
	if errors.As(err, &exitCoder) {
		code := exitCoder.ExitCode()
		if code == sigpipeExitCode {
			return sigpipeExitCode
		}

		if errors.Is(err, context.Canceled) || code == exitCodeInterrupted {
			return exitCodeInterrupted
		}

		app.printError(err)

		return code
	}

	if errors.Is(err, context.Canceled) {
		return exitCodeInterrupted
	}

	app.printError(err)

	if _, ok := errors.AsType[*naja.UsageError](err); ok || isUsageErrorMessage(err) {
		return exitCodeUsage
	}

	return exitCodeGeneral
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

func (app *application) printError(err error) {
	if err.Error() == "" {
		return
	}

	if app.outputJSON || app.jsonErrors {
		code := naja.CodeInternalError

		var exitCoder interface{ ExitCode() int }
		if _, ok := errors.AsType[*naja.UsageError](err); ok || isUsageErrorMessage(err) ||
			(errors.As(err, &exitCoder) && exitCoder.ExitCode() == exitCodeUsage) {
			code = naja.CodeInvalidArgument
		}

		payload := map[string]any{"error": map[string]string{"code": code, "message": err.Error()}}

		var buf strings.Builder

		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)

		if marshalErr := encoder.Encode(payload); marshalErr == nil {
			_, _ = fmt.Fprint(app.stderr, buf.String())

			return
		}
	}

	_, _ = fmt.Fprintln(app.stderr, err.Error())
	if app.isEnvironmentError(err) {
		_, _ = fmt.Fprintln(app.stderr, "Run 'aht doctor' for details.")
	}
}

func (app *application) isEnvironmentError(err error) bool {
	if errors.Is(err, config.ErrConfigNotFound) {
		return false
	}

	if app.cfgErr != nil && errors.Is(err, app.cfgErr) {
		return true
	}

	if _, ok := errors.AsType[*registry.UnsupportedSchemaError](err); ok {
		return true
	}

	if _, ok := errors.AsType[*processinfo.PermissionError](err); ok {
		return true
	}

	return errors.Is(err, registry.ErrCorruptStore)
}

func (app *application) resolvedStorePath() string {
	if app.storePath != "" {
		return app.storePath
	}

	return registry.DefaultStorePath()
}

func (app *application) registryClient() *client.Client {
	return client.New(client.Config{StorePath: app.resolvedStorePath()})
}
