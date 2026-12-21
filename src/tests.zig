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

    // 唤醒词 KWS（Phase 2）
    _ = @import("kws/fft.zig");
    _ = @import("kws/fbank.zig");
    _ = @import("kws/weights.zig");
    _ = @import("kws/model_meta.zig");
    _ = @import("kws/simd_kernels.zig");
    _ = @import("kws/tensor_ops.zig");
    _ = @import("kws/graph.zig");
    _ = @import("kws/zipformer.zig");
    _ = @import("kws/decoder.zig");

    // 客户端与系统（Phase 4）
    _ = @import("client/open_xiaoai.zig");
    _ = @import("client/doubao_o2.zig");
    _ = @import("client/router.zig");
    _ = @import("system/lx06.zig");

    // 入口与内置 --unxz（Phase 5）
    _ = @import("main.zig");
}
