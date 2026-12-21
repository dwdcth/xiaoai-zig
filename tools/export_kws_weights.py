#!/usr/bin/env python3
"""xiaoai-zig Phase 2 离线权重打包器 + 黄金向量导出器。

功能：
  1. 图拓扑行走：把 ONNX 量化器改名的 `onnx::MatMul_NNNN_quantized` 权重
     通过「MatMulInteger 输出链 -> 带 bias 的 Add」恢复到原模块名。
  2. XZW1 平铺打包：三模型全部张量 -> 64B 对齐单文件（header + record 表 +
     名字表 + payload），并输出 .zst 压缩包。
  3. 生成 src/kws/model_meta.zig：comptime 张量清单（零运行时名字解析）。
  4. 黄金向量：knf fbank -> ORT encoder(逐步+状态) -> decoder -> joiner，
     导出 Zig 单测可直接比对的 flat 二进制 + JSON 索引。

用法：
  .refs/py-venv/bin/python tools/export_kws_weights.py \
      .refs/models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20 \
      --gold-wav <dir> --out-dir build/packed
"""
import argparse
import json
import os
import struct
import sys

import numpy as np
import onnx
from onnx import numpy_helper

MAGIC = b"XZW1"
REC_SIZE = 64
DT_FP32, DT_INT8, DT_FP16 = 0, 1, 2
ALIGN = 64


# ---------------------------------------------------------------------------
# 1. 图拓扑：量化权重 -> 模块归属
# ---------------------------------------------------------------------------

def build_maps(g):
    producers = {}   # value name -> producing node
    consumers = {}   # value name -> [nodes]
    for n in g.node:
        for o in n.output:
            producers[o] = n
        for i in n.input:
            consumers.setdefault(i, []).append(n)
    inits = {i.name: i for i in g.initializer}
    return producers, consumers, inits


def recover_module_map(g):
    """MatMulInteger 权重名 -> (模块名, 角色名)。

    量化模式：MatMul(x, W) 变为
      DynamicQuantizeLinear(x) -> MatMulInteger(x_q, W_q) -> Cast ->
      Mul(x_scale*W_scale) -> Add(bias)
    沿输出链找第一个另一输入是「带原始名 initializer」的 Add 即可归属。
    """
    producers, consumers, inits = build_maps(g)
    quant_nodes = [n for n in g.node if n.op_type == "MatMulInteger"]
    mapping = {}
    for n in quant_nodes:
        wq = n.input[1]
        if wq not in inits or "_quantized" not in wq:
            continue
        cur = n.output[0]
        # 沿链最多走 8 步（Cast/Mul/Reshape...），找 Add(original_name_bias)
        for _ in range(8):
            cands = consumers.get(cur, [])
            add_nodes = [c for c in cands if c.op_type == "Add"]
            named = None
            for a in add_nodes:
                for i in a.input:
                    if i in inits and not i.startswith("onnx::"):
                        named = i
                        break
                if named:
                    break
            if named:
                # in_proj.bias -> weight 属于 in_proj；模块路径去掉最后一段
                parts = named.split(".")
                role, module = parts[-2], ".".join(parts[:-2])
                # bias 文件名是 xxx.bias；weight 推断为 <module>.<role>.weight
                mapping[wq] = (module, role)
                break
            nxt = cands[0] if cands else None
            if nxt is None:
                break
            cur = nxt.output[0]
    return mapping


# ---------------------------------------------------------------------------
# 2. XZW1 打包
# ---------------------------------------------------------------------------

def collect_tensors(model_dir):
    """返回 [(final_name, dtype, dims, np_array)]，final_name 全局唯一。"""
    files = pick_models(model_dir)
    mapping_cache = {}
    out = []
    prefix = {"encoder": "enc", "decoder": "dec", "joiner": "joi"}
    for k, path in files.items():
        m = onnx.load(path)
        g = m.graph
        rec = recover_module_map(g) if k == "encoder" else {}
        mapping_cache[k] = rec
        for init in g.initializer:
            arr = numpy_helper.to_array(init)
            name = init.name
            if name.startswith("onnx::"):
                if name in rec:
                    module, role = rec[name]
                    base = name.split("_quantized")[0]  # onnx::MatMul_NNNN
                    name = f"{prefix[k]}.{module}.{role}.q{base.split('_')[-1]}"
                else:
                    base = name.split("_quantized")[0].replace("onnx::", "")
                    name = f"{prefix[k]}.ANON.{base}"
            else:
                name = f"{prefix[k]}.{name}"
            if arr.dtype == np.int8:
                out.append((name, DT_INT8, list(arr.shape), arr))
            elif arr.dtype == np.float32:
                out.append((name, DT_FP32, list(arr.shape), arr))
            else:
                out.append((name, DT_FP32, list(arr.shape), arr.astype(np.float32)))
    return out, files, mapping_cache


def pack_xzw1(tensors, out_path):
    tensors = sorted(tensors, key=lambda t: t[0])  # 确定性顺序
    names_blob = b""
    records = []
    payload = bytearray()
    scale_info = {}  # quantized name -> (scale_name, zp_name)
    for name, dt, dims, arr in tensors:
        noff = len(names_blob)
        names_blob += name.encode()
        data = arr.tobytes()
        pad = (-len(payload)) % ALIGN
        payload += b"\0" * pad
        off = len(payload)
        payload += data
        d4 = (dims + [0, 0, 0, 0])[:4]
        records.append((noff, len(name), dt, len(dims), d4, off, len(data), name))
    header = struct.pack(
        "<4sHHIIQQ",
        MAGIC, 1, 0, len(records), len(names_blob), len(payload), 0,
    )
    names_pad = (-len(names_blob)) % ALIGN
    blob = bytearray(header)  # 32B header
    blob += b"\0" * (REC_SIZE - len(blob))  # 头部也 64B 对齐
    for noff, nlen, dt, ndim, d4, off, size, _ in records:
        rec = struct.pack("<IIII4iIIqq", noff, nlen, dt, ndim, *d4, 0, 0, off, size)
        rec += b"\0" * (REC_SIZE - len(rec))
        blob += rec
    blob += names_blob + b"\0" * names_pad
    assert (-len(blob)) % ALIGN == 0 or len(payload) == 0
    pad = (-len(blob)) % ALIGN
    blob += b"\0" * pad
    blob += payload
    with open(out_path, "wb") as f:
        f.write(blob)
    return len(blob), records


# ---------------------------------------------------------------------------
# 3. model_meta.zig 生成
# ---------------------------------------------------------------------------

def zig_ident(name):
    return name.replace(".", "_").replace("-", "_").replace("::", "_")


def emit_zig(records, out_path, bin_size):
    lines = [
        "//! 自动生成：kws_weights.bin 张量清单。由 tools/export_kws_weights.py 生成，勿手改。",
        "",
        "pub const blob_size: usize = %d;" % bin_size,
        "pub const tensor_count: usize = %d;" % len(records),
        "",
        "pub const DType = enum(u8) { fp32 = 0, int8 = 1, fp16 = 2 };",
        "",
        "pub const Tensor = struct {",
        "    name: []const u8,",
        "    dtype: DType,",
        "    ndim: u32,",
        "    dims: [4]i32,",
        "    offset: u64,",
        "    size: u64,",
        "};",
        "",
        "pub const tensors = [_]Tensor{",
    ]
    for noff, nlen, dt, ndim, d4, off, size, name in records:
        lines.append(
            '    .{ .name = "%s", .dtype = .%s, .ndim = %d, .dims = .{ %s }, .offset = %d, .size = %d },'
            % (name, "fp32" if dt == DT_FP32 else "int8", ndim,
               ", ".join(str(d) for d in (d4[:ndim] + [0] * (4 - ndim))), off, size)
        )
    lines += ["};", ""]
    with open(out_path, "w") as f:
        f.write("\n".join(lines))


# ---------------------------------------------------------------------------
# 4. 黄金向量导出
# ---------------------------------------------------------------------------

def pick_models(model_dir):
    def pick_score(f):
        return (("chunk-16" in f), (".int8." in f), -len(f))
    files = {}
    for root, _, fs in os.walk(model_dir):
        for f in fs:
            if not f.endswith(".onnx"):
                continue
            for k in ("encoder", "decoder", "joiner"):
                if k in f:
                    cand = (f, os.path.join(root, f), pick_score(f))
                    if k not in files or cand[2] > files[k][2]:
                        files[k] = cand
    return {k: v[1] for k, v in files.items() if v is not None}


def export_golden(model_dir, wav_dir, out_dir, max_steps=6):
    import onnxruntime as ort
    import kaldi_native_fbank as knf
    import wave

    files = pick_models(model_dir)
    so = ort.SessionOptions()
    enc = ort.InferenceSession(files["encoder"], so, providers=["CPUExecutionProvider"])
    dec = ort.InferenceSession(files["decoder"], so, providers=["CPUExecutionProvider"])
    joi = ort.InferenceSession(files["joiner"], so, providers=["CPUExecutionProvider"])

    enc_in_names = [i.name for i in enc.get_inputs()]
    enc_out_names = [o.name for o in enc.get_outputs()]

    wavs = sorted(
        os.path.join(wav_dir, f) for f in os.listdir(wav_dir) if f.endswith(".wav")
    )[:2]

    opts = knf.FbankOptions()
    opts.frame_opts.samp_freq = 16000
    opts.frame_opts.frame_shift_ms = 10.0
    opts.frame_opts.frame_length_ms = 25.0
    opts.frame_opts.dither = 0.0
    opts.frame_opts.snip_edges = False
    opts.frame_opts.window_type = "povey"
    opts.frame_opts.preemph_coeff = 0.97
    opts.frame_opts.remove_dc_offset = True
    opts.mel_opts.num_bins = 80
    opts.mel_opts.low_freq = 20.0
    opts.mel_opts.high_freq = -400.0  # nyquist(8000) - 400 = 7600，sherpa 默认

    golden = {}
    for wi, wav_path in enumerate(wavs):
        with wave.open(wav_path, "rb") as w:
            assert w.getframerate() == 16000 and w.getnchannels() == 1
            pcm = np.frombuffer(w.readframes(w.getnframes()), dtype=np.int16)
        f = knf.OnlineFbank(opts)
        f.accept_waveform(16000, pcm.astype(np.float32) / 32768.0)
        f.input_finished()
        nframes = f.num_frames_ready
        feats = np.stack([f.get_frame(i) for i in range(nframes)]).astype(np.float32)

        steps = min(max_steps, nframes // 45)
        states = {}
        for i in enc.get_inputs():
            if i.name in ("x", "processed_lens"):
                continue
            states[i.name] = np.zeros([d if isinstance(d, int) else 1 for d in i.shape], dtype=np.float32)
        processed_lens = np.zeros([1], dtype=np.int64)

        enc_outs, dec_outs, joiner_logits = [], [], []
        for s in range(steps):
            x = feats[s * 45 : (s + 1) * 45][np.newaxis, :, :]
            feed = {"x": x, "processed_lens": processed_lens}
            feed.update(states)
            outs = enc.run(enc_out_names, feed)
            enc_outs.append(outs[0])
            for name, val in zip(enc_out_names[1:], outs[1:]):
                states[name.replace("new_", "", 1)] = val
            processed_lens += 45
            # decoder: 起始上下文 [-1,-1,0]（context_size=2? 由输入形状决定）
            y = np.array([[-1] * (dec.get_inputs()[0].shape[1] - 1) + [0]], dtype=np.int64)
            d_out = dec.run(None, {dec.get_inputs()[0].name: y})[0]
            dec_outs.append(d_out)
            # joiner: encoder_out[:,0,:] + decoder_out
            logits = joi.run(None, {
                joi.get_inputs()[0].name: outs[0][:, 0, :],
                joi.get_inputs()[1].name: d_out,
            })[0]
            joiner_logits.append(logits.astype(np.float32))

        golden[os.path.basename(wav_path)] = {
            "pcm": pcm,
            "fbank": feats,
            "enc_out": np.stack(enc_outs) if enc_outs else np.zeros(0, dtype=np.float32),
            "dec_out": np.stack(dec_outs) if dec_outs else np.zeros(0, dtype=np.float32),
            "logits": np.stack(joiner_logits) if joiner_logits else np.zeros(0, dtype=np.float32),
        }

    os.makedirs(out_dir, exist_ok=True)
    meta = {}
    with open(os.path.join(out_dir, "golden.bin"), "wb") as bf:
        for name, d in golden.items():
            meta[name] = {}
            for k, arr in d.items():
                off = bf.tell()
                arr.tofile(bf)
                meta[name][k] = {
                    "dtype": str(arr.dtype), "shape": list(arr.shape), "offset": off,
                    "size": arr.nbytes,
                }
    with open(os.path.join(out_dir, "golden.json"), "w") as jf:
        json.dump(meta, jf, indent=1)
    print(f"golden: {[(n, d['fbank'].shape) for n, d in golden.items()]}")
    return meta


# ---------------------------------------------------------------------------

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("model_dir")
    ap.add_argument("--out-dir", default="build/packed")
    ap.add_argument("--gold-wav", default=None, help="test_wavs 目录（缺省 <model_dir>/test_wavs）")
    ap.add_argument("--skip-golden", action="store_true")
    ap.add_argument("--gold-steps", type=int, default=6)
    args = ap.parse_args()

    os.makedirs(args.out_dir, exist_ok=True)
    tensors, files, mapping = collect_tensors(args.model_dir)
    bin_path = os.path.join(args.out_dir, "kws_weights.bin")
    size, records = pack_xzw1(tensors, bin_path)
    print(f"packed {len(tensors)} tensors -> {bin_path} ({size:,} B)")
    n_int8 = sum(1 for r in records if r[2] == DT_INT8)
    n_fp32 = len(records) - n_int8
    print(f"  int8 tensors: {n_int8}, fp32 tensors: {n_fp32}")
    unmapped = [t[0] for t in tensors if ".ANON." in t[0]]
    print(f"  未归属模块的量化权重: {len(unmapped)}")
    for u in unmapped[:10]:
        print("   ", u)

    emit_zig(records, "src/kws/model_meta.zig", size)
    print("wrote src/kws/model_meta.zig")

    # zstd 压缩
    try:
        import zstandard
    except ImportError:
        os.system(f"zstd -19 -f -q {bin_path} -o {bin_path}.zst")
    else:
        c = zstandard.ZstdCompressor(level=19)
        with open(bin_path, "rb") as fi, open(bin_path + ".zst", "wb") as fo:
            c.copy_stream(fi, fo)
    zst_size = os.path.getsize(bin_path + ".zst")
    print(f"zstd: {bin_path}.zst ({zst_size:,} B)")

    if not args.skip_golden:
        wav_dir = args.gold_wav or os.path.join(args.model_dir, "test_wavs")
        export_golden(args.model_dir, wav_dir, os.path.join(args.out_dir, "golden"), args.gold_steps)


if __name__ == "__main__":
    main()
