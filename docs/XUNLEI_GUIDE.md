# 迅雷云盘驱动接入指南

本仓库新增 `internal/provider/xunlei`，直接实现 `provider.Backend`，不经过 rclone。
驱动使用迅雷 Android 客户端同源的云盘协议，支持刷新 token、分页列举、下载 Range、
服务端移动/重命名、服务端复制、S3/OSS 分片直传与 GCID 快速上传。

## 1. 协议选型结论

| 方案 | 入口 | 登录 | 文件 API | 结论 |
| --- | --- | --- | --- | --- |
| OpenList `drivers/thunder` | `api-pan.xunlei.com/drive/v1` | 账号密码 + captcha 签名 / refresh_token | 官方 Android 客户端协议，S3 直传 | 采用为主实现 |
| OpenList `drivers/thunder_browser` | `x-api-pan.xunlei.com/drive/v1` | 浏览器客户端账号密码 | 浏览器空间 / 超级保险箱 | 仅参考字段与上传响应 |
| OpenList `drivers/thunderx` | `api-pan.xunleix.com/drive/v1` | 迅雷 X 客户端账号密码 | 另一套 client_id / 签名算法 | 不采用，避免三套客户端指纹并存 |

主实现选择 `thunder` 的原因：

- 它是迅雷 Android 官方客户端使用的云盘入口，支持 `refresh_token` 刷新，适合长期运行的 NAS 同步。
- 上传返回临时 S3/OSS 凭据，可直接用纯 Go SigV4 分片上传，不需要 AWS SDK。
- 文件模型提供 `id`、`parent_id`、`hash`（GCID）、`web_content_link`，能满足同步引擎的
  FileID、服务端移动、下载 Range 和哈希展示需求。
- `thunder_browser` 的超级保险箱和 `thunderx` 的独立 client_id 不是通用云盘同步必需能力，
  同时接入会增加设备指纹、验证码和 token 绑定的维护面。

迅雷开放平台（`open.xunlei.com`）公开的是下载 SDK、微应用和登录 Token 签发，不公开云盘
文件管理 API。因此文件协议属于客户端私有协议，必须按“可能随客户端版本变化”对待。

## 2. 已实现能力

- `Capabilities`：`HasFileID=true`、`SupportsServerMove=true`、`SupportsDelta=false`、
  `SupportsSetModTime=false`、`PreferredHash=gcid`。
- `List` / `Stat`：按 `parent_id` 分页，默认 `limit=100`，过滤回收站与未完成上传，检测重复分页 token。
- `Put`：先流式计算 GCID，再创建 `UPLOAD_TYPE_RESUMABLE` 会话；若服务端直接返回完成文件则走秒传，
  否则使用 `internal/provider/s3` 的纯 Go SigV4 + multipart 逻辑直传。
- `Open`：获取 `web_content_link` 后通过 HTTP `Range` 下载；服务端忽略 Range 返回 200 时本地丢弃前缀。
- `Mkdir` / `Delete` / `Move` / `Copy`：分别对应 `/files`、`/files/{id}/trash`、
  `/files:batchMove` + `PATCH /files/{id}`、`/files:batchCopy`。
- 认证：`refresh_token` 优先；也接受 `access_token` 直填。刷新使用互斥锁单飞，成功后通过
  `CredentialPersistFunc` 持久化新的 access/refresh token 与过期时间。
- 验证码：内置 Android 客户端 captcha 签名算法链，收到 `error_code=9` 时调用
  `/shield/captcha/init` 刷新 `captcha_token` 并重试一次；若服务端返回人工验证 URL，
  返回 `ErrRecoveryRequired`。
- 错误分类：401 / 4121 / 4122 / 10 / 16 → `ErrAuthExpired`；404 → `ErrNotFound`；
  429 → `provider.RateLimitError` + `AdaptivePacer.OnRateLimit`；验证码 / 风控 / 上传凭据失效 →
  `ErrRecoveryRequired`；不支持的操作 → `ErrUnsupported`。

## 3. 配置字段

| 字段 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `refresh_token` | 二选一 | 空 | 推荐。长期凭据，刷新后自动轮换并持久化 |
| `access_token` | 二选一 | 空 | 短期凭据。无 refresh_token 时 401 后无法自动恢复 |
| `token_expires_at` | 否 | 空 | RFC3339。为空时按 401 触发刷新 |
| `client_id` | 否 | `Xp6vsxz_7IYVw2BB` | 迅雷 Android 客户端公开 client_id |
| `client_secret` | 否 | `Xp6vsy4tN9toTVdMSpomVdXpRmES` | 与 client_id 配套 |
| `client_version` | 否 | `8.31.0.9726` | 参与验证码签名 |
| `package_name` | 否 | `com.xunlei.downloadprovider` | 参与验证码签名 |
| `device_id` | 否 | 自动生成 | 建议保留。为空时生成 32 位 MD5 并写回配置 |
| `captcha_token` | 否 | 空 | 收到验证码错误后可自动刷新；也可手工填入 |
| `captcha_algorithms` | 否 | Android 默认算法链 | 逗号分隔，仅协议变化时覆盖 |
| `captcha_sign` / `captcha_timestamp` | 否 | 空 | 与 `captcha_algorithms` 二选一，兼容固定签名 |
| `root_folder_id` | 否 | 空 | 迅雷根目录 ID |
| `space` | 否 | 空 | 普通个人云盘留空；设备空间场景才填写 |
| `api_base_url` | 否 | `https://api-pan.xunlei.com/drive/v1` | 仅测试或代理网关使用 |
| `auth_base_url` | 否 | `https://xluser-ssl.xunlei.com/v1` | 仅测试或代理网关使用 |
| `upload_concurrency` | 否 | `3` | 单文件分片并发，最大 16 |
| `upload_chunk_size_mb` | 否 | `8` | 分片大小，最小会被 S3 包钳制到 5 MiB |

## 4. 根代理接线步骤

后端已经完成注册，根代理只需要把 UI 接上：

1. 在 `web/src/lib/format.ts` 的 `DriverKey` 增加 `'xunlei'`，并在 `DRIVER_META` 增加：
   `label: '迅雷云盘'`、`shortLabel: '迅雷'`、`color: 'blue'`、`subtitle: '客户端 Token · S3 直传'`。
2. 在 `web/src/lib/cloudsync.ts` 的 `DRIVER_ORDER` 增加 `'xunlei'`，
   `PROVIDER_CATEGORIES.xunlei = 'cloud'`。
3. 在 `CreateConnectionWizard.tsx` 中引入：

   ```tsx
   import XunleiAuthFields, { DEFAULT_XUNLEI_AUTH_VALUES } from './XunleiAuthFields';
   ```

   在 `DriverAuthState` 中增加 `xunlei: XunleiAuthValues`（或单独一个 state），
   driver 为 `xunlei` 时渲染：

   ```tsx
   <XunleiAuthFields
     values={auth.xunlei}
     onChange={(patch) => setAuth((prev) => ({ xunlei: { ...prev.xunlei, ...patch } }))}
     errors={xunleiErrors}
     onVerify={async (payload) => {
       const result = await api.verifyXunlei(payload);
       // 根据 result.valid / result.error 展示提示
     }}
   />
   ```

   创建连接时把 `toXunleiConfigPayload(values)` 合并进 `config`。编辑连接时同样使用该函数，
   后端会保留 `********` 或空字符串对应的旧密钥。
4. 在 `web/src/lib/api.ts` 增加 `verifyXunlei(payload)`，请求
   `POST /api/v1/remotes/xunlei/verify`。该接口后端已实现，返回 `{ valid: true }` 或错误。
5. 默认代理策略应与国内云盘一致：`getDefaultProxyForDriver('xunlei')` 返回 `'direct'`；
   默认 QPS 使用 3.0。

注意：不要修改 `DriverAuthState` 的既有字段语义。本组件只依赖自己的
`XunleiAuthValues`，可以单独接入，避免与其它驱动的并行改动冲突。

## 5. 验证与风险

- 已使用 `httptest` 覆盖：登录刷新与持久化、401/429 映射、验证码签名与刷新、分页、
  stat 缺失、mkdir/move/copy/delete、下载 offset、multipart 直传。
- 未使用真实迅雷账号验证：真实 token 刷新、设备绑定、验证码、S3 临时凭据和实际限频
  仍需真机/真实账号联调。
- 迅雷云盘文件 API 不是公开开放平台接口，客户端版本升级可能改变：
  `client_id`、验证码算法链、`upload_type` 字段或 S3 endpoint 行为。
- 删除当前通过 `/trash` 进入迅雷回收站，不做永久删除。
- 未实现账号密码 / 扫码登录。密码登录需要客户端 core login、设备签名和人工验证码，
  在 NAS 无人值守场景不可靠；建议从可信客户端导出 `refresh_token`。
- 未实现跨重启的迅雷上传会话恢复：S3 分片状态可恢复，但迅雷签发的临时 S3 凭据会过期，
  驱动不会把临时密钥写入磁盘。进程内重试与 multipart 断点续传可用。
- `PreferredHash=gcid` 表示后端能返回 GCID，但同步引擎本地没有 GCID 计算器，
  因此本地/远端一致性仍主要依赖大小与 mtime；不要把 GCID 当作通用校验和。
