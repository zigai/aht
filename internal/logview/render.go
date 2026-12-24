package logview

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jedib0t/go-pretty/v6/text"
)

const (
	logTimeLayout       = "2006-01-02 15:04:05"
	shortTimeLayout     = "15:04:05"
	relativeDateLayout  = "2006-01-02"
	fullTimeWidth       = 19
	shortTimeWidth      = 8
	relativeTimeWidth   = 10
	levelWidth          = 5
	minGraphicQuotedLen = 2
	relativeNowWindow   = 5 * time.Second
	relativeDaysLimit   = 30

	millisPerSecond      = 1000
	millisPerMinute      = 60_000
	millisPerHour        = 3_600_000
	millisPerSecondFloat = 1000.0
	millisPerMinuteFloat = 60_000.0
	millisPerHourFloat   = 3_600_000.0

	sgrReset = "\x1b[0m"
)

var priorityFieldKeys = []string{"command", "operation", "status", "reason", "phase", "error_code"}

type style string

// Styles holds the render settings derived from Options. A zero now means
// relative timestamps use the live wall clock.
type Styles struct {
	timestamp style
	trace     style
	debug     style
	info      style
	warn      style
	error     style
	critical  style
	component style
	fieldKey  style
	fieldVal  style
	dim       style
	cyan      style
	verbose   bool
	relative  bool
	shortTime bool
	width     int
	location  *time.Location
	now       time.Time
}

type lineWrapper struct {
	builder      strings.Builder
	continuation string
	available    int
	lineWidth    int
}

func newStyles(opts Options, now time.Time) Styles {
	width := opts.Width
	if opts.NoWrap {
		width = 0
	}

	location := now.Location()
	if opts.UTC {
		location = time.UTC
	}

	renderNow := now.In(location)
	if opts.Watch {
		renderNow = time.Time{}
	}

	styles := Styles{
		timestamp: "",
		trace:     "",
		debug:     "",
		info:      "",
		warn:      "",
		error:     "",
		critical:  "",
		component: "",
		fieldKey:  "",
		fieldVal:  "",
		dim:       "",
		cyan:      "",
		verbose:   opts.Verbose,
		relative:  opts.Relative,
		shortTime: false,
		width:     width,
		location:  location,
		now:       renderNow,
	}

	if opts.Color {
		styles.timestamp = "90"
		styles.trace = "1;37"
		styles.debug = "1;34"
		styles.info = "1;32"
		styles.warn = "1;33"
		styles.error = "1;31"
		styles.critical = "1;7;31"
		styles.component = "1;2"
		styles.fieldKey = "2"
		styles.dim = "2"
		styles.cyan = "36"
	}

	return styles
}

func (s style) render(value string) string {
	if s == "" || value == "" {
		return value
	}

	return "\x1b[" + string(s) + "m" + value + sgrReset
}

// render formats one record as `<time> <LEVEL> <component:> <message> <fields>`,
// wrapping with a hanging indent when a width is set.
func (s Styles) render(record Record) string {
	timestamp := s.formatTimestamp(record.Time)

	timestampWidth := fullTimeWidth
	if s.relative {
		timestampWidth = relativeTimeWidth
	} else if s.shortTime {
		timestampWidth = shortTimeWidth
	}

	paddedTimestamp := timestamp + strings.Repeat(
		" ",
		max(timestampWidth-visibleWidth(timestamp), 0),
	)

	level := strings.ToUpper(safeText(record.Level))
	if level == "" {
		level = "INFO"
	}

	component := safeText(record.Component)
	if component == "" {
		component = "unknown"
	}

	message := safeText(record.Message)
	paddedLevel := level + strings.Repeat(" ", max(levelWidth-visibleWidth(level), 0))
	styledComponent := s.component.render(component + ":")
	fields := s.renderFields(record)

	prefix := s.timestamp.render(
		paddedTimestamp,
	) + " " + s.levelStyle(level).
		render(paddedLevel) +
		" "

	content := prefix + styledComponent + " " + message
	if len(fields) > 0 {
		content += " " + strings.Join(fields, " ")
	}

	if s.width <= 0 || visibleWidth(content) <= s.width {
		return content
	}

	tokens := append([]string{styledComponent}, strings.Fields(message)...)

	return wrapLine(prefix, append(tokens, fields...), s.width)
}

func (s Styles) levelStyle(level string) style {
	switch level {
	case "TRACE":
		return s.trace
	case "DEBUG":
		return s.debug
	case "WARN", "WARNING":
		return s.warn
	case "ERROR":
		return s.error
	case "FATAL", "PANIC":
		return s.critical
	default:
		return s.info
	}
}

func (s Styles) formatTimestamp(at time.Time) string {
	if at.IsZero() {
		return ""
	}

	localized := at.In(s.location)

	if s.relative {
		now := s.now
		if now.IsZero() {
			now = time.Now()
		}

		return formatRelativeTime(localized, now.In(s.location))
	}

	if s.shortTime {
		return localized.Format(shortTimeLayout)
	}

	return localized.Format(logTimeLayout)
}

func (s Styles) renderFields(record Record) []string {
	keys := orderedFieldKeys(record.Fields)
	fields := make([]string, 0, len(keys))
	eq := s.dim.render("=")

	for _, key := range keys {
		value := record.Fields[key]
		if !s.verbose && shouldPruneField(key, value, record) {
			continue
		}

		displayKey := safeText(key)

		var displayValue string

		if key == "duration_ms" {
			if ms, ok := toInt64(value); ok {
				displayKey = "duration"
				displayValue = humanizeDuration(ms)
			}
		}

		if displayValue == "" {
			rendered, err := renderFieldValue(value)
			if err != nil {
				continue
			}

			displayValue = rendered
		}

		fields = append(
			fields,
			s.fieldKey.render(displayKey)+eq+s.fieldStyle(key, displayValue).render(displayValue),
		)
	}

	return fields
}

func (s Styles) fieldStyle(key string, value string) style {
	if key != "status" {
		return s.fieldVal
	}

	switch value {
	case "degraded", "partial":
		return s.warn
	case "failed":
		return s.error
	case "skipped":
		return s.cyan
	case "recovered":
		return s.info
	default:
		return s.fieldVal
	}
}

func formatRelativeTime(at time.Time, now time.Time) string {
	diff := max(now.Sub(at), 0)

	switch {
	case diff < relativeNowWindow:
		return "just now"
	case diff < time.Minute:
		return fmt.Sprintf("%ds ago", int(diff.Seconds()))
	case diff < time.Hour:
		return fmt.Sprintf("%dm ago", int(diff.Minutes()))
	case diff < hoursPerDay*time.Hour:
		return fmt.Sprintf("%dh ago", int(diff.Hours()))
	case diff < relativeDaysLimit*hoursPerDay*time.Hour:
		return fmt.Sprintf("%dd ago", int(diff.Hours()/hoursPerDay))
	default:
		return at.Format(relativeDateLayout)
	}
}

func humanizeDuration(ms int64) string {
	switch {
	case ms <= 0:
		return "0ms"
	case ms < millisPerSecond:
		return fmt.Sprintf("%dms", ms)
	case ms < millisPerMinute:
		return fmt.Sprintf("%.1fs", float64(ms)/millisPerSecondFloat)
	case ms < millisPerHour:
		return fmt.Sprintf("%.1fm", float64(ms)/millisPerMinuteFloat)
	default:
		return fmt.Sprintf("%.1fh", float64(ms)/millisPerHourFloat)
	}
}

func shouldPruneField(key string, value any, record Record) bool {
	return key == "socket" ||
		key == "version" ||
		key == "commit" ||
		key == "pid" ||
		isRedundantCommandField(key, value, record) ||
		isDefaultExitCodeField(key, value, record) ||
		isDefaultNoiseBooleanField(key, value) ||
		isDefaultNoiseCountField(key, value)
}

func isRedundantCommandField(key string, value any, record Record) bool {
	command, _ := value.(string)
	if key != "command" || record.Component == "command" || record.Component == "" ||
		command == "" {
		return false
	}

	component := strings.ReplaceAll(record.Component, "_", ".")
	command = strings.ReplaceAll(command, "_", ".")

	return command == component || strings.HasPrefix(command, component+".")
}

func isDefaultExitCodeField(key string, value any, record Record) bool {
	if key != "exit_code" {
		return false
	}

	status, _ := record.Fields["status"].(string)

	return (status == "ok" || status == "started" || status == "") && isZeroNumber(value)
}

func isDefaultNoiseBooleanField(key string, value any) bool {
	enabled, ok := value.(bool)
	if !ok || enabled {
		return false
	}

	switch key {
	case "duplicate", "partial", "restore_partial", "boot_reconciled",
		"default_session_changed", "output_dir_explicit",
		"cross_session", "cross_window":
		return true
	default:
		return false
	}
}

func isDefaultNoiseCountField(key string, value any) bool {
	if !isZeroNumber(value) {
		return false
	}

	switch key {
	case "skipped_pane_content_count", "warning_count", "error_count":
		return true
	default:
		return false
	}
}

func isZeroNumber(value any) bool {
	number, ok := toInt64(value)

	return ok && number == 0
}

func toInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		if math.Trunc(v) != v || v < -0x1p63 || v >= 0x1p63 {
			return 0, false
		}

		return int64(v), true
	case json.Number:
		n, err := v.Int64()

		return n, err == nil
	default:
		return 0, false
	}
}

func orderedFieldKeys(fields map[string]any) []string {
	keys := make([]string, 0, len(fields))

	for _, key := range priorityFieldKeys {
		if _, ok := fields[key]; ok {
			keys = append(keys, key)
		}
	}

	rest := make([]string, 0, len(fields))

	for key := range fields {
		if key == "duration_ms" || key == "error" || slices.Contains(priorityFieldKeys, key) {
			continue
		}

		rest = append(rest, key)
	}

	sort.Strings(rest)

	keys = append(keys, rest...)

	for _, key := range []string{"duration_ms", "error"} {
		if _, ok := fields[key]; ok {
			keys = append(keys, key)
		}
	}

	return keys
}

func renderFieldValue(value any) (string, error) {
	if raw, ok := value.(string); ok {
		safe := safeText(raw)
		if safe == "" || strings.ContainsAny(safe, " \t\r\n\"") {
			return `"` + safe + `"`, nil
		}

		return safe, nil
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode field value: %w", err)
	}

	return string(encoded), nil
}

// safeText escapes control characters, including ANSI escapes, so log content
// cannot drive the terminal.
func safeText(value string) string {
	quoted := strconv.QuoteToGraphic(value)
	if len(quoted) < minGraphicQuotedLen {
		return ""
	}

	return quoted[1 : len(quoted)-1]
}

func visibleWidth(value string) int {
	return text.StringWidthWithoutEscSequences(value)
}

func sameDay(records []Record, now time.Time, location *time.Location) bool {
	year, month, day := now.In(location).Date()
	found := false

	for _, record := range records {
		if record.Time.IsZero() {
			continue
		}

		recordYear, recordMonth, recordDay := record.Time.In(location).Date()
		if recordYear != year || recordMonth != month || recordDay != day {
			return false
		}

		found = true
	}

	return found
}

func wrapLine(prefix string, tokens []string, width int) string {
	indent := visibleWidth(prefix)

	available := width - indent
	if available < 1 {
		return prefix + strings.Join(tokens, " ")
	}

	wrapper := &lineWrapper{
		builder:      strings.Builder{},
		continuation: "\n" + strings.Repeat(" ", indent),
		available:    available,
		lineWidth:    0,
	}
	wrapper.builder.WriteString(prefix)

	for _, token := range tokens {
		if visibleWidth(token) <= available {
			wrapper.place(token)

			continue
		}

		wrapper.breakLine()

		for word := range strings.SplitSeq(token, " ") {
			wrapper.placeWord(word)
		}
	}

	return wrapper.builder.String()
}

func (w *lineWrapper) place(token string) {
	tokenWidth := visibleWidth(token)

	if w.lineWidth > 0 && w.lineWidth+1+tokenWidth > w.available {
		w.breakLine()
	}

	if w.lineWidth > 0 {
		w.builder.WriteString(" ")

		w.lineWidth++
	}

	w.builder.WriteString(token)

	w.lineWidth += tokenWidth
}

func (w *lineWrapper) placeWord(word string) {
	if visibleWidth(word) <= w.available {
		w.place(word)

		return
	}

	w.breakLine()

	pieces := strings.Split(text.WrapHard(word, w.available), "\n")
	for i, piece := range pieces {
		if i > 0 {
			w.builder.WriteString(w.continuation)
		}

		w.builder.WriteString(piece)
	}

	w.lineWidth = visibleWidth(pieces[len(pieces)-1])
}

func (w *lineWrapper) breakLine() {
	if w.lineWidth == 0 {
		return
	}

	w.builder.WriteString(w.continuation)

	w.lineWidth = 0
}
