package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/spf13/cobra"

	"github.com/zigai/aht/v2/pkg/manage"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	stopSummaryMaxRuleWidth  = 100
	stopSummaryFallbackWidth = 80
)

var (
	errStateResetForce     = errors.New("--force is required to reset stored session state")
	errStopTargetSkipped   = errors.New("session was not stopped")
	errTerminalRequired    = errors.New("confirmation requires a terminal")
	errStopSelection       = errors.New("provide one or more sessions, or --all")
	errStopAllConfirmation = errors.New(
		"stopping all sessions was not confirmed (pass -y to confirm)",
	)
)

func (app *application) resolveStopSessions(
	ctx context.Context,
	args []string,
	all bool,
) ([]registry.Session, error) {
	if all {
		listed, err := app.registryStore().
			List(ctx, registry.Filter{Presence: registry.PresenceLive})
		if err != nil {
			return nil, fmt.Errorf("list live sessions: %w", err)
		}

		return listed, nil
	}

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

func (app *application) runStop(ctx context.Context, args []string, all bool, dryRun bool) error {
	sessions, err := app.resolveStopSessions(ctx, args, all)
	if err != nil {
		return err
	}

	result, err := manage.StopSessions(ctx, sessions, manage.StopOptions{DryRun: dryRun})
	if writeErr := app.writeManageStopAllResult(result); writeErr != nil {
		return writeErr
	}

	if err == nil && !all && result.Stoppable == 0 && result.Stopped == 0 && result.Skipped > 0 {
		reason := "no safe stop target"
		if len(result.Results) > 0 && result.Results[0].Reason != "" {
			reason = result.Results[0].Reason
		}

		return fmt.Errorf("%w: %s", errStopTargetSkipped, reason)
	}

	return err
}

func (app *application) confirmStopAll(ctx context.Context, in io.Reader) (bool, error) {
	return app.confirmAction(ctx, in, "Stop all live sessions? [y/N]: ", "--yes")
}

func (app *application) writeManageStopAllResult(r manage.StopResult) error {
	const (
		stopIDWidth       = 16
		stopAgentWidth    = 12
		stopPresenceWidth = 8
		stopActivityWidth = 8
		stopStatusWidth   = 10
		stopMethodWidth   = 14
		stopTargetWidth   = 12
		stopDetailWidth   = 28
	)

	if app.outputJSON {
		return app.writeJSON(r)
	}

	rows := make([][]string, 0, len(r.Results))

	idWidth, targetWidth := stopIDWidth, stopTargetWidth
	for _, result := range r.Results {
		idWidth = max(idWidth, text.StringWidth(result.ID))
		targetWidth = max(targetWidth, text.StringWidth(result.Target))

		detail := result.Reason
		if result.Error != "" {
			detail = result.Error
		}

		rows = append(
			rows,
			[]string{
				result.ID,
				string(result.Harness),
				string(result.Presence),
				formatActivity(result.Activity),
				result.Status,
				result.Method,
				result.Target,
				detail,
			},
		)
	}

	if err := app.writeWrappedHumanTable(
		[]humanColumn{
			{heading: "ID", width: idWidth, wrap: wrapHumanIdentifier},
			{heading: "Agent", width: stopAgentWidth},
			{heading: "Presence", width: stopPresenceWidth},
			{heading: "Activity", width: stopActivityWidth},
			{heading: "Status", width: stopStatusWidth},
			{heading: "Method", width: stopMethodWidth},
			{heading: "Target", width: targetWidth, wrap: wrapHumanIdentifier},
			{heading: "Detail", width: stopDetailWidth},
		},
		rows,
	); err != nil {
		return err
	}

	ruleWidth := min(app.maxLineWidth(), stopSummaryMaxRuleWidth)
	if ruleWidth <= 0 {
		ruleWidth = stopSummaryFallbackWidth
	}

	if err := app.writeln(strings.Repeat("─", ruleWidth)); err != nil {
		return err
	}

	return app.writef(
		"Summary: stoppable=%d stopped=%d skipped=%d failed=%d\n",
		r.Stoppable,
		r.Stopped,
		r.Skipped,
		r.Failed,
	)
}

func (app *application) newStopCommand() *cobra.Command {
	all := false
	dryRun := false
	yes := false
	command := &cobra.Command{
		Use:           "stop [session...]",
		Short:         "Gracefully stop sessions",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if all && len(args) > 0 {
				return exitCode(errStopSelection, exitCodeUsage)
			}

			if !all && len(args) == 0 {
				return exitCode(errStopSelection, exitCodeUsage)
			}

			if all && !yes && !dryRun {
				stdin := app.stdin
				if stdin == nil {
					stdin = os.Stdin
				}

				confirmed, err := app.confirmStopAll(cmd.Context(), stdin)
				if err != nil {
					return err
				}

				if !confirmed {
					return exitCode(errStopAllConfirmation, exitCodeGeneral)
				}
			}

			return app.runStop(cmd.Context(), args, all, dryRun)
		},
	}
	command.Flags().BoolVarP(&all, "all", "a", false, "stop every live session")
	command.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "show targets without sending signals")
	command.Flags().
		BoolVarP(&yes, "yes", "y", false, "confirm stopping all sessions without prompting")

	return command
}
