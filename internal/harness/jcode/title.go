package jcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/zigai/aht/v2/pkg/registry"
)

type sessionTitleDocument struct {
	Title       string `json:"title"`
	CustomTitle string `json:"custom_title"`
}

func (jcodeHarness) SessionTitles(
	ctx context.Context,
	identities []registry.ObservationIdentity,
) ([]string, error) {
	titles := make([]string, len(identities))

	for i, identity := range identities {
		if err := ctx.Err(); err != nil {
			return titles, fmt.Errorf("lookup jcode session titles: %w", err)
		}

		path := identity.SessionPath
		if path == "" && identity.SessionID != "" {
			path = jcodeSessionPath(identity.SessionID)
		}

		if path == "" {
			continue
		}

		title, err := readSessionTitle(path)
		if err != nil {
			continue
		}

		titles[i] = title
	}

	return titles, nil
}

func readSessionTitle(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("reading jcode session %s: %w", path, err)
	}

	var doc sessionTitleDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("decoding jcode session %s: %w", path, err)
	}

	if title := strings.TrimSpace(doc.CustomTitle); title != "" {
		return title, nil
	}

	return strings.TrimSpace(doc.Title), nil
}
