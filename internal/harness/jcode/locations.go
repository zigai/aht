package jcode

import (
	"path/filepath"

	"github.com/zigai/aht/v2/internal/harness"
)

func (jcodeHarness) Locations(projectDir string) []harness.Location {
	home := jcodeHome()

	return harness.NewLocationBuilder(projectDir).
		Global(harness.LocationKindConfig, filepath.Join(home, "config.toml")).
		Global(harness.LocationKindMCP, filepath.Join(home, "mcp.json")).
		Global(
			harness.LocationKindInstructions,
			filepath.Join(home, "AGENTS.md"),
			filepath.Join(home, "CLAUDE.md"),
		).
		Global(harness.LocationKindSkills, filepath.Join(home, "skills")).
		Home(
			harness.LocationKindSkills,
			filepath.Join(".claude", "skills"),
			filepath.Join(".agents", "skills"),
		).
		Project(harness.LocationKindMCP, ".mcp.json").
		Project(harness.LocationKindInstructions, "AGENTS.md", "CLAUDE.md").
		Project(
			harness.LocationKindSkills,
			filepath.Join(".jcode", "skills"),
			filepath.Join(".claude", "skills"),
			filepath.Join(".agents", "skills"),
		).
		Locations()
}
