package omp_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/zigai/aht/v2/pkg/history"
	"github.com/zigai/aht/v2/pkg/registry"
)

func writeHistoryFile(t *testing.T, path string, body string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func treeTranscript(id string, prompt string) string {
	return `{"type":"session","id":"` + id + `","cwd":"/work"}` + "\n" +
		`{"type":"message","id":"u1","message":{"role":"user","content":"` + prompt + `"}}` + "\n"
}

func TestHistorySkipsToolCallLogs(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	project := filepath.Join(root, "-work")
	artifacts := filepath.Join(project, "2026-09-01T10-00-00-000Z_example-session")
	mainTranscript := filepath.Join(project, "2026-09-01T10-00-00-000Z_example-session.jsonl")
	subagent := filepath.Join(artifacts, "Reviewer.jsonl")

	writeHistoryFile(t, mainTranscript, treeTranscript("example-session", "shared-term main"))
	writeHistoryFile(t, subagent, treeTranscript("example-subagent", "shared-term subagent"))
	writeHistoryFile(
		t,
		filepath.Join(artifacts, "changes.jsonl"),
		`{"type":"call","agent":"Main","tool":"bash","start":1,"label":"shared-term","end":2}`+"\n",
	)

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("omp"), Path: root}},
	}

	result, err := catalog.Search(t.Context(), history.Query{Terms: []string{"shared-term"}})
	if err != nil || len(result.Issues) != 0 {
		t.Fatalf("search = issues %#v, err %v", result.Issues, err)
	}

	paths := make([]string, 0, len(result.Matches))
	for _, match := range result.Matches {
		paths = append(paths, match.Conversation.Path)
	}

	slices.Sort(paths)

	if want := []string{mainTranscript, subagent}; !slices.Equal(paths, want) {
		t.Fatalf("paths = %q, want %q", paths, want)
	}
}
