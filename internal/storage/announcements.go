package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// Announcement send states. A row is written as "sending" before the email
// goes to Resend, so a crash mid-send can never lead to a second copy: anyone
// with a row of any state is skipped next time.
const (
	AnnouncementSending = "sending"
	AnnouncementSent    = "sent"
	AnnouncementFailed  = "failed"
)

func (db *DB) migrateAnnouncements() error {
	_, err := db.conn.Exec(`
	CREATE TABLE IF NOT EXISTS announcement_sends (
		campaign TEXT NOT NULL,
		email TEXT NOT NULL,
		subscriber_id INTEGER,
		status TEXT NOT NULL,
		claimed_at DATETIME NOT NULL,
		finished_at DATETIME,
		error TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (campaign, email)
	);
	`)
	return err
}

// ConfirmedSubscribers returns active email subscribers who confirmed their
// address (or were added from the dashboard, which counts as confirmed).
func (db *DB) ConfirmedSubscribers() ([]Subscriber, error) {
	rows, err := db.conn.Query("SELECT id, email, token, CAST(created_at AS TEXT), active FROM subscribers WHERE active = 1 AND confirmed_at IS NOT NULL ORDER BY id ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []Subscriber
	for rows.Next() {
		var s Subscriber
		var rawCreated string
		if err := rows.Scan(&s.ID, &s.Email, &s.Token, &rawCreated, &s.Active); err != nil {
			return nil, err
		}
		s.CreatedAt, _ = parseFlexibleTime(rawCreated)
		list = append(list, s)
	}
	return list, rows.Err()
}

// AnnouncementRecipients is everyone confirmed who has no row for this
// campaign yet, in any state.
func (db *DB) AnnouncementRecipients(campaign string) ([]Subscriber, error) {
	all, err := db.ConfirmedSubscribers()
	if err != nil {
		return nil, err
	}
	done, err := db.announcementEmails(campaign)
	if err != nil {
		return nil, err
	}
	var out []Subscriber
	for _, s := range all {
		if !done[NormalizeEmail(s.Email)] {
			out = append(out, s)
		}
	}
	return out, nil
}

func (db *DB) announcementEmails(campaign string) (map[string]bool, error) {
	rows, err := db.conn.Query("SELECT email FROM announcement_sends WHERE campaign = ?", campaign)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	done := map[string]bool{}
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, err
		}
		done[e] = true
	}
	return done, rows.Err()
}

// ClaimAnnouncement records these subscribers as "sending" for the campaign
// and returns the ones it claimed. Anyone who already has a row is left out,
// so two runs at once can't both send to the same person.
func (db *DB) ClaimAnnouncement(campaign string, subs []Subscriber, now time.Time) ([]Subscriber, error) {
	tx, err := db.conn.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var claimed []Subscriber
	for _, s := range subs {
		res, err := tx.Exec(
			"INSERT OR IGNORE INTO announcement_sends (campaign, email, subscriber_id, status, claimed_at) VALUES (?, ?, ?, ?, ?)",
			campaign, NormalizeEmail(s.Email), s.ID, AnnouncementSending, now.Format(time.RFC3339),
		)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			claimed = append(claimed, s)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

// FinishAnnouncement marks claimed rows as sent or failed. A failed row stays,
// so a re-run doesn't try again: Resend may have sent it anyway.
func (db *DB) FinishAnnouncement(campaign string, emails []string, status, errText string, now time.Time) error {
	if status != AnnouncementSent && status != AnnouncementFailed {
		return fmt.Errorf("unknown announcement status %q", status)
	}
	for _, e := range emails {
		if _, err := db.conn.Exec(
			"UPDATE announcement_sends SET status = ?, finished_at = ?, error = ? WHERE campaign = ? AND email = ?",
			status, now.Format(time.RFC3339), errText, campaign, NormalizeEmail(e),
		); err != nil {
			return err
		}
	}
	return nil
}

// AnnouncementSend is one row of a campaign's send record.
type AnnouncementSend struct {
	Email  string
	Status string
	Error  string
}

// AnnouncementSends lists a campaign's send record, oldest first.
func (db *DB) AnnouncementSends(campaign string) ([]AnnouncementSend, error) {
	rows, err := db.conn.Query("SELECT email, status, error FROM announcement_sends WHERE campaign = ? ORDER BY claimed_at, email", campaign)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AnnouncementSend
	for rows.Next() {
		var a AnnouncementSend
		var errText sql.NullString
		if err := rows.Scan(&a.Email, &a.Status, &errText); err != nil {
			return nil, err
		}
		a.Error = strings.TrimSpace(errText.String)
		out = append(out, a)
	}
	return out, rows.Err()
}
