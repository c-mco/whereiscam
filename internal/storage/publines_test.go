package storage

import (
	"errors"
	"path/filepath"
	"testing"

	"whereis.cam/internal/pub"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestPubLinesSeededOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	lines, err := db.ListPubLines(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != len(pub.DefaultLines()) {
		t.Fatalf("seeded %d lines, want %d", len(lines), len(pub.DefaultLines()))
	}
	first := lines[0]
	if first.Text != pub.DefaultLines()[0].Text || first.Context != "general" || !first.Enabled || first.Source != "seed" || first.CreatedAt.IsZero() {
		t.Fatalf("first seeded line = %+v", first)
	}

	// Switch every seeded line off; reopening must not seed them again.
	for _, l := range lines {
		if _, err := db.SetPubLineEnabled(l.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	all, _ := db.ListPubLines(false)
	on, _ := db.ListPubLines(true)
	if len(all) != len(lines) || len(on) != 0 {
		t.Fatalf("after reopening: %d lines, %d on", len(all), len(on))
	}
}

func TestPubLinesAddEnableDisable(t *testing.T) {
	db := openTestDB(t)
	l, err := db.AddPubLine("A fresh one.", "melbourne-cup", "api")
	if err != nil {
		t.Fatal(err)
	}
	if !l.Enabled || l.Context != "melbourne-cup" || l.Source != "api" || l.ID == 0 {
		t.Fatalf("added %+v", l)
	}

	dup, err := db.AddPubLine("A fresh one.", "melbourne-cup", "api")
	if !errors.Is(err, ErrPubLineExists) || dup.ID != l.ID {
		t.Fatalf("duplicate: %+v, %v", dup, err)
	}
	// Same text, another context, is a different line.
	if _, err := db.AddPubLine("A fresh one.", "general", "api"); err != nil {
		t.Fatal(err)
	}

	off, err := db.SetPubLineEnabled(l.ID, false)
	if err != nil || off.Enabled {
		t.Fatalf("disable: %+v, %v", off, err)
	}
	on, err := db.ListPubLines(true)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range on {
		if x.ID == l.ID {
			t.Fatal("disabled line still listed as on")
		}
	}
	back, err := db.SetPubLineEnabled(l.ID, true)
	if err != nil || !back.Enabled {
		t.Fatalf("enable: %+v, %v", back, err)
	}

	if _, err := db.SetPubLineEnabled(999999, true); !errors.Is(err, ErrPubLineNotFound) {
		t.Fatalf("missing line: %v", err)
	}
	if _, err := db.GetPubLine(999999); !errors.Is(err, ErrPubLineNotFound) {
		t.Fatalf("missing line: %v", err)
	}
}

func TestPubLinesNeverDeleted(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.conn.Exec(`DELETE FROM pub_lines`); err == nil {
		t.Fatal("DELETE on pub_lines succeeded")
	}
	lines, _ := db.ListPubLines(false)
	if len(lines) != len(pub.DefaultLines()) {
		t.Fatalf("lines lost: %d left", len(lines))
	}
}

func TestPubLinesCapped(t *testing.T) {
	db := openTestDB(t)
	tx, err := db.conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := len(pub.DefaultLines()); i < MaxPubLines; i++ {
		if _, err := tx.Exec(`INSERT INTO pub_lines (text, context, enabled, source, created_at, updated_at) VALUES (?, 'general', 0, 'test', '2026-12-12T00:00:00Z', '2026-12-12T00:00:00Z')`, "filler "+string(rune('a'+i%26))+string(rune(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AddPubLine("One too many.", "general", "api"); !errors.Is(err, ErrPubLinesFull) {
		t.Fatalf("over the cap: %v", err)
	}
}
