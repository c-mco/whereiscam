#!/bin/bash
# End-to-end test of scripts/deploy.sh, on Linux or macOS, with nothing real touched.
#
# Builds a throwaway copy of stewart's setup in a temp folder: a git "GitHub" to fetch from, a
# fake GitHub checks API, a fake Home Assistant, a fake launchd that runs the jobs from deploy/*.plist,
# and nginx with the upstream settings from deploy/nginx/whereis.cam.conf. Then it pushes commits
# and runs deploys while a load generator keeps requests going through nginx, and checks:
#
#   - the first deploy from today's setup (old deploy.sh, old build): a plain restart, as now
#   - checks still running on GitHub: nothing deploys; checks failed: nothing deploys, one alert
#   - a normal deploy: pre-release first, then production, with no failed requests
#   - pre-release: GET only, banner, hidden from search engines, its own scrubbed database
#   - a build that dies on the main port: production goes back, with no failed requests
#   - manual promotion, and --rollback, with no failed requests
#   - only one copy runs the background work at a time
#   - macOS killing the first launch of a new build (login-item launch constraint): started once more
#
# Tests the committed HEAD (not uncommitted changes). Needs go, git, curl, sqlite3, python3, nginx.
# usage: scripts/test-deploy.sh [BASE]
#   BASE  commit that stewart runs today, to test the first deploy from it (default: where this
#         branch left origin/main, if that's an older commit; "none" skips that part)

set -euo pipefail

src="$(cd "$(dirname "$0")/.." && pwd)"
helpers="$src/scripts/deploytest"
head_sha="$(git -C "$src" rev-parse HEAD)"
base="${1:-}"
if [ -z "$base" ]; then
  base="$(git -C "$src" merge-base HEAD origin/main 2>/dev/null || true)"
fi
[ "$base" = "none" ] && base=""
[ "$base" = "$head_sha" ] && base=""
[ -n "$base" ] && base="$(git -C "$src" rev-parse "$base")"

for tool in go git curl sqlite3 python3 nginx; do
  command -v "$tool" >/dev/null || { echo "test-deploy needs $tool" >&2; exit 1; }
done

T="$(mktemp -d "${TMPDIR:-/tmp}/whereis-deploytest.XXXXXX")"
app="$T/app"
port_ha=28001 port_gh=28002 port_nginx=28080 port_main=28092 port_standin=28093 port_pr=28094
pids=()
failures=0

# Keep the user's git config (push negotiation, hooks) out of the fake GitHub.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

cleanup() {
  local p
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  sleep 1
  for p in "${pids[@]}"; do kill -9 "$p" 2>/dev/null || true; done
  if [ "$failures" = 0 ] && [ -z "${KEEP_TEST_DIR:-}" ]; then
    rm -rf "$T"
  else
    echo "test files kept in $T"
  fi
}
trap cleanup EXIT

say() { printf '\n== %s\n' "$*"; }
pass() { printf '  ok   %s\n' "$*"; }
bad() { printf '  FAIL %s\n' "$*"; failures=$((failures + 1)); }
check() { # check DESCRIPTION WANT GOT
  if [ "$2" = "$3" ]; then pass "$1"; else bad "$1 (wanted '$2', got '$3')"; fi
}
check_grep() { # check_grep DESCRIPTION PATTERN FILE
  if grep -q -- "$2" "$3"; then pass "$1"; else bad "$1 ('$2' not in $(basename "$3"))"; fi
}

health() { curl -fsS -m 2 "http://127.0.0.1:$1/health" 2>/dev/null || echo '{}'; }
version_on() { health "$1" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p'; }
role_on() { health "$1" | sed -n 's/.*"role":"\([^"]*\)".*/\1/p'; }
state() { cat "$app/data/deploy/$1" 2>/dev/null || true; }
lctl() { "$T/bin/launchctl" "$@"; }
job_running() { lctl print "gui/$(id -u)/$1" 2>/dev/null | grep -q 'pid = '; }

# ── the fake world ─────────────────────────────────────────────────────────────────────────────

say "setting up in $T"
mkdir -p "$T/bin" "$T/launchd/jobs" "$T/ci" "$T/nginx/logs"

git init -q --bare --initial-branch=main "$T/origin.git"
git -C "$src" push -q "$T/origin.git" "${base:-$head_sha}:refs/heads/main"
git clone -q "$T/origin.git" "$T/work"
git -C "$T/work" config user.name "deploy test"
git -C "$T/work" config user.email "deploytest@example.invalid"
git clone -q "$T/origin.git" "$app"
mkdir -p "$app/data" "$app/logs" "$app/bin"
cat > "$app/.env" <<EOF
HASS_URL=http://127.0.0.1:$port_ha
HASS_TOKEN=test
BIND_ADDR=127.0.0.1
EOF

cat > "$T/bin/launchctl" <<EOF
#!/bin/bash
exec python3 -I "$helpers/fakelaunchd.py" client "$T/launchd" "\$@"
EOF
cat > "$T/bin/alert" <<EOF
#!/bin/bash
printf '%s\n' "\$*" >> "$T/alerts.log"
EOF
chmod +x "$T/bin/launchctl" "$T/bin/alert"
touch "$T/alerts.log"

# launchd jobs straight from deploy/*.plist, with paths and ports moved into the temp folder.
python3 -I - "$src/deploy" "$T/launchd/jobs" "$app" "$port_main" "$port_standin" "$port_pr" <<'EOF'
import json, os, plistlib, sys
src, out, app, pmain, pstandin, ppr = sys.argv[1:]
ports = {"8092": pmain, "8097": pstandin, "8094": ppr}
def fix(s):
    return s.replace("/Users/cam/whereis.cam", app)
for name in ["me.whereis.cam", "me.whereis.cam.standin", "me.whereis.cam.prerelease"]:
    with open(os.path.join(src, name + ".plist"), "rb") as f:
        p = plistlib.load(f)
    env = {k: ports.get(v, v) if k == "PORT" else fix(v) for k, v in p.get("EnvironmentVariables", {}).items()}
    ka = p.get("KeepAlive", False)
    if isinstance(ka, dict):
        ka = "crashed" if ka.get("SuccessfulExit") is False else True
    job = {"program": [fix(a) for a in p["ProgramArguments"]], "cwd": fix(p["WorkingDirectory"]),
           "env": env, "run_at_load": p.get("RunAtLoad", False), "keep_alive": ka,
           "stdout": fix(p["StandardOutPath"]), "stderr": fix(p["StandardErrorPath"])}
    with open(os.path.join(out, p["Label"] + ".json"), "w") as f:
        json.dump(job, f, indent=2)
EOF

python3 -I "$src/.claude/skills/run-whereis-cam/mockha.py" "$port_ha" zone.the_vic >"$T/mockha.log" 2>&1 &
pids+=($!)
python3 -I "$helpers/fakegithub.py" "$port_gh" "$T/ci" >"$T/fakegithub.log" 2>&1 &
pids+=($!)
python3 -I "$helpers/fakelaunchd.py" daemon "$T/launchd" >"$T/launchd.log" 2>&1 &
pids+=($!)

# nginx: the upstream block and retry settings from the real config, on 127.0.0.1.
upstream="$(awk '/^upstream whereis_cam \{/,/^\}/' "$src/deploy/nginx/whereis.cam.conf" \
  | sed -e "s/host.docker.internal:8092/127.0.0.1:$port_main/" -e "s/host.docker.internal:8097/127.0.0.1:$port_standin/")"
retries="$(awk '/server_name whereis.cam;/{f=1} f && /proxy_(connect_timeout|next_upstream)/{print} f && /^}/{exit}' \
  "$src/deploy/nginx/whereis.cam.conf")"
[ -n "$upstream" ] && [ -n "$retries" ] || { echo "can't read deploy/nginx/whereis.cam.conf" >&2; exit 1; }
cat > "$T/nginx/nginx.conf" <<EOF
worker_processes 1;
pid $T/nginx/nginx.pid;
error_log $T/nginx/logs/error.log info;
events { worker_connections 256; }
http {
  access_log $T/nginx/logs/access.log;
  client_body_temp_path $T/nginx/body;
  proxy_temp_path $T/nginx/proxy;
  fastcgi_temp_path $T/nginx/fastcgi;
  uwsgi_temp_path $T/nginx/uwsgi;
  scgi_temp_path $T/nginx/scgi;
$upstream
  server {
    listen 127.0.0.1:$port_nginx;
$retries
    location / {
      proxy_pass http://whereis_cam;
      proxy_set_header Host \$host;
      proxy_http_version 1.1;
    }
  }
}
EOF
nginx -p "$T/nginx" -c "$T/nginx/nginx.conf" -e "$T/nginx/logs/error.log" -g 'daemon off;' &
pids+=($!)

export PATH="$T/bin:$PATH"
export LAUNCHCTL="$T/bin/launchctl"
export DEPLOY_REMOTE="$T/origin.git"
export DEPLOY_GITHUB_API="http://127.0.0.1:$port_gh"
export DEPLOY_HEALTH_URL="http://127.0.0.1:$port_main/health"
export DEPLOY_STANDIN_URL="http://127.0.0.1:$port_standin/health"
export DEPLOY_PR_URL="http://127.0.0.1:$port_pr/health"
export DEPLOY_ALERT="$T/bin/alert"
export DEPLOY_SKIP_TESTS=1
export DEPLOY_NGINX_SETTLE=6
for _ in $(seq 1 50); do [ -S "$T/launchd/sock" ] && break; sleep 0.1; done

# Push a commit to the fake GitHub: push_commit MESSAGE [COMMAND to change the tree]
push_commit() {
  local msg="$1"; shift
  if [ $# -gt 0 ]; then (cd "$T/work" && "$@") >/dev/null; else echo "$msg" >> "$T/work/.deploytest"; fi
  git -C "$T/work" add -A
  git -C "$T/work" commit -q -m "$msg"
  git -C "$T/work" push -q origin HEAD:main
  git -C "$T/work" rev-parse HEAD
}

# run_deploy [ARGS]: runs the checkout's own deploy.sh (as launchd does) and sets $rc.
run_deploy() {
  rc=0
  bash "$app/scripts/deploy.sh" "$@" >>"$T/deploy.log" 2>&1 || rc=$?
}

# under_load COMMAND...: runs it while requests flow through nginx; sets $load_failed.
under_load() {
  local stop="$T/load.stop" result="$T/load.json"
  rm -f "$stop" "$result"
  python3 -I "$helpers/load.py" "http://127.0.0.1:$port_nginx" "$stop" "$result" &
  local lp=$!
  sleep 2
  "$@"
  sleep 2
  touch "$stop"
  wait "$lp"
  load_failed="$(python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["failed"])' "$result")"
  printf '  ..   %s\n' "$(cat "$result")"
}

wait_healthy() { # wait_healthy PORT
  local _
  for _ in $(seq 1 60); do curl -fsS -m 1 "http://127.0.0.1:$1/health" >/dev/null 2>&1 && return 0; sleep 0.5; done
  return 1
}

say "building the starting point ($(git -C "$app" rev-parse --short HEAD))"
(cd "$app" && go build -o bin/whereiscam ./cmd/api)
git -C "$app" rev-parse HEAD > "$app/data/deploy.start"
mkdir -p "$app/data/deploy"
git -C "$app" rev-parse HEAD > "$app/data/deploy/deployed"
lctl bootstrap "gui/$(id -u)" "$T/launchd/jobs/me.whereis.cam.json"
wait_healthy "$port_main" || { bad "the starting build didn't come up"; exit 1; }
wait_healthy "$port_nginx" || { bad "nginx didn't come up"; exit 1; }
# A subscriber in production, which must never reach pre-release.
sqlite3 "$app/data/whereiscam.db" \
  "INSERT INTO subscribers (email, token, created_at, active) VALUES ('real-person@example.invalid', 'tok', datetime('now'), 1)"

# ── 1. the first deploy after merging: today's deploy.sh and build ─────────────────────────────

if [ -n "$base" ]; then
  say "1. first deploy from today's setup ($(git -C "$src" rev-parse --short "$base") -> $(git -C "$src" rev-parse --short "$head_sha")), run by today's deploy.sh"
  git -C "$T/work" fetch -q "$src" "$head_sha"
  git -C "$T/work" merge -q --ff-only FETCH_HEAD
  git -C "$T/work" push -q origin HEAD:main
  under_load run_deploy
  check "today's deploy.sh deploys it" 0 "$rc"
  # Before PR 18, deploy.sh built without a version, so production says "dev". Once main has the
  # new deploy.sh, the starting point already stamps builds with their commit.
  if git -C "$src" show "$base:scripts/deploy.sh" 2>/dev/null | grep -q 'main.version'; then
    want_version="$head_sha"
  else
    want_version=dev
  fi
  check "production reports a version (so the next deploy can hand over)" "$want_version" "$(version_on $port_main)"
  check "recorded as deployed" "$head_sha" "$(state deployed)"
  echo "  ..   requests failed for a few seconds during this one plain restart (the stand-in isn't loaded yet)"
else
  say "1. skipped (no older starting point); starting from $(git -C "$src" rev-parse --short "$head_sha")"
fi

# The one-time setup on stewart: load the stand-in and pre-release jobs.
lctl bootstrap "gui/$(id -u)" "$T/launchd/jobs/me.whereis.cam.standin.json"
lctl bootstrap "gui/$(id -u)" "$T/launchd/jobs/me.whereis.cam.prerelease.json"

# ── 2. checks gate ─────────────────────────────────────────────────────────────────────────────

say "2. a commit whose GitHub checks are still running"
before="$(state deployed)"
c2="$(push_commit "deploy test: change one")"
echo pending > "$T/ci/$c2"
run_deploy
check "deploy.sh waits (exit 3)" 3 "$rc"
check "production untouched" "$before" "$(state deployed)"
check_grep "logged once" "waiting for GitHub's 'test' check" "$T/deploy.log"
run_deploy
check "still waiting on the next run" 3 "$rc"
check "logged only once" 1 "$(grep -c "waiting for GitHub's 'test' check on ${c2:0:7}" "$T/deploy.log")"

say "3. the checks pass: pre-release, then production, under load"
echo pass > "$T/ci/$c2"
under_load run_deploy
check "deploy succeeds" 0 "$rc"
check "no failed requests" 0 "$load_failed"
check "production on the new build" "$c2" "$(version_on $port_main)"
check "production role" production "$(role_on $port_main)"
check "pre-release on the new build" "$c2" "$(version_on $port_pr)"
check "pre-release role" prerelease "$(role_on $port_pr)"
check "recorded as deployed" "$c2" "$(state deployed)"
if job_running me.whereis.cam.standin; then bad "stand-in still running"; else pass "stand-in stopped"; fi
check "pre-release refuses POSTs" 403 "$(curl -s -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$port_pr/api/alerts/subscribe" -d '{}')"
check "pre-release robots.txt" "Disallow: /" "$(curl -fsS "http://127.0.0.1:$port_pr/robots.txt" | sed -n 2p)"
if curl -fsSI "http://127.0.0.1:$port_pr/" | grep -i '^x-robots-tag: noindex' >/dev/null; then pass "pre-release X-Robots-Tag"; else bad "pre-release X-Robots-Tag"; fi
pr_page="$(curl -fsS "http://127.0.0.1:$port_pr/")"
prod_page="$(curl -fsS "http://127.0.0.1:$port_nginx/")"
case "$pr_page" in *prerelease-banner*) pass "pre-release banner" ;; *) bad "pre-release banner" ;; esac
case "$pr_page" in *'content="noindex'*) pass "pre-release noindex meta" ;; *) bad "pre-release noindex meta" ;; esac
case "$prod_page" in *prerelease-banner*) bad "pre-release banner on production" ;; *) pass "no pre-release banner on production" ;; esac
# Production stays out of search too (the page shows where Cam is).
case "$prod_page" in *'content="noindex'*) pass "production noindex meta" ;; *) bad "production noindex meta" ;; esac
check "production robots.txt" "Disallow: /" "$(curl -fsS "http://127.0.0.1:$port_nginx/robots.txt" | sed -n 2p)"
check "pre-release DB has no subscribers" 0 "$(sqlite3 "$app/data/prerelease/whereiscam.db" 'SELECT COUNT(*) FROM subscribers')"
check "production DB keeps its subscriber" 1 "$(sqlite3 "$app/data/whereiscam.db" 'SELECT COUNT(*) FROM subscribers')"
check_grep "stand-in waited for the lock while the old copy ran" "another copy runs the background work" "$app/logs/standin.err.log"
check "the new main copy has it now" "true" "$(health $port_main | sed -n 's/.*"background":\([a-z]*\).*/\1/p')"
check "pre-release never runs it" "false" "$(health $port_pr | sed -n 's/.*"background":\([a-z]*\).*/\1/p')"

# ── 4. failing checks ──────────────────────────────────────────────────────────────────────────

say "4. a commit whose GitHub checks failed"
c4="$(push_commit "deploy test: change two")"
echo fail > "$T/ci/$c4"
run_deploy
check "deploy.sh refuses" 1 "$rc"
check "production untouched" "$c2" "$(version_on $port_main)"
check "marked failed" "$c4" "$(state failed)"
check_grep "Cam gets an alert" "check failed on ${c4:0:7}" "$T/alerts.log"
alerts_before="$(wc -l < "$T/alerts.log")"
run_deploy
check "not retried or re-alerted" "$alerts_before" "$(wc -l < "$T/alerts.log")"

# ── 5. a build that dies in production ─────────────────────────────────────────────────────────

say "5. a build that passes pre-release but dies on the main port"
c5="$(push_commit "deploy test: crash on the main port" python3 -I -c '
import sys
p = "cmd/api/main.go"
s = open(p).read()
s = s.replace("func main() {\n", "func main() {\n\tif os.Getenv(\"PORT\") == \"'"$port_main"'\" {\n\t\tos.Exit(3)\n\t}\n", 1)
open(p, "w").write(s)
')"
echo pass > "$T/ci/$c5"
under_load run_deploy
check "deploy.sh reports the failure" 1 "$rc"
check "no failed requests" 0 "$load_failed"
check "production back on the last good build" "$c2" "$(version_on $port_main)"
check "still recorded on the last good build" "$c2" "$(state deployed)"
check "marked failed" "$c5" "$(state failed)"
check_grep "Cam gets an alert" "production is back on ${c2:0:7}" "$T/alerts.log"
if job_running me.whereis.cam.standin; then bad "stand-in still running"; else pass "stand-in stopped"; fi

# ── 6. manual promotion ────────────────────────────────────────────────────────────────────────

say "6. DEPLOY_PROMOTE=manual: pre-release only, then --promote"
c6="$(push_commit "deploy test: undo the crash" git revert --no-commit HEAD)"
echo pass > "$T/ci/$c6"
DEPLOY_PROMOTE=manual run_deploy
check "deploy.sh succeeds" 0 "$rc"
check "pre-release on the new build" "$c6" "$(version_on $port_pr)"
check "production waits" "$c2" "$(version_on $port_main)"
DEPLOY_PROMOTE=manual run_deploy
check "the timer leaves it waiting" "$c2" "$(version_on $port_main)"
under_load run_deploy --promote
check "--promote succeeds" 0 "$rc"
check "no failed requests" 0 "$load_failed"
check "production on the promoted build" "$c6" "$(version_on $port_main)"
check "recorded as deployed" "$c6" "$(state deployed)"

# ── 7. rollback ────────────────────────────────────────────────────────────────────────────────

say "7. --rollback"
under_load run_deploy --rollback
check "--rollback succeeds" 0 "$rc"
check "no failed requests" 0 "$load_failed"
check "production on the build before" "$c2" "$(version_on $port_main)"
check "recorded as deployed" "$c2" "$(state deployed)"
run_deploy
check "the timer doesn't redeploy the rolled-back commit" "$c2" "$(version_on $port_main)"

# ── 8. macOS kills the launch ──────────────────────────────────────────────────────────────────

say "8. macOS kills pre-release and the stand-in at launch once (login-item launch constraint)"
c8="$(push_commit "deploy test: after a reboot")"
echo pass > "$T/ci/$c8"
mkdir -p "$T/launchd/codesign-kill"
touch "$T/launchd/codesign-kill/me.whereis.cam.prerelease" "$T/launchd/codesign-kill/me.whereis.cam.standin"
under_load run_deploy
check "deploy.sh succeeds" 0 "$rc"
check "no failed requests" 0 "$load_failed"
check "production on the new build" "$c8" "$(version_on $port_main)"
check "pre-release on the new build" "$c8" "$(version_on $port_pr)"
check_grep "pre-release started once more" "macOS refused the new me.whereis.cam.prerelease binary" "$T/deploy.log"
check_grep "stand-in started once more" "macOS refused the new me.whereis.cam.standin binary" "$T/deploy.log"
if job_running me.whereis.cam.standin; then bad "stand-in still running"; else pass "stand-in stopped"; fi

say "9. --status"
run_deploy --status
check "--status runs" 0 "$rc"
tail -n 8 "$T/deploy.log" | sed 's/^/  ..   /'

echo
if [ "$failures" = 0 ]; then
  echo "all deploy tests passed"
else
  echo "$failures deploy test(s) failed; deploy log: $T/deploy.log"
  exit 1
fi
