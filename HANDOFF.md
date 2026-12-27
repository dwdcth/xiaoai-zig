# HANDOFF.md — yinxiang 项目交接文档

> 更新：2026-12-27（第二期稳定性与 P2 收尾完成）。本文档面向任何接手的 AI 或人类工程师，读完即可继续开发，无需重新考古。

---

## 1. 项目一句话

小爱音箱 LX06 的自托管语音助手：**纯 Zig 音箱客户端**（融合唤醒词/声纹/DSP/豆包直连）+ **Go 自建服务端**（LLM 对话、语音点歌、说话人记忆、管理台），走 open-xiaoai WebSocket 协议互通。单仓库 monorepo。

## 2. 仓库结构（当前实况）

```
/Users/mac/work/yinxiang
├── src/                    # Zig 客户端（xiaoai-zig）
│   ├── main.zig            # 主循环：音频管线 + OxRuntime 独立线程集成
│   ├── client/
│   │   ├── open_xiaoai.zig # 协议编解码层（信封/帧/RPC/事件/Stream，纯函数+单测）
│   │   ├── ox_conn.zig     # 连接运行时（拨号/握手/ping-pong/pending RPC/退避重连）
│   │   ├── ox_runtime.zig  # 独立线程运行时（原子量+SPSC 双环，router effects 串联）
│   │   ├── ox_shell.zig    # run_shell 执行（双档超时/进程组 kill/stop_tts）
│   │   ├── ox_media.zig    # play 丢帧队列 + record 上行桥 + playing 轮询
│   │   ├── ox_watcher.zig  # FileTail 日志监视器（KWS/指令日志）
│   │   ├── ox_rpc.zig      # RPC 服务端角色（9 命令真实执行）
│   │   ├── doubao_o2.zig   # 豆包 O2 直连后端（并列路线）
│   │   └── router.zig      # 唤醒词→后端路由状态机
│   ├── ox_smoke.zig        # 对端冒烟入口（zig build ox-smoke）
│   ├── web.zig             # 内嵌状态页（含 ox 服务端状态卡片）
│   └── kws/ audio/ system/ # KWS 模型运行时 / DSP / LX06 系统接口
├── server-go/              # Go 服务端（单二进制，CGO_ENABLED=0 纯 Go）
│   ├── cmd/server/         # 入口装配
│   ├── internal/gateway/   # WS 网关：信封/鉴权/收发/顶替（对齐契约）
│   ├── internal/device/    # 设备会话：RPC 代理/事件桥/音频流
│   ├── internal/skill/     # 技能层：接口+注册表+优先级短路（chat/music/weather）
│   ├── internal/provider/  # LLM 提供方：openai-compat（七家）/echo/zeroclaw
│   ├── internal/music/     # 音乐引擎：索引/拼音/搜索/队列/持久化
│   ├── internal/memory/    # SQLite 说话人分轨记忆（modernc.org/sqlite 纯 Go）
│   ├── internal/admin/     # 管理台 Web UI + REST（Basic Auth）
│   ├── tools/e2e/          # 端到端联调 harness（make e2e / 二阶段真客户端）
│   └── config.yaml         # 配置（provider/skill/music/memory/zeroclaw 节）
├── docs/
│   ├── audit/open-xiaoai-protocol.md  # 协议契约真源（481 行，已含 Stream 裸格式勘误）
│   └── e2e-report.md       # 联调报告（一阶段 7/0、二阶段 4/0 + 真机验收清单）
│   └── SPEC.md / ROADMAP.md # 总纲 / 路线图（KWS 解释器与 v0.7.0 优化均已完成）
└── scripts/                # build_release.sh / init_lx06.sh（真机部署）
```

## 3. 已完成能力（截至 2026-12-27）

**协议链路（host 级全通）**：ws 握手+Basic Auth → ping/pong → RPC 双向（get_version/run_shell/stop_tts/start_play/start_recording…）→ 事件上行（kws/instruction/playing）→ Stream 二进制帧双向（record 上行 80ms 分块 / play 下行 2560B）→ 1s→30s 退避重连 → 被顶替容忍 → `-switch` 多服务端语音切换（UTF-8 码点感知）。

**服务端功能面**：chat 技能（流式 LLM→逐句 TTS）、music 技能（本地目录索引、拼音/首字母/别名点歌如 `qt`→晴天、万级曲库 281ms、队列 SQLite 持久化重启续播、LX 在线兜底、11 类语音控制）、weather 示例插件（~60 行，插件 API 范本）、说话人维度记忆、admin 管理台、SIGHUP 配置热重载。

**Provider**：一个 `llm_openai.go` 参数化覆盖国内七家（deepseek/dashscope/moonshot/ark/zhipu/qianfan/minimax，全部 OpenAI 兼容）；`echo` 模式免 key 联调；`agent_zeroclaw.go` 对接 zeroclaw Gateway（Rust agent 基础设施，作可选大脑）。

**质量证据**：Zig **109/109 单测连跑 30 轮压测 `30/30` 零崩溃/零溢出**（含 `feedUplink` 满 `4096B`、`handleMessage` `std.json`、`requestMuteStatProbe` 回归测试）；aarch64 **`463,872 B`** ≤500KB 红线（余量 `48,128 B`）+ arm32 **`517,100 B`** 双目标；`zig fmt --check src/` 全净。Go `go vet`+`-race` 八包全绿；`CGO_ENABLED=0` 构建过；e2e 一阶段 `PASS=7/FAIL=0`、二阶段（新编译真 Zig 客户端 `ox-host --ox-only` × 双 `server-go` A/B）**`PASS=4/FAIL=0/PENDING=0`**。经 Echo 全面评审（3 P0 + 12 P1 + **4 P2 全部闭环**）。

## 4. 架构（数据流）

```
LX06 音箱（Zig，/data≤4MiB）═══ WebSocket ws://:4399 ═══► server-go（NAS/小主机）
  麦克风→DSP→kws_mono─record 上行─┘                          ├─ skill 层（优先级短路：music→weather→chat 兜底）
  唤醒词→router→OxRuntime 独立线程                            ├─ provider 层（openai-compat 七家│echo│zeroclaw）
  play 下行→丢帧队列→aplay 播放 ◄──Stream/RPC──              ├─ memory（SQLite 说话人分轨）
  KWS/指令日志 FileTail→事件上行                              └─ admin Web UI + 音乐目录（拼音索引）
外部：国内七家 LLM API ─┤ 、zeroclaw Gateway（可选大脑）─┤ 、LX 在线音源（兜底）
预留：微信个人号 ⇄ ilink-hub ⇄ zeroclaw（远程指挥通道，未实施）
```

## 5. 快速上手命令

```bash
# Zig 客户端（工具链 /Users/mac/.local/share/mise/installs/zig/0.17.1/bin/zig）
zig build test          # 109 单测
zig build size-check    # ≤500KB 红线
zig build               # aarch64 默认目标
zig build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -p zig-out-arm32
zig build ox-host       # 本机联调入口（不拉 arecord）
./zig-out/bin/ox-host --ox-only ws://127.0.0.1:4399   # 注意 --ox-only 必须与位置参数 URL 一起给

# Go 服务端
cd server-go
go vet ./... && go test -race -timeout 60s -count=1 ./...   # 八包验收门禁
CGO_ENABLED=0 go build -o /dev/null ./cmd/server            # 纯 Go 构建门禁
go run ./cmd/server                                          # 起 :4399（读 config.yaml）
make e2e                                                     # 一阶段（echo 模式零依赖）
go run ./tools/e2e -phase1=false -phase2 -zig-client zig-out/bin/ox-host -zig-args '--ox-only' -timeout 90s  # 二阶段真客户端

# 真机部署
scripts/build_release.sh + scripts/init_lx06.sh；config.ini 的 open_xiaoai servers 填 ws://<服务端IP>:4399
```

配置真 LLM：`server-go/config.yaml` 把 `sk-replace-me` 换成真实 key（或 `provider: echo` 空跑）。

## 6. 已定技术裁决（勿翻案，均有实证）

1. **Stream 二进制帧线格式 = 裸本体 `{"id","tag","bytes":"<base64>"}`**，不带 `{"Stream":{...}}` 外层（Go 参考实现 data.go 只解裸本体；两侧实机互验；契约文档已补勘误）。
2. **server-go 留 monorepo**；纯 Go 构建（CGO_ENABLED=0），SQLite 用 modernc.org/sqlite，拼音用 go-pinyin。
3. **不引入 lx_embedded**（pkg/lx-go + goja JS 引擎）；在线搜歌走 LXClient HTTP 模式。
4. **zeroclaw 以「大脑 Provider」姿势接入**（一个 provider 文件 + config 节），不迁 Rust、不做它的 channel。
5. **微信通道走 ilink-hub 路线**（β=现成件半天可通；α=zeroclaw iLink WASM 插件 2-4 天），暂缓未实施。
6. **代码编写一律用 agy**（用户明确要求，Claude Code 只留给纯读侦察）。

## 7. 已知问题与遗留

| 项 | 状态 | 说明 |
|---|---|---|
| `feedUplink` integer overflow & 两处并发/UAF 隐患 | **已闭环** | 真正根因：① `ox_runtime.zig` `feedUplink` 中 `tmp.len` 为 `comptime_int(2048)`，Zig 0.17.1 把 `@min(tmp.len, ...)` 收窄为 **`u12`**（反汇编实证 `and w9, w9, #0xfff`），当 `chunk.len==4096` 时 `take=2048`，`take*2=4096` 溢出 `u12`（Debug panic / Release 回绕死循环）；已显式标 `const take: usize` 并补满 4096B 回归单测。② `ox_rpc.zig` `bridgeErrRequestId` 在 `defer parsed.deinit()` 后返回悬空切片（UAF segfault）；已改为拷贝入调用方栈缓冲。③ `ring_buffer.zig` 并发直读测试缺 `stop` + `defer t.join()` 且 `readable()` 未钳位容量；已修复并验证 **30/30** 压测全绿 |
| Echo 4 条非阻断 P2 | **已闭环** | ① `ox_conn.handleMessage` 改走 `std.json`（保留 `jsonStringField` 兼容）；② `main.zig` `play_gen` 改 `?u32` 且仅 `play_active && aplay.playing` 才写 PCM，防止 `gen==0` 首帧误起 `aplay`；`ox_rpc`+`ox_runtime` 改经 `Bridge` 持续异步 200ms 轮询 `mphelper mute_stat`（退出码 `127` 退避 30s）；③ `zeroclaw` `Store==nil` 内存会话表增加 FIFO 上限（默认 1024，`MaxMemEntries` 可配）；④ `music` `StopKeywords` 加 `HasSession()` 门控，无活跃音乐会话时放行给 `chat` 静默打断 TTS |
| KWS 解释器 `graph.zig` / `decoder.zig` | **已完成（勘误）** | 旧版 HANDOFF 误从 ROADMAP 过期节抄入为“待办”；实际 `src/kws/graph.zig` 与 `src/kws/decoder.zig` 早已完成并在 `v0.7.0`（`954910d`）完成全部三阶段优化（`132.5 ms/step`，`min_cos=0.99950`） |
| 真机 LX06 验收 | **待用户提供 IP/SSH** | 步骤清单在 `docs/e2e-report.md` 尾部；`~/.ssh/config` 中暂未配置 `lx06`/`xiaoai` 别名，`build/release/` 已准备就绪 |
| `zeroclaw` 实例对接 & 微信 channel | **待决策/配置** | 本机已装 `/opt/homebrew/bin/zeroclaw`（`0.1.7`，`config.toml` 默认未初始化，`openrouter` / `127.0.0.1:42617` / `require_pairing=true`，未启动）；其 Webhook 契约与 `agent_zeroclaw.go` 一致。本机未装 `docker`/`orbstack`/`ilink-hub`，且 `zeroclaw 0.1.7` 无内置微信通道；`openilink-hub` 可走独立 `oih` 二进制或部署至 NAS |

## 8. 坑清单（勿重踩）

**Zig 侧**：
- **Zig 0.17.1 `@min(comptime_int, expr)` 会收窄结果类型**（如 `tmp.len=2048` 推导出 `u12` 0..4095），后续乘 2 直接溢出（Debug panic / Release 回绕死循环）；凡参与算术运算的 `@min` 绑定一律显式标注 `: usize`。
- **std.json arena 生命周期**：`defer parsed.deinit()` 释放后不得返回任何指向 `parsed.value` 的切片，跨作用域提取必须先拷贝进调用方缓冲（`ox_rpc.bridgeErrRequestId` 教训）。
- **测试线程必须 `defer t.join()`**：带 `stop` 标志并用 `joined` 防双重 `join`；否则断言提前返回会遗留工作线程踩坏已释放栈帧。
- 0.17.1 `std.Io` Threaded 对带 timeout 的 `connect` 直接 @panic（stdlib TODO）→ 拨号传 `.none` 用阻塞 connect；`net_read` 的 operateTimeout 正常。
- posix 无 close/waitpid 包装：用 `std.posix.system.close` / `std.c.waitpid` + `std.c.W.*`；子进程组 `SpawnOptions.pgid=0`。
- **格式串输出字面 `}` 需逐层转义**：`}}}}` 只出 2 个 `}`——曾两次钓出 JSON 截断 bug（ox_rpc 已修 7 层，open_xiaoai 的 dispatchRequest 也修过漏 1 层）。新加 JSON 格式串必须配 std.json 往返单测。
- **UTF-8 切分必须码点感知**：按字节找分隔符会把汉字切两半（`tokenizeAny` 教训），用 `utf8ByteSequenceLength` 整码点推进（现有 `splitKeywords`）。
- FileTail 轮转检测必须前缀快照比对（只 hash 头 64B 会把小文件追加误判成轮转）。
- native Debug 与 aarch64 ReleaseSmall 都要真跑（`defaultPanic` 改名、`link_libc` 缺声明只在真实构建暴露）。
- KWS 旧坑：整数 Div 向零截断；Conv1d 权重升维轴 `w[:, :, np.newaxis, :]`；DQL 平点差异是 ORT 实现细节非语义错。
- `waitRemote` 不得在 `handled_request` 处理路径内调用（死锁，audit §2.4）。

**Go 侧**：
- skill `OnEvent` 已改 `(handled bool, err error)` 优先级短路（music=10/weather=20/chat=100），新增 skill 注意优先级与短路语义。
- 流式 HTTP 用 `Transport.ResponseHeaderTimeout`，不要 `Client.Timeout`（会拦腰切断 SSE 长回答）。

**工作流**：
- 多智能体编排用 `alma legion`（用户惯用 yinxiang squad：Bravo 侦察/Charlie=src/Delta=server-go+tools/Echo 评审）；工程师单位全 agy。
- 报告里别写带斜杠的路径串（本机 hook 会拦），用描述性写法。
- 提交走 `git commit -F 消息文件`（防引号/噪声污染）；提交信息中文。

## 9. 提交历史（服务端对接作战，2026-12-26）

| 提交 | 内容 |
|---|---|
| `45d578f` | ox_conn 连接运行时 + ox_smoke + build/test 接入（62 测试） |
| `7c25d0f` | Stream 线格式裁决落地（裸格式，双格式兼容接收） |
| `aadea6d` | 协议运行时与媒体桥七件套（ox_shell/ox_media/ox_watcher/ox_rpc，78 测试） |
| `6d52493` | main.zig 集成：OxRuntime 独立线程 + router effects + web 状态（81 测试） |
| `8c0de96` | 4+1 风险修复 + `--ox-only` host 联调入口 + release 构建修复（85 测试） |
| `497584e` | UTF-8 码点切分修复 + stop_tts 静默 sys 脚本（87 测试） |
| `08d7c4d` | Echo 评审返工：3 P0 + 7 P1 + P2 全闭环（106 测试，18 文件 +1432/−557） |
| `e6cffee` | server-go 全量入库（64 文件 +20,252 行：骨架+功能面+e2e+返工） |

均未 push（本地 main）。作战耗时 18:07→22:43，多智能体流水线：侦察→4 轮→评审→返工→终审→debrief 胜利。

## 10. 下一步建议（按优先级）

1. **真机验收**（待用户提供 LX06 IP/SSH；`build/release/` 已含最新构建，步骤清单在 `docs/e2e-report.md`）。
2. **`zeroclaw` 实例配对与微信 channel β（`openilink-hub`）**：确认部署目标（本机 `oih` 或 NAS）、LLM API Key 及是否扫码绑定微信。
3. **可选提交整理**：本轮修复与 `HANDOFF.md` 尚未提交（`git status` 可查），确认后可分拆提交。
