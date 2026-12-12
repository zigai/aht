package fx

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zigai/aht/v2/internal/harness/transcript"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	initialTitleScanBytes = 64 << 10
	maxTitleScanBytes     = 4 << 20
)

type indexTitleEntry struct {
	Op    string `json:"op"`
	ID    string `json:"id"`
	Title string `json:"title"`
}

func (fxHarness) SessionTitles(
	ctx context.Context,
	identities []registry.ObservationIdentity,
) ([]string, error) {
	titles := make([]string, len(identities))
	indexCache := make(map[string]map[string]string)

	for i, identity := range identities {
		if err := ctx.Err(); err != nil {
			return titles, fmt.Errorf("lookup fx session titles: %w", err)
		}

		sessionID := sessionIDForIdentity(identity)
		indexPath := indexPathForIdentity(identity)

		if sessionID != "" && indexPath != "" {
			if title := lookupIndexTitle(indexCache, indexPath, sessionID); title != "" {
				titles[i] = title
				continue
			}
		}

		if logPath := logPathForIdentity(identity); logPath != "" {
			titles[i] = readTitleFromLog(logPath)
		}
	}

	return titles, nil
}

func sessionIDForIdentity(identity registry.ObservationIdentity) string {
	if cleanID := validResumeToken(identity.SessionID); cleanID != "" {
		return cleanID
	}

	if identity.SessionPath == "" {
		return ""
	}

	return validResumeToken(filepath.Base(filepath.Dir(identity.SessionPath)))
}

func indexPathForIdentity(identity registry.ObservationIdentity) string {
	if identity.SessionPath != "" {
		return filepath.Join(filepath.Dir(filepath.Dir(identity.SessionPath)), fxIndexFileName)
	}

	if base := fxHome(); base != "" {
		return filepath.Join(base, "sessions", fxSessionsVersionDir, fxIndexFileName)
	}

	return ""
}

func logPathForIdentity(identity registry.ObservationIdentity) string {
	if identity.SessionPath != "" {
		if filepath.Base(identity.SessionPath) == fxLogFileName {
			return identity.SessionPath
		}

		return filepath.Join(filepath.Dir(identity.SessionPath), fxLogFileName)
	}

	return fxSessionPath(identity.SessionID)
}

func lookupIndexTitle(
	cache map[string]map[string]string,
	indexPath string,
	sessionID string,
) string {
	entries, loaded := cache[indexPath]
	if !loaded {
		entries = readIndexTitles(indexPath)
		cache[indexPath] = entries
	}

	return entries[sessionID]
}

func readIndexTitles(path string) map[string]string {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()

	titles := make(map[string]string)
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, initialTitleScanBytes), maxTitleScanBytes)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var entry indexTitleEntry
		if json.Unmarshal([]byte(line), &entry) != nil || entry.ID == "" {
			continue
		}

		switch entry.Op {
		case "put":
			if title := strings.TrimSpace(entry.Title); title != "" {
				titles[entry.ID] = title
			}
		case "del":
			delete(titles, entry.ID)
		}
	}

	return titles
}

func readTitleFromLog(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()

	var (
		title     string
		firstUser string
	)

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, initialTitleScanBytes), maxTitleScanBytes)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var record transcript.Record
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}

		switch transcript.Str(record, "kind") {
		case "set":
			if transcript.Str(record, "key") == "title" {
				if value := strings.TrimSpace(transcript.Str(record, "value")); value != "" {
					title = value
				}
			}
		case "item":
			if firstUser == "" && transcript.Str(record, "type") == "user" {
				data := transcript.Obj(record, "data")
				firstUser = strings.TrimSpace(transcript.Str(data, "text"))
			}
		}
	}

	if title != "" {
		return title
	}

	return firstUser
}
