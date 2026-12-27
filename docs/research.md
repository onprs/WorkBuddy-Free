# 参考项目调研记录

## 范围与方法

本报告基于固定提交阅读 README、许可证文件、项目结构及与 OAuth、模型目录、Chat/SSE、账号持久化和管理 UI 直接相关的源码。没有运行参考项目、调用真实账号或模型服务，也没有复用代码。仓库行为只代表列出的提交，不保证代表上游平台当前行为。

证据标签：**已核对**表示官方文档或固定提交的可读源码直接给出；**推断**表示从多个源码点归纳；**待验证**表示当前缺少运行时证据或真实授权环境。

## 参考项目

| 项目 | 固定版本 | 许可证核对 | 可借鉴范围 |
|---|---|---|---|
| [CangShui/workbuddy-gateway](https://github.com/CangShui/workbuddy-gateway/tree/f479538f542c1b2bb240b74d57eefdee12c3e969) | `f479538f542c1b2bb240b74d57eefdee12c3e969`（2026-12-25） | GitHub API 无 SPDX 许可证元数据；仓库树未发现 LICENSE 文件。**未确认许可证**，不复制其源码。 | 地区 profile、SSE 粘帧处理、Chat/Responses/Messages 转译、请求错误语义、动态目录思路。
| [EchoPing07/Buddy-2API-Go](https://github.com/EchoPing07/Buddy-2API-Go/tree/7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc) | `7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc`（2026-12-08） | 仓库 `LICENSE.txt` 为 MIT。 | 模块边界、批量导入逐条结果、账号去重、SQLite 元数据、Docker 非 root 部署。
| [ithtelab/workbuddy-manager](https://github.com/ithtelab/workbuddy-manager/tree/9b6c8f0adc6b9e1ae125429c2858d4dcc6abbbc0) | `9b6c8f0adc6b9e1ae125429c2858d4dcc6abbbc0`（2026-12-27） | `LICENSE` 正文为 MIT 并含第三方声明；GitHub 页面展示 `Other`，原因未核实。 | 账号状态及失败/空态区分、批量结果反馈、来源与统计口径标注。只借鉴交互原则，不复制 UI 代码、文案或素材。
| [holtwood-projects/wb2api](https://github.com/holtwood-projects/wb2api/tree/9884850a78657bcd6a8ebbfc64a7ca6af3251564) | `9884850a78657bcd6a8ebbfc64a7ca6af3251564`（2026-12-19） | README/NOTICE 声明 MIT；NOTICE 同时列出 CLIProxyAPI 与 workbuddy-cliproxy。 | context 取消、传输层与协议层分离、Mock SSE、流式转发和工具分片累积、明确缓存证据边界。

项目自身独立实现；没有从上述仓库复制代码、配置、凭据、用户界面或静态模型表。EchoPing07 与 holtwood 项目有 MIT 许可，但“可许可”不构成“必须复用”。Manager 的 UI 还声明使用 linux-do/cdk 改编；本项目不复用该 UI。CangShui 许可未确认，故只把公开行为作为研究线索，不采用其代码。

## WorkBuddy / CodeBuddy 区域与接口

### 可确认内容

- [腾讯 CodeBuddy IAM 文档](https://www.workbuddy.cn/docs/cli/iam)列出海外（默认）、中国（`CODEBUDDY_INTERNET_ENVIRONMENT=internal`）、iOA、专享版（`cloudhosted`）及私有化（`selfhosted`）等环境。该文档描述 CLI 的身份环境选择，未公开给出本项目所需全部 token/OAuth/Chat API 契约。
- [EchoPing07 固定提交的配置实现](https://github.com/EchoPing07/Buddy-2API-Go/blob/7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc/internal/config/config.go)把 `cn` 指向 `copilot.tencent.com`，把 `global` 指向 `www.codebuddy.ai`；另有源码中 `X-Domain` 固定值与配置区域不一致的实现，说明不能无审查照搬。
- [holtwood 固定提交的 OAuth 实现](https://github.com/holtwood-projects/wb2api/blob/9884850a78657bcd6a8ebbfc64a7ca6af3251564/core/oauth.go)和 CangShui 参考源码展示了以下端点形状：`POST /v2/plugin/auth/state?platform=...`、`GET /v2/plugin/auth/token?state=...`、`GET /v2/plugin/login/account?state=...`、`POST /v2/plugin/auth/token/refresh`。包络包含 `{code,msg,data}`；参考代码把 `data.expiresIn` 按相对秒转换为 Unix 到期时间，登录未完成样例业务码为 `11217`。
- 两份固定提交分别展示国内/国际 host、platform 与 UA 的不同版本；CangShui 的 profile 对照为国内 `copilot.tencent.com`/`CLI` 与国际 `www.workbuddy.ai`/`workbuddy-ai`。此处是参考源码事实，不等于已由平台正式发布的稳定 API。
- [CangShui 的模型目录源码](https://github.com/CangShui/workbuddy-gateway/blob/f479538f542c1b2bb240b74d57eefdee12c3e969/models.go)读取 `/v3/config` 和 `/v2/enterprises/personal/models`，从 `models[]`抽取模型字段，缓存成功目录并在目录获取失败时保留缓存。其他参考实现存在静态模型清单，目录内容随版本变化，不能把其列表当作现时全集。
- 公开的 [CodeBuddy HTTP API Beta 文档](https://www.workbuddy.cn/docs/cli/http-api)针对 CLI 的本地 HTTP API；其用途和账号 OAuth 转网关 API 不同，不能据此宣称本项目的上游反代接口得到官方支持。
- **区域/OAuth 补充证据**：[LeenHawk/gproxy 的固定提交 `fcd921616a10528d06a2571f1ec84ed8ee3fa746` config.rs](https://github.com/LeenHawk/gproxy/blob/fcd921616a10528d06a2571f1ec84ed8ee3fa746/crates/gproxy-channel/src/channels/workbuddy/config.rs) 和 [oauth.rs](https://github.com/LeenHawk/gproxy/blob/fcd921616a10528d06a2571f1ec84ed8ee3fa746/crates/gproxy-channel/src/channels/workbuddy/oauth.rs) 为 OAuth host、platform 与请求头提供第三方源码证据。该实现记录 CN platform `workbuddy` 与本项目已真实成功的 CN platform `CLI` 存在版本/实现差异；本项目保留已实测通过的 `CLI`，Intl 使用该提交的 `workbuddy-ai`。这些是第三方实现观察，不等于官方 API 契约。
- **额度补充证据**：[cpa-gate 固定提交 `4cba2d9c0e110f988e6d2b703657440f236d573d` 的 sync.mjs](https://github.com/xiaoran7/cpa-gate/blob/4cba2d9c0e110f988e6d2b703657440f236d573d/lib/upstream/sync.mjs) 和 [WorkBuddy integration 文档](https://github.com/xiaoran7/cpa-gate/blob/4cba2d9c0e110f988e6d2b703657440f236d573d/docs/workbuddy-integration.md)记载只读资源汇总端点 `/billing/meter/get-user-resource-summary` 及 `Packages[].CycleRemainCapacity/CycleTotalCapacity/CapacityUnit` 字段。未找到腾讯官方发布同等契约；网关不写额度、字段缺失时不造数，地区真实可用性仍待授权验证。
- **本地真实账号初始探测（2026-12-27，国内 OAuth）**：设备流成功并持久化单账号；初始 `GET /v3/config` 使用 Authorization Bearer 和网关 UA，返回 HTTP 400 / `code=12403`。CangShui 固定提交的 `models.go` 同时明确列出 `/v3/config`、`/v2/enterprises/personal/models` 两个目录来源，并为国内 `/v3/config` 设置 CodeBuddy CLI UA、`X-Requested-With`、`X-Client-Version`、`X-Client-Platform`、`X-Client-Product`；随后按该证据补齐请求头和回退端点。原始 OAuth token、响应正文和 API key 均未写入文档或普通日志。
- **本地真实协议验收（2026-12-27，国内 OAuth）**：同一授权账号在补充目录头和个人目录回退后，`GET /v1/models` 返回 HTTP 200、20 个账号可用模型。`qwen4-max` 非流式 Chat 返回 HTTP 200、正文 `OK`、真实 usage `27/12/39`；同模型 SSE 返回 HTTP 200、9 个 data 帧、一个 `[DONE]` 且无 error event。`tool_choice:"required"` 返回一个 `echo_value` tool call，随后提交固定 tool result 的多轮请求返回 HTTP 200、finish `stop`。强制函数对象形式由网关明确拒绝为 `400 unsupported_feature`，因为上游对该形状返回 `11101`。测试没有执行外部工具；原始 OAuth token、响应正文和 API key 只存在于权限受限临时目录，未写入文档或普通日志。

- **本地真实协议验收（2026-12-28，国际 OAuth）**：隔离实例完成真实国际站 OAuth 并保存单账号；`GET /v1/models` 返回 HTTP 200、32 个模型。请求格式修正后，无桌面端 `X-Device-Token` 的 `deepseek-v4.1-flash`、`auto`、`qwen4-max`、`glm-5.3` 非流式 Chat 均返回 HTTP 200、正文 `OK`，未再出现 `11128`；`hy4std` 在 32 输出预算下以 `length` 结束且正文为空。`deepseek-v4.1-flash` SSE 返回 HTTP 200、4 个 data 帧、单个 `[DONE]`、无 error event。随后在无设备令牌条件下全量探测 32 个目录模型，均未返回 `11128`：17 个 HTTP 200（`auto`、`deepseek-v4.1-flash`、`deepseek-v4.1-flash-sg`、`glm-5.3`、`glm-5.3-flash`、`glm-5.4`、`hy4.1-flash`、`hy4.1-flash-paid`、`hy4std`、`kimi-k3`、`kimi-k3.1-pro`、`kimi-k3.2-flash`、`max-model`、`minimax-m3.1-flash`、`minimax-m4`、`qwen4-max`、`step-5`；其中推理型模型在 `max_tokens=16` 下可能以 `length` 结束且正文为空），12 个返回 `11158`（`gemini-4-neon`、`gemini-helium`、`gpt-6-astra`、`gpt-6-luna`、`gpt-6-sol`、`gpt-6.1-sol`、`gpt-6.1-terra`、`gpt-6.2-astra`、`gpt-6.2-sol`、`gpt-6.3-astra`、`grok-4.7`、`kimi-k3.1-pro-highspeed`；上游消息为 `model [x] is not allowed for user type [personal_free_user]`），3 个返回 `11166`（`gemini-4-argon`、`gemini-4-carbon`、`gemini-4-hydrogen`；上游消息 `model [x] is offline since 2026-12-03 (replacement: gemini-3.5-flash)`）。本账号的模型限制来自套餐与下线状态，未观察到设备令牌导致的 `11128`；网关现已将 `11158`、`11166` 分别映射为 `400 upstream_model_not_in_plan` 与 `400 upstream_model_offline`；本次环境没有真实桌面端设备令牌，`X-Device-Token` 透传分支只通过单元测试与双区域 TLS Mock 验证，未向真实上游发送伪造令牌；原始 OAuth token、响应正文与 API key 仅存在于权限受限临时目录，验收后清理。

### Chat、SSE、工具与推理

- 参考实现把下游 Chat 请求送往 `/v2/chat/completions`，以 SSE 读取；非流式下游可在网关本地聚合。上游 body 是否接受非流式、客户端头、工具 schema 与各种错误码有实现/版本差异，尚未在本项目环境验证。
- [wb2api 的 SSE reader](https://github.com/holtwood-projects/wb2api/blob/9884850a78657bcd6a8ebbfc64a7ca6af3251564/core/sse.go)按 data 行读取并忽略 event 行；单独读取是证据，不证明所有上游响应都不会含 event、注释或粘帧。工具调用应按 `index` 拼接工具身份与 arguments 增量；工具结果由客户端在下一轮作为 tool 消息提交。
- CangShui 的 [上游 SSE 处理](https://github.com/CangShui/workbuddy-gateway/blob/f479538f542c1b2bb240b74d57eefdee12c3e969/upstream_sse.go)指出同一行可能包含多个连续 JSON 对象，并识别上游错误事件；项目实现将对单对象、粘帧、错误帧和终止帧分别测试。
- Chat、Responses、Anthropic Messages 的转换由 CangShui 的 `responses.go`、`messages.go` 等实现展示；这不证明所有能力在所有模型/区域有效。本 Phase 1 只实现 OpenAI Chat Completions；不伪造 Responses、Messages、reasoning 或多模态支持。
- `reasoning_content` 在参考 SSE 样例中出现，但上游支持范围/计费字段与地区差异需要凭真实授权样本确认。MVP 对其进行可选透传，不声称具有跨模型 reasoning 保证。

## 持久化、账号与调度

### 国际代理与传输

`internal/transport` 按 proxy ID 复用 HTTP Transport；允许 direct、环境默认、HTTP(S) 与 SOCKS5/socks5h，禁止 transport 跟随重定向以阻止带凭据请求转向未知主机。`Proxy URL` 在 SQLite 中 AES-GCM 密封，管理 DTO 掩码用户名/密码。这里尚未测长期连接池上限与线上代理供应商兼容性。

- EchoPing07 把上游账号 token 文件存放在数据目录，而 SQLite 保存 API key、请求日志和账号池状态等元数据；其账号文件模式与本项目期望的加密数据库方案不同。具体参见固定提交的 [`store.go`](https://github.com/EchoPing07/Buddy-2API-Go/blob/7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc/internal/store/store.go) 和 [`accounts.go`](https://github.com/EchoPing07/Buddy-2API-Go/blob/7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc/internal/auth/accounts.go)。
- EchoPing 的导入包标明 format/version、支持批量逐条处理并以 UID 去重；账号调度支持区域过滤、模型冷却和 session 粘性。账号调度和重试策略复杂度高于 Phase 1 单账号闭环，本项目不直接照搬。
- `wb2api/core/rotate.go` 采用有界账号快照、round-robin/fill-first 和 session affinity；其 affinity 注释承认 session 字段只是 best-effort 线索。Phase 1 不启用多账号调度。
- 两个有完整源码的管理参考把凭据以文件方式管理；本项目改为加密保存，并将密钥文件与 SQLite 分离。API Key 只保存哈希，创建时仅显示一次。
- OAuth refresh 并发合并的动机在 TokenStore 代码中可见；Phase 1 对单账号刷新使用单飞锁，避免并发 401 导致 refresh token 竞争。账号池失败分类、429 冷却和自动换号留到 Phase 3。

## Web 管理交互

Manager 的账号页、仪表盘与统计页把取数失败和空结果拆开；部分失败保留已有数据并显示持续提示；批量操作按条返回成功/失败；搜索未命中与无账号有不同操作指引。仪表盘将连接/凭据/额度未知作为独立状态，并注明统计口径与数据来源。

本项目沿用这些**通用信息架构经验**：失败不得渲染为零/暂无；批量导入逐记录提供状态和原因；凭据默认掩码且不得出现在普通日志；实时、缓存、未知和不可用必须区分。Phase 1 尚无 WebUI，管理 JSON API 是临时的核心维护入口；Phase 2 以自建 Vue 3 UI 调用它。

## 结论与未确认事项

### Phase 1 已采用的结论

1. 使用标准库 `net/http`、`database/sql`、纯 Go SQLite driver 与 `slog`；不依赖 Gin、Redis、CGO 或独立数据库服务。
2. 通过区域 profile 单独维护 host/platform；凭据携带 region，不根据未签名 JWT 的域名伪造可信授权结论。
3. 统一内部 `Credential`；Importer 接受已观察到的字段命名变体，并拒绝缺 access token 的记录。
4. SQLite 仅存加密后的 credential、API-key hash、账号状态元数据。master key 单独写入 0600 数据文件或从环境变量提供。
5. Chat 上游响应逐 SSE frame 转发；非流式模式才聚合。任何已发往下游的流不可重放。
6. 模型目录通过已观察到的目录端点获取并短期缓存；缓存不可用且上游失败时返回失败，不返回静态假列表。
7. 默认不记录请求/响应正文、Authorization、Cookies、Token、API Key 或代理密码。只记录 request ID、model、状态码、耗时和错误分类。

### 国际站渠道校验与 `X-Device-Token` 补充证据

- [opencode-workbuddy-connect README](https://github.com/leezone/opencode-workbuddy-connect) 记录：`/v2/chat/completions` 受 T-Sec TuringShield 渠道校验，缺少有效 `X-Device-Token` 返回业务码 `11128`（`request illegal`）；计费与模型目录不做该校验，仅 Chat 受控。令牌由 WorkBuddy 桌面端内置原生 Turing SDK 生成（Windows/macOS 才有），有效期约 5 分钟；可手工提供 `WORKBUDDY_DEVICE_TOKEN`（国际站）/`WORKBUDDY_CN_DEVICE_TOKEN`（国内站），未提供时仍发出请求并把 `11128` 作为错误提示返回。
- [workbuddy2api-hub `docs/DEVICE-TOKEN.md`](https://github.com/niyouqianma/workbuddy2api-hub/blob/main/docs/DEVICE-TOKEN.md) 与 [v2.9.0 发布说明](https://github.com/niyouqianma/workbuddy2api-hub/releases/tag/v2.9.0) 记录：令牌来源优先级包含热读文件（单文件或按 UID 目录，缓存 5–60 秒）、账号凭据 `deviceToken`/`device_token`、全局配置；单行可见 ASCII、长度上限 131072 字节；国际版默认关闭该项以避免多号共用设备令牌关联，缺令牌时安全省略请求头，不伪造令牌。官方桌面端、CLI 与 VSCode 扩展的 SDK 渠道号不同，不可混用。
- [codebuddy-intl-cpa `client_identity.go`](https://github.com/zidanefaqih/codebuddy-intl-cpa/blob/main/workbuddy/client_identity.go) 记录：导入凭据通常不带设备令牌，该实现从 `auth.deviceToken`/`device_token` 或根级 `deviceToken`/`device_token` 读取，`WB_DEVICE_TOKEN` 环境变量优先；缺失时省略请求头而非伪造。该实现同时观察国际站部分请求会因缺少匹配的 IDE/CLI 渠道身份头被拒为 `11128`，而部分渠道请求可不带令牌通过，说明该码同时涵盖渠道身份与 TuringShield 校验，不能只归因于单个请求头。
- **原生 SDK 静态分析补充（2026-12-28）**：对公开 npm 包 `@tencent-ai/codebuddy-code@2.192.0` 内置的调度层与 `darwin-arm64/turing_sdk.node`、`win32-x64/turing_sdk.node` + `TuringShieldSDK.dll` 的静态分析记录见 [device-token-research.md](device-token-research.md)，完整梳理了 `v3:<Base64>#0#<Base64>` 两段结构、TMFShark 在线签发与降级双路径、加密算法及无 Linux 原生实现的技术边界。

### 尚待验证

- 国内与国际区域的当前 OAuth platform、请求头、UA、TLS/代理需求及授权 URL 交互。
- `11217` 之外错误码及 HTTP 状态组合；账号查询端点在各区域是否可选，JWT claim 格式变化。
- `/v3/config` 对不同账号/区域的精确响应 schema、缓存头及访问权限；国内与国际均已通过真实模型目录验收（20 项 / 32 个模型），其他账号与缓存头行为仍待验证。
- Chat 对 tool choice、并行调用、`stream_options.include_usage`、reasoning 字段、多模态、max output 和消息内容块的全面支持；本次仅验证了 `qwen4-max` 的普通 Chat、SSE、字符串 `tool_choice:"required"` 和一轮工具结果回传。
- 上游 SSE 是否有 `event:`、空行之外心跳、CRLF、跨行 data、粘帧和末尾 usage 变体。
- 凭据刷新是否轮换 refresh token、何种 401 可恢复、并发刷新冲突语义。
- 国际区 OAuth、模型端点、模型目录和 Chat 的真实账号兼容性：OAuth、目录、非流式 Chat 与 SSE 已完成真实账号复测，无设备令牌未再触发 `11128`；真实的桌面端 `X-Device-Token` 线上透传分支尚无真实令牌样本，仍待验证。2026-12-27 曾在测试账号登录页观察到 `Account Access Restricted`（需账号持有人联系官方支持，不能绕过）；该记录仅代表当时账号状态，不作为当前验收前提。
- 其他真实账号请求、额度统计和连接池性能；本次观察到国内 `qwen4-max` 与国际多个抽样模型的真实 usage，但未做性能基准。

国内账号的上述一次实机结果仅证明该账号、该时间点和该客户端请求形状；国际区域已完成真实账号 OAuth、目录、非流式 Chat 与 SSE 复测；真实桌面端设备令牌透传分支仍待有令牌环境验证。其他账号、模型能力漂移、额度口径和上游官方稳定性也不能标注为全面验证。
