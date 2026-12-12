package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
