package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type env struct {
	t          *testing.T
	home, pack string
}

func newEnv(t *testing.T) env {
	t.Helper()
	e := env{t: t, home: t.TempDir(), pack: t.TempDir()}
	t.Setenv("HOME", e.home)
	t.Setenv("USERPROFILE", e.home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	for _, d := range []string{".claude", ".codex"} {
		if err := os.Mkdir(filepath.Join(e.home, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.write(e.pack, "pack.toml", "name = \"demo\"\n[targets.claude]\n[targets.codex]\nprepend = \"codex.md\"\n[skills.solo]\ntargets = [\"claude\"]\n")
	e.write(e.pack, "codex.md", "You may be the reviewer.\n")
	e.write(e.pack, "instructions.md", "Read {{skills_dir}}/ship/SKILL.md first.\n")
	e.write(e.pack, "skills/ship/SKILL.md", "---\nname: ship\ndescription: Ship it.\n---\nSee {{skills_dir}}.\n")
	e.write(e.pack, "skills/ship/run.sh", "#!/bin/sh\n# {{skills_dir}} stays\n")
	if err := os.Chmod(filepath.Join(e.pack, "skills/ship/run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.write(e.pack, "skills/solo/SKILL.md", "---\nname: solo\ndescription: Claude only.\n---\n")
	return e
}

func (e env) write(root, rel, content string) string {
	e.t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e env) read(rel string) string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.home, rel))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e env) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(e.home, rel))
	return err == nil
}

// run executes a command, checks its exit code and returns the JSON result.
func (e env) run(want int, args ...string) result {
	e.t.Helper()
	var out, errOut bytes.Buffer
	code := Run(append(args, "--format", "json"), &out, &errOut)
	if code != want {
		e.t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, want, out.String(), errOut.String())
	}
	var r result
	if out.Len() > 0 {
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			e.t.Fatal(err)
		}
	}
	return r
}

func TestApplyInstallsForEachHarness(t *testing.T) {
	e := newEnv(t)
	e.run(10, "plan", "--pack", e.pack)
	if e.exists(".claude/CLAUDE.md") || e.exists(".local") {
		t.Fatal("plan wrote something")
	}
	e.run(0, "apply", "--pack", e.pack)
	if got := e.read(".claude/CLAUDE.md"); got != "Read ~/.claude/skills/ship/SKILL.md first.\n" {
		t.Errorf("CLAUDE.md = %q", got)
	}
	if got := e.read(".codex/AGENTS.md"); got != "You may be the reviewer.\n\nRead ~/.agents/skills/ship/SKILL.md first.\n" {
		t.Errorf("AGENTS.md = %q", got)
	}
	if got := e.read(".agents/skills/ship/SKILL.md"); !strings.Contains(got, "See ~/.agents/skills.") {
		t.Errorf("SKILL.md = %q", got)
	}
	if got := e.read(".claude/skills/ship/run.sh"); !strings.Contains(got, "{{skills_dir}} stays") {
		t.Errorf("run.sh was expanded: %q", got)
	}
	if info, err := os.Stat(filepath.Join(e.home, ".claude/skills/ship/run.sh")); err != nil || info.Mode()&0o111 == 0 {
		t.Errorf("run.sh is not executable: %v", err)
	}
	if !e.exists(".claude/skills/solo/SKILL.md") || e.exists(".agents/skills/solo") {
		t.Error("the per-skill target list was not honoured")
	}
	// The pack folder is remembered, and a second run has nothing to do.
	if r := e.run(0, "plan"); r.Status != "in_sync" || len(r.Changes) != 0 {
		t.Errorf("second plan: %+v", r)
	}
	e.run(0, "status")
}

func TestUpdateAndRemovedSkill(t *testing.T) {
	e := newEnv(t)
	e.run(0, "apply", "--pack", e.pack)
	e.write(e.home, ".claude/skills/solo/mine.txt", "keep")
	e.write(e.pack, "instructions.md", "v2\n")
	if err := os.RemoveAll(filepath.Join(e.pack, "skills/solo")); err != nil {
		t.Fatal(err)
	}
	e.write(e.pack, "pack.toml", "name = \"demo\"\n[targets.claude]\n[targets.codex]\n")
	e.run(0, "apply")
	if e.read(".claude/CLAUDE.md") != "v2\n" || e.exists(".claude/skills/solo/SKILL.md") {
		t.Error("the update or the deletion is missing")
	}
	if !e.exists(".claude/skills/solo/mine.txt") {
		t.Error("deleted a file agentsetup did not write")
	}
}

func TestConflictsWriteNothing(t *testing.T) {
	e := newEnv(t)
	mine := e.write(e.home, ".claude/CLAUDE.md", "my own rules\n")
	r := e.run(2, "apply", "--pack", e.pack)
	if r.Status != "conflicts" || e.read(".claude/CLAUDE.md") != "my own rules\n" || e.exists(".agents") || e.exists(".local") {
		t.Fatalf("a conflicting apply wrote something: %+v", r)
	}
	r = e.run(0, "apply", "--pack", e.pack, "--overwrite", mine)
	saved, err := filepath.Glob(filepath.Join(r.Backup, "*-CLAUDE.md"))
	if err != nil || len(saved) != 1 {
		t.Fatalf("backup in %q: %v %v", r.Backup, saved, err)
	}
	if b, _ := os.ReadFile(saved[0]); string(b) != "my own rules\n" {
		t.Errorf("backup = %q", b)
	}
	// Local edits after the install are conflicts too, for apply and remove.
	e.write(e.home, ".claude/CLAUDE.md", "edited\n")
	e.write(e.pack, "instructions.md", "v2\n")
	e.run(10, "status")
	e.run(2, "apply")
	e.run(2, "remove")
	if e.read(".claude/CLAUDE.md") != "edited\n" || !e.exists(".agents/skills/ship/SKILL.md") {
		t.Error("a refused command changed files")
	}
	e.run(1, "apply", "--overwrite", filepath.Join(e.home, "elsewhere"))
}

func TestAdoptsIdenticalAndEmptyFiles(t *testing.T) {
	e := newEnv(t)
	e.write(e.home, ".claude/CLAUDE.md", "Read ~/.claude/skills/ship/SKILL.md first.\n")
	e.write(e.home, ".codex/AGENTS.md", "")
	e.run(0, "apply", "--pack", e.pack)
	e.run(0, "status")
	// A lost state file is recovered the same way.
	if err := os.RemoveAll(filepath.Join(e.home, ".local")); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.run(0, "apply", "--pack", e.pack).Changes {
		if c.Op != "adopt" {
			t.Errorf("%+v, want adopt", c)
		}
	}
}

func TestHarnessFolderMayBeASymlink(t *testing.T) {
	e := newEnv(t)
	dotfiles, link := t.TempDir(), filepath.Join(e.home, ".claude")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dotfiles, link); err != nil {
		t.Skip(err)
	}
	e.run(0, "apply", "--pack", e.pack)
	e.run(0, "status")
	e.run(0, "remove")
	if e.exists(".claude/CLAUDE.md") || e.exists(".claude/skills/ship") {
		t.Error("remove left files behind")
	}
}

func TestRemoveDeletesOnlyItsOwnFiles(t *testing.T) {
	e := newEnv(t)
	e.write(e.home, ".agents/skills/other/SKILL.md", "not ours")
	e.run(0, "apply", "--pack", e.pack)
	e.run(0, "remove", "--target", "codex")
	if e.exists(".codex/AGENTS.md") || e.exists(".agents/skills/ship") || !e.exists(".claude/CLAUDE.md") {
		t.Error("remove --target codex: wrong files removed")
	}
	e.run(0, "remove")
	if e.exists(".claude/CLAUDE.md") || e.exists(".claude/skills/ship") || !e.exists(".claude/skills") || !e.exists(".agents/skills/other/SKILL.md") {
		t.Error("remove: wrong files removed")
	}
	if r := e.run(0, "status"); r.Status != "nothing_installed" {
		t.Errorf("status = %+v", r)
	}
}

func TestFailedRemoveKeepsThePackRecorded(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	e := newEnv(t)
	e.run(0, "apply", "--pack", e.pack)
	locked := filepath.Join(e.home, ".claude", "skills", "solo")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	e.run(1, "remove")
	if r := e.run(0, "status"); r.Pack != "demo" || r.Status != "in_sync" {
		t.Errorf("status after a failed remove = %+v", r)
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	e.run(0, "remove")
	if r := e.run(0, "status"); r.Status != "nothing_installed" {
		t.Errorf("status = %+v", r)
	}
}

func TestSymlinksAreNeverFollowed(t *testing.T) {
	e := newEnv(t)
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(e.home, ".claude/skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.home, ".claude/skills/ship")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip(err)
	}
	e.run(2, "apply", "--pack", e.pack)
	e.run(1, "apply", "--pack", e.pack, "--overwrite", filepath.Join(link, "SKILL.md"))
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("wrote through a symlink: %v", left)
	}
	// A symlink inside the pack could pull in a private file.
	if err := os.Symlink("/etc/hosts", filepath.Join(e.pack, "skills/ship/hosts")); err != nil {
		t.Fatal(err)
	}
	e.run(1, "plan", "--pack", e.pack)
}

func TestHarnessSkillsFolderSymlinkIsNeverFollowed(t *testing.T) {
	e := newEnv(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(e.home, ".claude", "skills")); err != nil {
		t.Skip(err)
	}
	e.run(2, "apply", "--pack", e.pack, "--target", "claude")
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Errorf("wrote through the harness skills symlink: %v", left)
	}
	if e.exists(".claude/CLAUDE.md") || e.exists(".local") {
		t.Error("a conflicting apply wrote files or state")
	}
}

func TestPackDoesNotFollowDirectorySymlinks(t *testing.T) {
	e := newEnv(t)
	outside := t.TempDir()
	e.write(outside, "private.md", "private material\n")
	if err := os.Symlink(outside, filepath.Join(e.pack, "linked")); err != nil {
		t.Skip(err)
	}
	e.write(e.pack, "pack.toml", "name = \"demo\"\n[targets.claude]\nprepend = \"linked/private.md\"\n")
	e.run(1, "plan", "--pack", e.pack)
}

func TestTargetSelection(t *testing.T) {
	e := newEnv(t)
	if err := os.Remove(filepath.Join(e.home, ".codex")); err != nil {
		t.Fatal(err)
	}
	if r := e.run(0, "apply", "--pack", e.pack); len(r.Skipped) != 1 || r.Skipped[0] != "codex" || e.exists(".codex") || e.exists(".agents") {
		t.Errorf("a harness that is not installed was set up: %+v", r)
	}
	e.run(1, "plan", "--target", "codex")
	e.run(1, "plan", "--target", "emacs")
}

func TestDroppedMissingTargetRemovesItsRecordedFiles(t *testing.T) {
	e := newEnv(t)
	e.run(0, "apply", "--pack", e.pack)
	if err := os.RemoveAll(filepath.Join(e.home, ".codex")); err != nil {
		t.Fatal(err)
	}
	e.write(e.pack, "pack.toml", "name = \"demo\"\n[targets.claude]\n[skills.solo]\ntargets = [\"claude\"]\n")
	e.run(0, "apply")
	if e.exists(".agents/skills/ship/SKILL.md") || e.exists(".agents/skills/solo/SKILL.md") {
		t.Error("files for the dropped target were left installed")
	}
	if r := e.run(0, "remove", "--target", "codex"); len(r.Changes) != 0 {
		t.Errorf("dropped target remains in state: %+v", r.Changes)
	}
}

func TestAllSkippedPackIsNotRecordedAsInstalled(t *testing.T) {
	e := newEnv(t)
	if err := os.Remove(filepath.Join(e.home, ".codex")); err != nil {
		t.Fatal(err)
	}
	e.write(e.pack, "pack.toml", "name = \"demo\"\n[targets.codex]\nprepend = \"codex.md\"\n")
	e.run(1, "apply", "--pack", e.pack)
	if e.exists(".local") || e.exists(".agents") || e.exists(".claude/CLAUDE.md") {
		t.Error("an entirely skipped pack was recorded or installed")
	}
}

func TestBadPacks(t *testing.T) {
	for name, broken := range map[string][2]string{
		"unknown key":      {"pack.toml", "name = \"demo\"\nhooks = true\n[targets.claude]\n"},
		"unknown target":   {"pack.toml", "name = \"demo\"\n[targets.emacs]\n"},
		"no target":        {"pack.toml", "name = \"demo\"\n"},
		"escaping prepend": {"pack.toml", "name = \"demo\"\n[targets.claude]\nprepend = \"../x\"\n"},
		"missing skill":    {"pack.toml", "name = \"demo\"\n[targets.claude]\n[skills.nope]\ntargets = [\"claude\"]\n"},
		"name mismatch":    {"skills/ship/SKILL.md", "---\nname: other\ndescription: x\n---\n"},
		"no description":   {"skills/ship/SKILL.md", "---\nname: ship\n---\n"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.write(e.pack, broken[0], broken[1])
			e.run(1, "apply", "--pack", e.pack)
			if e.exists(".claude/CLAUDE.md") {
				t.Error("a bad pack was installed")
			}
		})
	}
	e := newEnv(t)
	e.run(0, "apply", "--pack", e.pack)
	e.write(e.pack, "pack.toml", "name = \"second\"\n[targets.claude]\n")
	e.run(1, "apply", "--pack", e.pack) // one pack at a time
}

func TestExamplePackApplies(t *testing.T) {
	e := newEnv(t)
	e.run(0, "apply", "--pack", filepath.Join("..", "..", "..", "examples", "pack"))
	if !strings.Contains(e.read(".codex/AGENTS.md"), "review brief") {
		t.Error("the Codex preamble is missing")
	}
}
