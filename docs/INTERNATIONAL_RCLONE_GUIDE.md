# Dropbox / MEGA / pCloud / iCloud Drive 接入指南

本指南对应 `dropbox`、`mega`、`pcloud`、`iclouddrive` 四个驱动。四者统一走现有 `provider.RcloneBackend` 适配层，不实现新的同步引擎或传输协议。

## 为什么复用 rclone

| 驱动 | 官方能力 | 选择 rclone 的原因 |
| --- | --- | --- |
| Dropbox | 有公开 HTTP API、OAuth 2.0、官方 SDK | 统一复用 OAuth token 刷新、分片上传、DropboxHash、共享文件夹和新版批量上传行为，避免再维护一套 SDK 适配。 |
| MEGA | 没有面向普通第三方网盘客户端的公开 HTTP API（官方提供 C++ SDK） | rclone 使用社区维护的 `go-mega`，自行实现 MEGA 客户端加密、登录、2FA 和节点树。自研需要重新实现整套私有协议和加密格式，风险与工作量都不可接受。 |
| pCloud | 有公开官方 API 和 OAuth 2.0，分美国/欧洲两个 API 域名 | rclone 已处理区域域名、OAuth token 刷新、目录 ID、差异哈希和 change notification；复用可避免区域判断与 token URL 重复实现。 |
| iCloud Drive | 没有面向第三方的公开 Drive API | rclone 通过 Apple 网页认证、SRP、2FA 和 trust token 访问 iCloud Drive。该协议并非稳定公开接口，自研的维护成本和失效风险极高。 |

实现只按需导入以下 rclone 后端，严禁引入 `github.com/rclone/rclone/backend/all`：

```go
_ "github.com/rclone/rclone/backend/dropbox"
_ "github.com/rclone/rclone/backend/iclouddrive"
_ "github.com/rclone/rclone/backend/mega"
_ "github.com/rclone/rclone/backend/pcloud"
```

`third_party/rclone` 使用固定版本 v1.76.0，并通过以下命令一次生成：

```bash
scripts/regenerate-rclone.sh <临时目录>
rm -rf third_party/rclone
cp -R <临时目录> third_party/rclone
go mod tidy
```

## 能力对比

| 驱动 | HasFileID | ServerMove | DeltaList | SetModTime | PreferredHash | 大小写 | 重复文件 | 默认并发 | 默认 QPS |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Dropbox | 是 | 是 | 否 | 是 | DropboxHash | 不敏感 | 否 | 3 | 0 |
| MEGA | 是 | 是 | 否 | 否 | 无 | 敏感 | 是 | 2 | 0 |
| pCloud US | 是 | 是 | 否 | 是 | MD5 | 敏感 | 否 | 3 | 0 |
| pCloud EU | 是 | 是 | 否 | 是 | SHA1 | 敏感 | 否 | 3 | 0 |
| iCloud Drive | 是 | 是 | 否 | 是 | 无 | 不敏感 | 否 | 3 | 0 |

说明：

- `SupportsDelta` 只表示应用已有独立的 `DeltaList` 客户端。Dropbox/pCloud 的 rclone change notification 不等于本项目的 DeltaList，因此均为 `false`。
- Dropbox 的 `SetModTime` 通过重新上传或替换文件实现，rclone 无法原地只改 mtime；本项目上传路径会携带本地 mtime。
- MEGA 的 `Precision()` 是 `fs.ModTimeNotSupported`，因此不支持设置 mtime。
- pCloud 美国区支持 MD5/SHA1，欧洲区支持 SHA1/SHA256；项目选择 MD5（美国）或 SHA1（欧洲）作为首选哈希。
- 四个驱动的默认 QPS 为 0，沿用 rclone 内置 10ms 起步的自适应 pacer，不额外施加固定 TPS 限制。

## 凭据与配置字段

### Dropbox

```json
{
  "token": "{\"access_token\":\"...\",\"refresh_token\":\"...\",\"expiry\":\"...\"}",
  "client_id": "可选，BYOC App Key",
  "client_secret": "可选，BYOC App Secret，明文交给 rclone",
  "chunk_size": "48Mi",
  "shared_files": "false",
  "shared_folders": "false"
}
```

推荐在 OpenSync 的 **添加网盘 → Dropbox → Dropbox 网页授权** 中完成：

1. 在 [Dropbox App Console](https://www.dropbox.com/developers/apps) 创建 **Scoped App**，勾选文件读写、共享和账号信息权限（至少 `files.metadata.write`、`files.content.write`、`files.content.read`、`sharing.write`、`account_info.read`）。
2. 在 App 的 **OAuth 2 → Redirect URIs** 中加入 `http://127.0.0.1:53682/`。
3. 回到 OpenSync 填写 App Key；如果 App 启用了 Client Secret，也一并填写。公开客户端可以只填 App Key 并使用 PKCE。
4. 点击「生成 Dropbox 授权链接」，在浏览器登录并同意授权，然后把跳转后的完整回调 URL 粘贴回 OpenSync 换取 Token。

如果暂时不想创建 Dropbox App，仍可在可联网电脑执行：

```bash
rclone authorize "dropbox"
```

将输出的完整 JSON 粘贴到「导入 rclone Token」页签。Token 不做二次 `obscure`，因为 rclone 直接解析 JSON；`client_secret` 也是 OAuth 明文配置，不应与密码字段混淆。共享文件/文件夹模式只支持有限的浏览操作，不适合作为双向同步根目录。

### MEGA

```json
{
  "user": "user@example.com",
  "pass": "账号密码",
  "2fa": "123456",
  "hard_delete": "false",
  "use_https": "false"
}
```

`pass` 使用 `EnsureObscured` 后写入 rclone section。`2fa` 只在首次登录需要；如果登录成功但账号仍被 MEGA 临时封禁，应停止高频重试并等待封禁解除。`hard_delete=true` 会绕过 MEGA 回收站永久删除文件，默认关闭。

### pCloud

```json
{
  "auth_mode": "token 或 password",
  "token": "推荐，rclone OAuth token JSON",
  "hostname": "api.pcloud.com",
  "root_folder_id": "d0",
  "username": "账号或 cleanup 用户名",
  "password": "账号或 cleanup 密码"
}
```

- 美国/全球区：`api.pcloud.com`
- 欧洲区：`eapi.pcloud.com`
- 根目录默认 `d0`；纯数字 ID 会自动补 `d` 前缀。
- `auth_mode=token` 使用已有 OAuth token；`auth_mode=password` 使用账号密码。两种模式的表单互斥，切换区域会清除旧区域的 token 和密码。
- 密码模式会按 pCloud 官方登录协议调用 `userinfo?getauth=1`，用账号密码换取 auth token，转换为 rclone token JSON 并持久化。
- 第三方 pCloud 补丁会把 token 同步写入 pCloud 文档要求的 `?auth=` 查询参数，兼容 `getauth=1` 生成的 auth token 与 OAuth2 bearer token。
- 目录列表直接使用 `/listfolder` 响应中的 `hash` 作为远端 ETag，普通与 crypt 驱动都不再逐文件调用 `/checksumfile`，避免列表 N+1 请求。
- 登录和 API 返回的 pCloud 4xxx 结果按限流处理，5xx 视为临时不可用；`Retry-After` 会进入统一退避。
- 用户名和密码同时也会作为 rclone cleanup 凭据；pCloud cleanup API 不支持 OAuth，因此需要账号密码。
- 欧洲账号必须在执行 `rclone authorize pcloud` 前或配置中把 hostname 设为 `eapi.pcloud.com`，否则可能拿到错误区域的 token。

### iCloud Drive

```json
{
  "service": "drive",
  "apple_id": "user@example.com",
  "password": "Apple ID 主密码",
  "trust_token": "...",
  "cookies": "...",
  "client_id": "可选，通常留空",
  "region": "global"
}
```

- 必须使用 Apple ID 主密码，不能使用 App 专用密码。
- 推荐在 **添加网盘 → iCloud Drive → Apple 网页授权** 中填写 Apple ID 和主密码，直接完成 SRP 登录。OpenSync 会按账号情况提示受信设备推送、短信验证码或选择受信任手机号；授权成功后自动填入 `trust_token` 和 `cookies`，无需运行 rclone 命令行。
- 也可以切换到「手动 Token 导入」页签，粘贴 rclone 生成的 `trust_token` 与 `cookies`。
- `trust_token` 通常约 30 天失效，之后必须重新 2FA 授权。不能承诺无人值守长期双向同步。
- 本项目只接 `service=drive`，不接 `service=photos`。
- `region` 是 OpenSync 的展示/校验字段。rclone v1.76.0 没有独立 `region` 配置项，代码仍使用内置 Apple 端点；中国区网页接口兼容性尚未验证，不能视为已支持。
- 开启高级数据保护后，Apple 可能要求受信设备批准 PCS cookie；遇到 cookie 错误应重新授权，或在受信设备上批准访问。
- 网页授权步骤使用 rclone 默认 HTTP 客户端；单网盘代理覆盖主要作用于后续同步。如果 NAS 无法直连 Apple 登录服务，请先在系统环境配置可用的 `HTTPS_PROXY`。

## 安全与错误语义

- `token`、`cookies`、`trust_token`、`pass`、`password`、`client_secret`、MEGA `2fa` 均通过 `store.MaskRemoteSecrets` 在 API 响应中脱敏。
- MEGA 密码、pCloud cleanup 密码、iCloud 密码使用 rclone `EnsureObscured`；OAuth token JSON、iCloud trust token/cookies 保持原样，禁止二次 obscure。
- Dropbox/pCloud/iCloud 的自动刷新字段可由 `NewCredentialUpdater` 持久化：`token`、`cookies`、`trust_token`、`session_id`、`master_key`。
- iCloud `missing icloud trust token`、trust token 过期等错误映射为 `provider.ErrAuthExpired`；HTTP 401 和 429 继续由现有 `ClassifyError` 映射。
- 不要在日志、Issue 或诊断包中提交真实 token、cookie、密码或 MEGA 会话密钥。

## API 注册与校验

- `GET /api/v1/system/info` 的 `supported_drivers` 已包含四个驱动。
- `POST /api/v1/remotes` 会校验必填字段：
  - Dropbox：合法 token JSON。
  - MEGA：`user`、`pass`。
  - pCloud：合法 token JSON 或账号密码、合法 hostname；用户名和密码必须同时提供。`auth_mode=token` 必须有 token，`auth_mode=password` 必须有账号密码。
  - iCloud Drive：`apple_id`、`password`、`trust_token`，且 `service` 只能为 `drive`。
- `PUT /api/v1/remotes/{id}` 在提交 `config` 时执行同样校验。
- 创建时默认 QPS 取自 `provider.DefaultCapabilities(driver).DefaultQPS`，当前四者均为 0。

## 前端接线说明

为减少并行驱动冲突，本次没有修改 `CreateConnectionWizard.tsx`、`DriverAuthState` 或 `DRIVER_ORDER`。新组件位于：

```text
web/src/components/wizard/InternationalRcloneAuthFields.tsx
```

组件导出：

- `defaultInternationalRcloneAuthState()`：四个驱动的初始值。
- `buildInternationalRcloneConfig(driver, state)`：校验并生成 API `config` payload。
- 默认导出 `InternationalRcloneAuthFields`：根据驱动渲染字段、默认值、说明和警告。

接线时按以下步骤操作：

1. 在 `DriverAuthState` 中扩展 `InternationalRcloneAuthState` 的字段，例如 `extends Cloud139AuthState, InternationalRcloneAuthState`。
2. 在向导初始化状态时合并 `defaultInternationalRcloneAuthState()`。
3. 在认证步骤中，对 `dropbox|mega|pcloud|iclouddrive` 渲染 `<InternationalRcloneAuthFields driver={driver} state={authState} onChange={patchAuthState} />`。
4. 在 `buildConfig` 中为四类驱动调用 `buildInternationalRcloneConfig`，把返回的 `config` 写入创建请求。
5. 将四个驱动加入 `DRIVER_ORDER` 后，它们才会出现在驱动选择列表；当前分支特意未加入，避免与并行 UI 改动冲突。
6. 重授权弹窗应复用同一组件；编辑时如果 token 字段显示 `********`，不要覆盖已保存 token。

## 验证范围

已覆盖的自动化验证：

- `DriverType.Valid`、`DefaultCapabilities`。
- 四类 `buildRcloneSectionValues`：默认值、区域归一化、密码 obscure、OAuth token 不二次 obscure。
- 工厂打开路径使用测试 rclone Fs，确认构造 `*RcloneBackend`，不需要真实账号。
- DropboxHash 的流式实现与 rclone `dbhash` 参考结果一致。
- API 创建校验、默认 QPS 与凭据脱敏。
- `go test ./...` 与前端生产构建。

仍需真实环境验证：

- Dropbox 真实 OAuth token 与 BYOC 应用。
- MEGA 真实账号、2FA、特殊字符密码及登录封禁恢复。
- pCloud 美国/欧洲真实 token、目录 ID 与 cleanup 凭据。
- iCloud 真实 Apple ID、2FA、cookies、中国区兼容性与 30 天过期后的 `ErrAuthExpired` 表现。
- 将前端组件接入实际向导后的交互与重授权流程。

## 参考

- rclone v1.76.0 Dropbox backend: https://github.com/rclone/rclone/tree/v1.76.0/backend/dropbox
- rclone v1.76.0 Dropbox docs: https://rclone.org/dropbox/
- rclone v1.76.0 MEGA backend: https://github.com/rclone/rclone/tree/v1.76.0/backend/mega
- rclone v1.76.0 MEGA docs: https://rclone.org/mega/
- rclone v1.76.0 pCloud backend: https://github.com/rclone/rclone/tree/v1.76.0/backend/pcloud
- rclone v1.76.0 pCloud docs: https://rclone.org/pcloud/
- rclone v1.76.0 iCloud Drive backend: https://github.com/rclone/rclone/tree/v1.76.0/backend/iclouddrive
- rclone v1.76.0 iCloud Drive docs: https://rclone.org/iclouddrive/
- Dropbox API documentation: https://www.dropbox.com/developers/documentation/http/documentation
- pCloud OAuth API: https://docs.pcloud.com/methods/oauth_2.0/oauth2_token.html
- pCloud regional API hosts: https://docs.pcloud.com/
