package fx

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	fxSessionsVersionDir = "v2"
	fxLogFileName        = "log.jsonl"
	fxIndexFileName      = "index.jsonl"
	sha256HexLength      = 64
	maxBlobOutputBytes   = 1 << 20
)

func (fxHarness) Transcript() transcript.Reader {
	return transcript.Reader{
		DefaultFormat: transcript.FormatJSONL,
		Patterns:      []string{fxLogFileName},
		Sources:       transcriptSources,
		SkipDirectory: skipSessionDirectory,
		Initialize:    initializeTranscript,
		Record:        readTranscriptRecord,
	}
}

func transcriptSources(home string) ([]string, error) {
	return []string{
		filepath.Join(
			transcript.EnvPath("FX_HOME", filepath.Join(home, ".fx")),
			"sessions",
			fxSessionsVersionDir,
		),
	}, nil
}

func skipSessionDirectory(name string) bool {
	switch name {
	case ".tmp", ".trash", "blobs":
		return true
	default:
		return false
	}
}

func initializeTranscript(dec *transcript.Decoder) {
	dir := filepath.Dir(dec.Conversation.Path)
	if base := cleanSessionID(filepath.Base(dir)); base != "" {
		dec.Conversation.SessionID = base
	}
}

func readTranscriptRecord(
	ctx context.Context,
	dec *transcript.Decoder,
	record transcript.Record,
	line int,
) {
	kind := transcript.Str(record, "kind")
	if kind == "" {
		return
	}

	at := transcript.ParseTime(record["ts"])

	switch kind {
	case "session_created":
		readSessionCreated(dec, record, at)
	case "set":
		readSessionSetting(dec, record, at)
	case "item":
		readSessionItem(ctx, dec, record, line, at)
	case "turn_started", "turn_committed", "turn_interrupted",
		"compacted", "child_spawned", "child_finished",
		"snapshot", "closed",
		"input_accepted", "input_delivered", "input_withdrawn",
		"turn_canceling":
		markRecognized(dec, at)
	}
}

func readSessionCreated(dec *transcript.Decoder, record transcript.Record, at time.Time) {
	markRecognized(dec, at)

	if id := strings.TrimSpace(transcript.Str(record, "id")); id != "" {
		dec.Conversation.SessionID = id
	}

	if workspace := strings.TrimSpace(transcript.Str(record, "workspace")); workspace != "" {
		dec.Conversation.CWD = workspace
		dec.Conversation.ProjectRoot = workspace
	}

	if parent := strings.TrimSpace(transcript.Str(record, "parent")); parent != "" {
		dec.Conversation.ParentSessionID = parent
	}

	if !at.IsZero() &&
		(dec.Conversation.CreatedAt.IsZero() || at.Before(dec.Conversation.CreatedAt)) {
		dec.Conversation.CreatedAt = at
	}
}

func readSessionSetting(dec *transcript.Decoder, record transcript.Record, at time.Time) {
	markRecognized(dec, at)

	switch transcript.Str(record, "key") {
	case "title":
		if title := strings.TrimSpace(transcript.Str(record, "value")); title != "" {
			dec.Conversation.Title = title
		}
	case "prefs":
		prefs := transcript.Obj(record, "value")
		if model := strings.TrimSpace(transcript.Str(prefs, "model")); model != "" {
			dec.Conversation.Model = model
		}
	case "workspace":
		if workspace := strings.TrimSpace(transcript.Str(record, "value")); workspace != "" {
			dec.Conversation.CWD = workspace
			dec.Conversation.ProjectRoot = workspace
		}
	}
}

func readSessionItem(
	ctx context.Context,
	dec *transcript.Decoder,
	record transcript.Record,
	line int,
	at time.Time,
) {
	markRecognized(dec, at)

	data := transcript.Obj(record, "data")
	if len(data) == 0 {
		return
	}

	id := recordSeqID(record["seq"])

	switch transcript.Str(record, "type") {
	case "user", "steering":
		emitTextRecord(ctx, dec, "user", transcript.Str(data, "text"), id, line, at)
	case "assistant":
		emitTextRecord(ctx, dec, "assistant", transcript.Str(data, "text"), id, line, at)
	case "interrupted":
		emitTextRecord(ctx, dec, "assistant", transcript.Str(data, "assistant"), id, line, at)
	case "tool_call":
		emitToolCallRecord(ctx, dec, data, id, line, at)
	case "tool_result":
		emitToolResultRecord(ctx, dec, data, id, line, at)
	}
}

func markRecognized(dec *transcript.Decoder, at time.Time) {
	*dec.Recognized = true

	if !at.IsZero() && at.After(dec.Conversation.UpdatedAt) {
		dec.Conversation.UpdatedAt = at
	}
}

func recordSeqID(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return ""
	}

	if seq, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
		return strconv.FormatUint(seq, 10)
	}

	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text)
	}

	return ""
}

func emitTextRecord(
	ctx context.Context,
	dec *transcript.Decoder,
	role string,
	text string,
	id string,
	line int,
	at time.Time,
) {
	if text != "" {
		dec.Capture(ctx, role, text, id, line, at)
	}
}

func emitToolCallRecord(
	ctx context.Context,
	dec *transcript.Decoder,
	toolCall transcript.Record,
	id string,
	line int,
	at time.Time,
) {
	if !dec.IncludeTools && !dec.IncludeToolCalls {
		return
	}

	name := transcript.FirstString(toolCall, "tool_name", "name")

	args := transcript.FirstString(toolCall, "arguments_json", "arguments")
	if args == "" && len(toolCall["arguments"]) > 0 &&
		strings.TrimSpace(string(toolCall["arguments"])) != "null" {
		args = string(toolCall["arguments"])
	}

	call := strings.TrimSpace(name + " " + args)
	if call == "" {
		return
	}

	dec.CaptureTool(
		ctx,
		transcript.ToolText{Call: call, Output: ""},
		id,
		line,
		at,
	)
}

func emitToolResultRecord(
	ctx context.Context,
	dec *transcript.Decoder,
	toolResult transcript.Record,
	id string,
	line int,
	at time.Time,
) {
	if !dec.IncludeTools {
		return
	}

	output := toolResultOutput(dec.Conversation.Path, toolResult)
	if output == "" {
		return
	}

	dec.CaptureTool(ctx, transcript.ToolText{Call: "", Output: output}, id, line, at)
}

func toolResultOutput(logPath string, toolResult transcript.Record) string {
	preview := transcript.FirstString(toolResult, "preview", "output", "display_output", "text")
	storedBytes := recordUint(toolResult["stored_bytes"])

	if (preview == "" || storedBytes > uint64(len(preview))) && logPath != "" {
		if blob := readResultBlob(logPath, transcript.Str(toolResult, "artifact_ref")); blob != "" {
			return blob
		}
	}

	return preview
}

func recordUint(raw json.RawMessage) uint64 {
	value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return 0
	}

	return value
}

func readResultBlob(logPath string, artifactRef string) string {
	digest, ok := resultArtifactDigest(artifactRef)
	if !ok {
		return ""
	}

	blobPath := filepath.Join(filepath.Dir(logPath), "blobs", digest)

	file, err := os.Open(blobPath)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, maxBlobOutputBytes))
	if err != nil {
		return ""
	}

	return string(data)
}

func resultArtifactDigest(artifactRef string) (string, bool) {
	rest, ok := strings.CutPrefix(artifactRef, "result-")
	if !ok {
		return "", false
	}

	digest, ok := strings.CutSuffix(rest, ".txt")
	if !ok || len(digest) != sha256HexLength {
		return "", false
	}

	for i := range len(digest) {
		ch := digest[i]
		isDigit := ch >= '0' && ch <= '9'

		isHexLetter := ch >= 'a' && ch <= 'f'
		if !isDigit && !isHexLetter {
			return "", false
		}
	}

	return digest, true
}
