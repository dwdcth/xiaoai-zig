# xiaoai-zig 模块路线图

LX06 音箱纯 Zig 融合客户端。SPEC 总纲见 `SPEC.md`；两份精确契约审计见
`docs/audit/open-xiaoai-protocol.md` 与 `docs/audit/lx06-dsp-protocol.md`。

## 现状（Phase 1 ~ Phase 5 全部完成）

- [x] `.gitignore`（`.refs/`、权重、构建产物全部隔离）
- [x] 参考仓库克隆至 `.refs/`（open-xiaoai、lx06-xiaomi-doubao、sherpa-onnx v1.12.25、
      kaldi-native-fbank v1.24.0、模型包）
- [x] 双协议/DSP 审计文档（含 7 处「任务描述 vs 代码实际」勘误，全部以实码为准回填骨架）
- [x] Zig 0.17.1 工程骨架 + 双 target 构建 + 37 项 host 单测全绿
- [x] `RingBuffer`（SPSC 无锁，SPSC 多线程 1MiB 回绕锤击测试）
- [x] `simd_kernels.dotI8`（int8 点积：i8→i16 加宽乘 → i32 归约，防窄域回绕）
- [x] ONNX 图审计 `docs/audit/zipformer-onnx-graph.md`：encoder 4388 节点
      （110 MatMulInteger + 104 DynamicQuantizeLinear 动态量化，per-tensor scale/zp，
      91% int8）、decoder fp32 17 节点、joiner int8 8 节点；量化权重经图拓扑
      （MatMulInteger→Cast→Mul→Add(bias) 链）恢复模块归属
- [x] `tools/export_kws_weights.py`：XZW1 平铺打包 563 张量 → 4.46MB 原始 /
      **3.42MB xz**（/data 总预算 4MB 内）+ `src/kws/model_meta.zig` comptime 清单
- [x] 黄金向量链路：knf fbank → ORT encoder（45 帧/步，状态滚动，出 8 帧×320 维）
      → decoder（上下文 [−1,0]）→ joiner（词表 263）
- [x] `fft.zig`：512 点迭代 radix-2，朴素 DFT 对照
- [x] `fbank.zig`：**与 knf 黄金全对齐**（2335 帧 < 5e-4，max 4.03e-4）
- [x] `weights.zig`：XZW1 零拷贝加载器，与 comptime 清单 563 张量逐项互验
- [x] `tensor_ops.zig` + `graph.zig`：XGF1 定长二进制平坦图解释器（45 操作码），
      12 滚动步黄金验证通过（`min_cos = 0.99901`，`decoder fp16 drift = 8.9e-4`，
      `joiner argmax` 全一致）；`kws_graph.flat.bin.xz` = **169 KB**
- [x] `zipformer.zig` + `decoder.zig`：零堆分配三图流式门面 + 紧凑 8 路 RNN-T Beam +
      Aho-Corasick 音素前缀树（内嵌 263 音素表与 LX06 14 行多变体词表）；
      `test_wavs` 端到端唤醒命中：`en_0.wav -> @LIGHT_UP (0.861)`、
      `zh_6.wav -> @朱丽楠 (0.740)`、`zh_0.wav` 零误唤醒 ✓
- [x] Phase 3 六麦 DSP 流水线（`src/audio/`）：`capture.zig`（arecord 48k/8ch/S32 + F_SETPIPE_SZ 1MB + ch7 >>16）、
      `resample.zig`（31-tap Kaiser FIR 3:1 + 51Hz HPF，12kHz 阻带 >70dB）、
      `beamformer.zig`（6 麦 +150..-150° 12 向 DSB 消 3.5kHz 零点 + 250 帧漏桶抗电视心形零点 >8dB + 10ms crossfade）、
      `aec_agc.zig`（1024 点每 4 帧高斯消元 SubbandAec >15dB + 帧内因果 KwsAgc 首字零削波 + 2.60/0.80 膝 tanh 软限幅）✓
- [x] Phase 4 系统协同与双协议客户端：`config.zig`（完整 INI 解析与边界校验）、
      `system/lx06.zig`（aplay 512 块播放队列/代际停播、ubus 三态 LED 及 L2/L3 原生让位保护、
      `/tmp/log/messages` 30ms 轮询含 3s 去重/2s 重武装及 1.94.41 SpeakStream 免疫、`runShell`）、
      `client/open_xiaoai.zig`（RFC6455 WS + Basic Auth + Binary JSON/base64 Stream + 9 RPC + `-switch`）、
      `client/doubao_o2.zig`（`std.crypto.tls.Client` 零 OpenSSL + O2 二进制帧 + 640B/20ms S16 上行 + 24kHz 352 下行 + websearch + 取消围栏）、
      `client/router.zig` + `main.zig` 全链路串联 ✓
- [x] Phase 5 发布构建、LX06 看护、实机性能优化与双体积门禁：
      - 内置 `--unxz`（纯 Zig `std.compress.xz`，2s 完成 LX06 1.94.41 实机解压，比特级 SHA-256 一致，解决固件缺 `unxz` 问题）
      - Linux 4.9 内核兼容修复（`fileSizeCompat` 用 `lseek`/`llseek` + 首 64B 指纹轮转，绕过 Zig 0.17 `statx` ENOSYS）
      - LX06 实机性能调优：`graph.zig` 零拷贝只读 mmap 权重 + 生命周期缓冲复用池 + 4×16 无分支 NEON `MatMulInteger` + 4×8 分块 `matmul2` + 1×1 Conv→GEMM + `fastExp4`/`fastLog4`（Cody-Waite）+ 8 槽 `runDecoder` 缓存
      - 实机 12s 持续采集烟测（LX06 `1.94.41`, Amlogic A113X 4×Cortex-A53）：`VmRSS = 14.45 MiB`（从 33.5 MiB 降 57%），`DSP = 2.9 ms/90ms`，`Encoder = 287 ms/320ms`，`Decoder = 10.9 ms/step`，连续 110 块 **`overruns = 0`** ✓
      - `config.ini.example`、`scripts/build_release.sh`、`scripts/init_lx06.sh`（BusyBox `ash` 三级探测 + `nice -n -10` + 熔断退避 + 一键 `restore`）
      - 最终双红线终审：aarch64 strip **`459,456 B`**（448.7 KiB ≤ 500 KiB，余量 52.5 KB），arm32 回退 **`462,688 B`**，`/data` 总部署体积 **`4,058,600 B`（3.87 MiB ≤ 4.00 MiB）**，59/59 单测全绿 ✓
- [x] v0.6.0 局域网网页配置后台与家庭声纹/老人小孩识别：`src/kws/voiceprint.zig`（96 维声学+Zipformer 双分支声纹、YIN 基频/Jitter/HNR/频谱倾斜/音节调制率零样本区分小孩/老人/成年男女、最多 16 人 `XVP1` 持久化与豆包 O2 `system_role` 自动人设注入）+ `src/web.zig`（内置 `:8080` 响应式中文控制台，支持 6 麦声纹 3 秒一键录制/2 秒测试、可视化配置热重载、实时声源监控与可选口令保护），LX06 实机 `curl` 与 `overruns=0`、`VmRSS=14.8 MiB` 联调通过 ✓

### Phase 2 剩余（下一步，施工图已齐）

**已锁定的架构事实**（全部来自 ONNX 元数据 + 图审计，勿再重新推导）：
- 6 栈全 encoder_dim=128，每栈 1 层；num_heads=4,4,4,8,4,4（query_head 32，
  value_head 12 → key_dim 128/128/128/256/128/128，value_dim 48/…/96/…/48）；
  cnn kernel=15（cache 7）；left_context 64,32,16,8,16,32；U 型采样率
  1,2,4,8,4,2（栈 4/5 上采样 + out_combiner 回全速率）。
- 每层模块：norm(BiasNorm) → bypass → attention(self_attn_weights 272/544 +
  self_attn1/2 48/96 + nonlin_attention 288) → bypass_mid → feed_forward1(144)
  → conv_module1 → feed_forward2(192) → conv_module2 → feed_forward3(240)
  → 残差缩放(bypass_scale[128])。
- embed：conv.0[8,1,3,3]→conv.4[32,8,3,3]→conv.7[128,32,3,3]→out_norm→
  convnext(dw7x7+pw384)→out 线性；encoder_proj 128→320（末尾）。
- pe 表 = enc.CONST.Slice_565 [1999,48]（已打包；非对称半表，勿用奇偶简化）。
- 黄金：build/packed/golden/（每步 32 帧滑窗 × 窗 45、逐模块中间激活
  x@* 系列 + extra_outputs.json 生产节点索引）；算子级 ops.bin/ops.json。
- 算子层（simd_kernels.zig）全部 ORT 真值对齐完毕：DQL/MMI/quantLinear/
  linearF32/biasNorm/softmax/swoosh/depthwiseCausal/conv2d。
- 体积：kws_weights.bin.xz = 3,415,424B；/data 总 3,562,720B ≤ 4MiB ✓。
  encoder 任何 fp32→fp16 都被实测否决（3σ 漂移），fp16 仅 decoder 三件套。

**剩余工作（路线 A 已推进至「平坦图就绪」，下一步 = Zig 解释器）**：

✅ 已完成（提交序列 9a207c6 起）：flatten_onnx.py 执行器全链路打通——
encoder/decoder/joiner 对 ORT 验证（decoder 2.4e-7、joiner 0、encoder
有界包络 ~0.06 = std 的 4%，根因是 ORT ARM 用 NEON 近似倒数实现 DQL，
平点 ±1 LSB，规范精确实现无法也无需比特复刻，门禁已按相对界收敛）；
processed_lens=0/32/64/96 四滚动步验证通过；XGF1 定长二进制发射完成
（816KB，内联常量 395KB，格式/操作码表/属性编码全在 tools/flatten_onnx.py
的 emit_binary/encode_attr 内自文档化；运行时文件 = kws_graph.flat.bin，
JSON 仅宿主机中间产物）。

▶ 下一步（新会话直接开工，无需探索）：
1. `src/kws/graph.zig`：XGF1 解析器 + 40 算子解释器。两遍解析（先定位
   strings/payload，再绑名字与缓冲）；.xz 权重按名 find 绑定、内联常量
   拷入 arena、输入/中间缓冲预分配。40 算子清单见平坦图统计（Mul/Unsqueeze/
   Add/Shape/Gather/Cast/Slice/Sub/Concat/MMI/DQL/Reshape/Transpose/Where/
   Equal/Exp/Log/Conv/MatMul/Expand/Div/ConstantOfShape/Neg/Pow/Range/
   Sigmoid/ReduceMean/Tile/GatherElements/Softmax/Tanh/ReduceSum/Max/Abs/
   LessOrEqual + decoder 的 Gemm/Clip/Gather/GreaterOrEqual/Relu/Squeeze）。
   关键坑：Shape/Range/ConstantOfShape 虽是"运行时"节点但形状固定可每步
   重算（简单）；Conv 需 group（depthwise）+ Conv1d 分支；DQL 已有 kernel。
2. 测试：golden.bin 的 fbank[0:45] → encoder 步 0，enc_out 对照 bound 0.1；
   逐步滚动 6 步；decoder_out、logits 对照。
3. `decoder.zig`：RNN-T 紧凑 beam（max_active_paths=8）+ Aho-Corasick
   trie（score 2.6/threshold 0.10）+ test_wavs 端到端命中。
4. 体积核算：graph.flat.bin 约 xz 后 ~250KB 计入 /data（3.42MB 权重 +
   0.25MB 图 + 二进制 + 配置 ≈ 3.85MB ≤ 4MiB）。

## 构建命令（Zig 0.17.1：`/Users/mac/.local/share/mise/installs/zig/0.17.1/bin/zig`）

```bash
zig build test                        # host 单测（native，永远可跑）
zig build                             # 主力：aarch64-linux-musl + cortex_a53，ReleaseSmall，strip
zig build size-check                  # 500KB 预算审计（当前 390,992B / 512,000B）
zig build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -p zig-out-arm32   # 32 位回退
zig build -Doptimize=Debug            # 本地调试构建
```

0.17.1 API 要点（已踩坑验证）：`addExecutable(.{ .name, .root_module })`；
`Target.Query.cpu_model = .{ .explicit = &std.Target.aarch64.cpu.cortex_a53 }`；
`std.Io` 新接口体系（`std.Io.File.stdout().writer(io, buf)` 需 Io 实例，骨架暂用
`std.debug.print`）；`preferred_optimize_mode` 语义是 `-Drelease` 才生效，故改用
手动 `-Doptimize` 选项实现「裸 build 默认 ReleaseSmall」。

## 审计勘误要点（实现时一律以此为准，勿信 SPEC 原文）

| # | SPEC 原文 | 实码（审计文档） |
|---|-----------|------------------|
| 1 | ch7 回采取低 16 位/简单移位 | ch7 取**高 16 位（>>16）**；ch3 bug 根因是 OH2P 把 4 号麦当回采 |
| 2 | SubbandAec 是 NLMS 类 | n_fft=1024/hop=256/taps=8/τ=3s，**每 4 帧高斯消元**求解 |
| 3 | KwsAgc 有 10ms lookahead | **帧内因果无 lookahead**，attack α=0.50，目标 -22.5dBFS |
| 4 | 抗电视心形零点「噪声持续>=2.5s」 | 漏桶 250 帧(2.5s) + 三段 ratio 门限(4.0e-5/2.2/1.5e-5/1.8) |
| 5 | 波束延迟表从 0° 均分计算 | 六麦角度 +150/+90/+30/-30/-90/-150°，`d=2.0+proj·(16000/343)` |
| 6 | 豆包 O2 上行 opus | **640B/20ms S16 PCM**（16k 单声道）；TTS 下行 24kHz S16 PCM（352 事件） |
| 7 | open-xiaoai Stream 是二进制音频帧 | Binary 帧但**内容仍是 JSON，音频 base64 在 `bytes` 字段** |

## Phase 2：离线权重打包 + 纯 Zig Zipformer KWS（当前阶段）

1. 下载 `sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20.tar.bz2`（chunk-16 left-64 int8；
   URL 见审计文档 F 节），ONNX 图逐算子审计 → `docs/audit/zipformer-onnx-graph.md`
   （算子/张量形状/量化方案/流式缓存状态）。
2. `tools/export_kws_weights.py`：剥 ONNX 元数据 → 64B 对齐平铺二进制 +
   `.zst` 压缩 + 生成 `src/kws/model_meta.zig` + 逐层黄金测试向量（PCM→Fbank→
   Encoder 状态→Decoder→Joiner logits，Python onnxruntime 导出）。
3. `src/kws/fbank.zig`：25ms/10ms Povey 窗、预加重 0.97、512 点实 FFT、80 维 Kaldi mel。
4. `src/kws/simd_kernels.zig`：tiled int8 GEMM、DepthwiseConv1d、BiasNorm、
   SwooshL/R、Softmax、多尺度 down/upsample（`@Vector` 泛型，aarch64 NEON /
   armv7 NEON 后端由编译器选）。
5. `src/kws/zipformer.zig`：`StreamingState` 显式持有 chunk-16/left-64 全部
   KV 与卷积缓存，推理路径零分配。
6. `src/kws/decoder.zig`：流式 RNN-T greedy/紧凑 beam + Aho-Corasick 音素
   前缀 trie（keywords.txt 多变体：标准/儿童软轻声/老人慢速方音/退出短语，
   score 2.6 / threshold 0.10 / max_active_paths 8）。
7. `zig build test` 对照黄金向量：数值漂移有界 + 唤醒打分平价。

## Phase 3：六麦 DSP 流水线 `src/audio/`

- `capture.zig`：arecord 子进程（`-D noop -f S32_LE -r 48000 -c 8
  --buffer-size 6144 --period-size 768`，F_SETPIPE_SZ 1MB）→ RingBuffer。
- `resample.zig`：31-tap Kaiser FIR（beta=6.0, fc=7kHz，半表系数抄审计 B.1）+
  3:1 抽取 + 51Hz HPF；`s32_shift` 8..16 档。
- `beamformer.zig`：12 方向分数延迟 DSB + TV 漏桶判定 + 心形零点 + 10ms crossfade。
- `aec_agc.zig`：SubbandAec（高斯消元版）+ KwsAgc + 播放 tanh 限幅（2.60/0.80 膝）。
- 合成多通道信号单测：DOA 指向增益、TV 角度零点深度、AEC 对消 dB、首字零削波。

## Phase 4：统一客户端 + LX06 系统集成

- `system/lx06.zig`：aplay 流式队列、`ubus call led show/shut {"L":1..3}`、
  `/tmp/log/messages` 30ms 轮询（`mipns-xiaomi[`+`real wakeup--`、
  `mico_aivs_lab[`+`WAKEUP_REAL:`，3s 去重 / 2s hold 重武装）。
- `client/open_xiaoai.zig`：WS 根路径:4399 + HTTP Basic（URL query 取凭据）、
  单键信封 `{Request|Response|Event|Stream}`、Stream=Binary帧+JSON+base64 音频、
  9 个 command 全集、playing 事件、-switch 切换词「小智模式，对话模式」。
- `client/doubao_o2.zig`：`wss://openspeech.bytedance.com/api/v3/realtime/dialogue`、
  X-Api-Key 头组、640B/20ms S16 上行、事件表全量映射、websearch、双模式唤醒。
- `client/router.zig`：唤醒词 A/B → open-xiaoai / 豆包；原生「小爱同学」→ 让位态。

## Phase 5：打包与部署

- `scripts/build_release.sh`（双 target + size-check + zst 权重打包）
- `scripts/init_lx06.sh`（/data 安装、开机解压权重到 /tmp、mmap、guardian 看护）
- 预算门禁：二进制 <=500KB，/data 总量 <=4MB。

## 风险与待决

- **Zipformer ONNX 算子覆盖面**：zh-en-3M 是否含 SimplifiedLinear/RelPositionShareWeight
  等非平凡算子，Phase 2 图审计后才能锁死工作量；若存在 zig 难以等价实现的量化算子，
  备选：Python 侧做算子等价改写后再导出权重（仍是纯 Zig 推理）。
- **TLS**：豆包 wss 用 std.crypto.Tls —— 0.17.1 的 TLS 客户端对非标证书链的兼容性
  需真机验证；失败则退回 nginx 本地反代 http。
- **32 位回退目标**仅保构建绿灯；真机验证以 aarch64 为主力。
