# xiaoai-zig

**小米小爱音箱 Pro（LX06）纯 Zig 零依赖融合客户端**：单二进制 **`332 KB`**，在 **115 MiB 内存 / 13.4 MiB `/data` 闪存 / Linux 4.9.61** 的嵌入式音箱上，零外部运行时库（无 ONNX Runtime、无 sherpa-onnx、无 OpenSSL、无 Python、无 Node.js）完整实现：

- **与原厂「小爱同学」无损共存**：通过 ALSA `dsnoop` 共享 6 麦采集 + 30ms 日志监听主动让路，米家控制与原厂能力丝毫不损；
- **LX06 专属 6 麦 DSP 流水线**：48k/8ch 跨通道 8-lane NEON 31-tap Kaiser FIR 降采样 + 12 向分数延迟波束成形 + 抗电视心形零点 + 1024 点双实数合并 FFT 混合精度 `SubbandAec`（真回采 `ch7`）+ 首字零削波因果 `KwsAgc`；
- **纯 Zig 离线 Zipformer KWS 唤醒引擎**：静态 Shape 折叠（`1,679` 运行时节点）+ `.ReleaseFast` 热内核（L1 面板打包 `6×8` NEON FMA + `4×16` `smlal` + 行级 im2col），实测 **`132.5 ms / 320 ms`**（单核负载仅 ~41%，**`overruns = 0`**），支持**网页自定义中英文唤醒词**（自动拼音转 263 音素 + 热重载）；
- **零额外权重家庭声纹 + 老人/小孩零样本识别**：唤醒瞬间 `< 2 ms` 识别家庭成员与老人/小孩/成年男女，并自动把说话人身份与沟通风格注入豆包大模型 `system_role`；
- **双云端协议支持**：豆包 O2 实时语音大模型（纯 Zig `std.crypto.tls.Client` 直连 `wss`）+ `open-xiaoai` 多服务端 WebSocket/RPC（兼容小智等服务端）；
- **内置局域网网页控制台（`:8080`）**：手机/电脑浏览器直接录声纹、改唤醒词、调增益、填 API Key 并持久化写入 `/data/xiaoai-zig/config.ini`，保存即热生效。

---

## 一、实机实测指标（LX06 · Amlogic A113X 4×Cortex-A53 · 固件 1.94.41 · `v0.7.0`）

| 指标 | 实测数据 (`v0.7.0`) | 硬件/预算红线 |
|---|---:|---:|
| `xiaoai-zig` 单二进制（`aarch64-linux-musl`, strip） | **332,200 B (324.4 KiB)** | ≤ 500 KiB |
| `arm32` 回退二进制（`arm-linux-musleabihf`） | **380,100 B (371.2 KiB)** | 构建绿灯 |
| `/data` 持久化总占用（二进制 + 双 `.xz` 模型 + 脚本 + 配置） | **3.37 MiB** | ≤ 4.00 MiB |
| 真机运行常驻内存 (`VmRSS`) | **11.7 MiB**（3 线程） | 可用内存 ~51 MiB |
| `/tmp` 运行时解压模型（`tmpfs` 物理内存） | **4.10 MiB** | 零丢包低占 |
| 6 麦 DSP 延迟（90 ms / 块） | **1.67 ms** | 90 ms |
| Zipformer Encoder + RNN-T Beam（320 ms / 步） | **132.5 ms + 5.9 ms** | 320 ms（`overruns = 0`） |
| 声纹 + 老人/小孩提取（2 秒语音） | **39.3 ms**（2 KB 栈帧） | 唤醒瞬间异步零感 |
| 内置 `--unxz` 解压两份模型（纯 Zig LZMA2） | **2 秒** | 固件默认无 `unxz` |

---

## 二、快速上手（怎么用）

### 第 1 步：开启音箱 SSH 与共享 6 麦补丁

如果你尚未开启 LX06 的 SSH 与 `dsnoop` 共享录音，请先阅读完整刷机与打补丁教程：
- 👉 **[LX06 1.94.41 安全打补丁与刷机指南](docs/FIRMWARE_PATCH.md)**
- 可直接从 [GitHub Releases](../../releases) 下载 `1.94.41` **原厂镜像** 与 **已打补丁镜像**，也可用 [scripts/patch_lx06_firmware.sh](scripts/patch_lx06_firmware.sh) 对自己读出的原厂镜像一键打最小补丁。

### 第 2 步：部署 `xiaoai-zig` 到音箱 `/data/xiaoai-zig/`

从 [GitHub Releases](../../releases) 下载发布包（或自行执行 `./scripts/build_release.sh` 在 `build/release/` 生成），上传到音箱：

```bash
# 假设音箱局域网 IP 为 192.168.1.100（默认 SSH 密码 open-xiaoai）
tar -C build/release -cf - \
  xiaoai-zig kws_weights.bin.xz kws_graph.flat.bin.xz init_lx06.sh config.ini.example SHA256SUMS.txt \
  | ssh root@192.168.1.100 '
    set -e
    mkdir -p /data/xiaoai-zig
    tar -xf - -C /data/xiaoai-zig
    cd /data/xiaoai-zig
    chmod 755 xiaoai-zig init_lx06.sh
    sha256sum -c SHA256SUMS.txt
    [ -f config.ini ] || cp config.ini.example config.ini
    # 注册开机自启（保留已有 /data/init.sh 内容）
    grep -q "/data/xiaoai-zig/init_lx06.sh" /data/init.sh 2>/dev/null || printf "\n[ -x /data/xiaoai-zig/init_lx06.sh ] && /data/xiaoai-zig/init_lx06.sh start </dev/null >/dev/null 2>&1 &\n" >> /data/init.sh
    chmod 755 /data/init.sh
    /data/xiaoai-zig/init_lx06.sh start
  '
```

### 第 3 步：打开网页控制台配置与录声纹

手机或电脑连上同一 Wi-Fi，浏览器访问：

```text
http://<音箱IP>:8080/
```

页面包含 3 个标签页：
1. **实时监控**：查看 6 麦声源方位（0..11）、抗电视状态、AEC/AGC、丢包计数、最近唤醒词与当前说话人识别结论；支持灯环自检与一键让位原生小爱。
2. **声纹与老人/小孩识别**：
   - 输入家庭成员称呼（如 `爷爷`、`小明`、`妈妈`）、身份标签（`自动声学识别 / 小孩 / 老人 / 成年女性 / 成年男性`）与专属人设提示词，点击 **「🎙 开始录制 3 秒并注册」**，对着音箱正常说 3 秒话即可完成注册（同名重复录制会自动做多样本质心融合，越录越准）；
   - 点击 **「🧪 2 秒现场识别测试」** 可实时查看各成员相似度与零样本人群判定，声纹模板落盘至 `/data/xiaoai-zig/voiceprints.dat`。
3. **大模型与音频配置**（全部校验后写入 `/data/xiaoai-zig/config.ini`，除改端口外均保存即热生效）：
   - **自定义唤醒词**：支持一键快捷词，或直接写 `词名=带数字声调拼音`（如 `小智小智=xiao3 zhi4 xiao3 zhi4`、`你好小美=ni3 hao3 xiao3 mei3`），也支持英文 CMU 音素（如 `HH EY1 S IH1 R IY0 :2.2 #0.15 @HEY_SIRI`），自动生成儿童/老人轻声变体并保留 6 条退出指令；
   - **豆包 O2 实时语音**：填入火山 `X-Api-Key`、音色、基础人设与联网搜索 Key；
   - **open-xiaoai**：填入服务端 `ws://...` 地址与多服务切换词；
   - **6 麦增益与安全**：调整 `s32_shift`（`14`=原厂、`13`=儿童/远场推荐、`12`=极高）、`playback_gain`、唤醒/声纹阈值及可选网页访问口令。

### 常用运维与一键恢复原厂

```bash
ssh root@<音箱IP> /data/xiaoai-zig/init_lx06.sh status    # 查看运行状态
ssh root@<音箱IP> tail -f /tmp/xiaoai-zig/xiaoai-zig.log  # 查看实时日志
ssh root@<音箱IP> /data/xiaoai-zig/init_lx06.sh restart   # 重启服务
ssh root@<音箱IP> /data/xiaoai-zig/init_lx06.sh restore   # 一键停用并恢复纯原厂小爱
```

---

## 三、为啥这么设计（架构决策拆解）

### 1. 为什么用纯 Zig 零依赖重写，而不是沿用 C++/Python/Go？
LX06 硬件资源非常紧凑：**115 MiB 内存（原生小爱占用后仅余 ~51 MiB）+ 13.4 MiB `/data` UBIFS 闪存（仅余 ~9 MiB）**，且系统是 **64 位 aarch64 内核 + 32 位 ARMv7 glibc 2.25 老旧用户态**。
- 传统方案（C++ + ONNX Runtime + sherpa-onnx + OpenSSL + WebRTC APM）仅依赖库和二进制就要十几 MB，放不进 `/data`，运行内存动辄 40+ MiB 容易触发 OOM；
- 纯 Zig 静态链接 `aarch64-linux-musl` 不依赖音箱上任何 `.so`，直接跑在 64 位 Cortex-A53 原生指令集上（享受完整 32 个 NEON 寄存器），同时通过子进程管道对接系统自带的 32 位 `arecord`/`aplay`/`ubus`；
- 把 Zipformer 解释器、Kaldi Fbank、6 麦 DSP、TLS 1.3、WebSocket、声纹引擎、内置 `--unxz` 和预 Gzip 中文 Web UI 全部打进一个 **`332 KB`** 的可执行文件。

### 2. 为什么坚持「共存让路」而不是劫持 `speech.usock` 杀掉原生小爱？
很多早期改装直接停掉或劫持 `mipns-xiaomi`，代价是原厂小爱控制米家设备、蓝牙/闹钟/童锁联动全部残废，一旦外网断了音箱直接变哑巴。
本项目的融合架构：
- **音频采集共享**：通过 `asound.conf` 的 `dsnoop`（`noop`）+ `libxaudio_engine.so` 6 字节补丁，两套系统同时读取 48k/8ch 音频互不抢锁；
- **80ms 级主动让位**：[lx06.zig](src/system/lx06.zig) 每 30ms 轻量轮询 `/tmp/log/messages`（兼容 `1.94.41` `SpeakStream` 流式日志），一旦检测到原厂「小爱同学」唤醒，立即代际递增打断自播报 `aplay`、置豆包取消围栏、只熄灭自己使用的 `L2/L3` 灯环（绝不碰原生 `L1`），静默让位 2 秒后自动重武装；
- 任何时候执行 `init_lx06.sh restore` 即可零残留回到纯原厂状态。

### 3. 为什么专门针对 LX06 重做 6 麦 DSP，而不是直接录 16k 单声道？
实测 LX06 硬件总线（详见 [docs/audit/lx06-dsp-protocol.md](docs/audit/lx06-dsp-protocol.md)）有 4 个极其隐蔽的坑：
1. **8 通道真实分布**：`ch0..ch5` 是顶部半径 `3.50 cm` 正六边形的 **6 颗物理麦克风**（`+150° / +90° / +30° / -30° / -90° / -150°`），`ch6` 是空槽，`ch7` 才是功放回采参考（且有效数据在 **高 16 位 `>>16`**）。上游某些移植误把物理 4 号麦 `ch3` 当回采，导致 AEC 把说话人自己当回声消掉；
2. **ALSA 重采样截断陷阱**：ALSA `speexrate_medium` 会先截断 `S32_LE` 为 `S16`，把低位有效麦信号抹零，因此必须原生 `48 kHz / S32_LE / 8ch` 采集，在应用层用 31-tap Kaiser FIR 做 3:1 降采样（[resample.zig](src/audio/resample.zig)）；
3. **3.5 kHz 零点与抗电视**：简单 6 麦平均在 3.5 kHz 处存在 Bessel $J_0$ 空间零点，且客厅电视会持续干扰。因此实现 12 方向分数延迟 DSB + 250 帧漏桶判定 + 心形零点定向抑制电视声源（[beamformer.zig](src/audio/beamformer.zig)）；
4. **自播报打断与儿童/远场唤醒**：播放中启用 1024 点每 4 帧高斯消元的 `SubbandAec` 消除喇叭回声；KWS 通路采用**无 lookahead 的帧内因果 `KwsAgc`**，彻底杜绝静默后首字被高增益削波的问题（[aec_agc.zig](src/audio/aec_agc.zig)）。

### 4. 为什么自己实现 XGF1 离线平坦图解释器与 NEON 实机调优？
模型采用 `sherpa-onnx-kws-zipformer-zh-en-3M`（chunk-16 / left-64 / int8），但直接带 ONNX Runtime 体积超标 20 倍。我们用离线脚本将权重导出为 64B 对齐的 `XZW1`（xz 压缩后 `3.26 MiB`），将计算图压平为无元数据定长二进制 `XGF1`（xz 压缩后 `169 KB`），并在纯 Zig 中实现 45 算子解释器（[graph.zig](src/kws/graph.zig)）。

在 LX06 真机实测过程中，针对 Cortex-A53 与 Linux 4.9.61 做了多项硬核优化：
- **Linux 4.9.61 缺 `statx` 兼容**：Zig 0.17 `file.stat()` 默认调 `statx`（Linux 4.11+）会报 `ENOSYS`，在 [lx06.zig](src/system/lx06.zig) 改用 `lseek`/`llseek` 查长度 + 文件首 64B 指纹检测日志轮转；
- **内置 `--unxz`**：LX06 `1.94.41` 固件没有 `unxz`/`xzcat`，而 `gzip` 压缩模型会突破 `/data <= 4 MiB` 红线，于是直接复用 Zig 标准库 `std.compress.xz` 内置解压子命令，仅增 13 KB 代码，真机 2 秒无损解压；
- **18× 实机提速 + 65% 内存削减**：
  - 零拷贝 `MAP_SHARED` 只读 mmap 权重 + 拓扑活跃区间复用 + `Section` 定额单块 16B 对齐 slab + 512 KiB 环形缓冲 → `VmRSS` 从初版 `33.5 MiB` 压降至 **`11.7 MiB`**；
  - 静态 `Shape` 常量折叠（裁剪 `1,180` 个死节点与 `768 KB` 冗余 `Slice_565`）+ `.ReleaseFast` 独立热内核模块（`4×16` NEON `smlal` 批次折叠 `MatMulInteger` 仅 **`12.9 ms`**、L1 面板打包 `6×8` NEON FMA GEMM、行级 8 对齐 im2col、`8-lane` NEON `DynamicQuantizeLinear`、256 点半长实数 RFFT）→ 单步推理从初版 `~2,500 ms` 压至 **`132.5 ms / 320 ms`**（单核负载 ~41%，`overruns = 0`），且黄金余弦升至 **`min_cos = 0.99950`（12/12 步达标）**。

### 5. 为什么用「双分支零权重声纹 + 零样本声学分类」识别老人和小孩？
在 4 MiB `/data` 预算下无法再塞入 20+ MB 的 CAM++/ECAPA-TDNN 声纹大模型。实际上我们在唤醒时**已经算完了** 80-Mel Fbank 和 Zipformer Encoder 的 320 维深层隐状态：
- [voiceprint.zig](src/kws/voiceprint.zig) 在唤醒瞬间抓取唤醒前 1.6 秒干净 6 麦波束语音，提取 **64 维文本无关声学特征**（20 维去能量 MFCC 均值/标准差 + 12 维 Δ-MFCC + YIN 基频 F0 / 抖动 Jitter / 清晰度 HNR / 频谱倾斜 / 慢速音节调制率）+ **32 维 Zipformer 隐状态池化**，拼成 96 维声纹（16 位家庭成员满载仅 9.5 KB）；
- 对未注册的访客也能零样本区分儿童（高 F0 + 上移共振峰）与老人（低高频倾斜 + 颤音微扰 + 气息声 + 较慢音节调制），已注册成员显式标注身份优先；
- 识别结论自动拼入豆包 O2 `StartSession` 的 `system_role`（[doubao_o2.zig](src/client/doubao_o2.zig)），让云端大模型真正「听声识人」，对老人自动放缓语速、用词通俗，对小孩自动切换温柔有趣的互动方式。

---

## 四、从源码构建（开发者）

需要 **Zig `0.17.1`**（模型权重导出可选 Python 3 + `onnx`/`onnxruntime`）：

```bash
# 运行全部 60 项宿主机单元测试（含黄金向量、WAV 端到端唤醒、DSP、声纹与网页测试）
zig build test

# 构建主力目标（aarch64-linux-musl + cortex_a53, ReleaseSmall + strip）并审计 <= 500 KB 红线
zig build && zig build size-check

# 构建 32 位回退目标
zig build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -p zig-out-arm32

# 一键全量测试 + 双目标编译 + 组装 build/release/ + 双体积红线终审
./scripts/build_release.sh
```

### 仓库目录结构

```text
├── build.zig / build.zig.zon      # Zig 0.17.1 双目标构建与 500KB size-check 门禁
├── config.ini.example             # 完整配置模板（豆包 O2 / open-xiaoai / 声纹 / 网页 / 唤醒词）
├── docs/
│   ├── FIRMWARE_PATCH.md          # LX06 1.94.41 安全打补丁与刷机全流程指南
│   └── audit/                     # 协议、DSP 与 Zipformer ONNX 图逐节点审计文档
├── scripts/
│   ├── build_release.sh           # 发布构建与双体积门禁脚本
│   ├── init_lx06.sh               # BusyBox ash 三级探测与看护脚本（start/stop/status/restore）
│   └── patch_lx06_firmware.sh     # LX06 原厂 SquashFS 最小化打补丁与重打包脚本
├── src/
│   ├── audio/                     # 6 麦采集、Kaiser 降采样、12 向波束/抗电视、SubbandAec/KwsAgc
│   ├── kws/                       # FFT、Fbank、XZW1/XGF1 解释器、Zipformer、RNN-T/AC、96 维声纹
│   ├── client/                    # 豆包 O2 (纯 Zig TLS 1.3)、open-xiaoai WS/RPC、共存路由器
│   ├── system/lx06.zig            # aplay 队列、ubus LED、/tmp/log/messages 30ms 监听、Linux 4.9 兼容
│   ├── web.zig                    # 内置局域网 HTTP/1.1 控制台（实时监控/声纹录制/配置热重载）
│   ├── config.zig                 # 零分配 INI 解析、校验与序列化
│   └── main.zig                   # 主循环与内置 --unxz 入口
└── tools/                         # 离线 ONNX 图审计、XZW1 权重导出、XGF1 平坦图与黄金向量脚本
```

---

## 五、致谢与协议

本项目融合与参考了以下优秀开源项目的协议逆向与声学工程实践，特此致谢：
- [idootop/open-xiaoai](https://github.com/idootop/open-xiaoai) & `cxjava/open-xiaoai`（LX06 补丁思路与多服务端 WebSocket/RPC 协议）
- `dudulabubu/lx06-xiaomi-doubao` & `rolazd/xiaoai-doubao`（LX06 6 麦阵列坐标、`ch7` 真回采与豆包 O2 实时语音协议）
- [k2-fsa/sherpa-onnx](https://github.com/k2-fsa/sherpa-onnx) & [csukuangfj/kaldi-native-fbank](https://github.com/csukuangfj/kaldi-native-fbank)（Zipformer KWS 模型与 Kaldi Fbank 前端）

本项目源码采用 **MIT License** 开源。
