package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type env struct {
	t  *testing.T
	db string
}

func newEnv(t *testing.T) env {
	t.Helper()
	for _, v := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"} {
		t.Setenv(v, "")
		os.Unsetenv(v)
	}
	return env{t, filepath.Join(t.TempDir(), "state", "brain.db")}
}

func (e env) git(dir string, args ...string) string {
	e.t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// repo makes a checkout whose origin is named name, and returns its folder and commit.
func (e env) repo(name string) (string, string) {
	e.t.Helper()
	dir := e.t.TempDir()
	e.git(dir, "init", "-q")
	e.git(dir, "remote", "add", "origin", "git@github.com:someone/"+name+".git")
	e.write(dir, "auth/login.go", "package auth\n")
	e.git(dir, "add", ".")
	e.git(dir, "commit", "-q", "-m", "init")
	return dir, e.git(dir, "rev-parse", "HEAD")
}

func (e env) write(dir, rel, text string) {
	e.t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

type reply struct {
	ID       any    `json:"id"`
	RecallID string `json:"recall_id"`
	Note     string `json:"note"`
	Entries  []struct {
		ID      int64    `json:"id"`
		Title   string   `json:"title"`
		Recheck []string `json:"recheck"`
	} `json:"entries"`
	Archived   any `json:"archived"`
	Similar    []struct{ ID int64 }
	Used       int
	Shown      int
	Wrong      int
	Recalls    int
	Reported   int
	Elsewhere  int `json:"entries_used_in_another_repo"`
	Imported   int
	Lessons    int
	Everywhere any
	Existing   int `json:"already_imported"`
	Skipped    map[string]string
	Rows       int
}

func (e env) raw(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := Run(append(args, "--db", e.db), &out, &errOut)
	return code, out.String(), errOut.String()
}

func (e env) run(want int, args ...string) reply {
	e.t.Helper()
	code, out, errOut := e.raw(args...)
	if code != want {
		e.t.Fatalf("%v: exit %d, want %d\n%s%s", args, code, want, out, errOut)
	}
	var r reply
	if out != "" {
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			e.t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	return r
}

func (e env) lesson(dir, title string, more ...string) int64 {
	e.t.Helper()
	r := e.run(0, append([]string{"learn", "--dir", dir, "--kind", "lesson", "--title", title,
		"--body", "It broke.", "--advice", "Check it.", "--evidence", "pr:7"}, more...)...)
	return int64(r.ID.(float64))
}

func (r reply) ids() string {
	var out []string
	for _, e := range r.Entries {
		out = append(out, fmt.Sprint(e.ID))
	}
	return strings.Join(out, ",")
}

func TestLessonReachesOtherReposOnceConfirmedThere(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	b, sha := e.repo("beta")
	id := e.lesson(a, "Stale search responses overwrite newer results")
	recall := func(dir string) reply {
		return e.run(0, "recall", "--dir", dir, "--task", "search box shows stale results after typing")
	}
	if r := recall(a); r.ids() != fmt.Sprint(id) || r.RecallID == "" {
		t.Fatalf("own repo: %+v", r)
	}
	if r := recall(b); len(r.Entries) != 0 || r.RecallID != "" {
		t.Fatalf("unconfirmed lesson left its repo: %+v", r)
	}
	e.run(0, "confirm", fmt.Sprint(id), "--dir", b, "--evidence", "commit:"+sha)
	c, _ := e.repo("gamma")
	r := recall(c)
	if r.ids() != fmt.Sprint(id) {
		t.Fatalf("confirmed lesson not shown everywhere: %+v", r)
	}
	e.run(0, "feedback", r.RecallID, "--used", fmt.Sprint(id))
	if st := e.run(0, "stats"); st.Recalls != 2 || st.Shown != 2 || st.Reported != 1 || st.Used != 1 || st.Elsewhere != 1 {
		t.Errorf("stats = %+v", st)
	}
}

func TestFactStaysInItsReposAndAsksForARecheck(t *testing.T) {
	e := newEnv(t)
	a, sha := e.repo("alpha")
	b, _ := e.repo("beta")
	c, _ := e.repo("gamma")
	r := e.run(0, "learn", "--dir", filepath.Join(a, "auth"), "--kind", "fact", "--title", "Alpha and beta share one login module",
		"--body", "Fix both.", "--evidence", "commit:"+sha, "--also-repo", "beta", "--file", "login.go")
	id := fmt.Sprint(r.ID)
	for _, dir := range []string{a, b} {
		if r := e.run(0, "recall", "--dir", dir, "--task", "repair the login module", "--peek"); r.ids() != id || r.RecallID != "" || r.Entries[0].Recheck != nil {
			t.Errorf("recall = %+v", r)
		}
	}
	// A file in hand is enough to match, by relative or absolute path.
	for _, p := range []string{"auth/login.go", "./auth/../auth/login.go", filepath.Join(a, "auth", "login.go")} {
		if r := e.run(0, "recall", "--dir", a, "--path", p, "--peek"); r.ids() != id {
			t.Errorf("--path %s: %+v", p, r)
		}
	}
	e.write(a, "auth/login.go", "package auth // changed\n")
	if r := e.run(0, "recall", "--dir", a, "--path", "auth/login.go"); len(r.Entries) != 1 || fmt.Sprint(r.Entries[0].Recheck) != "[auth/login.go]" {
		t.Errorf("no recheck: %+v", r)
	}
	e.run(0, "confirm", id, "--dir", a, "--evidence", "pr:9")
	if r := e.run(0, "recall", "--dir", a, "--path", "auth/login.go"); r.Entries[0].Recheck != nil {
		t.Errorf("recheck after confirm: %+v", r)
	}
	if err := os.Remove(filepath.Join(a, "auth/login.go")); err != nil {
		t.Fatal(err)
	}
	if r := e.run(0, "recall", "--dir", a, "--path", "auth/login.go"); len(r.Entries[0].Recheck) != 1 {
		t.Errorf("a deleted file needs a recheck: %+v", r)
	}
	e.run(0, "confirm", id, "--dir", c, "--evidence", "pr:1")
	d, _ := e.repo("delta")
	if r := e.run(0, "recall", "--dir", d, "--task", "repair the login module"); len(r.Entries) != 0 {
		t.Errorf("a fact is shown everywhere: %+v", r)
	}
}

func TestEntriesFadeUnlessTheyHelp(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver the same event twice")
	verdict := func(v string) reply {
		r := e.run(0, "recall", "--dir", a, "--task", "handle webhook retries")
		if len(r.Entries) != 1 {
			t.Fatalf("not shown: %+v", r)
		}
		out := e.run(0, "feedback", r.RecallID, "--"+v, fmt.Sprint(id))
		e.run(0, "feedback", r.RecallID, "--"+v, fmt.Sprint(id)) // a retry counts once
		return out
	}
	for range 9 {
		verdict("irrelevant")
	}
	verdict("used") // starts the count again
	for range 9 {
		verdict("irrelevant")
	}
	if r := verdict("irrelevant"); fmt.Sprint(r.Archived) != fmt.Sprintf("[%d]", id) {
		t.Fatalf("not archived: %+v", r)
	}
	if r := e.run(0, "recall", "--dir", a, "--task", "handle webhook retries"); len(r.Entries) != 0 {
		t.Errorf("an archived entry is shown: %+v", r)
	}
	e.run(0, "confirm", fmt.Sprint(id), "--dir", a, "--evidence", "pr:8")
	verdict("irrelevant")
	verdict("wrong")
	if r := verdict("wrong"); fmt.Sprint(r.Archived) != fmt.Sprintf("[%d]", id) {
		t.Errorf("two wrong verdicts: %+v", r)
	}
}

func TestFeedbackIsAllOrNothing(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := fmt.Sprint(e.lesson(a, "Webhook retries deliver the same event twice"))
	r := e.run(0, "recall", "--dir", a, "--task", "webhook retries")
	e.run(2, "feedback", r.RecallID, "--used", id+",99")
	e.run(2, "feedback", "nope", "--used", id)
	e.run(1, "feedback", r.RecallID, "--used", id, "--wrong", id)
	e.run(1, "feedback", r.RecallID)
	if st := e.run(0, "stats"); st.Reported != 0 {
		t.Errorf("a refused feedback was recorded: %+v", st)
	}
	e.run(0, "feedback", r.RecallID, "--used", id)
	e.run(2, "feedback", r.RecallID, "--irrelevant", id)
	// The author can still say that the note misled the reviewer.
	e.run(0, "feedback", r.RecallID, "--wrong", id)
	if st := e.run(0, "stats"); st.Reported != 1 || st.Used != 0 || st.Wrong != 1 {
		t.Errorf("stats = %+v", st)
	}
	if _, out, _ := e.raw("show", id, "--format", "text"); !strings.Contains(out, "helped 0 times") {
		t.Errorf("show = %s", out)
	}
}

func TestLearnNeedsProofAndRefusesPrivateText(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	base := func(body string, more ...string) []string {
		return append([]string{"learn", "--dir", a, "--kind", "fact", "--title", "How the service signs requests", "--body", body}, more...)
	}
	for name, args := range map[string][]string{
		"no evidence":      base("x"),
		"unknown commit":   base("x", "--evidence", "commit:deadbeef"),
		"guess":            base("x", "--evidence", "hunch:it seems so"),
		"bare correction":  base("x", "--evidence", "correction"),
		"bare command":     base("x", "--evidence", "command:make test"),
		"file outside":     nil,
		"lesson no advice": {"learn", "--dir", a, "--kind", "lesson", "--title", "A lesson", "--body", "x", "--evidence", "pr:1"},
		"github token":     base("use ghp_"+strings.Repeat("a1", 15), "--evidence", "pr:1"),
		"password":         base("password = hunter2hunter2", "--evidence", "pr:1"),
		"url password":     base("postgres://app:s3cretpw@db/prod", "--evidence", "pr:1"),
		"email":            base("ask jane.doe@acme.io", "--evidence", "pr:1"),
		"ssn":              base("id 123-45-6789", "--evidence", "pr:1"),
		"card":             base("card 4242 4242 4242 4242", "--evidence", "pr:1"),
		"note":             base("x", "--evidence", "correction", "--note", "mail bob@acme.io"),
	} {
		if args == nil {
			e.run(1, base("x", "--evidence", "pr:1", "--file", "../outside")...)
			continue
		}
		code, out, errOut := e.raw(args...)
		if code != 2 || out != "" {
			t.Errorf("%s: exit %d\n%s%s", name, code, out, errOut)
		}
		if strings.Contains(errOut, "hunter2") || strings.Contains(errOut, "4242") || strings.Contains(errOut, "acme") {
			t.Errorf("%s: the error repeats the private text: %s", name, errOut)
		}
	}
	for i, ok := range []string{
		"The token: header is required; password=$DB_PASSWORD; git@github.com:a/b; user@example.com; http://[::1]@host",
		"Order 1234567890123 and sha 0123456789abcdef0123456789abcdef01234567",
	} {
		e.run(0, "learn", "--new", "--dir", a, "--kind", "fact", "--title", fmt.Sprintf("Harmless %d", i), "--body", ok, "--evidence", "command:make x", "--note", "ran make y first")
	}
}

func TestSimilarEntriesAreNotSavedTwice(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "A stale search response can overwrite newer results")
	args := []string{"learn", "--dir", a, "--kind", "lesson", "--title", "Stale search responses overwrite the newer results",
		"--body", "x", "--advice", "y", "--evidence", "pr:8"}
	if r := e.run(3, args...); len(r.Similar) != 1 || r.Similar[0].ID != id {
		t.Errorf("similar = %+v", r)
	}
	e.lesson(a, "Database migrations need a lock timeout")
	e.run(0, append(args, "--new")...)
}

func TestExportRestoresEverything(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver the same event twice", "--file", "auth/login.go")
	r := e.run(0, "recall", "--dir", a, "--task", "webhook retries")
	e.run(0, "feedback", r.RecallID, "--used", fmt.Sprint(id))
	first := filepath.Join(t.TempDir(), "out", "brain.jsonl")
	rows := e.run(0, "export", "--out", first).Rows
	e.run(2, "restore", first) // never into a database in use

	c := env{t, filepath.Join(t.TempDir(), "brain.db")}
	if got := c.run(0, "restore", first).Rows; got != rows || rows != 4 {
		t.Errorf("restored %d rows, exported %d", got, rows)
	}
	second := filepath.Join(t.TempDir(), "brain.jsonl")
	c.run(0, "export", "--out", second)
	x, _ := os.ReadFile(first)
	y, _ := os.ReadFile(second)
	if !bytes.Equal(x, y) {
		t.Errorf("export changed:\n%s\n%s", x, y)
	}
	if r := c.run(0, "recall", "--dir", a, "--task", "webhook retries"); r.ids() != fmt.Sprint(id) {
		t.Errorf("recall after restore: %+v", r)
	}

	cut := filepath.Join(t.TempDir(), "cut.jsonl")
	if err := os.WriteFile(cut, x[:len(x)-20], 0o600); err != nil {
		t.Fatal(err)
	}
	d := env{t, filepath.Join(t.TempDir(), "brain.db")}
	d.run(1, "restore", cut)
	if st := d.run(0, "stats"); st.Shown != 0 {
		t.Error("half of an export was restored")
	}
	d.run(0, "restore", first)
}

func TestImportLessonsOnce(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	block := func(id, title, repo, extra string) string {
		return "### " + title + "\n#cr/concurrency #cr/database · " + repo + " · 2026-10-01 ^" + id + "\n\n- **What went wrong:** it broke\n- **Avoid by:** check it\n" + extra + "\n"
	}
	e.write(dir, "Concurrency.md", "# Concurrency\n\n"+
		block("l1", "Only here", "org/alpha", "- **Used:** 1\n")+
		block("l2", "Helped twice already", "alpha + beta", "- **Used:** 2\n")+
		block("l3", "Seen in another place", "alpha", "- **Also seen:** 2026-11-02, gamma (#4): again\n- **Used:** 0\n")+
		block("l4", "Holds an address", "gamma", "- **Used:** 0\n")+
		block("l5", "Mail kim@acme.io", "gamma", "- **Used:** 0\n"))
	e.write(dir, "Reviewer False Positives.md", "# FP\n\n### Reports an impossible race\n#fp/concurrency · alpha · 2026-06-01 · codex ^fp1\n"+
		"- **Why it's wrong:** the order\n- **Tell:** write the step order\n- **Seen:** 3\n")
	e.write(dir, "Archive.md", "# Archived\n\n"+block("l6", "Retired", "alpha", "- **Used:** 0\n"))
	r := e.run(0, "import-lessons", "--dir", dir)
	if r.Imported != 5 || fmt.Sprint(r.Everywhere) != "3" || len(r.Skipped) != 1 || r.Skipped["l5"] == "" {
		t.Fatalf("import = %+v", r)
	}
	if r := e.run(0, "import-lessons", "--dir", dir); r.Imported != 0 || r.Existing != 5 {
		t.Errorf("second import = %+v", r)
	}
	code, out, _ := e.raw("show", "3", "--format", "text")
	if code != 0 || !strings.Contains(out, "From: alpha l3, gamma l3; confirmed 2026-11-02") {
		t.Errorf("show = %s", out)
	}
}

func TestReadOnlyDatabaseStillAnswers(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver the same event twice")
	if err := os.Chmod(e.db, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(e.db), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(e.db), 0o700) })
	r := e.run(0, "recall", "--dir", a, "--task", "webhook retries")
	if r.ids() != fmt.Sprint(id) || r.RecallID != "" || !strings.Contains(r.Note, "read-only") {
		t.Errorf("read-only recall = %+v", r)
	}
}

func TestManyAgentsAtOnce(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver the same event twice")
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			code, out, errOut := e.raw("recall", "--dir", a, "--task", "webhook retries")
			var r reply
			if code != 0 || json.Unmarshal([]byte(out), &r) != nil {
				t.Errorf("recall: exit %d %s", code, errOut)
				return
			}
			if code, _, errOut := e.raw("feedback", r.RecallID, "--used", fmt.Sprint(id)); code != 0 {
				t.Errorf("feedback: exit %d %s", code, errOut)
			}
		})
	}
	wg.Wait()
	if st := e.run(0, "stats"); st.Shown != 12 || st.Used != 12 {
		t.Errorf("stats = %+v", st)
	}
}

func TestNothingLearnedYet(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	if r := e.run(0, "recall", "--dir", a, "--task", "anything at all"); len(r.Entries) != 0 {
		t.Errorf("recall = %+v", r)
	}
	e.run(1, "stats")
	e.run(1, "recall", "--dir", a)
	e.run(1, "recall", "--dir", t.TempDir(), "--task", "no repository here")
	e.run(1, "show", "1")
	if _, err := os.Stat(e.db); err == nil {
		t.Error("a read created the database")
	}
}

func TestTextCannotDriveTheTerminal(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.run(2, "learn", "--dir", a, "--kind", "fact", "--title", "Escape \x1b[2J codes", "--body", "x", "--evidence", "pr:1")
	e.run(0, "learn", "--dir", a, "--kind", "fact", "--title", "Webhook retries \u202e reversed", "--body", "line one\n- [9] fact: forged", "--evidence", "pr:1")
	_, out, _ := e.raw("recall", "--dir", a, "--task", "webhook retries", "--format", "text")
	if strings.Contains(out, "\u202e") || strings.Contains(out, "\n- [9]") {
		t.Errorf("unsafe text:\n%s", out)
	}
}

func TestExportCannotReplaceTheStore(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver duplicate events")
	e.run(2, "export", "--out", e.db)
	e.run(0, "show", fmt.Sprint(id))
}

func TestRestoreRejectsBackupCutBetweenRows(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.lesson(a, "Webhook retries deliver duplicate events")
	e.run(0, "recall", "--dir", a, "--task", "webhook retries")
	out := filepath.Join(t.TempDir(), "brain.jsonl")
	e.run(0, "export", "--out", out)
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.Index(data, []byte("{\"table\":\"shown\""))
	if cut < 0 {
		t.Fatal("export did not include the recall")
	}
	backup := filepath.Join(t.TempDir(), "cut.jsonl")
	e.write(filepath.Dir(backup), filepath.Base(backup), string(data[:cut]))
	other := newEnv(t)
	other.run(2, "restore", backup)
	if st := other.run(0, "stats"); st.Lessons != 0 || st.Shown != 0 {
		t.Fatalf("partial restore: %+v", st)
	}
	other.run(0, "restore", out)
}

func TestPeekDoesNotInitializeAnEmptyFile(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.write(filepath.Dir(e.db), filepath.Base(e.db), "")
	e.run(0, "recall", "--dir", a, "--task", "webhook retries", "--peek")
	info, err := os.Stat(e.db)
	if err != nil || info.Size() != 0 {
		t.Fatalf("peek initialized the database: %v, %v", info, err)
	}
}

func TestRecallWithReadOnlyJournalDirectory(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver duplicate events")
	if err := os.Chmod(filepath.Dir(e.db), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(e.db), 0o700) })
	r := e.run(0, "recall", "--dir", a, "--task", "webhook retries")
	if r.ids() != fmt.Sprint(id) || r.RecallID != "" || !strings.Contains(r.Note, "read-only") {
		t.Fatalf("read-only recall = %+v", r)
	}
	if st := e.run(0, "stats"); st.Shown != 0 {
		t.Fatalf("read-only recall recorded a hit: %+v", st)
	}
}

func TestLessonCannotNameAnotherRepoAtLearnTime(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.run(2, "learn", "--dir", a, "--kind", "lesson", "--title", "Webhook retries deliver duplicate events",
		"--body", "It broke.", "--advice", "Check it.", "--evidence", "pr:7", "--also-repo", "beta")
	if st := e.run(0, "stats"); st.Lessons != 0 {
		t.Fatalf("refused lesson was saved: %+v", st)
	}
}

func TestTheSameLessonInASecondRepoIsFoundAndConfirmed(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	b, _ := e.repo("beta")
	c, _ := e.repo("gamma")
	const title = "Webhook retries deliver duplicate events"
	id := e.lesson(a, title)
	r := e.run(3, "learn", "--dir", b, "--kind", "lesson", "--title", title, "--body", "x", "--advice", "y", "--evidence", "pr:3")
	if len(r.Similar) != 1 || r.Similar[0].ID != id {
		t.Fatalf("similar = %+v", r)
	}
	e.run(0, "confirm", fmt.Sprint(id), "--dir", b, "--evidence", "pr:3")
	if r := e.run(0, "recall", "--dir", c, "--task", "webhook retries"); r.ids() != fmt.Sprint(id) {
		t.Errorf("recall = %+v", r)
	}
	// A fact of another repository says nothing about this one.
	fact := []string{"--kind", "fact", "--title", "The deploy script needs a clean tree", "--body", "x", "--evidence", "pr:3"}
	e.run(0, append([]string{"learn", "--dir", a}, fact...)...)
	e.run(0, append([]string{"learn", "--dir", b}, fact...)...)
}

func TestRecallFindsCodeNames(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "parseRetryAfter returns zero for a date")
	if r := e.run(0, "recall", "--dir", a, "--task", "call parseRetryAfter"); r.ids() != fmt.Sprint(id) {
		t.Errorf("recall = %+v", r)
	}
	if r := e.run(0, "recall", "--dir", a, "--task", "rename parseHeader"); len(r.Entries) != 0 {
		t.Errorf("another name matched: %+v", r)
	}
}

// A brief can be long; the words that matter may come last.
func TestRecallReadsAWholeBrief(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver the same event twice")
	var brief strings.Builder
	for i := range 200 {
		fmt.Fprintf(&brief, "word%d ", i)
	}
	if r := e.run(0, "recall", "--dir", a, "--task", brief.String()+"webhook retries"); r.ids() != fmt.Sprint(id) {
		t.Errorf("recall = %+v", r)
	}
}

func TestShowPrintsTheCorrection(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.run(0, "learn", "--dir", a, "--kind", "fact", "--title", "Releases need a tag", "--body", "x",
		"--evidence", "correction", "--note", "the person said to tag first")
	if _, out, _ := e.raw("show", "1", "--format", "text"); !strings.Contains(out, "alpha correction the person said to tag first") {
		t.Errorf("show = %s", out)
	}
}

func TestFactConfirmationDoesNotExtendScope(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	b, _ := e.repo("beta")
	r := e.run(0, "learn", "--dir", a, "--kind", "fact", "--title", "Webhook retries deliver duplicate events",
		"--body", "The timeout can expire before delivery completes.", "--evidence", "pr:7")
	e.run(0, "confirm", fmt.Sprint(r.ID), "--dir", b, "--evidence", "pr:8")
	if r := e.run(0, "recall", "--dir", b, "--task", "webhook retries"); len(r.Entries) != 0 {
		t.Fatalf("confirmation added a repository to a fact: %+v", r)
	}
}

func TestImportUsesTheRepoInAlsoSeen(t *testing.T) {
	e := newEnv(t)
	dir := t.TempDir()
	e.write(dir, "Concurrency.md", "# Concurrency\n\n"+
		"### Webhook retries deliver duplicate events\n#cr/concurrency · alpha · 2026-10-01 ^l1\n\n"+
		"- **What went wrong:** it broke\n- **Avoid by:** check it\n"+
		"- **Also seen:** 2026-11-02, someone/beta (#4): again\n- **Used:** 1\n")
	if r := e.run(0, "import-lessons", "--dir", dir); r.Imported != 1 || fmt.Sprint(r.Everywhere) != "1" {
		t.Fatalf("import = %+v", r)
	}
	if r := e.run(0, "recall", "--repo", "gamma", "--task", "webhook retries"); len(r.Entries) != 1 {
		t.Fatalf("imported lesson did not reach gamma: %+v", r)
	}
}

func TestPrivateTextRefusedInStoredMetadata(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	token := "ghp_" + strings.Repeat("a1", 15)
	card := "4242424242424242"
	privatePath := "auth/jane.doe@acme.io"
	e.write(a, privatePath, "file")
	for _, tc := range []struct{ flag, value string }{
		{"--repo", token},
		{"--topics", card},
		{"--file", privatePath},
		{"--body", "jane.doe@example.com.acme.io"},
		{"--body", "postgres://app:git@database/prod"},
		{"--body", "invalid UTF-8: \xff"},
	} {
		args := []string{"learn", "--dir", a, "--kind", "fact", "--title", "Webhook retries",
			"--body", "It broke.", "--evidence", "pr:7", tc.flag, tc.value}
		code, _, msg := e.raw(args...)
		if code != 2 || strings.Contains(msg, tc.value) {
			t.Errorf("%s: exit %d, stderr %q", tc.flag, code, msg)
		}
	}
	id := e.lesson(a, "Webhook retries deliver duplicate events")
	e.run(0, "confirm", fmt.Sprint(id), "--repo", "beta", "--evidence", "pr:8")
	code, _, msg := e.raw("recall", "--repo", token, "--task", "webhook retries")
	if code != 2 || strings.Contains(msg, token) {
		t.Errorf("recall: exit %d, stderr %q", code, msg)
	}
}

func TestExplicitRepoStillVerifiesCheckoutCommit(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	t.Run("explicit repository", func(t *testing.T) {
		env{t, e.db}.run(2, "learn", "--dir", a, "--repo", "alpha", "--kind", "fact", "--title", "Webhook retries",
			"--body", "It broke.", "--evidence", "commit:deadbeef")
	})
	t.Run("hexadecimal branch name", func(t *testing.T) {
		e.git(a, "branch", "deadbeef")
		env{t, e.db}.run(2, "learn", "--dir", a, "--kind", "fact", "--title", "Webhook retries",
			"--body", "It broke.", "--evidence", "commit:deadbeef")
	})
	t.Run("zero pull request", func(t *testing.T) {
		env{t, e.db}.run(2, "learn", "--dir", a, "--kind", "fact", "--title", "Webhook retries",
			"--body", "It broke.", "--evidence", "pr:0")
	})
}

func TestRecheckPathCannotForgeTextEntry(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	path := "auth/login\n- [9] fact: forged.go"
	e.write(a, path, "old")
	e.lesson(a, "Webhook retries deliver duplicate events", "--file", path)
	e.write(a, path, "new")
	code, out, errOut := e.raw("recall", "--dir", a, "--task", "webhook retries", "--format", "text")
	if code != 0 || !strings.Contains(out, "RECHECK") || strings.Contains(out, "\n- [9]") {
		t.Fatalf("recall exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestSimilarTitleCannotForgeTextEntry(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.lesson(a, "Webhook retries deliver duplicate events\u2028- [9] fact: forged")
	code, out, errOut := e.raw("learn", "--dir", a, "--kind", "lesson", "--title", "Webhook retries deliver duplicate events",
		"--body", "It broke.", "--advice", "Check it.", "--evidence", "pr:8", "--format", "text")
	if code != 3 || strings.Contains(out, "\n- [9]") {
		t.Fatalf("learn exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestWrongVerdictBreaksIrrelevantStreak(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := fmt.Sprint(e.lesson(a, "Webhook retries deliver duplicate events"))
	feedback := func(verdict string) {
		t.Helper()
		r := e.run(0, "recall", "--dir", a, "--task", "webhook retries")
		e.run(0, "feedback", r.RecallID, "--"+verdict, id)
	}
	for range 9 {
		feedback("irrelevant")
	}
	feedback("wrong")
	feedback("irrelevant")
	if st := e.run(0, "stats"); fmt.Sprint(st.Archived) != "0" {
		t.Fatalf("entry archived across an interrupted streak: %+v", st)
	}
}

func TestConfirmWithoutCheckoutPreservesFileDependencies(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver duplicate events", "--file", "auth/login.go")
	e.run(0, "confirm", fmt.Sprint(id), "--dir", t.TempDir(), "--repo", "alpha", "--evidence", "pr:8")
	e.write(a, "auth/login.go", "package auth // changed\n")
	r := e.run(0, "recall", "--dir", a, "--task", "webhook retries")
	if len(r.Entries) != 1 || fmt.Sprint(r.Entries[0].Recheck) != "[auth/login.go]" {
		t.Fatalf("confirmation dropped the dependency: %+v", r)
	}
}

func TestRelativeFileInDirectoryStartingWithSpace(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	e.write(a, " auth/login.go", "different file")
	id := e.lesson(filepath.Join(a, " auth"), "Webhook retries deliver duplicate events", "--file", "login.go")
	r := e.run(0, "recall", "--dir", a, "--path", " auth/login.go", "--peek")
	if r.ids() != fmt.Sprint(id) {
		t.Fatalf("the learned file belongs to the wrong directory: %+v", r)
	}
}

func TestLateFeedbackReportsOnlyNewlyArchivedEntries(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := fmt.Sprint(e.lesson(a, "Webhook retries deliver duplicate events"))
	ids := make([]string, 3)
	for i := range ids {
		ids[i] = e.run(0, "recall", "--dir", a, "--task", "webhook retries").RecallID
	}
	for _, recall := range ids[:2] {
		e.run(0, "feedback", recall, "--wrong", id)
	}
	if r := e.run(0, "feedback", ids[2], "--wrong", id); fmt.Sprint(r.Archived) != "[]" {
		t.Fatalf("reported an entry that was already archived: %+v", r)
	}
}

func TestFeedbackDoesNotEchoAnInvalidRecallID(t *testing.T) {
	e := newEnv(t)
	a, _ := e.repo("alpha")
	id := e.lesson(a, "Webhook retries deliver duplicate events")
	input := "ghp_" + strings.Repeat("a1", 15)
	code, _, msg := e.raw("feedback", input, "--used", fmt.Sprint(id))
	if code != 2 || strings.Contains(msg, input) {
		t.Fatalf("feedback exit %d, stderr %q", code, msg)
	}
}
