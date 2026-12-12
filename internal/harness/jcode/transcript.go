package jcode

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

func readTranscriptDocument(ctx context.Context, dec *transcript.Decoder, data []byte) error {
	var doc transcript.Record
	if json.Unmarshal(data, &doc) != nil {
		return transcript.ErrInvalidRecord
	}

	sessionID := transcript.Str(doc, "id")
	if sessionID == "" {
		return transcript.ErrUnknownFormat
	}

	messages, err := parseStoredMessages(doc["messages"])
	if err != nil {
		return err
	}

	*dec.Recognized = true
	dec.Conversation.SessionID = sessionID
	dec.Conversation.ParentSessionID = transcript.Str(doc, "parent_id")
	dec.Conversation.Title = transcript.Str(doc, "title")
	dec.Conversation.CustomTitle = transcript.Str(doc, "custom_title")
	dec.Conversation.Model = transcript.Str(doc, "model")
	dec.Conversation.CreatedAt = transcript.ParseTime(doc["created_at"])
	dec.Conversation.UpdatedAt = transcript.ParseTime(doc["updated_at"])

	if workingDir := jcodeWorkingDir(doc); workingDir != "" {
		dec.Conversation.CWD = workingDir
		dec.Conversation.ProjectRoot = workingDir
	}

	for index, msg := range messages {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read jcode transcript: %w", err)
		}

		if isContextDisplayRole(transcript.Str(msg, "display_role")) {
			continue
		}

		dec.Message(
			ctx,
			msg,
			transcript.Str(msg, "id"),
			index+1,
			transcript.ParseTime(msg["timestamp"]),
		)
	}

	return nil
}

func parseStoredMessages(raw json.RawMessage) ([]transcript.Record, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}

	var messages []transcript.Record
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, transcript.ErrUnknownFormat
	}

	return messages, nil
}

func jcodeWorkingDir(doc transcript.Record) string {
	if dir := strings.TrimSpace(transcript.Str(doc, "working_dir")); dir != "" {
		return dir
	}

	if env := transcript.Obj(doc, "env_snapshot"); len(env) > 0 {
		if dir := strings.TrimSpace(transcript.Str(env, "working_dir")); dir != "" {
			return dir
		}
	}

	return ""
}

func isContextDisplayRole(displayRole string) bool {
	switch strings.ToLower(strings.TrimSpace(displayRole)) {
	case "system", "background_task", "file_activity":
		return true
	default:
		return false
	}
}

func (jcodeHarness) Transcript() transcript.Reader {
	return transcript.Reader{
		DefaultFormat: transcript.FormatDocument,
		Patterns:      []string{"*.json"},
		Sources:       transcriptSources,
		Document:      readTranscriptDocument,
	}
}

func transcriptSources(home string) ([]string, error) {
	return []string{
		filepath.Join(
			transcript.EnvPath("JCODE_HOME", filepath.Join(home, ".jcode")),
			"sessions",
		),
	}, nil
}
