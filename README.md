# xiaoai-zig + server-go（CloudWeGo Eino）

面向**小米小爱音箱 Pro（LX06）**的端侧融合语音客户端 + 局域网智能体服务端方案：

- **端侧 `xiaoai-zig`（LX06 · 纯 Zig 零依赖）**：单二进制 **`431,576 B (421.5 KiB)`**（门禁 `< 512,000 B`），在 **115 MiB 内存 / 13.4 MiB `/data` 闪存 / Linux 4.9.61** 上零外部运行时库运行：
  - **与原厂「小爱同学」无损共存**：ALSA `dsnoop` 共享 6 麦采集 + 30ms 日志监听主动让路，米家控制与原厂能力丝毫不损；
  - **LX06 专属 6 麦 DSP 流水线**：48k/8ch 跨通道 8-lane NEON 31-tap Kaiser FIR 降采样 + 12 向分数延迟波束成形 + 抗电视心形零点 + 1024 点混合精度 `SubbandAec`（真回采 `ch7`）+ `s32_shift` 感知因果 `KwsAgc`；
  - **纯 Zig 离线 Zipformer KWS 唤醒引擎**：静态 Shape 折叠（`1,679` 运行时节点）+ `.ReleaseFast` 热内核，支持 RNN-T Beam 剪枝前 `ContextGraph` 偏置、常驻热跑无冷启动硬重置、以及网页自定义中英文唤醒词；
  - **零额外权重家庭声纹 + 老人/小孩零样本识别**：唤醒瞬间 `< 2 ms` 识别家庭成员与人群属性；
  - **双协议支持**：`open-xiaoai` WebSocket/RPC（对接本仓 `server-go`）+ 豆包 O2 实时语音直连（纯 Zig `std.crypto.tls.Client`）；
  - **内置局域网网页控制台（`:8080`）**：实时监控、录声纹、远场参数（`s32_shift` / `kws_threshold` / `asr_gain_*` / 音素调试开关 / 唤醒词）热更新与持久化；
  - **纯内存日志轮转**：`/tmp/xiaoai-zig/xiaoai-zig.log` 写 `tmpfs`（零闪存写入），按 1 MiB / 10 分钟分片并保留最近 30 分钟。
- **服务端 `server-go`（Fold6 Debian 13 · CloudWeGo Eino 内核）**：统一网关、本地语音流水线、智能体编排、在线音乐与 `/admin/` 热配置控制台，配合 Fold6 异构本地服务（全绑 `127.0.0.1`）构成低延迟、可离线兜底的完整家庭语音助手。

---

## 一、整体架构（`xiaoai-zig` + `server-go` + Fold6 异构推理）

```text
LX06 小爱音箱 Pro (192.168.5.13)
  xiaoai-zig (421.5 KiB, 6麦AEC/波束/Zipformer KWS/96维声纹/Web :8080)
        │  WebSocket (raw_stream=1) + RPC
        ▼
Fold6 Debian 13 · server-go (*:18094 网关与 /admin/, *:18080 音乐 HTTP)
  ├─ Layer 0 零延迟反射 (internal/skill/music.go)
  │    精准物理口令直达：暂停/继续/停止/上一首/下一首/换一首(换一个/换个版本/不是这首)/音量微调
  ├─ Layer 1 CloudWeGo Eino 智能体 (internal/einoagent/)
  │    ├─ SkillPlugin：music / weather / reminder / memory / web
  │    ├─ soul.md + users/<speaker>.md 明文人设热加载 + CompactMessages 压缩
  │    ├─ SkillSelector 动态工具裁剪（离线 3B NPU 回退时仅暴露记忆 + Top-3 技能）
  │    └─ 流式护栏：ReasoningContent 剥离、CoT/虚假播放承诺拦截、[SILENT_OK] 静默退下
  ├─ Layer 2 热插拔外部技能 (server-go/skills/<name>/{skill.json,SKILL.md,run.py})
  │    JSON-Lines 子进程调用（示例：device_health），无需重新编译
  └─ 本机异构服务（均仅监听 127.0.0.1）
       ├─ 127.0.0.1:18090  mnn-asr      (Qwen3-ASR 0.6B KleidiAI)
       ├─ 127.0.0.1:18091  audiocpp-tts (Kokoro，默认 offline_only，日常优先原生 tts_play.sh)
       ├─ 127.0.0.1:18092  lxgo-server  (在线多平台搜歌 / 直链 / 下载缓存)
       └─ 127.0.0.1:18093  llama-npu    (Hexagon V75 NPU 离线回退)
```

### 近期核心能力
- **「换一首」多候选切换**：搜歌（`EinoPlaySong` / `handleLXPlayOpts`）保留最多 20 条排序候选；说「换一首 / 换一个 / 换个版本 / 不是这首 / 不是这个」时自动跨平台去重（同歌名+歌手且时长差 ≤5s）并跳过坏链，本地单曲或重启恢复时支持按歌名懒加载在线候选，歌手歌单与故事剧集仍按队列推进。
- **网络等待提示与本地秒切**：所有需要加载网络资源的播放/切歌路径（在线点歌、在线歌手、在线选集、在线「换一首」及未解析直链的「下一首」）均并发播放音箱预缓存 `/data/xiaoai-zig/tts_cache/wait_music.mp3`，严格等提示音播完再推送网络音频；Fold6 本地已有文件零提示秒切，且与 `ChatSkill` 1.2s 慢查询提示互斥防叠播。
- **VAD 防抢切与未说完短句合并**：`fast_cut_silence_ms` 可配置/禁用，`hold_rms_ratio` 自适应低底噪防止句中弱音节被截断，`speechMs < min_speech_ms` 短毛刺 400ms 快过期防回声桥接；对悬空短句（如「播放这个」「帮我放」「我想听」）暂挂 `incomplete_hold_ms` 并与后续语音自动合并（说话中自动顺延）。
- **追问窗防偷听护栏**：`kwsUtteranceCount` 按每次真实 `kws` 唤醒归零，第 2 句起（含 AI 播报中被 barge-in 打断的录音）若未显式喊「小智」均强制标为 `IsFollowUp = true`；追问窗触顶 `follow_up_max_utterance_drop_ms` 直接丢弃并关窗熄灯，每次唤醒最多允许 `max_clarify_extends` 次反问/兜底续窗，Eino 追问轮检测到旁白杂音直接返回 `[SILENT_OK]` 安静退下。
- **`/admin/` 网页实时热配置**：`http://<Fold6-IP>:18094/admin/` 支持在线可视化热调全部 VAD/防抢切/防偷听参数（`silence_ms`、`fast_cut_silence_ms`、`hold_rms_ratio`、`incomplete_hold_ms`、`incomplete_phrases`、`rms_threshold`、`min_speech_ms`、`max_utterance_ms`、`pre_roll_ms`、`wake_window_sec`、`kws_suppress_ms`、`barge_in_*`、`follow_up_max_utterance_drop_ms`、`max_clarify_extends`）以及唤醒/近音容错词表，原子写回 `config.yaml` 无需重启。

---

## 二、端侧实机指标（LX06 · Amlogic A113X 4×Cortex-A53 · 固件 1.94.41 · `v0.7.0`）

| 指标 | 实测数据 | 硬件/预算红线 |
|---|---:|---:|
| `xiaoai-zig` 单二进制（`aarch64-linux-musl`, strip） | **431,576 B (421.5 KiB)** | < 512,000 B |
| `arm32` 回退二进制（`arm-linux-musleabihf`） | **380,100 B (371.2 KiB)** | 构建绿灯 |
| `/data` 持久化总占用（二进制 + 双 `.xz` 模型 + 脚本 + 配置） | **~3.47 MiB** | ≤ 4.00 MiB |
| 真机运行常驻内存 (`VmRSS`) | **11.7 MiB**（3 线程） | 可用内存 ~51 MiB |
| `/tmp` 运行时解压模型（`tmpfs` 物理内存） | **4.10 MiB** | 零丢包低占 |
| 6 麦 DSP 延迟（90 ms / 块） | **1.67 ms** | 90 ms |
| Zipformer Encoder + RNN-T Beam（320 ms / 步） | **132.5 ms + 5.9 ms** | 320 ms（`overruns = 0`） |
| 声纹 + 老人/小孩提取（2 秒语音） | **39.3 ms**（2 KB 栈帧） | 唤醒瞬间异步零感 |
| 内置 `--unxz` 解压两份模型（纯 Zig LZMA2） | **2 秒** | 固件默认无 `unxz` |

---

## 三、快速上手（怎么用）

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
   - **6 麦增益与远场调参**：实时调整 `s32_shift`（`14`=原厂、`13`=常规、`12`=远场实测推荐）、`kws_threshold`、`kws_score`、`asr_gain_quiet_rms`、`asr_gain_max`、`kws_debug_phones` 音素调试开关、`playback_gain`、声纹阈值及可选网页访问口令。

### 第 4 步（可选）：部署 `server-go` 服务端（Fold6 Debian 13）

```bash
cd server-go
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o build/server-go-arm64 ./cmd/server
```

部署至 `/opt/server-go/`（`config.yaml` 保持 `0600`），通过 `systemd` 运行后访问 `http://<Fold6-IP>:18094/admin/` 即可热更新配置、查看记忆与会话记录、调节 VAD/防抢切/防偷听参数及唤醒容错词表。Fold6 端 OpenCL / Hexagon V75 NPU / KleidiAI 部署与本机服务配置见独立仓库 `fold6-headless-server`。

### 常用运维与一键恢复原厂

```bash
ssh root@<音箱IP> /data/xiaoai-zig/init_lx06.sh status    # 查看运行状态
ssh root@<音箱IP> tail -f /tmp/xiaoai-zig/xiaoai-zig.log  # 查看实时日志
ssh root@<音箱IP> /data/xiaoai-zig/init_lx06.sh restart   # 重启服务
ssh root@<音箱IP> /data/xiaoai-zig/init_lx06.sh restore   # 一键停用并恢复纯原厂小爱
```

---

## 四、为啥这么设计（架构决策拆解）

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

## 五、从源码构建（开发者）

### 端侧 `xiaoai-zig`

需要 **Zig `0.17.1`**（模型权重导出可选 Python 3 + `onnx`/`onnxruntime`）：

```bash
# 运行全部宿主机单元测试（含黄金向量、WAV 端到端唤醒、DSP、声纹与网页测试）
zig build test

# 构建主力目标（aarch64-linux-musl + cortex_a53, ReleaseSmall + strip）并审计 < 512,000 B 红线
zig build && zig build size-check

# 构建 32 位回退目标
zig build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -p zig-out-arm32

# 一键全量测试 + 双目标编译 + 组装 build/release/ + 双体积红线终审
./scripts/build_release.sh
```

### 服务端 `server-go`

需要 **Go**（见 [server-go/go.mod](server-go/go.mod)）：

```bash
cd server-go
go test ./...
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o build/server-go-arm64 ./cmd/server
```

### 仓库目录结构

```text
├── build.zig / build.zig.zon      # Zig 0.17.1 双目标构建与 size-check 门禁
├── config.ini.example             # LX06 配置模板（open-xiaoai / 豆包 O2 / 声纹 / 网页 / 唤醒词）
├── docs/
│   ├── FIRMWARE_PATCH.md          # LX06 1.94.41 安全打补丁与刷机全流程指南
│   └── audit/                     # 协议、DSP 与 Zipformer ONNX 图逐节点审计文档
├── scripts/
│   ├── build_release.sh           # 发布构建与双体积门禁脚本
│   ├── init_lx06.sh               # BusyBox ash 看护与 tmpfs 30 分钟日志轮转（start/stop/status/restore）
│   └── patch_lx06_firmware.sh     # LX06 原厂 SquashFS 最小化打补丁与重打包脚本
├── server-go/
│   ├── cmd/server/                # 服务端入口与模块装配
│   ├── internal/
│   │   ├── admin/                 # /admin/ 嵌入式网页台（VAD/防抢切/容错词热配置、记忆、会话、TTS 测试）
│   │   ├── agent/                 # 流式清洗（StreamSanitizer / CoT 与虚假承诺拦截）、提醒调度、联网搜索
│   │   ├── device/                # 设备会话、RPC、AISpeaking 引用计数、wait cue 预缓存播放
│   │   ├── einoagent/             # CloudWeGo Eino 智能体内核、SkillPlugin、soul.md、压缩与外部技能加载
│   │   ├── gateway/               # WebSocket 网关、鉴权、ConfigManager 热重载
│   │   ├── httpx/                 # HTTP 客户端封装
│   │   ├── memory/                # SQLite + FTS5 说话人记忆与历史存储
│   │   ├── music/                 # 本地索引、LX 在线搜索、多候选「换一首」、断点续播、HTTP 文件服务
│   │   ├── provider/              # LLM / PCM TTS 抽象与 OpenAI 兼容实现
│   │   └── skill/                 # ASR VAD（未说完合并/防偷听）、Layer-0 音乐反射、ChatSkill 编排
│   └── skills/device_health/      # 热插拔外部 JSON-Lines 技能示例
├── src/
│   ├── audio/                     # 6 麦采集、Kaiser 降采样、12 向波束/抗电视、SubbandAec/KwsAgc
│   ├── kws/                       # FFT、Fbank、XZW1/XGF1 解释器、Zipformer、RNN-T/AC、96 维声纹
│   ├── client/                    # 豆包 O2 (纯 Zig TLS 1.3)、open-xiaoai WS/RPC、共存路由器
│   ├── system/lx06.zig            # aplay 队列、ubus LED、/tmp/log/messages 30ms 监听、Linux 4.9 兼容
│   ├── web.zig                    # 内置局域网 HTTP/1.1 控制台（实时监控/声纹录制/远场调参/热重载）
│   ├── config.zig                 # 零分配 INI 解析、校验与序列化
│   └── main.zig                   # 主循环与内置 --unxz 入口
└── tools/                         # MNN OpenCL ASR 服务、离线 ONNX 审计与模型导出脚本
```

---

## 六、致谢与协议

本项目融合与参考了以下优秀开源项目的协议逆向与声学工程实践，特此致谢：
- [CloudWeGo Eino](https://github.com/cloudwego/eino)（`server-go` 流式 ReAct 智能体内核）
- [idootop/open-xiaoai](https://github.com/idootop/open-xiaoai) & `cxjava/open-xiaoai`（LX06 补丁思路与多服务端 WebSocket/RPC 协议）
- `dudulabubu/lx06-xiaomi-doubao` & `rolazd/xiaoai-doubao`（LX06 6 麦阵列坐标、`ch7` 真回采与豆包 O2 实时语音协议）
- [k2-fsa/sherpa-onnx](https://github.com/k2-fsa/sherpa-onnx) & [csukuangfj/kaldi-native-fbank](https://github.com/csukuangfj/kaldi-native-fbank)（Zipformer KWS 模型与 Kaldi Fbank 前端）

本项目源码采用 **MIT License** 开源。
