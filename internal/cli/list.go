package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/zigai/naja"

	"github.com/zigai/aht/v2/internal/config"

	"github.com/zigai/aht/v2/internal/harness/adapters"

	"github.com/zigai/aht/v2/pkg/registry"
)

var (
	errInvalidListSort = errors.New("invalid list sort")
	errListSummaryFlag = errors.New(
		"--sort, --desc, and --absolute-time are not valid with --summary",
	)
	errListAbsoluteJSON          = errors.New("--absolute-time cannot be used with --json")
	errListGroupByWithoutSummary = errors.New("--group-by requires --summary")
	errInvalidMultiplexerKind    = errors.New("invalid multiplexer kind")
)

//exhaustruct:optional
type listOptions struct {
	harness            string
	presence           string
	activity           string
	tmuxSession        string
	multiplexerSession string
	sortBy             string
	groupBy            string
	project            string
	cwd                string
	multiplexerKind    string
	multiplexerServer  string
	multiplexerPane    string
	projectSubtree     bool
	summary            bool
	absoluteTime       bool
	timeFormat         string
	absoluteSet        bool
	sortSet            bool
	desc               bool
	descSet            bool
	full               bool
	groupBySet         bool
}

func (app *application) newListCommand() *cobra.Command {
	o := listOptions{}

	var filter registry.Filter

	cmd := &cobra.Command{
		Use:           listCommandName,
		Short:         "Show known sessions",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		PreRunE: func(c *cobra.Command, _ []string) error {
			cfg, err := app.loadConfig()
			if err != nil {
				return err
			}

			applyListConfig(&o, c, cfg)

			if err := app.validateListOptions(o); err != nil {
				return exitCode(err, exitCodeUsage)
			}

			filter, err = buildFilter(o)

			return exitCode(err, exitCodeUsage)
		},
		RunE: func(c *cobra.Command, _ []string) error {
			if o.summary {
				return app.runListSummary(c.Context(), o, filter)
			}

			return app.runListSessions(c.Context(), o, filter)
		},
	}
	f := cmd.Flags()
	configureSessionFilterFlags(f, &o)
	f.StringVar(
		&o.sortBy,
		"sort",
		"",
		"sort by: updated, created, harness, presence, "+
			"activity, cwd, id, multiplexer, tmux, presence-changed, "+
			"activity-changed",
	)
	naja.SetMetavar(f.Lookup("sort"), "<field>")
	f.BoolVar(&o.summary, "summary", false, "summarize agent counts by multiplexer session")
	f.StringVar(
		&o.groupBy,
		"group-by",
		"",
		"group summaries by: multiplexer-session, project, harness",
	)
	naja.SetMetavar(f.Lookup("group-by"), "<field>")
	f.BoolVar(&o.absoluteTime, "absolute-time", false, "show full timestamps")
	f.BoolVar(&o.desc, "desc", false, "sort descending")
	f.BoolVar(&o.full, "full", false, "show complete values using an adaptive layout")

	return cmd
}

func configureSessionFilterFlags(f *pflag.FlagSet, opts *listOptions) {
	f.StringVar(&opts.harness, "harness", "", "filter by harness")
	f.StringVar(
		&opts.presence,
		"presence",
		"",
		"filter by presence: live, gone, unknown, all",
	)
	f.StringVar(
		&opts.activity,
		"activity",
		"",
		"filter by activity: running, waiting, idle, failed, interrupted, unknown",
	)
	f.StringVar(&opts.tmuxSession, "tmux-session", "", "filter by tmux session")
	f.StringVar(
		&opts.multiplexerSession,
		"multiplexer-session",
		"",
		"filter by multiplexer session",
	)
	f.StringVar(&opts.project, "project", "", "filter by project directory")
	f.BoolVar(
		&opts.projectSubtree,
		"project-subtree",
		false,
		"include sessions within project subtrees",
	)
	f.StringVar(&opts.cwd, "cwd", "", "filter by session working directory")
	f.StringVar(
		&opts.multiplexerKind,
		"multiplexer",
		"",
		"filter by multiplexer: tmux, zellij, herdr, tern",
	)
	f.StringVar(&opts.multiplexerServer, "server", "", "filter by multiplexer server")
	f.StringVar(&opts.multiplexerPane, "pane", "", "filter by multiplexer pane")
	naja.SetMetavar(f.Lookup("harness"), "<name>")
	naja.SetMetavar(f.Lookup("presence"), "<val>")
	naja.SetMetavar(f.Lookup("activity"), "<val>")
	naja.SetMetavar(f.Lookup("tmux-session"), "<name>")
	naja.SetMetavar(f.Lookup("multiplexer-session"), "<name>")
	naja.SetMetavar(f.Lookup("project"), "<dir>")
	naja.SetMetavar(f.Lookup("cwd"), "<dir>")
	naja.SetMetavar(f.Lookup("multiplexer"), "<kind>")
	naja.SetMetavar(f.Lookup("server"), "<id>")
	naja.SetMetavar(f.Lookup("pane"), "<id>")
}

func applyListConfig(opts *listOptions, cmd *cobra.Command, cfg config.Config) {
	f := cmd.Flags()
	if !f.Changed("presence") && cfg.UI.DefaultPresence != "" {
		opts.presence = cfg.UI.DefaultPresence
	}

	if !f.Changed("sort") && cfg.UI.Sort != "" {
		opts.sortBy = cfg.UI.Sort
	}

	opts.sortSet = f.Changed("sort")
	if !f.Changed("desc") && cfg.UI.SortDesc != nil {
		opts.desc = *cfg.UI.SortDesc
	}

	opts.descSet = f.Changed("desc")

	opts.groupBySet = f.Changed("group-by")
	opts.absoluteSet = f.Changed("absolute-time")
	opts.timeFormat = listTimeFormat(*opts, cfg.UI)
}

func listTimeFormat(opts listOptions, cfg config.UIConfig) string {
	switch {
	case opts.absoluteSet && opts.absoluteTime:
		return "absolute"
	case opts.absoluteSet:
		return "relative"
	case cfg.TimeFormat != "iso8601" && cfg.AbsoluteTime != nil && *cfg.AbsoluteTime:
		return "absolute"
	default:
		return cfg.TimeFormat
	}
}

func (app *application) validateListOptions(opts listOptions) error {
	if app.outputJSON && opts.absoluteSet {
		return errListAbsoluteJSON
	}

	if err := validateListSummaryOptions(opts); err != nil {
		return err
	}

	if opts.summary {
		return nil
	}

	if opts.sortSet && strings.TrimSpace(opts.sortBy) == "" {
		return fmt.Errorf("%w: empty value", errInvalidListSort)
	}

	_, err := listSortKey(opts.sortBy)

	return err
}

func validateListSummaryOptions(opts listOptions) error {
	if opts.summary && (opts.absoluteSet || opts.sortSet || opts.descSet) {
		return errListSummaryFlag
	}

	if (opts.groupBySet || opts.groupBy != "") && !opts.summary {
		return errListGroupByWithoutSummary
	}

	if opts.groupBySet || opts.groupBy != "" {
		switch opts.groupBy {
		case "multiplexer-session", "project", "harness":
		default:
			return fmt.Errorf(
				"%w: %q (expected multiplexer-session, project, or harness)",
				registry.ErrUnsupportedGroupBy,
				opts.groupBy,
			)
		}
	}

	return nil
}

func buildFilter(opts listOptions) (registry.Filter, error) {
	f := registry.Filter{
		MultiplexerSession: cmp.Or(opts.multiplexerSession, opts.tmuxSession),
		Project:            opts.project,
		ProjectSubtree:     opts.projectSubtree,
		CWD:                opts.cwd,
		MultiplexerServer:  opts.multiplexerServer,
		MultiplexerPane:    opts.multiplexerPane,
	}
	if opts.multiplexerKind != "" {
		kind := registry.MultiplexerKind(strings.ToLower(strings.TrimSpace(opts.multiplexerKind)))
		switch kind {
		case registry.MultiplexerTmux,
			registry.MultiplexerZellij,
			registry.MultiplexerHerdr,
			registry.MultiplexerTern:
			f.MultiplexerKind = kind
		default:
			return f, fmt.Errorf("%w: %q", errInvalidMultiplexerKind, opts.multiplexerKind)
		}
	}

	if opts.harness != "" {
		h, e := adapters.Parse(opts.harness)
		if e != nil {
			return f, fmt.Errorf("normalize harness: %w", e)
		}

		f.Harness = h
	}

	if opts.presence != "" {
		if strings.EqualFold(opts.presence, "all") {
			f.Presence = ""
		} else {
			p, e := registry.ParsePresence(opts.presence)
			if e != nil {
				return f, fmt.Errorf("normalize presence: %w", e)
			}

			f.Presence = p
		}
	}

	if opts.activity != "" {
		a, e := registry.ParseActivity(opts.activity)
		if e != nil {
			return f, fmt.Errorf("normalize activity: %w", e)
		}

		f.Activity = a
	}

	return f, nil
}

func (app *application) runListSessions(
	ctx context.Context,
	opts listOptions,
	f registry.Filter,
) error {
	ss, e := app.registryClient().List(ctx, f)
	if e != nil {
		return e
	}

	ss = applyConfigFilter(ss, app.cfg.Filter, f.Harness)
	if e = sortListSessions(ss, opts); e != nil {
		return exitCode(e, exitCodeUsage)
	}

	if app.outputJSON {
		return app.writeJSON(ss)
	}

	now := time.Now().UTC()

	var displayIDs map[string]string
	if !opts.full {
		displayIDs = abbreviatedRegistryIDs(ss)
	}

	rows := make([][]string, 0, len(ss))
	for _, s := range ss {
		id := s.ID
		if !opts.full {
			id = displayIDs[s.ID]
		}

		rows = append(rows, []string{
			id,
			string(s.Harness),
			sessionDisplayLabel(s),
			string(s.Presence()),
			listActivity(s),
			multiplexerLocationLabel(
				s.Location,
			),
			formatHumanPath(s.CWD),
			formatUpdatedAt(s.UpdatedAt, now, opts.timeFormat),
		})
	}

	maxWidth := app.maxLineWidth()
	if opts.full {
		columns, fits := listFullTableColumns(rows, maxWidth)
		if !fits {
			return app.writeStackedHumanRows(columns, rows)
		}

		return app.writeWrappedHumanTable(columns, rows)
	}

	return app.writeHumanTable(listTableColumns(rows, maxWidth), rows)
}

func applyConfigFilter(
	sessions []registry.Session,
	filter config.FilterConfig,
	explicit registry.Harness,
) []registry.Session {
	if len(sessions) == 0 {
		return sessions
	}

	exclusions := configSessionExclusions(filter, explicit)

	result := make([]registry.Session, 0, len(sessions))
	for _, session := range sessions {
		if exclusions == nil || !exclusions.Excludes(session) {
			result = append(result, session)
		}
	}

	return result
}

func configSessionExclusions(
	filter config.FilterConfig,
	explicit registry.Harness,
) *registry.SessionExclusions {
	ignored := configuredIgnoreHarnesses(filter.IgnoreHarnesses, []registry.Harness{explicit})
	if len(ignored) == 0 && len(filter.IgnorePaths) == 0 {
		return nil
	}

	return &registry.SessionExclusions{Harnesses: ignored, Paths: filter.IgnorePaths}
}
