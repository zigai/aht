package history

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const maxDocumentBytes = 64 << 20

var errDocumentSize = errors.New("history document exceeds 64 MiB")

var errCompressedArchive = errors.New(
	"compressed history archive is not supported; select an uncompressed native export",
)

// scanTranscript parses one transcript file and returns its conversation, or
// nil when the file could not be read.
func (fp fileParser) scanTranscript(ctx context.Context, file *os.File) *transcriptState {
	if fp.spec.Format(fp.path) == transcript.FormatCompressed {
		fp.buffer.issue(fp.source, fp.path, errCompressedArchive)
		return nil
	}

	if fp.spec.Format(fp.path) == transcript.FormatDocument {
		return fp.scanDocument(ctx, file, fp.spec.Document)
	}

	return fp.scanJSONL(ctx, file, false)
}

// checkTranscriptFormat reads a history only until its identity is known,
// recording format issues, and returns what it read.
func (fp fileParser) checkTranscriptFormat(ctx context.Context, file *os.File) *transcriptState {
	if fp.spec.Format(fp.path) != transcript.FormatJSONL {
		return fp.scanTranscript(ctx, file)
	}

	return fp.scanJSONL(ctx, file, true)
}

func (fp fileParser) scanDocument(
	ctx context.Context,
	file *os.File,
	parse func(context.Context, *transcript.Decoder, []byte) error,
) *transcriptState {
	data, err := io.ReadAll(io.LimitReader(file, maxDocumentBytes+1))
	if err != nil {
		fp.buffer.issue(fp.source, fp.path, fmt.Errorf("read document: %w", err))
		return nil
	}

	if len(data) > maxDocumentBytes {
		fp.buffer.issue(fp.source, fp.path, errDocumentSize)
		return nil
	}

	var t transcriptState

	t.match.Conversation.Harness = fp.source.Harness

	t.match.Conversation.Path = fp.path
	if err := parse(ctx, fp.decoder(&t), data); err != nil {
		fp.buffer.issue(fp.source, fp.path, err)
		return nil
	}

	if c := &t.match.Conversation; c.CreatedAt.IsZero() && c.UpdatedAt.IsZero() {
		info, err := file.Stat()
		if err != nil {
			fp.buffer.issue(fp.source, fp.path, err)
			return nil
		}

		c.UpdatedAt = info.ModTime()
	}

	return &t
}
