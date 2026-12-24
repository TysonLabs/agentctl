package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/TysonLabs/agentctl/internal/brain"
	"github.com/TysonLabs/agentctl/internal/flow/agent"
)

// TestMain keeps every test away from the person's own agentbrain database.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentflow-cli-")
	if err != nil {
		panic(err)
	}
	os.Setenv("AGENTBRAIN_DB", filepath.Join(dir, "none", "brain.db"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// learnNote names repo "alpha" and saves a lesson for it in a new database.
func learnNote(t *testing.T, repo, title string) *brain.Store {
	t.Helper()
	if out, err := exec.Command("git", "-C", repo, "remote", "add", "origin", "git@github.com:someone/alpha.git").CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
	db := filepath.Join(t.TempDir(), "brain.db")
	t.Setenv("AGENTBRAIN_DB", db)
	s, err := brain.Open(context.Background(), db, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if _, err := s.Learn(context.Background(), brain.LearnRequest{Kind: "lesson", Title: title, Body: "b", Advice: "a",
		Repos: []string{"alpha"}, Evidence: brain.Evidence{Type: "pr", Ref: "#1"}}); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReviewRecordsTheVerdicts(t *testing.T) {
	const none = "## Findings\n\nNone.\n\n## Not fixed\n\nNone.\n"
	for _, c := range []struct {
		name, final       string
		used, wrong, said int
		notes             agent.Notes
	}{
		{"used", none + "\n## Earlier notes\n\n- 1: used\n", 1, 0, 1, agent.Notes{Shown: []int64{1}, Used: []int64{1}}},
		{"tagged finding", strings.Replace(protocolFinal, "new.go:1", "new.go:1 [learned 1]", 1), 1, 0, 1, agent.Notes{Shown: []int64{1}, Used: []int64{1}}},
		{"wrong", none + "\n## Earlier notes\n\n- 1: wrong\n", 0, 1, 1, agent.Notes{Shown: []int64{1}, Wrong: []int64{1}}},
		{"ok says nothing", none + "\n## Earlier notes\n\n- 1: ok\n", 0, 0, 0, agent.Notes{Shown: []int64{1}, OK: []int64{1}}},
		{"verdict in an answer that breaks the format", "Looks fine.\n\n## Earlier notes\n- 1: used\n", 1, 0, 1, agent.Notes{Shown: []int64{1}, Used: []int64{1}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			repo := protocolRepo(t)
			s := learnNote(t, repo, "Fresh packages need a marker comment")
			fakeAgent(t, "codex", c.final)
			code, out, errOut := run(t, "codex", "--dir", repo, "--uncommitted", "--prompt", "a fresh package with a marker", "--protocol", "review")
			var res agent.Result
			if err := json.Unmarshal([]byte(out), &res); code != 0 || err != nil || res.Notes == nil || res.Notes.RecallID == "" {
				t.Fatalf("exit %d, %v\n%s%s", code, err, out, errOut)
			}
			res.Notes.RecallID = ""
			if !reflect.DeepEqual(*res.Notes, c.notes) {
				t.Errorf("notes = %+v, want %+v", *res.Notes, c.notes)
			}
			st, err := s.Summarize(context.Background(), 1)
			if err != nil || st.Shown != 1 || st.Reported != c.said || st.Used != c.used || st.Wrong != c.wrong {
				t.Errorf("stats = %+v, %v", st, err)
			}
		})
	}
}

// The changed files count as much as the brief.
func TestReviewRecallsByChangedFile(t *testing.T) {
	repo := protocolRepo(t)
	learnNote(t, repo, "Login sessions expire at midnight")
	if err := os.MkdirAll(filepath.Join(repo, "login"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "login", "sessions.go"), []byte("package login\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sent := fakeAgent(t, "claude", protocolFinal)
	args := []string{"claude", "--dir", repo, "--uncommitted", "--protocol", "review"}
	if code, _, errOut := run(t, args...); code != 0 {
		t.Fatalf("exit %d %s", code, errOut)
	}
	if b, _ := os.ReadFile(sent); !bytes.Contains(b, []byte("- **1**: Login sessions")) {
		t.Errorf("no note for the changed file:\n%s", b)
	}
	code, out, _ := run(t, append(args, "--no-recall")...)
	if b, _ := os.ReadFile(sent); code != 0 || bytes.Contains(b, []byte("Earlier notes")) || strings.Contains(out, `"notes"`) {
		t.Errorf("--no-recall: exit %d\n%s", code, out)
	}
}

// Notes help a review. A broken database must not stop one.
func TestReviewRunsWithoutADatabase(t *testing.T) {
	repo := protocolRepo(t)
	learnNote(t, repo, "Fresh packages need a marker comment")
	bad := filepath.Join(t.TempDir(), "brain.db")
	if err := os.WriteFile(bad, []byte("this is not a database, but it is long enough to be read as one"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTBRAIN_DB", bad)
	fakeAgent(t, "codex", protocolFinal)
	args := []string{"codex", "--dir", repo, "--uncommitted", "--prompt", "a fresh package with a marker", "--protocol", "review"}
	if code, out, errOut := run(t, args...); code != 0 || !strings.Contains(out, "no earlier notes: ") {
		t.Errorf("broken: exit %d\n%s%s", code, out, errOut)
	}
	missing := filepath.Join(t.TempDir(), "brain.db")
	t.Setenv("AGENTBRAIN_DB", missing)
	if code, out, _ := run(t, args...); code != 0 || strings.Contains(out, "warnings") {
		t.Errorf("missing: exit %d\n%s", code, out)
	}
	if _, err := os.Stat(missing); err == nil {
		t.Error("a review created the database")
	}
}

func TestTheOldLessonsCommandsPointToAgentbrain(t *testing.T) {
	for _, args := range [][]string{{"lessons", "bump", "--used", "l1"}, {"codex", "--prompt", "p", "--lessons", "concurrency"}} {
		if code, _, errOut := run(t, args...); code != 1 || !strings.Contains(errOut, "agentbrain --help") {
			t.Errorf("%v: exit %d %s", args, code, errOut)
		}
	}
	if code, _, errOut := run(t, "codex", "--prompt", "p", "--no-recall"); code != 1 || !strings.Contains(errOut, "needs --protocol") {
		t.Errorf("--no-recall without --protocol: exit %d %s", code, errOut)
	}
}

func TestReviewNotesDoNotExceedPromptCap(t *testing.T) {
	repo := protocolRepo(t)
	s := learnNote(t, repo, "Fresh packages need a marker comment")
	sent := fakeAgent(t, "codex", protocolFinal)
	args := []string{"codex", "--dir", repo, "--uncommitted", "--out", t.TempDir(),
		"--prompt", "a fresh package with a marker", "--protocol", "review"}
	if code, out, errOut := run(t, append(args, "--no-recall")...); code != 0 {
		t.Fatalf("baseline exit %d\n%s%s", code, out, errOut)
	}
	baseline, err := os.ReadFile(sent)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, append(args, "--max-prompt-bytes", strconv.Itoa(len(baseline)))...)
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	got, err := os.ReadFile(sent)
	if err != nil || !bytes.Equal(got, baseline) || strings.Contains(out, `"notes"`) {
		t.Fatalf("expected the baseline review without notes: %v\n%s", err, out)
	}
	if st, err := s.Summarize(context.Background(), 1); err != nil || st.Shown != 0 {
		t.Fatalf("omitted notes counted as shown: %+v, %v", st, err)
	}
}

// Reviews run in parallel, so they write at the same moment.
func TestReviewsEndingTogetherKeepTheirVerdicts(t *testing.T) {
	repo := protocolRepo(t)
	s := learnNote(t, repo, "Fresh packages need a marker comment")
	fakeAgent(t, "codex", strings.Replace(protocolFinal, "new.go:1", "new.go:1 [learned 1]", 1))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var out, errOut bytes.Buffer
			if code := Run([]string{"codex", "--dir", repo, "--uncommitted", "--prompt", "a fresh package with a marker", "--protocol", "review"}, &out, &errOut); code != 0 || strings.Contains(out.String(), "warnings") {
				t.Errorf("exit %d\n%s%s", code, out.String(), errOut.String())
			}
		})
	}
	wg.Wait()
	if st, err := s.Summarize(context.Background(), 1); err != nil || st.Shown != 8 || st.Used != 8 {
		t.Errorf("stats = %+v, %v", st, err)
	}
}
