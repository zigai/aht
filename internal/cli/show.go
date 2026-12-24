package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/zigai/naja"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

const showTabWidth = 4

var errShowCount = errors.New("must be at least 1")

type showOptions struct {
	query     history.ReadQuery
	harnesses []string
	role      string
	sources   []string
}

func (app *application) newShowCommand() *cobra.Command {
	var (
		options showOptions
		sources []history.Source
	)

	command := &cobra.Command{
		Use:   "show <session-id> [flags]",
		Short: "Show the messages of one retained conversation",
		Long: "Show the normalized messages of one conversation found by aht search.\n" +
			"The session ID may be a unique prefix; an exact ID always wins.\n" +
			"User and assistant messages are shown by default; --role and --include-tools\n" +
			"change the selection, and --head, --tail, --around-line, or --offset with\n" +
			"--limit select a window of the selected messages. Messages from a folded\n" +
			"subagent history show that history's name beside their line.",
		Example: "  aht show 0f3c2a\n" +
			"  aht show 0f3c2a --tail 1 --role agent\n" +
			"  aht show 0f3c2a --around-line 120 --context 5 --highlight token\n" +
			"  aht show 0f3c2a --around-line 12 --around-file ~/sessions/0f3c2a/agent-1.jsonl\n" +
			"  aht show 0f3c2a --include-tools --offset 20 --limit 10 --json",
		SilenceErrors: true,
		SilenceUsage:  true,
		Args: naja.ExactArgs(
			naja.Argument{Name: "session-id", Description: "Session ID or unique prefix"},
		),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			options.query.SessionID = args[0]

			var err error

			sources, err = options.validate(cmd)
			if err != nil {
				return exitCode(err, exitCodeUsage)
			}

			_, err = app.loadConfig()

			return err
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return app.runShow(cmd.Context(), options, sources)
		},
	}
	flags := command.Flags()
	flags.StringSliceVar(
		&options.harnesses,
		"harness",
		nil,
		"look up the session in harness (repeatable)",
	)
	flags.StringArrayVar(
		&options.sources,
		"source",
		nil,
		"read only this native history (repeatable)",
	)
	flags.StringVar(
		&options.role,
		"role",
		"",
		"show only messages from this role [default: user and agent]",
	)
	flags.BoolVar(
		&options.query.IncludeTools,
		"include-tools",
		false,
		"also show tool calls and tool output",
	)
	flags.BoolVar(
		&options.query.IncludeToolCalls,
		"include-tool-calls",
		false,
		"also show tool calls and arguments without tool output",
	)
	flags.BoolVar(
		&options.query.NoRefresh,
		"no-refresh",
		false,
		"read the existing index without reading changed histories",
	)
	flags.StringArrayVar(
		&options.query.Highlight,
		"highlight",
		nil,
		"highlight matching text case-insensitively (repeatable)",
	)
	flags.IntVar(
		&options.query.AroundLine,
		"around-line",
		0,
		"show messages around a transcript line reported by aht search",
	)
	flags.StringVar(
		&options.query.AroundFile,
		"around-file",
		"",
		"anchor --around-line in the history file a folded subagent message came from",
	)
	flags.IntVar(
		&options.query.Context,
		"context",
		0,
		"number of messages on each side of --around-line [default: 3]",
	)
	flags.IntVar(&options.query.Head, "head", 0, "show the first N messages")
	flags.IntVar(&options.query.Tail, "tail", 0, "show the last N messages")
	flags.IntVar(&options.query.Offset, "offset", 0, "skip the first N messages")
	flags.IntVar(
		&options.query.Limit,
		"limit",
		0,
		"show at most N messages (0 means unlimited)",
	)
	naja.SetMetavar(flags.Lookup("harness"), "<name,...>")
	naja.SetMetavar(flags.Lookup("source"), "<agent=path>")
	naja.SetMetavar(
		flags.Lookup("role"),
		"<user|agent|context|tool|tool-call|tool-output|all>",
	)
	naja.SetMetavar(flags.Lookup("highlight"), "<text>")
	naja.SetMetavar(flags.Lookup("around-line"), "<line>")
	naja.SetMetavar(flags.Lookup("around-file"), "<path>")
	naja.SetMetavar(flags.Lookup("context"), "<count>")
	naja.SetMetavar(flags.Lookup("head"), "<count>")
	naja.SetMetavar(flags.Lookup("tail"), "<count>")
	naja.SetMetavar(flags.Lookup("offset"), "<count>")
	naja.SetMetavar(flags.Lookup("limit"), "<count>")

	for _, name := range []string{
		"role",
		"around-line",
		"around-file",
		"context",
		"head",
		"tail",
		"offset",
		"limit",
	} {
		flag := flags.Lookup(name)
		flag.Value = &singleFlagValue{Value: flag.Value, name: name, set: false}
	}

	return command
}

func (options *showOptions) validate(cmd *cobra.Command) ([]history.Source, error) {
	for _, name := range []string{"around-line", "context", "head", "tail"} {
		value, err := cmd.Flags().GetInt(name)
		if err != nil {
			return nil, fmt.Errorf("show --%s: %w", name, err)
		}

		if cmd.Flags().Changed(name) && value < 1 {
			return nil, fmt.Errorf("show: --%s %w", name, errShowCount)
		}
	}

	for _, name := range options.harnesses {
		id, err := adapters.Parse(strings.TrimSpace(name))
		if err != nil {
			return nil, fmt.Errorf("show harness: %w", err)
		}

		options.query.Harnesses = append(options.query.Harnesses, id)
	}

	if options.role != "" {
		role := history.Role(strings.ToLower(strings.TrimSpace(options.role)))
		if !role.Valid() {
			return nil, fmt.Errorf(
				"show: %w %q; choose user, agent, context, tool, tool-call, tool-output, or all",
				errSearchRole,
				options.role,
			)
		}

		options.query.Role = role
	}

	if err := options.query.Validate(); err != nil {
		return nil, fmt.Errorf("show: %w", err)
	}

	return options.validateSources()
}

func (options *showOptions) validateSources() ([]history.Source, error) {
	// Sources must stay nil when no --source was given: the library reads a
	// non-nil empty slice as an explicit selection of nothing.
	var sources []history.Source
	for _, value := range options.sources {
		name, path, ok := strings.Cut(value, "=")
		if !ok || path == "" {
			return nil, fmt.Errorf(
				"show: %w %q: expected agent=path, for example --source codex=/path/to/sessions",
				errSearchSource,
				value,
			)
		}

		id, err := adapters.Parse(name)
		if err != nil {
			return nil, fmt.Errorf("show source: %w", err)
		}

		if len(options.query.Harnesses) > 0 && !slices.Contains(options.query.Harnesses, id) {
			return nil, fmt.Errorf(
				"show: %w: --source %q; see aht show --help",
				errSearchAgentConflict,
				value,
			)
		}

		sources = append(sources, history.Source{Harness: id, Path: path})
	}

	return sources, nil
}

func (app *application) runShow(
	ctx context.Context,
	opts showOptions,
	sources []history.Source,
) error {
	explicit := make([]registry.Harness, 0, len(sources))
	for _, source := range sources {
		explicit = append(explicit, source.Harness)
	}

	opts.query.IgnoreHarnesses = configuredIgnoreHarnesses(app.cfg.Filter.IgnoreHarnesses, explicit)
	opts.query.IgnorePaths = app.cfg.Filter.IgnorePaths
	// Showing history works without creating a live registry or observer lock.
	if _, statErr := os.Stat(app.resolvedStorePath()); statErr == nil {
		sessions, listErr := app.registryStore().List(ctx, registry.Filter{})
		if listErr == nil {
			opts.query.Registry = sessions
		} else {
			app.warnf("warning: live status unavailable: %s\n", sanitizeHumanText(listErr.Error()))
		}
	}

	progress := app.newSearchProgress()
	historyCatalog := history.Catalog{Sources: sources, IndexPath: "", Progress: progress.update}

	result, err := historyCatalog.Read(ctx, opts.query)

	progress.clear()

	if err != nil {
		return showFailure(err, opts)
	}

	if app.outputJSON {
		return app.writeJSON(result)
	}

	return app.writeShowResult(result)
}

func showFailure(err error, opts showOptions) error {
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("show history: %w", err)
	case errors.Is(err, history.ErrInvalidQuery):
		return exitCode(fmt.Errorf("show: %w", err), exitCodeUsage)
	case opts.query.NoRefresh && errors.Is(err, history.ErrIndexUnavailable):
		return exitCode(
			fmt.Errorf("show history: %w; show once without --no-refresh to build it", err),
			exitCodeGeneral,
		)
	default:
		return exitCode(fmt.Errorf("show history: %w", err), exitCodeGeneral)
	}
}

func (app *application) writeShowResult(result history.ReadResult) error {
	if err := app.writeShowHeader(result); err != nil {
		return err
	}

	tty := app.isColorEnabled()
	for offset, message := range result.Messages {
		if err := app.writeShowMessage(result.StartIndex+offset+1, message, tty); err != nil {
			return err
		}
	}

	switch {
	case result.TotalMessages == 0:
		return app.writeln("\nNo messages.")
	case len(result.Messages) == 0:
		return app.writef("\nShowing no messages of %d.\n", result.TotalMessages)
	case result.Truncated:
		return app.writef(
			"\nShowing messages %d-%d of %d.\n",
			result.StartIndex+1,
			result.StartIndex+len(result.Messages),
			result.TotalMessages,
		)
	}

	return nil
}

func (app *application) writeShowHeader(result history.ReadResult) error {
	c := result.Conversation
	details := []humanDetail{
		{label: "Harness", value: string(c.Harness)},
		{label: "Session", value: c.SessionID},
		{label: "Title", value: searchTitle(c)},
	}

	for _, detail := range []humanDetail{
		{label: "CWD", value: c.CWD},
		{label: "Branch", value: c.GitBranch},
		{label: "Model", value: c.Model},
	} {
		if detail.value != "" {
			details = append(details, detail)
		}
	}

	if !c.UpdatedAt.IsZero() {
		details = append(
			details,
			humanDetail{label: "Updated", value: c.UpdatedAt.UTC().Format(time.RFC3339)},
		)
	}

	details = append(
		details,
		humanDetail{label: "Messages", value: strconv.Itoa(result.TotalMessages)},
		humanDetail{label: "History", value: c.Path, wrap: unwrappedHumanText},
	)

	resume := pasteableResumeLine(history.Match{
		Conversation:   c,
		Excerpts:       nil,
		MatchingParts:  0,
		Score:          0,
		ResumeCommand:  result.ResumeCommand,
		RegistryStates: result.RegistryStates,
	})
	if resume != "" {
		details = append(
			details,
			humanDetail{
				label: "Resume",
				value: resume,
				wrap:  func(value string, _ int) []string { return []string{value} },
			},
		)
	}

	return app.writeHumanDetails(details)
}

func (app *application) writeShowMessage(number int, message history.Excerpt, tty bool) error {
	label := []string{"#" + strconv.Itoa(number)}
	if location := showLocation(message); location != "" {
		label = append(label, "["+location+"]")
	}

	if !message.Timestamp.IsZero() {
		label = append(label, message.Timestamp.UTC().Format(time.RFC3339))
	}

	role := sanitizeHumanText(string(message.Role)) + ":"

	if tty {
		label[0] = "\x1b[2m" + label[0]
		role = styleReset + showRoleStyle(message.Role) + role + styleReset
	}

	if err := app.writef("\n%s %s\n", strings.Join(label, " "), role); err != nil {
		return err
	}

	var spans []history.Span
	if tty {
		spans = message.Spans
	}

	for _, line := range showTextLines(message.Text, spans) {
		if err := app.writef("  %s\n", line); err != nil {
			return err
		}
	}

	return nil
}

// showLocation names the message's transcript line, prefixed by the history
// it came from when that is not the conversation's own.
func showLocation(message history.Excerpt) string {
	var parts []string
	if message.Path != "" {
		parts = append(parts, sanitizeHumanText(filepath.Base(message.Path)))
	}

	if message.Line > 0 {
		parts = append(parts, "L"+strconv.Itoa(message.Line))
	}

	return strings.Join(parts, ":")
}

func showRoleStyle(role history.Role) string {
	switch role {
	case history.RoleUser:
		return "\x1b[1;33m"
	case history.RoleAssistant:
		return "\x1b[1;37m"
	case history.RoleTool, history.RoleToolCall, history.RoleToolOutput, history.RoleContext:
		return "\x1b[2m"
	case history.RoleAgent, history.RoleAll:
	}

	return ""
}

func showTextLines(value string, spans []history.Span) []string {
	lines := showCellLines(value, spans)

	for len(lines) > 1 && len(lines[0]) == 0 {
		lines = lines[1:]
	}

	for len(lines) > 1 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}

	rendered := make([]string, len(lines))
	for i, cells := range lines {
		rendered[i] = renderCells(cells)
	}

	return rendered
}

// showCellLines splits the text into lines without trailing space, expanding
// tabs and marking the characters inside spans.
func showCellLines(value string, spans []history.Span) [][]excerptCell {
	lines := make([][]excerptCell, 0, strings.Count(value, "\n")+1)
	cells := make([]excerptCell, 0, len(value))
	start, span := 0, 0

	for offset, character := range value {
		for span < len(spans) && spans[span].End <= offset {
			span++
		}

		matched := span < len(spans) && spans[span].Start <= offset

		switch {
		case character == '\n':
			lines = append(lines, trimCells(cells[start:]))
			start = len(cells)
		case character == '\r' && strings.HasPrefix(value[offset+1:], "\n"):
		case character == '\t':
			for range showTabWidth {
				cells = append(cells, showCell(' ', matched))
			}
		default:
			cells = append(cells, showCell(character, matched))
		}
	}

	return append(lines, trimCells(cells[start:]))
}

// showCell neutralizes terminal controls so transcript content cannot drive
// the terminal.
func showCell(character rune, matched bool) excerptCell {
	if isTerminalControl(character) {
		character = ' '
	}

	return excerptCell{character: character, width: 0, match: matched}
}

func trimCells(cells []excerptCell) []excerptCell {
	for len(cells) > 0 && unicode.IsSpace(cells[len(cells)-1].character) {
		cells = cells[:len(cells)-1]
	}

	return cells
}
