// Package brain stores what coding agents discover while they work: lessons
// (a habit that avoids a mistake) and facts (how these repositories really
// behave). Every entry has evidence. Every time an entry is shown is recorded,
// with a verdict when the agent reports one, so entries that never help fade.
//
// The store is one SQLite file on local disk. It uses a rollback journal, not
// WAL, so an agent in a read-only sandbox can still read it.
package brain

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // the pure-Go driver: no C compiler, one static binary
)

const schemaVersion = 1

const schema = `
CREATE TABLE entries (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL CHECK (kind IN ('lesson','fact')),
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  advice TEXT NOT NULL DEFAULT '',
  topics TEXT NOT NULL DEFAULT '',
  everywhere INTEGER NOT NULL DEFAULT 0,
  used INTEGER NOT NULL DEFAULT 0,
  wrong INTEGER NOT NULL DEFAULT 0,
  misses INTEGER NOT NULL DEFAULT 0, -- "irrelevant" verdicts in a row
  created TEXT NOT NULL,
  confirmed TEXT NOT NULL,
  archived TEXT NOT NULL DEFAULT '',
  legacy TEXT UNIQUE
);
CREATE TABLE evidence (
  id INTEGER PRIMARY KEY,
  entry_id INTEGER NOT NULL REFERENCES entries(id),
  repo TEXT NOT NULL,
  type TEXT NOT NULL,
  ref TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  date TEXT NOT NULL,
  origin INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX evidence_entry ON evidence(entry_id);
CREATE TABLE files (
  entry_id INTEGER NOT NULL REFERENCES entries(id),
  repo TEXT NOT NULL,
  path TEXT NOT NULL,
  digest TEXT NOT NULL,
  PRIMARY KEY (entry_id, repo, path)
);
CREATE TABLE shown (
  recall_id TEXT NOT NULL,
  entry_id INTEGER NOT NULL REFERENCES entries(id),
  repo TEXT NOT NULL,
  at TEXT NOT NULL,
  verdict TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (recall_id, entry_id)
);
CREATE INDEX shown_entry ON shown(entry_id);
CREATE VIRTUAL TABLE entries_fts USING fts5(title, body, advice, topics, tokenize='porter unicode61');
CREATE TRIGGER entries_ai AFTER INSERT ON entries BEGIN
  INSERT INTO entries_fts(rowid, title, body, advice, topics) VALUES (new.id, new.title, new.body, new.advice, new.topics);
END;
`

// tables lists what an export holds, in the order a restore needs.
var tables = []string{"entries", "evidence", "files", "shown"}

// Store is an open database.
type Store struct {
	db   *sql.DB
	path string
	// ReadOnly is set when the file cannot be written, for example in a
	// coding agent's sandbox. Recall still works, but it is not recorded.
	ReadOnly bool
	now      func() time.Time
}

// DefaultPath is $AGENTBRAIN_DB, or brain.db in the user's state folder.
func DefaultPath(home string, getenv func(string) string) string {
	if p := getenv("AGENTBRAIN_DB"); p != "" {
		return p
	}
	state := getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "agentbrain", "brain.db")
}

// ErrNoStore means that nothing has been saved yet.
var ErrNoStore = errors.New("no database yet: it is created by the first learn, import-lessons or restore")

// Open opens the database. Only create makes a new one.
func Open(ctx context.Context, path string, create bool) (*Store, error) {
	return open(ctx, path, create, false)
}

// OpenReadOnly opens an existing database without requesting write access.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	return open(ctx, path, false, true)
}

func open(ctx context.Context, path string, create, readOnly bool) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, fmt.Errorf("%s: %w", path, ErrNoStore)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	s := &Store{now: time.Now, path: path, ReadOnly: readOnly}
	if !readOnly {
		flags := os.O_RDWR
		if create {
			flags |= os.O_CREATE
		}
		f, err := os.OpenFile(path, flags, 0o600)
		switch {
		case err == nil:
			f.Close()
		case !create && (errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EROFS)):
			s.ReadOnly = true
		default:
			return nil, err
		}
	}
	q := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(10000)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
	if s.ReadOnly {
		q.Set("mode", "ro")
		q.Set("_txlock", "deferred")
	}
	s.db, err = sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	s.db.SetMaxOpenConns(1)
	if create {
		err = s.tx(ctx, func(tx *sql.Tx) error {
			if err := checkVersion(ctx, tx); !errors.Is(err, ErrNoStore) {
				return err
			}
			_, err := tx.ExecContext(ctx, schema+fmt.Sprintf("PRAGMA user_version = %d;", schemaVersion))
			return err
		})
	} else {
		err = checkVersion(ctx, s.db)
	}
	if err != nil {
		s.db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func checkVersion(ctx context.Context, q querier) error {
	var v int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	switch {
	case v == schemaVersion:
		return nil
	case v != 0:
		return fmt.Errorf("schema version %d, but this agentbrain knows %d: install the matching version", v, schemaVersion)
	}
	return ErrNoStore
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) today() string { return s.now().Format("2006-01-02") }

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.transaction(ctx, false, fn)
}

func (s *Store) transaction(ctx context.Context, readOnly bool, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: readOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Entry is one thing learned.
type Entry struct {
	ID         int64      `json:"id"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Body       string     `json:"body"`
	Advice     string     `json:"advice,omitempty"`
	Topics     []string   `json:"topics,omitempty"`
	Everywhere bool       `json:"everywhere"`
	Used       int        `json:"used"`
	Wrong      int        `json:"wrong,omitempty"`
	Created    string     `json:"created"`
	Confirmed  string     `json:"confirmed"`
	Archived   string     `json:"archived,omitempty"`
	Evidence   []Evidence `json:"evidence"`
	Files      []File     `json:"files,omitempty"`
}

// Evidence says where and how an entry was learned or confirmed.
type Evidence struct {
	Repo   string `json:"repo"`
	Type   string `json:"type"`
	Ref    string `json:"ref,omitempty"`
	Note   string `json:"note,omitempty"`
	Date   string `json:"date"`
	Origin bool   `json:"origin,omitempty"`
}

// File is a file that an entry depends on, as it was when last confirmed.
type File struct {
	Repo   string `json:"repo"`
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// NotFoundError names an id that has no entry.
type NotFoundError struct{ ID int64 }

func (e *NotFoundError) Error() string { return fmt.Sprintf("no entry %d", e.ID) }

func get(ctx context.Context, q querier, id int64) (*Entry, error) {
	e := &Entry{ID: id}
	var topics string
	err := q.QueryRowContext(ctx, `SELECT kind, title, body, advice, topics, everywhere, used, wrong, created, confirmed, archived
		FROM entries WHERE id = ?`, id).Scan(&e.Kind, &e.Title, &e.Body, &e.Advice, &topics, &e.Everywhere, &e.Used, &e.Wrong, &e.Created, &e.Confirmed, &e.Archived)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &NotFoundError{id}
	}
	if err != nil {
		return nil, err
	}
	e.Topics = strings.Fields(topics)
	err = each(ctx, q, "SELECT repo, type, ref, note, date, origin FROM evidence WHERE entry_id = ? ORDER BY id", []any{id}, func(r *sql.Rows) error {
		var ev Evidence
		err := r.Scan(&ev.Repo, &ev.Type, &ev.Ref, &ev.Note, &ev.Date, &ev.Origin)
		e.Evidence = append(e.Evidence, ev)
		return err
	})
	if err != nil {
		return nil, err
	}
	err = each(ctx, q, "SELECT repo, path, digest FROM files WHERE entry_id = ? ORDER BY repo, path", []any{id}, func(r *sql.Rows) error {
		var f File
		err := r.Scan(&f.Repo, &f.Path, &f.Digest)
		e.Files = append(e.Files, f)
		return err
	})
	return e, err
}

// Get returns one entry with its evidence and files.
func (s *Store) Get(ctx context.Context, id int64) (*Entry, error) { return get(ctx, s.db, id) }

func each(ctx context.Context, q querier, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (e *Entry) repos() map[string]bool {
	out := map[string]bool{}
	for _, ev := range e.Evidence {
		if e.Kind == "lesson" || ev.Origin {
			out[ev.Repo] = true
		}
	}
	return out
}
