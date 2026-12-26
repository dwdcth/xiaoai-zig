//! 单元测试总入口：引用全部模块，`zig build test`（native host）执行。

test {
    // 基础设施
    _ = @import("config.zig");

    // 音频 DSP（Phase 3）
    _ = @import("audio/ring_buffer.zig");
    _ = @import("audio/capture.zig");
    _ = @import("audio/resample.zig");
    _ = @import("audio/beamformer.zig");
    _ = @import("audio/aec_agc.zig");

    // 唤醒词 KWS 与声纹/人群识别（Phase 2 + 声纹扩展）
    _ = @import("kws/fft.zig");
    _ = @import("kws/fbank.zig");
    _ = @import("kws/weights.zig");
    _ = @import("kws/model_meta.zig");
    _ = @import("hot_kernels");
    _ = @import("kws/tensor_ops.zig");
    _ = @import("kws/graph.zig");
    _ = @import("kws/zipformer.zig");
    _ = @import("kws/decoder.zig");
    _ = @import("kws/voiceprint.zig");

    // 客户端与系统（Phase 4）
    _ = @import("client/open_xiaoai.zig");
    _ = @import("client/ox_conn.zig"); // 连接运行时：握手/收发循环/pending RPC/退避重连（含 loopback mock 集成测试）
    _ = @import("client/doubao_o2.zig");
    _ = @import("client/router.zig");
    _ = @import("system/lx06.zig");

    // 入口、内置 --unxz 与网页控制台（Phase 5+）
    _ = @import("web.zig");
    _ = @import("main.zig");
}
