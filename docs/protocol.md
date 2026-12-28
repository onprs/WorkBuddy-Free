# 协议设计与实测边界

## 接口契约矩阵

| 下游入口 | 当前行为 | 限制说明 |
|---|---|---|
| `GET /health` | 管理端健康、版本与运行摘要（含各状态账号计数、`in_flight`、`log_dropped`） | 位于管理端监听端口，无需模型 API Key；另有鉴权版 `GET /admin/api/metrics` |
| `GET /v1/models` | 按 API Key 隔离范围合并可用账号的真实模型目录、能力元数据，应用禁用规则、下线模型过滤与别名 | 无缓存且所有账号获取失败时返回 502/503 |
| `POST /v1/chat/completions` | OpenAI Chat JSON、图片（`image_url` base64 / HTTP(S)）、SSE 逐帧转发、非流聚合、并行 Tool Calling、首响应前跨号重试与真实 usage | 拒绝音频/文件等非图片多模态；对象形式强制 `tool_choice` 默认拒返 400（可配降级为 `"required"`） |
| `POST /v1/responses` | 文本与 `input_image` 输入、指令、function tools、工具回传及 Responses SSE；可选兼容模式与 `reasoning` 输出 | 拒绝音频/文件、`store=true`、`background=true`、`previous_response_id` 等语义破坏特性 |
| `POST /v1/messages` | Anthropic 文本与 `image` 输入、Tool Use / Result 与 Anthropic SSE；可选兼容模式与无签名 `thinking` 映射 | 兼容模式下忽略非关键 `anthropic-beta` / `cache_control` / `metadata`，仍拒绝 `computer-use` / `document` 等不支持能力 |
| `POST /v1/messages/count_tokens` | 返回 `501` | 上游缺少对应计费/计数端点，不估算 token |

模型 API 端点（`/v1/*`）要求 `Authorization: Bearer` 或 `x-api-key` 鉴权。管理端点与模型 API 端口独立配置。

## 区域配置

| 区域 | 上游 Base URL | OAuth `platform` | 状态 |
|---|---|---|---|
| 中国 `cn` | `https://copilot.tencent.com` | `CLI` | 已完成真实 OAuth、目录与 Chat/Tool 多轮实测 |
| 国际 `intl` | `https://www.workbuddy.ai` | `workbuddy-ai` | 已完成真实 OAuth、目录与 Chat 非流/SSE 实测 |

导入凭据时通过显式 `region`/`edition` 字段、域名映射或请求默认区域确定归属，无法识别区域时拒绝导入。两个区域维护独立的 Host、OAuth platform 与客户端请求头；Chat 请求不附带 refresh token，上游 Base URL 仅由服务端配置决定。

## OAuth 授权与刷新

- **发起授权**：`POST /v2/plugin/auth/state?platform=<platform>`，JSON 体为 `{}`，返回 `state` 与 `authUrl`（`cn` 附加 `version` 参数，并支持按需附加 `force_login=true` 清除网页端既有登录态）。OAuth 会话连同独立 `cookiejar` 仅存于内存（并发上限 64 个，过期时间 `cn` / `intl` 均为 15 分钟）。
- **轮询换票**：`GET /v2/plugin/auth/token?state=<state>` 与 `GET /v2/plugin/login/account?state=<state>`（`Authorization: Bearer <accessToken>`，补充携带 `X-Domain`、中国区 `Origin`/`Referer` 与 `X-User-Id`）。业务码 `11217` 映射为等待授权（`pending`）；当 `auth/token` 已返回可用 `accessToken` 且其 JWT 包含 `sub` 等账号声明时，若 `login/account` 返回 `12151` 或暂不可用，直接回退使用 JWT 声明构造凭据，提取 `accessToken`、`refreshToken`、`expiresIn`（按相对秒计算过期时间）、`domain` 及 `uid`/`enterpriseId`/`nickname`，并支持管理端先预览确认后再持久化或取消丢弃。
- **凭据刷新**：`POST /v2/plugin/auth/token/refresh`，JSON `{}`，携带 `X-Refresh-Token`、`X-Auth-Refresh-Source: plugin` 等区域头。同账号刷新采用单飞控制，成功返回非空 `accessToken` 时更新凭据并按需轮换 `refreshToken`。

## 模型目录

- **上游端点**：优先请求 `GET /v3/config`，除 `401` / `403` / `429` 外的失败均回退至 `GET /v2/enterprises/personal/models`。若响应包含 `agents` 中的 `cli` 项，则按其列表筛选可用模型 ID。
- **缓存策略**：目录缓存按账号与 Access Token 摘要隔离，正常 TTL 5 分钟，软过期窗口 1 小时；上游出现 5xx 或网络错误且存在可用缓存时，返回旧缓存并附带响应头 `X-Model-Catalog-Stale: true`。
- **输出字段**：`/v1/models` 合并各账号目录并应用启用规则与别名，仅输出上游提供的 `id`、`name`、`max_input_tokens` 与 `max_output_tokens`。

## Chat 请求规范化与区域头

入站 `POST /v1/chat/completions` 请求体上限 8 MiB，校验单一 JSON 对象、非空 `model` 与 `messages`、`stream`（兼容 `null`）、`n=1`、合法角色（`system`/`developer`/`user`/`assistant`/`tool`）及纯文本内容。

发往上游 `/v2/chat/completions` 前，三个协议入口（Chat Completions、Responses、Anthropic Messages）统一经过以下正文规范化：

- **流式控制**：固定设置 `stream: true`（上游拒绝非流式并返回 `11101`），由网关按客户端需求透传 SSE 或本地聚合；缺失或为 `null` 的 `stream_options` 补充 `{"include_usage":true}`。
- **角色与首条消息**：全部 `developer` 转为 `system`；若首条消息角色非 `system`，优先将后续首条 `system` 提升至首位，否则注入默认 `system`（`You are a helpful assistant.`）；连续前导纯文本 `system` 合并为单条消息。
- **内容与工具序列**：纯文本内容块数组合并为字符串；`assistant` 与 `tool` 缺失或为 `null` 的 `content` 归一为 `""`；删除空或 `null` 的 `tool_calls` 与 `reasoning_content`；合并相邻同轮并行 `tool_calls` 的 `assistant` 消息（含 Responses 并行 `function_call` 转换结果）。
- **输出预算与可选字段**：无 `max_tokens` 时将 `max_completion_tokens` 转为 `max_tokens`，若客户端未指定且目录提供了 `maxOutputTokens` 则自动补入；移除顶层常见 `null` 字段、`tools` 为空时关联的 `tool_choice`/`parallel_tool_calls` 以及无效 `reasoning_effort`（`""` / `"off"` / `"none"` / `null`）；对象形式强制 `tool_choice`（如 `{"type":"function",...}`）返回 `400 unsupported_feature`。

出站请求头按区域分离：

- **中国区（`cn`）**：gzip 压缩 JSON 正文并设置 `Content-Encoding: gzip`，携带 Linux CodeBuddy CLI `2.191.3` 身份头（`User-Agent`、`X-Client-*`、`X-IDE-*`、`X-Agent-*`、`X-Codebuddy-Request`、`X-Private-Data`、`X-Requested-With`、`x-stainless-*`）、会话三联头与链路追踪头（`X-Trace-ID`、`traceparent`、`b3`、`X-B3-*`），企业账号附带 `X-Tenant-Id`。
- **国际区（`intl`）**：发送未压缩 JSON，携带 `CLI/2.143.1 CodeBuddy/2.143.1`、`X-Client-ID`、`X-Client-Version`、`Origin`/`Referer`、会话追踪头及缺省标记（`X-No-*`）。按 `WG_INTL_DEVICE_TOKEN` → `WG_INTL_DEVICE_TOKEN_FILE`（支持热读取，单文件或按 UID 目录）→ 凭据 `device_token`/`deviceToken` 的顺序读取 `X-Device-Token`（要求单行可见 ASCII，上限 131072 字节），有值时附加该头，无值时省略。
- **会话 ID 派生**：基于请求头 `X-Session-ID`（或 `X-Conversation-ID`，上限 256 字节）与内部账号 ID 生成确定性 UUID 作为 `X-Conversation-ID`，未提供时每次请求生成随机 UUID；原始 `X-Session-ID` 不转发至上游。

## SSE 处理规则

- **帧解析**：单帧大小上限 4 MiB，非流式聚合累计上限 32 MiB；多行 `data:` 按 `\n` 拼接；使用 `json.Decoder` 循环解析同一行内连续的多个 JSON 对象；正确识别 CRLF、注释行、`[DONE]` 与上游 `error` / 非零 `code` 错误事件。
- **转发与聚合**：`stream=true` 时响应头设置 `text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`，逐帧 flush 并规范化（空字符串 `finish_reason` 转为 `null`，省略 `delta` 中的空值/空集合字段，去重 `[DONE]`）；`stream=false` 时按工具调用 `index` 顺序拼接 `id`、`function.name` 与 `function.arguments`，收集最后一条有效 `usage`（上游未返回时省略）。
- **错误时机**：响应头发出前出错返回结构化 JSON 错误；流开始输出后发生帧损坏、超限、读取中断或上游错误事件时，向客户端发送通用 SSE error 事件并终止流，不发送 `[DONE]`，也不在流已输出后重试。

## 额度摘要与每日签到

- **额度摘要**：`POST /billing/meter/get-user-resource-summary` 读取套餐剩余与总额度，统一归一化 `"credit"` 与 `"credits"` 单位并优先提取 `SubscriptionPackageName`；补充只读 `POST /v2/billing/meter/get-user-resource` 解析有效积分包的最早到期时间。
- **每日签到**：仅面向个人账号（排除 `enterpriseId` 非空的企业账号）。先调用 `POST /billing/meter/checkin-activity-status` 检测 `active` 与 `today_checked_in`，仅当活动开启且当日未签时调用 `POST /v2/billing/meter/daily-checkin`；准确区分 `429/10001`（处理中）、`10001` 瞬时失败与幂等已签到（`code=10001`/`code=0` 已签文案/`null`）。
- **调度策略**：按北京时间（UTC+8）固定主窗口（默认 `08:00–09:30`）内每号随机分配执行时刻，失败在次窗口（默认 `09:30–10:00`）最多重试 1 次；窗口外不自动补签，由控制台手动触发。签到或额度刷新确认可用余额大于零时，自动解除 `Exhausted` 状态。
- **成长福利维护（可选，中国区个人号）**：支持补偿检测与领取、已达标成长任务补领、连登里程碑兑换、猫猫领养/旅行、免费抽奖与轻量 `/v2/report` 活跃上报。

## 工具调用与错误映射

网关原生透传 `tools`、`tool_choice`、`parallel_tool_calls`、`choices[].delta.tool_calls` 与 `finish_reason=tool_calls`，由调用方在本地执行工具并将结果通过下一轮对话消息提交。

错误映射规则：

- `400` 格式校验失败 / 不支持能力：`invalid_chat_request` / `unsupported_feature`（`count_tokens` 返回 `501`）
- `401` 鉴权失败：`authentication_error`（缺失、无效或已禁用 API Key）
- `503` 无可用凭据：`no_available_account`
- `404` 模型不可用：`model_not_found`
- `429` 并发或冷却限制：`concurrency_limit` / `account_cooling`
- 上游业务码映射（同时兼容数字与字符串编码）：
  - `400/11128` → `502 upstream_channel_verification`
  - `400/11115` → `400 context_length_exceeded`
  - `400/11135` → `400 invalid_image_data`
  - `400/11158` → `400 upstream_model_not_in_plan`（写入 `(account_id, model)` 负缓存并当次跨号重试）
  - `400/11166` → `400 upstream_model_offline`（写入 `(account_id, model)` 负缓存并当次跨号重试；全池报 11166 时 `/v1/models` 自动过滤）
  - `403/11140` → `502 upstream_account_restricted`（标记账号状态为 `Invalid`）
  - 其余 `401`/`403` → `502 upstream_unauthorized`；`402` → `429 upstream_quota_exhausted`；`429` → `429 upstream_rate_limited`；`503` → `503 upstream_unavailable`（保留 `Retry-After` 响应头）。

## 实测记录与已知限制

- **中国区实测（2026-12-27 至 2026-12-28）**：完成真实 OAuth 授权、`/v1/models` 目录读取（20 个模型）、`qwen4-max` 非流式与 SSE 对话（真实 usage `27/12/39`，9 个 data 帧与单个 `[DONE]`）、`tool_choice:"required"` 工具调用及工具结果多轮回传。实测发现强制函数对象 `tool_choice` 返回上游 `11101`，`hy4std` 在 `max_tokens=16` 下以 `length` 结束且正文为空。2026-12-28 完成个人账号每日签到实测：`POST /billing/meter/checkin-activity-status` 与 `POST /v2/billing/meter/daily-checkin` 均返回 HTTP 200（`+100` 积分，`TotalCredits` 从 `599.75` 增至 `699.75`），重复签到返回 HTTP `400/10001`（`"今天已签到，请明天再来"`）。
- **国际区实测（2026-12-28）**：完成真实 OAuth 授权与 `/v1/models` 目录读取（32 个模型）。规范化首条 `system` 消息、修正 CLI 请求头及可选字段后，在无 `X-Device-Token` 环境下复测 `deepseek-v4.1-flash`、`auto`、`qwen4-max`、`glm-5.3` 非流式与 `deepseek-v4.1-flash` SSE 均返回 HTTP 200；全量探测 32 个目录模型未触发 `11128`（17 个 HTTP 200、12 个返回 `11158` 套餐限制、3 个返回 `11166` 模型已于 2026-12-03 下线）。同日完成国际区个人账号额度与签到实测：核实 `get-user-resource-summary` 同时出现 `"credit"` 与 `"credits"` 单位并已归一化兼容，`POST /v2/billing/meter/daily-checkin` 实测到账 `+25` 积分（`TotalCredits` 从 `349.83` 增至 `374.83`，并经 `/v2/billing/meter/get-user-resource` 读取最早到期时间 `2026-12-31 23:59:59`），重复签到返回 HTTP `400/10001`。
- **双区域多模态识图实测（2026-12-29）**：在国际区（`www.workbuddy.ai`）与中国区（`copilot.tencent.com`）均完成 `/v3/config` 能力字段解析与真实图片对照实测。两地目录均原生返回 `supportsImages`、`disabledMultimodal`、`supportsReasoning`、`supportsToolCall`；`deepseek-v4.1-flash`、`qwen4-max`、`glm-5.3`（及国际区 `auto`）对 PNG / JPEG / GIF base64、单消息多图 + `detail` 参数及公网 HTTPS PNG URL 均返回 HTTP 200 并准确识别纯红/纯蓝测试图与 GitHub Octocat 图标。两地对字符串简写 `image_url` 及 `input_audio` 均返回 `400/11101`，对损坏或不支持图片格式返回 `400/11135`。
- **待补充验证**：测试环境尚未获得真实桌面端 `X-Device-Token`，携带该请求头的国际区线上分支目前由单元测试与双区域 TLS Mock 覆盖（同时涵盖 SSE 粘帧、损坏帧、请求取消与并发刷新等异常场景），需在持有真实桌面端令牌的环境中进一步验证强制令牌渠道表现，以及更多模型跨区域兼容性。
