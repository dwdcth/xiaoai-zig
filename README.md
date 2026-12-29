# xiaoai-zig + server-go（CloudWeGo Eino）

面向**小米小爱音箱 Pro（LX06）**的端侧融合语音客户端 + 局域网智能体服务端方案：

- **端侧 `xiaoai-zig`（LX06 · 纯 Zig 零依赖）**：单二进制 **`440,912 B (430.6 KiB)`**（门禁 `< 512,000 B`），在 **115 MiB 内存 / 13.4 MiB `/data` 闪存 / Linux 4.9.61** 上零外部运行时库运行：
  - **与原厂「小爱同学」无损共存**：ALSA `dsnoop` 共享 6 麦采集 + 30ms 日志监听主动让路，米家控制与原厂能力丝毫不损；
  - **LX06 专属 6 麦 DSP 流水线**：48k/8ch 跨通道 8-lane NEON 31-tap Kaiser FIR 降采样 + 12 向分数延迟波束成形 + 抗电视心形零点 + 1024 点混合精度 `SubbandAec`（真回采 `ch7`）+ `s32_shift` 感知因果 `KwsAgc`（安静期远场增益上限 `22×`）+ 待命动态环境底噪跟踪；
  - **纯 Zig 离线 Zipformer KWS 两级唤醒引擎**：静态 Shape 折叠（`1,679` 运行时节点）+ `.ReleaseFast` 热内核，支持 RNN-T Beam 剪枝前 `ContextGraph` 偏置、常驻热跑无冷启动硬重置、**一级高灵敏召回（`≥ 0.20`）+ 二级 96 维声纹分级门控**、200ms 防混响误吞「在呢」提示音、以及网页自定义中英文唤醒词；
  - **零额外权重家庭声纹 + 老人/小孩零样本识别**：唤醒瞬间 `< 2 ms` 提取 64 维经典声学 + 32 维 Zipformer 隐状态池化特征，识别家庭成员与人群属性；
  - **双协议支持**：`open-xiaoai` WebSocket/RPC（当前主力，对接本仓 `server-go`）+ 豆包 O2 实时语音直连源码保留（`src/client/doubao_o2.zig`，**因实时语音接口价格较贵暂不启用，代码完整保留供后续按需接入**）；
  - **内置局域网网页控制台（`:8080`）**：实时监控、录声纹、全量远场声学与两级声纹门控参数（`s32_shift` / `kws_threshold` / `vp_wake_sim` / `owner_wake_*` / `guest_wake_*` / `wake_delay_*` / `cont_skip_*` / `kws_agc_*` / `ambient_floor_mult` / `asr_gain_*` / 音素调试开关 / 唤醒词）热更新与持久化（兼容表单与 JSON 提交）；
  - **纯内存日志轮转**：`/tmp/xiaoai-zig/xiaoai-zig.log` 写 `tmpfs`（零闪存写入），按 1 MiB / 10 分钟分片并保留最近 30 分钟。
- **服务端 `server-go`（Fold6 Debian 13 · CloudWeGo Eino 内核）**：统一双工网关、自适应底噪 VAD 语音流水线、CloudWeGo Eino 流式智能体编排、明文 `soul.md` / `users/*.md` 人设画像、免编译 JSON-Lines 外部脚本技能、在线音乐与 `/admin/` 可视化配置与技能扩展工作台，配合 Fold6 异构本地服务（全绑 `127.0.0.1`）构成低延迟、可离线兜底的完整家庭语音助手。

---

## 一、整体架构（`xiaoai-zig` + `server-go` + Fold6 异构推理）

```mermaid
flowchart TB
    subgraph LX06["小米小爱音箱 Pro (LX06 · 192.168.5.13 · 纯内存日志 30min)"]
        direction TB
        MIC["8 路 48kHz 音频采集<br/>6 麦环形阵列 + ch7 功放回采"]
        DSP["端侧声学前端 xiaoai-zig (体积小于 512KB)<br/>6 麦子带 AEC → 12 向抗电视波束 → 因果 AGC 22x"]
        KWS1["一级高灵敏流式唤醒<br/>常驻 Zipformer RNN-T (初筛 ≥ 0.20)"]
        VP["二级 96 维声纹门控 (耗时小于 2ms)<br/>64 维声学 + 32 维隐层池化<br/>家人 sim≥0.84 放行 0.20/0.22 · 非家人 0.34/0.36"]
        WAKE_ACT["唤醒反馈与动态底噪上行<br/>200ms 防混响误吞『在呢』 · ambient_rms_ema 增益控制"]
        SPK_PLAY["音箱硬件播放执行层<br/>mediaplayer HTTP Range 流 · tts_play.sh · PCM aplay"]
        WEB_ZIG["音箱端网页控制台 (:8080)<br/>config.ini 声学/门控热调 · 3s 声纹注册 (XVP1)"]

        MIC --> DSP --> KWS1 --> VP --> WAKE_ACT
        WEB_ZIG -.->|毫秒级热重载| DSP
        WEB_ZIG -.->|声纹库读写| VP
    end

    subgraph FOLD6["三星 Galaxy Z Fold6 容器服务端 (fold6-debian · 192.168.5.48 · 纯内存日志 30min)"]
        direction TB

        subgraph ENTRY["接入网关与第 0 层物理反射"]
            GW["WebSocket 双工网关 (:18094)<br/>raw_stream=1 音频快道 · 设备 RPC 会话"]
            VAD["自适应环境底噪 VAD 与追问护栏<br/>动态判停 · 半句防抢切 (+450ms) · 打断/追问旁白过滤"]
            ASR_LOCAL["本地流式语音识别 (127.0.0.1:18090)<br/>mnn-asr (Qwen3-ASR)"]
            REFLEX{"第 0 层：0ms 精确反射<br/>整句 100% 匹配短物理口令?"}

            GW --> VAD --> ASR_LOCAL --> REFLEX
        end

        subgraph BRAIN["第 1 层：CloudWeGo Eino 流式编排大脑 (internal/einoagent)"]
            CTX["动态上下文组装与自动压缩<br/>soul.md 人设 + users/{speaker_id}.md 画像<br/>LiveState 0ms 播放快照 + 历史摘要 Compaction"]
            SEL["SkillSelector 工具动态裁剪<br/>云端全量挂载 · 离线 NPU 或超 16 工具筛 Top-3"]
            EINO["Eino ReAct 流式智能体内核<br/>全流 ToolCall 识别 · ToolReturnDirectly 短路<br/>StreamSanitizer 剥离思考链与防虚假点歌承诺"]
            CLOUD_LLM["云端主大模型<br/>OpenAI 兼容流式接口 (语音限长 350 Tokens)"]
            NPU_LLM["本地 Hexagon NPU 兜底模型 (127.0.0.1:18093)<br/>llama-npu (首包超时自动降级 · 30s 冷却恢复)"]

            CTX --> SEL --> EINO
            EINO <-->|主路 SSE 流| CLOUD_LLM
            EINO <-->|断网/超时自动容灾| NPU_LLM
        end

        subgraph ECO["第 2 层：高内聚技能生态、存储与可视化工作台"]
            MUSIC_SVC["eino:music 音乐与故事引擎 (:18080 文件流)<br/>本地拼音模糊索引 + lxgo-server (127.0.0.1:18092)<br/>起播返回 [SILENT_OK] 静默关灯 · status=0 断点重推续播"]
            BUILTIN_SKILLS["内置 Go 强类型技能包<br/>eino:weather · eino:reminder · eino:memory · eino:web"]
            EXT_SKILLS["GoGogot 风格免编译外部技能<br/>/opt/server-go/skills/* (skill.json + JSON-Lines 子进程)"]
            DATA_DIR["持久化数据目录 (/opt/server-go/data)<br/>yinxiang.db · music_state.db · soul.md · users/*.md"]
            TTS_OUT["双路分句 TTS 路由 (offline_only)<br/>在线走原生 TTS · 离线/故障零掉句切 Kokoro (127.0.0.1:18091)"]
            WEB_ADMIN["服务端管理与扩展工作台 (:18094/admin)<br/>全参数热更新 · 人设画像编辑 · 外部技能在线编写与实测"]
        end

        REFLEX -->|命中短口令 0ms 直达| MUSIC_SVC
        REFLEX -->|一切自然语言放行| CTX
        EINO <-->|原子点播/控制/状态| MUSIC_SVC
        EINO <-->|工具调用| BUILTIN_SKILLS
        EINO <-->|隔离环境变量 + 超时保护| EXT_SKILLS
        MUSIC_SVC -.->|"LiveState 注入 & OnTurnEnd 自动续播"| CTX
        DATA_DIR <--> CTX
        DATA_DIR <--> BUILTIN_SKILLS
        EINO -->|流式分句文本| TTS_OUT

        WEB_ADMIN -.->|热更新 config.yaml| VAD
        WEB_ADMIN -.->|热更新策略| EINO
        WEB_ADMIN -.->|在线读写| DATA_DIR
        WEB_ADMIN -.->|新建/热扫描/一键测试| EXT_SKILLS
    end

    WAKE_ACT ==>|"WebSocket 上行 PCM 流 + kws 声纹事件"| GW
    MUSIC_SVC ==>|"HTTP Range 音频流 (:18080) + RPC PlayURL/控制"| SPK_PLAY
    TTS_OUT ==>|"RPC tts_play.sh 或 24kHz PCM 下行流"| SPK_PLAY
    WEB_ADMIN -.->|"顶部一键联动跳转"| WEB_ZIG
```

### 核心特性一览
- **两级远场唤醒与防混响吞提示音**：端侧常驻 Zipformer 以 `0.20` 高灵敏召回远场轻声细语，唤醒瞬间核对 96 维声纹（家人 `sim ≥ 0.84` 按 `0.20 / 0.22` 放行，非家人/电视/绘本串音抬高至 `0.34 / 0.36`）；连说检测强制延后 `200ms` 并校验非混响衰减态，确保单喊唤醒词干脆应答「在呢」。
- **双端自适应底噪、未说完合并与防偷听护栏**：端侧待命期实时跟踪 `ambient_rms_ema` 动态抬升上行增益起跳线，配合服务端 `ASRSkill` 自适应底噪判停解决高底噪拖尾；悬空半句（如「播放这个」「帮我放」）自动暂挂合并；同一唤醒会话第 2 句起（含播报中途被 `barge-in` 打断的录音）强制按追问态管控，触顶长背景闲聊自动丢弃关窗，旁白杂音返回 `[SILENT_OK]` 静默退下。
- **Eino 流式大脑、`LiveState` 实时曲目注入与 `status=0` 断点真续播**：全部自然语言走 CloudWeGo Eino `react.Agent` 强类型工具编排；每轮 0ms 注入当前播放快照（问「播放的什么歌」零工具单轮秒答），回答完毕后针对 LX06 `mediaplayer` `status=0` 空闲态自动走 HTTP Range `StartOffsetMs` 断点重推流续播；支持「换一首」跨平台 20 候选去重切换与预缓存网络等待音。
- **双端全参数网页热调与免 SSH 扩展工作台**：音箱 `:8080` 与服务端 `:18094/admin` 覆盖全部声学、两级声纹门控、VAD、第 0 层反射口令表与 Eino 策略热更新；`/admin` 内置 `soul.md` 与 `users/<speaker>.md` 在线编辑器，以及 `skills/*` 外部 JSON-Lines 脚本技能在线新建、编辑、热重载与一键实测工作台。

---

## 二、端侧实机指标（LX06 · Amlogic A113X 4×Cortex-A53 · 固件 1.94.41 · `v0.7.0`）

| 指标 | 实测数据 | 硬件/预算红线 |
|---|---:|---:|
| `xiaoai-zig` 单二进制（`aarch64-linux-musl`, strip） | **440,912 B (430.6 KiB)** | < 512,000 B |
| `arm32` 回退二进制（`arm-linux-musleabihf`） | **380,100 B (371.2 KiB)** | 构建绿灯 |
| `/data` 持久化总占用（二进制 + 双 `.xz` 模型 + 脚本 + 配置） | **~3.48 MiB** | ≤ 4.00 MiB |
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
   - **豆包 O2 实时语音（当前暂未启用）**：因豆包实时语音接口资费较贵，日常不开启；相关客户端代码 [doubao_o2.zig](src/client/doubao_o2.zig) 与配置项完整保留，后续按需填入火山 `X-Api-Key`、音色、基础人设与联网搜索 Key 即可复用；
   - **open-xiaoai**：填入服务端 `ws://...` 地址与多服务切换词；
   - **6 麦增益、两级声纹门控与远场调参**：实时调整 `s32_shift`（`14`=原厂、`13`=常规、`12`=远场实测推荐）、`kws_threshold`、`kws_score`、`vp_wake_sim`（高置信声纹门槛）、`owner_wake_idle/play` 与 `guest_wake_idle/play` 分级放行阈值、`wake_delay_idle/play_ms` 与 `cont_skip_*` 防混响吞音参数、`kws_agc_max/target`、`ambient_floor_mult`、`asr_gain_quiet_rms/max`、`kws_debug_phones`、`playback_gain` 及可选网页访问口令。

### 第 4 步（可选）：部署 `server-go` 并配置音箱连接服务端

#### 1. 连接工作机制（按需唤醒建连）

音箱端 `xiaoai-zig` 采用**主动发起 WebSocket 长连接、按需唤醒建连**的模式，不会开机抢占原生小爱：

1. **开机/重启待命**：启动后加载 `servers` 配置并开启后台线程 `OxRuntime`，此时 `auto_reconnect = false`；`/api/status` 返回 `ox_connected: false` 属正常待命状态，仅在端侧运行离线 Zipformer KWS 唤醒检测。
2. **喊「小智小智」触发建连**：本地 KWS 命中后调用 `ox_rt.requestConnect()`，后台线程置位 `auto_reconnect = true` 并主动拨号连接 `ws://<服务端IP>:<端口>/?...`，建立双向长连接（上行 PCM 录音流、KWS/播放状态事件与下行 RPC 控制指令）；网络闪断会自动退避重连。
3. **主动断开让位**：只有喊原生「小爱同学」或说退出词触发 `ox_rt.requestDispose()` 时，才发送 `close(1000)` 断开并清除重连意图，回到待命状态。

#### 2. 服务端侧配置（`server-go/config.yaml`）

```bash
cd server-go
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o build/server-go-arm64 ./cmd/server
```

部署至 `/opt/server-go/`，在 `config.yaml` 中确认监听端口与局域网鉴权（模板 [server-go/config.yaml](server-go/config.yaml) 默认 `port: 4399`、`auth.users: []`，生产 Fold6 示例端口为 `18094`）：

```yaml
server:
  host: "0.0.0.0"
  port: 18094

auth:
  users:
    - username: "admin"
      password: "<替换为强口令>"
```

修改后保持文件权限 `chmod 600 /opt/server-go/config.yaml`（通过 `systemd` 运行）。浏览器打开 `http://<服务端IP>:18094/admin/` 即可热更新全部 VAD、反射口令与 Eino 策略参数，在线编辑 `soul.md` 与声纹成员画像，以及新建/调试免编译外部脚本技能。Fold6 端 OpenCL / Hexagon V75 NPU / KleidiAI 部署与本机服务配置见独立仓库 `fold6-headless-server`。

#### 3. 音箱侧配置服务端地址（3 种方式）

- **方式 A（推荐）：网页控制台热配置**
  访问 `http://<音箱IP>:8080/` → **「大模型与音频配置」** → 在 `open-xiaoai 服务端` 填入：

  ```text
  ws://<服务端IP>:<端口>/?raw_stream=1&u=admin&p=<口令>
  ```

  （若服务端未启用 `auth.users`，去掉 `&u=admin&p=<口令>` 即可；同页可同步设置「网页访问口令」并点击保存，配置会写入 `/data/xiaoai-zig/config.ini` 并立即热生效。）

- **方式 B：直接编辑 `/data/xiaoai-zig/config.ini`**
  在音箱上编辑 `[open_xiaoai]` 与 `[web]` 段（多服务端可用逗号或空格分隔，配合 `switch = on` 与 `switch_keywords` 切换）：

  ```ini
  [open_xiaoai]
  # raw_stream=1 开启原始 PCM 二进制直传快道；u/p 会在握手时自动转为 Authorization: Basic 请求头
  servers = ws://192.168.5.48:18094/?raw_stream=1&u=admin&p=<口令>
  switch = off
  switch_keywords = 小智模式,对话模式

  [web]
  enabled = on
  port = 8080
  # 设置口令后，API 请求需带 X-Auth-Token 头（与网页控制台登录一致）
  password = <口令>
  ```

  配置包含口令时请执行 `chmod 600 /data/xiaoai-zig/config.ini`，然后运行 `/data/xiaoai-zig/init_lx06.sh restart` 使配置生效。

- **方式 C：命令行参数临时覆盖**
  启动 `xiaoai-zig` 时传入 `--ws-url 'ws://<服务端IP>:<端口>/?raw_stream=1&u=admin&p=<口令>'` 临时覆盖 `config.ini` 中的 `servers`（宿主机无硬件联调可加 `--ox-only` 跳过唤醒词启动即连接）。

> **局域网安全提示**：`server-go` 默认 `auth.users: []`、音箱 `:8080` 默认 `web_password` 为空仅方便首次本地调试。生产常驻运行**务必**在双端启用匹配口令并保持配置文件 `0600`（双端已内置含端口与 LAN Host 校验的同源 CSRF/DNS rebinding 防护）。

#### 4. 联调验收要点

配置完成后，对音箱喊一声「小智小智」，依次核对以下信号即代表链路打通：
- **音箱日志**（`tail -f /tmp/xiaoai-zig/xiaoai-zig.log`）：出现 `[ox] 已连接`；
- **服务端日志**（`journalctl -u server-go.service -n 30`）：出现 `device connected` 与 `raw_stream=1 fast lane enabled`；
- **音箱状态接口**（`curl -H "X-Auth-Token: <口令>" http://<音箱IP>:8080/api/status`）：显示 `"ox_connected":true`，且 `ox_url` 会自动剥离 `?u=&p=` 凭据。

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
- 把 Zipformer 解释器、Kaldi Fbank、6 麦 DSP、TLS 1.3、WebSocket、声纹引擎、内置 `--unxz` 和预 Gzip 中文 Web UI 全部打进一个 **`440.9 KB`** 的可执行文件（预算 `< 512 KB`）。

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
│   │   ├── admin/                 # /admin/ 嵌入式工作台（全参数热调、soul.md/成员画像编辑、外部技能在线编写与实测）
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
