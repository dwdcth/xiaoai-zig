#!/usr/bin/env python3
"""ONNX 图审计：逐算子/张量/量化方案/流式缓存状态清单 -> Markdown 文档。

用法: .refs/py-venv/bin/python tools/audit_onnx.py <model_dir> <out_md>
model_dir 指向解包后的模型目录（含 encoder/decoder/joiner .onnx 与 tokens.txt）。
"""
import sys, os, json, hashlib
from collections import Counter, defaultdict

import onnx
from onnx import shape_inference, numpy_helper

ONNX_DTYPES = {
    1: "float32", 2: "uint8", 3: "int8", 4: "uint16", 5: "int16", 6: "int32",
    7: "int64", 8: "string", 9: "bool", 10: "fp16", 11: "fp64", 12: "uint32",
    13: "uint64", 14: "bfloat16", 16: "float8e4m3fn",
}

def dims_of(t):
    d = t.type.tensor_type
    shape = [x.dim_value if x.HasField("dim_value") else (x.dim_param or "?") for x in d.shape.dim]
    return shape

def audit_model(path):
    m = onnx.load(path)
    g = m.graph
    try:
        m2 = shape_inference.infer_shapes(m)
        g2 = m2.graph
    except Exception as e:
        g2 = None
    vi = {}
    src = g2 if g2 is not None else g
    for v in list(src.value_info) + list(src.output) + list(src.input):
        vi[v.name] = v

    inits = {i.name: i for i in g.initializer}
    op_counts = Counter(n.op_type for n in g.node)
    nodes_by_op = defaultdict(list)
    for n in g.node:
        nodes_by_op[n.op_type].append(n)

    info = {
        "file": os.path.basename(path),
        "sha256_size": None,
        "ir_version": m.ir_version,
        "opset": [(o.domain or "ai.onnx", o.version) for o in m.opset_import],
        "inputs": [(i.name, ONNX_DTYPES.get(i.type.tensor_type.elem_type, "?"), dims_of(i)) for i in g.input],
        "outputs": [(o.name, ONNX_DTYPES.get(o.type.tensor_type.elem_type, "?"), dims_of(o)) for o in g.output],
        "num_nodes": len(g.node),
        "op_counts": dict(op_counts.most_common()),
        "initializers": [],
        "nodes_sample": {},
        "producer": m.producer_name,
    }
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    info["sha256_size"] = (h.hexdigest()[:16], os.path.getsize(path))

    total_params = 0
    quant_weight_bytes = 0
    for name, init in inits.items():
        dt = ONNX_DTYPES.get(init.data_type, "?")
        shape = list(init.dims)
        n = 1
        for d in shape:
            n *= d
        total_params += n
        sz = n * onnx.helper.tensor_dtype_to_tensor_dtype_size(init.data_type) if hasattr(onnx.helper, "tensor_dtype_to_tensor_dtype_size") else n
        if dt == "int8":
            quant_weight_bytes += n
        info["initializers"].append((name, dt, shape, n))
    info["total_initializer_elements"] = total_params
    info["int8_weight_elements"] = quant_weight_bytes

    # 每种算子抽 1 个代表节点（含属性），便于推断语义
    for op, nodes in sorted(nodes_by_op.items()):
        n = nodes[0]
        attrs = {}
        for a in n.attribute:
            try:
                attrs[a.name] = onnx.helper.get_attribute_value(a)
                if isinstance(attrs[a.name], bytes):
                    attrs[a.name] = attrs[a.name].decode(errors="replace")
            except Exception:
                attrs[a.name] = "<unreadable>"
        info["nodes_sample"][op] = {
            "name": n.name,
            "inputs": list(n.input),
            "outputs": list(n.output),
            "attrs": {k: (v if not isinstance(v, list) or len(v) < 16 else v[:16]) for k, v in attrs.items()},
            "count": len(nodes),
        }
    return info, inits, vi

def fmt_shape(s):
    return "[" + ",".join(str(x) for x in s) + "]"

def main():
    model_dir, out_md = sys.argv[1], sys.argv[2]
    files = {
        "encoder": None, "decoder": None, "joiner": None,
    }
    def pick_score(f):
        # 优先 chunk-16、int8（decoder 无 int8 变体，自动降级）
        return (("chunk-16" in f), (".int8." in f), -len(f))

    for root, _, fs in os.walk(model_dir):
        for f in fs:
            for k in files:
                if f.endswith(".onnx") and k in f:
                    cand = (f, os.path.join(root, f), pick_score(f))
                    if files[k] is None or cand[2] > files[k][2]:
                        files[k] = cand
    lines = ["# Zipformer KWS ONNX 图审计（自动生成）", ""]
    lines.append(f"- 模型目录：`{model_dir}`")
    lines.append("- 模型包：sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20（chunk-16 left-64）")
    lines.append("")
    all_infos = {}
    for k, v in files.items():
        if v is None:
            lines.append(f"## {k}: 未找到\n")
            continue
        info, inits, vi = audit_model(v[1])
        all_infos[k] = (info, inits)
        lines.append(f"## {k} — `{v[0]}`\n")
        lines.append(f"- sha256[:16]/大小：`{info['sha256_size'][0]}` / {info['sha256_size'][1]:,} B")
        lines.append(f"- opset：{info['opset']}  ir: {info['ir_version']}  nodes: {info['num_nodes']}")
        lines.append(f"- 初始化张量：{len(info['initializers'])} 个，共 {info['total_initializer_elements']:,} 元素（int8 元素 {info['int8_weight_elements']:,}）")
        lines.append(f"- 算子统计：{json.dumps(info['op_counts'], ensure_ascii=False)}")
        lines.append("")
        lines.append("### 图输入（流式缓存状态在此）")
        for n, dt, s in info["inputs"]:
            lines.append(f"- `{n}` : {dt} {fmt_shape(s)}")
        lines.append("")
        lines.append("### 图输出")
        for n, dt, s in info["outputs"]:
            lines.append(f"- `{n}` : {dt} {fmt_shape(s)}")
        lines.append("")
        lines.append("### 每算子代表节点")
        for op, ns in info["nodes_sample"].items():
            lines.append(f"#### {op} ×{ns['count']}")
            lines.append(f"- name: `{ns['name']}`")
            lines.append(f"- in: {[str(x) for x in ns['inputs']]}")
            lines.append(f"- out: {[str(x) for x in ns['outputs']]}")
            lines.append(f"- attrs: `{json.dumps(ns['attrs'], ensure_ascii=False, default=str)}`")
            lines.append("")
        lines.append("### 初始化张量全表")
        lines.append("| name | dtype | shape | elems |")
        lines.append("|---|---|---|---|")
        for name, dt, shape, n in sorted(info["initializers"], key=lambda x: -x[3]):
            lines.append(f"| `{name}` | {dt} | {fmt_shape(shape)} | {n:,} |")
        lines.append("")
    with open(out_md, "w") as f:
        f.write("\n".join(lines))
    print(f"written {out_md}: {len(lines)} lines")
    for k, (info, _) in all_infos.items():
        print(f"{k}: {info['num_nodes']} nodes, ops={list(info['op_counts'].keys())[:12]}...")

if __name__ == "__main__":
    main()
