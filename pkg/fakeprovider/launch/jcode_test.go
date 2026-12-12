package launch

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
)

func TestJcodePlanConfigAndArgs(t *testing.T) {
	t.Parallel()

	paths := Paths{Root: "/scratch", Home: "/scratch/home", Work: "/scratch/work"}
	model := Model{Endpoint: "http://127.0.0.1:9999", Model: "fake-model", APIKey: "secret"}

	plan, err := jcodePlan(paths, model)
	if err != nil {
		t.Fatalf("jcodePlan error: %v", err)
	}

	if plan.Executable != "jcode" || plan.Protocol != ProtocolOpenAIChat {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	if len(plan.Files) != 1 ||
		plan.Files[0].Path != filepath.Join(paths.Root, "jcode", "config.toml") {
		t.Fatalf("unexpected files: %+v", plan.Files)
	}

	updated, err := plan.Files[0].Update(
		[]byte("[hooks]\nturn_end = \"aht --json hook jcode --event turn_end\"\n"),
	)
	if err != nil {
		t.Fatalf("Update error: %v", err)
	}

	var decoded map[string]any
	if err := toml.Unmarshal(updated, &decoded); err != nil {
		t.Fatalf("invalid TOML: %v", err)
	}

	if _, ok := decoded["hooks"]; !ok {
		t.Fatalf("expected existing hooks preserved: %#v", decoded)
	}

	args, err := plan.Headless("hello")
	if err != nil {
		t.Fatalf("Headless error: %v", err)
	}

	if !slices.Contains(args, "--provider-profile") || !slices.Contains(args, ProviderName) ||
		args[len(args)-2] != "run" || args[len(args)-1] != "hello" {
		t.Fatalf("unexpected headless args: %v", args)
	}

	if _, err := plan.Headless(""); err == nil {
		t.Fatal("expected empty prompt to fail")
	}

	if !slices.Contains(plan.Env, "JCODE_HOME=/scratch/jcode") {
		t.Fatalf("unexpected env: %v", plan.Env)
	}

	commandArg, ok := plan.ShellTool.Arguments("echo hi")[commandField].(string)
	if plan.ShellTool.Name != "bash" || !ok || !strings.Contains(commandArg, "echo hi") {
		t.Fatalf("unexpected shell tool: %+v", plan.ShellTool)
	}
}
