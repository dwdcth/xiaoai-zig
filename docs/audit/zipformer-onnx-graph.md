# Zipformer KWS ONNX 图审计（自动生成）

- 模型目录：`.refs/models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20`
- 模型包：sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20（chunk-16 left-64）

## encoder — `encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx`

- sha256[:16]/大小：`408bbd740838c42d` / 4,599,656 B
- opset：[('ai.onnx', 13)]  ir: 7  nodes: 4388
- 初始化张量：555 个，共 2,792,697 元素（int8 元素 2,542,958）
- 算子统计：{"Constant": 1498, "Mul": 405, "Unsqueeze": 326, "Add": 318, "Shape": 214, "Gather": 190, "Cast": 182, "Slice": 161, "Sub": 157, "Concat": 154, "MatMulInteger": 110, "DynamicQuantizeLinear": 104, "Reshape": 96, "Transpose": 87, "Where": 54, "Exp": 41, "Equal": 36, "Log": 34, "Conv": 30, "MatMul": 30, "Expand": 24, "Div": 24, "ConstantOfShape": 15, "Neg": 14, "Pow": 14, "Range": 12, "Sigmoid": 12, "ReduceMean": 7, "Tile": 6, "GatherElements": 6, "Softmax": 6, "Tanh": 6, "ReduceSum": 6, "Max": 4, "Abs": 4, "LessOrEqual": 1}

### 图输入（流式缓存状态在此）
- `x` : float32 [N,45,80]
- `cached_key_0` : float32 [64,N,128]
- `cached_nonlin_attn_0` : float32 [1,N,64,96]
- `cached_val1_0` : float32 [64,N,48]
- `cached_val2_0` : float32 [64,N,48]
- `cached_conv1_0` : float32 [N,128,7]
- `cached_conv2_0` : float32 [N,128,7]
- `cached_key_1` : float32 [32,N,128]
- `cached_nonlin_attn_1` : float32 [1,N,32,96]
- `cached_val1_1` : float32 [32,N,48]
- `cached_val2_1` : float32 [32,N,48]
- `cached_conv1_1` : float32 [N,128,7]
- `cached_conv2_1` : float32 [N,128,7]
- `cached_key_2` : float32 [16,N,128]
- `cached_nonlin_attn_2` : float32 [1,N,16,96]
- `cached_val1_2` : float32 [16,N,48]
- `cached_val2_2` : float32 [16,N,48]
- `cached_conv1_2` : float32 [N,128,7]
- `cached_conv2_2` : float32 [N,128,7]
- `cached_key_3` : float32 [8,N,256]
- `cached_nonlin_attn_3` : float32 [1,N,8,96]
- `cached_val1_3` : float32 [8,N,96]
- `cached_val2_3` : float32 [8,N,96]
- `cached_conv1_3` : float32 [N,128,7]
- `cached_conv2_3` : float32 [N,128,7]
- `cached_key_4` : float32 [16,N,128]
- `cached_nonlin_attn_4` : float32 [1,N,16,96]
- `cached_val1_4` : float32 [16,N,48]
- `cached_val2_4` : float32 [16,N,48]
- `cached_conv1_4` : float32 [N,128,7]
- `cached_conv2_4` : float32 [N,128,7]
- `cached_key_5` : float32 [32,N,128]
- `cached_nonlin_attn_5` : float32 [1,N,32,96]
- `cached_val1_5` : float32 [32,N,48]
- `cached_val2_5` : float32 [32,N,48]
- `cached_conv1_5` : float32 [N,128,7]
- `cached_conv2_5` : float32 [N,128,7]
- `embed_states` : float32 [N,128,3,19]
- `processed_lens` : int64 [N]

### 图输出
- `encoder_out` : float32 [N,Addencoder_out_dim_1,320]
- `new_cached_key_0` : float32 [Slicenew_cached_key_0_dim_0,N,128]
- `new_cached_nonlin_attn_0` : float32 [1,N,Slicenew_cached_nonlin_attn_0_dim_2,96]
- `new_cached_val1_0` : float32 [Slicenew_cached_val1_0_dim_0,N,48]
- `new_cached_val2_0` : float32 [Slicenew_cached_val2_0_dim_0,N,48]
- `new_cached_conv1_0` : float32 [N,128,Slicenew_cached_conv1_0_dim_2]
- `new_cached_conv2_0` : float32 [N,128,Slicenew_cached_conv2_0_dim_2]
- `new_cached_key_1` : float32 [Slicenew_cached_key_1_dim_0,N,128]
- `new_cached_nonlin_attn_1` : float32 [1,N,Slicenew_cached_nonlin_attn_1_dim_2,96]
- `new_cached_val1_1` : float32 [Slicenew_cached_val1_1_dim_0,N,48]
- `new_cached_val2_1` : float32 [Slicenew_cached_val2_1_dim_0,N,48]
- `new_cached_conv1_1` : float32 [N,128,Slicenew_cached_conv1_1_dim_2]
- `new_cached_conv2_1` : float32 [N,128,Slicenew_cached_conv2_1_dim_2]
- `new_cached_key_2` : float32 [Slicenew_cached_key_2_dim_0,N,128]
- `new_cached_nonlin_attn_2` : float32 [1,N,Slicenew_cached_nonlin_attn_2_dim_2,96]
- `new_cached_val1_2` : float32 [Slicenew_cached_val1_2_dim_0,N,48]
- `new_cached_val2_2` : float32 [Slicenew_cached_val2_2_dim_0,N,48]
- `new_cached_conv1_2` : float32 [N,128,Slicenew_cached_conv1_2_dim_2]
- `new_cached_conv2_2` : float32 [N,128,Slicenew_cached_conv2_2_dim_2]
- `new_cached_key_3` : float32 [Slicenew_cached_key_3_dim_0,N,256]
- `new_cached_nonlin_attn_3` : float32 [1,N,Slicenew_cached_nonlin_attn_3_dim_2,96]
- `new_cached_val1_3` : float32 [Slicenew_cached_val1_3_dim_0,N,96]
- `new_cached_val2_3` : float32 [Slicenew_cached_val2_3_dim_0,N,96]
- `new_cached_conv1_3` : float32 [N,128,Slicenew_cached_conv1_3_dim_2]
- `new_cached_conv2_3` : float32 [N,128,Slicenew_cached_conv2_3_dim_2]
- `new_cached_key_4` : float32 [Slicenew_cached_key_4_dim_0,N,128]
- `new_cached_nonlin_attn_4` : float32 [1,N,Slicenew_cached_nonlin_attn_4_dim_2,96]
- `new_cached_val1_4` : float32 [Slicenew_cached_val1_4_dim_0,N,48]
- `new_cached_val2_4` : float32 [Slicenew_cached_val2_4_dim_0,N,48]
- `new_cached_conv1_4` : float32 [N,128,Slicenew_cached_conv1_4_dim_2]
- `new_cached_conv2_4` : float32 [N,128,Slicenew_cached_conv2_4_dim_2]
- `new_cached_key_5` : float32 [Slicenew_cached_key_5_dim_0,N,128]
- `new_cached_nonlin_attn_5` : float32 [1,N,Slicenew_cached_nonlin_attn_5_dim_2,96]
- `new_cached_val1_5` : float32 [Slicenew_cached_val1_5_dim_0,N,48]
- `new_cached_val2_5` : float32 [Slicenew_cached_val2_5_dim_0,N,48]
- `new_cached_conv1_5` : float32 [N,128,Slicenew_cached_conv1_5_dim_2]
- `new_cached_conv2_5` : float32 [N,128,Slicenew_cached_conv2_5_dim_2]
- `new_embed_states` : float32 [N,128,Slicenew_embed_states_dim_2,19]
- `new_processed_lens` : int64 [N]

### 每算子代表节点
#### Abs ×4
- name: `/conv/conv.3/Abs`
- in: ['/conv/conv.3/Sub_1_output_0']
- out: ['/conv/conv.3/Abs_output_0']
- attrs: `{}`

#### Add ×318
- name: `/Add_2`
- in: ['processed_lens', '/Constant_28_output_0']
- out: ['new_processed_lens']
- attrs: `{}`

#### Cast ×182
- name: `/out/MatMul_output_0_output_quantized_cast`
- in: ['/out/MatMul_output_0_output_quantized']
- out: ['/out/MatMul_output_0_output_quantized_cast_output']
- attrs: `{"to": 1}`

#### Concat ×154
- name: `/Concat_2`
- in: ['/Unsqueeze_7_output_0', '/Constant_17_output_0']
- out: ['/Concat_2_output_0']
- attrs: `{"axis": 0}`

#### Constant ×1498
- name: `/Constant`
- in: []
- out: ['/Constant_output_0']
- attrs: `{"value": "data_type: 7\nraw_data: \"\\000\\000\\000\\000\\000\\000\\000\\000\"\n"}`

#### ConstantOfShape ×15
- name: `/ConstantOfShape`
- in: ['/Concat_2_output_0']
- out: ['/ConstantOfShape_output_0']
- attrs: `{"value": "dims: 1\ndata_type: 9\nraw_data: \"\\000\"\n"}`

#### Conv ×30
- name: `/conv/conv.0/Conv`
- in: ['/Unsqueeze_output_0', 'encoder_embed.conv.0.weight', 'encoder_embed.conv.0.bias']
- out: ['/conv/conv.0/Conv_output_0']
- attrs: `{"dilations": [1, 1], "group": 1, "kernel_shape": [3, 3], "pads": [0, 1, 0, 1], "strides": [1, 1]}`

#### Div ×24
- name: `/Div`
- in: ['/Add_7_output_0', '/Constant_86_output_0']
- out: ['/Div_output_0']
- attrs: `{}`

#### DynamicQuantizeLinear ×104
- name: `/Reshape_output_0_QuantizeLinear`
- in: ['/Reshape_output_0']
- out: ['/Reshape_output_0_quantized', '/Reshape_output_0_scale', '/Reshape_output_0_zero_point']
- attrs: `{}`

#### Equal ×36
- name: `/Equal`
- in: ['/Reshape_1_output_0', '/Mul_1_output_0']
- out: ['/Equal_output_0']
- attrs: `{}`

#### Exp ×41
- name: `/norm/Exp`
- in: ['encoder.encoders.0.layers.0.norm.log_scale']
- out: ['/norm/Exp_output_0']
- attrs: `{}`

#### Expand ×24
- name: `/Expand`
- in: ['onnx::Expand_524', '/Where_output_0']
- out: ['/Expand_output_0']
- attrs: `{}`

#### Gather ×190
- name: `/Gather`
- in: ['/Shape_output_0', '/Constant_output_0']
- out: ['/Gather_output_0']
- attrs: `{"axis": 0}`

#### GatherElements ×6
- name: `/GatherElements`
- in: ['/Reshape_6_output_0', '/Add_4_output_0']
- out: ['/GatherElements_output_0']
- attrs: `{"axis": 1}`

#### LessOrEqual ×1
- name: `/LessOrEqual`
- in: ['/Unsqueeze_9_output_0', '/Expand_output_0']
- out: ['/LessOrEqual_output_0']
- attrs: `{}`

#### Log ×34
- name: `/conv/conv.3/Log`
- in: ['/conv/conv.3/Add_output_0']
- out: ['/conv/conv.3/Log_output_0']
- attrs: `{}`

#### MatMul ×30
- name: `/MatMul`
- in: ['/Transpose_2_output_0', '/Transpose_4_output_0']
- out: ['/MatMul_output_0']
- attrs: `{}`

#### MatMulInteger ×110
- name: `/out/MatMul_quant`
- in: ['/Reshape_output_0_quantized', 'onnx::MatMul_5050_quantized', '/Reshape_output_0_zero_point', 'onnx::MatMul_5050_zero_point']
- out: ['/out/MatMul_output_0_output_quantized']
- attrs: `{}`

#### Max ×4
- name: `/conv/conv.3/Max`
- in: ['/conv/conv.3/Constant_1_output_0', '/conv/conv.3/Sub_output_0']
- out: ['/conv/conv.3/Max_output_0']
- attrs: `{}`

#### Mul ×405
- name: `/conv/conv.3/Mul`
- in: ['/conv/conv.0/Conv_output_0', '/conv/conv.3/Constant_4_output_0']
- out: ['/conv/conv.3/Mul_output_0']
- attrs: `{}`

#### Neg ×14
- name: `/conv/conv.3/Neg`
- in: ['/conv/conv.3/Abs_output_0']
- out: ['/conv/conv.3/Neg_output_0']
- attrs: `{}`

#### Pow ×14
- name: `/out_norm/Pow`
- in: ['/out_norm/Sub_output_0', '/out_norm/Constant_output_0']
- out: ['/out_norm/Pow_output_0']
- attrs: `{}`

#### Range ×12
- name: `/Range_1`
- in: ['/Constant_71_output_0', '/Cast_1_output_0', '/Constant_72_output_0']
- out: ['/Range_1_output_0']
- attrs: `{}`

#### ReduceMean ×7
- name: `/out_norm/ReduceMean`
- in: ['/out_norm/Pow_output_0']
- out: ['/out_norm/ReduceMean_output_0']
- attrs: `{"axes": [2], "keepdims": 1}`

#### ReduceSum ×6
- name: `/downsample/ReduceSum`
- in: ['/downsample/Mul_output_0', 'onnx::ReduceSum_546']
- out: ['/downsample/ReduceSum_output_0']
- attrs: `{"keepdims": 0}`

#### Reshape ×96
- name: `/Reshape`
- in: ['/Transpose_output_0', '/Concat_1_output_0']
- out: ['/Reshape_output_0']
- attrs: `{}`

#### Shape ×214
- name: `/Shape`
- in: ['x']
- out: ['/Shape_output_0']
- attrs: `{}`

#### Sigmoid ×12
- name: `/sigmoid/Sigmoid`
- in: ['/Slice_16_output_0']
- out: ['/sigmoid/Sigmoid_output_0']
- attrs: `{}`

#### Slice ×161
- name: `/Slice`
- in: ['/conv/conv.9/Sub_3_output_0', '/Constant_5_output_0', '/Unsqueeze_1_output_0', '/Constant_4_output_0', '/Constant_7_output_0']
- out: ['/Slice_output_0']
- attrs: `{}`

#### Softmax ×6
- name: `/Softmax`
- in: ['/Where_1_output_0']
- out: ['/Softmax_output_0']
- attrs: `{"axis": -1}`

#### Sub ×157
- name: `/conv/conv.3/Sub`
- in: ['/conv/conv.0/Conv_output_0', '/conv/conv.3/Constant_output_0']
- out: ['/conv/conv.3/Sub_output_0']
- attrs: `{}`

#### Tanh ×6
- name: `/tanh/Tanh`
- in: ['/Slice_9_output_0']
- out: ['/tanh/Tanh_output_0']
- attrs: `{}`

#### Tile ×6
- name: `/Tile`
- in: ['/Expand_1_output_0', '/Concat_11_output_0']
- out: ['/Tile_output_0']
- attrs: `{}`

#### Transpose ×87
- name: `/Transpose`
- in: ['/Add_1_output_0']
- out: ['/Transpose_output_0']
- attrs: `{"perm": [0, 2, 1, 3]}`

#### Unsqueeze ×326
- name: `/Unsqueeze`
- in: ['x', '/Constant_1_output_0']
- out: ['/Unsqueeze_output_0']
- attrs: `{}`

#### Where ×54
- name: `/Where`
- in: ['/Equal_output_0', '/ConstantOfShape_1_output_0', '/Reshape_1_output_0']
- out: ['/Where_output_0']
- attrs: `{}`

### 初始化张量全表
| name | dtype | shape | elems |
|---|---|---|---|
| `onnx::MatMul_5050_quantized` | int8 | [2432,128] | 311,296 |
| `onnx::MatMul_5408_quantized` | int8 | [128,544] | 69,632 |
| `encoder_embed.convnext.pointwise_conv1.weight` | float32 | [384,128,1,1] | 49,152 |
| `encoder_embed.convnext.pointwise_conv2.weight` | float32 | [128,384,1,1] | 49,152 |
| `onnx::MatMul_5745_quantized` | int8 | [128,320] | 40,960 |
| `encoder_embed.conv.7.weight` | float32 | [128,32,3,3] | 36,864 |
| `onnx::MatMul_5095_quantized` | int8 | [128,288] | 36,864 |
| `onnx::MatMul_5202_quantized` | int8 | [128,288] | 36,864 |
| `onnx::MatMul_5323_quantized` | int8 | [128,288] | 36,864 |
| `onnx::MatMul_5444_quantized` | int8 | [128,288] | 36,864 |
| `onnx::MatMul_5561_quantized` | int8 | [128,288] | 36,864 |
| `onnx::MatMul_5674_quantized` | int8 | [128,288] | 36,864 |
| `onnx::MatMul_5059_quantized` | int8 | [128,272] | 34,816 |
| `onnx::MatMul_5166_quantized` | int8 | [128,272] | 34,816 |
| `onnx::MatMul_5287_quantized` | int8 | [128,272] | 34,816 |
| `onnx::MatMul_5525_quantized` | int8 | [128,272] | 34,816 |
| `onnx::MatMul_5638_quantized` | int8 | [128,272] | 34,816 |
| `onnx::MatMul_5115_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5137_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5222_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5249_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5343_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5370_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5464_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5491_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5577_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5604_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5690_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5717_quantized` | int8 | [128,256] | 32,768 |
| `onnx::MatMul_5150_quantized` | int8 | [128,240] | 30,720 |
| `onnx::MatMul_5151_quantized` | int8 | [240,128] | 30,720 |
| `onnx::MatMul_5267_quantized` | int8 | [128,240] | 30,720 |
| `onnx::MatMul_5268_quantized` | int8 | [240,128] | 30,720 |
| `onnx::MatMul_5388_quantized` | int8 | [128,240] | 30,720 |
| `onnx::MatMul_5389_quantized` | int8 | [240,128] | 30,720 |
| `onnx::MatMul_5509_quantized` | int8 | [128,240] | 30,720 |
| `onnx::MatMul_5510_quantized` | int8 | [240,128] | 30,720 |
| `onnx::MatMul_5622_quantized` | int8 | [128,240] | 30,720 |
| `onnx::MatMul_5623_quantized` | int8 | [240,128] | 30,720 |
| `onnx::MatMul_5735_quantized` | int8 | [128,240] | 30,720 |
| `onnx::MatMul_5736_quantized` | int8 | [240,128] | 30,720 |
| `onnx::MatMul_5128_quantized` | int8 | [128,192] | 24,576 |
| `onnx::MatMul_5129_quantized` | int8 | [192,128] | 24,576 |
| `onnx::MatMul_5240_quantized` | int8 | [128,192] | 24,576 |
| `onnx::MatMul_5241_quantized` | int8 | [192,128] | 24,576 |
| `onnx::MatMul_5361_quantized` | int8 | [128,192] | 24,576 |
| `onnx::MatMul_5362_quantized` | int8 | [192,128] | 24,576 |
| `onnx::MatMul_5482_quantized` | int8 | [128,192] | 24,576 |
| `onnx::MatMul_5483_quantized` | int8 | [192,128] | 24,576 |
| `onnx::MatMul_5595_quantized` | int8 | [128,192] | 24,576 |
| `onnx::MatMul_5596_quantized` | int8 | [192,128] | 24,576 |
| `onnx::MatMul_5708_quantized` | int8 | [128,192] | 24,576 |
| `onnx::MatMul_5709_quantized` | int8 | [192,128] | 24,576 |
| `onnx::MatMul_5089_quantized` | int8 | [128,144] | 18,432 |
| `onnx::MatMul_5090_quantized` | int8 | [144,128] | 18,432 |
| `onnx::MatMul_5196_quantized` | int8 | [128,144] | 18,432 |
| `onnx::MatMul_5197_quantized` | int8 | [144,128] | 18,432 |
| `onnx::MatMul_5317_quantized` | int8 | [128,144] | 18,432 |
| `onnx::MatMul_5318_quantized` | int8 | [144,128] | 18,432 |
| `onnx::MatMul_5438_quantized` | int8 | [128,144] | 18,432 |
| `onnx::MatMul_5439_quantized` | int8 | [144,128] | 18,432 |
| `onnx::MatMul_5555_quantized` | int8 | [128,144] | 18,432 |
| `onnx::MatMul_5556_quantized` | int8 | [144,128] | 18,432 |
| `onnx::MatMul_5668_quantized` | int8 | [128,144] | 18,432 |
| `onnx::MatMul_5669_quantized` | int8 | [144,128] | 18,432 |
| `onnx::MatMul_5127_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5149_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5239_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5266_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5360_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5387_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5481_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5508_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5594_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5621_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5707_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5734_quantized` | int8 | [128,128] | 16,384 |
| `onnx::MatMul_5103_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5210_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5331_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5452_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5453_quantized` | int8 | [128,96] | 12,288 |
| `onnx::MatMul_5459_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5484_quantized` | int8 | [128,96] | 12,288 |
| `onnx::MatMul_5490_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5569_quantized` | int8 | [96,128] | 12,288 |
| `onnx::MatMul_5682_quantized` | int8 | [96,128] | 12,288 |
| `encoder_embed.convnext.depthwise_conv.weight` | float32 | [128,1,7,7] | 6,272 |
| `onnx::MatMul_5104_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5110_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5130_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5136_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5211_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5217_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5242_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5248_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5332_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5338_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5363_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5369_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5570_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5576_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5597_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5603_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5683_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5689_quantized` | int8 | [48,128] | 6,144 |
| `onnx::MatMul_5710_quantized` | int8 | [128,48] | 6,144 |
| `onnx::MatMul_5716_quantized` | int8 | [48,128] | 6,144 |
| `encoder_embed.conv.4.weight` | float32 | [32,8,3,3] | 2,304 |
| `encoder.encoders.0.layers.0.conv_module1.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.0.layers.0.conv_module2.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.1.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.1.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.2.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.2.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.3.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.3.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.4.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.4.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.5.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `encoder.encoders.5.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.weight` | float32 | [128,1,15] | 1,920 |
| `onnx::Concat_5124` | float32 | [128,15] | 1,920 |
| `onnx::Concat_5125` | float32 | [128,15] | 1,920 |
| `onnx::Concat_5146` | float32 | [128,15] | 1,920 |
| `onnx::Concat_5147` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5231` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5232` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5258` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5259` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5352` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5353` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5379` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5380` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5473` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5474` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5500` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5501` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5586` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5587` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5613` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5614` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5699` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5700` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5726` | float32 | [128,15] | 1,920 |
| `onnx::Slice_5727` | float32 | [128,15] | 1,920 |
| `onnx::MatMul_5431_quantized` | int8 | [48,32] | 1,536 |
| `encoder.encoders.0.layers.0.conv_module1.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.0.layers.0.conv_module2.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.1.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.1.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.2.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.2.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.3.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.3.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.4.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.4.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.5.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `encoder.encoders.5.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.weight` | float32 | [128,1,8] | 1,024 |
| `onnx::MatMul_5082_quantized` | int8 | [48,16] | 768 |
| `onnx::MatMul_5189_quantized` | int8 | [48,16] | 768 |
| `onnx::MatMul_5310_quantized` | int8 | [48,16] | 768 |
| `onnx::MatMul_5548_quantized` | int8 | [48,16] | 768 |
| `onnx::MatMul_5661_quantized` | int8 | [48,16] | 768 |
| `encoder.encoders.3.encoder.layers.0.self_attn_weights.in_proj.bias` | float32 | [544] | 544 |
| `encoder_embed.convnext.pointwise_conv1.bias` | float32 | [384] | 384 |
| `encoder_proj.bias` | float32 | [320] | 320 |
| `encoder.encoders.0.layers.0.nonlin_attention.in_proj.bias` | float32 | [288] | 288 |
| `encoder.encoders.1.encoder.layers.0.nonlin_attention.in_proj.bias` | float32 | [288] | 288 |
| `encoder.encoders.2.encoder.layers.0.nonlin_attention.in_proj.bias` | float32 | [288] | 288 |
| `encoder.encoders.3.encoder.layers.0.nonlin_attention.in_proj.bias` | float32 | [288] | 288 |
| `encoder.encoders.4.encoder.layers.0.nonlin_attention.in_proj.bias` | float32 | [288] | 288 |
| `encoder.encoders.5.encoder.layers.0.nonlin_attention.in_proj.bias` | float32 | [288] | 288 |
| `encoder.encoders.0.layers.0.self_attn_weights.in_proj.bias` | float32 | [272] | 272 |
| `encoder.encoders.1.encoder.layers.0.self_attn_weights.in_proj.bias` | float32 | [272] | 272 |
| `encoder.encoders.2.encoder.layers.0.self_attn_weights.in_proj.bias` | float32 | [272] | 272 |
| `encoder.encoders.4.encoder.layers.0.self_attn_weights.in_proj.bias` | float32 | [272] | 272 |
| `encoder.encoders.5.encoder.layers.0.self_attn_weights.in_proj.bias` | float32 | [272] | 272 |
| `encoder.encoders.0.layers.0.conv_module1.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.0.layers.0.conv_module2.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.1.encoder.layers.0.conv_module1.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.1.encoder.layers.0.conv_module2.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.2.encoder.layers.0.conv_module1.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.2.encoder.layers.0.conv_module2.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.3.encoder.layers.0.conv_module1.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.3.encoder.layers.0.conv_module2.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.4.encoder.layers.0.conv_module1.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.4.encoder.layers.0.conv_module2.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.5.encoder.layers.0.conv_module1.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.5.encoder.layers.0.conv_module2.in_proj.bias` | float32 | [256] | 256 |
| `encoder.encoders.0.layers.0.feed_forward3.in_proj.bias` | float32 | [240] | 240 |
| `encoder.encoders.1.encoder.layers.0.feed_forward3.in_proj.bias` | float32 | [240] | 240 |
| `encoder.encoders.2.encoder.layers.0.feed_forward3.in_proj.bias` | float32 | [240] | 240 |
| `encoder.encoders.3.encoder.layers.0.feed_forward3.in_proj.bias` | float32 | [240] | 240 |
| `encoder.encoders.4.encoder.layers.0.feed_forward3.in_proj.bias` | float32 | [240] | 240 |
| `encoder.encoders.5.encoder.layers.0.feed_forward3.in_proj.bias` | float32 | [240] | 240 |
| `encoder.encoders.0.layers.0.feed_forward2.in_proj.bias` | float32 | [192] | 192 |
| `encoder.encoders.1.encoder.layers.0.feed_forward2.in_proj.bias` | float32 | [192] | 192 |
| `encoder.encoders.2.encoder.layers.0.feed_forward2.in_proj.bias` | float32 | [192] | 192 |
| `encoder.encoders.3.encoder.layers.0.feed_forward2.in_proj.bias` | float32 | [192] | 192 |
| `encoder.encoders.4.encoder.layers.0.feed_forward2.in_proj.bias` | float32 | [192] | 192 |
| `encoder.encoders.5.encoder.layers.0.feed_forward2.in_proj.bias` | float32 | [192] | 192 |
| `encoder.encoders.0.layers.0.feed_forward1.in_proj.bias` | float32 | [144] | 144 |
| `encoder.encoders.1.encoder.layers.0.feed_forward1.in_proj.bias` | float32 | [144] | 144 |
| `encoder.encoders.2.encoder.layers.0.feed_forward1.in_proj.bias` | float32 | [144] | 144 |
| `encoder.encoders.3.encoder.layers.0.feed_forward1.in_proj.bias` | float32 | [144] | 144 |
| `encoder.encoders.4.encoder.layers.0.feed_forward1.in_proj.bias` | float32 | [144] | 144 |
| `encoder.encoders.5.encoder.layers.0.feed_forward1.in_proj.bias` | float32 | [144] | 144 |
| `encoder.encoders.0.layers.0.bypass.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.bypass_mid.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.self_attn1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.self_attn2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.feed_forward1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.feed_forward2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.feed_forward3.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.nonlin_attention.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.conv_module1.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.conv_module1.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.conv_module1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.conv_module2.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.conv_module2.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.conv_module2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.0.layers.0.norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.bypass.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.bypass_mid.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.self_attn1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.self_attn2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.feed_forward1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.feed_forward2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.feed_forward3.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.nonlin_attention.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.conv_module1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.conv_module2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.encoder.layers.0.norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.1.out_combiner.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.bypass.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.bypass_mid.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.self_attn1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.self_attn2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.feed_forward1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.feed_forward2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.feed_forward3.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.nonlin_attention.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.conv_module1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.conv_module2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.encoder.layers.0.norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.2.out_combiner.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.bypass.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.bypass_mid.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.self_attn1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.self_attn2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.feed_forward1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.feed_forward2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.feed_forward3.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.nonlin_attention.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.conv_module1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.conv_module2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.out_combiner.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.bypass.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.bypass_mid.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.self_attn1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.self_attn2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.feed_forward1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.feed_forward2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.feed_forward3.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.nonlin_attention.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.conv_module1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.conv_module2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.encoder.layers.0.norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.4.out_combiner.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.bypass.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.bypass_mid.bypass_scale` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.self_attn1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.self_attn2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.feed_forward1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.feed_forward2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.feed_forward3.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.nonlin_attention.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.conv_module1.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.conv_module1.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.conv_module1.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.conv_module2.depthwise_conv.causal_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.conv_module2.depthwise_conv.chunkwise_conv.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.conv_module2.out_proj.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.encoder.layers.0.norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.5.out_combiner.bypass_scale` | float32 | [128] | 128 |
| `encoder_embed.conv.7.bias` | float32 | [128] | 128 |
| `encoder_embed.convnext.depthwise_conv.bias` | float32 | [128] | 128 |
| `encoder_embed.convnext.pointwise_conv2.bias` | float32 | [128] | 128 |
| `encoder_embed.out.bias` | float32 | [128] | 128 |
| `encoder_embed.out_norm.bias` | float32 | [128] | 128 |
| `encoder.encoders.3.encoder.layers.0.self_attn1.in_proj.bias` | float32 | [96] | 96 |
| `encoder.encoders.3.encoder.layers.0.self_attn2.in_proj.bias` | float32 | [96] | 96 |
| `encoder_embed.conv.0.weight` | float32 | [8,1,3,3] | 72 |
| `encoder.encoders.0.layers.0.self_attn1.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.0.layers.0.self_attn2.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.1.encoder.layers.0.self_attn1.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.1.encoder.layers.0.self_attn2.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.2.encoder.layers.0.self_attn1.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.2.encoder.layers.0.self_attn2.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.4.encoder.layers.0.self_attn1.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.4.encoder.layers.0.self_attn2.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.5.encoder.layers.0.self_attn1.in_proj.bias` | float32 | [48] | 48 |
| `encoder.encoders.5.encoder.layers.0.self_attn2.in_proj.bias` | float32 | [48] | 48 |
| `encoder_embed.conv.4.bias` | float32 | [32] | 32 |
| `encoder_embed.conv.0.bias` | float32 | [8] | 8 |
| `onnx::Mul_5405` | float32 | [8,1,1] | 8 |
| `onnx::Mul_5284` | float32 | [4,1,1] | 4 |
| `onnx::Mul_5522` | float32 | [4,1,1] | 4 |
| `onnx::Mul_5163` | float32 | [2,1,1] | 2 |
| `onnx::Mul_5635` | float32 | [2,1,1] | 2 |
| `onnx::Mul_5744` | float32 | [2,1,1] | 2 |
| `encoder.encoders.0.layers.0.norm.log_scale` | float32 | [] | 1 |
| `encoder.encoders.1.encoder.layers.0.norm.log_scale` | float32 | [] | 1 |
| `encoder.encoders.2.encoder.layers.0.norm.log_scale` | float32 | [] | 1 |
| `encoder.encoders.3.encoder.layers.0.norm.log_scale` | float32 | [] | 1 |
| `encoder.encoders.4.encoder.layers.0.norm.log_scale` | float32 | [] | 1 |
| `encoder.encoders.5.encoder.layers.0.norm.log_scale` | float32 | [] | 1 |
| `encoder_embed.out_norm.log_scale` | float32 | [] | 1 |
| `onnx::MatMul_5050_scale` | float32 | [] | 1 |
| `onnx::MatMul_5050_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5059_scale` | float32 | [] | 1 |
| `onnx::MatMul_5059_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5082_scale` | float32 | [] | 1 |
| `onnx::MatMul_5082_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5089_scale` | float32 | [] | 1 |
| `onnx::MatMul_5089_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5090_scale` | float32 | [] | 1 |
| `onnx::MatMul_5090_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5095_scale` | float32 | [] | 1 |
| `onnx::MatMul_5095_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5103_scale` | float32 | [] | 1 |
| `onnx::MatMul_5103_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5104_scale` | float32 | [] | 1 |
| `onnx::MatMul_5104_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5110_scale` | float32 | [] | 1 |
| `onnx::MatMul_5110_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5115_scale` | float32 | [] | 1 |
| `onnx::MatMul_5115_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5127_scale` | float32 | [] | 1 |
| `onnx::MatMul_5127_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5128_scale` | float32 | [] | 1 |
| `onnx::MatMul_5128_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5129_scale` | float32 | [] | 1 |
| `onnx::MatMul_5129_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5130_scale` | float32 | [] | 1 |
| `onnx::MatMul_5130_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5136_scale` | float32 | [] | 1 |
| `onnx::MatMul_5136_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5137_scale` | float32 | [] | 1 |
| `onnx::MatMul_5137_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5149_scale` | float32 | [] | 1 |
| `onnx::MatMul_5149_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5150_scale` | float32 | [] | 1 |
| `onnx::MatMul_5150_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5151_scale` | float32 | [] | 1 |
| `onnx::MatMul_5151_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5166_scale` | float32 | [] | 1 |
| `onnx::MatMul_5166_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5189_scale` | float32 | [] | 1 |
| `onnx::MatMul_5189_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5196_scale` | float32 | [] | 1 |
| `onnx::MatMul_5196_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5197_scale` | float32 | [] | 1 |
| `onnx::MatMul_5197_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5202_scale` | float32 | [] | 1 |
| `onnx::MatMul_5202_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5210_scale` | float32 | [] | 1 |
| `onnx::MatMul_5210_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5211_scale` | float32 | [] | 1 |
| `onnx::MatMul_5211_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5217_scale` | float32 | [] | 1 |
| `onnx::MatMul_5217_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5222_scale` | float32 | [] | 1 |
| `onnx::MatMul_5222_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5239_scale` | float32 | [] | 1 |
| `onnx::MatMul_5239_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5240_scale` | float32 | [] | 1 |
| `onnx::MatMul_5240_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5241_scale` | float32 | [] | 1 |
| `onnx::MatMul_5241_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5242_scale` | float32 | [] | 1 |
| `onnx::MatMul_5242_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5248_scale` | float32 | [] | 1 |
| `onnx::MatMul_5248_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5249_scale` | float32 | [] | 1 |
| `onnx::MatMul_5249_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5266_scale` | float32 | [] | 1 |
| `onnx::MatMul_5266_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5267_scale` | float32 | [] | 1 |
| `onnx::MatMul_5267_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5268_scale` | float32 | [] | 1 |
| `onnx::MatMul_5268_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5287_scale` | float32 | [] | 1 |
| `onnx::MatMul_5287_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5310_scale` | float32 | [] | 1 |
| `onnx::MatMul_5310_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5317_scale` | float32 | [] | 1 |
| `onnx::MatMul_5317_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5318_scale` | float32 | [] | 1 |
| `onnx::MatMul_5318_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5323_scale` | float32 | [] | 1 |
| `onnx::MatMul_5323_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5331_scale` | float32 | [] | 1 |
| `onnx::MatMul_5331_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5332_scale` | float32 | [] | 1 |
| `onnx::MatMul_5332_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5338_scale` | float32 | [] | 1 |
| `onnx::MatMul_5338_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5343_scale` | float32 | [] | 1 |
| `onnx::MatMul_5343_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5360_scale` | float32 | [] | 1 |
| `onnx::MatMul_5360_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5361_scale` | float32 | [] | 1 |
| `onnx::MatMul_5361_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5362_scale` | float32 | [] | 1 |
| `onnx::MatMul_5362_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5363_scale` | float32 | [] | 1 |
| `onnx::MatMul_5363_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5369_scale` | float32 | [] | 1 |
| `onnx::MatMul_5369_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5370_scale` | float32 | [] | 1 |
| `onnx::MatMul_5370_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5387_scale` | float32 | [] | 1 |
| `onnx::MatMul_5387_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5388_scale` | float32 | [] | 1 |
| `onnx::MatMul_5388_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5389_scale` | float32 | [] | 1 |
| `onnx::MatMul_5389_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5408_scale` | float32 | [] | 1 |
| `onnx::MatMul_5408_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5431_scale` | float32 | [] | 1 |
| `onnx::MatMul_5431_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5438_scale` | float32 | [] | 1 |
| `onnx::MatMul_5438_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5439_scale` | float32 | [] | 1 |
| `onnx::MatMul_5439_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5444_scale` | float32 | [] | 1 |
| `onnx::MatMul_5444_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5452_scale` | float32 | [] | 1 |
| `onnx::MatMul_5452_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5453_scale` | float32 | [] | 1 |
| `onnx::MatMul_5453_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5459_scale` | float32 | [] | 1 |
| `onnx::MatMul_5459_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5464_scale` | float32 | [] | 1 |
| `onnx::MatMul_5464_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5481_scale` | float32 | [] | 1 |
| `onnx::MatMul_5481_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5482_scale` | float32 | [] | 1 |
| `onnx::MatMul_5482_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5483_scale` | float32 | [] | 1 |
| `onnx::MatMul_5483_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5484_scale` | float32 | [] | 1 |
| `onnx::MatMul_5484_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5490_scale` | float32 | [] | 1 |
| `onnx::MatMul_5490_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5491_scale` | float32 | [] | 1 |
| `onnx::MatMul_5491_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5508_scale` | float32 | [] | 1 |
| `onnx::MatMul_5508_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5509_scale` | float32 | [] | 1 |
| `onnx::MatMul_5509_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5510_scale` | float32 | [] | 1 |
| `onnx::MatMul_5510_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5525_scale` | float32 | [] | 1 |
| `onnx::MatMul_5525_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5548_scale` | float32 | [] | 1 |
| `onnx::MatMul_5548_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5555_scale` | float32 | [] | 1 |
| `onnx::MatMul_5555_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5556_scale` | float32 | [] | 1 |
| `onnx::MatMul_5556_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5561_scale` | float32 | [] | 1 |
| `onnx::MatMul_5561_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5569_scale` | float32 | [] | 1 |
| `onnx::MatMul_5569_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5570_scale` | float32 | [] | 1 |
| `onnx::MatMul_5570_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5576_scale` | float32 | [] | 1 |
| `onnx::MatMul_5576_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5577_scale` | float32 | [] | 1 |
| `onnx::MatMul_5577_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5594_scale` | float32 | [] | 1 |
| `onnx::MatMul_5594_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5595_scale` | float32 | [] | 1 |
| `onnx::MatMul_5595_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5596_scale` | float32 | [] | 1 |
| `onnx::MatMul_5596_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5597_scale` | float32 | [] | 1 |
| `onnx::MatMul_5597_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5603_scale` | float32 | [] | 1 |
| `onnx::MatMul_5603_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5604_scale` | float32 | [] | 1 |
| `onnx::MatMul_5604_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5621_scale` | float32 | [] | 1 |
| `onnx::MatMul_5621_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5622_scale` | float32 | [] | 1 |
| `onnx::MatMul_5622_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5623_scale` | float32 | [] | 1 |
| `onnx::MatMul_5623_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5638_scale` | float32 | [] | 1 |
| `onnx::MatMul_5638_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5661_scale` | float32 | [] | 1 |
| `onnx::MatMul_5661_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5668_scale` | float32 | [] | 1 |
| `onnx::MatMul_5668_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5669_scale` | float32 | [] | 1 |
| `onnx::MatMul_5669_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5674_scale` | float32 | [] | 1 |
| `onnx::MatMul_5674_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5682_scale` | float32 | [] | 1 |
| `onnx::MatMul_5682_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5683_scale` | float32 | [] | 1 |
| `onnx::MatMul_5683_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5689_scale` | float32 | [] | 1 |
| `onnx::MatMul_5689_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5690_scale` | float32 | [] | 1 |
| `onnx::MatMul_5690_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5707_scale` | float32 | [] | 1 |
| `onnx::MatMul_5707_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5708_scale` | float32 | [] | 1 |
| `onnx::MatMul_5708_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5709_scale` | float32 | [] | 1 |
| `onnx::MatMul_5709_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5710_scale` | float32 | [] | 1 |
| `onnx::MatMul_5710_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5716_scale` | float32 | [] | 1 |
| `onnx::MatMul_5716_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5717_scale` | float32 | [] | 1 |
| `onnx::MatMul_5717_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5734_scale` | float32 | [] | 1 |
| `onnx::MatMul_5734_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5735_scale` | float32 | [] | 1 |
| `onnx::MatMul_5735_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5736_scale` | float32 | [] | 1 |
| `onnx::MatMul_5736_zero_point` | int8 | [] | 1 |
| `onnx::MatMul_5745_scale` | float32 | [] | 1 |
| `onnx::MatMul_5745_zero_point` | int8 | [] | 1 |

## decoder — `decoder-epoch-13-avg-2-chunk-16-left-64.onnx`

- sha256[:16]/大小：`63a22dd60f40fff0` / 759,829 B
- opset：[('ai.onnx', 13)]  ir: 7  nodes: 17
- 初始化张量：4 个，共 189,440 元素（int8 元素 0）
- 算子统计：{"Constant": 4, "Cast": 2, "Transpose": 2, "Clip": 1, "Gather": 1, "GreaterOrEqual": 1, "Unsqueeze": 1, "Mul": 1, "Conv": 1, "Relu": 1, "Squeeze": 1, "Gemm": 1}

### 图输入（流式缓存状态在此）
- `y` : int64 [N,2]

### 图输出
- `decoder_out` : float32 [N,320]

### 每算子代表节点
#### Cast ×2
- name: `/decoder/Cast`
- in: ['y']
- out: ['/decoder/Cast_output_0']
- attrs: `{"to": 7}`

#### Clip ×1
- name: `/decoder/Clip`
- in: ['/decoder/Cast_output_0', '/decoder/Constant_output_0', '']
- out: ['/decoder/Clip_output_0']
- attrs: `{}`

#### Constant ×4
- name: `/decoder/Constant`
- in: []
- out: ['/decoder/Constant_output_0']
- attrs: `{"value": "data_type: 7\nraw_data: \"\\000\\000\\000\\000\\000\\000\\000\\000\"\n"}`

#### Conv ×1
- name: `/decoder/conv/Conv`
- in: ['/decoder/Transpose_output_0', 'decoder.conv.weight']
- out: ['/decoder/conv/Conv_output_0']
- attrs: `{"dilations": [1], "group": 80, "kernel_shape": [2], "pads": [0, 0], "strides": [1]}`

#### Gather ×1
- name: `/decoder/embedding/Gather`
- in: ['decoder.embedding.weight', '/decoder/Clip_output_0']
- out: ['/decoder/embedding/Gather_output_0']
- attrs: `{}`

#### Gemm ×1
- name: `/decoder_proj/Gemm`
- in: ['/Squeeze_output_0', 'decoder_proj.weight', 'decoder_proj.bias']
- out: ['decoder_out']
- attrs: `{"alpha": 1.0, "beta": 1.0, "transB": 1}`

#### GreaterOrEqual ×1
- name: `/decoder/GreaterOrEqual`
- in: ['/decoder/Cast_output_0', '/decoder/Constant_1_output_0']
- out: ['/decoder/GreaterOrEqual_output_0']
- attrs: `{}`

#### Mul ×1
- name: `/decoder/Mul`
- in: ['/decoder/embedding/Gather_output_0', '/decoder/Cast_1_output_0']
- out: ['/decoder/Mul_output_0']
- attrs: `{}`

#### Relu ×1
- name: `/decoder/Relu`
- in: ['/decoder/Transpose_1_output_0']
- out: ['/decoder/Relu_output_0']
- attrs: `{}`

#### Squeeze ×1
- name: `/Squeeze`
- in: ['/decoder/Relu_output_0', '/Constant_output_0']
- out: ['/Squeeze_output_0']
- attrs: `{}`

#### Transpose ×2
- name: `/decoder/Transpose`
- in: ['/decoder/Mul_output_0']
- out: ['/decoder/Transpose_output_0']
- attrs: `{"perm": [0, 2, 1]}`

#### Unsqueeze ×1
- name: `/decoder/Unsqueeze`
- in: ['/decoder/GreaterOrEqual_output_0', '/decoder/Constant_2_output_0']
- out: ['/decoder/Unsqueeze_output_0']
- attrs: `{}`

### 初始化张量全表
| name | dtype | shape | elems |
|---|---|---|---|
| `decoder_proj.weight` | float32 | [320,320] | 102,400 |
| `decoder.embedding.weight` | float32 | [263,320] | 84,160 |
| `decoder.conv.weight` | float32 | [320,4,2] | 2,560 |
| `decoder_proj.bias` | float32 | [320] | 320 |

## joiner — `joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx`

- sha256[:16]/大小：`190d4067b4cc20b7` / 86,629 B
- opset：[('ai.onnx', 13)]  ir: 7  nodes: 8
- 初始化张量：4 个，共 84,425 元素（int8 元素 84,161）
- 算子统计：{"Add": 2, "Mul": 2, "Tanh": 1, "DynamicQuantizeLinear": 1, "MatMulInteger": 1, "Cast": 1}

### 图输入（流式缓存状态在此）
- `encoder_out` : float32 [N,320]
- `decoder_out` : float32 [N,320]

### 图输出
- `logit` : float32 [N,263]

### 每算子代表节点
#### Add ×2
- name: `/Add`
- in: ['encoder_out', 'decoder_out']
- out: ['/Add_output_0']
- attrs: `{}`

#### Cast ×1
- name: `logit_MatMul_output_quantized_cast`
- in: ['logit_MatMul_output_quantized']
- out: ['logit_MatMul_output_quantized_cast_output']
- attrs: `{"to": 1}`

#### DynamicQuantizeLinear ×1
- name: `/Tanh_output_0_QuantizeLinear`
- in: ['/Tanh_output_0']
- out: ['/Tanh_output_0_quantized', '/Tanh_output_0_scale', '/Tanh_output_0_zero_point']
- attrs: `{}`

#### MatMulInteger ×1
- name: `/output_linear/Gemm_MatMul_quant`
- in: ['/Tanh_output_0_quantized', 'output_linear.weight_quantized', '/Tanh_output_0_zero_point', 'output_linear.weight_zero_point']
- out: ['logit_MatMul_output_quantized']
- attrs: `{}`

#### Mul ×2
- name: `/output_linear/Gemm_MatMul_quant_scales_mul`
- in: ['/Tanh_output_0_scale', 'output_linear.weight_scale']
- out: ['/output_linear/Gemm_MatMul_quant_scales_mul:0']
- attrs: `{}`

#### Tanh ×1
- name: `/Tanh`
- in: ['/Add_output_0']
- out: ['/Tanh_output_0']
- attrs: `{}`

### 初始化张量全表
| name | dtype | shape | elems |
|---|---|---|---|
| `output_linear.weight_quantized` | int8 | [320,263] | 84,160 |
| `output_linear.bias` | float32 | [263] | 263 |
| `output_linear.weight_scale` | float32 | [] | 1 |
| `output_linear.weight_zero_point` | int8 | [] | 1 |
