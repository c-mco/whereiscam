# 🍺 whereis.cam

Find out which pub Cam is at in real time, powered by Home Assistant.

If Cam is at a pub, the website announces the venue, physical street address, time of first pour, and provides an instant app chooser for turn-by-turn directions. If he's not at a pub, it lets mates know: **"Cam's not at a pub. Weird."**

Styled as **1970s supergraphics meets the Aussie front bar** — gold, orange, burnt orange and avocado stripes that loop out of a beer coaster, mission brown boards, an olive locals board, a dotted pub-carpet background, and 100% emoji-free custom retro vector iconography.

---

## Features

- 📍 **Home Assistant Integration**: Connects directly to a Home Assistant instance via REST API with in-memory TTL caching.
- 🍻 **Pub Zones**: `PUB_ZONES` lists the Home Assistant zones that count as pubs, and nothing else is shown. Left unset, it guesses from drink/glass icons, pub/brewery keywords and zone radii, which also publishes any other zone that happens to match.
- 🏛️ **1970s Supergraphic Pub Aesthetic**:
  - Four-stripe supergraphics that run out of a ringed beer coaster, chunky rounded panels and a pub carpet background.
  - **100% Emoji-Free**: Every icon is a custom retro SVG.
  - **Embedded SVG Sprite Sheet**: All vector icons are inlined directly in the HTML payload — **0 HTTP network hops, 0ms pop-in delay**.
  - **Self-Hosted Typography**: Zero third-party font calls (`Calistoga` and `Josefin Sans` served locally as WOFF2).
  - **WCAG AA Compliant**: All text and button contrasts exceed 4.5:1.
- 🗺️ **Physical Street Addresses & Universal App Chooser**:
  - Displays real physical street addresses for venues.
  - Tapping any address opens a universal action modal allowing users to choose their preferred navigation app:
    - 🍏 **Apple Maps** (native deep link)
    - 🗺️ **Google Maps** (turn-by-turn routing)
    - 🚇 **Citymapper** (transit routing)
    - 📋 **Copy Address** (1-tap clipboard copy for rideshares or messages)
- 🔔 **Direct Browser & Phone Notifications (PWA)**:
  - Standard **Web Push Protocol (RFC 8291/8292)** with server-side **VAPID ECDSA encryption**.
  - Installable as a standalone PWA on iOS (Add to Home Screen) and Android.
  - Background Service Worker (`/sw.js`) presents lock-screen notifications even when the browser tab is closed.
  - 1-tap activation right from the site.
- ✉️ **Real-Time Email Alerts (Resend API)**:
  - Friends can subscribe with their email to get notified when Cam hits the pub.
  - Welcome confirmation email sent instantly upon signup.
  - **Absolute Clock-Time Arrivals**: Displays exact Melbourne time (`🕒 First pot poured at 6:42 PM AEDT`) so timestamps never become stale in inboxes.
  - **Single-Click Unsubscribe**: Fully tokenized 1-click unsubscribe links and native RFC `List-Unsubscribe` headers.
  - **3-Hour Anti-Spam Debounce Cooldown**: Prevents alert fatigue per pub visit.
- 🍺 **Shout Cam a Beer (Invites)**:
  - When Cam's not at a pub, mates can invite him to one of his locals (or somewhere else), now or later today, with an optional note. When he's already at a pub, the button becomes **"Lure Cam to another pub"**.
  - The invite buzzes Cam's phone through a Home Assistant notify service (`INVITE_NOTIFY_SERVICE`). Tapping it opens `/dashboard/invites/{id}`, where he answers **On my way**, **Not tonight** or **Come to me instead** (only offered while the site is already showing his pub).
  - The notification has the same answers as buttons, so Cam can reply without opening anything. A tap fires Home Assistant's `mobile_app_notification_action` event, which the app hears over HA's websocket API using the same `HASS_TOKEN`; no automation or webhook is needed. Each button's id carries an HMAC (key kept in the database), so an event can only give the answer that button was made for. Once he answers, from the phone or the dashboard, the notification is swapped for a quiet one saying what he sent.
  - The visitor sees his answer on the page they sent it from. No email goes to anyone. The card drops back to the invite button once it stops being true: **On my way** once he's at that pub, **Come to me instead** once the page stops showing him there (after the 10-minute leave grace, or straight away in secret-pint mode or at another pub), and every card, waiting or answered, at 5 AM Melbourne time when the night's over.
  - Safeguards: 2 invites an hour per sender, 10 a day overall, a honeypot field, no links, template braces stripped (Home Assistant renders notification text), a Block button per sender, and invites deleted after 7 days. A sender who has used their 2 sees "try again in N minutes" in place of the button, and the whole button gives way to a booked-out line at 10. The button hides in cheeky secret-pint mode and when Home Assistant is offline, but a waiting answer card stays.
  - Hearing back: after sending, the visitor can tap **Notify me when he answers** to get one web push with his answer. It's opt-in (an existing alerts subscription is no longer used on its own), tied to that one invite, and never joins the pub alerts list.
- ⏱️ **Background Autonomous Poller**:
  - Server-side 30s background ticker polls Home Assistant transitions independently of web traffic.
  - Strict alert isolation: `?mock=pub` preview requests are 100% isolated and never trigger subscriber alerts.
- 🍺 **Cam's Command Saloon (Dashboard & Control Deck)**:
  - Accessible via `/dashboard` with password protection (`ADMIN_PASSWORD`; password login is disabled when unset). Authelia's `Remote-User` header is only honoured from proxies listed in `TRUSTED_PROXIES`, only on the `DASHBOARD_URL` host when that differs from `BASE_URL`, and only with the matching `X-Proxy-Auth` header when `PROXY_AUTH_SECRET` is set.
  - **Traffic & Page Hit Analytics**: Live hit counter (All Time, Today, 7 Days), unique visitor networks, top pages breakdown, and recent hit logs. Visitor addresses are cut to their network (/24 or /48), referrers to their site, and hits are kept for 30 days.
  - **Subscriber Management**: View and deactivate email subscribers and monitor active Web Push endpoints.
  - **Two Secret Pint Modes**:
    - 🤫 **Stealth Mode**: Freezes radar to appear completely off-duty ("Cam's not at a pub"), suppressing background alerts and location updates.
    - 🤫🍺 **Cheeky Mystery Mode**: Shows Cam is having a pint, but explicitly informs visitors: *"Cam's at a pub but not telling where! Sworn to secrecy."* Coordinates remain concealed.
  - **Manual Pub Override**: Set an arbitrary or tracked pub location manually (with arrival time and optional subscriber broadcast).
  - **Developer Tools**: Send safe test alert emails and inspect raw Home Assistant sensor states.

---

## Project Structure

```text
whereiscam/
├── cmd/
│   └── api/
│       ├── main.go               # Server entry point, background poller
│       └── main_test.go          # End-to-end integration tests
├── internal/
│   ├── alerts/                   # Email alerts (Resend API) & Web Push (VAPID)
│   │   ├── alerts.go             # Subscriber manager, templates, cooldown
│   │   ├── alerts_test.go
│   │   ├── push.go               # VAPID keygen, push subscriptions, broadcast
│   │   └── push_test.go
│   ├── config/                   # Configuration loader (.env & env vars)
│   ├── homeassistant/            # HA REST client with in-memory caching
│   ├── pub/                      # Pub detector, address resolver, directions
│   ├── handlers/                 # Web, status API, alerts, push, sw.js
│   └── middleware/               # Logging, panic recovery, security headers
├── web/
│   ├── embed.go                  # embed.FS for templates, static assets, fonts
│   ├── templates/
│   │   └── index.html            # Public page with embedded SVG sprite
│   └── static/
│       ├── fonts/                # Self-hosted Calistoga & Josefin Sans WOFF2
│       ├── manifest.json         # Standalone PWA web manifest
│       ├── sw.js                 # Service Worker for push & offline caching
│       ├── home.css              # Public page styles (70s supergraphics)
│       └── style.css             # Dashboard and login styles (saloon theme)
├── data/                         # SQLite database (whereiscam.db) & backups (.gitignored)
├── Makefile
└── README.md
```

---

## API & Endpoints

The public API is documented at [whereis.cam/api](https://whereis.cam/api) (`web/templates/api.html`; a test fails if a `/api/status` field goes undocumented).

| Endpoint | Method | Description |
| :--- | :--- | :--- |
| `/` | `GET` | Responsive 70s supergraphic web interface |
| `/api` | `GET` | Public API docs (the footer's "JSON API" link) |
| `/api/status` | `GET` | Live JSON status, readable cross-origin (`?fresh=1` forces a new read, at most once every 5s site-wide) |
| `/api/alerts/subscribe` | `POST` | Subscribe email for pub arrival alerts |
| `/unsubscribe?token=...` | `GET` | 1-click tokenized unsubscription page |
| `/api/push/vapid-public-key`| `GET` | Fetch VAPID public key for browser push |
| `/api/push/subscribe` | `POST` | Register browser push subscription endpoint |
| `/api/push/unsubscribe` | `POST` | Deactivate browser push subscription endpoint |
| `/api/invite` | `POST` | Send Cam a beer invite (JSON) |
| `/api/invite/{token}` | `GET` | Check whether Cam has answered an invite |
| `/api/invite/{token}/notify` | `POST` | Ask for a push notification with Cam's answer to that invite (JSON push subscription) |
| `/dashboard/invites` | `GET` | Cam's invite list and reply page (login required) |
| `/sw.js` | `GET` | PWA Service Worker script |
| `/manifest.json` | `GET` | Web App Manifest |
| `/health` | `GET` | Health check (`{"status":"ok"}`) |

---

## Configuration

Set your configuration in `.env` (or via environment variables):

```env
# Home Assistant REST API
HASS_URL=https://homeAssistant.example.com
HASS_TOKEN=your_long_lived_access_token_here
PERSON_ENTITY=person.name

# HTTP Server
PORT=8080
CACHE_TTL_SECONDS=15

# Storage (SQLite)
DB_PATH=data/whereiscam.db

# Email Alerts (Resend)
RESEND_API_KEY=re_...
RESEND_FROM=alerts@whereis.cam
BASE_URL=https://whereis.cam

# Beer invites (optional; empty hides the button)
INVITE_NOTIFY_SERVICE=notify.mobile_app_cams_iphone
DASHBOARD_URL=https://whereis.itspartyti.me   # where invite notifications link to; defaults to BASE_URL
```

---

## Development & Usage

### Run Tests
```bash
make test
```

### Build & Run Locally
```bash
make build
./bin/whereiscam
```

### Visual Regression Tests
```bash
npm --prefix /Users/cam/stewart/ui-tests test
```

### One-off announcement emails
`cmd/announce` emails a one-off announcement (like a new feature) to active email subscribers (the same people who get pub alerts). The email lives in `internal/alerts/announcements/` (HTML and plain text) and is listed in `announcements` in `internal/alerts/announce.go`. Run it on stewart from `~/whereis.cam`, where `.env` and the database are:

```bash
go run ./cmd/announce                                   # dry run: lists who would get it, sends nothing
go run ./cmd/announce -mode preview -out /tmp/announce  # writes the HTML and text to look at
go run ./cmd/announce -mode test -to you@example.com    # one copy to one address, subject starts [TEST]
go run ./cmd/announce -mode send -expect 8              # the real send; 8 = the dry run's count
```

The real send only reaches active subscribers, the same people who get pub alerts (a website signup is only active once its confirm link is clicked). Everyone is recorded in `announcement_sends` before their email goes out, and anyone with a record is skipped, so running it twice never sends anyone a second copy. A failed address stays recorded and isn't retried automatically, because Resend may have sent it anyway.
