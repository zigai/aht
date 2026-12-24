package fx

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zigai/aht/v2/internal/harness"
)

func TestFxTrustMissingExecutableFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", t.TempDir())

	trust := hookTrust{
		home: home,
		path: filepath.Join(home, "hooks.json"),
		hooks: []harness.CommandHookInstallSpec{
			{Event: "Stop", Command: "/bin/aht report fx --activity idle"},
		},
	}

	if _, err := trust.Inspect(t.Context()); !errors.Is(err, harness.ErrCommandMissing) {
		t.Fatalf("Inspect error = %v, want ErrCommandMissing", err)
	}

	if err := trust.Install(t.Context()); !errors.Is(err, harness.ErrCommandMissing) {
		t.Fatalf("Install error = %v, want ErrCommandMissing", err)
	}
}

func TestFxTrustInspectStates(t *testing.T) {
	home := t.TempDir()
	hooksPath := filepath.Join(home, "hooks.json")
	spec := harness.CommandHookInstallSpec{
		Event:   "Stop",
		Command: "/bin/aht report fx --activity idle --reporter fx-hook",
	}

	tests := []struct {
		name        string
		response    hookListResponse
		wantTrusted bool
		wantErr     error
	}{
		{
			name: "trusted profile hook ignores unrelated project hooks",
			response: hookListResponse{
				Enabled:      true,
				TrustRefused: false,
				Hooks: []hookListEntry{
					{
						Event:   "Stop",
						Command: "other-cmd",
						Layer:   "project",
						File:    "/repo/.fx/hooks.json",
						Status:  "waiting",
					},
					{
						Event:   "Stop",
						Command: spec.Command,
						Layer:   "profile",
						File:    hooksPath,
						Status:  "trusted",
					},
				},
			},
			wantTrusted: true,
		},
		{
			name: "hooks disabled reports untrusted",
			response: hookListResponse{
				Enabled: false,
				Hooks: []hookListEntry{{
					Event:   "Stop",
					Command: spec.Command,
					Layer:   "profile",
					File:    hooksPath,
					Status:  "trusted",
				}},
			},
			wantTrusted: false,
		},
		{
			name: "refused trust file returns error",
			response: hookListResponse{
				Enabled:      true,
				TrustRefused: true,
			},
			wantErr: errHookTrustState,
		},
		{
			name: "waiting hook reports untrusted",
			response: hookListResponse{
				Enabled: true,
				Hooks: []hookListEntry{{
					Event:   "Stop",
					Command: spec.Command,
					Layer:   "profile",
					File:    hooksPath,
					Status:  "waiting",
				}},
			},
			wantTrusted: false,
		},
		{
			name: "missing expected hook reports untrusted on inspect",
			response: hookListResponse{
				Enabled: true,
				Hooks: []hookListEntry{{
					Event:   "Stop",
					Command: "/old/aht report fx --activity idle --reporter fx-hook",
					Layer:   "profile",
					File:    hooksPath,
					Status:  "trusted",
				}},
			},
			wantTrusted: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			binDir := t.TempDir()

			payload, err := json.Marshal(test.response)
			if err != nil {
				t.Fatal(err)
			}

			writeStubFx(t, binDir, string(payload), "")
			t.Setenv("PATH", binDir)

			trust := hookTrust{
				home:  home,
				path:  hooksPath,
				hooks: []harness.CommandHookInstallSpec{spec},
			}

			got, err := trust.Inspect(t.Context())
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("Inspect error = %v, want %v", err, test.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("Inspect returned error: %v", err)
			}

			if got != test.wantTrusted {
				t.Fatalf("Inspect = %t, want %t", got, test.wantTrusted)
			}
		})
	}
}

func TestFxTrustInstallDetectsMissingDiscoveryAndDisabledHooks(t *testing.T) {
	home := t.TempDir()
	hooksPath := filepath.Join(home, "hooks.json")
	spec := harness.CommandHookInstallSpec{
		Event:   "Stop",
		Command: "/bin/aht report fx --activity idle --reporter fx-hook",
	}
	trust := hookTrust{
		home:  home,
		path:  hooksPath,
		hooks: []harness.CommandHookInstallSpec{spec},
	}

	t.Run("missing hook in discovery", func(t *testing.T) {
		binDir := t.TempDir()
		writeStubFx(t, binDir, `{"enabled":true,"trust_refused":false,"hooks":[]}`, "")
		t.Setenv("PATH", binDir)

		if err := trust.Install(t.Context()); !errors.Is(err, errHookDiscovery) {
			t.Fatalf("Install error = %v, want errHookDiscovery", err)
		}
	})

	t.Run("untrusted hook after trust command", func(t *testing.T) {
		binDir := t.TempDir()

		resp, err := json.Marshal(hookListResponse{
			Enabled: true,
			Hooks: []hookListEntry{{
				Event:   "Stop",
				Command: spec.Command,
				Layer:   "profile",
				File:    hooksPath,
				Status:  "waiting",
			}},
		})
		if err != nil {
			t.Fatal(err)
		}

		writeStubFx(t, binDir, string(resp), "")
		t.Setenv("PATH", binDir)

		if err := trust.Install(t.Context()); !errors.Is(err, errHookTrust) {
			t.Fatalf("Install error = %v, want errHookTrust", err)
		}
	})
}

func TestFxTrustInstallRejectsMalformedSettingsWithoutOverwriting(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr error
	}{
		{
			name:    "invalid json",
			content: `{"experimental":`,
		},
		{
			name:    "non-object experimental field",
			content: `{"experimental":true}`,
			wantErr: errSettingsShape,
		},
		{
			name:    "null root",
			content: `null`,
			wantErr: errSettingsShape,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()

			settingsPath := filepath.Join(home, "settings.json")
			if err := os.WriteFile(settingsPath, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}

			trust := hookTrust{home: home, path: filepath.Join(home, "hooks.json")}

			err := trust.Install(t.Context())
			if err == nil {
				t.Fatal("expected Install to fail on malformed settings.json")
			}

			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("Install error = %v, want %v", err, test.wantErr)
			}

			after, readErr := os.ReadFile(settingsPath)
			if readErr != nil {
				t.Fatal(readErr)
			}

			if string(after) != test.content {
				t.Fatalf("settings.json mutated: got %q, want %q", string(after), test.content)
			}
		})
	}
}

func TestFxTrustStripsAIAgentAndIsolatesWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	captureFile := filepath.Join(t.TempDir(), "capture.txt")
	hooksPath := filepath.Join(home, "hooks.json")
	spec := harness.CommandHookInstallSpec{
		Event:   "Stop",
		Command: "/bin/aht report fx --activity idle --reporter fx-hook",
	}

	resp, err := json.Marshal(hookListResponse{
		Enabled: true,
		Hooks: []hookListEntry{{
			Event:   "Stop",
			Command: spec.Command,
			Layer:   "profile",
			File:    hooksPath,
			Status:  "trusted",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	writeStubFx(t, binDir, string(resp), captureFile)
	t.Setenv("PATH", binDir)
	t.Setenv("AI_AGENT", "fx")

	trust := hookTrust{
		home:  home,
		path:  hooksPath,
		hooks: []harness.CommandHookInstallSpec{spec},
	}

	if err := trust.Install(t.Context()); err != nil {
		t.Fatalf("Install error: %v", err)
	}

	captured, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}

	text := string(captured)
	if !strings.Contains(text, "AI_AGENT=\n") {
		t.Fatalf("expected AI_AGENT stripped from fx hook env:\n%s", text)
	}

	if !strings.Contains(text, "FX_HOME="+home+"\n") {
		t.Fatalf("expected FX_HOME=%s in fx hook env:\n%s", home, text)
	}

	if !strings.Contains(text, "FX_AUTO_UPGRADE=0\n") {
		t.Fatalf("expected FX_AUTO_UPGRADE=0 in fx hook env:\n%s", text)
	}

	if !strings.Contains(text, "ENTRIES=0\n") {
		t.Fatalf("expected empty workspace dir for fx hook trust:\n%s", text)
	}
}

func writeStubFx(t *testing.T, binDir string, listJSON string, captureFile string) {
	t.Helper()

	script := `#!/bin/sh
set -eu
capture=` + harness.ShellQuote(captureFile) + `
if [ -n "$capture" ] && [ "${2:-}" = "trust" ]; then
  entries=0
  for f in * .[!.]* ..?*; do
    if [ -e "$f" ]; then
      entries=$((entries + 1))
    fi
  done
  printf 'AI_AGENT=%s\nFX_HOME=%s\nFX_AUTO_UPGRADE=%s\nENTRIES=%s\n' \
    "${AI_AGENT:-}" "${FX_HOME:-}" "${FX_AUTO_UPGRADE:-}" "$entries" > "$capture"
fi
case "${2:-}" in
  trust)
    printf '{"kind":"hook_trust","trusted":[]}\n'
    ;;
  list)
    printf '%s\n' ` + harness.ShellQuote(listJSON) + `
    ;;
  *)
    exit 1
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "fx"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}
