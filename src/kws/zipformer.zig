//! 流式 Zipformer KWS 门面（Phase 2 收官）。
//!
//! 封装 `graph.zig` 的三节平坦图（encoder / decoder / joiner）与全部跨帧流式状态：
//!   - init() 一次性解析 XGF1 并绑定 XZW1 权重，预解析全部 state 滚动对（in_idx <- out_idx）
//!   - runEncoderChunk / runDecoder / runJoiner 热路径 **零堆分配、零字符串查找**
//!   - 模型参数：sherpa-onnx-kws-zipformer-zh-en-3M（chunk-16, left-64, int8；T=45, shift=32）

const std = @import("std");
const graph_mod = @import("graph.zig");
const weights_mod = @import("weights.zig");
const fbank_mod = @import("fbank.zig");

pub const CHUNK_SIZE: usize = 45; // encoder 单步窗口帧数（T=45）
pub const CHUNK_SHIFT: usize = 32; // 流式步进帧数（decode_chunk_len=32）
pub const ENC_OUT_FRAMES: usize = 8; // 每步输出帧数（4x 下采样：32/4 = 8）
pub const ENC_DIM: usize = 320;
pub const DEC_DIM: usize = 320;
pub const VOCAB_SIZE: usize = 263;
pub const CONTEXT_SIZE: usize = 2;
pub const LEFT_CONTEXT: usize = 64;
pub const MAX_STATE_PAIRS: usize = 40;

pub const StatePair = struct {
    in_idx: u32,
    out_idx: u32,
};

/// 显式流式状态计数（零堆分配，便于可观测性与复位）。
pub const StreamingState = struct {
    frame_index: u32 = 0,
    processed_chunks: u32 = 0,

    pub fn reset(self: *StreamingState) void {
        self.frame_index = 0;
        self.processed_chunks = 0;
    }
};

const DEC_CACHE_SIZE: usize = 8;

const DecCacheEntry = struct {
    valid: bool = false,
    ctx: [CONTEXT_SIZE]i64 = .{ 0, 0 },
    out: [ENC_DIM]f32 = @splat(0),
};

/// Zipformer 三图统一门面（encoder + decoder + joiner）。
pub const Zipformer = struct {
    graph: graph_mod.Graph,
    enc_x_i: usize,
    enc_pl_i: usize,
    enc_out_i: usize,
    enc_new_pl_i: usize,
    state_pairs: [MAX_STATE_PAIRS]StatePair,
    num_state_pairs: usize,

    dec_y_i: usize,
    dec_out_i: usize,
    dec_cache: [DEC_CACHE_SIZE]DecCacheEntry = @splat(.{}),
    dec_cache_next: usize = 0,

    joi_enc_i: usize,
    joi_dec_i: usize,
    joi_logit_i: usize,

    state: StreamingState = .{},

    pub fn init(graph_blob: []const u8, wz: *const weights_mod.Weights, gpa: std.mem.Allocator) graph_mod.Error!Zipformer {
        var g = try graph_mod.Graph.parse(graph_blob, gpa, wz);
        errdefer g.deinit();

        const enc = g.section("encoder") orelse return graph_mod.Error.Malformed;
        const dec = g.section("decoder") orelse return graph_mod.Error.Malformed;
        const joi = g.section("joiner") orelse return graph_mod.Error.Malformed;

        const enc_x_i = enc.inputIndex("x") orelse return graph_mod.Error.Malformed;
        const enc_pl_i = enc.inputIndex("processed_lens") orelse return graph_mod.Error.Malformed;
        const enc_out_i = enc.tensorIndex("encoder_out") orelse return graph_mod.Error.Malformed;
        const enc_new_pl_i = enc.tensorIndex("new_processed_lens") orelse return graph_mod.Error.Malformed;

        var pairs: [MAX_STATE_PAIRS]StatePair = undefined;
        var n_pairs: usize = 0;
        var namebuf: [128]u8 = undefined;
        for (enc.defs, 0..) |*d, ti| {
            if (d.src != .input or ti == enc_x_i or ti == enc_pl_i) continue;
            if (d.name.len + 4 > namebuf.len) continue;
            @memcpy(namebuf[0..4], "new_");
            @memcpy(namebuf[4 .. 4 + d.name.len], d.name);
            if (enc.tensorIndex(namebuf[0 .. 4 + d.name.len])) |oi| {
                if (n_pairs >= MAX_STATE_PAIRS) return graph_mod.Error.Malformed;
                pairs[n_pairs] = .{ .in_idx = @intCast(ti), .out_idx = @intCast(oi) };
                n_pairs += 1;
            }
        }

        const dec_y_i = dec.inputIndex("y") orelse return graph_mod.Error.Malformed;
        const dec_out_i = dec.tensorIndex("decoder_out") orelse return graph_mod.Error.Malformed;

        const joi_enc_i = joi.inputIndex("encoder_out") orelse return graph_mod.Error.Malformed;
        const joi_dec_i = joi.inputIndex("decoder_out") orelse return graph_mod.Error.Malformed;
        const joi_logit_i = joi.tensorIndex("logit") orelse return graph_mod.Error.Malformed;

        var zf = Zipformer{
            .graph = g,
            .enc_x_i = enc_x_i,
            .enc_pl_i = enc_pl_i,
            .enc_out_i = enc_out_i,
            .enc_new_pl_i = enc_new_pl_i,
            .state_pairs = pairs,
            .num_state_pairs = n_pairs,
            .dec_y_i = dec_y_i,
            .dec_out_i = dec_out_i,
            .joi_enc_i = joi_enc_i,
            .joi_dec_i = joi_dec_i,
            .joi_logit_i = joi_logit_i,
        };
        zf.reset();
        return zf;
    }

    pub fn deinit(self: *Zipformer) void {
        self.graph.deinit();
    }

    /// 清零全部 encoder 流式缓存与 processed_lens（零分配）。
    pub fn reset(self: *Zipformer) void {
        const enc = &self.graph.sections[0];
        for (self.state_pairs[0..self.num_state_pairs]) |sp| {
            switch (enc.bufs[sp.in_idx]) {
                .f => |v| @memset(v, 0),
                .i64v => |v| @memset(v, 0),
                else => {},
            }
        }
        enc.bufs[self.enc_pl_i].i64v[0] = 0;
        self.state.reset();
    }

    /// 推进一步 encoder（输入 45×80 fbank），返回 8×320 编码帧并就地滚动缓存。
    /// 热路径零堆分配、零字符串查找。
    pub fn runEncoderChunk(self: *Zipformer, fbank_45x80: []const f32) graph_mod.Error![]const f32 {
        std.debug.assert(fbank_45x80.len == CHUNK_SIZE * fbank_mod.NUM_BINS);
        const enc = &self.graph.sections[0];
        @memcpy(enc.bufs[self.enc_x_i].f, fbank_45x80);
        try enc.run();

        // 滚动所有 KV / Conv 缓存与 processed_lens
        for (self.state_pairs[0..self.num_state_pairs]) |sp| {
            switch (enc.bufs[sp.in_idx]) {
                .f => |dst| @memcpy(dst, enc.bufs[sp.out_idx].f),
                .i64v => |dst| @memcpy(dst, enc.bufs[sp.out_idx].i64v),
                else => {},
            }
        }
        enc.bufs[self.enc_pl_i].i64v[0] = enc.bufs[self.enc_new_pl_i].i64v[0];
        self.state.processed_chunks += 1;
        self.state.frame_index += ENC_OUT_FRAMES;
        return enc.bufs[self.enc_out_i].f;
    }

    /// 推进一步 decoder（2 token 上下文），带 8 槽热缓存（与 sherpa-onnx 同策略），返回 320 维 decoder_out。
    pub fn runDecoder(self: *Zipformer, context: [CONTEXT_SIZE]i64) graph_mod.Error![]const f32 {
        for (&self.dec_cache) |*e| {
            if (e.valid and e.ctx[0] == context[0] and e.ctx[1] == context[1]) {
                return &e.out;
            }
        }
        const dec = &self.graph.sections[1];
        const y = dec.bufs[self.dec_y_i].i64v;
        y[0] = context[0];
        y[1] = context[1];
        try dec.run();
        const out_slice = dec.bufs[self.dec_out_i].f;
        const slot = &self.dec_cache[self.dec_cache_next];
        self.dec_cache_next = (self.dec_cache_next + 1) % DEC_CACHE_SIZE;
        slot.valid = true;
        slot.ctx = context;
        @memcpy(&slot.out, out_slice[0..ENC_DIM]);
        return &slot.out;
    }

    /// 推进一步 joiner（320 维 encoder 帧 + 320 维 decoder_out），返回 263 维 logits。
    pub fn runJoiner(self: *Zipformer, enc_frame: []const f32, dec_out: []const f32) graph_mod.Error![]const f32 {
        std.debug.assert(enc_frame.len == ENC_DIM);
        std.debug.assert(dec_out.len == DEC_DIM);
        const joi = &self.graph.sections[2];
        @memcpy(joi.bufs[self.joi_enc_i].f, enc_frame);
        @memcpy(joi.bufs[self.joi_dec_i].f, dec_out);
        try joi.run();
        return joi.bufs[self.joi_logit_i].f;
    }
};

/// 流式 Fbank 窗缓冲：接收任意长度 16kHz PCM，按 32 帧步进吐出 45×80 窗口。
/// 全部状态固定大小，零堆分配（V2/P4 优化：pcm undefined 省 16.5 KB .rodata + 读游标延迟压实省 96% 内存拷贝）。
pub const FbankChunker = struct {
    const MAX_PCM_BUF: usize = 4096; // > 250ms 冗余
    const MAX_FBANK_FRAMES: usize = 128;

    pcm: [MAX_PCM_BUF]f32 = undefined,
    pcm_head: usize = 0,
    pcm_tail: usize = 0,
    /// 已产出但尚未消费的 fbank 帧队列（环形移位，长度 <= MAX_FBANK_FRAMES）
    frames: [MAX_FBANK_FRAMES * fbank_mod.NUM_BINS]f32 = undefined,
    num_frames: usize = 0,
    started: bool = false,

    pub fn initInPlace(self: *FbankChunker) void {
        self.pcm_head = 0;
        self.pcm_tail = 0;
        self.num_frames = 0;
        self.started = false;
    }

    pub fn reset(self: *FbankChunker) void {
        self.pcm_head = 0;
        self.pcm_tail = 0;
        self.num_frames = 0;
        self.started = false;
    }

    fn compactIfNeeded(self: *FbankChunker) void {
        if (self.pcm_head == 0) return;
        const rem = self.pcm_tail - self.pcm_head;
        if (rem > 0) {
            std.mem.copyForwards(f32, self.pcm[0..rem], self.pcm[self.pcm_head..self.pcm_tail]);
        }
        self.pcm_head = 0;
        self.pcm_tail = rem;
    }

    /// 喂入 16kHz mono S16 PCM（返回本次实际消费的样本数；调用方应在循环中配合 popChunk 消费）。
    pub fn acceptPcmS16(self: *FbankChunker, samples: []const i16) usize {
        var pos: usize = 0;
        while (pos < samples.len) {
            self.extractAvailableFrames();
            if (MAX_PCM_BUF - self.pcm_tail < samples.len - pos) self.compactIfNeeded();
            const avail = MAX_PCM_BUF - self.pcm_tail;
            if (avail == 0) break;
            const take = @min(avail, samples.len - pos);
            for (0..take) |i| {
                self.pcm[self.pcm_tail + i] = @as(f32, @floatFromInt(samples[pos + i])) / 32768.0;
            }
            self.pcm_tail += take;
            pos += take;
            self.extractAvailableFrames();
        }
        return pos;
    }

    /// 喂入 16kHz mono f32 [-1,1) PCM（返回本次实际消费的样本数）。
    pub fn acceptPcmF32(self: *FbankChunker, samples: []const f32) usize {
        var pos: usize = 0;
        while (pos < samples.len) {
            self.extractAvailableFrames();
            if (MAX_PCM_BUF - self.pcm_tail < samples.len - pos) self.compactIfNeeded();
            const avail = MAX_PCM_BUF - self.pcm_tail;
            if (avail == 0) break;
            const take = @min(avail, samples.len - pos);
            @memcpy(self.pcm[self.pcm_tail .. self.pcm_tail + take], samples[pos .. pos + take]);
            self.pcm_tail += take;
            pos += take;
            self.extractAvailableFrames();
        }
        return pos;
    }

    fn extractAvailableFrames(self: *FbankChunker) void {
        if (!self.started and self.pcm_tail - self.pcm_head >= 120) {
            self.started = true;
        }
        while (self.pcm_tail - self.pcm_head >= fbank_mod.FRAME_LEN and self.num_frames < MAX_FBANK_FRAMES) {
            var out: [fbank_mod.NUM_BINS]f32 = undefined;
            fbank_mod.computeWindow400(self.pcm[self.pcm_head..][0..fbank_mod.FRAME_LEN], &out);
            @memcpy(self.frames[self.num_frames * fbank_mod.NUM_BINS ..][0..fbank_mod.NUM_BINS], &out);
            self.num_frames += 1;
            self.pcm_head += fbank_mod.FRAME_SHIFT;
        }
        if (self.pcm_head > 0 and MAX_PCM_BUF - self.pcm_tail < 1440) {
            self.compactIfNeeded();
        }
    }

    /// 静默休眠期间仅保留最近 keep_frames 帧 Fbank 左上下文，丢弃更早帧。
    pub fn trimToTail(self: *FbankChunker, keep_frames: usize) void {
        if (self.num_frames <= keep_frames) return;
        const drop = self.num_frames - keep_frames;
        if (keep_frames > 0) {
            std.mem.copyForwards(
                f32,
                self.frames[0 .. keep_frames * fbank_mod.NUM_BINS],
                self.frames[drop * fbank_mod.NUM_BINS .. self.num_frames * fbank_mod.NUM_BINS],
            );
        }
        self.num_frames = keep_frames;
    }

    /// 若已攒够 45 帧，返回当前 45×80 窗口视图并按 32 帧步进消费。
    pub fn popChunk(self: *FbankChunker, dst: *[CHUNK_SIZE * fbank_mod.NUM_BINS]f32) bool {
        if (self.num_frames < CHUNK_SIZE) return false;
        @memcpy(dst, self.frames[0 .. CHUNK_SIZE * fbank_mod.NUM_BINS]);
        const rem_frames = self.num_frames - CHUNK_SHIFT;
        if (rem_frames > 0) {
            std.mem.copyForwards(
                f32,
                self.frames[0 .. rem_frames * fbank_mod.NUM_BINS],
                self.frames[CHUNK_SHIFT * fbank_mod.NUM_BINS .. self.num_frames * fbank_mod.NUM_BINS],
            );
        }
        self.num_frames = rem_frames;
        return true;
    }
};

test "streaming state advances per frame" {
    var st = StreamingState{};
    st.frame_index += 1;
    try std.testing.expectEqual(@as(u32, 1), st.frame_index);
    st.reset();
    try std.testing.expectEqual(@as(u32, 0), st.frame_index);
}

test "FbankChunker trimToTail preserves 640ms pre-wake context across sleep" {
    var chunker = FbankChunker{};
    var pcm: [16000]i16 = @splat(0);
    for (&pcm, 0..) |*s, i| s.* = @intFromFloat(@round(@sin(2.0 * std.math.pi * 500.0 * @as(f64, @floatFromInt(i)) / 16000.0) * 1000.0));
    _ = chunker.acceptPcmS16(&pcm);
    chunker.trimToTail(LEFT_CONTEXT);
    try std.testing.expectEqual(LEFT_CONTEXT, chunker.num_frames);
    var win: [CHUNK_SIZE * fbank_mod.NUM_BINS]f32 = undefined;
    try std.testing.expect(chunker.popChunk(&win));
}

test "FbankChunker produces 45x80 chunks stepping by 32 frames" {
    var ch = FbankChunker{};
    var pcm: [16000]i16 = undefined;
    for (&pcm, 0..) |*s, i| {
        const ang = 2.0 * std.math.pi * 440.0 * @as(f32, @floatFromInt(i)) / 16000.0;
        s.* = @intFromFloat(@sin(ang) * 8000.0);
    }
    var fed: usize = 0;
    var chunk: [CHUNK_SIZE * fbank_mod.NUM_BINS]f32 = undefined;
    var count: usize = 0;
    while (fed < pcm.len) {
        fed += ch.acceptPcmS16(pcm[fed..]);
        while (ch.popChunk(&chunk)) count += 1;
    }
    // 1 秒 = ~98 帧 -> (98 - 45)/32 + 1 = 2 chunks
    try std.testing.expect(count >= 2);
}
