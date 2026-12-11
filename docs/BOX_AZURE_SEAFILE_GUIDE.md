# Box / Azure Blob / Seafile 接入指南

本指南对应 `box`、`azureblob`、`seafile` 三个驱动。三者统一复用 `provider.RcloneBackend`，不实现新的原生驱动或同步引擎。

## 为什么复用 rclone

| 驱动 | 官方能力 | 复用原因 |
| --- | --- | --- |
| Box | OAuth 2.0、JWT 服务账号、SHA1、Range、分片上传、服务端移动 | rclone Tier 1 后端，统一处理 OAuth/JWT、分片、提交重试、目录缓存和大小写规则。 |
| Azure Blob | Account Key、SAS、Connection String、Entra、MSI、MD5、Range、分块上传 | rclone 已封装 Azure SDK 认证、Block Blob 分块、Copy Blob 与容器级 SAS。Azure Files 不在本阶段范围。 |
| Seafile | 账号 auth token、2FA、加密资料库、Range（非加密库） | rclone 已处理资料库 API、加密库解密、2FA token、目录移动和 NFC 规范化。 |

只按需导入：

```go
_ "github.com/rclone/rclone/backend/azureblob"
_ "github.com/rclone/rclone/backend/box"
_ "github.com/rclone/rclone/backend/seafile"
```

严禁引入 `github.com/rclone/rclone/backend/all`。`third_party/rclone` 由 `scripts/regenerate-rclone.sh` 按 import 自动裁剪。

## 能力矩阵

| 驱动 | 内容 Hash | mtime | Delta | 服务端移动 | 分片 / 断点续传 | Range | 大小写 | 重名 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Box | SHA1 | 可写，1 秒精度 | 否 | 原生文件与目录 Move/DirMove | 是 / 否 | 是 | 不敏感 | 不允许 |
| Azure Blob | MD5 | 可写，元数据纳秒精度 | 否 | 无原生 Move，Copy+Delete 回退 | 是 / 否 | 是 | 敏感 | 不允许 |
| Seafile | 无 | 不可写 | 否 | 原生文件/目录（v7+） | 否 / 否 | 非加密库支持，加密库退化 | 敏感 | 不允许 |

说明：

- Azure 的 Copy+Delete 只对未启用 crypt/compress 的普通连接启用。启用加密或压缩后能力自动降级为 `SupportsServerMove=false`，引擎改为重新上传，避免半复制状态。
- Azure 空目录依赖 `directory_markers=true` 的 0 字节 marker；关闭后空目录可能不会出现在云端。
- Seafile 6.x 没有目录 Move API，打开连接时会动态降级 `SupportsServerMove`。
- Seafile 加密资料库会忽略 HTTP Range，断点下载会退化为整文件下载。

## Box

### 推荐：JWT 服务账号

在 Box Developer Console 创建 **JWT** 应用，下载 `config.json`，在 OpenSync 中粘贴完整内容：

```json
{
  "boxAppSettings": {
    "clientID": "...",
    "clientSecret": "...",
    "appAuth": {
      "publicKeyID": "...",
      "privateKey": "-----BEGIN PRIVATE KEY-----\n...\n-----END PRIVATE KEY-----",
      "passphrase": "..."
    }
  },
  "enterpriseID": "..."
}
```

字段：

- `config_credentials`：上述 JSON，敏感字段，API 返回时脱敏。
- `box_sub_type`：`user` 或 `enterprise`。
- `impersonate`：可选，以指定 Box 用户身份操作。
- `root_folder_id`：默认 `0`（Box 根目录），可填子目录 ID。

实现说明：rclone 的 `NewFs` 只读取 section 中的 `token`，不会在首次打开时自动签发 JWT。OpenSync 在 `Factory.Open` 中调用 rclone Box 的 config 回调生成首个 access token，再写入内存 section；rclone 的后台 renewer 继续用 `config_credentials` 刷新。JWT token 不写回数据库，重启后重新签发。

### OAuth Token

支持粘贴 rclone token JSON：

```json
{"access_token":"...","refresh_token":"...","token_type":"bearer","expiry":"..."}
```

可同时填写自建 Box App 的 `client_id` / `client_secret`，用于刷新。注意：

- Box Refresh Token 60 天有效，且只能使用一次；并发刷新或两个程序共用同一 token 会互相失效。
- rclone v1.76 的内置共享 OAuth client 已进入退役期，长期使用请改用 JWT 或自建 Box App。
- OAuth 模式下 OpenSync 会把刷新后的 `token` 持久化；如果遇到 `Invalid refresh token`，需要重新授权。

### 高级字段

- `upload_cutoff`：默认 `50MiB`，rclone 要求不小于 50MiB。
- `commit_retries`：分片提交重试次数，默认 100。
- `list_chunk`：列表分页 1–1000，默认 1000。
- `owned_by`：只显示指定所有者文件。

Box 大小写不敏感，不能同时存在 `Hello.doc` 与 `hello.doc`；文件名上限 255 字符，`\` 会被 rclone 映射为全角字符。

## Azure Blob

### 认证方式

| 模式 | 字段 | 说明 |
| --- | --- | --- |
| Account Key | `account`、`key` | 传统共享密钥。 |
| SAS URL | `sas_url` | 账户级或容器级 SAS；容器级 SAS 的容器名必须与 `container` 一致。 |
| Connection String | `connection_string` | 支持 `AccountKey`、SAS、Azurite `BlobEndpoint`。 |
| Entra 服务主体 | `account`、`tenant`、`client_id`、`client_secret` | 需要 Storage Blob Data 权限。 |
| Managed Identity | `account`、`use_msi=true`、可选 `msi_client_id` / `msi_mi_res_id` | 仅在 Azure VM、容器实例等支持托管身份的环境可用。 |

`container` 必填，实际 rclone root 为 `container + 任务远端路径`。容器名称必须为 3–63 位小写字母、数字或连字符，且不能有连续连字符。

### 高级字段

- `endpoint`：Azure China、US Gov、Azurite 或自定义端点；留空使用全球 Azure。
- `chunk_size`：默认 `4Mi`，范围 1Mi–256Mi。
- `upload_concurrency`：默认 16，范围 1–64。
- `copy_cutoff` / `copy_concurrency`：服务端 Copy 的分片阈值与并发。
- `directory_markers`：默认 `true`，用 0 字节 marker 保留空目录。
- `access_tier`：`hot`、`cool`、`cold`、`archive`，默认留空。

### Copy+Delete 回退

rclone 的 Azure Blob 后端只实现 `Copy`，没有 `Move`/`DirMove`。OpenSync 在普通 Azure 连接上：

- 文件移动：`Copy` 成功后删除源对象。
- 目录移动：递归复制所有文件并创建目标目录，全部成功后再自底向上删除源文件与目录。
- 任一副本失败时不删除源，保留恢复空间。
- 复制期间会暂时占用双份存储容量；大目录改名应避开容量高峰期。

### Azurite 本地 E2E

```bash
docker run -d --name opensync-azurite -p 10000:10000 \
  mcr.microsoft.com/azure-storage/azurite \
  azurite-blob --blobHost 0.0.0.0 --skipApiVersionCheck
```

测试连接可使用：

```json
{
  "auth_mode": "connection_string",
  "connection_string": "DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==;BlobEndpoint=http://127.0.0.1:10000/devstoreaccount1;",
  "container": "opensync-e2e",
  "endpoint": ""
}
```

也可以直接运行入库的 opt-in E2E：

```bash
OPENSYNC_E2E_AZURE_CONNECTION_STRING='DefaultEndpointsProtocol=http;AccountName=devstoreaccount1;AccountKey=Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/K1SZFPTOtr/KBHBeksoGMGw==;BlobEndpoint=http://127.0.0.1:10000/devstoreaccount1;' \
OPENSYNC_E2E_AZURE_CONTAINER=opensync-e2e \
go test ./internal/provider -run TestE2EAzureBlobAzurite -count=1 -v
```

## Seafile

### 认证流程

OpenSync 不保存 Seafile 密码。添加连接时：

1. 填写服务地址、用户名、密码。
2. 点击 **获取 Auth Token**，服务端调用 `{url}/api2/auth-token/`。
3. 如果账号启用 2FA，接口返回 `requires_2fa=true`；填写 6 位动态验证码后重试，请求会带 `X-SEAFILE-OTP`。
4. 成功后只保存 `auth_token` 和用户名。

对应的 API 为：

```text
POST /api/v1/remotes/seafile/auth-token
```

请求：

```json
{"url":"https://seafile.example.com/","user":"user@example.com","pass":"...","otp":"123456","proxy_url":"","insecure_skip_verify":false}
```

### 资料库

- `library` 留空：root 模式，只能访问非加密资料库；任务远端路径的第一段是资料库名称。
- `library` 指定：推荐模式，任务远端路径位于该资料库内部。
- 加密资料库：必须同时填写 `library` 与 `library_key`。`library_key` 使用 rclone `obscure` 混淆后写入 section。
- `create_library`：资料库不存在时自动创建，默认关闭。

Seafile 只支持账号 Auth Token，不支持资料库 API Token。文件名按 NFC 规范化；大小写敏感；复制/移动遇到同名时服务端可能自动追加后缀，rclone 会修正目标路径。

## API 与安全

新增接口：

- `POST /api/v1/remotes/box/verify`
- `POST /api/v1/remotes/azureblob/verify`
- `POST /api/v1/remotes/seafile/auth-token`
- `POST /api/v1/remotes/seafile/verify`

创建/更新连接的校验错误码：

- `INVALID_BOX_CONFIG`
- `INVALID_AZUREBLOB_CONFIG`
- `INVALID_SEAFILE_CONFIG`

以下字段在 API 响应中脱敏：`config_credentials`、`key`、`sas_url`、`connection_string`、`token`、`auth_token`、`library_key`、`client_secret`。日志与错误响应不得包含真实密码或 token。

## 验证范围

自动化已覆盖：

- 三类驱动 `DriverType`/能力/命名规则。
- Box JWT/Token 配置归一化与 section 映射。
- Azure 五种认证模式、container 校验、SAS 容器匹配、`container + root` 拼接。
- Azure Copy+Delete 文件/目录移动、复制失败不删源。
- Seafile URL 归一化、auth-token 交换、2FA 识别、限流映射、`library_key` obscure。
- API 创建/更新校验、凭据脱敏、Seafile auth-token 接口。
- 前端配置构建、编辑态脱敏回填。
- Azure Azurite 真实协议 E2E：container 创建、上传、列表、Range 读取、Copy+Delete 移动、删除与 MD5 校验。

真实 E2E 仍需要：

- Box 真实 JWT 应用与 60 MiB 分片上传、SHA1、原生移动、大小写冲突。
- 真实 Azure 的 SAS 与 Entra 权限（Azurite 已覆盖账户密钥路径）。
- Seafile Docker 普通库、加密库、2FA、Range 退化与目录移动。

可复用的 opt-in 环境变量：

```bash
# Box：config 为完整连接配置（含 auth_mode/config_credentials 或 token）
OPENSYNC_E2E_BOX_CONFIG='{"auth_mode":"jwt","config_credentials":"...","root_folder_id":"0"}' \
go test ./internal/provider -run TestE2EBox -count=1 -v

# Seafile：config 至少包含 url/user/auth_token，可选 library/library_key
OPENSYNC_E2E_SEAFILE_CONFIG='{"url":"https://seafile.example.com/","user":"u","auth_token":"..."}' \
go test ./internal/provider -run TestE2ESeafile -count=1 -v
```

## 参考

- rclone v1.76.0 Box: https://github.com/rclone/rclone/tree/v1.76.0/backend/box
- rclone v1.76.0 Azure Blob: https://github.com/rclone/rclone/tree/v1.76.0/backend/azureblob
- rclone v1.76.0 Seafile: https://github.com/rclone/rclone/tree/v1.76.0/backend/seafile
- Box JWT authentication: https://developer.box.com/guides/authentication/jwt/
- Azure Blob authentication: https://learn.microsoft.com/azure/storage/blobs/authorize-data-operations-portal
- Seafile Web API: https://download.seafile.com/published/web-api/home.md
