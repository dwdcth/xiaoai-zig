//! LX06 六麦空间波束成形（Phase 3）。
//!
//! 严格对齐 docs/audit/lx06-dsp-protocol.md C 节（勘误 #4、#5）：
//!   - 六麦坐标来自原厂 `libxaudio_engine.so`（半径 3.50 cm，角度 +150/+90/+30/-30/-90/-150°）
//!   - 12 方向（30° 步进）分数延迟 DSB：`d = 2.0 + proj * (16000 / 343)`，无 3.5 kHz Bessel 零点
//!   - 抗电视心形波束：front/rear 投影归一化加权 + `d_rear = 2.0 + (proj_f - proj_r) * (16000 / 343)`
//!     + 一阶低频均衡 `st = 0.45 * (f_sig - r_sig) + 0.82 * st`
//!   - TV 漏桶检测：250 帧（2.5s）+ 三段门限（4.0e-5 / 2.2 / 1.5e-5 / 1.8）+ 自播报冻结
//!   - 模式/方向切换 10ms（160 样本）线性 crossfade，热路径零堆分配

const std = @import("std");

/// 阵列半径（米）——6 麦正六边形。
pub const ARRAY_RADIUS_M: f32 = 0.0350;
pub const NUM_MICS: usize = 6;
pub const NUM_DIRECTIONS: usize = 12; // 30° 步进
pub const SOUND_SPEED_MPS: f32 = 343.0;
pub const SAMPLE_RATE: f32 = 16000.0;
pub const DELAY_BASELINE: f32 = 2.0;
pub const HIST: usize = 8;
pub const FRAME_10MS: usize = 160;
pub const MAX_CHUNK_FRAMES: usize = 1600; // >= 1440 (90ms @ 16k)

/// ch0..ch5 在正六边形上的角度（度），与 C 节坐标表一致（勘误 #5）。
pub const MIC_ANGLES_DEG = [NUM_MICS]f32{ 150.0, 90.0, 30.0, -30.0, -90.0, -150.0 };

/// 精确六麦坐标（米），提取自原厂 `libxaudio_engine.so` `ParametersLoadDefault`。
pub const MIC_XY = [NUM_MICS][2]f64{
    .{ -0.03030, 0.01750 }, // ch0 (+150°)
    .{ 0.00000, 0.03500 }, // ch1 ( +90°)
    .{ 0.03030, 0.01750 }, // ch2 ( +30°)
    .{ 0.03030, -0.01750 }, // ch3 ( -30°)
    .{ 0.00000, -0.03500 }, // ch4 ( -90°)
    .{ -0.03030, -0.01750 }, // ch5 (-150°)
};

fn floatToS16(v: f32) i16 {
    const c = std.math.clamp(v, -32768.0, 32767.0);
    return @intFromFloat(@round(c));
}

pub const Lx06SpatialBeamformer = struct {
    dsb_d_int: [NUM_DIRECTIONS][NUM_MICS]usize = undefined,
    dsb_frac: [NUM_DIRECTIONS][NUM_MICS]f32 = undefined,
    w_front: [NUM_DIRECTIONS][NUM_MICS]f32 = undefined,
    w_rear: [NUM_DIRECTIONS][NUM_MICS]f32 = undefined,
    card_d_int: [NUM_DIRECTIONS]usize = undefined,
    card_frac: [NUM_DIRECTIONS]f32 = undefined,

    hist: [HIST][NUM_MICS]f32 = undefined,
    work: [HIST + MAX_CHUNK_FRAMES][NUM_MICS]f32 = undefined,
    short_e: [NUM_DIRECTIONS]f64 = undefined,
    card_floor: [NUM_DIRECTIONS]f64 = undefined,
    doa_e: [NUM_DIRECTIONS]f64 = undefined,

    tv_mode: bool = false,
    tv_bucket: i32 = 0,
    tv_leave_frames: i32 = 0,
    active_dir: usize = 0,
    cand_dir: usize = 0,
    cand_frames: i32 = 0,
    doa_cand_dir: usize = 0,
    doa_cand_frames: u8 = 0,
    eq_y: f32 = 0,
    prev_mode_card: bool = false,
    prev_dir: usize = 0,
    last_floor_ratio: f64 = 1.0,

    /// 就地初始化（V2 优化：消除 40.6 KB .rodata 零模板与栈大块拷贝）。
    pub fn initInPlace(bf: *Lx06SpatialBeamformer) void {
        const fs_over_c: f64 = 16000.0 / 343.0;

        for (0..NUM_DIRECTIONS) |k| {
            const th = @as(f64, @floatFromInt(k)) * (30.0 * std.math.pi / 180.0);
            const ux = @cos(th);
            const uy = @sin(th);

            var proj: [NUM_MICS]f64 = undefined;
            var sum_f: f64 = 0;
            var sum_r: f64 = 0;
            for (0..NUM_MICS) |m| {
                proj[m] = MIC_XY[m][0] * ux + MIC_XY[m][1] * uy;
                const d = 2.0 + proj[m] * fs_over_c;
                const di: usize = @intFromFloat(@floor(d));
                bf.dsb_d_int[k][m] = di;
                bf.dsb_frac[k][m] = @floatCast(d - @as(f64, @floatFromInt(di)));
                if (proj[m] > 0.0) sum_f += proj[m];
                if (proj[m] < 0.0) sum_r += -proj[m];
            }

            var proj_f: f64 = 0;
            var proj_r: f64 = 0;
            for (0..NUM_MICS) |m| {
                const wf = if (proj[m] > 0.0 and sum_f > 0.0) proj[m] / sum_f else 0.0;
                const wr = if (proj[m] < 0.0 and sum_r > 0.0) -proj[m] / sum_r else 0.0;
                bf.w_front[k][m] = @floatCast(wf);
                bf.w_rear[k][m] = @floatCast(wr);
                proj_f += wf * proj[m];
                proj_r += wr * proj[m];
            }
            const d_rear = 2.0 + (proj_f - proj_r) * fs_over_c;
            const di_r: usize = @intFromFloat(@floor(d_rear));
            bf.card_d_int[k] = di_r;
            bf.card_frac[k] = @floatCast(d_rear - @as(f64, @floatFromInt(di_r)));
        }
        bf.reset();
    }

    pub fn init() Lx06SpatialBeamformer {
        var bf: Lx06SpatialBeamformer = undefined;
        bf.initInPlace();
        return bf;
    }

    pub fn reset(self: *Lx06SpatialBeamformer) void {
        self.hist = @splat(@splat(0));
        self.short_e = @splat(1e-6);
        self.card_floor = @splat(1e-6);
        self.doa_e = @splat(1e-7);
        self.tv_mode = false;
        self.tv_bucket = 0;
        self.tv_leave_frames = 0;
        self.active_dir = 0;
        self.cand_dir = 0;
        self.cand_frames = 0;
        self.doa_cand_dir = 0;
        self.doa_cand_frames = 0;
        self.eq_y = 0;
        self.prev_mode_card = false;
        self.prev_dir = 0;
        self.last_floor_ratio = 1.0;
    }

    fn renderBeam(
        self: *const Lx06SpatialBeamformer,
        use_card: bool,
        dir: usize,
        off: usize,
        n: usize,
        eq_in: f32,
        dst: []f32,
        eq_out: ?*f32,
    ) void {
        if (use_card) {
            const di = self.card_d_int[dir];
            const fr = self.card_frac[dir];
            const omf = 1.0 - fr;
            const wf = self.w_front[dir];
            const wr = self.w_rear[dir];
            var st = eq_in;
            for (0..n) |i| {
                const t = HIST + off + i;
                const xf = self.work[t - 2];
                const xr0 = self.work[t - di];
                const xr1 = self.work[t - (di + 1)];
                var f_sig: f32 = 0;
                var r_sig: f32 = 0;
                inline for (0..NUM_MICS) |m| {
                    f_sig += wf[m] * xf[m];
                    r_sig += wr[m] * (omf * xr0[m] + fr * xr1[m]);
                }
                st = 0.45 * (f_sig - r_sig) + 0.82 * st;
                dst[i] = st;
            }
            if (eq_out) |eo| eo.* = st;
        } else {
            const d_int = self.dsb_d_int[dir];
            const frac = self.dsb_frac[dir];
            const inv_mics: f32 = 1.0 / @as(f32, NUM_MICS);
            for (0..n) |i| {
                const t = HIST + off + i;
                var acc: f32 = 0;
                inline for (0..NUM_MICS) |m| {
                    const idx = t - d_int[m];
                    const fr = frac[m];
                    acc += (1.0 - fr) * self.work[idx][m] + fr * self.work[idx - 1][m];
                }
                dst[i] = acc * inv_mics;
            }
            if (eq_out) |eo| eo.* = 0;
        }
    }

    /// 处理一段 16kHz 交错多声道 S16（channels >= 6，取 ch0..ch5），输出 mono S16。
    /// `freeze_tv_tracker` 在功放自播报期间置 true，防回声污染电视方向估计。
    pub fn process(
        self: *Lx06SpatialBeamformer,
        interleaved: []const i16,
        channels: usize,
        freeze_tv_tracker: bool,
        out_mono: []i16,
    ) usize {
        if (channels < NUM_MICS) return 0;
        const total_frames = @min(interleaved.len / channels, out_mono.len);
        var done: usize = 0;
        while (done < total_frames) {
            const chunk = @min(MAX_CHUNK_FRAMES, total_frames - done);
            self.processBlock(
                interleaved[done * channels ..][0 .. chunk * channels],
                chunk,
                channels,
                freeze_tv_tracker,
                out_mono[done .. done + chunk],
            );
            done += chunk;
        }
        return done;
    }

    fn processBlock(
        self: *Lx06SpatialBeamformer,
        interleaved: []const i16,
        frames: usize,
        channels: usize,
        freeze_tv_tracker: bool,
        out_s16: []i16,
    ) void {
        const inv_s16: f32 = 1.0 / 32768.0;
        for (0..HIST) |i| self.work[i] = self.hist[i];
        for (0..frames) |i| {
            const row = interleaved[i * channels ..];
            inline for (0..NUM_MICS) |m| {
                self.work[HIST + i][m] = @as(f32, @floatFromInt(row[m])) * inv_s16;
            }
        }
        for (0..HIST) |i| self.hist[i] = self.work[frames + i];

        var frame_new: [FRAME_10MS]f32 = undefined;
        var frame_old: [FRAME_10MS]f32 = undefined;

        const tv_enter_e: f64 = 4.0e-5;
        const tv_leave_e: f64 = 1.5e-5;

        var off: usize = 0;
        while (off < frames) : (off += FRAME_10MS) {
            const n = @min(FRAME_10MS, frames - off);

            var energies: [NUM_DIRECTIONS]f64 = undefined;
            for (0..NUM_DIRECTIONS) |k| {
                const di = self.card_d_int[k];
                const fr = self.card_frac[k];
                const omf = 1.0 - fr;
                const wf = self.w_front[k];
                const wr = self.w_rear[k];
                var acc_e: f64 = 0;
                for (0..n) |i| {
                    const t = HIST + off + i;
                    const xf = self.work[t - 2];
                    const xr0 = self.work[t - di];
                    const xr1 = self.work[t - (di + 1)];
                    var f_sig: f32 = 0;
                    var r_sig: f32 = 0;
                    inline for (0..NUM_MICS) |m| {
                        f_sig += wf[m] * xf[m];
                        r_sig += wr[m] * (omf * xr0[m] + fr * xr1[m]);
                    }
                    const d: f64 = @floatCast(f_sig - r_sig);
                    acc_e += d * d;
                }
                energies[k] = acc_e / @as(f64, @floatFromInt(n));
            }

            if (!freeze_tv_tracker) {
                for (0..NUM_DIRECTIONS) |k| {
                    const e = energies[k];
                    self.short_e[k] = 0.96 * self.short_e[k] + 0.04 * e;
                    const alpha: f64 = if (e > self.card_floor[k]) 0.003 else 0.012;
                    self.card_floor[k] = (1.0 - alpha) * self.card_floor[k] + alpha * e;
                }

                var max_s = self.short_e[0];
                var min_s = self.short_e[0];
                var max_f = self.card_floor[0];
                var min_f = self.card_floor[0];
                var anti_tv_k: usize = 0;
                for (1..NUM_DIRECTIONS) |k| {
                    if (self.short_e[k] > max_s) max_s = self.short_e[k];
                    if (self.short_e[k] < min_s) min_s = self.short_e[k];
                    if (self.card_floor[k] > max_f) max_f = self.card_floor[k];
                    if (self.card_floor[k] < min_f) {
                        min_f = self.card_floor[k];
                        anti_tv_k = k;
                    }
                }
                const ratio_s = max_s / @max(min_s, 1e-6);
                const ratio_f = max_f / @max(min_f, 1e-6);
                self.last_floor_ratio = ratio_f;

                if (!self.tv_mode) {
                    if (max_s >= tv_enter_e and ratio_s >= 2.2) {
                        self.tv_bucket = @min(300, self.tv_bucket + 1);
                    } else {
                        self.tv_bucket = @max(0, self.tv_bucket - 2);
                    }
                    if (self.tv_bucket >= 250 and max_f >= tv_leave_e and ratio_f >= 1.8) {
                        self.tv_mode = true;
                        self.tv_leave_frames = 0;
                        self.active_dir = anti_tv_k;
                        self.cand_dir = anti_tv_k;
                        self.cand_frames = 0;
                    }
                } else {
                    if (max_f < tv_leave_e or ratio_f < 1.5) {
                        self.tv_leave_frames += 1;
                        if (self.tv_leave_frames >= 150) {
                            self.tv_mode = false;
                            self.tv_bucket = 0;
                        }
                    } else {
                        self.tv_leave_frames = 0;
                        if (anti_tv_k != self.active_dir and
                            self.card_floor[anti_tv_k] < self.card_floor[self.active_dir] * 0.85)
                        {
                            if (anti_tv_k == self.cand_dir) {
                                self.cand_frames += 1;
                                if (self.cand_frames >= 50) {
                                    self.active_dir = anti_tv_k;
                                    self.cand_frames = 0;
                                }
                            } else {
                                self.cand_dir = anti_tv_k;
                                self.cand_frames = 1;
                            }
                        } else {
                            self.cand_frames = 0;
                        }
                    }
                }
            }

            const use_card = self.tv_mode;
            if (!freeze_tv_tracker and !self.tv_mode) {
                // 非 TV 远场 DOA：快攻慢放平滑 EMA + 3.5e-7 远场门限 + 3 帧（30ms）滞回，避免混响乱跳与频繁 crossfade
                for (0..NUM_DIRECTIONS) |k| {
                    const e = energies[k];
                    const alpha: f64 = if (e > self.doa_e[k]) 0.35 else 0.08;
                    self.doa_e[k] = (1.0 - alpha) * self.doa_e[k] + alpha * e;
                }
                var best_k: usize = 0;
                var best_e = self.doa_e[0];
                var min_e = self.doa_e[0];
                for (1..NUM_DIRECTIONS) |k| {
                    if (self.doa_e[k] > best_e) {
                        best_e = self.doa_e[k];
                        best_k = k;
                    }
                    if (self.doa_e[k] < min_e) min_e = self.doa_e[k];
                }
                if (best_e > 3.5e-7 and best_e > min_e * 1.22) {
                    if (best_k == self.active_dir) {
                        self.doa_cand_frames = 0;
                    } else if (best_e > self.doa_e[self.active_dir] * 1.12) {
                        if (best_k == self.doa_cand_dir) {
                            if (self.doa_cand_frames < 255) self.doa_cand_frames += 1;
                            if (self.doa_cand_frames >= 3) {
                                self.active_dir = best_k;
                                self.doa_cand_frames = 0;
                            }
                        } else {
                            self.doa_cand_dir = best_k;
                            self.doa_cand_frames = 1;
                        }
                    } else {
                        self.doa_cand_frames = 0;
                    }
                } else {
                    self.doa_cand_frames = 0;
                }
            }
            const target_dir = self.active_dir;

            const switched = (use_card != self.prev_mode_card) or (target_dir != self.prev_dir);
            if (switched) {
                self.renderBeam(self.prev_mode_card, self.prev_dir, off, n, self.eq_y, frame_old[0..n], null);
                const new_eq_init: f32 = if (use_card and self.prev_mode_card) self.eq_y else 0.0;
                self.renderBeam(use_card, target_dir, off, n, new_eq_init, frame_new[0..n], &self.eq_y);
                const inv_n: f32 = if (n > 1) 1.0 / @as(f32, @floatFromInt(n - 1)) else 1.0;
                for (0..n) |i| {
                    const w = @as(f32, @floatFromInt(i)) * inv_n;
                    const blended = (1.0 - w) * frame_old[i] + w * frame_new[i];
                    out_s16[off + i] = floatToS16(blended * 32768.0);
                }
                self.prev_mode_card = use_card;
                self.prev_dir = target_dir;
            } else {
                self.renderBeam(use_card, target_dir, off, n, self.eq_y, frame_new[0..n], &self.eq_y);
                for (0..n) |i| {
                    out_s16[off + i] = floatToS16(frame_new[i] * 32768.0);
                }
            }
        }
    }
};

// ---------------------------------------------------------------------------
// 单元测试：几何、DOA 指向增益（消 3.5kHz 零点）与抗电视心形零点抑制深度
// ---------------------------------------------------------------------------

test "array geometry: hexagon mic angles and max aperture delay" {
    try std.testing.expectEqual(@as(f32, 150.0), MIC_ANGLES_DEG[0]);
    try std.testing.expectEqual(@as(f32, -150.0), MIC_ANGLES_DEG[5]);
    const max_delay_samples = 2.0 * ARRAY_RADIUS_M / SOUND_SPEED_MPS * 16000.0;
    try std.testing.expect(max_delay_samples < 4.0);
}

fn synthPlaneWave(
    buf_8ch: []i16,
    frames: usize,
    angle_deg: f64,
    freq_hz: f64,
    amp: f64,
    start_sample: usize,
) void {
    const th = angle_deg * std.math.pi / 180.0;
    const ux = @cos(th);
    const uy = @sin(th);
    const fs_over_c = 16000.0 / 343.0;
    for (0..frames) |t| {
        const tf: f64 = @floatFromInt(start_sample + t);
        for (0..NUM_MICS) |m| {
            // 来自 angle_deg 方向的平面波：proj>0 的前沿麦更早收到信号
            const proj = MIC_XY[m][0] * ux + MIC_XY[m][1] * uy;
            const phase = 2.0 * std.math.pi * freq_hz * (tf + proj * fs_over_c) / 16000.0;
            buf_8ch[t * 8 + m] = @intFromFloat(@round(@sin(phase) * amp));
        }
        buf_8ch[t * 8 + 6] = 0;
        buf_8ch[t * 8 + 7] = 0;
    }
}

test "DSB locks onto speaker DOA and eliminates 3.5 kHz lag-0 comb null" {
    var bf = Lx06SpatialBeamformer.init();
    var in8: [1600 * 8]i16 = @splat(0);
    var out1: [1600]i16 = @splat(0);

    // 1) 语音频段平面波（1.0 kHz + 1.8 kHz，来自 +60° -> dir=2）验证 DOA 锁定（±30° 内）
    {
        const th = 60.0 * std.math.pi / 180.0;
        const ux = @cos(th);
        const uy = @sin(th);
        const fs_over_c = 16000.0 / 343.0;
        for (0..1600) |t| {
            const tf: f64 = @floatFromInt(t);
            for (0..NUM_MICS) |m| {
                const proj = MIC_XY[m][0] * ux + MIC_XY[m][1] * uy;
                const ts = (tf + proj * fs_over_c) / 16000.0;
                const s = 0.55 * @sin(2.0 * std.math.pi * 1000.0 * ts) +
                    0.45 * @sin(2.0 * std.math.pi * 1800.0 * ts);
                in8[t * 8 + m] = @intFromFloat(@round(s * 8000.0));
            }
        }
    }
    const n1 = bf.process(&in8, 8, false, &out1);
    try std.testing.expectEqual(@as(usize, 1600), n1);
    try std.testing.expect(!bf.tv_mode);
    try std.testing.expectEqual(@as(usize, 2), bf.active_dir); // 60° = k=2

    // 2) 同一 +60° 方向注入 3.5 kHz 爆破音高频：验证锁定 +60° 的分数延迟 DSB 消除 lag-0 3.5 kHz Bessel 零点
    synthPlaneWave(&in8, 1600, 60.0, 3500.0, 8000.0, 0);
    bf.active_dir = 2;
    var out35: [1600]i16 = @splat(0);
    _ = bf.process(&in8, 8, true, &out35);

    var dsb_e: f64 = 0;
    var lag0_e: f64 = 0;
    for (320..1600) |t| {
        const dv: f64 = @floatFromInt(out35[t]);
        dsb_e += dv * dv;
        var avg: f64 = 0;
        for (0..6) |m| avg += @as(f64, @floatFromInt(in8[t * 8 + m]));
        avg /= 6.0;
        lag0_e += avg * avg;
    }
    const gain_db = 10.0 * @log10(dsb_e / @max(lag0_e, 1.0));
    try std.testing.expect(gain_db > 10.0);
}

test "anti-TV cardioid activates after >=2.5s directional noise and nulls TV direction" {
    var bf = Lx06SpatialBeamformer.init();
    var in8: [1440 * 8]i16 = @splat(0);
    var out1: [1440]i16 = @splat(0);

    // 持续喂入 3.6 秒（40 × 90ms = 360 帧 > 250 帧漏桶）来自 180° 的电视宽带噪声（1.2 kHz + 2.2 kHz）
    var sample_idx: usize = 0;
    for (0..40) |_| {
        const th = 180.0 * std.math.pi / 180.0;
        const ux = @cos(th);
        const uy = @sin(th);
        const fs_over_c = 16000.0 / 343.0;
        for (0..1440) |t| {
            const tf: f64 = @floatFromInt(sample_idx + t);
            for (0..NUM_MICS) |m| {
                const proj = MIC_XY[m][0] * ux + MIC_XY[m][1] * uy;
                const ts = (tf + proj * fs_over_c) / 16000.0;
                const s = 0.6 * @sin(2.0 * std.math.pi * 1200.0 * ts) +
                    0.4 * @sin(2.0 * std.math.pi * 2200.0 * ts);
                in8[t * 8 + m] = @intFromFloat(@round(s * 6000.0));
            }
        }
        _ = bf.process(&in8, 8, false, &out1);
        sample_idx += 1440;
    }
    try std.testing.expect(bf.tv_mode);
    // TV 在 180° (k=6)，心形前瓣应对准对面 0° (k=0)，把零点压向 180°
    try std.testing.expectEqual(@as(usize, 0), bf.active_dir);

    // 验证对 180° 电视声的抑制深度 >= 8 dB（相对单麦 ch0）
    var mic_e: f64 = 0;
    var out_e: f64 = 0;
    for (160..1440) |t| {
        const mv: f64 = @floatFromInt(in8[t * 8 + 0]);
        const ov: f64 = @floatFromInt(out1[t]);
        mic_e += mv * mv;
        out_e += ov * ov;
    }
    const null_depth_db = 10.0 * @log10(mic_e / @max(out_e, 1.0));
    try std.testing.expect(null_depth_db > 8.0);
}

test "far-field weak DOA (amp=800 at 180 deg) locks stably without quiet jitter" {
    var bf = Lx06SpatialBeamformer.init();
    var in8: [1600 * 8]i16 = @splat(0);
    var out1: [1600]i16 = @splat(0);

    // 1) 静默底噪（amp=25）不得乱跳，保持 dir=0
    for (0..1600) |t| {
        for (0..NUM_MICS) |m| {
            in8[t * 8 + m] = if ((t + m) & 1 == 0) 25 else -25;
        }
    }
    _ = bf.process(&in8, 8, false, &out1);
    try std.testing.expectEqual(@as(usize, 0), bf.active_dir);

    // 2) 远场弱语音（amp=800，180° 方向 k=6，1.0kHz+1.8kHz，300ms）须稳定锁定 180°
    const th = 180.0 * std.math.pi / 180.0;
    const ux = @cos(th);
    const uy = @sin(th);
    const fs_over_c = 16000.0 / 343.0;
    var sample_idx: usize = 0;
    for (0..3) |_| {
        for (0..1600) |t| {
            const tf: f64 = @floatFromInt(sample_idx + t);
            for (0..NUM_MICS) |m| {
                const proj = MIC_XY[m][0] * ux + MIC_XY[m][1] * uy;
                const ts = (tf + proj * fs_over_c) / 16000.0;
                const s = 0.55 * @sin(2.0 * std.math.pi * 1000.0 * ts) +
                    0.45 * @sin(2.0 * std.math.pi * 1800.0 * ts);
                in8[t * 8 + m] = @intFromFloat(@round(s * 800.0));
            }
        }
        _ = bf.process(&in8, 8, false, &out1);
        sample_idx += 1600;
    }
    try std.testing.expect(!bf.tv_mode);
    // 180° 为 k=6（允许 ±1 格 = 30° 容差）
    try std.testing.expect(bf.active_dir >= 5 and bf.active_dir <= 7);

    // 3) 相位连续：连续块输出无跳变尖峰（<= 2× 稳态输入幅值）
    var max_abs: u32 = 0;
    for (out1) |s| max_abs = @max(max_abs, @abs(@as(i32, s)));
    try std.testing.expect(max_abs > 100 and max_abs < 1600);
}
