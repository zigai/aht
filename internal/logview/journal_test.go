package logview

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

var errRunnerFailed = errors.New("runner failed")

type fakeRunner struct {
	entries []string
	calls   [][]string
	err     error
	after   func()
}

func (f *fakeRunner) Stream(
	_ context.Context,
	args []string,
	handle func(line []byte) error,
) error {
	f.calls = append(f.calls, slices.Clone(args))

	entries := slices.Clone(f.entries)
	if slices.Contains(args, "--reverse") {
		slices.Reverse(entries)
	}

	limit := len(entries)

	for _, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--lines="); ok {
			limit, _ = strconv.Atoi(value)
		}
	}

	for _, entry := range entries[:min(limit, len(entries))] {
		if err := handle([]byte(entry)); err != nil {
			return err
		}
	}

	if f.after != nil {
		f.after()
	}

	return f.err
}

func journalEntry(at time.Time, priority int, message string) string {
	return fmt.Sprintf(
		`{"__CURSOR":"c-%d","__REALTIME_TIMESTAMP":"%d","PRIORITY":"%d",`+
			`"SYSLOG_IDENTIFIER":%q,"_PID":"42","MESSAGE":%q}`,
		at.UnixMicro(), at.UnixMicro(), priority, "aht", message,
	)
}

func testEntries(base time.Time, count int) []string {
	entries := make([]string, 0, count)
	for i := range count {
		entries = append(entries, journalEntry(
			base.Add(time.Duration(i)*time.Second), 6, "message "+strconv.Itoa(i),
		))
	}

	return entries
}

func runDisplay(t *testing.T, runner Runner, opts Options) (string, string, error) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	err := Journal{Unit: "unit.service", Runner: runner}.
		Display(t.Context(), &stdout, &stderr, opts)

	return stdout.String(), stderr.String(), err
}

func TestDisplayBoundedTailKeepsChronologicalOrder(t *testing.T) {
	t.Parallel()

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	runner := &fakeRunner{entries: testEntries(base, 5)}

	stdout, _, err := runDisplay(t, runner, Options{Lines: 2})
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "message 3") ||
		!strings.Contains(lines[1], "message 4") {
		t.Fatalf("unexpected output:\n%s", stdout)
	}

	if !slices.Contains(runner.calls[0], "--lines=2") ||
		!slices.Contains(runner.calls[0], "--reverse") {
		t.Fatalf("unexpected journalctl args %v", runner.calls[0])
	}
}

func TestDisplayZeroLinesWithoutWatchReadsNothing(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{entries: testEntries(time.Now(), 3)}

	stdout, _, err := runDisplay(t, runner, Options{Lines: 0})
	if err != nil || stdout != "" || len(runner.calls) != 0 {
		t.Fatalf("stdout=%q calls=%v err=%v", stdout, runner.calls, err)
	}
}

func TestDisplayWatchWithZeroLinesFollowsOnlyNewRecords(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{entries: testEntries(time.Now(), 3)}

	_, _, err := runDisplay(t, runner, Options{Lines: 0, Watch: true})
	if err != nil {
		t.Fatal(err)
	}

	if len(runner.calls) != 1 {
		t.Fatalf("calls = %v", runner.calls)
	}

	args := runner.calls[0]
	if !slices.Contains(args, "--follow") || !slices.Contains(args, "--lines=0") {
		t.Fatalf("expected follow with --lines=0, got %v", args)
	}
}

func TestDisplayWatchFollowsAfterHistoryCursor(t *testing.T) {
	t.Parallel()

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	entries := testEntries(base, 3)
	runner := &fakeRunner{entries: entries}

	_, _, err := runDisplay(t, runner, Options{Lines: 2, Watch: true})
	if err != nil {
		t.Fatal(err)
	}

	if len(runner.calls) != 2 {
		t.Fatalf("calls = %v", runner.calls)
	}

	wantCursor := "--after-cursor=c-" + strconv.FormatInt(base.Add(2*time.Second).UnixMicro(), 10)
	if !slices.Contains(runner.calls[1], wantCursor) ||
		!slices.Contains(runner.calls[1], "--follow") {
		t.Fatalf("follow args %v missing %s", runner.calls[1], wantCursor)
	}
}

func TestDisplayAllStreamsFullHistory(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{entries: testEntries(time.Now().Add(-time.Hour), 7)}

	stdout, _, err := runDisplay(t, runner, Options{All: true})
	if err != nil {
		t.Fatal(err)
	}

	if got := strings.Count(stdout, "\n"); got != 7 {
		t.Fatalf("got %d lines:\n%s", got, stdout)
	}

	for _, arg := range runner.calls[0] {
		if strings.HasPrefix(arg, "--lines") || arg == "--reverse" {
			t.Fatalf("--all must not bound history: %v", runner.calls[0])
		}
	}
}

func TestDisplayFilteredTailReadsPastNonMatches(t *testing.T) {
	t.Parallel()

	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	entries := []string{
		journalEntry(base, 3, "old failure"),
		journalEntry(base.Add(time.Second), 6, "info a"),
		journalEntry(base.Add(2*time.Second), 6, "info b"),
	}
	runner := &fakeRunner{entries: entries}

	stdout, _, err := runDisplay(t, runner, Options{
		Lines:  1,
		Filter: Filter{Level: "error"},
	})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout, "old failure") || strings.Contains(stdout, "info") {
		t.Fatalf("unexpected output:\n%s", stdout)
	}

	if slices.Contains(runner.calls[0], "--lines=1") {
		t.Fatalf("filtered reads must not limit journalctl lines: %v", runner.calls[0])
	}
}

func TestDisplaySinceNarrowsJournalctlQuery(t *testing.T) {
	t.Parallel()

	since := time.Unix(1_700_000_000, 500)
	runner := &fakeRunner{}

	_, _, err := runDisplay(t, runner, Options{All: true, Filter: Filter{Since: since}})
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(runner.calls[0], "--since=@1700000000") {
		t.Fatalf("args = %v", runner.calls[0])
	}
}

func TestDisplayWarnsAboutMalformedRecordsAndContinues(t *testing.T) {
	t.Parallel()

	base := time.Now().Add(-time.Hour)
	runner := &fakeRunner{entries: []string{
		journalEntry(base, 6, "first"),
		"not json",
		journalEntry(base.Add(time.Second), 6, "second"),
	}}

	stdout, stderr, err := runDisplay(t, runner, Options{All: true})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(stdout, "first") || !strings.Contains(stdout, "second") {
		t.Fatalf("stdout = %q", stdout)
	}

	if !strings.Contains(stderr, "warning: omitted malformed log record 2") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestDisplayJSONEmitsCompactAndPrettyRecords(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	runner := &fakeRunner{entries: []string{journalEntry(base, 4, "hello <b>")}}

	compact, _, err := runDisplay(t, runner, Options{Lines: 5, Raw: true})
	if err != nil {
		t.Fatal(err)
	}

	want := `{"time":"2026-01-02T03:04:05Z","level":"warn","component":"aht",` +
		`"message":"hello <b>","pid":42}` + "\n"
	if compact != want {
		t.Fatalf("compact = %q, want %q", compact, want)
	}

	pretty, _, err := runDisplay(t, runner, Options{Lines: 5, Raw: true, Pretty: true})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.HasPrefix(pretty, "{\n  \"time\": ") {
		t.Fatalf("pretty = %q", pretty)
	}
}

func TestDisplayUsesShortTimeOnlyWhenAllRecordsAreToday(t *testing.T) {
	t.Parallel()

	now := time.Now()
	runner := &fakeRunner{entries: []string{journalEntry(now.Add(-time.Second), 6, "today")}}

	stdout, _, err := runDisplay(t, runner, Options{Lines: 5})
	if err != nil {
		t.Fatal(err)
	}

	if len(strings.Fields(stdout)[0]) != shortTimeWidth {
		t.Fatalf("expected short time, got %q", stdout)
	}

	old := &fakeRunner{entries: []string{journalEntry(now.AddDate(0, 0, -3), 6, "old")}}

	stdout, _, err = runDisplay(t, old, Options{Lines: 5})
	if err != nil {
		t.Fatal(err)
	}

	if len(strings.Fields(stdout)[0]) != len("2006-01-02") {
		t.Fatalf("expected full time, got %q", stdout)
	}

	stdout, _, err = runDisplay(t, runner, Options{All: true})
	if err != nil {
		t.Fatal(err)
	}

	if len(strings.Fields(stdout)[0]) != len("2006-01-02") {
		t.Fatalf("--all must use full time, got %q", stdout)
	}
}

func TestDisplayWatchCancellationIsClean(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	runner := &fakeRunner{err: fmt.Errorf("journalctl: %w", context.Canceled), after: cancel}

	var stdout, stderr bytes.Buffer

	err := Journal{Unit: "u", Runner: runner}.
		Display(ctx, &stdout, &stderr, Options{Lines: 0, Watch: true})
	if err != nil {
		t.Fatalf("cancelled watch returned %v", err)
	}
}

func TestDisplayReportsRunnerFailure(t *testing.T) {
	t.Parallel()

	runner := &fakeRunner{err: errRunnerFailed}

	_, _, err := runDisplay(t, runner, Options{Lines: 5})
	if !errors.Is(err, errRunnerFailed) {
		t.Fatalf("err = %v", err)
	}

	_, _, err = runDisplay(t, runner, Options{Lines: 0, Watch: true})
	if !errors.Is(err, errRunnerFailed) {
		t.Fatalf("watch err = %v", err)
	}
}

func TestExecRunnerReportsMissingJournalctl(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	err := ExecRunner{}.Stream(t.Context(), nil, func([]byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "start journalctl") {
		t.Fatalf("err = %v", err)
	}
}

func TestJournalCommand(t *testing.T) {
	t.Parallel()

	got := strings.Join(Journal{Unit: "x.service"}.Command(), " ")
	if got != "journalctl --user --unit=x.service" {
		t.Fatalf("command = %q", got)
	}
}

func TestDisplayRejectsNegativeLines(t *testing.T) {
	t.Parallel()

	_, _, err := runDisplay(t, &fakeRunner{}, Options{Lines: -1})
	if !errors.Is(err, ErrInvalidLines) {
		t.Fatalf("err = %v, want ErrInvalidLines", err)
	}
}
