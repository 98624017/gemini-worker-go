# Banana Async Gateway

`async-gateway/` 是 A3 Async Local Gateway 的独立 Go 子项目。

职责拆分：

- `async-gateway`
  负责异步受理、状态持久化、后台 worker 转发、任务查询、恢复扫描、TTL 清理与优雅停机。
- `NewAPI`
  继续负责鉴权、额度和账务。
- 根目录 `gemini-worker-go`
  继续作为 `NewAPI` 下游适配层，处理 URL 型 `inlineData` 转 base64、`output=url` 等同步链路逻辑。

## 工具链

- Go `1.25.8+`
- Docker `24+`（用于镜像构建）
- PostgreSQL `14+`

## 本地运行

1. 准备环境变量：

```bash
cp deploy/banana-async-gateway.env.example /tmp/banana-async-gateway.env
```

2. 填写以下关键值：

- `NEWAPI_BASE_URL`
- `POSTGRES_DSN`
- `OWNER_HASH_SECRET`
- `TASK_PAYLOAD_ENCRYPTION_KEY`

3. 执行 migration：

```bash
set -a
source /tmp/banana-async-gateway.env
set +a

go run ./cmd/banana-async-migrate up
```

`banana-async-migrate` 支持 `up | down | version`：

- `up` 执行所有未应用的 migration；成功后输出 `banana-async-migrate ... migrate up complete`，没有新 migration 时输出 `no change`
- `down` 回滚一个版本；成功后输出 `banana-async-migrate ... migrate down complete`
- `version` 输出 `version=<n> dirty=<bool>`；从未执行过 migration 时输出 `version=none dirty=false`

4. 启动服务：

```bash
set -a
source /tmp/banana-async-gateway.env
set +a

go run ./cmd/banana-async-gateway
```

## 同机自动配对

New API 和网关使用同一个 Docker 主机时，把 [自动配对配置](deploy/compose.task-auth.yaml) 与原 Compose 合并。服务名为 `new-api` 和 `gateway`，保留原来的环境变量、网络、数据库和 New API 健康检查。Dokploy 使用单份 YAML 时将新增字段合入同名服务，顶层保留命名卷。不要重复写入同一服务或覆盖已有依赖。New API 使用带 `/bin/sh`、coreutils 和 `/new-api` 的官方运行时布局。网关使用镜像内的 banana 用户（组 10001）。

```bash
docker compose -f compose.yaml -f deploy/compose.task-auth.yaml up -d
```

New API 首次启动在专用卷原子创建 32 字节随机密钥，进程内注入 `NEWAPI_TASK_SECRET`。网关只读挂载，在启动时自动启用任务授权。两端均不用手填变量。保留该卷，勿共享给其他服务。缺失、损坏或冲突时检查卷及权限，恢复同一份密钥后再启动。已有手工配对的集群应沿用旧配置，避免混用两套密钥。

## 环境变量

- `LISTEN_ADDR`
  默认 `:8080`
- `NEWAPI_BASE_URL`
  必填。普通任务沿用原路径、查询、请求体和用户授权。启用受管任务时须指向可信的 NewAPI 根地址，经 HTTPS 或受保护的内部网络连接。
- `NEWAPI_TASK_SECRET`
  分机部署使用。两端注入同一独立高熵密钥（至少 32 字符）即自动开启，禁止复用归属或载荷加密密钥。缺少共享卷和密钥时保留旧版普通 Key 模式。已配对后，服务失联时不回退为普通凭据。
- `MANAGED_TASKS_ENABLED`
  旧部署可显式覆盖自动判断。`false` 关闭授权，`true` 要求存在可用密钥。新部署省略该项。开启后，两种图片提交和所有查询均在读取缓存前检查身份。
- `POSTGRES_DSN`
  必填；A3 自己的 PostgreSQL
- `OWNER_HASH_SECRET`
  必填；用于从用户 API Key 派生 `owner_hash`
- `TASK_PAYLOAD_ENCRYPTION_KEY`
  必填；Base64 编码后的 `32` 字节密钥
- `POSTGRES_MAX_OPEN_CONNS`
  默认 `20`
- `POSTGRES_MAX_IDLE_CONNS`
  默认 `10`；在 `pgxpool` 下映射为预热连接下限
- `MAX_INFLIGHT_TASKS`
  默认 `32`；worker 数量
- `MAX_QUEUE_SIZE`
  默认 `256`
- `TASK_POLL_RETRY_AFTER_SEC`
  默认 `3`；用于 pending 任务响应头、排空响应的 `Retry-After`，以及批量轮询的建议间隔
- `TASK_POLL_REFILL_SEC`
  默认 `1`；查询限流令牌桶的 refill 间隔（秒），控制稳态生成速率（默认 1 QPS）
- `TASK_POLL_BURST`
  默认 `10`；控制同一个轮询 key 在单个 refill 周期内允许的突发查询次数
- `NEWAPI_REQUEST_TIMEOUT_MS`
  默认 `1200000`（20 分钟）
- `SHUTDOWN_GRACE_PERIOD_SEC`
  默认 `30`

当前内置但未开放为环境变量的运行参数：

- 恢复扫描 stale threshold：`5m`，单次扫描上限：`1000`
- 清理 batch size：`100`，清理间隔：`60s`
- 任务保留期：`72h`（只清理终态任务）
- task payload TTL：`6h`（任务已结束或已派发后才按该 TTL 清理）
- worker 心跳间隔：`15s`

## 任务生命周期

异步任务状态机：

```text
accepted -> queued -> running -> succeeded / failed / uncertain
```

- `accepted`：请求已校验并持久化，尚未入队
- `queued`：已入内存队列，等待 worker 领取
- `running`：worker 正在转发到 `NewAPI`，转发期间每 `15s` 更新心跳
- `succeeded`：上游返回成功，结果摘要已保存
- `failed`：上游返回失败或发生本地错误（超时、鉴权失败、余额不足等）
- `uncertain`：请求已派发到上游后连接中断，或停机宽限期耗尽，结果不确定

服务启动时扫描一次，此后每分钟复查，每轮最多 `1000` 条。受理、排队记录超过 `5m` 未更新，或运行任务的心跳超过 `5m`，才允许恢复。出队后临时读库失败的任务会被后续扫描找回。当前内存队列中仍在等待的任务不重复占位。

多实例并发恢复时按任务快照有条件地接手。心跳、派发、执行者或终态变化时放弃旧快照。原提交端只能清理尚未被接手或派发的任务，清理写入确认后才能撤销对应授权。处理进程用独立实例标识更新心跳、记录派发及保存结果。停机超时只标记本实例仍在运行的已派发订单。

停机开始时，两个提交入口立即返回 `503 service_draining` 和 `Retry-After`，随后网关等待恢复扫描退出和在途任务完成。宽限期耗尽后，批量更新和回传共用额外的 5 秒。网关仅对本次写成 `uncertain` 的受管订单并发回传 `uncertain / transport_unknown`，不会撤销授权或重发生成。回传失败记录 `managed_task_report_unavailable`，按任务号核对。恢复扫描跳过终态，不会补传历史漏单。

持久化受理时若数据库提交回执丢失，网关尝试按原任务号清理。清理无法确认时，普通任务和受管任务均返回带原任务号的 `503 admission_unknown`，调用方只查询原任务。

- `accepted / queued` 任务重新入队前，受管订单需按原任务 ID 确认可派发
- `running` 且心跳过期：已派发到上游的标记为 `uncertain`，否则重新入队
- 未派发且 payload 缺失的任务标记为 `failed`（`recovery_payload_missing`）。已有派发意图的记录即使载荷缺失也标为 `uncertain`。
- 控制接口只有 `403` 且结构化错误码为 `grant_denied` 才表示明确拒绝。签名失败、无业务错误码的代理拒绝、数据库故障、限流或服务失联时，受管单保留至后续复查，普通单继续按原归属恢复。
- 当前 Key 的查询和新任务登记收到 `403 managed_key_expired` 时，仅向持有人返回 `401 managed_key_expired` 与续期核验说明，禁止读取内容或登记任务。该错误不能撤销已受理的任务。
- 每轮按创建时间和任务号排序。首批已满且有暂缓核权的任务时，按其数量从首批末尾补查普通单和已派发单，每轮最多处理 1,000 条。补查不会把未派发的受管单交给普通路径。
- 恢复时先预留队列位置。队列满时保留已受理的任务，下一轮再接手。新提交仍返回 `503 queue_full`。

### 受管图片任务

普通 Key 保留现有 `owner_hash` 和留存期。受管任务使用独立的 `parent:` 归属空间，从 NewAPI 确认的 Token ID 派生，换钥后历史仍由原稳定身份读取。验证失败时不读缓存。网关不从密钥格式推断账号类型。

控制接口异常时，可按 `managed_task_control_unavailable` 查看操作、失败阶段、HTTP 状态和错误类别。`status=0` 表示未收到 HTTP 响应。日志不包含密钥或响应正文。

上游返回 HTTP 200 且能确认安全拦截或无图时，任务记为 `failed`，优先保留上游的文本说明。受管任务收到截断、格式错误或无法识别的响应时仍记为 `uncertain`。

1. 经签名的 `POST /api/internal/parent-task` 登记原任务、请求摘要、模型及过期时间。NewAPI 端用独立的 `NEWAPI_TASK_RATE_LIMIT` 按来源 IP 限流，默认每秒 512 次。主库记录在途限制，排队不扣款。网关持久化后按原号确认受理，确认响应丢失仅查该单。已确认入队失败时撤销授权，网关无法回调时由主库在六小时载荷窗口内到期释放未派发限制。
2. 派发前必须成功写入唯一派发意图。受管任务只持久化专用占位授权，原用户 Key 不再参加转发。NewAPI 复核服务签名和请求摘要，在预扣事务中一次消费原授权。普通暂停或换钥不取消已正式受理的单。预扣失败时禁止请求供应商。对于带 `X-Banana-Result: rejected` 的 402 或 409 响应，网关通过签名控制接口确认原授权可撤销。确认成功才记录余额不足或授权条件变化，无法确认时保留未决状态。
3. 上游是否已受理无法判断时只核对原单，不能凭超时释放资金或再发生成。终态写成后仅同步结果枚举及脱敏原因，状态服务失联时重试一次。回写仍失败记 `managed_task_report_unavailable`，管理端只展示可证实的消费记录。
4. 启用前确认所有网关和 NewAPI 副本都支持上述合同，保护专用控制入口并核对时钟差不超过 30 秒。暂停新受管业务后继续保留受理、查单与结算服务，不能把存量受管任务交给旧网关重发。关闭本地开关不会把受管归属转换为普通 Key。

## HTTP 接口

所有查询接口都要求 `Authorization: Bearer <newapi-user-api-key>`。启用受管支持后先核对当前身份，随后按归属隔离数据。

### 提交 Gemini 异步任务

```text
POST /v1beta/models/{model}:generateContent?output=url
```

- `model` 来自路径，必须非空且不含 `/`
- `output` 必须能解析为 `url`：来自 query 的 `output=url`，或 body 顶层 `output`、`generationConfig.imageConfig.output`（兼容 `generation_config.image_config` 写法）
- `Content-Encoding` 支持 `identity` / `gzip` / `br`，解压后 body 最大 `2 MiB`
- 参考图使用 `inlineData.data`，必须是绝对 `http/https` URL，最多 `8` 张，每张不超过 `4096` 字符
- 校验失败时返回 400/401/413 等错误；缺少或无效 API Key 返回 401 `missing_api_key`

受理成功后返回 202：

```json
{
  "id": "img_xxx",
  "object": "image.task",
  "model": "gemini-3-pro-image-preview",
  "created_at": 1773964800,
  "status": "accepted",
  "polling_url": "/v1/tasks/img_xxx"
}
```

异常响应：

- 本地队列满：503 `queue_full`，带 `Retry-After`
- 优雅停机排空期间：503 `service_draining`，带 `Retry-After`
- 持久化失败：500 `persist_failed`

### 提交 OpenAI 风格图像任务

```text
POST /v1/images/generations
```

- body 中 `model` 必填
- `response_format` 会被强制为 `url`；若显式提供了非 `url` 值，返回 400 `invalid_response_format`
- 参考图使用 `image` / `images` / `reference_images` 数组，必须是绝对 `http/https` URL，最多 `8` 张，每张不超过 `4096` 字符
- 编码与 body 大小限制同 Gemini 提交接口

受理成功同样返回 202，响应结构与 Gemini 提交接口一致；任务成功后，查询接口返回 `result` 而不是 `candidates`：

```json
{
  "id": "img_xxx",
  "object": "image.task",
  "model": "gpt-image-1",
  "created_at": 1773964800,
  "status": "succeeded",
  "finished_at": 1773964815,
  "result": {
    "created": 1773964800,
    "data": [
      {
        "url": "https://example.com/final.png"
      }
    ],
    "usage": {}
  }
}
```

### 单任务状态

```text
GET /v1/tasks/{id}
```

返回体顶层是异步任务资源：

```json
{
  "id": "img_xxx",
  "object": "image.task",
  "model": "gemini-3-pro-image-preview",
  "created_at": 1773964800,
  "status": "succeeded",
  "finished_at": 1773964815,
  "response_id": "resp_xxx",
  "model_version": "gemini-3-pro-image-preview-001",
  "usage_metadata": {},
  "candidates": [
    {
      "content": {
        "parts": [
          {
            "text": "生成的图片"
          },
          {
            "inlineData": {
              "mimeType": "image/png",
              "data": "https://example.com/final.png"
            }
          }
        ]
      },
      "finishReason": "STOP"
    }
  ]
}
```

说明：

- `finished_at`、`response_id`、`model_version`、`usage_metadata` 以及 `candidates` 里的 `text` 都是「有值才出现」的可选字段
- Gemini 协议成功时使用 `candidates`；OpenAI 图像协议成功时使用 `result`
- `failed / uncertain` 时返回 `error`（`code` + `message`），`uncertain` 额外带 `transport_uncertain: true`
- `accepted / queued / running` 状态会带 `Retry-After` 响应头
- 任务不存在返回 404 `not_found`；任务存在但不属于当前 API Key 返回 403 `forbidden`

### 批量状态查询

```text
POST /v1/tasks/batch-get
```

请求体：

```json
{
  "ids": ["img_a", "img_b", "img_c"]
}
```

约束：

- `ids` 必须是非空数组，单次最多 `100` 个任务 ID，请求体最大 `64 KiB`
- 重复 ID 不去重，`items` 严格按输入顺序返回（包括重复项）
- 只能查询当前 `Authorization` 对应 `owner_hash` 下的任务；不存在或不属于当前 owner 的任务统一返回 `not_found`，避免泄露任务存在性

响应示例：

```json
{
  "object": "batch.task.list",
  "items": [
    {
      "id": "img_a",
      "object": "image.task",
      "model": "gemini-3-pro-image-preview",
      "created_at": 1773964800,
      "status": "running"
    },
    {
      "id": "img_b",
      "object": "image.task",
      "model": "gemini-3-pro-image-preview",
      "created_at": 1773964801,
      "status": "succeeded",
      "candidates": [
        {
          "content": {
            "parts": [
              {
                "inlineData": {
                  "mimeType": "image/png",
                  "data": "https://example.com/final.png"
                }
              }
            ]
          },
          "finishReason": "STOP"
        }
      ]
    },
    {
      "id": "img_c",
      "object": "image.task",
      "status": "not_found",
      "error": {
        "code": "not_found",
        "message": "task not found"
      }
    }
  ],
  "next_poll_after_ms": 3000
}
```

说明：

- `items` 内每个任务使用与单任务 `GET /v1/tasks/{id}` 相同的返回风格
- `next_poll_after_ms` 是服务端建议的下一轮轮询间隔，等于 `TASK_POLL_RETRY_AFTER_SEC * 1000`
- 客户端应把多个 pending 任务对齐到统一节拍，每轮仅批量查询仍在进行中的任务，终态任务及时移出轮询集合

### 任务列表

```text
GET /v1/tasks?days=3&limit=20
```

参数：

- `days`：默认 `3`，最大 `3`，只返回该天数内创建的任务
- `limit`：默认 `20`，最大 `100`
- 分页游标 `before_created_at`（unix 秒）与 `before_id` 必须成对提供，非法组合返回 400 `invalid_pagination`

响应示例：

```json
{
  "object": "list",
  "days": 3,
  "items": [
    {
      "id": "img_xxx",
      "model": "gemini-3-pro-image-preview",
      "status": "succeeded",
      "created_at": 1773964800,
      "finished_at": 1773964815
    }
  ]
}
```

### 查询限流

单任务、列表、批量查询共用 token bucket 限流器，scope 为「owner + 客户端 IP + 任务/列表/批量指纹」：

- refill 间隔：`TASK_POLL_REFILL_SEC`（默认 `1` 秒，即 1 QPS）
- 突发上限：`TASK_POLL_BURST`
- 超限时返回 429 `rate_limited`，并带 `Retry-After`

**待办**　查询限流目前直接采信 `X-Forwarded-For` 首项或 `X-Real-IP`。示例 Nginx 会保留来访者提供的前缀，同一来源可能绕过限流。后续需明确可信代理范围、由入口覆盖来源头，直连时使用连接地址，并补充伪造转发头的回归测试。

### 常见错误码

| 错误码 | 出现场景 |
| --- | --- |
| `missing_api_key` | 缺少或无效 `Authorization`（401） |
| `invalid_json` / `invalid_model` / `output_must_be_url` / `invalid_response_format` | 请求体校验失败（400） |
| `request_too_large` | 解压后 body 超过 2 MiB，或批量查询 body 超过 64 KiB（413） |
| `queue_full` | 本地队列已满（503） |
| `admission_unknown` | 未确认提交清理，响应带原 `id` 和 `polling_url`（503）。先查询原任务，禁止自动重提 |
| `authorization_unavailable` | 暂时无法核对当前身份或授权（503）。已受理的任务保留至后续复查 |
| `grant_denied` | 任务授权过期、报价变化或超出已授权上限，未派发 |
| `service_draining` | 优雅停机排空期间收到提交请求（503） |
| `not_found` / `forbidden` | 单任务查询的 404 / 403 |
| `rate_limited` | 查询频率超过限流（429） |
| `auth_failed` / `insufficient_balance` / `upstream_rate_limited` / `invalid_request` / `upstream_error` | 上游 `NewAPI` 返回的非 200 结果，任务终态为 `failed` |
| `upstream_timeout` | 上游请求超时，任务终态为 `failed` |
| `upstream_transport_uncertain` | 请求已派发后连接中断，任务终态为 `uncertain` |
| `recovery_payload_missing` / `gateway_shutdown_uncertain` | 恢复扫描缺 payload / 停机宽限期耗尽，分别终态为 `failed` / `uncertain` |

## 本地恢复回归

使用隔离的 PostgreSQL 测试库，将 `GATEWAY_TEST_POSTGRES_DSN` 指向 `127.0.0.1` 并显式指定 `sslmode=disable`。执行 `go test ./internal/store -run TestRecoveryOwnershipPostgres -count=1`。测试在独立事务中建立临时 schema 并用两份仓库实例交错操作，验证旧实例无法抢派发、误清理、覆盖终态或在停机时影响其他实例，结束后回滚。未传测试库时跳过此项。请勿使用线上连接。

## Docker 构建

```bash
docker build -t banana-async-gateway .
```

镜像当前同时打包：

- `banana-async-gateway`
- `banana-async-migrate`
- `migrations/`

默认入口仍然是 `banana-async-gateway`，因此不会影响正常服务启动；如果需要
独立执行 migration，可以覆盖启动命令为 `banana-async-migrate up`。

## 烟测命令

### 自动烟测

两种自动化入口：

- `go run ./cmd/banana-async-smoke`
  适用于已经有运行中的本地 A3 gateway
- `./scripts/run_live_smoke.sh`
  适用于本机临时起一个 PostgreSQL + 本地 A3 gateway，然后对真实 `NewAPI` 发起一次完整异步调用
- `bash ./scripts/run_live_smoke_test.sh`
  适用于离线校验烟测脚本自身的就绪守卫逻辑，确保端口冲突或网关提前退出时不会误报成功

一键端到端烟测示例：

```bash
cd async-gateway

SMOKE_NEWAPI_BASE_URL="https://newapi.example.com" \
SMOKE_API_KEY="<newapi-user-api-key>" \
./scripts/run_live_smoke.sh
```

如果你要用完整请求体而不是默认 prompt，可以把 JSON 保存成文件，再透传给烟测：

```bash
cd async-gateway

SMOKE_NEWAPI_BASE_URL="https://newapi.example.com" \
SMOKE_API_KEY="<newapi-user-api-key>" \
SMOKE_BODY_FILE="/tmp/banana-request.json" \
./scripts/run_live_smoke.sh
```

`go run ./cmd/banana-async-smoke` 的环境变量：

- `SMOKE_API_KEY`
  必填
- `SMOKE_GATEWAY_BASE_URL`
  默认 `http://127.0.0.1:18080`
- `SMOKE_MODEL`
  默认 `gemini-3-pro-image-preview`
- `SMOKE_PROMPT`
  默认香蕉图片提示词
- `SMOKE_BODY_FILE`
  可选。若设置，则直接读取完整 JSON 请求体文件并提交；设置后会覆盖默认 `SMOKE_PROMPT`
- `SMOKE_TIMEOUT_SEC`
  默认 `600`
- `SMOKE_POLL_INTERVAL_SEC`
  默认 `10`

`run_live_smoke.sh` 的环境变量：

- `SMOKE_NEWAPI_BASE_URL`、`SMOKE_API_KEY`
  必填
- `SMOKE_GATEWAY_ADDR`
  默认 `127.0.0.1:18080`
- `SMOKE_PG_PORT`
  默认 `55432`
- `SMOKE_PG_USER` / `SMOKE_PG_PASSWORD` / `SMOKE_PG_DB`
  默认 `banana` / `banana` / `banana_async_gateway_smoke`
- `SMOKE_PG_CONTAINER_NAME`
  默认 `banana-async-smoke-pg-<随机后缀>`
- `SMOKE_GATEWAY_LOG_FILE`
  默认 `/tmp/banana-async-gateway-smoke.log`
- `SMOKE_MODEL` / `SMOKE_PROMPT` / `SMOKE_BODY_FILE` / `SMOKE_TIMEOUT_SEC` / `SMOKE_POLL_INTERVAL_SEC`
  与 Go 烟测工具同名变量，会被透传；脚本内默认轮询间隔为 `3`
- `OWNER_HASH_SECRET` / `TASK_PAYLOAD_ENCRYPTION_KEY`
  烟测网关的密钥，脚本内有默认值
- `MAX_INFLIGHT_TASKS` / `MAX_QUEUE_SIZE` / `TASK_POLL_RETRY_AFTER_SEC`
  烟测网关的运行参数，脚本内默认 `2` / `16` / `3`

`run_live_smoke.sh` 流程：

- 临时启动 `postgres:16-alpine`
- 自动执行 migration
- 自动启动本地 `banana-async-gateway`
- 就绪阶段会校验新启动的 gateway 进程仍存活，避免误探测到占用同端口的旧服务
- 提交一条 gzip JSON 异步请求
- 轮询 `GET /v1/tasks/{id}`
- 验证 `GET /v1/tasks`
- 校验 `/v1/tasks/{id}` 里的 `inlineData.data` 确实是 `http/https` 图片 URL，而不是 base64 或其他伪 URL

本地离线回归命令：

```bash
cd async-gateway

bash -n scripts/run_live_smoke.sh scripts/run_live_smoke_lib.sh scripts/run_live_smoke_test.sh
bash scripts/run_live_smoke_test.sh
go test ./cmd/banana-async-smoke ./internal/smoketest -count=1
```

### 压测脚本

`run_xinbao_async_pressure_test.sh` 会对真实网关提交 `COUNT` 个并发图像任务并轮询到终态：

```bash
cd async-gateway

BASE_URL="https://async.example.com" \
XINBAO_API_KEY="<newapi-user-api-key>" \
./scripts/run_xinbao_async_pressure_test.sh
```

环境变量：

- `XINBAO_API_KEY`
  必填
- `BASE_URL`
  显式指定获准压测的网关地址。省略时使用脚本内置的线上地址。
- `MODEL`
  默认 `gemini-3-pro-image-preview`
- `COUNT`
  默认 `20`
- `POLL_INTERVAL_SECONDS`
  默认 `3`
- `TIMEOUT_SECONDS`
  默认 `240`
- `RUN_ID`
  默认当前 UTC 时间戳
- `OUT_DIR`
  默认 `/tmp/xinbao-async-pressure-${RUN_ID}`

说明：

- 依赖 `curl` 和 `jq`
- 每个任务会生成 `task-<编号>/` 目录，保存提交、轮询与最终 meta 文件
- 结束后在 `OUT_DIR` 汇总输出 `summary.json` 与 `summary.txt`
- 配套守卫测试：

```bash
bash scripts/run_xinbao_async_pressure_test_test.sh
```

### CI 说明

仓库内 `.github/workflows/async-gateway-ci.yml` 在 `async-gateway/**` 或该 workflow 本身发生变更时自动运行：

- smoke shell 语法检查
- smoke shell 回归测试
- `banana-async-smoke` 与 `internal/smoketest` 的 Go 测试
- `async-gateway` 全量 `go test ./...`

压测脚本及其守卫测试当前未纳入 CI，只在本地运行。

## GHCR 镜像发布

仓库根目录的 `.github/workflows/async-gateway-ghcr.yml` 会把 `async-gateway` 的
Docker 镜像发布到 GHCR。

触发规则：

- `push` 到 `main` 时自动构建并推送
- 推送 `v*` tag 时自动构建并推送正式版本
- 支持在 GitHub Actions 页面手动 `workflow_dispatch`

镜像名固定为：

```text
ghcr.io/<owner>/banana-async-gateway
```

标签规则：

- `main` 分支推送：
  - `main`
  - `sha-<shortsha>`
- `v1.2.3` 这类 tag 推送：
  - `v1.2.3`
  - `1.2.3`
  - `1.2`
  - `1`
  - `latest`

权限说明：

- workflow 使用仓库默认 `GITHUB_TOKEN` 登录 GHCR
- 需要仓库 Actions 具备包写入权限；若组织策略收紧，请确认
  `packages: write` 已允许

镜像使用建议：

- 开发 / 自测环境优先使用 `main`
  - 适合跟随 `main` 主线最新代码验证
- 灰度 / 回归环境优先使用 `sha-<shortsha>`
  - 适合锁定单次构建产物，便于追踪和回滚
- 正式环境优先使用 `v1.2.3` 这类显式版本 tag
  - 只有推送 `v*` tag 时才会刷新 `latest`
- 不要把 `latest` 视为“最新主线”
  - 在当前 workflow 里，`latest` 表示最近一次正式打 tag 的版本，不等于当前 `main`

当前镜像架构：

- 与现有 `Dockerfile` 保持一致，默认发布 `linux/amd64`

拉取示例：

```bash
docker pull ghcr.io/<owner>/banana-async-gateway:main
docker pull ghcr.io/<owner>/banana-async-gateway:v1.2.3
```

## Zeabur 独立 Migration 任务

针对 Zeabur 首次上线，推荐使用“同一镜像 + 临时 migration 服务”的模式。

首次部署步骤：

1. 先准备 PostgreSQL，以及正式服务要用的全部环境变量
2. 新建一个临时 migration 服务，镜像使用：
   `ghcr.io/<owner>/banana-async-gateway:<tag>`
3. 启动命令覆盖为：
   `banana-async-migrate up`
4. 等待日志出现以下任一结果：
   - `banana-async-migrate ... migrate up complete`
   - `banana-async-migrate ... no change`
5. migration 成功后删除这个临时服务
6. 再部署正常版 `banana-async-gateway` 服务

注意事项：

- migration 服务不需要暴露端口
- migration 服务与正式服务必须使用同一个 `POSTGRES_DSN`
- 如果 `POSTGRES_DSN` 指向了错误数据库，migration 虽然能执行，但正式服务仍会查不到预期数据
- 后续版本如果没有新增 migration，可以直接升级正式服务
- 后续版本如果新增 migration，先跑一次临时 migration 服务，再升级正式服务
- 需要核对当前 migration 版本时，可临时运行 `banana-async-migrate version`

## 手动端到端验证

前提：

- PostgreSQL、`NewAPI`、根目录 `gemini-worker-go`、A3 gateway 已启动
- A3 base URL 指向 `async-gateway`

1. 提交 gzip JSON 异步任务：

```bash
cat >/tmp/a3-request.json <<'JSON'
{
  "contents": [
    {
      "parts": [
        {
          "text": "draw a yellow banana with studio lighting"
        }
      ]
    }
  ]
}
JSON

gzip -c /tmp/a3-request.json >/tmp/a3-request.json.gz

curl -sS \
  -X POST "http://127.0.0.1:8080/v1beta/models/gemini-3-pro-image-preview:generateContent?output=url" \
  -H "Authorization: Bearer <newapi-user-api-key>" \
  -H "Content-Type: application/json" \
  -H "Content-Encoding: gzip" \
  --data-binary @/tmp/a3-request.json.gz
```

2. 轮询状态：

```bash
curl -sS \
  -H "Authorization: Bearer <newapi-user-api-key>" \
  "http://127.0.0.1:8080/v1/tasks/<task_id>"
```

3. 查看最近 3 天任务：

```bash
curl -sS \
  -H "Authorization: Bearer <newapi-user-api-key>" \
  "http://127.0.0.1:8080/v1/tasks?days=3&limit=20"
```

4. 恢复验证：

- 在任务处于 `accepted / queued / running` 时重启 A3 gateway
- 重启后继续轮询同一个 `task_id`
- 确认任务没有丢失，且 `uncertain / recovery_payload_missing` 等边界状态可见
