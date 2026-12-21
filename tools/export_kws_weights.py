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
from onnx import numpy_helper, shape_inference

MAGIC = b"XZW1"
REC_SIZE = 64
DT_FP32, DT_INT8, DT_FP16, DT_PC_I8 = 0, 1, 2, 3
ALIGN = 64

# V6 白名单：经严格 golden 门禁（max_mean < 0.09, min_cos > 0.998）与 WAV 唤醒验证，
# 仅对两个 1×1 Pointwise 卷积核启用逐输出通道对称 int8 存储（conv.7 保持 fp32 保精度）。
PC_I8_WHITELIST = {
    "enc.encoder_embed.convnext.pointwise_conv1.weight",
    "enc.encoder_embed.convnext.pointwise_conv2.weight",
}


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

def pack_pc_i8(arr32):
    """逐输出通道（axis 0）对称 int8 量化，布局：[Co]f32 scales || [numel]i8 weights。"""
    co = arr32.shape[0]
    flat = arr32.reshape(co, -1)
    amax = np.max(np.abs(flat), axis=1)
    scale = np.where(amax > 0, amax / 127.0, 1.0).astype(np.float32)
    q = np.clip(np.round(flat / scale[:, None]), -127, 127).astype(np.int8)
    return np.frombuffer(scale.tobytes() + q.tobytes(), dtype=np.uint8)


def referenced_xz_names(xgf_path):
    """从 XGF1 二进制提取全部实际被图引用的 XZW1 权重名（用于剔除死常量/折叠权重）。"""
    if not xgf_path or not os.path.exists(xgf_path):
        return None
    with open(xgf_path, "rb") as f:
        gb = f.read()
    _, _, nsec, _, _, str_bytes, _ = struct.unpack_from("<4sHBBIQQ", gb, 0)
    p = 32
    refs = []
    for _ in range(nsec):
        p += 6
        nt, nn, _ = struct.unpack_from("<HII", gb, p)
        p += 10
        for _ in range(nt):
            no, nl, src = struct.unpack_from("<IIB", gb, p)
            if src == 1:
                refs.append((no, nl))
            p += 43
        for _ in range(nn):
            _, nin, nout, alen = struct.unpack_from("<BBBB", gb, p)
            p += 4 + (nin + nout) * 4 + alen
    strings = gb[p : p + str_bytes]
    return {strings[no : no + nl].decode() for no, nl in refs}


def collect_tensors(model_dir, fp16_min_elems=0, pc_i8_embed=True, referenced_set=None):
    """返回 [(final_name, dtype, dims, np_array)]，final_name 全局唯一。

    fp16_min_elems > 0 时，元素数达标的 fp32 张量以 fp16 存储（打包体积优化；
    Zig 加载期无损升回 f32）。bias/log_scale/bypass_scale 等小张量保持 fp32。
    pc_i8_embed=True 时，对 PC_I8_WHITELIST 内的 Embedder 大卷积核启用逐通道对称 int8 存储。
    """
    files = pick_models(model_dir)
    mapping_cache = {}
    out = []
    prefix = {"encoder": "enc", "decoder": "dec", "joiner": "joi"}
    for k, path in files.items():
        m = onnx.load(path)
        g = m.graph
        rec = recover_module_map(g) if k == "encoder" else {}
        mapping_cache[k] = rec

        # fp16 白名单：实测（verify_fp16 逐张量二分）encoder embed 权重对 fp16
        # 极敏感（单张量即造成 encoder_out 3σ 漂移），仅 decoder 三大件安全。
        fp16_ok = k in ("decoder", "joiner")

        def emit(name, arr):
            if referenced_set is not None and name not in referenced_set:
                return
            if arr.dtype == np.int8:
                out.append((name, DT_INT8, list(arr.shape), arr))
            elif arr.dtype in (np.float32, np.float64):
                a32 = arr.astype(np.float32)
                if pc_i8_embed and name in PC_I8_WHITELIST:
                    out.append((name, DT_PC_I8, list(a32.shape), pack_pc_i8(a32)))
                elif fp16_min_elems > 0 and fp16_ok and a32.size >= fp16_min_elems:
                    out.append((name, DT_FP16, list(a32.shape), a32.astype(np.float16)))
                else:
                    out.append((name, DT_FP32, list(a32.shape), a32))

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
            emit(name, arr)

        # 收获 Constant 节点持有的张量（pe 表等，Zig 推理同样需要）
        for n in g.node:
            if n.op_type != "Constant":
                continue
            for a in n.attribute:
                if a.name == "value":
                    t = a.t
                    if t.dims and int(np.prod(t.dims)) >= 4:
                        arr = numpy_helper.to_array(t)
                        emit(f"{prefix[k]}.CONST.{n.output[0].replace('onnx::', '')}", arr)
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
        "pub const DType = enum(u8) { fp32 = 0, int8 = 1, fp16 = 2, pc_i8 = 3 };",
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
            % (name, {DT_FP32: "fp32", DT_INT8: "int8", DT_FP16: "fp16", DT_PC_I8: "pc_i8"}[dt], ndim,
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
    os.makedirs(out_dir, exist_ok=True)

    # 图手术：把全部 [1,T,128] / [1,T,320] 形中间张量挂为输出，
    # 每步导出（生产节点名记录在案，便于定位模块边界）。
    enc_model = onnx.load(files["encoder"])
    enc_model = shape_inference.infer_shapes(enc_model)
    producers = {}
    for n in enc_model.graph.node:
        for o in n.output:
            producers[o] = n.name
    extra_outputs = []
    for v in enc_model.graph.value_info:
        t = v.type.tensor_type
        if t.elem_type != onnx.TensorProto.FLOAT:
            continue
        dims = [d.dim_value for d in t.shape.dim]
        if len(dims) == 3 and dims[0] == 1 and dims[2] in (128, 320) and 0 < dims[1] <= 64:
            if v.name not in {o.name for o in enc_model.graph.output}:
                extra_outputs.append((v.name, dims))
    for name, _ in extra_outputs:
        vi = onnx.helper.make_tensor_value_info(name, onnx.TensorProto.FLOAT, None)
        enc_model.graph.output.append(vi)
    with open(os.path.join(out_dir or ".", "extra_outputs.json"), "w") as ef:
        json.dump({n: {"shape": d, "producer": producers.get(n, "?")} for n, d in extra_outputs}, ef, indent=1)

    enc_buf = files["encoder"] + ".aug.onnx"
    onnx.save(enc_model, enc_buf)
    enc = ort.InferenceSession(enc_buf, so, providers=["CPUExecutionProvider"])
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

        steps = min(max_steps, max(0, (nframes - 45) // 32 + 1))
        states = {}
        for i in enc.get_inputs():
            if i.name in ("x", "processed_lens"):
                continue
            states[i.name] = np.zeros([d if isinstance(d, int) else 1 for d in i.shape], dtype=np.float32)
        processed_lens = np.zeros([1], dtype=np.int64)

        enc_outs, dec_outs, joiner_logits = [], [], []
        extras_per_step = []
        for s in range(steps):
            # 流式滑窗：窗口 T=45，步长 ChunkShift=decode_chunk_len=32
            # （sherpa OnlineZipformer2TransducerModel::ChunkShift()）
            x = feats[s * 32 : s * 32 + 45][np.newaxis, :, :]
            feed = {"x": x, "processed_lens": processed_lens}
            feed.update(states)
            outs = enc.run(enc_out_names, feed)
            named = dict(zip(enc_out_names, outs))
            enc_outs.append(outs[0])
            for name, val in named.items():
                if name == "encoder_out":
                    continue
                # new_* 状态与 new_processed_lens 直接回填（含处理帧数，勿手工累加）
                states[name.replace("new_", "", 1)] = val
            processed_lens = named.get("new_processed_lens", processed_lens).astype(np.int64)
            extras_per_step.append(
                {n: named[n].astype(np.float32) for n, _ in extra_outputs if n in named}
            )
            # decoder: 起始上下文 [−1,0]（context_size 由输入形状决定）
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
        for n, _ in extra_outputs:
            if n in extras_per_step[0] if extras_per_step else False:
                golden[os.path.basename(wav_path)][f"x@{n}"] = np.stack(
                    [e[n] for e in extras_per_step]
                )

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

def verify_fp16(model_dir, wav_dir, min_elems, steps=4):
    """把 >= min_elems 的 fp32 初始化张量做 fp16 往返校验，回报端到端漂移。"""
    import onnxruntime as ort
    import kaldi_native_fbank as knf
    import wave

    files = pick_models(model_dir)
    so = ort.SessionOptions()
    orig = {k: ort.InferenceSession(p, so, providers=["CPUExecutionProvider"]) for k, p in files.items()}
    rounded_files = {}
    for k, path in files.items():
        m = onnx.load(path)
        n_rounded = 0
        for init in m.graph.initializer:
            if init.data_type == onnx.TensorProto.FLOAT:
                arr = numpy_helper.to_array(init)
                if arr.size >= min_elems:
                    r = arr.astype(np.float16).astype(np.float32)
                    init.CopyFrom(numpy_helper.from_array(r, init.name))
                    n_rounded += 1
        rp = path + ".fp16check.onnx"
        onnx.save(m, rp)
        rounded_files[k] = (rp, n_rounded)
    rounded = {k: ort.InferenceSession(p, so, providers=["CPUExecutionProvider"]) for k, (p, _) in rounded_files.items()}
    print(f"fp16 rounded tensors: " + ", ".join(f"{k}={n}" for k, (_, n) in rounded_files.items()))

    opts = knf.FbankOptions()
    opts.frame_opts.samp_freq = 16000
    opts.frame_opts.frame_shift_ms = 10.0
    opts.frame_opts.frame_length_ms = 25.0
    opts.frame_opts.dither = 0.0
    opts.frame_opts.snip_edges = False
    opts.frame_opts.window_type = "povey"
    opts.mel_opts.num_bins = 80
    opts.mel_opts.low_freq = 20.0
    opts.mel_opts.high_freq = -400.0

    enc_in = [i.name for i in orig["encoder"].get_inputs()]
    enc_out = [o.name for o in orig["encoder"].get_outputs()]

    max_enc_drift, max_logit_drift = 0.0, 0.0
    for wav_name in sorted(f for f in os.listdir(wav_dir) if f.endswith(".wav"))[:2]:
        with wave.open(os.path.join(wav_dir, wav_name), "rb") as w:
            pcm = np.frombuffer(w.readframes(w.getnframes()), dtype=np.int16)
        f = knf.OnlineFbank(opts)
        f.accept_waveform(16000, pcm.astype(np.float32) / 32768.0)
        f.input_finished()
        feats = np.stack([f.get_frame(i) for i in range(f.num_frames_ready)]).astype(np.float32)
        nsteps = min(steps, max(0, (feats.shape[0] - 45) // 32 + 1))

        states = [{i.name: np.zeros([d if isinstance(d, int) else 1 for d in i.shape], dtype=np.float32)
                   for i in orig["encoder"].get_inputs() if i.name not in ("x", "processed_lens")}
                  for _ in range(2)]
        processed = [np.zeros([1], dtype=np.int64) for _ in range(2)]
        outs_pair = ([], [])
        for s in range(nsteps):
            x = feats[s * 32 : s * 32 + 45][np.newaxis, :, :]
            for side, sess in enumerate((orig["encoder"], rounded["encoder"])):
                feed = {"x": x, "processed_lens": processed[side]}
                feed.update(states[side])
                o = sess.run(enc_out, feed)
                named = dict(zip(enc_out, o))
                outs_pair[side].append(o[0])
                for nm, val in named.items():
                    if nm != "encoder_out":
                        states[side][nm.replace("new_", "", 1)] = val
                processed[side] = named.get("new_processed_lens", processed[side]).astype(np.int64)
        for a, b in zip(*outs_pair):
            max_enc_drift = max(max_enc_drift, float(np.abs(a - b).max()))
        # joiner 漂移（encoder_out[:,0] 经原始 joiner 对比）
        d0 = dec_joiner_probe(orig, rounded, outs_pair)
        max_logit_drift = max(max_logit_drift, d0)
    print(f"fp16 e2e drift: encoder_out max |diff| = {max_enc_drift:.6f}, joiner logits max |diff| = {max_logit_drift:.6f}")
    return max_enc_drift, max_logit_drift


def dec_joiner_probe(orig, rounded, outs_pair):
    import numpy as np
    y = np.array([[-1, 0]], dtype=np.int64)
    d0 = 0.0
    for a, b in zip(*outs_pair):
        do = orig["decoder"].run(None, {orig["decoder"].get_inputs()[0].name: y})[0]
        la = orig["joiner"].run(None, {orig["joiner"].get_inputs()[0].name: a[:, 0, :], orig["joiner"].get_inputs()[1].name: do})[0]
        lb = orig["joiner"].run(None, {orig["joiner"].get_inputs()[0].name: b[:, 0, :], orig["joiner"].get_inputs()[1].name: do})[0]
        d0 = max(d0, float(np.abs(la - lb).max()))
    return d0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("model_dir")
    ap.add_argument("--out-dir", default="build/packed")
    ap.add_argument("--gold-wav", default=None, help="test_wavs 目录（缺省 <model_dir>/test_wavs）")
    ap.add_argument("--skip-golden", action="store_true")
    ap.add_argument("--gold-steps", type=int, default=6)
    ap.add_argument("--fp16-min-elems", type=int, default=2048,
                    help="fp32 张量元素数达到该值即以 fp16 存储（0=关闭）")
    ap.add_argument("--pc-i8-embed", action="store_true",
                    help="实验选项：对 Embedder 1×1 卷积核启用逐通道 int8 存储（默认关闭以保持黄金零漂移）")
    ap.add_argument("--prune-xgf", default="build/packed/kws_graph.flat.bin",
                    help="按 XGF1 实际引用剔除死权重（传空串禁用）")
    args = ap.parse_args()

    os.makedirs(args.out_dir, exist_ok=True)
    refs = referenced_xz_names(args.prune_xgf) if args.prune_xgf else None
    tensors, files, mapping = collect_tensors(
        args.model_dir, args.fp16_min_elems,
        pc_i8_embed=args.pc_i8_embed,
        referenced_set=refs,
    )
    bin_path = os.path.join(args.out_dir, "kws_weights.bin")
    size, records = pack_xzw1(tensors, bin_path)
    print(f"packed {len(tensors)} tensors -> {bin_path} ({size:,} B)")
    n_int8 = sum(1 for r in records if r[2] == DT_INT8)
    n_fp16 = sum(1 for r in records if r[2] == DT_FP16)
    n_pci8 = sum(1 for r in records if r[2] == DT_PC_I8)
    n_fp32 = len(records) - n_int8 - n_fp16 - n_pci8
    print(f"  int8: {n_int8}, fp16: {n_fp16}, pc_i8: {n_pci8}, fp32: {n_fp32}")
    unmapped = [t[0] for t in tensors if ".ANON." in t[0]]
    print(f"  未归属模块的量化权重: {len(unmapped)}")
    for u in unmapped[:10]:
        print("   ", u)

    emit_zig(records, "src/kws/model_meta.zig", size)
    print("wrote src/kws/model_meta.zig")

    # xz（LZMA）压缩：Zig std.compress.lzma 解码；比 zstd-19 小 ~4%。
    # 实测（2026-12-21）：encoder 任意 fp32→fp16 都造成 3σ 级漂移（训练侧
    # 只对 MatMul 做了量化感知），无损极限即 xz-9e ≈ 3.42MB。
    import lzma
    with open(bin_path, "rb") as fi, open(bin_path + ".xz", "wb") as fo:
        fo.write(lzma.compress(fi.read(), preset=9 | lzma.PRESET_EXTREME))
    xz_size = os.path.getsize(bin_path + ".xz")
    print(f"xz: {bin_path}.xz ({xz_size:,} B)")

    if not args.skip_golden:
        wav_dir = args.gold_wav or os.path.join(args.model_dir, "test_wavs")
        export_golden(args.model_dir, wav_dir, os.path.join(args.out_dir, "golden"), args.gold_steps)
        if args.fp16_min_elems > 0:
            verify_fp16(args.model_dir, wav_dir, args.fp16_min_elems)


if __name__ == "__main__":
    main()
