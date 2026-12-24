package logview

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

const (
	hoursPerDay      = 24
	daysPerWeek      = 7
	maxDurationDays  = 100000
	maxDurationNanos = float64(maxDurationDays) * float64(hoursPerDay*time.Hour)
)

var (
	ErrInvalidTimeFilter = errors.New(
		"invalid time filter: expected duration (e.g. 15m, 2h, 1d, 1w), 'today', 'yesterday', or date/time",
	)

	durationUnits = map[string]time.Duration{
		"ns": time.Nanosecond,
		"us": time.Microsecond,
		"µs": time.Microsecond,
		"μs": time.Microsecond,
		"ms": time.Millisecond,
		"s":  time.Second,
		"m":  time.Minute,
		"h":  time.Hour,
		"d":  hoursPerDay * time.Hour,
		"w":  daysPerWeek * hoursPerDay * time.Hour,
	}
)

// ParseTime resolves a --since or --until value: a duration before now
// (15m, 1w2d3h, 1.5d), today, yesterday, or a timestamp in loc.
func ParseTime(value string, now time.Time, loc *time.Location) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+") {
		return time.Time{}, ErrInvalidTimeFilter
	}

	localNow := now.In(loc)
	if strings.EqualFold(trimmed, "today") {
		return startOfDay(localNow, loc), nil
	}

	if strings.EqualFold(trimmed, "yesterday") {
		return startOfDay(localNow.AddDate(0, 0, -1), loc), nil
	}

	if duration, ok := parseHumanDuration(trimmed); ok {
		return now.Add(-duration), nil
	}

	return parseTimestamp(trimmed, localNow, loc)
}

func startOfDay(t time.Time, loc *time.Location) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

func parseTimestamp(value string, localNow time.Time, loc *time.Location) (time.Time, error) {
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, nil
	}

	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
		"15:04:05",
		"15:04",
	} {
		parsed, err := time.ParseInLocation(layout, value, loc)
		if err != nil {
			continue
		}

		if strings.HasPrefix(layout, "15") {
			return time.Date(
				localNow.Year(),
				localNow.Month(),
				localNow.Day(),
				parsed.Hour(),
				parsed.Minute(),
				parsed.Second(),
				0,
				loc,
			), nil
		}

		return parsed, nil
	}

	return time.Time{}, ErrInvalidTimeFilter
}

func parseHumanDuration(value string) (time.Duration, bool) {
	var totalNs float64

	pos := 0
	for pos < len(value) {
		number, next, ok := scanDurationNumber(value, pos)
		if !ok {
			return 0, false
		}

		unit, end, ok := scanDurationUnit(value, next)
		if !ok {
			return 0, false
		}

		totalNs += number * float64(unit)
		if totalNs > maxDurationNanos {
			return 0, false
		}

		pos = end
	}

	return time.Duration(totalNs), true
}

func scanDurationNumber(value string, start int) (float64, int, bool) {
	pos := start
	hasDigit := false
	hasDot := false

	for pos < len(value) {
		ch := value[pos]
		if ch >= '0' && ch <= '9' {
			hasDigit = true
			pos++

			continue
		}

		if ch == '.' && !hasDot {
			hasDot = true
			pos++

			continue
		}

		break
	}

	if !hasDigit {
		return 0, start, false
	}

	number, err := strconv.ParseFloat(value[start:pos], 64)
	if err != nil || number < 0 {
		return 0, start, false
	}

	return number, pos, true
}

func scanDurationUnit(value string, start int) (time.Duration, int, bool) {
	pos := start
	for pos < len(value) {
		ch := value[pos]
		if (ch >= '0' && ch <= '9') || ch == '.' {
			break
		}

		pos++
	}

	unit, ok := durationUnits[value[start:pos]]
	if pos == start || !ok {
		return 0, start, false
	}

	return unit, pos, true
}
