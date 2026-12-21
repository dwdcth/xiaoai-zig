#!/usr/bin/env bash
# xiaoai-zig 发布构建与硬性体积门禁脚本（Phase 5）
#
# 功能：
#   1. 编译主力目标 aarch64-linux-musl (cortex_a53, ReleaseSmall, strip) 与 32 位回退目标 arm-linux-musleabihf
#   2. 强校验单二进制 <= 500 KB (512,000 B)
#   3. 校验/汇集 kws_weights.bin.xz 与 kws_graph.flat.bin.xz、脚本与配置模板到 build/release/
#   4. 强校验 /data 持久化部署包总占用 <= 4.0 MiB (4,194,304 B) 并生成 SHA256SUMS.txt

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
if [ -n "${ZIG:-}" ] && [ -x "${ZIG}" ]; then
    :
elif command -v zig >/dev/null 2>&1; then
    ZIG="$(command -v zig)"
elif [ -x "$HOME/.local/share/mise/installs/zig/0.17.1/bin/zig" ]; then
    ZIG="$HOME/.local/share/mise/installs/zig/0.17.1/bin/zig"
else
    echo "ERROR: zig 0.17.1 not found in PATH (set ZIG=/path/to/zig)"
    exit 1
fi

BIN_MAX_BYTES=512000        # 500 KiB 硬红线
DATA_MAX_BYTES=4194304      # 4.0 MiB 硬红线

RELEASE_DIR="$ROOT_DIR/build/release"
PACKED_DIR="$ROOT_DIR/build/packed"

cd "$ROOT_DIR"

if [ -f "$ROOT_DIR/src/assets/index.html" ]; then
    gzip -9 -n -c "$ROOT_DIR/src/assets/index.html" > "$ROOT_DIR/src/assets/index.html.gz"
fi

echo "==> [1/5] 运行宿主机全量单测 (zig build test)"
"$ZIG" build test

echo "==> [2/5] 构建主力目标 (aarch64-linux-musl + cortex_a53, ReleaseSmall + strip)"
"$ZIG" build
"$ZIG" build size-check

echo "==> [3/5] 构建 32 位回退目标 (arm-linux-musleabihf + cortex_a53)"
"$ZIG" build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -p zig-out-arm32

echo "==> [4/5] 组装 /data 发布包至 $RELEASE_DIR"
rm -rf "$RELEASE_DIR"
mkdir -p "$RELEASE_DIR/arm32"

cp "$ROOT_DIR/zig-out/bin/xiaoai-zig" "$RELEASE_DIR/xiaoai-zig"
cp "$ROOT_DIR/zig-out-arm32/bin/xiaoai-zig" "$RELEASE_DIR/arm32/xiaoai-zig"
cp "$ROOT_DIR/scripts/init_lx06.sh" "$RELEASE_DIR/init_lx06.sh"
cp "$ROOT_DIR/config.ini.example" "$RELEASE_DIR/config.ini.example"
chmod 755 "$RELEASE_DIR/xiaoai-zig" "$RELEASE_DIR/arm32/xiaoai-zig" "$RELEASE_DIR/init_lx06.sh"

# 确保 xz 权重与平坦图存在（缺则压缩原始产物）
if [ ! -f "$PACKED_DIR/kws_weights.bin.xz" ]; then
    if [ -f "$PACKED_DIR/kws_weights.bin" ]; then
        xz -9e -k "$PACKED_DIR/kws_weights.bin"
    else
        echo "ERROR: 缺少 $PACKED_DIR/kws_weights.bin.xz，请先运行 tools/export_kws_weights.py"
        exit 1
    fi
fi
if [ ! -f "$PACKED_DIR/kws_graph.flat.bin.xz" ]; then
    if [ -f "$PACKED_DIR/kws_graph.flat.bin" ]; then
        xz -9e -k "$PACKED_DIR/kws_graph.flat.bin"
    else
        echo "ERROR: 缺少 $PACKED_DIR/kws_graph.flat.bin.xz，请先运行 tools/flatten_onnx.py"
        exit 1
    fi
fi

cp "$PACKED_DIR/kws_weights.bin.xz" "$RELEASE_DIR/kws_weights.bin.xz"
cp "$PACKED_DIR/kws_graph.flat.bin.xz" "$RELEASE_DIR/kws_graph.flat.bin.xz"

echo "==> [5/5] 体积红线终审与 SHA-256 清单"
file_size() {
    wc -c < "$1" | tr -d ' '
}

BIN_SZ=$(file_size "$RELEASE_DIR/xiaoai-zig")
ARM32_SZ=$(file_size "$RELEASE_DIR/arm32/xiaoai-zig")
WZ_SZ=$(file_size "$RELEASE_DIR/kws_weights.bin.xz")
GR_SZ=$(file_size "$RELEASE_DIR/kws_graph.flat.bin.xz")
INIT_SZ=$(file_size "$RELEASE_DIR/init_lx06.sh")
CFG_SZ=$(file_size "$RELEASE_DIR/config.ini.example")
DATA_TOTAL=$((BIN_SZ + WZ_SZ + GR_SZ + INIT_SZ + CFG_SZ))

printf "  xiaoai-zig (aarch64)  : %9d B (<= %d B)\n" "$BIN_SZ" "$BIN_MAX_BYTES"
printf "  xiaoai-zig (arm32)    : %9d B\n" "$ARM32_SZ"
printf "  kws_weights.bin.xz    : %9d B\n" "$WZ_SZ"
printf "  kws_graph.flat.bin.xz : %9d B\n" "$GR_SZ"
printf "  init_lx06.sh          : %9d B\n" "$INIT_SZ"
printf "  config.ini.example    : %9d B\n" "$CFG_SZ"
printf "  ---------------------------------------------\n"
printf "  /data 总部署体积      : %9d B (%.2f MiB / 4.00 MiB)\n" \
    "$DATA_TOTAL" "$(awk "BEGIN { printf \"%.2f\", $DATA_TOTAL / 1048576 }")"

if [ "$BIN_SZ" -gt "$BIN_MAX_BYTES" ]; then
    echo "FAIL: aarch64 二进制超过 500 KB 红线 ($BIN_SZ > $BIN_MAX_BYTES)"
    exit 1
fi
if [ "$DATA_TOTAL" -gt "$DATA_MAX_BYTES" ]; then
    echo "FAIL: /data 部署总体积超过 4.0 MiB 红线 ($DATA_TOTAL > $DATA_MAX_BYTES)"
    exit 1
fi

(
    cd "$RELEASE_DIR"
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum xiaoai-zig kws_weights.bin.xz kws_graph.flat.bin.xz init_lx06.sh config.ini.example > SHA256SUMS.txt
    else
        shasum -a 256 xiaoai-zig kws_weights.bin.xz kws_graph.flat.bin.xz init_lx06.sh config.ini.example > SHA256SUMS.txt
    fi
)

echo "✅ 发布包构建与双红线终审全部通过：$RELEASE_DIR"
cat "$RELEASE_DIR/SHA256SUMS.txt"
