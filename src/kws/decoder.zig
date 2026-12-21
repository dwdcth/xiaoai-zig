//! 流式 RNN-T 解码 + 音素前缀树关键词匹配（Phase 2）。
//!
//! - greedy/紧凑 beam RNN-T 解码（encoder 帧 × decoder 逐步 emit）。
//! - Aho-Corasick 音素前缀 trie：keywords.txt 多变体（标准普通话、
//!   儿童软/轻声、老人慢速/方音容忍、退出短语）全部静态编译进二进制。
//! 唤醒词表以 docs/audit/lx06-dsp-protocol.md 的 F 节 keywords.txt 为底稿。

const std = @import("std");

/// 音素前缀树节点（静态构建，启动后只读）。
pub const TrieNode = struct {
    /// 32 音素符号 -> 子节点索引（sherpa zh-en-3M 词表 < 500 符号，u16 索引足够）
    children: std.AutoHashMapUnmanaged(u16, u16) = .empty,
    /// 命中此节点的关键词编号（-1 = 非终止节点）
    keyword_id: i16 = -1,

    // TODO(Phase 2): 完整 Aho-Corasick fail 指针 + 流式喂入接口。
};

test "trie placeholder constructs empty" {
    var node = TrieNode{};
    defer node.children.deinit(std.testing.allocator);
    try std.testing.expectEqual(@as(i16, -1), node.keyword_id);
}
