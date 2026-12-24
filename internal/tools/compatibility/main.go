// Command compatibility detects harness releases and runs CI installation tasks.
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/tools/githubapi"
)

var markdownEscaper = strings.NewReplacer("|", "\\|", "\r", " ", "\n", " ")

type issueReport struct {
	Open     []issueStatus `json:"open"`
	Resolved []issueStatus `json:"resolved"`
}

type issueStatus struct {
	Harness    string `json:"harness"`
	Version    string `json:"version"`
	Successful string `json:"successful,omitempty"`
	MaxVersion string `json:"max_version,omitempty"`
	RunURL     string `json:"run_url"`
	Reason     string `json:"reason,omitempty"`
}

type application struct {
	client   *releaseClient
	getenv   func(string) string
	stdout   io.Writer
	stderr   io.Writer
	adapters func(context.Context, string) ([]string, error)
}

func main() {
	if err := runCommandLine(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		os.Exit(1)
	}
}

func runCommandLine() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	app := application{
		client:   nil,
		getenv:   os.Getenv,
		stdout:   os.Stdout,
		stderr:   os.Stderr,
		adapters: releasedAdapters,
	}

	return app.run(ctx, os.Args[1:])
}

func (a application) run(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf(
			"%w: usage: compatibility probe|changes|detect|weekly|install|result|finish|issues|regressions",
			errCompatibility,
		)
	}

	if a.client == nil {
		a.client = a.releaseClient()
	}

	switch args[0] {
	case "probe":
		return a.detectReleases(ctx, false)
	case "changes":
		return a.changes(ctx)
	case "detect":
		return a.detectReleases(ctx, true)
	case "weekly":
		return a.weekly()
	case "install":
		return a.install(ctx)
	case "result":
		return a.recordResult()
	case "finish":
		return a.finish(ctx)
	case "issues":
		return a.issues(ctx)
	case "regressions":
		return a.regressions(ctx)
	default:
		return fmt.Errorf("%w: unknown command %q", errCompatibility, args[0])
	}
}

func (a application) workDirectory() string {
	if value := a.getenv("AHT_COMPAT_WORK"); value != "" {
		return value
	}

	return filepath.Join(os.TempDir(), "aht-compatibility")
}

func (a application) releaseClient() *releaseClient {
	if a.client != nil {
		return a.client
	}

	return newReleaseClient(
		cmp.Or(a.getenv("GITHUB_API_URL"), githubapi.DefaultBaseURL),
		cmp.Or(a.getenv("GH_TOKEN"), a.getenv("GITHUB_TOKEN")),
	)
}

func (a application) restore(ctx context.Context) (releaseState, error) {
	return a.releaseClient().
		restoreState(ctx, a.getenv("GITHUB_REPOSITORY"), a.getenv("AHT_DEFAULT_BRANCH"), a.getenv("GITHUB_RUN_ID"))
}

func (a application) detectReleases(ctx context.Context, persist bool) error {
	state := emptyState()

	if persist {
		var err error

		state, err = a.restore(ctx)
		if err != nil {
			return err
		}

		state.invalidateOtherRevisions(a.getenv("AHT_COMPAT_REVISION"))
	}

	selection := a.getenv("AHT_COMPAT_SELECTION")
	if selection == "" {
		selection = "all"
	}

	released, err := a.releasedHarnesses(ctx, a.getenv("AHT_COMPAT_REVISION"))
	if err != nil {
		return err
	}

	plan, err := detect(
		ctx,
		state,
		selection,
		a.getenv("AHT_COMPAT_FORCE") == "true",
		released,
		a.releaseClient().latest,
	)
	if err != nil {
		return err
	}

	if err := json.NewEncoder(a.stdout).Encode(plan); err != nil {
		return fmt.Errorf("write plan: %w", err)
	}

	if !persist {
		if planHasErrors(plan) {
			return fmt.Errorf("%w: release sources failed; see observations", errCompatibility)
		}

		return nil
	}

	if err := a.writeJSON("plan.json", plan); err != nil {
		return err
	}

	if err := a.output("matrix", plan.Matrix); err != nil {
		return err
	}

	return a.output("changed", len(plan.Matrix.Include) > 0)
}

func (a application) releasedHarnesses(
	ctx context.Context,
	revision string,
) (func(harnessSpec) bool, error) {
	if revision == "" {
		return everyHarness, nil
	}

	directories, err := a.adapters(ctx, revision)
	if err != nil {
		return nil, err
	}

	return func(spec harnessSpec) bool { return slices.Contains(directories, spec.Directory) }, nil
}

func releasedAdapters(ctx context.Context, revision string) ([]string, error) {
	output, err := gitOutput(
		ctx,
		"ls-tree",
		"-d",
		"--name-only",
		"--end-of-options",
		revision,
		"internal/harness/",
	)
	if err != nil {
		return nil, err
	}

	var directories []string

	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		if line != "" {
			directories = append(directories, filepath.Base(line))
		}
	}

	if len(directories) == 0 {
		return nil, fmt.Errorf(
			"%w: no harness adapters at release revision %s",
			errCompatibility,
			revision,
		)
	}

	return directories, nil
}

func planHasErrors(plan releasePlan) bool {
	for _, item := range plan.Observations {
		if item.Error != "" {
			return true
		}
	}

	return false
}

func (a application) weekly() error {
	entries := matrix{Include: []candidate{}}

	for _, spec := range defaultCatalog {
		if spec.Source == harness.DistributionWeekly {
			entries.Include = append(entries.Include, candidate{Harness: spec.ID, Version: ""})
		}
	}

	return a.output("matrix", entries)
}

func (a application) recordResult() error {
	spec, err := findHarness(a.getenv("AHT_COMPAT_HARNESS"))
	if err != nil {
		return err
	}

	version := a.getenv("AHT_COMPAT_VERSION")
	if version == "" {
		version = "current"
	} else if _, err := parseVersion(version); err != nil {
		return err
	}

	result := hostResult{
		Harness:  spec.ID,
		Version:  version,
		Outcome:  resultOutcome(a.getenv("AHT_INSTALL_OUTCOME"), a.getenv("AHT_TEST_OUTCOME")),
		Revision: a.getenv("AHT_COMPAT_REVISION"),
	}

	var mismatch error

	if result.Outcome == "success" && version != "current" {
		log, err := os.ReadFile(filepath.Join(a.workDirectory(), spec.ID+".log"))
		if err != nil {
			result.Outcome = "infrastructure"
			writeErr := a.writeJSON(spec.ID+"-result.json", result)

			return errors.Join(fmt.Errorf("read lifecycle log: %w", err), writeErr)
		}

		if !logContainsVersion(string(log), spec.ID, version) {
			result.Outcome = "infrastructure"
			mismatch = fmt.Errorf(
				"%w: lifecycle test did not observe requested %s version %s",
				errCompatibility,
				spec.ID,
				version,
			)
		}
	}

	if err := a.writeJSON(spec.ID+"-result.json", result); err != nil {
		return err
	}

	return mismatch
}

func resultOutcome(install string, test string) string {
	if install == "failure" {
		return "infrastructure"
	}

	if install == "success" && test == "failure" {
		return "failure"
	}

	if install == "success" && test == "success" {
		return "success"
	}

	return "incomplete"
}

func (a application) finish(ctx context.Context) error {
	var plan releasePlan
	if err := readJSON(filepath.Join(a.workDirectory(), "plan.json"), &plan); err != nil {
		return err
	}

	results, err := readResults(a.workDirectory(), plan)
	if err != nil {
		return err
	}
	// Restore again so rerunning an old workflow preserves more recent checks.
	state, err := a.restore(ctx)
	if err != nil {
		return err
	}

	next, incomplete, err := mergeResults(state, plan.Matrix.Include, results, a.runURL())
	if err != nil {
		return err
	}

	for _, id := range plan.Unreleased {
		delete(next.Harnesses, id)
	}

	if err := a.writeJSON("state.json", next); err != nil {
		return err
	}

	if err := a.writeJSON("issues.json", trackedIssues(next, plan.Unreleased)); err != nil {
		return err
	}

	regressions := newRegressions(state, next)
	if err := a.summary(releaseSummary(plan, next, incomplete, regressions)); err != nil {
		return err
	}
	// Known regressions stay visible as issues instead of failing every run.
	failed := planHasErrors(plan) || len(incomplete) > 0 || len(regressions) > 0

	return a.output("failed", failed)
}

func (a application) runURL() string {
	runID, repo := a.getenv("GITHUB_RUN_ID"), a.getenv("GITHUB_REPOSITORY")
	if runID == "" || repo == "" {
		return ""
	}

	return cmp.Or(
		a.getenv("GITHUB_SERVER_URL"),
		"https://github.com",
	) + "/" + repo + "/actions/runs/" + runID
}

// trackedIssues lists the issue state implied by the latest attempted release
// of each version-tracked harness. Harnesses without a conclusive current-source
// result are omitted so their issues are left unchanged.
func trackedIssues(state releaseState, unreleased []string) issueReport {
	report := issueReport{Open: []issueStatus{}, Resolved: []issueStatus{}}

	for _, spec := range defaultCatalog {
		if slices.Contains(unreleased, spec.ID) {
			report.Resolved = append(
				report.Resolved,
				issueStatus{
					Harness:    spec.ID,
					Version:    "",
					Successful: "",
					MaxVersion: "",
					RunURL:     "",
					Reason:     reasonUnreleased,
				},
			)

			continue
		}

		record := state.Harnesses[spec.ID]
		if spec.Source == harness.DistributionWeekly || record.Source != spec.sourceKey() {
			continue
		}

		status := issueStatus{
			Harness:    spec.ID,
			Version:    record.Version,
			Successful: "",
			MaxVersion: spec.MaxVersion,
			RunURL:     record.RunURL,
			Reason:     "",
		}
		if successful := state.Successful[spec.ID]; successful.Source == spec.sourceKey() {
			status.Successful = successful.Version
		}

		switch {
		case isRegression(spec, record):
			report.Open = append(report.Open, status)
		case record.Outcome == "success":
			status.Reason = "passed"
			report.Resolved = append(report.Resolved, status)
		case record.Outcome == "failure":
			status.Reason = reasonAboveMaximum
			report.Resolved = append(report.Resolved, status)
		}
	}

	return report
}

func (a application) regressions(ctx context.Context) error {
	state, err := a.restore(ctx)
	if err != nil {
		return err
	}

	selected := matrix{Include: trackedRegressions(state)}
	if err := a.output("matrix", selected); err != nil {
		return err
	}

	return a.output("found", len(selected.Include) > 0)
}

func trackedRegressions(state releaseState) []candidate {
	regressed := []candidate{}

	for _, spec := range defaultCatalog {
		if record := state.Harnesses[spec.ID]; isRegression(spec, record) {
			regressed = append(regressed, candidate{Harness: spec.ID, Version: record.Version})
		}
	}

	return regressed
}

// newRegressions returns harnesses that regressed in this run. A regression
// already recorded before the run is tracked by its issue.
func newRegressions(previous releaseState, next releaseState) []string {
	var regressions []string

	for _, spec := range defaultCatalog {
		if isRegression(spec, next.Harnesses[spec.ID]) &&
			!isRegression(spec, previous.Harnesses[spec.ID]) {
			regressions = append(regressions, spec.ID)
		}
	}

	return regressions
}

func readResults(directory string, plan releasePlan) ([]hostResult, error) {
	results := make([]hostResult, 0, len(plan.Matrix.Include))
	for _, selected := range plan.Matrix.Include {
		var result hostResult

		path := filepath.Join(directory, selected.Harness+"-result.json")
		if err := readJSON(path, &result); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}

			return nil, err
		}

		results = append(results, result)
	}

	return results, nil
}

func releaseSummary(
	plan releasePlan,
	state releaseState,
	incomplete []string,
	regressions []string,
) string {
	var report strings.Builder
	fmt.Fprintf(
		&report,
		"## Release compatibility\n\n%d harness(es) selected; new "+
			"releases and infrastructure retries. New regressions fail "+
			"this check; known regressions are tracked in issues.\n\n",
		len(plan.Matrix.Include),
	)
	report.WriteString(
		"| Harness | Latest observed | Last attempted | Last " +
			"successful | Result | Supported maximum |\n| --- | --- | --- " +
			"| --- | --- | --- |\n",
	)

	for _, spec := range defaultCatalog {
		if spec.Source == harness.DistributionWeekly {
			continue
		}

		latest := latestObservation(plan, spec.ID)

		version, outcome := "none", "not checked"
		if previous := state.Harnesses[spec.ID]; previous.Source == spec.sourceKey() {
			version, outcome = previous.Version, previous.Outcome
			if outcome == "failure" && !isRegression(spec, previous) {
				outcome = "failure (above supported maximum)"
			}
		}

		if slices.Contains(plan.Unreleased, spec.ID) {
			outcome = reasonUnreleased
		}

		successful := "none"
		if previous := state.Successful[spec.ID]; previous.Source == spec.sourceKey() {
			successful = previous.Version
		}

		fmt.Fprintf(
			&report,
			"| %s | %s | %s | %s | %s | %s |\n",
			spec.ID,
			markdownCell(latest),
			version,
			successful,
			outcome,
			cmp.Or(spec.MaxVersion, "latest"),
		)
	}

	if len(regressions) > 0 {
		report.WriteString("\nNew regressions: " + strings.Join(regressions, ", ") + ".\n")
	}

	if len(incomplete) > 0 {
		report.WriteString("\nIncomplete (will retry): " + strings.Join(incomplete, ", ") + ".\n")
	}

	return report.String()
}

func latestObservation(plan releasePlan, id string) string {
	for _, item := range plan.Observations {
		if item.Harness != id {
			continue
		}

		if item.Error != "" {
			return item.Error
		}

		return item.Version
	}

	return "not queried"
}

func markdownCell(value string) string {
	return markdownEscaper.Replace(value)
}

func (a application) writeJSON(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", name, err)
	}

	workDir := a.workDirectory()
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return fmt.Errorf("create work directory: %w", err)
	}

	targetPath := filepath.Join(workDir, name)

	tempFile, err := os.CreateTemp(workDir, name+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", name, err)
	}

	tempName := tempFile.Name()
	defer func() { _ = os.Remove(tempName) }()

	if _, err := tempFile.Write(append(data, '\n')); err != nil {
		_ = tempFile.Close()
		return fmt.Errorf("write %s: %w", name, err)
	}

	if err := tempFile.Close(); err != nil {
		return fmt.Errorf("close %s: %w", name, err)
	}

	if err := os.Chmod(tempName, 0o600); err != nil {
		return fmt.Errorf("chmod %s: %w", name, err)
	}

	if err := os.Rename(tempName, targetPath); err != nil {
		return fmt.Errorf("replace %s: %w", name, err)
	}

	return nil
}

func readJSON(path string, destination any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}

	if err := json.Unmarshal(data, destination); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}

	return nil
}

func (a application) output(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode output %s: %w", name, err)
	}

	text := name + "=" + string(data) + "\n"
	if path := a.getenv("GITHUB_OUTPUT"); path != "" {
		return appendText(path, text)
	}

	if _, err := io.WriteString(a.stdout, text); err != nil {
		return fmt.Errorf("write output: %w", err)
	}

	return nil
}

func (a application) summary(text string) error {
	if path := a.getenv("GITHUB_STEP_SUMMARY"); path != "" {
		return appendText(path, text)
	}

	if _, err := io.WriteString(a.stdout, text); err != nil {
		return fmt.Errorf("write summary: %w", err)
	}

	return nil
}

func appendText(path string, text string) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}

	_, writeErr := file.WriteString(text)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return fmt.Errorf("append %s: %w", path, err)
	}

	return nil
}
