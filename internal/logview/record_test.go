package logview

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDecodeJournalEntryPlainMessage(t *testing.T) {
	t.Parallel()

	line := `{"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1700000000123456","PRIORITY":"3",` +
		`"SYSLOG_IDENTIFIER":"systemd","_PID":"7","MESSAGE":"Stopped"}`

	record, err := DecodeJournalEntry([]byte(line))
	if err != nil {
		t.Fatal(err)
	}

	if record.Level != "error" || record.Component != "systemd" || record.Message != "Stopped" ||
		record.cursor != "c1" || !record.Time.Equal(time.UnixMicro(1_700_000_000_123_456)) {
		t.Fatalf("unexpected record %+v", record)
	}

	if pid, _ := record.Fields["pid"].(json.Number); pid.String() != "7" {
		t.Fatalf("pid = %v", record.Fields["pid"])
	}
}

func TestDecodeJournalEntryPriorities(t *testing.T) {
	t.Parallel()

	for priority, want := range map[string]string{
		"0": "error", "3": "error", "4": "warn", "5": "info", "6": "info", "7": "debug", "": "info",
	} {
		line := `{"PRIORITY":"` + priority + `","MESSAGE":"m"}`
		if priority == "" {
			line = `{"MESSAGE":"m"}`
		}

		record, err := DecodeJournalEntry([]byte(line))
		if err != nil || record.Level != want {
			t.Fatalf("priority %q: level %q err %v, want %q", priority, record.Level, err, want)
		}
	}
}

func TestDecodeJournalEntryNestedJSONMessage(t *testing.T) {
	t.Parallel()

	nested := `{"time":"2026-01-02T03:04:05Z","level":"WARNING","component":"observer",` +
		`"message":"degraded","status":"failed","count":12345678901234567890}`
	line := `{"PRIORITY":"6","SYSLOG_IDENTIFIER":"aht","MESSAGE":` + quote(nested) + `}`

	record, err := DecodeJournalEntry([]byte(line))
	if err != nil {
		t.Fatal(err)
	}

	if record.Level != "warn" || record.Component != "observer" || record.Message != "degraded" ||
		!record.Time.Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("unexpected record %+v", record)
	}

	encoded, err := record.EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(encoded), `"count":12345678901234567890`) ||
		!strings.Contains(string(encoded), `"status":"failed"`) {
		t.Fatalf("encoded = %s", encoded)
	}
}

func TestDecodeJournalEntryBinaryMessage(t *testing.T) {
	t.Parallel()

	record, err := DecodeJournalEntry([]byte(`{"MESSAGE":[104,105],"SYSLOG_IDENTIFIER":["a","b"]}`))
	if err != nil || record.Message != "hi" || record.Component != "a" {
		t.Fatalf("record %+v err %v", record, err)
	}
}

func TestDecodeJournalEntryRejectsNonObjects(t *testing.T) {
	t.Parallel()

	for _, line := range []string{"", "nope", "[1]", "null", `"s"`, "{"} {
		if _, err := DecodeJournalEntry([]byte(line)); err == nil {
			t.Errorf("%q decoded without error", line)
		}
	}
}

func TestParseLevel(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]string{
		"trace": "trace", "DEBUG": "debug", "Info": "info", "warning": "warn", "warn": "warn", "error": "error",
	} {
		if got, ok := ParseLevel(input); !ok || got != want {
			t.Errorf("ParseLevel(%q) = %q, %v", input, got, ok)
		}
	}

	for _, input := range []string{"", "fatal", "loud"} {
		if _, ok := ParseLevel(input); ok {
			t.Errorf("ParseLevel(%q) accepted", input)
		}
	}
}

func TestEncodeJSONStructuredNonStringBaseFields(t *testing.T) {
	t.Parallel()

	line := []byte(
		`{"MESSAGE":"{\"time\":123,\"level\":2,\"component\":99,\"message\":42,\"msg\":\"fallback\"}"}`,
	)

	record, err := DecodeJournalEntry(line)
	if err != nil {
		t.Fatal(err)
	}

	if record.Message != "fallback" {
		t.Fatalf("message = %q, want fallback", record.Message)
	}

	encoded, err := record.EncodeJSON()
	if err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{`"time":`, `"level":`, `"component":`, `"message":`} {
		if strings.Count(string(encoded), key) != 1 {
			t.Errorf("key %s count != 1 in %s", key, encoded)
		}
	}
}

func quote(value string) string {
	var out strings.Builder

	out.WriteByte('"')

	for _, r := range value {
		if r == '"' || r == '\\' {
			out.WriteByte('\\')
		}

		out.WriteRune(r)
	}

	out.WriteByte('"')

	return out.String()
}
