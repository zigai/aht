package history

import (
	"context"
	"time"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

type fileParser struct {
	parser *parser
	source Source
	path   string
	buffer *fileIssueBuffer
	spec   transcript.Reader
}

func (s *parser) forFile(source Source, path string, buffer *fileIssueBuffer) fileParser {
	return fileParser{
		parser: s,
		source: source,
		path:   path,
		buffer: buffer,
		spec:   adapters.TranscriptFor(source.Harness),
	}
}

func (fp fileParser) decoder(t *transcriptState) *transcript.Decoder {
	return &transcript.Decoder{
		Conversation: (*transcript.Conversation)(&t.match.Conversation),
		Recognized:   &t.recognized,
		Emit: func(_ context.Context, role, body, id string, line int, at time.Time) {
			fp.parser.capture(t, role, body, id, line, at)
		},
		OnIssue:          func(path string, err error) { fp.buffer.issue(fp.source, path, err) },
		Metadata:         fp.parser.sourceMetadata,
		Projection:       t.projection,
		IncludeTools:     fp.parser.includeTools,
		IncludeToolCalls: fp.parser.includeToolCalls,
		UserParts:        fp.spec.UserParts,
	}
}
