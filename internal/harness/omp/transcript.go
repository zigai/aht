package omp

import (
	"context"
	"path/filepath"
	"regexp"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

var sessionArtifactsDir = regexp.MustCompile(
	`^\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}-\d{3}Z_(.+)$`,
)

func (ompHarness) Transcript() transcript.Reader {
	return transcript.Reader{
		Patterns:          []string{"*.jsonl"},
		Sources:           transcriptSources,
		SkipFile:          isToolCallLog,
		Initialize:        initializeTranscript,
		Record:            transcriptRecord,
		FastRecord:        transcript.FastTreeRecord,
		HasLocalTitles:    true,
		RewritableHeaders: []string{"title"},
	}
}

func transcriptRecord(
	ctx context.Context,
	decoder *transcript.Decoder,
	record transcript.Record,
	line int,
) {
	if transcript.Str(record, "type") == "title" {
		decoder.Conversation.Title = transcript.Str(record, "title")
		return
	}

	transcript.TreeRecord(ctx, decoder, record, line)
}

func initializeTranscript(decoder *transcript.Decoder) {
	decoder.Conversation.ParentSessionID = parentSession(decoder.Conversation.Path)
}

func parentSession(path string) string {
	// A session keeps its subagent transcripts, including those of nested
	// subagents, in a <timestamp>_<session-id> directory beside its own.
	for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if match := sessionArtifactsDir.FindStringSubmatch(filepath.Base(dir)); match != nil {
			return match[1]
		}
	}

	return ""
}

func transcriptSources(home string) ([]string, error) {
	return []string{sessionsDirUnder(home)}, nil
}

func isToolCallLog(path string) bool {
	return filepath.Base(path) == "changes.jsonl"
}
