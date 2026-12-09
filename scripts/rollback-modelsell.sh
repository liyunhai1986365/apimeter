#!/usr/bin/env bash
set -Eeuo pipefail

# Switch the current release transactionally and verify it independently of
# the deploy script's automatic rollback path.

REMOTE_DIR="${MODELSELL_REMOTE_DIR:-/www/wwwroot/modelsell}"
BINARY_NAME="${MODELSELL_BINARY_NAME:-new-api}"
SERVICE_NAME="${MODELSELL_SERVICE_NAME:-modelsell}"
APP_PORT="${MODELSELL_APP_PORT:-3000}"
HEALTH_PATH="${MODELSELL_HEALTH_PATH:-/api/status}"
HEALTH_TIMEOUT="${MODELSELL_HEALTH_TIMEOUT:-30}"
LOG_DIR="${MODELSELL_LOG_DIR:-$REMOTE_DIR/logs}"
PID_FILE="${MODELSELL_PID_FILE:-$LOG_DIR/new-api-manual.pid}"
START_SCRIPT="${MODELSELL_START_SCRIPT:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/start-modelsell.sh}"
STOP_TIMEOUT="${MODELSELL_STOP_TIMEOUT:-135}"
RELEASE_ID=""
ASSUME_YES=0
LIST_ONLY=0

usage() {
  cat <<'EOF'
Usage:
  ./scripts/rollback-modelsell.sh --list
  ./scripts/rollback-modelsell.sh --release <release-id> [--yes]

The release id is a directory name under <remote-dir>/releases. The script
stops the current runtime, switches current atomically, starts and health-checks
the selected release, and restores the previous link if verification fails.
Before crossing into a legacy release, stop all other services and task workers
using the same database. On a multi-node deployment set MODELSELL_ROLLBACK_PEERS_STOPPED=true
after stopping them. Keep them stopped through the release switch.
EOF
}

fail() {
  printf '[manual-rollback:error] %s\n' "$*" >&2
  exit 1
}

log() {
  printf '[manual-rollback] %s\n' "$*"
}

is_number() {
  [[ "$1" =~ ^[0-9]+$ ]]
}

list_releases() {
  local current
  current="$(readlink -f "$REMOTE_DIR/current" 2>/dev/null || true)"
  printf 'Current: %s\n' "${current:-<none>}"
  printf 'Available releases:\n'
  find "$REMOTE_DIR/releases" -mindepth 1 -maxdepth 1 -type d -print 2>/dev/null \
    | sort -r \
    | while IFS= read -r release; do
        [[ -x "$release/$BINARY_NAME" ]] || continue
        marker=""
        [[ "$(readlink -f "$release" 2>/dev/null || true)" == "$current" ]] && marker=' (current)'
        printf '  %s%s\n' "$(basename "$release")" "$marker"
      done
}

resolve_release() {
  local candidate="$1"
  local releases_dir
  releases_dir="$(readlink -f "$REMOTE_DIR/releases" 2>/dev/null || true)"
  [[ -n "$releases_dir" && -d "$releases_dir" ]] || fail "Releases directory does not exist: $REMOTE_DIR/releases"
  [[ "$candidate" != */* ]] || fail "Release must be a directory name, not a path: $candidate"
  local resolved
  resolved="$(readlink -f "$releases_dir/$candidate" 2>/dev/null || true)"
  [[ -n "$resolved" && "$resolved" == "$releases_dir"/* ]] || fail "Release is outside releases directory: $candidate"
  [[ -d "$resolved" ]] || fail "Release does not exist: $candidate"
  [[ -x "$resolved/$BINARY_NAME" ]] || fail "Release binary is missing or not executable: $resolved/$BINARY_NAME"
  printf '%s' "$resolved"
}

wait_healthy() {
  local url="http://127.0.0.1:${APP_PORT}${HEALTH_PATH}"
  local deadline=$((SECONDS + HEALTH_TIMEOUT))
  while (( SECONDS < deadline )); do
    if curl -fsS --max-time 3 "$url" >/dev/null 2>&1; then
      log "Health check passed: $url"
      return 0
    fi
    sleep 1
  done
  return 1
}

has_systemd_unit() {
  command -v systemctl >/dev/null 2>&1 &&
    [[ "$(systemctl show "$SERVICE_NAME" -p LoadState --value 2>/dev/null)" == loaded ]]
}

stop_runtime() {
  local runtime_pid="" from="$1" to="$2"
  HANDOFF_ENV=()
  HANDOFF_CWD=""
  if has_systemd_unit; then
    runtime_pid="$(systemctl show "$SERVICE_NAME" -p MainPID --value)" || fail "Cannot identify active service"
  fi
  if [[ ! "$runtime_pid" =~ ^[1-9][0-9]*$ && -f "$PID_FILE" ]]; then
    runtime_pid="$(tr -d '[:space:]' <"$PID_FILE")"
  fi
  if [[ "$runtime_pid" =~ ^[1-9][0-9]*$ && -e "/proc/$runtime_pid/exe" ]]; then
    [[ "/proc/$runtime_pid/exe" -ef "$CURRENT_LINK/$BINARY_NAME" ]] || fail "Active binary differs from the release being stopped"
    HANDOFF_CWD="$(readlink -e "/proc/$runtime_pid/cwd")" || fail "Cannot read active working directory"
    mapfile -d '' -t HANDOFF_ENV <"/proc/$runtime_pid/environ" || fail "Cannot read active runtime environment"
  fi
  if needs_legacy_handoff "$from" "$to"; then
    if [[ -n "${MODELSELL_PEER_UPSTREAM:-}" && "${MODELSELL_ROLLBACK_PEERS_STOPPED:-false}" != true ]]; then
      fail "Stop peer services using this database before preparing the legacy release"
    fi
    save_handoff_context "$from"
  fi
  if has_systemd_unit; then
    log "Stopping systemd service: $SERVICE_NAME"
    systemctl stop "$SERVICE_NAME" || fail "Could not stop $SERVICE_NAME cleanly"
    if systemctl is-active --quiet "$SERVICE_NAME"; then
      fail "systemd service is still active: $SERVICE_NAME"
    fi
  fi
  if [[ -f "$PID_FILE" ]]; then
    local pid deadline
    pid="$(tr -d '[:space:]' <"$PID_FILE")"
    if is_number "$pid" && [[ -e "/proc/$pid/exe" ]]; then
      [[ "/proc/$pid/exe" -ef "$CURRENT_LINK/$BINARY_NAME" ]] ||
        fail "Tracked PID $pid does not match the current release"
      kill -TERM "$pid" || fail "Could not stop PID $pid"
      deadline=$((SECONDS + STOP_TIMEOUT))
      while [[ -e "/proc/$pid/exe" ]]; do
        (( SECONDS < deadline )) || fail "Timed out waiting for PID $pid to stop cleanly"
        sleep 0.25
      done
    fi
    rm -f "$PID_FILE"
  fi
  if (exec 3<>"/dev/tcp/127.0.0.1/$APP_PORT") 2>/dev/null; then
    fail "Port $APP_PORT still accepts connections after stopping the current release"
  fi
}

needs_legacy_handoff() {
  local from="$1" to="$2" from_help to_help
  [[ -n "$from" && "$from" != "$to" ]] || return 1
  from_help="$("$from/$BINARY_NAME" --help)" || fail "Cannot inspect current release"
  [[ "$from_help" == *--prepare-rollback* ]] || return 1
  to_help="$("$to/$BINARY_NAME" --help)" || fail "Cannot inspect target release"
  [[ "$to_help" != *--prepare-rollback* ]]
}

save_handoff_context() {
  local from="$1"
  # Keep the stopped process context through a refused handoff. On retry the
  # service has no MainPID and the operator shell can point at a different DB.
  local context_dir="/run/lock/${SERVICE_NAME}-handoff" context tmp identity cwd dotfile
  mkdir -m 700 -- "$context_dir" 2>/dev/null || :
  [[ -d "$context_dir" && ! -L "$context_dir" && -O "$context_dir" &&
     "$(stat -c %a "$context_dir")" == 700 ]] || fail "Invalid handoff context directory"
  context="$context_dir/runtime"
  identity="$(stat -Lc '%d:%i' "$from/$BINARY_NAME")" || fail "Cannot identify release binary"
  if [[ -n "$HANDOFF_CWD" ]]; then
    dotfile=absent
    if [[ -f "$HANDOFF_CWD/.env" ]]; then
      dotfile="$(sha256sum <"$HANDOFF_CWD/.env")" || fail "Cannot verify runtime .env"
    fi
    tmp="$(mktemp "$context_dir/.capture.XXXXXX")" || fail "Cannot save runtime context"
    { printf '%s\0' "$from" "$identity" "$HANDOFF_CWD" "$dotfile"
      if (( ${#HANDOFF_ENV[@]} )); then printf '%s\0' "${HANDOFF_ENV[@]}"; fi
    } >"$tmp" && mv -fT -- "$tmp" "$context" || fail "Cannot commit runtime context"
  fi
  [[ -f "$context" ]] || fail "No verified runtime context. Start the current release with its original configuration before retrying."
}

prepare_handoff() {
  local from="$1" to="$2" context_dir="/run/lock/${SERVICE_NAME}-handoff" identity cwd
  needs_legacy_handoff "$from" "$to" || return 0
  identity="$(stat -Lc '%d:%i' "$from/$BINARY_NAME")" || fail "Cannot identify release binary"
  local context="$context_dir/runtime"
  if ! (
    local release saved checksum actual=absent
    IFS= read -r -d '' release && IFS= read -r -d '' saved &&
      IFS= read -r -d '' cwd && IFS= read -r -d '' checksum || exit 1
    [[ "$release" == "$from" && "$saved" == "$identity" ]] || exit 1
    cd "$cwd" || exit 1
    if [[ -f .env ]]; then actual="$(sha256sum <.env)" || exit 1; fi
    [[ "$actual" == "$checksum" ]] || exit 1
    env -i /bin/bash -c 'while IFS= read -r -d "" item; do export "$item"; done; exec "$@"' _ "$from/$BINARY_NAME" --prepare-rollback --log-dir "$LOG_DIR"
  ) <"$context"; then
    fail "Handoff incomplete. The current release and configuration are retained with admission stopped. Retry after settlement."
  fi
  rm -f -- "$context"
  rmdir -- "$context_dir"
}

start_runtime() {
  if has_systemd_unit; then
    systemctl daemon-reload
    if systemctl start "$SERVICE_NAME" && wait_healthy; then
      return 0
    fi
    log "systemd start/health check failed; refusing direct fallback while a unit manages this port"
    return 1
  fi
  if [[ -x "$START_SCRIPT" ]]; then
    "$START_SCRIPT" --force
    return
  fi

  # Releases created before the helper scripts were added can still be started
  # directly, which keeps historical rollback usable after an interrupted deploy.
  mkdir -p "$LOG_DIR"
  cd "$REMOTE_DIR"
  nohup "$CURRENT_LINK/$BINARY_NAME" --port "$APP_PORT" --log-dir "$LOG_DIR" \
    >>"$LOG_DIR/new-api-manual.log" 2>&1 </dev/null &
  printf '%s\n' "$!" >"$PID_FILE"
  sleep 1
}

show_debug() {
  if command -v systemctl >/dev/null 2>&1; then
    systemctl --no-pager --full status "$SERVICE_NAME" || true
    journalctl -u "$SERVICE_NAME" -n 80 --no-pager || true
  fi
}

while (($# > 0)); do
  case "$1" in
    --release|-r) (($# >= 2)) || fail "--release requires a release id"; RELEASE_ID="$2"; shift ;;
    --list|-l) LIST_ONLY=1 ;;
    --yes|-y) ASSUME_YES=1 ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; fail "Unknown option: $1" ;;
  esac
  shift
done

is_number "$APP_PORT" || fail "MODELSELL_APP_PORT must be numeric: $APP_PORT"
is_number "$HEALTH_TIMEOUT" || fail "MODELSELL_HEALTH_TIMEOUT must be numeric: $HEALTH_TIMEOUT"
is_number "$STOP_TIMEOUT" || fail "MODELSELL_STOP_TIMEOUT must be numeric: $STOP_TIMEOUT"
[[ "$HEALTH_PATH" == /* ]] || HEALTH_PATH="/$HEALTH_PATH"

[[ -d "$REMOTE_DIR" ]] || fail "Working directory does not exist: $REMOTE_DIR"
if (( LIST_ONLY == 1 )); then
  list_releases
  exit 0
fi
[[ -n "$RELEASE_ID" ]] || { usage >&2; fail "Specify --release or use --list"; }

TARGET="$(resolve_release "$RELEASE_ID")"
CURRENT_LINK="$REMOTE_DIR/current"
PREVIOUS_TARGET="$(readlink -f "$CURRENT_LINK" 2>/dev/null || true)"
# Resolve the helper before switching `current`; older releases may not contain
# the newly added helper scripts themselves.
if [[ -e "$START_SCRIPT" ]]; then
  START_SCRIPT="$(readlink -f "$START_SCRIPT" 2>/dev/null || printf '%s' "$START_SCRIPT")"
fi
if (( ASSUME_YES == 0 )); then
  printf 'Switch current from %s to %s and restart %s? [y/N] ' \
    "${PREVIOUS_TARGET:-<none>}" "$TARGET" "$SERVICE_NAME"
  read -r answer || answer=""
  [[ "$answer" =~ ^[Yy]$ ]] || { log "Cancelled"; exit 0; }
fi

# Serialize switches with the deploy script on the same host.
exec 9>"/run/lock/${SERVICE_NAME}-deploy.lock"
flock -n 9 || fail "Another deployment or rollback is running"
[[ "$(readlink -f "$CURRENT_LINK" 2>/dev/null || true)" == "$PREVIOUS_TARGET" ]] || fail "The active release changed"

stop_runtime "$PREVIOUS_TARGET" "$TARGET"
prepare_handoff "$PREVIOUS_TARGET" "$TARGET"
ln -sfnT "$TARGET" "$CURRENT_LINK"

if start_runtime 9>&- && wait_healthy; then
  log "Rollback completed: $(basename "$TARGET")"
  exit 0
fi

log "Selected release failed verification; restoring previous release"
if [[ -n "$PREVIOUS_TARGET" && -d "$PREVIOUS_TARGET" ]]; then
  stop_runtime "$TARGET" "$PREVIOUS_TARGET"
  prepare_handoff "$TARGET" "$PREVIOUS_TARGET"
  ln -sfnT "$PREVIOUS_TARGET" "$CURRENT_LINK"
  if start_runtime 9>&- && wait_healthy; then
    show_debug
    fail "Rollback target failed; previous release restored successfully"
  fi
fi

show_debug
fail "Rollback failed and previous release could not be restored"
