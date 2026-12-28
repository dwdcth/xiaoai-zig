#!/bin/sh
# xiaoai-zig LX06 运行时三层解耦看护脚本（BusyBox ash 兼容，Phase 5）
#
# 分层结构：
#   /data/init.sh (通用入口) -> /data/xiaoai-zig/init_lx06.sh {start|stop|restart|status|restore}
#                             -> /data/xiaoai-zig/xiaoai-zig (nice -n -10)
#
# 权重与平坦图三级自动探测：
#   (1) /usr/share/xiaoai-zig/      固件内置直读（零解压、零 /tmp 占用）
#   (2) /data/xiaoai-zig/*.xz       开机解压至 /tmp/xiaoai-zig/ 后 mmap（默认，支持内置 --unxz）
#   (3) WEIGHTS_URL                 联网 curl 拉取到 /tmp/xiaoai-zig/ 并校验 SHA-256
#
# 原则：绝不接管 speech.usock、绝不停止原生 mipns-xiaomi，stop/restore 一键无损恢复纯原厂。

set -u

APP_DIR="${APP_DIR:-/data/xiaoai-zig}"
FW_MODEL_DIR="${FW_MODEL_DIR:-/usr/share/xiaoai-zig}"
TMP_DIR="${TMP_DIR:-/tmp/xiaoai-zig}"
BIN_PATH="$APP_DIR/xiaoai-zig"
CFG_PATH="${CFG_PATH:-$APP_DIR/config.ini}"
PID_FILE="$TMP_DIR/guardian.pid"
CHILD_PID_FILE="$TMP_DIR/xiaoai-zig.pid"
ROTATOR_PID_FILE="$TMP_DIR/logrotator.pid"
LOG_FILE="$TMP_DIR/xiaoai-zig.log"
MAX_LOG_BYTES=1048576   # 1 MiB 单段轮转上限（纯内存 tmpfs）
LOG_ROTATE_INTERVAL=600 # 每 10 分钟强制切段
LOG_RETAIN_SECS=1800    # 严格只保留最近 30 分钟
LOG_CHECK_INTERVAL=300  # 每 5 分钟巡检一次（几乎零 CPU）

# 可选在线权重拉取（第 3 级探测）：设置后在本地缺失权重时自动 curl + sha256sum 校验
WEIGHTS_URL="${WEIGHTS_URL:-}"
WEIGHTS_SHA256="${WEIGHTS_SHA256:-}"
GRAPH_URL="${GRAPH_URL:-}"
GRAPH_SHA256="${GRAPH_SHA256:-}"

log() {
    printf '[%s] [init_lx06] %s\n' "$(date '+%Y-%m-%d %H:%M:%S' 2>/dev/null || echo 'boot')" "$1" >> "$LOG_FILE" 2>/dev/null || true
}

prune_old_logs() {
    now=$(date +%s 2>/dev/null || echo 0)
    cutoff=$((now - LOG_RETAIN_SECS))
    for f in "$TMP_DIR"/xiaoai-zig.log.*; do
        [ -f "$f" ] || continue
        ts=${f##*.}
        case "$ts" in
            ''|*[!0-9]*) rm -f "$f" 2>/dev/null || true ;;
            *)
                if [ "$now" -gt "$LOG_RETAIN_SECS" ] && [ "$ts" -lt "$cutoff" ]; then
                    rm -f "$f" 2>/dev/null || true
                fi
                ;;
        esac
    done
    # 兜底上限：最多保留最新 3 个历史分片（合计 <= 4 MiB tmpfs）
    cnt=0
    for f in $(ls -1r "$TMP_DIR"/xiaoai-zig.log.* 2>/dev/null); do
        [ -f "$f" ] || continue
        cnt=$((cnt + 1))
        [ "$cnt" -gt 3 ] && rm -f "$f" 2>/dev/null || true
    done
}

rotate_log() {
    mode="${1:-check}" # check | time
    [ -f "$LOG_FILE" ] || return 0
    prune_old_logs
    sz=$(wc -c < "$LOG_FILE" 2>/dev/null | tr -d ' ')
    [ -z "$sz" ] && sz=0
    do_rotate=0
    if [ "$sz" -ge "$MAX_LOG_BYTES" ]; then
        do_rotate=1
    elif [ "$mode" = "time" ] && [ "$sz" -gt 0 ]; then
        do_rotate=1
    fi
    if [ "$do_rotate" -eq 1 ]; then
        now=$(date +%s 2>/dev/null || echo 0)
        # copytruncate：保持 xiaoai-zig 打开的 O_APPEND fd 有效，零丢日志、零 tmpfs 泄漏
        cp "$LOG_FILE" "${LOG_FILE}.${now}" 2>/dev/null || true
        : > "$LOG_FILE"
        prune_old_logs
    fi
}

log_rotator_loop() {
    last_rot=$(date +%s 2>/dev/null || echo 0)
    while true; do
        sleep "$LOG_CHECK_INTERVAL"
        now=$(date +%s 2>/dev/null || echo 0)
        if [ $((now - last_rot)) -ge "$LOG_ROTATE_INTERVAL" ]; then
            rotate_log time
            last_rot=$now
        else
            rotate_log check
        fi
    done
}

unxz_file() {
    src="$1"
    dst="$2"
    tmp_dst="${dst}.part"
    rm -f "$tmp_dst"
    if command -v unxz >/dev/null 2>&1; then
        unxz -c "$src" > "$tmp_dst" || return 1
    elif command -v xzcat >/dev/null 2>&1; then
        xzcat "$src" > "$tmp_dst" || return 1
    else
        # LX06 1.94.41 固件默认无 unxz，使用 xiaoai-zig 内置纯 Zig std.compress.xz 解压
        "$BIN_PATH" --unxz "$src" "$tmp_dst" || return 1
    fi
    mv -f "$tmp_dst" "$dst"
}

verify_sha256() {
    file="$1"
    want="$2"
    [ -z "$want" ] && return 0
    if command -v sha256sum >/dev/null 2>&1; then
        got=$(sha256sum "$file" | awk '{print $1}')
        [ "$got" = "$want" ] || return 1
    fi
    return 0
}

prepare_asset() {
    name="$1"
    url="$2"
    want_sha="$3"

    # 1) 固件内置直读
    if [ -f "$FW_MODEL_DIR/$name" ]; then
        log "tier-1 firmware asset: $FW_MODEL_DIR/$name"
        return 0
    fi
    # 已在 /tmp 就绪且不旧于 /data/*.xz 时直接复用（热重启加速，升级模型时自动重解压）
    if [ -f "$TMP_DIR/$name" ]; then
        if [ ! -f "$APP_DIR/${name}.xz" ] || [ ! "$APP_DIR/${name}.xz" -nt "$TMP_DIR/$name" ]; then
            return 0
        fi
    fi
    # 2) /data/*.xz 解压到 /tmp（默认离线路径）
    if [ -f "$APP_DIR/${name}.xz" ]; then
        log "tier-2 unpacking $APP_DIR/${name}.xz -> $TMP_DIR/$name"
        unxz_file "$APP_DIR/${name}.xz" "$TMP_DIR/$name" || return 1
        return 0
    fi
    # /data 直接存放未压缩文件
    if [ -f "$APP_DIR/$name" ]; then
        ln -sf "$APP_DIR/$name" "$TMP_DIR/$name"
        return 0
    fi
    # 3) 配置了 URL 时联网拉取 + SHA-256 校验
    if [ -n "$url" ]; then
        log "tier-3 fetching $url -> $TMP_DIR/${name}.dl"
        dl="$TMP_DIR/${name}.dl"
        if command -v curl >/dev/null 2>&1; then
            curl -fsSL --connect-timeout 15 --max-time 120 "$url" -o "$dl" || return 1
        elif command -v wget >/dev/null 2>&1; then
            wget -q -O "$dl" "$url" || return 1
        else
            return 1
        fi
        verify_sha256 "$dl" "$want_sha" || { rm -f "$dl"; log "SHA256 mismatch for $name"; return 1; }
        case "$url" in
            *.xz)
                unxz_file "$dl" "$TMP_DIR/$name" || { rm -f "$dl"; return 1; }
                rm -f "$dl"
                ;;
            *)
                mv -f "$dl" "$TMP_DIR/$name"
                ;;
        esac
        return 0
    fi
    log "ERROR: asset $name not found in any tier"
    return 1
}

is_guardian_running() {
    [ -f "$PID_FILE" ] || return 1
    pid=$(cat "$PID_FILE" 2>/dev/null || echo "")
    [ -n "$pid" ] && [ -d "/proc/$pid" ] && tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | grep -q "init_lx06"
}

wait_network() {
    i=0
    while [ "$i" -lt 60 ]; do
        ping -c 1 -W 1 223.5.5.5 >/dev/null 2>&1 && return 0
        i=$((i + 1))
        sleep 1
    done
    return 0
}

run_guardian() {
    mkdir -p "$TMP_DIR"
    echo "$$" > "$PID_FILE"
    trap 'stop_child; rm -f "$PID_FILE"; exit 0' INT TERM

    if [ -f "$CFG_PATH" ]; then
        "$BIN_PATH" --check-config -c "$CFG_PATH" >> "$LOG_FILE" 2>&1 || {
            log "config validation failed: $CFG_PATH"
            rm -f "$PID_FILE"
            exit 1
        }
    fi

    wait_network
    prepare_asset "kws_weights.bin" "$WEIGHTS_URL" "$WEIGHTS_SHA256" || { rm -f "$PID_FILE"; exit 1; }
    prepare_asset "kws_graph.flat.bin" "$GRAPH_URL" "$GRAPH_SHA256" || { rm -f "$PID_FILE"; exit 1; }

    backoff=1
    fail_count=0
    window_start=$(date +%s 2>/dev/null || echo 0)

    stop_rotator
    log_rotator_loop </dev/null >/dev/null 2>&1 &
    echo "$!" > "$ROTATOR_PID_FILE"

    while true; do
        rotate_log
        start_ts=$(date +%s 2>/dev/null || echo 0)
        log "starting xiaoai-zig (nice -n -10)"
        if [ -f "$CFG_PATH" ]; then
            nice -n -10 "$BIN_PATH" -c "$CFG_PATH" >> "$LOG_FILE" 2>&1 &
        else
            nice -n -10 "$BIN_PATH" --kws-only --kws-diagnostics >> "$LOG_FILE" 2>&1 &
        fi
        cpid=$!
        echo "$cpid" > "$CHILD_PID_FILE"
        wait "$cpid"
        rc=$?
        rm -f "$CHILD_PID_FILE"

        end_ts=$(date +%s 2>/dev/null || echo 0)
        elapsed=$((end_ts - start_ts))
        log "xiaoai-zig exited rc=$rc after ${elapsed}s"

        if [ "$elapsed" -ge 300 ]; then
            backoff=1
            fail_count=0
            window_start=$end_ts
        else
            if [ $((end_ts - window_start)) -ge 1800 ]; then
                fail_count=0
                window_start=$end_ts
            fi
            fail_count=$((fail_count + 1))
            if [ "$fail_count" -ge 5 ]; then
                log "circuit breaker tripped (5 crashes within 30m); stopping guardian"
                break
            fi
        fi
        sleep "$backoff"
        backoff=$((backoff * 2))
        [ "$backoff" -gt 30 ] && backoff=30
    done
    rm -f "$PID_FILE"
}

stop_rotator() {
    if [ -f "$ROTATOR_PID_FILE" ]; then
        rpid=$(cat "$ROTATOR_PID_FILE" 2>/dev/null || echo "")
        [ -n "$rpid" ] && kill "$rpid" 2>/dev/null || true
        rm -f "$ROTATOR_PID_FILE"
    fi
}

stop_child() {
    stop_rotator
    if [ -f "$CHILD_PID_FILE" ]; then
        cpid=$(cat "$CHILD_PID_FILE" 2>/dev/null || echo "")
        [ -n "$cpid" ] && kill "$cpid" 2>/dev/null || true
        rm -f "$CHILD_PID_FILE"
    fi
}

cmd_start() {
    mkdir -p "$TMP_DIR"
    if [ ! -x "$BIN_PATH" ]; then
        echo "ERROR: $BIN_PATH missing or not executable"
        exit 1
    fi
    if is_guardian_running; then
        echo "xiaoai-zig guardian already running (pid=$(cat "$PID_FILE"))"
        return 0
    fi
    "$0" _guardian </dev/null >/dev/null 2>&1 &
    sleep 1
    echo "xiaoai-zig started (log: $LOG_FILE)"
}

cmd_stop() {
    if [ -f "$PID_FILE" ]; then
        gpid=$(cat "$PID_FILE" 2>/dev/null || echo "")
        [ -n "$gpid" ] && kill "$gpid" 2>/dev/null || true
        rm -f "$PID_FILE"
    fi
    stop_child
    killall xiaoai-zig 2>/dev/null || true
    # 熄灭我们可能点亮的 L2/L3 灯环，保留原生小爱完好
    if command -v ubus >/dev/null 2>&1; then
        ubus -t 1 call led shut '{"L":2}' >/dev/null 2>&1 || true
        ubus -t 1 call led shut '{"L":3}' >/dev/null 2>&1 || true
    fi
    echo "xiaoai-zig stopped (native XiaoAi unaffected)"
}

cmd_status() {
    if is_guardian_running; then
        gpid=$(cat "$PID_FILE")
        cpid=$(cat "$CHILD_PID_FILE" 2>/dev/null || echo "none")
        echo "running: guardian=$gpid worker=$cpid"
        ls -lh "$TMP_DIR"/kws_*.bin 2>/dev/null || true
    else
        echo "stopped"
        return 1
    fi
}

cmd_restore() {
    cmd_stop
    rm -rf "$TMP_DIR"
    echo "restored to pure native XiaoAi runtime (firmware untouched)"
}

case "${1:-start}" in
    _guardian) run_guardian ;;
    start)     cmd_start ;;
    stop)      cmd_stop ;;
    restart)   cmd_stop; sleep 1; cmd_start ;;
    status)    cmd_status ;;
    restore)   cmd_restore ;;
    *)
        echo "Usage: $0 {start|stop|restart|status|restore}"
        exit 1
        ;;
esac
