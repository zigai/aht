package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/shlex"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/registry"
)

const shimFileMode = 0o700

var (
	errRecursiveShimTarget = errors.New("target binary resolves to managed shim")
	errMissingShimTarget   = errors.New("cannot recover target from managed shim")
)

type managedShim struct {
	harnessID registry.Harness
	dir       string
	path      string
	version   int
}

func newManagedShim(harnessID registry.Harness) managedShim {
	dir := filepath.Join(registry.DefaultStateDir(), "shims")

	return managedShim{
		harnessID: harnessID,
		dir:       dir,
		path:      filepath.Join(dir, string(harnessID)),
		version:   adapters.IntegrationVersionFor(harnessID),
	}
}

func (s managedShim) install(opts Options) (Result, error) {
	executable := string(s.harnessID)
	if names := adapters.ProcessNames(s.harnessID); len(names) > 0 && names[0] != "" {
		executable = names[0]
	}

	target, err := s.resolveTarget(opts.TargetBinary, executable)
	if err != nil {
		return Result{}, err
	}

	script := shimScript(opts.Binary, s.harnessID, target, s.version)

	contentChanged, err := s.contentNeedsUpdate(script, opts.Force)
	if err != nil {
		return Result{}, err
	}

	modeChanged, err := s.modeNeedsUpdate()
	if err != nil {
		return Result{}, err
	}

	changed := contentChanged || modeChanged

	if changed && !opts.DryRun {
		if err := s.write(script, contentChanged); err != nil {
			return Result{}, err
		}
	}

	message := fmt.Sprintf(
		"%s shim installed; put %s before the real harness binary in PATH",
		s.harnessID,
		s.dir,
	)
	if !changed {
		message = "already installed"
	}

	if opts.DryRun {
		message = fmt.Sprintf("dry run: %s shim not written", s.harnessID)
	}

	return Result{
		Harness:  string(s.harnessID),
		Path:     s.path,
		Changed:  changed,
		Message:  message,
		NextStep: "",
		Snippet:  script,
		Error:    "",
	}, nil
}

func (s managedShim) contentNeedsUpdate(script string, force bool) (bool, error) {
	status, err := s.classify("")
	if err != nil {
		return false, err
	}

	if status == ArtifactForeign && !force {
		return false, fmt.Errorf("%w: %s; pass --force to replace it", errForeignFile, s.path)
	}

	return fileNeedsUpdate(s.path, script, true)
}

func (s managedShim) write(script string, contentChanged bool) error {
	if contentChanged {
		return harness.WriteFileAtomicMode(
			s.path,
			[]byte(script),
			shimFileMode,
			"creating shim directory",
			"writing shim",
		)
	}

	if err := os.Chmod(s.path, shimFileMode); err != nil {
		return fmt.Errorf("making shim executable: %w", err)
	}

	return nil
}

func (s managedShim) modeNeedsUpdate() (bool, error) {
	info, err := os.Stat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}

		return false, fmt.Errorf("checking shim mode: %w", err)
	}

	return info.Mode().Perm() != shimFileMode, nil
}

func (s managedShim) classify(binary string) (ArtifactStatus, error) {
	status, err := classifyArtifactFunc(s.path, func(content string) ArtifactStatus {
		status := classifyExpectedIdentity(
			content,
			shimIdentity(s.harnessID, s.version),
		)
		if status == ArtifactCurrent && binary != "" &&
			!strings.Contains(content, "\naht_bin="+harness.ShellQuote(binary)+"\n") {
			return ArtifactStale
		}

		return status
	})
	if err != nil || status != ArtifactCurrent {
		return status, err
	}

	modeChanged, err := s.modeNeedsUpdate()
	if err != nil {
		return "", err
	}

	if modeChanged {
		return ArtifactStale, nil
	}

	return status, nil
}

func (s managedShim) remove(dryRun bool, status ArtifactStatus) (bool, error) {
	if status == ArtifactMissing {
		return false, nil
	}

	if dryRun {
		return true, nil
	}

	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("removing managed shim %s: %w", s.path, err)
	}

	return true, nil
}

func (s managedShim) installedTarget() (string, bool, error) {
	status, err := s.classify("")
	if err != nil {
		return "", false, err
	}

	if status == ArtifactMissing || status == ArtifactForeign {
		return "", false, nil
	}

	data, err := os.ReadFile(s.path)
	if err != nil {
		return "", true, fmt.Errorf("read installed shim: %w", err)
	}

	script := string(data)
	offset := 0

	for line := range strings.Lines(script) {
		if value, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "harness_bin="); ok {
			target, err := shlex.NewLexer(strings.NewReader(script[offset+len(line)-len(value):])).
				Next()
			if err != nil {
				return "", true, fmt.Errorf("parse installed shim target: %w", err)
			}

			if target != "" {
				return target, true, nil
			}
		}

		offset += len(line)
	}

	return "", true, fmt.Errorf("%w: %s", errMissingShimTarget, s.path)
}

func (s managedShim) resolveTarget(target string, executable string) (string, error) {
	if target != "" {
		absolute, err := absolutePath(target)
		if err != nil {
			return "", err
		}

		if pathInDir(absolute, s.dir) || samePath(absolute, s.path) {
			return "", fmt.Errorf("%w: %s", errRecursiveShimTarget, absolute)
		}

		return absolute, nil
	}

	found, err := lookPathExcludingShimDir(executable, s.dir)
	if err != nil {
		return "", fmt.Errorf("finding %s binary: %w", executable, err)
	}

	if pathInDir(found, s.dir) || samePath(found, s.path) {
		return "", fmt.Errorf("%w: %s", errRecursiveShimTarget, found)
	}

	return found, nil
}

func lookPathExcludingShimDir(file string, shimDir string) (string, error) {
	if strings.ContainsAny(file, `/\`) {
		if isExecutable(file) {
			return absolutePath(file)
		}

		return "", os.ErrNotExist
	}

	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if strings.TrimSpace(dir) == "" || samePath(dir, shimDir) {
			continue
		}

		candidate := filepath.Join(dir, file)
		if isExecutable(candidate) {
			return absolutePath(candidate)
		}
	}

	return "", os.ErrNotExist
}

func absolutePath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", path, err)
	}

	return absolute, nil
}

func isExecutable(path string) bool {
	//nolint:gosec // G703: entries of the user's own PATH.
	info, err := os.Stat(filepath.Clean(path))
	if err != nil || info.IsDir() {
		return false
	}

	return info.Mode()&0o111 != 0
}

func pathInDir(path string, dir string) bool {
	path = registry.CanonicalPath(path)
	dir = registry.CanonicalPath(dir)

	relative, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}

	return relative == "." ||
		(relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func samePath(left string, right string) bool {
	return registry.PathsEqual(left, right)
}

func shimScript(binary string, harnessID registry.Harness, target string, version int) string {
	identity := shimIdentity(harnessID, version)

	//nolint:lll // multi-line generated shell must preserve exact bytes.
	return fmt.Sprintf(`#!/bin/sh
set -u

%saht_bin=%s
harness_bin=%s

"$aht_bin" report %s --presence live --evidence process --pid "$$" --event process.start --reporter-version %d --reporter %s --quiet >/dev/null 2>&1 || true
"$harness_bin" "$@"
status=$?
"$aht_bin" report %s --presence gone --evidence process --pid "$$" --event process.exit --reporter-version %d --reporter %s --quiet >/dev/null 2>&1 || true
exit "$status"
`, identity.Marker("# "), harness.ShellQuote(
		binary,
	), harness.ShellQuote(
		target,
	), harness.ShellQuote(
		string(harnessID),
	), version, identity.Source, harness.ShellQuote(
		string(harnessID),
	), version, identity.Source)
}

func shimIdentity(id registry.Harness, version int) harness.ArtifactIdentity {
	return harness.ArtifactIdentity{
		ID:      string(id) + "-shim",
		Version: version,
		Source:  string(id) + "-shim",
	}
}
