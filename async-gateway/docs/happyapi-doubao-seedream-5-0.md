# doubao-seedream-5-0 图像生成接入指南（客户端）

## 1. 基本信息

- 模型：`doubao-seedream-5-0`（happyapi 渠道）
- 提交端点：`POST /v1/images/generations`（OpenAI 兼容，经异步层提交返回 202）
- 鉴权：`Authorization: Bearer <api-key>`
- 生成方式：异步任务，提交后轮询任务状态

## 2. 唯一调用方式：`size` 档位 + prompt 比例

`size` 只允许两个值：**`2k` / `4k`**。比例通过 prompt 描述，写在 prompt 末尾。
生成结果的分辨率由「档位 × 比例」决定：

| 比例 | `2k` | `4k` |
| --- | --- | --- |
| 1:1 | 2048x2048 | 4096x4096 |
| 4:3 | 2304x1728 | 4704x3520 |
| 3:4 | 1728x2304 | 3520x4704 |
| 16:9 | 2848x1600 | 5504x3040 |
| 9:16 | 1600x2848 | 3040x5504 |
| 3:2 | 2496x1664 | 4992x3328 |
| 2:3 | 1664x2496 | 3328x4992 |
| 21:9 | 3136x1344 | 6240x2656 |

以上为标准比例。非标准比例也支持（实测 2:1、1:2、5:4、3:1、4:1、16:10 等均
可输出对应比例），客户端可开放自由比例输入，建议限制在约 `1:4 ~ 4:1`。

不要传显式像素（如 `2048x2048`）或比例字符串（如 `"16:9"`），这些形式的行为
与上表不一致（会被静默归一化或挂起），统一不开放。

## 3. 请求示例

```json
{
  "model": "doubao-seedream-5-0",
  "prompt": "生成一张电商主图：图1、图2、图3是商品运动鞋，图4、图5是模特；让模特穿着或展示运动鞋，浅色棚拍背景，商业产品摄影，柔和光影，鞋面材质与细节清晰，高级质感，横版 16:9 构图",
  "image": [
    "https://images.unsplash.com/photo-1542291026-7eec264c27ff?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1595950653106-6c9ebd614d3a?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1549298916-b41d501d3772?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1515886657613-9f3515b0c78f?w=1600&q=80&auto=format&fit=crop",
    "https://images.unsplash.com/photo-1494790108377-be9c29b29330?w=1600&q=80&auto=format&fit=crop"
  ],
  "n": 1,
  "size": "2k",
  "watermark": false,
  "response_format": "url"
}
```

## 4. 参数说明

| 参数 | 必填 | 说明 |
| --- | --- | --- |
| `model` | 是 | 固定为 `doubao-seedream-5-0` |
| `prompt` | 是 | 画面描述；比例短语放在末尾，如「横版 16:9 构图」「竖版 9:16 构图」 |
| `size` | 是 | 仅 `2k` / `4k` |
| `image` | 否 | 参考图数组，公网 `http/https` URL；最多 8 张（实测 6 张可用）；建议自有 CDN/稳定图床 |
| `n` | 否 | 出图数量，默认 1 |
| `watermark` | 否 | 是否加水印，默认 false |
| `response_format` | 否 | 固定 `url`（默认即 url） |

## 5. 响应

### 提交响应（202）

```json
{
  "id": "img_xxx",
  "object": "image.task",
  "model": "doubao-seedream-5-0",
  "status": "accepted",
  "polling_url": "/v1/tasks/img_xxx"
}
```

### 任务成功响应

轮询 `GET /v1/tasks/{id}` 至 `status: "succeeded"` 后：

```json
{
  "id": "img_xxx",
  "object": "image.task",
  "model": "doubao-seedream-5-0",
  "status": "succeeded",
  "result": {
    "created": 1787051153,
    "data": [
      {
        "url": "https://..."
      }
    ],
    "usage": {
      "generated_images": 1
    }
  }
}
```

说明：

- `result.data[].url` 为生成图片地址，**有效期约 7 天**，客户端应及时转存。
- 实际图片分辨率以第 2 节「档位 × 比例」表为准（响应体里的 `size` 字段只返回
  `2k`/`4k` 档位字符串，不代表实际像素）。

## 6. 错误与重试

| 情况 | 说明 |
| --- | --- |
| 400 | 参数非法：`size` 不是 `2k`/`4k`、参考图 URL 不合规、比例超范围等 |
| 402 / 429 | 余额不足或限流 |
| 慢请求/超时 | 生成偶发超时（实测个别比例首次请求 300s 无响应，重试即成功），建议客户端失败重试 1-2 次 |
| 参考图问题 | 参考图下载失败或触发内容审核会返回 400，换图床或换图 |

## 7. 客户端校验清单

- `size` 只允许 `2k` / `4k`，其他值直接拒绝。
- 比例建议从标准 8 个中选；开放自由比例时限制在约 `1:4 ~ 4:1`。
- `image` 最多 8 张，必须是公网 `http/https` URL。
- 不向用户开放显式像素尺寸和比例字符串。
- 拿到图片 URL 后立即转存，不要长期依赖原地址。
