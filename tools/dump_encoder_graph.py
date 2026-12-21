#!/usr/bin/env python3
"""encoder ONNX 图 -> 模块级计算 DAG（供纯 Zig 重写施工用）。

按节点 name 的 scope 前缀分组，打印每组的算子序列（线性代数类）与边界张量。
用法: .refs/py-venv/bin/python tools/dump_encoder_graph.py <encoder.onnx>
"""
import sys, re
from collections import defaultdict, OrderedDict

import onnx
from onnx import shape_inference

INTERESTING = {"MatMul", "MatMulInteger", "DynamicQuantizeLinear", "Conv",
               "Softmax", "Sigmoid", "Tanh", "Exp", "Log", "ReduceMean",
               "ReduceSum", "Sqrt", "Div", "Mul", "Add", "Sub", "Relu",
               "Transpose", "Concat", "Slice", "Reshape", "GatherElements",
               "Where", "Pow", "Neg", "Abs", "Max", "Tile", "Expand",
               "Range", "LessOrEqual", "GreaterOrEqual", "Equal", "Clip"}

def scope_of(name):
    # "/encoder/encoders/0/encoder/layers/0/self_attn_weights/MatMul" ->
    #  ("encoders.0.encoder.layers.0.self_attn_weights", "MatMul")
    parts = name.strip("/").split("/")
    return ".".join(parts[:-1]), parts[-1] if parts else name

def main():
    path = sys.argv[1]
    m = onnx.load(path)
    try:
        m2 = shape_inference.infer_shapes(m)
        g = m2.graph
    except Exception:
        g = m.graph
    shapes = {}
    for v in list(g.value_info) + list(g.output) + list(g.input):
        t = v.type.tensor_type
        shapes[v.name] = (t.elem_type,
                          [d.dim_value if d.HasField("dim_value") else (d.dim_param or "?") for d in t.shape.dim])

    inits = {i.name: i for i in g.graph.initializer if False} if False else {i.name: i for i in g.initializer}

    groups = OrderedDict()
    for n in g.node:
        scope, op = scope_of(n.name or "anon")
        groups.setdefault(scope, []).append((n, op))

    for scope, nodes in groups.items():
        math_ops = [(n, op) for n, op in nodes if op in INTERESTING]
        if not math_ops or not scope:
            continue
        print(f"\n=== {scope}  ({len(nodes)} nodes, {len(math_ops)} math) ===")
        for n, op in math_ops:
            ins = []
            for i in n.input:
                tag = "W" if i in inits else shapes.get(i, ("?",))
                ins.append(f"{i.split('/')[-1]}:{tag if isinstance(tag, tuple) else 'init'}")
            outs = [f"{o.split('/')[-1]}:{shapes.get(o, '?')}" for o in n.output]
            print(f"  {op:20s} in={ins} out={outs}")

if __name__ == "__main__":
    main()
