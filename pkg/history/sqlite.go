package history

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/harness/transcript"

	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	boundedSQLPrefix = `SELECT session_id, COALESCE(title,''), COALESCE(cwd,''),
 CAST(created AS TEXT), CAST(updated AS TEXT), message_id, COALESCE(role,''),
 CASE WHEN length(CAST(COALESCE(body,'') AS BLOB))<=? THEN COALESCE(body,'') END, CAST(timestamp AS TEXT)
 FROM (`
	boundedSQLSuffix        = `) ORDER BY session_id, timestamp, message_order`
	boundedSQLSessionFilter = `) WHERE session_id IN (SELECT value FROM json_each(?)) ` +
		`ORDER BY session_id, timestamp, message_order`
	databaseSessionChunk = 200
)

type databaseRow = transcript.Row

func (fp fileParser) scanDatabase(ctx context.Context) {
	db, err := transcript.OpenDatabase(fp.path)
	if err != nil {
		fp.buffer.issue(fp.source, fp.path, fmt.Errorf("open history database: %w", err))
		return
	}

	defer func() {
		if err := db.Close(); err != nil {
			fp.buffer.issue(fp.source, fp.path, err)
		}
	}()

	query, format, err := historySQL(ctx, db, fp.source.Harness)
	if err != nil {
		fp.buffer.issue(fp.source, fp.path, err)
		return
	}

	fp.scanDatabaseQuery(
		ctx,
		db,
		boundedSQLPrefix+query+boundedSQLSuffix,
		[]any{maxRecordBytes},
		format,
	)
}

func (fp fileParser) scanDatabaseSessions(
	ctx context.Context,
	db *sql.DB,
	rawQuery string,
	format transcript.RowReader,
	sessionIDs []string,
) {
	filtered := boundedSQLPrefix + rawQuery + boundedSQLSessionFilter

	for start := 0; start < len(sessionIDs); start += databaseSessionChunk {
		if ctx.Err() != nil {
			return
		}

		end := min(start+databaseSessionChunk, len(sessionIDs))

		encoded, err := json.Marshal(sessionIDs[start:end])
		if err != nil {
			fp.buffer.issue(
				fp.source,
				fp.path,
				fmt.Errorf("encode database session filter: %w", err),
			)

			return
		}

		fp.scanDatabaseQuery(ctx, db, filtered, []any{maxRecordBytes, string(encoded)}, format)
	}
}

func (fp fileParser) scanDatabaseQuery(
	ctx context.Context,
	db *sql.DB,
	query string,
	args []any,
	format transcript.RowReader,
) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		fp.buffer.issue(fp.source, fp.path, fmt.Errorf("read history database schema: %w", err))
		return
	}
	defer func() {
		if err := rows.Close(); err != nil {
			fp.buffer.issue(fp.source, fp.path, err)
		}
	}()

	fp.databaseRows(ctx, format, rows)
}

func historySQL(
	ctx context.Context,
	db *sql.DB,
	h registry.Harness,
) (string, transcript.RowReader, error) {
	reader := adapters.TranscriptFor(h)
	if reader.Query == nil {
		return "", nil, errUnknownFormat
	}

	query, parse, err := reader.Query(ctx, db)
	if err != nil {
		return "", nil, fmt.Errorf("prepare history query: %w", err)
	}

	return query, parse, nil
}

func readDatabaseSessionFingerprints(
	ctx context.Context,
	db *sql.DB,
	h registry.Harness,
) (map[string]string, bool, error) {
	fn := adapters.TranscriptFor(h).SessionFingerprints
	if fn == nil {
		return nil, false, nil
	}

	query, err := fn(ctx, db)
	if err != nil || query == "" {
		return nil, false, err
	}

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, false, fmt.Errorf("query session fingerprints: %w", err)
	}
	defer func() { _ = rows.Close() }()

	fingerprints := make(map[string]string)

	for rows.Next() {
		var id, fp string
		if err := rows.Scan(&id, &fp); err != nil {
			return nil, false, fmt.Errorf("scan session fingerprint: %w", err)
		}

		if id != "" {
			fingerprints[id] = fp
		}
	}

	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read session fingerprints: %w", err)
	}

	return fingerprints, true, nil
}

func (fp fileParser) databaseRows(
	ctx context.Context,
	parse transcript.RowReader,
	rows *sql.Rows,
) {
	var t transcriptState
	defer func() {
		fp.buffer.selectConversation(
			t.match.Conversation,
			fp.parser.selected(&t),
		)
		fp.parser.sink.conversation(ctx, &t)
	}()

	for rows.Next() {
		if ctx.Err() != nil {
			return
		}

		var row databaseRow
		if err := rows.Scan(
			&row.SessionID,
			&row.Title,
			&row.CWD,
			&row.Created,
			&row.Updated,
			&row.MessageID,
			&row.Role,
			&row.Body,
			&row.Timestamp,
		); err != nil {
			fp.buffer.issue(fp.source, fp.path, fmt.Errorf("read history row: %w", err))
			return
		}

		if row.SessionID != t.match.Conversation.SessionID {
			fp.buffer.selectConversation(
				t.match.Conversation,
				fp.parser.selected(&t),
			)
			fp.parser.sink.conversation(ctx, &t)
			t = newDatabaseTranscript(
				Conversation{
					Harness:         fp.source.Harness,
					SessionID:       row.SessionID,
					Path:            fp.path,
					Title:           row.Title,
					CustomTitle:     "",
					AITitle:         "",
					Prompt:          "",
					CWD:             row.CWD,
					ProjectRoot:     "",
					GitBranch:       "",
					Model:           "",
					ParentSessionID: "",
					Messages:        0,
					CreatedAt:       transcript.ParseStoredTime(row.Created),
					UpdatedAt:       transcript.ParseStoredTime(row.Updated),
				},
			)
		}

		if !row.Body.Valid {
			fp.buffer.recordProblem(fp.source, fp.path, errRecordSize)
			continue
		}

		if err := parse(ctx, fp.decoder(&t), row); err != nil {
			fp.buffer.issue(fp.source, fp.path, err)
		}
	}

	if err := rows.Err(); err != nil {
		fp.buffer.issue(fp.source, fp.path, fmt.Errorf("scan history database: %w", err))
	}
}
