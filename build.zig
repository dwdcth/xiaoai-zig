//! xiaoai-zig — LX06 音箱纯 Zig 融合客户端构建脚本（Zig 0.17.1）
//!
//! 主力目标  : aarch64-linux-musl + cortex_a53（LX06 Amlogic A113X，64位纯静态，
//!             通过子进程管道对接系统 32 位 arecord/aplay/ubus）
//! 回退目标  : -Dtarget=arm-linux-musleabihf（32位 Thumb-2 NEON 兼容构建）
//! 优化默认  : ReleaseSmall（SPEC: stripped 二进制 <= 500KB）
//! 单元测试  : zig build test（永远在本机 native 跑，纯数学/DSP/协议测试不依赖目标环境）

const std = @import("std");

pub fn build(b: *std.Build) void {
    // SPEC 要求默认 ReleaseSmall（体积预算 500KB）：
    // 裸 `zig build` 即出 ReleaseSmall；`-Doptimize=Debug` 供本地调试。
    const optimize = b.option(
        std.builtin.Optimize,
        "optimize",
        "Prioritize performance, safety, or binary size (default: ReleaseSmall)",
    ) orelse switch (b.graph.release_mode) {
        .off, .any, .small => std.builtin.Optimize.ReleaseSmall,
        .fast => std.builtin.Optimize.ReleaseFast,
        .safe => std.builtin.Optimize.ReleaseSafe,
    };

    // 主力交叉目标：aarch64-linux-musl + cortex_a53 + A113X 硬件密码学指令集 (aes/sha2/crc)。
    // 命令行 -Dtarget=arm-linux-musleabihf -Dcpu=cortex_a53 切到 32 位回退目标。
    const target = b.standardTargetOptions(.{
        .default_target = .{
            .cpu_arch = .aarch64,
            .os_tag = .linux,
            .abi = .musl,
            .cpu_model = .{ .explicit = &std.Target.aarch64.cpu.cortex_a53 },
            .cpu_features_add = std.Target.aarch64.featureSet(&.{ .aes, .sha2, .crc }),
        },
    });

    // ---------------- 热路径 SIMD 计算内核（P2 优化：单独开启 ReleaseFast 释放循环展开与 NEON 调度） ----------------
    const hot_kernels_mod = b.createModule(.{
        .root_source_file = b.path("src/kws/simd_kernels.zig"),
        .target = target,
        .optimize = if (optimize == .debug) .debug else .fast,
        .strip = true,
        .unwind_tables = if (optimize == .debug) .sync else .none,
        .error_tracing = if (optimize == .debug) true else false,
    });

    // ---------------- 主二进制 xiaoai-zig ----------------
    const exe_mod = b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = target,
        .optimize = optimize,
        // Linux 生产固件已将 waitpid/fcntl 迁至 std.os.linux 原生系统调用，彻底剥离 musl libc（~100 KiB）；
        // macOS 宿主机单测/联调工具按需保留 libc。
        .link_libc = if (target.result.os.tag == .linux) false else true,
        .strip = true, // 体积预算：去符号表
        .unwind_tables = if (optimize == .debug) .sync else .none, // 剥离 .eh_frame + .eh_frame_hdr (-38.6 KB)
        .error_tracing = if (optimize == .debug) true else false, // 剥离错误返回轨迹表
    });
    exe_mod.addImport("hot_kernels", hot_kernels_mod);

    const exe = b.addExecutable(.{
        .name = "xiaoai-zig",
        .root_module = exe_mod,
    });
    b.installArtifact(exe);

    // 发布体积审计：zig build size-check（仅在非 Debug 构建时有意义）
    const size_check = b.step(
        "size-check",
        "Report installed binary size vs the 500KB budget",
    );
    const size_check_run = b.addSystemCommand(&.{
        "sh", "-c",
        \\b_installed="zig-out/bin/xiaoai-zig"
        \\if [ ! -f "$b_installed" ]; then echo "binary missing: $b_installed"; exit 1; fi
        \\size=$(wc -c < "$b_installed")
        \\echo "xiaoai-zig size: ${size} bytes"
        \\if [ "$size" -gt 512000 ]; then
        \\  echo "OVER 500KB BUDGET (512000 bytes) by $((size - 512000)) bytes"
        \\  exit 1
        \\else
        \\  echo "within 500KB budget: $((512000 - size)) bytes to spare"
        \\fi
    });
    size_check.dependOn(&size_check_run.step);
    size_check_run.step.dependOn(b.getInstallStep());

    // ---------------- 单元测试（native host） ----------------
    const host_target = b.resolveTargetQuery(.{});
    const host_hot_kernels = b.createModule(.{
        .root_source_file = b.path("src/kws/simd_kernels.zig"),
        .target = host_target,
        .optimize = .Debug,
    });
    const unit_tests_mod = b.createModule(.{
        .root_source_file = b.path("src/tests.zig"),
        // 测试永远面向本机：DSP/协议单测是纯计算，不依赖目标环境。
        // 注意不能再调 standardTargetOptions（"target" 选项会重复声明）。
        .target = host_target,
        .optimize = .Debug,
    });
    unit_tests_mod.addImport("hot_kernels", host_hot_kernels);

    const unit_tests = b.addTest(.{ .root_module = unit_tests_mod });
    const run_unit_tests = b.addRunArtifact(unit_tests);
    const test_step = b.step("test", "Run unit tests (native host)");
    test_step.dependOn(&run_unit_tests.step);

    // ---------------- ox-smoke：open-xiaoai 连接运行时对端冒烟（host native） ----------------
    // 用法：zig build ox-smoke -- <ws://host:port[?u=&p=]> [--seconds N] [--reconnect N] [--shell]
    // 连接 → 101/Accept 校验 → get_version RPC → 事件循环；对端可用
    // .refs/open-xiaoai/apps/chat 或任意兼容服务。连接运行时本体在
    // src/client/ox_conn.zig（root 必须在 src/ 下才能相对 import，故拆此入口）。
    const ox_smoke_mod = b.createModule(.{
        .root_source_file = b.path("src/ox_smoke.zig"),
        .target = host_target,
        .optimize = .Debug, // 冒烟工具要日志与错误轨迹，不进体积预算
    });
    const ox_smoke = b.addExecutable(.{ .name = "ox-smoke", .root_module = ox_smoke_mod });
    const ox_smoke_step = b.step("ox-smoke", "Build open-xiaoai connection smoke client (host native)");
    ox_smoke_step.dependOn(&b.addInstallArtifact(ox_smoke, .{}).step);

    // ---------------- ox-host：完整客户端宿主机联调产物（host native，--ox-only） ----------------
    // 用法：zig build ox-host && ./zig-out/bin/ox-host --ox-only "ws://host:port"
    // 与 ox-smoke（仅连接运行时冒烟）不同：这是**完整 main.zig** 的 native
    // Debug 构建——KWS 资产走 build/packed 三级探测兜底路径；--ox-only 跳过
    // arecord 直连 server-go 二阶段对端（媒体下行泵/网页/遥测照常跑）。
    // aarch64 交叉产物在 macOS 宿主机跑不了的空缺由此补上；Debug 级别下
    // main.zig 的 panic 用默认实现，日志与错误轨迹全开。
    const ox_host_mod = b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = host_target,
        .optimize = .Debug, // 联调产物：日志与错误轨迹全开，不进体积预算
    });
    ox_host_mod.addImport("hot_kernels", host_hot_kernels); // kws/graph.zig 依赖
    const ox_host = b.addExecutable(.{ .name = "ox-host", .root_module = ox_host_mod });
    const ox_host_step = b.step("ox-host", "Build full xiaoai-zig for host-native ox-only integration (Debug)");
    ox_host_step.dependOn(&b.addInstallArtifact(ox_host, .{}).step);
}
