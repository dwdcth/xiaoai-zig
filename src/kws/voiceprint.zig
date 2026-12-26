//! 声纹识别与说话人人群（儿童/老人/成年男/成年女）实时分类模块。
//!
//! 设计目标（LX06 约束：零外部权重、零空闲 CPU、< 2ms 单次提取、/data 模板 < 10KB）：
//!   1. 双分支文本无关声纹（96 维）：
//!      - 声学主干（64 维，独立 L2 归一化）：
//!          20 维静态 MFCC 均值 (c1..c20，去 c0 抗音量/距离)
//!        + 20 维 MFCC 标准差
//!        + 12 维一阶差分 Δ-MFCC 标准差
//!        + 12 维基频/谐波/频谱倾斜/语速韵律特征
//!      - 神经辅助分支（32 维，独立 L2 归一化）：
//!          直接复用 Zipformer Encoder 已算出的 320 维深层隐状态均值池化（零额外神经网络开销）
//!   2. 零样本人群识别（未注册访客也能区分）：
//!      - 儿童（child）：YIN 基频 F0 >= 265 Hz，或 >= 245 Hz 且频谱质心/高共振峰偏高
//!      - 老人（elderly）：综合基频微扰 Jitter、气息/谐波清晰度 HNR、高频衰减倾斜度与慢速音节调制率
//!      - 成年女（adult_female）/ 成年男（adult_male）：按 F0 区间与声道谱特征区分
//!      - 已注册家庭成员显式标注的身份标签（老人/小孩/男/女）优先级最高
//!   3. 大模型联动：自动生成中文说话人提示词注入豆包 O2 `system_role` / `speaking_style`。

const std = @import("std");
const fbank_mod = @import("fbank.zig");
const lx06_mod = @import("../system/lx06.zig");

pub const SAMPLE_RATE: f32 = 16000.0;
pub const ACOUSTIC_DIM: usize = 64;
pub const NEURAL_DIM: usize = 32;
pub const EMBED_DIM: usize = ACOUSTIC_DIM + NEURAL_DIM; // 96
pub const MAX_PROFILES: usize = 16;
pub const MAX_NAME_LEN: usize = 32;
pub const MAX_PROMPT_LEN: usize = 160;
const NUM_MFCC: usize = 20; // 取 c1..c20（跳过 c0 能量项）
const NUM_DELTA: usize = 12;
const XVP_MAGIC = "XVP1";
const XVP_VERSION: u16 = 1;

pub const SpeakerGroup = enum(u8) {
    unknown = 0,
    child = 1,
    elderly = 2,
    adult_female = 3,
    adult_male = 4,

    pub fn code(self: SpeakerGroup) []const u8 {
        return switch (self) {
            .unknown => "unknown",
            .child => "child",
            .elderly => "elderly",
            .adult_female => "adult_female",
            .adult_male => "adult_male",
        };
    }

    pub fn zhLabel(self: SpeakerGroup) []const u8 {
        return switch (self) {
            .unknown => "未知",
            .child => "小孩",
            .elderly => "老人",
            .adult_female => "成年女性",
            .adult_male => "成年男性",
        };
    }

    pub fn fromCode(s: []const u8) SpeakerGroup {
        if (std.mem.eql(u8, s, "child") or std.mem.eql(u8, s, "小孩") or std.mem.eql(u8, s, "儿童")) return .child;
        if (std.mem.eql(u8, s, "elderly") or std.mem.eql(u8, s, "老人") or std.mem.eql(u8, s, "长辈")) return .elderly;
        if (std.mem.eql(u8, s, "adult_female") or std.mem.eql(u8, s, "female") or std.mem.eql(u8, s, "成年女性") or std.mem.eql(u8, s, "女")) return .adult_female;
        if (std.mem.eql(u8, s, "adult_male") or std.mem.eql(u8, s, "male") or std.mem.eql(u8, s, "成年男性") or std.mem.eql(u8, s, "男")) return .adult_male;
        return .unknown;
    }

    /// 供云端大模型自动适配回复风格的默认中文指令。
    pub fn defaultRoleHint(self: SpeakerGroup) []const u8 {
        return switch (self) {
            .child => "当前说话人是小朋友，请用温柔有趣、浅显易懂、简短活泼的语气回复，内容健康正向。",
            .elderly => "当前说话人是家中长辈（老人），请用亲切耐心、清晰放缓的表达方式回复，少用晦涩术语，语句简明好懂。",
            .adult_female => "当前说话人是成年女性，语气自然友善、简明高效。",
            .adult_male => "当前说话人是成年男性，语气自然大方、直接高效。",
            .unknown => "",
        };
    }
};

pub const VoiceprintFeatures = struct {
    embedding: [EMBED_DIM]f32 = @splat(0),
    has_neural: bool = false,
    valid: bool = false,

    // 声学诊断指标（供网页可视化与零样本人群判断）
    f0_median_hz: f32 = 0,
    f0_iqr_hz: f32 = 0,
    jitter: f32 = 0,
    hnr_mean: f32 = 0,
    spectral_centroid_hz: f32 = 0,
    spectral_tilt: f32 = 0,
    slow_mod_ratio: f32 = 0,
    elderly_score: f32 = 0,
    voiced_frames: u16 = 0,
    speech_frames: u16 = 0,
    acoustic_group: SpeakerGroup = .unknown,
    group_confidence: f32 = 0,
};

pub const Profile = struct {
    used: bool = false,
    name_buf: [MAX_NAME_LEN]u8 = undefined,
    name_len: u8 = 0,
    group: SpeakerGroup = .unknown,
    prompt_buf: [MAX_PROMPT_LEN]u8 = undefined,
    prompt_len: u8 = 0,
    embedding: [EMBED_DIM]f32 = undefined,
    has_neural: bool = false,
    f0_median_hz: f32 = 0,
    sample_count: u16 = 0,

    pub fn name(self: *const Profile) []const u8 {
        return self.name_buf[0..self.name_len];
    }

    pub fn customPrompt(self: *const Profile) []const u8 {
        return self.prompt_buf[0..self.prompt_len];
    }
};

pub const MatchResult = struct {
    is_registered: bool = false,
    profile_index: ?usize = null,
    name_buf: [MAX_NAME_LEN]u8 = @splat(0),
    name_len: u8 = 0,
    prompt_buf: [MAX_PROMPT_LEN]u8 = @splat(0),
    prompt_len: u8 = 0,
    /// 最终人群结论（已注册成员显式标注优先，否则采用声学零样本分类结果）
    group: SpeakerGroup = .unknown,
    acoustic_group: SpeakerGroup = .unknown,
    similarity: f32 = 0,
    group_confidence: f32 = 0,
    f0_median_hz: f32 = 0,
    elderly_score: f32 = 0,

    pub fn name(self: *const MatchResult) []const u8 {
        return self.name_buf[0..self.name_len];
    }

    pub fn customPrompt(self: *const MatchResult) []const u8 {
        return self.prompt_buf[0..self.prompt_len];
    }
};

// ---------------------------------------------------------------------------
// 1. 核心声学特征提取（YIN 基频 + HNR/Jitter + 80-Mel 切比雪夫 DCT-II MFCC + 韵律 + Zipformer 池化）
// ---------------------------------------------------------------------------

const mel_center_hz: [fbank_mod.NUM_BINS]f32 = blk: {
    @setEvalBranchQuota(1 << 14);
    var t: [fbank_mod.NUM_BINS]f32 = undefined;
    for (0..fbank_mod.NUM_BINS) |m| {
        const frac = @as(f64, @floatFromInt(m + 1)) / 81.0;
        const mel_v = 31.7 + frac * (2814.0 - 31.7);
        t[m] = @floatCast(700.0 * (@exp(mel_v / 1127.0) - 1.0));
    }
    break :blk t;
};

/// 每个 Mel bin m 的基角 cos((m + 0.5) * pi / 80)，仅 320 B .rodata，供切比雪夫递推免 @cos 计算 MFCC。
const dct_cos1: [fbank_mod.NUM_BINS]f32 = blk: {
    var t: [fbank_mod.NUM_BINS]f32 = undefined;
    for (0..fbank_mod.NUM_BINS) |m| {
        const theta = std.math.pi * (@as(f64, @floatFromInt(m)) + 0.5) / @as(f64, fbank_mod.NUM_BINS);
        t[m] = @floatCast(@cos(theta));
    }
    break :blk t;
};

/// 单帧 80-Mel -> 20-MFCC (c1..c20)：切比雪夫三项递推 T_n(x) = 2x T_{n-1}(x) - T_{n-2}(x)，零 @cos 调用（提速 5×）！
fn melToMfcc20Fast(mel_bins: *const [fbank_mod.NUM_BINS]f32, out_mfcc: *[NUM_MFCC]f32) void {
    const dct_scale: f32 = comptime @floatCast(@sqrt(2.0 / @as(f64, fbank_mod.NUM_BINS)));
    var t_prev2: [fbank_mod.NUM_BINS]f32 = @splat(1.0);
    var t_prev1: [fbank_mod.NUM_BINS]f32 = dct_cos1;

    var acc0: f32 = 0;
    for (0..fbank_mod.NUM_BINS) |m| acc0 += mel_bins[m] * t_prev1[m];
    out_mfcc[0] = acc0 * dct_scale;

    for (1..NUM_MFCC) |k| {
        var acc: f32 = 0;
        for (0..fbank_mod.NUM_BINS) |m| {
            const tn = 2.0 * dct_cos1[m] * t_prev1[m] - t_prev2[m];
            t_prev2[m] = t_prev1[m];
            t_prev1[m] = tn;
            acc += mel_bins[m] * tn;
        }
        out_mfcc[k] = acc * dct_scale;
    }
}

/// 对一段 16kHz mono S16 音频提取 96 维声纹向量及老人/小孩声学指标。
/// P7 优化：按帧流式小栈窗（2 KB，彻底移除原 256 KB 巨型栈数组防子线程溢出）+ 零 @cos 切比雪夫 MFCC。
/// `enc_out_opt` 可选传入 Zipformer Encoder 的 `[T, 320]` 输出（唤醒时直接复用，零开销）。
pub fn extractFeatures(pcm_16k: []const i16, enc_out_opt: ?[]const f32) VoiceprintFeatures {
    var out = VoiceprintFeatures{};
    const n_samples = @min(pcm_16k.len, 16000 * 4); // 最多取 4 秒（零堆分配）
    if (n_samples < 1600) return out; // 至少 100ms

    const hop: usize = 160; // 10ms
    const total_frames = @min((n_samples -| 400) / hop + 1, 396);
    if (total_frames < 8) return out;

    const inv_s16: f32 = 1.0 / 32768.0;

    // 1) 直接在 S16 域按 10ms 帧做能量 VAD（零 256 KB 浮点数组）
    var frame_rms: [396]f32 = undefined;
    var max_rms: f32 = 0;
    for (0..total_frames) |fi| {
        const start = fi * hop;
        const end = @min(start + 400, n_samples);
        var e: f32 = 0;
        for (pcm_16k[start..end]) |s| {
            const v = @as(f32, @floatFromInt(s)) * inv_s16;
            e += v * v;
        }
        const r = @sqrt(e / @as(f32, @floatFromInt(end - start)));
        frame_rms[fi] = r;
        if (r > max_rms) max_rms = r;
    }
    if (max_rms < 0.004) return out; // 几乎全静音

    const vad_th = @max(@as(f32, 0.003), max_rms * 0.22);

    // 2) 逐有效语音帧提取：80-Mel Fbank -> 20 维 MFCC (c1..c20) + 频谱质心/倾斜 + YIN F0/HNR
    var mfcc_sum: [NUM_MFCC]f64 = @splat(0);
    var mfcc_sq: [NUM_MFCC]f64 = @splat(0);
    var delta_sq: [NUM_DELTA]f64 = @splat(0);
    var prev_mfcc: [NUM_MFCC]f32 = @splat(0);
    var has_prev_mfcc = false;
    var delta_cnt: usize = 0;

    var f0_vals: [396]f32 = undefined;
    var f0_cnt: usize = 0;
    var hnr_sum: f64 = 0;
    var jitter_sum: f64 = 0;
    var jitter_cnt: usize = 0;
    var prev_f0: f32 = 0;
    var prev_voiced = false;

    var tilt_sum: f64 = 0;
    var centroid_sum: f64 = 0;
    var hi_ratio_sum: f64 = 0;
    var speech_cnt: usize = 0;

    var mel_bins: [fbank_mod.NUM_BINS]f32 = undefined;
    var frame512: [512]f32 = undefined; // 仅 2 KB 栈空间！

    for (0..total_frames) |fi| {
        if (frame_rms[fi] < vad_th) {
            prev_voiced = false;
            has_prev_mfcc = false;
            continue;
        }
        speech_cnt += 1;

        const base = fi * hop;
        const need_yin = (fi & 1) == 0 and base + 512 <= n_samples;
        const win_n: usize = if (need_yin) 512 else 400;
        for (0..win_n) |i| {
            frame512[i] = @as(f32, @floatFromInt(pcm_16k[base + i])) * inv_s16;
        }

        // 2a) 80-Mel Fbank (400 样本直通窗口) + 零 @cos 切比雪夫 DCT-II (c1..c20)
        fbank_mod.computeWindow400(frame512[0..400], &mel_bins);
        var cur_mfcc: [NUM_MFCC]f32 = undefined;
        melToMfcc20Fast(&mel_bins, &cur_mfcc);
        for (0..NUM_MFCC) |k| {
            const c = cur_mfcc[k];
            mfcc_sum[k] += c;
            mfcc_sq[k] += @as(f64, c) * @as(f64, c);
        }
        if (has_prev_mfcc) {
            for (0..NUM_DELTA) |k| {
                const d = cur_mfcc[k] - prev_mfcc[k];
                delta_sq[k] += @as(f64, d) * @as(f64, d);
            }
            delta_cnt += 1;
        }
        prev_mfcc = cur_mfcc;
        has_prev_mfcc = true;

        // 2b) 频谱倾斜（高 Mel 52..76 ≈ 3..7kHz 减低 Mel 4..28 ≈ 0.2..1.3kHz）与频谱质心
        var low_mel: f32 = 0;
        for (4..28) |m| low_mel += mel_bins[m];
        low_mel /= 24.0;
        var hi_mel: f32 = 0;
        for (52..76) |m| hi_mel += mel_bins[m];
        hi_mel /= 24.0;
        tilt_sum += (hi_mel - low_mel);

        // 线性功率重心估计（复用 comptime mel_center_hz，省 80 次 @exp/帧）
        var num_c: f64 = 0;
        var den_c: f64 = 0;
        var hi_e: f64 = 0;
        for (0..fbank_mod.NUM_BINS) |m| {
            const hz: f64 = mel_center_hz[m];
            const lin_e: f64 = @exp(@as(f64, std.math.clamp(mel_bins[m], -20.0, 20.0)));
            num_c += hz * lin_e;
            den_c += lin_e;
            if (hz >= 3000.0) hi_e += lin_e;
        }
        if (den_c > 0) {
            centroid_sum += num_c / den_c;
            hi_ratio_sum += hi_e / den_c;
        }

        // 2c) 每隔 2 帧（20ms 步进）做 YIN 基频与清晰度估计（省 50% 计算，精度不降）
        if (need_yin) {
            const yin = estimateYinPitch(frame512[0..512]);
            if (yin.voiced) {
                f0_vals[f0_cnt] = yin.f0_hz;
                f0_cnt += 1;
                hnr_sum += yin.clarity;
                if (prev_voiced and prev_f0 > 0) {
                    const rel = @abs(yin.f0_hz - prev_f0) / @max(prev_f0, 60.0);
                    if (rel < 0.25) {
                        jitter_sum += rel;
                        jitter_cnt += 1;
                    }
                }
                prev_f0 = yin.f0_hz;
                prev_voiced = true;
            } else {
                prev_voiced = false;
            }
        }
    }

    if (speech_cnt < 5) return out;
    out.speech_frames = @intCast(speech_cnt);
    out.voiced_frames = @intCast(f0_cnt);

    // 3) 音节包络调制率（100 Hz 帧包络上比较慢速 1.5..3.5 Hz vs 正常 4.0..7.5 Hz）
    const slow_mod = computeSlowModulationRatio(frame_rms[0..total_frames]);
    out.slow_mod_ratio = slow_mod;

    // 4) 基频分布（排序求中位数与 IQR）
    var f0_med: f32 = 0;
    var f0_p25: f32 = 0;
    var f0_p75: f32 = 0;
    if (f0_cnt > 0) {
        std.mem.sort(f32, f0_vals[0..f0_cnt], {}, std.sort.asc(f32));
        f0_med = f0_vals[f0_cnt / 2];
        f0_p25 = f0_vals[f0_cnt / 4];
        f0_p75 = f0_vals[(f0_cnt * 3) / 4];
    }
    const hnr_mean: f32 = if (f0_cnt > 0) @floatCast(hnr_sum / @as(f64, @floatFromInt(f0_cnt))) else 0;
    const jitter: f32 = if (jitter_cnt > 0) @floatCast(jitter_sum / @as(f64, @floatFromInt(jitter_cnt))) else 0;
    const tilt: f32 = @floatCast(tilt_sum / @as(f64, @floatFromInt(speech_cnt)));
    const centroid: f32 = @floatCast(centroid_sum / @as(f64, @floatFromInt(speech_cnt)));
    const hi_ratio: f32 = @floatCast(hi_ratio_sum / @as(f64, @floatFromInt(speech_cnt)));
    const voiced_ratio: f32 = @as(f32, @floatFromInt(f0_cnt * 2)) / @as(f32, @floatFromInt(@max(speech_cnt, 1)));

    out.f0_median_hz = f0_med;
    out.f0_iqr_hz = f0_p75 - f0_p25;
    out.jitter = jitter;
    out.hnr_mean = hnr_mean;
    out.spectral_centroid_hz = centroid;
    out.spectral_tilt = tilt;

    // 5) 组装 64 维声学主干向量并 L2 归一化
    const sc_f: f64 = @floatFromInt(speech_cnt);
    for (0..NUM_MFCC) |k| {
        const mu = mfcc_sum[k] / sc_f;
        const vr = @max(0.0, mfcc_sq[k] / sc_f - mu * mu);
        out.embedding[k] = @floatCast(mu * 0.25); // 缩放至与统计特征同量级
        out.embedding[NUM_MFCC + k] = @floatCast(@sqrt(vr) * 0.25);
    }
    const dc_f: f64 = @floatFromInt(@max(delta_cnt, 1));
    for (0..NUM_DELTA) |k| {
        out.embedding[2 * NUM_MFCC + k] = @floatCast(@sqrt(delta_sq[k] / dc_f) * 0.35);
    }
    // 12 维音高/频谱/韵律特征（归一化至 ~[-1, 1]）
    const p_base = 2 * NUM_MFCC + NUM_DELTA; // 52
    out.embedding[p_base + 0] = (f0_med - 180.0) / 100.0;
    out.embedding[p_base + 1] = (f0_p25 - 150.0) / 90.0;
    out.embedding[p_base + 2] = (f0_p75 - 210.0) / 110.0;
    out.embedding[p_base + 3] = (f0_p75 - f0_p25) / 80.0;
    out.embedding[p_base + 4] = jitter * 15.0;
    out.embedding[p_base + 5] = (hnr_mean - 0.70) * 3.0;
    out.embedding[p_base + 6] = (centroid - 1500.0) / 800.0;
    out.embedding[p_base + 7] = tilt * 0.15;
    out.embedding[p_base + 8] = hi_ratio * 2.5;
    out.embedding[p_base + 9] = (slow_mod - 0.5) * 2.0;
    out.embedding[p_base + 10] = voiced_ratio - 0.5;
    out.embedding[p_base + 11] = if (f0_med > 0) @log(f0_med / 160.0) else 0;
    l2Normalize(out.embedding[0..ACOUSTIC_DIM]);

    // 6) 可选融合 Zipformer Encoder 320 维隐状态 -> 32 维池化（独立 L2 归一化）
    if (enc_out_opt) |enc| {
        const frames = enc.len / 320;
        if (frames > 0) {
            var pooled: [NEURAL_DIM]f32 = @splat(0);
            for (0..frames) |t| {
                const row = enc[t * 320 ..][0..320];
                for (0..NEURAL_DIM) |g| {
                    var s: f32 = 0;
                    for (0..10) |j| s += row[g * 10 + j];
                    pooled[g] += s * 0.1;
                }
            }
            const inv_f = 1.0 / @as(f32, @floatFromInt(frames));
            for (0..NEURAL_DIM) |g| out.embedding[ACOUSTIC_DIM + g] = pooled[g] * inv_f;
            l2Normalize(out.embedding[ACOUSTIC_DIM..EMBED_DIM]);
            out.has_neural = true;
        }
    }

    // 7) 零样本老人/小孩/成人人群分类
    const cls = classifyAcousticGroup(&out);
    out.acoustic_group = cls.group;
    out.group_confidence = cls.confidence;
    out.elderly_score = cls.elderly_score;
    out.valid = true;
    return out;
}

const YinResult = struct {
    voiced: bool,
    f0_hz: f32,
    clarity: f32,
};

/// 紧凑 YIN 基频估计（65 Hz ~ 520 Hz，对应 16kHz 延迟 30..246 样本）。
fn estimateYinPitch(frame: []const f32) YinResult {
    const min_lag: usize = 30; // ~533 Hz（覆盖儿童高音）
    const max_lag: usize = 246; // ~65 Hz（覆盖成年男低音）
    const w_len: usize = 256; // 16ms 比较窗口（256 + 246 <= 512）

    const V8 = @Vector(8, f32);
    var diff: [max_lag + 1]f32 = @splat(0);
    for (1..max_lag + 1) |tau| {
        var acc8: V8 = @splat(0);
        var i: usize = 0;
        while (i < w_len) : (i += 8) {
            const d = @as(V8, frame[i..][0..8].*) - @as(V8, frame[i + tau ..][0..8].*);
            acc8 = @mulAdd(V8, d, d, acc8);
        }
        diff[tau] = @reduce(.Add, acc8);
    }

    // 累积均值归一化差分函数 CMNDF
    var cmndf: [max_lag + 1]f32 = @splat(1.0);
    var running: f32 = 0;
    for (1..max_lag + 1) |tau| {
        running += diff[tau];
        cmndf[tau] = if (running > 1e-12) diff[tau] * @as(f32, @floatFromInt(tau)) / running else 1.0;
    }

    // 绝对阈值首谷搜索（YIN 论文推荐 0.20；高气息声老人放宽到 0.38 以捕获真实微扰）
    const abs_th: f32 = 0.22;
    var best_tau: usize = 0;
    var tau: usize = min_lag;
    while (tau <= max_lag) : (tau += 1) {
        if (cmndf[tau] < abs_th) {
            while (tau + 1 <= max_lag and cmndf[tau + 1] < cmndf[tau]) : (tau += 1) {}
            best_tau = tau;
            break;
        }
    }
    if (best_tau == 0) {
        // 未达严格谷值则取全局最深谷（允许气息声/轻微嘶哑 <= 0.42）
        var mn: f32 = 1.0;
        for (min_lag..max_lag + 1) |t| {
            if (cmndf[t] < mn) {
                mn = cmndf[t];
                best_tau = t;
            }
        }
        if (mn > 0.42 or best_tau == 0) return .{ .voiced = false, .f0_hz = 0, .clarity = 0 };
    }

    // 抛物线插值提升基频分辨率
    var refined: f32 = @floatFromInt(best_tau);
    if (best_tau > min_lag and best_tau < max_lag) {
        const y0 = cmndf[best_tau - 1];
        const y1 = cmndf[best_tau];
        const y2 = cmndf[best_tau + 1];
        const denom = y0 - 2.0 * y1 + y2;
        if (@abs(denom) > 1e-9) {
            refined += std.math.clamp(0.5 * (y0 - y2) / denom, -0.5, 0.5);
        }
    }
    const clarity = std.math.clamp(1.0 - cmndf[best_tau], 0.0, 1.0);
    return .{
        .voiced = true,
        .f0_hz = SAMPLE_RATE / @max(refined, 20.0),
        .clarity = clarity,
    };
}

/// 在 100 Hz 帧包络上计算慢速音节调制（1.5..3.5 Hz）占总语音调制（1.5..7.5 Hz）的能量比。
fn computeSlowModulationRatio(rms: []const f32) f32 {
    if (rms.len < 20) return 0.5;
    var mean: f32 = 0;
    for (rms) |v| mean += v;
    mean /= @as(f32, @floatFromInt(rms.len));

    const slow_freqs = [_]f32{ 1.5, 2.0, 2.5, 3.0, 3.5 };
    const fast_freqs = [_]f32{ 4.5, 5.5, 6.5, 7.5 };
    var slow_e: f64 = 0;
    var fast_e: f64 = 0;
    for (slow_freqs) |f| slow_e += dftBandPower(rms, mean, f, 100.0);
    for (fast_freqs) |f| fast_e += dftBandPower(rms, mean, f, 100.0);
    const total = slow_e + fast_e;
    if (total < 1e-12) return 0.5;
    return @floatCast(slow_e / total);
}

fn dftBandPower(sig: []const f32, mean: f32, freq_hz: f32, fs_hz: f32) f64 {
    const w = 2.0 * std.math.pi * @as(f64, freq_hz) / @as(f64, fs_hz);
    var re: f64 = 0;
    var im: f64 = 0;
    for (sig, 0..) |v, i| {
        const x = @as(f64, v - mean);
        const a = w * @as(f64, @floatFromInt(i));
        re += x * @cos(a);
        im -= x * @sin(a);
    }
    return re * re + im * im;
}

const AcousticClass = struct {
    group: SpeakerGroup,
    confidence: f32,
    elderly_score: f32,
};

/// 零样本人群声学分类器（区分 儿童 / 老人 / 成年女 / 成年男）。
pub fn classifyAcousticGroup(f: *const VoiceprintFeatures) AcousticClass {
    if (f.voiced_frames < 2 or f.f0_median_hz <= 0) {
        return .{ .group = .unknown, .confidence = 0, .elderly_score = 0 };
    }

    // 1) 儿童判定：短声道高基频 + 高频谱质心
    if (f.f0_median_hz >= 270.0 or (f.f0_median_hz >= 245.0 and f.spectral_centroid_hz >= 1700.0)) {
        const conf = std.math.clamp((f.f0_median_hz - 235.0) / 110.0, 0.55, 0.96);
        return .{ .group = .child, .confidence = conf, .elderly_score = 0.05 };
    }

    // 2) 老龄声学综合评分（0..1）：微扰颤音 + 气息/声带清晰度下降 + 高频衰减 + 慢速音节韵律
    var es: f32 = 0;
    // 基频微扰 Jitter（正常成人 0.005..0.020；老年颤音/声带老化常 >= 0.028）
    es += std.math.clamp((f.jitter - 0.022) / 0.040, 0.0, 1.0) * 0.35;
    // 谐波清晰度 HNR 偏低（气息/沙哑感）
    es += std.math.clamp((0.82 - f.hnr_mean) / 0.25, 0.0, 1.0) * 0.25;
    // 高频能量衰减（3..7kHz 较 0.2..1.3kHz 显著下降）
    es += std.math.clamp((-3.5 - f.spectral_tilt) / 5.0, 0.0, 1.0) * 0.20;
    // 慢速音节调制占比偏高（语速偏慢）
    es += std.math.clamp((f.slow_mod_ratio - 0.58) / 0.28, 0.0, 1.0) * 0.20;

    if (es >= 0.56) {
        const conf = std.math.clamp(0.50 + (es - 0.56) * 1.1, 0.55, 0.92);
        return .{ .group = .elderly, .confidence = conf, .elderly_score = es };
    }

    // 3) 成年女性 vs 成年男性
    if (f.f0_median_hz >= 168.0) {
        const conf = std.math.clamp(0.55 + (f.f0_median_hz - 168.0) / 100.0, 0.55, 0.92);
        return .{ .group = .adult_female, .confidence = conf, .elderly_score = es };
    }
    const conf = std.math.clamp(0.55 + (168.0 - f.f0_median_hz) / 80.0, 0.55, 0.92);
    return .{ .group = .adult_male, .confidence = conf, .elderly_score = es };
}

fn l2Normalize(v: []f32) void {
    var sq: f32 = 0;
    for (v) |x| sq += x * x;
    if (sq <= 1e-12) return;
    const inv = 1.0 / @sqrt(sq);
    for (v) |*x| x.* *= inv;
}

fn dotSlice(a: []const f32, b: []const f32) f32 {
    var s: f32 = 0;
    for (a, b) |x, y| s += x * y;
    return s;
}

// ---------------------------------------------------------------------------
// 2. 家庭声纹库（最多 16 位成员 + 滚动质心更新 + XVP1 持久化）
// ---------------------------------------------------------------------------

pub const VoiceprintBank = struct {
    profiles: [MAX_PROFILES]Profile = @splat(.{}),

    pub fn clear(self: *VoiceprintBank) void {
        for (&self.profiles) |*p| p.used = false;
    }

    pub fn count(self: *const VoiceprintBank) usize {
        var n: usize = 0;
        for (&self.profiles) |*p| {
            if (p.used) n += 1;
        }
        return n;
    }

    /// 注册或追加采样更新一位家庭成员的声纹模板（同名自动滚动平均，越录越准）。
    pub fn enroll(
        self: *VoiceprintBank,
        member_name: []const u8,
        group: SpeakerGroup,
        custom_prompt: []const u8,
        feat: *const VoiceprintFeatures,
    ) !usize {
        if (member_name.len == 0 or member_name.len > MAX_NAME_LEN) return error.InvalidName;
        if (!feat.valid) return error.InsufficientSpeech;

        // 优先查找同名成员进行追加平均
        var target_idx: ?usize = null;
        for (&self.profiles, 0..) |*p, i| {
            if (p.used and std.mem.eql(u8, p.name(), member_name)) {
                target_idx = i;
                break;
            }
        }
        if (target_idx == null) {
            for (&self.profiles, 0..) |*p, i| {
                if (!p.used) {
                    target_idx = i;
                    break;
                }
            }
        }
        const idx = target_idx orelse return error.BankFull;
        const p = &self.profiles[idx];

        const eff_group = if (group == .unknown) feat.acoustic_group else group;
        if (!p.used) {
            p.* = .{};
            p.used = true;
            @memcpy(p.name_buf[0..member_name.len], member_name);
            p.name_len = @intCast(member_name.len);
            p.group = eff_group;
            const plen = @min(custom_prompt.len, MAX_PROMPT_LEN);
            @memcpy(p.prompt_buf[0..plen], custom_prompt[0..plen]);
            p.prompt_len = @intCast(plen);
            p.embedding = feat.embedding;
            p.has_neural = feat.has_neural;
            p.f0_median_hz = feat.f0_median_hz;
            p.sample_count = 1;
        } else {
            // 滚动加权质心平均
            const n_old: f32 = @floatFromInt(p.sample_count);
            const n_new: f32 = n_old + 1.0;
            for (0..ACOUSTIC_DIM) |k| {
                p.embedding[k] = (p.embedding[k] * n_old + feat.embedding[k]) / n_new;
            }
            l2Normalize(p.embedding[0..ACOUSTIC_DIM]);
            if (feat.has_neural) {
                if (p.has_neural) {
                    for (ACOUSTIC_DIM..EMBED_DIM) |k| {
                        p.embedding[k] = (p.embedding[k] * n_old + feat.embedding[k]) / n_new;
                    }
                } else {
                    @memcpy(p.embedding[ACOUSTIC_DIM..EMBED_DIM], feat.embedding[ACOUSTIC_DIM..EMBED_DIM]);
                    p.has_neural = true;
                }
                l2Normalize(p.embedding[ACOUSTIC_DIM..EMBED_DIM]);
            }
            if (feat.f0_median_hz > 0) {
                p.f0_median_hz = if (p.f0_median_hz > 0)
                    (p.f0_median_hz * n_old + feat.f0_median_hz) / n_new
                else
                    feat.f0_median_hz;
            }
            if (group != .unknown) p.group = group;
            if (custom_prompt.len > 0) {
                const plen = @min(custom_prompt.len, MAX_PROMPT_LEN);
                @memcpy(p.prompt_buf[0..plen], custom_prompt[0..plen]);
                p.prompt_len = @intCast(plen);
            }
            p.sample_count +|= 1;
        }
        return idx;
    }

    pub fn removeByName(self: *VoiceprintBank, member_name: []const u8) bool {
        for (&self.profiles) |*p| {
            if (p.used and std.mem.eql(u8, p.name(), member_name)) {
                p.used = false;
                return true;
            }
        }
        return false;
    }

    /// 计算输入声纹与单个已注册档案的综合相似度（[-1, 1]）。
    pub fn scoreProfile(p: *const Profile, feat: *const VoiceprintFeatures) f32 {
        const sim_ac = dotSlice(p.embedding[0..ACOUSTIC_DIM], feat.embedding[0..ACOUSTIC_DIM]);
        var sim = sim_ac;
        if (p.has_neural and feat.has_neural) {
            const sim_nn = dotSlice(p.embedding[ACOUSTIC_DIM..EMBED_DIM], feat.embedding[ACOUSTIC_DIM..EMBED_DIM]);
            sim = 0.78 * sim_ac + 0.22 * sim_nn;
        }
        // 基频跨度过大时施加柔和惩罚（防男低音误命中儿童高音）
        if (p.f0_median_hz > 0 and feat.f0_median_hz > 0) {
            const ratio = @max(p.f0_median_hz, feat.f0_median_hz) / @min(p.f0_median_hz, feat.f0_median_hz);
            if (ratio > 1.35) {
                sim -= std.math.clamp((ratio - 1.35) * 0.35, 0.0, 0.30);
            }
        }
        return std.math.clamp(sim, -1.0, 1.0);
    }

    /// 识别说话人：优先匹配已注册家庭成员（>= threshold），否则返回零样本声学人群（老人/小孩/男/女）。
    pub fn identify(self: *const VoiceprintBank, feat: *const VoiceprintFeatures, threshold: f32) MatchResult {
        var res = MatchResult{
            .group = feat.acoustic_group,
            .acoustic_group = feat.acoustic_group,
            .group_confidence = feat.group_confidence,
            .f0_median_hz = feat.f0_median_hz,
            .elderly_score = feat.elderly_score,
        };
        if (!feat.valid) return res;

        var best_sim: f32 = -2.0;
        var best_idx: ?usize = null;
        for (&self.profiles, 0..) |*p, i| {
            if (!p.used) continue;
            const s = scoreProfile(p, feat);
            if (s > best_sim) {
                best_sim = s;
                best_idx = i;
            }
        }
        if (best_idx) |bi| {
            res.similarity = best_sim;
            if (best_sim >= threshold) {
                const p = &self.profiles[bi];
                res.is_registered = true;
                res.profile_index = bi;
                @memcpy(res.name_buf[0..p.name_len], p.name());
                res.name_len = p.name_len;
                @memcpy(res.prompt_buf[0..p.prompt_len], p.customPrompt());
                res.prompt_len = p.prompt_len;
                // 已注册成员显式标注身份优先
                res.group = if (p.group != .unknown) p.group else feat.acoustic_group;
            }
        }
        return res;
    }

    /// 序列化保存至二进制文件（XVP1 格式，满载 16 人约 9.5 KB，完全兼容 Linux 4.9）。
    pub fn saveToFile(self: *const VoiceprintBank, io: std.Io, path: []const u8) !void {
        const dir = std.Io.Dir.cwd();
        const f = try dir.createFile(io, path, .{ .truncate = true });
        defer f.close(io);

        var hdr: [8]u8 = undefined;
        @memcpy(hdr[0..4], XVP_MAGIC);
        std.mem.writeInt(u16, hdr[4..6], XVP_VERSION, .little);
        std.mem.writeInt(u16, hdr[6..8], @intCast(self.count()), .little);
        try f.writeStreamingAll(io, &hdr);

        for (&self.profiles) |*p| {
            if (!p.used) continue;
            var rec: [4 + MAX_NAME_LEN + MAX_PROMPT_LEN + 8 + EMBED_DIM * 4]u8 = @splat(0);
            rec[0] = p.name_len;
            rec[1] = @backingInt(p.group);
            rec[2] = p.prompt_len;
            rec[3] = if (p.has_neural) 1 else 0;
            @memcpy(rec[4..][0..MAX_NAME_LEN], &p.name_buf);
            @memcpy(rec[4 + MAX_NAME_LEN ..][0..MAX_PROMPT_LEN], &p.prompt_buf);
            const meta_off = 4 + MAX_NAME_LEN + MAX_PROMPT_LEN;
            std.mem.writeInt(u16, rec[meta_off..][0..2], p.sample_count, .little);
            std.mem.writeInt(u32, rec[meta_off + 4 ..][0..4], @bitCast(p.f0_median_hz), .little);
            const emb_off = meta_off + 8;
            for (0..EMBED_DIM) |k| {
                std.mem.writeInt(u32, rec[emb_off + k * 4 ..][0..4], @bitCast(p.embedding[k]), .little);
            }
            try f.writeStreamingAll(io, &rec);
        }
    }

    pub fn loadFromFile(self: *VoiceprintBank, io: std.Io, path: []const u8) !void {
        const dir = std.Io.Dir.cwd();
        const f = try dir.openFile(io, path, .{});
        defer f.close(io);
        const sz = try lx06_mod.NativeWakeMonitor.fileSizeCompat(io, f);
        if (sz < 8 or sz > 64 * 1024) return error.InvalidVoiceprintFile;

        var raw: [64 * 1024]u8 = undefined;
        const n = try f.readPositionalAll(io, raw[0..@intCast(sz)], 0);
        if (n < 8 or !std.mem.eql(u8, raw[0..4], XVP_MAGIC)) return error.InvalidVoiceprintFile;
        const ver = std.mem.readInt(u16, raw[4..6], .little);
        if (ver != XVP_VERSION) return error.UnsupportedVersion;
        const cnt: usize = @min(std.mem.readInt(u16, raw[6..8], .little), MAX_PROFILES);

        const rec_len = 4 + MAX_NAME_LEN + MAX_PROMPT_LEN + 8 + EMBED_DIM * 4;
        self.clear();
        var pos: usize = 8;
        var loaded: usize = 0;
        while (loaded < cnt and pos + rec_len <= n) : (loaded += 1) {
            const rec = raw[pos..][0..rec_len];
            pos += rec_len;
            var p = Profile{ .used = true };
            p.name_len = @min(rec[0], MAX_NAME_LEN);
            p.group = if (rec[1] <= 4) @fromBackingInt(@intCast(rec[1])) else .unknown;
            p.prompt_len = @min(rec[2], MAX_PROMPT_LEN);
            p.has_neural = rec[3] != 0;
            @memcpy(&p.name_buf, rec[4..][0..MAX_NAME_LEN]);
            @memcpy(&p.prompt_buf, rec[4 + MAX_NAME_LEN ..][0..MAX_PROMPT_LEN]);
            const meta_off = 4 + MAX_NAME_LEN + MAX_PROMPT_LEN;
            p.sample_count = std.mem.readInt(u16, rec[meta_off..][0..2], .little);
            p.f0_median_hz = @bitCast(std.mem.readInt(u32, rec[meta_off + 4 ..][0..4], .little));
            const emb_off = meta_off + 8;
            for (0..EMBED_DIM) |k| {
                p.embedding[k] = @bitCast(std.mem.readInt(u32, rec[emb_off + k * 4 ..][0..4], .little));
            }
            self.profiles[loaded] = p;
        }
    }
};

// ---------------------------------------------------------------------------
// 3. 大模型人设提示词注入构造（让豆包 O2 等大模型直接认出说话人与人群）
// ---------------------------------------------------------------------------

/// 根据识别结果构造附加到 `system_role` 的中文说话人提示。
pub fn formatSpeakerPrompt(match: *const MatchResult, out: []u8) []const u8 {
    if (match.is_registered) {
        const hint = match.group.defaultRoleHint();
        if (match.prompt_len > 0) {
            return std.fmt.bufPrint(
                out,
                "【声纹识别】当前说话人是家庭成员「{s}」（{s}）。{s} 专属偏好：{s}",
                .{ match.name(), match.group.zhLabel(), hint, match.customPrompt() },
            ) catch "";
        }
        return std.fmt.bufPrint(
            out,
            "【声纹识别】当前说话人是家庭成员「{s}」（{s}）。{s}",
            .{ match.name(), match.group.zhLabel(), hint },
        ) catch "";
    }
    if (match.group == .child or match.group == .elderly) {
        return std.fmt.bufPrint(
            out,
            "【声学识别】{s}",
            .{match.group.defaultRoleHint()},
        ) catch "";
    }
    return "";
}

// ---------------------------------------------------------------------------
// 单元测试（覆盖儿童/老人/成年男/成年女分类 + 声纹注册识别 + XVP1 持久化）
// ---------------------------------------------------------------------------

fn synthVoice(
    buf: []i16,
    f0_hz: f32,
    formant_scale: f32,
    mod_hz: f32,
    jitter_amp: f32,
    breath_noise: f32,
    hf_decay: f32,
) void {
    var phase: f64 = 0;
    var prng = std.Random.DefaultPrng.init(0x2026);
    const rnd = prng.random();
    const f1: f64 = 550.0 * formant_scale;
    const f2: f64 = 1650.0 * formant_scale;
    const f3: f64 = 2700.0 * formant_scale;

    for (buf, 0..) |*s, i| {
        const t = @as(f64, @floatFromInt(i)) / 16000.0;
        // 音节幅度包络
        const env = 0.55 + 0.45 * @sin(2.0 * std.math.pi * @as(f64, mod_hz) * t);
        // 基频微扰（用于模拟老年颤音/声带微扰）
        const inst_f0 = @as(f64, f0_hz) * (1.0 + @as(f64, jitter_amp) * @sin(2.0 * std.math.pi * 11.0 * t));
        phase += 2.0 * std.math.pi * inst_f0 / 16000.0;

        // 谐波序列（按共振峰包络与高频滚降加权）
        var sig: f64 = 0;
        var h: usize = 1;
        while (h <= 18) : (h += 1) {
            const hf = inst_f0 * @as(f64, @floatFromInt(h));
            if (hf >= 7500.0) break;
            const g1 = @exp(-0.5 * std.math.pow(f64, (hf - f1) / 220.0, 2));
            const g2 = 0.7 * @exp(-0.5 * std.math.pow(f64, (hf - f2) / 320.0, 2));
            const g3 = 0.45 * @exp(-0.5 * std.math.pow(f64, (hf - f3) / 420.0, 2));
            const roll = @exp(-@as(f64, hf_decay) * hf / 3000.0);
            const amp = (0.25 + g1 + g2 + g3) * roll / @sqrt(@as(f64, @floatFromInt(h)));
            sig += amp * @sin(phase * @as(f64, @floatFromInt(h)));
        }
        const n = (rnd.float(f64) * 2.0 - 1.0) * @as(f64, breath_noise);
        const val = std.math.clamp((sig * 0.28 + n) * env * 22000.0, -32000.0, 32000.0);
        s.* = @intFromFloat(val);
    }
}

test "acoustic classifier distinguishes child, adult_male, adult_female and elderly" {
    var pcm: [16000 * 2]i16 = undefined;

    // 1) 儿童（高基频 325Hz + 短声道上移共振峰）
    synthVoice(&pcm, 325.0, 1.32, 5.2, 0.005, 0.01, 0.15);
    const f_child = extractFeatures(&pcm, null);
    try std.testing.expect(f_child.valid);
    try std.testing.expect(f_child.f0_median_hz > 280.0);
    try std.testing.expectEqual(SpeakerGroup.child, f_child.acoustic_group);

    // 2) 成年男性（118Hz + 正常语速清晰发声）
    synthVoice(&pcm, 118.0, 0.92, 5.5, 0.004, 0.01, 0.4);
    const f_male = extractFeatures(&pcm, null);
    try std.testing.expect(f_male.valid);
    try std.testing.expect(f_male.f0_median_hz > 95.0 and f_male.f0_median_hz < 145.0);
    try std.testing.expectEqual(SpeakerGroup.adult_male, f_male.acoustic_group);

    // 3) 成年女性（212Hz）
    synthVoice(&pcm, 212.0, 1.12, 5.4, 0.005, 0.01, 0.25);
    const f_female = extractFeatures(&pcm, null);
    try std.testing.expect(f_female.valid);
    try std.testing.expect(f_female.f0_median_hz > 180.0 and f_female.f0_median_hz < 245.0);
    try std.testing.expectEqual(SpeakerGroup.adult_female, f_female.acoustic_group);

    // 4) 老人（慢速 2.0Hz 调制 + 声带微扰颤音 + 气息噪声 + 明显高频滚降）
    synthVoice(&pcm, 138.0, 0.95, 2.0, 0.08, 0.22, 2.6);
    const f_elder = extractFeatures(&pcm, null);
    try std.testing.expect(f_elder.valid);
    try std.testing.expectEqual(SpeakerGroup.elderly, f_elder.acoustic_group);
}

test "voiceprint bank enrolls, identifies family members, formats prompt and roundtrips XVP1" {
    var bank = VoiceprintBank{};
    var pcm_dad: [16000 * 2]i16 = undefined;
    var pcm_kid: [16000 * 2]i16 = undefined;
    var pcm_grandpa: [16000 * 2]i16 = undefined;

    synthVoice(&pcm_dad, 115.0, 0.90, 5.5, 0.004, 0.01, 0.35);
    synthVoice(&pcm_kid, 330.0, 1.35, 5.0, 0.005, 0.01, 0.15);
    synthVoice(&pcm_grandpa, 135.0, 0.95, 2.1, 0.075, 0.20, 2.5);

    const fd = extractFeatures(&pcm_dad, null);
    const fk = extractFeatures(&pcm_kid, null);
    const fg = extractFeatures(&pcm_grandpa, null);

    _ = try bank.enroll("爸爸", .adult_male, "喜欢科技新闻", &fd);
    _ = try bank.enroll("小明", .child, "喜欢听恐龙故事", &fk);
    _ = try bank.enroll("爷爷", .elderly, "喜欢听京剧和天气预报", &fg);
    try std.testing.expectEqual(@as(usize, 3), bank.count());

    // 轻微音高偏移模拟同一人再次说话
    var pcm_kid2: [16000 * 2]i16 = undefined;
    synthVoice(&pcm_kid2, 322.0, 1.33, 4.8, 0.006, 0.015, 0.16);
    const fk2 = extractFeatures(&pcm_kid2, null);
    const m = bank.identify(&fk2, 0.72);
    try std.testing.expect(m.is_registered);
    try std.testing.expectEqualStrings("小明", m.name());
    try std.testing.expectEqual(SpeakerGroup.child, m.group);

    // 验证提示词自动注入
    var pbuf: [512]u8 = undefined;
    const prompt = formatSpeakerPrompt(&m, &pbuf);
    try std.testing.expect(std.mem.indexOf(u8, prompt, "小明") != null);
    try std.testing.expect(std.mem.indexOf(u8, prompt, "小朋友") != null);
    try std.testing.expect(std.mem.indexOf(u8, prompt, "恐龙故事") != null);

    // 验证 XVP1 二进制落盘与重载
    const tmp_path = "build/packed/.test_voiceprints.xvp1";
    const dir = std.Io.Dir.cwd();
    defer dir.deleteFile(std.testing.io, tmp_path) catch {};
    try bank.saveToFile(std.testing.io, tmp_path);

    var bank2 = VoiceprintBank{};
    try bank2.loadFromFile(std.testing.io, tmp_path);
    try std.testing.expectEqual(@as(usize, 3), bank2.count());
    const m2 = bank2.identify(&fg, 0.72);
    try std.testing.expect(m2.is_registered);
    try std.testing.expectEqualStrings("爷爷", m2.name());
    try std.testing.expectEqual(SpeakerGroup.elderly, m2.group);
}
