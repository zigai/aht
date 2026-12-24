package agy

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/internal/harness/titlefile"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const promptHistoryName = "history.jsonl"

const summaryColumnsQuery = "SELECT name FROM pragma_table_info('conversation_summaries')"

type conversationMetadata struct {
	Workspace string `json:"workspace,omitzero"`
	Title     string `json:"title,omitzero"`
	Parent    string `json:"parent,omitzero"`
}

func isTranscriptFile(name string) bool {
	return name == fullTranscriptName || name == compactTranscriptName
}

func transcriptConversationID(path string) string {
	logs := filepath.Dir(path)
	generated := filepath.Dir(logs)

	if !isTranscriptFile(filepath.Base(path)) || filepath.Base(logs) != "logs" ||
		filepath.Base(generated) != ".system_generated" {
		return ""
	}

	return filepath.Base(filepath.Dir(generated))
}

func transcriptApplicationDir(path string, isDir bool) string {
	if isDir {
		return path
	}

	if transcriptConversationID(path) == "" {
		return ""
	}

	brain := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(path))))
	if filepath.Base(brain) != "brain" {
		return ""
	}

	return filepath.Dir(brain)
}

func transcriptSourceMetadata(
	path string,
	isDir bool,
	issue func(string, error),
) map[string]string {
	dir := transcriptApplicationDir(path, isDir)
	if dir == "" {
		return nil
	}

	ctx := context.Background()
	conversations := make(map[string]conversationMetadata)

	databasePath := filepath.Join(dir, titleDatabaseName)
	if err := readSummaries(ctx, databasePath, conversations); err != nil {
		issue(databasePath, err)
	}

	// Prompt history fills conversations the database lacks or stores without a workspace.
	historyPath := filepath.Join(dir, promptHistoryName)
	if err := readPromptHistoryWorkspaces(ctx, historyPath, conversations); err != nil {
		issue(historyPath, err)
	}

	// Each value is the conversation's encoded metadata, so the transcript
	// stamp changes when its workspace, title, or parent changes.
	metadata := make(map[string]string, len(conversations))
	for id, conversation := range conversations {
		encoded, err := json.Marshal(conversation)
		if err != nil {
			issue(databasePath, fmt.Errorf("encode Antigravity conversation metadata: %w", err))
			continue
		}

		metadata[id] = string(encoded)
	}

	return metadata
}

func readSummaries(
	ctx context.Context,
	path string,
	conversations map[string]conversationMetadata,
) error {
	db, err := transcript.OpenDatabase(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open Antigravity conversation summaries: %w", err)
	}

	defer func() { _ = db.Close() }()

	query, err := summaryQuery(ctx, db)
	if err != nil {
		return err
	}

	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("query Antigravity conversation summaries: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id, uris, title, parent sql.NullString
		if err := rows.Scan(&id, &uris, &title, &parent); err != nil {
			return fmt.Errorf("read Antigravity conversation summary: %w", err)
		}

		conversation := conversationMetadata{
			Workspace: firstWorkspace(uris.String),
			Title:     strings.TrimSpace(title.String),
			Parent:    strings.TrimSpace(parent.String),
		}
		if id.String != "" &&
			(conversation.Workspace != "" || conversation.Title != "" || conversation.Parent != "") {
			conversations[id.String] = conversation
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("read Antigravity conversation summaries: %w", err)
	}

	return nil
}

func summaryQuery(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, summaryColumnsQuery)
	if err != nil {
		return "", fmt.Errorf("query Antigravity conversation summary columns: %w", err)
	}

	defer func() { _ = rows.Close() }()

	// Older summary tables without these columns still supply workspaces.
	columns := map[string]string{"title": "''", "parent_conversation_id": "''"}

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", fmt.Errorf("read Antigravity conversation summary column: %w", err)
		}

		if _, ok := columns[name]; ok {
			columns[name] = name
		}
	}

	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read Antigravity conversation summary columns: %w", err)
	}

	return "SELECT conversation_id, workspace_uris, " + columns["title"] + ", " +
		columns["parent_conversation_id"] + " FROM conversation_summaries", nil
}

func firstWorkspace(uris string) string {
	var list []string
	if json.Unmarshal([]byte(uris), &list) != nil {
		return ""
	}

	for _, raw := range list {
		uri, err := url.Parse(raw)
		if err == nil && uri.Scheme == "file" && filepath.IsAbs(uri.Path) {
			return filepath.Clean(uri.Path)
		}
	}

	return ""
}

func readPromptHistoryWorkspaces(
	ctx context.Context,
	path string,
	conversations map[string]conversationMetadata,
) error {
	file, err := titlefile.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open Antigravity prompt history: %w", err)
	}

	defer func() { _ = file.Close() }()

	reader := bufio.NewReader(file)
	for {
		line, err := titlefile.ReadLine(ctx, reader)
		if errors.Is(err, io.EOF) {
			return nil
		}

		if errors.Is(err, titlefile.ErrRecordTooLarge) {
			continue
		}

		if err != nil {
			return fmt.Errorf("scan Antigravity prompt history: %w", err)
		}

		//nolint:tagliatelle // Native Antigravity prompt history uses camelCase field names.
		var entry struct {
			ConversationID string `json:"conversationId"`
			Workspace      string `json:"workspace"`
		}
		if json.Unmarshal(line, &entry) != nil || entry.ConversationID == "" ||
			!filepath.IsAbs(entry.Workspace) {
			continue
		}

		if conversation := conversations[entry.ConversationID]; conversation.Workspace == "" {
			conversation.Workspace = filepath.Clean(entry.Workspace)
			conversations[entry.ConversationID] = conversation
		}
	}
}

func initializeTranscript(decoder *transcript.Decoder) {
	id := transcriptConversationID(decoder.Conversation.Path)
	if id == "" {
		return
	}

	decoder.Conversation.SessionID = id

	var conversation conversationMetadata
	if encoded := decoder.Metadata[id]; encoded != "" &&
		json.Unmarshal([]byte(encoded), &conversation) != nil {
		return
	}

	if conversation.Workspace != "" {
		decoder.Conversation.CWD = conversation.Workspace
		decoder.Conversation.ProjectRoot = conversation.Workspace
	}

	if conversation.Title != "" {
		decoder.Conversation.Title = conversation.Title
	}

	if conversation.Parent != id {
		decoder.Conversation.ParentSessionID = conversation.Parent
	}
}

func transcriptExtra(path string, metadata map[string]string, _ func(string) string) string {
	return metadata[transcriptConversationID(path)]
}
