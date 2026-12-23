# Deploying whereis.cam on stewart

How deploys work day to day is in `.claude/skills/run-whereis-cam/SKILL.md` (Deploy section). This
file is the one-time setup for zero-downtime deploys and pr.whereis.cam.

## What runs

| launchd job | port | what |
|---|---|---|
| `me.whereis.cam` | 8092 | production (whereis.cam, whereis.itspartyti.me) |
| `me.whereis.cam.standin` | 8097 | stopped, except during a deploy: serves production while 8092 restarts |
| `me.whereis.cam.prerelease` | 8094 | pr.whereis.cam: the next build, its own scrubbed DB, sends nothing |
| `me.whereis.cam.deploy` | | runs `scripts/deploy.sh` every minute |

Ports on stewart are listed in `~/stewart/SERVICES.md`; 8093 is micf's, so the stand-in uses 8097.

## One-time setup

After this branch merges, today's `deploy.sh` ships it the usual way (one plain restart, a few
seconds of errors, like every deploy so far). Then, in `~/whereis.cam` on stewart:

**1. Certificate with pr.whereis.cam on it.** Uses the same Cloudflare DNS credentials acme.sh
already renews with.

```bash
scripts/issue-whereis-cam-cert.sh
```

**2. nginx.** Adds the stand-in as a backup upstream and the pr.whereis.cam vhost. (Commit the
change in `~/stewart` too.)

```bash
cp deploy/nginx/whereis.cam.conf ~/stewart/config/nginx/conf.d/whereis.cam.conf
docker exec nginx nginx -t && docker exec nginx nginx -s reload
```

**3. The stand-in and pre-release jobs.**

```bash
cp deploy/me.whereis.cam.standin.plist deploy/me.whereis.cam.prerelease.plist ~/Library/LaunchAgents/
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/me.whereis.cam.standin.plist
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/me.whereis.cam.prerelease.plist
```

**4. The production job with a longer stop timeout** (launchd's default 5 s can cut off alert
sends). The stand-in covers the restart:

```bash
cp bin/whereiscam bin/whereiscam-standin
launchctl kickstart gui/$(id -u)/me.whereis.cam.standin
sleep 5 && curl -fsS http://127.0.0.1:8097/health && echo
cp deploy/me.whereis.cam.plist ~/Library/LaunchAgents/
launchctl bootout gui/$(id -u)/me.whereis.cam
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/me.whereis.cam.plist
sleep 10 && curl -fsS http://127.0.0.1:8092/health && echo
launchctl kill SIGTERM gui/$(id -u)/me.whereis.cam.standin
```

Copy `deploy/me.whereis.cam.plist` over `~/stewart/scripts/me.whereis.cam.plist` too, so the two
don't drift.

**After a reboot, macOS refuses each new build once.** Jobs that macOS loads at login (all three of
these, after the first reboot) are registered as login items and pinned to their program's code
signature. Our builds are only ad-hoc signed, so the pin is the exact binary, and the first launch of
every new build is killed ("Launch Constraint Violation", `last exit reason =
OS_REASON_CODESIGNING` in `launchctl print`). launchd then re-pins the job to the new build and the
next launch works. `deploy.sh` starts the job once more when it sees that, and logs "macOS refused
the new … binary"; production restarts itself 10 s later anyway. Jobs loaded by hand with the
commands above aren't pinned until the next reboot. Signing with a self-signed certificate most
likely wouldn't help: the pin follows an Apple-issued Team ID, which only a paid Developer ID has.

**5. Fill in pre-release now** (otherwise it appears with the next commit). This deploys the same
commit again, through pre-release and the stand-in:

```bash
scripts/deploy.sh --force && scripts/deploy.sh --status
```

Then open https://pr.whereis.cam: a "Pre-release" banner, and alerts shown as off.

## DNS

None expected: `*.whereis.cam` is already a proxied CNAME to the tunnel, and the tunnel's
`*.whereis.cam` route sends it to nginx. If pr.whereis.cam doesn't resolve, add a proxied CNAME
`pr` to the tunnel in Cloudflare.

## Optional

- **Branch protection on main**, requiring the `test` check: deploys already wait for it, this
  also stops a red PR from being merged.
- **Hold builds on pre-release**: add `DEPLOY_PROMOTE=manual` (promote with
  `scripts/deploy.sh --promote`) or `DEPLOY_SOAK_MINUTES=30` to
  `me.whereis.cam.deploy.plist`'s `EnvironmentVariables`.
- **Login on pr.whereis.cam**: it's public but hidden from search engines and can't change
  anything. To lock it, Cloudflare Access on `pr.whereis.cam` is the light way. Authelia would need
  a second cookie domain for whereis.cam and a login portal on it.

## Undo

Put the old nginx file back from `~/stewart` git and reload, then
`launchctl bootout gui/$(id -u)/me.whereis.cam.prerelease` and `.../me.whereis.cam.standin`.
Without the stand-in job, `deploy.sh` falls back to a plain restart; without the pre-release job, it
skips that step.
