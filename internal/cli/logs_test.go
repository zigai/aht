package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/service"
)

type recordingJournal struct {
	entries []string
	calls   [][]string
}

func (r *recordingJournal) Stream(
	_ context.Context,
	args []string,
	handle func(line []byte) error,
) error {
	r.calls = append(r.calls, slices.Clone(args))

	entries := slices.Clone(r.entries)
	if slices.Contains(args, "--reverse") {
		slices.Reverse(entries)
	}

	for _, entry := range entries {
		if err := handle([]byte(entry)); err != nil {
			return err
		}
	}

	return nil
}

func logsEntry(at time.Time, priority int, identifier string, message string) string {
	return fmt.Sprintf(
		`{"__CURSOR":"c%d","__REALTIME_TIMESTAMP":"%d","PRIORITY":"%d",`+
			`"SYSLOG_IDENTIFIER":%q,"_PID":"3","MESSAGE":%q}`,
		at.UnixMicro(), at.UnixMicro(), priority, identifier, message,
	)
}

var (
	journaldLogLocation = service.LogLocation{
		Platform: "linux",
		Manager:  "systemd",
		Unit:     "aht-observer.service",
		Source:   "journald",
	}
	discardedLogLocation = service.LogLocation{
		Platform: "darwin",
		Manager:  "launchctl",
		Unit:     "dev.example.observer",
		Source:   "none",
	}
)

func runLogsCLI(t *testing.T, journal *recordingJournal, args ...string) (string, string, int) {
	t.Helper()

	return runLogsCLIAt(t, &journaldLogLocation, journal, args...)
}

// runLogsCLIAt uses the host platform's log location when location is nil.
func runLogsCLIAt(
	t *testing.T,
	location *service.LogLocation,
	journal *recordingJournal,
	args ...string,
) (string, string, int) {
	t.Helper()

	t.Setenv("NO_COLOR", "1")

	var stdout, stderr bytes.Buffer

	app := &application{
		stdout:        &stdout,
		stderr:        &stderr,
		journalRunner: journal,
		logLocation:   location,
	}
	root := app.newRootCommand()
	root.SetArgs(args)
	root.SetOut(&stdout)
	root.SetErr(&stderr)

	code := 0
	if err := root.ExecuteContext(t.Context()); err != nil {
		code = app.handleError(err)
	}

	return stdout.String(), stderr.String(), code
}

func logsFixture() *recordingJournal {
	base := time.Now().Add(-48 * time.Hour).Truncate(time.Second)

	return &recordingJournal{entries: []string{
		logsEntry(
			base,
			6,
			"aht",
			`{"level":"info","component":"observer","message":"started","status":"ok","count":7}`,
		),
		logsEntry(base.Add(time.Second), 3, "systemd", "Failed to start"),
		logsEntry(base.Add(2*time.Second), 6, "aht", "plain message"),
	}}
}

func TestLogsDefaultShowsFiftyRecentRecords(t *testing.T) {
	journal := logsFixture()

	stdout, stderr, code := runLogsCLI(t, journal, "logs")
	if code != 0 || stderr != "" {
		t.Fatalf("code %d stderr %q", code, stderr)
	}

	if strings.Count(stdout, "\n") != 3 ||
		!strings.Contains(stdout, "observer: started status=ok count=7") {
		t.Fatalf("stdout:\n%s", stdout)
	}

	if !slices.Contains(journal.calls[0], "--lines=50") {
		t.Fatalf("args = %v", journal.calls[0])
	}
}

func TestLogsLineBounds(t *testing.T) {
	journal := logsFixture()

	stdout, _, code := runLogsCLI(t, journal, "logs", "-n", "1")
	if code != 0 || strings.Count(stdout, "\n") != 1 || !strings.Contains(stdout, "plain message") {
		t.Fatalf("code %d stdout:\n%s", code, stdout)
	}

	zero := logsFixture()

	stdout, _, code = runLogsCLI(t, zero, "logs", "-n", "0")
	if code != 0 || stdout != "" || len(zero.calls) != 0 {
		t.Fatalf("code %d stdout %q calls %v", code, stdout, zero.calls)
	}

	all := logsFixture()

	stdout, _, code = runLogsCLI(t, all, "logs", "--all")
	if code != 0 || strings.Count(stdout, "\n") != 3 {
		t.Fatalf("code %d stdout:\n%s", code, stdout)
	}

	for _, arg := range all.calls[0] {
		if strings.HasPrefix(arg, "--lines") {
			t.Fatalf("--all bounded history: %v", all.calls[0])
		}
	}
}

func TestLogsWatchWithZeroLinesFollowsOnlyNewRecords(t *testing.T) {
	journal := logsFixture()

	stdout, _, code := runLogsCLI(t, journal, "logs", "-w", "-n", "0")
	if code != 0 {
		t.Fatalf("code %d", code)
	}

	if len(journal.calls) != 1 || !slices.Contains(journal.calls[0], "--follow") ||
		!slices.Contains(journal.calls[0], "--lines=0") {
		t.Fatalf("calls = %v", journal.calls)
	}

	if strings.Count(stdout, "\n") != 3 {
		t.Fatalf("fake follow stream should print its records:\n%s", stdout)
	}
}

func TestLogsFilters(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
		not  []string
	}{
		{
			"level",
			[]string{"-l", "error"},
			[]string{"Failed to start"},
			[]string{"started", "plain"},
		},
		{
			"level warning alias",
			[]string{"--level", "warning"},
			[]string{"Failed to start"},
			[]string{"plain"},
		},
		{"component", []string{"-c", "systemd"}, []string{"Failed to start"}, []string{"plain"}},
		{
			"component comma",
			[]string{"-c", "systemd,observer"},
			[]string{"Failed", "started"},
			[]string{"plain"},
		},
		{
			"component repeated",
			[]string{"-c", "systemd", "-c", "observer"},
			[]string{"Failed", "started"},
			[]string{"plain"},
		},
		{
			"exclude component",
			[]string{"--exclude-component", "systemd"},
			[]string{"started", "plain"},
			[]string{"Failed"},
		},
		{"field", []string{"--field", "count=7"}, []string{"started"}, []string{"plain", "Failed"}},
		{
			"field negated",
			[]string{"--field", "status!=ok"},
			[]string{"Failed", "plain"},
			[]string{"started"},
		},
		{"grep", []string{"-g", "plain"}, []string{"plain"}, []string{"started", "Failed"}},
		{"grep ignore case", []string{"-g", "FAILED", "-i"}, []string{"Failed"}, []string{"plain"}},
		{
			"grep invert",
			[]string{"-g", "plain", "--invert-match"},
			[]string{"started", "Failed"},
			[]string{"plain"},
		},
		{
			"since excludes old",
			[]string{"--since", "1h"},
			nil,
			[]string{"started", "Failed", "plain"},
		},
		{"until", []string{"--until", "1h"}, []string{"started", "Failed", "plain"}, nil},
		{"utc", []string{"--utc", "--since", "1d"}, nil, []string{"started"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, code := runLogsCLI(
				t,
				logsFixture(),
				append([]string{"logs"}, tt.args...)...,
			)
			if code != 0 {
				t.Fatalf("code %d stderr %q", code, stderr)
			}

			for _, want := range tt.want {
				if !strings.Contains(stdout, want) {
					t.Errorf("missing %q in:\n%s", want, stdout)
				}
			}

			for _, not := range tt.not {
				if strings.Contains(stdout, not) {
					t.Errorf("unexpected %q in:\n%s", not, stdout)
				}
			}
		})
	}
}

func TestLogsJSONOutput(t *testing.T) {
	stdout, _, code := runLogsCLI(t, logsFixture(), "logs", "--json")
	if code != 0 {
		t.Fatalf("code %d", code)
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 3 {
		t.Fatalf("stdout:\n%s", stdout)
	}

	var first map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatal(err)
	}

	if first["component"] != "observer" || first["status"] != "ok" ||
		first["message"] != "started" {
		t.Fatalf("first = %v", first)
	}

	pretty, _, code := runLogsCLI(t, logsFixture(), "logs", "--json", "--pretty", "-n", "1")
	if code != 0 || !strings.HasPrefix(pretty, "{\n  \"time\"") {
		t.Fatalf("code %d pretty:\n%s", code, pretty)
	}
}

func TestLogsRenderingFlags(t *testing.T) {
	stdout, _, code := runLogsCLI(t, logsFixture(), "logs", "--relative", "-n", "1")
	if code != 0 || !strings.Contains(stdout, "d ago") {
		t.Fatalf("code %d relative:\n%s", code, stdout)
	}

	compact, _, _ := runLogsCLI(t, logsFixture(), "logs", "-n", "1")
	verbose, _, _ := runLogsCLI(t, logsFixture(), "logs", "-v", "-n", "1")

	if strings.Contains(compact, "pid=") || !strings.Contains(verbose, "pid=3") {
		t.Fatalf("compact %q verbose %q", compact, verbose)
	}

	if _, _, code := runLogsCLI(t, logsFixture(), "logs", "--no-wrap"); code != 0 {
		t.Fatalf("--no-wrap code %d", code)
	}
}

func TestLogsRejectsInvalidFlagsBeforeReadingJournal(t *testing.T) {
	tests := map[string][]string{
		"all and lines":          {"logs", "--all", "--lines", "5"},
		"all and lines zero":     {"logs", "-a", "-n", "0"},
		"watch and until":        {"logs", "-w", "--until", "1h"},
		"ignore-case no grep":    {"logs", "-i"},
		"invert no grep":         {"logs", "--invert-match"},
		"relative and utc":       {"logs", "--relative", "--utc"},
		"pretty without json":    {"logs", "--pretty"},
		"json and verbose":       {"logs", "--json", "-v"},
		"json and relative":      {"logs", "--json", "--relative"},
		"json and no-wrap":       {"logs", "--json", "--no-wrap"},
		"negative lines":         {"logs", "-n", "-1"},
		"too many lines":         {"logs", "-n", "100001"},
		"non numeric lines":      {"logs", "-n", "many"},
		"since after until":      {"logs", "--since", "1h", "--until", "2h"},
		"invalid level":          {"logs", "-l", "loud"},
		"invalid since":          {"logs", "--since", "someday"},
		"invalid until":          {"logs", "--until", "someday"},
		"invalid grep":           {"logs", "-g", "("},
		"invalid field":          {"logs", "--field", "novalue"},
		"empty component":        {"logs", "-c", ""},
		"empty component entry":  {"logs", "-c", "aht,"},
		"empty exclude":          {"logs", "--exclude-component", ""},
		"unknown subcommand":     {"logs", "foo"},
		"unknown flag":           {"logs", "--bogus"},
		"help shorthand removed": {"logs", "-h"},
	}

	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			journal := logsFixture()

			stdout, stderr, code := runLogsCLI(t, journal, args...)
			if code != exitCodeUsage {
				t.Fatalf("code %d, want %d (stderr %q)", code, exitCodeUsage, stderr)
			}

			if stdout != "" {
				t.Fatalf("stdout must be empty, got %q", stdout)
			}

			if len(journal.calls) != 0 {
				t.Fatalf("journal read before validation failed: %v", journal.calls)
			}
		})
	}
}

func TestLogsInvalidGrepDoesNotEchoPattern(t *testing.T) {
	_, stderr, code := runLogsCLI(t, logsFixture(), "logs", "-g", "secret(")
	if code != exitCodeUsage || strings.Contains(stderr, "secret") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
}

func TestLogsPath(t *testing.T) {
	journal := logsFixture()

	stdout, _, code := runLogsCLI(t, journal, "logs", "path")
	if code != 0 || len(journal.calls) != 0 {
		t.Fatalf("code %d calls %v", code, journal.calls)
	}

	if !strings.Contains(stdout, "journalctl --user --unit=aht-observer.service") {
		t.Fatalf("stdout %q", stdout)
	}

	asJSON, _, code := runLogsCLI(t, logsFixture(), "logs", "path", "--json")
	if code != 0 {
		t.Fatalf("code %d", code)
	}

	var decoded map[string]string
	if err := json.Unmarshal([]byte(asJSON), &decoded); err != nil {
		t.Fatalf("not JSON: %q (%v)", asJSON, err)
	}

	if decoded["unit"] != "aht-observer.service" || decoded["source"] != "journald" ||
		decoded["command"] == "" {
		t.Fatalf("decoded = %v", decoded)
	}
}

func TestLogsDiscardedOutput(t *testing.T) {
	journal := logsFixture()

	stdout, stderr, code := runLogsCLIAt(t, &discardedLogLocation, journal, "logs")
	if code == 0 || stdout != "" || len(journal.calls) != 0 {
		t.Fatalf("code %d stdout %q calls %v", code, stdout, journal.calls)
	}

	if !strings.Contains(stderr, "not recorded: launchctl agent dev.example.observer") {
		t.Fatalf("stderr %q", stderr)
	}

	stdout, _, code = runLogsCLIAt(t, &discardedLogLocation, journal, "logs", "path")
	if code != 0 || stdout != "none (launchctl agent dev.example.observer discards its output)\n" {
		t.Fatalf("code %d stdout %q", code, stdout)
	}

	asJSON, _, code := runLogsCLIAt(
		t,
		&discardedLogLocation,
		journal,
		"logs",
		"path",
		"--json",
	)
	if code != 0 {
		t.Fatalf("code %d", code)
	}

	var decoded map[string]string
	if err := json.Unmarshal([]byte(asJSON), &decoded); err != nil {
		t.Fatalf("not JSON: %q (%v)", asJSON, err)
	}

	if decoded["source"] != "none" || decoded["unit"] != "dev.example.observer" {
		t.Fatalf("decoded = %v", decoded)
	}

	if _, ok := decoded["command"]; ok {
		t.Fatalf("discarded output must not offer a command: %v", decoded)
	}
}

func TestLogsPathReportsHostLocation(t *testing.T) {
	asJSON, _, code := runLogsCLIAt(t, nil, logsFixture(), "logs", "path", "--json")
	if code != 0 {
		t.Fatalf("code %d", code)
	}

	var decoded service.LogLocation
	if err := json.Unmarshal([]byte(asJSON), &decoded); err != nil {
		t.Fatalf("not JSON: %q (%v)", asJSON, err)
	}

	if want := service.ObserverLogLocation(); decoded != want {
		t.Fatalf("location = %+v, want %+v", decoded, want)
	}
}

func TestLogsHelpLayout(t *testing.T) {
	stdout, _, code := runLogsCLI(t, logsFixture(), "logs", "--help")
	if code != 0 {
		t.Fatalf("code %d", code)
	}

	for _, want := range []string{
		"\nFlags:\n  -w, --watch ",
		"\nFilter Flags:\n  -l, --level <choice> ",
		"\nOutput Flags:\n  -v, --verbose ",
		"[default: 50]",
		"--lines <count>",
		"--component <name...>",
		"--exclude-component <name...>",
		"--field <key=value...>",
		"--since <time>",
		"--until <time>",
		"--grep <regex>",
		"--json ",
		"--pretty ",
		"Commands:\n  path ",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("help lacks %q:\n%s", want, stdout)
		}
	}

	normalized := strings.Join(strings.Fields(stdout), " ")
	if !strings.Contains(normalized, "[choices: trace, debug, info, warn, error]") {
		t.Errorf("help lacks choices:\n%s", stdout)
	}

	if strings.Contains(stdout, "-h,") {
		t.Fatalf("-h must not be bound:\n%s", stdout)
	}

	column := -1

	for line := range strings.SplitSeq(stdout, "\n") {
		if !strings.HasPrefix(line, "  -") && !strings.HasPrefix(line, "      --") {
			continue
		}

		if strings.HasPrefix(line, "      --config") ||
			strings.HasPrefix(line, "      --no-config") ||
			strings.HasPrefix(line, "      --store") {
			continue
		}

		index := strings.Index(line[6:], "  ") + 6
		rest := strings.TrimLeft(line[index:], " ")
		current := len(line) - len(rest)

		if column == -1 {
			column = current
		}

		if current != column {
			t.Errorf("column %d != %d in %q", current, column, line)
		}
	}

	flagsBlock := stdout[strings.Index(stdout, "\nFlags:\n"):strings.Index(stdout, "\nFilter Flags:")]
	if !strings.HasSuffix(strings.TrimSpace(flagsBlock), "Show help for this command") {
		t.Fatalf("--help must be last in Flags:\n%s", flagsBlock)
	}
}

func TestLogsPathHelp(t *testing.T) {
	stdout, _, code := runLogsCLI(t, logsFixture(), "logs", "path", "--help")
	if code != 0 || !strings.Contains(stdout, "Print where background tracker logs are kept") ||
		!strings.Contains(stdout, "--json") {
		t.Fatalf("code %d stdout:\n%s", code, stdout)
	}
}

func TestLogsCompletion(t *testing.T) {
	for args, want := range map[string][]string{
		"level":             {"trace", "debug", "info", "warn", "error"},
		"component":         {"aht", "systemd"},
		"exclude-component": {"aht", "systemd"},
	} {
		stdout, _, code := runLogsCLI(t, logsFixture(), "__complete", "logs", "--"+args, "")
		if code != 0 {
			t.Fatalf("%s: code %d", args, code)
		}

		for _, value := range want {
			if !strings.Contains(stdout, value+"\n") {
				t.Errorf("--%s completion lacks %q:\n%s", args, value, stdout)
			}
		}
	}
}
