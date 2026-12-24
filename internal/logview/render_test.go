package logview

import (
	"strings"
	"testing"
	"time"

	"github.com/jedib0t/go-pretty/v6/text"
)

func renderOne(t *testing.T, opts Options, now time.Time, line string) string {
	t.Helper()

	record, err := DecodeJournalEntry([]byte(line))
	if err != nil {
		t.Fatal(err)
	}

	return newStyles(opts, now).render(record)
}

func structuredEntry(fields string) string {
	return `{"__REALTIME_TIMESTAMP":"1767323045000000","PRIORITY":"6","SYSLOG_IDENTIFIER":"aht",` +
		`"_PID":"9","MESSAGE":` + quote(fields) + `}`
}

func TestRenderPlainLine(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	got := renderOne(t, Options{UTC: true}, now, structuredEntry(
		`{"level":"warn","component":"observer","message":"hello","status":"ok"}`,
	))

	want := "2026-01-02 03:04:05 WARN  observer: hello status=ok"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestRenderColors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	levels := map[string]string{
		"trace": "\x1b[1;37mTRACE\x1b[0m",
		"debug": "\x1b[1;34mDEBUG\x1b[0m",
		"info":  "\x1b[1;32mINFO \x1b[0m",
		"warn":  "\x1b[1;33mWARN \x1b[0m",
		"error": "\x1b[1;31mERROR\x1b[0m",
		"fatal": "\x1b[1;7;31mFATAL\x1b[0m",
		"panic": "\x1b[1;7;31mPANIC\x1b[0m",
	}

	for level, want := range levels {
		got := renderOne(t, Options{UTC: true, Color: true}, now, structuredEntry(
			`{"level":"`+level+`","component":"c","message":"m"}`,
		))

		if !strings.Contains(got, want) {
			t.Errorf("%s: %q missing %q", level, got, want)
		}

		if !strings.HasPrefix(got, "\x1b[90m2026-01-02 03:04:05\x1b[0m ") ||
			!strings.Contains(got, "\x1b[1;2mc:\x1b[0m") {
			t.Errorf("%s: timestamp or component style wrong: %q", level, got)
		}
	}

	plain := renderOne(t, Options{UTC: true}, now, structuredEntry(`{"message":"m"}`))
	if strings.Contains(plain, "\x1b") {
		t.Fatalf("color disabled but output has escapes: %q", plain)
	}
}

func TestRenderStatusColors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)

	for status, code := range map[string]string{
		"degraded": "33", "partial": "33", "failed": "31", "skipped": "36", "recovered": "32",
	} {
		got := renderOne(t, Options{UTC: true, Color: true}, now,
			structuredEntry(`{"message":"m","status":"`+status+`"}`))
		if !strings.Contains(got, "\x1b["+code+"m"+status+"\x1b[0m") &&
			!strings.Contains(got, "\x1b[1;"+code+"m"+status+"\x1b[0m") {
			t.Errorf("%s: %q lacks color %s", status, got, code)
		}
	}
}

func TestRenderCompactPruningAndVerbose(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	entry := structuredEntry(
		`{"message":"m","version":"1.2","commit":"abc","socket":"/s","status":"ok",` +
			`"exit_code":0,"warning_count":0,"partial":false,"zeta":1,"alpha":2,"duration_ms":5000,"error":"bad"}`,
	)

	compact := renderOne(t, Options{UTC: true}, now, entry)
	hiddenFields := []string{
		"pid=",
		"version=",
		"commit=",
		"socket=",
		"exit_code",
		"warning_count",
		"partial=",
	}

	for _, hidden := range hiddenFields {
		if strings.Contains(compact, hidden) {
			t.Errorf("compact output shows %s: %q", hidden, compact)
		}
	}

	if !strings.HasSuffix(compact, "status=ok alpha=2 zeta=1 duration=5.0s error=bad") {
		t.Fatalf("field order wrong: %q", compact)
	}

	verbose := renderOne(t, Options{UTC: true, Verbose: true}, now, entry)
	shownFields := []string{
		"pid=9",
		"version=1.2",
		"commit=abc",
		"socket=/s",
		"exit_code=0",
		"warning_count=0",
	}

	for _, shown := range shownFields {
		if !strings.Contains(verbose, shown) {
			t.Errorf("verbose output lacks %s: %q", shown, verbose)
		}
	}
}

func TestRenderRelativeTimeUsesLiveClockWhileWatching(t *testing.T) {
	t.Parallel()

	recordTime := time.Now().Add(-2 * time.Minute)
	entry := journalEntry(recordTime, 6, "m")

	record, err := DecodeJournalEntry([]byte(entry))
	if err != nil {
		t.Fatal(err)
	}

	startup := time.Now().Add(-3 * time.Hour)

	frozen := newStyles(Options{Relative: true}, startup).render(record)
	if !strings.HasPrefix(frozen, "just now") {
		t.Fatalf("snapshot clock should clamp future records to just now: %q", frozen)
	}

	live := newStyles(Options{Relative: true, Watch: true}, startup).render(record)
	if !strings.HasPrefix(live, "2m ago") {
		t.Fatalf("watch must use the live clock: %q", live)
	}
}

func TestFormatRelativeTime(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

	tests := map[time.Duration]string{
		time.Second:            "just now",
		30 * time.Second:       "30s ago",
		5 * time.Minute:        "5m ago",
		3 * time.Hour:          "3h ago",
		2 * 24 * time.Hour:     "2d ago",
		29 * 24 * time.Hour:    "29d ago",
		45 * 24 * time.Hour:    "2026-01-24",
		-10 * time.Second:      "just now",
		4*time.Second + 999e6:  "just now",
		5 * time.Second:        "5s ago",
		59*time.Minute + 59e9:  "59m ago",
		24 * time.Hour:         "1d ago",
		30 * 24 * time.Hour:    "2026-02-08",
		23*time.Hour + 59*60e9: "23h ago",
	}

	for age, want := range tests {
		if got := formatRelativeTime(now.Add(-age), now); got != want {
			t.Errorf("age %v = %q, want %q", age, got, want)
		}
	}
}

func TestRenderRelativeTimestampIsPadded(t *testing.T) {
	t.Parallel()

	got := renderOne(t, Options{Relative: true}, time.Now(), journalEntry(time.Now(), 6, "m"))
	if !strings.HasPrefix(got, "just now   INFO ") {
		t.Fatalf("got %q", got)
	}
}

func TestRenderWrapsWithHangingIndent(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	entry := structuredEntry(`{"level":"info","component":"c","message":"` +
		strings.Repeat("word ", 30) + `","status":"ok"}`)

	wrapped := renderOne(t, Options{UTC: true, Width: 60}, now, entry)

	lines := strings.Split(wrapped, "\n")
	if len(lines) < 3 {
		t.Fatalf("expected wrapping, got %q", wrapped)
	}

	indent := strings.Repeat(" ", len("2026-01-02 03:04:05 INFO  "))

	for index, line := range lines {
		if text.StringWidthWithoutEscSequences(line) > 60 {
			t.Errorf("line %d too wide: %q", index, line)
		}

		if index > 0 && !strings.HasPrefix(line, indent) {
			t.Errorf("line %d lacks hanging indent: %q", index, line)
		}
	}

	unwrapped := renderOne(t, Options{UTC: true, Width: 60, NoWrap: true}, now, entry)
	if strings.Contains(unwrapped, "\n") {
		t.Fatalf("--no-wrap wrapped output: %q", unwrapped)
	}

	unknown := renderOne(t, Options{UTC: true}, now, entry)
	if strings.Contains(unknown, "\n") {
		t.Fatalf("unknown width wrapped output: %q", unknown)
	}
}

func TestRenderEscapesControlSequences(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	entry := `{"__REALTIME_TIMESTAMP":"1767323045000000","SYSLOG_IDENTIFIER":"a\u001b[31mb",` +
		`"MESSAGE":"evil \u001b[2J\u0007 text \r\n"}`

	got := renderOne(t, Options{UTC: true}, now, entry)
	if strings.ContainsAny(got, "\x1b\x07\r\n") {
		t.Fatalf("control characters leaked: %q", got)
	}

	if !strings.Contains(got, `\x1b[2J`) {
		t.Fatalf("escape not made visible: %q", got)
	}

	hostile := structuredEntry(`{"message":"m","key":"v\u001b[0m x"}`)
	if got := renderOne(t, Options{UTC: true}, now, hostile); strings.Contains(got, "\x1b") {
		t.Fatalf("field value leaked escape: %q", got)
	}
}

func TestRenderFallbacksForMissingFields(t *testing.T) {
	t.Parallel()

	got := renderOne(t, Options{UTC: true}, time.Now(), `{"MESSAGE":"bare"}`)
	if !strings.Contains(got, "INFO  unknown: bare") {
		t.Fatalf("got %q", got)
	}
}

func TestRenderFieldValueQuotesAndFractions(t *testing.T) {
	t.Parallel()

	got, err := renderFieldValue(`say "hi"`)
	if err != nil {
		t.Fatal(err)
	}

	if got != `"say \"hi\""` {
		t.Fatalf("got %s, want %s", got, `"say \"hi\""`)
	}

	if n, ok := toInt64(float64(1.5)); ok {
		t.Fatalf("toInt64(1.5) = %d, want rejected", n)
	}
}
