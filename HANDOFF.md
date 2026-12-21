# AI 接力交接文档：`xiaoai-zig`（LX06 纯 Zig 融合客户端）& Herdr 自动化控制指南

> **交接更新时间**：2026-12-21
> **项目本地路径**：`/Users/mac/work/yinxiang`
> **Herdr 活跃会话**：本机 macOS Herdr，Workspace = `yinxiang`（`wB`），Pane = `wB:p1`（运行 Claude Code，已开启 `bypass permissions on`）
> **Herdr 控制脚本**：`/Users/mac/scripts/herdr_ctl.py`（已赋予可执行权限，同时兼容本机与 `-m nas` 远程机器）

---

## 一、项目总目标与架构决策（必读）

我们要将两个开源项目融合为一个运行在 **老款小米小爱音箱 Pro（型号 LX06，黑色 6 麦环形阵列版）** 上的极小体积 **纯 Zig 客户端（`xiaoai-zig`）**：

1. **融合来源**：
   - **`cxjava/open-xiaoai`**：复用其 `apps/client` 的 WebSocket RPC 协议、事件/音频流交互、播放状态上报、`ubus` 调用与 `-switch` 多后端动态切换（无缝对接服务端 `apps/chat` + `pkg/music` 本地/LX 音乐库，以及 `apps/gemini`）。
   - **`dudulabubu/lx06-xiaomi-doubao`**：复用其针对 LX06 深度重构的 `48kHz / 8ch / S32_LE` 原生采集、`ch0..ch5` 6 麦分数延迟空间波束成形 + 抗电视心形零点、`ch7` 功放回采线性多抽头 `SubbandAec`、`KwsAgc` 防削波与远场/儿童提增益、`/tmp/log/messages` 原生“小爱同学” 80ms 秒退共存，以及火山引擎豆包 O2 端到端实时语音协议（含联网搜索）。

2. **关键硬件与编译架构决策（64 位纯静态主力）**：
   - **LX06 硬件底子**：晶晨 Amlogic A113X（四核 Cortex-A53，ARMv8-A），Linux `4.9.61 aarch64` **64 位内核** + **32 位 `armv7hf` 用户态**，256 MB RAM（`/tmp` 内存盘约 120 MB），`/data` 闪存仅剩约 **9 MB**。
   - **主力编译目标**：**`aarch64-linux-musl`（`cpu = cortex_a53`，`ReleaseSmall` + `strip` 纯静态 ELF）**。
     - **原因**：64 位内核可直接原生运行静态 `aarch64` 程序，解锁全部 32 个 128-bit ASIMD/NEON 向量寄存器（`v0..v31`）与横向归约指令，加速 6 麦 DSP 与 Int8 神经网络推理；而录音/播放/灯环全部通过 `fork + exec` 子进程管道调用系统自带的 32 位 `/usr/bin/arecord`、`/usr/bin/aplay`、`/bin/ubus`，既绕开 32/64 位 `.so` 隔离，又完整保留小米原厂 32 位 ALSA 共享内存录音插件。
   - **回退编译目标**：在 `build.zig` 中同时保留 `arm-linux-musleabihf`（32 位静态构建）作为兼容兜底。
   - **本机 Zig 工具链**：`/Users/mac/.local/share/mise/installs/zig/0.17.1/bin/zig`（**Zig `0.17.1`**，注意使用 `root_module` 与 `std.Io` 新版 API）。

3. **离线唤醒词方案（方案 B：跨音色兼容儿童/老人 + 极小体积）**：
   - 为了支持 **儿童（高基频/轻声）、老人（慢语速/轻度方音）** 等多样音色，保留 `sherpa-onnx-kws-zipformer-zh-en-3M`（`chunk-16, left-64, int8`）通用音素级 Transducer 模型权重，但**彻底砍掉 C++ `sherpa-onnx` 和 `onnxruntime`（省去十几 MB）**。
   - 用宿主机 Python 脚本 `tools/export_kws_weights.py` 剥离 ONNX Protobuf 外壳，导出 64 字节对齐的裸二进制权重并 `.zst` 压缩（常驻 `/data` 约 2.1~3.3 MB，开机解压到 `/tmp` RAM 并 `mmap`），自动生成 `src/kws/model_meta.zig`，由纯 Zig `@Vector` SIMD 手写 Fbank + Zipformer 流式推理 + Aho-Corasick 音素前缀树解码。

4. **硬性体积预算红线**：
   - `aarch64-linux-musl` strip 后单文件二进制：**`<= 500 KB`**（`zig build size-check` 强校验）
   - 二进制 + 压缩权重 + 配置词表在音箱 `/data` 总占用：**`<= 4.0 MB`**（无需局域网 HTTP 服务器拉包）

---

## 二、如何控制 Herdr 中的 Claude Code（`/Users/mac/scripts/herdr_ctl.py`）

本机已封装好与 NAS 同风格的统一控制脚本 `/Users/mac/scripts/herdr_ctl.py`，无需进入 TUI 即可通过 Socket API 巡检和驱动 `yinxiang` 工作区的 Claude Code（默认面板 `wB:p1`）。

### 常用命令速查

```bash
# 1. 列出所有工作区、Tab、面板 ID 及 Agent 当前状态（working / idle / done / blocked）
python3 /Users/mac/scripts/herdr_ctl.py list

# 2. 巡检 yinxiang 工作区 panel 1 的 Agent 元数据 + 当前可见终端画面（任何状态均可安全调用）
python3 /Users/mac/scripts/herdr_ctl.py inspect -w yinxiang -t 1

# 3. 等待正在运行的 Claude Code 完成当前轮次（进入 idle / done / blocked，默认超时 120000ms）
python3 /Users/mac/scripts/herdr_ctl.py wait -w yinxiang -t 1 --timeout 300000

# 4. 读取长滚动输出（注意：仅在 idle/done 时可读 recent-unwrapped 多行；working 时脚本会自动降级为 visible）
python3 /Users/mac/scripts/herdr_ctl.py read -w yinxiang -t 1 --source recent-unwrapped --lines 120

# 5. 当 Agent 处于 idle / done 时，下发下一阶段指令（支持直接传文本，或用 -f 从文件读取长指令）
python3 /Users/mac/scripts/herdr_ctl.py prompt -w yinxiang -t 1 "继续执行 Phase 3，完成后跑全量 zig build test 与 size-check" --wait --until working --timeout 15000
# 或从文件发送长 Prompt：
python3 /Users/mac/scripts/herdr_ctl.py prompt -w yinxiang -t 1 -f /tmp/next_prompt.md --wait --until working --timeout 15000

# 6. 发送控制按键（如中断 esc / ctrl+c / 回车确认 enter）
python3 /Users/mac/scripts/herdr_ctl.py keys -w yinxiang -t 1 esc

# 7. （可选）跨机器控制已保存的远程 SSH 主机（如 nas: banshan@10.126.126.3）
python3 /Users/mac/scripts/herdr_ctl.py list -m nas
```

### Herdr 操作注意事项（接手 AI 必看）
1. **先 `inspect` 看 `agent_status` 再发 `prompt`**：
   - `working`：说明 Claude Code 正在自主思考或跑工具，**不要盲目重复发 `prompt`**，应先观察 `inspect` 画面或用 `wait` 等待其回到 `idle` / `done`。
   - `blocked`：说明卡在权限或交互提问弹窗，先 `inspect` 看清屏幕内容再决定发按键还是询问用户。
   - `idle` / `done`：当前轮次已结束，可以验收代码并下发下一条 `prompt`。
2. **严禁关闭面板或停止服务**：不要执行 `herdr server stop` 或关闭非自己新建的 workspace/pane。

---

## 三、当前项目进度快照与重要文件说明

在 `/Users/mac/work/yinxiang` 下：
- `SPEC.md`：初始完整需求与五阶段架构规范。
- `ROADMAP.md`：Claude Code 完成 Phase 1 后整理的精确路线图与 **7 项源码级审计勘误**（**极其重要：后续审查和实现一律以 `docs/audit/` 和 `ROADMAP.md` 的实码勘误为准**）：
  1. `ch7` 功放回采需取 `S32_LE` 的**高 16 位（`>> 16`）**；
  2. `SubbandAec` 为 `n_fft=1024, hop=256, taps=8`，每 4 帧高斯消元求解；
  3. `KwsAgc` 为帧内因果无 lookahead，`attack alpha=0.50`，目标 `-22.5 dBFS`；
  4. 抗电视心形零点采用 250 帧（2.5s）漏桶 + 三段能量比门限；
  5. LX06 六麦正六边形角度为 `+150, +90, +30, -30, -90, -150` 度；
  6. 豆包 O2 上行为 `640B / 20ms S16_LE 16kHz` 单声道裸 PCM，下行事件 `352` 为 `24kHz S16_LE` PCM；
  7. `cxjava/open-xiaoai` 的 `Stream` 虽走 WebSocket Binary 帧，但载荷仍是 JSON（音频经 base64 放在 `bytes` 字段）。
- `docs/audit/open-xiaoai-protocol.md` & `docs/audit/lx06-dsp-protocol.md`：两份完整的上游代码协议审计文档。
- `.refs/open-xiaoai` & `.refs/lx06-xiaomi-doubao`：已拉取到本地供对照的参考源码（已在 `.gitignore` 忽略）。
- **Git 提交与当前阶段**：
  - 已完成提交 `bbafb72`（**Phase 1 完成**：双 target `build.zig`、21 项 host 单测通过、无锁 SPSC `RingBuffer`、`simd_kernels.dotI8`，当前 `aarch64-linux-musl` strip 后二进制仅 **131,936 B ≈ 128.8 KB**）。
  - `wB:p1` 中的 Claude Code 正在继续推进 **Phase 2（Zipformer ONNX 图审计、Python 权重导出器与黄金测试向量、纯 Zig 流式 Zipformer KWS 推理）**。

---

## 四、接手 AI 的监工与验收 SOP

接手后请按以下循环推进直至 Phase 5 全部完成：

### 第一步：摸底当前实时状态
```bash
python3 /Users/mac/scripts/herdr_ctl.py inspect -w yinxiang -t 1
cd /Users/mac/work/yinxiang && git log --oneline -5 && git status --short
```

### 第二步：按阶段执行硬性门禁验收
每当 `wB:p1` 完成一个阶段进入 `idle`/`done` 时，接手 AI 必须在宿主机独立跑一遍构建与单测门禁，确认无误后再让它推进或修复：

```bash
ZIG="/Users/mac/.local/share/mise/installs/zig/0.17.1/bin/zig"
cd /Users/mac/work/yinxiang
$ZIG build test
$ZIG build
$ZIG build size-check
$ZIG build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -p zig-out-arm32
```

各阶段核心验收点：
- **Phase 2（离线权重脱壳 + Zig Zipformer KWS）**：
  - `tools/export_kws_weights.py` 能从 `sherpa-onnx-kws-zipformer-zh-en-3M` 导出紧凑对齐权重与 `.zst` 压缩包（`<= 3.3 MB`）及 Python `onnxruntime` 黄金测试向量；
  - `zig build test` 中 Zig 的 `fbank` → `encoder`（含 `chunk-16, left-64` 流式缓存跨帧连续推理）→ `decoder` → `joiner` → Aho-Corasick 音素前缀树解码输出与 Python ORT 黄金向量误差严格受控，且覆盖标准音/儿童轻声/老人慢速多音素词表。
- **Phase 3（LX06 6 麦声学 DSP 链路）**：
  - `arecord` 管道采集（`48kHz/8ch/S32_LE`、`s32_shift` 可配）、31 阶 Kaiser 3:1 抽取 + 51Hz HPF、12 方向分数延迟 DSB 波束成形 + 抗电视漏桶心形零点、`ch7>>16` 高斯消元 `SubbandAec`、`KwsAgc` 与播放 `tanh` 软限幅全部通过合成多通道信号单测（验证指向增益、电视方向零点深度、回声抑制 dB、首字零削波）。
- **Phase 4（双协议客户端与 LX06 系统协同）**：
  - `open_xiaoai.zig`（9 个 RPC command、base64 `Stream` 帧、`-switch` 多后端切换）与 `doubao_o2.zig`（火山引擎实时语音 WebSocket/TLS、640B PCM 上行、联网搜索、播报打断）通过协议编解码与状态机测试；
  - `system/lx06.zig` 实现 `aplay` 队列、`ubus` 三态灯环与 `/tmp/log/messages` 30ms 轮询（喊“小爱同学” 80ms 内停播退让，2s 后重武装）。
- **Phase 5（打包部署与体积终审）**：
  - `scripts/build_release.sh` 与 `scripts/init_lx06.sh`（常驻 `/data`、开机解压权重至 `/tmp` 并 `mmap`、进程守护）；
  - 最终确认 `zig-out/bin/xiaoai-zig` `<= 500 KB`，完整 `/data` 部署包总大小 `<= 4.0 MB`。
