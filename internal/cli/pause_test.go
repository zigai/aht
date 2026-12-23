package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/manage"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestPauseAndResumeNoOpJSONAndHuman(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")

	for _, cmd := range []string{"pause", "resume"} {
		t.Run(cmd+"/json", func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(
				context.Background(),
				[]string{"--store", path, "--json", cmd},
				strings.NewReader(""),
				&stdout,
				&stderr,
			)
			if code != 0 {
				t.Fatalf("%s --json exit = %d, stderr = %q", cmd, code, stderr.String())
			}

			var payload map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
				t.Fatalf("%s --json unmarshal: %v; out=%q", cmd, err, stdout.String())
			}

			results, ok := payload["results"].([]any)
			if !ok || len(results) != 0 {
				t.Fatalf("%s --json results = %#v, want []", cmd, payload["results"])
			}
		})

		t.Run(cmd+"/human", func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(
				context.Background(),
				[]string{"--store", path, cmd},
				strings.NewReader(""),
				&stdout,
				&stderr,
			)
			if code != 0 {
				t.Fatalf("%s exit = %d, stderr = %q", cmd, code, stderr.String())
			}

			if !strings.Contains(stdout.String(), "Summary:") {
				t.Fatalf("%s output missing Summary:\n%s", cmd, stdout.String())
			}
		})
	}
}

func TestPauseAndResumeValidationErrorsExitUsage(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	cases := [][]string{
		{"--store", path, "--json", "pause", "sess-1", "--harness", "codex"},
		{"--store", path, "--json", "pause", "sess-1", "--include-self"},
		{"--store", path, "--json", "pause", "--harness", "not-a-harness"},
		{"--store", path, "--json", "pause", "--multiplexer", "not-a-mux"},
		{"--store", path, "--json", "resume", "--message", "   "},
		{"--store", path, "pause", "-h"},
		{"--store", path, "resume", "-h"},
	}

	for _, args := range cases {
		t.Run(strings.Join(args[2:], "_"), func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(
				context.Background(),
				args,
				strings.NewReader(""),
				&stdout,
				&stderr,
			)
			if code != exitCodeUsage {
				t.Fatalf(
					"%v exit = %d, want %d; stderr=%q",
					args,
					code,
					exitCodeUsage,
					stderr.String(),
				)
			}

			if stdout.Len() != 0 {
				t.Fatalf("%v wrote stdout %q", args, stdout.String())
			}

			if stderr.Len() == 0 {
				t.Fatalf("%v omitted stderr diagnostic", args)
			}
		})
	}
}

func TestPauseExplicitNonRunningSessionReturnsSkippedError(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	store := registry.NewJournal(path, adapters.Rules{})
	live := registry.PresenceLive
	idle := registry.ActivityIdle

	session, err := store.Observe(t.Context(), registry.Observation{
		Harness: registry.Harness("codex"),
		At:      time.Now().UTC(),
		Subject: registry.ObservationIdentity{SessionID: "idle-session"},
		Evidence: &registry.Report{
			Event:    "stop",
			Claim:    &live,
			Activity: &idle,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var stdout bytes.Buffer
	if err := runTestCLI(
		t.Context(),
		[]string{"--store", path, "pause", shortRegistryID(session.ID), "--dry-run"},
		&stdout,
		&bytes.Buffer{},
	); !errors.Is(err, errPauseTargetSkipped) {
		t.Fatalf("pause idle session error = %v, want errPauseTargetSkipped", err)
	}

	if !strings.Contains(stdout.String(), "session is not running") ||
		!strings.Contains(stdout.String(), "skipped=1") {
		t.Fatalf("pause output = %q", stdout.String())
	}
}

func TestResumePrunesDeadPausedSessionsAndIgnoresUnpausedSessions(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "sessions.json")
	store := registry.NewJournal(path, adapters.Rules{})
	now := time.Now().UTC()
	live := registry.PresenceLive
	waiting := registry.ActivityWaiting

	// An unpaused waiting session exists in the registry.
	unpaused, err := store.Observe(t.Context(), registry.Observation{
		Harness: registry.Harness("claude"),
		At:      now,
		Subject: registry.ObservationIdentity{SessionID: "unpaused-waiting"},
		Evidence: &registry.Report{
			Event:    "permission_request",
			Claim:    &live,
			Activity: &waiting,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Only a dead session is recorded in the persisted pause state.
	statePath := manage.PauseStatePath(path)
	if err := manage.WritePauseState(statePath, manage.PauseState{
		UpdatedAt: now,
		Sessions: []manage.PausedSession{
			{ID: "codex:dead-session", Harness: registry.Harness("codex"), PausedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Explicit resume of the unpaused session must be skipped and return error.
	var explicitOut bytes.Buffer
	if err := runTestCLI(
		t.Context(),
		[]string{"--store", path, "resume", shortRegistryID(unpaused.ID), "--dry-run"},
		&explicitOut,
		&bytes.Buffer{},
	); !errors.Is(err, errResumeTargetSkipped) {
		t.Fatalf("explicit unpaused resume error = %v, want errResumeTargetSkipped", err)
	}

	if !strings.Contains(explicitOut.String(), "session was not paused") {
		t.Fatalf("explicit resume output = %q", explicitOut.String())
	}

	// Bare `aht resume --json` skips and prunes the dead paused session without touching unpaused.
	var stdout bytes.Buffer
	if err := runTestCLI(
		t.Context(),
		[]string{"--store", path, "--json", "resume"},
		&stdout,
		&bytes.Buffer{},
	); err != nil {
		t.Fatalf("resume failed: %v", err)
	}

	var result manage.ResumeResult
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal resume JSON: %v; out=%q", err, stdout.String())
	}

	if result.Resumed != 0 || result.Skipped != 1 || result.Remaining != 0 ||
		len(result.Results) != 1 || result.Results[0].ID != "codex:dead-session" ||
		result.Results[0].Reason != "session no longer exists" {
		t.Fatalf("unexpected resume result: %+v", result)
	}

	if _, err := os.Stat(statePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pruned pause state file to be removed, stat err = %v", err)
	}
}

func TestPauseAndResumeHelp(t *testing.T) {
	t.Parallel()

	for _, cmd := range []string{"pause", "resume"} {
		var stdout, stderr bytes.Buffer

		code := executeCLI(
			context.Background(),
			[]string{cmd, "--help"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if code != 0 {
			t.Fatalf("%s --help exit = %d, stderr = %q", cmd, code, stderr.String())
		}

		if !strings.Contains(stdout.String(), "Usage:") ||
			!strings.Contains(stdout.String(), "--dry-run") {
			t.Fatalf("%s --help missing expected content:\n%s", cmd, stdout.String())
		}
	}
}
