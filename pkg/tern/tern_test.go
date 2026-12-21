package tern_test

import (
	"context"
	"strings"
	"testing"

	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/registry"
	"github.com/zigai/aht/v2/pkg/tern"
)

func TestLocationFromEnvAndSamePane(t *testing.T) {
	driver := tern.NewDriver()
	env := map[string]string{
		"TERM_PROGRAM":     "tern",
		"TERN_PANE":        "8589934595",
		"TERN_PANE_SOCKET": `\\.\pipe\tern-user`,
	}

	loc := driver.LocationFromEnv(func(k string) string { return env[k] })
	if loc.Kind != registry.MultiplexerTern || loc.PaneID != "8589934595" ||
		loc.ServerID != `\\.\pipe\tern-user` {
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
        {"id": 9007199254740993, "title": "codex", "cwd": "/work", "program": "codex", "live": true, "exited": null},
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
    {"pane": 9007199254740993, "program": "codex", "cwd": "/work", "title": "codex", "working": true}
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
		t.Fatalf("expected 1 terminal pane (browser skipped), got %d", len(panes))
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

func TestCapturePaneExtractsSurfaceText(t *testing.T) {
	pane := mux.Pane{
		Location: registry.Location{
			Kind:      registry.MultiplexerTern,
			SessionID: "4",
			PaneID:    "5",
		},
		Title: "omp",
	}

	snapshot, err := tern.CapturePaneWithOptions(t.Context(), pane, tern.CaptureOptions{
		Run: func(_ context.Context, _ map[string]string, args ...string) (string, error) {
			if strings.Join(args, " ") != "capture 4/5 --surfaces" {
				t.Fatalf("unexpected capture args: %v", args)
			}

			return `{"block":5,"text":"hello from surface\n"}`, nil
		},
	})
	if err != nil {
		t.Fatalf("CapturePaneWithOptions failed: %v", err)
	}

	if snapshot.Text != "hello from surface\n" || snapshot.Title != "omp" {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
}

func TestSendKeysNormalizesSymbols(t *testing.T) {
	var gotArgs []string

	driver := tern.Driver{
		ListOptions: tern.ListOptions{
			Run: func(_ context.Context, _ map[string]string, args ...string) (string, error) {
				gotArgs = args
				return "", nil
			},
		},
	}

	if err := driver.SendKeys(t.Context(), "", "4/5", "C-c", "Enter", "Esc"); err != nil {
		t.Fatalf("SendKeys failed: %v", err)
	}

	want := "send 4/5 keys ctrl+c enter escape"
	if strings.Join(gotArgs, " ") != want {
		t.Fatalf("got %q, want %q", strings.Join(gotArgs, " "), want)
	}

	driver.ListOptions.ServerID = `\\.\pipe\tern-active`
	if err := driver.SendKeys(t.Context(), `\\.\pipe\tern-other`, "4/5", "Enter"); err == nil {
		t.Fatal("expected SendKeys to reject mismatched serverIdentity")
	}
}
