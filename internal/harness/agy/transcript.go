package agy

import (
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	fullTranscriptName    = "transcript_full.jsonl"
	compactTranscriptName = "transcript.jsonl"
	userRequestBlock      = "USER_REQUEST"
)

type toolCall struct {
	Name string                     `json:"name"`
	Args map[string]json.RawMessage `json:"args"`
}

func (agyHarness) Transcript() transcript.Reader {
	return transcript.Reader{
		Patterns:       []string{fullTranscriptName, compactTranscriptName},
		Sources:        transcriptSources,
		SkipDirectory:  skipTranscriptDirectory,
		SelectFiles:    selectTranscriptFiles,
		SourceMetadata: transcriptSourceMetadata,
		Initialize:     initializeTranscript,
		Extra:          transcriptExtra,
		Record:         readTranscriptRecord,
		UserParts:      userRequestParts,
		LocalTitles:    true,
	}
}

func selectTranscriptFiles(names []string) []string {
	if !slices.Contains(names, fullTranscriptName) {
		return names
	}

	selected := make([]string, 0, len(names))
	for _, name := range names {
		if name != compactTranscriptName {
			selected = append(selected, name)
		}
	}

	return selected
}

func transcriptSources(home string) ([]string, error) {
	return []string{filepath.Join(home, ".gemini", "antigravity-cli")}, nil
}

func skipTranscriptDirectory(path string) bool {
	// Only brain/<id>/.system_generated/logs holds transcripts; the rest of the
	// application directory has caches, scratch trees, and chunks that duplicate them.
	pattern := [...]string{"brain", "*", ".system_generated", "logs"}

	parts := strings.Split(filepath.ToSlash(path), "/")
	if len(parts) > len(pattern) {
		return true
	}

	for i, part := range parts {
		if pattern[i] != "*" && part != pattern[i] {
			return true
		}
	}

	return false
}

func readTranscriptRecord(
	ctx context.Context,
	decoder *transcript.Decoder,
	record transcript.Record,
	line int,
) {
	kind := transcript.Str(record, "type")
	if kind == "" || len(record["step_index"]) == 0 {
		return
	}

	*decoder.Recognized = true

	id := string(record["step_index"])
	at := transcript.ParseTime(record["created_at"])
	capture := func(role string, body string) {
		if strings.TrimSpace(body) != "" {
			decoder.Capture(ctx, role, body, id, line, at)
		}
	}
	content := transcript.Str(record, "content")

	switch kind {
	case "USER_INPUT":
		capture("user", content)
	case "PLANNER_RESPONSE":
		if model := transcript.Str(record, "model"); model != "" {
			decoder.Conversation.Model = model
		}

		capture("assistant", content)

		for _, call := range toolCalls(record["tool_calls"]) {
			capture(transcript.ToolCallRole, call)
		}
	case "SYSTEM_MESSAGE", "CHECKPOINT", "ERROR_MESSAGE", "CONVERSATION_HISTORY":
		capture("context", content)
	default:
		// GENERIC and the typed step kinds (VIEW_FILE, RUN_COMMAND, ...) hold tool results.
		capture(transcript.ToolOutputRole, content)
	}
}

func toolCalls(raw json.RawMessage) []string {
	var calls []toolCall
	if len(raw) == 0 || json.Unmarshal(raw, &calls) != nil {
		return nil
	}

	texts := make([]string, 0, len(calls))
	for _, call := range calls {
		lines := []string{call.Name}
		for _, key := range slices.Sorted(maps.Keys(call.Args)) {
			lines = append(lines, key+": "+argumentText(call.Args[key]))
		}

		texts = append(texts, strings.TrimSpace(strings.Join(lines, "\n")))
	}

	return texts
}

func argumentText(value json.RawMessage) string {
	// Arguments are JSON-encoded strings. Decode one level only: history search
	// prefilters raw transcript bytes, so indexed text must stay one JSON
	// encoding away from the file.
	var encoded string
	if json.Unmarshal(value, &encoded) != nil {
		return string(value)
	}

	return encoded
}

func userRequestParts(body string) []transcript.TextPart {
	text := strings.TrimSpace(body)

	var typed, injected []string

	for {
		name, content, rest, ok := transcript.LeadingBlock(text)
		if !ok {
			break
		}

		block := strings.TrimSpace(text[:len(text)-len(rest)])
		if name == userRequestBlock {
			typed = append(typed, strings.TrimSpace(content))
		} else {
			injected = append(injected, block)
		}

		text = strings.TrimSpace(rest)
	}

	// A truncated or unterminated request keeps its text as typed input.
	text = strings.TrimSpace(strings.TrimPrefix(text, "<"+userRequestBlock+">"))
	if text != "" {
		typed = append(typed, text)
	}

	return transcript.UserParts(strings.Join(injected, "\n"), strings.Join(typed, "\n"))
}
