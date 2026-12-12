package storage

import (
	"path/filepath"
	"testing"
	"time"
)

func openInviteDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "invites.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestInviteLifecycle(t *testing.T) {
	db := openInviteDB(t)
	now := time.Now()
	inv, err := db.CreateInvite(Invite{Kind: "invite", Name: "Dave", PubName: "The Vic", When: "now", IP: "203.0.113.1", CreatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	if inv.ID == 0 || len(inv.Token) != 32 {
		t.Fatalf("invite = %+v", inv)
	}

	got, err := db.InviteByToken(inv.Token)
	if err != nil || got.Name != "Dave" || got.Replied() {
		t.Fatalf("by token: %+v %v", got, err)
	}
	if _, err := db.InviteByToken(""); err != ErrInviteNotFound {
		t.Errorf("empty token should not match: %v", err)
	}

	ok, err := db.ReplyToInvite(inv.ID, "cometome", "The Union", now)
	if err != nil || !ok {
		t.Fatalf("reply: %v %v", ok, err)
	}
	if ok, _ := db.ReplyToInvite(inv.ID, "no", "", now); ok {
		t.Error("an invite should only be answered once")
	}
	got, _ = db.InviteByID(inv.ID)
	if got.Reply != "cometome" || got.ReplyPub != "The Union" || got.RepliedAt.IsZero() {
		t.Errorf("after reply: %+v", got)
	}
}

func TestInviteCountsAndPrune(t *testing.T) {
	db := openInviteDB(t)
	now := time.Now()
	old := now.Add(-8 * 24 * time.Hour)
	for _, c := range []struct {
		ip string
		at time.Time
	}{{"a", now}, {"a", now.Add(-30 * time.Minute)}, {"b", now.Add(-2 * time.Hour)}, {"a", old}} {
		if _, err := db.CreateInvite(Invite{Kind: "invite", Name: "x", PubName: "p", When: "now", IP: c.ip, CreatedAt: c.at}); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := db.CountInvitesSince(now.Add(-time.Hour), "a"); n != 2 {
		t.Errorf("a in last hour = %d, want 2", n)
	}
	if n, _ := db.CountInvitesSince(now.Add(-24*time.Hour), ""); n != 3 {
		t.Errorf("all in last day = %d, want 3", n)
	}
	if n, _ := db.PruneInvites(now.Add(-7 * 24 * time.Hour)); n != 1 {
		t.Errorf("pruned %d, want 1", n)
	}
	list, _ := db.RecentInvites(10)
	if len(list) != 3 {
		t.Errorf("left %d, want 3", len(list))
	}
}

func TestInviteBlocks(t *testing.T) {
	db := openInviteDB(t)
	if db.InviteIPBlocked("203.0.113.7") {
		t.Fatal("nothing blocked yet")
	}
	if err := db.BlockInviteIP("203.0.113.7", time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = db.BlockInviteIP("203.0.113.7", time.Now()) // twice is fine
	if !db.InviteIPBlocked("203.0.113.7") || db.InviteIPBlocked("") {
		t.Error("block not recorded")
	}
}
