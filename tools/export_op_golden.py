#!/usr/bin/env python3
"""为 simd_kernels.zig 导出算子级参考向量（ORT/NumPy 真值）。

产物 build/packed/golden/ops.bin + ops.json：
  dql_in / dql_out(q,scale,zp)      : ONNX DynamicQuantizeLinear 语义
  mmi_a(u8,zp) mmi_w(i8,zp) mmi_c   : MatMulInteger + 零点补偿真值
  conv2d_*                           : embed 三层 Conv2d 真值
  dwconv_*                           : depthwise conv1d 真值
"""
import json, os, sys
import numpy as np
import onnxruntime as ort
import onnx
from onnx import helper, TensorProto, numpy_helper

OUT = "build/packed/golden"
rng = np.random.default_rng(0xA11CE)

def build_dql_model():
    x = helper.make_tensor_value_info("x", TensorProto.FLOAT, [37])
    y = helper.make_tensor_value_info("y", TensorProto.UINT8, [37])
    s = helper.make_tensor_value_info("s", TensorProto.FLOAT, [])
    z = helper.make_tensor_value_info("z", TensorProto.UINT8, [])
    node = helper.make_node("DynamicQuantizeLinear", ["x"], ["y", "s", "z"])
    g = helper.make_graph([node], "dql", [x], [y, s, z])
    m = helper.make_model(g, opset_imports=[helper.make_opsetid("", 16)])
    m.ir_version = 8
    return m

def build_mmi_model():
    a = helper.make_tensor_value_info("a", TensorProto.UINT8, [4, 19])
    b = helper.make_tensor_value_info("b", TensorProto.INT8, [19, 6])
    az = helper.make_tensor_value_info("az", TensorProto.UINT8, [])
    bz = helper.make_tensor_value_info("bz", TensorProto.INT8, [])
    c = helper.make_tensor_value_info("c", TensorProto.INT32, [4, 6])
    node = helper.make_node("MatMulInteger", ["a", "b", "az", "bz"], ["c"])
    g = helper.make_graph([node], "mmi", [a, b, az, bz], [c])
    m = helper.make_model(g, opset_imports=[helper.make_opsetid("", 16)])
    m.ir_version = 8
    return m

def main():
    os.makedirs(OUT, exist_ok=True)
    so = ort.SessionOptions()
    arrays = {}

    # DQL
    x = (rng.standard_normal(37) * 3).astype(np.float32)
    dql = ort.InferenceSession(build_dql_model().SerializeToString(), so, providers=["CPUExecutionProvider"])
    q, s, z = dql.run(None, {"x": x})
    arrays["dql_in"] = x
    arrays["dql_out"] = q
    arrays["dql_scale"] = np.float32(s).reshape(1)
    arrays["dql_zp"] = np.uint8(z).reshape(1)

    # MatMulInteger（u8 × i8 + 双零点）
    a = rng.integers(0, 256, size=(4, 19), dtype=np.uint8)
    b = rng.integers(-128, 128, size=(19, 6), dtype=np.int8)
    az = np.array(7, dtype=np.uint8)
    bz = np.array(-3, dtype=np.int8)
    mmi = ort.InferenceSession(build_mmi_model().SerializeToString(), so, providers=["CPUExecutionProvider"])
    c = mmi.run(None, {"a": a, "b": b, "az": az, "bz": bz})[0]
    arrays["mmi_a"] = a
    arrays["mmi_w"] = b
    arrays["mmi_azp"] = az.reshape(1)
    arrays["mmi_wzp"] = bz.reshape(1)
    arrays["mmi_c"] = c.astype(np.int64)

    # Conv2d（embed 形状：1 通道 fbank 图, 3x3 核, 各种 stride/pad）
    for tag, (bs, ci, co, h, w, kh, kw, sh, sw, ph, pw) in {
        "c0": (1, 1, 8, 43, 80, 3, 3, 1, 1, 0, 0),
        "c1": (1, 8, 32, 43, 80, 3, 3, 1, 2, 0, 0),
    }.items():
        img = rng.standard_normal((bs, ci, h, w)).astype(np.float32)
        wt = rng.standard_normal((co, ci, kh, kw)).astype(np.float32) * 0.5
        bias = rng.standard_normal(co).astype(np.float32)
        X = helper.make_tensor_value_info("X", TensorProto.FLOAT, list(img.shape))
        W = helper.make_tensor_value_info("W", TensorProto.FLOAT, list(wt.shape))
        B = helper.make_tensor_value_info("B", TensorProto.FLOAT, [co])
        Y = helper.make_tensor_value_info("Y", TensorProto.FLOAT, None)
        node = helper.make_node("Conv", ["X", "W", "B"], ["Y"],
                                strides=[sh, sw], pads=[ph, pw, ph, pw])
        g = helper.make_graph([node], "c", [X, W, B], [Y])
        m = helper.make_model(g, opset_imports=[helper.make_opsetid("", 13)])
        m.ir_version = 8
        sess = ort.InferenceSession(m.SerializeToString(), so, providers=["CPUExecutionProvider"])
        y = sess.run(None, {"X": img, "W": wt, "B": bias})[0]
        arrays[f"conv2d_{tag}_x"] = img
        arrays[f"conv2d_{tag}_w"] = wt
        arrays[f"conv2d_{tag}_b"] = bias
        arrays[f"conv2d_{tag}_y"] = y

    # depthwise conv1d（逐通道、因果左填充、膨胀=1）
    T, C, K = 23, 6, 15
    sig = rng.standard_normal((T, C)).astype(np.float32)
    wt = (rng.standard_normal((C, K)) * 0.3).astype(np.float32)
    bias = rng.standard_normal(C).astype(np.float32) * 0.1
    arrays["dw_x"] = sig
    arrays["dw_w"] = wt
    arrays["dw_b"] = bias
    y = np.zeros((T, C), dtype=np.float32)
    for t in range(T):
        for c in range(C):
            acc = bias[c]
            for k in range(K):
                ti = t - k
                if ti >= 0:
                    acc += sig[ti, c] * wt[c, k]
            y[t, c] = acc
    arrays["dw_y"] = y

    meta = {}
    with open(os.path.join(OUT, "ops.bin"), "wb") as bf:
        for k, v in arrays.items():
            off = bf.tell()
            v.tofile(bf)
            meta[k] = {"dtype": str(v.dtype), "shape": list(v.shape), "offset": off, "size": v.nbytes}
    with open(os.path.join(OUT, "ops.json"), "w") as jf:
        json.dump(meta, jf, indent=1)
    print(f"op golden: {len(arrays)} arrays")

if __name__ == "__main__":
    main()
