package registry_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/zigai/aht/v2/pkg/registry"
)

func TestFilterUsesSnakeCaseWireNames(t *testing.T) {
	t.Parallel()

	encoded, err := json.Marshal(
		registry.Filter{
			Harness:            registry.Harness("catalog"),
			Presence:           registry.PresenceLive,
			Activity:           registry.ActivityIdle,
			MultiplexerSession: "work",
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	var old map[string]string
	if err := json.Unmarshal(encoded, &old); err != nil {
		t.Fatal(err)
	}

	if old["harness"] != "catalog" || old["presence"] != "live" || old["activity"] != "idle" ||
		old["multiplexer_session"] != "work" {
		t.Fatalf("invalid filter encoding: %s", encoded)
	}
}

func TestProjectSubtreeAllowsDotPrefixedChild(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if !registry.PathWithinOrEqual(filepath.Join(root, "..notes"), root) {
		t.Fatal("legitimate child rejected")
	}

	if registry.PathWithinOrEqual(filepath.Join(root, "..", "sibling"), root) {
		t.Fatal("sibling accepted")
	}
}

func TestCanonicalPathPreservesWhitespaceDirectories(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{" ", "\t"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	t.Chdir(dir)

	if registry.PathsEqual(" ", "\t") {
		t.Fatal("distinct whitespace-only relative paths compared equal")
	}

	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}

	if got, want := registry.CanonicalPath(" "), filepath.Join(resolvedDir, " "); got != want {
		t.Fatalf("CanonicalPath(%q) = %q, want %q", " ", got, want)
	}

	if !registry.PathWithinOrEqual(" ", " ") {
		t.Fatal("PathWithinOrEqual(\" \", \" \") = false, want true")
	}
}
