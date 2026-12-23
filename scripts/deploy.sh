#!/bin/bash
# Deploy whereis.cam on stewart whenever main moves, without dropping requests.
#
# launchd runs this every minute (deploy/me.whereis.cam.deploy.plist). It does nothing until
# GitHub's main has a commit that isn't deployed yet. Then, for that commit:
#
#   1. wait until GitHub's checks on it are green (the "test" workflow)
#   2. fast-forward this checkout, go vet + go test, build bin/whereiscam-candidate
#   3. pre-release: copy production's DB for pr.whereis.cam (subscribers and visitors removed),
#      run the new build's migrations on that copy, start pr.whereis.cam on the new build and
#      check it answers (skipped if the pre-release job isn't installed)
#   4. promote to production (now, after DEPLOY_SOAK_MINUTES, or on --promote):
#      back up the DB and binary -> start the stand-in copy on :8097 on the new build -> once it's
#      healthy, stop the main copy on :8092 (nginx sends requests to the stand-in meanwhile) ->
#      launchd starts :8092 on the new build -> once it's healthy, give nginx a few seconds to go
#      back to it -> stop the stand-in. If the new :8092 doesn't come up, the old binary goes back
#      while the stand-in keeps serving.
#
# Only one copy runs the background work (alerts, invite buttons) at a time: the app holds a lock
# file (data/leader.lock) for it, and the waiting copy takes over when the holder stops.
# Without the stand-in job installed, step 4 is a plain restart (a second or so of errors).
# Failures push to Cam's phone through ~/stewart/scripts/alert.sh, once per commit. A failed commit
# isn't retried until main moves again (or you run --force).
#
# usage: scripts/deploy.sh             deploy main if it isn't deployed yet (what launchd runs)
#        scripts/deploy.sh --force     deploy main now, even if it's deployed or failed last time
#                                      (still waits for green checks unless DEPLOY_CI=off)
#        scripts/deploy.sh --promote   put what's on pr.whereis.cam into production now
#        scripts/deploy.sh --rollback  put the binary from before the current deploy back, and stay
#                                      there until main gets a newer commit
#        scripts/deploy.sh --status    print what's deployed where
#
# State lives in data/deploy/ (gitignored): deployed, prerelease and failed hold commit ids,
# backups/ holds one folder per production deploy (DB snapshot + previous binary), newest
# $DEPLOY_KEEP kept.
#
# Env (all optional):
#   DEPLOY_REMOTE         where to fetch main from (default: the public GitHub https URL, so no SSH
#                         key or agent is needed under launchd)
#   DEPLOY_BRANCH         default main
#   DEPLOY_CI             github (default): only deploy commits whose GitHub checks passed; off: skip
#   DEPLOY_CI_CHECK       name of the check that has to pass (default test)
#   DEPLOY_GITHUB_API     default https://api.github.com
#   DEPLOY_GITHUB_REPO    default c-mco/whereiscam
#   DEPLOY_GITHUB_TOKEN   optional token for the checks API (it's public; unauthenticated is fine)
#   DEPLOY_CI_WAIT_ALERT  minutes to wait for checks before pushing an alert (default 45)
#   DEPLOY_PROMOTE        auto (default): production right after pre-release passes; manual: wait
#                         for scripts/deploy.sh --promote
#   DEPLOY_SOAK_MINUTES   with auto, minutes a build sits on pre-release first (default 0)
#   DEPLOY_LABEL          launchd label of the main copy (default me.whereis.cam)
#   DEPLOY_STANDIN_LABEL  default me.whereis.cam.standin
#   DEPLOY_PR_LABEL       default me.whereis.cam.prerelease
#   DEPLOY_HEALTH_URL     main copy (default http://127.0.0.1:8092/health)
#   DEPLOY_STANDIN_URL    default http://127.0.0.1:8097/health
#   DEPLOY_PR_URL         default http://127.0.0.1:8094/health
#   DEPLOY_NGINX_SETTLE   seconds to keep the stand-in up after :8092 is back (default 8; must be
#                         longer than fail_timeout in nginx's whereis_cam upstream)
#   DEPLOY_KEEP           backups to keep (default 5)
#   DEPLOY_ALERT          alert script (default ~/stewart/scripts/alert.sh; skipped if not executable)
#   DEPLOY_SKIP_TESTS     set to 1 to skip go vet/test (for an emergency fix)
#   LAUNCHCTL             default launchctl (the tests swap in a fake)

# Everything is inside main(), so bash has read the whole script before the fast-forward below
# can change this file on disk.
main() {
  set -euo pipefail
  export PATH="/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$PATH"

  repo="$(cd "$(dirname "$0")/.." && pwd)"
  cd "$repo"

  remote="${DEPLOY_REMOTE:-https://github.com/c-mco/whereiscam.git}"
  branch="${DEPLOY_BRANCH:-main}"
  ci_mode="${DEPLOY_CI:-github}"
  ci_check="${DEPLOY_CI_CHECK:-test}"
  gh_api="${DEPLOY_GITHUB_API:-https://api.github.com}"
  gh_repo="${DEPLOY_GITHUB_REPO:-c-mco/whereiscam}"
  ci_wait_alert="${DEPLOY_CI_WAIT_ALERT:-45}"
  promote_mode="${DEPLOY_PROMOTE:-auto}"
  soak="${DEPLOY_SOAK_MINUTES:-0}"
  label="${DEPLOY_LABEL:-me.whereis.cam}"
  standin_label="${DEPLOY_STANDIN_LABEL:-me.whereis.cam.standin}"
  pr_label="${DEPLOY_PR_LABEL:-me.whereis.cam.prerelease}"
  health_url="${DEPLOY_HEALTH_URL:-http://127.0.0.1:8092/health}"
  standin_url="${DEPLOY_STANDIN_URL:-http://127.0.0.1:8097/health}"
  pr_url="${DEPLOY_PR_URL:-http://127.0.0.1:8094/health}"
  settle="${DEPLOY_NGINX_SETTLE:-8}"
  keep="${DEPLOY_KEEP:-5}"
  alert_cmd="${DEPLOY_ALERT:-$HOME/stewart/scripts/alert.sh}"
  launchctl_cmd="${LAUNCHCTL:-launchctl}"
  domain="gui/$(id -u)"

  db="data/whereiscam.db"
  bin="bin/whereiscam"
  candidate="bin/whereiscam-candidate"
  standin_bin="bin/whereiscam-standin"
  pr_bin="bin/whereiscam-prerelease"
  pr_db="data/prerelease/whereiscam.db"
  state="data/deploy"

  mkdir -p "$state/backups" bin logs data/prerelease

  local mode="${1:-}"
  case "$mode" in
    ""|--force|--promote|--rollback|--status) ;;
    *) echo "usage: $0 [--force|--promote|--rollback|--status]" >&2; return 2 ;;
  esac

  # One deploy at a time (launchd won't overlap itself, but a manual run could).
  if ! mkdir "$state/lock" 2>/dev/null; then
    if [ -n "$(find "$state/lock" -maxdepth 0 -mmin +30 2>/dev/null)" ]; then
      log "removing a lock older than 30 minutes"
      rmdir "$state/lock" 2>/dev/null || rm -rf "$state/lock"
      mkdir "$state/lock"
    else
      [ -n "$mode" ] && echo "another deploy is running" >&2
      return 0
    fi
  fi
  trap 'rmdir "$repo/$state/lock" 2>/dev/null || true' EXIT

  deployed="$(cat "$state/deployed" 2>/dev/null || true)"
  failed="$(cat "$state/failed" 2>/dev/null || true)"
  on_pr="$(cat "$state/prerelease" 2>/dev/null || true)"
  target=""

  # A stand-in left running by a deploy that was cut short: stop it once the main copy is fine.
  if [ "$mode" != "--status" ] && job_running "$standin_label" && healthy "$health_url"; then
    log "stopping a stand-in left over from an earlier deploy"
    stop_job "$standin_label"
  fi

  case "$mode" in
    --rollback) rollback_by_hand; return $? ;;
    --promote)
      if [ -z "$on_pr" ] || [ "$on_pr" = "$deployed" ]; then
        echo "nothing waiting on pre-release (pre-release: $(short "$on_pr"), production: $(short "$deployed"))" >&2
        return 1
      fi
      target="$on_pr"
      promote "$target"
      return $?
      ;;
  esac

  # Fetch quietly: offline every minute would otherwise fill the log. Log the first failure and
  # the recovery only.
  local fetch_err
  if ! fetch_err="$(GIT_TERMINAL_PROMPT=0 GIT_HTTP_LOW_SPEED_LIMIT=1000 GIT_HTTP_LOW_SPEED_TIME=30 \
        git fetch --quiet "$remote" "$branch" 2>&1)"; then
    if [ ! -e "$state/fetch-failing" ]; then
      log "can't fetch $branch from $remote: $fetch_err"
      touch "$state/fetch-failing"
    fi
    return 1
  fi
  if [ -e "$state/fetch-failing" ]; then
    rm -f "$state/fetch-failing"
    log "fetching works again"
  fi
  target="$(git rev-parse FETCH_HEAD)"

  if [ "$mode" = "--status" ]; then
    print_status
    return 0
  fi

  if [ "$mode" != "--force" ]; then
    [ "$target" = "$deployed" ] && return 0
    [ "$target" = "$failed" ] && return 0
    # Built and on pre-release already: just waiting for its turn in production.
    if [ "$target" = "$on_pr" ] && [ -x "$candidate" ]; then
      if promotion_due; then
        promote "$target"
        return $?
      fi
      return 0
    fi
  fi

  local rc=0
  ci_gate "$target" || rc=$?
  [ "$rc" = 0 ] || return "$rc"

  log "deploying $(short "$target") (production is on $(short "$deployed"))"

  # The checkout has to be a clean main, or the fast-forward would mix in someone's local edits.
  local cur_branch; cur_branch="$(git symbolic-ref --short -q HEAD || true)"
  if [ "$cur_branch" != "$branch" ]; then
    fail "the checkout on stewart is on '${cur_branch:-a detached HEAD}', not $branch. Switch it back to $branch, then run scripts/deploy.sh --force."
    return 1
  fi
  if [ -n "$(git status --porcelain --untracked-files=no)" ]; then
    fail "the checkout on stewart has uncommitted changes to tracked files. Commit or stash them, then run scripts/deploy.sh --force."
    return 1
  fi
  if ! git merge --ff-only --quiet "$target"; then
    fail "main can't fast-forward on stewart (local commits?). Sort out git log there, then run scripts/deploy.sh --force."
    return 1
  fi

  if [ "${DEPLOY_SKIP_TESTS:-}" != "1" ]; then
    log "go vet + go test"
    if ! { go vet ./... && go test ./...; } 2>&1; then
      fail "tests failed on $(short "$target"). Nothing was restarted; production is still on $(short "$deployed")."
      return 1
    fi
  fi

  log "building"
  if ! go build -ldflags "-X main.version=$target" -o "$candidate.new" ./cmd/api 2>&1; then
    rm -f "$candidate.new"
    fail "the build failed on $(short "$target"). Nothing was restarted; production is still on $(short "$deployed")."
    return 1
  fi
  mv -f "$candidate.new" "$candidate"

  prerelease "$target" || return 1

  if [ "$mode" = "--force" ] || promotion_due; then
    promote "$target"
    return $?
  fi
  log "$(short "$target") waits on pre-release for promotion"
  return 0
}

log() { printf '%s %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*"; }

short() { if [ -n "${1:-}" ]; then printf '%s' "${1:0:7}"; else printf 'nothing'; fi; }

# Record the failed commit (so the timer doesn't retry it every minute) and tell Cam once.
fail() {
  log "FAILED: $*"
  [ -n "${target:-}" ] && printf '%s\n' "$target" > "$state/failed"
  if [ -x "$alert_cmd" ]; then
    "$alert_cmd" "whereis.cam deploy failed" "$*" whereis-deploy >/dev/null 2>&1 || log "alert didn't send"
  fi
}

clear_alert() {
  if [ -x "$alert_cmd" ] && [ -n "${failed:-}" ]; then
    "$alert_cmd" --clear whereis-deploy >/dev/null 2>&1 || true
  fi
}

# ── GitHub checks ──────────────────────────────────────────────────────────────────────────────

# Prints pass, fail, pending or unknown (couldn't ask GitHub) for the check on a commit.
ci_state() {
  local sha="$1" body total
  local -a auth=()
  if [ -n "${DEPLOY_GITHUB_TOKEN:-}" ]; then auth=(-H "Authorization: Bearer $DEPLOY_GITHUB_TOKEN"); fi
  if ! body="$(curl -fsS -m 15 -H "Accept: application/vnd.github+json" ${auth[@]+"${auth[@]}"} \
        "$gh_api/repos/$gh_repo/commits/$sha/check-runs?check_name=$ci_check&per_page=100" 2>/dev/null)"; then
    echo unknown; return
  fi
  body="$(printf '%s' "$body" | tr -d ' \t\r\n')"
  total="$(printf '%s' "$body" | grep -o '"total_count":[0-9]*' | head -1 | cut -d: -f2 || true)"
  if [ -z "$total" ]; then echo unknown; return; fi
  if [ "$total" = "0" ]; then echo pending; return; fi
  if printf '%s' "$body" | grep -Eq '"conclusion":"(failure|cancelled|timed_out|action_required|startup_failure|stale)"'; then
    echo fail; return
  fi
  if printf '%s' "$body" | grep -o '"status":"[a-z_]*"' | grep -vq '"status":"completed"'; then
    echo pending; return
  fi
  if printf '%s' "$body" | grep -q '"conclusion":"success"'; then echo pass; else echo fail; fi
}

# Returns 0 when the commit may be deployed. Otherwise it returns non-zero and either waits
# quietly (3: checks still running) or marks the commit failed (1: checks failed).
ci_gate() {
  local sha="$1"
  [ "$ci_mode" = "off" ] && return 0
  local result wait_file="$state/ci-wait"
  result="$(ci_state "$sha")"
  case "$result" in
    pass)
      if [ -e "$wait_file" ]; then
        log "GitHub checks passed on $(short "$sha")"
        rm -f "$wait_file"
      fi
      return 0
      ;;
    fail)
      rm -f "$wait_file"
      fail "GitHub's '$ci_check' check failed on $(short "$sha"), so it wasn't deployed. Production is still on $(short "$deployed"). Fix it on main, or re-run the check and then run scripts/deploy.sh --force."
      return 1
      ;;
  esac

  # pending or unknown: try again next minute. Log once per commit, alert once if it drags on.
  local since now
  now="$(date +%s)"
  if [ "$(sed -n 1p "$wait_file" 2>/dev/null)" != "$sha" ]; then
    printf '%s\n%s\n' "$sha" "$now" > "$wait_file"
    if [ "$result" = "pending" ]; then
      log "waiting for GitHub's '$ci_check' check on $(short "$sha")"
    else
      log "can't read GitHub's checks for $(short "$sha") right now; trying again each minute"
    fi
    return 3
  fi
  since="$(sed -n 2p "$wait_file")"
  if [ $(( (now - since) / 60 )) -ge "$ci_wait_alert" ] && [ "$(sed -n 3p "$wait_file")" != "alerted" ]; then
    printf 'alerted\n' >> "$wait_file"
    local msg
    msg="$(short "$sha") has waited ${ci_wait_alert} minutes for a green '$ci_check' check on GitHub ($result), so it isn't deployed yet."
    log "$msg"
    if [ -x "$alert_cmd" ]; then
      "$alert_cmd" "whereis.cam deploy waiting" "$msg To deploy without it: DEPLOY_CI=off scripts/deploy.sh --force" whereis-deploy >/dev/null 2>&1 || true
    fi
  fi
  return 3
}

# ── launchd ────────────────────────────────────────────────────────────────────────────────────

job_installed() { "$launchctl_cmd" print "$domain/$1" >/dev/null 2>&1; }

job_pid() {
  "$launchctl_cmd" print "$domain/$1" 2>/dev/null | awk '$1 == "pid" && $2 == "=" { print $3; exit }'
}

job_running() { [ -n "$(job_pid "$1")" ]; }

# macOS refuses the first launch of every new build of a job it loaded at login. Jobs loaded at
# login are registered with Background Task Management ("managed LWCR" in launchctl print), which
# pins them to their program's code signature; our builds are ad-hoc signed, so that pin is the
# exact binary. A new build at the same path is killed at launch ("Launch Constraint Violation",
# last exit reason OS_REASON_CODESIGNING), launchd re-pins to it ("Requesting LWCR update on next
# spawn") and the next launch goes through. Jobs loaded by hand with launchctl bootstrap aren't
# pinned, which is why this only started after the reboot on 2026-12-17.
killed_at_launch() {
  "$launchctl_cmd" print "$domain/$1" 2>/dev/null | grep -q 'last exit reason = OS_REASON_CODESIGNING'
}

start_job() { "$launchctl_cmd" kickstart "$domain/$1" >/dev/null; }

# SIGTERM lets the app finish requests and alert sends (it exits within 8 s). The main copy has
# KeepAlive, so launchd starts it again straight away; the others stay stopped.
term_job() { "$launchctl_cmd" kill SIGTERM "$domain/$1" >/dev/null 2>&1 || true; }

# Stop a job that doesn't restart itself, and wait until it has exited.
stop_job() {
  local job="$1" _
  term_job "$job"
  for _ in $(seq 1 30); do
    job_running "$job" || return 0
    sleep 0.5
  done
  log "$job didn't stop within 15s; killing it"
  "$launchctl_cmd" kill SIGKILL "$domain/$job" >/dev/null 2>&1 || true
  sleep 1
}

# ── health ─────────────────────────────────────────────────────────────────────────────────────

health_body() { curl -fsS -m 2 "$1" 2>/dev/null; }

healthy() { health_body "$1" >/dev/null; }

# healthy_as URL VERSION [ROLE]: answers /health as that build (any build if VERSION is empty).
healthy_as() {
  local body; body="$(health_body "$1")" || return 1
  [ -z "$2" ] || printf '%s' "$body" | grep -q "\"version\":\"$2\"" || return 1
  [ -z "${3:-}" ] || printf '%s' "$body" | grep -q "\"role\":\"$3\"" || return 1
}

# Builds from before this script report only {"status":"ok"}: they don't hold the leader lock,
# so a stand-in next to them would run the alert poller twice.
supports_handoff() { health_body "$1" | grep -q '"version":'; }

# wait_for JOB URL VERSION OLD_PID: a process other than OLD_PID answers as VERSION, and is still
# the same process and healthy 5 s later (KeepAlive would otherwise hide a crash loop).
wait_for() {
  local job="$1" url="$2" want="$3" old_pid="$4" pid i retried=0
  for i in $(seq 1 30); do
    pid="$(job_pid "$job")"
    # Killed by macOS at launch (see killed_at_launch): start it once more. Not in the first
    # two seconds, when the reason may still be left over from an earlier run.
    if [ -z "$pid" ] && [ "$retried" = 0 ] && [ "$i" -gt 2 ] && killed_at_launch "$job"; then
      log "macOS refused the new $job binary until launchd re-pins it (login-item launch constraint); starting it once more"
      retried=1
      start_job "$job" || true
      sleep 1
      continue
    fi
    if [ -n "$pid" ] && [ "$pid" != "$old_pid" ] && healthy_as "$url" "$want"; then
      sleep 5
      if [ "$(job_pid "$job")" = "$pid" ] && healthy_as "$url" "$want"; then
        log "$job healthy (pid $pid)"
        return 0
      fi
      log "$job pid $pid answered /health but didn't stay up"
      return 1
    fi
    sleep 1
  done
  log "$job: no healthy new process after 30s"
  return 1
}

# ── pre-release ────────────────────────────────────────────────────────────────────────────────

prerelease() {
  local sha="$1"
  if ! job_installed "$pr_label"; then
    log "pre-release isn't set up ($pr_label not loaded); going straight to production"
    return 0
  fi
  log "pre-release: refreshing its database and starting $(short "$sha") on it"
  stop_job "$pr_label"
  # A snapshot of production's DB, with this build's migrations applied and subscribers, push
  # devices, invites and visitor logs removed. A migration that fails stops the deploy here.
  if ! "$candidate" prerelease-db "$db" "$pr_db" 2>&1; then
    fail "the new build's database migrations failed on a copy of production's database ($(short "$sha")). Production wasn't touched and is still on $(short "$deployed")."
    start_job "$pr_label" || true
    return 1
  fi
  cp -p "$candidate" "$pr_bin.new" && mv -f "$pr_bin.new" "$pr_bin"
  start_job "$pr_label"
  if ! wait_for "$pr_label" "$pr_url" "$sha" "" || ! healthy_as "$pr_url" "$sha" prerelease; then
    fail "$(short "$sha") didn't come up on pre-release. Production wasn't touched and is still on $(short "$deployed"). See logs/prerelease.err.log."
    return 1
  fi
  local page; page="$(curl -fsS -m 5 "${pr_url%/health}/" 2>/dev/null || true)"
  if ! printf '%s' "$page" | grep -q 'prerelease-banner'; then
    fail "pr.whereis.cam's home page didn't render on $(short "$sha"). Production wasn't touched. See logs/prerelease.err.log."
    return 1
  fi
  printf '%s\n' "$sha" > "$state/prerelease"
  date +%s > "$state/prerelease-at"
  on_pr="$sha"
  log "pre-release is on $(short "$sha")"
}

promotion_due() {
  [ "$promote_mode" = "manual" ] && return 1
  [ "$soak" -gt 0 ] 2>/dev/null || return 0
  local at; at="$(cat "$state/prerelease-at" 2>/dev/null || echo 0)"
  [ $(( $(date +%s) - at )) -ge $(( soak * 60 )) ]
}

# ── production ─────────────────────────────────────────────────────────────────────────────────

promote() {
  local sha="$1"
  if [ ! -x "$candidate" ] || [ "$("$candidate" version 2>/dev/null)" != "$sha" ]; then
    fail "the build of $(short "$sha") is missing from $candidate. Run scripts/deploy.sh --force."
    return 1
  fi
  log "production: $(short "$deployed") -> $(short "$sha")"

  # Back up first: the new build runs DB migrations when it starts.
  local stamp; stamp="$(date +%Y%m%d-%H%M%S)"
  bk="$state/backups/$stamp-$(short "$sha")"
  mkdir -p "$bk"
  if [ -f "$db" ]; then
    sqlite3 "$db" ".backup '$bk/whereiscam.db'"
  fi
  if [ -f "$bin" ]; then
    cp -p "$bin" "$bk/whereiscam.prev"
  fi
  printf '%s\n' "$deployed" > "$bk/from"
  printf '%s\n' "$sha" > "$bk/to"

  if swap_binary "$candidate" "$sha" "$bk/whereiscam.prev" "$deployed"; then
    printf '%s\n' "$sha" > "$state/deployed"
    rm -f "$state/failed"
    prune_backups
    clear_alert
    deployed="$sha"
    log "deployed $(short "$sha")"
    return 0
  fi
  return 1
}

# swap_binary NEW NEW_VERSION PREV PREV_VERSION: put NEW into production. Uses the stand-in when
# it can, so nginx always has a copy to send requests to. On failure, PREV goes back.
swap_binary() {
  local new="$1" new_version="$2" prev="$3" prev_version="$4"
  local zero=1
  if ! job_installed "$standin_label"; then
    log "the stand-in job ($standin_label) isn't loaded, so this is a plain restart"
    zero=0
  elif ! supports_handoff "$health_url"; then
    log "the running build can't hand over its background work, so this one deploy is a plain restart"
    zero=0
  fi

  if [ "$zero" = 1 ]; then
    cp -p "$new" "$standin_bin.new" && mv -f "$standin_bin.new" "$standin_bin"
    start_job "$standin_label"
    if ! wait_for "$standin_label" "$standin_url" "$new_version" ""; then
      stop_job "$standin_label"
      fail "$(short "$new_version") didn't start as the stand-in, so production wasn't touched and is still on $(short "$prev_version"). See logs/standin.err.log."
      return 1
    fi
  fi

  # Keep a copy of what's running, in case PREV is the file we're about to replace.
  local running_copy="$state/running.bin"
  [ -f "$prev" ] && cp -p "$prev" "$running_copy"
  cp -p "$new" "$bin.new" && mv -f "$bin.new" "$bin"
  if restart_main "$new_version"; then
    rm -f "$running_copy"
    finish_standin "$zero"
    return 0
  fi

  # The new build didn't come up on :8092. The stand-in (if any) is still serving.
  local standin_note="whereis.cam is probably down."
  [ "$zero" = 1 ] && standin_note="The stand-in on :8097 is still serving $(short "$new_version")."
  if [ -f "$running_copy" ]; then
    log "the new build didn't pass the health check on the main copy; putting $(short "$prev_version") back"
    mv -f "$running_copy" "$bin"
    if restart_main ""; then
      finish_standin "$zero"
      fail "$(short "$new_version") didn't come up, so production is back on $(short "$prev_version"). See logs/err.log."
    else
      fail "$(short "$new_version") didn't come up and neither did the rollback. $standin_note See logs/err.log on stewart."
    fi
  else
    fail "$(short "$new_version") didn't come up and there was no previous binary to go back to. $standin_note"
  fi
  return 1
}

# Restart the main copy on whatever is in bin/whereiscam and wait for it (as VERSION, if given).
restart_main() {
  local want="$1" old_pid
  old_pid="$(job_pid "$label")"
  log "restarting $label"
  if [ -n "$old_pid" ]; then
    term_job "$label"
  else
    start_job "$label" || true
  fi
  wait_for "$label" "$health_url" "$want" "$old_pid"
}

finish_standin() {
  [ "$1" = 1 ] || return 0
  # nginx marked :8092 as down for fail_timeout when it went away; wait that out so it's sending
  # to :8092 again before the stand-in goes.
  sleep "$settle"
  stop_job "$standin_label"
  log "stand-in stopped"
}

prune_backups() {
  local old
  old="$(ls -1t "$state/backups" | tail -n +"$((keep + 1))")"
  [ -z "$old" ] && return 0
  while IFS= read -r d; do
    [ -n "$d" ] && rm -rf "${state:?}/backups/${d:?}"
  done <<< "$old"
}

rollback_by_hand() {
  # The backup taken when the running commit was deployed holds the binary from before it.
  local d found=""
  for d in $(ls -1t "$state/backups"); do
    if [ "$(cat "$state/backups/$d/to" 2>/dev/null)" = "$deployed" ] && [ -f "$state/backups/$d/whereiscam.prev" ]; then
      found="$d"; break
    fi
  done
  if [ -z "$deployed" ] || [ -z "$found" ]; then
    echo "no backup of the binary from before $(short "$deployed") in $state/backups" >&2
    return 1
  fi
  bk="$state/backups/$found"
  local from to
  from="$(cat "$bk/from" 2>/dev/null || true)"
  to="$(cat "$bk/to" 2>/dev/null || true)"
  target="$to"
  log "rolling back by hand to the binary saved in $bk (commit $(short "$from"))"
  # Same route as a deploy, so the stand-in covers the restart. The saved binary may predate
  # version reporting, so don't insist on a version.
  if swap_binary "$bk/whereiscam.prev" "" "$bin" "$to"; then
    printf '%s\n' "$from" > "$state/deployed"
    # Don't let the timer redeploy the commit we just backed out of.
    [ -n "$to" ] && printf '%s\n' "$to" > "$state/failed"
    log "rolled back. The timer deploys again when main gets a newer commit (or run --force)."
    echo "The DB was left as it is (migrations only ever add, so the old build runs on it). To restore it too: launchctl bootout $domain/$label, cp $bk/whereiscam.db $db, launchctl bootstrap $domain ~/Library/LaunchAgents/$label.plist"
    return 0
  fi
  log "the rollback didn't pass the health check. See logs/err.log."
  return 1
}

print_status() {
  local job url
  echo "main:        $(short "$target")"
  echo "pre-release: $(short "$on_pr")"
  echo "production:  $(short "$deployed")"
  echo "failed:      $(short "$failed")"
  echo "checkout:    $(short "$(git rev-parse HEAD)") on $(git symbolic-ref --short -q HEAD || echo 'a detached HEAD')"
  if [ "$ci_mode" != "off" ] && [ "$target" != "$deployed" ]; then
    echo "checks:      $(ci_state "$target") on $(short "$target")"
  fi
  for job in "$label|$health_url" "$standin_label|$standin_url" "$pr_label|$pr_url"; do
    url="${job#*|}"; job="${job%%|*}"
    if ! job_installed "$job"; then
      printf '%-26s not installed\n' "$job"
    elif job_running "$job"; then
      printf '%-26s pid %s %s\n' "$job" "$(job_pid "$job")" "$(health_body "$url" || echo '(not answering)')"
    else
      printf '%-26s stopped\n' "$job"
    fi
  done
}

main "$@"
exit $?
