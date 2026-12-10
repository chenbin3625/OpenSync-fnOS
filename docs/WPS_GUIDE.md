# WPS 云盘驱动（Cookie 协议）

本文说明 `internal/provider/wps` 的生产接入方式、协议来源、能力边界，以及前端向导的接线方法。

## 1. 结论：为什么使用 Cookie 而不是官方 access_token

本次联网核对了两类上游资料：

| 来源 | 结论 |
| --- | --- |
| [OpenList `drivers/wps`](https://github.com/OpenListTeam/OpenList/tree/main/drivers/wps) | 使用浏览器 Cookie（`wps_sid`），通过 `account.kdocs.cn/api/v3/islogin` 判断个人/企业；个人域 `drive.wps.cn`，企业域 `365.kdocs.cn/3rd/drive`。覆盖列表、上传、下载、移动、复制、重命名、删除。 |
| [WPS 官方个人文档 OpenAPI](https://open.wps.cn/docs/personal-doc/api-info) | 官方 `access_token` 流程（`openapi.wps.cn/oauthapi/v4/oauth/access_token`）面向 **应用自己的云文档空间**（appspace，创建文件需要 `X-File-Id`），不能用它直接操作用户已有的“我的云文档”。 |
| [KingExporter](https://github.com/jackcipher/KingExporter) | 同样使用 `wps_sid` 访问 `drive.kdocs.cn/api/v3/groups`、`/api/v5/groups/{gid}/files`、`/download`，并记录了 WPS 对导出文书的限制，可作为协议旁证。 |

因此本驱动采用 **浏览器 Cookie**：

- 个人版：`https://drive.wps.cn`
- 企业版（WPS 365）：`https://365.kdocs.cn/3rd/drive`
- 登录状态：`https://account.kdocs.cn/api/v3/islogin`

说明：OpenList 为 AGPL 项目。本仓库遵循 `CONTRIBUTING.md` 的洁净室要求，**只根据公开接口行为独立实现协议层并编写测试，未复制其源码**；上述链接用于核对端点、参数和错误语义。

## 2. 配置字段

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `cookie` | 是 | 浏览器 Cookie 头，至少包含 `wps_sid`。支持直接粘贴 `wps_sid=...; csrf=...`、整段 Cookie，或开发者工具 “Copy as cURL” 中的 `Cookie:` 行。后端会统一规范化。 |
| `mode` | 否 | `auto`（默认）、`personal`、`business`。`auto` 通过 `islogin` 的 `is_company_account` 自动判断。 |
| `user_agent` | 否 | WPS 风控异常时填写与浏览器一致的 UA；留空使用内置 Chrome UA。 |
| `cookie_expires_at` | 否 | 仅用于前端过期提醒，后端不参与认证。ISO 8601 格式。 |
| `login_base_url` / `personal_base_url` / `business_base_url` | 否 | 仅测试/私有部署覆盖，普通用户不要填写。 |

安全约束：

- Cookie 通过 `store.MaskRemoteSecrets` 统一脱敏为 `********`，诊断包正则也覆盖 `cookie`。
- 请求错误信息不会拼接 Cookie 或 Authorization。
- API 请求不跟随重定向，避免把整段 Cookie 重放到第三方域；预签名上传/下载请求不携带 Cookie。
- `Client.UpdateCookie` 使用读写锁；服务器返回新的 `wps_sid`/`csrf` 时通过 `Set-Cookie` 捕获，并回调配置持久化，多个同步任务并发刷新不会竞态。
- 401、登录页 HTML、`not_login` 等统一映射为 `provider.ErrAuthExpired`，前端可显示“Cookie 已失效”。

## 3. 路径模型

WPS 的账号根不是普通目录，而是若干“空间”（个人云文档、企业云盘、团队空间等）。驱动的虚拟根 `/` 会列出这些空间：

```text
/
├── 我的云文档/
│   ├── 照片/
│   └── 备份.zip
└── 团队空间/
```

因此同步任务远端路径的 **第一段必须是空间名**，例如：

```text
/我的云文档/照片
```

如果只填 `/`，驱动会把所有可见空间作为目录参与扫描；一般建议指定具体空间。

## 4. 协议实现

### 4.1 列表与分页

- `GET /api/v3/groups`：个人版空间列表。
- `GET /3rd/plus/groups/v1/companies/{company_id}/users/self/groups/private`：企业版空间列表；失败时回退 `/api/v3/groups`。
- `GET /api/v5/groups/{group_id}/files?parentid=&offset=&count=1000`：分页列举。
- 以 `next_offset` 为游标，`-1` 表示结束；对重复 ID/名称、非法名称、负数大小返回 `ErrRemoteChanged`，避免静默丢数据。
- `mtime` 为秒级 Unix 时间；列表不返回哈希，因此 `PreferredHash = none`。

### 4.2 上传

1. `PUT /api/v5/files/upload/create_update`，携带 `group_id/name/parent_id/sha1/sha256/size`。
2. WPS 返回预签名单流上传地址、方法、请求头、期望状态码和 ETag/Key 提取规则。
3. 将数据流式 PUT/POST 到对象存储；HTTP 客户端不携带 Cookie。
4. `POST /api/v5/files/file` 提交 `etag/key/store/sha1/size`。
5. 轮询列表确认文件出现且大小一致；失败时返回 `ErrRecoveryRequired`，提示需要人工恢复。

大文件策略：

- WPS 公开协议只提供 **单次预签名上传**，没有可用的分片/断点续传接口，因此本驱动不做伪分片。
- 当上传来源实现 `provider.UploadSource`（同步引擎的限速读取器）时，SHA1/SHA256 通过 `UnthrottledReaderAt` 直接从本地磁盘计算，不占限速令牌、不重复计进度。
- 其他调用方使用临时文件缓存后再上传，避免把大文件整体读入内存。
- WPS 服务端会按账号套餐限制单文件大小（个人免费约 1 GB、会员约 2 GB，企业套餐按合同不同），驱动不做硬编码，超限由服务端错误返回。

### 4.3 下载

- `GET /api/v5/groups/{gid}/files/{fid}/download?support_checksums=sha1` 获取短期下载地址。
- `Open(ctx, path, offset)` 优先发送 `Range: bytes=offset-`：
  - 返回 206 时校验 `Content-Range` 起点；
  - 返回 200 时本地跳过 `offset` 字节，保证语义仍正确；
  - 返回 416 且 offset 已到文件末尾时返回空流。
- 企业空间 `file_perms_acl.download == 0` 时返回 `ErrUnsupported`，避免把无权限下载伪装成空文件。

### 4.4 变更

- 重命名：`PUT /api/v3/groups/{gid}/files/{fid}`。
- 移动：`POST /api/v3/groups/{gid}/files/batch/move`；同目录改名直接走重命名。
- 复制：`POST /api/v3/groups/{gid}/files/batch/copy`，实现 `provider.DirectoryCopier`。
- 删除：`POST /api/v3/groups/{gid}/files/batch/delete`。
- WPS 异步任务可能返回 `fileTaskDuplicated`：驱动会短暂轮询并确认目标状态；持续重复时返回 `ErrRecoveryRequired`，不假装成功。

### 4.5 错误与限频

| 条件 | 映射 |
| --- | --- |
| HTTP 401、`not_login`、登录页 HTML、csrf/会话失效 | `ErrAuthExpired` |
| HTTP 404、`file_not_exist` | `ErrNotFound` |
| HTTP 429 | `provider.RateLimitError`，同时调用 `AdaptivePacer.OnRateLimit(Retry-After)` |
| 不支持的删除根/空间移动/无下载权限 | `ErrUnsupported` |
| 上传已落对象存储但提交/确认失败、任务持续重复 | `ErrRecoveryRequired` |
| 同名冲突、分页异常、条目不一致 | `ErrRemoteChanged` |

每次 API 调用前执行 `AdaptivePacer.Wait`，429 后共享账号级冷却；成功响应调用 `OnSuccess`。代理/TLS 全部复用 `provider.NewHTTPClient`。

## 5. 能力声明

```text
HasFileID:           true
SupportsServerMove:  true
SupportsDelta:       false
SupportsSetModTime:  false
PreferredHash:       none
CaseInsensitive:     false（按协议保守处理）
AllowsDuplicateName: false
DefaultConcurrency:  2
DefaultQPS:          3.0
```

- `DeltaList` 返回 `ErrUnsupported`，引擎会自动回退全量扫描。
- 上传不设置远端 mtime；同步基线以服务端 mtime 为准。
- 列表不提供内容哈希，无法做哈希级去重。

## 6. 限制与注意事项

### 6.1 隐藏文件名

WPS 网页协议**拒绝以 `.` 开头的文件/目录名**。驱动会自动加 `_` 前缀：

| 本地/请求名称 | WPS 实际名称 |
| --- | --- |
| `.env` | `_.env` |
| `.git` | `_.git` |
| `.config` | `_.config` |

驱动在列表、`Stat`、`Open`、`Delete`、`Move` 和 `Copy` 中统一做双向映射：

- 上传/建目录/重命名时把 `.name` 写成 `_.name`；
- 列举远端时把 `_.name` 还原显示为 `.name`；
- 因此本地 `.env` 与远端 `_.env` 在同步引擎看来是同一个路径。

注意：WPS 侧以 `_.` 开头的真实文件名会被当作隐藏文件映射，属于保留前缀；如确有这类文件，请改名或加入忽略规则。

### 6.2 认证稳定性

- WPS 没有面向普通用户的个人云盘开放 API；Cookie 属于网页会话，可能因风控、改密、退出登录而失效。
- 无 refresh_token 可用；失效后只能重新粘贴 Cookie。
- 企业账号需要当前账号已在企业空间内，否则 `company_id` 为空会返回认证错误。
- 浏览器若启用了二次验证/设备风控，建议使用同一浏览器、同一 UA。
- 如果 Cookie 取自金山文档（`kdocs.cn`）网页端且个人列表异常，可在高级配置中把 `personal_base_url` 设为 `https://drive.kdocs.cn` 后重试；默认使用 OpenList 兼容的 `https://drive.wps.cn`。

### 6.3 其他

- 单文件大小由 WPS 套餐决定，服务端错误会原样归类，驱动不预先截断。
- 不支持回收站恢复、分享链接、在线文档虚拟格式转换。
- `crypt` 加密可通过 rclone 包装使用（工厂已注册 `wps` 的 `fs.Fs`），但加密后同样受单文件大小与隐藏名限制。

## 7. API 接入（已完成）

后端已注册：

- `provider.DriverWPS = "wps"`、`Valid`、`DefaultCapabilities`。
- `Factory.openDirectWPS` 直连构造；`wps` rclone `fs` 用于 crypt。
- `cmd/opensync/main.go` 注册 `api.NewWPSOpener()`。
- `GET /api/v1/system/info` 的 `supported_drivers` 包含 `wps`。
- `POST /api/v1/remotes` 对 `driver=wps` 校验 Cookie 与模式，默认 QPS 3.0。
- 现有 `POST /api/v1/remotes/{id}/test` 可直接测试 WPS 连接。

新增预校验接口：

```http
POST /api/v1/remotes/wps/verify
Content-Type: application/json

{
  "cookie": "wps_sid=...; csrf=...",
  "mode": "auto",
  "proxy_url": "direct"
}
```

成功响应：

```json
{
  "valid": true,
  "mode": "personal",
  "personal": true,
  "company_id": 0,
  "user_id": 123,
  "is_company_account": false,
  "is_plus": true,
  "groups": [{ "id": "10", "name": "我的云文档" }]
}
```

失败：Cookie 失效返回 HTTP 401 `WPS_AUTH_FAILED`；其他上游错误返回 502 `WPS_VERIFY_FAILED`。

## 8. 前端接线（供根代理合并）

为避免与并行驱动冲突，本分支**没有修改** `CreateConnectionWizard.tsx`、`DriverAuthState`、`format.ts`、`cloudsync.ts`、`ProviderIcon`。新增组件：

`web/src/components/wizard/WPSAuthFields.tsx`

它自带：

- `WPSAuthState` / `DEFAULT_WPS_AUTH_STATE`
- `normalizeWPSCookie`：粘贴规范化
- `maskWPSCookie`：脱敏预览
- `validateWPSAuthState`：创建/编辑校验（编辑时允许保留已保存的 `********`）
- `buildWPSConfig`：映射为 `config`（`cookie`、`mode`、`user_agent`、`cookie_expires_at`）
- `isWPSCookieExpired` / `isWPSCookieExpiringSoon`
- 验证按钮（通过 `onVerify` 注入，不在组件内直接依赖 `api.ts`）

根代理接线步骤：

1. `web/src/lib/format.ts`
   - `DriverKey` 增加 `'wps'`
   - `DRIVER_META` 增加：`{ label: 'WPS 云盘', shortLabel: 'WPS', color: 'red', subtitle: 'Cookie · 个人 / WPS 365 企业' }`
   - `getDefaultQpsForDriver` 对 `wps` 返回 `3.0`
   - `isDirectByDefaultDriver` / `getDefaultProxyForDriver` 将 `wps` 视为 `direct`
2. `web/src/lib/cloudsync.ts`
   - `DRIVER_ORDER` 增加 `'wps'`
   - `PROVIDER_CATEGORIES.wps = 'cloud'`
   - 可选：`getRemoteAccountSummary` 增加 `wps` 的模式/空间摘要
3. `web/src/lib/api.ts`
   - 增加 `WPSVerifyPayload`、`WPSVerifyResult`
   - 增加 `api.verifyWPS(payload)` 调用 `POST /api/v1/remotes/wps/verify`
4. `web/src/components/ProviderIcon.tsx` / 图标资源
   - 增加 `wps` 品牌图标（无图标时使用通用云图标）
5. `CreateConnectionWizard.tsx`
   - 驱动卡片加入 WPS
   - 组件状态使用独立 `wpsAuth: WPSAuthState`，**不要塞进 `DriverAuthState`**
   - 认证步骤渲染：

```tsx
<WPSAuthFields
  state={wpsAuth}
  onChange={(patch) => setWpsAuth((prev) => ({ ...prev, ...patch }))}
  isEdit={isEdit}
  maskedCookie={isEdit && remote?.config?.cookie === '********'}
  authExpired={remote?.status === 'auth_expired'}
  onVerify={async (state) => api.verifyWPS({
    cookie: state.cookie,
    mode: state.mode,
    proxy_url: proxyUrl,
  })}
/>
```

   - 提交时：

```ts
const built = buildWPSConfig(wpsAuth, {
  isEdit,
  maskedCookie: isEdit && remote?.config?.cookie === '********',
});
if ('error' in built) throw new Error(built.error);
const config = built.config;
```

   - 编辑态 Cookie 为 `********` 时，`buildWPSConfig` 不返回 `cookie` 字段，后端会保留已存值。

## 9. 测试与验证

协议层测试（`internal/provider/wps/wps_test.go`）使用 `httptest` 覆盖：

- Cookie 认证成功/401；个人/企业模式识别。
- `/api/v3/groups` 与 `/api/v5/groups/{gid}/files` 分页（`next_offset`）。
- 上传：SHA1/SHA256、隐藏名 `_` 前缀、预签名请求不泄露 Cookie、零字节文件、提交后 Stat。
- 下载：Range 206、忽略 Range 的 200 回退、EOF offset。
- 移动 + 改名、复制、隐藏名改名、递归删除。
- 429 -> `ErrRateLimited`、404 -> `ErrNotFound`、`DeltaList` -> `ErrUnsupported`。
- Set-Cookie 轮换持久化、Cookie 更新并发安全。

API 测试（`internal/api/wps_test.go`）覆盖创建校验、Cookie 脱敏、Factory 直连 browse、`/wps/verify` 成功与 401。

## 10. 未验证项

- 未使用真实 WPS 个人账号/企业租户验证；Cookie 失效周期、企业 `company_id`、团队空间列表字段需真机确认。
- 未验证真实 WPS 对象存储的 `expect_code`、ETag/Key 变体；测试覆盖了 `header.ETag` 与本地 SHA1 回退。
- 未验证超大文件（>2 GB）、WPS 风控、二次验证、浏览器 UA 绑定。
- 未运行真实前端向导接线（本分支只提供独立组件与接线文档）。
- 未验证 WPS 回收站/分享链接/在线文档导出，这些不在驱动范围内。
