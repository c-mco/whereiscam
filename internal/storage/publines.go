package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mattn/go-sqlite3"

	"whereis.cam/internal/pub"
)

// PubLine is one "not at a pub" line. Lines are never deleted: switching one
// off is the only way to retire it, and the database refuses a DELETE.
type PubLine struct {
	ID        int64     `json:"id"`
	Text      string    `json:"text"`
	Context   string    `json:"context"`
	Enabled   bool      `json:"enabled"`
	Source    string    `json:"source"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MaxPubLines caps how many lines, on or off, the table may hold.
const MaxPubLines = 2000

var (
	// ErrPubLineNotFound is returned when no line has the ID.
	ErrPubLineNotFound = errors.New("pub line not found")
	// ErrPubLineExists is returned when the same text is already there for
	// the same context.
	ErrPubLineExists = errors.New("that line is already there for that context")
	// ErrPubLinesFull is returned when the table holds MaxPubLines.
	ErrPubLinesFull = errors.New("too many pub lines")
)

func (db *DB) migratePubLines() error {
	var exists int
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'pub_lines'`).Scan(&exists); err != nil {
		return err
	}

	tx, err := db.conn.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`
	CREATE TABLE IF NOT EXISTS pub_lines (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		text TEXT NOT NULL,
		context TEXT NOT NULL DEFAULT 'general',
		enabled INTEGER NOT NULL DEFAULT 1,
		source TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		UNIQUE (text, context)
	);
	CREATE INDEX IF NOT EXISTS idx_pub_lines_enabled ON pub_lines(enabled);
	CREATE TRIGGER IF NOT EXISTS pub_lines_never_delete BEFORE DELETE ON pub_lines
	BEGIN
		SELECT RAISE(ABORT, 'pub lines are never deleted; switch them off instead');
	END;
	`); err != nil {
		return fmt.Errorf("create pub_lines: %w", err)
	}

	// Seed the built-in lines the first time the table appears.
	if exists == 0 {
		now := time.Now().UTC().Format(time.RFC3339)
		for _, l := range pub.DefaultLines() {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO pub_lines (text, context, enabled, source, created_at, updated_at) VALUES (?, ?, 1, 'seed', ?, ?)`,
				l.Text, l.Context, now, now); err != nil {
				return fmt.Errorf("seed pub_lines: %w", err)
			}
		}
	}
	return tx.Commit()
}

const pubLineColumns = `id, text, context, enabled, source, CAST(created_at AS TEXT), CAST(updated_at AS TEXT)`

func scanPubLine(row interface{ Scan(...any) error }) (PubLine, error) {
	var l PubLine
	var enabled int
	var created, updated string
	if err := row.Scan(&l.ID, &l.Text, &l.Context, &enabled, &l.Source, &created, &updated); err != nil {
		return PubLine{}, err
	}
	l.Enabled = enabled == 1
	l.CreatedAt, _ = parseFlexibleTime(created)
	l.UpdatedAt, _ = parseFlexibleTime(updated)
	return l, nil
}

// ListPubLines returns every line, or only the enabled ones, oldest first.
func (db *DB) ListPubLines(enabledOnly bool) ([]PubLine, error) {
	q := `SELECT ` + pubLineColumns + ` FROM pub_lines`
	if enabledOnly {
		q += ` WHERE enabled = 1`
	}
	rows, err := db.conn.Query(q + ` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PubLine
	for rows.Next() {
		l, err := scanPubLine(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// GetPubLine returns one line.
func (db *DB) GetPubLine(id int64) (PubLine, error) {
	l, err := scanPubLine(db.conn.QueryRow(`SELECT `+pubLineColumns+` FROM pub_lines WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return PubLine{}, ErrPubLineNotFound
	}
	return l, err
}

// AddPubLine stores a new, enabled line. text and context must already be
// checked and normalized (pub.CheckLineText, pub.ParseContext). When the
// same text is already there for the context, it returns that line and
// ErrPubLineExists.
func (db *DB) AddPubLine(text, context, source string) (PubLine, error) {
	var n int
	if err := db.conn.QueryRow(`SELECT COUNT(*) FROM pub_lines`).Scan(&n); err != nil {
		return PubLine{}, err
	}
	if n >= MaxPubLines {
		return PubLine{}, ErrPubLinesFull
	}
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := db.conn.Exec(`INSERT INTO pub_lines (text, context, enabled, source, created_at, updated_at) VALUES (?, ?, 1, ?, ?, ?)`,
		text, context, source, now, now)
	if err != nil {
		var se sqlite3.Error
		if errors.As(err, &se) && se.ExtendedCode == sqlite3.ErrConstraintUnique {
			existing, gerr := scanPubLine(db.conn.QueryRow(`SELECT `+pubLineColumns+` FROM pub_lines WHERE text = ? AND context = ?`, text, context))
			if gerr != nil {
				return PubLine{}, gerr
			}
			return existing, ErrPubLineExists
		}
		return PubLine{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return PubLine{}, err
	}
	return db.GetPubLine(id)
}

// SetPubLineEnabled switches a line on or off.
func (db *DB) SetPubLineEnabled(id int64, enabled bool) (PubLine, error) {
	v := 0
	if enabled {
		v = 1
	}
	res, err := db.conn.Exec(`UPDATE pub_lines SET enabled = ?, updated_at = ? WHERE id = ?`, v, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return PubLine{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PubLine{}, ErrPubLineNotFound
	}
	return db.GetPubLine(id)
}
