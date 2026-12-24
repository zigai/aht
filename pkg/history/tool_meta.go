package history

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxToolCallBytes caps the searchable text of one tool call, so large
	// write or patch payloads cannot bloat the index; names and paths are read
	// from the whole call first.
	maxToolCallBytes = 512
	maxPathBytes     = 4096
	maxToolNameBytes = 128
	maxToolDepth     = 16
)

// patchHeaders are the file lines of an apply_patch envelope.
var patchHeaders = []string{"*** Update File:", "*** Add File:", "*** Delete File:", "*** Move to:"}

// pathKeys are tool argument names, lowercased without separators, whose
// string values name files.
var pathKeys = []string{
	"path",
	"filepath",
	"targetfile",
	"absolutepath",
	"filename",
	"file",
	"oldpath",
	"newpath",
	"notebookpath",
}

// toolHits records which tool filters a conversation satisfies: a file
// pattern matched a path its tool calls name, and a tool name matched a tool
// it invoked.
type toolHits struct {
	matchedFiles bool
	matchedTools bool
}

// toolCall is the tool names and normalized file paths one tool call names.
type toolCall struct {
	names []string
	paths []string
}

func (h toolHits) or(other toolHits) toolHits {
	return toolHits{
		matchedFiles: h.matchedFiles || other.matchedFiles,
		matchedTools: h.matchedTools || other.matchedTools,
	}
}

func (f Filter) filtersTools() bool { return len(f.Files) > 0 || len(f.Tools) > 0 }

// acceptsToolHits reports whether a conversation with these hits satisfies
// every set tool filter.
func (f Filter) acceptsToolHits(hits toolHits) bool {
	return (len(f.Files) == 0 || hits.matchedFiles) && (len(f.Tools) == 0 || hits.matchedTools)
}

// toolHits matches one tool call against filters whose Files and Tools are
// already normalized.
func (f Filter) toolHits(call toolCall) toolHits {
	var hits toolHits

	for _, name := range call.names {
		hits.matchedTools = hits.matchedTools || slices.Contains(f.Tools, name)
	}

	for _, path := range call.paths {
		hits.matchedFiles = hits.matchedFiles || slices.ContainsFunc(
			f.Files,
			func(pattern string) bool { return strings.Contains(path, pattern) },
		)
	}

	return hits
}

// normalizeToolFilter folds a --file pattern or --tool name like the stored
// paths and names it is compared with.
func normalizeToolFilter(values []string) []string {
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		if value = fold(strings.TrimSpace(value)); !slices.Contains(normalized, value) {
			normalized = append(normalized, value)
		}
	}

	return normalized
}

// capToolCall bounds the searchable text of a tool call at a rune boundary.
func capToolCall(text string) string {
	if len(text) <= maxToolCallBytes {
		return text
	}

	end := maxToolCallBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}

	return text[:end]
}

// parseToolCall reads the tool names and file paths of one tool-call part.
// Harnesses store calls as a JSON call or array of calls, as a tool name
// followed by JSON arguments (several such calls may follow each other), or as
// a tool name followed by "Key: value" argument lines or an apply_patch
// envelope. Names are folded; paths are cleaned and folded for matching.
func parseToolCall(body string) toolCall {
	var call toolCall

	text := strings.TrimSpace(body)
	if text == "" {
		return call
	}

	if (text[0] == '[' || text[0] == '{') && call.jsonCalls(text) {
		return call
	}

	call.namedCalls(text)

	return call
}

func (call *toolCall) jsonCalls(text string) bool {
	decoder := json.NewDecoder(strings.NewReader(text))

	var (
		values []any
		end    int64
	)

	for {
		var value any
		if err := decoder.Decode(&value); err != nil {
			break
		}

		values = append(values, value)
		end = decoder.InputOffset()
	}

	if len(values) == 0 || strings.TrimSpace(text[end:]) != "" {
		return false
	}

	for _, value := range values {
		if calls, ok := value.([]any); ok {
			for _, element := range calls {
				call.jsonCall(element)
			}

			continue
		}

		call.jsonCall(value)
	}

	return true
}

func (call *toolCall) jsonCall(value any) {
	if object, ok := value.(map[string]any); ok {
		function, _ := object["function"].(map[string]any)
		for _, candidate := range []any{function["name"], object["name"], object["toolName"], object["tool"]} {
			if name, ok := candidate.(string); ok && call.addName(name) {
				break
			}
		}
	}

	call.walk(value, 0)
}

// namedCalls reads calls written as a name and arguments, as consecutive
// "name {json}" calls end to end, or as a name and free-form argument lines.
func (call *toolCall) namedCalls(text string) {
	for rest := text; ; {
		rest = strings.TrimLeftFunc(rest, unicode.IsSpace)
		if rest == "" {
			return
		}

		end := strings.IndexFunc(rest, func(r rune) bool {
			return unicode.IsSpace(r) || r == '{' || r == '[' || r == '('
		})
		if end < 0 {
			end = len(rest)
		}

		call.addName(rest[:end])

		rest = strings.TrimLeft(rest[end:], " \t")
		if rest == "" || (rest[0] != '{' && rest[0] != '[') {
			call.argumentLines(rest)
			return
		}

		decoder := json.NewDecoder(strings.NewReader(rest))

		var arguments any
		if decoder.Decode(&arguments) != nil {
			call.argumentLines(rest)
			return
		}

		call.walk(arguments, 0)

		rest = rest[decoder.InputOffset():]
	}
}

// argumentLines reads "Key: value" argument lines and apply_patch headers.
func (call *toolCall) argumentLines(text string) {
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if call.patchHeader(line) {
			continue
		}

		if key, value, ok := strings.Cut(line, ":"); ok && pathKey(key) {
			call.addPath(value)
		}
	}
}

func (call *toolCall) patchHeader(line string) bool {
	for _, header := range patchHeaders {
		if path, ok := strings.CutPrefix(line, header); ok {
			call.addPath(path)
			return true
		}
	}

	return false
}

func (call *toolCall) walk(value any, depth int) {
	if depth > maxToolDepth {
		return
	}

	switch value := value.(type) {
	case map[string]any:
		for key, nested := range value {
			if pathKey(key) {
				call.addPaths(nested)
			}

			call.walk(nested, depth+1)
		}
	case []any:
		for _, nested := range value {
			call.walk(nested, depth+1)
		}
	case string:
		call.walkString(value, depth)
	}
}

// walkString reads JSON-encoded arguments and apply_patch envelopes held in
// string values.
func (call *toolCall) walkString(value string, depth int) {
	if trimmed := strings.TrimSpace(value); trimmed != "" &&
		(trimmed[0] == '{' || trimmed[0] == '[') {
		var nested any
		if json.Unmarshal([]byte(trimmed), &nested) == nil {
			call.walk(nested, depth+1)
			return
		}
	}

	if !strings.Contains(value, "*** ") {
		return
	}

	for line := range strings.Lines(value) {
		call.patchHeader(strings.TrimSpace(line))
	}
}

func (call *toolCall) addPaths(value any) {
	switch value := value.(type) {
	case string:
		call.addPath(value)
	case []any:
		for _, element := range value {
			if path, ok := element.(string); ok {
				call.addPath(path)
			}
		}
	}
}

func (call *toolCall) addPath(path string) {
	path = strings.TrimSpace(path)
	if path == "" || len(path) > maxPathBytes || strings.ContainsAny(path, "\n\x00") {
		return
	}

	if path = fold(filepath.Clean(path)); !slices.Contains(call.paths, path) {
		call.paths = append(call.paths, path)
	}
}

func (call *toolCall) addName(name string) bool {
	if name == "" || len(name) > maxToolNameBytes ||
		strings.IndexFunc(name, func(r rune) bool { return !toolNameRune(r) }) >= 0 {
		return false
	}

	if name = fold(name); !slices.Contains(call.names, name) {
		call.names = append(call.names, name)
	}

	return true
}

func toolNameRune(r rune) bool {
	return r == '_' || r == '-' || r == '.' || r == ':' || r == '/' || unicode.IsLetter(r) ||
		unicode.IsDigit(r)
}

func pathKey(key string) bool {
	normalized := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || unicode.IsSpace(r) {
			return -1
		}

		return unicode.ToLower(r)
	}, key)

	return slices.Contains(pathKeys, normalized)
}
