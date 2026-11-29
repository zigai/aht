package history

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
)

func TestParseToolCallReadsNamesAndPaths(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		body  string
		names []string
		paths []string
	}{
		{
			name:  "name and JSON arguments",
			body:  `Edit {"file_path":"/Work/Models/Field.py","old_string":"a","new_string":"b"}`,
			names: []string{"edit"},
			paths: []string{"/work/models/field.py"},
		},
		{
			name: "function call array with encoded arguments",
			body: `[{"id":"1","type":"function","function":{"name":"read_file",` +
				`"arguments":"{\"path\":\"src/./app.go\"}"}}]`,
			names: []string{"read_file"},
			paths: []string{"src/app.go"},
		},
		{
			name: "call array with object arguments",
			body: `[{"toolCallId":"1","name":"view","arguments":{"path":"/a.txt"}},` +
				`{"name":"VIEW","arguments":{"filePath":"/b.txt"}}]`,
			names: []string{"view"},
			paths: []string{"/a.txt", "/b.txt"},
		},
		{
			name:  "consecutive calls",
			body:  "Read {\"file_path\":\"/x.go\"}\nGrep {\"pattern\":\"y\"}\nEdit {\"notebook_path\":\"/n.ipynb\"}",
			names: []string{"read", "grep", "edit"},
			paths: []string{"/x.go", "/n.ipynb"},
		},
		{
			name:  "key and value lines",
			body:  "view_file\nAbsolutePath: /work/main.go\nStartLine: 1\nTargetFile: /work/other.go",
			names: []string{"view_file"},
			paths: []string{"/work/main.go", "/work/other.go"},
		},
		{
			name: "patch envelope",
			body: "apply_patch *** Begin Patch\n*** Update File: a/old.go\n*** Move to: a/new.go\n" +
				"@@\n-*** Add File: not-a-header\n*** Add File: b.go\n*** Delete File: c.go\n*** End Patch",
			names: []string{"apply_patch"},
			paths: []string{"a/old.go", "a/new.go", "b.go", "c.go"},
		},
		{
			name:  "patch envelope in JSON arguments",
			body:  `apply_patch {"input":"*** Begin Patch\n*** Update File: /w/x.py\n+y\n*** End Patch"}`,
			names: []string{"apply_patch"},
			paths: []string{"/w/x.py"},
		},
		{
			name:  "nested and listed path keys",
			body:  `multi_edit {"edits":[{"old_path":"/o","new_path":"/n"}],"files":"skipped","file":["/f1","/f2"]}`,
			names: []string{"multi_edit"},
			paths: []string{"/o", "/n", "/f1", "/f2"},
		},
		{
			name:  "command arguments name no files",
			body:  `Bash {"command":"cat /etc/hosts","description":"path: /nope"}`,
			names: []string{"bash"},
			paths: nil,
		},
		{
			name:  "truncated arguments",
			body:  `Write {"file_path":"/partial.go","content":"unterminated`,
			names: []string{"write"},
			paths: nil,
		},
		{
			name:  "not a tool name",
			body:  `"quoted" {"path":"/p"}`,
			names: nil,
			paths: []string{"/p"},
		},
		{name: "empty", body: " \n ", names: nil, paths: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			sortStrings := cmpopts.SortSlices(func(a, b string) bool { return a < b })

			call := parseToolCall(test.body)
			if diff := cmp.Diff(
				test.names,
				call.names,
				cmpopts.EquateEmpty(),
				sortStrings,
			); diff != "" {
				t.Errorf("names (-want +got):\n%s", diff)
			}

			if diff := cmp.Diff(
				test.paths,
				call.paths,
				cmpopts.EquateEmpty(),
				sortStrings,
			); diff != "" {
				t.Errorf("paths (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCapToolCallKeepsWholeRunes(t *testing.T) {
	t.Parallel()

	for _, text := range []string{
		"short",
		strings.Repeat("a", maxToolCallBytes),
		strings.Repeat("a", maxToolCallBytes-1) + "é tail",
		strings.Repeat("界", maxToolCallBytes),
	} {
		capped := capToolCall(text)
		if len(capped) > maxToolCallBytes || !utf8.ValidString(capped) ||
			!strings.HasPrefix(text, capped) ||
			(len(text) <= maxToolCallBytes && capped != text) ||
			len(capped) < maxToolCallBytes-utf8.UTFMax && len(text) > maxToolCallBytes {
			t.Fatalf("capToolCall(%d bytes) = %d bytes", len(text), len(capped))
		}
	}
}
