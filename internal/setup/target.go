package setup

import (
	"os"
	"path/filepath"
	"strings"
)

// Target is one harness and the places it reads global files from.
type Target struct {
	Name         string
	Home         string // exists only if the harness is installed
	Instructions string
	Skills       string
	userHome     string
}

// TargetNames lists the supported harnesses.
func TargetNames() []string { return []string{"claude", "codex"} }

func knownTarget(name string) bool {
	for _, n := range TargetNames() {
		if n == name {
			return true
		}
	}
	return false
}

// Targets resolves every supported harness for a user's home folder. getenv
// supplies the harnesses' own overrides (CLAUDE_CONFIG_DIR, CODEX_HOME).
func Targets(home string, getenv func(string) string) []Target {
	dir := func(env, fallback string) string {
		if v := getenv(env); filepath.IsAbs(v) {
			return filepath.Clean(v)
		}
		return filepath.Join(home, fallback)
	}
	claude, codex := dir("CLAUDE_CONFIG_DIR", ".claude"), dir("CODEX_HOME", ".codex")
	return []Target{
		{Name: "claude", Home: claude, Instructions: filepath.Join(claude, "CLAUDE.md"), Skills: filepath.Join(claude, "skills"), userHome: home},
		// Codex reads user skills from ~/.agents/skills, a location other harnesses share.
		{Name: "codex", Home: codex, Instructions: filepath.Join(codex, "AGENTS.md"), Skills: filepath.Join(home, ".agents", "skills"), userHome: home},
	}
}

// Installed reports whether the harness's own folder exists.
func (t Target) Installed() bool {
	info, err := os.Stat(t.Home)
	return err == nil && info.IsDir()
}

// safetyRoot is the harness-owned folder below which no symlink may be
// traversed. Codex keeps shared skills beside its own home, under ~/.agents.
func (t Target) safetyRoot(path string) string {
	if path == t.Instructions {
		return t.Home
	}
	return filepath.Dir(t.Skills)
}

// display shortens a path under the user's home to ~/….
func (t Target) display(path string) string {
	if rel, err := filepath.Rel(t.userHome, path); err == nil && filepath.IsLocal(rel) {
		return "~/" + strings.TrimPrefix(filepath.ToSlash(rel), "./")
	}
	return path
}
