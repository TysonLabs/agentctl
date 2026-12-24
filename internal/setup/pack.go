// Package setup installs a "pack" (global instructions and skills kept in one
// folder, usually a git repository) into the coding harnesses on this machine.
//
// A pack looks like this:
//
//	pack.toml              name, targets and per-skill target lists
//	instructions.md        global instructions, shared by every target
//	skills/<name>/SKILL.md one folder per skill, extra files allowed
//
// It copies files and records their hashes, so it can tell its own files from
// yours: it never overwrites or deletes a file it did not write, or one that
// changed since, unless that path is named with --overwrite. It does not run
// agents, and it does not touch settings, permissions or hooks.
package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	packFile         = "pack.toml"
	instructionsFile = "instructions.md"
	skillsDirVar     = "{{skills_dir}}" // in .md files: the target's skills folder
)

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Pack is a loaded, validated pack.
type Pack struct {
	Name         string
	Dir          string
	instructions []byte            // nil: the pack has none
	prepend      map[string][]byte // target → text put before the instructions
	skills       []skill
	targets      map[string]bool
}

type skill struct {
	name    string
	targets map[string]bool // nil: every target of the pack
	files   []packedFile
}

type packedFile struct {
	rel  string // slash-separated, inside the skill folder
	data []byte
	exec bool
}

type manifest struct {
	Name    string `toml:"name"`
	Targets map[string]struct {
		Prepend string `toml:"prepend"`
	} `toml:"targets"`
	Skills map[string]struct {
		Targets []string `toml:"targets"`
	} `toml:"skills"`
}

// LoadPack reads and checks the pack in dir.
func LoadPack(dir string) (*Pack, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	manifestData, err := readPackRegular(dir, packFile)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", packFile, err)
	}
	var m manifest
	md, err := toml.Decode(string(manifestData), &m)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", packFile, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		return nil, fmt.Errorf("%s: unknown key %q", packFile, u[0].String())
	}
	if !nameRe.MatchString(m.Name) {
		return nil, fmt.Errorf("%s: name %q must be lowercase letters, digits and dashes", packFile, m.Name)
	}
	if len(m.Targets) == 0 {
		return nil, fmt.Errorf("%s: no [targets.<name>] table; known targets: %s", packFile, strings.Join(TargetNames(), ", "))
	}
	p := &Pack{Name: m.Name, Dir: dir, prepend: map[string][]byte{}, targets: map[string]bool{}}
	for name, t := range m.Targets {
		if !knownTarget(name) {
			return nil, fmt.Errorf("%s: unknown target %q; known targets: %s", packFile, name, strings.Join(TargetNames(), ", "))
		}
		p.targets[name] = true
		if t.Prepend != "" {
			if !filepath.IsLocal(t.Prepend) {
				return nil, fmt.Errorf("%s: targets.%s.prepend must be a path inside the pack", packFile, name)
			}
			if p.prepend[name], err = readPackRegular(dir, t.Prepend); err != nil {
				return nil, fmt.Errorf("targets.%s.prepend: %w", name, err)
			}
		}
	}
	p.instructions, err = readPackRegular(dir, instructionsFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if p.instructions == nil && len(p.prepend) > 0 {
		return nil, fmt.Errorf("%s: prepend is set but the pack has no %s", packFile, instructionsFile)
	}
	if err := p.loadSkills(m); err != nil {
		return nil, err
	}
	if p.instructions == nil && len(p.skills) == 0 {
		return nil, fmt.Errorf("pack %s has no %s and no skills", dir, instructionsFile)
	}
	return p, nil
}

func (p *Pack) loadSkills(m manifest) error {
	root := filepath.Join(p.Dir, "skills")
	var entries []os.DirEntry
	info, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("%s is not a folder", root)
	default:
		entries, err = os.ReadDir(root)
		if err != nil {
			return err
		}
	}
	found := map[string]bool{}
	for _, e := range entries {
		if ignored(e.Name()) {
			continue
		}
		if !e.IsDir() || !nameRe.MatchString(e.Name()) {
			return fmt.Errorf("skills/%s: want a folder named with lowercase letters, digits and dashes", e.Name())
		}
		s := skill{name: e.Name()}
		if s.files, err = readSkill(filepath.Join(root, e.Name())); err != nil {
			return fmt.Errorf("skills/%s: %w", e.Name(), err)
		}
		if err := checkSkill(s); err != nil {
			return fmt.Errorf("skills/%s: %w", e.Name(), err)
		}
		if opt, ok := m.Skills[s.name]; ok {
			s.targets = map[string]bool{}
			for _, t := range opt.Targets {
				if !p.targets[t] {
					return fmt.Errorf("%s: skills.%s.targets: %q is not a target of this pack", packFile, s.name, t)
				}
				s.targets[t] = true
			}
		}
		found[s.name] = true
		p.skills = append(p.skills, s)
	}
	for name := range m.Skills {
		if !found[name] {
			return fmt.Errorf("%s: [skills.%s] has no folder skills/%s", packFile, name, name)
		}
	}
	return nil
}

func ignored(name string) bool {
	return strings.HasPrefix(name, ".") || name == "__pycache__" || strings.HasSuffix(name, ".pyc")
}

func readSkill(dir string) ([]packedFile, error) {
	var files []packedFile
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path != dir && ignored(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		data, err := readRegular(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, packedFile{rel: filepath.ToSlash(rel), data: data, exec: info.Mode()&0o111 != 0})
		return nil
	})
	return files, err
}

// checkSkill wants the front matter every harness needs: a name equal to the
// folder's and a description.
func checkSkill(s skill) error {
	for _, f := range s.files {
		if f.rel != "SKILL.md" {
			continue
		}
		text := strings.ReplaceAll(string(f.data), "\r\n", "\n")
		rest, ok := strings.CutPrefix(text, "---\n")
		head, _, closed := strings.Cut(rest, "\n---")
		if !ok || !closed {
			return errors.New("SKILL.md has no front matter")
		}
		var name, desc string
		for _, line := range strings.Split(head, "\n") {
			if v, ok := strings.CutPrefix(line, "name:"); ok {
				name = strings.Trim(strings.TrimSpace(v), `"'`)
			}
			if v, ok := strings.CutPrefix(line, "description:"); ok {
				desc = strings.TrimSpace(v)
			}
		}
		if name != s.name {
			return fmt.Errorf("SKILL.md front matter name is %q, want %q", name, s.name)
		}
		if desc == "" {
			return errors.New("SKILL.md front matter has no description")
		}
		return nil
	}
	return errors.New("no SKILL.md")
}

// readRegular reads a file and refuses symlinks and special files: a pack
// must not pull in content from outside its folder.
func readRegular(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.ReadFile(path)
}

// readPackRegular reads a path inside root without traversing a symlink in
// any of its parent folders. The pack root itself is the folder the caller
// selected, but every component below it belongs to the pack and must be real.
func readPackRegular(root, rel string) ([]byte, error) {
	if !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%s is not a path inside the pack", rel)
	}
	path := filepath.Join(root, rel)
	for dir := filepath.Dir(path); dir != root && len(dir) > len(root); dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s is a symlink or a file, not a folder", dir)
		}
	}
	return readRegular(path)
}

// want is one file the pack puts on this machine.
type want struct {
	target string
	path   string
	root   string // no component below root may be a symlink
	data   []byte
	exec   bool
}

// HasTarget reports whether the manifest enables name.
func (p *Pack) HasTarget(name string) bool { return p.targets[name] }

// wants lists the files the pack installs for t, sorted by path.
func (p *Pack) wants(t Target) []want {
	var out []want
	expand := func(name string, data []byte) []byte {
		if !strings.HasSuffix(name, ".md") {
			return data
		}
		return bytes.ReplaceAll(data, []byte(skillsDirVar), []byte(t.display(t.Skills)))
	}
	if p.instructions != nil {
		data := p.instructions
		if pre := p.prepend[t.Name]; pre != nil {
			data = append(append(bytes.TrimRight(bytes.Clone(pre), "\n"), "\n\n"...), data...)
		}
		out = append(out, want{target: t.Name, path: t.Instructions, root: t.Home, data: expand(instructionsFile, data)})
	}
	for _, s := range p.skills {
		if s.targets != nil && !s.targets[t.Name] {
			continue
		}
		for _, f := range s.files {
			path := filepath.Join(t.Skills, s.name, filepath.FromSlash(f.rel))
			out = append(out, want{target: t.Name, path: path, root: t.safetyRoot(path), data: expand(f.rel, f.data), exec: f.exec})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// digest covers the content and the executable bit.
func digest(data []byte, exec bool) string {
	sum := sha256.Sum256(data)
	s := hex.EncodeToString(sum[:])
	if exec {
		s += "+x"
	}
	return s
}
