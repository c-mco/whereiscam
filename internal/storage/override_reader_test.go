package storage

import (
	"path/filepath"
	"testing"
)

func TestOverrideReaderFollowsProductionLive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prod.db")
	prod, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()

	r, err := OpenOverrideReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if st, err := r.Read(); err != nil || st.Mode != "none" {
		t.Fatalf("fresh database: got %+v, %v; want mode none", st, err)
	}

	// Production switches stealth on after pre-release has started.
	if err := prod.SetOverrideState(OverrideState{Mode: "secret_pint_stealth"}); err != nil {
		t.Fatal(err)
	}
	if st, err := r.Read(); err != nil || st.Mode != "secret_pint_stealth" {
		t.Fatalf("after production's change: got %+v, %v; want stealth", st, err)
	}

	if err := prod.SetOverrideState(OverrideState{Mode: "manual_pub", PubName: "The Vic", ArrivedAt: "7:05 PM AEDT"}); err != nil {
		t.Fatal(err)
	}
	st, err := r.Read()
	if err != nil || st.Mode != "manual_pub" || st.PubName != "The Vic" || st.ArrivedAt != "7:05 PM AEDT" {
		t.Fatalf("manual pub: got %+v, %v", st, err)
	}
}

func TestOverrideReaderNeverWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prod.db")
	prod, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	r, err := OpenOverrideReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.conn.Exec(`INSERT INTO app_settings (key, value) VALUES ('x', 'y')`); err == nil {
		t.Fatal("the override reader could write to production's database")
	}
}

func TestOverrideReaderMissingDatabase(t *testing.T) {
	if _, err := OpenOverrideReader(filepath.Join(t.TempDir(), "nope.db")); err == nil {
		t.Fatal("expected an error for a missing production database")
	}
}
