package logview

import (
	"testing"
	"time"
)

func TestParseTime(t *testing.T) {
	t.Parallel()

	zone := time.FixedZone("test", 2*60*60)
	now := time.Date(2026, 3, 10, 15, 30, 45, 0, zone)

	tests := []struct {
		input string
		want  time.Time
	}{
		{"15m", now.Add(-15 * time.Minute)},
		{"2h", now.Add(-2 * time.Hour)},
		{"1d", now.Add(-24 * time.Hour)},
		{"1w", now.Add(-7 * 24 * time.Hour)},
		{"1w2d3h", now.Add(-(7*24 + 2*24 + 3) * time.Hour)},
		{"1.5d", now.Add(-36 * time.Hour)},
		{"today", time.Date(2026, 3, 10, 0, 0, 0, 0, zone)},
		{"Yesterday", time.Date(2026, 3, 9, 0, 0, 0, 0, zone)},
		{"2026-01-02T03:04:05Z", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{
			"2026-01-02T03:04:05.123456789+01:00",
			time.Date(2026, 1, 2, 2, 4, 5, 123456789, time.UTC),
		},
		{"2026-01-02 03:04:05", time.Date(2026, 1, 2, 3, 4, 5, 0, zone)},
		{"2026-01-02 03:04", time.Date(2026, 1, 2, 3, 4, 0, 0, zone)},
		{"2026-01-02", time.Date(2026, 1, 2, 0, 0, 0, 0, zone)},
		{"08:15:30", time.Date(2026, 3, 10, 8, 15, 30, 0, zone)},
		{"08:15", time.Date(2026, 3, 10, 8, 15, 0, 0, zone)},
	}

	for _, tt := range tests {
		got, err := ParseTime(tt.input, now, zone)
		if err != nil {
			t.Errorf("ParseTime(%q): %v", tt.input, err)

			continue
		}

		if !got.Equal(tt.want) {
			t.Errorf("ParseTime(%q) = %v, want %v", tt.input, got, tt.want)
		}
	}
}

func TestParseTimeUsesRequestedLocationForWallClockValues(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 3, 10, 23, 30, 0, 0, time.UTC)
	zone := time.FixedZone("test", 5*60*60)

	utc, err := ParseTime("2026-03-10 12:00", now, time.UTC)
	if err != nil {
		t.Fatal(err)
	}

	local, err := ParseTime("2026-03-10 12:00", now, zone)
	if err != nil {
		t.Fatal(err)
	}

	if utc.Sub(local) != 5*time.Hour {
		t.Fatalf("utc %v local %v", utc, local)
	}

	today, err := ParseTime("today", now, zone)
	if err != nil {
		t.Fatal(err)
	}

	if !today.Equal(time.Date(2026, 3, 11, 0, 0, 0, 0, zone)) {
		t.Fatalf("today in zone = %v", today)
	}
}

func TestParseTimeRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	now := time.Now()

	for _, input := range []string{
		"", " ", "-5m", "+5m", "5", "m", "5x", "1h30", "tomorrow", "2026-13-01", "25:00",
		"1.2.3h", "99999999d", "1d-2h",
	} {
		if _, err := ParseTime(input, now, time.UTC); err == nil {
			t.Errorf("ParseTime(%q) accepted", input)
		}
	}
}
