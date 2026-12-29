// Package store keeps everything in one SQLite file. Documents are encrypted, versioned and
// protected against lost updates.
package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS docs(
  kind TEXT NOT NULL, id TEXT NOT NULL, parent TEXT NOT NULL DEFAULT '', pos REAL NOT NULL, rev INTEGER NOT NULL,
  at INTEGER NOT NULL, by TEXT NOT NULL, body BLOB NOT NULL, PRIMARY KEY(kind, id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS docs_parent ON docs(kind, parent, pos);
CREATE TABLE IF NOT EXISTS revisions(
  n INTEGER PRIMARY KEY, kind TEXT NOT NULL, id TEXT NOT NULL, rev INTEGER NOT NULL, at INTEGER NOT NULL, by TEXT NOT NULL, action TEXT NOT NULL,
  name TEXT NOT NULL, parent TEXT NOT NULL, body BLOB);
CREATE INDEX IF NOT EXISTS revisions_doc ON revisions(kind, id, n);
CREATE INDEX IF NOT EXISTS revisions_at ON revisions(at);
CREATE TABLE IF NOT EXISTS entries(
  n INTEGER PRIMARY KEY, kind TEXT NOT NULL, id TEXT NOT NULL, owner TEXT NOT NULL, at INTEGER NOT NULL, keep INTEGER NOT NULL DEFAULT 0, body BLOB NOT NULL, detail BLOB);
CREATE UNIQUE INDEX IF NOT EXISTS entries_id ON entries(kind, id);
CREATE INDEX IF NOT EXISTS entries_owner ON entries(kind, owner, n);
CREATE INDEX IF NOT EXISTS entries_at ON entries(kind, at);
CREATE TABLE IF NOT EXISTS users(id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE, role TEXT NOT NULL, hash TEXT NOT NULL, disabled INTEGER NOT NULL DEFAULT 0, at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS tokens(hash BLOB PRIMARY KEY, id TEXT NOT NULL, user_id TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, at INTEGER NOT NULL, used INTEGER NOT NULL, expires INTEGER NOT NULL);
`

type Store struct {
	db   *sql.DB
	aead cipher.AEAD
	Dir  string
	mu   sync.Mutex // one writer at a time
}

// Doc is a stored document. Rev grows by one with every change.
type Doc struct {
	Kind, ID, Parent string
	Rev              int64
	At               int64 // Unix milliseconds
	By               string
	Body             []byte
}

// ErrConflict means somebody else changed the document in the meantime.
type ErrConflict struct{ Current *Doc }

func (e *ErrConflict) Error() string {
	if e.Current == nil {
		return "It was deleted in the meantime"
	}
	return "It was changed by " + e.Current.By + " in the meantime"
}

var ErrNotFound = errors.New("not found")

func now() int64 { return time.Now().UnixMilli() }

// Open creates or opens the store. secret is optional; without it a key file is kept next to the data.
func Open(dir, secret string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "apistorm.db")
	key, err := loadKey(dir, secret, path)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// create the file first, so that it never exists with wider permissions
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	// busy_timeout comes first, because switching the journal mode already needs a lock
	db, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=cache_size(-8000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	s := &Store{db: db, aead: aead, Dir: dir}
	var check []byte
	switch err := db.QueryRow("SELECT v FROM meta WHERE k='check'").Scan(&check); {
	case errors.Is(err, sql.ErrNoRows):
		_, err = db.Exec("INSERT INTO meta VALUES('check', ?)", s.seal([]byte("ok"), "check"))
		if err != nil {
			db.Close()
			return nil, err
		}
	case err != nil:
		db.Close()
		return nil, err
	default:
		if _, err := s.open(check, "check"); err != nil {
			db.Close()
			return nil, errors.New("the data in " + dir + " was encrypted with another key. Restore secret.key or set the old APISTORM_SECRET_KEY")
		}
	}
	return s, nil
}

func loadKey(dir, secret, db string) ([]byte, error) {
	if secret != "" {
		if len(secret) < 16 {
			return nil, errors.New("APISTORM_SECRET_KEY must have at least 16 characters")
		}
		k := sha256.Sum256([]byte("apistorm:" + secret))
		return k[:], nil
	}
	path := filepath.Join(dir, "secret.key")
	raw, err := os.ReadFile(path)
	if err == nil {
		k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(k) != 32 {
			return nil, fmt.Errorf("%s is damaged", path)
		}
		return k, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	if st, err := os.Stat(db); err == nil && st.Size() > 0 {
		return nil, fmt.Errorf("%s is missing. The stored data cannot be read without it. Restore the file or set APISTORM_SECRET_KEY", path)
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	return k, os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(k)+"\n"), 0o600)
}

func (s *Store) Close() error { return s.db.Close() }

// seal binds the text to its place, so that encrypted values cannot be swapped.
func (s *Store) seal(b []byte, place string) []byte {
	if b == nil {
		return nil
	}
	nonce := make([]byte, s.aead.NonceSize(), s.aead.NonceSize()+len(b)+16)
	_, _ = rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, b, []byte(place))
}

func (s *Store) open(b []byte, place string) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(b) < n {
		return nil, errors.New("damaged record " + place)
	}
	out, err := s.aead.Open(nil, b[:n], b[n:], []byte(place))
	if err != nil {
		return nil, errors.New("cannot decrypt " + place)
	}
	return out, nil
}

func (s *Store) tx(fn func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

/* ------------------------------------------------------------- documents */

type row interface{ Scan(...any) error }

func (s *Store) scan(r row) (*Doc, error) {
	d := &Doc{}
	if err := r.Scan(&d.Kind, &d.ID, &d.Parent, &d.Rev, &d.At, &d.By, &d.Body); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var err error
	d.Body, err = s.open(d.Body, d.Kind+"/"+d.ID)
	return d, err
}

const docCols = "SELECT kind, id, parent, rev, at, by, body FROM docs WHERE "

func (s *Store) Get(kind, id string) (*Doc, error) {
	return s.scan(s.db.QueryRow(docCols+"kind=? AND id=?", kind, id))
}

// List returns the documents of a kind in their order. parent "*" means any.
func (s *Store) List(kind, parent string) ([]*Doc, error) {
	rows, err := s.db.Query(docCols+"kind=? AND (?='*' OR parent=?) ORDER BY pos, id", kind, parent, parent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Doc
	for rows.Next() {
		d, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

const keepRevisions = 50 // per document

type Put struct {
	Kind, ID, Parent, Name, By string
	Body                       []byte
	Rev                        int64  // the revision the change is based on; 0 skips the check
	After                      string // place a new document after this one
	Quiet                      bool   // do not record a revision (values that change by themselves)
}

// Put creates or replaces a document.
func (s *Store) Put(p Put) (*Doc, error) {
	docs, err := s.PutAll([]Put{p})
	if err != nil {
		return nil, err
	}
	return docs[0], nil
}

// PutAll stores several documents, or none of them if one fails.
func (s *Store) PutAll(ps []Put) ([]*Doc, error) {
	out := make([]*Doc, len(ps))
	err := s.tx(func(tx *sql.Tx) error {
		for i, p := range ps {
			d, err := s.put(tx, p)
			if err != nil {
				return err
			}
			out[i] = d
		}
		return nil
	})
	return out, err
}

func (s *Store) put(tx *sql.Tx, p Put) (*Doc, error) {
	cur, err := s.scan(tx.QueryRow(docCols+"kind=? AND id=?", p.Kind, p.ID))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if p.Rev > 0 && (cur == nil || cur.Rev != p.Rev) {
		return nil, &ErrConflict{cur}
	}
	d := &Doc{Kind: p.Kind, ID: p.ID, Parent: p.Parent, Rev: 1, At: now(), By: p.By, Body: p.Body}
	action := "created"
	if cur == nil {
		// a document that was deleted and comes back continues its numbering
		if err := tx.QueryRow("SELECT COALESCE(MAX(rev),0)+1 FROM revisions WHERE kind=? AND id=?", p.Kind, p.ID).Scan(&d.Rev); err != nil {
			return nil, err
		}
		pos, err := position(tx, p)
		if err != nil {
			return nil, err
		}
		if _, err = tx.Exec("INSERT INTO docs(kind,id,parent,pos,rev,at,by,body) VALUES(?,?,?,?,?,?,?,?)", d.Kind, d.ID, d.Parent, pos, d.Rev, d.At, d.By, s.seal(d.Body, d.Kind+"/"+d.ID)); err != nil {
			return nil, err
		}
	} else {
		if cur.Parent != p.Parent {
			return nil, fmt.Errorf("%s %s belongs to another parent", p.Kind, p.ID)
		}
		d.Rev, action = cur.Rev+1, "changed"
		if _, err = tx.Exec("UPDATE docs SET rev=?, at=?, by=?, body=? WHERE kind=? AND id=?", d.Rev, d.At, d.By, s.seal(d.Body, d.Kind+"/"+d.ID), d.Kind, d.ID); err != nil {
			return nil, err
		}
	}
	if p.Quiet {
		return d, nil
	}
	return d, s.record(tx, d, action, p.Name, p.By)
}

func position(tx *sql.Tx, p Put) (float64, error) {
	var after, next sql.NullFloat64
	if p.After != "" {
		if err := tx.QueryRow("SELECT pos FROM docs WHERE kind=? AND id=? AND parent=?", p.Kind, p.After, p.Parent).Scan(&after); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	if after.Valid {
		if err := tx.QueryRow("SELECT MIN(pos) FROM docs WHERE kind=? AND parent=? AND pos>?", p.Kind, p.Parent, after.Float64).Scan(&next); err != nil {
			return 0, err
		}
		if next.Valid {
			return (after.Float64 + next.Float64) / 2, nil
		}
		return after.Float64 + 1, nil
	}
	err := tx.QueryRow("SELECT MAX(pos) FROM docs WHERE kind=? AND parent=?", p.Kind, p.Parent).Scan(&next)
	return next.Float64 + 1, err
}

func (s *Store) record(tx *sql.Tx, d *Doc, action, name, by string) error {
	body := d.Body
	if _, err := tx.Exec("INSERT INTO revisions(kind,id,rev,at,by,action,name,parent,body) VALUES(?,?,?,?,?,?,?,?,?)",
		d.Kind, d.ID, d.Rev, now(), by, action, name, d.Parent, s.seal(body, "rev/"+d.Kind+"/"+d.ID)); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM revisions WHERE kind=? AND id=? AND n <= (SELECT n FROM revisions WHERE kind=? AND id=? ORDER BY n DESC LIMIT 1 OFFSET ?)", d.Kind, d.ID, d.Kind, d.ID, keepRevisions)
	return err
}

const deletedWith = "deleted with collection"

// Delete removes a document and the children of the given kind. Both can be restored from their history.
func (s *Store) Delete(kind, id, name, by, childKind string) error {
	return s.tx(func(tx *sql.Tx) error {
		d, err := s.scan(tx.QueryRow(docCols+"kind=? AND id=?", kind, id))
		if err != nil {
			return err
		}
		all := []*Doc{}
		if childKind != "" {
			rows, err := tx.Query(docCols+"kind=? AND parent=? ORDER BY pos", childKind, id)
			if err != nil {
				return err
			}
			for rows.Next() {
				c, err := s.scan(rows)
				if err != nil {
					rows.Close()
					return err
				}
				all = append(all, c)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		for _, x := range append(all, d) {
			label, action := name, "deleted"
			if x != d {
				label, action = "(in "+name+")", deletedWith
			}
			if _, err := tx.Exec("DELETE FROM docs WHERE kind=? AND id=?", x.Kind, x.ID); err != nil {
				return err
			}
			x.Rev++
			if err := s.record(tx, x, action, label, by); err != nil {
				return err
			}
		}
		return nil
	})
}

type Revision struct {
	N      int64  `json:"n"`
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Rev    int64  `json:"rev"`
	At     int64  `json:"at"`
	By     string `json:"by"`
	Action string `json:"action"`
	Name   string `json:"name"`
	Parent string `json:"parent,omitempty"`
	Body   []byte `json:"-"`
}

// Revisions lists changes, newest first. Empty kind or id means all.
func (s *Store) Revisions(kind, id string, limit int) ([]Revision, error) {
	rows, err := s.db.Query("SELECT n,kind,id,rev,at,by,action,name,parent FROM revisions WHERE (?='' OR kind=?) AND (?='' OR id=?) ORDER BY n DESC LIMIT ?", kind, kind, id, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Revision{}
	for rows.Next() {
		var r Revision
		if err := rows.Scan(&r.N, &r.Kind, &r.ID, &r.Rev, &r.At, &r.By, &r.Action, &r.Name, &r.Parent); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) Revision(n int64) (*Revision, error) {
	r := &Revision{}
	err := s.db.QueryRow("SELECT n,kind,id,rev,at,by,action,name,parent,body FROM revisions WHERE n=?", n).Scan(&r.N, &r.Kind, &r.ID, &r.Rev, &r.At, &r.By, &r.Action, &r.Name, &r.Parent, &r.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	r.Body, err = s.open(r.Body, "rev/"+r.Kind+"/"+r.ID)
	return r, err
}

/* ----------------------------------------------- entries: logs and results */

// Entry is something that accumulates and gets cleaned up: a history item, a run, a report.
// Body is the summary shown in lists; Detail is loaded on demand.
type Entry struct {
	Kind, ID, Owner string
	At              int64
	Keep            bool
	Body, Detail    []byte
}

func (s *Store) AddEntry(e Entry) error { return s.AddEntries([]Entry{e}) }

// AddEntries stores many entries at once, which is much faster than one by one.
func (s *Store) AddEntries(list []Entry) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, e := range list {
			if err := s.addEntry(tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) addEntry(tx *sql.Tx, e Entry) error {
	if e.At == 0 {
		e.At = now()
	}
	place := e.Kind + "/" + e.ID
	_, err := tx.Exec("INSERT INTO entries(kind,id,owner,at,keep,body,detail) VALUES(?,?,?,?,?,?,?) ON CONFLICT(kind,id) DO UPDATE SET keep=excluded.keep, body=excluded.body, detail=COALESCE(excluded.detail, detail)",
		e.Kind, e.ID, e.Owner, e.At, e.Keep, s.seal(e.Body, place), s.seal(e.Detail, place))
	return err
}

// CountByOwner says how many entries of a kind each owner has.
func (s *Store) CountByOwner(kind string) (map[string]int64, error) {
	rows, err := s.db.Query("SELECT owner, COUNT(*) FROM entries WHERE kind=? GROUP BY owner", kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// Entries lists newest first. Empty owner means everybody.
func (s *Store) Entries(kind, owner string, limit int) ([]Entry, error) {
	rows, err := s.db.Query("SELECT id, owner, at, keep, body FROM entries WHERE kind=? AND (?='' OR owner=?) ORDER BY at DESC, n DESC LIMIT ?", kind, owner, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		e := Entry{Kind: kind}
		if err := rows.Scan(&e.ID, &e.Owner, &e.At, &e.Keep, &e.Body); err != nil {
			return nil, err
		}
		if e.Body, err = s.open(e.Body, kind+"/"+e.ID); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Entry(kind, id string) (*Entry, error) {
	e := &Entry{Kind: kind, ID: id}
	err := s.db.QueryRow("SELECT owner, at, keep, body, detail FROM entries WHERE kind=? AND id=?", kind, id).Scan(&e.Owner, &e.At, &e.Keep, &e.Body, &e.Detail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if e.Body, err = s.open(e.Body, kind+"/"+id); err != nil {
		return nil, err
	}
	if e.Detail != nil {
		e.Detail, err = s.open(e.Detail, kind+"/"+id)
	}
	return e, err
}

func (s *Store) SetKeep(kind, id string, keep bool) error {
	res, err := s.db.Exec("UPDATE entries SET keep=? WHERE kind=? AND id=?", keep, kind, id)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
	}
	return err
}

// Prune selects entries to delete. Entries marked as kept stay, unless one is named by ID.
type Prune struct {
	Kind, Owner, ID string
	Before          int64 // older than this
	KeepNewest      int   // per owner
	All             bool
}

// DeleteEntries removes entries and reports how many. DryRun-style counting is done by CountEntries.
func (s *Store) DeleteEntries(p Prune) (int64, error) {
	q, args := p.where()
	if q == "" {
		return 0, nil
	}
	var n int64
	err := s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM entries WHERE "+q, args...)
		if err == nil {
			n, err = res.RowsAffected()
		}
		return err
	})
	return n, err
}

func (s *Store) CountEntries(p Prune) (n int64, err error) {
	q, args := p.where()
	if q == "" {
		return 0, nil
	}
	err = s.db.QueryRow("SELECT COUNT(*) FROM entries WHERE "+q, args...).Scan(&n)
	return n, err
}

func (p Prune) where() (string, []any) {
	q, args := "kind=? AND (?='' OR owner=?)", []any{p.Kind, p.Owner, p.Owner}
	switch {
	case p.ID != "":
		return q + " AND id=?", append(args, p.ID)
	case p.All:
		return q + " AND keep=0", args
	case p.Before > 0:
		return q + " AND keep=0 AND at<?", append(args, p.Before)
	case p.KeepNewest > 0:
		return q + " AND keep=0 AND n IN (SELECT n FROM (SELECT n, ROW_NUMBER() OVER (PARTITION BY owner ORDER BY n DESC) AS r FROM entries WHERE kind=?) WHERE r>?)", append(args, p.Kind, p.KeepNewest)
	}
	return "", nil
}

func (s *Store) DeleteRevisions(before int64) (n int64, err error) {
	err = s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM revisions WHERE at<?", before)
		if err == nil {
			n, err = res.RowsAffected()
		}
		return err
	})
	return n, err
}

func (s *Store) CountRevisions(before int64) (n int64, err error) {
	err = s.db.QueryRow("SELECT COUNT(*) FROM revisions WHERE at<?", before).Scan(&n)
	return n, err
}

type Usage struct {
	Kind   string `json:"kind"`
	Count  int64  `json:"count"`
	Bytes  int64  `json:"bytes"`
	Oldest int64  `json:"oldest"`
}

// Usage reports what takes up space.
func (s *Store) Usage() ([]Usage, int64, error) {
	rows, err := s.db.Query(`SELECT kind, COUNT(*), SUM(LENGTH(body)+COALESCE(LENGTH(detail),0)), MIN(at) FROM entries GROUP BY kind
		UNION ALL SELECT 'revisions', COUNT(*), COALESCE(SUM(LENGTH(body)),0), COALESCE(MIN(at),0) FROM revisions`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Usage{}
	for rows.Next() {
		var u Usage
		if err := rows.Scan(&u.Kind, &u.Count, &u.Bytes, &u.Oldest); err != nil {
			return nil, 0, err
		}
		out = append(out, u)
	}
	var size int64
	for _, f := range []string{"apistorm.db", "apistorm.db-wal"} {
		if st, err := os.Stat(filepath.Join(s.Dir, f)); err == nil {
			size += st.Size()
		}
	}
	return out, size, rows.Err()
}

// Compact returns the space of deleted entries to the file system.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec("PRAGMA incremental_vacuum"); err != nil {
		return err
	}
	_, err := s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// DeletedWith finds the children that were deleted together with a document, so that both can be restored.
func (s *Store) DeletedWith(r *Revision) ([]int64, error) {
	rows, err := s.db.Query(`SELECT n FROM revisions WHERE parent=?1 AND action=?3 AND n<?2
		AND n > (SELECT COALESCE(MAX(n),0) FROM revisions WHERE n<?2 AND NOT (parent=?1 AND action=?3)) ORDER BY n`, r.ID, r.N, deletedWith)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Reown hands the entries of one owner to another. It is used when the first login is created.
func (s *Store) Reown(from, to string) error {
	return s.tx(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE entries SET owner=? WHERE owner=?", to, from)
		return err
	})
}
