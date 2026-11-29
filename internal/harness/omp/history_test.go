package omp_test

import (
	"maps"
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

func TestHistoryNamesSubagentParentSession(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	project := filepath.Join(root, "-work_project")
	artifacts := filepath.Join(project, "2026-09-01T10-00-00-000Z_example-session")
	mainTranscript := artifacts + ".jsonl"
	subagent := filepath.Join(artifacts, "Reviewer.jsonl")
	nested := filepath.Join(artifacts, "Reviewer", "Reviewer.Checks.jsonl")

	writeHistoryFile(t, mainTranscript, treeTranscript("example-session", "shared-term main"))
	writeHistoryFile(t, subagent, treeTranscript("example-subagent", "shared-term subagent"))
	writeHistoryFile(t, nested, treeTranscript("example-nested", "shared-term nested"))

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("omp"), Path: root}},
	}

	for _, exclude := range []bool{false, true} {
		result, err := catalog.Search(t.Context(), history.Query{
			ExcludeSubagents: exclude,
			Terms:            []string{"shared-term"},
		})
		if err != nil || len(result.Issues) != 0 {
			t.Fatalf("exclude=%t search = issues %#v, err %v", exclude, result.Issues, err)
		}

		parents := map[string]string{}
		for _, match := range result.Matches {
			parents[match.Conversation.Path] = match.Conversation.ParentSessionID
		}

		want := map[string]string{mainTranscript: ""}
		if !exclude {
			want[subagent] = "example-session"
			want[nested] = "example-session"
		}

		if !maps.Equal(parents, want) {
			t.Fatalf("exclude=%t parents = %q, want %q", exclude, parents, want)
		}
	}
}

func TestHistorySeparatesToolCallsFromToolOutput(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeHistoryFile(
		t,
		filepath.Join(root, "-work", "2026-09-01T10-00-00-000Z_example-session.jsonl"),
		treeTranscript("example-session", "find it")+
			`{"type":"message","id":"a1","message":{"role":"assistant","content":[`+
			`{"type":"toolCall","name":"bash","arguments":{"command":"grep call-marker"}}]}}`+"\n"+
			`{"type":"message","id":"t1","message":{"role":"toolResult","content":"output-marker"}}`+"\n",
	)

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("omp"), Path: root}},
	}

	for _, tt := range []struct {
		term  string
		query history.Query
		match bool
	}{
		{"call-marker", history.Query{IncludeToolCalls: true}, true},
		{"output-marker", history.Query{IncludeToolCalls: true}, false},
		{"output-marker", history.Query{IncludeTools: true}, true},
		{"call-marker", history.Query{Role: history.RoleToolOutput}, false},
		{"output-marker", history.Query{Role: history.RoleToolOutput}, true},
	} {
		query := tt.query
		query.Terms = []string{tt.term}

		result, err := catalog.Search(t.Context(), query)
		if err != nil || len(result.Issues) != 0 || (len(result.Matches) == 1) != tt.match {
			t.Fatalf("search %+v = %#v, %v", query, result, err)
		}
	}
}
