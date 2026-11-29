package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/zigai/aht/v2/pkg/history"
)

func showCLIFixture(t *testing.T) string {
	t.Helper()
	searchCLIHome(t)
	root := t.TempDir()

	writeSearchFixtureBody(
		t,
		filepath.Join(root, "show.jsonl"),
		`{"type":"session","id":"show-session","cwd":"/work/show","timestamp":"2026-09-01T10:00:00Z"}`+"\n"+
			showCLIMessage(
				"u1",
				"01",
				"user",
				`"first question"`,
			)+
			showCLIMessage(
				"a1",
				"02",
				"assistant",
				`"first line\n\tindented \u001b[31mred\u001b[0m"`,
			)+
			showCLIMessage(
				"t1",
				"03",
				"toolResult",
				`[{"type":"text","text":"tool output"}]`,
			)+
			showCLIMessage(
				"u2",
				"04",
				"user",
				`"second question"`,
			)+
			showCLIMessage(
				"a2",
				"05",
				"assistant",
				`"second answer"`,
			),
	)
	writeSearchFixtureBody(t, filepath.Join(root, "other.jsonl"), piSession(
		"show-other",
		"/work/other",
		"2026-09-01T09:00:00Z",
	))

	return "pi=" + root
}

func showCLIMessage(id string, minute string, role string, content string) string {
	return `{"type":"message","id":"` + id + `","timestamp":"2026-09-01T10:` + minute +
		`:00Z","message":{"role":"` + role + `","content":` + content + "}}\n"
}

func runShowCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()

	args = append(
		[]string{"--no-config", "--store", filepath.Join(t.TempDir(), "state.json")},
		args...,
	)

	var stdout, stderr bytes.Buffer

	code := executeCLI(t.Context(), args, strings.NewReader(""), &stdout, &stderr)

	return code, stdout.String(), stderr.String()
}

func TestShowCLIPrintsHeaderAndFullMessages(t *testing.T) {
	source := showCLIFixture(t)

	code, stdout, stderr := runShowCLI(t, "show", "show-s", "--source", source)
	if code != 0 {
		t.Fatalf("show exit %d stderr=%q", code, stderr)
	}

	root := strings.TrimPrefix(source, "pi=")
	for label, want := range map[string]string{
		"Harness":  "pi",
		"Session":  "show-session",
		"Title":    "first question",
		"CWD":      "/work/show",
		"Updated":  "2026-09-01T10:05:00Z",
		"Messages": "4",
		"History":  filepath.Join(root, "show.jsonl"),
		"Resume":   "cd /work/show && ",
	} {
		if got := showHeaderValue(stdout, label); !strings.HasPrefix(got, want) {
			t.Errorf("header %s = %q, want %q:\n%s", label, got, want, stdout)
		}
	}

	for _, want := range []string{
		"\n#1 [L2] 2026-09-01T10:01:00Z user:\n  first question\n",
		"\n#2 [L3] 2026-09-01T10:02:00Z assistant:\n  first line\n      indented  [31mred [0m\n",
		"\n#4 [L6] 2026-09-01T10:05:00Z assistant:\n  second answer\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}

	if strings.Contains(stdout, "\x1b") || strings.Contains(stdout, "tool output") ||
		strings.Contains(stdout, "Showing") {
		t.Fatalf("output shows controls, tools, or a footer:\n%s", stdout)
	}
}

func showHeaderValue(output string, label string) string {
	for line := range strings.Lines(output) {
		if value, ok := strings.CutPrefix(line, label+":"); ok {
			return strings.TrimSpace(value)
		}
	}

	return ""
}

func TestShowCLIWindowFooterAndTools(t *testing.T) {
	source := showCLIFixture(t)

	for _, tt := range []struct {
		name     string
		args     []string
		messages []string
		footer   string
	}{
		{
			"offset and limit",
			[]string{"--offset", "1", "--limit", "2"},
			[]string{"#2 [L3]", "#3 [L5]"},
			"Showing messages 2-3 of 4.",
		},
		{"tail", []string{"--tail", "1"}, []string{"#4 [L6]"}, "Showing messages 4-4 of 4."},
		{
			"around line",
			[]string{"--around-line", "4", "--context", "1"},
			[]string{"#1 [L2]", "#2 [L3]", "#3 [L5]"},
			"Showing messages 1-3 of 4.",
		},
		{"offset beyond end", []string{"--offset", "9"}, nil, "Showing no messages of 4."},
		{
			"tools",
			[]string{"--include-tools", "--role", "tool"},
			[]string{"#1 [L4] 2026-09-01T10:03:00Z tool-output:\n  tool output"},
			"",
		},
		{
			"agent role",
			[]string{"--role", "agent", "--head", "1"},
			[]string{"#1 [L3] 2026-09-01T10:02:00Z assistant:"},
			"Showing messages 1-1 of 2.",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"show", "show-session", "--source", source}, tt.args...)

			code, stdout, stderr := runShowCLI(t, args...)
			if code != 0 {
				t.Fatalf("show exit %d stderr=%q", code, stderr)
			}

			if got := strings.Count(stdout, "\n#"); got != len(tt.messages) {
				t.Fatalf("shown %d messages, want %d:\n%s", got, len(tt.messages), stdout)
			}

			for _, want := range tt.messages {
				if !strings.Contains(stdout, "\n"+want) {
					t.Errorf("output lacks %q:\n%s", want, stdout)
				}
			}

			if tt.footer == "" && strings.Contains(stdout, "Showing") ||
				!strings.HasSuffix(stdout, tt.footer+"\n") {
				t.Fatalf("output footer, want %q:\n%s", tt.footer, stdout)
			}
		})
	}
}

func TestShowCLIJSONOutput(t *testing.T) {
	source := showCLIFixture(t)

	code, stdout, stderr := runShowCLI(
		t,
		"--json",
		"show",
		"show-session",
		"--source",
		source,
		"--head",
		"2",
	)
	if code != 0 {
		t.Fatalf("show exit %d stderr=%q", code, stderr)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stdout), &fields); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}

	for _, key := range []string{
		"conversation",
		"messages",
		"total_messages",
		"start_index",
		"truncated",
		"resume_command",
		"live",
	} {
		if _, ok := fields[key]; !ok {
			t.Errorf("JSON lacks %q: %s", key, stdout)
		}
	}

	var result history.ReadResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatal(err)
	}

	texts := make([]string, len(result.Messages))
	for i, message := range result.Messages {
		texts[i] = message.Text
	}

	if diff := cmp.Diff(
		[]string{"first question", "first line\n\tindented \x1b[31mred\x1b[0m"},
		texts,
	); diff != "" {
		t.Fatalf("JSON messages (-want +got):\n%s", diff)
	}

	if result.Conversation.SessionID != "show-session" || result.TotalMessages != 4 ||
		result.StartIndex != 0 || !result.Truncated {
		t.Fatalf("JSON result = %+v", result)
	}
}

func TestShowCLIResolutionFailures(t *testing.T) {
	source := showCLIFixture(t)

	code, stdout, stderr := runShowCLI(t, "show", "show", "--source", source)
	if code != exitCodeGeneral || stdout != "" ||
		!strings.Contains(
			stderr,
			"pi show-session ",
		) || !strings.Contains(stderr, "pi show-other ") {
		t.Fatalf("ambiguous prefix: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}

	code, stdout, stderr = runShowCLI(t, "show", "missing", "--source", source)
	if code != exitCodeGeneral || stdout != "" || !strings.Contains(stderr, "not found") {
		t.Fatalf("missing session: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestShowCLINoRefreshNeedsAnIndex(t *testing.T) {
	source := showCLIFixture(t)

	code, _, stderr := runShowCLI(t, "show", "show-session", "--source", source, "--no-refresh")
	if code != exitCodeGeneral || !strings.Contains(stderr, "without --no-refresh") {
		t.Fatalf("unbuilt index: exit %d stderr=%q", code, stderr)
	}

	if code, _, stderr = runShowCLI(t, "show", "show-session", "--source", source); code != 0 {
		t.Fatalf("refreshing show exit %d stderr=%q", code, stderr)
	}

	code, stdout, stderr := runShowCLI(
		t,
		"show",
		"show-session",
		"--source",
		source,
		"--no-refresh",
	)
	if code != 0 || !strings.Contains(stdout, "second answer") {
		t.Fatalf("snapshot show: exit %d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestShowCLIRejectsInvalidSelections(t *testing.T) {
	source := showCLIFixture(t)

	for _, args := range [][]string{
		{},
		{"a", "b"},
		{"show-session", "--head", "1", "--tail", "1"},
		{"show-session", "--head", "1", "--offset", "1"},
		{"show-session", "--around-line", "3", "--tail", "1"},
		{"show-session", "--context", "2"},
		{"show-session", "--around-line", "3", "--context", "0"},
		{"show-session", "--head", "0"},
		{"show-session", "--limit", "-1"},
		{"show-session", "--no-refresh", "--include-tools"},
		{"show-session", "--no-refresh", "--role", "tool"},
		{"show-session", "--role", "system"},
		{"show-session", "--harness", "nope"},
		{"show-session", "--source", "pi"},
		{"show-session", "--harness", "claude", "--source", source},
		{"show-session", "--head", "1", "--head", "2"},
	} {
		code, stdout, stderr := runShowCLI(t, append([]string{"show"}, args...)...)
		if code != exitCodeUsage || stdout != "" || stderr == "" {
			t.Errorf("show %v: exit %d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
	}
}
