#!/usr/bin/env python3
"""ONNX -> 固定形状平坦图（常量折叠 + 形状执行）。

对 encoder/decoder/joiner 三图：
  1. 以真实输入形状执行一遍（numpy 逐算子），记录全部张量形状与值可静态性；
  2. 所有仅依赖 initializer/Constant 的节点求值并折叠为常量表；
  3. 依赖图输入（x / cached_* / processed_lens / y / encoder_out / decoder_out）
     的节点按拓扑序保留，输出平坦算子表。
产物：build/packed/kws_model.flat.json（含形状、内联常量、算子表）。
大权重不内联，通过名字引用 XZW1 包内张量。
"""
import json, os, sys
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
    """numpy 逐算子执行器（覆盖图内出现的全部算子）。"""

    def __init__(self, model, inputs):
        self.g = model.graph
        self.consts = {}       # name -> np.ndarray（initializer + Constant + 折叠值）
        self.outputs = {}      # name -> np.ndarray（本步执行值，用于锚点验证）
        self.shapes = {}       # name -> list[int]（运行时形状记录）
        self.node_of = {}      # name -> node（生产者）
        for init in self.g.initializer:
            self.consts[init.name] = numpy_helper.to_array(init)
        for n in self.g.node:
            if n.op_type == "Constant":
                for a in n.attribute:
                    if a.name == "value":
                        self.consts[n.output[0]] = numpy_helper.to_array(a.t)
            for o in n.output:
                self.node_of[o] = n
        self.inputs = dict(inputs)

    def get(self, name):
        if name == "": return None
        if name in self.consts: return self.consts[name]
        if name in self.inputs: return self.inputs[name]
        return self.outputs.get(name)

    def run(self, trace=None):
        pending = list(self.g.node)
        # 迭代调度（控制流无关，纯 DAG）
        progressed = True
        while pending and progressed:
            progressed = False
            rest = []
            for n in pending:
                if n.op_type == "Constant":
                    continue  # 已在 __init__ 预收集
                if all((i == "" or i in self.consts or i in self.outputs or i in self.inputs) for i in n.input):
                    self.exec_node(n)
                    progressed = True
                else:
                    rest.append(n)
            pending = rest
        if pending:
            missing = [i for n in pending for i in n.input
                       if i != "" and i not in self.consts and i not in self.outputs and i not in self.inputs]
            raise RuntimeError(f"stuck {len(pending)} nodes; missing e.g. {missing[:5]}")

    def exec_node(self, n):
        op = n.op_type
        ins = [self.get(i) for i in n.input]
        attrs = {a.name: onnx.helper.get_attribute_value(a) for a in n.attribute}
        def A(k, d=None):
            v = attrs.get(k, d)
            if isinstance(v, bytes): return v.decode()
            return v
        if op == "MatMul":
            out = ins[0] @ ins[1]
        elif op == "MatMulInteger":
            a = ins[0].astype(np.int32)
            b = ins[1].astype(np.int32)
            if len(ins) > 2 and ins[2] is not None: a = a - int(ins[2])
            if len(ins) > 3 and ins[3] is not None: b = b - int(ins[3])
            out = (a @ b)
        elif op == "DynamicQuantizeLinear":
            x = ins[0]
            mn = min(float(x.min()), 0.0); mx = max(float(x.max()), 0.0)
            scale = np.float32((mx - mn) / 255) if mx != mn else np.float32(1.0)
            zp = np.uint8(np.clip(np.round(-mn / scale), 0, 255))
            out = (np.clip(np.round(x / scale) + zp, 0, 255)).astype(np.uint8)
            self.outputs[n.output[0]] = out
            self.outputs[n.output[1]] = np.array(scale, dtype=np.float32)
            self.outputs[n.output[2]] = np.array(zp, dtype=np.uint8)
            for o in n.output: self.shapes[o] = list(self.outputs[o].shape)
            return
        elif op == "Conv":
            x, w = ins[0], ins[1]
            b = ins[2] if len(ins) > 2 and ins[2] is not None else None
            g = A("group", 1); sh, sw = A("strides", [1, 1]); ph, pw = A("pads", [0]*4)[0::2][0], A("pads", [0]*4)[2]
            pads = A("pads", [0, 0, 0, 0])
            ph0, pw0, ph1, pw1 = pads
            dilh, dilw = A("dilations", [1, 1])
            xp = np.pad(x, ((0,0),(0,0),(ph0,ph1),(pw0,pw1)))
            N, Ci, H, W = xp.shape
            Co, _, KH, KW = w.shape
            Ho = (H - ((KH - 1) * dilh + 1)) // sh + 1
            Wo = (W - ((KW - 1) * dilw + 1)) // sw + 1
            out = np.zeros((N, Co, Ho, Wo), dtype=np.float32)
            for gi_ in range(g):
                xg = xp[:, gi_ * (Ci // g):(gi_ + 1) * (Ci // g)]
                wg = w[gi_ * (Co // g):(gi_ + 1) * (Co // g)]
                for i in range(KH):
                    for j in range(KW):
                        hs = slice(i * dilh, i * dilh + (Ho - 1) * sh + 1, sh)
                        ws = slice(j * dilw, j * dilw + (Wo - 1) * sw + 1, sw)
                        patch = xg[:, :, hs, ws]
                        out[:, gi_ * (Co // g):(gi_ + 1) * (Co // g)] += np.einsum(
                            'nchw,oc->nohw', patch, wg[:, :, i, j], optimize=True)
            if b is not None: out += b.reshape(1, -1, 1, 1)
            out = out.astype(np.float32)
        elif op == "Add": out = ins[0] + ins[1]
        elif op == "Sub": out = ins[0] - ins[1]
        elif op == "Mul": out = ins[0] * ins[1]
        elif op == "Div": out = ins[0] / ins[1]
        elif op == "Neg": out = -ins[0]
        elif op == "Abs": out = np.abs(ins[0])
        elif op == "Exp": out = np.exp(ins[0])
        elif op == "Log": out = np.log(ins[0])
        elif op == "Sqrt": out = np.sqrt(ins[0])
        elif op == "Sigmoid": out = 1 / (1 + np.exp(-ins[0]))
        elif op == "Tanh": out = np.tanh(ins[0])
        elif op == "Relu": out = np.maximum(ins[0], 0)
        elif op == "Softmax":
            ax = A("axis", -1)
            e = np.exp(ins[0] - ins[0].max(axis=ax, keepdims=True))
            out = e / e.sum(axis=ax, keepdims=True)
        elif op == "Max":
            vs = [i for i in ins if i is not None]
            out = vs[0]
            for v in vs[1:]:
                out = np.maximum(out, v)
        elif op == "Min": out = np.minimum(ins[0], ins[1])
        elif op == "Clip":
            x = ins[0]; lo = ins[1] if len(ins) > 1 and ins[1] is not None else A("min")
            hi = ins[2] if len(ins) > 2 and ins[2] is not None else A("max")
            out = np.clip(x, lo, hi)
        elif op == "Pow": out = ins[0] ** ins[1]
        elif op == "Where": out = np.where(ins[0].astype(bool), ins[1], ins[2])
        elif op == "Equal": out = ins[0] == ins[1]
        elif op == "Greater" : out = ins[0] > ins[1]
        elif op == "GreaterOrEqual": out = ins[0] >= ins[1]
        elif op == "Less": out = ins[0] < ins[1]
        elif op == "LessOrEqual": out = ins[0] <= ins[1]
        elif op == "Cast": out = ins[0].astype(np_dtype(A("to")))
        elif op == "Transpose": out = np.transpose(ins[0], A("perm"))
        elif op == "Reshape": out = ins[0].reshape([int(v) for v in ins[1]])
        elif op == "Unsqueeze":
            ax = sorted([int(v) for v in (ins[1] if len(ins) > 1 else A("axes"))])
            out = ins[0]
            for a in ax: out = np.expand_dims(out, a)
        elif op == "Squeeze":
            ax = [int(v) for v in (ins[1] if len(ins) > 1 else A("axes"))]
            out = ins[0]
            for a in sorted(ax, reverse=True): out = np.squeeze(out, a)
        elif op == "Concat":
            ax = A("axis")
            try:
                out = np.concatenate([i for i in ins if i is not None], axis=ax)
            except ValueError:
                raise RuntimeError(f"Concat node {n.name} axis={ax} shapes={[list(i.shape) for i in ins if i is not None]} inputs={list(n.input)}")
        elif op == "Slice":
            x = ins[0]
            starts = [int(v) for v in np.atleast_1d(ins[1])]
            ends = [int(v) for v in np.atleast_1d(ins[2])]
            axes = [int(v) for v in np.atleast_1d(ins[3])] if len(ins) > 3 and ins[3] is not None else list(range(len(starts)))
            steps = [int(v) for v in np.atleast_1d(ins[4])] if len(ins) > 4 and ins[4] is not None else [1]*len(starts)
            sl = [slice(None)] * x.ndim
            for s, e, a, st in zip(starts, ends, axes, steps):
                sl[a] = slice(s, e, st)
            out = x[tuple(sl)]
        elif op == "Gather":
            ax = A("axis", 0)
            out = np.take(ins[0], ins[1].astype(np.int64), axis=ax)
        elif op == "GatherElements":
            ax = A("axis", 0)
            idx = ins[1].astype(np.int64)
            out = np.take_along_axis(ins[0], idx, axis=ax)
        elif op == "Expand":
            target = [int(v) for v in ins[1]]
            out_shape = np.broadcast_shapes(ins[0].shape, tuple(target))
            out = np.broadcast_to(ins[0], out_shape)
        elif op == "Tile":
            out = np.tile(ins[0], [int(v) for v in ins[1]])
        elif op == "Shape":
            if ins[0] is None:
                raise RuntimeError(f"Shape on empty input in node {n.name}")
            out = np.array(ins[0].shape, dtype=np.int64)
        elif op == "Range":
            s, e, st = [float(v) for v in ins]
            out = np.arange(s, e, st, dtype=np.int64 if ins[0].dtype == np.int64 else np.float32)
        elif op == "ConstantOfShape":
            shape = [int(v) for v in ins[0]]
            if "value" in attrs:
                t = attrs["value"]
                v = numpy_helper.to_array(t)
            else:
                v = np.float32(0)
            out = np.full(shape, v, dtype=v.dtype)
        elif op == "ReduceMean":
            ax = tuple(int(v) for v in A("axes")) if A("axes") is not None else None
            out = ins[0].mean(axis=ax, keepdims=A("keepdims", 1) == 1)
        elif op == "ReduceSum":
            ax = tuple(int(v) for v in ins[1]) if len(ins) > 1 and ins[1] is not None else None
            out = ins[0].sum(axis=ax, keepdims=A("keepdims", 1) == 1)
        elif op == "Identity": out = ins[0]
        else:
            raise NotImplementedError(op)
        self.outputs[n.output[0]] = out
        self.shapes[n.output[0]] = list(out.shape)


def load_inputs(enc_model, sample_fbank):
    inputs = {"x": sample_fbank, "processed_lens": np.zeros([1], np.int64)}
    for i in enc_model.graph.input:
        if i.name in inputs: continue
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

    # 用 ORT 验证执行器正确性
    import onnxruntime as ort
    so = ort.SessionOptions()
    def ort_run(m, feed):
        sess = ort.InferenceSession(m.SerializeToString(), so, providers=["CPUExecutionProvider"])
        names = [i.name for i in sess.get_inputs()]
        outs = [o.name for o in sess.get_outputs()]
        return sess.run(outs, {k: feed[k] for k in names})
    import copy
    enc_rt = ort_run(copy.deepcopy(enc), ex.inputs)
    ok_enc = np.abs(enc_rt[0] - ex.outputs["encoder_out"]).max()
    print("executor vs ORT encoder_out:", ok_enc)
    dec_rt = ort_run(copy.deepcopy(dec), {"y": np.array([[-1, 0]], np.int64)})
    print("decoder drift:", np.abs(dec_rt[0] - dx.outputs["decoder_out"]).max())
    jrt = ort_run(copy.deepcopy(joi), jx.inputs)
    print("joiner drift:", np.abs(jrt[0] - jx.outputs[joi.graph.output[0].name]).max())
    assert ok_enc < 1e-3, "executor mismatch"

    # 折叠：输入依赖闭包
    def build_flat(model, exe, label):
        graph_inputs = {i.name for i in model.graph.input}
        runtime = set()
        changed = True
        while changed:
            changed = False
            for n in model.graph.node:
                if n.op_type == "Constant": continue
                if any((i in graph_inputs) or (i in runtime) for i in n.input):
                    before = len(runtime)
                    runtime.update(n.output)
                    changed |= len(runtime) != before
        nodes = []
        for n in model.graph.node:
            if n.op_type == "Constant": continue
            if not any(o in runtime for o in n.output):
                continue  # 纯常量节点：折叠
            attrs = {}
            for a in n.attribute:
                v = onnx.helper.get_attribute_value(a)
                if isinstance(v, bytes): v = v.decode()
                elif isinstance(v, onnx.TensorProto):
                    v = {"__tensor__": numpy_helper.to_array(v).tolist()}
                elif isinstance(v, list) and v and isinstance(v[0], onnx.TensorProto):
                    v = [numpy_helper.to_array(t).tolist() for t in v]
                attrs[a.name] = v
            nodes.append({"op": n.op_type, "in": list(n.input), "out": list(n.output), "attr": attrs})
        # 内联常量 = 运行时节点用到的、不在 XZW1 的常量（即本步执行器里的折叠值）
        inline = {}
        xz_names = {i.name for i in model.graph.initializer}
        for n in nodes:
            for i in n.input:
                if i == "" or i in xz_names or i in graph_inputs: continue
                if i in inline: continue
                if i in ex.consts:
                    arr = exe.consts[i]
                elif i in exe.outputs:
                    arr = exe.outputs[i]  # 常量子图的值
                else:
                    continue
                inline[i] = {"dtype": str(arr.dtype), "shape": list(arr.shape),
                             "data": arr.tolist()}
        shapes = {}
        for n in nodes:
            for o in n.output:
                if o in exe.shapes:
                    shapes[o] = exe.shapes[o]
        print(f"{label}: {len(model.graph.node)} -> {len(nodes)} runtime nodes, {len(inline)} inline consts")
        return nodes, inline, shapes, graph_inputs

    flat = {}
    for label, model, exe in (("encoder", enc, ex), ("decoder", dec, dx), ("joiner", joi, jx)):
        nodes, inline, shapes, gin = build_flat(model, exe, label)
        flat[label] = {"nodes": nodes, "inline": inline, "shapes": shapes,
                       "inputs": sorted(gin),
                       "outputs": [o.name for o in model.graph.output]}
    with open(OUT, "w") as f:
        json.dump(flat, f)
    print("written", OUT, os.path.getsize(OUT), "bytes")


if __name__ == "__main__":
    flatten()
