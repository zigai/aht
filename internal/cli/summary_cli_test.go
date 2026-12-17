package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/registry"
)

func TestListSummaryFlagValidation(t *testing.T) {
	t.Parallel()

	storePath := filepath.Join(t.TempDir(), "sessions.json")
	ctx := t.Context()

	// --group-by without --summary must fail at parse boundary with exit code 2
	{
		var stdout, stderr bytes.Buffer

		code := executeCLI(
			ctx,
			[]string{"--store", storePath, "list", "--group-by", "project"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if code != exitCodeUsage {
			t.Fatalf("exit code = %d, want %d (exitCodeUsage)", code, exitCodeUsage)
		}

		if !strings.Contains(stderr.String(), "--group-by requires --summary") {
			t.Fatalf("stderr = %q, want '--group-by requires --summary'", stderr.String())
		}
	}

	{
		var stdout, stderr bytes.Buffer

		code := executeCLI(
			ctx,
			[]string{"--store", storePath, "list", "--summary", "--group-by", "unsupported-dim"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if code != exitCodeUsage {
			t.Fatalf("exit code = %d, want %d (exitCodeUsage)", code, exitCodeUsage)
		}

		if !strings.Contains(stderr.String(), "unsupported summary group-by") {
			t.Fatalf("stderr = %q, want error about unsupported group-by", stderr.String())
		}
	}

	{
		var stdout, stderr bytes.Buffer

		code := executeCLI(
			ctx,
			[]string{"--store", storePath, "list", "--summary", "--sort", "updated"},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		if code != exitCodeUsage {
			t.Fatalf("exit code = %d, want %d (exitCodeUsage)", code, exitCodeUsage)
		}
	}
}

func setupSummaryTableFixture(t *testing.T) (string, context.Context) {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	store := registry.NewJournal(storePath, summaryFixtureRules{})
	ctx := t.Context()

	running := registry.ActivityRunning
	idle := registry.ActivityIdle
	waiting := registry.ActivityWaiting

	obs := []registry.Observation{
		{
			Harness: registry.Harness("claude"),
			At:      time.Now().UTC(),
			Subject: registry.ObservationIdentity{SessionID: "sess-1"},
			Evidence: &registry.Report{
				Claim:    new(registry.PresenceLive),
				Activity: &running,
				Location: &registry.Location{Kind: registry.MultiplexerTmux, SessionName: "main"},
				Listing:  &registry.Listing{ProjectRoot: "/home/alice/service"},
			},
		},
		{
			Harness: registry.Harness("claude"),
			At:      time.Now().UTC(),
			Subject: registry.ObservationIdentity{SessionID: "sess-2"},
			Evidence: &registry.Report{
				Claim:    new(registry.PresenceLive),
				Activity: &idle,
				Location: &registry.Location{Kind: registry.MultiplexerTmux, SessionName: "worker"},
				Listing:  &registry.Listing{ProjectRoot: "/home/bob/service"},
			},
		},
		{
			Harness: registry.Harness("codex"),
			At:      time.Now().UTC(),
			Subject: registry.ObservationIdentity{SessionID: "sess-3"},
			Evidence: &registry.Report{
				Claim:    new(registry.PresenceGone),
				Location: &registry.Location{Kind: registry.MultiplexerTmux, SessionName: "main"},
				Listing:  &registry.Listing{ProjectRoot: "/home/carol/app"},
			},
		},
		{
			Harness:  registry.Harness("omp"),
			At:       time.Now().UTC(),
			Subject:  registry.ObservationIdentity{SessionID: "sess-4"},
			Evidence: &registry.Report{Claim: new(registry.PresenceLive), Activity: &waiting},
		},
	}
	if _, err := store.ObserveBatch(ctx, obs); err != nil {
		t.Fatal(err)
	}

	return storePath, ctx
}

func TestListSummaryTableRendering(t *testing.T) {
	t.Parallel()
	storePath, ctx := setupSummaryTableFixture(t)

	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "project",
			args: []string{
				"--group-by",
				"project",
			},
			want: []string{
				"/home/alice/service",
				"/home/bob/service",
				"unknown",
			},
		},
		{name: "harness", args: []string{"--group-by", "harness"}, want: []string{"claude", "codex", "omp"}},
		{
			name: "multiplexer_session",
			args: []string{
				"--group-by",
				"multiplexer-session",
			},
			want: []string{
				"main",
				"worker",
				"unknown",
			},
		},
		{name: "default_summary", want: []string{"main", "worker"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr bytes.Buffer

			err := runTestCLI(
				ctx,
				append([]string{"--store", storePath, "list", "--summary"}, test.args...),
				&stdout,
				&stderr,
			)
			if err != nil {
				t.Fatalf("runTestCLI %s summary failed: %v", test.name, err)
			}

			out := stdout.String()
			for _, want := range test.want {
				if !strings.Contains(out, want) {
					t.Errorf("%q not found in %s summary\n%s", want, test.name, out)
				}
			}
		})
	}
}

func setupSummaryJSONFixture(t *testing.T) (string, context.Context) {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), "sessions.json")
	store := registry.NewJournal(storePath, summaryFixtureRules{})
	ctx := t.Context()

	running := registry.ActivityRunning

	obs := []registry.Observation{
		{
			Harness: registry.Harness("claude"),
			At:      time.Now().UTC(),
			Subject: registry.ObservationIdentity{SessionID: "sess-1"},
			Evidence: &registry.Report{
				Claim:    new(registry.PresenceLive),
				Activity: &running,
				Location: &registry.Location{Kind: registry.MultiplexerTmux, SessionName: "work"},
				Listing:  &registry.Listing{ProjectRoot: "/home/dev/myapp"},
			},
		},
	}
	if _, err := store.ObserveBatch(ctx, obs); err != nil {
		t.Fatal(err)
	}

	return storePath, ctx
}

func TestListSummaryJSONRendering(t *testing.T) {
	t.Parallel()
	storePath, ctx := setupSummaryJSONFixture(t)

	t.Run("project", func(t *testing.T) {
		t.Parallel()

		testListSummaryProjectJSON(t, ctx, storePath)
	})
	t.Run("harness", func(t *testing.T) {
		t.Parallel()

		testListSummaryHarnessJSON(t, ctx, storePath)
	})
	t.Run("default_summary", func(t *testing.T) {
		t.Parallel()

		testListSummaryDefaultJSON(t, ctx, storePath)
	})
}

func testListSummaryProjectJSON(t *testing.T, ctx context.Context, storePath string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	err := runTestCLI(
		ctx,
		[]string{"--store", storePath, "--json", "list", "--summary", "--group-by", "project"},
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("JSON project summary error: %v", err)
	}

	var summaries []registry.Summary
	if err := json.Unmarshal(stdout.Bytes(), &summaries); err != nil {
		t.Fatalf("Unmarshal error: %v\nstdout: %s", err, stdout.String())
	}

	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}

	if summaries[0].GroupBy != registry.SummaryGroupByProject {
		t.Errorf("GroupBy = %q, want %q", summaries[0].GroupBy, registry.SummaryGroupByProject)
	}

	if summaries[0].Project != "myapp" || summaries[0].ProjectRoot != "/home/dev/myapp" {
		t.Errorf("project fields mismatch: %+v", summaries[0])
	}

	if summaries[0].Total != 1 || summaries[0].Live != 1 || summaries[0].Running != 1 {
		t.Errorf("counts mismatch: %+v", summaries[0])
	}
}

func testListSummaryHarnessJSON(t *testing.T, ctx context.Context, storePath string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	err := runTestCLI(
		ctx,
		[]string{"--store", storePath, "--json", "list", "--summary", "--group-by", "harness"},
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("JSON harness summary error: %v", err)
	}

	var summaries []registry.Summary
	if err := json.Unmarshal(stdout.Bytes(), &summaries); err != nil {
		t.Fatalf("Unmarshal error: %v\nstdout: %s", err, stdout.String())
	}

	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}

	if summaries[0].GroupBy != registry.SummaryGroupByHarness {
		t.Errorf("GroupBy = %q, want %q", summaries[0].GroupBy, registry.SummaryGroupByHarness)
	}

	if summaries[0].Harness != registry.Harness("claude") {
		t.Errorf("Harness = %q, want %q", summaries[0].Harness, registry.Harness("claude"))
	}
}

func testListSummaryDefaultJSON(t *testing.T, ctx context.Context, storePath string) {
	t.Helper()

	var stdout, stderr bytes.Buffer

	err := runTestCLI(
		ctx,
		[]string{"--store", storePath, "--json", "list", "--summary"},
		&stdout,
		&stderr,
	)
	if err != nil {
		t.Fatalf("JSON default summary error: %v", err)
	}

	var summaries []registry.Summary
	if err := json.Unmarshal(stdout.Bytes(), &summaries); err != nil {
		t.Fatalf("Unmarshal error: %v\nstdout: %s", err, stdout.String())
	}

	if len(summaries) != 1 {
		t.Fatalf("expected 1 summary, got %d", len(summaries))
	}

	if summaries[0].MultiplexerSessionName != "work" {
		t.Errorf("legacy mux session name missing: %+v", summaries[0])
	}

	if summaries[0].Total != 1 || summaries[0].Live != 1 {
		t.Errorf("counts mismatch: %+v", summaries[0])
	}
}

func TestListSummaryEmptyState(t *testing.T) {
	t.Parallel()

	storePath := filepath.Join(t.TempDir(), "sessions.json")
	ctx := t.Context()

	for _, groupBy := range []string{"project", "harness", "multiplexer-session"} {
		var stdout, stderr bytes.Buffer

		err := runTestCLI(
			ctx,
			[]string{"--store", storePath, "list", "--summary", "--group-by", groupBy},
			&stdout,
			&stderr,
		)
		if err != nil {
			t.Fatalf("empty summary error for %s: %v", groupBy, err)
		}

		if got := stdout.String(); got != "No results.\n" {
			t.Fatalf("group %s: expected 'No results.\\n', got %q", groupBy, got)
		}
	}
}

type summaryFixtureRules struct{ adapters.Rules }

func (r summaryFixtureRules) Policy(id registry.Harness) registry.Policy {
	policy := r.Rules.Policy(id)
	policy.Authority = registry.AuthorityHook

	return policy
}

func TestListSummaryAppliesConfigFilters(t *testing.T) {
	t.Parallel()

	storePath, ctx := setupSummaryTableFixture(t)
	configPath := filepath.Join(t.TempDir(), "config.toml")
	configTOML := "[filter]\nignore_harnesses = [\"omp\"]\nignore_paths = [\"/home/bob/*\"]\n"

	if err := os.WriteFile(configPath, []byte(configTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := runTestCLI(
		ctx,
		[]string{
			"--store", storePath,
			"--config", configPath,
			"--json",
			"list", "--summary", "--group-by", "project",
		},
		&stdout,
		&stderr,
	); err != nil {
		t.Fatalf("project summary with config filter failed: %v", err)
	}

	var projectSummaries []registry.Summary
	if err := json.Unmarshal(stdout.Bytes(), &projectSummaries); err != nil {
		t.Fatalf("decode project summaries: %v", err)
	}

	wantProjects := map[string]int{"/home/alice/service": 1, "/home/carol/app": 1}
	gotProjects := make(map[string]int, len(projectSummaries))

	for _, summary := range projectSummaries {
		gotProjects[summary.ProjectRoot] += summary.Total
	}

	if len(projectSummaries) != len(wantProjects) || !maps.Equal(gotProjects, wantProjects) {
		t.Fatalf("project totals = %v, want %v", gotProjects, wantProjects)
	}

	stdout.Reset()
	stderr.Reset()

	if err := runTestCLI(
		ctx,
		[]string{
			"--store", storePath,
			"--config", configPath,
			"--json",
			"list", "--summary", "--group-by", "harness", "--harness", "omp",
		},
		&stdout,
		&stderr,
	); err != nil {
		t.Fatalf("explicit harness summary failed: %v", err)
	}

	var harnessSummaries []registry.Summary
	if err := json.Unmarshal(stdout.Bytes(), &harnessSummaries); err != nil {
		t.Fatalf("decode harness summaries: %v", err)
	}

	if len(harnessSummaries) != 1 || harnessSummaries[0].Harness != registry.Harness("omp") {
		t.Fatalf("explicit --harness omp summaries = %+v, want omp", harnessSummaries)
	}
}
