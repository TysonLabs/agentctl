package brain

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/TysonLabs/agentctl/internal/flow/lessons"
)

type exportLine struct {
	Table string         `json:"table"`
	Row   map[string]any `json:"row"`
}

// Export writes every row as one line of JSON to path. It replaces the file
// in one step, so a synced folder never sees half of it.
func (s *Store) Export(ctx context.Context, path string) (int, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return 0, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".agentbrain-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	n := 0
	err = s.tx(ctx, func(tx *sql.Tx) error { // one transaction: a consistent copy
		if err := enc.Encode(exportLine{"agentbrain", map[string]any{"version": schemaVersion}}); err != nil {
			return err
		}
		for _, t := range tables {
			err := each(ctx, tx, "SELECT * FROM "+t+" ORDER BY rowid", nil, func(r *sql.Rows) error {
				cols, err := r.Columns()
				if err != nil {
					return err
				}
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := r.Scan(ptrs...); err != nil {
					return err
				}
				row := map[string]any{}
				for i, c := range cols {
					row[c] = vals[i]
				}
				n++
				return enc.Encode(exportLine{t, row})
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if err := w.Flush(); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	return n, os.Rename(f.Name(), path)
}

// Restore loads an export into an empty database, all or nothing.
func (s *Store) Restore(ctx context.Context, r io.Reader) (int, error) {
	n := 0
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var have int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM entries").Scan(&have); err != nil {
			return err
		}
		if have > 0 {
			return refuse("the database already holds %d entries; restore needs an empty one", have)
		}
		dec := json.NewDecoder(r)
		dec.UseNumber()
		var head exportLine
		if err := dec.Decode(&head); err != nil || head.Table != "agentbrain" || fmt.Sprint(head.Row["version"]) != fmt.Sprint(schemaVersion) {
			return refuse("not an agentbrain export of version %d", schemaVersion)
		}
		columns := map[string][]string{}
		for _, t := range tables {
			err := each(ctx, tx, "SELECT name FROM pragma_table_info(?)", []any{t}, func(rows *sql.Rows) error {
				var c string
				err := rows.Scan(&c)
				columns[t] = append(columns[t], c)
				return err
			})
			if err != nil {
				return err
			}
		}
		for {
			var l exportLine
			if err := dec.Decode(&l); err == io.EOF {
				return nil
			} else if err != nil {
				return err
			}
			cols := columns[l.Table]
			if cols == nil || len(l.Row) != len(cols) {
				return refuse("line %d does not fit this version", n+2)
			}
			vals := make([]any, len(cols))
			for i, c := range cols {
				v, ok := l.Row[c]
				if !ok {
					return refuse("line %d does not fit this version", n+2)
				}
				if num, ok := v.(json.Number); ok {
					i64, err := num.Int64()
					if err != nil {
						return err
					}
					v = i64
				}
				vals[i] = v
			}
			q := "INSERT INTO " + l.Table + " (" + strings.Join(cols, ", ") + ") VALUES (?" + strings.Repeat(", ?", len(cols)-1) + ")"
			if _, err := tx.ExecContext(ctx, q, vals...); err != nil {
				return fmt.Errorf("line %d: %w", n+2, err)
			}
			n++
		}
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ImportResult says what import-lessons did.
type ImportResult struct {
	Imported   int               `json:"imported"`
	Everywhere int               `json:"everywhere"`
	Existing   int               `json:"already_imported"`
	Skipped    map[string]string `json:"skipped"`
}

// ImportLessons copies the active lessons of an `agentflow lessons` folder,
// with their counts. It reads the folder and never changes it. A second run
// adds only lessons that are new. A lesson that already helped twice, or was
// seen in a second repository, is shown everywhere.
func (s *Store) ImportLessons(ctx context.Context, dir string) (ImportResult, error) {
	res := ImportResult{Skipped: map[string]string{}}
	v, err := lessons.Load(dir)
	if err != nil {
		return res, err
	}
	known := map[string]bool{}
	for _, l := range v.Lessons {
		for _, r := range lessonRepos(l.Repo) {
			known[r] = true
		}
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, l := range v.Lessons {
			if l.File == lessons.ArchiveFile {
				continue
			}
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM entries WHERE legacy = ?", l.ID).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				res.Existing++
				continue
			}
			e := Entry{Kind: "lesson", Title: l.Title, Body: l.What, Advice: l.Avoid, Topics: l.Topics, Used: l.Used, Wrong: l.Misled, Created: l.Date, Confirmed: l.Last}
			if e.Body == "" || e.Advice == "" || l.Date == "" {
				res.Skipped[l.ID] = "no date, no \"What went wrong\" or no \"Avoid by\""
				continue
			}
			repos := lessonRepos(l.Repo)
			for _, r := range repos {
				e.Evidence = append(e.Evidence, Evidence{Repo: r, Type: "import", Ref: l.ID, Date: l.Date, Origin: true})
			}
			for _, also := range l.Also {
				head, _, _ := strings.Cut(also, ":")
				for _, w := range strings.FieldsFunc(head, func(r rune) bool { return strings.ContainsRune(" ,()/*", r) }) {
					if known[w] && !e.repos()[w] {
						e.Evidence = append(e.Evidence, Evidence{Repo: w, Type: "import", Ref: l.ID, Date: l.Last})
					}
				}
			}
			e.Everywhere = l.Used >= 2 || len(e.repos()) > len(repos)
			var bad error
			for _, t := range []string{e.Title, e.Body, e.Advice} {
				if err := checkText("the lesson", t, maxText); err != nil {
					bad = err
				}
			}
			if len(repos) == 0 {
				bad = refuse("no repository")
			}
			if bad != nil {
				res.Skipped[l.ID] = bad.Error()
				continue
			}
			if _, err := insert(ctx, tx, e, l.ID); err != nil {
				return fmt.Errorf("%s: %w", l.ID, err)
			}
			res.Imported++
			if e.Everywhere {
				res.Everywhere++
			}
		}
		return nil
	})
	return res, err
}

// lessonRepos reads a lesson's repository field: "org/a + b" is a and b.
func lessonRepos(s string) []string {
	var out []string
	for _, r := range strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune("+,& ", r) }) {
		r = r[strings.LastIndex(r, "/")+1:]
		if reRepo.MatchString(r) {
			out = append(out, r)
		}
	}
	return out
}
