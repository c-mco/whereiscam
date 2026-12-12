package alerts

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	htmltemplate "html/template"
	"sort"
	"strings"
	texttemplate "text/template"

	"whereis.cam/internal/storage"
)

// One-off announcements to email subscribers, such as a new feature. They're
// sent by hand with cmd/announce, never by the server. Each campaign keeps a
// record of who it went to (storage.announcement_sends), so nobody gets the
// same announcement twice, even if a send is run again or stops halfway.

//go:embed announcements/*
var announcementFS embed.FS

// Announcement is one campaign's email.
type Announcement struct {
	Campaign  string // the key in the send record; never reuse one
	Subject   string
	Preheader string // the preview line mail apps show after the subject
	html      *htmltemplate.Template
	text      *texttemplate.Template
}

// announcements lists the campaigns that exist. The file name is the
// template under announcements/ (.html and .txt).
var announcements = map[string]struct{ file, subject, preheader string }{
	"invite-cam-2026-12": {
		file:      "invite-cam",
		subject:   "You can now invite Cam to the pub",
		preheader: "One button. One buzzing phone. One Cam, maybe.",
	},
}

// AnnouncementNames lists the campaigns that can be sent.
func AnnouncementNames() []string {
	var names []string
	for k := range announcements {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// LoadAnnouncement reads a campaign's templates.
func LoadAnnouncement(campaign string) (Announcement, error) {
	def, ok := announcements[campaign]
	if !ok {
		return Announcement{}, fmt.Errorf("no announcement called %q (have: %s)", campaign, strings.Join(AnnouncementNames(), ", "))
	}
	h, err := htmltemplate.ParseFS(announcementFS, "announcements/"+def.file+".html")
	if err != nil {
		return Announcement{}, err
	}
	t, err := texttemplate.ParseFS(announcementFS, "announcements/"+def.file+".txt")
	if err != nil {
		return Announcement{}, err
	}
	return Announcement{Campaign: campaign, Subject: def.subject, Preheader: def.preheader, html: h, text: t}, nil
}

type announcementData struct {
	Subject        string
	Preheader      string
	SiteURL        string
	UnsubscribeURL string
}

// RenderedEmail is an announcement filled in for one person.
type RenderedEmail struct {
	Subject string
	HTML    string
	Text    string
}

// Render fills in the announcement with this unsubscribe link.
func (s *Service) Render(a Announcement, subject, unsubscribeURL string) (RenderedEmail, error) {
	if subject == "" {
		subject = a.Subject
	}
	data := announcementData{
		Subject:        subject,
		Preheader:      a.Preheader,
		SiteURL:        strings.TrimRight(s.baseURL, "/"),
		UnsubscribeURL: unsubscribeURL,
	}
	var h, t bytes.Buffer
	if err := a.html.Execute(&h, data); err != nil {
		return RenderedEmail{}, err
	}
	if err := a.text.Execute(&t, data); err != nil {
		return RenderedEmail{}, err
	}
	return RenderedEmail{Subject: subject, HTML: h.String(), Text: t.String()}, nil
}

// AnnouncementRecipients is who a real send would go to right now: active
// subscribers (the same people who get pub alerts) who haven't been sent, or
// tried, this campaign.
func (s *Service) AnnouncementRecipients(a Announcement) ([]storage.Subscriber, error) {
	return s.db.AnnouncementRecipients(a.Campaign)
}

// SendAnnouncementTest sends one copy, marked as a test, to a single address.
// It isn't written to the send record, so it doesn't stop the real send
// reaching that address later. If the address is a subscriber, the
// unsubscribe link is theirs, so the test shows exactly what they'd get.
func (s *Service) SendAnnouncementTest(a Announcement, subject, to string) error {
	if s.resendAPIKey == "" {
		return fmt.Errorf("RESEND_API_KEY isn't set, so nothing can be sent")
	}
	to = storage.NormalizeEmail(to)
	if !storage.ValidEmail(to) {
		return fmt.Errorf("%q isn't an email address", to)
	}
	if subject == "" {
		subject = a.Subject
	}
	unsub := s.baseURL + "/unsubscribe"
	var headers map[string]string
	for _, sub := range s.ActiveSubscribers() {
		if storage.NormalizeEmail(sub.Email) == to {
			unsub = s.UnsubscribeURL(sub)
			headers = s.unsubscribeHeaders(sub)
			break
		}
	}
	email, err := s.Render(a, "[TEST] "+subject, unsub)
	if err != nil {
		return err
	}
	return s.sendOne(resendEmailRequest{
		From: s.fromEmail, To: []string{to}, Subject: email.Subject,
		HTML: email.HTML, Text: email.Text, Headers: headers,
	})
}

// SendAnnouncement sends the campaign to every active subscriber who
// hasn't had it. Each person is recorded as "sending" before their email goes
// to Resend and as "sent" or "failed" after, and anyone with a record is
// skipped, so running it again only reaches people who were never tried.
func (s *Service) SendAnnouncement(a Announcement, subject string) (AlertResult, error) {
	if s.resendAPIKey == "" {
		return AlertResult{}, fmt.Errorf("RESEND_API_KEY isn't set, so nothing can be sent")
	}
	if subject == "" {
		subject = a.Subject
	}
	recipients, err := s.db.AnnouncementRecipients(a.Campaign)
	if err != nil {
		return AlertResult{}, err
	}

	var result AlertResult
	for i := 0; i < len(recipients); i += resendBatchSize {
		end := i + resendBatchSize
		if end > len(recipients) {
			end = len(recipients)
		}
		claimed, err := s.db.ClaimAnnouncement(a.Campaign, recipients[i:end], s.now())
		if err != nil {
			return result, err
		}
		if len(claimed) == 0 {
			continue
		}

		emails := make([]resendEmailRequest, 0, len(claimed))
		addrs := make([]string, 0, len(claimed))
		for _, sub := range claimed {
			rendered, err := s.Render(a, subject, s.UnsubscribeURL(sub))
			if err != nil {
				_ = s.db.FinishAnnouncement(a.Campaign, []string{sub.Email}, storage.AnnouncementFailed, err.Error(), s.now())
				result.Failed++
				continue
			}
			emails = append(emails, resendEmailRequest{
				From: s.fromEmail, To: []string{sub.Email}, Subject: rendered.Subject,
				HTML: rendered.HTML, Text: rendered.Text, Headers: s.unsubscribeHeaders(sub),
			})
			addrs = append(addrs, sub.Email)
		}
		if len(emails) == 0 {
			continue
		}

		// The key depends on exactly who is in the batch, so a retry of the
		// same batch is free and a different batch is never mistaken for it.
		sum := sha256.Sum256([]byte(a.Campaign + "|" + strings.Join(addrs, ",")))
		key := "announce-" + hex.EncodeToString(sum[:12])
		if err := s.sendBatch(emails, key); err != nil {
			_ = s.db.FinishAnnouncement(a.Campaign, addrs, storage.AnnouncementFailed, err.Error(), s.now())
			result.Failed += len(addrs)
			continue
		}
		if err := s.db.FinishAnnouncement(a.Campaign, addrs, storage.AnnouncementSent, "", s.now()); err != nil {
			return result, err
		}
		result.Sent += len(addrs)
	}
	return result, nil
}

// AnnouncementSends is the campaign's send record.
func (s *Service) AnnouncementSends(a Announcement) ([]storage.AnnouncementSend, error) {
	return s.db.AnnouncementSends(a.Campaign)
}
