package history

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const maxDocumentBytes = 64 << 20

var errDocumentSize = errors.New("history document exceeds 64 MiB")

var errCompressedArchive = errors.New(
	"compressed history archive is not supported; select an uncompressed native export",
)

// scanTranscript parses one transcript file and returns its conversation, or
// nil when the file could not be read.
func (s *parser) scanTranscript(
	ctx context.Context,
	source Source,
	path string,
	file *os.File,
	buffer *fileIssueBuffer,
) *transcriptState {
	reader := adapters.TranscriptFor(source.Harness)
	if reader.Format(path) == transcript.FormatCompressed {
		buffer.issue(source, path, errCompressedArchive)
		return nil
	}

	if reader.Format(path) == transcript.FormatDocument {
		return s.scanDocument(ctx, source, path, file, reader.Document, buffer)
	}

	return s.scanJSONL(ctx, source, path, file, buffer, false)
}

// checkTranscriptFormat reads a history only until its identity is known,
// recording format issues, and returns what it read.
func (s *parser) checkTranscriptFormat(
	ctx context.Context,
	source Source,
	path string,
	file *os.File,
	buffer *fileIssueBuffer,
) *transcriptState {
	if adapters.TranscriptFor(source.Harness).Format(path) != transcript.FormatJSONL {
		return s.scanTranscript(ctx, source, path, file, buffer)
	}

	return s.scanJSONL(ctx, source, path, file, buffer, true)
}

func (s *parser) scanDocument(
	ctx context.Context,
	source Source,
	path string,
	file *os.File,
	parse func(context.Context, *transcript.Decoder, []byte) error,
	buffer *fileIssueBuffer,
) *transcriptState {
	data, err := io.ReadAll(io.LimitReader(file, maxDocumentBytes+1))
	if err != nil {
		buffer.issue(source, path, fmt.Errorf("read document: %w", err))
		return nil
	}

	if len(data) > maxDocumentBytes {
		buffer.issue(source, path, errDocumentSize)
		return nil
	}

	var t transcriptState

	t.match.Conversation.Harness = source.Harness

	t.match.Conversation.Path = path
	if err := parse(ctx, s.decoder(source, &t, buffer), data); err != nil {
		buffer.issue(source, path, err)
		return nil
	}

	if c := &t.match.Conversation; c.CreatedAt.IsZero() && c.UpdatedAt.IsZero() {
		info, err := file.Stat()
		if err != nil {
			buffer.issue(source, path, err)
			return nil
		}

		c.UpdatedAt = info.ModTime()
	}

	return &t
}
