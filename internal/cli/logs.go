package cli

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"regexp/syntax"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/zigai/naja"

	"github.com/zigai/aht/v2/internal/logview"
	"github.com/zigai/aht/v2/internal/service"
)

const journaldLogSource = "journald"

var (
	errInvalidLogLevel = errors.New(
		"invalid log level: expected trace, debug, info, warn, or error",
	)
	errInvalidLinesCount = errors.New(
		"invalid line count: expected an integer from 0 to 100000",
	)
	errLogTimeOrder     = errors.New("invalid time filter: --since must not be after --until")
	errAllAndLines      = errors.New("--all and --lines cannot be used together")
	errWatchAndUntil    = errors.New("--watch and --until cannot be used together")
	errIgnoreCaseGrep   = errors.New("--ignore-case requires --grep")
	errInvertMatchGrep  = errors.New("--invert-match requires --grep")
	errRelativeAndUTC   = errors.New("--relative and --utc cannot be used together")
	errPrettyNeedsJSON  = errors.New("--pretty requires --json")
	errJSONDisplayFlags = errors.New(
		"--verbose, --relative, and --no-wrap cannot be used with --json",
	)
	errInvalidComponent = errors.New(
		"invalid component filter: component name cannot be empty",
	)
	errInvalidFieldFilter = errors.New(
		"invalid field filter: expected key=value or key!=value",
	)
	errInvalidGrepPattern = errors.New("invalid grep pattern")
	errLogsNotRecorded    = errors.New("background tracker output is not recorded")

	logComponents = []string{"aht", "systemd"}
)

type logsPath struct {
	service.LogLocation

	Command string `json:"command,omitempty"`
}

func (app *application) newLogsCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "logs",
		Short: "Display background tracker logs",
		Long: "Display logs of the background tracker service.\n\n" +
			"By default, the 50 most recent records are shown in local time. " +
			"Use --json for JSON Lines output.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}

			return exitCode(
				fmt.Errorf("%w %q for %q", errUnknownCommand, args[0], cmd.CommandPath()),
				exitCodeUsage,
			)
		},
		RunE: app.runLogs,
	}

	addLogsFlags(command)
	command.AddCommand(app.newLogsPathCommand())

	return command
}

func addLogsFlags(command *cobra.Command) {
	flags := command.Flags()
	flags.SortFlags = false

	flags.BoolP("watch", "w", false, "Continue displaying new log records")
	flags.IntP(
		"lines",
		"n",
		logview.DefaultLines,
		"Most recent lines to display (0 for none, max 100000)",
	)
	flags.BoolP("all", "a", false, "Display all historical log lines without limit")
	flags.Bool("help", false, "Show help for this command")
	naja.SetMetavar(command.Flags().Lookup("lines"), "<count>")

	flags.StringP("level", "l", "", "Minimum log level")
	naja.SetFlagChoices(command, "level", "trace", "debug", "info", "warn", "error")
	naja.SetMetavar(command.Flags().Lookup("level"), "<choice>")
	flags.StringSliceP(
		"component",
		"c",
		nil,
		"Include only matching components (repeatable or comma-separated)",
	)
	flags.StringSlice(
		"exclude-component",
		nil,
		"Exclude matching components (repeatable or comma-separated)",
	)

	for _, name := range []string{"component", "exclude-component"} {
		naja.SetMetavar(command.Flags().Lookup(name), "<name...>")
		_ = command.RegisterFlagCompletionFunc(
			name,
			cobra.FixedCompletions(logComponents, cobra.ShellCompDirectiveNoFileComp),
		)
	}

	flags.StringArray("field", nil, "Match structured field (key=value or key!=value, repeatable)")
	flags.StringP(
		"since",
		"s",
		"",
		"Records at or after a duration (15m, 2h, 1d, 1w), today, yesterday, or timestamp",
	)
	flags.String("until", "", "Records at or before a duration, today, yesterday, or timestamp")
	flags.StringP("grep", "g", "", "Match records against a regular expression")
	flags.BoolP("ignore-case", "i", false, "Ignore case when matching --grep")
	flags.Bool("invert-match", false, "Select records that do not match --grep")
	naja.SetMetavar(command.Flags().Lookup("field"), "<key=value...>")
	naja.SetMetavar(command.Flags().Lookup("since"), "<time>")
	naja.SetMetavar(command.Flags().Lookup("until"), "<time>")
	naja.SetMetavar(command.Flags().Lookup("grep"), "<regex>")
	setFlagGroup(
		command,
		"Filter Flags",
		"level",
		"component",
		"exclude-component",
		"field",
		"since",
		"until",
		"grep",
		"ignore-case",
		"invert-match",
	)

	flags.BoolP("verbose", "v", false, "Show all structured fields without compact pruning")
	flags.Bool("relative", false, "Show relative timestamps (e.g. 2m ago, just now)")
	flags.Bool("utc", false, "Use UTC instead of local time for display and time filters")
	flags.Bool("no-wrap", false, "Do not wrap long lines to terminal width")
	// Shadows the root --json so it can sit with the other output flags.
	flags.Bool("json", false, "Emit JSON Lines records")
	flags.Bool("pretty", false, "Pretty-print --json output")
	setFlagGroup(
		command,
		"Output Flags",
		"verbose",
		"relative",
		"utc",
		"no-wrap",
		"json",
		"pretty",
	)
	naja.SetFlagGroupOrder(command, "Flags", "Filter Flags", "Output Flags")
}

func setFlagGroup(command *cobra.Command, group string, names ...string) {
	for _, name := range names {
		naja.SetFlagGroup(command.Flags().Lookup(name), group)
	}
}

func (app *application) newLogsPathCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "path",
		Short: "Print where background tracker logs are kept",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return app.runLogsPath()
		},
	}
	command.Flags().Bool("help", false, "Show help for this command")

	return command
}

func (app *application) runLogs(cmd *cobra.Command, _ []string) error {
	opts, err := app.parseLogsOptions(cmd)
	if err != nil {
		return exitCode(err, exitCodeUsage)
	}

	location := app.observerLogLocation()
	if location.Source != journaldLogSource {
		return fmt.Errorf(
			"%w: %s agent %s discards its output",
			errLogsNotRecorded,
			location.Manager,
			location.Unit,
		)
	}

	runner := app.journalRunner
	if runner == nil {
		runner = logview.ExecRunner{}
	}

	output := app.stdout
	if opts.Raw {
		output = jsonOutput{writer: app.stdout}
	}

	journal := logview.Journal{Unit: location.Unit, Runner: runner}

	return journal.Display(cmd.Context(), output, app.stderr, opts)
}

func (app *application) runLogsPath() error {
	location := app.observerLogLocation()
	result := logsPath{LogLocation: location, Command: ""}

	if location.Source == journaldLogSource {
		journal := logview.Journal{Unit: location.Unit, Runner: nil}
		result.Command = strings.Join(journal.Command(), " ")
	}

	if app.outputJSON {
		return app.writeJSON(result)
	}

	if result.Command == "" {
		return app.writef(
			"none (%s agent %s discards its output)\n",
			location.Manager,
			location.Unit,
		)
	}

	return app.writeln(result.Command)
}

func (app *application) observerLogLocation() service.LogLocation {
	if app.logLocation != nil {
		return *app.logLocation
	}

	return service.ObserverLogLocation()
}

func (app *application) parseLogsOptions(cmd *cobra.Command) (logview.Options, error) {
	if err := validateLogsFlags(cmd); err != nil {
		return logview.Options{}, err
	}

	opts := logview.Options{
		Raw:      logsBool(cmd, "json"),
		Pretty:   logsBool(cmd, "pretty"),
		Watch:    logsBool(cmd, "watch"),
		Color:    logsColorEnabled(app.stdout),
		Verbose:  logsBool(cmd, "verbose"),
		Relative: logsBool(cmd, "relative"),
		UTC:      logsBool(cmd, "utc"),
		NoWrap:   logsBool(cmd, "no-wrap"),
		Width:    terminalWidth(app.stdout),
		Lines:    logview.DefaultLines,
		All:      logsBool(cmd, "all"),
	}

	if opts.All {
		opts.Lines = 0
	} else if cmd.Flags().Changed("lines") {
		lines, err := cmd.Flags().GetInt("lines")
		if err != nil || lines < 0 || lines > logview.MaxLines {
			return logview.Options{}, errInvalidLinesCount
		}

		opts.Lines = lines
	}

	filter, err := parseLogsFilter(cmd, opts.UTC)
	if err != nil {
		return logview.Options{}, err
	}

	opts.Filter = filter

	return opts, nil
}

func validateLogsFlags(cmd *cobra.Command) error {
	grep := logsString(cmd, "grep") != ""
	rawJSON := logsBool(cmd, "json")

	for _, rule := range []struct {
		invalid bool
		err     error
	}{
		{logsBool(cmd, "all") && cmd.Flags().Changed("lines"), errAllAndLines},
		{logsBool(cmd, "watch") && logsString(cmd, "until") != "", errWatchAndUntil},
		{!grep && logsBool(cmd, "ignore-case"), errIgnoreCaseGrep},
		{!grep && logsBool(cmd, "invert-match"), errInvertMatchGrep},
		{logsBool(cmd, "relative") && logsBool(cmd, "utc"), errRelativeAndUTC},
		{logsBool(cmd, "pretty") && !rawJSON, errPrettyNeedsJSON},
		{
			rawJSON && (logsBool(cmd, "verbose") || logsBool(cmd, "relative") || logsBool(cmd, "no-wrap")),
			errJSONDisplayFlags,
		},
	} {
		if rule.invalid {
			return rule.err
		}
	}

	return nil
}

func parseLogsFilter(cmd *cobra.Command, utc bool) (logview.Filter, error) {
	var filter logview.Filter

	if raw := logsString(cmd, "level"); raw != "" {
		level, ok := logview.ParseLevel(raw)
		if !ok {
			return logview.Filter{}, errInvalidLogLevel
		}

		filter.Level = level
	}

	var err error
	if filter.Components, err = parseLogsComponents(cmd, "component"); err != nil {
		return logview.Filter{}, err
	}

	if filter.ExcludeComponents, err = parseLogsComponents(cmd, "exclude-component"); err != nil {
		return logview.Filter{}, err
	}

	if filter.Fields, err = parseLogsFields(cmd); err != nil {
		return logview.Filter{}, err
	}

	if filter.Grep, err = parseLogsGrep(cmd); err != nil {
		return logview.Filter{}, err
	}

	filter.InvertGrep = logsBool(cmd, "invert-match")

	if err := parseLogsTimes(cmd, utc, &filter); err != nil {
		return logview.Filter{}, err
	}

	return filter, nil
}

func parseLogsComponents(cmd *cobra.Command, name string) ([]string, error) {
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}

	raw, err := cmd.Flags().GetStringSlice(name)
	if err != nil || len(raw) == 0 {
		return nil, errInvalidComponent
	}

	components := make([]string, 0, len(raw))
	for _, entry := range raw {
		component := strings.ToLower(strings.TrimSpace(entry))
		if component == "" {
			return nil, errInvalidComponent
		}

		components = append(components, component)
	}

	return components, nil
}

func parseLogsFields(cmd *cobra.Command) ([]logview.FieldFilter, error) {
	raw, err := cmd.Flags().GetStringArray("field")
	if err != nil {
		return nil, errInvalidFieldFilter
	}

	filters := make([]logview.FieldFilter, 0, len(raw))
	for _, entry := range raw {
		filter, ok := logview.ParseFieldFilter(entry)
		if !ok {
			return nil, fmt.Errorf("%w: %q", errInvalidFieldFilter, entry)
		}

		filters = append(filters, filter)
	}

	return filters, nil
}

func parseLogsGrep(cmd *cobra.Command) (*regexp.Regexp, error) {
	raw := logsString(cmd, "grep")
	if raw == "" {
		return nil, nil //nolint:nilnil // An empty --grep means no pattern.
	}

	if _, err := regexp.Compile(raw); err != nil {
		return nil, grepCompileError(err)
	}

	pattern := raw
	if logsBool(cmd, "ignore-case") {
		pattern = "(?i)(?:" + raw + ")"
	}

	expression, err := regexp.Compile(pattern)
	if err != nil {
		return nil, grepCompileError(err)
	}

	return expression, nil
}

func grepCompileError(err error) error {
	if syntaxErr, ok := errors.AsType[*syntax.Error](err); ok {
		return fmt.Errorf("%w: %s", errInvalidGrepPattern, syntaxErr.Code)
	}

	return errInvalidGrepPattern
}

func parseLogsTimes(cmd *cobra.Command, utc bool, filter *logview.Filter) error {
	now := time.Now()

	location := now.Location()
	if utc {
		location = time.UTC
	}

	for _, bound := range []struct {
		name   string
		target *time.Time
	}{
		{"since", &filter.Since},
		{"until", &filter.Until},
	} {
		raw := logsString(cmd, bound.name)
		if raw == "" {
			continue
		}

		parsed, err := logview.ParseTime(raw, now, location)
		if err != nil {
			return fmt.Errorf("--%s: %w", bound.name, err)
		}

		*bound.target = parsed
	}

	if !filter.Since.IsZero() && !filter.Until.IsZero() && filter.Since.After(filter.Until) {
		return errLogTimeOrder
	}

	return nil
}

// logsColorEnabled follows NO_COLOR, TERM=dumb, and CLICOLOR_FORCE before
// falling back to whether stdout is a terminal.
func logsColorEnabled(stdout any) bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("NOCOLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}

	if force := os.Getenv("CLICOLOR_FORCE"); force != "" && force != "0" {
		return true
	}

	return terminalWidth(stdout) > 0
}

func logsBool(cmd *cobra.Command, name string) bool {
	value, err := cmd.Flags().GetBool(name)

	return err == nil && value
}

func logsString(cmd *cobra.Command, name string) string {
	value, _ := cmd.Flags().GetString(name)

	return value
}
