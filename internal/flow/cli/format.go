package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/TysonLabs/agentctl/internal/flow/agent"
	"github.com/TysonLabs/agentctl/internal/flow/coderabbit"
	"github.com/TysonLabs/agentctl/internal/flow/gate"
	"github.com/TysonLabs/agentctl/internal/flow/lessons"
	"github.com/TysonLabs/agentctl/internal/flow/namedlock"
	"github.com/TysonLabs/agentctl/internal/flow/pr"
	"github.com/TysonLabs/agentctl/internal/flow/redcheck"
	"github.com/TysonLabs/agentctl/internal/flow/render"
	"github.com/TysonLabs/agentctl/internal/flow/ship"
	"github.com/TysonLabs/agentctl/internal/flow/worktree"
)

// outputFormat is the value of --format. JSON is the default and the stable
// API; text is a short summary for people and agents reading a terminal.
// The format never changes the exit code, and commands that save their JSON
// (result.json under --out) save it in both formats.
type outputFormat string

const (
	formatJSON outputFormat = "json"
	formatText outputFormat = "text"
)

func (f *outputFormat) String() string { return string(*f) }

func (f *outputFormat) Set(v string) error {
	switch outputFormat(v) {
	case formatJSON, formatText:
		*f = outputFormat(v)
		return nil
	}
	return fmt.Errorf("must be json or text")
}

// formatFlag registers --format on fs.
func formatFlag(fs *flag.FlagSet) *outputFormat {
	f := formatJSON
	fs.Var(&f, "format", "")
	return &f
}

// emit writes jsonOut unchanged, or the text rendering for --format text.
func emit(w io.Writer, f outputFormat, jsonOut []byte, text func() string) {
	if f == formatText {
		_, _ = io.WriteString(w, text())
		return
	}
	_, _ = w.Write(jsonOut)
}

// Per-command text renderers. Each takes the result and the exit code the
// command returns, and prints the header, the key fields, then the lists.

func agentText(name string, res agent.Result, code int, outDir string) string {
	t := render.New(name, string(res.Status), code)
	t.Field("final", res.Final)
	if res.Exit != nil {
		t.Field(name+"_exit", *res.Exit)
	} else {
		t.Field(name+"_exit", "none (killed by agentflow)")
	}
	t.Field("mode", res.Mode).Field("sandbox", res.Sandbox).Field("dir", res.Dir)
	t.Field("duration_s", res.DurationS).Field("thread_id", res.ThreadID)
	if res.Usage != nil {
		t.Field("tokens", fmt.Sprintf("input %d (cached %d), output %d", res.Usage.InputTokens, res.Usage.CachedInputTokens, res.Usage.OutputTokens))
	}
	t.Field("cost_usd", res.CostUSD).Field("error", res.Error)
	t.Field("stderr", res.Stderr).Field("json", resultPath(outDir))
	return t.String()
}

func coderabbitText(res coderabbit.Result, code int) string {
	t := render.New("coderabbit", string(res.Status), code)
	t.Field("base", res.Base).Field("base_commit", res.BaseCommit).Field("review_type", res.ReviewType)
	t.Field("findings", findingsSummary(res))
	t.Field("reviewed_files", len(res.ReviewedFiles)).Field("duration_s", res.DurationS)
	t.Field("attempts", res.Attempts).Field("waited_s", res.WaitedS).Field("rate_limit_wait_time", res.RateLimitWait)
	if h := res.LockHolder; h != nil {
		t.Field("lock_holder", fmt.Sprintf("pid %d since %s in %s", h.PID, h.Since, h.Dir))
	}
	t.Field("error", res.Error).Field("stderr", res.Stderr).Field("json", resultPath(res.Out))
	for _, f := range res.Findings {
		sev := f.Severity
		if sev == "" {
			sev = "unknown"
		}
		t.Item("[%s] %s", sev, f.File)
		body, _ := render.Cap(render.Block(f.Text), pr.MaxBodyRunes)
		t.Indent("    ", body)
	}
	return t.String()
}

// findingsSummary is "3 (major 1, minor 2)": the count, then the severity
// counts in name order so the line is stable.
func findingsSummary(res coderabbit.Result) string {
	s := strconv.Itoa(len(res.Findings))
	if len(res.Severities) == 0 {
		return s
	}
	keys := make([]string, 0, len(res.Severities))
	for k := range res.Severities {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s %d", k, res.Severities[k])
	}
	return s + " (" + strings.Join(parts, ", ") + ")"
}

func verifyText(res ship.Result, code int) string {
	t := render.New("ship verify", string(res.Status), code)
	t.Field("service", res.Service).Field("expected", res.Expected).Field("running", res.Running)
	t.Field("match", res.Match).Field("started_at", res.StartedAt)
	t.Field("attempts", res.Attempts).Field("duration_s", res.DurationS).Field("checked_at", res.CheckedAt)
	t.Field("error", res.Error)
	return t.String()
}

func announceText(res ship.AnnounceResult, code int) string {
	t := render.New("ship announce", string(res.Status), code)
	t.Field("service", res.Service).Field("sha", res.SHA).Field("channel", res.Channel)
	t.Field("posted_at", res.PostedAt).Field("error", res.Error)
	if len(res.Payload) > 0 {
		t.Field("payload", "(dry run; the Slack payload follows)")
		t.Indent("    ", string(res.Payload))
	}
	return t.String()
}

func waitText(res pr.Result, code int) string {
	t := render.New("pr wait", string(res.Status), code)
	t.Field("repo", res.Repo).Field("pr", res.PR).Field("head", res.Head).Field("reviewed", res.Reviewed)
	t.Field("open_threads", len(res.OpenThreads)).Field("threads_complete", res.ThreadsComplete)
	t.Field("next", res.Next).Field("error", res.Error)
	t.Field("attempts", res.Attempts).Field("duration_s", res.DurationS).Field("checked_at", res.CheckedAt)
	for _, th := range res.OpenThreads {
		loc := th.Path
		if th.Line > 0 {
			loc += ":" + strconv.Itoa(th.Line)
		}
		t.Item("%s", strings.TrimSpace(th.ID+" "+loc+" "+th.Excerpt))
		if th.Replies != nil {
			t.Field("    replies", *th.Replies)
		}
		t.Field("    url", th.URL)
		if th.Body != nil {
			t.Indent("    ", *th.Body)
		}
	}
	return t.String()
}

func threadText(res pr.ThreadResult, code int) string {
	t := render.New("pr thread", string(res.Status), code)
	t.Field("thread", res.Thread).Field("repo", res.Repo)
	if res.PR > 0 {
		t.Field("pr", res.PR)
	}
	loc := res.Path
	if loc != "" && res.Line > 0 {
		loc += ":" + strconv.Itoa(res.Line)
	}
	t.Field("path", loc)
	if res.Status == pr.ThreadOK {
		t.Field("resolved", res.Resolved).Field("outdated", res.Outdated)
		t.Field("comments", len(res.Comments)).Field("comments_complete", res.Complete)
	}
	t.Field("error", res.Error)
	for _, c := range res.Comments {
		t.Item("%s %s", c.Author, c.CreatedAt)
		t.Field("    url", c.URL)
		t.Indent("    ", c.Body)
	}
	return t.String()
}

func replyText(res pr.ReplyResult, code int) string {
	t := render.New("pr reply", string(res.Status), code)
	t.Field("thread", res.Thread).Field("repo", res.Repo)
	if res.PR > 0 {
		t.Field("pr", res.PR)
	}
	t.Field("replied", res.Replied).Field("resolved", res.Resolved).Field("reply_url", res.ReplyURL)
	t.Field("body", res.Body).Field("next", res.Next).Field("error", res.Error)
	return t.String()
}

func mergeText(res pr.MergeResult, tds []*teardownResult, code int) string {
	t := render.New("pr merge", string(res.Status), code)
	t.Field("repo", res.Repo).Field("pr", res.PR).Field("head", res.Head).Field("base", res.Base)
	t.Field("method", res.Method).Field("merge_sha", res.MergeSHA)
	if res.AutoMerge {
		t.Field("auto_merge", true)
	}
	if s := res.Sync; s != nil {
		line := s.Branch + " " + s.Status
		if s.SHA != "" {
			line += " " + s.SHA
		}
		if s.Error != "" {
			line += ": " + s.Error
		}
		t.Field("sync", line)
	}
	if st := res.Stack; st != nil {
		t.Field("stack", fmt.Sprintf("#%d into %s, position %d of %d", st.Number, st.Base, st.Position, st.Size))
		for _, l := range st.Layers {
			line := fmt.Sprintf("#%d %s %s", l.PR, l.HeadBranch, l.Head)
			if l.MergeSHA != "" {
				line += " merged " + l.MergeSHA
			}
			t.Field("  layer", line)
		}
		if st.AsyncStatus != "" {
			t.Field("async_status", st.AsyncStatus)
		}
	}
	for _, td := range tds {
		if td == nil {
			continue
		}
		line := td.Status
		if td.Branch != "" {
			line = td.Branch + " " + line
		}
		if td.Reason != "" {
			line += ": " + td.Reason
		}
		t.Field("teardown", line)
	}
	t.Field("next", res.Next).Field("error", res.Error)
	for _, r := range res.Reasons {
		t.Item("refused: %s", r)
	}
	return t.String()
}

// worktreeEntry is the part of a worktree done/sweep entry the text shows.
type worktreeEntry struct {
	worktree.Check
	Removed *worktree.Removed
	Error   string
}

func worktreeEntryState(e worktreeEntry) string {
	switch {
	case e.Removed != nil:
		return "removed"
	case e.Error != "":
		return "error"
	case e.OK:
		return "removable"
	}
	return "refused"
}

func worktreeEntryText(t *render.Text, e worktreeEntry) {
	t.Item("[%s] %s", worktreeEntryState(e), e.Path)
	t.Field("    branch", e.Branch).Field("    owner", ownerOrUnknown(e.Owner))
	if e.PRNumber > 0 {
		t.Field("    pr", fmt.Sprintf("#%d %s into %s", e.PRNumber, e.PRState, e.PRBase))
	}
	t.Field("    pr_error", e.PRError)
	t.Field("    merged_via", e.MergedVia).Field("    keep_branch", e.KeepBranch)
	if e.Removed != nil {
		t.Field("    freed_bytes", e.Removed.FreedBytes)
		t.Field("    branch_deleted", e.Removed.BranchDeleted).Field("    remote_deleted", e.Removed.RemoteDeleted)
		t.Field("    note", e.Removed.Note)
	}
	t.Field("    error", e.Error)
	for _, r := range e.Refusals {
		t.Field("    refused", r)
	}
}

func worktreeDoneText(e worktreeEntry, into string, dryRun bool, cleanup []worktree.CleanupResult, code int) string {
	status := worktreeEntryState(e)
	if dryRun && e.OK {
		status = "removable (dry run)"
	}
	t := render.New("worktree done", status, code)
	t.Field("into", into)
	worktreeEntryText(t, e)
	worktreeCleanupText(t, cleanup)
	return t.String()
}

func worktreeCleanupText(t *render.Text, cleanup []worktree.CleanupResult) {
	for _, c := range cleanup {
		state := "ok"
		switch {
		case c.TimedOut:
			state = "timed out"
		case !c.OK:
			state = fmt.Sprintf("failed (exit %d)", c.ExitCode)
		}
		t.Item("cleanup %s: %s", state, strings.Join(c.Command, " "))
		t.Field("    error", c.Error)
	}
}

func worktreeSweepText(entries []worktreeEntry, into string, removable, removed int, stale []staleEntry, stalePruned []string, freed int64, sweepErr string, applied bool, code int) string {
	status := "listed"
	if applied {
		status = "swept"
	}
	if code != 0 {
		status = "error"
	}
	t := render.New("worktree sweep", status, code)
	t.Field("into", into).Field("removable", removable).Field("removed", removed)
	t.Field("pruned_stale_records", len(stalePruned)).Field("freed_bytes", freed).Field("error", sweepErr)
	for _, e := range entries {
		if e.Prunable {
			continue // listed under stale
		}
		worktreeEntryText(t, e)
	}
	if len(stale) > 0 {
		pruned := map[string]bool{}
		for _, p := range stalePruned {
			pruned[p] = true
		}
		t.Item("stale records (directory gone):")
		for _, s := range stale {
			state := "stale"
			switch {
			case pruned[s.Path]:
				state = "pruned"
			case s.Locked:
				state = "stale, locked (prune keeps it)"
			}
			t.Item("[%s] %s", state, s.Path)
			t.Field("    branch", s.Branch).Field("    owner", ownerOrUnknown(s.Owner))
		}
	}
	return t.String()
}

func worktreeAdoptText(a worktree.Adopted, refusals []string, code int) string {
	status := "adopted"
	switch {
	case code != 0:
		status = "refused"
	case a.Unchanged:
		status = "unchanged"
	}
	t := render.New("worktree adopt", status, code)
	t.Field("path", a.Path).Field("branch", a.Branch)
	if a.Owner.Owner != "" {
		t.Field("owner", a.Owner.Owner).Field("source", a.Owner.Source)
	}
	for _, r := range refusals {
		t.Item("refused: %s", r)
	}
	return t.String()
}

func bumpText(changes []lessons.Change) string {
	t := render.New("lessons bump", "ok", lessonsExitCodes.ok)
	t.Field("changes", len(changes))
	for _, c := range changes {
		t.Item("%s %s %d -> %d (%s)", c.ID, c.Field, c.From, c.To, c.File)
	}
	return t.String()
}

func retireText(cands []lessons.Candidate, applied bool) string {
	t := render.New("lessons retire", "ok", lessonsExitCodes.ok)
	t.Field("applied", applied).Field("candidates", len(cands))
	for _, c := range cands {
		linked := ""
		if c.Linked {
			linked = " [kept: linked from principles]"
		}
		t.Item("%s %s: %s (%s)%s", c.ID, c.Title, c.Reason, c.File, linked)
	}
	return t.String()
}

func statsText(s lessons.Stats) string {
	t := render.New("lessons stats", "ok", lessonsExitCodes.ok)
	t.Field("lessons", s.Lessons).Field("inbox", s.Inbox).Field("archived", s.Archived)
	t.Field("used_zero", s.UsedZero).Field("misled_nonzero", s.MisledAny)
	t.Field("retire_candidates", s.RetireCandidates).Field("retire_kept_linked", s.RetireLinked)
	t.Field("false_positives", s.FalsePositives)
	return t.String()
}

func resultPath(outDir string) string {
	if outDir == "" {
		return ""
	}
	return filepath.Join(outDir, "result.json")
}

func matchItems(t *render.Text, ms []lessons.Match) {
	for _, m := range ms {
		t.Item("%s %.2f %s (%s)", m.ID, m.Score, m.Title, m.File)
	}
}

func addText(res lessons.AddResult, code int) string {
	status := "ok"
	if code == lessonsExitCodes.duplicate {
		status = "duplicate"
	}
	t := render.New("lessons add", status, code)
	t.Field("id", res.ID).Field("file", res.File).Field("section", res.Section).
		Field("written", res.Written).Field("next_free_id", res.NextFreeID).Field("duplicates", len(res.Duplicates))
	matchItems(t, res.Duplicates)
	return t.String()
}

func seenText(res lessons.SeenResult) string {
	t := render.New("lessons seen", "ok", lessonsExitCodes.ok)
	t.Field("id", res.ID).Field("file", res.File)
	if res.Used != nil {
		t.Field("used", fmt.Sprintf("%d -> %d", res.Used.From, res.Used.To))
	}
	if res.Revived != "" {
		t.Field("revived_from", res.Revived)
	}
	t.Item("%s", res.Line)
	return t.String()
}

func searchText(q string, res []lessons.Match) string {
	t := render.New("lessons search", "ok", lessonsExitCodes.ok)
	t.Field("query", q).Field("results", len(res))
	matchItems(t, res)
	return t.String()
}

func triageText(rep lessons.TriageReport) string {
	t := render.New("lessons triage", "ok", lessonsExitCodes.ok)
	t.Field("next_free_id", rep.NextFreeID).Field("items", len(rep.Items))
	for _, it := range rep.Items {
		t.Item("%s -> %s: %s (duplicates: %d)", it.ID, it.Suggested, it.Title, len(it.Duplicates))
	}
	return t.String()
}

func triageApplyText(res lessons.TriageResult) string {
	t := render.New("lessons triage --apply", "ok", lessonsExitCodes.ok)
	t.Field("applied", len(res.Applied)).Field("dropped_sections", len(res.DroppedSections))
	for _, d := range res.Applied {
		t.Item("%s %s -> %s", d.ID, d.Action, d.File)
	}
	return t.String()
}

func prOpenText(res pr.OpenResult, code int) string {
	t := render.New("pr open", string(res.Status), code)
	t.Field("repo", res.Repo).Field("url", res.URL).Field("base", res.Base)
	if res.Number != 0 {
		t.Field("pr", res.Number)
	}
	t.Field("head", res.Head).Field("head_sha", res.HeadSHA).Field("review_requested", res.ReviewRequested)
	if s := res.Stack; s != nil {
		t.Field("stack", fmt.Sprintf("#%d, parent PR #%d, position %d (%s)", s.Number, s.Parent, s.Position, s.Action))
	}
	t.Field("next", res.Next).Field("error", res.Error)
	for _, reason := range res.Reasons {
		t.Item("refused: %s", reason)
	}
	return t.String()
}

func worktreeNewText(c worktree.Created, refusals []string, code int) string {
	if code != 0 {
		t := render.New("worktree new", "refused", code)
		for _, reason := range refusals {
			t.Item("refused: %s", reason)
		}
		return t.String()
	}
	t := render.New("worktree new", "created", code)
	t.Field("path", c.Path).Field("branch", c.Branch).Field("scratch", c.Scratch)
	t.Field("base", c.Base).Field("base_sha", c.BaseSHA).Field("owner", c.Owner)
	for _, dir := range c.Cloned {
		t.Item("cloned: %s", dir)
	}
	for _, skip := range c.Skipped {
		t.Item("skipped %s: %s", skip.Dir, skip.Reason)
	}
	for _, note := range c.Notes {
		t.Item("%s", note)
	}
	return t.String()
}

func scratchDoneText(e scratchEntry, dryRun bool, cleanup []worktree.CleanupResult, code int) string {
	status := "removed"
	switch {
	case !e.OK:
		status = "refused"
	case dryRun:
		status = "removable (dry run)"
	}
	t := render.New("worktree done", status, code)
	t.Field("path", e.Path).Field("scratch", true).Field("head", e.Head).
		Field("owner", ownerOrUnknown(e.Owner)).Field("dirty_files", e.DirtyFiles)
	if e.Removed != nil {
		t.Field("freed_bytes", e.Removed.FreedBytes).Field("discarded_head", e.Removed.DiscardedHead)
	}
	for _, reason := range e.Refusals {
		t.Item("refused: %s", reason)
	}
	worktreeCleanupText(t, cleanup)
	return t.String()
}

func branchText(res branchResult, code int) string {
	status := "reported"
	switch {
	case code == branchExitCodes.interrupted:
		status = "interrupted"
	case len(res.Refusals) > 0:
		status = "refused"
	case code != 0:
		status = "stopped"
	case res.Merge != nil:
		status = "merged"
	case res.UpToDate:
		status = "up to date"
	}
	t := render.New("branch sync", status, code)
	t.Field("branch", res.Branch).Field("head", res.Head).Field("base", res.Base).Field("base_sha", res.BaseSHA)
	t.Field("ahead", res.Ahead).Field("behind", res.Behind).Field("incoming_total", res.IncomingTotal)
	if m := res.Merge; m != nil {
		t.Field("merge_commit", m.Commit).Field("fast_forward", m.FastForward)
		t.Field("merge_in_progress", m.InProgress).Field("merge_aborted", m.Aborted)
	}
	t.Field("next", res.Next)
	for _, reason := range res.Refusals {
		t.Item("refused: %s", reason)
	}
	if m := res.Merge; m != nil {
		for _, conflict := range m.Conflicts {
			t.Item("conflict %s: %s", conflict.Path, conflict.Kind)
		}
		if m.GitOutput != "" { // "next" refers to it by this name
			t.Item("git_output:")
			t.Indent("    ", m.GitOutput)
		}
	}
	for _, commit := range res.Incoming {
		t.Item("incoming %s %s", commit.SHA, commit.Subject)
	}
	for _, path := range res.OverlappingFiles {
		t.Item("overlap: %s", path)
	}
	return t.String()
}

func gateRunText(res *gate.Result, code int) string {
	t := render.New("gate", string(res.Status), code)
	t.Field("project", res.Project).Field("tree", res.Tree).Field("log_dir", res.LogDir)
	t.Field("tree_changed", res.TreeChanged).Field("error", res.Error)
	for _, step := range res.Steps {
		t.Item("%s: %s", step.Name, step.Status)
		t.Field("    exit", step.Exit).Field("    log", step.Log)
	}
	for _, warning := range res.Warnings {
		t.Item("warning: %s", warning)
	}
	return t.String()
}

func gateCheckText(res *gate.CheckResult, code int) string {
	t := render.New("gate", string(res.Status), code)
	t.Field("project", res.Project).Field("tree", res.Tree).Field("receipts", res.Receipts).Field("error", res.Error)
	for _, step := range res.Steps {
		t.Item("%s: %s", step.Name, step.Status)
	}
	return t.String()
}

func redcheckText(res redcheck.Result, outDir string, code int) string {
	t := render.New("redcheck", string(res.Status), code)
	t.Field("test", res.Test).Field("scope", res.Scope).Field("before", res.Before).Field("after", res.After)
	t.Field("next", res.Next).Field("error", res.Error).Field("cleanup_error", res.CleanupError).Field("json", resultPath(outDir))
	for _, phase := range []struct {
		name string
		run  *redcheck.TestRun
	}{{"red", res.Red}, {"green", res.Green}} {
		if phase.run != nil {
			t.Item("%s", phase.name)
			t.Field("    exit", phase.run.Exit).Field("    timed_out", phase.run.TimedOut).Field("    log", phase.run.Log)
		}
	}
	// "next" sends the reader to these lists.
	for _, src := range res.TestInSource {
		t.Item("test in source %s: %s", src.Path, strings.Join(src.Reasons, "; "))
	}
	for _, path := range res.Reverted {
		t.Item("reverted: %s", path)
	}
	for _, path := range res.Spliced {
		t.Item("spliced: %s", path)
	}
	for _, note := range res.Notes {
		t.Item("%s", note)
	}
	return t.String()
}

func lockStatusText(locks []namedlock.State, code int) string {
	t := render.New("lock status", "ok", code)
	t.Field("locks", len(locks))
	for _, lock := range locks {
		state := "free"
		if lock.Held {
			state = "held"
		}
		t.Item("%s: %s", lock.Name, state)
		t.Field("    path", lock.LockPath)
		if h := lock.Holder; h != nil {
			t.Field("    holder_pid", h.PID).Field("    holder_alive", lock.HolderAlive).
				Field("    since", h.Since).Field("    dir", h.Dir).Field("    cmd", h.Cmd)
		}
	}
	return t.String()
}
