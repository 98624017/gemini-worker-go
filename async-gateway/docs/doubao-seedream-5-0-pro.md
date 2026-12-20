# doubao-seedream-5-0-pro 调用实测记录

本文记录通过 artsapi 调用
`doubao-seedream-5-0-pro-260628` 的实际经验，包括请求/响应格式、size 规则、
测速数据、参考图注意事项，以及与 async-gateway 的兼容性结论。

## 1. 基本信息

- 端点：`POST /v1/images/generations`，以 `ARTSAPI_BASE_URL` 指定服务根地址
- 鉴权：`Authorization: Bearer <api-key>`
- 模型：`doubao-seedream-5-0-pro-260628`
- 协议：OpenAI 兼容（同步返回，非异步任务）
- 参考图：实测 5 张可用，响应 `usage.input_images` 会如实计数

## 2. 请求示例（5 张参考图，2K）

```json
{
  "model": "doubao-seedream-5-0-pro-260628",
  "prompt": "生成一张电商主图：图1、图2、图3是商品运动鞋，图4、图5是模特；让模特穿着或展示运动鞋，浅色棚拍背景，商业产品摄影，柔和光影，鞋面材质与细节清晰，高级质感，1:1 方形构图",
  "image_urls": [
    "https://images.unsplash.com/photo-1542291026-7eec264c27ff?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1595950653106-6c9ebd614d3a?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1549298916-b41d501d3772?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1515886657613-9f3515b0c78f?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1494790108377-be9c29b29330?w=1600&q=80&auto=format&fit=crop"
  ],
  "size": "2K",
  "n": 1,
  "watermark": false,
  "response_format": "url"
}
```

测速命令：

```bash
curl -sS --max-time 300 -X POST "${ARTSAPI_BASE_URL:?请设置服务根地址}/v1/images/generations" \
  -H "Authorization: Bearer <api-key>" \
  -H "Content-Type: application/json" \
  -d @request.json \
  -w "http_code=%{http_code} ttfb=%{time_starttransfer}s total=%{time_total}s\n"
```

## 3. 响应示例

```json
{
  "model": "doubao-seedream-5-0-pro-260628",
  "created": 1787016594,
  "data": [
    {
      "url": "https://images.example.com/result.png",
      "size": "2048x2048"
    }
  ],
  "usage": {
    "input_images": 5,
    "generated_images": 1,
    "output_tokens": 16384,
    "total_tokens": 16384
  }
}
```

## 4. 实测测速记录

| 模型 | size | 参考图 | HTTP | 耗时 | 结果 |
| --- | --- | --- | --- | --- | --- |
| seedream-5.0-pro | `"2K"` | 5 张 | 200 | **101.05s** | `2048x2048`，`input_images: 5` |
| seedream-5.0-pro | `"4K"` | 5 张 | 400 | 0.82s | 不支持的预设 |
| seedream-5.0-pro | `"4096x4096"` | 5 张 | 400 | 0.84s | 图片面积上限 4,624,220 像素 |
| seedream-5.0-pro | `"2864x1611"`（16:9 最大） | 6 张 | 200 | 117.80s | `2864x1611`，`input_images: 6` |
| seedream-5.0-pro | `"512x512"` | 0 张 | 400 | 1.15s | 低于面积下限 921,600 像素 |
| seedream-5.0-pro | `"960x960"`（面积下限边界） | 0 张 | 200 | 43.70s | `960x960` |
| seedream-5.0-lite | `"1600x2848"`（2K 9:16） | 4 张 | 200 | 32.24s | `1600x2848` |
| seedream-5.0-lite | `"3040x5504"`（4K 9:16） | 4 张 | 200 | 42.16s | `3040x5504` |
| seedream-5.0-lite | `"4096x4096"`（4K 1:1） | 4 张 | 200 | 约 58s（上游服务时间） | `4096x4096` |

结论：

- pro 模型单张 2K + 5 参考图约 **101 秒**，比 lite（约 32 秒）慢 3 倍左右。
- **pro 不支持 4K**；需要 4K 请改用 `doubao-seedream-5-0-260128`。

## 5. size 参数规则

### 官方规则（BytePlus ModelArk）

`doubao-seedream-5-0-pro-260628`：

- 预设档位：`1K` / `1.5K` / `2K`（默认 `2K`）
- 精确像素 `WIDTHxHEIGHT`：总像素范围 `[921600, 4624220]`，宽高比范围 `[1/16, 16]`
- 两种方式不能同时使用
- 三个约束必须同时满足：总像素 ≥ `921600`、总像素 ≤ `4624220`、宽高比（宽/高）在 `[1/16, 16]`

2K 预设下常见宽高比映射（官方参考值）：

| 宽高比 | 像素 |
| --- | --- |
| 1:1 | 2048x2048 |
| 4:3 | 2368x1776 |
| 3:4 | 1776x2368 |
| 16:9 | 2816x1584 |
| 9:16 | 1584x2816 |
| 3:2 | 2496x1664 |
| 2:3 | 1664x2496 |
| 21:9 | 3136x1344 |

### 实测验证

- `"size": "2K"` 生效，返回 `2048x2048`。
- `"size": "4K"` 返回 400：
  `must be 'WIDTHxHEIGHT' or a supported size preset`
- `"size": "4096x4096"` 返回 400：
  `image area must be at most 4624220 pixels`
- `"size": "512x512"` 返回 400：
  `image area must be at least 921600 pixels`（低于最低面积）
- `"size": "960x960"`（921,600 像素，面积下限边界）实测 200，返回 `960x960`
- `"size": "2864x1611"`（16:9 在面积上限内的最大整数尺寸）实测 200，返回 `2864x1611`
- `ratio` 参数不生效：实测 `size: "2k" + ratio: "9:16"` 仍返回 `2048x2048`。
  预设档位下控制比例应在 prompt 中描述（如「竖版 9:16」），或直接用精确像素。

### 边界值速查

| 约束 | 最小值 | 最大值 |
| --- | --- | --- |
| 总像素（面积） | 921,600（如 `1280x720`、`960x960`） | 4,624,220（如 `2048x2048`、16:9 取 `2864x1611`） |
| 宽高比（宽/高） | 1/16 | 16 |

超出任一约束返回 400 `InvalidParameter`，不计费。

## 6. 参考图注意事项

参考图走 `image_urls`（数组，实测 5 张可用）；`image` 单字符串会被
async-gateway 的校验拒绝（要求数组），但 `image_urls` 会被原样透传。

选图经验：

- ✅ Unsplash CDN（`images.unsplash.com`）：快且稳定，上游可正常下载。
- ❌ Wikimedia（`upload.wikimedia.org`）：上游下载超时（400 `Timeout while downloading url`）。
- ❌ picsum 随机图：曾触发内容审核（400 `InputImageSensitiveContentDetected`）。
- ✅ placehold.co 纯色占位图：可通过审核。

建议生产环境使用自有 CDN/对象存储 URL，避免图床不稳定导致上游下载失败。

## 7. 常见错误与注意点

| 现象 | 说明 |
| --- | --- |
| `402` 余额不足 | 余额为 0 时任何参数都会被余额检查先挡住，无法判断参数是否合法 |
| `400 InvalidParameter` | size 不合法或面积超限；参数校验错误不计费 |
| `400 InputImageSensitiveContentDetected` | 参考图触发内容审核，拦截不计费 |
| `400 Timeout while downloading url` | 上游拉取参考图超时，换图床即可 |
| 同步接口断连 | 服务端仍会继续生成并计费，客户端超时不能省钱 |

## 8. async-gateway 兼容性

已通过本地 async-gateway 全链路验证（含 mock 上游成功路径与真实上游转发）：

- `POST /v1/images/generations` 被网关受理（202），worker 原样转发到
  `NEWAPI_BASE_URL`，任务终态 `succeeded` 后查询返回：

```json
{
  "id": "img_xxx",
  "object": "image.task",
  "model": "doubao-seedream-5-0-pro-260628",
  "status": "succeeded",
  "result": {
    "created": 1787016594,
    "data": [{"url": "https://..."}],
    "usage": {"input_images": 5}
  }
}
```

- 网关会强制 `response_format: "url"`（传 `b64_json` 会被 400 拒绝）。
- 网关透传未知字段（`image_urls`、`ratio` 等），不做校验；`ratio` 本身不生效。
- 网关结果存储只保留 `url`，上游返回的 `data[].size` 和顶层 `model` 会被丢弃；
  需要保留时需扩展 `OpenAIImageData`。

## 9. 实操建议

- 用 pro 模型时把超时设到 **240s 以上**（实测 101s，官方口径 110-130s）。
- 要 4K 用 `doubao-seedream-5-0-260128`，要最高画质/指令遵循用 pro（上限 2K）。
- 控制比例优先用精确像素（如 pro 2K 9:16 → `1584x2816`），或预设档位 + prompt 描述。
- 参考图数量多时注意上游拉图稳定性，优先自有 CDN。
- artsapi 的余额检查先于参数校验，调试参数时确保账户有余额。
