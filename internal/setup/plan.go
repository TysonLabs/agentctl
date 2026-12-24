package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Op is what apply does with one file.
type Op string

const (
	OpCreate    Op = "create"
	OpUpdate    Op = "update"
	OpDelete    Op = "delete"
	OpAdopt     Op = "adopt"     // already identical: only record it
	OpForget    Op = "forget"    // already gone: only drop the record
	OpUnchanged Op = "unchanged" //
	OpConflict  Op = "conflict"  // not ours, or changed since we wrote it
)

// Change is one planned file operation.
type Change struct {
	Op     Op     `json:"op"`
	Target string `json:"target"`
	Path   string `json:"path"`
	Reason string `json:"reason,omitempty"`

	want    *want
	was     string // digest seen while planning; "" = no file
	fixable bool   // --overwrite can resolve this conflict
}

// record is what the state file remembers about an installed file.
type record struct {
	Target string `json:"target"`
	Digest string `json:"digest"`
}

// State is the list of files agentsetup installed, kept outside the harness folders.
type State struct {
	Version int               `json:"version"`
	Pack    string            `json:"pack"`
	PackDir string            `json:"pack_dir"`
	Files   map[string]record `json:"files"`
}

const stateVersion = 1

// LoadState reads the state file; a missing one is an empty state.
func LoadState(path string) (*State, error) {
	s := &State{Version: stateVersion, Files: map[string]record{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if s.Version != stateVersion {
		return nil, fmt.Errorf("%s: version %d is not supported", path, s.Version)
	}
	if s.Files == nil {
		s.Files = map[string]record{}
	}
	return s, nil
}

func (s *State) save(path string) error {
	if len(s.Files) == 0 {
		// Forget the pack only once its last file is gone: a removal that
		// failed halfway must still name it.
		s.Pack, s.PackDir = "", ""
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(data, '\n'), 0o600)
}

// HasTarget reports whether state still owns any file for name.
func (s *State) HasTarget(name string) bool {
	for _, rec := range s.Files {
		if rec.Target == name {
			return true
		}
	}
	return false
}

// look returns the digest of the file at path ("" if there is none) and an
// error for anything that is not a plain file reached without symlinks below root.
// root itself may be a symlink: dotfile managers often link ~/.claude.
func look(root, path string) (string, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("outside %s", root)
	}
	for dir := filepath.Dir(path); dir != root; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err == nil && !info.IsDir() {
			return "", fmt.Errorf("%s is a symlink or a file, not a folder", dir)
		}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("a symlink or folder is in the way")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return digest(data, info.Mode()&0o111 != 0), nil
}

// Plan compares the pack with the machine for the given targets. A nil pack
// plans the removal of everything the state records for them.
func Plan(p *Pack, st *State, targets []Target) []Change {
	var out []Change
	wanted := map[string]bool{}
	byName := map[string]Target{}
	for _, t := range targets {
		byName[t.Name] = t
		if p == nil || !p.targets[t.Name] {
			continue
		}
		for _, w := range p.wants(t) {
			wanted[w.path] = true
			out = append(out, planWant(w, st))
		}
	}
	for path, rec := range st.Files {
		t, ok := byName[rec.Target]
		if !ok || wanted[path] {
			continue
		}
		c := Change{Op: OpDelete, Target: rec.Target, Path: path}
		root := t.safetyRoot(path)
		cur, err := look(root, path)
		c.was = cur
		switch {
		case err != nil:
			c.Op, c.Reason = OpConflict, err.Error()
		case cur == "":
			c.Op = OpForget
		case cur != rec.Digest:
			c.Op, c.Reason, c.fixable = OpConflict, "changed since it was installed, and no longer wanted", true
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func planWant(w want, st *State) Change {
	c := Change{Target: w.target, Path: w.path, want: &w}
	cur, err := look(w.root, w.path)
	c.was = cur
	rec, managed := st.Files[w.path]
	switch target := digest(w.data, w.exec); {
	case err != nil:
		c.Op, c.Reason = OpConflict, err.Error()
	case cur == "":
		c.Op = OpCreate
	case cur == target && managed && rec.Digest == target:
		c.Op = OpUnchanged
	case cur == target:
		c.Op = OpAdopt
	case managed && cur == rec.Digest, !managed && cur == digest(nil, false):
		c.Op = OpUpdate
	case managed:
		c.Op, c.Reason, c.fixable = OpConflict, "changed since it was installed", true
	default:
		c.Op, c.Reason, c.fixable = OpConflict, "exists, and agentsetup did not write it", true
	}
	return c
}

// Overwrite turns the named conflicts into updates or deletions. It returns
// an error for a path that is not a conflict it can resolve.
func Overwrite(changes []Change, paths []string) error {
next:
	for _, path := range paths {
		for i := range changes {
			c := &changes[i]
			if c.Path != path || c.Op != OpConflict || !c.fixable {
				continue
			}
			c.Op = OpUpdate
			if c.want == nil {
				c.Op = OpDelete
			}
			c.Reason = "overwritten on request"
			continue next
		}
		return fmt.Errorf("--overwrite %s: not a conflict that can be overwritten", path)
	}
	return nil
}

// Count returns how many changes have one of ops.
func Count(changes []Change, ops ...Op) int {
	n := 0
	for _, c := range changes {
		for _, op := range ops {
			if c.Op == op {
				n++
			}
		}
	}
	return n
}

// ErrConflicts means apply wrote nothing.
var ErrConflicts = errors.New("conflicts: nothing was written")

// Apply carries out the plan and saves the state. Files overwritten on
// request are copied to a new folder under backupRoot first; it returns that
// folder ("" if none was needed). A run cut short is safe to repeat: files
// already written are then adopted.
func Apply(changes []Change, st *State, statePath, backupRoot string, targets []Target) (string, error) {
	if Count(changes, OpConflict) > 0 {
		return "", ErrConflicts
	}
	roots := map[string]Target{}
	for _, t := range targets {
		roots[t.Name] = t
	}
	backup := ""
	for i, c := range changes {
		t := roots[c.Target]
		root := t.safetyRoot(c.Path)
		if c.Op == OpCreate || c.Op == OpUpdate || c.Op == OpDelete {
			// Another session may have edited the file since the plan was made.
			if cur, err := look(root, c.Path); err != nil || cur != c.was {
				return backup, errors.Join(fmt.Errorf("%s changed while applying: run plan again", c.Path), st.save(statePath))
			}
		}
		if c.fixable {
			if backup == "" {
				backup = filepath.Join(backupRoot, time.Now().Format("20060102-150405.000"))
			}
			data, err := os.ReadFile(c.Path)
			if err == nil {
				err = writeFile(filepath.Join(backup, fmt.Sprintf("%03d-%s", i, filepath.Base(c.Path))), data, 0o600)
			}
			if err != nil {
				return backup, errors.Join(fmt.Errorf("backup of %s: %w", c.Path, err), st.save(statePath))
			}
		}
		var err error
		switch c.Op {
		case OpCreate, OpUpdate:
			mode := fs.FileMode(0o644)
			if c.want.exec {
				mode = 0o755
			}
			err = writeFile(c.Path, c.want.data, mode)
		case OpDelete:
			if err = os.Remove(c.Path); err == nil {
				// Drop folders this emptied; Remove refuses one that still holds files.
				cleanupRoot := t.Skills
				if c.Path == t.Instructions {
					cleanupRoot = t.Home
				}
				for dir := filepath.Dir(c.Path); len(dir) > len(cleanupRoot) && os.Remove(dir) == nil; dir = filepath.Dir(dir) {
				}
			}
		}
		if err != nil {
			return backup, errors.Join(err, st.save(statePath))
		}
		if c.want != nil {
			st.Files[c.Path] = record{Target: c.Target, Digest: digest(c.want.data, c.want.exec)}
		} else {
			delete(st.Files, c.Path)
		}
	}
	return backup, st.save(statePath)
}

// writeFile replaces path atomically, creating its folder.
func writeFile(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".agentsetup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // a no-op after the rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Drift lists recorded files that are missing or changed.
func Drift(st *State, targets []Target) []Change {
	var out []Change
	for _, c := range Plan(nil, st, targets) {
		switch c.Op {
		case OpForget:
			c.Reason = "missing"
		case OpDelete:
			continue
		default:
			if c.fixable {
				c.Reason = "changed since it was installed"
			}
		}
		c.Op = "drift"
		out = append(out, c)
	}
	return out
}
