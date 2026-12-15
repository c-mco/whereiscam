package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// prereleaseKeepTables are the only tables whose rows survive into the
// pre-release copy. Every other table is emptied, including tables added
// later, so a new table holding people's details never leaks into
// pre-release by accident.
var prereleaseKeepTables = map[string]bool{
	"pub_visits":   true, // the locals board order
	"app_settings": true, // trimmed to prereleaseKeepSettings below
	// The not-at-a-pub lines: nobody's details, the same page as production,
	// and the table refuses DELETE anyway.
	"pub_lines": true,
}

// prereleaseKeepSettings are the app_settings keys pre-release keeps (the
// dashboard's manual pub override, so the page looks like production). Push
// keys, alert cooldowns and the invite signing key are dropped.
const prereleaseKeepSettings = "override_%"

// CopyForPrerelease makes the database for pr.whereis.cam from production's:
// a consistent snapshot of src (safe while production is writing to it), the
// new build's migrations applied (so a migration that fails here never
// reaches production), and everything about subscribers and visitors removed.
// It writes to dst atomically; dst must not be open by a running process.
func CopyForPrerelease(src, dst string) error {
	if same, _ := samePath(src, dst); same {
		return fmt.Errorf("refusing to copy %s onto itself", src)
	}
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("production database: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".new"
	for _, p := range []string{tmp, tmp + "-wal", tmp + "-shm"} {
		_ = os.Remove(p)
	}

	srcConn, err := sql.Open("sqlite3", "file:"+src+"?mode=ro")
	if err != nil {
		return err
	}
	_, err = srcConn.Exec("VACUUM INTO ?", tmp)
	srcConn.Close()
	if err != nil {
		return fmt.Errorf("snapshot of production: %w", err)
	}

	db, err := Open(tmp) // runs this build's migrations
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("migrations on the copy: %w", err)
	}
	if err := db.scrubForPrerelease(); err != nil {
		db.Close()
		os.Remove(tmp)
		return err
	}
	// Fold the WAL back in so the copy is one self-contained file.
	_, _ = db.conn.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	if err := db.Close(); err != nil {
		return err
	}
	for _, p := range []string{dst + "-wal", dst + "-shm", tmp + "-wal", tmp + "-shm"} {
		_ = os.Remove(p)
	}
	return os.Rename(tmp, dst)
}

func (db *DB) scrubForPrerelease() error {
	rows, err := db.conn.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, t := range tables {
		if prereleaseKeepTables[t] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM "` + strings.ReplaceAll(t, `"`, `""`) + `"`); err != nil {
			return fmt.Errorf("emptying %s: %w", t, err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM app_settings WHERE key NOT LIKE ?`, prereleaseKeepSettings); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	_, err = db.conn.Exec("VACUUM")
	return err
}

func samePath(a, b string) (bool, error) {
	aa, err := filepath.Abs(a)
	if err != nil {
		return false, err
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		return false, err
	}
	return filepath.Clean(aa) == filepath.Clean(bb), nil
}

// OverrideReader reads the dashboard override from another copy's database
// without writing to it: pre-release uses it to follow production's secret
// pint and manual pub modes live.
type OverrideReader struct {
	conn *sql.DB
}

// OpenOverrideReader opens path read-only. No migrations run, so it never
// changes the file.
func OpenOverrideReader(path string) (*OverrideReader, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("production database: %w", err)
	}
	conn, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	return &OverrideReader{conn: conn}, nil
}

// Read returns the override as production's dashboard set it. Unlike
// DB.GetOverrideState it reports a failed read, so the caller can hide Cam
// rather than guess.
func (r *OverrideReader) Read() (OverrideState, error) {
	rows, err := r.conn.Query(`SELECT key, value FROM app_settings WHERE key IN
		('override_mode', 'override_pub_name', 'override_pub_address', 'override_arrived_at', 'override_updated_at')`)
	if err != nil {
		return OverrideState{}, err
	}
	defer rows.Close()
	vals := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return OverrideState{}, err
		}
		vals[k] = v
	}
	if err := rows.Err(); err != nil {
		return OverrideState{}, err
	}
	st := OverrideState{
		Mode:       vals["override_mode"],
		PubName:    vals["override_pub_name"],
		PubAddress: vals["override_pub_address"],
		ArrivedAt:  vals["override_arrived_at"],
	}
	if st.Mode == "" {
		st.Mode = "none"
	}
	if t, err := time.Parse(time.RFC3339, vals["override_updated_at"]); err == nil {
		st.UpdatedAt = t
	}
	return st, nil
}

// Close closes the read-only connection.
func (r *OverrideReader) Close() error { return r.conn.Close() }
