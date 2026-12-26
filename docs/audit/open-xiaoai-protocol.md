# open-xiaoai 音箱端协议契约审计（面向纯 Zig 客户端重写）

> 审计对象：`.refs/open-xiaoai`（cxjava/open-xiaoai，Go 实现）。
> 目标：把「音箱端 client 与服务端（apps/chat / apps/gemini / 自定义 server）之间的线上协议」提取为**精确契约**，使后续只用本文档即可写出行为兼容的纯 Zig 客户端。
> 所有引用均为 `文件:行号`（相对仓库根）。

---

## 0. 总览与代码地图

```
音箱 (apps/client)                         服务端 (apps/chat / apps/gemini)
┌──────────────────────────┐   WebSocket   ┌──────────────────────────┐
│ cmd/client/main.go       │◄─────────────►│ chat/server.go           │
│  ├ connect/  消息层+RPC  │  文本帧=信封   │  ├ engine.go  LLM+TTS    │
│  ├ audio/    录音/播放   │  二进制帧=流   │  ├ speaker.go RPC 封装    │
│  ├ monitor/  日志/状态   │               │  └ admin.go   /admin 页  │
│  └ utils/    shell 执行  │               │ pkg/music/  音乐模块      │
└──────────────────────────┘               └──────────────────────────┘
```

| 模块 | 路径 | 职责 |
|---|---|---|
| 客户端入口 | `apps/client/cmd/client/main.go` | 连接管理、RPC handler 注册、事件上报 |
| 消息层 | `apps/client/services/connect/` | 信封编解码（data.go）、收发循环（message.go）、分发（handler.go）、RPC 请求-响应（rpc.go） |
| 音频 | `apps/client/services/audio/` | arecord/aplay 子进程（record.go/play.go）、speech.usock 接管（usock.go） |
| 监控 | `apps/client/services/monitor/` | kws.log / instruction.log tail（file.go）、播放状态轮询（playing.go） |
| Shell | `apps/client/utils/shell.go` | run_shell 执行、TTS 打断 |
| 服务端参考 | `apps/chat/`、`apps/gemini/` | 协议另一端的用法（client 兼容性基准） |
| 音乐 | `pkg/music/` | 本地曲库 + LX 在线搜索 + 播放队列（通过 RPC 操控音箱） |

---

## 1. WebSocket 连接层

### 1.1 URL 与端口

- **服务端监听**：`host:port`，chat 默认 `0.0.0.0:4399`（`apps/chat/config.go:96-99`），gemini 同样默认 4399（`apps/gemini/config.go:48-51`）。双服务并存时第二个配 4400（`README.md:210`）。
- **路径**：客户端直连 URL 根路径，**无路径前缀**。服务端用 `http.ServeMux` 把 `/` 全部当作 WS 升级入口（`apps/chat/server.go:52`、`apps/gemini/server.go:50`）；chat 的 `/admin`、`/admin/`、`/admin/api/config`、`/admin/api/tts` 是 HTTP 管理页，与 WS 无关（`apps/chat/server.go:48-51`）。
- **URL 形态**：`ws://192.168.31.227:4399`（`apps/client/cmd/client/main.go:216`）。客户端用 `github.com/coder/websocket` 的 `websocket.Dial`（`main.go:66`）。
- **URL query 携带鉴权**（见 1.2）：`ws://host:4399?username=admin&password=123` 或简写 `?u=admin&p=123`（`apps/client/cmd/client/main.go:194-210`，`apps/client/README.md:42-44`）。query 参数在本地解析后**不会**发给服务端（只取 user/pass）。

### 1.2 鉴权（HTTP Basic）

- 客户端从 URL query 解析 `username`/`u`、`password`/`p`（`apps/client/cmd/client/main.go:194-210`），两者都非空时在握手请求加头：
  ```
  Authorization: Basic base64(username + ":" + password)
  ```
  （`apps/client/cmd/client/main.go:31-35,60-65`）
- 服务端校验：`auth.users`（YAML）非空才启用；用户名密码都相等才通过，否则 401 + `WWW-Authenticate: Basic realm="open-xiaoai"`（`apps/chat/server.go:85-97`）。无 token、无 device_id、无签名——**只有这一种鉴权**。
- 服务端 accept 时 `InsecureSkipVerify: true`（跳过 Origin 检查，`apps/chat/server.go:57-59`）。

### 1.3 心跳 / ping-pong

- **应用层没有任何 ping/pong**：全仓库无 ping 定时器、无 KeepAlive 配置。连接活性完全靠 `conn.Read` 出错退出（`apps/client/services/connect/message.go:170-179`）+ 外层重连循环。
- coder/websocket 库本身按 RFC 6455 自动回 pong（库内建行为），Zig 实现需至少响应对方 ping（回复同 payload 的 pong），否则对方库可能断连。
- **事实上的活性流量**是服务端周期性下发的 `run_shell` 例行查询（音乐模块每 1 秒查一次 `player_get_play_status`，见 `pkg/music/config.go:344-347`；客户端把 `player_get_play_status`、`mphelper mute_stat` 两类脚本标记为"quiet"静默执行，`apps/client/services/connect/quiet.go:10-13`）。

### 1.4 连接管理与重连

- 拨号超时 10s（`apps/client/cmd/client/main.go:243`）。
- **重连退避**：初始 1s，每次失败 ×2，上限 30s；任一地址连接成功即重置为 1s（`apps/client/cmd/client/main.go:234,325-332`）。
- **单设备模型**：服务端同一时刻只保留一个客户端连接，新连接 `Init` 时直接 `CloseNow()` 旧连接并作废旧连接上所有 pending RPC（`apps/client/services/connect/message.go:36-57`，`apps/chat/server.go:101-103`）。Zig 客户端要能容忍被顶替（读到 close 即走重连）。
- 正常关闭（close status 1000/1001）时读循环安静返回 nil（`message.go:174-177`）。

---

## 2. RPC / 消息协议

### 2.1 传输层规则（精确）

| 方向 | WebSocket 帧类型 | 内容 |
|---|---|---|
| 双向 Request/Response/Event | **Text 帧** | UTF-8 JSON |
| 双向 Stream（音频等） | **Binary 帧** | **同样是 JSON**（不是裸音频！见 2.4） |

分发逻辑：`apps/client/services/connect/handler.go:122-154`（text → `ParseTextMessage`；binary → `ParseStreamMessage`）。

### 2.2 顶层信封 AppMessage

定义：`apps/client/services/connect/data.go:11-16`。**单键 tagged union，键名首字母大写**：

```json
{"Request":  {"id": "...", "command": "...", "payload": ...}}
{"Response": {"id": "...", "code": 0, "msg": "success", "data": ...}}
{"Event":    {"id": "...", "event": "...", "data": ...}}
{"Stream":   {"id": "...", "tag": "...", "bytes": "<base64>", "data": ...}}
```

> 勘误注记（2026-12-26 联调实测）：WebSocket Binary `Stream` 帧在线上实测为**裸本体 JSON**（`{"id":"...","tag":"...","bytes":"<base64>","data":...}`），**不包顶层 `{"Stream":...}` 信封**（与 §2.4 `apps/client/services/connect/handler.go` 一致；`server-go` 解码器为兼容旧端同时接受裸本体与信封两种形式，编码侧按裸本体发送）。

- 四个键互斥，每条消息只有一个非空（`data.go:18-31`）。
- 所有 `id` 都是 **UUID v4 字符串**（`uuid.New().String()`，`data.go:73,88`）。请求 id 用于响应配对；Event/Stream 的 id 只是唯一标识，无需回复。

### 2.3 Request / Response

```go
// data.go:33-44
Request  { "id": string, "command": string, "payload": RawMessage? }
Response { "id": string, "code": *int?, "msg": *string?, "data": RawMessage? }
```

- **Request**：`payload` 可省略（omitempty）。payload 的具体形状由 command 决定（见 2.6 全表）。
- **Response**：
  - 成功且无数据：`{"Response":{"id":"<回显请求id>","code":0,"msg":"success"}}`（`data.go:46-54`，`code=0`、`msg="success"` 为字面常量）。
  - 成功带数据：`code/msg` 省略，只有 `data`。
  - 失败：`{"Response":{"id":"<请求id>","code":-1,"msg":"<错误文本>"}}`（`data.go:60-63`；handler 出错时由 `handler.go:99-104` 生成）。
  - 服务端（chat/gemini 也注册了 `get_version`）本地成功响应用 `id:"0"`（`apps/chat/server.go:159-163`）——即响应 id 要么回显请求 id，要么为 "0"。
- **客户端发出的 Response 必须回显请求 id**（`handler.go:99-104`：`resp.ID = req.ID`）。
- **超时**：客户端 CallRemote 默认 10000ms（`rpc.go:134-137`）；pending map 必须先注册再发送（`rpc.go:119-125`，防快响应竞态——Zig 实现同样要先插表再写 socket）。
- 未收到匹配 id 的响应直接丢弃并打日志（`rpc.go:83-87`）。

### 2.4 Event / Stream

```go
// data.go:65-93
Event  { "id": uuid, "event": string, "data": RawMessage? }
Stream { "id": uuid, "tag": string, "bytes": []byte, "data": RawMessage? }
```

- **Event**：客户端 → 服务端的单向通知。`event` 取值：`kws` / `instruction` / `playing` / `speech`（usock 模式，见 §5.4）。`data` 是任意 JSON。
- **Stream**：音频等字节流。**`bytes` 字段是 Go `[]byte` 的 JSON 序列化 = base64 字符串**（标准 base64，无换行）。即二进制 WS 帧的 payload 是一段 JSON 文本，音频本体在 base64 里。Zig 实现：binary 帧收到后按 JSON 解析 `tag`/`bytes`，再 base64 解码。
  - 上行 tag 固定 `"record"`（`apps/client/cmd/client/main.go:445`）。
  - 下行 tag 固定 `"play"`（`main.go:482-487`）。
- 事件分发在服务端是**异步单 worker 队列（容量 256）**，因为 OnEvent 处理中常反向 CallRemote（`handler.go:16,44-58,128-143`）。Zig 客户端实现时可同步处理（客户端的 OnEvent 为空操作），但**绝不能在读循环里同步等待自己发出的 RPC 响应**——会死锁（`handler.go:24-29` 注释）。

### 2.5 客户端必须实现的 command 全集

注册处：`apps/client/cmd/client/main.go:81-89`。服务端（chat/gemini）自己也注册 `get_version`（`apps/chat/server.go:159`），客户端调用前先收到响应即可。

| command | payload | 响应 data | 语义 |
|---|---|---|---|
| `get_version` | 无 | JSON 字符串 `"1.0.0"`（`base.VERSION`，`apps/client/base/base.go:5`；`main.go:351-355`） | 查询客户端版本 |
| `run_shell` | **JSON 字符串**（脚本全文，`main.go:365-368`） | `{"stdout":string,"stderr":string,"exit_code":int}`（`apps/client/utils/shell.go:34-38`） | `sh -c <script>`；普通脚本超时 10s、输出截断 512KB；含 `tts_play.sh` 或 `miplayer` 的脚本走可打断通道、超时 10 分钟（`main.go:377-383`、`shell.go:40-42,109`） |
| `stop_tts` | 无 | code=0 | 杀当前 tts_play.sh/miplayer；有管理中的播放时才发 `mphelper pause` + `ubus call mediaplayer player_stop '{}'`（`utils/shell.go:82-90,185-207`）。服务端用 1500ms 超时调它（`apps/chat/speaker.go:16,31`） |
| `start_play` | `AudioConfig` 对象（可省略→默认） | code=0 | 启动播放管道（aplay，见 §3.3） |
| `stop_play` | 无 | code=0 | 停止播放管道 |
| `start_recording` | `AudioConfig` 对象（可省略） | code=0 | 启动录音管道并开始以 `record` Stream 上行（§3.2） |
| `stop_recording` | 无 | code=0 | 停录音；usock 模式还会下发 StopCapture+FinishDialog（`record.go:205-225`） |
| `continue_dialog` | 无 | code=0 | 仅 usock 模式有意义：多轮继续（`record.go:300-308`） |
| `finish_dialog` | 无 | code=0 | 仅 usock 模式：结束本轮对话（`record.go:310-318`） |

未注册 command 返回 `{"Response":{"id":…,"code":-1,"msg":"command not found: xxx"}}`（`rpc.go:60-69` + `handler.go:99-102`）。

### 2.6 AudioConfig（start_recording / start_play 的 payload）

`apps/client/services/audio/config.go:3-21`：

```json
{
  "backend": "noop",        // 可选："noop"（arecord/aplay 子进程）或 "usock"
  "pcm": "noop",            // ALSA PCM 设备名（gemini 下发 "noop"）
  "channels": 1,
  "bits_per_sample": 16,
  "sample_rate": 16000,
  "period_size": 320,
  "buffer_size": 1280
}
```

默认值即上表（`config.go:13-21`）。字段为 0/空时客户端逐项回填默认（`record.go:81-105`）。

gemini 服务端实际下发的两组配置（`apps/gemini/server.go:136-161`）：

- start_recording：`{pcm:"noop", channels:1, bits:16, rate:16000, period_size:360, buffer_size:1440}`
- start_play：`{pcm:"noop", channels:1, bits:16, rate:24000, period_size:360, buffer_size:1440}`

---

## 3. 音频格式（精确字节布局）

### 3.1 总则

- 编码：**裸 PCM，无 opus、无 WAV 头、无每帧 header**。小端（`_LE`）。
- 上行（麦克风）：16kHz / 单声道 / S16_LE（gemini 以 `audio/pcm;rate=16000` 送模型，`apps/gemini/gemini.go:277`）。
- 下行（播放）：由 start_play 的 config 决定，gemini 用 **24kHz / 单声道 / S16_LE**。
- 音频永远包在 §2.4 的 Stream JSON/base64 里，**没有独立二进制帧格式**。

### 3.2 上行 record 流（noop/arecord 后端）

- 命令行（`apps/client/services/audio/record.go:122-131`）：
  ```
  arecord --quiet -t raw -D <pcm> -f S<BITS>_LE -r <rate> -c <ch> --buffer-size <buf> --period-size <period>
  ```
- **分块规则**（`record.go:152-203`）：累积到 `targetSize = buffer_size × bytesPerFrame` 字节才发一帧。
  - 默认配置：1280 帧 × 2 字节 = **2560 字节/帧** ≈ 80ms@16kHz。
  - gemini 配置：1440 帧 × 2 字节 = 2880 字节/帧 = 90ms。
- **A113 采集位深转换**（LX06/OH2P 的麦克风只支持 S32 采集，`record.go:13,333-345`）：请求 16bit 时实际以 `S32_LE` 采集，再逐样本 `int32(v) >> 8` 后 clamp 到 int16 写回 S16（PDM 数据在 S32 低 24 位，`record.go:348-380`）。Zig 重写若直接调 ALSA 需复刻这一步。
- 每帧发送：`SendStream("record", chunk, nil)` → binary 帧（`main.go:444-446`）。

### 3.3 下行 play 流

- `start_play` 启动（`apps/client/services/audio/play.go:44-53`）：
  ```
  aplay --quiet -t raw -f S<BITS>_LE -r <rate> -c <ch> --buffer-size <buf> --period-size <period> -
  ```
  （stdin 管道；数据从 100 深度 channel 缓冲写入，满了直接丢帧，`play.go:66,96-111`）
- 收到 tag=="play" 的 Stream 即把 bytes 写入 stdin（`main.go:482-487`）。播放未启动时丢弃并返回错误。
- gemini 把模型返回的 PCM 原样 `SendStream("play", data, nil)` 下发（`apps/gemini/server.go:176-178`），不做分块/重采样。

### 3.4 usock 后端（接管固件麦克风，可选高级路径）

`-capture-backend usock`（需 root）时客户端不再 arecord，而是伪装成固件的 speech 服务，从 mipns 收 PCM：

- **套接字**：`SOCK_DGRAM` unixgram，绑定 `/tmp/mico_aivs_lab/usock/speech.usock`（`apps/client/services/audio/usock.go:21,88-93`）。最大包 256KB（`usock.go:24`）。
- **包格式**：手写 protobuf wire format（varint/length-delimited）。外层：field1=方向（0=上行 1=下行，varint）、field2=上行 body（bytes，`usock.go:236-250`）；下行外层用 field3 装 body（`usock.go:379`）。
- **上行类型**（body 的 field1，`usock.go:29-33`）：0=Register、1=StreamPrepare、2=StreamCancel、3=StreamTransmitting、4=StreamEnd。
- **下行类型**（`usock.go:35-40`）：0=RegisterResponse、1=StreamPrepareResponse、2=StopCapture、3=ExpectSpeech、5=DialogFinish、9=EnableVoiceWakeup。
- 关键交互（`usock.go:267-356`）：
  - Register（校验 codec 子字段必须 pcm/pcm16/s16le，否则拒绝，`usock.go:269-275`）→ 回 RegisterResponse(0) + EnableVoiceWakeup(9)。
  - StreamPrepare（field3 嵌套：1=activation、2=interaction）→ 生成 32 hex 字符 dialogID，回 `StreamPrepareResponse(1)`{field2=dialogID, field3=消息{field1:bool true}}；同时发 `kws` 事件（activation==0 时）和 `speech` 事件 `{"type":"Keyword"|"FollowUp","turn_id":N,"interaction_mode":N}`。
  - StreamTransmitting（field4 嵌套：1=transmitType、2=data）→ transmitType==2(ASR) 的 data 就是 PCM 帧，原样走 `record` Stream 上行；0/1 为唤醒音频，忽略。
  - StreamCancel/StreamEnd → 发 `speech` 事件 `{"type":"Cancelled"|"End","turn_id":N}`。
  - StopCapture：`{field1:2, field2:dialogID}`；DialogFinish(5)：field2=dialogID、field6=嵌套{1:false,2:continue,3:continue,4:!continue,5:chatCount,6:dialogCount}（`usock.go:401-433`）；ExpectSpeech(3) 附 field4={field2:false}。
- 注册等待 15s 超时；watchdog 每 2s 检查 socket 与 bind mount 存活，消失即 fatal 回退 noop（`usock.go:110-131,182-206`）。
- **接管脚本** `usock_takeover.sh`（prepare/protect/restore 三阶段，`usock.go:47-48` + `apps/client/services/audio/usock_takeover.sh:137-236`）：prepare 停 `pns`+`mico_aivs_lab`、sed 出去掉 `-r opus32` 的 pns init 脚本 bind-mount 到 `/etc/init.d/pns`；protect 把 speech.usock 自身 bind-mount 保护、以客户端 PID 起看门狗、恢复两服务；restore 全部还原。pns 进程名集合：`mipns-xiaomi/sai/gmems/siot/aispeech/horizon/nuance`（`usock_takeover.sh:22`）。
- Zig 客户端若保留 usock 能力需移植 protobuf 编解码 + 该脚本；若只做 noop 后端可整段省略（协议上服务端只关心 `record` Stream 与 start/stop_recording）。

---

## 4. 事件上报（Event 全集）

### 4.1 `kws`（唤醒词）

- 来源：tail `/tmp/open-xiaoai/kws.log`（`apps/client/services/monitor/kws.go:9`）。
- 行格式：`<时间戳数字>@<唤醒词>`，时间戳相同去重；`__STARTED__` 为服务启动标记（`kws.go:33-53`）。
- 上报 payload（**Go 结构体无 json tag，键名是大写开头**，`kws.go:11-14`）：
  ```json
  {"Event":{"id":uuid,"event":"kws","data":{"Type":"Keyword","Keyword":"小爱同学"}}}
  ```
  usock 模式下由 speech 事件触发等价的 `{"Type":"Keyword"}`（`usock.go:319`）。
- 服务端用途：kws_interrupt 开启时打断当前 AI TTS（`apps/chat/engine.go:111-116`）。

### 4.2 `instruction`（语音识别最终结果）

- 来源：tail `/tmp/mico_aivs_lab/instruction.log`（`apps/client/services/monitor/instruction.go:3`）。
- `data` 是 FileMonitorEvent 的自定义序列化（`apps/client/services/monitor/file.go:17-27`）：
  - 新文件：`data` = JSON 字符串 `"NewFile"`
  - 新行：`data` = `{"NewLine":"<整行原文>"}`
- 行原文是小米固件的识别日志 JSON（`main.go:167-192`、`pkg/music/commands.go:35-47`）：
  ```json
  {"header":{"namespace":"SpeechRecognizer","name":"RecognizeResult"},
   "payload":{"is_final":true,"results":[{"text":"用户说的话"}]}}
  ```
  只有 `namespace=SpeechRecognizer`（忽略大小写）且 `name=RecognizeResult` 且 `is_final=true` 的行才含用户文本。
- 兼容性：服务端解析同时接受 `{"Type":"NewLine","Line":...}`（Go 旧格式）与 `{"NewLine":...}`（Rust 格式），以及裸字符串 `"NewFile"`（`pkg/music/commands.go:28-79`）。**Zig 客户端建议只发 `{"NewLine":"..."}`**，这是最简且被所有版本服务端接受。
- 文件监控参数：轮询 100ms、等文件出现 200ms、支持 rotation/truncate 重开（`file.go:64-67`）。

### 4.3 `playing`（播放状态）

- 来源：每 **200ms** 跑一次 `mphelper mute_stat`，stdout 含 `"1"`→Playing、`"2"`→Paused、否则 Idle；**只在变化时上报**（`apps/client/services/monitor/playing.go:54-83`）。
- payload：`data` = JSON 字符串 `"Playing"` / `"Paused"` / `"Idle"`（裸字符串，`module.go:1146-1157` 解析）。
  ```json
  {"Event":{"id":uuid,"event":"playing","data":"Playing"}}
  ```
- **没有 started/finished/progress 三元消息**——进度类信息服务端自己用 `player_get_play_status` 轮询（§6.4）。切歌判定全部由服务端基于本事件 + 轮询完成。

### 4.4 `speech`（仅 usock 模式）

- `data` 形如 `{"type":"Keyword|FollowUp|End|Cancelled","turn_id":N,"interaction_mode":N}`（`usock.go:325-327,350`）。noopusock 模式不发。

---

## 5. 服务端 → 客户端的典型调用序列（协议使用样例）

1. **连接建立后（chat）**：2s 后 `run_shell` `/usr/sbin/tts_play.sh '已连接'`（非阻塞 15s 超时版本，`apps/chat/server.go:166-178`、`speaker.go:39-55`）。
2. **连接建立后（gemini）**：1s 后先 TTS 欢迎语，再 `start_recording`(16k)、`start_play`(24k)（`apps/gemini/server.go:122-162`），随后持续收 `record` Stream、持续发 `play` Stream。
3. **用户说话（chat）**：客户端上报 `instruction` → 服务端匹配关键词 → `stop_tts`（轻打断，1500ms 超时）→ 流式 LLM → 按句 `run_shell` `/usr/sbin/tts_play.sh '<句子>'`（阻塞 10 分钟超时，`engine.go:187-196,364-382`、`speaker.go:51-55`）。
4. **播 URL**：`run_shell` `miplayer -f '<url>'`（阻塞 10min）或 `ubus -t 5 call mediaplayer player_play_url '{"url":"...","type":1}'`（10s，`apps/chat/speaker.go:57-66`）。
5. **打断小爱云端**：`run_shell` `/etc/init.d/mico_aivs_lab restart >/dev/null 2>&1`（`apps/chat/speaker.go:22-26`）。
6. **音乐模块播放**：见 §6。
7. **周期性例行查询**：`run_shell` `player_get_play_status` / `mphelper mute_stat`（默认 1s 一次，`pkg/music/config.go:344-347`）——Zig 客户端 `run_shell` 实现必须能高频并发承受这两条。

---

## 6. 音乐联动（pkg/music 如何通过协议操控音箱）

音乐模块全部能力都落在**两种 RPC（run_shell / stop_tts）+ 两种事件（instruction / playing）**上；没有专属音乐 RPC。以下命令脚本均出自 `pkg/music/player.go`。

### 6.1 播放一首（PlayURL 复合脚本，player.go:366-406）

```
ubus -t 2 call mediaplayer player_reset >/dev/null 2>&1 ; \
ubus -t 2 call mediaplayer player_play_operation '{"action":"play","media":"common"}' >/dev/null 2>&1 ; \
sleep 0.1 ; \
ubus -t 5 call mediaplayer player_play_url '{"url":"<URL>","type":1}' || true
```
超时 5000ms。顺序不可换：reset 清掉云端残留 PlayList → play_operation 把 mediaplayer 拉出 wakeup 缓存态 → sleep 0.1 → 下发 URL（`player.go:317-362` 的状态机考证）。exit_code != 0 视为失败。

### 6.2 其余控制命令

| 动作 | 脚本 | 超时 | 出处 |
|---|---|---|---|
| TTS 播报 | `/usr/sbin/tts_play.sh '<text>'`（单引号转义 `'`→`'\''`） | 15000ms，失败 1200ms 后重试一次 | player.go:629-674 |
| 停止 | `mphelper pause` | 2000ms | player.go:410-419 |
| 暂停/恢复 | `mphelper pause` / `mphelper play` | 2000ms | player.go:423-464 |
| 断点 seek | `ubus -t 2 call mediaplayer player_set_positon '{"position":<ms>,"media":"common"}' 2>&1 \|\| true`（**positon 是固件 typo**） | 3000ms | player.go:543-556 |
| 清残留 PlayList | `ubus -t 2 call mediaplayer player_reset >/dev/null 2>&1 \|\| true` | 3000ms | player.go:747-756 |
| 杀小爱云端 | `/etc/init.d/mico_aivs_lab restart >/dev/null 2>&1`（播放期每 30s 心跳一次） | 3000ms | player.go:706-721,1302 |
| 停 TTS | RPC `stop_tts` | 1500ms | player.go:687-689,759-766 |
| 查播放状态 | `ubus -t 2 call mediaplayer player_get_play_status 2>/dev/null` | 3000ms | device_poll.go:86-95 |
| 诊断上下文 | `ubus -t 2 call mediaplayer player_get_context 2>&1` | 3000ms | player.go:1359-1368 |

`player_get_play_status` 输出解析（device_poll.go:42-68）：外层 `{"code":0,"info":"<json字符串>"}`，info 内层 `{"status":0|1|2,"play_song_detail":{"position":ms,"duration":ms}}`（0 空闲/1 播放/2 暂停；position/duration 可能是字符串数字）。

### 6.3 服务端音乐状态机要点（Zig 客户端无需实现，但要理解其对客户端的依赖）

- 切歌驱动 = `playing` 事件（边沿）+ 每秒 `player_get_play_status` 轮询（电平），二者谁先到谁推进（device_poll.go:12-26）。
- 防误切歌常量：PlayURL 后 5s 内的 Idle 忽略（playGracePeriod，player.go:90）；Speak 期间抑制 18s+3s（player.go:94-98）；播放不足时长 70% 的 Idle 判定为手动暂停不切歌（earlyIdleThresholdRatio，player.go:115）；连续 2 次 Idle 才算真停（devicePollIdleCount，device_poll.go:30）；设备报的 duration 与当前曲差 5s 以上判定被云端接管、立即抢回（device_poll.go:31,169-174）。
- 播放模式：Sequence / RepeatOne / RepeatAll / Shuffle（player.go:69-74）。

### 6.4 音乐语音指令集（服务端侧语义，客户端只管转发 instruction）

默认关键词全集（`pkg/music/config.go:201-229`）：

- 播放：`播放xxx`（前缀提取）；下载：`下载xxx`
- 停止：`停止播放/停止/闭嘴/别放了/不要放了/关机`；暂停：`暂停/暂停播放/暂停一下/先暂停`；继续：`继续播放/接着播放/恢复播放`（长口令），`继续/接着放/继续放/继续听/接着听`（短口令，仅音乐会话活跃时接管，`module_features.go:305-335`）
- 切歌：`下一首/下一个/下一集/下一章/下一回/下集/换一集`、`上一首/…上一集` 等
- 模式：`单曲循环`、`全部循环/列表循环`、`随机播放`；随机播：`随便听听`
- 收藏：`加入收藏/收藏/收藏这首/我喜欢这首歌`…；取消收藏：`取消收藏/不喜欢这首歌`…；播收藏：`播放收藏/播放我的收藏/听收藏`…
- 曲库：`刷新曲库`；故事续播：`继续播放故事/接着听故事`…
- 默认故事：`默认故事是X`（设置）、`默认故事是什么`（查询）、`清除默认故事`（清除）（`commands.go:122-125`）
- 集数解析正则：`(?:第)?([0-9零〇一二三四五六七八九十百千两]+)[集回]`，支持中文数字（`commands.go:134,254-311`）

### 6.5 音乐文件下发（HTTP 文件服务）

- 服务端在 `:18080`（默认）起静态服务（`pkg/music/config.go:329-331`）。
- URL 形态：`http://<base_url>/file/<hex(绝对路径)>/<url-escaped 文件名>`（`pkg/music/server.go:90-103`）。hex 为绝对路径字节的十六进制。
- 仅 GET/HEAD，支持 Range（`Accept-Ranges: bytes` + http.ServeContent），MIME 显式表：mp3=audio/mpeg、flac=audio/flac、wav=audio/wav、m4a=audio/mp4、aac=audio/aac、ogg=audio/ogg（`server.go:117-129,172-189`）——mediaplayer 拿到 octet-stream 会回退云端试听，MIME 必须正确。
- base_url 连接感知：客户端用哪个 host 连 WS，就用同一 host 拼 URL（`apps/chat/server.go:120-129`、`pkg/music/module.go:286-300`）。
- 白名单机制：只有 indexer 扫到的 + LX 下载的文件可访问。

### 6.6 LX Sync Server 在线音乐（HTTP API）

客户端不直接接触；服务端调用（`pkg/music/lx.go`）：

| 端点 | 方法 | 参数 | 认证头 | 出处 |
|---|---|---|---|---|
| `/api/music/search` | GET | `name=<关键词>&source=<kw|tx|wy|kg|mg>&type=song&page=1&pages=1` | 见下 | lx.go:173-211 |
| `/api/music/url` | POST JSON | `{"songInfo":<搜索项原样>,"quality":"128k\|320k\|flac"}` → `{"url":…,"type":…}` | 见下 | lx.go:213-258 |
| `/api/music/download` | GET | `url=<直链>&filename=<文件名>&tag=0&name=<歌名>&singer=<歌手>` | 见下 | lx.go:261-289 |
| `/api/user/login` | POST JSON | `{"username":…,"password":…}` → `{"success":bool,"token":…}` | 无 | lx.go:347-394 |

认证头（lx.go:331-345）：`x-frontend-auth: <frontend_auth>`（可选管理员口令）、`x-user-token: <token>`（配置的 user_token 或登录所得）。HTTP 超时默认 10s（lx.go:56-65）。

---

## 7. 多服务端切换（-switch 机制）

实现在 `apps/client/cmd/client/main.go:25-29,212-347`：

- **命令行**：`client -switch ws://IP:4399 ws://IP:4400`，多个位置参数 = 服务端列表。
- **远程连接模式（默认，无 -switch）**：按顺序尝试所有地址，成功即用；全失败退避重试（1s→30s）。用途：LAN + Tailscale 容错（`main.go:254-277`）。
- **切换模式（-switch）**：只连 `urls[currentIndex % len]`；`-switch-keywords`（默认 `小智模式,对话模式`）命中用户语音（instruction 的最终文本 `Contains` 匹配）时：该条 instruction **不转发服务端**，向 `switchRequested` channel 发信号 → dispose 全部资源（消息管理器、播放器、录音、监视器）→ `currentIndex++` 连下一个（`main.go:91-107,285-311`）。
- 切换词匹配在客户端本地做（`main.go:92-104`），所以 Zig 客户端必须保留「instruction 文本本地解析」能力才能支持该模式。
- 会话处理：每次切换都是全新 WS 连接 + 全部 RPC/事件重新初始化；客户端不保存任何跨连接状态（`main.go:154-164` dispose 清单）。

---

## 8. 小米系统对接（ubus / shell 命令全表）

以下均通过 `run_shell`（`sh -c`）执行。ubus 语法：`ubus [-t <sec>] [-S] call <对象> <方法> '<json>'`。权威参考：`docs/shells/README.md`（从固件 squashfs 提取）。

### 8.1 mediaplayer（ubus 对象 `mediaplayer`）

| 方法 | 参数 JSON | 用途 | 代码出处 |
|---|---|---|---|
| `player_play_url` | `{"url":"<url>","type":1}`（type:1=交互式播放） | 播单个 URL | apps/chat/speaker.go:63、player.go:380 |
| `player_play_operation` | `{"action":"play\|pause\|toggle\|next\|prev","media":"common\|wakeup_local"}` | 播放控制/唤醒 mediaplayer | player.go:378、speaker.go(services):226-240 |
| `player_stop` | `{}` | 停止 | utils/shell.go:84 |
| `player_reset` | （无参） | 清空 PlayList/track_list/唤醒态/TTS缓存/last_dialog_id | player.go:749、docs/shells/README.md:214 |
| `player_wakeup` | `{"action":"start\|stop"}` | 唤醒缓存态开关（stop 后缓存 URL 才开播） | apps/client/services/speaker.go:204-218 |
| `player_get_play_status` | （无参） | 查 status/position/duration | device_poll.go:90 |
| `player_get_context` | （无参） | 完整上下文（volume、audio_meta.cp 等） | player.go:1360 |
| `player_set_positon` | `{"position":<ms>,"media":"common"}` | seek（固件 typo 拼写） | player.go:550 |
| `player_set_volume` | `{"volume":0-100,"beep":0\|1}` | 音量 | docs/shells/README.md:207 |
| `player_play_index` / `player_play_album_playlist` / `player_play_music` / `player_set_loop` 等 | 见 docs/shells/README.md:196-217 | 项目未直接用，固件支持 | |

### 8.2 pnshelper（事件通知，ubus 对象 `pnshelper`，方法 `event_notify`）

| 参数 JSON | 含义 | 出处 |
|---|---|---|
| `{"src":1,"event":0}` | 请求追加收音（follow-up capture，continue_dialog 用） | usock.go:442、services/speaker.go:162 |
| `{"src":3,"event":7}` | 麦克风开 | services/speaker.go:123 |
| `{"src":3,"event":8}` | 麦克风关 | services/speaker.go:131 |
| `{"src":3,"event":12}` | TTS 开始（触发系统 ducking，压低其他音源） | utils/shell.go:88、services/speaker.go:183 |
| `{"src":3,"event":13}` | TTS 结束（恢复音量，必须与 12 成对） | utils/shell.go:89、services/speaker.go:193 |

### 8.3 mibrain（ubus 对象 `mibrain`）

| 方法 | 参数 JSON | 用途 | 出处 |
|---|---|---|---|
| `ai_service` | `{"tts":1,"nlp":1,"nlp_text":"<文本>"}` | 让原生小爱说话/处理 | services/speaker.go:138-149 |
| `text_to_speech` | （tts_play.sh 内部使用） | 云端 TTS 合成 | docs/shells/README.md:48 |

### 8.4 常用 shell 命令（设备端二进制）

| 命令 | 作用 | 出处 |
|---|---|---|
| `mphelper play/pause/toggle/next/prev/mute_stat/volume_get/volume_set N/tone URL` | mediaplayer 薄壳（mute_stat 输出含 1=播放 2=暂停） | docs/shells/README.md:18-35、playing.go:64 |
| `/usr/sbin/tts_play.sh '<text>'`（选项 -l 循环 -k 保留 -d 删 -n 通知PNS） | 文字→TTS→播放；同步阻塞 3-5s；内部 mphelper pause→mibrain text_to_speech→miplayer -f→恢复 | docs/shells/README.md:41-64、player.go:613-628 |
| `miplayer -f <file>` | 直接 ALSA 播音频文件 | apps/chat/speaker.go:59 |
| `/etc/init.d/mico_aivs_lab restart` | 重启小爱云端 NLP/TTS 代理（AbortXiaoAI；副作用 mibrain 哑 1-2s） | player.go:714、docs/shells/README.md:244 |
| `/etc/init.d/pns start/stop` | 语音前端服务集（mipns-*） | usock_takeover.sh:8 |
| `fw_env -g/-s boot_part` | 读/写启动分区 | services/speaker.go:20-40 |
| `micocfg_model` / `micocfg_sn` | 设备型号 / SN | services/speaker.go:42-56 |
| `qplayer play <opus>`、`easy_play <file>`、`tplay <raw_pcm>`(16k mono S16LE)、`notify.sh shutdown\|ble\|setup` | 提示音/裸 PCM 播放 | docs/shells/README.md:96-126 |
| `/usr/share/sound/*.opus`、`/usr/share/common_sound/*.opus` | 固件内置提示音（welcome.opus 等） | services/speaker.go:243-257 |

### 8.5 与原生小爱的共存/打断策略（协议时序含义）

1. **轻打断**：`stop_tts` 只杀客户端自己管理的 tts_play.sh/miplayer；仅当确有管理中的播放时才额外 `mphelper pause` + `player_stop`，避免误停背景音乐（`utils/shell.go:182-207`）。
2. **重打断（AbortXiaoAI）**：重启 mico_aivs_lab 杀掉云端 NLP/TTS 流水线，防云端试听版 URL 覆盖本地播放（`pkg/music/player.go:691-721`）。播放期间每 30s 心跳重复一次（config.go:99-105）。
3. **ducking**：TTS 前后必须成对发 `pnshelper event_notify {src:3,event:12/13}`，否则 mediaplayer 音量不恢复（`utils/shell.go:87-101`）。
4. **wakeup 缓存态陷阱**：mediaplayer 处于 wakeup 态时 player_play_url 只入 PlayList 不播；必须先 player_reset + play_operation play（§6.1 的复合脚本即为此设计，`player.go:323-361`）。

---

## 9. 客户端命令行与运行环境

### 9.1 命令行参数（`apps/client/cmd/client/main.go:25-29`）

| 参数 | 默认 | 说明 |
|---|---|---|
| `-switch` | `false` | 切换模式（多服务端语音切换） |
| `-switch-keywords` | `小智模式,对话模式` | 切换词，逗号分隔（`main.go:334-347`） |
| `-capture-backend` | `noop` | `noop`（arecord/aplay）或 `usock`（接管 speech.usock，需 root） |
| 位置参数（≥1 必填） | — | 服务端 WS URL 列表；鉴权写进 query：`?username=&password=` 或 `?u=&p=` |

启动示例（`apps/client/README.md:30-44`）：

```shell
/data/open-xiaoai/client ws://192.168.1.100:4399
/data/open-xiaoai/client -capture-backend usock ws://host:4399
/data/open-xiaoai/client ws://192.168.1.100:4399 ws://my-tailscale-host:4399   # 顺序容错
/data/open-xiaoai/client -switch ws://IP:4399 ws://IP:4400                    # 语音切换
/data/open-xiaoai/client "ws://host:4399?u=admin&p=123"                       # 带认证
```

### 9.2 配套脚本（apps/client/ 目录，仓库自带）

- `init.sh`：launcher。无参/传地址 = start；`start|daemon|stop|restart|status`、`upgrade <path>`（自检→替换→失败回滚 client.bak）。无参时从 `/data/open-xiaoai/server.txt` 读地址；锁目录 `/tmp/xiaoai-client` 单实例；退出 5s 拉起、连续 10 次快速崩溃放弃；日志 `/tmp/xiaoai-client.log` 超 1MB 截断（README.md:47-84）。
- `boot.sh`：放 `/data/init.sh` 开机自启，等网络就绪后后台跑 init.sh（README.md:84-94）。
- 目标平台：ARMv7 Linux（LX06/OH2P），交叉编译 `CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7`（README.md:118-122）。Zig 交叉目标即 `arm-linux-musleabihf` 级别的裸 ARMv7。

### 9.3 客户端**没有配置文件**——一切配置来自命令行；服务端配置才是 YAML（`apps/chat/config.yaml` 全量示例 + `apps/chat/config.go:58-77` 结构）。

### 9.4 客户端内部常量速查

| 常量 | 值 | 出处 |
|---|---|---|
| VERSION | `1.0.0` | base/base.go:5 |
| run_shell 普通超时 | 10s | utils/shell.go:41 |
| run_shell TTS/miplayer 超时 | 10min，可被 stop_tts 打断（取消时 exit_code=-1） | main.go:380、shell.go:109-180 |
| shell 输出上限 | 512KB（stdout/stderr 各自） | utils/shell.go:13 |
| 停止原生播放脚本 | `mphelper pause` + `ubus call mediaplayer player_stop '{}'` | utils/shell.go:82-85 |
| 录音默认 | 16k/mono/S16/period 320/buffer 1280 → 2560B/帧(80ms) | audio/config.go:13-21 |
| 事件队列 | 256（满即丢） | connect/handler.go:16 |
| 文件轮询 | 100ms（读）/200ms（等文件） | monitor/file.go:64-67 |
| 播放状态轮询 | 200ms | monitor/playing.go:61 |
| usock 注册超时/watchdog | 15s / 2s | audio/usock.go:110,183 |
| 重连退避 | 1s 起，×2，上限 30s；dial 超时 10s | main.go:243,325-332 |

---

## 10. Zig 客户端实现清单（最小兼容集）

1. **WS 客户端**：连任意路径、Basic Auth（query 提取）、自动回 pong、读错误即按退避重连、可被新连接顶替。
2. **JSON 信封**：单键 `Request/Response/Event/Stream`；UUID v4 id；`code:0/msg:"success"`；错误 `code:-1`。
3. **RPC 服务端角色**（响应服务端请求）：实现 §2.5 的 9 个 command；`run_shell` 用 `sh -c`，返回 `{stdout,stderr,exit_code}`；高频 `player_get_play_status`/`mphelper mute_stat` 必须低开销。
4. **RPC 客户端角色**：`CallRemote(command,payload,timeoutMs)`，默认 10000ms；先登记 pending 再发送。
5. **Stream**：binary 帧 = JSON，`bytes` 为 base64；上行 tag `record`（16k mono S16LE，2560B/帧）；下行 tag `play` 直写播放管道。
6. **播放管道**：`aplay --quiet -t raw -f S16_LE -r <rate> -c 1 --buffer-size <buf> --period-size <period> -`（stdin）。
7. **录音管道**：`arecord … -f S32_LE`（16bit 请求时）+ `>>8` clamp 转 S16 + 按 buffer_size 帧分块。
8. **三个监视器**：kws.log（`ts@kw`）、instruction.log（SpeechRecognizer JSON）、`mphelper mute_stat` 200ms；事件 payload 见 §4。
9. **可选**：usock 后端（§3.4 protobuf + takeover 脚本）、`-switch` 模式（本地解析 instruction 文本匹配切换词）。

### 已知不兼容风险点

- Event/Stream 的 `bytes`/`data` 大小写与 omitempty 语义是硬契约（Go 默认 `[]byte`→base64、字段名即 JSON 键）。
- `kws` 事件 data 的键是 `Type`/`Keyword`（无 tag 的 Go 导出字段，大写开头）；`playing` 是裸 JSON 字符串；`instruction` 是 `{"NewLine":...}` 或 `"NewFile"`——服务端按这些精确形态解析（`pkg/music/commands.go:29-33` 兼容表）。
- 服务端 chat/gemini 均为**单设备**语义；Zig 客户端不要并发保持两条连接到同一 server。
- `run_shell` 的 TTS 脚本必须可打断（stop_tts 到达时 kill 进程组），否则服务端 stop_tts(1500ms) 会超时并连锁影响打断体验。
