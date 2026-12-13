//go:build integration

package systemtest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	releaseUserFxCommand = "/bin/true release-user-fx-stop"
	releaseFxModel       = "release-fixture-model"
)

type releaseFxFixture struct {
	home  string
	state string
}

type releaseFxHook struct {
	key     string
	event   string
	command string
}

func installReleaseFxCLI(t *testing.T, environment []string) ([]string, releaseFxFixture) {
	t.Helper()

	var home, path string

	for _, value := range environment {
		if value, ok := strings.CutPrefix(value, "HOME="); ok {
			home = value
		}

		if value, ok := strings.CutPrefix(value, "PATH="); ok {
			path = value
		}
	}

	dir := t.TempDir()

	fixture := releaseFxFixture{
		home:  filepath.Join(home, ".fx"),
		state: filepath.Join(dir, "state.json"),
	}
	if err := os.MkdirAll(fixture.home, 0o700); err != nil {
		t.Fatal(err)
	}

	writeReleaseCodexJSON(t, fixture.state, map[string]bool{})

	if err := os.WriteFile(
		filepath.Join(fixture.home, "settings.json"),
		[]byte(`{"model":"`+releaseFxModel+`"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(
		filepath.Join(fixture.home, "hooks.json"),
		[]byte(
			`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+releaseUserFxCommand+`"}]}]}}`+"\n",
		),
		0o600,
	); err != nil {
		t.Fatal(err)
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	wrapper := "#!/bin/sh\nexec '" + strings.ReplaceAll(
		executable,
		"'",
		"'\\''",
	) + "' -test.run=^TestReleaseFxCLIProcess$ -- \"$@\"\n"

	wrapperPath := filepath.Join(dir, "fx")
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(wrapperPath, 0o700); err != nil {
		t.Fatal(err)
	}

	environment = append(
		environment,
		"PATH="+dir+string(os.PathListSeparator)+path,
		"AHT_TEST_RELEASE_FX=1",
		"AHT_TEST_RELEASE_FX_STATE="+fixture.state,
		"FX_HOME="+fixture.home,
	)

	return environment, fixture
}

func (fixture releaseFxFixture) setManagedTrust(t *testing.T, trusted bool) {
	t.Helper()

	var state map[string]bool
	decodeJSONFile(t, fixture.state, &state)

	for _, hook := range releaseFxHooks(t, fixture.home) {
		if hook.command == releaseUserFxCommand {
			continue
		}

		if trusted {
			state[hook.key] = true
		} else {
			delete(state, hook.key)
		}
	}

	writeReleaseCodexJSON(t, fixture.state, state)
}

func (fixture releaseFxFixture) assertTrusted(t *testing.T) {
	t.Helper()

	var settings map[string]any
	decodeJSONFile(t, filepath.Join(fixture.home, "settings.json"), &settings)

	if settings["model"] != releaseFxModel {
		t.Fatalf("fx settings lost existing model: %+v", settings)
	}

	experimental, ok := settings["experimental"].(map[string]any)
	if !ok || experimental["hooks"] != true {
		t.Fatalf("fx experimental.hooks not enabled: %+v", settings)
	}

	var state map[string]bool
	decodeJSONFile(t, fixture.state, &state)

	managed, user := 0, 0

	for _, hook := range releaseFxHooks(t, fixture.home) {
		if hook.command == releaseUserFxCommand {
			user++
			continue
		}

		managed++

		if !state[hook.key] {
			t.Fatalf("fx hook %q (%s) is not trusted", hook.event, hook.command)
		}
	}

	if managed == 0 || user != 1 {
		t.Fatalf("fx hooks after upgrade: managed=%d user=%d", managed, user)
	}

	t.Logf("fx persisted trust for %d managed hooks; user hook and settings preserved", managed)
}

func TestReleaseFxCLIProcess(t *testing.T) {
	if os.Getenv("AHT_TEST_RELEASE_FX") != "1" {
		return
	}

	args := releaseFxCLIArgs(os.Args)
	if len(args) < 2 || args[0] != "hook" {
		t.Fatalf("unexpected fx args %q", args)
	}

	fixture := releaseFxFixture{
		home:  os.Getenv("FX_HOME"),
		state: os.Getenv("AHT_TEST_RELEASE_FX_STATE"),
	}

	encoder := json.NewEncoder(os.Stdout)

	switch args[1] {
	case "trust":
		var state map[string]bool
		decodeJSONFile(t, fixture.state, &state)

		for _, hook := range releaseFxHooks(t, fixture.home) {
			state[hook.key] = true
		}

		writeReleaseCodexJSON(t, fixture.state, state)

		if err := encoder.Encode(map[string]any{
			"kind":    "hook_trust",
			"trusted": []any{},
			"file":    fixture.state,
		}); err != nil {
			t.Fatal(err)
		}

		os.Exit(0)
	case "list":
		var state map[string]bool
		decodeJSONFile(t, fixture.state, &state)

		hooksPath, err := filepath.Abs(filepath.Join(fixture.home, "hooks.json"))
		if err != nil {
			t.Fatal(err)
		}

		hooks := releaseFxHooks(t, fixture.home)
		entries := make([]map[string]any, 0, len(hooks))

		for _, hook := range hooks {
			status := "waiting"
			if state[hook.key] {
				status = "trusted"
			}

			entries = append(entries, map[string]any{
				"event":   hook.event,
				"command": hook.command,
				"layer":   "profile",
				"file":    hooksPath,
				"status":  status,
			})
		}

		if err := encoder.Encode(map[string]any{
			"kind":          "hook_list",
			"enabled":       releaseFxHooksEnabled(t, fixture.home),
			"trust_refused": false,
			"hooks":         entries,
			"problems":      []any{},
		}); err != nil {
			t.Fatal(err)
		}

		os.Exit(0)
	default:
		t.Fatalf("unexpected fx hook subcommand %q", args)
	}
}

func releaseFxCLIArgs(argv []string) []string {
	index := slices.Index(argv, "--")
	if index < 0 || index+1 >= len(argv) {
		return nil
	}

	return argv[index+1:]
}

func releaseFxHooksEnabled(t *testing.T, home string) bool {
	t.Helper()

	path := filepath.Join(home, "settings.json")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false
	}

	var settings map[string]any
	decodeJSONFile(t, path, &settings)

	experimental, ok := settings["experimental"].(map[string]any)
	if !ok {
		return false
	}

	enabled, _ := experimental["hooks"].(bool)

	return enabled
}

func releaseFxHooks(t *testing.T, home string) []releaseFxHook {
	t.Helper()

	path := filepath.Join(home, "hooks.json")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	var config struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	decodeJSONFile(t, path, &config)

	var hooks []releaseFxHook

	for event, groups := range config.Hooks {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				hooks = append(hooks, releaseFxHook{
					key:     event + "\x00" + hook.Command,
					event:   event,
					command: hook.Command,
				})
			}
		}
	}

	return hooks
}
