package brain

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// LearnRequest is one discovery.
type LearnRequest struct {
	Kind, Title, Body, Advice string
	Topics                    []string
	Repos                     []string // the first is the repository of Dir
	Evidence                  Evidence // Repo is ignored; every repository in Repos gets a copy
	Dir                       string   // the checkout that Files are in
	Files                     []string
	New                       bool // save it even when similar entries exist
}

// Similar is an existing entry that may already say the same.
type Similar struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Archived string `json:"archived,omitempty"`
}

// SimilarError lists the entries to check before saving a new one.
type SimilarError struct{ Entries []Similar }

func (e *SimilarError) Error() string {
	return "similar entries exist: use confirm on the one that says the same, or learn --new"
}

// Learn saves a new entry and returns its id.
func (s *Store) Learn(ctx context.Context, r LearnRequest) (int64, error) {
	r.Title, r.Body, r.Advice = strings.TrimSpace(r.Title), strings.TrimSpace(r.Body), strings.TrimSpace(r.Advice)
	switch {
	case r.Kind != "lesson" && r.Kind != "fact":
		return 0, refuse("--kind must be lesson or fact")
	case r.Title == "" || r.Body == "":
		return 0, refuse("--title and --body are required")
	case strings.Contains(r.Title, "\n"):
		return 0, refuse("the title must be one line")
	case r.Kind == "lesson" && r.Advice == "":
		return 0, refuse("a lesson needs --advice: the check that avoids the mistake next time")
	case len(r.Repos) == 0:
		return 0, refuse("a repository is required")
	case r.Kind == "lesson" && len(r.Repos) > 1:
		return 0, refuse("--also-repo is available for facts")
	}
	for _, t := range []struct {
		name, text string
		limit      int
	}{{"the title", r.Title, maxTitle}, {"the body", r.Body, maxText}, {"the advice", r.Advice, maxText}} {
		if err := checkText(t.name, t.text, t.limit); err != nil {
			return 0, err
		}
	}
	for _, t := range r.Topics {
		if !reTopic.MatchString(t) {
			return 0, refuse("a topic is lower-case letters, digits and dashes")
		}
		if err := checkText("the topic", t, 0); err != nil {
			return 0, err
		}
	}
	if err := checkEvidence(r.Evidence); err != nil {
		return 0, err
	}
	repos := slices.Clone(r.Repos)
	for _, repo := range repos {
		if err := checkRepo(repo); err != nil {
			return 0, err
		}
	}
	slices.Sort(repos)
	repos = slices.Compact(repos)
	files, err := digestFiles(r.Dir, r.Repos[0], r.Files)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if !r.New {
			found, err := similar(ctx, tx, r.Repos[0], r.Title)
			if err != nil {
				return err
			}
			if len(found) > 0 {
				return &SimilarError{found}
			}
		}
		e := Entry{Kind: r.Kind, Title: r.Title, Body: r.Body, Advice: r.Advice, Topics: r.Topics, Created: s.today(), Confirmed: s.today(), Files: files}
		for _, repo := range repos {
			ev := r.Evidence
			ev.Repo, ev.Date, ev.Origin = repo, s.today(), true
			e.Evidence = append(e.Evidence, ev)
		}
		id, err = insert(ctx, tx, e, "")
		return err
	})
	return id, err
}

func insert(ctx context.Context, tx *sql.Tx, e Entry, legacy string) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO entries (kind, title, body, advice, topics, everywhere, used, wrong, created, confirmed, legacy)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''))`,
		e.Kind, e.Title, e.Body, e.Advice, strings.Join(e.Topics, " "), e.Everywhere, e.Used, e.Wrong, e.Created, e.Confirmed, legacy)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, ev := range e.Evidence {
		if err := addEvidence(ctx, tx, id, ev); err != nil {
			return 0, err
		}
	}
	return id, saveFiles(ctx, tx, id, e.Files)
}

func addEvidence(ctx context.Context, tx *sql.Tx, id int64, ev Evidence) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO evidence (entry_id, repo, type, ref, note, date, origin) VALUES (?, ?, ?, ?, ?, ?, ?)",
		id, ev.Repo, ev.Type, ev.Ref, ev.Note, ev.Date, ev.Origin)
	return err
}

func saveFiles(ctx context.Context, tx *sql.Tx, id int64, files []File) error {
	for _, f := range files {
		if _, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO files (entry_id, repo, path, digest) VALUES (?, ?, ?, ?)", id, f.Repo, f.Path, f.Digest); err != nil {
			return err
		}
	}
	return nil
}

// ConfirmRequest adds evidence that an existing entry holds.
type ConfirmRequest struct {
	ID       int64
	Evidence Evidence // Repo is where it was confirmed
	Dir      string
	Files    []string // more files it depends on, in that repository
}

// Confirm adds evidence, takes the current state of the entry's files as
// checked, and brings an archived entry back. A lesson confirmed in a second
// repository is shown everywhere from then on; a fact stays with its own.
func (s *Store) Confirm(ctx context.Context, r ConfirmRequest) error {
	if err := checkEvidence(r.Evidence); err != nil {
		return err
	}
	if err := checkRepo(r.Evidence.Repo); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		e, err := get(ctx, tx, r.ID)
		if err != nil {
			return err
		}
		paths := slices.Clone(r.Files)
		for _, f := range e.Files {
			if f.Repo != r.Evidence.Repo || r.Dir == "" {
				continue
			}
			if _, err := digestFile(r.Dir, f.Path); errors.Is(err, fs.ErrNotExist) {
				// Confirmed without it, so the entry no longer depends on it.
				if _, err := tx.ExecContext(ctx, "DELETE FROM files WHERE entry_id = ? AND repo = ? AND path = ?", r.ID, f.Repo, f.Path); err != nil {
					return err
				}
				continue
			}
			paths = append(paths, f.Path)
		}
		files, err := digestFiles(r.Dir, r.Evidence.Repo, paths)
		if err != nil {
			return err
		}
		if err := saveFiles(ctx, tx, r.ID, files); err != nil {
			return err
		}
		everywhere := e.Everywhere || e.Kind == "lesson" && !e.repos()[r.Evidence.Repo]
		ev := r.Evidence
		ev.Date = s.today()
		if err := addEvidence(ctx, tx, r.ID, ev); err != nil {
			return err
		}
		if e.Archived != "" { // a fresh start: old verdicts no longer count
			if _, err := tx.ExecContext(ctx, "UPDATE entries SET wrong = 0 WHERE id = ?", r.ID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE entries SET confirmed = ?, everywhere = ?, misses = 0, archived = '' WHERE id = ?", s.today(), everywhere, r.ID)
		return err
	})
}

// Archive stops showing an entry. It is kept, and confirm brings it back.
func (s *Store) Archive(ctx context.Context, id int64, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return refuse("--reason is required")
	}
	if err := checkText("the reason", reason, 500); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "UPDATE entries SET archived = ? WHERE id = ?", s.today()+": "+reason, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &NotFoundError{id}
	}
	return nil
}

// digestFile hashes a file inside dir. It follows no path out of dir.
func digestFile(dir, path string) (string, error) {
	if !filepath.IsLocal(path) {
		return "", refuse("a file must be a path inside the repository")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	b, err := root.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func digestFiles(dir, repo string, paths []string) ([]File, error) {
	var out []File
	for _, p := range paths {
		if err := checkText("the file path", p, 0); err != nil {
			return nil, err
		}
		d, err := digestFile(dir, p)
		if err != nil {
			return nil, err
		}
		out = append(out, File{Repo: repo, Path: filepath.ToSlash(filepath.Clean(p)), Digest: d})
	}
	return out, nil
}

// stop holds words that say nothing about what an entry is about.
var stop = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`a an and are as at be before but by can do does for from has have how if in into is it its
		must no not of on one only or same so than that the their then there this to two use used when where which while
		who why will with without you your every each all any new old fix add change update
		src internal lib app cmd pkg test tests main index go ts tsx js jsx py rs md json yaml yml toml com github www`) {
		stop[w] = true
	}
}

// words splits text into distinct lower-case words, without stop words.
// camelCase, snake_case and paths are split.
func words(text string) []string {
	var out []string
	seen := map[string]bool{}
	var cur []rune
	flush := func() {
		w := strings.ToLower(string(cur))
		cur = cur[:0]
		if len(w) > 1 && !stop[w] && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	prev := rune(0)
	for _, r := range text {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
		} else {
			if unicode.IsUpper(r) && unicode.IsLower(prev) {
				flush()
			}
			cur = append(cur, r)
		}
		prev = r
	}
	flush()
	return out
}

// similar finds entries whose title shares most of its words with title. It
// looks at the lessons of every repository: that is how an agent in a second one
// finds the lesson to confirm, and how the lesson earns its reach.
func similar(ctx context.Context, q querier, repo, title string) ([]Similar, error) {
	want := words(title)
	var out []Similar
	err := each(ctx, q, `SELECT id, title, archived FROM entries
		WHERE kind = 'lesson' OR EXISTS (SELECT 1 FROM evidence WHERE entry_id = entries.id AND repo = ? AND origin)
		ORDER BY id DESC`, []any{repo}, func(r *sql.Rows) error {
		var e Similar
		if err := r.Scan(&e.ID, &e.Title, &e.Archived); err != nil {
			return err
		}
		have := words(e.Title)
		shared := 0
		for _, w := range want {
			if slices.Contains(have, w) {
				shared++
			}
		}
		if len(out) < 5 && shared >= 3 && 2*shared >= min(len(want), len(have))+1 && 3*shared >= max(len(want), len(have)) {
			out = append(out, e)
		}
		return nil
	})
	return out, err
}
