package launch

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
)

func TestFxPlanSettingsAndArgs(t *testing.T) {
	t.Parallel()

	paths := Paths{Root: "/scratch", Home: "/scratch/home", Work: "/scratch/work"}
	model := Model{Endpoint: "http://127.0.0.1:9999", Model: "fake-model", APIKey: "secret"}

	plan, err := fxPlan(paths, model)
	if err != nil {
		t.Fatalf("fxPlan error: %v", err)
	}

	if plan.Executable != "fx" || plan.Protocol != ProtocolOpenAIChat {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	if len(plan.Files) != 1 ||
		plan.Files[0].Path != filepath.Join(paths.Root, "fx", "settings.json") {
		t.Fatalf("unexpected files: %+v", plan.Files)
	}

	updated, err := plan.Files[0].Update([]byte(`{"sound":false}`))
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(updated, &decoded); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}

	if decoded["provider"] != ProviderName || decoded["sound"] != false {
		t.Fatalf("unexpected settings: %#v", decoded)
	}

	exp, ok := decoded["experimental"].(map[string]any)
	if !ok || exp["hooks"] != true {
		t.Fatalf("expected experimental.hooks=true: %#v", decoded)
	}

	args, err := plan.Headless("hello")
	if err != nil {
		t.Fatalf("Headless error: %v", err)
	}

	if args[0] != "ask" || !slices.Contains(args, "--full-access") || args[len(args)-1] != "hello" {
		t.Fatalf("unexpected headless args: %v", args)
	}

	if slices.Contains(args, "--") {
		t.Fatalf("headless args must not end with -- before resume flags are appended: %v", args)
	}

	if plan.ShellTool.Name != "shell" {
		t.Fatalf("unexpected shell tool name: %q", plan.ShellTool.Name)
	}

	toolArgs := plan.ShellTool.Arguments("echo hi")
	if toolArgs["action"] != "run" || toolArgs["command"] != "echo hi" {
		t.Fatalf("unexpected shell tool args: %#v", toolArgs)
	}
}
