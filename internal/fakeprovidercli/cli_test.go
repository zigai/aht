package fakeprovidercli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/pkg/fakeprovider/launch"
)

func launchableHarnessName(t *testing.T) string {
	t.Helper()

	names := launchableHarnessNames()
	if len(names) == 0 {
		t.Fatal("no catalog harness has a launch plan")
	}

	return names[0]
}

func TestStartRejectsBadInvocationBeforeCreatingRoot(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	launchable := launchableHarnessName(t)

	cases := []struct {
		name     string
		args     []string
		wantText string
	}{
		{name: "missing harness", args: nil, wantText: "missing required argument <harness>"},
		{
			name:     "extra argument",
			args:     []string{"no-such-harness", "another-missing"},
			wantText: "unexpected argument",
		},
		{name: "unknown harness", args: []string{"no-such-harness"}, wantText: "unknown harness"},
		{name: "aht missing from PATH", args: []string{launchable}, wantText: "--no-integration"},
		{
			name:     "aht path that does not exist",
			args:     []string{launchable, "--aht", filepath.Join(t.TempDir(), "aht")},
			wantText: "find aht executable",
		},
		{
			name:     "aht with no integration",
			args:     []string{launchable, "--aht", "aht", "--no-integration"},
			wantText: "cannot be combined",
		},
	}

	for _, adapter := range adapters.All() {
		if !launch.Supported(adapter.Definition().ID) {
			cases = append(cases, struct {
				name     string
				args     []string
				wantText string
			}{
				name:     "unsupported " + string(adapter.Definition().ID),
				args:     []string{string(adapter.Definition().ID)},
				wantText: "does not support fake provider launches",
			})
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			args := append([]string{"start", "--root", root}, tc.args...)

			var stdout, stderr bytes.Buffer

			code := execute(t.Context(), args, &stdout, &stderr)
			if code != exitCodeUsage {
				t.Fatalf(
					"%v exit code = %d, want %d; stderr=%q",
					args,
					code,
					exitCodeUsage,
					stderr.String(),
				)
			}

			if !strings.Contains(stderr.String(), tc.wantText) {
				t.Fatalf(
					"%v stderr = %q, want it to contain %q",
					args,
					stderr.String(),
					tc.wantText,
				)
			}

			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%v created root before validation: %v", args, err)
			}
		})
	}
}

func TestServeRejectsBadArgumentsBeforeListening(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		args []string
	}{
		{name: "positional argument", args: []string{"extra"}},
		{name: "address without port", args: []string{"--address", "127.0.0.1"}},
		{name: "port above range", args: []string{"--address", "127.0.0.1:65536"}},
		{name: "non-numeric port", args: []string{"--address", "127.0.0.1:http"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			args := append([]string{"serve"}, tc.args...)

			var stdout, stderr bytes.Buffer

			code := execute(t.Context(), args, &stdout, &stderr)
			if code != exitCodeUsage {
				t.Fatalf("%v exit code = %d, want %d", args, code, exitCodeUsage)
			}

			if stdout.Len() != 0 {
				t.Fatalf("%v printed output before validation: %q", args, stdout.String())
			}

			if stderr.Len() == 0 {
				t.Fatalf("%v omitted stderr diagnostic", args)
			}
		})
	}
}

func TestRootFlagsFollowNajaConventions(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	if code := execute(t.Context(), []string{"-h"}, &stdout, &stderr); code != exitCodeUsage {
		t.Fatalf("-h exit code = %d, want %d; stderr=%q", code, exitCodeUsage, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()

	if code := execute(t.Context(), []string{"-V", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("-V --json exit code = %d; stderr=%q", code, stderr.String())
	}

	if !strings.Contains(stdout.String(), `"version"`) {
		t.Fatalf("-V --json stdout = %q, want version field", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()

	if code := execute(
		t.Context(),
		[]string{"--json", "start"},
		&stdout,
		&stderr,
	); code != exitCodeUsage {
		t.Fatalf("--json start exit code = %d, want %d", code, exitCodeUsage)
	}

	if stdout.Len() != 0 || !strings.Contains(stderr.String(), `"invalid_argument"`) {
		t.Fatalf("--json start stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}
