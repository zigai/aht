package claude_test

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func userRecord(id string, text string) string {
	return `{"type":"user","sessionId":"example-session","cwd":"/work","uuid":"` + id +
		`","timestamp":"2026-09-01T10:00:00Z","message":{"role":"user","content":"` +
		text + `"}}` + "\n"
}

func TestHistorySkipsWorkflowJournals(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	session := filepath.Join(root, "-work", "example-session")
	parent := session + ".jsonl"
	workflow := filepath.Join(session, "subagents", "workflows", "wf_123")
	workflowAgent := filepath.Join(workflow, "agent-2.jsonl")

	writeHistoryFile(t, parent, userRecord("u1", "shared-term parent"))
	writeHistoryFile(
		t,
		filepath.Join(session, "subagents", "agent-1.jsonl"),
		userRecord("u2", "shared-term child-only"),
	)
	writeHistoryFile(t, workflowAgent, userRecord("u3", "shared-term workflow agent"))
	writeHistoryFile(
		t,
		filepath.Join(workflow, "journal.jsonl"),
		`{"type":"launched"}`+"\n"+
			`{"type":"started","agentId":"a2","label":"shared-term","phase":"Fix"}`+"\n",
	)

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("claude"), Path: root}},
	}

	for _, test := range []struct {
		term  string
		paths []string
	}{
		{"shared-term", []string{parent, workflowAgent}},
		{"child-only", []string{parent}},
	} {
		result, err := catalog.Search(t.Context(), history.Query{Terms: []string{test.term}})
		if err != nil || len(result.Issues) != 0 {
			t.Fatalf("search %q = issues %#v, err %v", test.term, result.Issues, err)
		}

		paths := make([]string, 0, len(result.Matches))
		for _, match := range result.Matches {
			paths = append(paths, match.Conversation.Path)
		}

		slices.Sort(paths)

		if !slices.Equal(paths, test.paths) {
			t.Fatalf("search %q paths = %q, want %q", test.term, paths, test.paths)
		}
	}
}

func TestHistoryMarksWorkflowAgentsAsSubagents(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	session := filepath.Join(root, "-work", "example-session")
	parent := session + ".jsonl"
	workflowAgent := filepath.Join(session, "subagents", "workflows", "wf_123", "agent-2.jsonl")
	foreignAgent := filepath.Join(session, "subagents", "agent-3.jsonl")

	writeHistoryFile(t, parent, userRecord("u1", "shared-term parent"))
	writeHistoryFile(
		t,
		filepath.Join(session, "subagents", "agent-1.jsonl"),
		userRecord("u2", "shared-term folded child"),
	)
	writeHistoryFile(t, workflowAgent, userRecord("u3", "shared-term workflow agent"))
	writeHistoryFile(
		t,
		foreignAgent,
		strings.ReplaceAll(
			userRecord("u4", "shared-term foreign agent"),
			`"sessionId":"example-session"`,
			`"sessionId":"other-session"`,
		),
	)

	catalog := history.Catalog{
		IndexPath: filepath.Join(t.TempDir(), "index.sqlite"),
		Sources:   []history.Source{{Harness: registry.Harness("claude"), Path: root}},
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

		want := map[string]string{parent: ""}
		if !exclude {
			want[workflowAgent] = "example-session"
			want[foreignAgent] = "example-session"
		}

		if !maps.Equal(parents, want) {
			t.Fatalf("exclude=%t parents = %q, want %q", exclude, parents, want)
		}
	}
}
