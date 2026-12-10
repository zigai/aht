package logview

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type FieldFilter struct {
	Key    string
	Value  string
	Negate bool
}

//exhaustruct:optional
type Filter struct {
	Level             string
	Components        []string
	ExcludeComponents []string
	Fields            []FieldFilter
	Since             time.Time
	Until             time.Time
	Grep              *regexp.Regexp
	InvertGrep        bool
}

// ParseFieldFilter parses key=value or key!=value.
func ParseFieldFilter(raw string) (FieldFilter, bool) {
	eq := strings.IndexByte(raw, '=')
	if eq <= 0 {
		return FieldFilter{}, false
	}

	keyPart, negate := strings.CutSuffix(raw[:eq], "!")

	key := strings.TrimSpace(keyPart)
	if key == "" {
		return FieldFilter{}, false
	}

	return FieldFilter{Key: key, Value: raw[eq+1:], Negate: negate}, true
}

func (f Filter) hasRecordFilter() bool {
	return f.Level != "" ||
		len(f.Components) > 0 ||
		len(f.ExcludeComponents) > 0 ||
		len(f.Fields) > 0 ||
		!f.Since.IsZero() ||
		!f.Until.IsZero()
}

func (f Filter) zero() bool {
	return !f.hasRecordFilter() && f.Grep == nil
}

// match reports whether record passes the filter. encoded is the record's
// compact JSON form, which --grep matches against.
func (f Filter) match(record Record, encoded []byte) bool {
	if f.Grep != nil && f.Grep.Match(encoded) == f.InvertGrep {
		return false
	}

	if f.Level != "" && levelRank(record.Level) < levelRank(f.Level) {
		return false
	}

	if len(f.Components) > 0 && !containsFold(f.Components, record.Component) {
		return false
	}

	if containsFold(f.ExcludeComponents, record.Component) {
		return false
	}

	for _, field := range f.Fields {
		value, ok := record.value(field.Key)
		if (ok && fieldValueEquals(value, field.Value)) == field.Negate {
			return false
		}
	}

	return f.matchTime(record.Time)
}

func (f Filter) matchTime(at time.Time) bool {
	if f.Since.IsZero() && f.Until.IsZero() {
		return true
	}

	if at.IsZero() {
		return false
	}

	if !f.Since.IsZero() && at.Before(f.Since) {
		return false
	}

	return f.Until.IsZero() || !at.After(f.Until)
}

func containsFold(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(item, target) {
			return true
		}
	}

	return false
}

func fieldValueEquals(value any, expected string) bool {
	switch v := value.(type) {
	case string:
		return v == expected
	case json.Number:
		return v.String() == expected
	case bool:
		return strconv.FormatBool(v) == expected
	case nil:
		return expected == "null"
	default:
		encoded, err := json.Marshal(v)

		return err == nil && string(encoded) == expected
	}
}
