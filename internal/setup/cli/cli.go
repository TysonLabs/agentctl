// Package cli implements agentsetup's commands.
package cli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/TysonLabs/agentctl/internal/setup"
)

// Version is injected from main via ldflags.
var Version = "dev"

const usage = `agentsetup — install one pack of instructions and skills into every coding harness

Usage:
  agentsetup plan   [--pack DIR]   show what apply would change; writes nothing
  agentsetup apply  [--pack DIR]   install or update the pack's files
  agentsetup status                check the installed files for local changes
  agentsetup remove                delete the files it installed
  agentsetup version

Flags:
  --pack DIR            the pack's folder (default: the one last applied)
  --target NAME         only this harness: claude or codex (repeatable; default:
                        every target of the pack that is installed here)
  --overwrite PATH      apply/remove: replace or delete this conflicting file
                        after saving a copy (repeatable)
  --format text|json    output format (default text)

A pack is a folder with pack.toml, instructions.md and skills/<name>/SKILL.md.
A conflict is a file agentsetup did not write, or one changed since. With any
conflict, apply and remove write nothing. agentsetup never touches settings,
permissions or hooks. It is for a person: keep it off agent allowlists.

Exit codes: 0 done or in sync · 1 error · 2 conflicts, nothing written ·
10 plan: changes to apply; status: files changed or missing
`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

type result struct {
	Command string         `json:"command"`
	Status  string         `json:"status"`
	Pack    string         `json:"pack,omitempty"`
	Changes []setup.Change `json:"changes"`
	Skipped []string       `json:"skipped_targets,omitempty"`
	Backup  string         `json:"backup,omitempty"`
	Error   string         `json:"error,omitempty"`
}

// Run executes one command and returns the exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 1
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	case "version", "--version":
		fmt.Fprintln(stdout, "agentsetup "+Version)
		return 0
	case "plan", "apply", "status", "remove":
	default:
		fmt.Fprintf(stderr, "agentsetup: unknown command %q\n\n%s", args[0], usage)
		return 1
	}
	cmd := args[0]
	fs := flag.NewFlagSet("agentsetup "+cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var only, overwrite list
	packDir, format := "", "text"
	if cmd == "plan" || cmd == "apply" {
		fs.StringVar(&packDir, "pack", "", "")
	}
	if cmd == "apply" || cmd == "remove" {
		fs.Var(&overwrite, "overwrite", "")
	}
	fs.Var(&only, "target", "")
	fs.StringVar(&format, "format", format, "")
	fail := func(err error) int {
		fmt.Fprintf(stderr, "agentsetup %s: %v\n", cmd, err)
		return 1
	}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		return fail(err)
	}
	if fs.NArg() > 0 {
		return fail(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	if format != "text" && format != "json" {
		return fail(fmt.Errorf("--format must be text or json, not %q", format))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	res := result{Command: cmd, Changes: []setup.Change{}}
	all := setup.Targets(home, os.Getenv)
	targets, err := pick(all, only)
	if err != nil {
		return fail(err)
	}
	stateDir := filepath.Join(home, ".local", "state", "agentsetup")
	statePath := filepath.Join(stateDir, "state.json")
	st, err := setup.LoadState(statePath)
	if err != nil {
		return fail(err)
	}
	res.Pack = st.Pack

	code := 0
	switch cmd {
	case "status":
		res.Changes = append(res.Changes, setup.Drift(st, targets)...)
		res.Status = "in_sync"
		if st.Pack == "" {
			res.Status = "nothing_installed"
		} else if len(res.Changes) > 0 {
			res.Status, code = "drift", 10
		}
	default:
		var pack *setup.Pack
		if cmd != "remove" {
			if packDir == "" {
				packDir = st.PackDir
			}
			if packDir == "" {
				return fail(errors.New("--pack DIR is required the first time"))
			}
			if pack, err = setup.LoadPack(packDir); err != nil {
				return fail(err)
			}
			if st.Pack != "" && st.Pack != pack.Name {
				return fail(fmt.Errorf("pack %q is installed; run agentsetup remove before you apply %q", st.Pack, pack.Name))
			}
			res.Pack = pack.Name
			var present []setup.Target
			for _, t := range targets {
				switch {
				case pack.HasTarget(t.Name) && t.Installed():
					present = append(present, t)
				case pack.HasTarget(t.Name):
					res.Skipped = append(res.Skipped, t.Name)
				case st.HasTarget(t.Name):
					// A target removed from the manifest still needs its old files
					// cleaned up, even if its harness folder has since disappeared.
					present = append(present, t)
				}
			}
			if targets = present; len(targets) == 0 {
				return fail(errors.New("no selected pack target is installed here"))
			}
		}
		changes := setup.Plan(pack, st, targets)
		if err := setup.Overwrite(changes, absAll(overwrite)); err != nil {
			return fail(err)
		}
		for _, c := range changes {
			if c.Op != setup.OpUnchanged {
				res.Changes = append(res.Changes, c)
			}
		}
		conflicts := setup.Count(changes, setup.OpConflict)
		switch {
		case conflicts > 0:
			res.Status, code = "conflicts", 2
		case cmd == "plan" && len(res.Changes) > 0:
			res.Status, code = "changes", 10
		case cmd == "plan":
			res.Status = "in_sync"
		default:
			if pack != nil {
				st.Pack, st.PackDir = pack.Name, pack.Dir
			}
			if pack == nil && setup.Count(changes, setup.OpDelete, setup.OpForget) == len(st.Files) {
				st.Pack, st.PackDir = "", ""
			}
			res.Status = "applied"
			if cmd == "remove" {
				res.Status = "removed"
			}
			if res.Backup, err = setup.Apply(changes, st, statePath, filepath.Join(stateDir, "backups"), all); err != nil {
				res.Status, res.Error, code = "error", err.Error(), 1
			}
		}
	}
	print(stdout, format, res)
	return code
}

func pick(all []setup.Target, only []string) ([]setup.Target, error) {
	if len(only) == 0 {
		return all, nil
	}
	var out []setup.Target
	for _, t := range all {
		for _, name := range only {
			if name == t.Name {
				out = append(out, t)
				break
			}
		}
	}
	for _, name := range only {
		ok := false
		for _, t := range all {
			ok = ok || t.Name == name
		}
		if !ok {
			return nil, fmt.Errorf("unknown target %q; known targets: %s", name, strings.Join(setup.TargetNames(), ", "))
		}
	}
	return out, nil
}

func absAll(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = p
		if abs, err := filepath.Abs(p); err == nil {
			out[i] = abs
		}
	}
	return out
}

func print(w io.Writer, format string, r result) {
	if format == "json" {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		_ = enc.Encode(r)
		return
	}
	fmt.Fprintf(w, "%s: %s", r.Command, r.Status)
	if r.Pack != "" {
		fmt.Fprintf(w, " (pack %s)", r.Pack)
	}
	fmt.Fprintln(w)
	for _, c := range r.Changes {
		fmt.Fprintf(w, "  %-9s %-6s %s", c.Op, c.Target, c.Path)
		if c.Reason != "" {
			fmt.Fprintf(w, "  (%s)", c.Reason)
		}
		fmt.Fprintln(w)
	}
	if len(r.Skipped) > 0 {
		fmt.Fprintf(w, "skipped, not installed here: %s\n", strings.Join(r.Skipped, ", "))
	}
	if r.Backup != "" {
		fmt.Fprintf(w, "copies of overwritten files: %s\n", r.Backup)
	}
	if r.Error != "" {
		fmt.Fprintf(w, "error: %s\n", r.Error)
	}
	if r.Status == "conflicts" {
		fmt.Fprintln(w, "nothing was written; merge the changes into the pack, or pass --overwrite PATH")
	}
}
