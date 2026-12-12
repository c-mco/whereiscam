#!/bin/bash
# Deploy whereis.cam on stewart whenever main moves.
#
# launchd runs this every minute (deploy/me.whereis.cam.deploy.plist). It does nothing until
# GitHub's main has a commit that isn't deployed yet, then:
#   fast-forward this checkout -> back up the DB and the running binary -> go vet + go test
#   -> build -> swap the binary -> restart me.whereis.cam -> check /health from the new process
#   -> on failure put the previous binary back and restart again.
# Failures push to Cam's phone through ~/stewart/scripts/alert.sh, once per commit. A failed commit
# isn't retried until main moves again (or you run --force).
#
# usage: scripts/deploy.sh             deploy main if it isn't deployed yet (what launchd runs)
#        scripts/deploy.sh --force     deploy main now, even if it's deployed or failed last time
#        scripts/deploy.sh --rollback  put the binary from the last backup back, and stay there
#                                      until main gets a newer commit
#        scripts/deploy.sh --status    print what's deployed and what main is
#
# State lives in data/deploy/ (gitignored): deployed and failed hold commit ids, backups/ holds one
# folder per deploy (DB snapshot + previous binary), newest $DEPLOY_KEEP kept.
#
# Env (all optional):
#   DEPLOY_REMOTE      where to fetch main from (default: the public GitHub https URL, so no SSH
#                      key or agent is needed under launchd)
#   DEPLOY_BRANCH      default main
#   DEPLOY_LABEL       launchd label of the app (default me.whereis.cam)
#   DEPLOY_HEALTH_URL  default http://127.0.0.1:8092/health
#   DEPLOY_KEEP        backups to keep (default 5)
#   DEPLOY_ALERT       alert script (default ~/stewart/scripts/alert.sh; skipped if not executable)
#   DEPLOY_SKIP_TESTS  set to 1 to skip go vet/test (for an emergency fix)

# Everything is inside main(), so bash has read the whole script before the fast-forward below
# can change this file on disk.
main() {
  set -euo pipefail
  export PATH="/opt/homebrew/bin:/usr/local/go/bin:/usr/local/bin:$PATH"

  repo="$(cd "$(dirname "$0")/.." && pwd)"
  cd "$repo"

  remote="${DEPLOY_REMOTE:-https://github.com/c-mco/whereiscam.git}"
  branch="${DEPLOY_BRANCH:-main}"
  label="${DEPLOY_LABEL:-me.whereis.cam}"
  health_url="${DEPLOY_HEALTH_URL:-http://127.0.0.1:8092/health}"
  keep="${DEPLOY_KEEP:-5}"
  alert_cmd="${DEPLOY_ALERT:-$HOME/stewart/scripts/alert.sh}"
  db="data/whereiscam.db"
  bin="bin/whereiscam"
  state="data/deploy"
  service="gui/$(id -u)/$label"

  mkdir -p "$state/backups" bin logs

  local mode="${1:-}"
  case "$mode" in
    ""|--force|--rollback|--status) ;;
    *) echo "usage: $0 [--force|--rollback|--status]" >&2; return 2 ;;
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

  if [ "$mode" = "--rollback" ]; then
    rollback_by_hand
    return $?
  fi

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
    echo "main:     $(short "$target")"
    echo "deployed: $(short "${deployed:-}")"
    echo "failed:   $(short "${failed:-}")"
    echo "checkout: $(short "$(git rev-parse HEAD)") on $(git symbolic-ref --short -q HEAD || echo 'a detached HEAD')"
    echo "running:  pid $(service_pid || true)"
    return 0
  fi

  if [ "$mode" != "--force" ]; then
    [ "$target" = "$deployed" ] && return 0
    [ "$target" = "$failed" ] && return 0
  fi

  log "deploying $(short "$target") (was $(short "$deployed"))"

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

  # Back up first: startup runs DB migrations.
  local stamp; stamp="$(date +%Y%m%d-%H%M%S)"
  bk="$state/backups/$stamp-$(short "$target")"
  mkdir -p "$bk"
  if [ -f "$db" ]; then
    sqlite3 "$db" ".backup '$bk/whereiscam.db'"
  fi
  if [ -f "$bin" ]; then
    cp -p "$bin" "$bk/whereiscam.prev"
  fi
  printf '%s\n' "$deployed" > "$bk/from"
  printf '%s\n' "$target" > "$bk/to"

  if [ "${DEPLOY_SKIP_TESTS:-}" != "1" ]; then
    log "go vet + go test"
    if ! { go vet ./... && go test ./...; } 2>&1; then
      rm -rf "$bk"
      fail "tests failed on $(short "$target"). Nothing was restarted; the site is still on $(short "$deployed")."
      return 1
    fi
  fi

  log "building"
  if ! go build -o "$bin.new" ./cmd/api 2>&1; then
    rm -f "$bin.new"
    rm -rf "$bk"
    fail "the build failed on $(short "$target"). Nothing was restarted; the site is still on $(short "$deployed")."
    return 1
  fi
  mv -f "$bin.new" "$bin"

  log "restarting $label"
  if restart_and_check; then
    printf '%s\n' "$target" > "$state/deployed"
    rm -f "$state/failed"
    prune_backups
    clear_alert
    log "deployed $(short "$target")"
    return 0
  fi

  # The new build didn't come up: put the old binary back.
  if [ -f "$bk/whereiscam.prev" ]; then
    log "new build didn't pass the health check; rolling back to $(short "$deployed")"
    cp -p "$bk/whereiscam.prev" "$bin.new" && mv -f "$bin.new" "$bin"
    if restart_and_check; then
      fail "$(short "$target") didn't come up, so stewart is back on $(short "$deployed"). See logs/err.log. DB backup: $bk/whereiscam.db"
    else
      fail "$(short "$target") didn't come up and the rollback didn't either. whereis.cam is probably down. See logs/err.log on stewart. DB backup: $bk/whereiscam.db"
    fi
  else
    fail "$(short "$target") didn't come up and there was no previous binary to go back to. whereis.cam is probably down."
  fi
  return 1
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

service_pid() {
  launchctl print "$service" 2>/dev/null | awk '$1 == "pid" && $2 == "=" { print $3; exit }'
}

healthy() { curl -fsS -m 2 "$health_url" >/dev/null 2>&1; }

# Restart the app and wait for a new process to answer /health, then make sure it's still the same
# process a few seconds later (KeepAlive would otherwise hide a crash loop).
restart_and_check() {
  local old_pid pid _
  old_pid="$(service_pid || true)"
  launchctl kickstart -k "$service" || return 1
  for _ in $(seq 1 30); do
    pid="$(service_pid || true)"
    if [ -n "$pid" ] && [ "$pid" != "$old_pid" ] && healthy; then
      sleep 5
      if [ "$(service_pid || true)" = "$pid" ] && healthy; then
        log "healthy (pid $pid)"
        return 0
      fi
      log "pid $pid answered /health but didn't stay up"
      return 1
    fi
    sleep 1
  done
  log "no healthy new process after 30s"
  return 1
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
  log "rolling back by hand to the binary saved in $bk (commit $(short "$from"))"
  cp -p "$bk/whereiscam.prev" "$bin.new" && mv -f "$bin.new" "$bin"
  if restart_and_check; then
    printf '%s\n' "$from" > "$state/deployed"
    # Don't let the timer redeploy the commit we just backed out of.
    [ -n "$to" ] && printf '%s\n' "$to" > "$state/failed"
    log "rolled back. The timer deploys again when main gets a newer commit (or run --force)."
    echo "The DB was left as it is. To restore it too: launchctl bootout $service, cp $bk/whereiscam.db $db, launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/$label.plist"
    return 0
  fi
  log "the rolled-back binary didn't pass the health check either. See logs/err.log."
  return 1
}

main "$@"
exit $?
