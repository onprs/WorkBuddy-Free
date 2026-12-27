# `X-Device-Token` 生成机制静态研究记录

> **记录日期**：2026-12-28  
> **研究性质**：公开分发包静态分析与开源调研记录。本文仅用于理解上游 `X-Device-Token` 校验机理与本项目“只透传合法外部令牌、不伪造”的架构边界，不包含任何令牌伪造、风控绕过或原生库再分发方案。

## 范围、样本与证据边界

本次分析以公开 npm 包 `@tencent-ai/codebuddy-code@2.192.0` 的分发产物为主要一手静态样本，辅以第三方开源实现与安全研究记录进行交叉核对。分析全程仅进行静态读取与反编译，未在宿主机运行原生二进制、未向腾讯上游或图灵盾后端发送探测请求。

### 一手静态样本清单（已静态核对）

| 样本路径（包内相对路径） | 类型 / 架构 | SHA-256 / 摘要信息 |
| --- | --- | --- |
| `package/dist/codebuddy.js`、`package/dist/turing-device-token-worker.js` | Node.js 打包产物 | CLI `2.192.0` 设备指纹调度与子进程隔离代码 |
| `package/product.json` | JSON 配置 | 含 `config.turingSdk.channelId: 400101` |
| `package/harness/dist-server/types/workspace/authentication/lib/common/device-risk-header-provider.d.ts` | TypeScript 声明 | 定义请求头契约、互斥规则与超时常量 |
| `package/vendor/turing/darwin-arm64/turing_sdk.node` | Mach-O 64-bit arm64（1,134,992 B） | `2bc673c02ea30ae4e8328872ae20b7c06add37e173d50ab9c492df108a20411d`，静态链接 TuringShield `2.82.1` |
| `package/vendor/turing/darwin-x64/turing_sdk.node` | Mach-O 64-bit x86_64（1,109,640 B） | 静态链接 TuringShield `2.82.1` |
| `package/vendor/turing/win32-x64/turing_sdk.node` | PE32+ x86_64（140,288 B） | `0fb530645dcc8f70d3b0322b0986ed08c3c36c7092371c14066a9a10a9b5691e`，N-API 桥接层 |
| `package/vendor/turing/win32-x64/TuringShieldSDK.dll` | PE32+ x86_64（2,014,760 B） | `a4e628964abb0c13e8558d5af1e047151e697ada8618faefa205a69802c82bdc`，原名 `TuringShieldSDK_MT.dll` |
| `package/vendor/turing/*/provenance.json` | 构建溯源元数据 | 记录 SDK 版本 `2.82.1`、`buildTarget: BASE_2026-11-27`、源文件 `src/turing_sdk.mm` 与 `src/turing_sdk_win.cc` |

证据标签：**已静态核对**表示直接从上述官方分发包源码或二进制反编译读取；**第三方记录**表示来自开源项目文档或安全社区分析；**未实测**表示依赖上游实时行为且尚未通过真机抓包验证。

---

## 一、请求头契约与调度机制（已静态核对）

1. **请求头互斥约定**
   - 成功头为 `X-Device-Token`，失败头为 `X-Device-Token-Error`（来自 `device-risk-header-provider.d.ts` 与 `buildDeviceRiskHeaders`）。
   - 二者互斥，令牌优先；令牌与错误均为空时省略两个请求头，不发送空串。
   - 错误码做数值化归一：空结果为 `-100004`，客户端侧失败（不支持平台、未配置、原生加载失败、异常）为 `-100005`，子进程采集超时为 `-1001`；仅信任 `WorkBuddyTuringSdk` 域的整数错误码透传。

2. **作用接口与时效策略**
   - CLI 声明 `chat`、`auth/token`、`auth/token/refresh` 为核心携带接口，WebSearch 请求也会透传已有 `X-Device-Token`。
   - 进程启动后异步触发首次采集，内存缓存后按默认 **5 分钟**周期定时刷新（`DEFAULT_REFRESH_INTERVAL_MS = 300000`）；失败时按 **30 秒**起步指数退避至上限 **5 分钟**，单次原生采集请求超时默认 **35 秒**。
   - 首个模型/认证请求允许最多一次有界等待（`DEVICE_RISK_LOOKUP_TIMEOUT_MS = 5000`；官方类型注释记载 Windows 真机首采实测约 `3283ms`，macOS `< 150ms`），落定后所有请求同步 O(1) 读取进程内快照。

3. **平台运行模式差异**
   - 官方 CLI 包 `vendor/turing/` 仅分发 `darwin-arm64`、`darwin-x64`、`win32-x64`，无 Linux 原生二进制；Linux 环境识别为 `unsupported-platform` 并跳过采集。
   - **macOS**：默认启用独立子进程隔离（`dist/turing-device-token-worker.js`，环境变量 `CODEBUDDY_DEVICE_TOKEN_ISOLATION=in-process` 可关闭），通过 stdout `__TURING_RESULT__` 行回传结果；采集期间以 `10ms` 间隔调用 addon 导出的 `pumpMainQueue()` 驱动 Cocoa 主队列，避免阻塞事件循环或因缺少 RunLoop 死锁。
   - **Windows**：在进程内通过 N-API 异步工作线程调用 `turing_sdk.node`，后者动态加载同目录 `TuringShieldSDK.dll`，调用唯一导出函数 `createTSObject` 获取 `ITuringShieldImpl` 单例，经虚表偏移 `+0x18` 拉取令牌、`+0x30` 释放原生缓冲。

---

## 二、原生接口与渠道号矩阵

### 1. N-API 导出接口（已静态核对）

- **WorkBuddy 桌面端 / CodeBuddy CLI（`turing_sdk.node`）**：
  - `configure(channelId, productName?, productVersion?, keychainStorageEnabled?, tmfServerUrl?)`：Windows 端初始化完成后禁止变更 `channelId`。
  - `fetchDeviceToken({ usingCachedMessage, includesOutdatedMessage, includesDeviceInfo, timeoutMs })`：返回 Promise，解析为 `v3:...` 字符串；CLI 默认传入 `usingCachedMessage: true`、`includesOutdatedMessage: true`、`includesDeviceInfo: true`。
- **VSCode 扩展（第三方记录）**：使用独立原生包 `@tencent/turing-shield-sdk@1.6.3`，导出 `initialize(...)` 与 `fetchRiskDetect(...)`。

### 2. 官方渠道号与区域变体（综合已静态核对与第三方记录）

| 客户端 / 渠道 | 原生组件形态 | 渠道号 `channelId` | TMF 后端网关 | 证据来源 |
| --- | --- | --- | --- | --- |
| CodeBuddy CLI `2.192.0` | `vendor/turing/<platform>/turing_sdk.node`（Windows 另附 `TuringShieldSDK.dll`） | 默认 `400101`（国内渠道可覆写为 `109137`） | 默认 `https://tdid.m.qq.com/tmf` | `product.json` + 二进制（已静态核对）；国内覆写为第三方记录 |
| WorkBuddy 桌面端（CN `5.13.2`） | `native/turing-sdk`（`variant: domestic`） | `109144` | `https://tdid.m.qq.com/tmf` | 第三方记录 |
| WorkBuddy AI 桌面端（Intl `5.13.4`） | `native/turing-sdk`（`variant: overseas`） | `400111` | `https://www.turingfraud.net` | 第三方记录 |
| VSCode 扩展 / IDE | `@tencent/turing-shield-sdk@1.6.3` | CN `109137` / 海外 `400101` | 按区域配置 | 第三方记录 |

---

## 三、`X-Device-Token` 的格式与三阶段生成流程（已静态核对）

以下流程基于 `darwin-arm64/turing_sdk.node`（保留完整 Objective-C 方法符号）反编译还原，并在 `win32-x64/TuringShieldSDK.dll` 中核对到相同的双 RSA-2048 公钥、固定盐值、TMF 端点、`v3:` 与 `#0#` 标识以及 `AES-256-CBC` / `XXTEA` / `JCE` 处理路径。

### 总体格式

```text
v3:<Base64(主体封装包)>
v3:<Base64(主体封装包)>#0#<Base64(加密设备信息块)>
```

- 当 `includesDeviceInfo = false` 或设备块为空时，仅包含前缀为 `v3:` 的主体封装包；
- 官方默认开启 `includesDeviceInfo = true`，在主体后直接拼接 `#0#<Base64>` 加密设备信息块。

### 阶段 1：在线获取基础风险票据（TMFShark 协议）

1. SDK 优先读取本地未过期缓存的 `TuringRiskTokenBASE`（CLI 默认禁用 Keychain 持久化）。
2. 缓存缺失或过期时，采集设备与运行环境特征，使用 **Tars/JCE** 二进制序列化组装为 **TMFShark** 数据包（`MTMFShark.CSShark` / `CSSashimi` / `MCommon.TMFGuidInfo`）。
3. 通道层使用二进制内置的**第一把 RSA-2048 公钥**完成握手与加密，经 HTTPS 发往 `https://tdid.m.qq.com/tmf`（海外配置为 `https://www.turingfraud.net`；事件上报指向 `https://tdid.m.qq.com/event/report`）。
4. 图灵盾后端校验后下发 `TuringRiskTokenBASE`，包含服务端签发的短期风控票据 `message`、有效期 `timeout` 以及会话加密密钥 `signKey`。

### 阶段 2：封装 `v3:` 主体段（在线模式与离线降级双路径）

SDK 构造 V3 **JCE/Tars** 结构体，写入当前 Unix 时间戳、场景标志位及基础元数据 Map（平台 `"apple"` / `"windows"`、设备型号、`channelId`、`bundleId` 等），再按是否持有有效在线票据分两条路径封装：

1. **正常在线模式（`isDowngraded = false`）**
   - 将阶段 1 服务端下发的 `message` 票据写入 V3 JCE 结构体并序列化；
   - 在字节流头部追加 1 字节 `0x0a`，调用 **zlib `deflate`** 压缩；
   - 使用固定 16 字节盐值拼接 **8 字节大端时间戳**组成 24 字节密钥，对压缩字节执行带尾部 4 字节原长编码的 **XXTEA** 加密（标准 `0x9e3779b9` 常量与 `52/n + 6` 轮）；
   - 拼接为 `[1B 模式标志] || [8B 大端时间戳] || [XXTEA 密文]`，整体 Base64 编码后加前缀 `v3:`。

2. **本地降级模式（`isDowngraded = true`，在线签发失败或超时时触发）**
   - 实时采集全量本地设备与环境特征（并附带失败域、错误码与描述）写入 V3 JCE 结构体，并在本地生成 32 字节随机 `signKey`；
   - 同样前置 1 字节 `0x0a` 并执行 **zlib `deflate`** 压缩；
   - 改用**混合加密**：生成 20 字节随机密钥，头部写入 1 字节标志 `0x01`，使用二进制内置的**第二把 RSA-2048 公钥**以 **RSA PKCS#1 v1.5** 加密这 20 字节密钥（产生 256 字节密文），再用该 20 字节密钥对压缩后的全量 JCE 载荷执行 **XXTEA** 加密；
   - 拼接为 `[0x01] || [256B RSA 密文] || [XXTEA 密文]`，整体 Base64 编码后加前缀 `v3:`；
   - macOS 端包含长度裁剪逻辑：若降级包 Base64 长度 `>= 12001` 字节（`0x2ee1`），按可丢弃字段列表逐项剔除后递归重打包。

### 阶段 3：附着 `#0#` 设备信息块（`includesDeviceInfo = true`）

1. 调用 `_TuringShieldEnvironmentGetDeviceInfoBASE()`（Windows 为对应实现）采集当前设备环境字典（系统版本、时区、开机时长、网络可达性与接口列表、Bundle ID 与版本、屏幕分辨率、当前时间戳等），序列化为 JSON；
2. 对 JSON 字节执行 **zlib `deflate`** 压缩；
3. 计算 32 字节对称密钥 `key = SHA-256(UTF-8(signKey))`，生成 16 字节随机 IV，执行 **AES-256-CBC（PKCS#7 填充）** 加密；
4. 拼接 `IV(16B) || Ciphertext`，经 Base64 编码并格式化为 `#0#<Base64>`，追加到 `v3:<Base64>` 尾部。

### 令牌长度差异成因

- 正常在线模式仅封装服务端短票据与基础元数据，实测常见长度约 **1,054–1,250 字节**（第三方记录）。
- 进入降级全量特征上报，或在 Windows 桌面端携带完整软硬件资产画像及加密设备信息块时，体积可达 **28–38 KB**（第三方记录），因此各类外部网关通常放宽单头校验上限至 **128 KiB（131,072 字节）**。

---

## 四、双端采集维度与二进制保护特征（已静态核对）

| 维度 | macOS (`darwin-arm64/turing_sdk.node`) | Windows (`TuringShieldSDK.dll`) |
| --- | --- | --- |
| 网络栈 | `NSURLSession`（`TSNetworking+TMFShark.m`） | `WINHTTP.dll`、`DNSAPI.dll`、`WS2_32.dll` |
| 密码库 | Apple Security / CommonCrypto（`SecKeyCreateEncryptedData`、`CCCrypt`、`CC_SHA256`、`SecRandomCopyBytes`）+ 内置 XXTEA / zlib | `bcrypt.dll`、`CRYPT32.dll`、`WINTRUST.dll` + 内置 XXTEA / zlib |
| 系统与硬件采集 | 机型、系统版本/构建号、总内存、启动与运行时间、屏幕分辨率、网络状态与默认路由网卡、Bundle 信息、已加载与注入动态库列表、调试/虚拟机/沙盒/越狱检测 | 注册表（`Uninstall` 软件清单、`Cryptography`、`SQMClient`）、TPM 命令（`tbs.dll: Tbsip_Submit_Command`）、`SETUPAPI` 硬件属性、`dxgi.dll`、`IPHLPAPI` 网卡与 TCP 连接表、服务与事件日志、SID、`USER32` 显示器/光标/窗口/消息钩子 |
| 反逆向保护 | 保留 Objective-C 方法名与类元数据；XXTEA 核心函数引入 MBA 算术混淆 | 核心逻辑经过 **OLLVM 控制流平坦化**混淆 |

---

## 五、对本项目的结论与未实测边界

1. **架构结论**：
   - `X-Device-Token` 的正常在线票据与 `signKey` 由图灵盾服务端通过 TMFShark 实时签发；离线降级包与 TMFShark 握手均受腾讯服务端持有私钥的双 RSA-2048 公钥保护，且后端关联校验硬件环境特征与 `channelId`。
   - 官方未提供 Linux 原生 TuringShield SDK。
   - 本项目维持 [protocol.md](protocol.md) 既定原则：网关不实现、不内置、不伪造设备令牌，仅在用户从自身合法安装的官方客户端提供真实令牌时进行校验和透传；无令牌时省略该请求头。

2. **未实测边界**：
   - 上游服务端对“正常在线 `v3:` 票据”与“本地降级 `v3:` 令牌”的具体接受策略与风控评分阈值属于服务端黑盒逻辑，尚未通过真机抓包验证。
   - 国内区（`cn`）与国际区（`intl`）各接口在不同账号状态、不同 `channelId` 下的实时校验策略可能随上游发布动态调整，本文记录仅对应 2026-12-28 观察到的 `@tencent-ai/codebuddy-code@2.192.0` 与公开资料状态。
   - WorkBuddy 桌面端 `5.13.x` 的原生二进制未单独解包比对，其渠道号与变体标注采信第三方开源项目记录。
