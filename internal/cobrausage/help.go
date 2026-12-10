package cobrausage

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	flagGroupAnnotation   = "cobrausage_group"
	flagChoicesAnnotation = "cobrausage_choices"
	flagMetavarAnnotation = "cobrausage_metavar"
	flagColumnGap         = 3
)

type flagGroup struct {
	name  string
	flags []*pflag.Flag
}

type flagRow struct {
	spec  string
	usage string
}

// SetFlagGroup places flags under a "<group> Flags:" help section. Ungrouped
// flags stay under "Flags:", which is always rendered first.
func SetFlagGroup(cmd *cobra.Command, group string, names ...string) {
	for _, name := range names {
		_ = cmd.Flags().SetAnnotation(name, flagGroupAnnotation, []string{group})
	}
}

// SetFlagChoices documents and completes a flag's accepted values; the command
// still validates them.
func SetFlagChoices(cmd *cobra.Command, name string, choices ...string) {
	_ = cmd.Flags().SetAnnotation(name, flagChoicesAnnotation, choices)
	_ = cmd.RegisterFlagCompletionFunc(
		name,
		cobra.FixedCompletions(choices, cobra.ShellCompDirectiveNoFileComp),
	)
}

// SetFlagMetavar sets the value placeholder shown after a flag name in help.
func SetFlagMetavar(cmd *cobra.Command, name string, metavar string) {
	_ = cmd.Flags().SetAnnotation(name, flagMetavarAnnotation, []string{metavar})
}

// GroupedUsage renders usage with flags split into their help sections and
// aligned to one shared column.
func GroupedUsage(cmd *cobra.Command) error {
	var out strings.Builder

	writeUsageHeader(&out, cmd)
	writeUsageCommands(&out, cmd)
	writeLocalFlags(&out, cmd)

	if cmd.HasAvailableInheritedFlags() {
		out.WriteString("\n\nGlobal Flags:\n")
		out.WriteString(renderFlagRows(collectFlagRows(cmd.InheritedFlags())))
	}

	if cmd.HasAvailableSubCommands() {
		fmt.Fprintf(
			&out,
			"\n\nUse \"%s [command] --help\" for more information about a command.",
			cmd.CommandPath(),
		)
	}

	out.WriteString("\n")

	if _, err := io.WriteString(cmd.OutOrStderr(), out.String()); err != nil {
		return fmt.Errorf("write usage: %w", err)
	}

	return nil
}

func writeUsageHeader(out *strings.Builder, cmd *cobra.Command) {
	out.WriteString("Usage:")

	if cmd.Runnable() {
		out.WriteString("\n  ")
		out.WriteString(cmd.UseLine())
	}

	if cmd.HasAvailableSubCommands() {
		fmt.Fprintf(out, "\n  %s [command]", cmd.CommandPath())
	}

	if len(cmd.Aliases) > 0 {
		out.WriteString("\n\nAliases:\n  ")
		out.WriteString(cmd.NameAndAliases())
	}

	if cmd.HasExample() {
		out.WriteString("\n\nExamples:\n")
		out.WriteString(cmd.Example)
	}
}

func writeUsageCommands(out *strings.Builder, cmd *cobra.Command) {
	if !cmd.HasAvailableSubCommands() {
		return
	}

	out.WriteString("\n\nAvailable Commands:")

	for _, child := range cmd.Commands() {
		if child.IsAvailableCommand() || child.Name() == "help" {
			fmt.Fprintf(out, "\n  %-*s %s", child.NamePadding(), child.Name(), child.Short)
		}
	}
}

func writeLocalFlags(out *strings.Builder, cmd *cobra.Command) {
	if !cmd.HasAvailableLocalFlags() {
		return
	}

	local := cmd.LocalFlags()
	local.SortFlags = cmd.Flags().SortFlags

	groups := collectFlagGroups(local)

	rows := make([][]flagRow, 0, len(groups))
	width := 0

	for _, group := range groups {
		groupRows := make([]flagRow, 0, len(group.flags))
		for _, flag := range group.flags {
			row := newFlagRow(flag)
			width = max(width, len(row.spec))
			groupRows = append(groupRows, row)
		}

		rows = append(rows, groupRows)
	}

	for index, group := range groups {
		heading := "Flags:"
		if group.name != "" {
			heading = group.name + " Flags:"
		}

		out.WriteString("\n\n")
		out.WriteString(heading)
		out.WriteString("\n")
		out.WriteString(formatFlagRows(rows[index], width))
	}
}

func collectFlagGroups(flags *pflag.FlagSet) []flagGroup {
	var groups []flagGroup

	index := make(map[string]int)

	flags.VisitAll(func(flag *pflag.Flag) {
		if flag.Hidden {
			return
		}

		name := ""
		if values := flag.Annotations[flagGroupAnnotation]; len(values) > 0 {
			name = values[0]
		}

		pos, ok := index[name]
		if !ok {
			pos = len(groups)
			index[name] = pos
			groups = append(groups, flagGroup{name: name, flags: nil})
		}

		groups[pos].flags = append(groups[pos].flags, flag)
	})

	if pos, ok := index[""]; ok && pos > 0 {
		ungrouped := groups[pos]
		copy(groups[1:pos+1], groups[0:pos])
		groups[0] = ungrouped
	}

	return groups
}

func collectFlagRows(flags *pflag.FlagSet) []flagRow {
	var rows []flagRow

	flags.VisitAll(func(flag *pflag.Flag) {
		if !flag.Hidden {
			rows = append(rows, newFlagRow(flag))
		}
	})

	return rows
}

func newFlagRow(flag *pflag.Flag) flagRow {
	metavar, usage := pflag.UnquoteUsage(flag)
	if values := flag.Annotations[flagMetavarAnnotation]; len(values) > 0 {
		metavar = values[0]
	}

	choices := flag.Annotations[flagChoicesAnnotation]
	if len(choices) > 0 {
		metavar = "<choice>"
		usage += " [choices: " + strings.Join(choices, ", ") + "]"
	}

	if value, ok := flagDefault(flag); ok {
		usage += " [default: " + value + "]"
	}

	spec := "      --" + flag.Name
	if flag.Shorthand != "" {
		spec = "  -" + flag.Shorthand + ", --" + flag.Name
	}

	if metavar != "" {
		if !strings.HasPrefix(metavar, "<") {
			metavar = "<" + metavar + ">"
		}

		spec += " " + metavar
	}

	return flagRow{spec: spec, usage: usage}
}

func renderFlagRows(rows []flagRow) string {
	width := 0
	for _, row := range rows {
		width = max(width, len(row.spec))
	}

	return formatFlagRows(rows, width)
}

func formatFlagRows(rows []flagRow, width int) string {
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		padding := strings.Repeat(" ", width-len(row.spec)+flagColumnGap)
		lines = append(lines, row.spec+padding+row.usage)
	}

	return strings.Join(lines, "\n")
}

func flagDefault(flag *pflag.Flag) (string, bool) {
	var zero []string

	switch kind := flag.Value.Type(); {
	case kind == "bool" || kind == "boolfunc":
		zero = []string{"false", ""}
	case kind == "duration":
		zero = []string{"0", "0s", ""}
	case strings.HasPrefix(kind, "int") || strings.HasPrefix(kind, "uint") ||
		strings.HasPrefix(kind, "float") || kind == "count":
		zero = []string{"0", ""}
	case strings.HasSuffix(kind, "Slice") || strings.HasSuffix(kind, "Array"):
		zero = []string{"[]", ""}
	default:
		zero = []string{""}
	}

	if slices.Contains(zero, flag.DefValue) {
		return "", false
	}

	return flag.DefValue, true
}
