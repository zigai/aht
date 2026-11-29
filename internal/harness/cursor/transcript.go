package cursor

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	transcriptExtension = ".jsonl"
	userQueryBlock      = "user_query"
	// Cursor appends each redacted reasoning block to the message text as this line.
	redactedReasoning = "[REDACTED]"
)

// Cursor writes agent transcripts under projects/<slug>/agent-transcripts as
// <id>/<id>.jsonl, subagents as <parent>/subagents/<id>.jsonl, and older
// sessions as <id>.jsonl. Its chats/<workspace hash>/<id>/store.db files are a
// content-addressed blob store of protobuf state that duplicates these
// transcripts, so only their meta.json sidecars are read, for titles and times.
func (cursorHarness) Transcript() transcript.Reader {
	return transcript.Reader{
		Patterns:       []string{"*" + transcriptExtension},
		Sources:        transcriptSources,
		SkipDirectory:  skipTranscriptDirectory,
		SkipFile:       skipTranscriptFile,
		SourceMetadata: transcriptSourceMetadata,
		Initialize:     initializeTranscript,
		Extra:          transcriptExtra,
		Record:         readTranscriptRecord,
		UserParts:      userQueryParts,
	}
}

func transcriptSources(home string) ([]string, error) {
	return []string{filepath.Join(home, ".cursor")}, nil
}

func skipTranscriptDirectory(path string) bool {
	// The Cursor home also holds extensions, plugins, chat blob stores, and
	// per-project MCP, canvas, and terminal trees that never hold transcripts.
	pattern := [...]string{"projects", "*", transcriptsDirectory, "*", subagentsDirectory}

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

func skipTranscriptFile(path string) bool {
	_, ok := parseTranscriptPath(path)
	return !ok
}

func readTranscriptRecord(
	ctx context.Context,
	decoder *transcript.Decoder,
	record transcript.Record,
	line int,
) {
	if len(record["message"]) == 0 {
		// turn_ended closes each turn and metadata carries a generated overview.
		switch transcript.Str(record, "type") {
		case "turn_ended", "metadata":
			*decoder.Recognized = true
		}

		return
	}

	role, ok := transcript.RecognizedRole(transcript.Str(record, "role"))
	if !ok {
		return
	}

	*decoder.Recognized = true

	content := transcript.Obj(record, "message")["content"]
	for _, part := range transcript.MessageParts(content, role, true) {
		text := part.Text
		if part.Role == "assistant" {
			text = trimRedactedReasoning(text)
		}

		if strings.TrimSpace(text) != "" {
			decoder.Capture(ctx, part.Role, text, "", line, time.Time{})
		}
	}
}

func trimRedactedReasoning(text string) string {
	lines := strings.Split(text, "\n")

	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == redactedReasoning {
		end--
	}

	return strings.TrimSpace(strings.Join(lines[:end], "\n"))
}

// userQueryParts splits a user message into the typed <user_query> text and
// the context blocks Cursor leaves beside it.
func userQueryParts(body string) []transcript.TextPart {
	text := strings.TrimSpace(body)

	var typed, injected []string

	for {
		name, content, rest, ok := transcript.LeadingBlock(text)
		if !ok {
			break
		}

		if name == userQueryBlock {
			typed = append(typed, strings.TrimSpace(content))
		} else {
			injected = append(injected, strings.TrimSpace(text[:len(text)-len(rest)]))
		}

		text = strings.TrimSpace(rest)
	}

	// An unterminated query, or text after the blocks, is typed input.
	text = strings.TrimSpace(strings.TrimPrefix(text, "<"+userQueryBlock+">"))
	if text != "" {
		typed = append(typed, text)
	}

	return transcript.UserParts(strings.Join(injected, "\n"), strings.Join(typed, "\n"))
}
