package jcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/zigai/aht/v2/internal/harness/titlefile"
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

	var failures []error

	for i, identity := range identities {
		if err := ctx.Err(); err != nil {
			return titles, errors.Join(
				append(failures, fmt.Errorf("lookup jcode session titles: %w", err))...,
			)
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
			failures = append(failures, err)
			continue
		}

		titles[i] = title
	}

	return titles, errors.Join(failures...)
}

func readSessionTitle(path string) (string, error) {
	file, err := titlefile.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("opening jcode session %s: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(file)
	if err != nil {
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
