# 端到端联调报告（Round 3 一阶段 + 二阶段真客户端 `ox-host` 实跑全绿）

日期：2026-12-26
范围：Go 服务端回声模式联调框架（一阶段实跑 + 二阶段真 Zig 客户端 `zig-out/bin/ox-host --ox-only` @ `497584e` 全链路实跑）。

## 联调环境与入口

- 服务端回声模式：无外部依赖、无需密钥的 `echo` 语言模型提供方（`server-go/internal/provider/llm_echo.go`），支持按字符分块流式输出并响应上下文取消。
- 一阶段联调工具：`server-go/tools/e2e/main.go`（`cd server-go && make e2e`），自动分配随机本地端口、临时配置/SQLite/音乐索引/WAV，禁用 CGO 编译启动 `cmd/server`，联合 `zig-out/bin/ox-smoke` 验证握手、Basic Auth、`get_version` 与裸格式 `record` Stream，并在 Go 模拟客户端上验证 chat/stop_tts/music。
- 二阶段联调骨架：`server-go/tools/e2e/phase2.go` 与 `phase2_test.go`（`make e2e-phase2` / `make e2e-phase2-selftest`），基于进程内真实 `gateway.Server` + `device.Session` + `memory.Store` + `ChatSkill` + `MusicSkill` + `admin.Server` 拉起双实例 A/B：
  - 新增只读观测钩子 `gateway.RPC.SetRequestObserver` / `SetResponseObserver`（`server-go/internal/gateway/rpc.go`，默认 `nil` 零副作用），用于准确断言服务端实际发出的 `run_shell`/`stop_tts`/`start_play`/`stop_play` 与对端响应（含重复 `Response` 检出）。
  - 通过 `safeLogFile` 安全备份/还原 `/tmp/open-xiaoai/kws.log` 与 `/tmp/mico_aivs_lab/instruction.log`，启动前写入基线噪声以匹配 `FileTail` 首次跳尾语义。
  - 支持 `-zig-client` + `-zig-args`（模板占位 `{url1}`/`{url2}`/`{config}`/`{web_port}`/`{kws_log}`/`{instruction_log}`/`{tmp_dir}`）拉起真客户端，或 `-no-zig-launch -listen-host 0.0.0.0 -advertise-host <LAN_IP>` 等待真机 LX06 接入；`-zig-web-url` 轮询 Zig 侧 `/api/status` 的 `ox_play_frames` 验证下行 `play` 帧实收。
- 服务端流接收计数：网关消息分发器维护总流帧数、`record` 帧数与 `record` 字节数原子计数，经 `/healthz` 输出。

## 一阶段验证结果（`make e2e`）

汇总：`PASS=7`、`FAIL=0`、`PENDING=3`（已于二阶段骨架落地后复跑确认）。

| 步骤 | 状态 | 验证方式 | 结果说明 |
| --- | --- | --- | --- |
| Echo 模式与管理台 Basic Auth | PASS | 实起服务端 HTTP 请求 | 未认证访问管理状态接口返回 401；携带有效凭据返回 200，且活动模型提供方为 `echo`。 |
| 握手与 Basic Auth | PASS | Zig `ox-smoke` 与未认证探测 | 未认证 WebSocket 握手返回 401；`ox-smoke` 携带查询凭据完成 HTTP 101 与 `Sec-WebSocket-Accept` 校验。 |
| `get_version` RPC | PASS | Zig `ox-smoke` | `ox-smoke` 主动发起 `get_version` 调用并成功收到服务端返回版本 `1.0.0`。 |
| 上行 `record` Stream（裸格式） | PASS | Zig `ox-smoke` + 服务端健康计数 | `ox-smoke` 连续发送 3 帧裸格式 `record` 音频流（每帧 2880 字节）；服务端健康检查计数确认实收 3 帧共 8640 字节。 |
| 对话技能触发与 `echo` 流式回复 | PASS | Go 模拟 WebSocket 客户端 | 上行带 `speaker_id` 的 `instruction` 事件后，服务端触发聊天技能、流式分句经 `run_shell` 调用设备端 `tts_play.sh`，且管理接口查得说话人 `e2e-mom` 的用户与助手消息已写入 SQLite（提供方标记为 `echo`）。 |
| `stop_tts` 打断 | PASS | Go 模拟 WebSocket 客户端 | 上行 `kws` 唤醒事件后，服务端正确下发 `stop_tts` RPC 并收到模拟客户端成功响应。 |
| 音乐本地音频播放 RPC | PASS | Go 模拟 WebSocket 客户端 | 等待后台索引完成后发送「播放晴天」指令，服务端下发 `run_shell` 调用 `mediaplayer` 的 `player_play_url` 指向本地测试 WAV 地址；联调工具直连该 HTTP 地址返回 200 并读回完整音频字节。 |
| TTS 下行 `play` Stream（原始 PCM） | PENDING | 待真 Zig 客户端补跑（二阶段 P2-2） | 服务端 `cmd/server` 默认走 `tts_play.sh` 而非内置 TTS 原始 PCM 合成；二阶段骨架已通过 `device.Session.StartPlay`/`SendPlayStream`/`StopPlay` 覆盖线上协议路径。 |
| 音乐 `start_play` 原始 PCM RPC | PENDING | 待真 Zig 客户端补跑（二阶段 P2-3） | `MusicSkill` 本体通过 `run_shell` 调用 `mediaplayer player_play_url` 播本地 HTTP 音频；二阶段骨架将在真客户端联调时双验 `player_play_url` 与 `start_play`/`stop_play` 线上契约。 |
| `-switch` 多服务端语音切换 | PENDING | 待真 Zig 客户端补跑（二阶段 P2-4） | 等待 Charlie 完成 `main.zig` / `ox_runtime.zig` 集成并提交后，拉起双 `server-go` A/B 补跑全链路。 |

## 二阶段真 Zig 客户端实跑结果（`ox-host --ox-only` @ `497584e`）

执行命令（`server-go/` 目录）：
`go run ./tools/e2e -phase1=false -phase2 -zig-client zig-out/bin/ox-host -zig-args '--ox-only' -timeout 90s`

汇总：`PASS=4`、`FAIL=0`、`PENDING=0`（`ox-host` 与双实例 `server-go` A/B 真连；`dupResp=0`、JSON 反转义探针、`P2-4` 双向切换及 `<id>-sys` 静默提交全部通过）。

| 步骤 | 状态 | 结果说明 |
| --- | --- | --- |
| P2-1 `instruction` 监视器上行真回环 | PASS | 非 `is_final` 与 `namespace=TTS` 过滤不落库；`is_final:true`（`speaker_id=e2e-zig`）经 `InstructionMonitor` 上行 → `echo` 流式分句 2 句 `tts_play.sh` → SQLite 落库；`kws.log` 同时间戳去重后仅 1 次 `stop_tts`（`code=0`）；活跃 `sleep 5 # tts_play.sh` 被杀返回 `exit_code=-1`；**零重复 `Response`（`dupResp=0`）**，且**服务端日志不再出现 `unmatched response dropped (id=...-sys)`**。 |
| P2-2 TTS 下行 PCM `play` Stream 到音箱播放路径 | PASS | `device.Session.StartPlay(24k)` → 3×2560B 裸格式 `play` Stream → `StopPlay` 全通；`/api/status` 中 `ox_play_frames` 增量 `= 3`。注：`cmd/server` 的 `ChatSkill` 默认仍走 `tts_play.sh`。 |
| P2-3 `music` `start_play` RPC 与 `player_play_url` 真链路 | PASS | 「播放晴天」触发 `run_shell(player_play_url)`，HTTP GET 返回 200 且字节完整（32044B `RIFF` WAV）；「暂停」触发 `mphelper pause`；`start_play`/`stop_play` 契约 `code=0`；**`payload反转义=ok`**（`printf '%s' '{"url":"http://127.0.0.1/ok","type":1}'` 原样回显）。注：`MusicSkill` 本体走 `player_play_url`。 |
| P2-4 `-switch` 多服务端语音切换 | PASS | A→「帮我切换到小智模式」切到 B 且未泄露给 A；「请第二台回声验证」（含「台」字 `0x8F`）正常上行至 B 完成 `echo` 对话落库（`speaker_id=e2e-zig-b`）且不串入 A；B→「进入对话模式」成功回切 A。 |

注：A→B 切换瞬间日志出现 1 条 `unmatched response dropped (id=bb922c12-3714-402c-b2bc-9f0e13a9b0bc)`，系切换断开前 A 正在重试的「好的，已暂停」`Speak` RPC 在会话清理后返回的在途响应（非 `<id>-sys` 派生响应），属正常断连竞态。

历史记录：
- `ox-host @ 8c0de96` 首跑为 `PASS=3 FAIL=1 PENDING=0`（定位出 `tokenizeAny(u8, ..., ",，")` UTF-8 误拆分 Bug 与 `<id>-sys` 响应日志噪声，均已在 `497584e` 修复闭环）。
- 模拟对端骨架自检（`make e2e-phase2-selftest` 与 `go test -race ./tools/e2e`）：`PASS=4 FAIL=0 PENDING=0`。

## 风险项闭环记录（未改动 Zig 代码）

1. **`stop_tts` 同 `id` 双 `Response`**：`8c0de96` 修复（实测 `dupResp=0`）。
2. **`run_shell` payload JSON 反转义**：`8c0de96` 修复（实测 `P2-3` `payload反转义=ok`）。
3. **`ox_runtime.zig` `playHasData` 缺 `return`**：`8c0de96` 修复。
4. **宿主机无法跳过 `arecord`**：`8c0de96` 修复（`zig build ox-host` + `--ox-only`）。
5. **`switch_keywords` `tokenizeAny` UTF-8 字节拆分 Bug（阻塞 `P2-4`）**：`497584e` 修复（`KeywordIter`/`splitKeywords` 码点感知切分，`open_xiaoai.zig` 与 `ox_runtime.zig` 两处换用），实测 `P2-4` 双向切换全绿。
6. **`<id>-sys` 派生响应日志噪声**：`497584e` 修复（`submitInternal` 静默提交），实测 `P2-1` 服务端日志零 `-sys` dropped 告警。

## 静态检查与竞态单测

在 `server-go/` 目录下已执行（P1/P2 返工修复后）：
- `go vet ./...`：通过
- `CGO_ENABLED=0 go build -o /dev/null ./cmd/server`：通过
- `go test -race -timeout 60s -count=1 ./...`：8/8 包全绿（`admin` 1.591s / `device` 1.445s / `gateway` 1.706s / `memory` 1.249s / `music` 3.982s / `provider` 1.217s / `skill` 19.824s / `tools/e2e` 6.056s；顺手修复 `music/server.go` `FileServer.Start` 读取 `s.baseURL` 未加锁的竞态）
- `make e2e`：`PASS=7 FAIL=0 PENDING=3`
- `go run ./tools/e2e -phase1=false -phase2 -zig-client zig-out/bin/ox-host -zig-args '--ox-only' -timeout 90s`（使用现有 `zig-out/bin/ox-host` 产物，21:43 构建）：**`PASS=4 FAIL=0 PENDING=0`**（`P2-1`~`P2-4` 全绿，`dupResp=0`，`payload反转义=ok`）

## server-go P1/P2 返工闭环记录（Echo 评审发回）

| 编号 | 修复项 | 修改文件 | 验证证据 |
| --- | --- | --- | --- |
| P1-1 | `skill` 消费语义与双播报 Bug（`handled bool` 短路 + 显式优先级 `music=10 < weather=20 < default=50 < chat=100` + `LifecycleSkill`/`ConfigReloadSkill`/`StreamSkill`/`StreamTagFilter` 可选接口） | `internal/skill/{skill,chat,weather,music}.go`、`cmd/server/main.go` | `TestRouterSuppressesChatOnWeatherAndStopAndFiltersStreams`（倒序注册仍按优先级短路：「请查一下北京天气」仅播天气且 LLM 0 调用、无 `stop_tts`；「停止」抑制 chat `stop_tts`；`kws` 仍抵达 chat 触发单次 `stop_tts`；音频流仅分发至订阅的 `StreamSkill`） |
| P1-2 | `music` skill `ReloadConfig` 状态一致（预校验 `Validate()` 与构造先于停旧模块；启动失败停掉半成品并置空 `s.mod`/`s.cfg` 防死引用；`reloadMu` 串行化）+ `music.Module` 生命周期字段（`ctx`/`cancel`/`queueStore`/`ownQueueDB`/`player`）加 `lifeMu` 保护 | `internal/skill/music.go`、`internal/music/{config,module,module_features}.go` | `TestMusicSkillReloadConfigFailureConsistency`（非法端口失败保留旧模块；`Start` 失败置空 `s.mod` 且 `OnEvent`/`Shutdown` 安全无操作；重试可恢复）+ 全包 `-race` 零竞态 |
| P1-3 | 后台 goroutine 受控：`handleRefresh` 纳入 `refreshWg`（`Stop()` 调整为先 `jobWg.Wait()` 再 `refreshWg.Wait()` 防 Add/Wait 竞态）；`fileSrv.Start` 纳入 `httpWg`；`Player` 的 `persistSnapshot`/`onSongChange`/`onEpisodeChange` 纳入 `bgWg`，持久化加 `saveMu` 串行锁、序号 `persistSeq` 防乱序与 `ClosePersistence()` 关库前排空/阻断写入 | `internal/music/{module,player}.go` | `TestPlayerPersistenceOrderingAndCloseGuard`（乱序旧快照 `seq=1` 被丢弃、`ClosePersistence` 等待 `onSongChange` 完成且关库后零写入）+ `TestModuleStopWaitsForHandleRefresh` |
| P1-4 | `gateway/server.go` 优雅退出：`httpServer.Shutdown` 使用 5s 超时 context，超时兜底 `httpServer.Close()` | `internal/gateway/server.go` | `go test -race ./internal/gateway` 全绿 + `make e2e` 正常退出 |
| P1-5 | `provider` 健壮性：抽共用 `internal/httpx.NewClient`（消除 `agent_zeroclaw.go`/`llm_openai.go`/`weather.go` 三处重复）；流式请求改用 `Transport.ResponseHeaderTimeout` 替代 `Client.Timeout`；`agent_zeroclaw` 的 `io.ReadAll` 加 `io.LimitReader`（4 MiB 上限检测）；SSE 抽取 `readSSELine` 加 1 MiB 单行长度上限；`conversation_id` 在头/响应/SSE chunk 去重后落库；`LLMProvider` 增可选 `LLMProviderMetadata`/`LLMCloser` 接口 | `internal/httpx/client.go`、`internal/provider/{llm,sse,llm_openai,agent_zeroclaw}.go`、`internal/skill/weather.go`、`cmd/server/main.go` | `TestProviderOptionalInterfacesAndSSELineLimit` + `TestZeroClawRobustnessDedupAndLimits`（5 处同/变 `conversation_id` 仅 2 次落库、超长响应/超长 SSE 行报错、`Client.Timeout==0` 且 `ResponseHeaderTimeout` 生效） |
| P2-6 | 欢迎语 2s 定时器改用 `sess.PlayTTSContext(greetCtx, ...)`；`admin` `handleTTS` 传 `r.Context()`；`handleSaveConfig` 写盘后调 `ConfigManager.SyncFileStat()` 防 1s 内二次重载；`weather` 热重载在 `Proxy`/`TimeoutSec` 变更时重建 fetcher（`fetcher` 读取加 `mu.RLock`）；`ValidateAuth` 改 `subtle.ConstantTimeCompare` 无早退；`rpc.CallRemoteContext` 入口先查 `ctx.Err()` | `cmd/server/main.go`、`internal/admin/admin.go`、`internal/gateway/{config,rpc}.go`、`internal/skill/weather.go` | `TestWeatherSkillReloadRebuildsFetcher`、`TestValidateAuthAndSyncFileStatAndGracefulShutdown`、`TestAdminConfigHotReloadRollbackAndMemoryAPI`（含 `PUT /admin/api/config` 后 `WatchFile` 零冗余重载断言） |
| P2-7 | 仓库卫生：`.gitignore` 排除 `server-go/data/`；`docs/audit/open-xiaoai-protocol.md` 补 Binary Stream 裸本体 JSON 勘误注记；额外修复 `-race` 检出的 `music/server.go` `FileServer.Start` 读取 `s.baseURL` 数据竞态 | `.gitignore`、`docs/audit/open-xiaoai-protocol.md`、`internal/music/server.go` | `git check-ignore server-go/data/yinxiang.db` 命中；`internal/skill` `-race` 全绿 |

## 真机（LX06）手动验收步骤清单（方式 1，供明日实机核验）

宿主机二阶段联调（方式 2）覆盖协议运行时与状态机全链路；真机硬件音频（`arecord` 6 麦采集、`aplay` 播放、`ubus` 调 `mediaplayer`、灯环与原生小爱共存）按以下步骤验收：

1. **部署准备**：
   - 将交叉编译后的 `xiaoai-zig`（确认 `<= 500KB`）部署至 LX06 `/data/xiaoai-zig/`。
   - 在 `/data/xiaoai-zig/config.ini` 的 `[open_xiaoai]` 配置：
     - `servers = ws://<本机LAN_IP>:4399/?u=e2e&p=secret,ws://<本机LAN_IP>:4400/?u=e2e&p=secret`
     - `switch = on`
     - `switch_keywords = 小智模式,对话模式`
   - 保持 `[audio] alsa_device = noop`（共享 dsnoop，避免占锁 `hw:0,3`）。
2. **启动服务端监听（本机）**：
   - 运行 `cd server-go && go run ./tools/e2e -phase1=false -phase2 -no-zig-launch -listen-host 0.0.0.0 -advertise-host <本机LAN_IP>`，记下输出的 `serverA` / `serverB` 实际端口，并按实际端口更新真机 `config.ini` 后启动 `xiaoai-zig`（或先用 `server-go/cmd/server` 固定端口 4399/4400 配置 `llm.provider: "echo"`）。
3. **唤醒与建连**：
   - 对音箱说出唤醒词 A（小智/open-xiaoai 标签），观察串口/日志出现 `请求连接 open-xiaoai` 与 `101/Accept 校验通过`，且服务端 `/healthz` 显示 `connected: true`、音箱网页后台 `http://<音箱IP>:8080` 显示「已连接」。
4. **`instruction` 回环与 `echo` 流式 TTS**：
   - 对音箱说「请测试回声链路」，确认：
     - `/tmp/mico_aivs_lab/instruction.log` 写入 `is_final:true` 行后，服务端收到 `instruction` 事件。
     - 音箱真实通过 `/usr/sbin/tts_play.sh` 逐句播报「收到：请测试回声链路。」「这是回声模式的流式测试回复！」。
     - 服务端 `/admin/api/messages` 出现对应用户与助手消息（`provider: "echo"`）。
5. **`stop_tts` 打断**：
   - 在 TTS 播报期间向 `/tmp/open-xiaoai/kws.log` 追加 `<时间戳>@小爱同学`（或语音说「停止」/原生唤醒词），确认播报立即中断、`stop_tts` 返回 `code=0`，且无重复 `Response` 告警日志（`unmatched response dropped`）。
6. **`music` 本地播放（`player_play_url`）与暂停**：
   - 放置测试曲目（如 `晴天.wav`）到服务端 `music.dirs` 并确认 `/admin/api/music/status` 索引成功。
   - 对音箱说「播放晴天」，确认 `mediaplayer` 实际出声且音箱 HTTP 请求服务端 `/file/.../晴天.wav` 返回 200；再说「暂停」确认实际停播。
7. **TTS 下行 PCM `play` Stream 真播音**：
   - 通过带 `device.Session.StartPlay(24k)` → `SendPlayStream(pcm)` → `StopPlay()` 的测试触发，确认 `AplayPlayer` 真实发出 440Hz 提示音且 `/api/status` 中 `ox_play_frames` 递增；再触发 `stop_tts` / `stop_play` 确认立即停声无残留缓冲。
8. **`-switch` 多服务端语音切换**：
   - 对音箱说「帮我切换到小智模式」，确认 A 断开、B 连接且 A 数据库无该句记录；在 B 侧说「请第二台测试」听到回声回复；再说「进入对话模式」确认切回 A。
9. **原生小爱让位与退避重连**：
   - 唤起原生「小爱同学」，确认 `ox` 会话执行 `dispose`（断开且不再重连）；随后重新触发唤醒词 A 确认恢复连接。
   - 停止服务端进程，确认音箱按 `1s→2s→…→30s` 退避重试，重启服务端后自动恢复。

## 待办

1. 宿主机一阶段与二阶段真客户端联调已全部闭环（`P2-1`~`P2-4` `PASS=4 FAIL=0 PENDING=0`）。
2. 明日由用户按上方清单在 LX06 真机完成方式 1 硬件验收（`arecord`/`aplay`/`ubus`/灯环与原生小爱共存）。
