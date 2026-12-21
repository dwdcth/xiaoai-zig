#!/usr/bin/env python3
"""ONNX -> 固定形状平坦图（常量折叠 + 形状执行）。

对 encoder/decoder/joiner 三图：
  1. 以真实输入形状执行一遍（numpy 逐算子），记录全部张量形状；
  2. 所有仅依赖 initializer/Constant 的节点求值并折叠为常量表；
  3. 依赖图输入的节点按拓扑序保留，输出平坦算子表。
产物：build/packed/kws_model.flat.json（宿主机中间产物，不入 Zig 二进制）。
大权重不内联，通过名字引用 XZW1 包内张量。

已修复语义坑（详见 git log）：
  - Conv 膨胀感受野 (KH-1)*dil+1、group 分组、Conv1d 升维
  - ONNX Expand 双向右对齐广播
  - 整数 Div 向零截断（ONNX 语义）
  - Max 变参、Slice 索引 int 化
"""
import json, os, sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from export_kws_weights import recover_module_map
import numpy as np
import onnx
from onnx import numpy_helper

MD = ".refs/models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20"
OUT = "build/packed/kws_model.flat.json"


def np_dtype(elem_type):
    return {
        onnx.TensorProto.FLOAT: np.float32, onnx.TensorProto.UINT8: np.uint8,
        onnx.TensorProto.INT8: np.int8, onnx.TensorProto.INT32: np.int32,
        onnx.TensorProto.INT64: np.int64, onnx.TensorProto.BOOL: np.bool_,
        onnx.TensorProto.DOUBLE: np.float64,
    }[elem_type]


class Exec:
    def __init__(self, model, inputs):
        self.g = model.graph
        self.consts = {}
        self.outputs = {}
        self.shapes = {}
        self.dtypes = {}
        for init in self.g.initializer:
            self.consts[init.name] = numpy_helper.to_array(init)
        for n in self.g.node:
            if n.op_type == "Constant":
                for a in n.attribute:
                    if a.name == "value":
                        self.consts[n.output[0]] = numpy_helper.to_array(a.t)
        self.inputs = dict(inputs)

    def get(self, name):
        if name == "":
            return None
        if name in self.consts:
            return self.consts[name]
        if name in self.inputs:
            return self.inputs[name]
        return self.outputs.get(name)

    def run(self):
        pending = [n for n in self.g.node if n.op_type != "Constant"]
        progressed = True
        while pending and progressed:
            progressed = False
            rest = []
            for n in pending:
                if all((i == "" or i in self.consts or i in self.outputs or i in self.inputs)
                       for i in n.input):
                    self.exec_node(n)
                    progressed = True
                else:
                    rest.append(n)
            pending = rest
        if pending:
            raise RuntimeError(f"stuck {len(pending)} nodes, e.g. {pending[0].op_type} {pending[0].name}")

    def exec_node(self, n):
        op = n.op_type
        ins = [self.get(i) for i in n.input]
        attrs = {a.name: onnx.helper.get_attribute_value(a) for a in n.attribute}

        def A(k, d=None):
            v = attrs.get(k, d)
            if isinstance(v, bytes):
                return v.decode()
            return v

        if op == "MatMul":
            out = ins[0] @ ins[1]
        elif op == "Gemm":
            a, b = ins[0], ins[1]
            if A("transA", 0):
                a = a.T
            if A("transB", 0):
                b = b.T
            out = A("alpha", 1.0) * (a @ b)
            if len(ins) > 2 and ins[2] is not None:
                out = out + A("beta", 1.0) * ins[2]
        elif op == "MatMulInteger":
            a = ins[0].astype(np.int32)
            b = ins[1].astype(np.int32)
            if len(ins) > 2 and ins[2] is not None:
                a = a - int(ins[2])
            if len(ins) > 3 and ins[3] is not None:
                b = b - int(ins[3])
            out = a @ b
        elif op == "DynamicQuantizeLinear":
            x = ins[0]
            mn = min(float(x.min()), 0.0)
            mx = max(float(x.max()), 0.0)
            scale = np.float32((mx - mn) / 255) if mx != mn else np.float32(1.0)
            zp = np.uint8(np.clip(np.round(-mn / scale), 0, 255))
            # ORT 语义细节：量化用 x*(1/scale)（倒数乘法）而非 x/scale——
            # 平点 ±0.5 处末位 ulp 不同（实测 2048 字节恰差 1 个的根因）。
            inv = np.float32(1.0) / scale
            q = np.floor(np.abs(x * inv) + 0.5) * np.sign(x * inv) + zp
            self.outputs[n.output[0]] = np.clip(q, 0, 255).astype(np.uint8)
            self.outputs[n.output[1]] = np.array(scale, dtype=np.float32)
            self.outputs[n.output[2]] = np.array(zp, dtype=np.uint8)
            for o in n.output:
                self.shapes[o] = list(self.outputs[o].shape)
                self.dtypes[o] = str(self.outputs[o].dtype)
            return
        elif op == "Conv":
            self._conv(n, ins, A)
            return
        elif op == "Add":
            out = ins[0] + ins[1]
        elif op == "Sub":
            out = ins[0] - ins[1]
        elif op == "Mul":
            out = ins[0] * ins[1]
        elif op == "Div":
            a, b = ins[0], ins[1]
            if np.issubdtype(a.dtype, np.integer) and np.issubdtype(b.dtype, np.integer):
                out = np.trunc(a / b).astype(np.result_type(a, b))
            else:
                out = a / b
        elif op == "Neg":
            out = -ins[0]
        elif op == "Abs":
            out = np.abs(ins[0])
        elif op == "Exp":
            out = np.exp(ins[0])
        elif op == "Log":
            out = np.log(ins[0])
        elif op == "Sqrt":
            out = np.sqrt(ins[0])
        elif op == "Sigmoid":
            out = 1 / (1 + np.exp(-ins[0]))
        elif op == "Tanh":
            out = np.tanh(ins[0])
        elif op == "Relu":
            out = np.maximum(ins[0], 0)
        elif op == "Softmax":
            ax = A("axis", -1)
            e = np.exp(ins[0] - ins[0].max(axis=ax, keepdims=True))
            out = e / e.sum(axis=ax, keepdims=True)
        elif op == "Max":
            vs = [i for i in ins if i is not None]
            out = vs[0]
            for v in vs[1:]:
                out = np.maximum(out, v)
        elif op == "Min":
            out = np.minimum(ins[0], ins[1])
        elif op == "Clip":
            x = ins[0]
            lo = ins[1] if len(ins) > 1 and ins[1] is not None else A("min")
            hi = ins[2] if len(ins) > 2 and ins[2] is not None else A("max")
            out = np.clip(x, lo, hi)
        elif op == "Pow":
            out = ins[0] ** ins[1]
        elif op == "Where":
            out = np.where(ins[0].astype(bool), ins[1], ins[2])
        elif op == "Equal":
            out = ins[0] == ins[1]
        elif op == "Greater":
            out = ins[0] > ins[1]
        elif op == "GreaterOrEqual":
            out = ins[0] >= ins[1]
        elif op == "Less":
            out = ins[0] < ins[1]
        elif op == "LessOrEqual":
            out = ins[0] <= ins[1]
        elif op == "Cast":
            out = ins[0].astype(np_dtype(A("to")))
        elif op == "Transpose":
            out = np.transpose(ins[0], A("perm"))
        elif op == "Reshape":
            out = ins[0].reshape([int(v) for v in ins[1]])
        elif op == "Unsqueeze":
            ax = sorted(int(v) for v in (ins[1] if len(ins) > 1 else A("axes")))
            out = ins[0]
            for a in ax:
                out = np.expand_dims(out, a)
        elif op == "Squeeze":
            ax = [int(v) for v in (ins[1] if len(ins) > 1 else A("axes"))]
            out = ins[0]
            for a in sorted(ax, reverse=True):
                out = np.squeeze(out, a)
        elif op == "Concat":
            ax = A("axis")
            out = np.concatenate([i for i in ins if i is not None], axis=ax)
        elif op == "Slice":
            x = ins[0]
            starts = [int(v) for v in np.atleast_1d(ins[1])]
            ends = [int(v) for v in np.atleast_1d(ins[2])]
            axes = [int(v) for v in np.atleast_1d(ins[3])] if len(ins) > 3 and ins[3] is not None else list(range(len(starts)))
            steps = [int(v) for v in np.atleast_1d(ins[4])] if len(ins) > 4 and ins[4] is not None else [1] * len(starts)
            sl = [slice(None)] * x.ndim
            for s, e, a, st in zip(starts, ends, axes, steps):
                sl[a] = slice(s, e, st)
            out = x[tuple(sl)]
        elif op == "Gather":
            out = np.take(ins[0], ins[1].astype(np.int64), axis=A("axis", 0))
        elif op == "GatherElements":
            out = np.take_along_axis(ins[0], ins[1].astype(np.int64), axis=A("axis", 0))
        elif op == "Expand":
            target = [int(v) for v in ins[1]]
            out = np.broadcast_to(ins[0], np.broadcast_shapes(ins[0].shape, tuple(target)))
        elif op == "Tile":
            out = np.tile(ins[0], [int(v) for v in ins[1]])
        elif op == "Shape":
            out = np.array(ins[0].shape, dtype=np.int64)
        elif op == "Range":
            s, e, st = [float(v) for v in ins]
            out = np.arange(s, e, st, dtype=np.int64 if ins[0].dtype == np.int64 else np.float32)
        elif op == "ConstantOfShape":
            shape = [int(v) for v in ins[0]]
            if "value" in attrs:
                v = numpy_helper.to_array(attrs["value"])
            else:
                v = np.float32(0)
            out = np.full(shape, v, dtype=v.dtype)
        elif op == "ReduceMean":
            ax = tuple(int(v) for v in A("axes")) if A("axes") is not None else None
            out = ins[0].mean(axis=ax, keepdims=A("keepdims", 1) == 1)
        elif op == "ReduceSum":
            ax = tuple(int(v) for v in ins[1]) if len(ins) > 1 and ins[1] is not None else None
            out = ins[0].sum(axis=ax, keepdims=A("keepdims", 1) == 1)
        elif op == "Identity":
            out = ins[0]
        else:
            raise NotImplementedError(op)
        self.outputs[n.output[0]] = out
        self.shapes[n.output[0]] = list(out.shape)
        self.dtypes[n.output[0]] = str(out.dtype)

    def _conv(self, n, ins, A):
        x, w = ins[0], ins[1]
        try:
            return self._conv_inner(n, ins, A)
        except Exception:
            print(f"CONV FAIL at {n.name}: x.shape={x.shape} w.shape={w.shape} group={A('group',1)} pads={A('pads')} strides={A('strides')} dil={A('dilations')}")
            raise

    def _conv_inner(self, n, ins, A):
        x, w = ins[0], ins[1]
        was_1d = x.ndim == 3
        b = ins[2] if len(ins) > 2 and ins[2] is not None else np.zeros(w.shape[0], dtype=np.float32)
        g = int(A("group", 1))
        if was_1d:  # Conv1d -> 升维复用 2D
            p1 = [int(v) for v in A("pads", [0, 0])]
            st1 = [int(v) for v in A("strides", [1])]
            di1 = [int(v) for v in A("dilations", [1])]
            x = x[:, :, np.newaxis, :]
            w = w[:, :, np.newaxis, :]
            pads, strides, dils = [0, p1[0], 0, p1[-1]], [1, st1[0]], [1, di1[0]]
        else:
            pads = [int(v) for v in A("pads", [0, 0, 0, 0])]
            strides = [int(v) for v in A("strides", [1, 1])]
            dils = [int(v) for v in A("dilations", [1, 1])]
        sh, sw = strides
        ph0, pw0, ph1, pw1 = pads
        dilh, dilw = dils
        xp = np.pad(x, ((0, 0), (0, 0), (ph0, ph1), (pw0, pw1)))
        N, Ci, H, W = xp.shape
        Co, _, KH, KW = w.shape
        Ho = (H - ((KH - 1) * dilh + 1)) // sh + 1
        Wo = (W - ((KW - 1) * dilw + 1)) // sw + 1
        out = np.zeros((N, Co, Ho, Wo), dtype=np.float32)
        for gi_ in range(g):
            ci_g, co_g = Ci // g, Co // g
            xg = xp[:, gi_ * ci_g:(gi_ + 1) * ci_g]
            wg = w[gi_ * co_g:(gi_ + 1) * co_g]
            for i in range(KH):
                for j in range(KW):
                    hs = slice(i * dilh, i * dilh + (Ho - 1) * sh + 1, sh)
                    ws = slice(j * dilw, j * dilw + (Wo - 1) * sw + 1, sw)
                    out[:, gi_ * co_g:(gi_ + 1) * co_g] += np.einsum(
                        "nchw,oc->nohw", xg[:, :, hs, ws], wg[:, :, i, j], optimize=True)
        out = (out + b.reshape(1, -1, 1, 1)).astype(np.float32)
        if was_1d:
            out = out[:, :, 0, :]
        self.outputs[n.output[0]] = out
        self.shapes[n.output[0]] = list(out.shape)


def load_inputs(enc_model, sample_fbank):
    inputs = {"x": sample_fbank, "processed_lens": np.zeros([1], np.int64)}
    for i in enc_model.graph.input:
        if i.name in inputs:
            continue
        dims = [d.dim_value if d.HasField("dim_value") else 1 for d in i.type.tensor_type.shape.dim]
        inputs[i.name] = np.zeros(dims, np.float32)
    return inputs


def flatten():
    enc = onnx.load(f"{MD}/encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx")
    dec = onnx.load(f"{MD}/decoder-epoch-13-avg-2-chunk-16-left-64.onnx")
    joi = onnx.load(f"{MD}/joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx")

    rng = np.random.default_rng(7)
    x = rng.standard_normal((1, 45, 80)).astype(np.float32) * 2
    ex = Exec(enc, load_inputs(enc, x))
    ex.run()
    dx = Exec(dec, {"y": np.array([[-1, 0]], np.int64)})
    dx.run()
    jx = Exec(joi, {"encoder_out": rng.standard_normal((1, 320)).astype(np.float32),
                    "decoder_out": rng.standard_normal((1, 320)).astype(np.float32)})
    jx.run()

    import copy
    import onnxruntime as ort
    so = ort.SessionOptions()

    def ort_run(m, feed):
        sess = ort.InferenceSession(copy.deepcopy(m).SerializeToString(), so, providers=["CPUExecutionProvider"])
        names = [i.name for i in sess.get_inputs()]
        outs = [o.name for o in sess.get_outputs()]
        return sess.run(outs, {k: feed[k] for k in names})

    enc_rt = ort_run(enc, ex.inputs)
    d_enc = np.abs(enc_rt[0] - ex.outputs["encoder_out"]).max()
    print("encoder_out drift (step0):", d_enc)
    dec_rt = ort_run(dec, {"y": np.array([[-1, 0]], np.int64)})
    print("decoder drift:", np.abs(dec_rt[0] - dx.outputs["decoder_out"]).max())
    jrt = ort_run(joi, jx.inputs)
    print("joiner drift:", np.abs(jrt[0] - jx.outputs[joi.graph.output[0].name]).max())

    # 滚动步验证：processed_lens = 0/32/64/96（状态逐轮回填）
    states = {i.name: ex.inputs[i.name] for i in enc.graph.input if i.name not in ("x", "processed_lens")}
    pl = np.zeros([1], np.int64)
    max_roll_drift = 0.0
    for s in range(4):
        xs = rng.standard_normal((1, 45, 80)).astype(np.float32) * 2
        feed = dict(states)
        feed["x"] = xs
        feed["processed_lens"] = pl
        ee = Exec(enc, feed)
        ee.run()
        rt = ort_run(enc, feed)
        dd = np.abs(rt[0] - ee.outputs["encoder_out"]).max()
        max_roll_drift = max(max_roll_drift, dd)
        named = dict(zip([o.name for o in enc.graph.output], rt))
        for nm, val in named.items():
            if nm != "encoder_out":
                states[nm.replace("new_", "", 1)] = val
        pl = named["new_processed_lens"]
        print(f"rolling step {s} (processed_lens={int(pl[0])}): drift={dd}")
    # 门禁说明：ORT 的 DynamicQuantizeLinear 在 ARM 用 NEON 近似倒数 SIMD
    # （vrecpe+vrecps），与精确 x/scale 在平点差 ±1 LSB 并逐层传播——
    # 实测有界包络 ~0.06（encoder_out std≈1.49 的 4%）。规范精确实现无法
    # 也无需比特复刻该近似；门禁取相对界：drift < max(0.1, 5% std)。
    out_std = float(np.std(enc_rt[0]))
    bound = max(0.1, 0.05 * out_std)
    assert d_enc < bound and max_roll_drift < bound, \
        f"executor mismatch: {d_enc} / {max_roll_drift} vs bound {bound}"

    def build_flat(model, exe, label):
        graph_inputs = {i.name for i in model.graph.input}
        runtime = set()
        changed = True
        while changed:
            changed = False
            for n in model.graph.node:
                # 固定形状图优化（V5）：Shape 仅依赖静态输入维度而非运行时张量值，
                # 折叠 Shape 链路可一次性消除 384KB Slice_565、位置编码投影与 ~1,180 个死节点。
                if n.op_type in ("Constant", "Shape"):
                    continue
                if any((i in graph_inputs) or (i in runtime) for i in n.input):
                    before = len(runtime)
                    runtime.update(n.output)
                    changed |= len(runtime) != before
        nodes = []
        for n in model.graph.node:
            if n.op_type == "Constant":
                continue
            if not any(o in runtime for o in n.output):
                continue
            attrs = {}
            for a in n.attribute:
                v = onnx.helper.get_attribute_value(a)
                if isinstance(v, bytes):
                    v = v.decode()
                elif isinstance(v, onnx.TensorProto):
                    v = {"__tensor__": numpy_helper.to_array(v).tolist()}
                elif isinstance(v, list) and v and isinstance(v[0], onnx.TensorProto):
                    v = [numpy_helper.to_array(t).tolist() for t in v]
                attrs[a.name] = v
            nodes.append({"op": n.op_type, "in": list(n.input), "out": list(n.output), "attr": attrs})
        inline = {}
        xz_names = {i.name for i in model.graph.initializer}
        foldable_outputs = set()
        for n in model.graph.node:
            if n.op_type != "Constant" and not any(o in runtime for o in n.output):
                foldable_outputs.update(n.output)
        for nd in nodes:
            for i in nd["in"]:
                if i == "" or i in xz_names or i in graph_inputs or i in inline:
                    continue
                # 只内联真正的折叠常量：initializer/Constant 或非运行时节点的输出。
                # 运行时->运行时的中间张量是每步重算值，绝不能当常量！
                if i in exe.consts:
                    arr = exe.consts[i]
                elif i in foldable_outputs and i in exe.outputs:
                    arr = exe.outputs[i]
                else:
                    continue
                inline[i] = {"dtype": str(arr.dtype), "shape": list(arr.shape), "data": arr.tolist()}
        shapes = {}
        for nd in nodes:
            for o in nd["out"]:
                if o in exe.shapes:
                    shapes[o] = exe.shapes[o]
        print(f"{label}: {len(model.graph.node)} -> {len(nodes)} runtime nodes, {len(inline)} inline consts")
        xz_shapes = {i.name: list(i.dims) for i in model.graph.initializer}
        xz_dtypes = {i.name: int(i.data_type) for i in model.graph.initializer}
        input_shapes = {i.name: [d.dim_value if d.HasField("dim_value") else 1
                                 for d in i.type.tensor_type.shape.dim]
                        for i in model.graph.input}
        input_dtypes = {i.name: int(i.type.tensor_type.elem_type) for i in model.graph.input}
        out_dtypes = {k: v for k, v in exe.dtypes.items()}
        return nodes, inline, shapes, sorted(graph_inputs), xz_shapes, input_shapes, xz_dtypes, input_dtypes, out_dtypes

    # XZW1 名字别名表：onnx:: 改名张量 -> 打包名（模块归属恢复规则同 collect_tensors）
    xz_alias = {}
    for label, model in (("encoder", enc), ("decoder", dec), ("joiner", joi)):
        pref = {"encoder": "enc", "decoder": "dec", "joiner": "joi"}[label]
        rec_map = recover_module_map(model.graph) if label == "encoder" else {}
        for init in model.graph.initializer:
            n = init.name
            if not n.startswith("onnx::"):
                continue
            if "_quantized" in n and n in rec_map:
                module, role = rec_map[n]
                base_num = n.split("_quantized")[0].split("_")[-1]
                xz_alias[(label, n)] = f"{pref}.{module}.{role}.q{base_num}"
            else:
                xz_alias[(label, n)] = f"{pref}.ANON." + n.split("_quantized")[0].replace("onnx::", "")

    flat = {}
    for label, model, exe in (("encoder", enc, ex), ("decoder", dec, dx), ("joiner", joi, jx)):
        nodes, inline, shapes, gin, xz_shapes, input_shapes, xz_dtypes, input_dtypes, out_dtypes = build_flat(model, exe, label)
        flat[label] = {"nodes": nodes, "inline": inline, "shapes": shapes,
                       "inputs": gin, "xz_shapes": xz_shapes, "input_shapes": input_shapes,
                       "xz_dtypes": xz_dtypes, "input_dtypes": input_dtypes, "out_dtypes": out_dtypes,
                       "xz_alias": {k[1]: v for k, v in xz_alias.items() if k[0] == label},
                       "outputs": [o.name for o in model.graph.output]}
    with open(OUT, "w") as f:
        json.dump(flat, f)
    print("written", OUT, os.path.getsize(OUT), "bytes")


# ---------------------------------------------------------------------------
# 二进制发射：XGF1 定长指令流（Zig 运行时直接解释执行，禁 JSON 入二进制）
# ---------------------------------------------------------------------------

OPCODES = [
    "MatMul", "MatMulInteger", "Gemm", "DynamicQuantizeLinear", "Conv",
    "Add", "Sub", "Mul", "Div", "Neg", "Abs", "Exp", "Log", "Sqrt",
    "Sigmoid", "Tanh", "Relu", "Softmax", "Max", "Min", "Clip", "Pow",
    "Where", "Equal", "Greater", "GreaterOrEqual", "Less", "LessOrEqual",
    "Cast", "Transpose", "Reshape", "Unsqueeze", "Squeeze", "Concat",
    "Slice", "Gather", "GatherElements", "Expand", "Tile", "Shape",
    "Range", "ConstantOfShape", "ReduceMean", "ReduceSum", "Identity",
]
OP = {o: i for i, o in enumerate(OPCODES)}
DT_BIN = {"float32": 0, "uint8": 1, "int8": 2, "int32": 3, "int64": 4, "bool": 5}
DT_SIZE = {"float32": 4, "uint8": 1, "int8": 1, "int32": 4, "int64": 8, "bool": 1}


def pad4(shape):
    """左填充到 4 维：矩阵维（M,K/N）必须落在 dims[2],dims[3]。"""
    d = list(shape)
    if len(d) > 4:
        d = d[-4:]
    return ([1, 1, 1, 1] + d)[-4:]


def ndim_of(shape):
    return max(1, min(4, len(shape)))


def emit_binary(flat, out_path):
    import struct
    sections = ["encoder", "decoder", "joiner"]
    strings = bytearray()
    payload = bytearray()

    def sid(s):
        off = len(strings)
        strings.extend(s.encode())
        return off, len(s)

    sec_blobs = []
    xz_prefix = {"encoder": "enc", "decoder": "dec", "joiner": "joi"}
    for sec_name in sections:
        sec = flat[sec_name]
        gin = set(sec["inputs"])
        # 张量表：输入 + xz 引用 + 内联 + 运行时输出
        names = list(gin)
        for nd in sec["nodes"]:
            for i in nd["in"]:
                if i and i not in names:
                    names.append(i)
            for o in nd["out"]:
                if o not in names:
                    names.append(o)
        idx = {n: k for k, n in enumerate(names)}

        nodes_blob = bytearray()
        for nd in sec["nodes"]:
            opc = OP.get(nd["op"])
            if opc is None:
                raise RuntimeError(f"no opcode for {nd['op']}")
            ins = [idx[i] if i else 0xFFFF for i in nd["in"]]
            outs = [idx[o] for o in nd["out"]]
            attr = encode_attr(nd["op"], nd["attr"])
            nodes_blob += struct.pack("<BBBB", opc, len(ins), len(outs), len(attr))
            for v in ins:
                nodes_blob += struct.pack("<I", v)
            for v in outs:
                nodes_blob += struct.pack("<I", v)
            nodes_blob += attr

        ONNX_DT = {1: 0, 2: 1, 3: 2, 6: 3, 7: 4, 9: 5, 10: 6}
        tens_blob = bytearray()
        inline_names = set(sec["inline"])
        xz_names_all = set(sec.get("xz_shapes", {}))
        for n in names:
            if n in gin:
                src = 0
                dt = ONNX_DT.get(sec.get("input_dtypes", {}).get(n, 1), 0)
                shp = sec.get("input_shapes", {}).get(n, [1, 45, 80] if n == "x" else [1])
                dims = pad4(shp)
                ndim = ndim_of(shp)
                off = size = 0
            elif n in sec["inline"]:
                src = 2
                c = sec["inline"][n]
                dt = DT_BIN[c["dtype"]]
                dims = pad4(c["shape"])
                ndim = ndim_of(c["shape"])
                arr = np.asarray(c["data"], dtype=c["dtype"])
                pad = (-len(payload)) % 4
                payload += b"\0" * pad
                off = len(payload)
                payload += arr.tobytes()
                size = arr.nbytes
            elif n in xz_names_all:
                src = 1  # XZW1 权重按名解析（名字加 enc./dec./joi. 前缀）
                dt = ONNX_DT.get(sec.get("xz_dtypes", {}).get(n, 1), 0)
                xz_shp = sec.get("xz_shapes", {}).get(n, [1])
                dims = pad4(xz_shp)
                ndim = ndim_of(xz_shp)
                off = size = 0
                if n.startswith("onnx::"):
                    # 兜底须与 collect_tensors 的 ANON 规则一致：剥 _quantized 后缀
                    fallback = xz_prefix[sec_name] + ".ANON." + n.split("_quantized")[0].replace("onnx::", "")
                    n = sec.get("xz_alias", {}).get(n, fallback)
                else:
                    n = xz_prefix[sec_name] + "." + n  # 发射为 XZW1 名
            else:
                src = 3  # 运行时中间张量：初始化期按形状预分配
                dt = ONNX_DT.get(int(sec.get("out_dtypes", {}).get(n, "float32") == "float32" and 1 or 7), 0)
                dt = {"float32": 0, "uint8": 1, "int8": 2, "int32": 3, "int64": 4, "bool": 5}.get(
                    sec.get("out_dtypes", {}).get(n, "float32"), 0)
                rshp = sec["shapes"].get(n, [1])
                dims = pad4(rshp)
                ndim = ndim_of(rshp)
                off = size = 0
            so, sl = sid(n)
            tens_blob += struct.pack("<IIBBB", so, sl, src, dt, ndim)
            tens_blob += struct.pack("<4IQQ", *[int(d) for d in dims], off, size)
        sec_blob = struct.pack("<HII", len(names), len(sec["nodes"]), 0)
        ns_off, ns_len = sid(sec_name)
        sec_blob = struct.pack("<IH", ns_off, ns_len) + sec_blob + tens_blob + nodes_blob
        sec_blobs.append(sec_blob)

    header = struct.pack("<4sHBBIQQ", b"XGF1", 1, len(sections), 0, 0,
                         len(strings), len(payload))
    header += b"\0" * ((-len(header)) % 32)
    blob = header + b"".join(sec_blobs) + bytes(strings) + bytes(payload)
    with open(out_path, "wb") as f:
        f.write(blob)
    print(f"XGF1: {out_path} ({len(blob):,} B; payload {len(payload):,} B inline)")


def encode_attr(op, attr):
    import struct
    a = attr or {}
    if op == "Conv":
        def pad_to(k, n, d):
            v = [int(x) for x in (a.get(k) or [])][:n]
            return v + [d] * (n - len(v))
        strides = pad_to("strides", 2, 1)
        dilations = pad_to("dilations", 2, 1)
        pads_raw = [int(x) for x in (a.get("pads") or [])]
        if len(pads_raw) == 2:  # Conv1d: H 轴左右pad，W 恒 1
            pads = [pads_raw[0], 0, pads_raw[1], 0]
            strides = [strides[0], 1]
            dilations = [dilations[0], 1]
        else:
            pads = pad_to("pads", 4, 0)
        vals = [int(a.get("group", 1))] + strides + pads + dilations
        return struct.pack("<9i", *vals)
    if op == "Transpose":
        perm = list(a.get("perm", [])) + [-1] * (4 - len(a.get("perm", [])))
        return struct.pack("<4i", *perm)
    if op in ("Softmax", "Concat", "Gather", "GatherElements"):
        return struct.pack("<i", int(a.get("axis", 0 if op != "Softmax" else -1)))
    if op == "Cast":
        m = {1: 0, 2: 1, 3: 2, 6: 3, 7: 4, 9: 5}
        return struct.pack("<B", m[int(a.get("to", 1))])
    if op == "Gemm":
        return struct.pack("<BB", int(a.get("transA", 0)), int(a.get("transB", 0)))
    if op in ("ReduceMean",):
        axes = list(a.get("axes", [-1]))[:2]
        axes = axes + [-1] * (2 - len(axes))
        return struct.pack("<2iB", *axes, int(a.get("keepdims", 1)))
    if op == "Clip":
        return b""
    if op == "Range":
        return b""
    if op == "ConstantOfShape":
        v = a.get("value", 0.0)
        if isinstance(v, dict) and "__tensor__" in v:
            v = v["__tensor__"]
        arr = np.asarray(v)
        if arr.dtype == np.bool_:
            return struct.pack("<BQ", 2, int(bool(arr.ravel()[0])))
        if np.issubdtype(arr.dtype, np.integer):
            return struct.pack("<BQ", 1, int(arr.ravel()[0]))
        return struct.pack("<BQ", 0, int(np.float32(arr.ravel()[0]).view(np.uint32)))
    # 其余算子无属性或属性经输入张量传递
    for k in a:
        if k not in ("axes", "keepdims", "to", "axis", "perm", "min", "max",
                     "transA", "transB", "alpha", "beta", "group", "strides",
                     "pads", "dilations", "value"):
            raise RuntimeError(f"unhandled attr {k} for {op}")
    return b""


def emit():
    flat = json.load(open(OUT))
    emit_binary(flat, "build/packed/kws_graph.flat.bin")
    import lzma
    raw = open("build/packed/kws_graph.flat.bin", "rb").read()
    with open("build/packed/kws_graph.flat.bin.xz", "wb") as f:
        f.write(lzma.compress(raw, preset=9 | lzma.PRESET_EXTREME))
    print("xz:", os.path.getsize("build/packed/kws_graph.flat.bin.xz"), "bytes")


if __name__ == "__main__":
    flatten()
    emit()
