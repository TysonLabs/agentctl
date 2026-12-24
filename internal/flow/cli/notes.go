package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/TysonLabs/agentctl/internal/brain"
	"github.com/TysonLabs/agentctl/internal/flow/agent"
)

// recalled holds the earlier notes that a review got from agentbrain.
type recalled struct {
	path     string // the database
	recallID string
	list     []agent.Note
	section  string
	warning  string
}

// recallNotes asks agentbrain which entries fit the brief and the changed
// files. Notes are a help, not a condition: a problem is a warning, and the
// review runs without them.
func recallNotes(ctx context.Context, dir, brief string, scope agent.Scope, maxSectionBytes int) recalled {
	home, _ := os.UserHomeDir()
	r := recalled{path: brain.DefaultPath(home, os.Getenv)}
	warn := func(err error) recalled {
		r.warning = "no earlier notes: " + err.Error()
		return r
	}
	repo, root := originRepoName(dir), gitOutput(dir, "rev-parse", "--show-toplevel")
	if repo == "" || root == "" {
		return r // the notes belong to repositories, and this one has no name
	}
	s, err := brain.Open(ctx, r.path, false)
	if errors.Is(err, brain.ErrNoStore) {
		return r // agentbrain is not in use
	}
	if err != nil {
		return warn(err)
	}
	defer s.Close()
	var paths []string
	if scope.IsSet() {
		if paths, err = agent.ChangedPaths(dir, scope); err != nil {
			return warn(err)
		}
	}
	var list []agent.Note
	var section string
	id, hits, err := s.Recall(ctx, brain.RecallRequest{
		Repo: repo, Dir: root, Paths: paths, Task: brief,
		Accept: func(hits []brain.Hit) bool {
			list = make([]agent.Note, 0, len(hits))
			for _, h := range hits {
				list = append(list, agent.Note{ID: h.ID, Title: h.Title, Check: h.Advice, Seen: h.Body, Stale: h.Recheck})
			}
			section = agent.NotesSection(list)
			return len(section) <= maxSectionBytes
		},
	})
	if err != nil {
		return warn(err)
	}
	if len(hits) > 0 {
		r.recallID, r.list, r.section = id, list, section
	} else if section != "" && len(section) > maxSectionBytes {
		r.warning = "no earlier notes: the notes do not fit within --max-prompt-bytes"
	}
	return r
}

// report adds the notes and the reviewer's verdicts to the result, and stores
// the verdicts, so no agent has to remember to.
func (r recalled) report(res *agent.Result) {
	if r.warning != "" {
		res.Warnings = append(res.Warnings, r.warning)
	}
	if len(r.list) == 0 {
		return
	}
	n := &agent.Notes{RecallID: r.recallID}
	for _, note := range r.list {
		n.Shown = append(n.Shown, note.ID)
	}
	res.Notes = n
	if res.Status != agent.StatusOK {
		return
	}
	text, err := os.ReadFile(res.Final)
	if err != nil {
		return // SetFindings has warned
	}
	var findings []agent.Finding
	if res.Findings != nil {
		findings = *res.Findings
	}
	if missing := n.ReadVerdicts(string(text), findings); len(missing) > 0 {
		res.Warnings = append(res.Warnings, "the reviewer gave no verdict on some earlier notes")
	}
	verdicts := map[int64]string{}
	for v, ids := range map[string][]int64{brain.Used: n.Used, brain.Irrelevant: n.Irrelevant, brain.Wrong: n.Wrong} {
		for _, id := range ids {
			verdicts[id] = v
		}
	}
	if r.recallID == "" || len(verdicts) == 0 {
		return
	}
	// The review is done; an interrupt now must not lose what it found.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := brain.Open(ctx, r.path, false)
	if err == nil {
		defer s.Close()
		n.Archived, err = s.Feedback(ctx, r.recallID, verdicts)
	}
	if err != nil {
		res.Warnings = append(res.Warnings, "the verdicts on the earlier notes were not saved: "+err.Error())
	}
}

func gitOutput(dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(out), "\n")
}

// originRepoName returns the last path element of dir's origin URL without
// ".git" (".../org/name.git" and "git@host:org/name" both give "name"), or "".
func originRepoName(dir string) string {
	u := strings.TrimSuffix(gitOutput(dir, "remote", "get-url", "origin"), "/")
	return strings.TrimSuffix(u[strings.LastIndexAny(u, "/:")+1:], ".git")
}
