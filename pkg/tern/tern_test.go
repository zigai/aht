package tern_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
	"github.com/zigai/aht/v2/pkg/tern"
)

func TestLocationFromEnvAndSamePane(t *testing.T) {
	t.Parallel()

	driver := tern.NewDriver()
	env := map[string]string{
		"TERM_PROGRAM":     "tern",
		"TERN_PANE":        "8589934595",
		"TERN_PANE_SOCKET": `\\.\pipe\tern-user`,
		"TERN_WINDOW_KEY":  "2",
	}

	loc := driver.LocationFromEnv(func(k string) string { return env[k] })
	if loc.Kind != registry.MultiplexerTern || loc.PaneID != "8589934595" ||
		loc.ServerID != `\\.\pipe\tern-user` || loc.WorkspaceID != "2" {
		t.Fatalf("unexpected location: %+v", loc)
	}

	other := registry.Location{
		Kind:     registry.MultiplexerTern,
		ServerID: `\\.\pipe\tern-user`,
		PaneID:   "8589934595",
	}
	if !driver.SamePane(loc, other) {
		t.Fatalf("expected SamePane to match %+v and %+v", loc, other)
	}

	different := other

	different.PaneID = "8589934596"
	if driver.SamePane(loc, different) {
		t.Fatalf("expected SamePane to reject different pane IDs")
	}

	if got := driver.LocationFromEnv(func(string) string { return "" }); !got.Empty() {
		t.Fatalf("expected empty location without TERN_PANE, got %+v", got)
	}
}

func TestListPanesPreserves64BitIDsAndProcesses(t *testing.T) {
	t.Parallel()

	run := func(_ context.Context, _ map[string]string, args ...string) (string, error) {
		switch args[0] {
		case "inspect":
			return `{
  "sessions": [{
    "id": 4,
    "name": "Default",
    "tabs": [{
      "id": 8589934596,
      "number": 2,
      "name": "worker",
      "blocks": [
        {"id": 9007199254740993, "title": "codex", "cwd": "/work", "program": "codex", "live": true, "exited": false},
        {"id": 9007199254740994, "title": "done", "cwd": "/work", "program": "codex", "live": true, "exited": 0},
        {
          "id": 8589934602,
          "title": "",
          "cwd": "/work",
          "program": "",
          "browser": "http://127.0.0.1:1420/",
          "live": false,
          "exited": null
        }
      ]
    }]
  }],
  "panes": [
    {"pane": 9007199254740993, "program": "codex", "cwd": "/work", "title": "codex"}
  ]
}`, nil
		case "process":
			if args[1] != "4/9007199254740993" {
				t.Fatalf("unexpected process selector: %v", args)
			}

			return `{"pane":9007199254740993,` +
				`"child":{"pid":100,"name":"pwsh.exe","argv":[],"cwd":null},` +
				`"group":200,` +
				`"foreground":{"pid":200,"name":"codex.exe","argv":["codex"],"cwd":"/work/sub"}}`, nil
		default:
			t.Fatalf("unexpected tern command: %v", args)
			return "", nil
		}
	}

	panes, err := tern.ListPanesWithOptions(t.Context(), tern.ListOptions{Run: run})
	if err != nil {
		t.Fatalf("ListPanesWithOptions failed: %v", err)
	}

	if len(panes) != 1 {
		t.Fatalf("expected 1 terminal pane (exited and browser skipped), got %d", len(panes))
	}

	pane := panes[0]
	if pane.Location.PaneID != "9007199254740993" || pane.Location.SessionID != "4" ||
		pane.Location.TabID != "8589934596" || pane.Location.TabName != "worker" {
		t.Fatalf("unexpected location: %+v", pane.Location)
	}

	if pane.CWD != "/work/sub" || len(pane.Processes) != 2 || pane.Processes[0].PID != 200 {
		t.Fatalf("unexpected process/cwd info: %+v", pane)
	}
}

func TestListPanesMultiWindowAndCustomDaemonSocket(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		seenSockets []string
	)

	run := func(_ context.Context, env map[string]string, args ...string) (string, error) {
		mu.Lock()

		seenSockets = append(seenSockets, env["TERN_DAEMON_SOCKET"])

		mu.Unlock()

		switch args[0] {
		case "inspect":
			if len(args) == 2 {
				return `{
					"sessions": [],
					"clients": [
						{"kind": "window", "window": ""},
						{"kind": "window", "window": "2"},
						{"kind": "cli", "window": ""}
					]
				}`, nil
			}

			win := args[2]
			if win == "" {
				return `{"sessions":[{"id":1,"name":"s1","tabs":[` +
					`{"id":10,"number":1,"name":"t1","blocks":[` +
					`{"id":100,"live":true,"exited":null}]}]}]}`, nil
			}

			return `{"sessions":[{"id":2,"name":"s2","tabs":[` +
				`{"id":20,"number":1,"name":"t2","blocks":[` +
				`{"id":200,"live":true,"exited":false}]}]}]}`, nil
		case "process":
			return `{"pane":` + args[1] +
				`,"child":{"pid":500,"name":"zsh","argv":["zsh"],"cwd":"/tmp"}` +
				`,"group":500` +
				`,"foreground":{"pid":500,"name":"zsh","argv":["zsh"],"cwd":"/tmp"}}`, nil
		default:
			t.Fatalf("unexpected args: %v", args)
			return "", nil
		}
	}

	panes, err := tern.ListPanesWithOptions(t.Context(), tern.ListOptions{
		Run:      run,
		ServerID: "/custom/tern.sock",
	})
	if err != nil {
		t.Fatalf("ListPanesWithOptions failed: %v", err)
	}

	if len(panes) != 2 {
		t.Fatalf("expected 2 panes across 2 windows, got %d: %+v", len(panes), panes)
	}

	if panes[0].Location.WorkspaceID != "" || panes[1].Location.WorkspaceID != "2" {
		t.Fatalf(
			"unexpected window keys: %q, %q",
			panes[0].Location.WorkspaceID,
			panes[1].Location.WorkspaceID,
		)
	}

	for _, s := range seenSockets {
		if s != "/custom/tern.sock" {
			t.Fatalf("expected TERN_DAEMON_SOCKET=/custom/tern.sock, got %q", s)
		}
	}
}

func TestCapturePaneUsesJSONAndBatchCaptures(t *testing.T) {
	t.Parallel()

	pane := mux.Pane{
		Location: registry.Location{
			Kind:        registry.MultiplexerTern,
			ServerID:    "/custom/tern.sock",
			SessionID:   "4",
			WorkspaceID: "2",
			PaneID:      "5",
		},
		Title: "omp",
	}

	driver := tern.Driver{
		ListOptions: tern.ListOptions{
			Run: func(_ context.Context, env map[string]string, args ...string) (string, error) {
				if env["TERN_DAEMON_SOCKET"] != "/custom/tern.sock" {
					t.Fatalf("expected socket env, got %v", env)
				}

				want := "capture 4/5 --window 2 --surfaces --json"
				if strings.Join(args, " ") != want {
					t.Fatalf("got %q, want %q", strings.Join(args, " "), want)
				}

				return `{"block":5,"text":"hello from surface\n"}`, nil
			},
		},
	}

	captures := driver.CapturePanes(t.Context(), []mux.Pane{pane})
	if len(captures) != 1 || captures[0].Err != nil {
		t.Fatalf("unexpected batch captures: %+v", captures)
	}

	if captures[0].Snapshot.Text != "hello from surface\n" || captures[0].Snapshot.Title != "omp" {
		t.Fatalf("unexpected snapshot: %+v", captures[0].Snapshot)
	}

	badDriver := tern.Driver{
		ListOptions: tern.ListOptions{
			Run: func(_ context.Context, _ map[string]string, _ ...string) (string, error) {
				return `not json`, nil
			},
		},
	}
	if _, err := badDriver.CapturePane(t.Context(), pane); err == nil {
		t.Fatal("expected error for invalid capture JSON")
	}
}

func TestSendKeysRoutesDaemonEnvAndRetriesSecondaryWindow(t *testing.T) {
	t.Parallel()

	var (
		calls  []string
		gotEnv map[string]string
	)

	driver := tern.Driver{
		ListOptions: tern.ListOptions{
			ServerID: "/active.sock",
			Run: func(_ context.Context, env map[string]string, args ...string) (string, error) {
				gotEnv = env
				joined := strings.Join(args, " ")

				calls = append(calls, joined)
				switch joined {
				case "send 4/5 keys ctrl+c enter escape":
					return "", errors.New("tern send: no block is called `4/5`")
				case "inspect --json":
					return `{"sessions":[],"clients":[` +
						`{"kind":"window","window":""},{"kind":"window","window":"2"}]}`, nil
				case "send 4/5 --window  keys ctrl+c enter escape":
					return "", errors.New("tern send: no block is called `4/5`")
				case "send 4/5 --window 2 keys ctrl+c enter escape":
					return "", nil
				default:
					t.Fatalf("unexpected call: %s", joined)
					return "", nil
				}
			},
		},
	}

	if err := driver.SendKeys(
		t.Context(),
		"/other.sock",
		"4/5",
		"C-c",
		"Enter",
		"Esc",
	); err != nil {
		t.Fatalf("SendKeys failed: %v", err)
	}

	if gotEnv["TERN_DAEMON_SOCKET"] != "/other.sock" {
		t.Fatalf("expected TERN_DAEMON_SOCKET=/other.sock, got %v", gotEnv)
	}

	if len(calls) != 4 {
		t.Fatalf("expected retry on secondary window, got calls: %v", calls)
	}
}

func TestSubmitTextSendsTextThenEnter(t *testing.T) {
	var calls []string

	driver := tern.Driver{
		ListOptions: tern.ListOptions{
			Run: func(_ context.Context, _ map[string]string, args ...string) (string, error) {
				calls = append(calls, strings.Join(args, " "))
				return "", nil
			},
		},
	}

	if err := driver.SubmitText(t.Context(), "", "4/5", "continue"); err != nil {
		t.Fatalf("SubmitText failed: %v", err)
	}

	if len(calls) != 2 || calls[0] != "send 4/5 text continue" ||
		calls[1] != "send 4/5 keys enter" {
		t.Fatalf("calls = %q, want text then enter", calls)
	}

	calls = nil

	if err := driver.SubmitText(t.Context(), "", "4/5", ""); err != nil {
		t.Fatalf("SubmitText empty failed: %v", err)
	}

	if len(calls) != 1 || calls[0] != "send 4/5 keys enter" {
		t.Fatalf("empty text calls = %q, want enter only", calls)
	}

	if err := driver.SubmitText(t.Context(), "", "", "continue"); err == nil {
		t.Fatal("expected SubmitText to reject empty pane ID")
	}

	var gotEnv map[string]string

	calls = nil
	driver.ListOptions.ServerID = `\\.\pipe\tern-active`
	driver.ListOptions.Run = func(
		_ context.Context,
		env map[string]string,
		args ...string,
	) (string, error) {
		gotEnv = env

		calls = append(calls, strings.Join(args, " "))

		return "", nil
	}

	if err := driver.SubmitText(
		t.Context(),
		`\\.\pipe\tern-other`,
		"4/5",
		"Continue.",
	); err != nil {
		t.Fatalf("SubmitText routed to other daemon failed: %v", err)
	}

	if gotEnv["TERN_DAEMON_SOCKET"] != `\\.\pipe\tern-other` {
		t.Fatalf("expected TERN_DAEMON_SOCKET=\\\\.\\pipe\\tern-other, got %v", gotEnv)
	}

	if len(calls) != 2 || calls[0] != "send 4/5 text Continue." ||
		calls[1] != "send 4/5 keys enter" {
		t.Fatalf("routed calls = %q, want text then enter", calls)
	}
}
