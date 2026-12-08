package workbench

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	_ "modernc.org/sqlite" // database/sql driver "sqlite", pure Go

	"github.com/one-vs/freehand-go/internal/home"
)

// The page's own preferences and drafts, in workbench.sqlite3 under the home
// directory: independent of the server's port, never part of a model's context.

var stateKeys = map[string]bool{
	"folded": true, "next": true, "theme": true, "sidebar": true, "drawer": true,
	"codeWrap": true, "wide": true, "noside": true,
}

const (
	stateValueLimit = 48_000_000
	stateTotalLimit = 96_000_000
)

type stateDB struct {
	mu   sync.Mutex
	db   *sql.DB
	path string
}

func (s *stateDB) open() (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := home.WorkbenchPath()
	if s.db != nil && s.path == path {
		return s.db, nil
	}
	if s.db != nil {
		_ = s.db.Close()
		s.db = nil
	}
	if err := os.MkdirAll(home.Dir(), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + strings.ReplaceAll(path, `\`, "/") +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		"CREATE TABLE IF NOT EXISTS ui (key TEXT PRIMARY KEY, value TEXT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS revisions (key TEXT, client TEXT, seq INTEGER, PRIMARY KEY (key, client))",
	} {
		if _, err := db.Exec(q); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	_ = os.Chmod(path, 0o600)
	s.db, s.path = db, path
	return db, nil
}

func (s *stateDB) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	err := s.db.Close()
	s.db = nil
	return err
}

func (s *stateDB) read() (map[string]string, error) {
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT key, value FROM ui")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

var errBadPatch = Fail(400, "Invalid UI state patch.")

// patch applies changes in one transaction. A value that is an object
// patches the named entries of the stored object (null removes one), so two
// tabs can save different drafts. With a client, a change older than the
// client's last seq for that key or entry is ignored.
func (s *stateDB) patch(raw any, client string, seq int) error {
	changes, ok := raw.(map[string]any)
	if !ok || len(changes) > 100 {
		return errBadPatch
	}
	db, err := s.open()
	if err != nil {
		return err
	}
	ctx := context.Background()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	newer := func(key string) (bool, error) {
		if client == "" {
			return true, nil
		}
		var old int64
		err := tx.QueryRow("SELECT seq FROM revisions WHERE key = ? AND client = ?", key, client).Scan(&old)
		if err == nil && old >= int64(seq) {
			return false, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		_, err = tx.Exec("INSERT OR REPLACE INTO revisions VALUES (?, ?, ?)", key, client, seq)
		return err == nil, err
	}
	// Keys in a stable order: the patch is one transaction, so order only
	// decides which error is reported.
	keys := make([]string, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	sortKeys(keys)
	for _, key := range keys {
		value := changes[key]
		if len(key) > 200 || !(strings.HasPrefix(key, "freehand.") || stateKeys[key]) {
			return Fail(400, "Unknown UI state key.")
		}
		if obj, ok := value.(map[string]any); ok {
			var old string
			err := tx.QueryRow("SELECT value FROM ui WHERE key = ?", key).Scan(&old)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			merged := "{}"
			if gjson.Valid(old) && gjson.Parse(old).IsObject() {
				merged = old
			}
			names := make([]string, 0, len(obj))
			for n := range obj {
				names = append(names, n)
			}
			sortKeys(names)
			for _, name := range names {
				ok, err := newer(key + "\x1f" + name)
				if err != nil {
					return err
				}
				if !ok {
					continue
				}
				path := gjson.Escape(name)
				if obj[name] == nil {
					merged, err = sjson.Delete(merged, path)
				} else {
					var item []byte
					item, err = json.Marshal(obj[name])
					if err == nil {
						merged, err = sjson.SetRaw(merged, path, string(item))
					}
				}
				if err != nil {
					return err
				}
			}
			value = pyJSON([]byte(merged))
		} else {
			ok, err := newer(key)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		}
		switch v := value.(type) {
		case nil:
			if _, err := tx.Exec("DELETE FROM ui WHERE key = ?", key); err != nil {
				return err
			}
		case string:
			if len(v) > stateValueLimit {
				return Fail(400, "UI state is too large or invalid.")
			}
			if _, err := tx.Exec("INSERT OR REPLACE INTO ui VALUES (?, ?)", key, v); err != nil {
				return err
			}
		default:
			return Fail(400, "UI state is too large or invalid.")
		}
	}
	var size int64
	if err := tx.QueryRow("SELECT COALESCE(SUM(length(CAST(value AS BLOB))), 0) FROM ui").Scan(&size); err != nil {
		return err
	}
	if size > stateTotalLimit {
		return Fail(400, "Saved drafts exceed 96 MB. Remove some attachments before saving more.")
	}
	return tx.Commit()
}

func sortKeys(s []string) { sort.Strings(s) }
