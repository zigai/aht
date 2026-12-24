package crush

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const nativeQuery = `SELECT s.id AS session_id, s.title AS title, '' AS cwd,
 s.created_at AS created, s.updated_at AS updated, m.id AS message_id, m.rowid AS message_order,
 m.role AS role, json_object('parts', m.parts, 'model', m.model) AS body, m.created_at AS timestamp
 FROM sessions s JOIN messages m ON m.session_id=s.id
 WHERE s.parent_session_id IS NULL`

func (crushHarness) Transcript() transcript.Reader {
	return transcript.Reader{
		DefaultFormat: transcript.FormatDatabase,
		Patterns: []string{
			databaseName,
		},
		Sources:        transcriptSources,
		SourceMetadata: transcriptSourceMetadata,
		Query:          transcriptQuery,
	}
}

func transcriptSources(home string) ([]string, error) {
	path := projectsPath(home)
	if path == "" {
		return nil, nil
	}

	projects, err := readProjects(path)
	if err != nil {
		return nil, err
	}

	return projectDatabasePaths(projects), nil
}

func transcriptSourceMetadata(path string, _ bool, issue func(string, error)) map[string]string {
	projectsFile := projectsPath(harness.HomeDir())
	if projectsFile == "" {
		return nil
	}

	projects, err := readProjects(projectsFile)
	if err != nil {
		issue(projectsFile, err)
		return nil
	}

	database := filepath.Clean(path)
	for _, project := range projects {
		if project.databasePath() == database {
			return map[string]string{"cwd": project.Path}
		}
	}

	return nil
}

func transcriptQuery(context.Context, *sql.DB) (string, transcript.RowReader, error) {
	return nativeQuery, readDatabaseRow, nil
}

func readDatabaseRow(ctx context.Context, t *transcript.Decoder, row transcript.Row) error {
	r, err := transcript.RowRecord(row)
	if err != nil {
		return fmt.Errorf("decode history row: %w", err)
	}

	if t.Conversation.CWD == "" {
		t.Conversation.CWD = t.Metadata["cwd"]
	}

	if t.Conversation.ProjectRoot == "" {
		t.Conversation.ProjectRoot = t.Metadata["cwd"]
	}

	if model := transcript.Str(r, "model"); model != "" {
		t.Conversation.Model = model
	}

	role, ok := transcript.RecognizedRole(row.Role)
	if !ok {
		return nil
	}

	var parts []transcript.Record
	if json.Unmarshal([]byte(transcript.Str(r, "parts")), &parts) != nil {
		return transcript.ErrInvalidRecord
	}

	text, tool := extractMessageContent(parts)

	timestamp := transcript.ParseStoredTime(row.Timestamp)
	if text != "" {
		t.Capture(ctx, role, text, row.MessageID, 0, timestamp)
	}

	t.CaptureTool(ctx, tool, row.MessageID, 0, timestamp)

	return nil
}

func extractMessageContent(parts []transcript.Record) (string, transcript.ToolText) {
	var text, calls, outputs []string

	for _, part := range parts {
		data := transcript.Obj(part, "data")
		switch transcript.Str(part, "type") {
		case "text":
			var hidden bool

			_ = json.Unmarshal(data["hidden"], &hidden)
			if body := transcript.Str(data, "text"); body != "" && !hidden {
				text = append(text, body)
			}
		case "tool_call":
			if call := strings.TrimSpace(
				transcript.Str(data, "name") + " " + transcript.Str(data, "input"),
			); call != "" {
				calls = append(calls, call)
			}
		case "tool_result":
			if output := strings.TrimSpace(
				transcript.Str(data, "name") + " " + transcript.Str(data, "content"),
			); output != "" {
				outputs = append(outputs, output)
			}
		case "shell_command":
			if command := transcript.Str(data, "command"); command != "" {
				calls = append(calls, command)
			}

			if output := transcript.Str(data, "output"); output != "" {
				outputs = append(outputs, output)
			}
		}
	}

	return strings.Join(text, "\n"), transcript.ToolText{
		Call:   strings.Join(calls, "\n"),
		Output: strings.Join(outputs, "\n"),
	}
}
