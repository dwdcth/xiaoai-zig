//! 80 维 Kaldi mel Fbank 前端 —— 逐样本复刻 kaldi-native-fbank 1.24 的
//! `snip_edges=false` 配置（sherpa-onnx zipformer 前端）。
//!
//! 已对齐的精确语义（来源 .refs/kaldi-native-fbank-1.24.0/csrc/）：
//!   - NumFrames(flush): (n + shift/2) / shift          [feature-window.cc:118]
//!   - FirstSampleOfFrame: 160f - 120                     [feature-window.cc:93]
//!   - 边缘反射: -1→0, -2→1 / dim→dim-1, dim+1→dim-2（可重复反射）[feature-window.cc:~160]
//!   - ProcessWindow 顺序: 去直流 → 预加重(后向, d[0]-=c·d[0]) → 加窗 [feature-window.cc:~60]
//!   - povey 窗: pow(0.5 - 0.5·cos(2πi/(N-1)), 0.85)，double 精度生成
//!   - RFFT 输出布局 [re0, re256, re1, im1, ...]；功率谱 257 点
//!   - MelScale: 1127·ln(1+f/700)（f32）；三角权重；fft_bin_width=16000/512
//!   - log 地板: ln(max(e, FLT_EPSILON))                 [feature-fbank.h:eps]
//! 黄金对照：build/packed/golden/（tools/export_kws_weights.py 导出）。

const std = @import("std");
const fft_mod = @import("fft.zig");

pub const SAMPLE_RATE: u32 = 16000;
pub const FRAME_LEN: usize = 400; // 25ms
pub const FRAME_SHIFT: usize = 160; // 10ms
pub const PADDED: usize = 512; // round_to_power_of_two
pub const NUM_BINS: usize = 80;
pub const PREEMPH: f32 = 0.97;
pub const LOW_FREQ: f32 = 20.0;
pub const HIGH_FREQ: f32 = 8000.0 - 400.0; // nyquist + (-400)
const EPS: f32 = std.math.floatEps(f32);

// ---------------------------------------------------------------------------
// comptime 表：Povey 窗 + 三角 mel 滤波器组
// ---------------------------------------------------------------------------

const povey_window: [FRAME_LEN]f32 = blk: {
    @setEvalBranchQuota(1 << 16);
    var w: [FRAME_LEN]f32 = undefined;
    for (0..FRAME_LEN) |i| {
        const a = std.math.pi * 2.0 / @as(f64, FRAME_LEN - 1);
        const v = std.math.pow(f64, 0.5 - 0.5 * @cos(a * @as(f64, @floatFromInt(i))), 0.85);
        w[i] = @floatCast(v);
    }
    break :blk w;
};

fn melScale(freq: f32) f32 {
    return 1127.0 * @log(1.0 + freq / 700.0);
}

const NUM_FFT_BINS: usize = PADDED / 2; // 256

const MelTable = struct {
    /// 稀疏扁平存储每 bin 非零三角权重（总计 ~460 个 f32 ≈ 1.8KB，较稠密 80×256 省 80KB .rodata）
    weights: [640]f32,
    weight_starts: [NUM_BINS]u16,
    /// 每 bin 的第一个有效 fft 槽与长度
    offsets: [NUM_BINS]u16,
    lens: [NUM_BINS]u16,

    fn build() MelTable {
        @setEvalBranchQuota(1 << 20);
        const fft_bin_width: f32 = 16000.0 / 512.0; // 31.25（f32 除法语义一致）

        const mel_low = melScale(LOW_FREQ);
        const mel_high = melScale(HIGH_FREQ);
        const mel_delta = (mel_high - mel_low) / (NUM_BINS + 1);

        var t: MelTable = .{
            .weights = @splat(0),
            .weight_starts = @splat(0),
            .offsets = @splat(0),
            .lens = @splat(0),
        };
        var cursor: usize = 0;

        for (0..NUM_BINS) |bin| {
            const left_mel = mel_low + @as(f32, @floatFromInt(bin)) * mel_delta;
            const center_mel = mel_low + @as(f32, @floatFromInt(bin + 1)) * mel_delta;
            const right_mel = mel_low + @as(f32, @floatFromInt(bin + 2)) * mel_delta;

            var first: ?usize = null;
            var last: usize = 0;
            t.weight_starts[bin] = @intCast(cursor);
            for (0..NUM_FFT_BINS) |i| {
                const freq = fft_bin_width * @as(f32, @floatFromInt(i));
                const mel = melScale(freq);
                if (mel > left_mel and mel < right_mel) {
                    const weight = if (mel <= center_mel)
                        (mel - left_mel) / (center_mel - left_mel)
                    else
                        (right_mel - mel) / (right_mel - center_mel);
                    t.weights[cursor] = weight;
                    cursor += 1;
                    if (first == null) first = i;
                    last = i;
                }
            }
            if (first) |f0| {
                t.offsets[bin] = @intCast(f0);
                t.lens[bin] = @intCast(last + 1 - f0);
            }
        }
        return t;
    }
};

/// comptime 常量物化（按值返回 -> .rodata）
const mel_table = MelTable.build();

// ---------------------------------------------------------------------------
// 核心：单帧计算
// ---------------------------------------------------------------------------

/// flush=true 时（整段已知）的帧数。
pub fn numFrames(num_samples: usize) usize {
    // (n + shift/2) / shift，C++ 向零取整（n 非负，等价下取整）
    return (num_samples + FRAME_SHIFT / 2) / FRAME_SHIFT;
}

/// 计算第 `frame` 帧的 80 维 log-mel（`wave` 为完整波形，[-1,1) 浮点）。
/// 覆盖 golden 测试与离线批量场景；流式封装在客户端接入时叠加。
pub fn computeFrame(wave: []const f32, frame: usize, out: *[NUM_BINS]f32) void {
    var buf: [PADDED]f32 = @splat(0);

    // 1) 提取窗样本（snip_edges=false: start = 160f - 120），边缘反射
    const wave_start: i64 = @as(i64, @intCast(frame * FRAME_SHIFT)) - 120;
    for (0..FRAME_LEN) |s| {
        var idx: i64 = wave_start + @as(i64, @intCast(s));
        const dim: i64 = @intCast(wave.len);
        while (idx < 0 or idx >= dim) {
            if (idx < 0) idx = -idx - 1 else idx = 2 * dim - 1 - idx;
        }
        buf[s] = wave[@intCast(idx)];
    }

    // 2) 去直流（remove_dc_offset = true）
    var mean: f32 = 0;
    for (buf[0..FRAME_LEN]) |x| mean += x;
    mean /= FRAME_LEN;
    for (buf[0..FRAME_LEN]) |*x| x.* -= mean;

    // 3) 预加重（后向遍历；d[0] -= c·d[0]）
    var i: usize = FRAME_LEN - 1;
    while (i > 0) : (i -= 1) buf[i] -= PREEMPH * buf[i - 1];
    buf[0] -= PREEMPH * buf[0];

    // 4) Povey 窗
    for (0..FRAME_LEN) |k| buf[k] *= povey_window[k];

    // 5) RFFT(512)：实输入 → 复 FFT，输出布局 [re0, reN/2, re1, im1, ...]
    var re: [PADDED]f32 = buf; // 400..511 为零填充
    var im: [PADDED]f32 = @splat(0);
    fft_mod.fft(&re, &im, false);

    // 6) 功率谱 257 点。
    //    注意：此处是标准复 FFT 布局 X[k]=(re[k],im[k])——kaldi 的
    //    [re0, reN/2, re1, im1, ...] 打包布局只属于其就地 Rfft，不适用。
    var power: [PADDED / 2 + 1]f32 = undefined;
    power[0] = re[0] * re[0];
    power[PADDED / 2] = re[PADDED / 2] * re[PADDED / 2] + im[PADDED / 2] * im[PADDED / 2];
    for (1..PADDED / 2) |k| {
        power[k] = re[k] * re[k] + im[k] * im[k];
    }

    // 7) mel 滤波 + log(max(e, FLT_EPSILON))
    for (0..NUM_BINS) |b| {
        const off: usize = mel_table.offsets[b];
        const wstart: usize = mel_table.weight_starts[b];
        var e: f32 = 0;
        for (0..mel_table.lens[b]) |k| e += mel_table.weights[wstart + k] * power[off + k];
        out[b] = @log(@max(e, EPS));
    }
}

// ---------------------------------------------------------------------------
// 单元测试
// ---------------------------------------------------------------------------

test "numFrames matches kaldi snip_edges=false formula" {
    // golden: 106000 样本 -> 663 帧；267440 -> 1672 帧
    try std.testing.expectEqual(@as(usize, 663), numFrames(106000));
    try std.testing.expectEqual(@as(usize, 1672), numFrames(267440));

    // mel 表结构：每 bin 必须有非零三角覆盖
    var total: usize = 0;
    for (0..NUM_BINS) |b| total += mel_table.lens[b];
    try std.testing.expect(total > NUM_BINS * 4);
}

test "golden fbank frames match knf reference within tolerance" {
    const bin_path = "build/packed/golden/golden.bin";
    const json_path = "build/packed/golden/golden.json";
    const dir = std.Io.Dir.cwd();
    dir.access(std.testing.io, bin_path, .{}) catch return error.SkipZigTest;
    dir.access(std.testing.io, json_path, .{}) catch return error.SkipZigTest;

    const gpa = std.testing.allocator;
    const json_bytes = try dir.readFileAlloc(std.testing.io, json_path, gpa, .limited(1 << 20));
    defer gpa.free(json_bytes);
    const parsed = try std.json.parseFromSlice(std.json.Value, gpa, json_bytes, .{});
    defer parsed.deinit();

    const golden_file = try dir.openFile(std.testing.io, bin_path, .{});
    defer golden_file.close(std.testing.io);
    const mmap = try std.posix.mmap(null, (try golden_file.stat(std.testing.io)).size, std.posix.PROT{ .READ = true }, .{ .TYPE = .PRIVATE }, golden_file.handle, 0);
    defer std.posix.munmap(mmap);

    const root = parsed.value.object;
    var checked: usize = 0;
    var bad_frames: usize = 0;
    var max_diff: f32 = 0;
    var it = root.iterator();
    while (it.next()) |entry| {
        const sections = entry.value_ptr.object;
        // pcm 段（align(1)：golden.bin 内偏移不保证 2/4 对齐）
        const pcm_sec = sections.get("pcm").?.object;
        const pcm_off: usize = @intCast(pcm_sec.get("offset").?.integer);
        const pcm_count: usize = @intCast(@divTrunc(pcm_sec.get("size").?.integer, 2));
        const pcm = @as([*]align(1) const i16, @ptrCast(mmap.ptr + pcm_off))[0..pcm_count];

        const fb_sec = sections.get("fbank").?.object;
        const fb_off: usize = @intCast(fb_sec.get("offset").?.integer);
        const fb_rows: usize = @intCast(fb_sec.get("shape").?.array.items[0].integer);
        const golden_fb = @as([*]align(1) const f32, @ptrCast(mmap.ptr + fb_off))[0 .. fb_rows * NUM_BINS];

        // f32 波形（= pcm / 32768，与导出侧一致）
        var wave = try gpa.alloc(f32, pcm.len);
        defer gpa.free(wave);
        for (pcm, 0..) |s, k| wave[k] = @as(f32, @floatFromInt(s)) / 32768.0;

        var out: [NUM_BINS]f32 = undefined;
        for (0..fb_rows) |f| {
            computeFrame(wave, f, &out);
            for (0..NUM_BINS) |b| {
                const d = @abs(out[b] - golden_fb[f * NUM_BINS + b]);
                max_diff = @max(max_diff, d);
                if (d >= 5e-4) bad_frames += 1;
            }
            checked += 1;
        }
    }
    std.debug.print("fbank golden: {d} frames checked, {d} elems over 5e-4, max abs diff = {e}\n", .{ checked, bad_frames, max_diff });
    try std.testing.expect(checked > 1000); // 两条 wav 都要真跑过
    try std.testing.expectEqual(@as(usize, 0), bad_frames); // 全帧 < 5e-4
    try std.testing.expect(max_diff < 5e-4);
}
