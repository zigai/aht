package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/zigai/naja"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/manage"
	"github.com/zigai/aht/v2/pkg/registry"
)

var (
	errPauseSelection = errors.New(
		"cannot combine explicit session arguments with filter flags or --include-self",
	)
	errPauseTargetSkipped       = errors.New("session was not paused")
	errResumeTargetSkipped      = errors.New("session was not resumed")
	errEmptyResumeMessage       = errors.New("--message cannot be empty")
	errAmbiguousPausedReference = errors.New("ambiguous paused session reference")
)

//exhaustruct:optional
type pauseOptions struct {
	harness            string
	project            string
	cwd                string
	multiplexerKind    string
	multiplexerSession string
	tmuxSession        string
	includeSelf        bool
	dryRun             bool
}

func (app *application) newPauseCommand() *cobra.Command {
	opts := pauseOptions{}

	var filter registry.Filter

	command := &cobra.Command{
		Use:           "pause [session...]",
		Short:         "Interrupt running sessions and remember them for resume",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		PreRunE: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 && opts.hasFilterFlags() {
				return exitCode(errPauseSelection, exitCodeUsage)
			}

			var err error

			filter, err = buildPauseFilter(opts)
			if err != nil {
				return exitCode(err, exitCodeUsage)
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return app.runPause(cmd.Context(), args, filter, opts)
		},
	}

	flags := command.Flags()
	flags.StringVar(&opts.harness, "harness", "", "filter by harness")
	flags.StringVar(&opts.project, "project", "", "filter by project directory")
	flags.StringVar(&opts.cwd, "cwd", "", "filter by session working directory")
	flags.StringVar(
		&opts.multiplexerKind,
		"multiplexer",
		"",
		"filter by multiplexer: tmux, tern, zellij, herdr",
	)
	flags.StringVar(
		&opts.multiplexerSession,
		"multiplexer-session",
		"",
		"filter by multiplexer session",
	)
	flags.StringVar(&opts.tmuxSession, "tmux-session", "", "filter by tmux session")
	naja.SetMetavar(flags.Lookup("harness"), "<name>")
	naja.SetMetavar(flags.Lookup("project"), "<dir>")
	naja.SetMetavar(flags.Lookup("cwd"), "<dir>")
	naja.SetMetavar(flags.Lookup("multiplexer"), "<kind>")
	naja.SetMetavar(flags.Lookup("multiplexer-session"), "<name>")
	naja.SetMetavar(flags.Lookup("tmux-session"), "<name>")
	flags.BoolVar(&opts.includeSelf, "include-self", false, "include the caller's own session")
	flags.BoolVarP(
		&opts.dryRun,
		"dry-run",
		"n",
		false,
		"show targets without sending interrupts or saving state",
	)

	return command
}

func (opts pauseOptions) hasFilterFlags() bool {
	return opts.harness != "" ||
		opts.project != "" ||
		opts.cwd != "" ||
		opts.multiplexerKind != "" ||
		opts.multiplexerSession != "" ||
		opts.tmuxSession != "" ||
		opts.includeSelf
}

func buildPauseFilter(opts pauseOptions) (registry.Filter, error) {
	filter := registry.Filter{
		Presence:           registry.PresenceLive,
		Activity:           registry.ActivityRunning,
		MultiplexerSession: cmp.Or(opts.multiplexerSession, opts.tmuxSession),
		Project:            opts.project,
		CWD:                opts.cwd,
	}

	if opts.multiplexerKind != "" {
		kind := registry.MultiplexerKind(strings.ToLower(strings.TrimSpace(opts.multiplexerKind)))
		switch kind {
		case registry.MultiplexerTmux,
			registry.MultiplexerZellij,
			registry.MultiplexerHerdr,
			registry.MultiplexerTern:
			filter.MultiplexerKind = kind
		default:
			return filter, fmt.Errorf("%w: %q", errInvalidMultiplexerKind, opts.multiplexerKind)
		}
	}

	if opts.harness != "" {
		harnessID, err := adapters.Parse(opts.harness)
		if err != nil {
			return filter, fmt.Errorf("normalize harness: %w", err)
		}

		filter.Harness = harnessID
	}

	return filter, nil
}

func (app *application) runPause(
	ctx context.Context,
	args []string,
	filter registry.Filter,
	opts pauseOptions,
) error {
	sessions, excludeIDs, err := app.resolvePauseTargets(ctx, args, filter, opts.includeSelf)
	if err != nil {
		return err
	}

	result, err := manage.PauseSessions(ctx, sessions, manage.PauseOptions{
		StatePath:         manage.PauseStatePath(app.resolvedStorePath()),
		ExcludeSessionIDs: excludeIDs,
		DryRun:            opts.dryRun,
	})
	if writeErr := app.writePauseResult(result); writeErr != nil {
		return writeErr
	}

	if err == nil && len(args) > 0 && result.Pausable == 0 && result.Paused == 0 &&
		result.Skipped > 0 {
		reason := "no safe pause target"
		if len(result.Results) > 0 && result.Results[0].Reason != "" {
			reason = result.Results[0].Reason
		}

		return fmt.Errorf("%w: %s", errPauseTargetSkipped, reason)
	}

	return err
}

func (app *application) resolvePauseTargets(
	ctx context.Context,
	args []string,
	filter registry.Filter,
	includeSelf bool,
) ([]registry.Session, []string, error) {
	if len(args) > 0 {
		sessions, err := app.resolveExplicitSessions(ctx, args)
		return sessions, nil, err
	}

	listed, err := app.registryClient().List(ctx, filter)
	if err != nil {
		return nil, nil, fmt.Errorf("list running sessions: %w", err)
	}

	var excludeIDs []string

	if !includeSelf {
		current, currentErr := app.registryClient().Current(ctx)
		if currentErr == nil && current.ID != "" {
			excludeIDs = []string{current.ID}
		} else if errors.Is(currentErr, context.Canceled) ||
			errors.Is(currentErr, context.DeadlineExceeded) {
			return nil, nil, currentErr
		}
	}

	return listed, excludeIDs, nil
}

func (app *application) resolveExplicitSessions(
	ctx context.Context,
	args []string,
) ([]registry.Session, error) {
	seen := make(map[string]bool, len(args))
	sessions := make([]registry.Session, 0, len(args))

	for _, arg := range args {
		session, err := app.resolveSession(ctx, arg)
		if err != nil {
			return nil, err
		}

		if seen[session.ID] {
			continue
		}

		seen[session.ID] = true
		sessions = append(sessions, session)
	}

	return sessions, nil
}

func (app *application) writePauseResult(result manage.PauseResult) error {
	if app.outputJSON {
		return app.writeJSON(result)
	}

	items := make([]sessionActionRow, 0, len(result.Results))
	for _, entry := range result.Results {
		items = append(items, sessionActionRow{
			id:       entry.ID,
			harness:  entry.Harness,
			presence: entry.Presence,
			activity: entry.Activity,
			status:   entry.Status,
			method:   entry.Method,
			target:   entry.Target,
			reason:   entry.Reason,
			errText:  entry.Error,
		})
	}

	summary := fmt.Sprintf(
		"Summary: pausable=%d paused=%d skipped=%d failed=%d",
		result.Pausable,
		result.Paused,
		result.Skipped,
		result.Failed,
	)

	return app.writeSessionActionTable(items, summary)
}

func (app *application) newResumeCommand() *cobra.Command {
	message := manage.DefaultResumeMessage
	dryRun := false

	command := &cobra.Command{
		Use:           "resume [session...]",
		Short:         "Resume previously paused sessions",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("message") && strings.TrimSpace(message) == "" {
				return exitCode(errEmptyResumeMessage, exitCodeUsage)
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return app.runResume(cmd.Context(), args, message, dryRun)
		},
	}

	flags := command.Flags()
	flags.StringVarP(
		&message,
		"message",
		"m",
		manage.DefaultResumeMessage,
		"prompt text to submit to each resumed session",
	)
	naja.SetMetavar(flags.Lookup("message"), "<text>")
	flags.BoolVarP(
		&dryRun,
		"dry-run",
		"n",
		false,
		"show paused sessions without sending input or updating state",
	)

	return command
}

func (app *application) runResume(
	ctx context.Context,
	args []string,
	message string,
	dryRun bool,
) error {
	statePath := manage.PauseStatePath(app.resolvedStorePath())

	requestedIDs, err := app.resolveResumeSessionIDs(ctx, statePath, args)
	if err != nil {
		return err
	}

	sessions, err := app.registryClient().List(ctx, registry.Filter{})
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}

	result, err := manage.ResumeSessions(ctx, sessions, manage.ResumeOptions{
		StatePath:  statePath,
		SessionIDs: requestedIDs,
		Message:    message,
		DryRun:     dryRun,
	})
	if writeErr := app.writeResumeResult(result); writeErr != nil {
		return writeErr
	}

	if err == nil && len(args) > 0 && result.Resumable == 0 && result.Resumed == 0 &&
		result.Skipped > 0 {
		reason := "session was not resumed"
		if len(result.Results) > 0 && result.Results[0].Reason != "" {
			reason = result.Results[0].Reason
		}

		return fmt.Errorf("%w: %s", errResumeTargetSkipped, reason)
	}

	return err
}

func (app *application) resolveResumeSessionIDs(
	ctx context.Context,
	statePath string,
	args []string,
) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}

	pausedState, stateErr := manage.ReadPauseState(statePath)

	ids := make([]string, 0, len(args))
	seen := make(map[string]bool, len(args))

	for _, arg := range args {
		session, err := app.resolveSession(ctx, arg)
		if err == nil {
			if !seen[session.ID] {
				seen[session.ID] = true
				ids = append(ids, session.ID)
			}

			continue
		}

		if !errors.Is(err, registry.ErrSessionNotFound) || stateErr != nil {
			return nil, err
		}

		matchedID, matchErr := resolvePausedReference(pausedState.Sessions, arg)
		if matchErr != nil {
			if errors.Is(matchErr, registry.ErrSessionNotFound) {
				return nil, err
			}

			return nil, matchErr
		}

		if !seen[matchedID] {
			seen[matchedID] = true
			ids = append(ids, matchedID)
		}
	}

	return ids, nil
}

func resolvePausedReference(paused []manage.PausedSession, reference string) (string, error) {
	ref := strings.TrimSpace(reference)
	if ref == "" {
		return "", registry.ErrSessionNotFound
	}

	var prefixMatches []string

	for _, entry := range paused {
		if entry.ID == ref {
			return entry.ID, nil
		}

		if strings.HasPrefix(entry.ID, ref) {
			prefixMatches = append(prefixMatches, entry.ID)
		}
	}

	switch len(prefixMatches) {
	case 0:
		return "", registry.ErrSessionNotFound
	case 1:
		return prefixMatches[0], nil
	default:
		return "", fmt.Errorf("%w: %q", errAmbiguousPausedReference, ref)
	}
}

func (app *application) writeResumeResult(result manage.ResumeResult) error {
	if app.outputJSON {
		return app.writeJSON(result)
	}

	items := make([]sessionActionRow, 0, len(result.Results))
	for _, entry := range result.Results {
		items = append(items, sessionActionRow{
			id:       entry.ID,
			harness:  entry.Harness,
			presence: entry.Presence,
			activity: entry.Activity,
			status:   entry.Status,
			method:   entry.Method,
			target:   entry.Target,
			reason:   entry.Reason,
			errText:  entry.Error,
		})
	}

	summary := fmt.Sprintf(
		"Summary: resumable=%d resumed=%d skipped=%d failed=%d remaining=%d",
		result.Resumable,
		result.Resumed,
		result.Skipped,
		result.Failed,
		result.Remaining,
	)

	return app.writeSessionActionTable(items, summary)
}
