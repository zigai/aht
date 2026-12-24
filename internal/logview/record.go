// Package logview reads, filters, and renders background tracker log records.
package logview

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	levelTrace = "trace"
	levelDebug = "debug"
	levelInfo  = "info"
	levelWarn  = "warn"
	levelError = "error"
	levelFatal = "fatal"
	levelPanic = "panic"

	journalPriorityError   = 3
	journalPriorityWarning = 4
	journalPriorityInfo    = 6
	maxByteValue           = 255
)

var (
	ErrMalformedRecord = errors.New("malformed log record")

	levelOrder = []string{
		levelTrace,
		levelDebug,
		levelInfo,
		levelWarn,
		levelError,
		levelFatal,
		levelPanic,
	}
)

// Record is one normalized log entry. Fields holds structured values,
// including non-string time, level, component, and message values.
type Record struct {
	Time      time.Time
	Level     string
	Component string
	Message   string
	Fields    map[string]any
	cursor    string
}

// ParseLevel accepts the minimum levels users may filter by.
func ParseLevel(value string) (string, bool) {
	level := normalizeLevel(value)
	switch level {
	case levelTrace, levelDebug, levelInfo, levelWarn, levelError:
		return level, true
	default:
		return "", false
	}
}

// DecodeJournalEntry converts one `journalctl --output=json` line into a
// record. A MESSAGE that is itself a JSON object contributes its fields.
func DecodeJournalEntry(line []byte) (Record, error) {
	trimmed := bytes.TrimSpace(line)
	if !json.Valid(trimmed) {
		return Record{}, ErrMalformedRecord
	}

	entry, err := decodeObject(trimmed)
	if err != nil {
		return Record{}, ErrMalformedRecord
	}

	record := Record{
		Time:      journalTime(entry),
		Level:     journalLevel(entry),
		Component: journalComponent(entry),
		Message:   journalString(entry, "MESSAGE"),
		Fields:    map[string]any{},
		cursor:    journalString(entry, "__CURSOR"),
	}

	if pid, err := strconv.ParseInt(journalString(entry, "_PID"), 10, 64); err == nil {
		record.Fields["pid"] = json.Number(strconv.FormatInt(pid, 10))
	}

	return record.withStructuredMessage(), nil
}

// EncodeJSON renders the record as one compact JSON object with the base
// fields first and the remaining fields in key order.
func (r Record) EncodeJSON() ([]byte, error) {
	var out bytes.Buffer

	out.WriteByte('{')

	first := true
	write := func(key string, value any) error {
		if !first {
			out.WriteByte(',')
		}

		first = false

		if err := encodeJSONValue(&out, key); err != nil {
			return err
		}

		out.WriteByte(':')

		return encodeJSONValue(&out, value)
	}

	if raw, ok := r.Fields["time"]; ok {
		if err := write("time", raw); err != nil {
			return nil, err
		}
	} else if !r.Time.IsZero() {
		if err := write("time", r.Time.UTC().Format(time.RFC3339Nano)); err != nil {
			return nil, err
		}
	}

	for _, base := range []struct{ key, value string }{
		{"level", r.Level},
		{"component", r.Component},
		{"message", r.Message},
	} {
		if err := write(base.key, r.baseFieldValue(base.key, base.value)); err != nil {
			return nil, err
		}
	}

	for _, key := range sortedExtraFieldKeys(r.Fields) {
		if err := write(key, r.Fields[key]); err != nil {
			return nil, err
		}
	}

	out.WriteByte('}')

	return out.Bytes(), nil
}

func (r Record) baseFieldValue(key string, fallback string) any {
	if raw, ok := r.Fields[key]; ok && (key != "message" || fallback == "") {
		return raw
	}

	return fallback
}

func sortedExtraFieldKeys(fields map[string]any) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		switch key {
		case "time", "level", "component", "message":
			continue
		}

		keys = append(keys, key)
	}

	slices.Sort(keys)

	return keys
}

func (r Record) value(key string) (any, bool) {
	switch key {
	case "time":
		if r.Time.IsZero() {
			return nil, false
		}

		return r.Time.UTC().Format(time.RFC3339Nano), true
	case "level":
		return r.Level, true
	case "component":
		return r.Component, true
	case "message":
		return r.Message, true
	default:
		value, ok := r.Fields[key]

		return value, ok
	}
}

func (r Record) withStructuredMessage() Record {
	trimmed := strings.TrimSpace(r.Message)
	if !strings.HasPrefix(trimmed, "{") || !json.Valid([]byte(trimmed)) {
		return r
	}

	fields, err := decodeObject([]byte(trimmed))
	if err != nil {
		return r
	}

	_, hasMessage := fields["message"].(string)
	r.Message = ""

	for key, value := range fields {
		applyStructuredField(&r, key, value, hasMessage)
	}

	return r
}

func applyStructuredField(r *Record, key string, value any, hasMessage bool) {
	text, isText := value.(string)
	if !isText {
		r.Fields[key] = value

		return
	}

	switch {
	case key == "time":
		if parsed, ok := parseRecordTime(text); ok {
			r.Time = parsed
		}
	case key == "level":
		r.Level = normalizeLevel(text)
	case key == "component":
		r.Component = text
	case key == "message", key == "msg" && !hasMessage:
		r.Message = text
	default:
		r.Fields[key] = value
	}
}

func decodeObject(data []byte) (map[string]any, error) {
	var object map[string]any

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()

	if err := decoder.Decode(&object); err != nil {
		return nil, fmt.Errorf("decode JSON object: %w", err)
	}

	if object == nil {
		return nil, ErrMalformedRecord
	}

	return object, nil
}

func encodeJSONValue(out *bytes.Buffer, value any) error {
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)

	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode log record: %w", err)
	}

	out.Truncate(out.Len() - 1)

	return nil
}

func journalTime(entry map[string]any) time.Time {
	for _, key := range []string{"_SOURCE_REALTIME_TIMESTAMP", "__REALTIME_TIMESTAMP"} {
		micros, err := strconv.ParseInt(journalString(entry, key), 10, 64)
		if err == nil && micros > 0 {
			return time.UnixMicro(micros).UTC()
		}
	}

	return time.Time{}
}

func journalLevel(entry map[string]any) string {
	priority, err := strconv.Atoi(journalString(entry, "PRIORITY"))
	if err != nil {
		return levelInfo
	}

	switch {
	case priority <= journalPriorityError:
		return levelError
	case priority == journalPriorityWarning:
		return levelWarn
	case priority <= journalPriorityInfo:
		return levelInfo
	default:
		return levelDebug
	}
}

func journalComponent(entry map[string]any) string {
	for _, key := range []string{"SYSLOG_IDENTIFIER", "_SYSTEMD_USER_UNIT", "_COMM"} {
		if value := journalString(entry, key); value != "" {
			return value
		}
	}

	return ""
}

// journalString reads a journald JSON field. Journald encodes binary values as
// byte arrays and repeated fields as arrays of values; the first value wins.
func journalString(entry map[string]any, key string) string {
	switch value := entry[key].(type) {
	case string:
		return value
	case []any:
		if text, ok := journalBytes(value); ok {
			return text
		}

		for _, item := range value {
			switch inner := item.(type) {
			case string:
				return inner
			case []any:
				if text, ok := journalBytes(inner); ok {
					return text
				}
			}
		}
	}

	return ""
}

func journalBytes(values []any) (string, bool) {
	data := make([]byte, 0, len(values))

	for _, item := range values {
		number, ok := item.(json.Number)
		if !ok {
			return "", false
		}

		value, err := strconv.Atoi(number.String())
		if err != nil || value < 0 || value > maxByteValue {
			return "", false
		}

		data = append(data, byte(value))
	}

	return string(data), true
}

func normalizeLevel(value string) string {
	level := strings.ToLower(strings.TrimSpace(value))
	if level == "warning" {
		return levelWarn
	}

	return level
}

func levelRank(level string) int {
	if rank := slices.Index(levelOrder, normalizeLevel(level)); rank >= 0 {
		return rank
	}

	return slices.Index(levelOrder, levelInfo)
}

func parseRecordTime(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, false
	}

	return parsed, true
}
