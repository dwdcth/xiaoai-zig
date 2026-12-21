//! 流式 Zipformer 编码器（Phase 2）。
//!
//! 模型：sherpa-onnx-kws-zipformer-zh-en-3M（chunk-16, left-64, int8）。
//! `StreamingState` 显式持有全部跨帧缓存（注意力 KV、卷积尾、下/上采样状态），
//! 推理路径零分配。算子图审计结论落在 docs/audit/zipformer-onnx-graph.md。

const std = @import("std");

pub const CHUNK_SIZE: usize = 16; // chunk-16：每帧携带的上下文
pub const LEFT_CONTEXT: usize = 64; // left-64：注意力左侧缓存帧数

/// 所有跨帧缓存的宿主。具体字段随 Phase 2 算子审计展开。
pub const StreamingState = struct {
    frame_index: u32 = 0,

    // TODO(Phase 2): 按 docs/audit/zipformer-onnx-graph.md 填充：
    //   - 各 Zipformer 层 attention KV cache（left-64）
    //   - depthwise conv 尾部缓存
    //   - 多尺度 downsample/upsample 残差状态
    //   - encoder 输出投影累加器
};

test "streaming state advances per frame" {
    var st = StreamingState{};
    st.frame_index += 1;
    try std.testing.expectEqual(@as(u32, 1), st.frame_index);
}
