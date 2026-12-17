#!/usr/bin/env bash
# Launch smoke test for the staged payload produced by install.sh /
# packaging/build.sh.
#
# Why this exists: the offline suite (tests/run.sh) only asserts on files. A
# payload can build cleanly and still fail at runtime - a native addon that
# cannot be dlopen'd, a missing runtime resource, or a patch applied to a file
# that never executes (issue #7: the isPackaged pin sat in dist/main/index.js
# while package.json#main runs dist/main/bundle/index.cjs, so every launch
# settled on ready_degraded). This script launches the payload and waits for the
# app's own lifecycle verdict, so a release cannot ship an app that does not
# start.
#
# Pass condition - the captured launcher output contains a
#   [Lifecycle] Startup timings {...}
# line whose JSON has BOTH `"outcome":"ready"` AND `"failed_count":0`.
# Anything else fails: `ready_degraded`, a missing line, or a process that exits
# before printing one. A broken payload normally keeps the process alive and
# still opens the login window, so "the process is running" and "a window
# appeared" are NOT readiness signals.
#
# Only that one line is asserted. A healthy start still prints dbus and GPU
# ERROR lines (no system bus under Xvfb, software GL), so "no ERROR in the
# output" must never be used as the pass condition.
#
# Usage:
#   tests/smoke-launch.sh <payload-dir>
#
# Env:
#   SMOKE_TIMEOUT  seconds to wait for the lifecycle line (default 180)
#   SMOKE_DISPLAY  X display for the private Xvfb (default: first free :99..:109)
#   SMOKE_KEEP     set to 1 to keep the temp tree (logs) for debugging
#
# Isolation and safety:
#   * HOME and every XDG_* dir point into a mktemp tree, so the real user
#     profile is never read or written.
#   * DBUS_SESSION_BUS_ADDRESS is unset and XDG_RUNTIME_DIR is redirected, so
#     the app cannot reach the caller's session bus (tray / StatusNotifierItem,
#     notifications). A desktop session already running on this machine is
#     never touched.
#   * The app runs in its own session (setsid) and only that process group is
#     signalled. Leftovers are reaped only when /proc proves they belong to this
#     run: their environ carries HOME=<our temp home> AND their cmdline points
#     inside the payload.
#
# Exit status: 0 pass, 1 failed (including a cleanup that left processes
# behind), 2 usage or environment error.
set -u

log() { printf 'smoke-launch: %s\n' "$*" >&2; }
die() { log "ERROR: $*"; exit 2; }

if [ $# -ne 1 ]; then
  log "usage: tests/smoke-launch.sh <payload-dir>"
  exit 2
fi

# Absolute path: CI passes a relative build/payload, and everything below
# (cmdline matching, leftover reaping) depends on the exact string.
PAYLOAD="$(cd -- "$1" 2>/dev/null && pwd)" || die "payload directory not found: $1"
[ -x "$PAYLOAD/start.sh" ] || die "no executable start.sh in $PAYLOAD"
command -v Xvfb >/dev/null 2>&1 || die "Xvfb is required (Debian/Ubuntu: apt-get install xvfb)"

TIMEOUT="${SMOKE_TIMEOUT:-180}"
case "$TIMEOUT" in
  ''|*[!0-9]*) die "SMOKE_TIMEOUT must be a positive integer, got '$TIMEOUT'" ;;
esac
[ "$TIMEOUT" -gt 0 ] || die "SMOKE_TIMEOUT must be greater than 0"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/mmx-smoke.XXXXXX")" || die "cannot create a temp dir"
SMOKE_HOME="$WORK/home"
APP_OUT="$WORK/app.out"
XVFB_LOG="$WORK/xvfb.log"
APP_PID=""; APP_PGID=""; APP_RC=""; XVFB_PID=""; DISPLAY_NUM=""
CLEANUP_OK=1

# The braces keep a vanished process (pgrep raced with its exit) from
# printing "No such file or directory" into the CI log.
cmdline_of() { { tr '\0' ' ' <"/proc/$1/cmdline"; } 2>/dev/null; }
environ_has_our_home() { { tr '\0' '\n' <"/proc/$1/environ" | grep -qxF "HOME=$SMOKE_HOME"; } 2>/dev/null; }

# is_ours <pid> - true only when the process provably belongs to this run.
is_ours() {
  local pid="$1" cl
  [ "$pid" = "$$" ] && return 1
  [ "$pid" = "${PPID:-0}" ] && return 1
  cl="$(cmdline_of "$pid")"
  case "$cl" in *smoke-launch.sh*) return 1 ;; esac   # our own subshells
  case "$cl" in *"$PAYLOAD/"*) : ;; *) return 1 ;; esac # must live under the payload
  environ_has_our_home "$pid" || return 1               # must carry our isolated HOME
  return 0
}

reap_leftovers() {
  local pid round
  for round in TERM KILL; do
    for pid in $(pgrep -f "$PAYLOAD" 2>/dev/null || true); do
      is_ours "$pid" || continue
      if [ "$round" = TERM ]; then
        log "reaping leftover process $pid: $(cmdline_of "$pid" | cut -c1-100)"
      fi
      kill -"$round" "$pid" 2>/dev/null
    done
    sleep 2
  done
  for pid in $(pgrep -f "$PAYLOAD" 2>/dev/null || true); do
    if is_ours "$pid"; then
      log "could not remove leftover process $pid: $(cmdline_of "$pid" | cut -c1-100)"
      CLEANUP_OK=0
    fi
  done
}

cleanup() {
  local rc=$? i
  trap - EXIT
  # Bash reports a signal-killed background job on stderr ("Killed  setsid ...").
  # Keep that noise out of the log while the run is torn down, then restore.
  exec 9>&2 2>/dev/null
  if [ -n "$APP_PID" ]; then
    if [ -n "$APP_PGID" ] && [ "$APP_PGID" = "$APP_PID" ]; then
      kill -TERM -- "-$APP_PGID" 2>/dev/null
    else
      kill -TERM "$APP_PID" 2>/dev/null
    fi
    for i in 1 2 3 4 5 6 7 8 9 10; do
      kill -0 "$APP_PID" 2>/dev/null || break
      sleep 1
    done
    if [ -n "$APP_PGID" ] && [ "$APP_PGID" = "$APP_PID" ]; then
      kill -KILL -- "-$APP_PGID" 2>/dev/null
    else
      kill -KILL "$APP_PID" 2>/dev/null
    fi
    wait "$APP_PID" 2>/dev/null || true
  fi
  exec 2>&9 9>&-
  reap_leftovers
  [ -n "$XVFB_PID" ] && kill "$XVFB_PID" 2>/dev/null
  if [ "$CLEANUP_OK" -eq 0 ] && [ "$rc" -eq 0 ]; then
    log "cleanup left processes behind; failing the run"
    rc=1
  fi
  if [ "${SMOKE_KEEP:-0}" = 1 ]; then
    log "keeping $WORK (SMOKE_KEEP=1)"
  else
    rm -rf "$WORK"
  fi
  exit "$rc"
}
trap cleanup EXIT

pick_display() {
  local n
  for n in 99 100 101 102 103 104 105 106 107 108 109; do
    [ -e "/tmp/.X11-unix/X$n" ] && continue
    printf ':%s' "$n"
    return 0
  done
  return 1
}

DISPLAY_NUM="${SMOKE_DISPLAY:-$(pick_display || true)}"
[ -n "$DISPLAY_NUM" ] || die "no free X display in :99..:109 (set SMOKE_DISPLAY)"
SOCKET="/tmp/.X11-unix/X${DISPLAY_NUM#:}"
[ -e "$SOCKET" ] && die "display $DISPLAY_NUM is already in use"

# ---- Isolated environment ----------------------------------------------------
mkdir -p "$SMOKE_HOME"
export HOME="$SMOKE_HOME"
export XDG_CONFIG_HOME="$SMOKE_HOME/.config"
export XDG_CACHE_HOME="$SMOKE_HOME/.cache"
export XDG_DATA_HOME="$SMOKE_HOME/.local/share"
export XDG_STATE_HOME="$SMOKE_HOME/.local/state"
export XDG_RUNTIME_DIR="$WORK/run"
mkdir -p "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_DATA_HOME" "$XDG_STATE_HOME" "$XDG_RUNTIME_DIR"
chmod 700 "$XDG_RUNTIME_DIR"
export DISPLAY="$DISPLAY_NUM"
unset DBUS_SESSION_BUS_ADDRESS ELECTRON_RUN_AS_NODE

# ---- Private Xvfb ------------------------------------------------------------
Xvfb "$DISPLAY_NUM" -screen 0 1280x800x24 -nolisten tcp >"$XVFB_LOG" 2>&1 &
XVFB_PID=$!
for i in 1 2 3 4 5 6 7 8 9 10; do
  [ -e "$SOCKET" ] && break
  if ! kill -0 "$XVFB_PID" 2>/dev/null; then
    log "Xvfb exited early:"; tail -n 20 "$XVFB_LOG" >&2 2>/dev/null || true
    die "could not start Xvfb on $DISPLAY_NUM"
  fi
  sleep 1
done
[ -e "$SOCKET" ] || die "Xvfb did not come up on $DISPLAY_NUM"

# ---- Launch ------------------------------------------------------------------
log "payload: $PAYLOAD"
if [ -f "$PAYLOAD/build-info.json" ]; then
  log "build-info: $(tr -d '\n' <"$PAYLOAD/build-info.json" | tr -s ' ' | cut -c1-220)"
fi
log "launching start.sh on $DISPLAY_NUM (timeout ${TIMEOUT}s, HOME=$HOME)"

if command -v setsid >/dev/null 2>&1; then
  setsid "$PAYLOAD/start.sh" >"$APP_OUT" 2>&1 &
else
  "$PAYLOAD/start.sh" >"$APP_OUT" 2>&1 &
fi
APP_PID=$!
APP_PGID="$(ps -o pgid= -p "$APP_PID" 2>/dev/null | tr -d ' ' || true)"

# ---- Wait for the lifecycle verdict ------------------------------------------
START=$SECONDS
LINE=""
KIND=""
while :; do
  LINE="$(grep -m1 -F 'Startup timings' "$APP_OUT" 2>/dev/null || true)"
  [ -n "$LINE" ] && break
  if ! kill -0 "$APP_PID" 2>/dev/null; then
    sleep 1                                   # let a late flush land
    LINE="$(grep -m1 -F 'Startup timings' "$APP_OUT" 2>/dev/null || true)"
    [ -n "$LINE" ] && break
    wait "$APP_PID" 2>/dev/null; APP_RC=$?
    KIND="exited"; break
  fi
  if [ $((SECONDS - START)) -ge "$TIMEOUT" ]; then KIND="timeout"; break; fi
  sleep 1
done
ELAPSED=$((SECONDS - START))

diagnostics() {
  log "--- diagnostics (asserted source: launcher stdout+stderr, $APP_OUT) ---"
  if kill -0 "$APP_PID" 2>/dev/null; then
    log "app process: still running"
  else
    log "app process: gone (exit status: ${APP_RC:-unknown})"
  fi
  log "captured output: $(wc -c <"$APP_OUT" 2>/dev/null || echo 0) bytes"
  log "--- last 40 lines of captured output ---"
  tail -n 40 "$APP_OUT" >&2 2>/dev/null || true
  if [ -d "$SMOKE_HOME/.config/MiniMax/logs" ]; then
    log "--- app log dir (not asserted, dumped for triage) ---"
    ls -l "$SMOKE_HOME/.config/MiniMax/logs" >&2 2>/dev/null || true
    log "--- last 40 lines of main log ---"
    tail -n 40 "$SMOKE_HOME"/.config/MiniMax/logs/main-*.log >&2 2>/dev/null || true
  fi
  log "--- Xvfb log ---"
  tail -n 20 "$XVFB_LOG" >&2 2>/dev/null || true
}

if [ -n "$LINE" ]; then
  log "lifecycle line after ${ELAPSED}s:"
  printf '%s\n' "$LINE" >&2
  if printf '%s\n' "$LINE" | grep -qF '"outcome":"ready"' \
     && printf '%s\n' "$LINE" | grep -qF '"failed_count":0'; then
    log "PASS: startup reached a clean ready state in ${ELAPSED}s"
    exit 0
  fi
  log "FAIL: startup did not reach a clean ready state"
  log "      (need both \"outcome\":\"ready\" and \"failed_count\":0 on that line)"
  diagnostics
  exit 1
fi

case "$KIND" in
  exited)  log "FAIL: the app process exited before printing a lifecycle line (after ${ELAPSED}s)" ;;
  timeout) log "FAIL: no lifecycle line within ${TIMEOUT}s while the process kept running" ;;
  *)       log "FAIL: no lifecycle line" ;;
esac
diagnostics
exit 1
