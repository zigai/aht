package logview

import (
	"regexp"
	"testing"
	"time"
)

func decodeRecord(t *testing.T, line string) (Record, []byte) {
	t.Helper()

	record, err := DecodeJournalEntry([]byte(line))
	if err != nil {
		t.Fatal(err)
	}

	encoded, err := record.EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}

	return record, encoded
}

func TestFilterMatch(t *testing.T) {
	t.Parallel()

	nested := `{"level":"error","component":"observer","message":"Boom failed","code":42,"ok":false}`
	record, encoded := decodeRecord(t,
		`{"__REALTIME_TIMESTAMP":"1700000000000000","PRIORITY":"6","MESSAGE":`+quote(nested)+`}`)

	at := time.UnixMicro(1_700_000_000_000_000)

	tests := []struct {
		name   string
		filter Filter
		want   bool
	}{
		{"empty", Filter{}, true},
		{"level at minimum", Filter{Level: "error"}, true},
		{"level above record", Filter{Level: "warn"}, true},
		{"component case-insensitive", Filter{Components: []string{"OBSERVER"}}, true},
		{"component mismatch", Filter{Components: []string{"systemd"}}, false},
		{"exclude component", Filter{ExcludeComponents: []string{"observer"}}, false},
		{"exclude other", Filter{ExcludeComponents: []string{"systemd"}}, true},
		{"field number exact", Filter{Fields: []FieldFilter{{Key: "code", Value: "42"}}}, true},
		{
			"field number mismatch",
			Filter{Fields: []FieldFilter{{Key: "code", Value: "42.0"}}},
			false,
		},
		{"field bool", Filter{Fields: []FieldFilter{{Key: "ok", Value: "false"}}}, true},
		{
			"field negated match",
			Filter{Fields: []FieldFilter{{Key: "code", Value: "42", Negate: true}}},
			false,
		},
		{
			"field negated missing",
			Filter{Fields: []FieldFilter{{Key: "absent", Value: "x", Negate: true}}},
			true,
		},
		{"field missing", Filter{Fields: []FieldFilter{{Key: "absent", Value: "x"}}}, false},
		{
			"field component builtin",
			Filter{Fields: []FieldFilter{{Key: "component", Value: "observer"}}},
			true,
		},
		{"grep match", Filter{Grep: regexp.MustCompile(`Boom`)}, true},
		{"grep miss", Filter{Grep: regexp.MustCompile(`nothing`)}, false},
		{"grep inverted match", Filter{Grep: regexp.MustCompile(`Boom`), InvertGrep: true}, false},
		{"grep inverted miss", Filter{Grep: regexp.MustCompile(`nothing`), InvertGrep: true}, true},
		{"since before", Filter{Since: at.Add(-time.Second)}, true},
		{"since equal", Filter{Since: at}, true},
		{"since after", Filter{Since: at.Add(time.Second)}, false},
		{"until equal", Filter{Until: at}, true},
		{"until before", Filter{Until: at.Add(-time.Second)}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.filter.match(record, encoded); got != tt.want {
				t.Fatalf("match = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFilterLevelThreshold(t *testing.T) {
	t.Parallel()

	record, encoded := decodeRecord(t, `{"PRIORITY":"6","MESSAGE":"hi"}`)

	if (Filter{Level: "warn"}).match(record, encoded) {
		t.Fatal("info record passed a warn minimum")
	}

	if !(Filter{Level: "debug"}).match(record, encoded) {
		t.Fatal("info record failed a debug minimum")
	}
}

func TestFilterTimeBoundsExcludeRecordsWithoutTimestamp(t *testing.T) {
	t.Parallel()

	record, encoded := decodeRecord(t, `{"MESSAGE":"no time"}`)

	for name, filter := range map[string]Filter{
		"since": {Since: time.Unix(1, 0)},
		"until": {Until: time.Now()},
	} {
		if filter.match(record, encoded) {
			t.Errorf("%s: record without timestamp passed", name)
		}
	}

	if !(Filter{}).match(record, encoded) {
		t.Error("record without timestamp must pass when no time bound is set")
	}
}

func TestParseFieldFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  FieldFilter
		ok    bool
	}{
		{"a=b", FieldFilter{Key: "a", Value: "b"}, true},
		{"a!=b", FieldFilter{Key: "a", Value: "b", Negate: true}, true},
		{"a=", FieldFilter{Key: "a"}, true},
		{"a=b=c", FieldFilter{Key: "a", Value: "b=c"}, true},
		{"=b", FieldFilter{}, false},
		{"!=b", FieldFilter{}, false},
		{"plain", FieldFilter{}, false},
		{"", FieldFilter{}, false},
	}

	for _, tt := range tests {
		got, ok := ParseFieldFilter(tt.input)
		if ok != tt.ok || got != tt.want {
			t.Errorf("ParseFieldFilter(%q) = %+v, %v", tt.input, got, ok)
		}
	}
}
