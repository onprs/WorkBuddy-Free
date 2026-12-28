# 架构设计

## 概述

WorkBuddy API Gateway 为双监听端口的单进程网关，将管理控制面与模型数据面隔离，集成 OAuth / JSON 凭据管理、AES-256-GCM 凭据加密、bcrypt 管理员会话、API Key 鉴权、动态模型目录、多账号调度、三协议适配（OpenAI Chat Completions、OpenAI Responses、Anthropic Messages）、出站代理池、只读额度查询、异步请求日志与内嵌 Vue 3 Web 控制台。

## 运行拓扑

```mermaid
flowchart LR
  Client[AI 客户端] -->|8081 · API Key| API[模型 HTTP 服务]
  Admin[管理员浏览器或本地工具] -->|8080 · Cookie 会话| MGR[管理 HTTP 服务]
  API --> Core[Gateway / Provider]
  MGR --> Core
  Core --> Store[(SQLite · gateway.db)]
  Core --> Secret[/data/master.key · 主加密密钥/]
  Core --> Upstream[WorkBuddy / CodeBuddy]
```

两端监听器可独立配置监听地址（默认分别绑定 `127.0.0.1:8080` 与 `127.0.0.1:8081`）。`/health` 位于管理端口。管理会话认证与模型 API Key 鉴权完全独立。

## 模块划分

```text
cmd/gateway/         进程入口、配置装配、双 HTTP Server 与优雅退出
internal/config/     环境变量解析、数据目录权限校验、初始化密钥与主密钥读取/生成
internal/adminauth/  单管理员初始化、bcrypt 认证、同源 CSRF 防护、限流与会话管理
internal/credential/ 凭据标准化、多格式批量解析、JWT 元数据提取、AES-GCM 密封与设备令牌校验
internal/store/      pure-Go SQLite 存储、事务迁移、账号/密钥/代理/设置/日志持久化
internal/provider/   上游 OAuth、Token 刷新、模型目录、只读额度与 Chat 请求构造
internal/gate/       账号状态与冷却管理、单飞刷新、目录缓存、SSE 转发/聚合与错误映射
internal/scheduler/  Round Robin / Least Connections 调度、并发配额与粘性会话
internal/protocol/   Responses / Anthropic 与 Chat Completions 之间的纯结构转译
internal/transport/  按代理配置复用的 HTTP/SOCKS5/SOCKS5h 出站 Transport 池
internal/stats/      有界异步批量日志写入、累计用量统计与过期清理
internal/api/        管理 API 与模型 API 路由及中间件
web/                 Vue 3 / TypeScript / Vite / Naive UI 控制台及 embed 静态服务
```

## 凭据与认证安全

### 账号凭据

内部统一使用 `credential.Credential` 描述账号，包含稳定 ID、区域（`cn` / `intl`）、UID、Enterprise ID、昵称、Domain、Access Token、Refresh Token、可选的 `DeviceToken`、过期时间戳、启用状态、备注及绑定代理 ID。

- 批量解析支持单对象、数组及 `{ "accounts": [...] }` 格式；重复 UID 更新现有凭据并保留启用状态、备注及代理绑定。缺 UID 时基于 Access Token 的 SHA-256 摘要派生稳定 ID。
- 写入 SQLite 前使用独立 32 字节主密钥（`master.key` 或 Base64 编码的 `WG_MASTER_KEY`）执行 AES-256-GCM 加密。数据目录权限要求 `0700`，密钥文件与数据库权限要求 `0600`，密钥缺失或损坏时拒绝启动。
- 管理列表仅返回脱敏后的凭据元数据；批量导入按条独立验证并提交，失败条目仅返回错误类别，不回显原始 JSON。

### 管理员认证与 API Key

- **管理员认证**：默认关闭管理登录界面，绑定回环地址开箱直入控制台（仍保留同源 CSRF 防护）；若通过反向代理公开部署或需要密码保护，可设置 `WG_ADMIN_AUTH=true` 启用一次性初始化令牌（`admin.key` 或 `WG_ADMIN_KEY`）与 bcrypt（cost 12）密码认证。登录后签发 12 小时有效的 `HttpOnly; SameSite=Strict` 会话 Cookie；启用 HTTPS 反向代理时通过 `WG_ADMIN_COOKIE_SECURE=true` 开启 `Secure` 属性。开启密码认证时，导出明文凭据需再次确认管理员密码。
- **API Key**：由 CSPRNG 生成（`gw_` 前缀），数据库仅保存 SHA-256 哈希与短前缀，创建时单次返回完整密钥；鉴权支持 `Authorization: Bearer` 与 `x-api-key`，采用恒定时间比较；支持配置静态 `WG_API_KEY`，且启动时校验其与 `WG_ADMIN_KEY` 互不相同。

## 数据库与传输层

- **SQLite 配置**：基于 `database/sql` 与 `modernc.org/sqlite`，启用 WAL 模式、外键约束与 `busy_timeout=5000`，单写连接配置（`MaxOpenConns=1`）。迁移在事务内按 `user_version` 顺序执行，所有上游网络请求均在数据库事务之外完成。
- **出站传输池**：`internal/transport` 维护最多 32 个按代理配置缓存的 `http.Client`，支持系统环境代理、`direct`、HTTP(S) 与 SOCKS5/SOCKS5h（支持全局默认代理与单账号独立代理）。代理 URL 同样经 AES-256-GCM 密封存储，列表返回时掩码认证信息。所有请求禁用自动 HTTP 重定向（`http.ErrUseLastResponse`），配置 10s 拨号/TLS 握手超时及可配置 `ResponseHeaderTimeout`（默认 30s），长流式响应由请求 `Context` 控制超时与取消。

## 请求生命周期

```mermaid
sequenceDiagram
  participant C as AI 客户端
  participant H as HTTP Handler
  participant A as API Key 中间件
  participant G as Gate / Scheduler
  participant P as Provider / Transport
  participant U as 上游接口
  C->>H: 模型请求 + API Key
  H->>A: 恒定时间校验 Key
  A-->>H: 身份上下文
  H->>G: 匹配模型别名与规则、选号并占位
  G->>G: 检查凭据有效期，按需单飞刷新
  G->>P: 构造区域请求并选择出站代理
  P->>U: 发起请求（携带请求 Context）
  U-->>P: SSE 响应流
  P-->>C: 逐帧转发或本地聚合后返回
  C--xH: 客户端断开
  H--xU: Context 级联取消
```

- **401 有限重试**：仅在尚未向下游发送响应体时，若账号持有 Refresh Token，触发单飞刷新并重发一次请求；流式输出一旦开始则不再重放或切换账号。
- **异常与冷却**：上游 401/403(`11140`)/402/429/503 会更新账号健康状态，并解析 `Retry-After`（秒数或 HTTP-date）记录冷却截止时间（`ReadyAt`）。

## 并发调度、单飞刷新与日志

- **账号调度**：`internal/scheduler` 实现有界 `round_robin` 与 `least_connections`，强制执行全局与单账号并发上限；支持基于 `X-Session-ID`（或 `X-Conversation-ID`）与 `keyID` 哈希的粘性绑定（LRU 上限 4096 条，TTL 30 分钟）。粘性绑定的原账号在冷却或满载时直接返回对应限流状态，不在有效期内迁移会话。
- **单飞并发控制**：同一账号的 Token 刷新与模型目录拉取均采用 keyed single-flight 机制，网络调用使用 `context.WithoutCancel` 避免首个客户端取消导致共享刷新中断，等待方仍可响应各自请求 Context 取消；目录拉取另设 4 并发槽位限制。
- **每日签到与后台维护**：`account_checkins` 表按北京时间（UTC+8）自然日持久化各个人账号的随机计划时间、尝试次数与运行中预占状态（原子预占槽位，重启不重复触发；企业账号不参与个人签到）。签到成功或额度同步确认可用余额 `> 0` 时，自动将 `Exhausted` 账号恢复为 `Active`。
- **可观测性与隐私**：`internal/stats` 通过容量 256 的有界队列异步批量写入 `request_logs`（按 `request_id` 去重，定期按保留天数清理）。`log/slog` JSON 日志与数据库仅记录请求 ID、协议、模型、账号 ID、HTTP 状态、TTFT、总耗时、上游实际返回的 token usage 及错误分类，不记录请求/响应正文、Authorization、Cookie、Token、API Key 或代理密码。
