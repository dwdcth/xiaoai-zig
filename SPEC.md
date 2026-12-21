# LX06 Zig Fusion Client Specification (`xiaoai-zig`)

## 1. Project Objective
Fuse **`cxjava/open-xiaoai`** (`apps/client` multi-server WebSocket/RPC/music ecosystem) and **`dudulabubu/lx06-xiaomi-doubao`** (LX06 6-mic spatial beamforming, SubbandAEC, local offline Zipformer KWS dual-wake coexistence, and Volcengine Doubao O2 realtime voice) into a single ultra-compact **pure Zig** speaker client (`xiaoai-zig`).

### Key Constraints & Goals
- **Target Device**: Xiaomi Speaker Pro (`LX06`, black 6-mic circular array), Amlogic A113X (4x Cortex-A53, ARMv8-A), Linux 4.9.61 `aarch64` kernel + 32-bit `armv7hf` userland, 256 MB RAM (`/tmp` ~120 MB), `/data` Flash ~9 MB free.
- **Primary Compilation Target**: **`aarch64-linux-musl`** (`cpu = cortex_a53`, pure static ELF, `ReleaseSmall`, stripped).
  - Unlocks all 32x 128-bit AArch64 ASIMD/NEON vector registers (`v0..v31`), 31x 64-bit GPRs, and AArch64 reduction instructions (`addv`, `saddlv`, `faddp`).
  - Zero runtime `.so` dependency on the speaker; interacts with 32-bit system tools (`/usr/bin/arecord`, `/usr/bin/aplay`, `/bin/ubus`, `mphelper`) via child process pipes/IPC and `/tmp/log/messages`, preserving Xiaomi's 32-bit ALSA shared-memory capture plugin (`asound.conf`).
- **Fallback Compilation Target**: **`arm-linux-musleabihf`** (`cpu = cortex_a53` / `cortex_a7+neon`, Thumb-2, static) configurable via `-Dtarget=...` in `build.zig`.
- **Toolchain**: Local machine uses **Zig `0.17.1`** (`/Users/mac/.local/share/mise/installs/zig/0.17.1/bin/zig`). Verify all `build.zig` and `std` APIs against Zig `0.17.1`.
- **Multi-Voice Robustness (Children & Elderly)**: Use **Scheme B** — keep the phoneme-level `sherpa-onnx-kws-zipformer-zh-en-3M` (`chunk-16`, `left-64`, `int8`) model for broad pitch/cadence generalization (high-pitched/soft child voices, slower elderly speech, mild dialect/tone variations), while completely eliminating C++ `sherpa-onnx` and `onnxruntime`.
- **Flash Size Budget (`/data` <= 4.0 MB total)**:
  - Stripped static `aarch64-linux-musl` Zig binary: **<= 500 KB**
  - Packed & compressed quantized weights (`kws_weights.bin.zst` or `.lz4`, unpacked/streamed to `/tmp` RAM and `mmap`'d on boot): **~2.1 MB - 3.3 MB**
  - Config + multi-pronunciation phoneme `keywords.txt`: **< 15 KB**

---

## 2. Reference Repositories to Inspect & Align
Clone into `.refs/` (gitignored) for exact protocol and DSP alignment:
1. `https://github.com/cxjava/open-xiaoai`
   - Inspect `apps/client`: WebSocket framing, JSON/binary RPC protocol, audio uplink/downlink format, playback status reporting, `ubus` TTS/player/shell hooks, and `-switch` multi-server switching (`apps/chat` + `pkg/music`, `apps/gemini`).
2. `https://github.com/dudulabubu/lx06-xiaomi-doubao`
   - Inspect `xiaoai-plus/` & `docs/LX06_AUDIO_ANALYSIS.md`:
     - Native `48000 Hz / 8ch / S32_LE` capture (`ch0..ch5` 6 physical mics at `R = 3.50 cm` 60-deg ring; `ch7` real PA loopback reference, fixing the `ch3` bug).
     - 31-tap Kaiser low-pass FIR 3:1 float downsampler (`48k -> 16k`) + `s32_shift` gain sensitivity (`14`/`13`/`12` for children & far-field) + 50Hz/80Hz HPF.
     - 12-direction (30-deg step) fractional-delay beamformer: speaker DOA DSB in quiet rooms (+7.8 dB, no 3.5 kHz comb null) + automatic anti-TV cardioid spatial null steering when directional noise persists >= 2.5s.
     - Multi-tap linear `SubbandAec` using `ch7` reference during playback (enables mid-playback wake-word barge-in).
     - `KwsAgc` 10ms lookahead peak limiter + 20ms fast compression + `tanh` soft knee (zero first-syllable clipping) + adaptive speech AGC.
     - Native "小爱同学" dual-wake coexistence via `/tmp/log/messages` (~80ms stop playback, restore `ubus` LED ring, yield control, re-arm after 2s) and Volcengine Doubao O2 realtime voice protocol +联网搜索 (`websearch`).

---

## 3. Core Architecture & Milestones

### Phase 1: Workspace Scaffold, Reference Analysis & Exact Protocol/Model Audit
- Clone both reference repos into `.refs/open-xiaoai` and `.refs/lx06-xiaomi-doubao` (add `.refs/` to `.gitignore`).
- Audit the exact Zipformer KWS ONNX graph structure (`encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx`, `decoder`, `joiner`) and document every operator, tensor shape, quantization scheme, and streaming cache state.
- Set up `build.zig` for Zig `0.17.1` supporting:
  - Host native unit tests (`zig build test`)
  - Primary cross-build (`zig build -Dtarget=aarch64-linux-musl -Dcpu=cortex_a53 -Doptimize=ReleaseSmall`)
  - Fallback 32-bit cross-build (`zig build -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 -Doptimize=ReleaseSmall`)

### Phase 2: Offline Model Packer (`tools/export_kws_weights.py`) & Pure Zig Zipformer KWS (`src/kws/`)
- Build `tools/export_kws_weights.py`:
  - Strips ONNX/Protobuf metadata, packs all weights/scales/zero-points with 64-byte alignment into a flat binary file + compressed `.zst`/`.lz4` bundle, and generates `src/kws/model_meta.zig`.
  - Exports layer-by-layer golden test vectors (input PCM -> Fbank -> Encoder states -> Decoder -> Joiner logits) from Python `onnxruntime`.
- Implement pure Zig zero-allocation streaming inference (`src/kws/`):
  - `fbank.zig`: 16kHz 25ms/10ms Povey window, pre-emphasis, 512-pt real FFT, 80-dim Kaldi mel filterbank.
  - `simd_kernels.zig`: `@Vector` SIMD + AArch64 ASIMD (`aarch64`) / ARMv7 NEON (`arm`) tiled `int8` GEMM, `DepthwiseConv1d`, `BiasNorm`, `SwooshL`/`SwooshR`, `Softmax`, and multi-scale downsample/upsample.
  - `zipformer.zig`: Explicit pre-allocated `StreamingState` struct holding all `chunk-16, left-64` attention KV & conv caches across frames.
  - `decoder.zig`: Streaming RNN-T greedy/compact-beam decoder + Aho-Corasick phoneme prefix trie supporting multi-variant keyword files (standard Mandarin, child soft/neutral tones, elderly slow/dialect-tolerant 8-phoneme variants, and exit phrases).
- Verify against Python ORT golden vectors in `zig build test` (max numerical drift bounded and wake score parity confirmed).

### Phase 3: LX06 6-Mic Acoustic DSP Pipeline (`src/audio/`)
- Port and SIMD-accelerate in Zig:
  - `capture.zig`: Async `arecord` pipe reader (1MB pipe buffer, lock-free/ring buffer, `48kHz/8ch/S32_LE`, configurable `s32_shift` for child/elderly voice boost).
  - `resample.zig`: 31-tap Kaiser FIR 3:1 float decimation + DC/80Hz HPF.
  - `beamformer.zig`: LX06 `R = 3.50 cm` 6-mic 12-direction fractional-delay DSB + >= 2.5s sustained TV-noise detector & cardioid null beamformer.
  - `aec_agc.zig`: Linear multi-tap `SubbandAec` (`ch7` loopback), `KwsAgc` lookahead soft-knee limiter, adaptive voice AGC, and playback `tanh` soft limiter (`playback_gain` up to 2.60 without clipping).
- Unit test DSP modules against synthetic/reference multi-channel signals (DOA steering gain, TV-angle null depth, AEC cancellation dB, zero first-word clipping).

### Phase 4: Unified Multi-Backend Client & LX06 System Integration (`src/client/`, `src/system/`)
- `system/lx06.zig`:
  - `aplay` streaming PCM playback queue (512+ chunks for long stories), `ubus call led` 3-state ring control, volume +/- sync, and `/tmp/log/messages` watcher for ~80ms native "小爱同学" preemption & coexistence.
- `client/open_xiaoai.zig`:
  - Full compatibility with `cxjava/open-xiaoai` WebSocket protocol (`apps/chat` + `pkg/music`, `apps/gemini`) and `-switch` multi-endpoint dynamic switching.
- `client/doubao_o2.zig`:
  - Direct Volcengine Doubao O2/V3 realtime speech WebSocket/TLS client (using Zig stdlib TLS/crypto, zero OpenSSL bloat),联网搜索 support, smart dual-mode wake (continuous query vs "在呢" prompt), and mid-playback barge-in.
- `client/router.zig`:
  - Unified session state machine allowing seamless mode switching (e.g., wake word A or switch command -> `open-xiaoai` Chat/Music/Gemini server; wake word B or default -> Doubao O2 realtime voice; native "小爱同学" -> native firmware).

### Phase 5: Packaging, Size Audit & Deployment Scripts
- Produce `scripts/build_release.sh` and `scripts/init_lx06.sh` supporting direct `/data` installation (decompressing weights to `/tmp` on boot without needing any LAN HTTP server).
- Enforce binary size check (`aarch64-linux-musl` stripped binary <= 500 KB, total `/data` package <= 4 MB).
