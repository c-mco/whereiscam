package storage

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"whereis.cam/internal/pub"
)

func TestCopyForPrereleaseKeepsVisitsDropsPeople(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "prod.db")
	dst := filepath.Join(dir, "prerelease", "whereiscam.db")

	prod, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	// Production keeps writing while the copy is taken.
	if _, _, err := prod.SubscribeEmail("someone@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := prod.SavePushSubscription("https://push.example/abc", "p", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := prod.CreateInvite(Invite{Token: "t", Kind: "invite", Name: "Sam", When: "now", IP: "203.0.113.9", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := prod.RecordHit("/", "203.0.113.9", "ua", ""); err != nil {
		t.Fatal(err)
	}
	if err := prod.RecordPubVisit("The Vic", time.Now()); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"vapid_private_key": "secret", "push_cooldowns": "{}", "override_mode": "none",
	} {
		if err := prod.SetSetting(k, v); err != nil {
			t.Fatal(err)
		}
	}
	defer prod.Close()

	if err := CopyForPrerelease(src, dst); err != nil {
		t.Fatalf("copy: %v", err)
	}

	// Production is untouched.
	if n, _ := prod.CountSubscribers(); n != 1 {
		t.Fatalf("production lost its subscriber: %d", n)
	}

	pr, err := Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	count := func(q string) int {
		var n int
		if err := pr.conn.QueryRow(q).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	for _, table := range []string{"subscribers", "push_subscriptions", "invites", "page_hits"} {
		if n := count("SELECT COUNT(*) FROM " + table); n != 0 {
			t.Errorf("%s still has %d rows in the pre-release copy", table, n)
		}
	}
	if n := count("SELECT COUNT(*) FROM pub_visits"); n != 1 {
		t.Errorf("pub_visits: want 1 row, got %d", n)
	}
	if n, want := count("SELECT COUNT(*) FROM pub_lines"), len(pub.DefaultLines()); n != want {
		t.Errorf("pub_lines: want %d rows, got %d", want, n)
	}
	if v, _ := pr.GetSetting("override_mode"); v != "none" {
		t.Errorf("override setting dropped: %q", v)
	}
	for _, k := range []string{"vapid_private_key", "push_cooldowns"} {
		if v, _ := pr.GetSetting(k); v != "" {
			t.Errorf("%s survived into pre-release: %q", k, v)
		}
	}
}

func TestCopyForPrereleaseRefusesToOverwriteSource(t *testing.T) {
	src := filepath.Join(t.TempDir(), "prod.db")
	db, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := CopyForPrerelease(src, src); err == nil {
		t.Fatal("copying the database onto itself should fail")
	}
}

func TestCopyForPrereleaseReplacesOldCopy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "prod.db")
	dst := filepath.Join(dir, "pr.db")
	prod, err := Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	if err := CopyForPrerelease(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := prod.RecordPubVisit("The Union", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := CopyForPrerelease(src, dst); err != nil {
		t.Fatalf("second copy: %v", err)
	}
	conn, err := sql.Open("sqlite3", dst)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var name string
	if err := conn.QueryRow("SELECT pub_name FROM pub_visits").Scan(&name); err != nil || name != "The Union" {
		t.Fatalf("second copy didn't pick up the new visit: %q %v", name, err)
	}
}

// Deploys run the new build's migrations while the previous build is still
// serving from the same database (and rollback runs the old build on a
// migrated database). That only works if migrations add things and never
// drop or rename them. Remove a column in two steps: stop using it in one
// deploy, drop it in a later one, and update this test when you do.
func TestMigrationsOnlyAdd(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	banned := []string{"DROP TABLE", "DROP COLUMN", "RENAME TO", "RENAME COLUMN", "DROP INDEX"}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := readFile(f)
		if err != nil {
			t.Fatal(err)
		}
		up := strings.ToUpper(src)
		for _, b := range banned {
			if strings.Contains(up, b) {
				t.Errorf("%s contains %q: migrations must only add tables, columns and indexes (see comment)", f, b)
			}
		}
	}
}

func readFile(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}
