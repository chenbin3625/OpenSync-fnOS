# PikPak 驱动接入指南

本文档面向后续负责 UI 接线的根代理，说明 PikPak 后端的协议实现、配置字段、验证方式与已知限制。

## 1. 实现定位

- 驱动名：`pikpak`
- 后端包：`internal/provider/pikpak`
- 能力：文件 ID、MD5、服务端 move/copy、分页列举、下载 Range、OSS 分片上传与跨重启断点续传
- 不支持：`SetModTime`、Delta 游标；`Capabilities` 中已如实标记为 `false`
- 依赖：仅 Go 标准库与仓库已有 `provider` 抽象，未引入 AWS SDK v2

协议调研对比了以下实现（仅对比行为与协议事实）：

| 实现 | 可借鉴点 | 未直接采用 |
| --- | --- | --- |
| rclone `backend/pikpak` v1.76.x | Web 客户端 OAuth、GCID、分页 filters、batchMove/Copy/Delete、媒体直链 | AWS SDK v2 分片实现 |
| OpenList `drivers/pikpak` | Android/Web/PC 三种 client profile、GCID 秒传、OSS 分片参数 | AGPL 源代码（仓库 CONTRIBUTING 要求洁净室实现，未复制） |
| 52funny/pikpakcli | Refresh Token 优先、captcha 初始化、OSS V1 HMAC-SHA1 分片、Range 下载 | CLI/配置框架 |

最终采用 rclone + pikpakcli 的协议层实现思路，独立适配 `provider.Backend`；OpenList 仅用于行为对比，不复制其代码。

参考入口：

- <https://github.com/rclone/rclone/tree/master/backend/pikpak>
- <https://github.com/OpenListTeam/OpenList/tree/main/drivers/pikpak>
- <https://github.com/52funny/pikpakcli>

## 2. 配置字段

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `refresh_token` | 推荐 | PikPak OAuth Refresh Token，优先使用，可绕开登录验证码 |
| `access_token` | 可选 | 临时 Access Token；缺少 Refresh Token 时使用 |
| `username` | 用户名密码模式必填 | 手机号或邮箱 |
| `password` | 用户名密码模式必填 | PikPak 密码 |
| `device_id` | 可选 | 32 字符设备 ID；留空自动生成并随续期持久化 |
| `captcha_token` | 可选 | 登录/风控验证码 token；触发人工验证时由用户粘贴 |
| `platform` | 可选 | `web`（默认）/`android`/`pc` |
| `root_folder_id` | 可选 | 仅连接某个 PikPak 目录时填写；留空为网盘根目录 |
| `user_agent` | 可选 | 覆盖客户端 User-Agent |
| `upload_concurrency` | 可选 | OSS 分片并发，默认 4，后端限制 1–16 |
| `api_base_url` | 测试用 | Drive API 覆盖地址 |
| `auth_base_url` | 测试用 | 认证 API 覆盖地址 |

敏感字段：`password`、`refresh_token`、`access_token`、`captcha_token` 由 `store.MaskRemoteSecrets` 自动脱敏；代码不会把凭据写入日志或错误消息。

## 3. 后端行为

### 认证与令牌

- 登录流程：`POST /v1/shield/captcha/init` → `POST /v1/auth/signin`
- 刷新流程：`POST /v1/auth/token`
- `refresh_token` 失效（4126）且存在用户名密码时自动回退完整登录
- `provider.PikPakSession` 按 remote ID + revision 共享；刷新在会话锁外单飞执行，等待者复用同一结果
- 访问令牌、刷新令牌、过期时间、device ID、captcha token 通过 `NewCredentialUpdater` 持久化
- 代理诊断设置 `SkipCredentialRefresh` 时不会消耗 Refresh Token

### 列表与下载

- `GET /drive/v1/files`，`limit=500`，`filters` 过滤 `PHASE_TYPE_COMPLETE` / 未删除
- 支持 `next_page_token` 全量分页；重复令牌或重复条目返回 `ErrRemoteChanged`
- 下载先取 `links.application/octet-stream`，回退 `web_content_link` 与媒体链接
- `Open(offset)` 使用 `Range: bytes=N-`；服务端忽略 Range 时返回 `provider.ErrUnsupported`，由同步引擎安全回退到 0 重下

### 上传

1. 计算 GCID（PikPak 自定义分块 SHA-1），创建 `UPLOAD_TYPE_RESUMABLE` 任务
2. 若返回 `PHASE_TYPE_COMPLETE`，视为秒传成功
3. 否则使用返回的 STS 参数执行 Aliyun OSS V1 签名分片上传
4. 分片大小默认 8 MiB；文件较大时自动扩大，保证不超过 10,000 片
5. `provider.WithUploadResumePath` 存在时，上传 ID、OSS 参数、已完成分片持久化到 0600 状态文件；重启后校验远端 pending 文件并只补传缺失分片
6. OSS 临时凭据过期时取消旧 OSS 会话、清理 pending 文件并重新创建上传任务
7. 上传使用临时文件名，成功后再改名到目标；覆盖旧文件时先将旧文件放入回收站

### 变更操作

- `Mkdir`：逐级查找，缺失时 `POST /drive/v1/files`（`drive#folder`）
- `Move`：同目录改名用 `PATCH`；跨目录用 `batchMove` 后校正名称
- `Copy`：`batchCopy` 到目标目录，校验结果元数据
- `Delete`：`batchTrash`，并校验目录项确实消失

### 错误分类

| 情况 | 映射 |
| --- | --- |
| HTTP 401、error_code 16/4121/4122/4126 | 刷新后重试；失败返回 `ErrAuthExpired` |
| HTTP 429、error_code 10、频繁操作 | `provider.RateLimitError`，写入 `AdaptivePacer` 冷却 |
| HTTP 404、`file_not_found` | `ErrNotFound` |
| `file_move_or_copy_to_cur`、not supported | `ErrUnsupported` |
| 重名冲突 | `ErrRemoteChanged` |
| 上传/移动结果无法确认 | `ErrRecoveryRequired` |

## 4. 根代理接线步骤

为避开当前多驱动并行改动，`CreateConnectionWizard.tsx` 与 `DriverAuthState` 未修改。根代理需要完成以下接线：

1. `web/src/lib/format.ts`
   - `DriverKey` 增加 `'pikpak'`
   - `DRIVER_META` 增加 PikPak 图标/名称/副标题
   - `getQpsHintForDriver` 增加 PikPak 默认 3.0 QPS 提示
2. `web/src/lib/cloudsync.ts`
   - `DRIVER_ORDER` 增加 `pikpak`
   - `PROVIDER_CATEGORIES` 标记为 `cloud`
   - `getRemoteAccountSummary` 增加 root folder/默认根目录展示
3. 向导状态
   - 在 `DriverAuthState` 中挂载 `pikpak: PikPakAuthState`（或等价字段）
   - 初始化使用 `createDefaultPikPakAuthState()`
   - 提交时调用 `buildPikPakConfig(state, mode, existingConfig)`
4. 渲染
   - 引入 `PikPakAuthFields`
   - `<PikPakAuthFields value={...} onChange={...} mode={...} existingConfig={...} />`
5. 创建/编辑校验
   - 创建 API 已对 `config` 调用 `provider.ValidatePikPakConfig`
   - 默认 QPS 自动补 3.0
6. 代理测试
   - `POST /api/v1/remotes/pikpak/verify`，返回 `valid`、`access_token`、`refresh_token`、`token_expires_at`、`device_id`
   - 表单中可把验证返回的 token 回填
7. 指纹/描述
   - `remoteTargetSummary` 已输出 `PikPak` 或 `PikPak (目录 xxx)`

后端启动注册已在 `cmd/opensync/main.go` 增加：

```go
provider.RegisterPikPakOpener(api.NewPikPakOpener())
```

## 5. 测试

已覆盖：

- Refresh Token 并发单飞刷新与持久化
- 用户名密码 + captcha 登录
- 分页列表、MD5、Range 下载
- 秒传、单次上传、OSS 多分片、跨客户端断点续传
- Move/Copy/Delete
- 401 自动刷新、429 限频映射、无效 Refresh Token 映射
- API 创建校验、supported_drivers、verify handler

## 6. 已知限制

- 真实 PikPak 账号、真实 OSS 端点、真机下载尚未验证，mock 测试不能替代真实网络验收
- PikPak 可能对账号/地区触发人工验证；此时需要用户提供新的 `captcha_token` 或改用 Refresh Token
- PikPak `md5_checksum` 偶尔为空，此时远端 MD5 不可用，同步引擎需回退
- 上传覆盖时旧文件进入 PikPak 回收站，不提供自动恢复 UI
- OSS STS 临时凭据过期后只能重新开始当前文件的上传会话，已完成分片会保留在本地状态中但不再可用

