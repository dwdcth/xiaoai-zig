//! xiaoai-zig — LX06 音箱纯 Zig 融合客户端入口。
//!
//! 融合来源：
//!   - cxjava/open-xiaoai        : 多服务端 WebSocket/RPC/音乐联动（src/client/open_xiaoai.zig）
//!   - dudulabubu/lx06-xiaomi-doubao : 6麦波束成形 + SubbandAEC + KwsAgc + 豆包O2
//!                                   （src/audio/、src/kws/、src/client/doubao_o2.zig）
//!
//! 启动顺序（Phase 4 完整落地）：
//!   1. 解析 /data/xiaoai/config.ini            (src/config.zig)
//!   2. 解压 kws_weights.bin.zst -> /tmp 并 mmap (src/kws/model_loader.zig)
//!   3. 拉起 arecord 子进程（48k/8ch/S32 管道）   (src/audio/capture.zig)
//!   4. 启动 DSP 流水线（降采样/波束/AEC/AGC）     (src/audio/pipeline.zig)
//!   5. 启动 KWS 流式推理 + 音素前缀树解码        (src/kws/)
//!   6. 启动路由状态机（豆包O2 / open-xiaoai / 原生小爱）(src/client/router.zig)
//!   7. 启动 /tmp/log/messages 原生唤醒监听       (src/system/lx06.zig)

const std = @import("std");

pub const version = "0.1.0-phase1";

pub fn main() !void {
    // 本客户端运行期零堆分配：全部内存在启动期静态/一次性分配。
    // Phase 1 仅验证骨架与构建配置。
    // （Phase 4 切换到 std.Io 正式管道；当前用 debug 输出避免引入 Io 实例。）
    std.debug.print("xiaoai-zig {s} — LX06 pure-Zig fusion client\n", .{version});
    std.debug.print("build target: {s}-{s}\n", .{
        @tagName(@import("builtin").target.cpu.arch),
        @tagName(@import("builtin").target.abi),
    });
}
