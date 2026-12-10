package cobrausage_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/zigai/aht/v2/internal/cobrausage"
)

func usageOf(t *testing.T, cmd *cobra.Command) string {
	t.Helper()

	var out bytes.Buffer

	cmd.SetOut(&out)

	if err := cobrausage.GroupedUsage(cmd); err != nil {
		t.Fatal(err)
	}

	return out.String()
}

func groupedCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "tool", Run: func(*cobra.Command, []string) {}}
	flags := cmd.Flags()
	flags.SortFlags = false
	flags.IntP("lines", "n", 50, "Line count")
	flags.Bool("help", false, "Show help")
	flags.StringP("level", "l", "", "Minimum level")
	flags.StringSlice("component", nil, "Components")
	flags.Bool("json", false, "Emit JSON")
	cobrausage.SetFlagMetavar(cmd, "lines", "<count>")
	cobrausage.SetFlagChoices(cmd, "level", "debug", "info")
	cobrausage.SetFlagMetavar(cmd, "component", "<name...>")
	cobrausage.SetFlagGroup(cmd, "Filter", "level", "component")
	cobrausage.SetFlagGroup(cmd, "Output", "json")

	return cmd
}

func TestGroupedUsageSectionsOrderAndAlignment(t *testing.T) {
	t.Parallel()

	got := usageOf(t, groupedCommand())

	want := strings.Join([]string{
		"Usage:",
		"  tool [flags]",
		"",
		"Flags:",
		"  -n, --lines <count>         Line count [default: 50]",
		"      --help                  Show help",
		"",
		"Filter Flags:",
		"  -l, --level <choice>        Minimum level [choices: debug, info]",
		"      --component <name...>   Components",
		"",
		"Output Flags:",
		"      --json                  Emit JSON",
		"",
	}, "\n")

	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestGroupedUsageUngroupedFlagsStayUnderFlagsFirst(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{Use: "tool", Run: func(*cobra.Command, []string) {}}
	cmd.Flags().SortFlags = false
	cmd.Flags().String("filtered", "", "Filtered")
	cmd.Flags().Bool("plain", false, "Plain")
	cobrausage.SetFlagGroup(cmd, "Filter", "filtered")

	got := usageOf(t, cmd)
	if strings.Index(got, "Flags:\n") > strings.Index(got, "Filter Flags:") ||
		!strings.Contains(got, "Flags:\n      --plain") {
		t.Fatalf("ungrouped flags must come first:\n%s", got)
	}
}

func TestGroupedUsageWithoutGroupsHasSingleFlagsSection(t *testing.T) {
	t.Parallel()

	cmd := &cobra.Command{Use: "tool", Run: func(*cobra.Command, []string) {}}
	cmd.Flags().Bool("plain", false, "Plain")

	got := usageOf(t, cmd)
	if strings.Count(got, "Flags:") != 1 {
		t.Fatalf("expected one section:\n%s", got)
	}
}

func TestGroupedUsageListsCommandsAndGlobalFlags(t *testing.T) {
	t.Parallel()

	root := &cobra.Command{Use: "tool"}
	root.PersistentFlags().String("store", "", "state `<path>`")

	child := &cobra.Command{
		Use:   "child",
		Short: "Child command",
		Run:   func(*cobra.Command, []string) {},
	}
	root.AddCommand(child)

	if listing := usageOf(t, root); !strings.Contains(listing, "Available Commands:\n  child ") ||
		!strings.Contains(listing, "Child command") {
		t.Fatalf("commands not listed:\n%s", listing)
	}

	got := usageOf(t, child)
	for _, want := range []string{
		"Global Flags:\n      --store <path>   state <path>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
