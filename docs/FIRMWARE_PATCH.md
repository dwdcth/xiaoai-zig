# 小米小爱音箱 Pro（LX06）固件 1.94.41 安全打补丁与刷机指南

> **核心原则：「读自己的、改自己的，永不动 boot0/boot1，只刷 A/B 其中一个槽位」**

## 为什么要自己打补丁（别直接刷网上的 1.94.13 镜像）

社区现有的预编译补丁镜像大多停留在 `1.94.13`。如果你手上的 LX06 已经升级到了 **`1.94.41`**，拿低版本 `system` 镜像跨版本覆盖，轻则音频库/蓝牙/配网异常，重则与本机 `boot` 分区不匹配无法开机。

同时，LX06 有两个必须踩明白的硬件/固件坑：
1. **不要碰 `boot0` / `boot1`**：较新批次的 NAND Flash 跨刷老版本 `boot` 会直接无限重启。
2. **macOS 非 root 重打包坑**：`unsquashfs` 在非 root 环境下会跳过字符设备节点 `/dev/console`，如果 `mksquashfs` 不补回 `-p "dev/console c 600 0 0 5 1"`，刷完启动阶段会直接卡死。
3. **共享 6 麦必需的 6 字节 ELF 补丁**：原厂 `libxaudio_engine.so` 直接独占打开 `hw:0,3`，必须把其中的 `hw:0,3` 原地替换为 `noop\0\0`（等长 6 字节，不破坏任何符号/偏移），并配合 `/etc/asound.conf` 的 `dsnoop`（`48kHz / 8ch / S32_LE`），才能让原生「小爱同学」与 `xiaoai-zig` **同时无冲突采集 6 麦**。
4. **`1.94.41` 流式播报变化**：`1.94.41` 把原厂 TTS 改成了空正文 `Speak` + 多条 `SpeakStream` + `FinishStream` 分包。`xiaoai-zig` 只监听 `/tmp/log/messages` 里的 `real wakeup--` / `WAKEUP_REAL:` 触发 80ms 让路，已完整免疫该变化。

---

## 本仓库 Release 提供的 `1.94.41` 固件说明

如果你确认本机当前运行的是 **LX06 固件 `1.94.41`**，可以直接从本仓库的 [GitHub Releases](../../releases) 下载：
- `LX06-1.94.41-stock.squashfs`：纯原厂未修改的 `1.94.41` `system` 分区镜像（用于核对或恢复原厂）；
- `LX06-1.94.41-patched.squashfs`：已用本仓库 [scripts/patch_lx06_firmware.sh](../scripts/patch_lx06_firmware.sh) 打好最小补丁的镜像（体积 `37.72 MiB < 40 MiB`，已在本机实测刷入并长期稳定运行，**不含任何个人公钥/账号/Wi-Fi 信息**，默认 SSH 密码 `open-xiaoai`）。

> **强烈建议**：即便使用预编译补丁镜像，刷机前依然务必先执行下面第 1 步**完整备份自己音箱的 7 个分区**，并**只刷一个槽位**！

---

## 安全操作 4 步走（macOS / Linux）

### 准备工具
- 一根带数据传输功能的 **Micro-USB 数据线**（纯充电线无法识别，音箱底部胶垫下即 Micro-USB 调试口）
- Amlogic `update` 刷机命令行工具（来自 `open-xiaoai` / Amlogic USB Burning Tool CLI）
- 如需自行解包重打包：
  ```bash
  # macOS
  brew install squashfs
  # Ubuntu / Debian
  sudo apt install squashfs-tools
  ```

### 第 1 步：抢 USB 窗口并双遍备份全部 7 个分区

1. **先拔掉音箱电源**，插好 Micro-USB 数据线连到电脑。
2. 在电脑终端里循环监听 Amlogic 0.2~0.6 秒的烧录窗口：
   ```bash
   while true; do update identify && break; sleep 0.1; done
   ```
3. **立刻给音箱通电**，看到 `identify` 返回设备即成功进入 U-Boot USB 模式。
4. 查看当前启动槽位（假设当前在 `system1`，则优先只改 `system1`，保留 `system0` 作为纯原厂备胎）：
   ```bash
   update bulkcmd "printenv active_slot"
   update bulkcmd "store size bootloader"
   update bulkcmd "store size tpl"
   update bulkcmd "store size boot0"
   update bulkcmd "store size boot1"
   update bulkcmd "store size system0"
   update bulkcmd "store size system1"
   update bulkcmd "store size data"
   ```
5. 按实测分区尺寸导出全部 7 个分区，对准备修改的 `system1` 读**两遍**比对 SHA-256 确保 USB 传输零比特错：
   ```bash
   mkdir -p fw_backup && cd fw_backup
   update mread store bootloader normal 0x200000  bootloader.bin
   update mread store tpl        normal 0x800000  tpl.bin
   update mread store boot0      normal 0x600000  boot0.bin
   update mread store boot1      normal 0x600000  boot1.bin
   update mread store system0    normal 0x2800000 system0.bin
   update mread store system1    normal 0x2800000 system1_pass1.bin
   update mread store system1    normal 0x2800000 system1_pass2.bin
   update mread store data       normal 0x1400000 data.bin
   shasum -a 256 system1_pass1.bin system1_pass2.bin
   ```
   确认 `system1_pass1.bin` 与 `system1_pass2.bin` 的 SHA-256 **完全一致**，妥善保存整个 `fw_backup/`（注意 `data.bin` 含个人 Wi-Fi 与米家 Token，切勿外传）。

### 第 2 步：对自己的原厂镜像打最小补丁

直接运行本仓库脚本（适用于 `1.94.41` 及同系 `1.94.xx`）：

```bash
./scripts/patch_lx06_firmware.sh fw_backup/system1_pass1.bin LX06-1.94.41-patched.squashfs
```

脚本仅改动 6 项最小内容，其余原厂 ELF 与权限原封不动：
1. 开启 Dropbear SSH，设 `root` 密码为 `open-xiaoai`；
2. 串口 `ttyS0` 改为 `ash --login`，PAM 启用 `pam_unix.so`；
3. 屏蔽 `bin/ota`、`bin/flash.sh`、`crontabs/root` 与 `init.d/wireless` 自动 OTA；
4. `/etc/rc.local` 添加 `[ -f "/data/init.sh" ] && sh /data/init.sh >/dev/null 2>&1 &`；
5. `/etc/asound.conf` 与 `/etc/asound.conf.dts` 添加 `dsnoop` 共享录音通道 `noop`（`48k / 8ch / S32_LE`）；
6. `usr/lib/libxaudio_engine.so` 原地 6 字节替换 `hw:0,3` → `noop\0\0`；
7. 以 `-comp xz -b 128K` + `-p "dev/console c 600 0 0 5 1"` 重打包，并校验体积严格小于 `40 MiB`。

### 第 3 步：只刷入单个槽位并回读校验 SHA-256

假设当前活跃槽位为 `system1`（**全程绝不刷 `boot0` / `boot1` / `system0`**）：

```bash
# 1) 写入 system1
update partition system1 LX06-1.94.41-patched.squashfs

# 2) 回读同样长度并与本地镜像逐字节比对 SHA-256
SZ=$(wc -c < LX06-1.94.41-patched.squashfs | tr -d ' ')
HEX_SZ=$(printf '0x%x' "$SZ")
update mread store system1 normal "$HEX_SZ" verify_readback.bin
shasum -a 256 LX06-1.94.41-patched.squashfs verify_readback.bin
```

确认两个 SHA-256 **100% 一致**后重启音箱：

```bash
update bulkcmd "reset"
```

### 第 4 步：验证 SSH 并配置持久化免密登录（从此可拔掉 USB 线）

等音箱联网重启后，在路由器后台或用 `arp -a` 找到音箱 IP（例如 `192.168.1.100`）：

```bash
# 默认密码：open-xiaoai
ssh root@192.168.1.100
```

推荐立刻配置持久化免密公钥（因为根分区是只读 SquashFS，通过 `/data/init.sh` 做 `bind mount`）：

```bash
# 在音箱 SSH 内执行（把下面替换为你自己的 ~/.ssh/id_rsa.pub 内容）
mkdir -p /data/etc/dropbear
cat <<'EOF' > /data/etc/dropbear/authorized_keys
ssh-rsa AAAA...你的公钥...
EOF
chmod 600 /data/etc/dropbear/authorized_keys

cat <<'EOF' > /data/init.sh
#!/bin/sh
if [ -f /data/etc/dropbear/authorized_keys ] && ! grep -q " /etc/dropbear/authorized_keys " /proc/mounts; then
    mount -o bind /data/etc/dropbear/authorized_keys /etc/dropbear/authorized_keys
fi
EOF
chmod 755 /data/init.sh
sh /data/init.sh
```

验证免密登录成功后，**USB 线就可以彻底拔掉了**，接下来按 [README.md](../README.md) 部署 `xiaoai-zig` 即可。

---

## 救砖回退

如果任何环节异常，随时重进 USB 刷机模式刷回你第 1 步备份的原厂镜像，或切换回未动过的另一槽位：
```bash
update partition system1 fw_backup/system1_pass1.bin
update bulkcmd "reset"
```
