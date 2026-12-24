package brain

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/TysonLabs/agentctl/internal/brain/lessons"
)

type exportLine struct {
	Table string         `json:"table"`
	Row   map[string]any `json:"row"`
}

// Export writes every row as one line of JSON to path. It replaces the file
// in one step, so a synced folder never sees half of it.
func (s *Store) Export(ctx context.Context, path string) (int, error) {
	db, err := os.Stat(s.path)
	if err != nil {
		return 0, err
	}
	dest, err := os.Stat(path)
	if err == nil && os.SameFile(db, dest) {
		return 0, refuse("the export must be a different file from the database")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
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
	err = s.transaction(ctx, true, func(tx *sql.Tx) error { // one transaction: a consistent copy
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
		return enc.Encode(exportLine{"end", map[string]any{"rows": n}})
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

// Restore loads an export into an empty database, all or nothing. It does not
// repeat the checks on private text: a rule that became stricter must never make
// an old backup useless.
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
		dec.DisallowUnknownFields()
		var head exportLine
		if err := dec.Decode(&head); err != nil || head.Table != "agentbrain" || head.Row["version"] != json.Number(strconv.Itoa(schemaVersion)) {
			return refuse("not an agentbrain export of version %d", schemaVersion)
		}
		type column struct{ name, kind string }
		columns := map[string][]column{}
		for _, t := range tables {
			err := each(ctx, tx, "SELECT name, type FROM pragma_table_info(?)", []any{t}, func(rows *sql.Rows) error {
				var c column
				err := rows.Scan(&c.name, &c.kind)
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
				return refuse("the export ended before its row count")
			} else if err != nil {
				return fmt.Errorf("line %d: invalid export JSON", n+2)
			}
			if l.Table == "end" {
				if l.Row["rows"] != json.Number(strconv.Itoa(n)) || dec.Decode(&struct{}{}) != io.EOF {
					return refuse("the export has an invalid row count or extra data")
				}
				return nil
			}
			cols := columns[l.Table]
			if cols == nil || len(l.Row) != len(cols) {
				return refuse("line %d does not fit this version", n+2)
			}
			names := make([]string, len(cols))
			vals := make([]any, len(cols))
			for i, c := range cols {
				names[i] = c.name
				v, ok := l.Row[c.name]
				if !ok {
					return refuse("line %d does not fit this version", n+2)
				}
				switch {
				case c.kind == "INTEGER":
					num, _ := v.(json.Number)
					i64, err := num.Int64()
					if err != nil {
						return refuse("line %d has an invalid integer", n+2)
					}
					v = i64
				case v == nil && c.name == "legacy":
				default:
					value, ok := v.(string)
					if !ok {
						return refuse("line %d has an invalid text field", n+2)
					}
					v = value
				}
				vals[i] = v
			}
			q := "INSERT INTO " + l.Table + " (" + strings.Join(names, ", ") + ") VALUES (?" + strings.Repeat(", ?", len(cols)-1) + ")"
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

// falseAlarm starts the title of a lesson about a report that was wrong.
const falseAlarm = "False alarm: "

// ImportLessons copies the active lessons and the reviewer false positives of a
// Markdown folder (package lessons has the format), with their counts. It reads
// the folder and never changes it. A second run adds only what is new. A lesson
// that already helped twice, or was seen in a second repository, is shown
// everywhere.
func (s *Store) ImportLessons(ctx context.Context, dir string) (ImportResult, error) {
	res := ImportResult{Skipped: map[string]string{}}
	v, err := lessons.Load(dir)
	if err != nil {
		return res, err
	}
	for _, f := range v.FalsePositives {
		v.Lessons = append(v.Lessons, lessons.Lesson{ID: f.ID, Title: falseAlarm + f.Title, Topics: f.Topics, Repo: f.Repo,
			Date: f.Date, Last: f.Date, Used: f.Seen - 1, What: f.Why, Avoid: f.Tell}) // Seen counts the first time too
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, l := range v.Lessons {
			l.Used = max(l.Used, 0)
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
			var bad error
			for _, r := range repos {
				if err := checkRepo(r); err != nil {
					bad = err
				}
				e.Evidence = append(e.Evidence, Evidence{Repo: r, Type: "import", Ref: l.ID, Date: l.Date, Origin: true})
			}
			for _, also := range l.Also {
				date, where, _ := strings.Cut(also, ", ")
				if _, err := time.Parse(time.DateOnly, date); err != nil {
					continue
				}
				where, _, _ = strings.Cut(where, ":")
				where, _, _ = strings.Cut(where, " (")
				for _, repo := range lessonRepos(where) {
					if err := checkRepo(repo); err != nil {
						bad = err
					}
					if !e.repos()[repo] {
						e.Evidence = append(e.Evidence, Evidence{Repo: repo, Type: "import", Ref: l.ID, Date: date})
					}
				}
			}
			e.Everywhere = l.Used >= 2 || len(e.repos()) > len(repos)
			for _, t := range slices.Concat([]string{e.Title, e.Body, e.Advice}, e.Topics) {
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
		if reRepo.MatchString(r) && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}
