# Contributing to whereis.cam

Welcome! This document covers everything you need to know to develop, test, and contribute to **whereis.cam**.

---

## 🧭 Core Philosophy & Rules

1. **Zero External Dependencies**
   - We use **pure Go standard library** (`net/http`, `html/template`, `embed`, `encoding/json`, `sync`, `time`, etc.).
   - Do **not** add third-party packages (no `gin`, `chi`, `godotenv`, `testify`, etc.) to `go.mod`. Standard library Go is fast, reliable, and keeps maintenance overhead near zero.
2. **Self-Contained Single Binary**
   - All HTML templates, CSS styles, and SVG assets are compiled directly into the binary using Go's `embed.FS` (`web/embed.go`).
   - The compiled binary has no external asset or filesystem dependencies at runtime.
3. **Privacy & Credential Safety**
   - Never commit or log Home Assistant tokens or credentials.
   - When Cam is *not* at a pub, raw home/device GPS coordinates are never exposed via the web UI or JSON API. Only the evaluated pub zone's venue coordinates are provided when Cam is at a pub.

---

## 🏗️ Architecture Tour

```text
cmd/api/
  ├── main.go             # Server wiring, signal traps for graceful shutdown
  └── main_test.go        # End-to-end integration test with mock Home Assistant

internal/
  ├── config/             # Reads .env (manual parser, no godotenv) and environment vars
  ├── homeassistant/      # REST API client (/api/states) with thread-safe in-memory TTL cache
  ├── pub/                # Pub detector, presence evaluator, and map directions generator
  ├── handlers/           # HTTP handlers using Go 1.22+ method routing (ServeMux)
  └── middleware/         # Standard library HTTP middlewares (logging, security headers, recovery)

web/
  ├── embed.go            # embed.FS export for templates and static assets
  ├── templates/          # HTML templates (index.html)
  └── static/             # CSS (home.css, style.css) and SVG favicon (favicon.svg)
```

### How Pub Detection Works
In `internal/pub/detector.go`:
1. **Dynamic Pub Zone Discovery**: Zones in Home Assistant are automatically discovered at runtime without restarting or reconfiguring:
   - **Icon match**: any beverage/bar icon (e.g. `mdi:glass-mug-variant`, `mdi:beer`, `mdi:pub`, `mdi:cocktail`, `mdi:wine-glass`, `mdi:bottle-wine`, `mdi:tap`, `mdi:liquor`).
   - **Name or ID keywords**: zone entity ID or friendly name contains keywords like `pub`, `bar`, `brewery`, `brewing`, `taphouse`, `taproom`, `tavern`, `hotel`, `arms`, `alehouse`, `distillery`.
   - **Automatic exclusions**: excludes home zones, non-pub venues (shopping malls with `mdi:cart`, transit, schools), and broad suburb zones with radius > 500m.
   - **Explicit override**: optional `PUB_ZONES` env var if you ever need manual pinning.
2. **Presence Verification**: Cam is considered at a pub if:
   - `person.cam`'s `state` matches the pub zone's friendly name (e.g. `"The Vic"`), OR
   - The pub's zone entity ID is inside `person.cam`'s `in_zones` attribute list, OR
   - `person.cam` is present in the pub zone's `persons` attribute list.
3. If detected, venue coordinates and duration are packaged with map direction URLs.
4. If not detected, status returns `AtPub = false`, displays `"Cam's not at a pub. Weird."`, dynamically renders the list of all currently tracked locals, and picks a line from the lines file (see [Not-at-a-pub lines](#-not-at-a-pub-lines)).
5. The locals board lists the pubs Cam visits most first. Each confirmed arrival is saved to `pub_visits`, a pub's count is the number of different days he was there, and `historicVisitDays` in `internal/handlers/visits.go` carries the days from before visits were recorded. The pub he's at is always pinned to the top.

---

## 🍺 Not-at-a-pub lines

The line under "Cam's not at a pub. Weird." comes from `publines.txt` on the **`publines` branch**,
not from code. Changing it needs no PR and no deploy: push to that branch and every running copy
picks it up within about 10 minutes (`PUB_LINES_URL`, `internal/pub/linefeed.go`). The repo is
public, so the app reads the file with no credentials; only people who can push here can change
it. Until the file loads, or if a pushed file breaks the rules below, the app keeps the lines it
already has (the built-in ones in `internal/pub/lines.go` after a restart) and logs why.

Format: one line per line of text; blank lines and `#` comments are ignored.

```text
# everyday lines (at least 3), before any header or under [general]
Reports indicate sobriety. Highly irregular for Cam.

[work]        # Cam is in a WORK_ZONES zone in Home Assistant
[busy]        # a BUSY_CALENDARS calendar has a timed event on now
[christmas]   # 24 to 26 Dec, Melbourne time
[new-year]    # 31 Dec and 1 Jan
[dates 05-19]          # one day
[dates 12-20..01-02]   # a run of days; may wrap past New Year
```

When any context section applies, the line comes from all the sections that apply, mixed;
otherwise from the general lines (plus the ones that count the tracked locals). Lines are plain
text, at most 160 characters, with no `<`, `>` or control characters; the file is at most 300
lines and 64 KB.

Changing the lines:

```bash
# from a checkout of main
git fetch origin publines
git worktree add -B publines ../publines origin/publines
#   (first time ever: git worktree add --orphan -b publines ../publines
#    && go run ./cmd/publines defaults > ../publines/publines.txt)
$EDITOR ../publines/publines.txt
go run ./cmd/publines check ../publines/publines.txt
git -C ../publines add publines.txt
git -C ../publines commit -m "Fresh not-at-a-pub lines" && git -C ../publines push origin publines
```

`go run ./cmd/publines check FILE` applies the app's own rules; `go run ./cmd/publines defaults`
prints the built-in lines in this format. The `publines` branch holds only `publines.txt`, and
pushes to it run no CI and deploy nothing.

The busy lines only ever say Cam is busy. The app reads a calendar's on/off state and its
`all_day` flag (all-day events don't count), never an event's title, description, place or
people, so none of that can reach the page, the API, the database or the logs.

---

## 🛠️ Local Development Setup

### 1. Prerequisites
- **Go 1.22+** (tested with Go 1.26 on macOS arm64)
- `make` (optional, but convenient)

### 2. Configure Environment
Copy `.env.example` to `.env`:
```bash
cp .env.example .env
```

Set your Home Assistant credentials:
```env
HASS_URL=https://HomeAssistant.example.com
HASS_TOKEN=your_token_here
PERSON_ENTITY=person.cam
PORT=8080
CACHE_TTL_SECONDS=15
```

> **Developing without a live Home Assistant?**  
> You can run unit and integration tests (`make test`) without live credentials, as tests use standard library `httptest.Server` mocks.

### 3. Run Development Server
```bash
make run
```
Visit `http://localhost:8080`.

---

## 🧪 Testing

We practice thorough automated testing using Go's built-in `testing` and `net/http/httptest` packages:

```bash
# Run all tests
make test

# Run all tests without cache
go test -count=1 -v ./...

# Run a specific package test
go test -v ./internal/pub
```

### Adding Tests
- Every new feature or bug fix **must** include accompanying unit tests.
- For HTTP client or handler tests, use `httptest.NewServer` or `httptest.NewRecorder`.

---

## 💡 How To Extend

### Adding a New Map Provider
1. In `internal/pub/models.go`, add the provider field to `DirectionsLinks`:
   ```go
   type DirectionsLinks struct {
       // ... existing fields ...
       Waze string `json:"waze"`
   }
   ```
2. In `internal/pub/directions.go`, format the URL in `BuildDirections()`:
   ```go
   wazeURL := fmt.Sprintf("https://waze.com/ul?ll=%f,%f&navigate=yes", lat, lon)
   ```
3. In `web/templates/index.html`, add a link or pill button in `.directions-grid`.
4. Update `internal/pub/detector_test.go` to assert the link is generated.

### Adding New "Not At A Pub" Quips
Open `internal/pub/detector.go` and add lines to the `quips` slice inside `randomNotAtPubSubtext()`:
```go
quips := []string{
    "Checked the taps: all dry. Try again later.",
    "Currently elsewhere in the universe. Probably Brunswick.",
    // Add your new cheeky quip here!
}
```

### Frontend Styling
- Styling is vanilla CSS. The public page uses `web/static/home.css`; the dashboard and login use `web/static/style.css`.
- Both use CSS custom properties (`--gold`, `--avocado`, `--bg-main`, etc.) for consistent pub aesthetics.
- Responsive design is mobile-first. Test on small screens (down to 360px wide).

---

## 📋 Contribution Checklist

Before submitting a pull request:
- [ ] Code is formatted with `gofmt -s -w .`
- [ ] Code passes linting: `go vet ./...`
- [ ] All tests pass: `go test ./...`
- [ ] Zero external dependencies added to `go.mod`
- [ ] No secrets or personal credentials committed
