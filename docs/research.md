# 参考调研与接口证据记录

## 调研范围

本文汇总对公开参考实现、官方文档与本仓库实测结果的核查记录。源码调研基于固定提交阅读，本项目代码均为独立实现，未复用其他仓库源码或界面素材。

证据标签：**已核对**指直接来源于官方文档或指定提交源码；**第三方实现**指开源参考项目观察到的接口约定；**实测**指本网关连接真实账号的测试结果；**待验证**指尚缺实时运行证据的项目。

## 参考项目与许可证

| 项目 | 固定版本 | 许可证状态 | 参考要点 |
|---|---|---|---|
| [CangShui/workbuddy-gateway](https://github.com/CangShui/workbuddy-gateway/tree/f479538f542c1b2bb240b74d57eefdee12c3e969) | `f479538`（2026-12-25） | 仓库未包含 LICENSE 文件 | 区域 profile、SSE 粘帧拆分、Responses/Messages 映射思路、错误语义与动态目录端点 |
| [EchoPing07/Buddy-2API-Go](https://github.com/EchoPing07/Buddy-2API-Go/tree/7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc) | `7d52a1c`（2026-12-08） | MIT（`LICENSE.txt`） | 模块划分、批量导入逐条结果、UID 去重与非 root 容器部署 |
| [ithtelab/workbuddy-manager](https://github.com/ithtelab/workbuddy-manager/tree/9b6c8f0adc6b9e1ae125429c2858d4dcc6abbbc0) | `9b6c8f0`（2026-12-27） | MIT 含第三方声明（`LICENSE`） | 管理台错误态/空态分离、批量操作逐条反馈及统计口径标注交互原则 |
| [holtwood-projects/wb2api](https://github.com/holtwood-projects/wb2api/tree/9884850a78657bcd6a8ebbfc64a7ca6af3251564) | `9884850`（2026-12-19） | MIT（README / NOTICE） | Context 取消传播、传输/协议分层、SSE 工具分片拼接与会话粘性思路 |

## 区域配置、接口与实测观察

### 官方文档与第三方源码线索

- **IAM 与本地 CLI 文档**（已核对）：[腾讯 CodeBuddy IAM 文档](https://www.workbuddy.cn/docs/cli/iam)列出了海外（默认）、中国（`CODEBUDDY_INTERNET_ENVIRONMENT=internal`）、iOA、专享版（`cloudhosted`）与私有化（`selfhosted`）环境；[CodeBuddy HTTP API Beta 文档](https://www.workbuddy.cn/docs/cli/http-api)描述的是 CLI 本地服务接口，未涵盖网关所需的完整账号 OAuth 与服务端 Chat 契约。
- **区域 Host 与 OAuth 形状**（第三方实现）：
  - [EchoPing07 `config.go`](https://github.com/EchoPing07/Buddy-2API-Go/blob/7d52a1c1dfa969bb4f6752fa75c7807dde9b76bc/internal/config/config.go) 将 `cn` 指向 `copilot.tencent.com`、`global` 指向 `www.codebuddy.ai`；CangShui 使用国内 `copilot.tencent.com`（`CLI`）与国际 `www.workbuddy.ai`（`workbuddy-ai`）。
  - [wb2api `oauth.go`](https://github.com/holtwood-projects/wb2api/blob/9884850a78657bcd6a8ebbfc64a7ca6af3251564/core/oauth.go) 与 CangShui 展示了 `POST /v2/plugin/auth/state?platform=...`、`GET /v2/plugin/auth/token?state=...`、`GET /v2/plugin/login/account?state=...` 与 `POST /v2/plugin/auth/token/refresh` 端点，`{code,msg,data}` 响应结构、相对秒数 `expiresIn` 及登录等待码 `11217`。
  - [LeenHawk/gproxy `config.rs`](https://github.com/LeenHawk/gproxy/blob/fcd921616a10528d06a2571f1ec84ed8ee3fa746/crates/gproxy-channel/src/channels/workbuddy/config.rs) 与 [`oauth.rs`](https://github.com/LeenHawk/gproxy/blob/fcd921616a10528d06a2571f1ec84ed8ee3fa746/crates/gproxy-channel/src/channels/workbuddy/oauth.rs) 记录国内 platform 为 `workbuddy`、国际为 `workbuddy-ai`。本网关国内采用实测通过的 `CLI`，国际采用 `workbuddy-ai`。
- **模型目录**（第三方实现）：[CangShui `models.go`](https://github.com/CangShui/workbuddy-gateway/blob/f479538f542c1b2bb240b74d57eefdee12c3e969/models.go) 从 `/v3/config` 与 `/v2/enterprises/personal/models` 的 `models[]` 动态解析模型并缓存，故障时降级读取未过期缓存。
- **只读额度接口**（第三方实现）：[cpa-gate `sync.mjs`](https://github.com/xiaoran7/cpa-gate/blob/4cba2d9c0e110f988e6d2b703657440f236d573d/lib/upstream/sync.mjs) 与 [WorkBuddy integration 文档](https://github.com/xiaoran7/cpa-gate/blob/4cba2d9c0e110f988e6d2b703657440f236d573d/docs/workbuddy-integration.md)记录了只读端点 `/billing/meter/get-user-resource-summary` 及 `Packages[].CycleRemainCapacity` / `CycleTotalCapacity` / `CapacityUnit` 字段。

### 本地真实账号验证记录

- **中国区初始探测与修正（2026-12-27，实测）**：OAuth 设备流成功；初始 `GET /v3/config` 缺少 CLI 请求头返回 HTTP 400 / `code=12403`。按参考实现补齐 CodeBuddy CLI 请求头及 `/v2/enterprises/personal/models` 回退后，`GET /v1/models` 返回 HTTP 200（20 个模型）。
- **中国区协议验证（2026-12-27，实测）**：`qwen4-max` 非流式 Chat 返回 HTTP 200（正文 `OK`，真实 usage `27/12/39`）；SSE 返回 HTTP 200（9 个 data 帧、单个 `[DONE]`）；`tool_choice:"required"` 返回 `echo_value` 工具调用并完成一轮工具结果回传（HTTP 200、`finish_reason=stop`）。对象形式强制 `tool_choice` 实测触发上游 `11101`，网关映射为 `400 unsupported_feature`。
- **国际区协议验证（2026-12-28，实测）**：OAuth 授权与 `/v1/models` 目录读取（32 个模型）通过。规范化首条 `system` 消息、修正 CLI 会话头及可选字段后，无 `X-Device-Token` 条件下复测 `deepseek-v4.1-flash`、`auto`、`qwen4-max`、`glm-5.3` 非流式 Chat 与 `deepseek-v4.1-flash` SSE 均返回 HTTP 200（4 个 data 帧、单个 `[DONE]`）；`hy4std` 在 32 输出预算下以 `length` 结束且正文为空。全量探测 32 个目录模型未触发 `11128`：17 个 HTTP 200；12 个返回 `11158`（`personal_free_user` 套餐不含该模型）；3 个返回 `11166`（模型于 2026-12-03 下线，提示替代 `gemini-3.5-flash`）。`X-Device-Token` 透传分支当前通过单元测试与双区域 TLS Mock 验证。

### SSE、工具调用与多协议映射

- [wb2api `sse.go`](https://github.com/holtwood-projects/wb2api/blob/9884850a78657bcd6a8ebbfc64a7ca6af3251564/core/sse.go) 按 `data` 行读取、按 `index` 聚合工具分片并交由客户端在下一轮回传结果；[CangShui `upstream_sse.go`](https://github.com/CangShui/workbuddy-gateway/blob/f479538f542c1b2bb240b74d57eefdee12c3e969/upstream_sse.go) 指出单行粘连多 JSON 对象的场景，本网关采用 `json.Decoder` 循环拆解并覆盖异常测试。
- CangShui 的 `responses.go` 与 `messages.go` 提供了 OpenAI Responses 与 Anthropic Messages 向 Chat Completions 转换的参考结构，本网关已据此实现文本消息与工具调用转译，对 `reasoning_content` 采用可选透传。

## 国际站渠道校验与 `X-Device-Token`

- [opencode-workbuddy-connect](https://github.com/leezone/opencode-workbuddy-connect)（第三方实现）：`/v2/chat/completions` 受 T-Sec TuringShield 渠道校验，缺少有效令牌时可能返回 `11128`（`request illegal`）；计费与模型目录不受该头约束。
- [workbuddy2api-hub `DEVICE-TOKEN.md`](https://github.com/niyouqianma/workbuddy2api-hub/blob/main/docs/DEVICE-TOKEN.md) 与 [v2.9.0](https://github.com/niyouqianma/workbuddy2api-hub/releases/tag/v2.9.0)（第三方实现）：描述了热读文件（单文件或按 UID 目录）、凭据字段与全局环境变量的优先级，单行可见 ASCII 上限 131072 字节；不同客户端（桌面端、CLI、VSCode 扩展）渠道号相互独立。
- [codebuddy-intl-cpa `client_identity.go`](https://github.com/zidanefaqih/codebuddy-intl-cpa/blob/main/workbuddy/client_identity.go)（第三方实现）：说明 `11128` 同时关联渠道身份头缺失与 TuringShield 校验，缺少 `X-Device-Token` 时应省略该请求头。
- **原生组件静态分析**（已核对）：见 [`device-token-research.md`](device-token-research.md)，记录 `@tencent-ai/codebuddy-code@2.192.0` 的 `v3:<Base64>#0#<Base64>` 结构、TMFShark 在线签发与降级路径及无 Linux 原生 SDK 的现状。

## 架构决策摘要与待验证项

### 已落地的架构决策

1. **技术栈**：标准库 `net/http`、`database/sql`、`modernc.org/sqlite`（pure-Go）与 `slog`，不引入外部数据库、Redis 或 CGO。
2. **数据安全**：`gateway.db` 密封存储账号凭据与代理 URL（AES-256-GCM），主密钥独立置于 `master.key`；API Key 仅存 SHA-256 哈希，管理员密码使用 bcrypt，日志仅保留脱敏元数据。
3. **传输与调度**：`internal/transport` 按代理 ID 复用连接池并禁用重定向；`internal/scheduler` 实现有界轮询、最少并发与会话粘性；同账号刷新与目录读取采用单飞合并。
4. **管理控制台 UX**：区分加载失败、空账号、搜索无结果与批量部分失败状态，数据缺失时保持空值或提示不可用。

### 尚待验证

- 真实桌面端 `X-Device-Token` 在强制校验渠道下的线上表现（需持有合法令牌的环境实测）。
- 上游对多模型 `reasoning_content`、多模态输入、不同区域账号额度接口（`/billing/meter/get-user-resource-summary`）的长期行为差异。
- Refresh Token 轮换策略及不同 401 场景的恢复边界、不同代理供应商与长连接池兼容性及高并发长时运行稳定性。
