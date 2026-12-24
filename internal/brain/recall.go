package brain

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// fadeAfter is how many "not relevant" verdicts in a row archive an entry.
const fadeAfter = 10

// wrongLimit is how many "wrong" verdicts archive an entry.
const wrongLimit = 2

// maxTerms bounds the work of one search. It holds a whole review brief: on 48
// past reviews, all its words found lessons that its first 40 did not.
const maxTerms = 500

// camel matches a name such as parseRetryAfter.
var camel = regexp.MustCompile(`\b[A-Za-z]+[a-z0-9][A-Z][A-Za-z0-9]*\b`)

// RecallRequest describes the work at hand.
type RecallRequest struct {
	Repo   string
	Dir    string   // the checkout, to see which files have changed
	Paths  []string // files in hand, relative to Dir
	Task   string
	Limit  int
	Peek   bool             // do not record that the entries were shown
	Accept func([]Hit) bool // optional; discard hits before recording them if false
}

// Hit is one entry that fits the work.
type Hit struct {
	Entry
	// Recheck lists the entry's files that changed since it was confirmed.
	Recheck []string `json:"recheck,omitempty"`
	score   float64
}

// Recall returns the entries that fit best, and the id under which they were
// recorded as shown. The id is empty when nothing was recorded.
func (s *Store) Recall(ctx context.Context, r RecallRequest) (string, []Hit, error) {
	if err := checkRepo(r.Repo); err != nil {
		return "", nil, err
	}
	if r.Limit <= 0 {
		r.Limit = 5
	}
	var id string
	var hits []Hit
	err := s.transaction(ctx, r.Peek, func(tx *sql.Tx) error {
		scores, err := match(ctx, tx, r)
		if err != nil {
			return err
		}
		for eid, score := range scores {
			e, err := get(ctx, tx, eid)
			if err != nil {
				return err
			}
			home := e.repos()[r.Repo]
			if e.Archived != "" || !home && !(e.Kind == "lesson" && e.Everywhere) {
				continue
			}
			if home {
				score *= 1.5
			}
			score *= 1 + 0.1*float64(min(e.Used, 5)) - 0.3*float64(min(e.Wrong, 2))
			hits = append(hits, Hit{Entry: *e, score: score})
		}
		slices.SortFunc(hits, func(a, b Hit) int { return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.ID, a.ID)) })
		hits = hits[:min(len(hits), r.Limit)]
		for i := range hits {
			for _, f := range hits[i].Files {
				if f.Repo != r.Repo || r.Dir == "" {
					continue
				}
				if d, err := digestFile(r.Dir, f.Path); err != nil || d != f.Digest {
					hits[i].Recheck = append(hits[i].Recheck, f.Path)
				}
			}
		}
		if len(hits) > 0 && r.Accept != nil && !r.Accept(hits) {
			hits = nil
		}
		if r.Peek || s.ReadOnly || len(hits) == 0 {
			return nil
		}
		b := make([]byte, 6)
		_, _ = rand.Read(b)
		id = hex.EncodeToString(b)
		for _, h := range hits {
			if _, err := tx.ExecContext(ctx, "INSERT INTO shown (recall_id, entry_id, repo, at) VALUES (?, ?, ?, ?)", id, h.ID, r.Repo, s.now().UTC().Format(time.RFC3339)); err != nil {
				return err
			}
		}
		return nil
	})
	var sqliteErr *sqlite.Error
	if !r.Peek && !s.ReadOnly && errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_READONLY {
		// The database file may be writable while its rollback journal is not.
		readOnly, err := OpenReadOnly(ctx, s.path)
		if err != nil {
			return "", nil, err
		}
		defer readOnly.Close()
		return readOnly.Recall(ctx, r)
	}
	if err != nil {
		return "", nil, err
	}
	return id, hits, nil
}

// match scores entries by the words they share with the task and the paths.
// Rare words weigh more (bm25). One shared word is a coincidence, so it takes
// two, unless the entry depends on one of the files in hand.
func match(ctx context.Context, tx *sql.Tx, r RecallRequest) (map[int64]float64, error) {
	task := words(r.Task)
	terms := task[:min(len(task), maxTerms)]
	for _, p := range r.Paths {
		for _, w := range words(strings.TrimSuffix(p, path.Ext(p))) {
			if len(terms) < maxTerms && !slices.Contains(terms, w) {
				terms = append(terms, w)
			}
		}
	}
	scores, count := map[int64]float64{}, map[int64]int{}
	// The index holds a camelCase name as one word. A name in common is no
	// coincidence, so it counts as two.
	weight := map[string]int{}
	for _, name := range camel.FindAllString(r.Task, maxTerms) {
		name = strings.ToLower(name)
		if weight[name] == 0 {
			weight[name] = 2
			terms = append(terms, name)
		}
	}
	for _, t := range terms {
		err := each(ctx, tx, "SELECT rowid, bm25(entries_fts, 3.0, 1.0, 1.5, 2.0) FROM entries_fts WHERE entries_fts MATCH ?", []any{`"` + t + `"`}, func(rows *sql.Rows) error {
			var id int64
			var rank float64
			if err := rows.Scan(&id, &rank); err != nil {
				return err
			}
			scores[id] -= rank // bm25 is negative; lower is better
			count[id] += max(1, weight[t])
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for id, n := range count {
		if n < 2 {
			delete(scores, id)
		}
	}
	for _, p := range r.Paths {
		err := each(ctx, tx, "SELECT entry_id FROM files WHERE repo = ? AND path = ?", []any{r.Repo, filepath.ToSlash(filepath.Clean(p))}, func(rows *sql.Rows) error {
			var id int64
			err := rows.Scan(&id)
			scores[id] += 100
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return scores, nil
}

// Verdicts an agent can give on an entry it was shown.
const (
	Used       = "used"
	Irrelevant = "irrelevant"
	Wrong      = "wrong"
)

// Feedback records the verdicts of one recall, all or none, and returns the
// entries that it archived.
func (s *Store) Feedback(ctx context.Context, recallID string, verdicts map[int64]string) ([]int64, error) {
	var archived []int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for id, v := range verdicts {
			var old string
			err := tx.QueryRowContext(ctx, "SELECT verdict FROM shown WHERE recall_id = ? AND entry_id = ?", recallID, id).Scan(&old)
			if err == sql.ErrNoRows {
				return refuse("the recall did not show entry %d", id)
			}
			if err != nil {
				return err
			}
			if old == v {
				continue // a retry
			}
			// The author may find that a note which convinced the reviewer was
			// wrong. No other verdict changes.
			if old != "" && v != Wrong {
				return refuse("entry %d already has the verdict %q in this recall", id, old)
			}
			if old == Used {
				if _, err := tx.ExecContext(ctx, "UPDATE entries SET used = used - 1 WHERE id = ?", id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, "UPDATE shown SET verdict = ? WHERE recall_id = ? AND entry_id = ?", v, recallID, id); err != nil {
				return err
			}
			reason := ""
			switch v {
			case Used:
				_, err = tx.ExecContext(ctx, "UPDATE entries SET used = used + 1, misses = 0 WHERE id = ?", id)
			case Wrong:
				var n int
				err = tx.QueryRowContext(ctx, "UPDATE entries SET wrong = wrong + 1, misses = 0 WHERE id = ? RETURNING wrong", id).Scan(&n)
				if n >= wrongLimit {
					reason = "marked wrong"
				}
			case Irrelevant:
				var n int
				err = tx.QueryRowContext(ctx, "UPDATE entries SET misses = misses + 1 WHERE id = ? RETURNING misses", id).Scan(&n)
				if n >= fadeAfter {
					reason = "not relevant each time it was shown"
				}
			default:
				return refuse("unknown verdict %q", v)
			}
			if err != nil {
				return err
			}
			if reason != "" {
				var changed int64
				err := tx.QueryRowContext(ctx, "UPDATE entries SET archived = ? WHERE id = ? AND archived = '' RETURNING id", s.today()+": "+reason, id).Scan(&changed)
				if err == sql.ErrNoRows {
					continue
				}
				if err != nil {
					return err
				}
				archived = append(archived, changed)
			}
		}
		slices.Sort(archived)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return archived, nil
}

// Stats says whether the store earns its keep.
type Stats struct {
	Lessons    int `json:"lessons"`
	Facts      int `json:"facts"`
	Everywhere int `json:"everywhere"`
	Archived   int `json:"archived"`
	Days       int `json:"days"`
	Recalls    int `json:"recalls"`
	Shown      int `json:"shown"`
	Reported   int `json:"reported"`
	Used       int `json:"used"`
	Wrong      int `json:"wrong"`
	// UsedElsewhere counts the entries that helped in a repository other than
	// the ones that found them.
	UsedElsewhere int `json:"entries_used_in_another_repo"`
}

// Summarize counts the entries, and the recalls of the last days.
func (s *Store) Summarize(ctx context.Context, days int) (Stats, error) {
	st := Stats{Days: days}
	since := s.now().UTC().AddDate(0, 0, -days).Format(time.RFC3339)
	err := s.db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM entries WHERE kind = 'lesson' AND archived = ''),
		(SELECT count(*) FROM entries WHERE kind = 'fact' AND archived = ''),
		(SELECT count(*) FROM entries WHERE everywhere AND archived = ''),
		(SELECT count(*) FROM entries WHERE archived <> ''),
		count(DISTINCT recall_id), count(*), coalesce(sum(verdict <> ''), 0), coalesce(sum(verdict = 'used'), 0), coalesce(sum(verdict = 'wrong'), 0),
		count(DISTINCT CASE WHEN verdict = 'used' AND NOT EXISTS
			(SELECT 1 FROM evidence v WHERE v.entry_id = shown.entry_id AND v.origin AND v.repo = shown.repo) THEN entry_id END)
		FROM shown WHERE at >= ?`, since).Scan(&st.Lessons, &st.Facts, &st.Everywhere, &st.Archived, &st.Recalls, &st.Shown, &st.Reported, &st.Used, &st.Wrong, &st.UsedElsewhere)
	return st, err
}
