package fx

import (
	"path/filepath"

	"github.com/zigai/aht/v2/internal/harness"
)

func (fxHarness) Locations(projectDir string) []harness.Location {
	home := fxHome()

	return harness.NewLocationBuilder(projectDir).
		Global(
			harness.LocationKindConfig,
			filepath.Join(home, "settings.json"),
			filepath.Join(home, "hooks.json"),
		).
		Global(harness.LocationKindMCP, filepath.Join(home, "mcp.json")).
		Global(harness.LocationKindInstructions, filepath.Join(home, "AGENTS.md")).
		Global(harness.LocationKindSkills, filepath.Join(home, "skills")).
		Home(
			harness.LocationKindSkills,
			filepath.Join(".claude", "skills"),
			filepath.Join(".codex", "skills"),
			filepath.Join(".agents", "skills"),
			filepath.FromSlash(".config/opencode/skills"),
			filepath.Join(".claw", "skills"),
		).
		Project(
			harness.LocationKindConfig,
			".fx.json",
			filepath.Join(".fx", "hooks.json"),
		).
		Project(harness.LocationKindMCP, ".mcp.json").
		Project(harness.LocationKindInstructions, "AGENTS.md").
		Project(
			harness.LocationKindSkills,
			filepath.Join(".fx", "skills"),
			"skills",
			filepath.Join(".claude", "skills"),
			filepath.Join(".codex", "skills"),
			filepath.Join(".agents", "skills"),
			filepath.Join(".opencode", "skills"),
			filepath.Join(".claw", "skills"),
		).
		Locations()
}
