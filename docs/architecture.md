# 架构设计

## 目标与范围

当前集成版本提供双 listener 的单进程网关：OAuth/JSON 凭据、多账号加密存储、独立管理员 bcrypt 会话、模型 API keys、动态账号模型目录、账号状态、Round Robin/Least Connections、sticky session、并发/限流/refresh、Chat Completions、Responses、Anthropic Messages、代理、只读额度、请求日志与中文 WebUI。容器/纯 Go Linux amd64/arm64 构建已完成。

没有成功的真实上游证据时，API 明确失败，不返回静态模型清单或估算 token；不支持的多模态/内置工具/Anthropic count_tokens、强制函数对象 tool_choice 直接拒绝。国际区域已完成真实 OAuth、目录、Chat 非流式与 SSE 验证；Chat 支持透传用户合法提供的原生桌面端 `X-Device-Token`（凭据字段、环境变量或外部热读文件），用于处理部分渠道的 `11128` 校验，不生成或伪造设备令牌。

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
internal/adminauth/ 单管理员初始化、bcrypt 密码、CSRF 防护、限流和 HttpOnly 会话
internal/scheduler/ 有界 round-robin/least-connections、sticky session 与并发控制
internal/stats/    有界异步批量日志记录及保留清理
internal/protocol/ Responses/Anthropic 与 OpenAI 的纯结构映射
internal/transport/按 proxy ID 复用的 HTTP/SOCKS 出站 Transport
web/               Vue 3/TS/Vite/Naive UI 静态控制台
```

`main.go` 负责配置与生命周期组装；协议包与 HTTP handler 分离；SQLite I/O 不持有事务执行上游网络请求。

## 凭据和 API Key

### Credential

内部 credential 有稳定 ID、region、上游 UID/enterprise ID/nickname、access token、refresh token、token expiration、enabled 状态、备注、创建和更新时间。Importer 负责从 JSON 单对象、账号包或数组解析到内部结构；业务和 Provider 只接收统一结构。重复 UID 更新凭据和明确提供的元数据，不以文件名作为主键。缺 UID 时使用 access token 的 SHA-256 派生稳定 ID，但该 digest 不可作为授权 token。

写 SQLite 前使用 AES-256-GCM 加密完整 credential；database 中不出现明文 Token。独立 `master.key` 权限 `0600`，父目录 `0700`，或读取明确配置的 Base64 32-byte env key。加密 key 缺失/损坏时启动失败，禁止退化成明文。普通列表只返回掩码凭据与元数据；每条导入独立提交，失败记录和错误原因只包含解析/校验类别，不回显原 JSON。

### API keys

新 key 使用 CSPRNG 生成，数据库只存 SHA-256 hash、短 prefix、备注、启用标志与时间。创建响应一次性返回原 key。启动时拒绝管理秘密与模型 API key 配置为同一值。鉴权支持 `Authorization: Bearer` 和 OpenAI 常用 `x-api-key`；拒绝空 key、重复冲突和 disabled key，比较用恒定时间。Token 不进访问日志。

首次启动生成独立管理初始化凭据，保存到私有权限文件而非固定默认密码；启动日志只打印文件位置，不打印秘密。WebUI 首次初始化将其交换为 bcrypt 管理员密码和内存会话；数据库中的管理员初始化状态会令 bootstrap token 后续失效。`WG_ADMIN_COOKIE_SECURE=true` 用于 TLS 反向代理，cookie 为 HttpOnly/SameSite=Strict。管理接口只能通过管理员端口访问，线上默认 loopback，外部接入需由受信反向代理终止 TLS。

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
