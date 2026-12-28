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
// SubbandAecBank(M)（1024 点 WOLA + 8 抽头子带正规方程 + 共享 Rxx 单次 8×8 LU 消元）
//   - SubbandAec = SubbandAecBank(1)：单通道回声消除（测试/通用）
//   - MultiMicSubbandAec = SubbandAecBank(6)：LX06 六麦共享 ch7 参考消除（先消回声再波束成形）
//   - 移除破坏清辅音（x/zh）Fbank 的 RES 谱减；DTD 采用单讲残余比基线 erle_ratio_floor，
//     在 SIR=-15..-18dB 强外放下仍能毫秒级冻结滤波器保护近端语音。
// ---------------------------------------------------------------------------

pub fn SubbandAecBank(comptime M: usize) type {
    comptime std.debug.assert(M >= 1);
    return struct {
        const Self = @This();
        const MAX_QUEUE: usize = 2048;

        lam: f32,
        window: [AEC_N_FFT]f32 = undefined,
        twiddle: [AEC_N_FFT / 2]C32 = undefined,
        rev: [AEC_N_FFT]u16 = undefined,

        // 共享单参考 ch7 的自相关矩阵与历史（LU 仅算 1 次，6 列同时回代）
        rxx: []C32, // AEC_BINS * AEC_TAPS * AEC_TAPS
        rxy: []C32, // M * AEC_BINS * AEC_TAPS
        filter: []C32, // M * AEC_BINS * AEC_TAPS
        history: []C32, // AEC_BINS * AEC_TAPS

        mic_buf: [M][MAX_QUEUE]f32 = undefined,
        ref_buf: [MAX_QUEUE]f32 = undefined,
        buf_len: usize = AEC_N_FFT - AEC_HOP,

        overlap: [M][AEC_N_FFT]f32 = undefined,
        norm: [AEC_N_FFT]f32 = undefined,
        out_pending: [M][MAX_QUEUE]f32 = undefined,
        out_len: usize = AEC_HOP,

        work: [AEC_N_FFT]C32 = undefined,
        x_bins: [AEC_BINS]C32 = undefined,
        y_bins: [M][AEC_BINS]C32 = undefined,
        err_bins: [M][AEC_BINS]C32 = undefined,

        frames: u64 = 0,
        ref_active: bool = false,
        dtd_hold: u8 = 0,
        dtd_consec: u16 = 0,
        reconverge_hold: u8 = 0,
        erle_ratio_floor: f64 = 0.35,
        double_talk: bool = false,
        mic_power: f64 = 0,
        out_power: f64 = 0,

        pub fn init(gpa: std.mem.Allocator) !Self {
            const rxx = try gpa.alloc(C32, AEC_BINS * AEC_TAPS * AEC_TAPS);
            errdefer gpa.free(rxx);
            const rxy = try gpa.alloc(C32, M * AEC_BINS * AEC_TAPS);
            errdefer gpa.free(rxy);
            const filter = try gpa.alloc(C32, M * AEC_BINS * AEC_TAPS);
            errdefer gpa.free(filter);
            const history = try gpa.alloc(C32, AEC_BINS * AEC_TAPS);
            errdefer gpa.free(history);

            var aec = Self{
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

        pub fn deinit(self: *Self, gpa: std.mem.Allocator) void {
            gpa.free(self.rxx);
            gpa.free(self.rxy);
            gpa.free(self.filter);
            gpa.free(self.history);
        }

        pub fn reset(self: *Self) void {
            @memset(self.rxx, .{});
            for (0..AEC_BINS) |b| {
                for (0..AEC_TAPS) |i| {
                    self.rxx[(b * AEC_TAPS + i) * AEC_TAPS + i] = .{ .re = 1e-12, .im = 0 };
                }
            }
            @memset(self.rxy, .{});
            @memset(self.filter, .{});
            @memset(self.history, .{});
            for (0..M) |m| {
                @memset(&self.mic_buf[m], 0);
                @memset(&self.overlap[m], 0);
                @memset(&self.out_pending[m], 0);
            }
            @memset(&self.ref_buf, 0);
            self.buf_len = AEC_N_FFT - AEC_HOP;
            @memset(&self.norm, 0);
            self.out_len = AEC_HOP;
            self.frames = 0;
            self.ref_active = false;
            self.dtd_hold = 0;
            self.dtd_consec = 0;
            self.reconverge_hold = 0;
            self.erle_ratio_floor = 0.35;
            self.double_talk = false;
            self.mic_power = 0;
            self.out_power = 0;
        }

        fn fft1024(self: *const Self, a: *[AEC_N_FFT]C32, inverse: bool) void {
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

        /// 双实数打包单次正向 1024 点 FFT（实部 = r0*w，虚部 = r1*w）。
        fn forwardDualReal(self: *Self, r0: *const [MAX_QUEUE]f32, r1: ?*const [MAX_QUEUE]f32, out0: *[AEC_BINS]C32, out1: ?*[AEC_BINS]C32) void {
            for (0..AEC_N_FFT) |i| {
                const w = self.window[i];
                self.work[i] = .{
                    .re = r0[i] * w,
                    .im = if (r1) |p| p[i] * w else 0,
                };
            }
            self.fft1024(&self.work, false);
            out0[0] = .{ .re = self.work[0].re, .im = 0 };
            out0[AEC_N_FFT / 2] = .{ .re = self.work[AEC_N_FFT / 2].re, .im = 0 };
            if (out1) |o1| {
                o1[0] = .{ .re = self.work[0].im, .im = 0 };
                o1[AEC_N_FFT / 2] = .{ .re = self.work[AEC_N_FFT / 2].im, .im = 0 };
                for (1..AEC_N_FFT / 2) |k| {
                    const zk = self.work[k];
                    const znk = self.work[AEC_N_FFT - k];
                    out0[k] = .{ .re = 0.5 * (zk.re + znk.re), .im = 0.5 * (zk.im - znk.im) };
                    o1[k] = .{ .re = 0.5 * (zk.im + znk.im), .im = 0.5 * (znk.re - zk.re) };
                }
            } else {
                for (1..AEC_N_FFT / 2) |k| {
                    out0[k] = self.work[k];
                }
            }
        }

        /// 单次 8×8 列主元高斯消元，同时回代求解全部 M 个麦克风通道的滤波器系数。
        fn solve(self: *Self, b: usize) void {
            const r = self.rxx[b * AEC_TAPS * AEC_TAPS ..][0 .. AEC_TAPS * AEC_TAPS];
            var trace: f64 = 0;
            for (0..AEC_TAPS) |i| trace += r[i * AEC_TAPS + i].re;
            // 1e-2 对角加载：抑制窄带音乐/静音过渡下 Rxx 病态求逆导致的滤波器爆炸（实机曾飙到 |w|>600 / aec_db=-29dB）
            const reg = trace / @as(f64, AEC_TAPS) * 1e-2 + 1e-12;

            var a: [AEC_TAPS][AEC_TAPS]C64 = undefined;
            var rhs: [AEC_TAPS][M]C64 = undefined;
            for (0..AEC_TAPS) |i| {
                for (0..AEC_TAPS) |j| {
                    const c = r[i * AEC_TAPS + j];
                    var val = C64{ .re = c.re, .im = -c.im }; // conj
                    if (i == j) val.re += reg;
                    a[i][j] = val;
                }
                for (0..M) |m| {
                    const xy_i = self.rxy[(m * AEC_BINS + b) * AEC_TAPS + i];
                    rhs[i][m] = .{ .re = xy_i.re, .im = xy_i.im };
                }
            }

            // 列主元高斯消元（因子分解仅 1 次，同步更新 M 列右端项）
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
                    for (c..AEC_TAPS) |j| std.mem.swap(C64, &a[p][j], &a[c][j]);
                    for (0..M) |m| std.mem.swap(C64, &rhs[p][m], &rhs[c][m]);
                }
                for (c + 1..AEC_TAPS) |i| {
                    const f = a[i][c].div(a[c][c]);
                    for (c..AEC_TAPS) |j| {
                        a[i][j] = a[i][j].sub(f.mul(a[c][j]));
                    }
                    for (0..M) |m| {
                        rhs[i][m] = rhs[i][m].sub(f.mul(rhs[c][m]));
                    }
                }
            }

            for (0..M) |m| {
                const flt = self.filter[(m * AEC_BINS + b) * AEC_TAPS ..][0..AEC_TAPS];
                var flt64: [AEC_TAPS]C64 = undefined;
                var ii: usize = AEC_TAPS;
                var norm_sq: f64 = 0;
                while (ii > 0) {
                    ii -= 1;
                    var s = rhs[ii][m];
                    for (ii + 1..AEC_TAPS) |j| s = s.sub(a[ii][j].mul(flt64[j]));
                    flt64[ii] = s.div(a[ii][ii]);
                    norm_sq += flt64[ii].re * flt64[ii].re + flt64[ii].im * flt64[ii].im;
                }
                // L2 范数上限 12.0：兼顾 ch7/mic 缩放差并杜绝窄带奇异频点放大回声
                const max_norm: f64 = 12.0;
                const scale_w: f64 = if (norm_sq > max_norm * max_norm) max_norm / @sqrt(norm_sq) else 1.0;
                for (0..AEC_TAPS) |ti| {
                    flt[ti] = .{
                        .re = @floatCast(flt64[ti].re * scale_w),
                        .im = @floatCast(flt64[ti].im * scale_w),
                    };
                }
            }
        }

        fn processFrame(self: *Self) void {
            // 双实数配对正向 FFT：M=6 + 1 ref 仅需 4 次 1024 点 FFT（而非 7 次）
            self.forwardDualReal(&self.ref_buf, &self.mic_buf[0], &self.x_bins, &self.y_bins[0]);
            var mi: usize = 1;
            while (mi + 1 < M) : (mi += 2) {
                self.forwardDualReal(&self.mic_buf[mi], &self.mic_buf[mi + 1], &self.y_bins[mi], &self.y_bins[mi + 1]);
            }
            if (mi < M) {
                self.forwardDualReal(&self.mic_buf[mi], null, &self.y_bins[mi], null);
            }

            self.ref_active = false;
            for (AEC_N_FFT - AEC_HOP..AEC_N_FFT) |i| {
                if (@abs(self.ref_buf[i]) > 2.0) {
                    self.ref_active = true;
                    break;
                }
            }

            // 1) 更新共享参考历史，计算各麦线性回声预测与误差（取通道平均能量对齐单麦门限）
            var echo_e_sum: f64 = 0;
            var err_e_sum: f64 = 0;
            for (0..AEC_BINS) |b| {
                const h = self.history[b * AEC_TAPS ..][0..AEC_TAPS];
                var i: usize = AEC_TAPS - 1;
                while (i > 0) : (i -= 1) h[i] = h[i - 1];
                h[0] = self.x_bins[b];

                var bin_echo_e: f32 = 0;
                var bin_err_e: f32 = 0;
                for (0..M) |m| {
                    var echo = C32{};
                    const flt = self.filter[(m * AEC_BINS + b) * AEC_TAPS ..][0..AEC_TAPS];
                    for (0..AEC_TAPS) |ti| echo = echo.add(flt[ti].mul(h[ti]));
                    const err_b = self.y_bins[m][b].sub(echo);
                    self.err_bins[m][b] = err_b;
                    bin_echo_e += echo.re * echo.re + echo.im * echo.im;
                    bin_err_e += err_b.re * err_b.re + err_b.im * err_b.im;
                }
                echo_e_sum += @as(f64, bin_echo_e);
                err_e_sum += @as(f64, bin_err_e);
            }
            const inv_m: f64 = 1.0 / @as(f64, @floatFromInt(M));
            const echo_e = echo_e_sum * inv_m;
            const err_e = err_e_sum * inv_m;

            // 2) 单讲残余比基线 DTD：前 64 帧 (~1.0s) 禁冻结确保外放冷启动 <0.4s 快速收敛；
            //    持续冻结 >75 帧 (~1.2s) 判定为声学路径/曲目突变，进入 48 帧连续快求解重收敛窗。
            var dt_detected = false;
            if (self.reconverge_hold > 0) {
                self.reconverge_hold -= 1;
                self.double_talk = false;
                self.dtd_hold = 0;
                self.dtd_consec = 0;
            } else if (self.ref_active and self.frames >= 64) {
                const dt_thresh = @max(4.5 * self.erle_ratio_floor * echo_e, 2.0e8);
                if (err_e > dt_thresh and echo_e > 1e7) {
                    dt_detected = true;
                    self.dtd_hold = 10; // ~160ms 拖尾
                    if (self.dtd_consec < 65535) self.dtd_consec += 1;
                } else {
                    self.dtd_consec = 0;
                    if (self.dtd_hold > 0) self.dtd_hold -= 1;
                }
                if (self.dtd_consec > 75) {
                    self.reconverge_hold = 48;
                    self.erle_ratio_floor = 0.35;
                    self.double_talk = false;
                    self.dtd_hold = 0;
                    self.dtd_consec = 0;
                } else {
                    self.double_talk = dt_detected or self.dtd_hold > 0;
                }
                if (!self.double_talk and echo_e > 1e8) {
                    const cur_ratio = std.math.clamp(err_e / (echo_e + 1e-3), 0.04, 0.40);
                    const alpha: f64 = if (cur_ratio < self.erle_ratio_floor) 0.04 else 0.008;
                    self.erle_ratio_floor = std.math.clamp(
                        (1.0 - alpha) * self.erle_ratio_floor + alpha * cur_ratio,
                        0.04,
                        0.40,
                    );
                }
            } else {
                self.double_talk = false;
                self.dtd_consec = 0;
                if (!self.ref_active) self.dtd_hold = 0;
            }

            const allow_adapt = self.ref_active and !self.double_talk;
            // 两段式遗忘因子快启动与重收敛快求解（reconverge 前 24 帧用 0.90 迅速冲掉旧路径矩阵）
            const eff_lam: f32 = if (self.frames < 32 or self.reconverge_hold > 24)
                0.90
            else if (self.frames < 96 or self.reconverge_hold > 0)
                0.96
            else
                self.lam;
            const solve_step: u64 = if (self.frames < 64 or self.reconverge_hold > 0)
                2
            else if (self.frames < 96)
                AEC_SOLVE_EVERY
            else
                8;
            const do_solve = allow_adapt and self.frames >= 16 and (self.frames % solve_step == 0);
            const one_minus_lam: f32 = 1.0 - eff_lam;

            // 3) 自适应更新（共享 Rxx 仅算 1 次）——移除 RES 谱减，完整保留清辅音 x/zh
            for (0..AEC_BINS) |b| {
                const h = self.history[b * AEC_TAPS ..][0..AEC_TAPS];
                if (allow_adapt) {
                    const r = self.rxx[b * AEC_TAPS * AEC_TAPS ..][0 .. AEC_TAPS * AEC_TAPS];
                    for (0..AEC_TAPS) |ri| {
                        const h_ri = h[ri];
                        const diag_p = (h_ri.re * h_ri.re + h_ri.im * h_ri.im) * one_minus_lam;
                        r[ri * AEC_TAPS + ri] = .{
                            .re = r[ri * AEC_TAPS + ri].re * eff_lam + diag_p,
                            .im = 0,
                        };
                        for (ri + 1..AEC_TAPS) |rj| {
                            const hh = h_ri.mul(h[rj].conj()).scale(one_minus_lam);
                            const upd = r[ri * AEC_TAPS + rj].scale(eff_lam).add(hh);
                            r[ri * AEC_TAPS + rj] = upd;
                            r[rj * AEC_TAPS + ri] = upd.conj();
                        }
                        const h_ri_conj = h_ri.conj().scale(one_minus_lam);
                        for (0..M) |m| {
                            const xy = self.rxy[(m * AEC_BINS + b) * AEC_TAPS + ri];
                            self.rxy[(m * AEC_BINS + b) * AEC_TAPS + ri] = xy.scale(eff_lam).add(self.y_bins[m][b].mul(h_ri_conj));
                        }
                    }
                    if (do_solve) self.solve(b);
                }
                // 组级频点防放大保护：若某频点消后多麦总能量反而大于原始总能量，整体回退原谱，
                // 既 100% 保持 6 麦相位一致性供波束成形使用，又杜绝瞬态/窄带回声被放大压死 AGC。
                var bin_y_p: f32 = 0;
                var bin_e_p: f32 = 0;
                for (0..M) |m| {
                    const yb = self.y_bins[m][b];
                    const eb = self.err_bins[m][b];
                    bin_y_p += yb.re * yb.re + yb.im * yb.im;
                    bin_e_p += eb.re * eb.re + eb.im * eb.im;
                }
                if (bin_e_p <= bin_y_p) {
                    for (0..M) |m| {
                        self.y_bins[m][b] = self.err_bins[m][b];
                    }
                }
            }
            if (allow_adapt) self.frames += 1;

            // 配对逆向 IFFT：两路实信号 Hermitian 谱合并 Y_a + j*Y_b 一次变换（M=6 仅需 3 次 IFFT）
            const inv_n: f32 = 1.0 / @as(f32, AEC_N_FFT);
            mi = 0;
            while (mi < M) : (mi += 2) {
                const has_pair = (mi + 1 < M);
                if (has_pair) {
                    const ya = &self.y_bins[mi];
                    const yb = &self.y_bins[mi + 1];
                    self.work[0] = .{ .re = ya[0].re, .im = yb[0].re };
                    self.work[AEC_N_FFT / 2] = .{ .re = ya[AEC_N_FFT / 2].re, .im = yb[AEC_N_FFT / 2].re };
                    for (1..AEC_N_FFT / 2) |k| {
                        const a = ya[k];
                        const b_c = yb[k];
                        self.work[k] = .{ .re = a.re - b_c.im, .im = a.im + b_c.re };
                        self.work[AEC_N_FFT - k] = .{ .re = a.re + b_c.im, .im = -a.im + b_c.re };
                    }
                } else {
                    const ya = &self.y_bins[mi];
                    for (0..AEC_BINS) |k| self.work[k] = ya[k];
                    for (1..AEC_N_FFT / 2) |k| self.work[AEC_N_FFT - k] = ya[k].conj();
                }
                self.fft1024(&self.work, true);
                for (0..AEC_N_FFT) |i| {
                    const wi = inv_n * self.window[i];
                    self.overlap[mi][i] += self.work[i].re * wi;
                    if (has_pair) self.overlap[mi + 1][i] += self.work[i].im * wi;
                }
            }

            for (0..AEC_N_FFT) |i| {
                self.norm[i] += self.window[i] * self.window[i];
            }

            var mp_sum: f64 = 0;
            var op_sum: f64 = 0;
            for (0..AEC_HOP) |i| {
                const inv_norm: f32 = if (self.norm[i] >= 0.25) 1.0 / self.norm[i] else 0.0;
                for (0..M) |m| {
                    const o: f32 = self.overlap[m][i] * inv_norm;
                    if (self.out_len < MAX_QUEUE) {
                        self.out_pending[m][self.out_len] = o;
                    }
                    mp_sum += @as(f64, self.mic_buf[m][i]) * @as(f64, self.mic_buf[m][i]);
                    op_sum += @as(f64, o) * @as(f64, o);
                }
                if (self.out_len < MAX_QUEUE) self.out_len += 1;
            }
            for (0..M) |m| {
                std.mem.copyForwards(f32, self.overlap[m][0 .. AEC_N_FFT - AEC_HOP], self.overlap[m][AEC_HOP..AEC_N_FFT]);
                @memset(self.overlap[m][AEC_N_FFT - AEC_HOP .. AEC_N_FFT], 0);
            }
            std.mem.copyForwards(f32, self.norm[0 .. AEC_N_FFT - AEC_HOP], self.norm[AEC_HOP..AEC_N_FFT]);
            @memset(self.norm[AEC_N_FFT - AEC_HOP .. AEC_N_FFT], 0);

            if (self.ref_active and self.frames >= 4) {
                const denom = @as(f64, AEC_HOP) * @as(f64, @floatFromInt(M));
                self.mic_power = 0.95 * self.mic_power + 0.05 * mp_sum / denom;
                self.out_power = 0.95 * self.out_power + 0.05 * op_sum / denom;
            }
        }

        /// 单通道接口（M == 1）：零堆分配处理 16kHz mono mic + ref。
        pub fn process(self: *Self, mic: []const i16, ref: []const i16, out: []i16) void {
            comptime std.debug.assert(M == 1);
            const n = @min(mic.len, @min(ref.len, out.len));
            var pos: usize = 0;
            while (pos < n) {
                const avail = MAX_QUEUE - self.buf_len;
                const take = @min(avail, n - pos);
                for (0..take) |i| {
                    self.mic_buf[0][self.buf_len + i] = @floatFromInt(mic[pos + i]);
                    self.ref_buf[self.buf_len + i] = @floatFromInt(ref[pos + i]);
                }
                self.buf_len += take;

                while (self.buf_len >= AEC_N_FFT) {
                    self.processFrame();
                    const rem = self.buf_len - AEC_HOP;
                    std.mem.copyForwards(f32, self.mic_buf[0][0..rem], self.mic_buf[0][AEC_HOP..self.buf_len]);
                    std.mem.copyForwards(f32, self.ref_buf[0..rem], self.ref_buf[AEC_HOP..self.buf_len]);
                    self.buf_len = rem;
                }

                const emit = @min(take, self.out_len);
                for (0..emit) |i| {
                    out[pos + i] = @intFromFloat(@round(std.math.clamp(self.out_pending[0][i], -32768.0, 32767.0)));
                }
                if (emit < take) @memset(out[pos + emit .. pos + take], 0);
                const rem_out = self.out_len - emit;
                std.mem.copyForwards(f32, self.out_pending[0][0..rem_out], self.out_pending[0][emit..self.out_len]);
                self.out_len = rem_out;

                pos += take;
            }
        }

        /// 六麦就地消除接口（M == 6）：读取 8ch 交织帧的 ch0..ch5 与参考 ch7，
        /// 消除回声后将 6 通道相位一致的干净信号原位写回 ch0..ch5，供 12 向波束成形使用。
        pub fn process8chInPlace(self: *Self, interleaved_16k_8ch: []i16) void {
            comptime std.debug.assert(M == 6);
            const frames = interleaved_16k_8ch.len / 8;
            var pos: usize = 0;
            while (pos < frames) {
                const avail = MAX_QUEUE - self.buf_len;
                const take = @min(avail, frames - pos);
                for (0..take) |i| {
                    const row = interleaved_16k_8ch[(pos + i) * 8 ..];
                    inline for (0..6) |m| {
                        self.mic_buf[m][self.buf_len + i] = @floatFromInt(row[m]);
                    }
                    self.ref_buf[self.buf_len + i] = @floatFromInt(row[7]);
                }
                self.buf_len += take;

                while (self.buf_len >= AEC_N_FFT) {
                    self.processFrame();
                    const rem = self.buf_len - AEC_HOP;
                    inline for (0..6) |m| {
                        std.mem.copyForwards(f32, self.mic_buf[m][0..rem], self.mic_buf[m][AEC_HOP..self.buf_len]);
                    }
                    std.mem.copyForwards(f32, self.ref_buf[0..rem], self.ref_buf[AEC_HOP..self.buf_len]);
                    self.buf_len = rem;
                }

                const emit = @min(take, self.out_len);
                for (0..emit) |i| {
                    const row = interleaved_16k_8ch[(pos + i) * 8 ..];
                    inline for (0..6) |m| {
                        row[m] = @intFromFloat(@round(std.math.clamp(self.out_pending[m][i], -32768.0, 32767.0)));
                    }
                }
                for (emit..take) |i| {
                    const row = interleaved_16k_8ch[(pos + i) * 8 ..];
                    inline for (0..6) |m| row[m] = 0;
                }
                const rem_out = self.out_len - emit;
                inline for (0..6) |m| {
                    std.mem.copyForwards(f32, self.out_pending[m][0..rem_out], self.out_pending[m][emit..self.out_len]);
                }
                self.out_len = rem_out;

                pos += take;
            }
        }

        pub fn reductionDb(self: *const Self) f64 {
            if (self.mic_power <= 0 or self.out_power <= 0) return -1.0;
            return 10.0 * @log10(self.mic_power / self.out_power);
        }
    };
}

pub const SubbandAec = SubbandAecBank(1);
pub const MultiMicSubbandAec = SubbandAecBank(6);

/// 检测 16kHz 8ch 交织帧的 ch7 回采参考是否活跃（任一 `|ref| > 4`）。
pub fn hasActiveRefCh7(interleaved_16k_8ch: []const i16) bool {
    const frames = interleaved_16k_8ch.len / 8;
    for (0..frames) |t| {
        const r = interleaved_16k_8ch[t * 8 + 7];
        if (r > 4 or r < -4) return true;
    }
    return false;
}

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
        self.processMode(samples, false);
    }

    /// 远场增强因果 AGC：`aec_active` 时收紧增益上限避免放大残余回声；
    /// `s32_shift <= 12` 安静态提升 target_rms=0.085 / max_gain=22.0 / quiet_max=13.0 / attack=0.18，
    /// 播报期保持 10×/7× 防推高回声。
    pub fn processMode(self: *KwsAgc, samples: []i16, aec_active: bool) void {
        self.processModeShift(samples, aec_active, 13);
    }

    pub fn processModeShift(self: *KwsAgc, samples: []i16, aec_active: bool, s32_shift: u5) void {
        self.processModeShiftTuned(samples, aec_active, s32_shift, 0.085, 22.0);
    }

    pub fn processModeShiftTuned(
        self: *KwsAgc,
        samples: []i16,
        aec_active: bool,
        s32_shift: u5,
        idle_target_rms: f64,
        idle_max_gain: f64,
    ) void {
        const hi_shift = s32_shift <= 12;
        const eff_target = std.math.clamp(idle_target_rms, 0.03, 0.20);
        const eff_max = std.math.clamp(idle_max_gain, 8.0, 30.0);
        const target_rms: f64 = if (hi_shift and !aec_active) eff_target else 0.075;
        const max_gain: f64 = if (hi_shift)
            (if (aec_active) 10.0 else eff_max)
        else
            (if (aec_active) 14.0 else 20.0);
        const quiet_max_gain: f64 = if (hi_shift)
            (if (aec_active) 7.0 else @min(eff_max, 13.0 * (eff_max / 22.0)))
        else
            (if (aec_active) 10.0 else 14.0);
        const quiet_env_thresh: f64 = if (hi_shift) 2.0e-6 else 5.0e-7;
        const attack_alpha: f64 = if (hi_shift and !aec_active) 0.18 else 0.09;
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
            const max_g: f64 = if (self.envelope < quiet_env_thresh) quiet_max_gain else max_gain;
            const desired = std.math.clamp(target_rms / @max(@sqrt(self.envelope), 1e-6), 1.0, max_g);
            // 加快上升沿（shift<=12 安静态 0.16，其余 0.09），保留快速回落 0.50 保护首字不削波
            const gain_alpha: f64 = if (desired < self.gain) 0.50 else attack_alpha;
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

/// 唤醒后上行 ASR 保守底噪 + 远场语音平滑自适应增益（热路径零堆分配）：
/// - `wake_playing`（播「我在」期间）：固定 1.5× 防回声冲爆；
/// - `in_post_wake && !wake_playing`：
///   * 纯室温底噪 (<25 RMS) 保持 6.5×（稳低于 server-go 的 rms_threshold=0.013）；
///   * 远场弱音节过渡 (25..45 RMS) 平滑线性拉升 6.5× → 10.5×（防连说弱起音掉成 short speech）；
///   * 真语音 (>=45 RMS) 平滑自适应 10.5× → 15.0×，受 26000 S16 峰值封顶保护。
/// - 非唤醒期：`hw_playing` 3.5×，静默 8.0×。
pub fn computeFarFieldAsrGain(samples: []const i16, wake_playing: bool, in_post_wake: bool, hw_playing: bool) f32 {
    return computeFarFieldAsrGainTuned(samples, wake_playing, in_post_wake, hw_playing, 13, 25.0, 15.0);
}

/// 可调参 + `s32_shift` 感知的唤醒后上行 ASR 增益（热路径零堆分配）：
/// - `wake_playing`：固定 1.5×；
/// - `s32_shift <= 12`（安静波束 RMS≈56..72 S16）：底噪区 base=3.25×、过渡 mid=7.5×（跨度 18）、target=3200/rms（跨度 18）、
///   闲置 4.0×/播歌 2.0×，确保 quiet_rms=70 时安静底噪稳低于 server-go rms_threshold=0.013，远场 RMS=72..120 迅速拉至 7.5×..13.5×；
/// - `s32_shift == 13`：base=6.5×、mid=10.5×、闲置 8.0×/播歌 3.5×；
/// - `max_gain_in` 网页端可调（8.0..18.0），并受 26000 S16 峰值封顶保护。
pub fn computeFarFieldAsrGainTuned(
    samples: []const i16,
    wake_playing: bool,
    in_post_wake: bool,
    hw_playing: bool,
    s32_shift: u5,
    quiet_rms_in: f32,
    max_gain_in: f32,
) f32 {
    if (wake_playing) return 1.5;
    const hi_shift = s32_shift <= 12;
    if (!in_post_wake) {
        return if (hi_shift)
            (if (hw_playing) @as(f32, 2.0) else @as(f32, 4.0))
        else
            (if (hw_playing) @as(f32, 3.5) else @as(f32, 8.0));
    }
    const base_gain: f64 = if (hi_shift) 3.25 else 6.5;
    const mid_gain: f64 = if (hi_shift) 7.5 else 10.5;
    const max_gain: f64 = @max(mid_gain, @as(f64, std.math.clamp(max_gain_in, 8.0, 18.0)));
    const q_rms: f64 = std.math.clamp(@as(f64, quiet_rms_in), 10.0, 200.0);
    const trans_span: f64 = if (hi_shift) 18.0 else 20.0;
    if (samples.len == 0) return @floatCast(base_gain);
    var sum_sq: f64 = 0;
    var peak: f64 = 0;
    for (samples) |s| {
        const v: f64 = @floatFromInt(s);
        sum_sq += v * v;
        const av = @abs(v);
        if (av > peak) peak = av;
    }
    const rms = @sqrt(sum_sq / @as(f64, @floatFromInt(samples.len)));
    if (rms < q_rms) return @floatCast(base_gain);
    const desired: f64 = if (rms < q_rms + trans_span)
        base_gain + ((rms - q_rms) / trans_span) * (mid_gain - base_gain)
    else blk: {
        const target_num: f64 = if (hi_shift) 3200.0 else 1800.0;
        const ramp_span: f64 = if (hi_shift) 18.0 else 25.0;
        const target_gain: f64 = std.math.clamp(target_num / rms, mid_gain, max_gain);
        const ramp: f64 = std.math.clamp((rms - (q_rms + trans_span)) / ramp_span, 0.0, 1.0);
        break :blk mid_gain + ramp * (target_gain - mid_gain);
    };
    const peak_cap: f64 = if (peak > 1.0) std.math.clamp(26000.0 / peak, 1.0, max_gain) else max_gain;
    return @floatCast(@min(desired, peak_cap));
}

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

test "KwsAgc far-field fast attack boosts weak voice and caps playback gain" {
    // 1) 安静室温（2s, amp=10）预热后稳态爬升至 quiet_max_gain=14.0；随后 150ms 弱远场人声（RMS ≈ 28.3 S16）快速拉升至 >16×
    var agc = KwsAgc{};
    var room: [32000]i16 = undefined;
    for (&room, 0..) |*s, i| s.* = if ((i & 1) == 0) 10 else -10;
    agc.processMode(&room, false);
    try std.testing.expect(agc.gain > 12.0 and agc.gain <= 14.01);

    var weak: [2400]i16 = undefined;
    for (&weak, 0..) |*s, i| {
        const ang = 2.0 * std.math.pi * 650.0 * @as(f32, @floatFromInt(i)) / 16000.0;
        s.* = @intFromFloat(@round(@sin(ang) * 40.0)); // RMS ≈ 28.3 S16 -> env ≈ 7.4e-7 > 5.0e-7
    }
    agc.processMode(&weak, false);
    try std.testing.expect(agc.gain > 16.0 and agc.gain <= 20.0);

    // 2) 播报期（aec_active=true）增益上限收紧至 14.0×（静默底噪 10.0×），防止放大残余回声
    var agc_pb = KwsAgc{};
    var quiet: [32000]i16 = undefined;
    for (&quiet, 0..) |*s, i| s.* = if ((i & 1) == 0) 8 else -8;
    agc_pb.processMode(&quiet, true);
    try std.testing.expect(agc_pb.gain <= 10.01);

    // 3) computeFarFieldAsrGain：wake_playing 锁定 1.5×；室温底噪 rms=15 保守 6.5× 不过 VAD (0.013)；
    //    远场弱音节 rms=35 平滑过渡至 8.5×；真语音 rms=80 拉升至 15.0×；近讲大声受 26000 峰值封顶。
    var room_noise: [160]i16 = @splat(15);
    const noise_g = computeFarFieldAsrGain(&room_noise, false, true, false);
    try std.testing.expectEqual(@as(f32, 6.5), noise_g);
    try std.testing.expect((15.0 * noise_g) / 32768.0 < 0.013);
    try std.testing.expectEqual(@as(f32, 1.5), computeFarFieldAsrGain(&room_noise, true, true, false));
    try std.testing.expectEqual(@as(f32, 3.5), computeFarFieldAsrGain(&room_noise, false, false, true));
    try std.testing.expectEqual(@as(f32, 8.0), computeFarFieldAsrGain(&room_noise, false, false, false));

    var weak_syllable: [160]i16 = @splat(35);
    try std.testing.expectApproxEqAbs(@as(f32, 8.5), computeFarFieldAsrGain(&weak_syllable, false, true, false), 1e-4);

    var far_voice: [160]i16 = @splat(80);
    try std.testing.expectEqual(@as(f32, 15.0), computeFarFieldAsrGain(&far_voice, false, true, true));

    var loud_buf: [160]i16 = @splat(6000);
    const loud_g = computeFarFieldAsrGain(&loud_buf, false, true, false);
    try std.testing.expect(loud_g > 4.0 and loud_g < 4.5);

    // 4) s32_shift=12 (+6dB)：quiet_rms=70, max_gain=13.5 曲线验证——安静波束 rms=65 稳低于 0.013；
    //    过渡上沿 rms=88 达 7.5×；远场 rms=110 迅速拉升至 13.5×；中近场 rms=300 回落至 3200/300≈10.67×；AGC 上限收敛至 14.0/10.0
    var q12: [160]i16 = @splat(65);
    const q12_g = computeFarFieldAsrGainTuned(&q12, false, true, false, 12, 70.0, 13.5);
    try std.testing.expectEqual(@as(f32, 3.25), q12_g);
    try std.testing.expect((65.0 * q12_g) / 32768.0 < 0.013);
    try std.testing.expectEqual(@as(f32, 4.0), computeFarFieldAsrGainTuned(&q12, false, false, false, 12, 70.0, 13.5));
    var m12: [160]i16 = @splat(88);
    try std.testing.expectApproxEqAbs(@as(f32, 7.5), computeFarFieldAsrGainTuned(&m12, false, true, false, 12, 70.0, 13.5), 1e-4);
    var v12: [160]i16 = @splat(110);
    try std.testing.expectEqual(@as(f32, 13.5), computeFarFieldAsrGainTuned(&v12, false, true, false, 12, 70.0, 13.5));
    var mid12: [160]i16 = @splat(300);
    try std.testing.expectApproxEqAbs(@as(f32, 3200.0 / 300.0), computeFarFieldAsrGainTuned(&mid12, false, true, false, 12, 70.0, 13.5), 1e-3);
    var loud12: [160]i16 = @splat(6000);
    const loud12_g = computeFarFieldAsrGainTuned(&loud12, false, true, false, 12, 70.0, 13.5);
    try std.testing.expect(loud12_g > 4.0 and loud12_g < 4.5);

    var agc12 = KwsAgc{};
    var room12: [32000]i16 = undefined;
    for (&room12, 0..) |*s, i| s.* = if ((i & 1) == 0) 60 else -60;
    agc12.processModeShift(&room12, false, 12);
    try std.testing.expect(agc12.gain > 12.0 and agc12.gain <= 22.01);
    var weak12: [2400]i16 = undefined;
    for (&weak12, 0..) |*s, i| {
        const ang = 2.0 * std.math.pi * 650.0 * @as(f32, @floatFromInt(i)) / 16000.0;
        s.* = @intFromFloat(@round(@sin(ang) * 140.0)); // RMS ≈ 99 S16 -> env ≈ 9.1e-6 > 2.0e-6
    }
    agc12.processModeShift(&weak12, false, 12);
    try std.testing.expect(agc12.gain > 18.0 and agc12.gain <= 22.01);
    var agc12_pb = KwsAgc{};
    agc12_pb.processModeShift(&room12, true, 12);
    try std.testing.expect(agc12_pb.gain <= 10.01);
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

test "MultiMicSubbandAec cancels strong echo across 6 mics and preserves -15dB SIR double-talk" {
    const gpa = std.testing.allocator;
    var aec = try MultiMicSubbandAec.init(gpa);
    defer aec.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0x6AEC);
    const rnd = prng.random();

    const total = 16000 * 3;
    const ref = try gpa.alloc(i16, total);
    defer gpa.free(ref);
    const buf = try gpa.alloc(i16, total * 8);
    defer gpa.free(buf);
    const near = try gpa.alloc(i16, total);
    defer gpa.free(near);

    for (ref) |*r| r.* = rnd.intRangeAtMost(i16, -12000, 12000);
    // 6 个麦克风各自略微不同的声学回声路径
    const gains = [6]f64{ 0.55, 0.52, 0.58, 0.49, 0.54, 0.51 };
    const delays = [6]usize{ 30, 32, 34, 31, 33, 35 };

    // 第 2 秒起叠加 -15 dB SIR 的 3800Hz 近端清辅音频段信号（原 lag-0 盲区频点）
    // echo RMS ≈ 12000/sqrt(3) * 0.53 ≈ 3670; -15dB -> near RMS ≈ 652 -> amp ≈ 922
    const dt_start: usize = 16000 * 2;
    @memset(near, 0);
    for (dt_start..total) |i| {
        const ang = 2.0 * std.math.pi * 3800.0 * @as(f64, @floatFromInt(i - dt_start)) / 16000.0;
        near[i] = @intFromFloat(@round(@sin(ang) * 920.0));
    }
    for (0..total) |i| {
        for (0..6) |m| {
            var e: f64 = @floatFromInt(near[i]);
            const d = delays[m];
            if (i >= d) e += gains[m] * @as(f64, @floatFromInt(ref[i - d]));
            if (i >= d + 13) e -= 0.22 * @as(f64, @floatFromInt(ref[i - d - 13]));
            buf[i * 8 + m] = @intFromFloat(@round(std.math.clamp(e, -32768.0, 32767.0)));
        }
        buf[i * 8 + 6] = 0;
        buf[i * 8 + 7] = ref[i];
    }

    var pos: usize = 0;
    while (pos < dt_start) : (pos += 1440) {
        const n = @min(@as(usize, 1440), dt_start - pos);
        aec.process8chInPlace(buf[pos * 8 .. (pos + n) * 8]);
    }
    const single_talk_erle = aec.reductionDb();
    try std.testing.expect(single_talk_erle >= 20.0);

    while (pos < total) : (pos += 1440) {
        const n = @min(@as(usize, 1440), total - pos);
        aec.process8chInPlace(buf[pos * 8 .. (pos + n) * 8]);
    }

    // 验证 ch0..ch5 均保留 >= 70% 近端 3.8kHz 清辅音能量（即使在 -15dB SIR 下也完整保留不削毁）
    const eval_start = dt_start + 3200;
    var near_sq: f64 = 0;
    var out_sq: f64 = 0;
    for (eval_start..total) |i| {
        const nv: f64 = @floatFromInt(near[i]);
        near_sq += nv * nv;
        const ov: f64 = @floatFromInt(buf[i * 8 + 2]);
        out_sq += ov * ov;
    }
    const near_rms = @sqrt(near_sq / @as(f64, @floatFromInt(total - eval_start)));
    const out_rms = @sqrt(out_sq / @as(f64, @floatFromInt(total - eval_start)));
    try std.testing.expect(out_rms >= near_rms * 0.70);

    // 另验证常规双讲（-5dB SIR，高于 [0.04, 0.40] * 4.5 抗误锁门限）必触发 DTD 冻结
    var saw_dt = false;
    for (0..16000) |i| {
        const ang = 2.0 * std.math.pi * 3800.0 * @as(f64, @floatFromInt(i)) / 16000.0;
        const loud_near: f64 = @sin(ang) * 3000.0;
        for (0..6) |m| {
            var e: f64 = loud_near;
            const d = delays[m];
            if (i >= d) e += gains[m] * @as(f64, @floatFromInt(ref[i - d]));
            if (i >= d + 13) e -= 0.22 * @as(f64, @floatFromInt(ref[i - d - 13]));
            buf[i * 8 + m] = @intFromFloat(@round(std.math.clamp(e, -32768.0, 32767.0)));
        }
        buf[i * 8 + 6] = 0;
        buf[i * 8 + 7] = ref[i];
    }
    pos = 0;
    while (pos < 16000) : (pos += 1440) {
        const n = @min(@as(usize, 1440), 16000 - pos);
        aec.process8chInPlace(buf[pos * 8 .. (pos + n) * 8]);
        if (aec.double_talk) saw_dt = true;
    }
    try std.testing.expect(saw_dt);
}

test "MultiMicSubbandAec never amplifies uncorrelated narrowband music intro" {
    const gpa = std.testing.allocator;
    var aec = try MultiMicSubbandAec.init(gpa);
    defer aec.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0x9015);
    const rnd = prng.random();

    const total = 16000 * 3;
    const buf = try gpa.alloc(i16, total * 8);
    defer gpa.free(buf);
    for (0..total) |i| {
        const t = @as(f64, @floatFromInt(i)) / 16000.0;
        // 模拟静音/轻前奏 -> 突发响亮窄带音符（弱 ch7 + 不相关背景噪声）
        const amp: f64 = if (i < 16000) 12.0 else 400.0;
        const ref_s = @sin(2.0 * std.math.pi * 880.0 * t) * amp + @sin(2.0 * std.math.pi * 1320.0 * t) * (amp * 0.5);
        for (0..6) |m| {
            const noise: f64 = @floatFromInt(rnd.intRangeAtMost(i16, -90, 90));
            buf[i * 8 + m] = @intFromFloat(@round(std.math.clamp(noise + 0.1 * ref_s, -32768.0, 32767.0)));
        }
        buf[i * 8 + 6] = 0;
        buf[i * 8 + 7] = @intFromFloat(@round(std.math.clamp(ref_s, -32768.0, 32767.0)));
    }
    var pos: usize = 0;
    while (pos < total) : (pos += 1440) {
        const n = @min(@as(usize, 1440), total - pos);
        aec.process8chInPlace(buf[pos * 8 .. (pos + n) * 8]);
        if (aec.frames >= 8) {
            try std.testing.expect(aec.reductionDb() >= -0.5);
        }
    }
}

test "MultiMicSubbandAec fast cold-start (<0.77s) and room-shift reconverge without DTD deadlock" {
    const gpa = std.testing.allocator;
    var aec = try MultiMicSubbandAec.init(gpa);
    defer aec.deinit(gpa);

    var prng = std.Random.DefaultPrng.init(0xC01D);
    const rnd = prng.random();

    const total = 16000 * 5; // 5 秒动态包络宽带外放（模拟故事/音乐冷启动 + 声学路径突变）
    const ref = try gpa.alloc(i16, total);
    defer gpa.free(ref);
    const buf = try gpa.alloc(i16, total * 8);
    defer gpa.free(buf);

    // 模拟带强动态包络的播放音频，令第 16 帧瞬时残差偏高（旧代码在 frames==17 直接锁死 5 分钟）
    for (0..total) |i| {
        const t = @as(f64, @floatFromInt(i)) / 16000.0;
        const env = 0.35 + 0.65 * @abs(@sin(2.0 * std.math.pi * 1.4 * t));
        const white: f64 = @floatFromInt(rnd.intRangeAtMost(i16, -12000, 12000));
        ref[i] = @intFromFloat(@round(std.math.clamp(white * env, -32768.0, 32767.0)));
    }

    const shift_at: usize = 120 * AEC_HOP; // ~1.92s（120 帧）处翻转/移位房间回声路径
    const delays_a = [6]usize{ 30, 32, 34, 31, 33, 35 };
    const delays_b = [6]usize{ 52, 54, 56, 53, 55, 57 };
    const gains = [6]f64{ 0.55, 0.52, 0.58, 0.49, 0.54, 0.51 };

    for (0..total) |i| {
        for (0..6) |m| {
            var e: f64 = 0;
            if (i < shift_at) {
                const d = delays_a[m];
                if (i >= d) e += gains[m] * @as(f64, @floatFromInt(ref[i - d]));
                if (i >= d + 13) e -= 0.22 * @as(f64, @floatFromInt(ref[i - d - 13]));
            } else {
                const d = delays_b[m];
                if (i >= d) e -= gains[m] * @as(f64, @floatFromInt(ref[i - d]));
                if (i >= d + 19) e += 0.26 * @as(f64, @floatFromInt(ref[i - d - 19]));
            }
            buf[i * 8 + m] = @intFromFloat(@round(std.math.clamp(e, -32768.0, 32767.0)));
        }
        buf[i * 8 + 6] = 0;
        buf[i * 8 + 7] = ref[i];
    }

    // 1) 冷启动 48 帧（0.77s = 12288 样本）内瞬时 ERLE 必须达到 >=14 dB（EMA 因含 frames 4..16 未收敛期历史，延至 119 帧验证 >=14 dB）
    var pos: usize = 0;
    const cold_end = 48 * AEC_HOP;
    var last_inst_db: f64 = 0;
    while (pos < cold_end) : (pos += AEC_HOP) {
        var in_sq: f64 = 0;
        var out_sq: f64 = 0;
        for (0..AEC_HOP) |i| {
            const iv: f64 = @floatFromInt(buf[(pos + i) * 8 + 2]);
            in_sq += iv * iv;
        }
        aec.process8chInPlace(buf[pos * 8 .. (pos + AEC_HOP) * 8]);
        for (0..AEC_HOP) |i| {
            const ov: f64 = @floatFromInt(buf[(pos + i) * 8 + 2]);
            out_sq += ov * ov;
        }
        last_inst_db = if (out_sq > 0) 10.0 * @log10(in_sq / out_sq) else 99.0;
    }
    try std.testing.expect(last_inst_db >= 14.0);

    // 运行至第 120 帧前确认累积 EMA ERLE >= 14 dB（实测 ~23.8 dB）
    while (pos < shift_at) : (pos += AEC_HOP) {
        aec.process8chInPlace(buf[pos * 8 .. (pos + AEC_HOP) * 8]);
    }
    try std.testing.expect(aec.reductionDb() >= 14.0);

    // 2) 第 120 帧发生路径翻转，随后最多 80+48=128 帧（~2s）内自动触发 reconverge_hold 并恢复瞬时 ERLE >=14 dB
    const reconv_check = shift_at + 140 * AEC_HOP;
    var saw_reconv = false;
    var post_inst_db: f64 = 0;
    while (pos < reconv_check) : (pos += AEC_HOP) {
        var in_sq: f64 = 0;
        var out_sq: f64 = 0;
        for (0..AEC_HOP) |i| {
            const iv: f64 = @floatFromInt(buf[(pos + i) * 8 + 2]);
            in_sq += iv * iv;
        }
        aec.process8chInPlace(buf[pos * 8 .. (pos + AEC_HOP) * 8]);
        for (0..AEC_HOP) |i| {
            const ov: f64 = @floatFromInt(buf[(pos + i) * 8 + 2]);
            out_sq += ov * ov;
        }
        post_inst_db = if (out_sq > 0) 10.0 * @log10(in_sq / out_sq) else 99.0;
        if (pos >= shift_at and aec.reconverge_hold > 0) saw_reconv = true;
    }
    try std.testing.expect(saw_reconv);
    try std.testing.expect(post_inst_db >= 14.0);
}
