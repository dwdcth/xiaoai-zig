#!/usr/bin/env bash
# 小米小爱音箱 Pro（LX06）原厂 SquashFS 最小化打补丁与重打包脚本
#
# 设计原则：「读自己的、改自己的」
#   - 不替换任何原厂 ELF 可执行文件或内核，仅做 6 处最小补丁：
#     1. 开启 Dropbear SSH（移除 release/bluetooth/ssh_en 限制，默认 root 密码 open-xiaoai）
#     2. 串口 ttyS0 免密 ash + PAM 切回 pam_unix.so
#     3. 禁用自动 OTA（ota / flash.sh / crontabs / wireless）防覆盖补丁
#     4. /etc/rc.local 挂载开机自启钩子 /data/init.sh
#     5. /etc/asound.conf & /etc/asound.conf.dts 添加 dsnoop 共享录音别名 noop (48k/8ch/S32_LE)
#     6. libxaudio_engine.so 原地 6 字节补丁：hw:0,3 -> noop\0\0（让原厂小爱与 xiaoai-zig 共享 6 麦）
#   - 重打包时显式补齐 dev/console 字符设备节点（5,1），避免 macOS 非 root 打包导致无法开机。
#
# 用法：
#   ./scripts/patch_lx06_firmware.sh <原厂_system.bin_或_.squashfs> [输出_patched.squashfs]
#
# 依赖：unsquashfs、mksquashfs（macOS: brew install squashfs；Debian/Ubuntu: apt install squashfs-tools）、python3

set -euo pipefail

if [ $# -lt 1 ]; then
    echo "用法: $0 <stock_system.bin|squashfs> [output_patched.squashfs]"
    exit 1
fi

INPUT_IMG="$1"
OUTPUT_IMG="${2:-LX06-patched.squashfs}"
MAX_PART_BYTES=$((40 * 1024 * 1024)) # LX06 system0/system1 分区硬上限 40 MiB

for cmd in unsquashfs mksquashfs python3; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "ERROR: 缺少依赖命令 $cmd"
        exit 1
    fi
done

if [ ! -f "$INPUT_IMG" ]; then
    echo "ERROR: 输入镜像不存在: $INPUT_IMG"
    exit 1
fi

WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT
ROOTFS="$WORKDIR/squashfs-root"

echo "==> [1/4] 校验并解包原厂 SquashFS: $INPUT_IMG"
unsquashfs -s "$INPUT_IMG" | head -n 8
# macOS 非 root 无法 mknod，-ignore-errors 跳过原镜像里的 /dev/console（重打包时用 -p 精确补回）
unsquashfs -no-xattrs -d "$ROOTFS" "$INPUT_IMG" || true
if [ ! -f "$ROOTFS/etc/rc.local" ] || [ ! -f "$ROOTFS/usr/lib/libxaudio_engine.so" ]; then
    echo "ERROR: 解包结果不完整，请确认输入文件为 LX06 system 分区 SquashFS 镜像"
    exit 1
fi

echo "==> [2/4] 应用 6 项最小补丁（保持原厂 ELF 与权限不变）"

# 1) 开启 Dropbear SSH + 设置 root 密码为 open-xiaoai
python3 - "$ROOTFS" <<'PYEOF'
import os, re, sys

root = sys.argv[1]

def edit(rel, fn):
    p = os.path.join(root, rel)
    if not os.path.exists(p):
        print(f"  [skip] missing {rel}")
        return
    with open(p, "r", encoding="utf-8", errors="surrogateescape") as f:
        s = f.read()
    s2 = fn(s)
    with open(p, "w", encoding="utf-8", errors="surrogateescape") as f:
        f.write(s2)
    print(f"  [patch] {rel}")

# 1a. /etc/shadow -> root 密码设为 open-xiaoai (MD5 crypt)
edit("etc/shadow", lambda s: re.sub(
    r"^root:[^:]*:",
    "root:$1$open-xia$nLuyH2rHYhdlW4Oy4DiqV0:",
    s,
    count=1,
    flags=re.M,
))

# 1b. /etc/init.d/dropbear -> 解除 release/ssh_en/bluetooth 禁用限制
def patch_dropbear(s):
    s = s.replace('echo "validation failed"\n\t\treturn 1', 'echo "validation failed and skip"')
    s = re.sub(r'^\s*\[\s*"\$\{enable\}"\s*=\s*"0"\s*\]\s*&&\s*return\s+1\s*$', '', s, flags=re.M)
    s = re.sub(
        r'config_get enable "\$1" enable 1\s*\n\s*\[\s*"\$\{enable\}"\s*=\s*"1"\s*\]\s*&&\s*interfaces=" \$\{interface\} \$\{interfaces\}"',
        'interfaces=" ${interface} ${interfaces}"',
        s,
    )
    s = re.sub(
        r'start_service\(\)\s*\{\s*.*?(?=\[ -s /data/etc/dropbear/dropbear_rsa_host_key \])',
        'start_service()\n{\n\tmkdir -p /data/etc/dropbear\n\t',
        s,
        flags=re.S,
    )
    return s
edit("etc/init.d/dropbear", patch_dropbear)

# 确保 dropbear 开机自启软链存在
rcd = os.path.join(root, "etc/rc.d")
os.makedirs(rcd, exist_ok=True)
for link in ("S50dropbear", "K50dropbear"):
    lp = os.path.join(rcd, link)
    if not os.path.lexists(lp):
        os.symlink("../init.d/dropbear", lp)
        print(f"  [link] etc/rc.d/{link}")

# 2) 串口 ttyS0 + PAM
edit("etc/inittab", lambda s: s.replace("ttyS0::askfirst:/bin/login", "ttyS0::askfirst:/bin/ash --login"))
def patch_pam(s):
    s = s.replace("auth sufficient libmico-pam.so", "# auth sufficient libmico-pam.so")
    s = s.replace("account sufficient libmico-pam.so", "# account sufficient libmico-pam.so")
    s = re.sub(r"^#\s*(auth\s+\[success=1 default=ignore\]\s+pam_unix\.so\s+nullok_secure)", r"\1", s, flags=re.M)
    return s
edit("etc/pam.d/common-auth", patch_pam)

# 3) 屏蔽自动 OTA（防官方静默升级冲掉补丁）
edit("etc/crontabs/root", lambda s: re.sub(r"^(\*\s+3\s+\*\s+\*\s+\*\s+/bin/ota\b)", r"# \1", s, flags=re.M))
edit("bin/ota", lambda s: s
    .replace("download_upgrade() {\n", 'download_upgrade() {\n    logger -t ota -p 3 "download upgrade failed"\n    return 1\n\n', 1)
    .replace("upgrade() {\n", 'upgrade() {\n    logger -t ota -p 3 "no upgrade"\n    return 1\n\n', 1)
)
edit("bin/flash.sh", lambda s: s.replace(
    "upgrade_param_check() {\n",
    'upgrade_param_check() {\n\tklogger "no upgrade"\n\treturn 1\n\n',
    1,
))
edit("etc/init.d/wireless", lambda s: re.sub(
    r'(identity=\$4\s*\n\s*\n)(?=\s*trylock "ota")',
    r'\1    echo "download_fail"\n    exit 3;\n\n',
    s,
    count=1,
))

# 4) /etc/rc.local 挂载 /data/init.sh 自启入口
def patch_rclocal(s):
    hook = '[ -f "/data/init.sh" ] && sh /data/init.sh >/dev/null 2>&1 &'
    if hook in s:
        return s
    return s.replace("exit 0", f"{hook}\n\nexit 0", 1)
edit("etc/rc.local", patch_rclocal)

# 5) LX06 ALSA dsnoop 共享录音配置 (noop -> Capture -> hw:0,3 48k/8ch/S32_LE)
ASOUND_SNIPPET = """
pcm.dis {
\ttype plug
\tslave.pcm noop
}

pcm.mico_record {
    type plug
    slave.pcm Capture
}

pcm.noop {
    type plug
    slave.pcm Capture
}

pcm.Capture {
    type plug
    slave.pcm {
        type dsnoop
        ipc_key 1024
        ipc_perm 0666
        slave {
            pcm "hw:0,3"
            rate 48000
            format S32_LE
            channels 8
            period_size 384
            buffer_size 6144
        }
    }
}
"""
for rel in ("etc/asound.conf", "etc/asound.conf.dts"):
    p = os.path.join(root, rel)
    if not os.path.exists(p):
        continue
    with open(p, "r", encoding="utf-8", errors="surrogateescape") as f:
        s = f.read()
    if "pcm.noop" not in s:
        marker = 'defaults.pcm.rate_converter'
        if marker in s:
            s = s.replace(marker, ASOUND_SNIPPET + "\n" + marker, 1)
        else:
            s = s + "\n" + ASOUND_SNIPPET
        with open(p, "w", encoding="utf-8", errors="surrogateescape") as f:
            f.write(s)
        print(f"  [patch] {rel} (+dsnoop noop)")

# 6) libxaudio_engine.so 6 字节二进制补丁：hw:0,3 -> noop\0\0（不改变 ELF 长度与偏移）
so_path = os.path.join(root, "usr/lib/libxaudio_engine.so")
with open(so_path, "rb") as f:
    raw = f.read()
old = b"hw:0,3"
new = b"noop\x00\x00"
cnt = raw.count(old)
if cnt == 0:
    if b"noop\x00\x00" in raw:
        print("  [ok] usr/lib/libxaudio_engine.so already patched")
    else:
        raise RuntimeError("hw:0,3 not found in libxaudio_engine.so")
else:
    raw2 = raw.replace(old, new)
    assert len(raw2) == len(raw)
    with open(so_path, "wb") as f:
        f.write(raw2)
    print(f"  [patch] usr/lib/libxaudio_engine.so ({cnt}x hw:0,3 -> noop\\0\\0)")
PYEOF

echo "==> [3/4] 按原厂参数重打包 SquashFS（xz + 128K + 补齐 dev/console 设备节点）"
rm -f "$OUTPUT_IMG"
mksquashfs "$ROOTFS" "$OUTPUT_IMG" \
    -comp xz -b 128K -noappend -all-root -no-xattrs \
    -p "dev d 755 0 0" \
    -p "dev/console c 600 0 0 5 1" \
    -p "dev/null c 666 0 0 1 3" >/dev/null

echo "==> [4/4] 校验分区上限（<= 40 MiB）与 SHA-256"
SZ=$(wc -c < "$OUTPUT_IMG" | tr -d ' ')
printf "  输出镜像: %s (%d B / %.2f MiB, 上限 40.00 MiB)\n" \
    "$OUTPUT_IMG" "$SZ" "$(awk "BEGIN { printf \"%.2f\", $SZ / 1048576 }")"
if [ "$SZ" -gt "$MAX_PART_BYTES" ]; then
    echo "FAIL: 镜像超过 40 MiB 分区上限 ($SZ > $MAX_PART_BYTES)"
    exit 1
fi
if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$OUTPUT_IMG"
else
    shasum -a 256 "$OUTPUT_IMG"
fi
echo "✅ 最小化补丁镜像构建完成！请务必只刷入其中一个 A/B 槽位（保留另一槽位作纯原厂备胎）。"
