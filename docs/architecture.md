# 架构设计

## 目标与范围

Phase 1 提供一个可本地/服务器运行的单进程网关：授权凭据导入或浏览器 OAuth、加密持久化、模型目录、OpenAI Chat Completions（流式及聚合）、Tool Calling 与 API Key 鉴权。管理 API 和模型 API 独立监听。无账号时仍启动，并对模型请求返回可诊断的无账号错误。

Phase 1 没有 Vue 管理页面；管理 API 可由本机工具调用。WebUI、管理员登录初始化向导、账号表格、调度器、Responses/Messages、多账号重试、额度/请求统计以及容器发布在后续阶段。接口必须明确标出尚未实现的能力，不返回假成功数据。

## 运行拓扑

```mermaid
flowchart LR
  Client[AI 客户端] -->|8081 · API Key| API[模型 HTTP 服务]
  Admin[管理员浏览器或本地工具] -->|8080 · 独立管理凭据| MGR[管理 HTTP 服务]
  API --> Core[Gateway / Provider]
  MGR --> Core
  Core --> Store[(SQLite · gateway.db)]
  Core --> Secret[/data/master.key · 独立加密密钥/]
  Core --> Upstream[WorkBuddy / CodeBuddy]
```

两端监听器可独立绑定地址。健康检查位于管理端；管理凭据和模型 API key 使用不同秘密，任一端不得作为另一端的隐式授权。

## 模块职责

```text
cmd/gateway/       配置装载、依赖组合、监听器与优雅退出
internal/config/   环境变量、路径、监听地址和超时
internal/account/  Credential 类型、导入识别、密封与刷新合并
internal/database/ SQL schema 与 SQLite 连接
internal/store/    account 和 api_key 持久化
internal/provider/ 上游区域 profile、OAuth、刷新、模型目录和 Chat HTTP
internal/scheduler/Phase 3 调度；Phase 1 暂无多账号策略
internal/gateway/  下游 Chat 校验、SSE 转发和非流式聚合
internal/handler/  health、管理 JSON API、模型 API
internal/middleware/Request ID、API Key 验证及安全访问日志
web/               Phase 2 Vue 3 / TypeScript / Vite / Naive UI
```

`main.go` 只负责装配服务、生命周期和依赖，不包含协议转换或 SQL 业务。上游类型不直接暴露为下游 JSON contract；数据库访问不执行网络调用。

## 凭据和 API Key

### Credential

内部 credential 有稳定 ID、region、上游 UID/enterprise ID/nickname、access token、refresh token、token expiration、enabled 状态、备注、创建和更新时间。Importer 负责从 JSON 单对象、账号包或数组解析到内部结构；业务和 Provider 只接收统一结构。重复 UID 更新凭据和明确提供的元数据，不以文件名作为主键。缺 UID 时使用 access token 的 SHA-256 派生稳定 ID，但该 digest 不可作为授权 token。

写 SQLite 前使用 AES-256-GCM 加密完整 credential；database 中不出现明文 Token。独立 `master.key` 权限 `0600`，父目录 `0700`，或读取明确配置的 Base64 32-byte env key。加密 key 缺失/损坏时启动失败，禁止退化成明文。普通列表只返回掩码凭据与元数据；每条导入独立提交，失败记录和错误原因只包含解析/校验类别，不回显原 JSON。

### API keys

新 key 使用 CSPRNG 生成，数据库只存 SHA-256 hash、短 prefix、备注、启用标志与时间。创建响应一次性返回原 key。启动时拒绝管理秘密与模型 API key 配置为同一值。鉴权支持 `Authorization: Bearer` 和 OpenAI 常用 `x-api-key`；拒绝空 key、重复冲突和 disabled key，比较用恒定时间。Token 不进访问日志。

首次启动生成独立管理初始化凭据，保存到私有权限文件而非固定默认密码；启动日志只打印文件位置，不打印秘密。后续 WebUI 初始化流程会将该凭据交换为管理员密码/会话。Phase 1 的 management API 使用该凭据，环境变量可覆盖。管理接口只能通过管理员端口访问，线上默认 loopback，外部接入需由受信反向代理终止 TLS。

## 数据库和网络

使用 `database/sql` 与 pure-Go SQLite。迁移在事务中执行；启用 WAL、外键、busy timeout，并限制写连接数。SQLite 内容包括加密凭据、API Key hash 和最小账号元数据。不得在事务中访问上游。账号列表、key 列表返回脱敏 DTO。

上游 `http.Transport` 按代理配置复用；显式代理仅由配置传入，凭据不能进日志。默认使用 `ProxyFromEnvironment` 以支持 HTTP(S)_PROXY，阶段内不提供 per-account 代理 UI。连接池限制闲置连接；Dial/TLS/ResponseHeader 有上限。长 SSE 受请求 Context 取消；不设置会中断正常模型输出的短 `http.Client.Timeout`。

## 请求生命期

```mermaid
sequenceDiagram
  participant C as AI 客户端
  participant H as HTTP handler
  participant A as API Key middleware
  participant S as SQLite store
  participant P as WorkBuddy provider
  C->>H: Chat request + Bearer key
  H->>A: 验证 key
  A->>S: hash 查 key
  S-->>A: enabled / disabled
  A-->>H: 身份上下文
  H->>S: 读取账号密文
  S-->>H: 解密后的 Credential
  H->>P: 请求模型目录/Chat（携带 Context）
  P-->>H: SSE response
  H-->>C: 逐事件转发或本地聚合
  C--xH: 取消/断开
  H--xP: Context 取消
```

上游 401 只能在下游尚未收到响应体时尝试同账号 refresh 后再发送一次。已经发送下游 SSE 头/事件之后不重放请求。429、限额、上游 5xx 作为错误响应传达，不切换账号、不假装成功。

## 并发和刷新

Phase 1 仅支持单账号选择；多凭据导入时选择第一个启用且可用账号，并在响应/log 中标注实际 account ID。不是一个调度器。Phase 3 才建立 Round Robin/Least Connections 与 sticky session。

同一 credential 的 refresh 使用 keyed single-flight：一个 goroutine 发 HTTP 请求，等待者共享结果；网络调用期间不持有 SQLite 事务或全局账号锁。成功时用新返回的 refresh token（若有）替换旧值，过期时间按明确的 `expiresIn` 秒数更新；不推断 `refreshExpiresIn` 单位以外的策略。

## 观测与隐私

`log/slog` JSON 输出 request ID、protocol、model、选中 account ID、HTTP 状态、TTFT（首事件耗时）、总时长、上游 usage（仅实际返回字段）与错误分类。禁止记录 prompt、completion、tool parameters、Authorization、Cookie、refresh/access token、管理秘密、API key 全文、代理 URL 密码。上游错误正文在传给客户端前设大小上限；服务器日志只记录脱敏错误类别。

## UI 与部署阶段

- Phase 1：空账号可启动；API、OAuth/导入管理 JSON API、安全初始化文件。
- Phase 2：Vue 3 WebUI、账号导入预览、管理员登录初始化、Docker Compose 与 embed 静态文件。页面需要区分加载失败、无账号、无匹配项和部分成功。
- Phase 3：账号生命周期、单飞刷新、模型可用性与调度。
- Phase 4：Responses / Anthropic、reasoning、多模态和客户端兼容矩阵。
- Phase 5：统计、日志查询、dashboard、benchmarks、CI/release。
