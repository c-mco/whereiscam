---
name: run-whereis-cam
description: Build, run, and drive whereis.cam locally. Use when asked to start or run the whereis.cam server, take screenshots of the public page or dashboard, test/click through the UI at desktop or phone sizes, check popups/toasts/buttons, or run the Go tests.
---

whereis.cam is a Go server (`cmd/api`) that renders a public "is Cam at the pub" page and an admin dashboard from Home Assistant data. To run it locally, start it against a fake Home Assistant with `serve.sh`, then drive it in headless Chrome with `driver.mjs` (Playwright).

All paths are relative to the repo root. Skill files live in `.claude/skills/run-whereis-cam/`.

## Prerequisites

- Go (module targets go 1.26), Python 3, Node 20+, `curl`, `lsof`.
- Google Chrome, or Playwright's bundled browser (see Setup).

## Setup

```bash
npm install --prefix .claude/skills/run-whereis-cam
# Only needed if Google Chrome isn't installed:
.claude/skills/run-whereis-cam/node_modules/.bin/playwright install chromium-headless-shell
```

## Run (agent path)

```bash
.claude/skills/run-whereis-cam/serve.sh start                 # Cam at home
.claude/skills/run-whereis-cam/serve.sh start zone.the_vic    # Cam at The Vic (past the 5-min dwell filter)
node .claude/skills/run-whereis-cam/driver.mjs sweep          # click everything; exit 1 + list on problems
node .claude/skills/run-whereis-cam/driver.mjs shot / --vp phone --full
node .claude/skills/run-whereis-cam/driver.mjs shot /dashboard --login
.claude/skills/run-whereis-cam/serve.sh stop
```

`serve.sh start`:
- rebuilds the binary into `$TMPDIR/whereis-run/`
- starts the fake Home Assistant on :8123 (four Brunswick pub zones) and the app on :8099
- wipes the database and seeds three subscribers
- sets the dashboard password to `testpass`

Server log: `$TMPDIR/whereis-run/server.log`. Screenshots: `$TMPDIR/whereis-run/shots/`; the driver prints each path. Read the PNGs to actually look at them.

| driver command | what it does |
|---|---|
| `shot <path> [--vp desktop\|phone\|landscape\|se] [--login] [--full] [--out name]` | Screenshot one page. `--login` signs in to the dashboard first. |
| `sweep` | Public page (normal and `?mock=pub`) and dashboard at desktop and phone sizes, plus the directions sheet on landscape and iPhone SE. Opens every directions sheet and closes it via Cancel and the backdrop, subscribes, runs every override mode, sends a test email, deactivates a subscriber. Flags anything off-screen, unclickable, scrolling sideways, or throwing JS errors. |

To exercise one change, `/?mock=pub` renders the at-pub page without Home Assistant (serve.sh sets `ALLOW_MOCK_PREVIEW=1`; in production only a signed-in dashboard session gets the preview). Override endpoints also flip the public state (dashboard → Manually Set Pub).

## Test

```bash
go vet ./... && go test ./...
```

All packages pass.

## Deploy (production on this Mac)

Production runs natively under launchd (`me.whereis.cam`, plist in `~/Library/LaunchAgents/`; the copy to install from is `deploy/me.whereis.cam.plist`), working dir = `~/whereis.cam`, so it reads that checkout's `.env` and `data/whereiscam.db`. It runs `bin/whereiscam` on 127.0.0.1:8092, logging to `logs/err.log`. nginx runs in Docker (container `nginx`, config in `~/stewart/config/nginx/conf.d/whereis.cam.conf`, mounted read-only). It proxies `whereis.cam` and the Authelia-gated `whereis.itspartyti.me` (dashboard) to the `whereis_cam` upstream (`host.docker.internal:8092`, with `:8097` as backup), and `pr.whereis.cam` to `:8094` (the file to install from is `deploy/nginx/whereis.cam.conf`); those requests reach the app from `127.0.0.1`.

**Deploys are automatic, with no downtime: merge to `main` and stewart ships it once GitHub's checks pass, within about a minute.** The launchd job `me.whereis.cam.deploy` (`deploy/me.whereis.cam.deploy.plist`) runs `scripts/deploy.sh` every 60 s. It fetches `main` over public https (no inbound port, no GitHub secrets, no self-hosted runner) and, only when `main` has a commit that isn't deployed yet:

1. asks GitHub's public API whether the `test` check passed on that commit; still running → try again next minute (alert after 45 min); failed → alert, don't deploy
2. checks the checkout is a clean `main`, fast-forwards it, runs `go vet` + `go test`, builds `bin/whereiscam-candidate` (with the commit stamped in, see `/health`)
3. **pre-release** (`pr.whereis.cam`, job `me.whereis.cam.prerelease` on :8094): copies production's DB to `data/prerelease/whereiscam.db` with subscribers, push devices, invites and visitor logs removed (`whereiscam prerelease-db`), which also runs the new migrations on real data; starts the new build there and checks it answers
4. **production**: backs up the DB and binary to `data/deploy/backups/<time>-<commit>/` (newest 5), starts the **stand-in** (`me.whereis.cam.standin`, :8097) on the new build, then stops the main copy on :8092. nginx's `whereis_cam` upstream lists :8097 as `backup`, so it sends requests there while :8092 restarts. launchd starts :8092 on the new build; once it's healthy and stays up 5 s, the deploy waits 8 s for nginx to switch back and stops the stand-in
5. if the new :8092 doesn't come up, the previous binary goes back (the stand-in keeps serving meanwhile)

Only one copy runs the background work (alert poller, invite buttons) at a time: it holds `data/leader.lock` (flock); the other copy serves pages and takes over when the holder exits. `/health` says which (`"background": true`). Pre-release never runs it and sends nothing.

A failure pushes to Cam's phone via `~/stewart/scripts/alert.sh` (tag `whereis-deploy`, cleared by the next good deploy) and that commit isn't retried until `main` moves. Logs: `logs/deploy.log`, `logs/err.log`, `logs/standin.err.log`, `logs/prerelease.err.log`. State: `data/deploy/{deployed,prerelease,failed}` hold commit ids.

```bash
scripts/deploy.sh --status     # main, pre-release, production, failed, and each copy's /health
scripts/deploy.sh --force      # deploy main now (after fixing whatever failed); also `make deploy`
scripts/deploy.sh --promote    # put what's on pr.whereis.cam into production (with DEPLOY_PROMOTE=manual)
scripts/deploy.sh --rollback   # back to the binary from before the current deploy; stays there until main moves
DEPLOY_SKIP_TESTS=1 scripts/deploy.sh --force   # emergency: skip vet/test
DEPLOY_CI=off scripts/deploy.sh --force         # emergency: don't wait for GitHub's checks
launchctl bootout gui/$(id -u)/me.whereis.cam.deploy   # pause auto-deploy (bootstrap the plist again to resume)
```

To hold builds on pre-release until you say so, add `DEPLOY_PROMOTE=manual` (or `DEPLOY_SOAK_MINUTES=30`) to the deploy plist's `EnvironmentVariables`. One-time setup on stewart (plists, nginx, cert): `deploy/README.md`.

`scripts/test-deploy.sh` (`make test-deploy`) runs all of this against a fake launchd, GitHub and Home Assistant with real nginx in a temp folder, with requests flowing the whole time, and fails on any dropped request. Needs nginx and sqlite3 on the machine; CI runs it when deploy files change.

Don't edit tracked files in `~/whereis.cam` on stewart: a dirty or non-`main` checkout stops deploys (with an alert) until it's clean and you run `--force`. Rollback restores the binary only. **Migrations must only add** (new tables, new nullable or defaulted columns, new indexes): the old build has to run on the new DB, both during the swap and after a rollback. `TestMigrationsOnlyAdd` fails on `DROP`/`RENAME`; to remove something, stop using it in one deploy and drop it in a later one. To restore the DB too: `launchctl bootout gui/$(id -u)/me.whereis.cam`, copy `whereiscam.db` from the backup folder over `data/whereiscam.db`, `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/me.whereis.cam.plist`.

GitHub Actions (`.github/workflows/test.yml`) runs vet and tests on GitHub's machines for every PR and push; it never touches stewart. Its `test` check is what deploys wait for.

After an nginx config change: `docker exec nginx nginx -t && docker exec nginx nginx -s reload`. Read-only smoke test of the live site (never run `sweep` against prod: it writes data):

```bash
BASE_URL=https://whereis.cam node .claude/skills/run-whereis-cam/driver.mjs shot / --vp phone --full --out live_phone
```

Production `.env` must have `TRUSTED_PROXIES=127.0.0.1` and `BIND_ADDR=127.0.0.1`. Docker Desktop's `host.docker.internal` still reaches a loopback-only app (verified with `docker exec nginx wget -qO- http://host.docker.internal:8092/health`), while the LAN can't. The dashboard auth is Authelia-only: there's no `ADMIN_PASSWORD`, so the password form returns 403. In nginx, `proxy_set_header Remote-User` must be set **inside** each `location` after `include proxy_params`, because a server-level one isn't inherited. The public vhost must clear it (`proxy_set_header Remote-User "";`).

## Gotchas

- **Never run the binary from the repo root for testing.** The server loads `./.env` and the legacy `./data/*.json` files from its working directory, which pulls in the real Home Assistant token and subscribers. `serve.sh` runs it from `$TMPDIR/whereis-run` for that reason.
- **Web Push can't be tested headless.** Chrome logs "Push API in incognito mode" / "Registration failed - permission denied". The driver ignores that noise; test push on a real phone.
- **The "Sweep Taps" button only exists when Cam is *not* at a pub.** It's absent on `?mock=pub` and when started with a zone.
- **Most dashboard actions reload the page about 800ms after showing their toast.** Wait for `networkidle` before the next click or you'll click a detached node.
- **Service worker caching.** `web/static/sw.js` is network-first for plain asset URLs and cache-first only for versioned URLs (`?v=<hash>`, written by the `asset` template func) and fonts; bump `CACHE_NAME` if you change caching behaviour. A cache-first version once left returning visitors on stale CSS.
- **Fonts are cached for a year** (browser, Cloudflare and service worker). To change a font, give the file a new name and update the `@font-face` and preload URLs. Link other assets from templates with `{{asset "name"}}` so their URL changes when the file does.
- **Remote-User / TRUSTED_PROXIES.** Locally nothing is trusted, so the dashboard needs the password. To test proxy auth, set `TRUSTED_PROXIES=127.0.0.1` and send `Remote-User`.

## Troubleshooting

- **`browserType.launch: Executable doesn't exist at .../chromium_headless_shell-1200/...`**: Chrome isn't installed (or `PW_CHANNEL` names a missing channel), and the bundled browser hasn't been downloaded. Run the `playwright install chromium-headless-shell` line from Setup.
- **`server failed to start`**: `serve.sh` tails `server.log`. A port still in use clears on `serve.sh stop`.
