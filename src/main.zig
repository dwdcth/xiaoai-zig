//! xiaoai-zig — LX06 音箱纯 Zig 融合客户端入口（Phase 5 发布版）。
//!
//! 融合来源：
//!   - cxjava/open-xiaoai        : 多服务端 WebSocket/RPC/音乐联动（src/client/open_xiaoai.zig）
//!   - dudulabubu/lx06-xiaomi-doubao : 6 麦波束成形 + SubbandAec + KwsAgc + 豆包 O2
//!                                   （src/audio/、src/kws/、src/client/doubao_o2.zig）
//!
//! 启动流程：
//!   1. 解析 CLI 与 /data/xiaoai-zig/config.ini（支持 --check-config / --kws-only / --kws-diagnostics / --ox-only）
//!   2. 三级自动探测并 mmap 权重与图：
//!        (1) /usr/share/xiaoai-zig/   (固件内置直读)
//!        (2) /tmp/xiaoai-zig/         (/data/*.xz 开机解压或 WEIGHTS_URL 拉取)
//!        (3) build/packed/            (宿主机调试兜底)
//!   3. 拉起 arecord（48k/8ch/S32_LE + F_SETPIPE_SZ 1MB -> 2MiB SPSC RingBuffer）
//!   4. DSP 流水线：Lx06Decimator48To16 -> Lx06SpatialBeamformer -> SubbandAec -> KwsAgc
//!   5. 离线 KWS：FbankChunker -> Zipformer (XGF1+XZW1) -> KeywordDecoder (8-beam + AC)
//!   6. 共存与路由：NativeWakeMonitor (/tmp/log/messages 30ms) + Router + AplayPlayer + LedController

const std = @import("std");
const builtin = @import("builtin");

const config_mod = @import("config.zig");
const capture_mod = @import("audio/capture.zig");
const resample_mod = @import("audio/resample.zig");
const beamformer_mod = @import("audio/beamformer.zig");
const aec_agc_mod = @import("audio/aec_agc.zig");
const weights_mod = @import("kws/weights.zig");
const zipformer_mod = @import("kws/zipformer.zig");
const decoder_mod = @import("kws/decoder.zig");
const fbank_mod = @import("kws/fbank.zig");
const voiceprint_mod = @import("kws/voiceprint.zig");
const lx06_mod = @import("system/lx06.zig");
const open_xiaoai_mod = @import("client/open_xiaoai.zig");
const ox_runtime_mod = @import("client/ox_runtime.zig");
const doubao_mod = @import("client/doubao_o2.zig");
const router_mod = @import("client/router.zig");
const web_mod = @import("web.zig");
const log = @import("log.zig");

pub const version = "0.7.0";

fn minimalPanic(msg: []const u8, _: ?usize) noreturn {
    log.writeRaw("PANIC: ");
    log.writeRaw(msg);
    log.writeRaw("\n");
    std.process.abort();
}

/// 发布构建剥离 DWARF/ELF 栈展开器与 std.Progress（V1 优化：省 ~120KB 二进制与 ~768KB RAM）。
/// Zig 0.17 起 root.panic 须为 FullPanic 构造的 type（2 参 fn 直接作值会走
/// deprecated 3 参兼容路径而炸）：debug/test 走 std 默认全功能 handler。
pub const panic = if (builtin.is_test or builtin.mode == .debug)
    std.debug.FullPanic(std.debug.defaultPanic)
else
    std.debug.FullPanic(minimalPanic);

const CliOptions = struct {
    config_path: ?[]const u8 = null,
    keywords_override: ?[]const u8 = null,
    s32_shift_override: ?u5 = null,
    web_port_override: ?u16 = null,
    no_web: bool = false,
    unxz_src: ?[]const u8 = null,
    unxz_dst: ?[]const u8 = null,
    check_config: bool = false,
    kws_only: bool = false,
    kws_diagnostics: bool = false,
    kws_bench: bool = false,
    /// 宿主机 ox-only 联调模式（e2e 二阶段方式 2）：跳过 arecord，
    /// 启动即请求连接 open-xiaoai，主循环只跑媒体下行泵/网页/遥测。
    ox_only: bool = false,
    show_version: bool = false,
    switch_mode: bool = false,
    switch_keywords: ?[]const u8 = null,
    ws_urls: [config_mod.MAX_SERVERS][]const u8 = @splat(""),
    ws_url_count: usize = 0,
};

fn parseCli(args: std.process.Args) !CliOptions {
    var opts = CliOptions{};
    var it = std.process.Args.Iterator.init(args);
    _ = it.next(); // argv[0]
    while (it.next()) |arg| {
        if (std.mem.eql(u8, arg, "--version") or std.mem.eql(u8, arg, "-V")) {
            opts.show_version = true;
        } else if (std.mem.eql(u8, arg, "--unxz")) {
            opts.unxz_src = it.next() orelse return error.MissingUnxzSrc;
            opts.unxz_dst = it.next() orelse return error.MissingUnxzDst;
        } else if (std.mem.eql(u8, arg, "--check-config")) {
            opts.check_config = true;
        } else if (std.mem.eql(u8, arg, "--kws-only")) {
            opts.kws_only = true;
        } else if (std.mem.eql(u8, arg, "--kws-diagnostics")) {
            opts.kws_diagnostics = true;
        } else if (std.mem.eql(u8, arg, "--kws-bench")) {
            opts.kws_bench = true;
        } else if (std.mem.eql(u8, arg, "--ox-only")) {
            opts.ox_only = true;
        } else if (std.mem.eql(u8, arg, "-switch")) {
            opts.switch_mode = true;
        } else if (std.mem.eql(u8, arg, "-c") or std.mem.eql(u8, arg, "--config")) {
            opts.config_path = it.next() orelse return error.MissingConfigPath;
        } else if (std.mem.eql(u8, arg, "--keywords-file")) {
            opts.keywords_override = it.next() orelse return error.MissingKeywordsPath;
        } else if (std.mem.eql(u8, arg, "--kws-s32-shift")) {
            const v = it.next() orelse return error.MissingShiftValue;
            opts.s32_shift_override = try std.fmt.parseInt(u5, v, 10);
        } else if (std.mem.eql(u8, arg, "--web-port")) {
            const v = it.next() orelse return error.MissingWebPort;
            opts.web_port_override = try std.fmt.parseInt(u16, v, 10);
        } else if (std.mem.eql(u8, arg, "--no-web")) {
            opts.no_web = true;
        } else if (std.mem.eql(u8, arg, "-switch-keywords")) {
            opts.switch_keywords = it.next() orelse return error.MissingSwitchKeywords;
        } else if (std.mem.startsWith(u8, arg, "ws://") or std.mem.startsWith(u8, arg, "wss://")) {
            if (opts.ws_url_count < config_mod.MAX_SERVERS) {
                opts.ws_urls[opts.ws_url_count] = arg;
                opts.ws_url_count += 1;
            }
        }
    }
    return opts;
}

/// 三级权重/图路径自动探测（firmware -> /tmp 解压/拉取 -> 本地开发目录）。
fn resolveModelAsset(io: std.Io, explicit: []const u8, filename: []const u8, buf: []u8) ?[]const u8 {
    const dir = std.Io.Dir.cwd();
    if (explicit.len > 0) {
        if (dir.access(io, explicit, .{})) |_| return explicit else |_| {}
    }
    const prefixes = [_][]const u8{
        "/usr/share/xiaoai-zig",
        "/tmp/xiaoai-zig",
        "build/packed",
    };
    for (prefixes) |pref| {
        const cand = std.fmt.bufPrint(buf, "{s}/{s}", .{ pref, filename }) catch continue;
        if (dir.access(io, cand, .{})) |_| return cand else |_| {}
    }
    return null;
}

fn mmapReadOnly(io: std.Io, path: []const u8) ![]align(std.heap.page_size_min) const u8 {
    const f = try std.Io.Dir.cwd().openFile(io, path, .{});
    defer f.close(io);
    const sz: usize = @intCast(try lx06_mod.NativeWakeMonitor.fileSizeCompat(io, f));
    // 只读共享映射：直接引用 /tmp tmpfs 页缓存，绝不分配私有匿名副本
    return std.posix.mmap(null, sz, std.posix.PROT{ .READ = true }, .{ .TYPE = .SHARED }, f.handle, 0);
}

fn nowMs(io: std.Io) u64 {
    const ts = std.Io.Clock.awake.now(io);
    const ms = ts.toMilliseconds();
    return if (ms < 0) 0 else @intCast(ms);
}

pub fn decompressXzFile(io: std.Io, gpa: std.mem.Allocator, src_path: []const u8, dst_path: []const u8) !void {
    const dir = std.Io.Dir.cwd();
    const in_f = try dir.openFile(io, src_path, .{});
    defer in_f.close(io);
    const out_f = try dir.createFile(io, dst_path, .{ .truncate = true });
    defer out_f.close(io);

    var in_buf: [16 * 1024]u8 = undefined;
    var f_reader = in_f.reader(io, &in_buf);
    var decomp = try std.compress.xz.Decompress.init(&f_reader.interface, gpa, &.{});
    defer decomp.deinit();

    var out_buf: [16 * 1024]u8 = undefined;
    var f_writer = out_f.writer(io, &out_buf);
    _ = try decomp.reader.streamRemaining(&f_writer.interface);
    try f_writer.interface.flush();
}

test "builtin --unxz decompresses kws_graph.flat.bin.xz bit-for-bit" {
    const io = std.testing.io;
    const gpa = std.testing.allocator;
    const dir = std.Io.Dir.cwd();
    const xz_path = "build/packed/kws_graph.flat.bin.xz";
    const ref_path = "build/packed/kws_graph.flat.bin";
    dir.access(io, xz_path, .{}) catch return;
    dir.access(io, ref_path, .{}) catch return;

    const out_path = "build/packed/.test_unxz_graph.tmp";
    defer dir.deleteFile(io, out_path) catch {};

    try decompressXzFile(io, gpa, xz_path, out_path);

    const got = try dir.readFileAlloc(io, out_path, gpa, .limited(2 << 20));
    defer gpa.free(got);
    const want = try dir.readFileAlloc(io, ref_path, gpa, .limited(2 << 20));
    defer gpa.free(want);
    try std.testing.expectEqualSlices(u8, want, got);
}

pub fn main(init: std.process.Init) u8 {
    runMain(init) catch |err| {
        log.print("FATAL: {s}\n", .{@errorName(err)});
        return 1;
    };
    return 0;
}

fn runMain(init: std.process.Init) !void {
    const gpa = init.gpa;
    const io = init.io;
    const cli = try parseCli(init.minimal.args);

    if (cli.show_version) {
        log.print("xiaoai-zig {s} ({s}-{s})\n", .{
            version,
            @tagName(builtin.target.cpu.arch),
            @tagName(builtin.target.abi),
        });
        return;
    }

    if (cli.unxz_src) |src_p| {
        try decompressXzFile(io, gpa, src_p, cli.unxz_dst.?);
        return;
    }

    // 1. 加载并校验配置
    var ini_storage: ?[]u8 = null;
    defer if (ini_storage) |b| gpa.free(b);

    var cfg = config_mod.Config{};
    if (cli.config_path) |p| {
        ini_storage = try std.Io.Dir.cwd().readFileAlloc(io, p, gpa, .limited(config_mod.MAX_INI_BYTES));
        cfg = try config_mod.Config.parseIni(ini_storage.?);
    }
    if (cli.s32_shift_override) |sh| cfg.s32_shift = sh;
    if (cli.keywords_override) |kp| cfg.keywords_file = kp;
    if (cli.web_port_override) |wp| cfg.web_port = wp;
    if (cli.no_web) cfg.web_enabled = false;
    if (cli.switch_mode) cfg.switch_mode = true;
    if (cli.switch_keywords) |sk| cfg.switch_keywords = sk;
    if (cli.ws_url_count > 0) {
        for (0..cli.ws_url_count) |i| cfg.open_xiaoai_servers_buf[i] = cli.ws_urls[i];
        cfg.open_xiaoai_server_count = cli.ws_url_count;
    }
    try cfg.validate();

    if (cli.check_config) {
        log.print("config ok: alsa={s} s32_shift={d} gain={d:.2} servers={d}\n", .{
            cfg.alsa_device, cfg.s32_shift, cfg.playback_gain, cfg.servers().len,
        });
        return;
    }

    log.print("xiaoai-zig {s} starting ({s}-{s}, alsa={s}, shift={d})\n", .{
        version,
        @tagName(builtin.target.cpu.arch),
        @tagName(builtin.target.abi),
        cfg.alsa_device,
        cfg.s32_shift,
    });

    // 2. 三级自动探测并 mmap XZW1 权重与 XGF1 平坦图
    var wpath_buf: [256]u8 = undefined;
    var gpath_buf: [256]u8 = undefined;
    const wpath = resolveModelAsset(io, cfg.weights_path, "kws_weights.bin", &wpath_buf) orelse {
        log.print("ERROR: kws_weights.bin not found in /usr/share/xiaoai-zig, /tmp/xiaoai-zig, or build/packed\n", .{});
        return error.ModelNotFound;
    };
    const gpath = resolveModelAsset(io, cfg.graph_path, "kws_graph.flat.bin", &gpath_buf) orelse {
        log.print("ERROR: kws_graph.flat.bin not found\n", .{});
        return error.ModelNotFound;
    };
    log.print("loading KWS model: weights={s}, graph={s}\n", .{ wpath, gpath });

    const wmap = try mmapReadOnly(io, wpath);
    defer std.posix.munmap(wmap);
    var wz = try weights_mod.Weights.parse(wmap, gpa);
    defer wz.deinit();

    const gmap = try mmapReadOnly(io, gpath);
    defer std.posix.munmap(gmap);
    var zf = try zipformer_mod.Zipformer.init(gmap, &wz, gpa);
    defer zf.deinit();

    // 加载唤醒词表（优先级：config.ini [wakeup] keywords > keywords_file > 内置 14 行豆包豆包词表）
    var kw_owned: ?[]u8 = null;
    defer if (kw_owned) |b| gpa.free(b);
    const kw_compiled_buf = try gpa.alloc(u8, 16 * 1024);
    defer gpa.free(kw_compiled_buf);
    const kw_text: []const u8 = if (cfg.keywords.len > 0)
        try decoder_mod.compileKeywordsConfigWithThreshold(cfg.keywords, cfg.kws_threshold, kw_compiled_buf)
    else if (cfg.keywords_file.len > 0) blk: {
        kw_owned = try std.Io.Dir.cwd().readFileAlloc(io, cfg.keywords_file, gpa, .limited(64 << 10));
        break :blk kw_owned.?;
    } else decoder_mod.DEFAULT_KEYWORDS_TXT;

    var cg = try decoder_mod.ContextGraph.init(gpa, cfg.kws_score, cfg.kws_threshold);
    defer cg.deinit(gpa);
    try cg.buildFromText(gpa, kw_text);
    var kws_dec = try gpa.create(decoder_mod.KeywordDecoder);
    defer gpa.destroy(kws_dec);
    kws_dec.initInPlace();
    const env_kws_debug_phones = if (init.environ_map.get("KWS_DEBUG_PHONES")) |v| std.mem.eql(u8, v, "1") else false;
    var kws_debug_phones = env_kws_debug_phones or cfg.kws_debug_phones;
    kws_dec.debug_enabled = kws_debug_phones;
    if (kws_debug_phones) {
        log.print("[kws-dbg] enabled\n", .{});
    }
    var chunker = try gpa.create(zipformer_mod.FbankChunker);
    defer gpa.destroy(chunker);
    chunker.initInPlace();

    // 3. 初始化 DSP 流水线（启动期一次性分配，热路径零分配；512 KiB 环形缓冲 + 1 MiB 内核管道 = >1s 抗抖动）
    const ring_backing = try gpa.alloc(u8, 512 << 10);
    defer gpa.free(ring_backing);
    var cap = try capture_mod.ArecordCapture.init(.{
        .alsa_device = cfg.alsa_device,
        .s32_shift = cfg.s32_shift,
    }, ring_backing);

    var decim = try gpa.create(resample_mod.Lx06Decimator48To16);
    defer gpa.destroy(decim);
    decim.* = resample_mod.Lx06Decimator48To16.init(cfg.s32_shift);

    var bf = try gpa.create(beamformer_mod.Lx06SpatialBeamformer);
    defer gpa.destroy(bf);
    bf.initInPlace();

    var kws_aec = try aec_agc_mod.MultiMicSubbandAec.init(gpa);
    defer kws_aec.deinit(gpa);
    var kws_agc = aec_agc_mod.KwsAgc{};

    if (cli.kws_bench) {
        // 离线硬件自测基准：零干扰运行 12 步 Zipformer + 20 块 6 麦 DSP + 声纹提取，实测耗时与 VmRSS
        const raw_s32 = try gpa.alloc(i32, capture_mod.CHUNK_FRAMES_48K * capture_mod.NATIVE_CHANNELS);
        defer gpa.free(raw_s32);
        for (raw_s32, 0..) |*v, idx| v.* = @as(i32, @intCast((idx *% 2654435761) & 0xFFFF)) << 12;
        var p16: [1440 * 8]i16 = undefined;
        var mono: [1440]i16 = undefined;
        const t_d0 = nowMs(io);
        for (0..20) |_| {
            const nf = decim.process(raw_s32, &p16);
            _ = aec_agc_mod.hasActiveRefCh7(p16[0 .. nf * 8]);
            _ = bf.process(p16[0 .. nf * 8], 8, false, mono[0..nf]);
            kws_agc.process(mono[0..nf]);
        }
        const dsp20_ms = nowMs(io) -| t_d0;
        const t_a0 = nowMs(io);
        for (0..20) |_| kws_aec.process8chInPlace(p16[0 .. 1440 * 8]);
        const aec20_ms = nowMs(io) -| t_a0;

        var fb: [zipformer_mod.CHUNK_SIZE * fbank_mod.NUM_BINS]f32 = undefined;
        for (&fb, 0..) |*v, idx| v.* = @as(f32, @floatFromInt(@as(i32, @intCast(idx % 64)) - 32)) * 0.1;
        // 预热 1 步
        _ = try zf.runEncoderChunk(&fb);
        const t_e0 = nowMs(io);
        var dec_ms_sum: u64 = 0;
        for (0..12) |_| {
            const eo = try zf.runEncoderChunk(&fb);
            const td0 = nowMs(io);
            _ = try kws_dec.decodeFrames(&zf, eo, &cg);
            dec_ms_sum += nowMs(io) -| td0;
        }
        const enc12_ms = (nowMs(io) -| t_e0) -| dec_ms_sum;

        const vp_pcm = try gpa.alloc(i16, 16000 * 2);
        defer gpa.free(vp_pcm);
        for (vp_pcm, 0..) |*v, idx| {
            const phase = @as(f32, @floatFromInt(idx)) * (2.0 * std.math.pi * 180.0 / 16000.0);
            v.* = @intFromFloat(@sin(phase) * 8000.0);
        }
        const t_v0 = nowMs(io);
        for (0..10) |_| _ = voiceprint_mod.extractFeatures(vp_pcm, null);
        const vp10_ms = nowMs(io) -| t_v0;

        log.print("[bench] dsp={d:.2}ms/90ms aec={d:.2}ms/90ms enc={d:.1}ms/320ms dec={d:.2}ms/step vp2s={d:.2}ms\n", .{
            @as(f64, @floatFromInt(dsp20_ms)) / 20.0,
            @as(f64, @floatFromInt(aec20_ms)) / 20.0,
            @as(f64, @floatFromInt(enc12_ms)) / 12.0,
            @as(f64, @floatFromInt(dec_ms_sum)) / 12.0,
            @as(f64, @floatFromInt(vp10_ms)) / 10.0,
        });
        // 额外运行 4 步按算子画像，精确定位 Cortex-A53 耗时分布
        var ns_by_op: [46]u64 = @splat(0);
        const enc_sec = &zf.graph.sections[0];
        @memcpy(enc_sec.bufs[zf.enc_x_i].f, &fb);
        for (0..4) |_| try enc_sec.runProfiled(io, &ns_by_op);
        for (std.enums.values(@import("kws/graph.zig").Op)) |op| {
            const ms = @as(f64, @floatFromInt(ns_by_op[@backingInt(op)])) / 4_000_000.0;
            if (ms >= 1.5) log.print("[bench-op] {s}: {d:.1}ms\n", .{ @tagName(op), ms });
        }
        if (std.Io.Dir.cwd().openFile(io, "/proc/self/status", .{})) |sf| {
            defer sf.close(io);
            var sbuf: [2048]u8 = undefined;
            var sr = sf.reader(io, &sbuf);
            const stxt = sr.interface.peekGreedy(1) catch "";
            var lines = std.mem.splitScalar(u8, stxt, '\n');
            while (lines.next()) |ln| {
                if (std.mem.startsWith(u8, ln, "VmRSS:") or std.mem.startsWith(u8, ln, "VmHWM:")) {
                    log.print("[bench] {s}\n", .{ln});
                }
            }
        } else |_| {}
        return;
    }

    // 4. 初始化 LX06 系统控制、路由与双协议会话状态
    var native_mon: lx06_mod.NativeWakeMonitor = undefined;
    native_mon.initInPlace();
    var led = lx06_mod.LedController{};
    var aplay = lx06_mod.AplayPlayer.init(.{ .playback_gain = cfg.playback_gain });
    defer aplay.stop();

    var router = router_mod.Router{
        .exit_playback_threshold = cfg.exit_playback_threshold,
        .default_backend = if (cfg.doubao_api_key.len > 0) .doubao_o2 else .open_xiaoai_chat,
    };
    var o2_sess = doubao_mod.Session.init(.{
        .api_key = cfg.doubao_api_key,
        .app_key = cfg.doubao_appkey,
        .voice = cfg.doubao_voice,
        .bot_name = cfg.doubao_bot_name,
        .system_role = cfg.doubao_system_role,
        .speaking_style = cfg.doubao_speaking_style,
        .end_smooth_window_ms = cfg.doubao_end_smooth_window_ms,
        .websearch_api_key = cfg.doubao_websearch_api_key,
        .websearch_type = cfg.doubao_websearch_type,
    }, nowMs(io));

    // open-xiaoai 客户端独立线程运行时（Round 4 最终集成）：
    //   std.Thread.spawn 起独立线程（ReconnectDriver 退避重连 + Bridge 9 命令
    //   RPC 服务端角色 + watcher 三件套 + RecordUplink 分块上行）；
    //   主循环只走原子命令与 SPSC 环（pushRecordPcm / readPlayPcm），热路径无锁。
    // init 失败路径（评审 P0-2）：完整 defer（shutdown/deinitBacking/destroy）
    // 绝不能在 `try ox_rt.init` 之前挂——init OOM 时对未初始化内存执行
    // join/释放野指针。改为 init 前仅 errdefer destroy（配合 init 内部的
    // errdefer free 环缓冲），init 成功后再挂完整 defer。
    var ox_rt = try gpa.create(ox_runtime_mod.OxRuntime);
    var ox_rt_inited = false;
    errdefer if (!ox_rt_inited) gpa.destroy(ox_rt);
    try ox_rt.init(io, gpa);
    ox_rt_inited = true;
    defer {
        ox_rt.shutdown();
        ox_rt.deinitBacking();
        gpa.destroy(ox_rt);
    }
    ox_rt.exec_shell = true; // 真机：run_shell 真起子进程（停止脚本/系统联控）
    ox_rt.applyConfig(io, &cfg);
    try ox_rt.start();

    // --ox-only（二阶段只读检查 #4：宿主机运行限制）：无 LX06 硬件时宿主机
    // 直接跑完整 xiaoai-zig 联调 server-go 二阶段——跳过唤醒词路径，启动
    // 即请求连接 open-xiaoai（真机不加此开关，仍走唤醒词 A 触发）。
    if (cli.ox_only) {
        ox_rt.requestConnect();
        log.print("[ox] ox-only：跳过唤醒词路径，启动即请求连接 open-xiaoai\n", .{});
    }

    // 4.5 初始化声纹库与内置局域网网页配置后台（独立线程，不阻塞音频主循环）
    var web_state = try gpa.create(web_mod.SharedState);
    defer gpa.destroy(web_state);
    web_state.init(&cfg, cli.config_path orelse "", version);
    web_state.vp_bank.loadFromFile(io, cfg.voiceprint_file) catch {};
    log.print("voiceprint bank loaded: {d} profiles (enabled={any}, file={s})\n", .{
        web_state.vp_bank.count(), cfg.voiceprint_enabled, cfg.voiceprint_file,
    });

    var web_server = web_mod.Server{
        .io = io,
        .state = web_state,
        .port = cfg.web_port,
    };
    if (cfg.web_enabled) {
        web_server.start() catch |err| {
            log.print("[web] failed to start HTTP server: {any}\n", .{err});
        };
    }

    // 1.6s 唤醒前语音滚动缓冲（25600×2B = 51KB，供唤醒瞬间提取声纹与老人/小孩特征）
    const VP_RING_LEN: usize = 16000 * 16 / 10;
    const vp_ring = try gpa.alloc(i16, VP_RING_LEN);
    defer gpa.free(vp_ring);
    @memset(vp_ring, 0);
    const vp_win = try gpa.alloc(i16, VP_RING_LEN);
    defer gpa.free(vp_win);
    var vp_ring_pos: usize = 0;

    // 热重载 INI 持有缓冲
    var hot_ini_buf = try gpa.alloc(u8, config_mod.MAX_INI_BYTES);
    defer gpa.free(hot_ini_buf);

    // 5. 拉起 arecord 子进程进入实时 90ms 主循环（--ox-only 跳过）
    const audio_on = !cli.ox_only;
    if (audio_on) try cap.start(io);
    defer cap.stop(); // 未启动时为无害 no-op

    const raw_chunk_s32 = try gpa.alloc(i32, capture_mod.CHUNK_FRAMES_48K * capture_mod.NATIVE_CHANNELS);
    defer gpa.free(raw_chunk_s32);
    const raw_chunk = std.mem.sliceAsBytes(raw_chunk_s32);
    var pcm16_8ch: [1440 * 8]i16 = undefined;
    var kws_mono: [1440]i16 = undefined;
    var asr_mono: [1440]i16 = undefined;
    var fb_chunk: [zipformer_mod.CHUNK_SIZE * fbank_mod.NUM_BINS]f32 = undefined;

    var aec_cooldown_chunks: u8 = 0;
    var led_test_off_at_ms: u64 = 0;
    var last_poll_ms: u64 = 0;
    var last_diag_ms: u64 = nowMs(io);
    var last_dbg_ms: u64 = 0;
    var dbg_peak_msq: u64 = 0;
    var dbg_peak_s16: u32 = 0;
    var dbg_peak_s32: u32 = 0;
    var dbg_phone_buf: [256]u8 = undefined;
    var last_ui_sync_ms: u64 = nowMs(io);
    var chunks_processed: u64 = 0;
    var dsp_total_ms: u64 = 0;
    var enc_total_ms: u64 = 0;
    var dec_total_ms: u64 = 0;
    var kws_steps: u64 = 0;
    var play_gen: ?u32 = null; // ox play 流的 AplayPlayer 播放代（仅 start 成功后置位，防 gen==0 首帧误起 aplay）
    var applied_play_rate: u32 = 0; // 当前 aplay 已对齐的采样率（变化即重启，评审 P1-7）
    var play_read_buf: [4096]u8 = undefined; // play 环 → AplayPlayer 读出段
    var play_scratch: [2048]i16 = undefined; // writePcmS16 软限幅 scratch
    var wake_child_pid: std.posix.pid_t = 0; // 本地唤醒提示音 aplay 子进程 PID（非阻塞回收）
    var pause_child_pid: std.posix.pid_t = 0; // 无条件暂停 mphelper pause 子进程 PID（非阻塞回收）
    var wake_sound_played = false;
    var wake_sound_due_ms: u64 = 0; // 280ms(安静)/340ms(外放) 连说检测窗口：安静到期才播「我在」，真连说则仅清 due_ms
    var last_wake_sound_ms: u64 = 0;
    var last_ox_wake_ms: u64 = 0; // 最近一次唤醒 A 命中时刻（兼作 200ms 尾音屏蔽与 45s 会话安全超时基准）
    var ox_dialog_active: bool = false; // 会话全周期保持远场自适应增益（含多轮追问窗），finish/close/45s 超时清零
    var asr_gain_env: f32 = 1.0; // 帧间语音包络拖尾保持（硬上限 3 块 ~270ms 平滑释放，防底噪拖住 VAD）
    var asr_hold_chunks: u8 = 0;
    var prev_raw_msq: u64 = 0; // 上一块未过 AGC 的波束能量（用于识别尾音混响衰减）
    var ambient_rms_ema: f32 = 65.0; // 慢速环境底噪基线（非唤醒且非播音期更新，clamp 50..240）
    defer if (builtin.os.tag == .linux and wake_child_pid > 0) lx06_mod.reapBlocking(wake_child_pid);
    defer if (builtin.os.tag == .linux and pause_child_pid > 0) lx06_mod.reapBlocking(pause_child_pid);

    log.print("xiaoai-zig ready (keywords={d}, kws_only={any}, ox_only={any}, ox_servers={d}, web={any}:{d})\n", .{
        cg.num_keywords, cli.kws_only, cli.ox_only, cfg.servers().len, cfg.web_enabled, cfg.web_port,
    });

    while (true) {
        const t_now = nowMs(io);

        // 每 30ms 轮询一次 /tmp/log/messages 监听原生「小爱同学」唤醒 + 处理网页热重载/快捷动作
        if (t_now -| last_poll_ms >= lx06_mod.NATIVE_POLL_MS) {
            last_poll_ms = t_now;
            if (builtin.os.tag == .linux and wake_child_pid > 0) {
                if (lx06_mod.tryReap(wake_child_pid) != null) wake_child_pid = 0;
            }
            if (builtin.os.tag == .linux and pause_child_pid > 0) {
                if (lx06_mod.tryReap(pause_child_pid) != null) pause_child_pid = 0;
            }
            if (native_mon.pollFile(io, t_now) == .wake) {
                const eff = router.onNativeXiaoAiWake(t_now);
                if (eff.interrupt_playback) _ = aplay.interrupt();
                if (eff.cancel_cloud_response) o2_sess.cancelResponse();
                if (eff.close_session) {
                    // 原生「小爱同学」让位：ox 会话 dispose（断开连接 + 清重连意图）
                    ox_rt.requestDispose();
                    log.print("[native] xiaoai wake -> ox 会话 dispose\n", .{});
                }
                if (eff.native_led_takeover) _ = led.nativeTakeover(io);
                wake_sound_due_ms = 0;
                last_ox_wake_ms = 0;
                ox_dialog_active = false;
                asr_gain_env = 1.0;
                asr_hold_chunks = 0;
                zf.reset();
                kws_dec.reset();
                chunker.reset();
                log.print("[native] xiaoai wake detected -> yielded for 2s\n", .{});
            }
            if (web_state.config_dirty.swap(false, .acq_rel)) {
                web_state.mu.lockUncancelable(io);
                const n = web_state.ini_len;
                @memcpy(hot_ini_buf[0..n], web_state.ini_buf[0..n]);
                web_state.mu.unlock(io);
                if (config_mod.Config.parseIni(hot_ini_buf[0..n])) |new_cfg| {
                    cfg = new_cfg;
                    decim.s32_shift = cfg.s32_shift;
                    kws_debug_phones = env_kws_debug_phones or cfg.kws_debug_phones;
                    kws_dec.debug_enabled = kws_debug_phones;
                    if (!kws_debug_phones) {
                        kws_dec.debug_toks_len = 0;
                        kws_dec.debug_blanks = 0;
                    }
                    aplay.cfg.playback_gain = cfg.playback_gain;
                    router.exit_playback_threshold = cfg.exit_playback_threshold;
                    router.default_backend = if (cfg.doubao_api_key.len > 0) .doubao_o2 else .open_xiaoai_chat;
                    o2_sess.cfg.api_key = cfg.doubao_api_key;
                    o2_sess.cfg.voice = cfg.doubao_voice;
                    o2_sess.cfg.bot_name = cfg.doubao_bot_name;
                    o2_sess.cfg.system_role = cfg.doubao_system_role;
                    o2_sess.cfg.speaking_style = cfg.doubao_speaking_style;
                    o2_sess.cfg.websearch_api_key = cfg.doubao_websearch_api_key;
                    // ox 线程配置热重载：servers/switch 深拷贝快照 + driver 重建
                    // （Round 4；连接不打断，重连取新 activeUrl）
                    ox_rt.applyConfig(io, &cfg);

                    // 实时热重建 Aho-Corasick 唤醒词前缀树（保留 keywords_file，避免热重载丢失自定义词表）
                    const new_kw_txt: []const u8 = if (cfg.keywords.len > 0)
                        (decoder_mod.compileKeywordsConfigWithThreshold(cfg.keywords, cfg.kws_threshold, kw_compiled_buf) catch decoder_mod.DEFAULT_KEYWORDS_TXT)
                    else if (cfg.keywords_file.len > 0) blk: {
                        if (std.Io.Dir.cwd().readFileAlloc(io, cfg.keywords_file, gpa, .limited(64 << 10))) |loaded| {
                            if (kw_owned) |prev| gpa.free(prev);
                            kw_owned = loaded;
                            break :blk loaded;
                        } else |_| {
                            break :blk if (kw_owned) |prev| prev else decoder_mod.DEFAULT_KEYWORDS_TXT;
                        }
                    } else decoder_mod.DEFAULT_KEYWORDS_TXT;
                    if (decoder_mod.ContextGraph.init(gpa, cfg.kws_score, cfg.kws_threshold)) |*new_cg_val| {
                        var new_cg = new_cg_val.*;
                        if (new_cg.buildFromText(gpa, new_kw_txt)) |_| {
                            cg.deinit(gpa);
                            cg = new_cg;
                            kws_dec.reset();
                        } else |_| {
                            new_cg.deinit(gpa);
                        }
                    } else |_| {}

                    log.print("[web] hot-reloaded config (shift={d}, th={d:.2}, score={d:.2}, dbg={any}, qrms={d:.1}, amax={d:.1}, vp_sim={d:.2}, agc={d:.1}/{d:.3}, kw={d})\n", .{
                        cfg.s32_shift, cfg.kws_threshold, cfg.kws_score, kws_debug_phones, cfg.asr_gain_quiet_rms, cfg.asr_gain_max, cfg.vp_wake_sim, cfg.kws_agc_max, cfg.kws_agc_target, cg.num_keywords,
                    });
                } else |_| {}
            }
            if (web_state.action_led_test.swap(false, .acq_rel)) {
                led.setMode(io, .listen);
                led_test_off_at_ms = t_now + 400;
            }
            if (led_test_off_at_ms != 0 and t_now >= led_test_off_at_ms) {
                led_test_off_at_ms = 0;
                led.setMode(io, .off);
            }
            led.reapIfDone();
            if (web_state.action_restore.swap(false, .acq_rel)) {
                _ = aplay.interrupt();
                o2_sess.cancelResponse();
                _ = led.nativeTakeover(io);
            }
            router.tick(t_now);
        }

        if (!audio_on) {
            // --ox-only：无音频块，10ms 步进驱动媒体下行泵/网页/遥测
            std.Io.sleep(io, .fromMilliseconds(10), .awake) catch {};
        }
        const have_capture_chunk = audio_on and cap.readChunk48k(raw_chunk);
        if (have_capture_chunk) blk: {
            chunks_processed += 1;
            const t_dsp0 = nowMs(io);

            // 48k/8ch/S32 -> 16k/8ch/S16（ch7 取高 16 位 >>16）
            const out_frames = decim.process(raw_chunk_s32, &pcm16_8ch);
            if (out_frames == 0) break :blk;

            const wake_playing = (builtin.os.tag == .linux and wake_child_pid > 0);
            const hw_playing = aec_agc_mod.hasActiveRefCh7(pcm16_8ch[0 .. out_frames * 8]) or
                aplay.playing.load(.acquire);
            const ref_playing = hw_playing or wake_playing;
            if (ref_playing) {
                aec_cooldown_chunks = 8; // 停播后继续消尾 ~720ms（audit D.2）
            } else if (aec_cooldown_chunks > 0) {
                aec_cooldown_chunks -= 1;
            }

            // 对齐原厂 libxaudio_engine.so 链路：先 6 麦共享 ch7/Rxx 独立消回声，再进 12 向波束成形！
            // 彻底消除 lag-0 六麦均值在 3.75 kHz 的贝塞尔消相盲区（完整保留 x/zh 清擦音与 +7.8dB 增益）。
            const aec_active = ref_playing or aec_cooldown_chunks > 0;
            if (aec_active) {
                kws_aec.process8chInPlace(pcm16_8ch[0 .. out_frames * 8]);
            }

            // 12 向波束成形（自播报期间冻结 TV 方向追踪）
            _ = bf.process(pcm16_8ch[0 .. out_frames * 8], 8, ref_playing, kws_mono[0..out_frames]);

            // 计算未过 AGC 的干净波束能量，仅用于 180ms 连说检测（常驻热跑 KWS，不再静默休眠/硬清隐状态，
            // 彻底消除长时间安静后第一次远场唤醒弱起音被 zf.reset()/kws_dec.reset() 吞掉的问题）
            var raw_energy_sq: u64 = 0;
            var raw_peak_s16: u32 = 0;
            for (kws_mono[0..out_frames]) |s| {
                const v: i64 = s;
                raw_energy_sq += @intCast(v * v);
                if (kws_debug_phones) {
                    const av: u32 = @abs(@as(i32, s));
                    if (av > raw_peak_s16) raw_peak_s16 = av;
                }
            }
            const mean_sq = raw_energy_sq / @max(out_frames, 1);
            var chunk_s32_max: u32 = 0;
            if (kws_debug_phones) {
                var fi: usize = 0;
                while (fi + capture_mod.NATIVE_CHANNELS <= raw_chunk_s32.len) : (fi += capture_mod.NATIVE_CHANNELS) {
                    for (0..6) |ch| {
                        const av: u32 = @abs(raw_chunk_s32[fi + ch]);
                        if (av > chunk_s32_max) chunk_s32_max = av;
                    }
                }
                if (mean_sq > dbg_peak_msq) dbg_peak_msq = mean_sq;
                if (raw_peak_s16 > dbg_peak_s16) dbg_peak_s16 = raw_peak_s16;
                if (chunk_s32_max > dbg_peak_s32) dbg_peak_s32 = chunk_s32_max;
            }

            // 连说检测：>=cont_skip_hold_ms 后才允许跳过，门限按 cfg.cont_skip_msq 与 s32_shift 缩放（外放 ×8），且未处于衰减态；
            // 跳过时仅清 wake_sound_due_ms，严禁更新 last_wake_sound_ms / wake_sound_played。
            const wake_elapsed_ms: u64 = if (last_ox_wake_ms == 0) 0 else t_now -| last_ox_wake_ms;
            if (wake_sound_due_ms != 0 and
                router_mod.shouldSkipWakeSoundTuned(wake_elapsed_ms, mean_sq, prev_raw_msq, cfg.s32_shift, hw_playing, cfg.cont_skip_hold_ms, cfg.cont_skip_msq))
            {
                wake_sound_due_ms = 0;
                log.print("[kws] 检测到连说语音 (elapsed={d}ms, mean_sq={d}, prev={d}, hw={any})，跳过「我在」提示音\n", .{
                    wake_elapsed_ms, mean_sq, prev_raw_msq, hw_playing,
                });
            }
            prev_raw_msq = mean_sq;

            // 将未过 AGC 的干净 6 麦波束人声写入 1.6s 声纹滚动窗，并响应网页端声纹录制
            for (kws_mono[0..out_frames]) |s| {
                vp_ring[vp_ring_pos] = s;
                vp_ring_pos = (vp_ring_pos + 1) % VP_RING_LEN;
            }
            web_state.feedRecordingAudio(io, kws_mono[0..out_frames]);

            // open-xiaoai record 上行桥：会话全周期（含多轮追问，45s 安全超时）保持远场自适应增益 + ~360ms 包络拖尾保持。
            if (ox_dialog_active and t_now -| last_ox_wake_ms >= 45_000) {
                ox_dialog_active = false;
                asr_gain_env = 1.0;
                asr_hold_chunks = 0;
            }
            const in_post_wake = ox_dialog_active and (t_now -| last_ox_wake_ms < 45_000);
            if (!in_post_wake and !ref_playing) {
                const raw_rms: f32 = @sqrt(@as(f32, @floatFromInt(mean_sq)));
                const amb_alpha: f32 = if (raw_rms > ambient_rms_ema) 0.008 else 0.04;
                ambient_rms_ema = std.math.clamp(ambient_rms_ema * (1.0 - amb_alpha) + raw_rms * amb_alpha, 50.0, 240.0);
            }
            const effective_quiet_rms: f32 = @max(cfg.asr_gain_quiet_rms, ambient_rms_ema * cfg.ambient_floor_mult);
            if (!cli.kws_only) {
                @memcpy(asr_mono[0..out_frames], kws_mono[0..out_frames]);
                const raw_gain = aec_agc_mod.computeFarFieldAsrGainTuned(
                    asr_mono[0..out_frames],
                    wake_playing,
                    in_post_wake,
                    hw_playing,
                    cfg.s32_shift,
                    effective_quiet_rms,
                    cfg.asr_gain_max,
                );
                var asr_gain = raw_gain;
                if (in_post_wake and !wake_playing and !hw_playing) {
                    if (raw_gain >= 7.5) {
                        asr_gain_env = raw_gain;
                        asr_hold_chunks = 3;
                    } else if (asr_hold_chunks > 0) {
                        asr_hold_chunks -= 1;
                        asr_gain_env = @max(raw_gain, asr_gain_env * 0.82);
                    } else {
                        asr_gain_env = raw_gain;
                    }
                    var chunk_peak: f32 = 1.0;
                    for (asr_mono[0..out_frames]) |s| {
                        const av: f32 = @floatFromInt(@abs(@as(i32, s)));
                        if (av > chunk_peak) chunk_peak = av;
                    }
                    asr_gain = @min(asr_gain_env, 26000.0 / chunk_peak);
                } else {
                    asr_gain_env = raw_gain;
                    asr_hold_chunks = 0;
                }
                aec_agc_mod.scalePcmS16InPlace(asr_mono[0..out_frames], asr_gain);
                ox_rt.pushRecordPcm(asr_mono[0..out_frames]);
            }

            // KWS 专用因果 AGC（按 s32_shift 与热调目标/上限配置）
            if (cfg.kws_agc) {
                kws_agc.processModeShiftTuned(kws_mono[0..out_frames], aec_active, cfg.s32_shift, cfg.kws_agc_target, cfg.kws_agc_max);
            }
            const t_kws0 = nowMs(io);
            dsp_total_ms += t_kws0 -| t_dsp0;

            // 原生让位 2s 窗内不喂 KWS；其余时间全天候常驻热跑流式 Zipformer（消除冷启动硬重置）
            if (!native_mon.isBlocked(t_now)) {
                var fed: usize = 0;
                while (fed < out_frames) {
                    fed += chunker.acceptPcmS16(kws_mono[fed..out_frames]);
                    while (chunker.popChunk(&fb_chunk)) {
                        const t_e0 = nowMs(io);
                        const enc_out = try zf.runEncoderChunk(&fb_chunk);
                        const t_e1 = nowMs(io);
                        enc_total_ms += t_e1 -| t_e0;
                        kws_steps += 1;
                        const hit_opt = try kws_dec.decodeFrames(&zf, enc_out, &cg);
                        dec_total_ms += nowMs(io) -| t_e1;
                        if (kws_debug_phones) {
                            const dbg_msq_thresh: u64 = if (cfg.s32_shift <= 12) 480 else 120;
                            const flush_phones = kws_dec.debug_toks_len > 0 and
                                (kws_dec.debug_blanks >= 3 or kws_dec.debug_toks_len >= 12);
                            const periodic = mean_sq >= dbg_msq_thresh and (t_now -| last_dbg_ms >= 1500);
                            if (flush_phones or periodic) {
                                last_dbg_ms = t_now;
                                const phones = kws_dec.takeDebugPhones(&dbg_phone_buf);
                                log.print("[kws-dbg] phones={s} raw_msq={d} peak={d} dir={d} tv={any} agc={d:.2} aec={any} s32_max={d}\n", .{
                                    if (phones.len > 0) phones else "-",
                                    dbg_peak_msq,
                                    dbg_peak_s16,
                                    bf.active_dir,
                                    bf.tv_mode,
                                    kws_agc.gain,
                                    aec_active,
                                    dbg_peak_s32,
                                });
                                dbg_peak_msq = 0;
                                dbg_peak_s16 = 0;
                                dbg_peak_s32 = 0;
                            }
                        }
                        if (hit_opt) |hit| {
                            // 唤醒瞬间提取声纹 + 老人/小孩零样本人群识别（复用 enc_out，耗时 <2ms）；
                            // 在写遥测/触发打断前先做播报期声纹分级置信度门限校验，抑制 TTS/故事近音自唤醒。
                            var spk_match = voiceprint_mod.MatchResult{};
                            var prompt_buf: [512]u8 = undefined;
                            var spk_prompt: []const u8 = "";
                            var vp_count: usize = 0;
                            if (cfg.voiceprint_enabled) {
                                const tail = VP_RING_LEN - vp_ring_pos;
                                @memcpy(vp_win[0..tail], vp_ring[vp_ring_pos..VP_RING_LEN]);
                                @memcpy(vp_win[tail..VP_RING_LEN], vp_ring[0..vp_ring_pos]);
                                const feat = voiceprint_mod.extractFeatures(vp_win, enc_out);
                                web_state.mu.lockUncancelable(io);
                                vp_count = web_state.vp_bank.count();
                                spk_match = web_state.vp_bank.identify(&feat, cfg.voiceprint_threshold);
                                web_state.mu.unlock(io);
                            }
                            const min_score = router_mod.playbackWakeMinScoreTuned(
                                aec_active,
                                cfg.voiceprint_enabled and vp_count > 0,
                                spk_match.is_registered,
                                spk_match.similarity,
                                .{
                                    .vp_wake_sim = cfg.vp_wake_sim,
                                    .owner_wake_idle = cfg.owner_wake_idle,
                                    .owner_wake_play = cfg.owner_wake_play,
                                    .guest_wake_idle = cfg.guest_wake_idle,
                                    .guest_wake_play = cfg.guest_wake_play,
                                },
                            );
                            if (hit.score < min_score) {
                                log.print("[kws] 低分误触发拦截 @{s} score={d:.3} < {d:.2} (aec={any}, reg={any}, sim={d:.3}, f0={d:.1}Hz)\n", .{
                                    hit.phrase, hit.score, min_score, aec_active, spk_match.is_registered, spk_match.similarity, spk_match.f0_median_hz,
                                });
                                kws_dec.reset();
                                continue;
                            }
                            log.print("[kws] HIT @{s} score={d:.3} frame={d}\n", .{
                                hit.phrase, hit.score, hit.frame_offset,
                            });
                            if (cfg.voiceprint_enabled) {
                                spk_prompt = voiceprint_mod.formatSpeakerPrompt(&spk_match, &prompt_buf);
                                web_state.mu.lockUncancelable(io);
                                web_state.metrics.setWake(hit.phrase, hit.score);
                                web_state.metrics.setSpeaker(spk_match, spk_prompt);
                                web_state.mu.unlock(io);
                                if (cfg.voiceprint_auto_prompt) {
                                    o2_sess.setSpeakerPrompt(spk_prompt);
                                }
                                log.print("[vp] speaker={s} group={s} f0={d:.1}Hz sim={d:.3} elderly={d:.2}\n", .{
                                    if (spk_match.is_registered) spk_match.name() else "(guest)",
                                    spk_match.group.zhLabel(),
                                    spk_match.f0_median_hz,
                                    spk_match.similarity,
                                    spk_match.elderly_score,
                                });
                            } else {
                                web_state.mu.lockUncancelable(io);
                                web_state.metrics.setWake(hit.phrase, hit.score);
                                web_state.mu.unlock(io);
                            }
                            if (!cli.kws_only) {
                                const eff = router.onKwsHit(hit, t_now);
                                if (eff.switch_open_xiaoai or eff.start_doubao_session or eff.close_session or eff.interrupt_playback) {
                                    kws_dec.reset();
                                }
                                if (eff.interrupt_playback) _ = aplay.interrupt();
                                if (eff.cancel_cloud_response) o2_sess.cancelResponse();
                                if (eff.led_mode) |lm| led.setMode(io, lm);
                                // 唤醒词 A（小智/音乐标签）→ switch 到 open-xiaoai 后端：
                                // 真实拨号当前 activeUrl（Round 4：替换 activeUrl() 占位），
                                // 连接后服务端驱动 start_recording/play 会话流转
                                if (eff.switch_open_xiaoai) {
                                    ox_dialog_active = true;
                                    last_ox_wake_ms = t_now;
                                    // 1) 无条件立即通知 ox_rt 置 Paused 并执行 mphelper pause（与提示音节流彻底解耦）
                                    ox_rt.notifyLocalPlaybackPaused();
                                    if (builtin.os.tag == .linux) {
                                        if (pause_child_pid > 0) {
                                            if (lx06_mod.tryReap(pause_child_pid) == null) {
                                                _ = std.posix.kill(pause_child_pid, .KILL) catch {};
                                                lx06_mod.reapBlocking(pause_child_pid);
                                            }
                                            pause_child_pid = 0;
                                        }
                                        if (std.process.spawn(io, .{
                                            .argv = &.{ "/usr/bin/mphelper", "pause" },
                                            .stdin = .ignore,
                                            .stdout = .ignore,
                                            .stderr = .ignore,
                                        })) |child| {
                                            if (child.id) |pid| pause_child_pid = pid;
                                        } else |_| {}
                                        // 2) 外放打断唤醒与安静态延迟均由 config.ini / :8080 网页热调
                                        const wake_delay_ms: u64 = if (hw_playing or aec_active) cfg.wake_delay_play_ms else cfg.wake_delay_idle_ms;
                                        if (wake_child_pid == 0 and
                                            (!wake_sound_played or t_now -| last_wake_sound_ms >= 1500))
                                        {
                                            wake_sound_due_ms = t_now + wake_delay_ms;
                                        }
                                    }
                                    ox_rt.notifyLocalKwsEx(
                                        io,
                                        hit.phrase,
                                        if (spk_match.is_registered) spk_match.name() else "",
                                        spk_match.group.code(),
                                        hw_playing,
                                    );
                                    ox_rt.requestConnect();
                                    log.print("[kws] 唤醒词 A 命中 -> 立即暂停/建连 (hw={any}, aec={any})\n", .{ hw_playing, aec_active });
                                }
                                // 原生让位残留退出 / `@结束` 退出词 → ox 会话 dispose
                                if (eff.close_session) {
                                    wake_sound_due_ms = 0;
                                    last_ox_wake_ms = 0;
                                    ox_dialog_active = false;
                                    asr_gain_env = 1.0;
                                    asr_hold_chunks = 0;
                                    ox_rt.requestDispose();
                                    log.print("[kws] 会话退出 -> ox 连接 dispose\n", .{});
                                }
                            }
                        }
                    }
                }
            }
        } // if (have_capture_chunk)：DSP/KWS 段（无新录音块时直达下方 play 泵水，消除 90ms 断音）

        // 280ms(安静)/340ms(外放) 连说检测期已过且期间安静 → 此时才异步播本地「我在」提示音
        if (builtin.os.tag == .linux and wake_sound_due_ms != 0 and t_now >= wake_sound_due_ms) {
            wake_sound_due_ms = 0;
            if (wake_child_pid == 0) {
                if (std.process.spawn(io, .{
                    .argv = &.{ "/usr/bin/aplay", "-q", "/usr/share/sound/wakeup_wozai.wav" },
                    .stdin = .ignore,
                    .stdout = .ignore,
                    .stderr = .ignore,
                })) |child| {
                    if (child.id) |pid| {
                        wake_child_pid = pid;
                        wake_sound_played = true;
                        last_wake_sound_ms = t_now;
                    }
                } else |err| {
                    log.print("[kws] 唤醒提示音播放失败: {s}\n", .{@errorName(err)});
                }
            }
        }

        // open-xiaoai play 下行泵（Round 4）：ox 线程把 tag=play 的 Stream PCM 入
        // SPSC 环，这里消费到 AplayPlayer（对齐 start_play 下发的采样率）；
        // media_stop_request（stop_tts/stop_play）→ 打断当前播放代
        if (ox_rt.media_stop_request.swap(false, .acq_rel)) {
            _ = aplay.interrupt();
            play_gen = null;
        }
        if (ox_rt.dialog_finish_request.swap(false, .acq_rel)) {
            ox_dialog_active = false;
            last_ox_wake_ms = 0;
            asr_gain_env = 1.0;
            asr_hold_chunks = 0;
            led.forceOff(io);
            router.current = .idle;
            log.print("[ox] finish_dialog -> 关闭灯环并回到待命\n", .{});
        }
        // 采样率变化重启 aplay（评审 P1-7：连续 start_play 换采样率而无
        // stop_play 边沿时，playing 不翻转、rate 已变——须主动重启对齐）
        const want_rate = ox_rt.play_rate.load(.acquire);
        if (aplay.playing.load(.acquire) and want_rate != applied_play_rate) {
            _ = aplay.interrupt();
            play_gen = null;
            log.print("[ox] play 采样率变化 {d} -> {d}：重启 aplay\n", .{ applied_play_rate, want_rate });
        }
        // 仅在 play_active 且需播时起 aplay；透传完整 AudioConfig（评审 P1-7）
        if (!aplay.playing.load(.acquire)) {
            if (ox_rt.play_active.load(.acquire) and ox_rt.playHasData()) {
                aplay.cfg.sample_rate = want_rate;
                aplay.cfg.channels = ox_rt.play_channels.load(.acquire);
                aplay.cfg.bits_per_sample = ox_rt.play_bits.load(.acquire);
                aplay.cfg.period_size = ox_rt.play_period.load(.acquire);
                aplay.cfg.buffer_size = ox_rt.play_buffer.load(.acquire);
                applied_play_rate = want_rate;
                if (aplay.start(io)) |_| {
                    play_gen = aplay.generation.load(.acquire);
                } else |_| {
                    play_gen = null;
                }
            }
        }
        // 排空 play 环：仅在 play_active 且 aplay 已启动时写入（Echo P2-2：
        // 防止 generation==0 时未收到 start_play 的首帧被 writePcmS16 懒拉起 aplay）
        const can_write_play = ox_rt.play_active.load(.acquire) and aplay.playing.load(.acquire);
        while (true) {
            const n = ox_rt.readPlayPcm(&play_read_buf);
            if (n == 0) break;
            if (can_write_play) {
                if (play_gen) |gen| {
                    aplay.writePcmS16(io, gen, play_read_buf[0..n], &play_scratch) catch {
                        _ = aplay.interrupt();
                        play_gen = null;
                        break;
                    };
                }
            }
        }
        ox_rt.noteLocalPlaying(aplay.playing.load(.acquire));

        if (audio_on and !have_capture_chunk) {
            std.Io.sleep(io, .fromMilliseconds(5), .awake) catch {};
        }

        // 每 1s 同步实时遥测到网页后台
        if (t_now -| last_ui_sync_ms >= 1000) {
            last_ui_sync_ms = t_now;
            web_state.mu.lockUncancelable(io);
            web_state.metrics.chunks = chunks_processed;
            web_state.metrics.steps = kws_steps;
            web_state.metrics.dsp_ms = dsp_total_ms;
            web_state.metrics.enc_ms = enc_total_ms;
            web_state.metrics.dec_ms = dec_total_ms;
            web_state.metrics.overruns = cap.overruns.load(.monotonic);
            web_state.metrics.active_dir = @intCast(bf.active_dir);
            web_state.metrics.tv_mode = bf.tv_mode;
            web_state.metrics.aec_db = @floatCast(kws_aec.reductionDb());
            web_state.metrics.agc_gain = @floatCast(kws_agc.gain);
            web_state.metrics.native_blocked = native_mon.isBlocked(t_now);
            // open-xiaoai 连接状态注入（Round 4：web 展示快照）
            {
                var oxv: ox_runtime_mod.OxView = .{};
                ox_rt.viewNow(io, &oxv);
                web_state.metrics.ox_connected = oxv.connected;
                web_state.metrics.ox_recording = oxv.recording;
                const un = @min(oxv.url_len, web_state.metrics.ox_url_buf.len);
                @memcpy(web_state.metrics.ox_url_buf[0..un], oxv.url_buf[0..un]);
                web_state.metrics.ox_url_len = un;
                web_state.metrics.ox_backoff_ms = oxv.backoff_ms;
                web_state.metrics.ox_reconnects = oxv.reconnects;
                web_state.metrics.ox_record_frames = oxv.record_frames;
                web_state.metrics.ox_play_frames = oxv.play_frames;
            }
            web_state.mu.unlock(io);
        }

        if (cli.kws_diagnostics and t_now -| last_diag_ms >= 5000) {
            last_diag_ms = t_now;
            log.print("[diag] chunks={d} steps={d} dsp_ms={d} enc_ms={d} dec_ms={d} overruns={d} tv={any} dir={d} aec_db={d:.1} agc={d:.2}\n", .{
                chunks_processed,
                kws_steps,
                dsp_total_ms,
                enc_total_ms,
                dec_total_ms,
                cap.overruns.load(.monotonic),
                bf.tv_mode,
                bf.active_dir,
                kws_aec.reductionDb(),
                kws_agc.gain,
            });
        }
    }
}
