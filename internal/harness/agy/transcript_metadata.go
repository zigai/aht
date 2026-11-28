package agy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"

	"github.com/zigai/aht/v2/internal/harness/titlefile"
	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const promptHistoryName = "history.jsonl"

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
	workspaces := make(map[string]string)

	databasePath := filepath.Join(dir, titleDatabaseName)
	if err := readSummaryWorkspaces(ctx, databasePath, workspaces); err != nil {
		issue(databasePath, err)
	}

	// Prompt history fills conversations the database lacks or stores without a workspace.
	historyPath := filepath.Join(dir, promptHistoryName)
	if err := readPromptHistoryWorkspaces(ctx, historyPath, workspaces); err != nil {
		issue(historyPath, err)
	}

	return workspaces
}

func readSummaryWorkspaces(ctx context.Context, path string, workspaces map[string]string) error {
	db, err := transcript.OpenDatabase(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("open Antigravity conversation summaries: %w", err)
	}

	defer func() { _ = db.Close() }()

	rows, err := db.QueryContext(
		ctx,
		"SELECT conversation_id, workspace_uris FROM conversation_summaries",
	)
	if err != nil {
		return fmt.Errorf("query Antigravity conversation workspaces: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id, uris string
		if err := rows.Scan(&id, &uris); err != nil {
			return fmt.Errorf("read Antigravity conversation workspace: %w", err)
		}

		if workspace := firstWorkspace(uris); id != "" && workspace != "" {
			workspaces[id] = workspace
		}
	}

	if err := rows.Err(); err != nil {
		return fmt.Errorf("read Antigravity conversation workspaces: %w", err)
	}

	return nil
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
	workspaces map[string]string,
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

		if _, ok := workspaces[entry.ConversationID]; !ok {
			workspaces[entry.ConversationID] = filepath.Clean(entry.Workspace)
		}
	}
}

func initializeTranscript(decoder *transcript.Decoder) {
	id := transcriptConversationID(decoder.Conversation.Path)
	if id == "" {
		return
	}

	decoder.Conversation.SessionID = id
	if workspace := decoder.Metadata[id]; workspace != "" {
		decoder.Conversation.CWD = workspace
		decoder.Conversation.ProjectRoot = workspace
	}
}

func transcriptExtra(path string, metadata map[string]string, _ func(string) string) string {
	return metadata[transcriptConversationID(path)]
}
