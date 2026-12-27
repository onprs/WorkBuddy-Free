# 开发路线图

## Phase 0：技术调研 — 完成

- [x] 固定并阅读四个参考项目的 README、结构、许可与关键源码。
- [x] 记录区域、OAuth、Chat/SSE、目录、批量账号和管理界面证据。
- [x] 区分来源事实、推断和真实账号待验证项。
- [x] 明确未复用参考代码；无许可记录的仓库只作行为研究。
- 产物：`research.md`、`architecture.md`、`protocol.md`、`roadmap.md`。

## Phase 1：最小可用反代 — 完成

- [x] Go service 初始化、配置、管理/API 独立端口和优雅退出。
- [x] SQLite 数据迁移、Credential import、AES-GCM credential 加密。
- [x] API Key 仅存 hash、管理初始化秘密保护。
- [x] 单账号浏览器 OAuth state/poll 和凭据更新。
- [x] 通过已观察 schema 获取并短期缓存模型目录；无缓存的上游失败返回错误，不提供静态清单。
- [x] OpenAI Chat Completions，SSE 逐帧转发、非流式聚合、Tool Calling 和多轮。
- [x] context 取消、401 有界 refresh、上游错误分类和无正文日志。
- [x] 核心单测与 Mock：导入、重复、OAuth pending/成功、SSE 粘帧/错误/结束、并行 tool fragments、usage、取消和 refresh 并发。
- [x] 运行 `go test ./...`、`go vet ./...`、`go test -race ./...`；空账号双端口 HTTP 冒烟通过。
- [x] README 提供公开用户可执行配置与运行步骤，并记录中国区真实验收结果及剩余未验证范围。

**验收边界：**中国区单账号于 2026-12-27 完成真实 OAuth、动态目录、qwen4-max Chat、SSE、Tool Calling 和固定 tool result 多轮回传。初始目录 HTTP 400 / `code=12403` 已由已核对的客户端头和个人模型目录回退修复。国际区已有 profile、OAuth/目录 Mock 与独立 cookie jar，并完成真实 OAuth、目录读取（32 个模型）、多个模型非流式 Chat 与 SSE 复测；无设备令牌未再返回 `11128`，可选 `X-Device-Token` 透传分支仅由单元测试与 TLS Mock 覆盖。跨账号调度、控制台、Responses/Messages、额度、代理、统计和双架构构建已有实现及 Mock 检查；未运行 Docker 镜像构建或长时间压测。强制函数对象 `tool_choice` 和 Anthropic `count_tokens` 明确不支持。

## Phase 2：WebUI 与服务器部署 — 实现完成

- [x] Vue 3 / TypeScript / Vite / Naive UI 中文控制台，浅/深主题、紧凑表格、响应式导航。
- [x] `go:embed` 静态资源仅服务 GET/HEAD；未匹配路径不回退到 SPA。
- [x] bcrypt 管理员一次性初始化与会话认证；API Key 独立且仅存 hash。
- [x] 账号表、搜索/状态、拖放/文本/数组 JSON 导入预览、逐条结果和重复账号更新。
- [x] 凭据导出需管理员密码再确认；批量启停、检查、刷新、查询额度与删除。
- [x] Dockerfile、Compose、`/data` 持久卷、非 root、健康检查、环回端口默认绑定。
- [x] Linux amd64/arm64 单二进制交叉构建通过；初始化页及 6 个管理页面已在 Chromium 检查。

`docker compose config --quiet`、Docker 多阶段镜像构建、非 root 容器 health、一次性管理员 setup、API Key 创建和空账号模型 API 的 503 失败行为均已实测。

## Phase 3：账号调度 — 实现完成

- [x] 多账号 Round Robin / Least Connections、opaque session sticky、全局/单账号并发和每账号目录并发上限。
- [x] keyed 单飞 refresh、过期处理、401 仅在下游写流之前有限重试。
- [x] 上游 401/402/429/503 分状态记录；Retry-After 支持秒和 HTTP-date。已发流请求不重放。
- [x] 模型授权筛选、账号 status/cooldown、账号级/全局代理配置和热更新。
- [x] 只读 quota summary 返回实际可解析字段；没有契约/字段时留空或返回明确错误。

Quota 契约仅有固定提交的第三方源码证据，不是腾讯官方发布契约；国际区已完成基础真实账号验收，带设备令牌渠道待验证。

## Phase 4：协议兼容 — 基础协议适配完成

- [x] Responses API 文本/工具输入输出与 SSE 事件映射。
- [x] Anthropic Messages 文本、Tool Use/Tool Result、流式事件转换。
- [x] 不可保真的原生 feature 和非文本能力明确拒绝；`count_tokens` 因上游无可验证 API 保留 `501`。
- [x] 单元测试覆盖转译、错误、事件顺序和多工具分片。
- [ ] 扩展多模型 reasoning、不同真实上游能力和跨区域兼容矩阵。

Anthropic 不伪造 signed thinking block 或 input token count。Responses/Anthropic 的本地测试验证适配语义，不取代每个区域的真实模型测试。

## Phase 5：可观测性与完善 — 基础实现完成

- [x] 脱敏异步请求日志、条件字段 usage、TTFT、账号/模型/状态/时间筛选、统计与 dashboard。
- [x] 有界日志队列、按设置 retention 清理、持久化账号累计用量与重复 ID 去重。
- [x] 基础 benchmark、异常和 race 测试及 CI 双架构 / Release 工作流。
- [x] `go test -run '^$' -bench 'Benchmark(AggregateSSE|AcquireRoundRobin32Accounts)$' -benchmem` 单次微基准；结果见本机验证记录，非长期压测。
- [x] 中国区真实模型目录、qwen4-max Chat、SSE、Tool Calling 和固定工具结果多轮验收。
- [x] 国际区设备令牌链路：支持透传用户合法提供的 `X-Device-Token`（凭据字段/环境变量/热读文件），并用真实国际账号完成 OAuth/目录/非流式 Chat/SSE 复测；全量 32 个模型无令牌探测均未触发 `11128`。
- [ ] 真实桌面端 `X-Device-Token` 强制令牌渠道实测（需用户合法令牌，不伪造）。
- [ ] 长期 soak test 和更多模型/账号矩阵。Docker 镜像构建和单次运行冒烟已完成。

## 依赖与待办

下一步真实上游工作是在持有真实桌面端 `X-Device-Token` 的环境中验证强制令牌渠道：当前真实国际账号无令牌已不再返回 `11128`，网关透传用户合法提供的真实令牌，不生成或伪造令牌；无令牌时省略该头，并按上游响应映射错误。2026-12-27 的 `Account Access Restricted` 记录仅代表当时测试账号状态，需由账号持有人联系官方处理，禁止绕过。其余工作包括长期服务 soak test 和更多模型/账号矩阵验证。所有阶段不得引入账号注册、签到/活跃伪造、平台风控绕过、额度规避、账号交易或公开代运营功能。
