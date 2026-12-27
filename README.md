# WorkBuddy Free Gateway

轻量级 WorkBuddy / CodeBuddy API Gateway。项目基于公开协议线索独立实现，参考项目与未确认行为见 [`docs/research.md`](docs/research.md)。

> Phase 1 已完成：单账号凭据管理、OpenAI Chat Completions、动态模型目录、SSE 和 Tool Calling。已用中国区 OAuth 测试账号完成一次真实目录、Chat、SSE 和工具多轮验收；国际区域和其他账号仍未验证。

## 当前接口

- 管理端：`GET /health`、`GET /admin/api/accounts`、`POST /admin/api/accounts/import`、`POST /admin/api/accounts/oauth/start`、`POST /admin/api/accounts/oauth/{id}/poll`、`DELETE /admin/api/accounts?id=<id>`、`GET/POST /admin/api/keys`、`PATCH /admin/api/keys/{id}`、`DELETE /admin/api/keys/{id}`。
- 模型端：`GET /v1/models`、`POST /v1/chat/completions`。
- `responses`、Anthropic Messages、额度、统计、WebUI 和多账号调度暂未实现。没有可用账号、key 或模型时返回明确错误；不会返回静态假模型或估算 token。上游不接受强制函数对象 `tool_choice`，此形状返回明确的 `unsupported_feature`；字符串 `auto`、`required` 等按上游协议传递。

## 本地运行

要求 Go 1.26 或更新版本。设置独立的管理凭据和模型 API key：

```sh
export WG_ADMIN_KEY="$(openssl rand -hex 32)"
export WG_API_KEY="$(openssl rand -hex 32)"
export WG_DATA_DIR="./data"
go run ./cmd/gateway
```

未设置 `WG_ADMIN_KEY` 时，首次运行会在数据目录创建权限为 `0600` 的 `admin.key`；从该文件读取管理员凭据。设置 `WG_API_KEY` 可直接启用一把环境配置的模型 key；未设置时仍要求 API key 鉴权，只接受通过管理 API 创建的 key，响应只显示一次原值。

管理员端默认监听 `127.0.0.1:8080`，模型 API 默认监听 `127.0.0.1:8081`。两端密钥必须不同；`WG_ADMIN_ADDR`、`WG_API_ADDR` 可单独调整，远程绑定应位于受信 TLS 反向代理之后。`WG_UPSTREAM_TIMEOUT` 默认 `30s`，`WG_DATA_DIR` 默认 `./data`。管理员与模型 API 的凭据互不通用。

### 导入账号

管理接口需要 `Authorization: Bearer $WG_ADMIN_KEY`。import body 接受一份 JSON credential、数组或常见 `{accounts:[...]}` 包，区域字段为 `cn` 或 `intl`：

```sh
curl -X POST http://127.0.0.1:8080/admin/api/accounts/import \
  -H "Authorization: Bearer $WG_ADMIN_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"region":"cn","credential":{"accessToken":"...","refreshToken":"...","account":{"uid":"..."}}}'
```

也可启动浏览器 OAuth：`POST /admin/api/accounts/oauth/start`（`{"region":"cn"}`），在本地浏览器打开返回的 `auth_url`，再用返回的 session `id` 调用 `POST /admin/api/accounts/oauth/{id}/poll`。OAuth state 和 cookie jar 只驻留内存。
Phase 1 仅运行一个账号。数组和账号包逐条返回结果，遇到已有不同账号的记录会报告失败；先删除当前账号，再导入另一个账号。账号表、批量管理和 WebUI 在 Phase 2 实现。
删除当前账号使用 `DELETE /admin/api/accounts?id=<账号 ID>`。

创建模型 API key：

```sh
curl -X POST http://127.0.0.1:8080/admin/api/keys \
  -H "Authorization: Bearer $WG_ADMIN_KEY" \
  -H 'Content-Type: application/json' -d '{"note":"local client"}'
```

`key` 只在创建响应中出现一次。使用 `Authorization: Bearer <key>` 或 `x-api-key: <key>` 访问模型端口。管理端可用 `PATCH /admin/api/keys/{id}` 及 `{"enabled":false}` 停用，或用 `DELETE /admin/api/keys/{id}` 删除。

## 数据保护

凭据使用 AES-256-GCM 加密后存进 SQLite；加密主密钥保存在 SQLite 之外的权限受限文件。备份时必须同时保护数据库与主密钥。请求正文和授权头不写入普通日志。Phase 1 只支持一个活动账号；替换账号前先用管理接口删除当前记录。管理端默认 loopback；远程部署需要 TLS 反向代理及受保护的主机/管理端口。

## 检查

```sh
go test ./...
go vet ./...
go test -race ./...
```

协议证据、边界和阶段计划见 [`docs/`](docs/research.md)。
