package storage

import (
	"database/sql"
	"errors"
	"time"
)

// Invite is a "come for a beer" invitation a visitor sent from the public page.
type Invite struct {
	ID        int64
	Token     string // secret the visitor's browser holds to check for a reply
	Kind      string // "invite" (Cam's not at a pub) or "lure" (he's at another one)
	Name      string
	PubName   string
	When      string // "now" or "later"
	Note      string
	IP        string
	CreatedAt time.Time
	// OnList says the pub was picked from Cam's locals rather than typed in.
	// Not stored: it's only used for the notification sent as it's made.
	OnList    bool
	Reply     string // "", "omw", "no" or "cometome"
	ReplyPub  string // the pub named in a "come to me" reply
	RepliedAt time.Time

	// Push subscription of the visitor's browser, if they asked to hear Cam's
	// answer. Used once, for that answer, and kept apart from pub alerts.
	PushEndpoint string
	PushP256DH   string
	PushAuth     string
}

// Replied reports whether Cam has answered the invite.
func (i Invite) Replied() bool { return i.Reply != "" }

// ErrInviteNotFound is returned when no invite matches.
var ErrInviteNotFound = errors.New("invite not found")

func (db *DB) migrateInvites() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS invites (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token TEXT UNIQUE NOT NULL,
		kind TEXT NOT NULL,
		name TEXT NOT NULL,
		pub_name TEXT NOT NULL,
		when_text TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		ip TEXT NOT NULL DEFAULT '',
		created_at DATETIME NOT NULL,
		reply TEXT NOT NULL DEFAULT '',
		reply_pub TEXT NOT NULL DEFAULT '',
		replied_at DATETIME,
		push_endpoint TEXT NOT NULL DEFAULT '',
		push_p256dh TEXT NOT NULL DEFAULT '',
		push_auth TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_invites_created_at ON invites(created_at);
	CREATE INDEX IF NOT EXISTS idx_invites_ip ON invites(ip, created_at);

	CREATE TABLE IF NOT EXISTS invite_blocks (
		ip TEXT PRIMARY KEY,
		created_at DATETIME NOT NULL
	);
	`)
	return err
}

const inviteColumns = `id, token, kind, name, pub_name, when_text, note, ip, created_at,
	reply, reply_pub, replied_at, push_endpoint, push_p256dh, push_auth`

func scanInvite(row interface{ Scan(...any) error }) (Invite, error) {
	var inv Invite
	var created string
	var replied sql.NullString
	err := row.Scan(&inv.ID, &inv.Token, &inv.Kind, &inv.Name, &inv.PubName, &inv.When, &inv.Note, &inv.IP,
		&created, &inv.Reply, &inv.ReplyPub, &replied, &inv.PushEndpoint, &inv.PushP256DH, &inv.PushAuth)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Invite{}, ErrInviteNotFound
		}
		return Invite{}, err
	}
	inv.CreatedAt, _ = parseFlexibleTime(created)
	if replied.Valid && replied.String != "" {
		inv.RepliedAt, _ = parseFlexibleTime(replied.String)
	}
	return inv, nil
}

// CreateInvite stores a new invite and fills in its ID and token.
func (db *DB) CreateInvite(inv Invite) (Invite, error) {
	inv.Token = generateToken()
	if inv.CreatedAt.IsZero() {
		inv.CreatedAt = time.Now()
	}
	res, err := db.conn.Exec(`INSERT INTO invites
		(token, kind, name, pub_name, when_text, note, ip, created_at, push_endpoint, push_p256dh, push_auth)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		inv.Token, inv.Kind, inv.Name, inv.PubName, inv.When, inv.Note, inv.IP,
		inv.CreatedAt.UTC().Format(time.RFC3339), inv.PushEndpoint, inv.PushP256DH, inv.PushAuth)
	if err != nil {
		return Invite{}, err
	}
	inv.ID, _ = res.LastInsertId()
	return inv, nil
}

// InviteByID looks up an invite for Cam's reply page.
func (db *DB) InviteByID(id int64) (Invite, error) {
	return scanInvite(db.conn.QueryRow("SELECT "+inviteColumns+" FROM invites WHERE id = ?", id))
}

// InviteByToken looks up an invite by the visitor's secret token.
func (db *DB) InviteByToken(token string) (Invite, error) {
	if token == "" {
		return Invite{}, ErrInviteNotFound
	}
	return scanInvite(db.conn.QueryRow("SELECT "+inviteColumns+" FROM invites WHERE token = ?", token))
}

// RecentInvites lists the newest invites first.
func (db *DB) RecentInvites(limit int) ([]Invite, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.conn.Query("SELECT "+inviteColumns+" FROM invites ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Invite
	for rows.Next() {
		inv, err := scanInvite(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, inv)
	}
	return list, rows.Err()
}

// ReplyToInvite records Cam's answer. It only answers an invite once, so a
// double tap can't send the visitor two different replies.
func (db *DB) ReplyToInvite(id int64, reply, replyPub string, now time.Time) (bool, error) {
	res, err := db.conn.Exec(`UPDATE invites SET reply = ?, reply_pub = ?, replied_at = ?
		WHERE id = ? AND reply = ''`, reply, replyPub, now.UTC().Format(time.RFC3339), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// SetInvitePush saves the browser to notify when Cam answers. It only saves
// while the invite is still waiting, and reports whether it did.
func (db *DB) SetInvitePush(id int64, endpoint, p256dh, auth string) (bool, error) {
	res, err := db.conn.Exec(`UPDATE invites SET push_endpoint = ?, push_p256dh = ?, push_auth = ?
		WHERE id = ? AND reply = ''`, endpoint, p256dh, auth, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// CountInvitesSince counts invites created at or after since. With a non-empty
// ip it only counts that sender's invites.
func (db *DB) CountInvitesSince(since time.Time, ip string) (int, error) {
	q := "SELECT COUNT(*) FROM invites WHERE created_at >= ?"
	args := []any{since.UTC().Format(time.RFC3339)}
	if ip != "" {
		q += " AND ip = ?"
		args = append(args, ip)
	}
	var n int
	err := db.conn.QueryRow(q, args...).Scan(&n)
	return n, err
}

// NthInviteSince returns the creation time of the sender's (n+1)th oldest
// invite at or after since (n counts from 0), so callers can work out when an
// hourly limit frees up again. ok is false when there's no such invite.
func (db *DB) NthInviteSince(since time.Time, ip string, n int) (t time.Time, ok bool, err error) {
	var created string
	err = db.conn.QueryRow(
		"SELECT created_at FROM invites WHERE created_at >= ? AND ip = ? ORDER BY created_at ASC LIMIT 1 OFFSET ?",
		since.UTC().Format(time.RFC3339), ip, n,
	).Scan(&created)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	t, err = time.Parse(time.RFC3339, created)
	return t, err == nil, err
}

// PruneInvites deletes invites created before cutoff, names, notes and IPs
// included.
func (db *DB) PruneInvites(cutoff time.Time) (int64, error) {
	res, err := db.conn.Exec("DELETE FROM invites WHERE created_at < ?", cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// BlockInviteIP stops further invites from an address.
func (db *DB) BlockInviteIP(ip string, now time.Time) error {
	if ip == "" {
		return nil
	}
	_, err := db.conn.Exec(`INSERT INTO invite_blocks (ip, created_at) VALUES (?, ?)
		ON CONFLICT(ip) DO NOTHING`, ip, now.UTC().Format(time.RFC3339))
	return err
}

// InviteIPBlocked reports whether an address has been blocked.
func (db *DB) InviteIPBlocked(ip string) bool {
	if ip == "" {
		return false
	}
	var n int
	_ = db.conn.QueryRow("SELECT COUNT(*) FROM invite_blocks WHERE ip = ?", ip).Scan(&n)
	return n > 0
}
