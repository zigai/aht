package fx

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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

	var failures []error

	for i, identity := range identities {
		if err := ctx.Err(); err != nil {
			return titles, errors.Join(
				append(failures, fmt.Errorf("lookup fx session titles: %w", err))...,
			)
		}

		sessionID := sessionIDForIdentity(identity)
		indexPath := indexPathForIdentity(identity)

		if sessionID != "" && indexPath != "" {
			title, err := indexTitle(indexCache, indexPath, sessionID)
			if err != nil {
				failures = append(failures, err)
			}

			if title != "" {
				titles[i] = title
				continue
			}
		}

		if logPath := logPathForIdentity(identity); logPath != "" {
			title, err := readTitleFromLog(logPath)
			titles[i] = title

			if err != nil {
				failures = append(failures, err)
			}
		}
	}

	return titles, errors.Join(failures...)
}

func sessionIDForIdentity(identity registry.ObservationIdentity) string {
	if cleanID := cleanSessionID(identity.SessionID); cleanID != "" {
		return cleanID
	}

	if identity.SessionPath == "" {
		return ""
	}

	return cleanSessionID(filepath.Base(filepath.Dir(identity.SessionPath)))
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

func indexTitle(
	cache map[string]map[string]string,
	indexPath string,
	sessionID string,
) (string, error) {
	entries, loaded := cache[indexPath]
	if !loaded {
		var err error

		entries, err = readIndexTitles(indexPath)
		if err != nil {
			return "", err
		}

		cache[indexPath] = entries
	}

	return entries[sessionID], nil
}

func readIndexTitles(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}

		return nil, fmt.Errorf("open fx title index %s: %w", path, err)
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

	if err := scanner.Err(); err != nil {
		return titles, fmt.Errorf("scan fx title index %s: %w", path, err)
	}

	return titles, nil
}

func readTitleFromLog(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("open fx session log %s: %w", path, err)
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

		updateLogTitle(record, &title, &firstUser)
	}

	resolved := firstUser
	if title != "" {
		resolved = title
	}

	if err := scanner.Err(); err != nil {
		return resolved, fmt.Errorf("scan fx session log %s: %w", path, err)
	}

	return resolved, nil
}

func updateLogTitle(record transcript.Record, title *string, firstUser *string) {
	switch transcript.Str(record, "kind") {
	case "set":
		if transcript.Str(record, "key") == "title" {
			if value := strings.TrimSpace(transcript.Str(record, "value")); value != "" {
				*title = value
			}
		}
	case "item":
		if *firstUser == "" && transcript.Str(record, "type") == "user" {
			data := transcript.Obj(record, "data")
			*firstUser = strings.TrimSpace(transcript.Str(data, "text"))
		}
	}
}
