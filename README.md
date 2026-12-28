# WorkBuddy API Gateway

将已授权的 WorkBuddy / CodeBuddy 多账号接入 OpenAI Chat Completions、OpenAI Responses 与 Anthropic Messages 兼容客户端，并提供中文 Web 管理后台。

主要功能包括：

- 浏览器 OAuth 登录授权（中国区 / 国际区）、失效账号快捷重新授权与多格式 JSON 凭据导入导出
- 多账号管理、分组与标签、状态检测、自动刷新、每日签到、额度感知耗尽标记与恢复
- 动态模型目录聚合（含识图、推理、工具调用能力标注）、模型启用控制与别名映射
- 轮询、最少并发、最早到期优先与按剩余积分加权调度，支持跨号自动故障切换与会话粘性模式
- API Key 按区域与分组/标签隔离、请求日志与统计概览、运维健康指标与出站代理配置（直连 / HTTP(S) / SOCKS5 / SOCKS5h）

## Docker Compose 部署

要求：已安装 Docker Engine 与 Docker Compose v2。

1. 克隆仓库并进入项目根目录，启动服务：

   ```sh
   docker compose up -d --build
   ```

2. 服务默认仅绑定宿主机回环地址 `127.0.0.1`，数据持久保存在命名卷 `workbuddy-data`：

   - 管理后台：<http://127.0.0.1:8080>
   - 模型 API Base URL：`http://127.0.0.1:8081/v1`
   - 健康检查：<http://127.0.0.1:8080/health>

3. 本地回环访问默认无需设置管理员密码，打开管理后台即可直接使用。如通过 HTTPS 反向代理对外开放管理后台，请在项目根目录 `.env` 文件中启用登录保护、安全 Cookie 及可信代理网段并重启容器：

   ```env
   WG_ADMIN_AUTH=true
   WG_ADMIN_COOKIE_SECURE=true
   WG_TRUSTED_PROXIES=127.0.0.1,::1,172.16.0.0/12
   ```

   重启容器使配置生效：

   ```sh
   docker compose up -d
   ```

   随后查看首次启动生成的一次性初始化令牌，并在登录页设置管理员密码（12–72 字节）：

   ```sh
   docker compose exec workbuddy cat /data/admin.key
   ```

## 账号管理

打开管理后台后，可在 **账号管理** 页面通过以下方式添加账号：

- **OAuth 授权**：选择中国区（`cn`）或国际区（`intl`），支持中国区先退出网页当前账号再登录、复制链接至无痕窗口打开，并在授权后预览确认账号再写入或更新凭据。
- **JSON 导入**：支持单账号对象、账号数组或 `{ "accounts": [...] }` 格式，支持导入前预览、重复账号凭据更新与逐条状态反馈。

账号列表支持备注、搜索筛选、状态查看、今日签到状态展示，以及单账号签到与批量启停、连通检查、刷新凭据、查询额度、每日签到、成长福利维护和删除。可在 **系统设置** 中开关每日自动签到（按北京时间窗口随机错峰执行）、定期额度同步及中国区成长福利维护；额度恢复后原耗尽账号将自动恢复参与调度。导出凭据时请确认风险并妥善保存明文 JSON 文件。

### 国际站 `X-Device-Token`

部分国际区渠道的 Chat 请求需要桌面端客户端的 `X-Device-Token`。网关支持以下三种提供方式（按优先级从高到低读取）：

1. 环境变量 `WG_INTL_DEVICE_TOKEN`
2. 环境变量 `WG_INTL_DEVICE_TOKEN_FILE`（支持热读取；设为目录时按账号 UID 匹配 `<uid>.txt` 或 `<uid>` 文件）
3. 账号凭据 JSON 中的 `device_token` 或 `deviceToken` 字段

令牌须为单行可见 ASCII 字符，长度上限为 131072 字节（128 KiB）。未配置时，请求省略该请求头。

## API Key 与调用示例

系统默认未内置模型调用密钥。请在管理后台 **API 密钥** 页面创建密钥（完整密钥仅在创建时显示一次），支持为每把密钥限定可调度的区域（`cn` / `intl`）与账号分组/标签（默认不限），也可通过环境变量 `WG_API_KEY`（至少 32 字节）配置静态密钥。

请求鉴权支持 `Authorization: Bearer <key>` 与 `x-api-key: <key>`。

```sh
curl http://127.0.0.1:8081/v1/models \
  -H "Authorization: Bearer $WORKBUDDY_API_KEY"

curl http://127.0.0.1:8081/v1/chat/completions \
  -H "Authorization: Bearer $WORKBUDDY_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"<可用模型 ID>","messages":[{"role":"user","content":"你好"}],"stream":false}'
```

## 协议与能力范围

| 接口 | 支持范围 |
|---|---|
| `GET /v1/models` | 动态聚合当前 API Key 权限范围内可用账号的模型列表、能力标注（识图 / 推理 / 工具调用），支持启停控制与别名映射 |
| `POST /v1/chat/completions` | 流式 / 非流式文本与图片（`image_url`，支持 base64 与 HTTP(S) 链接）多轮对话、`reasoning_content` 透传、并行工具调用与回传、usage 返回 |
| `POST /v1/responses` | 文本与 `input_image` 输入、指令、function tools、工具回传、流式事件与 usage；可在系统设置开启兼容模式与 `reasoning` 思考输出 |
| `POST /v1/messages` | 文本与 `image` 输入、Tool Use / Tool Result、并行工具事件与 usage；可在系统设置开启兼容模式与 `thinking` 思考映射 |
| `POST /v1/messages/count_tokens` | 暂不支持，固定返回 `501` |

`/v1/messages` 与 `/v1/responses` 默认采用严格模式，可在管理后台 **系统设置** 中按需开启协议兼容模式、思考内容透传及强制指定工具降级为 `"required"`。当前暂不支持音频、文件类非图片多模态输入及服务端内置工具。

## 从源码构建

要求：Go 1.26+、Node.js 22+ 与 npm。

在项目根目录构建包含前端控制台的可执行文件：

```sh
make build
./bin/workbuddy
```

交叉编译 Linux 平台二进制：

```sh
make linux-amd64
make linux-arm64
```

直接运行二进制文件时，默认监听 `127.0.0.1:8080` 与 `127.0.0.1:8081`，数据保存在当前目录 `./data`；若设置 `WG_ADMIN_AUTH=true`，初始化令牌位于 `data/admin.key`。

## 配置与数据安全

- 环境变量说明见 [`.env.example`](.env.example)，可配置监听地址（`WG_ADMIN_ADDR`、`WG_API_ADDR`）、数据目录（`WG_DATA_DIR`）、超时参数（`WG_UPSTREAM_TIMEOUT`、`WG_SHUTDOWN_TIMEOUT`）、主密钥（`WG_MASTER_KEY`）及初始化/调用密钥。
- 出站代理支持直连、系统环境代理、HTTP(S) 与 SOCKS5 / SOCKS5h，可在 **网络代理** 中配置全局默认代理或为单个账号指定独立代理。
- 备份数据时需同时保存数据目录中的 `gateway.db` 与 `master.key`，并确保数据卷与备份文件处于受控存储环境中。

更多架构设计、协议细节与研究记录见 [`docs/`](docs/)。
