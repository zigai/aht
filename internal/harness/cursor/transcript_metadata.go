package cursor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness/transcript"
)

const (
	projectsDirectory    = "projects"
	transcriptsDirectory = "agent-transcripts"
	subagentsDirectory   = "subagents"
	chatsDirectory       = "chats"
	workspaceTrustName   = ".workspace-trusted"
	chatMetaName         = "meta.json"
	projectKeyPrefix     = "project:"
	chatKeyPrefix        = "chat:"
)

type transcriptLocation struct {
	root   string
	slug   string
	id     string
	parent string
}

//nolint:tagliatelle // Native Cursor sidecars use camelCase field names.
type workspaceTrust struct {
	WorkspacePath string `json:"workspacePath"`
}

//nolint:tagliatelle // Native Cursor sidecars use camelCase field names.
type chatMetadata struct {
	Title       string `json:"title,omitzero"`
	CreatedAtMs int64  `json:"createdAtMs,omitzero"`
	UpdatedAtMs int64  `json:"updatedAtMs,omitzero"`
}

func parseTranscriptPath(path string) (transcriptLocation, bool) {
	id, ok := strings.CutSuffix(filepath.Base(path), transcriptExtension)
	if !ok || id == "" {
		return transcriptLocation{}, false
	}

	dir := filepath.Dir(path)
	session := filepath.Dir(dir)

	var transcripts, parent string

	switch {
	case filepath.Base(dir) == transcriptsDirectory:
		transcripts = dir
	case filepath.Base(dir) == id && filepath.Base(session) == transcriptsDirectory:
		transcripts = session
	case filepath.Base(dir) == subagentsDirectory &&
		filepath.Base(filepath.Dir(session)) == transcriptsDirectory:
		parent = filepath.Base(session)
		transcripts = filepath.Dir(session)
	default:
		return transcriptLocation{}, false
	}

	project := filepath.Dir(transcripts)
	projects := filepath.Dir(project)

	if filepath.Base(projects) != projectsDirectory {
		return transcriptLocation{}, false
	}

	return transcriptLocation{
		root:   filepath.Dir(projects),
		slug:   filepath.Base(project),
		id:     id,
		parent: parent,
	}, true
}

// projectSlug matches how Cursor names projects/<slug> after a workspace path.
func projectSlug(path string) string {
	var slug strings.Builder

	separated := true

	for _, character := range path {
		if character < 128 && (character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' || character >= '0' && character <= '9') {
			slug.WriteRune(character)

			separated = false

			continue
		}

		if !separated {
			slug.WriteByte('-')

			separated = true
		}
	}

	return strings.TrimSuffix(slug.String(), "-")
}

func transcriptSourceMetadata(
	path string,
	isDir bool,
	issue func(string, error),
) map[string]string {
	root := path
	if !isDir {
		location, ok := parseTranscriptPath(path)
		if !ok {
			return nil
		}

		root = location.root
	}

	metadata := make(map[string]string)
	readWorkspaces(root, metadata, issue)
	readChats(root, metadata, issue)

	return metadata
}

// readWorkspaces maps project slugs to the workspace path Cursor records when
// the workspace is trusted. Projects without that file have no recorded path.
func readWorkspaces(root string, metadata map[string]string, issue func(string, error)) {
	projects := filepath.Join(root, projectsDirectory)

	entries, ok := readDirectory(projects, issue)
	if !ok {
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		var trust workspaceTrust
		if !readSidecar(filepath.Join(projects, entry.Name(), workspaceTrustName), &trust, issue) {
			continue
		}

		workspace := filepath.Clean(trust.WorkspacePath)
		if filepath.IsAbs(trust.WorkspacePath) && projectSlug(workspace) == entry.Name() {
			metadata[projectKeyPrefix+entry.Name()] = workspace
		}
	}
}

// readChats collects chats/<workspace hash>/<id>/meta.json sidecars by chat id,
// which is the id of the chat's agent transcript.
func readChats(root string, metadata map[string]string, issue func(string, error)) {
	chats := filepath.Join(root, chatsDirectory)

	workspaces, ok := readDirectory(chats, issue)
	if !ok {
		return
	}

	for _, workspace := range workspaces {
		if !workspace.IsDir() {
			continue
		}

		dir := filepath.Join(chats, workspace.Name())

		sessions, ok := readDirectory(dir, issue)
		if !ok {
			continue
		}

		for _, session := range sessions {
			var chat chatMetadata
			if !session.IsDir() ||
				!readSidecar(filepath.Join(dir, session.Name(), chatMetaName), &chat, issue) {
				continue
			}

			chat.Title = strings.TrimSpace(chat.Title)

			encoded, err := json.Marshal(chat)
			if err != nil {
				issue(dir, fmt.Errorf("encode Cursor chat metadata: %w", err))
				continue
			}

			metadata[chatKeyPrefix+session.Name()] = string(encoded)
		}
	}
}

func readDirectory(path string, issue func(string, error)) ([]os.DirEntry, bool) {
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		issue(path, fmt.Errorf("read Cursor metadata directory: %w", err))
	}

	return entries, err == nil
}

func readSidecar(path string, value any, issue func(string, error)) bool {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}

	if err != nil {
		issue(path, fmt.Errorf("read Cursor metadata: %w", err))
		return false
	}

	// Cursor rewrites sidecars in place and ignores ones it cannot parse, so a
	// torn read during a running session is skipped rather than reported.
	return json.Unmarshal(data, value) == nil
}

func initializeTranscript(decoder *transcript.Decoder) {
	location, ok := parseTranscriptPath(decoder.Conversation.Path)
	if !ok {
		return
	}

	conversation := decoder.Conversation
	conversation.SessionID = location.id
	conversation.ParentSessionID = location.parent

	if workspace := decoder.Metadata[projectKeyPrefix+location.slug]; workspace != "" {
		conversation.CWD = workspace
		conversation.ProjectRoot = workspace
	}

	var chat chatMetadata
	if encoded := decoder.Metadata[chatKeyPrefix+location.id]; encoded == "" ||
		json.Unmarshal([]byte(encoded), &chat) != nil {
		return
	}

	conversation.Title = chat.Title

	// Without an update time the transcript's modification time stands in.
	if chat.UpdatedAtMs > 0 {
		conversation.UpdatedAt = time.UnixMilli(chat.UpdatedAtMs).UTC()
		if chat.CreatedAtMs > 0 {
			conversation.CreatedAt = time.UnixMilli(chat.CreatedAtMs).UTC()
		}
	}
}

func transcriptExtra(path string, metadata map[string]string, _ func(string) string) string {
	location, ok := parseTranscriptPath(path)
	if !ok {
		return ""
	}

	return metadata[projectKeyPrefix+location.slug] + "\x00" + metadata[chatKeyPrefix+location.id]
}
