# 开发路线图

## Phase 0：技术调研 — 已完成

- [x] 阅读参考项目的 README、许可证、目录结构与关键模块源码。
- [x] 梳理区域配置、OAuth、模型目录、Chat/SSE、账号存储与管理台交互方案。
- [x] 区分已核对源码、第三方实现观察与实测待验证项。
- 产物：`research.md`、`architecture.md`、`protocol.md`、`roadmap.md`。

## Phase 1：基础网关闭环 — 已完成

- [x] 双端口服务框架、配置加载、数据目录权限检查与优雅退出。
- [x] SQLite 事务迁移、多格式 JSON 凭据导入与 AES-256-GCM 密封存储。
- [x] API Key 哈希存储与随机初始化管理员令牌机制。
- [x] 浏览器 OAuth 流程（`state` / 轮询）与单飞 Token 刷新。
- [x] 动态模型目录读取与短 TTL / 软过期缓存。
- [x] OpenAI Chat Completions（SSE 逐帧转发、非流式聚合、并行 Tool Calling 与多轮回传）。
- [x] 请求 Context 取消传播、401 有限重试、结构化错误映射与脱敏日志。
- [x] 单元测试、Mock 覆盖与静态检查（`go test ./...`、`go vet ./...`、`go test -race ./...`）。

## Phase 2：WebUI 与容器部署 — 已完成

- [x] Vue 3 / TypeScript / Vite / Naive UI 中文控制台，支持浅/深主题与响应式布局。
- [x] `go:embed` 静态资源嵌入与严格路径服务。
- [x] bcrypt 管理员初始化与 `HttpOnly; SameSite=Strict` 会话认证。
- [x] 账号管理界面：搜索、状态筛选、JSON 导入预览、逐条反馈与重复账号更新。
- [x] 密码二次确认导出明文凭据，支持批量启停、连通检查、刷新、额度查询与删除。
- [x] Dockerfile（非 root、健康检查）、Docker Compose（持久卷与回环端口绑定）及 Linux amd64/arm64 交叉编译。

## Phase 3：多账号调度与代理 — 已完成

- [x] Round Robin / Least Connections 调度、粘性会话与全局/单账号并发限制。
- [x] Keyed 单飞刷新、过期前预刷新与未写流前 401 重试。
- [x] 401/402/403(`11140`)/429/503 状态追踪与 `Retry-After`（秒 / HTTP-date）冷却控制。
- [x] 模型启用控制、别名映射及全局/单账号独立代理热更新（直连、环境、HTTP(S)、SOCKS5/SOCKS5h）。
- [x] 双区域额度摘要（兼容 `"credit"`/`"credits"` 单复数及最早到期时间解析）与耗尽恢复联动。
- [x] 个人账号每日积分签到（状态探测 + 条件领取 + 方案 A 北京时间窗口随机错峰调度）、手工/批量签到及可选国内成长福利维护。
- [x] 管理控制台默认免密直入（保留同源 CSRF 校验，可通过 `WG_ADMIN_AUTH=true` 按需启用密码保护）。

## Phase 4：多协议适配 — 基础已完成

- [x] OpenAI Responses 文本/指令/function tools/工具回传及 SSE 事件转译。
- [x] Anthropic Messages 文本/Tool Use/Tool Result 及 SSE 事件转译。
- [x] 不可保真参数拒绝策略与 `count_tokens` `501` 响应。
- [x] 转译逻辑、事件顺序与多工具分片单元测试。
- [ ] 扩展多模型 `reasoning_content` 与跨区域模型兼容矩阵。

## Phase 5：可观测性与工程完善 — 基础已完成

- [x] 异步批量请求日志（TTFT、真实 usage、错误分类）、多维筛选与统计仪表盘。
- [x] 有界日志队列、按天清理策略、累计用量汇总与 `request_id` 去重。
- [x] 微基准测试（`BenchmarkAggregateSSE`、`BenchmarkAcquireRoundRobin32Accounts`）与 CI / Release 工作流。
- [x] 中国区真实 OAuth、动态目录、`qwen4-max` Chat/SSE 与多轮 Tool Calling 验证。
- [x] 国际区真实 OAuth、动态目录、非流式 Chat 与 SSE 验证（含 `X-Device-Token` 透传链路与 32 个目录模型探测）。
- [ ] 在持有真实桌面端 `X-Device-Token` 的环境中验证强制令牌渠道表现。
- [ ] 长时稳定性压测（soak test）与更多模型/账号组合矩阵验证。

## 项目边界

本网关专注于已授权账号的协议适配、多账号调度、每日积分签到与个人成长福利维护，不包含自动注册与客户端原生设备令牌生成器；对上游未提供或无法保真的模型协议能力（如 `count_tokens`、强制函数对象 `tool_choice`、非文本多模态等）返回显式错误。
