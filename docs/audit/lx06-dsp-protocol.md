# LX06 音箱端 DSP + 唤醒 + 豆包 O2 实时语音：精确实现契约审计

> 目的：为「纯 Zig 重写 LX06 音箱端 DSP + 唤醒 + 豆包 O2 实时语音客户端」提供自包含的精确实现契约。
> 代码基线：`/Users/mac/work/yinxiang/.refs/lx06-xiaomi-doubao`（下文 file:line 均相对该仓库根，行号为当前工作树实测）。
> 目标硬件：小米小爱音箱 Pro LX06（固件 1.94.13，6 麦环形阵列，Amlogic 64-bit 内核 + ARMv7 hf 用户态）。
> 上游谱系：rolazd/xiaoai-doubao（直接基座，MIT）← kslr/xiaoai-plus；SubbandAec 移植自 OwnDing/open-xiaoai `aec.py`；KWS 用 k2-fsa/sherpa-onnx v1.12.25（README.md:17-38）。

---

## 0. 端到端数据流（重写时的模块对照）

```
arecord -D noop -f S32_LE -r 48000 -c 8 (pipe 1MB, nice -10)
  └─ ReadLoop 按 4320 帧(90ms) 切 chunk → dispatch 队列(≤16)
      └─ App::OnInputAudio (src/app/app.cpp:1295)
          ├─ Lx06Decimator48To16: 48k/8ch/S32 → 16k/8ch/S16
          │    (31-tap Kaiser FIR + 3:1 抽取 + 51Hz HPF)
          ├─ ExtractChannel ch7 → reverse_ref_buf_（回采参考）
          ├─ ref_playing 判定 |ref|>4
          ├─ Lx06SpatialBeamformer: ch0..5 → 单声道 kws_mono_buf_
          │    (安静=12 向分数延迟 DSB；TV≥2.5s=抗电视心形零点)
          ├─ [播放中] SubbandAec(lag0 6麦均值, ch7) 消回声 → 覆写 kws_mono_buf_
          ├─ capture_mono_buf_ = 波束输出（AGC 之前，供云端）
          ├─ KwsAgc (仅 KWS 通路) → sherpa-onnx KeywordSpotter
          ├─ [非半双工] AecWebrtc(APM).ProcessCaptureStream(capture_mono)
          └─ client_->EnqueueAudio(640B/20ms) → wss O2 binary 帧
TTS 下行: O2 event 352 (24kHz S16LE PCM) → playback_gain×tanh 软限幅 → aplay 24k mono
```

---

## A. 采集（arecord / 管道 / 阵列几何 / ch7 回采）

### A.1 ALSA 采集参数
- 设备：`noop`（DSnoop 别名，底层 `hw:0,3`）；格式 `S32_LE`；`48000 Hz`；`8 ch`。LX06 原生硬件参数（`/etc/asound.conf`，period 384 / buffer 6144）：docs/LX06_AUDIO_ANALYSIS.md:13-16。
- app.cpp:323-336 硬编码覆盖配置：`input_device="noop"`，capture `sample_rate=48000, channels=8, bits=32, buffer_size=4320`（90 ms @48k → 降采样后 1440 帧 = 90 ms @16k），`period_size=768`（16 ms，= 2× LX06 dsnoop period 384）。
- arecord 命令行（recorder_arecord.cpp:130-133）：
  ```
  arecord --quiet -t raw -D noop -f S32_LE -r 48000 -c 8 \
          --buffer-size 6144 --period-size 768
  ```
  注意 recorder_arecord.cpp:79-80：采样率 ≥48000 时 `--buffer-size` 强制 `max(cfg.buffer_size, 6144)=6144`（帧），而**应用层 chunk 目标仍为 4320 帧**（recorder_arecord.cpp:85,237-238）。
- 原始码率 1.536 MB/s（48k×8ch×4B，LX06_AUDIO_ANALYSIS.md:55）。

### A.2 管道与缓冲
- arecord stdout 接匿名管道，`F_SETPIPE_SZ` 先试 1 MB、失败回退 512 KB（recorder_arecord.cpp:97-100）。
- 读线程每次 `read(period*bytes_per_frame)`=768×32=24576 B，累积到 `4320×32=138240 B`（90 ms）切一个 chunk（recorder_arecord.cpp:234-296）。
- chunk 进入 dispatch 线程队列，上限 `kMaxQueuedChunks=16`，满则丢最旧并计数告警（recorder_arecord.cpp:249,280-291）。
- stderr 管道监听 `overrun` 关键字置 capture_fault_（recorder_arecord.cpp:204）；每个 chunk 附 CaptureStamp{generation, first_sample, first_read_ns, delivered_ns, continuous}。
- 交付间隔 >200 ms 打 `late_delivery` 告警（recorder_arecord.cpp:272-273）。
- 进程以 `nice -n -10` 启动（scripts/init_lx06.sh:110-113，与原厂 mipns-xiaomi 同级防 overrun）。

### A.3 六麦环形阵列几何（ch0..ch5）
精确坐标（米），提取自原厂 `libxaudio_engine.so` `ParametersLoadDefault`（src/audio/kws_preprocess.cpp:110-119）：

| 通道 | 坐标 (x, y) | 方位角 |
|---|---|---|
| ch0 | (-0.03030, +0.01750) | +150° |
| ch1 | ( 0.00000, +0.03500) | +90° |
| ch2 | (+0.03030, +0.01750) | +30° |
| ch3 | (+0.03030, -0.01750) | -30° |
| ch4 | ( 0.00000, -0.03500) | -90° |
| ch5 | (-0.03030, -0.01750) | -150° |

- 半径 R = 3.50 cm，顺时针 60° 均匀六边形。24-bit PDM 有效数据落在 S32 容器低 24 位，原厂 `AudioRecord_Read` 对麦 `>>14` 提取、对回采 `>>16`（LX06_AUDIO_ANALYSIS.md:16,38）。

### A.4 ch6 / ch7 与 ch3 bug 修复
- `ch6` 预留未用（降采样输出中置 0，kws_preprocess.cpp:63-66）；`ch7` = 功放回采参考，有效数据在高 16 位（`>>16`，kws_preprocess.cpp:54）。
- ch3 bug：上游 OH2P 代码把 `ch3` 当回采参考喂 WebRTC `AnalyzeReverseStream`，而 LX06 的 ch3 是 4 号实体麦（与 ch0 录到同一份人声），AEC 把说话人自己当回声消掉，上行 rms_p50 仅 7~16（≈-66 dBFS）。修复 = 8 声道采集 + 真回采 ch7（LX06_AUDIO_ANALYSIS.md:26-30）。
- 接入点：app.cpp:1322-1327 —— `channels>=8 → ExtractChannel(7)`；`channels>=4`（OH2P 兼容）→ `ExtractChannel(3)`。
- ALSA `speexrate_medium` 会先把 S32 截断成 S16 再重采样（低 16 位全 0），因此必须硬件原生 48k 采集、应用层自降采样（LX06_AUDIO_ANALYSIS.md:32-39）。

---

## B. 下采样 Lx06Decimator48To16（src/audio/kws_preprocess.cpp:37-107）

### B.1 31-tap 对称 Kaiser 低通 FIR
- 设计参数：**beta = 6.0，fc = 7000 Hz @ fs = 48000 Hz**；通带平至 5.5 kHz；阻带 -56 dB @10 kHz / -82 dB @12 kHz；DC 增益精确 1.0（kws_preprocess.cpp:10-11）。
- 只存对称半表 `kFirHalf[0..15]`（h[15] 为中心抽头），全 16 个系数（kws_preprocess.cpp:12-17）：

```text
kFirHalf[ 0] =  0.00029172f     kFirHalf[ 8] =  0.00316705f
kFirHalf[ 1] =  0.00022267f     kFirHalf[ 9] = -0.02381165f
kFirHalf[ 2] = -0.00107668f     kFirHalf[10] = -0.04621450f
kFirHalf[ 3] = -0.00316846f     kFirHalf[11] = -0.03265999f
kFirHalf[ 4] = -0.00317253f     kFirHalf[12] =  0.03637192f
kFirHalf[ 5] =  0.00209102f     kFirHalf[13] =  0.14646270f
kFirHalf[ 6] =  0.01108221f     kFirHalf[14] =  0.24957953f
kFirHalf[ 7] =  0.01494100f     kFirHalf[15] =  0.29178795f   (中心)
```
- Zig 重写可直接内置此 16 值（对称 h[k]=h[30-k]）；若要重新生成：`h[n] = sinc(2*fc/fs*(n-15)) * I0(beta*sqrt(1-((n-15)/15)^2)) / I0(beta)`，归一化 Σh=1，n=0..30。

### B.2 3:1 抽取流程（kws_preprocess.cpp:45-107）
1. 7 个活动槽位：slot 0..5 → 原始 ch0..ch5（麦），slot 6 → 原始 ch7（回采）。ch6 输出置 0。
2. 缩放：麦 `x / 2^safe_shift`（shift 即 `wakeup.s32_shift`，夹取 [8,16]）；回采固定 `x / 65536`（kRefScale，ch7 高 16 位）。
3. 每 slot 维护 30 样本（kHist = kTaps-1）连续 float 历史；work = hist ∥ 新输入。
4. 每输出帧 o：取 `w = work + o*3`（抽取相位固定取每组 3 个输入的第 0 个），
   `acc = h[15]*w[15] + Σ_{k=0..14} h[k]*(w[k] + w[30-k])`（kws_preprocess.cpp:86-91）。
5. 仅麦通道（slot<6）串联直流阻断高通；回采通道直接 S16 输出 —— 保证麦与回采 **0 样本群延迟对齐**（kws_preprocess.hpp:20-22）。
6. 输出：交错的 16 kHz 8ch S16_LE，`(in_frames/3)*8` 个 int16；输入帧数须为 3 的倍数（app.cpp:1301-1304 判定 `is_lx06_48k_8ch`）。

### B.3 50 Hz 直流阻断 HPF（仅 ch0..ch5，kws_preprocess.cpp:55-56,92-96）
一阶 DC-blocking：
```
kHpR    = 0.980            // ~51 Hz @ 16 kHz
kHpGain = 0.5 * (1 + R) = 0.99
y[n] = 0.99 * (x[n] - x[n-1]) + 0.98 * y[n-1]
```
每麦通道独立状态（hp_x_prev_/hp_y_prev_）。
> 注意：任务里提到的「80 Hz HPF」不在降采样器中，而是云端通路的 WebRTC APM `high_pass_filter()`（aec_webrtc.cpp:70，README.md 称 80 Hz HPF）。

### B.4 s32_shift 增益档位语义
| 值 | 语义 | 来源 |
|---|---|---|
| 14 | 与小米原厂 `AudioRecord_Read` `>>14` 一致（代码默认，main.cpp:34, config.hpp:67） | config.ini.example:30 |
| 13 | +6 dB，短句/远场/儿童更灵敏（**部署推荐值**，config.ini.example:31） | 同上 |
| 12 | 极高灵敏度档 | README.md「常见问题」 |

- 合法范围 8..16，超界拒绝启动（config.cpp:256-257；app.cpp:315；main.cpp:46-54 的 `--kws-s32-shift` 诊断覆盖）。
- 另有 `ConvertKwsS32ToS16`（kws_preprocess.cpp:25-35）用于非 8ch 布局的纯移位转换（无 FIR），诊断模式路径。
- 诊断工具：`./xiaoai_plus_speaker --kws-only --kws-diagnostics --kws-s32-shift 13 --keywords-file ...` 每 5 s 输出 8 通道精度/电平/overrun（README.md 常见问题；app.cpp:1450-1452）。

---

## C. 波束成形 Lx06SpatialBeamformer（src/audio/kws_preprocess.cpp:109-381, hpp:46-57）

### C.1 延迟表计算（构造期，kws_preprocess.cpp:120-155）
- `kFsOverC = 16000 / 343 = 46.647`（样本/米）。
- 12 个波束方向 `θ_k = k * 30°`（k=0..11）；方向单位向量 (cosθ, sinθ)。
- 每麦投影 `proj[m] = x_m*cosθ + y_m*sinθ`（A.3 坐标表）。
- **DSB 分数延迟**：`d = 2.0 + proj[m] * 46.647`，量纲样本，理论区间 [0.367, 3.633]；`dsb_d_int = floor(d)`，`dsb_frac = d - floor(d)`（kws_preprocess.cpp:133-136）。基准 2.0 样本保证非负因果延迟。
- DSB 输出（kws_preprocess.cpp:200-214）：
  ```
  out[i] = (1/6) * Σ_m [ (1-frac_m)*x[t - d_int_m] + frac_m*x[t - d_int_m - 1] ]
  ```
  （每麦 6 麦平均，kInvMics = 1/6；历史 kHist=8 样本。）
- **心形 front/rear 加权**（kws_preprocess.cpp:141-150）：
  `sum_f = Σ proj>0 proj`，`sum_r = Σ proj<0 (-proj)`；
  `w_front[m] = proj[m]/sum_f`（proj>0，否则 0）；`w_rear[m] = -proj[m]/sum_r`（proj<0，否则 0）。两组各自归一化和为 1。
- **心形 rear 延迟**：`d_rear = 2.0 + (proj_f - proj_r) * 46.647`，其中 `proj_f = Σ w_front·proj`、`proj_r = Σ w_rear·proj`，范围 ≈4.72..4.83 样本（kws_preprocess.cpp:151-154）。

### C.2 心形波束渲染（kws_preprocess.cpp:175-199）
```
f_sig = Σ_m w_front[m] * x[t-2][m]                       // front 组固定延迟 2 样本
r_sig = Σ_m w_rear[m] * ( (1-fr)*x[t-di][m] + fr*x[t-di-1][m] )   // rear 组分数延迟
st    = 0.45 * (f_sig - r_sig) + 0.82 * st               // 一阶低频均衡 IIR（y[n]=0.45·u+0.82·y[n-1]）
```
- 心形本质 = 前向 cardioid（front 和 − 延迟 rear 和），空间零点压向干扰方向；0.45/0.82 系数为经验均衡（+6 dB/oct 语音频段对比，kws_preprocess.cpp:252）。
- 实测抗电视直接声 -12..-20 dB（hpp:56）/ 电视功率抑制 7~15 dB（LX06_AUDIO_ANALYSIS.md:52）。

### C.3 能量跟踪（每 10 ms/160 样本帧，kws_preprocess.cpp:249-300）
- 对 12 方向各算心形差信号能量 `energies[k] = mean((f_sig-r_sig)²)`。
- 短时平滑：`short_e = 0.96*short_e + 0.04*e`。
- 底噪地板（升/降不对称）：`alpha = (e > floor) ? 0.003 : 0.012`；`floor = (1-alpha)*floor + alpha*e`。
- `ratio_s = max(short_e)/min(short_e)`，`ratio_f = max(floor)/min(floor)`；`anti_tv_k` = floor 最小的方向。

### C.4 TV 干扰判定（进入阈值，kws_preprocess.cpp:246,302-314）
- 进入条件逐帧计漏桶：`max_s >= kTvEnterE = 4.0e-5` 且 `ratio_s >= 2.2` → `tv_bucket+1`（上限 300），否则 `tv_bucket-2`（下限 0）。
- **`tv_bucket >= 250`（250 帧 × 10 ms = 2.5 s 持续方向性噪声）且 `max_f >= kTvLeaveE = 1.5e-5` 且 `ratio_f >= 1.8`** → 进入 TV 模式，`active_dir = anti_tv_k`（零点锁向 TV）。
- 退出（kws_preprocess.cpp:316-321）：`max_f < 1.5e-5 || ratio_f < 1.5` 连续 150 帧（1.5 s）→ 回 DSB。
- TV 模式内换零点（kws_preprocess.cpp:324-338）：新 anti_tv 方向 floor < 当前方向 floor×0.85 且连续 50 帧（500 ms）确认。
- 自播报冻结：`freeze_tv_tracker = ref_playing`（ch7 活跃时暂停 floor 更新，防自播报污染方向估计，kws_preprocess.hpp:68-71；app.cpp:1351-1353）。

### C.5 安静房间 DOA 选择 + DSB 输出（kws_preprocess.cpp:344-358）
- 非 TV 态：取本帧 `energies` 最大方向 `best_k`；**`best_e > 8.0e-6` 且 `best_e > min_e * 1.35` 才更新 `active_dir_`**（否则保持原方向）。
- 输出用 12 向分数延迟 DSB（C.1），+7.8 dB = 6 麦相干 DSB 的各向同性 SNR 增益（hpp:50-52），频响 0..8 kHz 平坦、无 6 麦 lag-0 均值的 Bessel J0 3.5 kHz 零点（LX06_AUDIO_ANALYSIS.md:47-51）。
- 任何方向/模式切换在 10 ms 帧内线性 crossfade（kws_preprocess.cpp:361-373），消除咔哒声。
- 输入为 16 kHz 8ch S16（取 ch0..5，÷32768 归一化），输出 mono S16（×32768 回写）。

### C.6 上行共享
云端上行 `capture_mono_buf_` 直接复用同一波束输出（AGC 之前拷贝，app.cpp:1365-1378），保证安静/抗 TV 两种模式上行一致。

---

## D. 回声消除

### D.1 SubbandAec（线性子带 AEC，src/audio/subband_aec.cpp + hpp）
构造默认参数（subband_aec.hpp:17-18，app.cpp:354/358 以默认构造使用）：

| 参数 | 值 | 含义 |
|---|---|---|
| n_fft | 1024 | FFT 点数，bins = 513 |
| hop | 256 | 16 ms 帧移 @16 kHz |
| taps | 8 | 每子带抽头数（参考帧数） |
| tau_s | 3.0 | 遗忘时间常数 → `λ = exp(-256/(16000×3)) ≈ 0.99469` |
| solve_every | 4 | 每 4 个活跃帧求解一次滤波器 |
| sample_rate | 16000 | |

算法（**不是 NLMS**，是指数遗忘正规方程 + 周期性高斯消元求解的线性消除器，移植自 OwnDing/open-xiaoai `examples/xiaozhi/xiaozhi/services/audio/aec.py`，subband_aec.hpp:9-14）：
1. 窗：sqrt-hann `w[i] = sqrt(0.5 - 0.5cos(2πi/N))`（subband_aec.cpp:13）；WOLA overlap-add，`norm[i] >= 0.25` 才输出样本（否则输出 0）防窗沿除零尖峰（subband_aec.cpp:123-127）。
2. 每帧：参考 FFT → `x[b]`，麦克 FFT → `y[b]`；参考活跃判定 = 帧尾 hop 段 `|ref| > 2.0` 任一样本（subband_aec.cpp:92-93）。
3. 每子带历史移位 `h[0]=x[b]`，`h[i]=h[i-1]`（taps=8）。
4. 仅参考活跃时累积互谱：`Rxx ← λRxx + (1-λ)·h·h^H`；`Rxy ← λRxy + (1-λ)·y·h*`（subband_aec.cpp:100-106）。
5. 求解条件 `ref_active && frames>=taps && frames%solve_every==0`：带对角正则 `reg = (trace/t)*1e-3 + 1e-12`，高斯消元（列主元）解 `(Rxx*+regI)·filter = Rxy`（subband_aec.cpp:55-81）。滤波器在参考静默期保持冻结。
6. 每帧相减：`echo = Σ filter·h`；`y[b] -= echo`（subband_aec.cpp:109-112）。无残余抑制（不压近端语音）。
7. 输出延迟 n_fft 样本（1024 样本 ≈64 ms）；mic/ref 功率 0.95/0.05 平滑 → `reduction_db = 10log10(mic_power/out_power)`。
- 实测消除外放回声 23~30 dB（LX06_AUDIO_ANALYSIS.md:54）。

### D.2 ch7 参考接入点（app.cpp:1379-1418）
- **KWS 通路（kws_aec_）**：mic 输入不是单麦而是 **lag-0 六麦环形平均**（`Σ_{m=0..5} ch_m / 6`，8ch 时 mic_ch=6；4ch 时 3；否则 1）——喇叭位于环阵正下方中心，固定平均使喇叭→麦传输函数时不变，利于快速收敛（app.cpp:1391-1403）。ref = ch7 提取值。
- 播放启停：`ref_playing = 任一 |ref| > 4`（app.cpp:1332-1342）；停播后 cooldown 8 个 chunk（~720 ms）继续消尾部（app.cpp:1385-1389）。喇叭静默时零开销（不调用 Process）。
- **全双工通路（full_aec_，仅 `duplex_mode=full && echo_canceller=subband`）**：mic=ch0 单麦（固定回声路径稳定，app.cpp:1368-1369），输出 ×4（+12 dB，kUplinkGain，app.cpp:1530,1537）补偿 ch0 >>16 电平。
- 与 WebRTC 路径互斥：`barge_capture_ || full_aec_` 时不喂 APM（app.cpp:1435-1437）。

### D.3 AecWebrtc（WebRTC APM 对照，src/audio/aec_webrtc.cpp:61-91）
云端通路默认 `echo_canceller = apm`（config.ini.example:48）。配置：`DelayAgnostic(true)`、`ExtendedFilter(true)`、HPF on、AEC `kHighSuppression`、NS `kModerate`、AGC `kAdaptiveDigital`（target_level_dbfs=6，compression_gain_db=18，limiter on）。10 ms 帧（`fs/100×ch`），`set_stream_delay_ms(0)`；reverse = ch7 → `AnalyzeReverseStream`（app.cpp:1436）；pending 缓冲上限 10 帧，溢出丢旧样。

---

## E. 增益控制

### E.1 KwsAgc（KWS 专用，src/audio/kws_preprocess.cpp:383-427，hpp:104-114）
按 10 ms（160 样本）帧处理，状态跨调用保持（**帧内因果，无前瞻缓冲**——hpp:104 注明 Frame-causal；任务中"10ms lookahead"实为帧内峰值封顶）：

| 参数 | 值 | 含义 |
|---|---|---|
| kTargetRms | 0.075（-22.5 dBFS） | Zipformer fbank 目标电平 |
| kMaxGain | 12.0（+21.5 dB） | 远场/儿童最大提升 |
| kQuietMaxGain | 8.0 | 死寂底噪时的温和上限（envelope < 2.0e-6 时启用） |
| kPeakCeiling | 26000（≈-2 dBFS） | 瞬时非削波上限 |
| kKnee | 26000 | tanh 软拐点起点 |
| kHeadroom | 32767-26000 = 6767 | 软拐点宽度 |

- 包络非对称：`env_alpha = (frame_energy > envelope) ? 0.50 : 0.04` —— 快攻击（≈20 ms 达 95%）防第一音节削波、慢释放（≈250 ms）防音节间噪声泵动（kws_preprocess.cpp:403-406）。
- 增益平滑同 α=0.50（降）/0.04（升）。
- **每帧峰值天花板**：`peak_cap = (frame_peak > 1.0) ? 26000/frame_peak : max_g`；`applied = min(gain, peak_cap)`，且 applied 拉低 gain_ 防下帧过冲（kws_preprocess.cpp:412-415）。
- tanh 软拐点：`|y| > 26000` 时 `y = ±(26000 + 6767·tanh((|y|-26000)/6767))`（kws_preprocess.cpp:419-421），最终 clamp [-32768,32767]。
- 仅作用于本地 KWS 通路（`wakeup.kws_agc = on`），不影响云端上行（config.ini.example:21-22；app.cpp:1420-1423 在 capture_mono 拷贝之后）。
- 修复背景：旧版两级 0.9/0.1 慢攻击 + 无峰值上限，安静待机增益停在 15.85×(+24 dB)，首声"豆"前 ~100 ms 削成方波（LX06_AUDIO_ANALYSIS.md:41-44）。

### E.2 自适应语音 AGC 目标电平（云端通路）
WebRTC APM `kAdaptiveDigital`：target_level_dbfs = 6，compression_gain_db = +18，limiter on（aec_webrtc.cpp:81-89）——即上行语音自适应目标 -6 dBFS、最高 +18 dB。

### E.3 playback_gain 2.60 与下行 tanh 软限幅
- `audio.playback_gain = 2.60`（config.ini.example:51-53；合法 (0,3]，config.cpp:267-268）——O2 原始 TTS 电平偏低，2.40~2.60 配合软限幅可对小爱原版音量。
- 实现 `ScalePcmS16InPlace`（app.cpp:211-235）：`x = s16/32768 × gain`；`kKnee = 0.80`，`kHeadroom = 0.20`；`|x|>0.80` 时 `x = ±(0.80 + 0.20·tanh((|x|-0.80)/0.20))`；round→clamp 回 S16。增益 ≈1 时跳过。
- TTS 播放格式 24 kHz mono S16LE（config.hpp:11-13,55-60；O2 tts audio_config 见 H.4）。
- 播报中上行抑制（半双工关、APM 路径的叠加逻辑）：`ComputeUplinkGainWhileAiSpeaking`（app.cpp:237-257）：ref 无效 → 0.30；回声主导（ref_rms>1200 && ratio<0.55 && corr>0.06）→ 双讲 0.34 / 纯回声 0.006；否则近端 0.55 / 0.18。

---

## F. 关键词唤醒（KWS，src/wakeup/kws_zipformer.cpp）

### F.1 模型与下载
- 模型包：**sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20.tar.bz2**
  URL：`https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20.tar.bz2`（README.md:112）。
- 取 **chunk-16** 变体（上下文视野较 chunk-8 翻倍、CPU 低 ~35%；README.md:112-115；docs/LX06_AUDIO_ANALYSIS.md:53）：
  - `encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx` → `assets/encoder.onnx`
  - `decoder-epoch-13-avg-2-chunk-16-left-64.onnx` → `assets/decoder.onnx`（decoder 非 int8）
  - `joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx` → `assets/joiner.onnx`
  - `tokens.txt` → `assets/tokens.txt`
- 引擎：sherpa-onnx **v1.12.25**，静态编译 + 唤醒得分可观测性补丁 `toolchain/sherpa-kws-observability.patch`（xiaoai-plus/toolchain/build-sherpa-static.sh:6,26）。
- tokens.txt 为模型包内 BPE 词表（每行 `token id`），随模型下载，**不随本仓库分发**（仓库 assets/ 仅 keywords.txt）；规模以模型包为准。
- 路径配置（config.hpp:74-77）：`tokens_path=assets/tokens.txt`，encoder/decoder/joiner 同目录。

### F.2 KeywordSpotterConfig（kws_zipformer.cpp:99-111）
```
model_type        = "zipformer2"
tokens / encoder / decoder / joiner = 如上
num_threads       = wakeup.kws_num_threads（默认 2）
provider          = "cpu"
keywords_threshold = wakeup.kws_threshold（默认 0.10，范围 (0,1]，config.cpp:261-262）
keywords_score    = 2.6f                  // 全局 boost，词表标定 2.5~2.6
num_trailing_blanks = 0
max_active_paths  = 8
keywords_file     = 唤醒词临时文件（wake-only 子集，mkstemp 后立即 unlink）
```
- 输入约定：16 kHz、单声道、S16（否则丢弃，kws_zipformer.cpp:156）；内部 `/32768` 转 float；命中后 `spotter.Reset(&stream)` 防重复触发；结果 JSON 取 `score` 字段（kws_zipformer.cpp:173-181）。
- 触发节流：同一关键词 800 ms 内不重复触发（kMinTriggerIntervalMs，app.cpp:163,397）。

### F.3 keywords.txt 格式（sherpa-onnx KWS 约定）
- 行格式：`音素序列 @显示标签`，可加 per-keyword `:boost` 与 `#threshold`（透传 sherpa-onnx 解析）；`#`/`;` 开头为注释；行内不得含 `/`（kws_zipformer.cpp:50-66）。
- 音素用带调拼音（sherpa zh-en 模型 token），音素间空格分隔；**多音变体 = 多行**（相同标签）。
- `@结束` 后缀行 = 退出词：仅会话中通过 `CreateStream(keywords)`（`/` 分隔）动态加入，spotter 默认词表只装唤醒词（kws_zipformer.cpp:33-41,143-152）；`z ài j iàn`（再见）特殊路由为普通退出，其余 strong 退出词经 `StrongExitLabel` 重标注。
- 词表选定原则：**只写完整 8 音素双词**（"d òu b āo d òu b āo"），不写 4 音素半词——半词会在 ContextGraph 抢先 Reset 毁掉第二遍"豆包"并致 TV 高频误唤醒（LX06_AUDIO_ANALYSIS.md:53）。

部署词表 `xiaoai-plus/keywords/keywords_doubao_repeat_end.txt`（14 行全量）：
```text
d òu b āo d òu b āo :2.5 #0.10 @豆包豆包
d òu b ao d òu b ao :2.5 #0.10 @豆包豆包
d òu b āo d òu b ao :2.5 #0.10 @豆包豆包
d òu b ao d òu b āo :2.5 #0.10 @豆包豆包
d ōu b āo d òu b āo :2.2 #0.18 @豆包豆包
d òu b āo d ōu b āo :2.2 #0.18 @豆包豆包
d òu b ǎo d òu b āo :2.2 #0.18 @豆包豆包
d òu b āo d òu b ǎo :2.2 #0.18 @豆包豆包
b ì z uǐ #0.65 @结束
b ié sh uō l e #0.55 @结束
t íng x ià #0.65 @结束
g uān b ì #0.65 @结束
z ài j iàn #0.65 @结束
t uì x ià #0.65 @结束
```
（默认 assets/keywords.txt 为"豆包同学"5 变体，仅作 fallback。）
- 退出词额外门槛：`wakeup.exit_playback_threshold`（example=0.75，代码默认 0.45，范围 [0.30,1]，config.cpp:263-264）。

---

## G. 原生小爱双唤醒共存（src/app/native_wake_monitor.cpp + app.cpp:1859-1877）

### G.1 日志监听（`/tmp/log/messages`）
- 轮询周期 **30 ms**，stat+inode 追踪文件轮转（inode 变化或 size<offset 时从头读新内容；首次打开跳到文件尾忽略历史；partial 行缓冲 16 KB 上限）（native_wake_monitor.cpp:88-115）。
- **唤醒模式串**（native_wake_monitor.cpp:33-40）：
  - `mipns-xiaomi[` 且含 `real wakeup--` 或 `send real_wakeup event`
  - `mico_aivs_lab[` 且含 `WAKEUP_REAL:`
  - 兼容 OH2P：`wakeup.sh: asrstart`
- 结束模式串（native_wake_monitor.cpp:43-47）：`mipns-xiaomi[` + `dialog finish!` 或 `asr timeout!`；`wakeup.sh: asrend`。
- LX06 无 wakeup.sh，真实事件由 `mipns-xiaomi`/`mico_aivs_lab` 写入 /tmp/log/messages（LX06_AUDIO_ANALYSIS.md:20,61）。

### G.2 触发后行为（~80 ms 停播 → 2 s 重武装）
- **3 秒去重**：`now - last_wake < 3s` 的重复事件不触发（native_wake_monitor.cpp:49-56）。
- 触发即回调 `OnNativeWake()`（app.cpp:1859-1877）：`InvalidateKws()` → 置 `session_ready_=false`、清 ai_speaking/reply_pending/pending_playback_chunks → `InterruptPlayback()`（请求停播代际失效，app.cpp:2342-2353）→ `client_->InterruptResponse()`（取消云端回复）→ `gate_->Disarm("native_xiaoai_wake")` 退出豆包会话。端到端停播延迟 ≈ 30 ms 轮询 + 同步处理 ≈ **~80 ms**（LX06_AUDIO_ANALYSIS.md:62）。
- **2 秒重武装**：`hold_until_ = now + 2s`；`Blocked()` 在 hold 窗口内返回 true，本地 KWS 触发与云端输入都被抑制（native_wake_monitor.cpp:57-66；app.cpp:381,1445,1454），2 s 后恢复"豆包豆包"双唤醒待命。
- 原生接管期间 NativeWakeMonitor 的 native_active_/active_until_ 置空（不搞 15 s 长聋窗，native_wake_monitor.cpp:57-64 注释）。

### G.3 ubus LED / 原生交互
- 灯环三态（app.cpp:58 `enum class LedMode { kOff=0, kListen=1, kThink=2, kSpeak=3 }`）：
  - 设置：`ubus -t 1 call led show '{"L":<1|2|3>}'`（app.cpp:90-94）
  - 熄灭：`ubus -t 1 call led shut '{"L":<1|2|3>}'`（app.cpp:85-89；kOff 时 shut L1/L2/L3 全关，切换态先 shut 前态再 show 新态，app.cpp:95-102）
- **原生接管恢复（NativeTakeover）**：若豆包处于 kThink/kSpeak，后台线程 `shut L2` / `shut L3` 把灯环还给原生小爱（蓝色聆听灯环不被误熄，app.cpp:107-119）。
- 原生追问确认：`ubus -t 1 -S call pnshelper event_notify '{"src":1,"event":0}'`，2 s 超时 + SIGKILL 兜底，成功判定 JSON `code==0`（native_app.cpp:33-101）。
- 反向 TTS 播报（重复话术）走 `/usr/sbin/tts_play.sh`（原生 TTS，app.cpp:128-137）。

---

## H. 火山引擎豆包 O2 实时语音（src/realtime/）

### H.1 端点与鉴权
- WebSocket URL（O2）：**`wss://openspeech.bytedance.com/api/v3/realtime/dialogue`**（config.cpp:185-188：当 protocol=="o2" 且 preset URL 为 v3 duplex URL 时改写为该值）。
  对照 v3（Seeduplex 3.0，model 1.2.6.1）：`wss://openspeech.bytedance.com/api/v3/duplex/realtime/dialogue`（config.hpp:16；config.cpp:273-280 强校验）。
- HTTP 头（config.cpp:190-194，O2 分支）：
  ```
  X-Api-Key:           <realtime.api_key>
  X-Api-Resource-Id:   volc.speech.dialog
  X-Api-App-Key:       PlgvMymc7f3tQnJ6        # 硬编码公共 appkey
  ```
  TLS CA：`assets/ca-certificates.crt`（curl cacert.pem 重命名，README.md:126；client.cpp:484-486）。握手超时 8 s（client.cpp:559）。
- O2 通道全部使用 **binary WebSocket 帧**；文本帧视为 protocol_error（client.cpp:532-544）。

### H.2 二进制帧格式（src/realtime/frame_codec.cpp:107-133, 151-227；types.hpp:7-71）
```
byte0      : 0x11  (protocol version 1 <<4 | header size 1×4字节)
byte1      : (message_type <<4) | flags        // 客户端构建固定 flags=0x4(含 event)
byte2      : (serialization <<4) | compression // raw=0 / json=1；none=0 / gzip=1
byte3      : 0x00
u32 BE     : event_id
[u32 BE sid_len + sid]     // 会话级事件带 session_id；connect 类事件(1/2/50/51/52)不带
[u32 BE payload_len + payload]
```
- 解码侧：header 长度 = `data[0]&0x0F`×4；message_type==0xF(ErrorInfo) 时先读 u32 error_code；flags 低 2 位为 01/11 时读 i32 sequence；gzip 载荷用 zlib inflate（上限 4 MB）；帧上限 1 MB（o2_protocol.cpp:66）。
- MessageType：FullClientRequest=0x1，AudioOnlyRequest=0x2，FullServerResponse=0x9，AudioOnlyResponse=0xB，ErrorInfo=0xF。
- EventId（types.hpp:25-54）：StartConnection=1，FinishConnection=2，ConnectionStarted=50，ConnectionFailed=51，ConnectionFinished=52，StartSession=100，FinishSession=102，SessionStarted=150，SessionFinished=152，SessionFailed=153，TaskRequest=200，EndAsr=400，SayHello=300，TtsResponse=352，TtsEnded=359，AsrInfo=450，AsrResponse=451，ChatResponse=550，ChatEnded=559，DialogCommonError=599。

### H.3 上行音频格式
- **16 kHz、单声道、S16LE、裸 PCM（非 opus）**；每帧 **640 字节 = 320 样本 = 20 ms**，EventId=200（kTaskRequest），MessageType=AudioOnlyRequest，Serialization=Raw（o2_protocol.cpp:29-32；client.cpp:716）。
- 发送 pacing：每 20 ms 一帧（client.cpp:1256-1259）；fresh 通路连续性校验 `first_sample += 320`（client.cpp:724）。
- 队列：input_queue_frames=64（config.hpp:82）；唤醒前的预缓冲 wake_audio_buf 最多 35 chunk（app.cpp:1495）。

### H.4 会话生命周期指令（JSON 事件 → EventId，o2_protocol.cpp:33-63）
| 客户端 JSON | EventId | 载荷要点 |
|---|---|---|
| `{"type":"connection.start"}` | 1 | 空 |
| `{"type":"session.create"}` | 100 | 见下方展开 |
| `{"type":"input_audio_buffer.commit"}` | 400 (EndAsr) | 提交当前话轮 |
| `{"type":"speech_text_buffer.commit"}` | 300 (SayHello) | `{"content": <text>}` |
| `{"type":"session.close"}` | 102 | 结束会话 |
| `{"type":"connection.finish"}` | 2 | 关连接（session.close 后发送，client.cpp:248） |
| `input_audio_mute/unmute.commit` | 不上行 | O2 忽略 |
| `response.cancel` | 无对应指令 | **本地围栏**：置 canceled_，等新 question_id 才恢复输出（o2_protocol.cpp:56-61） |

session.create 载荷（o2_protocol.cpp:37-51）：
```json
{"asr":  {"extra": {"enable_custom_vad": true, "end_smooth_window_ms": <cfg.o2_end_smooth_window_ms 默认2500>}},
 "tts":  {"speaker": "<o2_voice 默认 zh_female_vv_jupiter_bigtts>",
          "audio_config": {"format":"pcm_s16le","sample_rate":24000,"channel":1}},
 "dialog": {"bot_name":"豆包","system_role":<instructions>,
            "speaking_style":<cfg>,"extra":{"model":"1.2.1.1","input_mod":"keep_alive",
            "enable_user_query_exit":true,"enable_music":true,
            "enable_volc_websearch":<!api_key.empty()>,"volc_websearch_type":"web",
            "volc_websearch_api_key":"<可选>"}}}
```
（注意 O2 会话内 model 字符串为 `"1.2.1.1"`；config 校验的 `1.2.6.1` 是 v3 preset.model。）
- 连接时序（client.cpp:154-199）：OpenConnection（wss+头，等 Open）→ `connection.start` → 等 event 50 → `session.create` → 等 event 150（session.created）→ 开始上行。
- smart_turn 本地判停：静默 `smart_turn_complete_ms`（默认 1200，范围 300..10000）且话语文本完整 → `CommitUserTurn()`（app.cpp:1570-1579；config.cpp:231-234）。

### H.5 下行事件（O2 event_id → 内部事件 JSON，o2_protocol.cpp:65-134）
| event_id | 语义 | 内部事件（type）与字段 |
|---|---|---|
| 50 | 连接建立 | （标记 connected_） |
| 51 / 153 / 599 | 连接失败 / 会话失败 / 通用错误 | `error`（code/message） |
| 150 | 会话已建 | `session.created` {session.id} |
| 152 | 会话关闭 | `session.closed` |
| 450 | ASR 话轮开始 | `conversation.item.input_audio_transcription.started`；body.question_id 存为当前问题 ID |
| 451 | ASR 部分结果 | `conversation.item.input_audio_transcription.delta` {delta}（取 results[].text 全量替换） |
| 459 | ASR 结束 | 有文本 → `...transcription.completed` {transcript}；空 → `...ended_empty` |
| 350 / 550 头 | 回复开始/新 reply | question_id/reply_id 换新时发 `response.created` |
| 550 | 对话文本增量 | `response.output_text.delta` {delta: body.content} |
| 559 | 对话文本结束 | `response.output_text.done` {text: 累计全文} |
| 352 | **TTS 音频增量** | `response.output_audio.delta` {delta: base64(payload)}；payload=**24 kHz mono S16LE PCM 分片**（ Serialization=Raw） |
| 359 | TTS 结束 | `response.output_audio.done` {status_code} |
| 154 | 计费 usage | `response.done` {usage}：6 计数器 input/cached/output × text/audio 合并成 4 项 + total |
- 取消围栏：350/550/559/359 只有携带新 question_id（或新 reply_id 且已见新问题）才重新放行输出（o2_protocol.cpp:100-110）。
- websearch：仅 session.create 上行开关（enable_volc_websearch + volc_websearch_type + volc_websearch_api_key），**无独立下行 websearch 事件**——搜索结果并入 550/559 文本流（仓库内无其他解析点）。
- 下行音频处理链：352 → base64 解码 → 24k S16 chunk → playback_gain×tanh 软限幅（E.3）→ aplay（24 kHz mono S16LE，输出设备 `default`——LX06 无 `Playback` PCM，README.md:60）。

---

## I. config.ini 全部配置项与启动流程

### I.1 配置项（xiaoai-plus/config.ini.example + src/config/config.cpp:297-476 解析 + config.hpp 默认值）
| 键 | 默认 / example | 含义（约束） |
|---|---|---|
| `[realtime] protocol` | o2（设备 load() 强制默认；程序内默认 v3） | `o2` 或 `v3`（config.cpp:265-266,299） |
| `api_key` | 必填 | 火山引擎实时语音 API Key（X-Api-Key）；占位值拒绝启动（config.cpp:284-287） |
| `app_id`/`access_token`/`secret_key` | 空 | **遗留凭据已禁用**，非空即报错（config.cpp:288-291） |
| `model` | 1.2.6.1 | v3 preset；仅允许 1.2.6.1（config.cpp:273-275） |
| `voice` | zh_female_vv_jupiter_bigtts | v3 音色 |
| `bot_name` | 豆包 | O2 dialog.bot_name |
| `system_role` | 你是豆包… | 对话 system 指令（→ session.create instructions） |
| `speaking_style` | 语气温暖… | dialog.speaking_style |
| `[realtime.o2] end_smooth_window_ms` | 2500 | 云端静音判停窗（smart_turn 开启时仅兜底）；500..50000（config.cpp:269） |
| `[realtime.o2] voice` | zh_female_vv_jupiter_bigtts | O2 TTS speaker |
| `websearch_api_key` | 空 | 火山联网搜索 Key，空则 enable_volc_websearch=false |
| `websearch_type` | web | volc_websearch_type |
| `[wakeup] kws_agc` | on | KWS 通路自适应增益开关（on/off） |
| `say_hello` | 在呢（代码默认"在"） | 唤醒后无紧接着提问时的应答词 |
| `spoken_cues` | off | 用 phrases/{greet,bye,listen}/*.pcm（24k mono S16）替代"嘀"提示音 |
| `keywords_file` | keywords/keywords_doubao_repeat_end.txt（代码默认 assets/keywords.txt） | 唤醒词表路径 |
| `s32_shift` | 13（代码默认 14） | 麦数据右移位数 8..16（B.4 档位） |
| `input_channel` | beamformed | `-1`=12 向波束；`0..5`=单麦调试（config.cpp:360-365） |
| `kws_threshold` | 0.10 | 全局唤醒阈值 (0,1] |
| `kws_num_threads` | 2 | ONNX 线程数（正整数） |
| `exit_playback_threshold` | 0.75（代码默认 0.45） | 本地退出词置信度门槛 [0.30,1] |
| `[conversation] idle_seconds` | 120（默认 30） | 回复后继续等待的静默秒数 1..900 |
| `smart_turn` | on | 本地静音判停开关 |
| `smart_turn_complete_ms` | 1200（默认 1500） | 停顿判完成阈值 300..10000 |
| `smart_turn_open_ms` | 3000（默认 4500） | 判"话未说完"阈值 300..20000 |
| `absolute_timeout_seconds` | 0 | 会话绝对时长上限，0=无限，0..86400 |
| `duplex_mode` | half | half / full（O2 强制走 half 路径，config.cpp:271-272） |
| `echo_canceller` | apm | 云端通路 AEC：apm（WebRTC）/ subband（线性） |
| `daily_token_limit` | 0 | 每日 token 上限，0=不限（仍记账） |
| `barge_processing_io_delay_hint_ms` | 90 | 打断处理 IO 延迟估计 0..500（=1440/16k） |
| `ordinary_barge_in` | off | 普通打断需 memory identity Service（config.cpp:251-252） |
| `[audio] playback_gain` | 2.60（代码默认 0.90） | 下行增益 (0,3]，配 tanh 软限幅 |
| `dump_output_audio_raw` | 0 | 调试转储；memory 模式禁止（config.cpp:215-217） |
| `[memory] enabled` | off | 跨天记忆后台 |
| `server_url` | https://example.invalid | 必须 https:// 前缀、≤256、无 CR/LN?#@、不以 / 结尾 |
| `device_secret` / `device_secret_file` | 空 | 64 位 hex（256-bit）设备密钥；文件须 0600、属主本人、父目录私有（config.cpp:61-75） |
| `device_id` / `cache_dir`（默认 /data/xiaoai-plus/memory） / `identity_question`（≤160） / `child_names`（逗号分隔 ≤16）/ `identity_text_log` | — | 记忆子系统 |
| `[stop_key] device` | 空 | 须为 /dev/input/eventN |
| `key_code` | -1 | -1 禁用；1..767 |
- 未暴露为 ini 的内部量：budget.audio_chunk_ms=20、input_queue_frames=64、output_queue_frames=512（config.hpp:80-86，播放队列 512 块防长故事截断）、reconnect_backoff 300..4000 ms。
- 配置文件安全约束：必须 regular file、属主=euid、mode 0600、≤64 KB、父目录链私有（config.cpp:35-58,77-105）。

### I.2 启动流程
- **boot.sh（xiaoai-plus/boot.sh，/data/xiaoai-plus/ 下 guardian 自启）**：
  1. 前置检查：`/data/xiaoai-plus/xiaoai_plus_speaker` 可执行、config.ini 存在、CA 证书存在、APP 目录/日志非符号链接（boot.sh:14-30）。
  2. `"${BIN_PATH}" --check-config -c "${CFG_PATH}"` 校验配置权限与格式（boot.sh:32）；`chmod 0700` 目录、`0600` 日志。
  3. 日志轮转：单文件 ≥4 MiB 时 tail 4 MiB 存 `.1`，当前+归档 ≤8 MiB；guardian 与独立 monitor 线程双路触发（boot.sh:41-49,97-103）。
  4. 等网络：ping 223.5.5.5，最长 60 s（boot.sh:51-64）。
  5. 单 guardian 循环：`"${BIN_PATH}" -c config.ini >> log 2>&1 &` + `wait`；崩溃重启指数退避（1s×2ⁿ），运行 ≥300 s 重置；**30 分钟内 5 次失败熔断**；PID 文件防双开（校验 /proc/<pid>/cmdline 含 boot.sh）（boot.sh:85-133）。
- **init_lx06.sh（scripts/，部署为 /data/init.sh，RAM 运行方案）**：/data 仅存 init.sh+config.ini（约 5 KB）；开机从 `PKG_URL`（局域网 HTTP）拉 `xiaoai-lx06.tar.gz`（约 14 MB：二进制+模型+CA+词表）到 `/tmp/xiaoai-plus` 解压，`--no-download` 复用现有包；以 **`nice -n -10 ./xiaoai_plus_speaker -c "$CONFIG_FILE"`** 启动（scripts/init_lx06.sh:110-113，与原厂 mipns-xiaomi 同优先级防 48k×8ch overrun）。
- **二进制 CLI（src/main.cpp:38-103）**：`-c <config>`；`--kws-only`（本地 KWS 不连云，不能带 -c）；`--kws-diagnostics`（需 --kws-only，每 5 s 输出通道精度/电平/耗时/overrun）；`--kws-s32-shift <8..16>`、`--kws-input-channel <beamformed|0..5>`、`--kws-threshold <(0,1]>`（实验项，需 --kws-only --kws-diagnostics）；`--check-config`；`--trial-once`；`--memory-selftest`；`--keywords-file`（kws-only 下覆盖词表）。SIGINT/SIGTERM 经 watcher 线程优雅 Stop；SIGPIPE 忽略（main.cpp:26）。

---

## 附：与任务清单的差异勘误（重写时以代码为准）

1. **KwsAgc 无 "10 ms lookahead"**：实现是帧内因果峰值封顶（`26000/frame_peak`），lookahead 语义不存在于代码（kws_preprocess.hpp:104 "Frame-causal"）；"20 ms 快压缩" 对应 attack α=0.50 的时间常数。
2. **SubbandAec 不是 NLMS**：指数遗忘互谱正规方程 + 每 4 活跃帧高斯消元重解（D.1），无步长/收敛因子可列。
3. **O2 上行非 opus**：16 kHz S16LE 裸 PCM、640 B/20 ms（H.3）；opus 未出现在任何通路。下行 TTS 为 24 kHz pcm_s16le。
4. **50 Hz HPF 在降采样器（R=0.980）**；"80 Hz HPF" 是 WebRTC APM high_pass_filter 的描述（README.md 表述）。
5. **波束 +7.8 dB** 是 6 麦 DSB 各向同性 SNR 增益的设计值（hpp:50-52），非实测专有数；TV 判定 2.5 s = 漏桶 250 帧×10 ms（C.4）。
6. **心形加权系数**不是固定数表，而是方向相关的投影归一化（C.1 公式），Zig 实现按公式生成。
7. tokens.txt 不随仓库分发，规模需从模型包核对（F.1）。
