#!/bin/sh
# ==============================================================================
# UniFi AP Bridge - Health Check & Bounded Recovery Watchdog
# ==============================================================================

ADDON_NAME="unifi-bridge"
INSTALL_DIR="/jffs/addons/$ADDON_NAME"
CONFIG_FILE="$INSTALL_DIR/config/config.json"
WATCHDOG_LOG="/tmp/unifi-bridge-watchdog.log"
WATCHDOG_LOCK="/tmp/unifi-bridge-watchdog.lock"
WATCHDOG_STATE="/tmp/unifi-bridge-watchdog-state"
WATCHDOG_OBSERVED="/tmp/unifi-bridge-watchdog-observed"
STATUS_FILE="/tmp/var/wwwext/unifi-bridge/status.js"

if [ -f "$WATCHDOG_LOG" ] && [ "$(wc -c < "$WATCHDOG_LOG")" -gt 1048576 ]; then : > "$WATCHDOG_LOG"; fi

log_watchdog() {
    echo "[$(date '+%Y-%m-%d %H:%M:%S')] Watchdog: $*" >> "$WATCHDOG_LOG"
}

# Startup, settings and activation own lifecycle changes while their locks or
# transaction journal are present. The watchdog never enters those windows.
MUTATION_LOCK="/tmp/unifi-bridge-mutation.lock"
START_LOCK="/tmp/unifi-bridge-start.lock"
mutation_lock_owned=0
release_mutation_lock() {
    if [ "$mutation_lock_owned" -eq 1 ] && [ "$(cat "$MUTATION_LOCK/pid" 2>/dev/null)" = "$$" ]; then
        rm -f "$MUTATION_LOCK/pid" "$MUTATION_LOCK/start"; rmdir "$MUTATION_LOCK" 2>/dev/null || true
    fi
}

process_start() {
    [ -r "/proc/$1/stat" ] || return 1
    sed -n 's/^.*) //p' "/proc/$1/stat" 2>/dev/null |
        awk '$1 ~ /^[A-Za-z]$/ && $20 ~ /^[0-9]+$/ { print $20; found=1 } END { exit !found }'
}

is_lock_stale() {
    lock_path="$1"
    [ -d "$lock_path" ] || return 1
    owner=$(cat "$lock_path/pid" 2>/dev/null || true)
    case "$owner" in
        *[0-9]*)
            case "$owner" in
                *[!0-9]*) ;;
                0|1) ;;
                *)
                    if ! /bin/kill -0 "$owner" 2>/dev/null; then
                        return 0
                    fi
                    recorded_start=$(cat "$lock_path/start" 2>/dev/null || true)
                    current_start=$(process_start "$owner" 2>/dev/null || true)
                    if [ -n "$recorded_start" ] && [ -n "$current_start" ] && [ "$recorded_start" != "$current_start" ]; then
                        return 0
                    fi
                    return 1
                    ;;
            esac
            ;;
    esac
    lock_time=$(date -r "$lock_path" +%s 2>/dev/null || true)
    case "$lock_time" in
        ''|*[!0-9]*) return 1 ;;
    esac
    now_sec=$(date +%s 2>/dev/null || true)
    case "$now_sec" in
        ''|*[!0-9]*) return 1 ;;
    esac
    lock_age=$((now_sec - lock_time))
    [ "$lock_age" -gt 600 ] && return 0
    return 1
}

evict_stale_lock() {
    lock_path="$1"
    if is_lock_stale "$lock_path"; then
        owner=$(cat "$lock_path/pid" 2>/dev/null || echo "none")
        log_watchdog "evicting stale lock $lock_path (owner $owner)"
        stale_dir="$lock_path.stale.$$"
        mv "$lock_path" "$stale_dir" 2>/dev/null || return 1
        rm -rf "$stale_dir"
        return 0
    fi
    return 1
}

if ! (umask 077; mkdir "$WATCHDOG_LOCK") 2>/dev/null; then
    evict_stale_lock "$WATCHDOG_LOCK" || exit 0
    (umask 077; mkdir "$WATCHDOG_LOCK") 2>/dev/null || exit 0
fi
echo "$$" > "$WATCHDOG_LOCK/pid" || { rmdir "$WATCHDOG_LOCK" 2>/dev/null; exit 1; }
watchdog_start=$(process_start "$$" 2>/dev/null || true)
[ -z "$watchdog_start" ] || printf '%s\n' "$watchdog_start" > "$WATCHDOG_LOCK/start"
trap 'release_mutation_lock; rm -rf "$WATCHDOG_LOCK"' EXIT
trap 'exit 1' HUP INT TERM

mapping_warning=""
publish_watchdog() {
    report_dir=${STATUS_FILE%/*}
    [ -d "$report_dir" ] || return 0
    report_time=$(date +%s)
    case "$report_time" in *[!0-9]*|'') return 0 ;; esac
    printf 'window.unifiBridgeWatchdog = {"reason":"%s","mapping_warning":"%s","updated_at":%s};\n' \
        "$1" "$mapping_warning" "$report_time" > "$report_dir/watchdog.js.tmp" &&
        mv -f "$report_dir/watchdog.js.tmp" "$report_dir/watchdog.js"
}

# The dashboard reason is a fixed string. Variable diagnostic details stay in the log.
report_recovery() {
    publish_watchdog "$1"
    log_watchdog "${2:-$1}"
}

recovery_blocked() {
    evict_stale_lock "$START_LOCK"
    [ -d "$START_LOCK" ] && { recovery_reason="Startup lock held"; return 0; }
    if [ -d "$MUTATION_LOCK" ]; then
        owner=$(cat "$MUTATION_LOCK/pid" 2>/dev/null || true)
        if [ "$mutation_lock_owned" -ne 1 ] || [ "$owner" != "$$" ]; then
            evict_stale_lock "$MUTATION_LOCK"
            [ -d "$MUTATION_LOCK" ] && { recovery_reason="Lifecycle mutation lock held"; return 0; }
        fi
    fi
    [ -f "$INSTALL_DIR/.update-transaction/active" ] && { recovery_reason="Update journal active; run the startup recovery procedure"; return 0; }
    return 1
}

acquire_recovery_lock() {
    if ! (umask 077; mkdir "$MUTATION_LOCK") 2>/dev/null; then
        evict_stale_lock "$MUTATION_LOCK" || return 1
        (umask 077; mkdir "$MUTATION_LOCK") 2>/dev/null || return 1
    fi
    echo "$$" > "$MUTATION_LOCK/pid" || { rmdir "$MUTATION_LOCK" 2>/dev/null || true; return 1; }
    mutation_lock_owned=1
    [ -z "$watchdog_start" ] || printf '%s\n' "$watchdog_start" > "$MUTATION_LOCK/start"
    recovery_blocked && { release_mutation_lock; mutation_lock_owned=0; return 1; }
    export UNIFI_BRIDGE_MUTATION_LOCK_OWNER="$$"
    return 0
}

if recovery_blocked; then
    report_recovery "$recovery_reason"
    exit 0
fi

[ -f "$CONFIG_FILE" ] || { report_recovery "Configuration missing; recovery skipped"; exit 0; }

WATCHDOG_HELPER="/tmp/unifi-bridge/unifi-bridge"
if [ -x "$WATCHDOG_HELPER" ]; then
    mapping_err=$("$WATCHDOG_HELPER" -config "$CONFIG_FILE" -refresh-wlan-mapping 2>&1)
    if [ $? -ne 0 ]; then
        mapping_warning="WLAN mapping refresh failed; previous file retained"
        log_watchdog "$mapping_warning ($mapping_err)"
    fi
fi

read_field() {
    printf '%s\n' "$status_snapshot" | sed -n "s/.*\"$1\"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p" | head -n 1
}

read_health() {
    status_snapshot=$(cat "$STATUS_FILE" 2>/dev/null)
    STATUS_PID=$(read_field pid)
    SAMPLE_UPDATED=$(read_field sample_updated_at)
    SAMPLE_FRESH=$(printf '%s\n' "$status_snapshot" | sed -n 's/.*"sample_fresh"[[:space:]]*:[[:space:]]*\([[:alpha:]]*\).*/\1/p' | head -n 1)
}

sample_is_current() {
    [ -n "$PID" ] && [ "$STATUS_PID" = "$PID" ] && [ "$SAMPLE_FRESH" = true ] &&
        [ -n "$SAMPLE_UPDATED" ] && [ "$SAMPLE_UPDATED" -le "$NOW" ] 2>/dev/null &&
        [ "$SAMPLE_UPDATED" -ge "$((NOW - STALE_AFTER))" ] 2>/dev/null
}

PID_LIST=$(pidof unifi-bridge 2>/dev/null || true)
PID_COUNT=$(printf '%s\n' "$PID_LIST" | awk '{print NF}')
[ -n "$PID_LIST" ] || PID_COUNT=0
case "$PID_COUNT" in
    0) PID="" ;;
    1) PID=$PID_LIST ;;
    *) report_recovery "Multiple bridge processes; recovery refused" "found multiple bridge processes ($PID_LIST); refusing recovery"; exit 1 ;;
esac
if [ -n "$PID" ]; then
    case "$PID" in *[!0-9]*) report_recovery "Malformed bridge PID; recovery refused"; exit 1 ;; esac
fi

# Do not restart a disabled addon. The helper parses root configuration state.
if [ -x /tmp/unifi-bridge/unifi-bridge ]; then
    if /tmp/unifi-bridge/unifi-bridge -config "$CONFIG_FILE" -is-enabled; then
        :
    else
        enabled_result=$?
        [ "$enabled_result" -eq 3 ] && { publish_watchdog "Bridge disabled"; exit 0; }
        report_recovery "Configuration could not be validated; recovery refused"
        exit 1
    fi
fi

NOW=$(date +%s)
case "$NOW" in *[!0-9]*|'') report_recovery "Invalid system clock; recovery refused"; exit 1 ;; esac
read_health
INTERVAL=$(read_field interval_sec)
case "$INTERVAL" in *[!0-9]*|'') INTERVAL=10 ;; esac
STALE_AFTER=$((3 * INTERVAL + 53))
[ "$STALE_AFTER" -lt 180 ] && STALE_AFTER=180

# A fresh sample after a restart proves forward progress and clears accumulated
# restart backoff. Controller errors still advance status_updated_at.
set -- 0 0 0
[ -f "$WATCHDOG_STATE" ] && set -- $(cat "$WATCHDOG_STATE" 2>/dev/null)
FAILURES=${1:-0}; NEXT_ALLOWED=${2:-0}; LAST_PROGRESS=${3:-0}
case "$FAILURES:$NEXT_ALLOWED:$LAST_PROGRESS" in *[!0-9:]* ) FAILURES=0; NEXT_ALLOWED=0; LAST_PROGRESS=0 ;; esac
if sample_is_current && [ "$SAMPLE_UPDATED" -gt "$LAST_PROGRESS" ] 2>/dev/null; then
    FAILURES=0; NEXT_ALLOWED=0; LAST_PROGRESS=$SAMPLE_UPDATED
    printf '%s %s %s\n' "$FAILURES" "$NEXT_ALLOWED" "$LAST_PROGRESS" > "$WATCHDOG_STATE.tmp" && mv -f "$WATCHDOG_STATE.tmp" "$WATCHDOG_STATE"
fi

restart_bridge() {
    [ "$NOW" -ge "$NEXT_ALLOWED" ] || { report_recovery "Restart backoff active" "restart backoff active until $NEXT_ALLOWED"; return 0; }
    if [ "$mutation_lock_owned" -ne 1 ]; then
        acquire_recovery_lock || { report_recovery "Restart deferred while lifecycle mutation is active"; return 0; }
    fi
    recovery_blocked && { report_recovery "$recovery_reason"; return 0; }
    log_watchdog "starting bridge through tracked start.sh"
    UNIFI_BRIDGE_MUTATION_LOCK_OWNER="$$" "$INSTALL_DIR/start.sh" >> "$WATCHDOG_LOG" 2>&1
    start_result=$?
    FAILURES=$((FAILURES + 1))
    [ "$FAILURES" -gt 5 ] && FAILURES=5
    DELAY=$((300 << (FAILURES - 1)))
    [ "$DELAY" -gt 3600 ] && DELAY=3600
    NEXT_ALLOWED=$((NOW + DELAY))
    printf '%s %s %s\n' "$FAILURES" "$NEXT_ALLOWED" "$LAST_PROGRESS" > "$WATCHDOG_STATE.tmp" && mv -f "$WATCHDOG_STATE.tmp" "$WATCHDOG_STATE"
    if [ "$start_result" -eq 0 ]; then
        report_recovery "Restart requested; awaiting fresh sample" "start.sh returned success; next retry is rate-limited until $NEXT_ALLOWED"
    else
        report_recovery "Restart failed; automatic retry is rate-limited" "start.sh failed ($start_result); next retry is rate-limited until $NEXT_ALLOWED"
    fi
    return 0
}

if [ -z "$PID" ]; then
    restart_bridge
else
    START_ID=$(process_start "$PID" 2>/dev/null || true)
    if [ -z "$START_ID" ]; then
        report_recovery "Bridge process identity unavailable; recovery refused" "cannot identify process start time for PID $PID; refusing recovery"
        exit 1
    fi
    if sample_is_current; then
        publish_watchdog "Bridge sample is current"
        rm -f "$WATCHDOG_OBSERVED"
    else
        set -- "" "" 0
        [ -f "$WATCHDOG_OBSERVED" ] && set -- $(cat "$WATCHDOG_OBSERVED" 2>/dev/null)
        SEEN_PID=${1:-}; SEEN_START=${2:-}; SEEN_AT=${3:-0}
        if [ "$SEEN_PID" != "$PID" ] || [ "$SEEN_START" != "$START_ID" ] || [ -z "$SEEN_AT" ]; then
            printf '%s %s %s\n' "$PID" "$START_ID" "$NOW" > "$WATCHDOG_OBSERVED.tmp" && mv -f "$WATCHDOG_OBSERVED.tmp" "$WATCHDOG_OBSERVED"
            report_recovery "Waiting for a fresh sample before recovery" "health record missing or stale for PID $PID; starting observation grace"
            exit 0
        fi
        OBSERVED_AGE=$((NOW - SEEN_AT))
        [ "$OBSERVED_AGE" -ge "$STALE_AFTER" ] || { publish_watchdog "Waiting for a fresh sample before recovery"; exit 0; }
        [ "$NOW" -ge "$NEXT_ALLOWED" ] || { report_recovery "Restart backoff active" "stale process recovery held by backoff until $NEXT_ALLOWED"; exit 0; }

        # Serialize with settings/update/start before rechecking lifecycle state
        # and PID identity. Keep ownership through restart so start.sh inherits it.
        acquire_recovery_lock || { report_recovery "Stale recovery deferred while lifecycle mutation is active"; exit 0; }
        recovery_blocked && { report_recovery "$recovery_reason"; exit 0; }
        [ "$(process_start "$PID" 2>/dev/null || true)" = "$START_ID" ] || { report_recovery "Bridge process identity changed; recovery refused"; exit 1; }
        read_health
        NOW=$(date +%s)
        if sample_is_current; then
            rm -f "$WATCHDOG_OBSERVED"
            report_recovery "Bridge sample recovered; restart canceled"
            exit 0
        fi
        log_watchdog "PID $PID made no health progress for ${OBSERVED_AGE}s; stopping that bridge process"
        /bin/kill -TERM "$PID" 2>/dev/null || true
        tries=0
        while [ "$tries" -lt 10 ] && /bin/kill -0 "$PID" 2>/dev/null; do
            [ "$(process_start "$PID" 2>/dev/null || true)" = "$START_ID" ] || break
            sleep 1; tries=$((tries + 1))
        done
        if /bin/kill -0 "$PID" 2>/dev/null && [ "$(process_start "$PID" 2>/dev/null || true)" = "$START_ID" ]; then
            recovery_blocked && { report_recovery "$recovery_reason"; exit 1; }
            [ "$(process_start "$PID" 2>/dev/null || true)" = "$START_ID" ] || { report_recovery "Bridge process identity changed; recovery refused"; exit 1; }
            read_health
            NOW=$(date +%s)
            if sample_is_current; then
                report_recovery "Bridge sample recovered; force termination skipped"
                exit 1
            fi
            /bin/kill -KILL "$PID" 2>/dev/null || true
        fi
        if /bin/kill -0 "$PID" 2>/dev/null && [ "$(process_start "$PID" 2>/dev/null || true)" = "$START_ID" ]; then
            report_recovery "Bridge survived termination; restart refused" "PID $PID survived termination; refusing to start a duplicate"
            exit 1
        fi
        rm -f "$WATCHDOG_OBSERVED"
        restart_bridge
    fi
fi

# Refresh cluster status on Main AP. This is independent of bridge recovery.
if [ -f "$INSTALL_DIR/sync_nodes.sh" ]; then
    "$INSTALL_DIR/sync_nodes.sh" status >/dev/null 2>&1 &
fi

