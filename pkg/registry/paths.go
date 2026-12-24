package registry

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	// StorePathEnv overrides the exact registry store path.
	StorePathEnv = "AHT_STORE"
	// StateDirEnv overrides the registry state directory.
	StateDirEnv = "AHT_STATE_DIR"
)

func DefaultStateDir() string {
	if value := trimmedEnv(StateDirEnv); value != "" {
		return value
	}

	if value := trimmedEnv("XDG_STATE_HOME"); value != "" && filepath.IsAbs(value) {
		return filepath.Join(value, "aht")
	}

	if home := trimmedEnv("HOME"); home != "" {
		return filepath.Join(home, ".local", "state", "aht")
	}

	return filepath.Join(os.TempDir(), "aht")
}

func DefaultStorePath() string {
	if value := trimmedEnv(StorePathEnv); value != "" {
		return value
	}

	return filepath.Join(DefaultStateDir(), "state.json")
}

func trimmedEnv(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func journalPath(storePath string) string { return storePath + ".journal.jsonl" }

func storeLockPath(storePath string) string { return storePath + ".lock" }

func ownerLockPath(storePath string) string { return storePath + ".owner.lock" }
