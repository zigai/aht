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

func TestCommandsRejectUnexpectedArgumentsBeforeSideEffects(t *testing.T) {
	for _, args := range [][]string{
		{"list"},
		{"watch"},
		{"doctor"},
		{"manage", "state", "path"},
		{"manage", "state", "reset", "--force"},
		{"manage", "state", "clean", "--all", "--yes"},
		{"manage", "tracker", "run", "--once"},
		{"manage", "tracker", "enable"},
		{"manage", "tracker", "disable"},
		{"manage", "tracker", "status"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "missing-config.toml")

			err := runTestCLI(
				t.Context(),
				append(append([]string{"--config", configPath}, args...), "unexpected-argument"),
				&bytes.Buffer{},
				&bytes.Buffer{},
			)
			if err == nil ||
				(!strings.Contains(
					err.Error(),
					"unexpected-argument",
				) &&
					!strings.Contains(
						err.Error(),
						"unexpected argument",
					)) {
				t.Fatalf("argument error = %v", err)
			}

			if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("argument validation touched config: %v", err)
			}
		})
	}
}

func TestSetupValidatesSelectionBeforeConfigOrInstallation(t *testing.T) {
	err := runTestCLI(
		t.Context(),
		[]string{
			"--config",
			filepath.Join(t.TempDir(), "missing.toml"),
			"manage",
			"setup",
			"not-a-harness",
		},
		&bytes.Buffer{},
		&bytes.Buffer{},
	)
	if err == nil || !strings.Contains(err.Error(), "normalize agent") {
		t.Fatalf("setup validation error = %v", err)
	}
}

func TestListSummaryAcceptsDefaultSortingConfig(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "sessions.json")

	var stdout, stderr bytes.Buffer

	err := runTestCLI(
		t.Context(),
		[]string{"--store", storePath, "--json", "list", "--summary"},
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("default sorting invalidated summary: %v; stderr=%s", err, stderr.String())
	}

	err = runTestCLI(
		t.Context(),
		[]string{"--store", storePath, "--json", "list", "--summary", "--sort", "updated"},
		&stdout,
		&stderr,
	)
	if !errors.Is(err, errListSummaryFlag) {
		t.Fatalf("explicit summary sorting error = %v", err)
	}
}

func TestCleanAllRequiresConfirmationAndPreservesRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	store := registry.NewJournal(path, adapters.Rules{})

	presence := registry.PresenceGone
	if _, err := store.Observe(
		t.Context(),
		registry.Observation{
			Harness:  registry.Harness("codex"),
			At:       time.Now().Add(-time.Hour),
			Subject:  registry.ObservationIdentity{SessionID: "gone"},
			Evidence: &registry.Report{Claim: &presence},
		},
	); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer

	err := runTestCLI(
		t.Context(),
		[]string{"--store", path, "manage", "state", "clean", "--all"},
		&stdout,
		&stderr,
	)
	if err == nil {
		t.Fatal("expected error for unconfirmed clean in non-TTY")
	}

	sessions, err := store.List(t.Context(), registry.Filter{})
	if err != nil || len(sessions) != 1 || stdout.Len() != 0 {
		t.Fatalf(
			"unconfirmed clean changed state/output: %v, %#v, %q",
			err,
			sessions,
			stdout.String(),
		)
	}

	stdout.Reset()
	stderr.Reset()

	err = runTestCLI(
		t.Context(),
		[]string{"--store", path, "manage", "state", "clean", "--all", "--yes"},
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("confirmed clean failed: %v", err)
	}

	sessions, err = store.List(t.Context(), registry.Filter{})
	if err != nil || len(sessions) != 0 {
		t.Fatalf("confirmed clean did not remove records: %#v, %v", sessions, err)
	}
}

func TestFilesystemWatchPreservesRequestedFilter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")

	store := registry.NewJournal(path, adapters.Rules{})
	for _, harness := range []registry.Harness{registry.Harness("codex"), registry.Harness("claude")} {
		if _, err := store.Observe(
			t.Context(),
			registry.Observation{
				Harness:  harness,
				At:       time.Now(),
				Subject:  registry.ObservationIdentity{SessionID: string(harness)},
				Evidence: &registry.Report{Event: "session_start"},
			},
		); err != nil {
			t.Fatal(err)
		}
	}

	var stdout bytes.Buffer

	app := &application{storePath: path, stdout: &stdout}
	watcher := startTestWatch(t, func(ctx context.Context, ready chan struct{}) error {
		return app.runWatch(ctx, watchOptions{
			filter: registry.Filter{Harness: registry.Harness("codex")},
			format: watchFormatJSON,
			ready:  ready,
			now:    time.Now,
		})
	})
	watcher.stop(t)

	var event watchEvent
	if err := json.Unmarshal(
		bytes.TrimSpace(stdout.Bytes()),
		&event,
	); err != nil ||
		event.Harness != registry.Harness("codex") {
		t.Fatalf("filtered snapshot = %q, %v", stdout.String(), err)
	}
}

func TestListColumnsPreservePrimaryValuesAndUseCellWidths(t *testing.T) {
	row := []string{
		"kimi-code:123456789abcdef",
		"kimi-code",
		"session",
		"live",
		"interrupted",
		"location",
		"日本語",
		"now",
	}

	var output bytes.Buffer

	app := &application{stdout: &output}
	if err := app.writeHumanTable(
		listTableColumns([][]string{row}, 120),
		[][]string{row},
	); err != nil {
		t.Fatal(err)
	}

	for _, value := range row {
		if !strings.Contains(output.String(), value) {
			t.Errorf("list output loses %q: %q", value, output.String())
		}
	}

	assertHumanLinesBounded(t, output.String())
}

func TestDisabledScreenInspectionDoesNotCaptureLivePane(t *testing.T) {
	session := registry.Session{
		Harness:  registry.Harness("codex"),
		Location: registry.Location{Kind: registry.MultiplexerTmux, PaneID: "%1"},
	}

	result, err := evaluateExplanation(
		t.Context(),
		session,
		infoOptions{disableScreenInspection: true},
	)
	if err != nil || result.Screen.Evaluated ||
		result.Screen.UnavailableReason != "screen_inspection_disabled" {
		t.Fatalf("disabled screen explanation = %#v, %v", result.Screen, err)
	}
}

func TestStopResultsPreserveCompleteTargetsAndErrors(t *testing.T) {
	var stdout bytes.Buffer

	app := &application{stdout: &stdout}
	id := "kimi-code:1234567890abcdef1234567890abcdef"
	target := "/run/user/1000/tmux-long-server-identity:%123456"
	message := "permission denied while signaling the selected process; check the process owner before retrying"

	result := manage.StopResult{
		Failed: 1,
		Results: []manage.StopSessionResult{
			{
				ID:      id,
				Harness: registry.Harness("kimi-code"),
				Target:  target,
				Error:   message,
				Status:  "failed",
			},
		},
	}
	if err := app.writeManageStopAllResult(result); err != nil {
		t.Fatal(err)
	}

	compact := strings.Join(strings.Fields(stdout.String()), "")
	for _, value := range []string{id, target, message} {
		if !strings.Contains(compact, strings.Join(strings.Fields(value), "")) {
			t.Errorf("stop result lost %q: %q", value, stdout.String())
		}
	}

	if strings.Contains(stdout.String(), "…") {
		t.Fatalf("stop output truncated actionable data: %q", stdout.String())
	}
}

func TestWatchOutputPreservesLongSessionLabels(t *testing.T) {
	var stdout bytes.Buffer

	app := &application{stdout: &stdout}
	label := strings.Repeat("long-session-identifier/", 12)
	event := watchEvent{
		Time:    time.Now(),
		Action:  watchActionSnapshot,
		Harness: registry.Harness("codex"),
		Label:   label,
	}

	writer := watchEventWriter{app: app, format: watchFormatTable}
	if err := writer.write([]watchEvent{event}); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(strings.Join(strings.Fields(stdout.String()), ""), label) {
		t.Fatalf("table watch lost session label: %q", stdout.String())
	}

	assertHumanLinesBounded(t, stdout.String())

	if output := formatWatchPlainEvent(event); !strings.Contains(output, label) {
		t.Fatalf("plain watch lost session label: %q", output)
	}
}

func TestSummaryIncludesFailureStatesAndServerIdentity(t *testing.T) {
	var stdout bytes.Buffer

	app := &application{stdout: &stdout}
	if err := app.writeSummaryTableForGroup(
		[]registry.Summary{
			{
				MultiplexerKind:      registry.MultiplexerTmux,
				MultiplexerServerID:  "server-one",
				MultiplexerSessionID: "$0",
				Failed:               2,
				Interrupted:          3,
				Total:                5,
				Live:                 5,
			},
		},
		registry.SummaryGroupByMultiplexerSession,
		false,
	); err != nil {
		t.Fatal(err)
	}

	for _, value := range []string{"server-one", "$0", "Failed", "Interrupted", "2", "3"} {
		if !strings.Contains(stdout.String(), value) {
			t.Errorf("summary missing %q: %q", value, stdout.String())
		}
	}
}

func TestHelpFlagInvariantAcrossAllCommands(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"-h"},
		{"manage", "-h"},
		{"completion", "-h"},
		{"completion", "bash", "-h"},
		{"help", "-h"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != exitCodeUsage {
				t.Fatalf("%v exit code = %d, want %d", args, code, exitCodeUsage)
			}
		})
	}
}

func TestZeroArgParentCommandsExitUsage(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{},
		{"manage"},
		{"manage", "integrations"},
		{"manage", "tracker"},
		{"manage", "state"},
		{"manage", "config"},
		{"manage", "detection"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != exitCodeUsage {
				t.Fatalf("%v exit code = %d, want %d", args, code, exitCodeUsage)
			}

			helpOutput := stdout.String() + stderr.String()
			if !strings.Contains(helpOutput, "Usage:") {
				t.Fatalf("%v omitted usage/help output:\n%s", args, helpOutput)
			}
		})
	}
}

func TestDynamicBinaryPathNotLeakedInHelp(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"manage", "tracker", "enable", "--help"},
		{"manage", "setup", "--help"},
		{"manage", "upgrade", "--help"},
		{"manage", "integrations", "install", "--help"},
		{"manage", "integrations", "status", "--help"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != 0 {
				t.Fatalf("%v exit code = %d", args, code)
			}

			if strings.Contains(stdout.String(), `(default "/`) {
				t.Fatalf("%v leaked machine binary path in help:\n%s", args, stdout.String())
			}
		})
	}
}

func TestReportValidationErrorsExitUsage(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"report"},
		{"report", "codex", "--presence", "invalid"},
		{"report", "codex", "--activity", "invalid"},
		{"report", "codex", "--raw-stdin", "--raw-stdin-defaults-only"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != exitCodeUsage {
				t.Fatalf("%v exit code = %d, want %d", args, code, exitCodeUsage)
			}

			if stderr.Len() == 0 {
				t.Fatalf("%v omitted stderr diagnostic", args)
			}
		})
	}
}

func TestJSONUsageErrorUsesInvalidArgumentCode(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"list", "--json", "--presence", "invalid"},
		{"manage", "state", "clean", "--json", "--all", "--older-than", "1h"},
		{"manage", "state", "reset", "--json"},
		{"logs", "--json", "--lines", "-1"},
		{"report", "--json"},
		{"report", "codex", "--json", "--presence", "invalid"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			code := executeCLI(t.Context(), args, strings.NewReader(""), &stdout, &stderr)
			if code != exitCodeUsage {
				t.Fatalf(
					"%v exit code = %d, want %d; stderr=%s",
					args,
					code,
					exitCodeUsage,
					stderr.String(),
				)
			}

			if stdout.Len() != 0 {
				t.Fatalf("%v wrote stdout %q", args, stdout.String())
			}

			var envelope struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
				t.Fatalf("%v stderr is not JSON: %v; stderr=%q", args, err, stderr.String())
			}

			if envelope.Error.Code != "invalid_argument" {
				t.Fatalf("%v error.code = %q, want invalid_argument", args, envelope.Error.Code)
			}
		})
	}
}

func TestConfirmActionRefusesJSONMode(t *testing.T) {
	t.Parallel()

	var stderr bytes.Buffer

	app := &application{outputJSON: true, stderr: &stderr}

	confirmed, err := app.confirmAction(t.Context(), os.Stdin, "Proceed? [y/N]: ", "--yes")
	if confirmed || err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("confirmAction in JSON mode = (%t, %v), want false and --yes hint", confirmed, err)
	}
}
