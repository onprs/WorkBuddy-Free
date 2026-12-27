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

**验收边界：**Mock 与空账号运行验证了异常路径；2026-12-27 已通过中国区浏览器 OAuth 接入真实账号，并完成模型目录、`qwen4-max` Chat 非流式、SSE、Tool Calling 和固定工具结果多轮回传。首次目录请求的 HTTP 400 / `code=12403` 已通过参考协议头和第二端点回退修复。国际区域、其他账号、长期兼容性和额度口径仍未验证；强制函数对象 `tool_choice` 明确不支持。临时凭据保存在独立权限受限数据目录，未进入仓库；当前只支持单账号，WebUI 和多账号调度属于后续阶段。

## Phase 2：WebUI 与服务器部署

- [ ] Vue 3 / TypeScript / Vite / Naive UI，`go:embed` 嵌入生产静态资源。
- [ ] 一次性管理员初始化与会话认证；管理 API 与 API Key 独立。
- [ ] 账号表格、搜索/状态、JSON 文件拖放/文本/数组导入预览，逐条结果和去重。
- [ ] 凭据敏感导出二次确认；批量启用/禁用/删除。
- [ ] Dockerfile、Docker Compose、`/data` 持久卷、非 root、健康检查、环回端口默认绑定。
- [ ] Linux amd64/arm64 单二进制构建和实际页面检查。

## Phase 3：账号调度

- [ ] Refresh 生命周期、401 重新授权状态及 keyed single-flight。
- [ ] 多账号 Round Robin/Least Connections、会话粘性、账号并发限制。
- [ ] 错误分类、按 Retry-After 的速率限制、额度耗尽、健康检查与模型筛选。
- [ ] 仅对尚未向客户端写流的请求作安全的有限重试；禁止流中重放。
- [ ] 额度查询和出站代理在公开接口可验证后再实现。

## Phase 4：协议兼容

- [ ] Responses API 请求/响应与事件映射。
- [ ] Anthropic Messages、Tool Use/Tool Result、count_tokens（仅上游真实支持时）。
- [ ] Reasoning、reasoning_effort、多模态、长上下文和模型能力元数据。
- [ ] 每个新增映射和不支持场景由 schema fixture、Mock 和兼容测试覆盖。

## Phase 5：可观测性与完善

- [ ] 请求日志与筛选、用量与仪表盘、retention 自动清理。
- [ ] 受控性能 benchmark：额外延迟、空闲内存与并发性能。
- [ ] 异常与安全检查、CI、构建矩阵、Release 自动化。
- [ ] 真实授权环境的脱敏兼容记录；不得将 Mock 结果描述为真实上游验收。

## 依赖与停止条件

Phase 1/2 的 API 与 Mock 开发不依赖真实账号。真实上游 OAuth、地区兼容、模型目录和 tool behavior 只有拿到合法授权账号后才能验证；没有凭据不阻断本地实现，但会在说明中保留“未真实环境验证”标记。所有阶段不得引入账号注册、签到/活跃伪造、平台风控绕过、额度规避、账号交易或公开代运营功能。
