//! ox-smoke 冒烟入口（`zig build ox-smoke -- <ws://...> [选项]`）。
//!
//! 连接运行时本体在 `src/client/ox_conn.zig`；这里只是让它能作为独立
//! host-native 可执行跑对端冒烟（.refs/open-xiaoai/apps/chat 或任意兼容服务）。

const std = @import("std");
const ox_conn = @import("client/ox_conn.zig");
const oxp = @import("client/open_xiaoai.zig");
const log = @import("log.zig");

const SmokeOptions = struct {
    url: []const u8 = "",
    seconds: u64 = 8,
    reconnect_rounds: u32 = 1,
    rpc: bool = true,
    shell: bool = false,
    /// 连接后发 3 个上行 record Stream（裸格式，Round 2 契约）验证服务端接收路径。
    send_stream: bool = false,
};

fn parseSmokeArgs(args: std.process.Args) SmokeOptions {
    var o = SmokeOptions{};
    var it = std.process.Args.Iterator.init(args);
    _ = it.next();
    while (it.next()) |a| {
        if (std.mem.eql(u8, a, "--seconds")) {
            if (it.next()) |v| o.seconds = std.fmt.parseInt(u64, v, 10) catch o.seconds;
        } else if (std.mem.eql(u8, a, "--reconnect")) {
            if (it.next()) |v| o.reconnect_rounds = std.fmt.parseInt(u32, v, 10) catch o.reconnect_rounds;
        } else if (std.mem.eql(u8, a, "--no-rpc")) {
            o.rpc = false;
        } else if (std.mem.eql(u8, a, "--shell")) {
            o.shell = true;
        } else if (std.mem.eql(u8, a, "--send-stream")) {
            o.send_stream = true;
        } else if (o.url.len == 0) {
            o.url = a;
        }
    }
    return o;
}

/// 冒烟流程：拨号 → 打印握手 → get_version RPC → 事件循环 N 秒（ping 自动
/// 回 pong、服务端 Request 自动回复）→ 断开后按 1s→30s 退避重连指定轮数。
pub fn main(init: std.process.Init) u8 {
    const gpa = init.gpa;
    const io = init.io;
    const opts = parseSmokeArgs(init.minimal.args);
    if (opts.url.len == 0) {
        log.print("用法: ox-smoke <ws://host:port[?u=&p=]> [--seconds N] [--reconnect N] [--no-rpc] [--shell]\n", .{});
        return 2;
    }

    var seed: u64 = undefined;
    io.random(std.mem.asBytes(&seed));

    const urls = [_][]const u8{opts.url};
    var driver = ox_conn.ReconnectDriver.init(&urls, false, "小智模式,对话模式");
    var exit_code: u8 = 0;
    var handshake_ok = false;

    var round: u32 = 0;
    while (round < opts.reconnect_rounds) : (round += 1) {
        var conn = ox_conn.Conn.init(io, gpa, seed +% round);
        defer conn.deinit();
        conn.exec_shell = opts.shell;

        conn.connect(driver.activeUrl()) catch |err| {
            log.print("ox-smoke: round {d} 连接失败: {s}\n", .{ round, @errorName(err) });
            const delay = driver.markDisconnected();
            log.print("ox-smoke: 退避 {d}ms 后重试\n", .{delay});
            ox_conn.backoffSleep(io, delay);
            exit_code = 1;
            continue;
        };
        driver.markConnected();
        handshake_ok = true;
        log.print("ox-smoke: 已连接 {s}（round {d}，101/Accept 校验通过）\n", .{ driver.activeUrl(), round });

        if (opts.rpc) {
            const idx = conn.beginRemoteCall("get_version", null, ox_conn.RPC_TIMEOUT_MS) catch |err| {
                log.print("ox-smoke: get_version 发送失败: {s}\n", .{@errorName(err)});
                exit_code = 1;
                break;
            };
            const resp = conn.waitRemote(idx, ox_conn.RPC_TIMEOUT_MS) catch |err| {
                log.print("ox-smoke: get_version 等待失败: {s}\n", .{@errorName(err)});
                exit_code = 1;
                break;
            };
            defer gpa.free(resp);
            log.print("ox-smoke: get_version -> {s}\n", .{resp});
        }

        if (opts.send_stream) {
            // 上行 record Stream：裸格式 {"id","tag","bytes"}（Round 2 契约，
            // 与 server-go ParseStreamMessage 对齐），2880B = 90ms@16kHz S16LE。
            var pcm: [2880]u8 = undefined;
            @memset(&pcm, 0xAB);
            var n: usize = 0;
            while (n < 3) : (n += 1) {
                var id_buf: [36]u8 = undefined;
                var seed_bytes: [8]u8 = undefined;
                io.random(&seed_bytes);
                const sid = oxp.formatUuidV4(std.mem.readInt(u64, &seed_bytes, .little), &id_buf);
                conn.sendStreamPcm(sid, "record", &pcm) catch |err| {
                    log.print("ox-smoke: 上行 Stream 发送失败: {s}\n", .{@errorName(err)});
                    exit_code = 1;
                    break;
                };
                log.print("ox-smoke: -> Stream tag=record {d}B（裸格式 round {d}）\n", .{ pcm.len, n });
            }
        }

        // 事件循环
        const deadline = std.Io.Clock.real.now(io).nanoseconds +
            @as(i128, @intCast(opts.seconds)) * std.time.ns_per_s;
        loop: while (true) {
            const remaining_ms: i64 = @intCast(@max(
                0,
                @divTrunc(deadline - std.Io.Clock.real.now(io).nanoseconds, std.time.ns_per_ms),
            ));
            if (remaining_ms <= 0) break;
            const ev = conn.pump(@min(remaining_ms, 1000)) catch |err| {
                log.print("ox-smoke: pump 错误: {s}\n", .{@errorName(err)});
                exit_code = 1;
                break :loop;
            };
            if (ev) |e| {
                switch (e) {
                    .handled_request => |hr| log.print(
                        "ox-smoke: <- Request {s}（已自动回复）\n",
                        .{hr.command},
                    ),
                    .response => |r| log.print(
                        "ox-smoke: <- Response id={s} matched={}\n",
                        .{ r.id, r.matched },
                    ),
                    .event => |evn| log.print("ox-smoke: <- Event {s}\n", .{evn.name}),
                    .stream => |s| log.print(
                        "ox-smoke: <- Stream tag={s} {d}B PCM\n",
                        .{ s.tag, s.bytes.len },
                    ),
                    .closed => |c| {
                        log.print(
                            "ox-smoke: 连接关闭 code={d} clean={}（被顶替/服务端关闭）\n",
                            .{ c.code, c.clean },
                        );
                        break :loop;
                    },
                }
            }
        }
        // 断开后演示退避（最后一轮不再睡）
        if (round + 1 < opts.reconnect_rounds) {
            const delay = driver.markDisconnected();
            log.print("ox-smoke: 退避 {d}ms 后重连\n", .{delay});
            ox_conn.backoffSleep(io, delay);
        }
    }

    if (!handshake_ok) {
        log.print("ox-smoke: FAIL（未完成任何一次握手）\n", .{});
        return if (exit_code == 0) 1 else exit_code;
    }
    log.print("ox-smoke: OK\n", .{});
    return exit_code;
}
