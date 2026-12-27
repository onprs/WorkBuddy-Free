# WorkBuddy API Gateway

将已获授权的 WorkBuddy / CodeBuddy 多账号接入 OpenAI Chat Completions、OpenAI Responses 和 Anthropic Messages 兼容客户端。提供中文管理后台、多账号调度、模型目录、账号状态、请求统计、API Key 和出站代理配置。

> 管理后台、账号调度、三种 API 协议适配、统计和容器均已实现。中国区真实 OAuth/Chat/SSE/tool 多轮已验收；国际区已完成真实 OAuth、模型目录、Chat 非流式与 SSE 验证，Chat 支持透传用户合法提供的原生桌面端 `X-Device-Token`。所有账号须由使用者本人合法授权。

## Docker Compose 部署

要求 Docker Engine 与 Docker Compose v2。在项目源码根目录运行：

```sh
docker compose up -d --build
```

默认数据保存在 Compose 命名卷 `workbuddy-data`；管理端和模型 API 只绑定到宿主机 `127.0.0.1`：

- 管理后台：<http://127.0.0.1:8080>
- API Base URL：`http://127.0.0.1:8081/v1`
- 健康检查：<http://127.0.0.1:8080/health>

首次启动会在持久数据卷生成一次性管理员初始化令牌，初始化成功后只接受 Cookie 管理会话；它不用于管理 API 请求。读取令牌：

```sh
docker compose exec workbuddy cat /data/admin.key
```

在管理后台用该令牌设置管理员密码。管理员密码保存在 SQLite 的 bcrypt hash 中，登录使用 HttpOnly、SameSite=Strict 会话 Cookie。初始化后，令牌不能再次初始化账号；容器数据卷不要公开共享。启用 TLS 反向代理后，在项目 `.env` 设置 `WG_ADMIN_COOKIE_SECURE=true`，随后重启服务。

## 账号管理

管理后台可通过中国区/国际区 OAuth 授权，或导入 JSON 单账号、账号数组、常见 `{accounts:[...]}` 凭据包。OAuth 在用户浏览器完成，不会要求管理后台输入上游密码。导入提供预览、重复账号更新、逐条失败原因；凭据存入 SQLite 前使用独立 master key 做 AES-256-GCM 加密。

国际站部分渠道的 Chat 请求需要原生桌面端 `X-Device-Token`。网关不生成或伪造该令牌，仅在用户合法提供时透传：可用凭据 JSON 的 `device_token`/`deviceToken` 字段、环境变量 `WG_INTL_DEVICE_TOKEN`，或由外部程序定时刷新的 `WG_INTL_DEVICE_TOKEN_FILE`（单文件，或按账号 UID 命名的目录文件）。未配置时请求不携带该头，上游返回的业务码 `11128` 会以渠道校验错误呈现。

账号表支持备注、搜索、状态、批量启停/删除/状态检测、刷新凭据和额度查询。凭据导出需要再次确认管理员密码，并且会返回明文 JSON；只在受信任设备保存导出文件。

模型选择支持 Round Robin、Least Connections、单账号/全局并发上限和会话粘性。上游未返回的额度、token usage、上下文长度不会按零或固定常量补造。账号错误、限流、失效凭据和请求失败按实际上游响应记录。

## API Key

默认没有固定 API Key。登录管理后台后打开 **API 密钥** 创建密钥；完整值仅在创建对话框显示一次。支持 `Authorization: Bearer <key>` 和 `x-api-key: <key>`。管理密码与模型 API Key 相互独立。

```sh
curl http://127.0.0.1:8081/v1/models \
  -H "Authorization: Bearer $WORKBUDDY_API_KEY"

curl http://127.0.0.1:8081/v1/chat/completions \
  -H "Authorization: Bearer $WORKBUDDY_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"model":"<可用模型 ID>","messages":[{"role":"user","content":"你好"}],"stream":false}'
```

## 协议能力和明确边界

| 下游协议 | 支持范围 |
|---|---|
| OpenAI Chat Completions | 流式/非流式、文本多轮、reasoning 字段、并行工具调用与回传、上游真实 usage |
| OpenAI Responses | 文本输入/指令、function tools、输入输出工具回传、流事件和实际 usage |
| Anthropic Messages | 文本多轮、Tool Use/Tool Result、并行工具事件和实际 usage |
| Anthropic `count_tokens` | 不支持；返回 `501`，不估算 token |

上游不支持的字段、图片、内置工具、无法保真的协议能力会明确拒绝。强制函数对象形式的 OpenAI `tool_choice` 在真实上游返回业务错误；网关返回 `unsupported_feature`。Anthropic 的工具选择等不可保真形态会拒绝。没有实际 usage 时响应中省略计数。

## 网络与安全

管理端和模型 API 可分别设置监听地址。通过 TLS 反向代理向互联网开放管理后台时，需启用 secure cookie，并保护上游账号与数据卷。账号 Token 和代理 URL 认证信息加密保存在 SQLite；主密钥与数据库分开保存在 `/data/master.key`。备份时应在受控环境同时备份数据库和主密钥，避免把密钥放进 Git、公开备份或第三方服务。

代理配置支持直连、HTTP(S)、SOCKS5/SOCKS5h；代理密码只保存在加密数据库中，界面仅显示掩码。额度接口基于已记录的只读上游行为，不修改额度或账号状态。

## 单二进制构建

要求 Go 1.26+、Node.js 22+ 和 npm：

```sh
make build
./bin/workbuddy
```

目标平台二进制：

```sh
make linux-amd64
make linux-arm64
```

管理后台静态文件会嵌入带 `webui` 构建标签的二进制。默认端口为 8080 和 8081，数据目录为当前目录 `data/`。配置项可参考 `.env.example`，管理后台初始化令牌位于 `data/admin.key`。

## 验证

```sh
cd web && npm ci && npm run typecheck && npm run build
cd ..
go test ./...
go vet ./...
go test -race ./...
```

上游协议资料、验证证据、许可边界与未验证范围见 [`docs/research.md`](docs/research.md)、[`docs/protocol.md`](docs/protocol.md) 和 [`docs/roadmap.md`](docs/roadmap.md)。测试环境 Mock 通过不等于任意账号、区域或未来上游版本已验证。
