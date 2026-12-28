//! SubbandAEC（ch7 回采参考）+ KwsAgc + 下行播放 tanh 软限幅（Phase 3）。
//!
//! 严格依 docs/audit/lx06-dsp-protocol.md D/E 节与勘误 #1/#2/#3 实现：
//!   - SubbandAec：n_fft=1024 / hop=256 / taps=8 / τ=3s (λ≈0.99469)，
//!     **每 4 个活跃帧列主元高斯消元求解正规方程**（非 NLMS）；
//!     sqrt-Hann WOLA overlap-add（norm>=0.25 保护）；KWS 接入 = lag-0 六麦均值 vs ch7。
//!   - KwsAgc：帧内因果 10ms（160 样本，**无 lookahead**），目标 -22.5dBFS / max +21.5dB /
//!     瞬时峰值封顶 26000 / tanh 软拐点 26000/6767 / attack α=0.50、release α=0.04。
//!   - 播放链 `scalePcmS16InPlace`：playback_gain（默认 2.60，上限 3.0）+ 0.80 膝点 tanh 软限幅。

const std = @import("std");

pub const PLAYBACK_GAIN_MAX: f32 = 2.60;
pub const AEC_N_FFT: usize = 1024;
pub const AEC_BINS: usize = AEC_N_FFT / 2 + 1; // 513
pub const AEC_HOP: usize = 256;
pub const AEC_TAPS: usize = 8;
pub const AEC_SOLVE_EVERY: u64 = 4;
pub const AEC_TAU_S: f64 = 3.0;
pub const AEC_SAMPLE_RATE: f64 = 16000.0;

pub const AGC_TARGET_DBFS: f32 = -22.5;
pub const AGC_MAX_GAIN_DB: f32 = 21.5;
pub const AGC_ATTACK_ALPHA: f32 = 0.50;

// ---------------------------------------------------------------------------
// 混合精度复数工具：C32 (f32) 负责 FFT/相关矩阵存储减半内存，C64 (f64) 专供 8×8 高斯消元保条件数
// ---------------------------------------------------------------------------

const C32 = struct {
    re: f32 = 0,
    im: f32 = 0,

    inline fn add(a: C32, b: C32) C32 {
        return .{ .re = a.re + b.re, .im = a.im + b.im };
    }
    inline fn sub(a: C32, b: C32) C32 {
        return .{ .re = a.re - b.re, .im = a.im - b.im };
    }
    inline fn mul(a: C32, b: C32) C32 {
        return .{ .re = a.re * b.re - a.im * b.im, .im = a.re * b.im + a.im * b.re };
    }
    inline fn scale(a: C32, s: f32) C32 {
        return .{ .re = a.re * s, .im = a.im * s };
    }
    inline fn conj(a: C32) C32 {
        return .{ .re = a.re, .im = -a.im };
    }
};

const C64 = struct {
    re: f64 = 0,
    im: f64 = 0,

    inline fn add(a: C64, b: C64) C64 {
        return .{ .re = a.re + b.re, .im = a.im + b.im };
    }
    inline fn sub(a: C64, b: C64) C64 {
        return .{ .re = a.re - b.re, .im = a.im - b.im };
    }
    inline fn mul(a: C64, b: C64) C64 {
        return .{ .re = a.re * b.re - a.im * b.im, .im = a.re * b.im + a.im * b.re };
    }
    inline fn scale(a: C64, s: f64) C64 {
        return .{ .re = a.re * s, .im = a.im * s };
    }
    inline fn conj(a: C64) C64 {
        return .{ .re = a.re, .im = -a.im };
    }
    inline fn abs(a: C64) f64 {
        return @sqrt(a.re * a.re + a.im * a.im);
    }
    inline fn div(a: C64, b: C64) C64 {
        const d = b.re * b.re + b.im * b.im;
        return .{ .re = (a.re * b.re + a.im * b.im) / d, .im = (a.im * b.re - a.re * b.im) / d };
    }
};

// ---------------------------------------------------------------------------
// SubbandAec（1024 点 WOLA + 8 抽头子带正规方程 + 每 4 帧列主元高斯消元）
// ---------------------------------------------------------------------------

pub const SubbandAec = struct {
    const MAX_QUEUE: usize = 2048;

    lam: f32,
    window: [AEC_N_FFT]f32 = undefined,
    twiddle: [AEC_N_FFT / 2]C32 = undefined,
    rev: [AEC_N_FFT]u16 = undefined,

    // P6 优化：C32 混合精度存储（堆内存从 ~720 KB 降至 ~360 KB，仅 solve() 内部升 f64 保稳定）
    rxx: []C32, // AEC_BINS * AEC_TAPS * AEC_TAPS
    rxy: []C32, // AEC_BINS * AEC_TAPS
    filter: []C32, // AEC_BINS * AEC_TAPS
    history: []C32, // AEC_BINS * AEC_TAPS

    mic_buf: [MAX_QUEUE]f32 = undefined,
    ref_buf: [MAX_QUEUE]f32 = undefined,
    buf_len: usize = AEC_N_FFT - AEC_HOP,

    overlap: [AEC_N_FFT]f32 = undefined,
    norm: [AEC_N_FFT]f32 = undefined,
    out_pending: [MAX_QUEUE]f32 = undefined,
    out_len: usize = AEC_HOP,

    work: [AEC_N_FFT]C32 = undefined,
    x_bins: [AEC_BINS]C32 = undefined,
    y_bins: [AEC_BINS]C32 = undefined,
    echo_bins: [AEC_BINS]C32 = undefined,
    err_bins: [AEC_BINS]C32 = undefined,

    frames: u64 = 0,
    ref_active: bool = false,
    dtd_hold: u8 = 0,
    double_talk: bool = false,
    mic_power: f64 = 0,
    out_power: f64 = 0,

    pub fn init(gpa: std.mem.Allocator) !SubbandAec {
        const rxx = try gpa.alloc(C32, AEC_BINS * AEC_TAPS * AEC_TAPS);
        errdefer gpa.free(rxx);
        const rxy = try gpa.alloc(C32, AEC_BINS * AEC_TAPS);
        errdefer gpa.free(rxy);
        const filter = try gpa.alloc(C32, AEC_BINS * AEC_TAPS);
        errdefer gpa.free(filter);
        const history = try gpa.alloc(C32, AEC_BINS * AEC_TAPS);
        errdefer gpa.free(history);

        var aec = SubbandAec{
            .lam = @floatCast(@exp(-@as(f64, AEC_HOP) / (AEC_SAMPLE_RATE * AEC_TAU_S))),
            .rxx = rxx,
            .rxy = rxy,
            .filter = filter,
            .history = history,
        };
        for (0..AEC_N_FFT) |i| {
            aec.window[i] = @floatCast(@sqrt(0.5 - 0.5 * @cos(2.0 * std.math.pi * @as(f64, @floatFromInt(i)) / @as(f64, AEC_N_FFT))));
        }
        for (0..AEC_N_FFT / 2) |k| {
            const ang = -2.0 * std.math.pi * @as(f64, @floatFromInt(k)) / @as(f64, AEC_N_FFT);
            aec.twiddle[k] = .{ .re = @floatCast(@cos(ang)), .im = @floatCast(@sin(ang)) };
        }
        for (0..AEC_N_FFT) |i| {
            var r: u16 = 0;
            var v = i;
            for (0..10) |_| {
                r = (r << 1) | @as(u16, @intCast(v & 1));
                v >>= 1;
            }
            aec.rev[i] = r;
        }
        aec.reset();
        return aec;
    }

    pub fn deinit(self: *SubbandAec, gpa: std.mem.Allocator) void {
        gpa.free(self.rxx);
        gpa.free(self.rxy);
        gpa.free(self.filter);
        gpa.free(self.history);
    }

    pub fn reset(self: *SubbandAec) void {
        @memset(self.rxx, .{});
        for (0..AEC_BINS) |b| {
            for (0..AEC_TAPS) |i| {
                self.rxx[(b * AEC_TAPS + i) * AEC_TAPS + i] = .{ .re = 1e-12, .im = 0 };
            }
        }
        @memset(self.rxy, .{});
        @memset(self.filter, .{});
        @memset(self.history, .{});
        @memset(&self.mic_buf, 0);
        @memset(&self.ref_buf, 0);
        self.buf_len = AEC_N_FFT - AEC_HOP;
        @memset(&self.overlap, 0);
        @memset(&self.norm, 0);
        @memset(&self.out_pending, 0);
        self.out_len = AEC_HOP;
        self.frames = 0;
        self.ref_active = false;
        self.dtd_hold = 0;
        self.double_talk = false;
        self.mic_power = 0;
        self.out_power = 0;
    }

    fn fft1024(self: *const SubbandAec, a: *[AEC_N_FFT]C32, inverse: bool) void {
        for (0..AEC_N_FFT) |i| {
            const j = self.rev[i];
            if (i < j) std.mem.swap(C32, &a[i], &a[j]);
        }
        var len: usize = 2;
        while (len <= AEC_N_FFT) : (len <<= 1) {
            const half = len / 2;
            const step = AEC_N_FFT / len;
            var i: usize = 0;
            while (i < AEC_N_FFT) : (i += len) {
                for (0..half) |j| {
                    var w = self.twiddle[j * step];
                    if (inverse) w = w.conj();
                    const u = a[i + j];
                    const v = a[i + j + half].mul(w);
                    a[i + j] = u.add(v);
                    a[i + j + half] = u.sub(v);
                }
            }
        }
    }

    fn solve(self: *SubbandAec, b: usize) void {
        const r = self.rxx[b * AEC_TAPS * AEC_TAPS ..][0 .. AEC_TAPS * AEC_TAPS];
        var trace: f64 = 0;
        for (0..AEC_TAPS) |i| trace += r[i * AEC_TAPS + i].re;
        const reg = trace / @as(f64, AEC_TAPS) * 1e-3 + 1e-12;

        // 在 8×8 高斯消元内部升为 f64 保证数值条件数稳定
        var a: [AEC_TAPS][AEC_TAPS + 1]C64 = undefined;
        for (0..AEC_TAPS) |i| {
            for (0..AEC_TAPS) |j| {
                const c = r[i * AEC_TAPS + j];
                var val = C64{ .re = c.re, .im = -c.im }; // conj
                if (i == j) val.re += reg;
                a[i][j] = val;
            }
            const xy_i = self.rxy[b * AEC_TAPS + i];
            a[i][AEC_TAPS] = .{ .re = xy_i.re, .im = xy_i.im };
        }

        // 列主元高斯消元
        for (0..AEC_TAPS) |c| {
            var p = c;
            var p_abs = a[c][c].abs();
            for (c + 1..AEC_TAPS) |i| {
                const v_abs = a[i][c].abs();
                if (v_abs > p_abs) {
                    p_abs = v_abs;
                    p = i;
                }
            }
            if (p_abs < 1e-300) return;
            if (p != c) {
                for (c..AEC_TAPS + 1) |j| std.mem.swap(C64, &a[p][j], &a[c][j]);
            }
            for (c + 1..AEC_TAPS) |i| {
                const f = a[i][c].div(a[c][c]);
                for (c..AEC_TAPS + 1) |j| {
                    a[i][j] = a[i][j].sub(f.mul(a[c][j]));
                }
            }
        }

        const flt = self.filter[b * AEC_TAPS ..][0..AEC_TAPS];
        var flt64: [AEC_TAPS]C64 = undefined;
        var ii: usize = AEC_TAPS;
        while (ii > 0) {
            ii -= 1;
            var s = a[ii][AEC_TAPS];
            for (ii + 1..AEC_TAPS) |j| s = s.sub(a[ii][j].mul(flt64[j]));
            flt64[ii] = s.div(a[ii][ii]);
            flt[ii] = .{ .re = @floatCast(flt64[ii].re), .im = @floatCast(flt64[ii].im) };
        }
    }

    fn processFrame(self: *SubbandAec) void {
        // P6 优化：双实数合并单次 1024 点 FFT（z = ref*w + j * mic*w），正向 FFT 耗时直降 50%！
        for (0..AEC_N_FFT) |i| {
            const w = self.window[i];
            self.work[i] = .{ .re = self.ref_buf[i] * w, .im = self.mic_buf[i] * w };
        }
        self.fft1024(&self.work, false);
        self.x_bins[0] = .{ .re = self.work[0].re, .im = 0 };
        self.y_bins[0] = .{ .re = self.work[0].im, .im = 0 };
        self.x_bins[AEC_N_FFT / 2] = .{ .re = self.work[AEC_N_FFT / 2].re, .im = 0 };
        self.y_bins[AEC_N_FFT / 2] = .{ .re = self.work[AEC_N_FFT / 2].im, .im = 0 };
        for (1..AEC_N_FFT / 2) |k| {
            const zk = self.work[k];
            const znk = self.work[AEC_N_FFT - k];
            self.x_bins[k] = .{ .re = 0.5 * (zk.re + znk.re), .im = 0.5 * (zk.im - znk.im) };
            self.y_bins[k] = .{ .re = 0.5 * (zk.im + znk.im), .im = 0.5 * (znk.re - zk.re) };
        }

        self.ref_active = false;
        for (AEC_N_FFT - AEC_HOP..AEC_N_FFT) |i| {
            if (@abs(self.ref_buf[i]) > 2.0) {
                self.ref_active = true;
                break;
            }
        }

        // 1) 更新历史窗并用当前滤波器预测回声/误差，同时累计能量用于双讲检测（DTD）
        var mic_e: f64 = 0;
        var echo_e: f64 = 0;
        var err_e: f64 = 0;
        for (0..AEC_BINS) |b| {
            const h = self.history[b * AEC_TAPS ..][0..AEC_TAPS];
            var i: usize = AEC_TAPS - 1;
            while (i > 0) : (i -= 1) h[i] = h[i - 1];
            h[0] = self.x_bins[b];

            var echo = C32{};
            const flt = self.filter[b * AEC_TAPS ..][0..AEC_TAPS];
            for (0..AEC_TAPS) |ti| echo = echo.add(flt[ti].mul(h[ti]));
            const y_b = self.y_bins[b];
            const err_b = y_b.sub(echo);
            self.echo_bins[b] = echo;
            self.err_bins[b] = err_b;

            mic_e += @as(f64, y_b.re) * @as(f64, y_b.re) + @as(f64, y_b.im) * @as(f64, y_b.im);
            echo_e += @as(f64, echo.re) * @as(f64, echo.re) + @as(f64, echo.im) * @as(f64, echo.im);
            err_e += @as(f64, err_b.re) * @as(f64, err_b.re) + @as(f64, err_b.im) * @as(f64, err_b.im);
        }

        // 2) 双讲检测（DTD）：收敛后若误差能量显著高于预测回声，冻结滤波器更新保护近端语音。
        // 门限设为 5.0e8（对应远场弱语音 raw rms≈50），避免播报期小声唤醒被误判为纯回声。
        var dt_detected = false;
        if (self.ref_active and self.frames >= 16) {
            if (err_e > 0.35 * mic_e and err_e > 0.25 * echo_e and err_e > 5.0e8) {
                dt_detected = true;
                self.dtd_hold = 6; // ~96ms 拖尾
            } else if (self.dtd_hold > 0) {
                self.dtd_hold -= 1;
            }
            self.double_talk = dt_detected or self.dtd_hold > 0;
        } else {
            self.double_talk = false;
            if (!self.ref_active) self.dtd_hold = 0;
        }

        const allow_adapt = self.ref_active and !self.double_talk;
        const do_solve = allow_adapt and self.frames >= AEC_TAPS and (self.frames % AEC_SOLVE_EVERY == 0);
        const one_minus_lam: f32 = 1.0 - self.lam;
        const use_res = self.ref_active and self.frames >= 8;
        const res_alpha: f32 = 0.20;
        const res_g_min: f32 = if (self.double_talk) 0.60 else 0.35;

        // 3) 自适应更新（双讲期间冻结 + Hermitian 上三角共轭对称）+ 轻量残余回声抑制（RES）
        for (0..AEC_BINS) |b| {
            const h = self.history[b * AEC_TAPS ..][0..AEC_TAPS];
            if (allow_adapt) {
                const r = self.rxx[b * AEC_TAPS * AEC_TAPS ..][0 .. AEC_TAPS * AEC_TAPS];
                const xy = self.rxy[b * AEC_TAPS ..][0..AEC_TAPS];
                for (0..AEC_TAPS) |ri| {
                    const h_ri = h[ri];
                    const diag_p = (h_ri.re * h_ri.re + h_ri.im * h_ri.im) * one_minus_lam;
                    r[ri * AEC_TAPS + ri] = .{
                        .re = r[ri * AEC_TAPS + ri].re * self.lam + diag_p,
                        .im = 0,
                    };
                    for (ri + 1..AEC_TAPS) |rj| {
                        const hh = h_ri.mul(h[rj].conj()).scale(one_minus_lam);
                        const upd = r[ri * AEC_TAPS + rj].scale(self.lam).add(hh);
                        r[ri * AEC_TAPS + rj] = upd;
                        r[rj * AEC_TAPS + ri] = upd.conj();
                    }
                    const yh = self.y_bins[b].mul(h_ri.conj()).scale(one_minus_lam);
                    xy[ri] = xy[ri].scale(self.lam).add(yh);
                }
                if (do_solve) self.solve(b);
            }

            const err_b = self.err_bins[b];
            if (use_res) {
                const echo_b = self.echo_bins[b];
                const echo_p = echo_b.re * echo_b.re + echo_b.im * echo_b.im;
                const err_p = err_b.re * err_b.re + err_b.im * err_b.im;
                const g = std.math.clamp(1.0 - res_alpha * (echo_p / (err_p + 1e-6)), res_g_min, 1.0);
                self.y_bins[b] = err_b.scale(g);
            } else {
                self.y_bins[b] = err_b;
            }
        }
        if (allow_adapt) self.frames += 1;

        for (0..AEC_BINS) |k| self.work[k] = self.y_bins[k];
        for (1..AEC_N_FFT / 2) |k| self.work[AEC_N_FFT - k] = self.y_bins[k].conj();
        self.fft1024(&self.work, true);

        const inv_n: f32 = 1.0 / @as(f32, AEC_N_FFT);
        for (0..AEC_N_FFT) |i| {
            self.overlap[i] += self.work[i].re * inv_n * self.window[i];
            self.norm[i] += self.window[i] * self.window[i];
        }

        var mp: f64 = 0;
        var op: f64 = 0;
        for (0..AEC_HOP) |i| {
            const o: f32 = if (self.norm[i] >= 0.25) self.overlap[i] / self.norm[i] else 0.0;
            if (self.out_len < MAX_QUEUE) {
                self.out_pending[self.out_len] = o;
                self.out_len += 1;
            }
            mp += @as(f64, self.mic_buf[i]) * @as(f64, self.mic_buf[i]);
            op += @as(f64, o) * @as(f64, o);
        }
        std.mem.copyForwards(f32, self.overlap[0 .. AEC_N_FFT - AEC_HOP], self.overlap[AEC_HOP..AEC_N_FFT]);
        @memset(self.overlap[AEC_N_FFT - AEC_HOP .. AEC_N_FFT], 0);
        std.mem.copyForwards(f32, self.norm[0 .. AEC_N_FFT - AEC_HOP], self.norm[AEC_HOP..AEC_N_FFT]);
        @memset(self.norm[AEC_N_FFT - AEC_HOP .. AEC_N_FFT], 0);

        if (self.ref_active and self.frames >= 4) {
            self.mic_power = 0.95 * self.mic_power + 0.05 * mp / @as(f64, AEC_HOP);
            self.out_power = 0.95 * self.out_power + 0.05 * op / @as(f64, AEC_HOP);
        }
    }

    /// 零堆分配处理一段 16kHz mono mic + ref，写出等长消除回声后的 S16 音频。
    pub fn process(self: *SubbandAec, mic: []const i16, ref: []const i16, out: []i16) void {
        const n = @min(mic.len, @min(ref.len, out.len));
        var pos: usize = 0;
        while (pos < n) {
            const avail = MAX_QUEUE - self.buf_len;
            const take = @min(avail, n - pos);
            for (0..take) |i| {
                self.mic_buf[self.buf_len + i] = @floatFromInt(mic[pos + i]);
                self.ref_buf[self.buf_len + i] = @floatFromInt(ref[pos + i]);
            }
            self.buf_len += take;

            while (self.buf_len >= AEC_N_FFT) {
                self.processFrame();
                const rem = self.buf_len - AEC_HOP;
                std.mem.copyForwards(f32, self.mic_buf[0..rem], self.mic_buf[AEC_HOP..self.buf_len]);
                std.mem.copyForwards(f32, self.ref_buf[0..rem], self.ref_buf[AEC_HOP..self.buf_len]);
                self.buf_len = rem;
            }

            const emit = @min(take, self.out_len);
            for (0..emit) |i| {
                out[pos + i] = @intFromFloat(@round(std.math.clamp(self.out_pending[i], -32768.0, 32767.0)));
            }
            if (emit < take) @memset(out[pos + emit .. pos + take], 0);
            const rem_out = self.out_len - emit;
            std.mem.copyForwards(f32, self.out_pending[0..rem_out], self.out_pending[emit..self.out_len]);
            self.out_len = rem_out;

            pos += take;
        }
    }

    pub fn reductionDb(self: *const SubbandAec) f64 {
        if (self.mic_power <= 0 or self.out_power <= 0) return -1.0;
        return 10.0 * @log10(self.mic_power / self.out_power);
    }
};

/// KWS AEC 接入助手：计算 16kHz 8ch 帧的 lag-0 六麦平均（ch0..ch5）与 ch7 回采参考，
/// 并返回当前块是否检测到功放活跃（任一 `|ref| > 4`）。
pub fn extractKwsAecPair(
    interleaved_16k_8ch: []const i16,
    out_lag0_mic: []i16,
    out_ref_ch7: []i16,
) bool {
    const frames = @min(interleaved_16k_8ch.len / 8, @min(out_lag0_mic.len, out_ref_ch7.len));
    var ref_playing = false;
    for (0..frames) |t| {
        const row = interleaved_16k_8ch[t * 8 ..];
        var sum: i32 = 0;
        inline for (0..6) |m| sum += row[m];
        out_lag0_mic[t] = @intCast(@divTrunc(sum, 6));
        const r = row[7];
        out_ref_ch7[t] = r;
        if (r > 4 or r < -4) ref_playing = true;
    }
    return ref_playing;
}

// ---------------------------------------------------------------------------
// KwsAgc（帧内因果、无 lookahead，首字零削波，audit E.1 & 勘误 #3）
// ---------------------------------------------------------------------------

pub const KwsAgc = struct {
    envelope: f64 = 1e-4,
    gain: f64 = 1.0,

    pub fn reset(self: *KwsAgc) void {
        self.envelope = 1e-4;
        self.gain = 1.0;
    }

    pub fn process(self: *KwsAgc, samples: []i16) void {
        const target_rms: f64 = 0.075; // -22.5 dBFS
        const max_gain: f64 = 12.0; // +21.5 dB
        const quiet_max_gain: f64 = 8.0;
        const peak_ceiling: f64 = 26000.0;
        const knee: f64 = 26000.0;
        const headroom: f64 = 32767.0 - knee; // 6767.0

        var off: usize = 0;
        while (off < samples.len) : (off += 160) {
            const n = @min(@as(usize, 160), samples.len - off);
            var energy: f64 = 0;
            var frame_peak: f64 = 0;
            for (0..n) |j| {
                const raw: f64 = @floatFromInt(samples[off + j]);
                const ar = @abs(raw);
                if (ar > frame_peak) frame_peak = ar;
                const x = raw / 32768.0;
                energy += x * x;
            }
            const frame_energy = energy / @as(f64, @floatFromInt(n));
            const env_alpha: f64 = if (frame_energy > self.envelope) 0.50 else 0.04;
            self.envelope = (1.0 - env_alpha) * self.envelope + env_alpha * frame_energy;
            const max_g: f64 = if (self.envelope < 2.0e-6) quiet_max_gain else max_gain;
            const desired = std.math.clamp(target_rms / @max(@sqrt(self.envelope), 1e-6), 1.0, max_g);
            const gain_alpha: f64 = if (desired < self.gain) 0.50 else 0.04;
            self.gain = (1.0 - gain_alpha) * self.gain + gain_alpha * desired;

            const peak_cap: f64 = if (frame_peak > 1.0) peak_ceiling / frame_peak else max_g;
            const applied_gain = @min(self.gain, peak_cap);
            if (applied_gain < self.gain) self.gain = applied_gain;

            for (0..n) |j| {
                var y = @as(f64, @floatFromInt(samples[off + j])) * applied_gain;
                const ay = @abs(y);
                if (ay > knee) {
                    const limited = knee + headroom * std.math.tanh((ay - knee) / headroom);
                    y = if (y < 0.0) -limited else limited;
                }
                samples[off + j] = @intFromFloat(@round(std.math.clamp(y, -32768.0, 32767.0)));
            }
        }
    }
};

// ---------------------------------------------------------------------------
// 下行播放 tanh 软限幅（playback_gain 2.60 + 0.80 膝点，audit E.3）
// ---------------------------------------------------------------------------

/// 兼容单点 tanh 软限幅函数（小信号近似线性，渐近 ±1）。
pub fn tanhLimit(x: f32, gain: f32) f32 {
    return std.math.tanh(x * gain);
}

/// 就地下行 TTS 软限幅缩放（与 `ScalePcmS16InPlace` 精确一致：knee=0.80, headroom=0.20）。
pub fn scalePcmS16InPlace(samples: []i16, gain: f32) void {
    if (@abs(gain - 1.0) < 1e-4) return;
    const knee: f32 = 0.80;
    const headroom: f32 = 0.20;
    for (samples) |*s| {
        var x = (@as(f32, @floatFromInt(s.*)) / 32768.0) * gain;
        const ax = @abs(x);
        if (ax > knee) {
            const limited = knee + headroom * std.math.tanh((ax - knee) / headroom);
            x = if (x < 0) -limited else limited;
        }
        s.* = @intFromFloat(@round(std.math.clamp(x * 32768.0, -32768.0, 32767.0)));
    }
}

// ---------------------------------------------------------------------------
// 单元测试：AEC 对消 dB、KwsAgc 首字零削波、下行 tanh 0.80 膝点软限幅
// ---------------------------------------------------------------------------

test "tanh limiter bounds output to (-1, 1) for any gain" {
    try std.testing.expect(tanhLimit(100.0, PLAYBACK_GAIN_MAX) <= 1.0);
    try std.testing.expect(tanhLimit(-100.0, PLAYBACK_GAIN_MAX) >= -1.0);
    try std.testing.expectApproxEqAbs(@as(f32, 0.0039 * 2.6), tanhLimit(0.0039, 2.6), 1e-5);

    var pcm = [_]i16{ 5000, -5000, 15000, -15000 };
    scalePcmS16InPlace(&pcm, PLAYBACK_GAIN_MAX);
    // 5000/32768*2.6 = 0.397 < 0.80 膝点 -> 线性放大 ≈ 13000
    try std.testing.expect(@abs(pcm[0] - 13000) <= 2);
    // 15000/32768*2.6 = 1.190 > 0.80 膝点 -> 软限幅在 (26214, 32767) 之间，零硬削波
    try std.testing.expect(pcm[2] > 26214 and pcm[2] < 32767);
    try std.testing.expect(pcm[3] < -26214 and pcm[3] > -32768);
}

test "KwsAgc prevents first-syllable hard clipping after long silence" {
    var agc = KwsAgc{};
    // 1 秒安静底噪（amp ≈ 10），让增益爬升到 quiet_max_gain (8.0)
    var quiet: [16000]i16 = undefined;
    for (&quiet, 0..) |*s, i| s.* = if ((i & 1) == 0) 10 else -10;
    agc.process(&quiet);
    try std.testing.expect(agc.gain > 6.0);

    // 紧接着突发第一声大音量 "豆"（峰值 18000）：无峰值封顶会爆到 144000 硬削波
    var onset: [160]i16 = undefined;
    for (&onset, 0..) |*s, i| {
        const ang = 2.0 * std.math.pi * 400.0 * @as(f32, @floatFromInt(i)) / 16000.0;
        s.* = @intFromFloat(@round(@sin(ang) * 18000.0));
    }
    agc.process(&onset);

    var peak: u32 = 0;
    for (onset) |s| peak = @max(peak, @abs(@as(i32, s)));
    // 瞬时峰值封顶 26000 -> 零硬削波（严格低于 26500）
    try std.testing.expect(peak <= 26500 and peak > 15000);
}

test "SubbandAec achieves >=15 dB echo reduction on synthetic room echo" {
    const gpa = std.testing.allocator;
    var aec = try SubbandAec.init(gpa);
    defer aec.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0xAEC0);
    const rnd = prng.random();

    const total = 16000 * 3; // 3 秒伪白噪参考信号
    const ref = try gpa.alloc(i16, total);
    defer gpa.free(ref);
    const mic = try gpa.alloc(i16, total);
    defer gpa.free(mic);
    const out = try gpa.alloc(i16, total);
    defer gpa.free(out);

    for (ref) |*r| r.* = rnd.intRangeAtMost(i16, -12000, 12000);
    // 模拟真实声学回声路径：延迟 32 样本 + 多径反射
    for (0..total) |i| {
        var e: f64 = 0;
        if (i >= 32) e += 0.55 * @as(f64, @floatFromInt(ref[i - 32]));
        if (i >= 45) e -= 0.28 * @as(f64, @floatFromInt(ref[i - 45]));
        if (i >= 71) e += 0.14 * @as(f64, @floatFromInt(ref[i - 71]));
        mic[i] = @intFromFloat(@round(std.math.clamp(e, -32768.0, 32767.0)));
    }

    // 按 90ms (1440 样本) 流式块喂入
    var pos: usize = 0;
    while (pos < total) : (pos += 1440) {
        const n = @min(@as(usize, 1440), total - pos);
        aec.process(mic[pos .. pos + n], ref[pos .. pos + n], out[pos .. pos + n]);
    }

    const red_db = aec.reductionDb();
    try std.testing.expect(red_db >= 15.0);
}

test "SubbandAec DTD preserves near-end speech during double-talk" {
    const gpa = std.testing.allocator;
    var aec = try SubbandAec.init(gpa);
    defer aec.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0xD7D0);
    const rnd = prng.random();

    const total = 16000 * 3;
    const ref = try gpa.alloc(i16, total);
    defer gpa.free(ref);
    const mic = try gpa.alloc(i16, total);
    defer gpa.free(mic);
    const near = try gpa.alloc(i16, total);
    defer gpa.free(near);
    const out = try gpa.alloc(i16, total);
    defer gpa.free(out);

    for (ref) |*r| r.* = rnd.intRangeAtMost(i16, -10000, 10000);
    @memset(near, 0);
    // 第 2 秒起叠加近端 600Hz 语音替代信号
    const dt_start: usize = 16000 * 2;
    for (dt_start..total) |i| {
        const ang = 2.0 * std.math.pi * 600.0 * @as(f64, @floatFromInt(i - dt_start)) / 16000.0;
        near[i] = @intFromFloat(@round(@sin(ang) * 4000.0));
    }
    for (0..total) |i| {
        var e: f64 = @floatFromInt(near[i]);
        if (i >= 32) e += 0.50 * @as(f64, @floatFromInt(ref[i - 32]));
        if (i >= 48) e -= 0.20 * @as(f64, @floatFromInt(ref[i - 48]));
        mic[i] = @intFromFloat(@round(std.math.clamp(e, -32768.0, 32767.0)));
    }

    var pos: usize = 0;
    var saw_dt = false;
    while (pos < total) : (pos += 1440) {
        const n = @min(@as(usize, 1440), total - pos);
        aec.process(mic[pos .. pos + n], ref[pos .. pos + n], out[pos .. pos + n]);
        if (pos >= dt_start and aec.double_talk) saw_dt = true;
    }
    try std.testing.expect(saw_dt);

    // 验证双讲区近端能量被完整保留（>= 65% 的近端 RMS）
    var near_sq: f64 = 0;
    var out_sq: f64 = 0;
    const eval_start = dt_start + 3200;
    for (eval_start..total) |i| {
        near_sq += @as(f64, @floatFromInt(near[i])) * @as(f64, @floatFromInt(near[i]));
        out_sq += @as(f64, @floatFromInt(out[i])) * @as(f64, @floatFromInt(out[i]));
    }
    const near_rms = @sqrt(near_sq / @as(f64, @floatFromInt(total - eval_start)));
    const out_rms = @sqrt(out_sq / @as(f64, @floatFromInt(total - eval_start)));
    try std.testing.expect(out_rms >= near_rms * 0.65);
}
