package transcript

import (
	"context"
	"database/sql"
	"fmt"
)

const partV1Query = `SELECT s.id AS session_id, s.title AS title, s.directory AS cwd,
 s.time_created AS created, s.time_updated AS updated, p.id AS message_id, p.id AS message_order,
 json_extract(m.data,'$.role') AS role, p.data AS body, p.time_created AS timestamp
 FROM session s JOIN message m ON m.session_id=s.id JOIN part p ON p.message_id=m.id`

const partV2Query = `SELECT s.id AS session_id, s.title AS title, s.directory AS cwd,
 s.time_created AS created, s.time_updated AS updated, m.id AS message_id, m.id AS message_order,
 m.type AS role, m.data AS body, m.time_created AS timestamp
 FROM session s JOIN session_message m ON m.session_id=s.id`

const partV1FingerprintsQuery = `SELECT s.id,
 COALESCE(s.title,'') || char(31) || COALESCE(s.directory,'') || char(31) ||
 COALESCE(CAST(s.time_created AS TEXT),'') || char(31) || COALESCE(CAST(s.time_updated AS TEXT),'') || char(31) ||
 (SELECT count(*) || ':' || COALESCE(max(m.id),'') FROM message m WHERE m.session_id=s.id) || char(31) ||
 (SELECT count(*) || ':' || COALESCE(max(p.rowid),0) FROM part p WHERE p.session_id=s.id)
 FROM session s`

const partV2FingerprintsQuery = `SELECT s.id,
 COALESCE(s.title,'') || char(31) || COALESCE(s.directory,'') || char(31) ||
 COALESCE(CAST(s.time_created AS TEXT),'') || char(31) || COALESCE(CAST(s.time_updated AS TEXT),'') || char(31) ||
 (SELECT count(*) || ':' || COALESCE(max(m.id),'') || ':' || COALESCE(max(CAST(m.time_created AS TEXT)),'')
  FROM session_message m WHERE m.session_id=s.id)
 FROM session s`

func PartDatabaseQuery(ctx context.Context, db *sql.DB) (string, RowReader, error) {
	var current bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE "+
		"type='table' AND name='session_message')").
		Scan(&current); err != nil {
		return "", nil, fmt.Errorf("inspect history schema: %w", err)
	}

	if current {
		return partV2Query, partV2Row, nil
	}

	return partV1Query, partV1Row, nil
}

func PartDatabaseFingerprints(ctx context.Context, db *sql.DB) (string, error) {
	var current bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE "+
		"type='table' AND name='session_message')").
		Scan(&current); err != nil {
		return "", fmt.Errorf("inspect history schema: %w", err)
	}

	if current {
		return partV2FingerprintsQuery, nil
	}

	var hasPartSessionID bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('part') WHERE "+
		"name='session_id')").
		Scan(&hasPartSessionID); err != nil {
		return "", fmt.Errorf("inspect history part columns: %w", err)
	}

	if !hasPartSessionID {
		return "", nil
	}

	return partV1FingerprintsQuery, nil
}

func partV1Row(ctx context.Context, t *Decoder, row Row) error {
	r, err := RowRecord(row)
	if err != nil {
		return err
	}

	switch Str(r, "type") {
	case "text":
		if row.Role == "user" || row.Role == "assistant" {
			t.Capture(
				ctx,
				row.Role,
				Str(r, "text"),
				row.MessageID,
				0,
				ParseStoredTime(row.Timestamp),
			)
		}
	case "tool":
		t.CaptureTool(ctx, ToolBlockText(r), row.MessageID, 0, ParseStoredTime(row.Timestamp))
	}

	return nil
}

func partV2Row(ctx context.Context, t *Decoder, row Row) error {
	r, err := RowRecord(row)
	if err != nil {
		return err
	}

	if row.Role == "user" {
		t.Capture(ctx, "user", Str(r, "text"), row.MessageID, 0, ParseStoredTime(row.Timestamp))
	}

	if row.Role == "assistant" {
		for _, part := range MessageParts(r["content"], "assistant", true) {
			t.Capture(ctx, part.Role, part.Text, row.MessageID, 0, ParseStoredTime(row.Timestamp))
		}
	}

	return nil
}
