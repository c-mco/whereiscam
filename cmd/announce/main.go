// Command announce sends a one-off announcement email (a new feature, say)
// to whereis.cam's active email subscribers (the same people who get pub alerts). Run it from the app's folder
// on the server, where .env and data/whereiscam.db live.
//
//	go run ./cmd/announce                                  # dry run: who would get it
//	go run ./cmd/announce -mode preview -out /tmp/announce # write the HTML and text to look at
//	go run ./cmd/announce -mode test -to you@example.com   # one copy, subject starts [TEST]
//	go run ./cmd/announce -mode send -expect 8             # the real send
//
// The real send goes only to active subscribers, the same people who get pub
// alerts (a website signup is only active once its confirm link is clicked),
// and never to anyone already sent (or tried) for that campaign. -expect must
// match the number the dry run printed, so a surprise list size stops it.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"whereis.cam/internal/alerts"
	"whereis.cam/internal/config"
	"whereis.cam/internal/storage"
)

func main() {
	campaign := flag.String("campaign", "invite-cam-2026-12", "which announcement ("+strings.Join(alerts.AnnouncementNames(), ", ")+")")
	mode := flag.String("mode", "dry-run", "dry-run, preview, test or send")
	to := flag.String("to", "", "test mode: the one address to send to")
	out := flag.String("out", "announce-preview", "preview mode: folder to write the files to")
	expect := flag.Int("expect", -1, "send mode: how many recipients you expect (from the dry run)")
	subject := flag.String("subject", "", "override the subject line")
	flag.Parse()

	if err := run(*campaign, *mode, *to, *out, *subject, *expect); err != nil {
		fmt.Fprintln(os.Stderr, "announce:", err)
		os.Exit(1)
	}
}

func getenv(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func run(campaign, mode, to, out, subject string, expect int) error {
	_ = config.LoadEnvFile(".env")

	a, err := alerts.LoadAnnouncement(campaign)
	if err != nil {
		return err
	}
	baseURL := strings.TrimRight(getenv("BASE_URL", "https://whereis.cam"), "/")

	if mode == "preview" {
		// Preview needs no subscriber list, so it uses a throwaway database.
		tmp, err := os.MkdirTemp("", "announce-preview-db")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		pdb, err := storage.Open(filepath.Join(tmp, "preview.db"))
		if err != nil {
			return err
		}
		defer pdb.Close()
		svc, err := alerts.NewService(pdb, "", "", baseURL)
		if err != nil {
			return err
		}
		email, err := svc.Render(a, subject, baseURL+"/unsubscribe?token=PREVIEW")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(out, 0o755); err != nil {
			return err
		}
		for name, body := range map[string]string{campaign + ".html": email.HTML, campaign + ".txt": email.Text} {
			if err := os.WriteFile(filepath.Join(out, name), []byte(body), 0o644); err != nil {
				return err
			}
		}
		fmt.Printf("Subject: %s\nWrote %s/%s.html and .txt\n", email.Subject, out, campaign)
		return nil
	}

	db, err := storage.Open(getenv("DB_PATH", "data/whereiscam.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	svc, err := alerts.NewService(db, getenv("RESEND_API_KEY", ""), getenv("RESEND_FROM", ""), baseURL)
	if err != nil {
		return err
	}
	if subject == "" {
		subject = a.Subject
	}

	recipients, err := svc.AnnouncementRecipients(a)
	if err != nil {
		return err
	}
	sends, err := svc.AnnouncementSends(a)
	if err != nil {
		return err
	}

	switch mode {
	case "dry-run":
		fmt.Printf("Campaign %s, subject %q\n", campaign, subject)
		fmt.Printf("Already sent or tried: %d\n", len(sends))
		for _, s := range sends {
			line := "  " + s.Status + "  " + s.Email
			if s.Error != "" {
				line += "  (" + s.Error + ")"
			}
			fmt.Println(line)
		}
		fmt.Printf("Would send to %d active subscribers:\n", len(recipients))
		for _, r := range recipients {
			fmt.Println("  " + r.Email)
		}
		fmt.Printf("Nothing was sent. To send: go run ./cmd/announce -mode send -expect %d\n", len(recipients))
		return nil

	case "test":
		if to == "" {
			return fmt.Errorf("test mode needs -to with the one address to send to")
		}
		if err := svc.SendAnnouncementTest(a, subject, to); err != nil {
			return err
		}
		fmt.Printf("Sent one test copy to %s with subject %q. Nothing else was sent or recorded.\n", to, "[TEST] "+subject)
		return nil

	case "send":
		if expect < 0 {
			return fmt.Errorf("send mode needs -expect N, the recipient count from the dry run (%d right now)", len(recipients))
		}
		if expect != len(recipients) {
			return fmt.Errorf("-expect %d doesn't match the %d recipients right now; run the dry run again", expect, len(recipients))
		}
		if len(recipients) == 0 {
			fmt.Println("Nobody left to send to.")
			return nil
		}
		res, err := svc.SendAnnouncement(a, subject)
		fmt.Printf("Sent %d, failed %d.\n", res.Sent, res.Failed)
		if res.Failed > 0 {
			fmt.Println("Failed addresses stay recorded and won't be retried automatically (Resend may have sent them anyway). Check the Resend dashboard.")
		}
		return err
	}
	return fmt.Errorf("unknown mode %q: use dry-run, preview, test or send", mode)
}
