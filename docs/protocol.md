# 协议设计与验证边界

## Phase 1 实现矩阵

| 下游入口 | Phase 1 行为 | 未支持时行为 |
|---|---|---|
| `GET /health` | 管理端健康与版本状态；账号可为空 | N/A |
| `GET /v1/models` | 合并各活动账号真实目录；模型别名/启停、过期缓存、模型权限筛选 | 无目录时返回结构化错误；不提供硬编码模型 |
| `POST /v1/chat/completions` | OpenAI Chat JSON；SSE 逐事件、非流聚合；并行 Tool Calling；请求/账号超时、限流和 usage | 未支持的多模态和强制函数 tool_choice 明确报错 |
| `POST /v1/responses` | 文本 Responses、function tools、上下文工具回传和 Responses SSE | 上游不支持的参数、图像/内置工具等明确报错 |
| `POST /v1/messages` | Anthropic 文本消息、Tool Use/Result、Anthropic SSE | 未签名 thinking、beta 和非文本块明确报错 |
| `POST /v1/messages/count_tokens` | 不支持 | 501；禁止估算上游 token |

API 服务默认要求 API Key。`GET /health`不要求模型 key，但位于管理 listener；管理端口与模型端口独立配置。

## 区域 profile

| 区域 | 候选上游 base | OAuth platform | 证据级别 |
|---|---|---|---|
| 中国 `cn` | `https://copilot.tencent.com` | `CLI` | 多个参考源码观察；不是此项目真实账号验证 |
| 国际 `intl` | `https://www.workbuddy.ai` | `workbuddy-ai` | CangShui 固定提交的 profile；不是官方公开 OAuth API 文档 |

区域必须来自用户选择或可识别的 credential metadata。未知区域不静默把一个不兼容的 token 迁移到另一站点。每个 profile 配置独立 host、platform 和 UA；初始版本只采用简单请求头，不发送 refresh token 给 Chat、不伪造设备标识。上游验证成功前，base URL 仅可由测试配置切到 Mock Server；生产配置不得从用户模型请求字段指定任意目标 host。

## OAuth 形状

观察到的参考接口：

```http
POST /v2/plugin/auth/state?platform=CLI
Content-Type: application/json

{}
```

```json
{"code":0,"msg":"","data":{"state":"...","authUrl":"https://..."}}
```

用户在自己的浏览器打开 `authUrl` 完成授权；服务端不需要浏览器或扫码程序。之后：

```http
GET /v2/plugin/auth/token?state=<opaque-state>
GET /v2/plugin/login/account?state=<opaque-state>
Authorization: Bearer <accessToken>
```

参考代码观察到 pending 业务码 `11217`；成功 token 字段常见 `accessToken`、`refreshToken`、`expiresIn`、`refreshExpiresIn`、`domain`。`expiresIn`按相对秒处理。账号查询失败不应假造成功授权：可导入缺少 profile 的凭据，但模型调用身份是否充足要由上游响应确定。OAuth `state`/cookie jar 只保存在内存，超时清理，不写入日志/SQLite。

刷新参考形状：`POST /v2/plugin/auth/token/refresh`，JSON `{}`，Header `X-Refresh-Token` 和区域/账号信息；仅收到合法成功 envelope 与非空 access token 后更新。刷新请求单飞。不得在 log 或错误中输出完整 refresh token。

## 模型目录

观察到的目录端点：`GET /v3/config`，目录大体包含 `models[]`；部分代码还读取 `/v2/enterprises/personal/models`。只有被解析成功的有效项进入目录 cache。缓存以 region/account scope 隔离，短 TTL；刷新失败可读尚未过期的已验证缓存，并在响应中可选提供 `stale` 元信息。首次读取失败无缓存返回 502/503，不 fallback 静态名单。

OpenAI `GET /v1/models` 输出只包含上游实际提供的模型 ID 和实际识别的字段；未得到上下文长度/能力时省略，不填虚构上限。

## Chat 请求

请求必须为 JSON object，`model` 非空，`messages` 非空 array，`stream` 为可选 bool（兼容 `null` 作为 `false`）。支持的消息字段与限制由 handler 校验；保证常见文本消息、`system`/`developer`/`user`/`assistant` 和工具结果 `tool` 角色，工具声明和 assistant `tool_calls` 保留原结构。未知媒体类型、非文本多模态块或无法保真字段显式拒绝，不静默丢弃。

发往上游 `/v2/chat/completions` 前，网关对三个协议入口（Chat Completions、Responses、Anthropic Messages）的统一出站正文做如下规范化：

- 顶层固定设置 `stream: true`（上游拒绝非流式，返回 `11101`），由网关按客户端意图流式透传或本地聚合；缺失或为 `null` 的 `stream_options` 补 `{"include_usage":true}`，保留显式 `false`。
- 角色与首条消息归一化：全部 `developer` 归一为 `system`；若首条消息不是 `system`，优先将后续首条 `system` 提升至首位，否则注入中立保底 `system`（`You are a helpful assistant.`）；连续前导纯文本 `system` 合并为单条 `system`。上游（尤其国际站）校验首条消息必须为 `system`，否则返回 HTTP 400 / `11128`。
- 消息内容与工具序列规范化：纯文本内容块数组合并为字符串；`assistant` 缺失或为 `null` 的 `content` 归一为 `""`，删除空或 `null` 的 `tool_calls` 与 `reasoning_content`；合并相邻同轮并行 `tool_calls` `assistant` 消息（包括 Responses 并行 `function_call` 转换结果）。
- 输出预算与可选字段规范化：`max_completion_tokens` 在无 `max_tokens` 时转为 `max_tokens`；客户端未声明输出预算且模型目录提供 `maxOutputTokens` 时补入该上限（不覆盖显式值，未知模型不猜测）；清理 `tools` 为空/null 时多余的 `tool_choice`/`parallel_tool_calls`，忽略为 `null` 的 `tool_choice` 及常见顶层 `null` 字段；清理无效 `reasoning_effort`（`""`/`"off"`/`"none"`/`null`），不主动注入思考档位。

出站请求头按区域分离：

- 中国区（`cn`）Chat 对齐已观察的 Linux CodeBuddy CLI 2.191.3 请求格式：gzip 压缩 JSON 正文并设置 `Content-Encoding: gzip`，携带 CLI 身份头（`User-Agent`、`X-Client-*`、`X-IDE-*`、`X-Agent-*`、`X-Codebuddy-Request`、`X-Private-Data`、`X-Requested-With`、`x-stainless-*`）、会话三联头（`X-Conversation-ID`、`X-Conversation-Request-ID`、`X-Conversation-Message-ID`）与追踪头（`X-Request-ID`、`X-Root-Request-ID`、`X-Trace-ID`、`traceparent`、`b3`、`X-B3-*`），企业账号同步发送 `X-Tenant-Id`，不发送 `Origin`/`Referer`/`X-Refresh-Token`/`X-Device-Token`/`X-No-*`。
- 国际区（`intl`）Chat 使用 CLI 会话请求头（`CLI/2.143.1 CodeBuddy/2.143.1`、`X-Client-ID`、`X-Client-Version`、`Origin`/`Referer`、`X-Requested-With`、会话与追踪头、缺省字段 `X-No-*` 标记），发送未压缩 JSON，不混用 `/v3/config` 目录的桌面端 UA，也不发送 `X-Refresh-Token`。国际站 Chat 受 T-Sec TuringShield 渠道校验；网关按 `WG_INTL_DEVICE_TOKEN` → `WG_INTL_DEVICE_TOKEN_FILE`（热读，支持单文件或按 UID 目录）→ 凭据 `device_token`/`deviceToken` 的顺序解析用户合法提供的真实 `X-Device-Token`，有值时附加该头。令牌必须为单行可见 ASCII、上限 131072 字节；未提供，或按 UID 目录未匹配同账号文件且凭据也无令牌时省略该头（按 UID 目录不会读取其他账号或 `default` 文件），网关不生成或伪造设备令牌。
- 两个区域均支持根据 `X-Session-ID`（或 `X-Conversation-ID`）与账号 ID 派生稳定的 `X-Conversation-ID` UUID；缺省时每次请求生成独立 UUID。原始 `X-Session-ID` 不转发给上游。以上请求头与正文约定基于第三方开源实现及实抓记录整理，不构成上游官方公开 API 契约。

## SSE

SSE parser 识别 data 行、空事件分隔、CRLF、`[DONE]`、上游 `error` envelope、EOF 与读取错误。event 注释/ID/未知字段不会变成模型正文。遇到多行 data 时按 SSE 规则以 `\n` 合并，不能把 JSON 内字符串中的括号当帧边界。粘在同一行的多个 JSON 只有在 JSON decoder 连续读到多个完整顶层对象时才可拆，不能靠大括号字符串扫描。

- `stream=true`：响应头为 `text/event-stream`、`Cache-Control: no-cache`、`X-Accel-Buffering: no`。每帧读出后立即 flush；取消 context 后停止读取 upstream；不聚合整个正文。
- `stream=false`：逐帧收集文本、reasoning_content、tool call fragments 和最后实际 usage。tool calls 用上游 `index` 组装，arguments 按顺序拼接。没有真实 usage 则省略 usage，不估算。
- 上游错误发生于响应头前时，映射为 OpenAI error JSON 与适当 HTTP 状态；流开始后转为 SSE error event，并且不输出成功结束符 `[DONE]`。
- `[DONE]` 是上游终止标志，需传给流客户端一次；重复结束帧不得重复发送。流式发送之后不重试，避免重复计费或重复执行工具。
- 单行或完整 SSE 事件超过 4 MiB、JSON 帧损坏或上游读取失败时，发送通用 SSE error 并终止，不发送 `[DONE]`；客户端取消时停止读上游。不输出上游正文到日志。上游空字符串的 `finish_reason` 在转发前规范为 `null`，delta 中的 null/空字符串/空数组/空对象字段会省略；其他字段保持 JSON 语义。

## 工具调用与多轮

Tool Calling 依靠 Chat 原生字段：`tools`、`tool_choice`、`parallel_tool_calls`、`choices[].delta.tool_calls`、`finish_reason=tool_calls`。MVP 保留多个 `index` 的并行调用及分片 `id`、`function.name`、`function.arguments`；不在网关执行工具。客户端调用工具后，把原 tool call 和 tool result 按 OpenAI 对话协议回传，网关将整段对话作为下一次请求转发。多轮语义不依赖服务端会话存储。

## 错误语义

- malformed JSON、缺 model/messages、无效流参数：400。
- 缺少或无效 API Key：401 `authentication_error`。
- disabled/unknown key：401，不透露 key 是否存在。
- 没有启用 credential：503 `no_available_account`（管理 API 返回空列表是正常状态）。
- unsupported content/parameter：400 `unsupported_feature`（本项目实现不完整时可 501）。
- 上游 OAuth/模型目录/Chat 失败：502 或按可安全透传的 429/503 映射；Retry-After 可作为响应头保留。错误 body 限长，日志只记录状态和类别。上游业务码同时兼容数字和字符串解析：`400/11128` 映射为 `502 upstream_channel_verification`，`400/11115` 映射为 `400 context_length_exceeded`，`400/11158` 映射为 `400 upstream_model_not_in_plan`（账号套餐不包含该模型），`400/11166` 映射为 `400 upstream_model_offline`（模型已下线或不可用），`403/11140` 映射为 `502 upstream_account_restricted` 并标记该账号受限。
- 客户端取消：结束 handler 并取消上游 context，不尝试 retry。

## 实证限制

2026-12-27 国际区 OAuth 和目录请求曾通过（32 个模型）；真实 Chat 返回 HTTP 400、业务码 `11128`。排查确认原实现存在多项请求格式偏差：未保证首条 `system` 消息与 `developer` 角色归一化、将目录桌面 UA 错用于国际站 Chat、缺少会话与追踪请求头、未清理 `null`/空 `tools`/`max_completion_tokens`/并行 `function_call` 序列。上述修复已通过单元测试与双区域 TLS Mock 覆盖。另据多个第三方实现记录，`/v2/chat/completions` 受 T-Sec TuringShield 渠道校验，国际站部分渠道策略在缺少桌面原生 `X-Device-Token` 时仍可能返回 `11128`；网关已补充可选的真实设备令牌透传（来源见上文），不生成或伪造设备令牌。2026-12-28 已用真实国际站账号复测：OAuth 成功，模型目录 HTTP 200（32 个模型）；请求格式修正后无桌面端设备令牌的 `deepseek-v4.1-flash`、`auto`、`qwen4-max`、`glm-5.3` 非流式 Chat 均返回 HTTP 200、正文 `OK`，未再返回 `11128`；`hy4std` 在 32 输出预算下以 `length` 结束且正文为空，说明输出预算需按模型选择。`deepseek-v4.1-flash` SSE 返回 HTTP 200、4 个 data 帧、单个 `[DONE]` 且无 error event。测试环境没有真实桌面端设备令牌，带 `X-Device-Token` 的线上分支仅由单元测试与双区域 TLS Mock 覆盖，未向真实上游发送伪造令牌；不同渠道/账号的强制令牌策略仍需有真实令牌时另行验证。同一账号无设备令牌全量探测 32 个目录模型均未返回 `11128`：17 个 HTTP 200；12 个 `11158`（套餐 `personal_free_user` 不含该模型）；3 个 `11166`（模型已于 2026-12-03 下线，提示替代 `gemini-3.5-flash`）。

2026-12-27 已在用户自行完成中国区 OAuth 的隔离实例中验证：模型目录 HTTP 200（20 项）、`qwen4-max` Chat 非流式 HTTP 200、SSE HTTP 200 且单个 `[DONE]`、字符串 `tool_choice:"required"` 产生 tool call，提交固定 tool result 后多轮 HTTP 200。`hy4std` 在 `max_tokens=16` 下曾以 `length` 结束且正文为空，说明模型思考/输出预算必须按模型选择；不能把一次模型结果推广到所有模型。上游不接受强制函数对象 `tool_choice`（实测业务码 `11101`），网关现在显式返回 `unsupported_feature`。Mock Server 仍用于覆盖粘帧、损坏帧、取消、刷新并发等难以安全构造的异常；国际区 profile/头部已有双区域 TLS Mock 验证，另有一次真实国际 OAuth 目录成功、Chat 返回 HTTP 400/`11128`；会话头补齐后的真实国际账号非流式 Chat 与 SSE 已复测通过；带真实设备令牌的线上分支仍待有令牌环境验证。其他账号、额度口径和长期兼容性仍需实际用户授权与后续实测。
