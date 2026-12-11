# 多云盘与存储后端接入指南

本指南涵盖 `opensync` 对 **WebDAV**、**OneDrive**、**夸克网盘**、**UC 网盘**、**123 云盘**、**天翼云盘**、**移动云盘**、**联通云盘**、**115 网盘**、**阿里云盘**、**百度网盘**、**城通网盘**、**SFTP**、**SMB** 与 **S3 兼容对象存储**的接入步骤、参数和专有特性。Google Drive 的配置见 [Google Drive BYOC 配置教程](GDRIVE_BYOC_GUIDE.md)。

---

## 一、WebDAV 配置指南

`opensync` 通过裁剪引入的 `rclone/backend/webdav` 原生支持各类标准与主流自建 WebDAV 服务，支持 **URL + 账号密码** 与 **Bearer Token** 认证。进入 **网盘管理 → 添加网盘 → WebDAV** 填写连接信息即可。

### 1. 主流服务端配置参考

| 服务端 | 典型 WebDAV URL | 推荐 `Vendor` | 配置要点与避坑提示 |
| --- | --- | --- | --- |
| **Nextcloud** | `https://<host>/remote.php/dav/files/<用户名>/` | `Nextcloud` | 选择 `Nextcloud` 会自动启用 `X-OC-Mtime` 保留文件修改时间及服务端校验和；强烈建议在 Nextcloud **个人设置 → 安全 → 设备与会话** 生成**应用专用密码**（避免启用 2FA 后无法登录）。 |
| **OwnCloud** | `https://<host>/remote.php/dav/files/<用户名>/` | `OwnCloud` | 同 Nextcloud，支持服务端校验和与修改时间保留；推荐使用应用专用密码。 |
| **OpenList / AList** | `http://<NAS局域网IP>:5244/dav/`（或具体子挂载路径） | `OpenList / AList` | 在 OpenList 后台为对应用户开启 **WebDAV 读取 / 管理** 权限；同一台 NAS 或局域网内建议在 **单网盘代理覆盖** 中设为 `direct` 强制直连。 |
| **坚果云（Jianguoyun）** | `https://dav.jianguoyun.com/dav/` | `坚果云` | 使用坚果云账号和第三方应用密码。已有连接可在编辑认证时切换服务端类型。 |

### 2. 允许自签名 HTTPS 证书（仅限局域网）

如果你在家庭局域网内自建了使用自签名 TLS 证书的 Nextcloud / OpenList，可在 WebDAV 表单底部开启 **「允许自签名 HTTPS 证书」**（底层对应 `insecure_skip_verify = true`）。

> [!WARNING]
> **安全提示**：该开关会跳过服务器 TLS 证书链校验，**仅建议用于可信局域网内的自建服务**，请勿在公网 WebDAV 场景下开启，以免遭受中间人攻击。

### 3. 上传后自动 `Stat` 与 `mtime` 失真防护

许多 WebDAV 服务端（尤其是 OpenList / AList 及通用 Nginx WebDAV）在接收 `PUT` 上传时会忽略客户端提交的文件修改时间，转而将文件 `Last-Modified` 标记为服务器落盘时刻。若不处理，下次扫描很容易误判「远端文件被修改」进而触发循环同步或冲突。

`opensync` 的 `RcloneBackend.Put` 针对 WebDAV 做了专项处理：
- 每次文件上传成功后，引擎会**立即对远端对象执行一次 `Stat`**，将服务器实际记录的 `remote_mtime_ns` 与 `ETag` 回写到 `tree_baseline`。
- 后续比对结合 ±1 秒容差窗口，彻底消除因 WebDAV `mtime` 不可写导致的重复传输与误判冲突。
- 若服务端支持 WebDAV `MOVE` 方法，本地改名仍会通过服务端 `move_remote` 零流量完成；若服务端不支持 `MOVE`（返回 `ErrUnsupported`），引擎会自动降级为上传新路径 + 删旧路径。

### 4. 坚果云预设

1. 登录坚果云网页版，打开 **账户信息 → 安全选项 → 第三方应用管理**，为 OpenSync 生成第三方应用密码。[坚果云帮助中心](https://help.jianguoyun.com/?p=2064)
2. 在 **网盘管理 → 添加网盘 → WebDAV** 中选择服务端类型 **坚果云**，填写坚果云账号（通常为邮箱）和生成的应用密码。服务地址留空时使用 `https://dav.jianguoyun.com/dav/`，也可填写同步目录的 HTTPS WebDAV 地址。地址中的用户名、密码、查询参数和片段会导致保存失败。
3. 选择云端同步目录。连接支持文件上传和下载、目录创建、服务端移动和改名，以及文件和空目录删除。上传会记录坚果云返回的文件大小、修改时间和 ETag。

通过 API 配置时，使用 `driver=webdav`，在 `config` 内设置 `vendor=nutstore`、`user`、`pass` 以及可选的 `url`。默认限频为 `0.3` QPS。分页、鉴权探测、文件操作及重试均计入同一份请求配额。

- 免费账户每 30 分钟最多 600 次请求，付费账户最多 1500 次。`0.3` QPS 持续运行约为每 30 分钟 540 次请求。新建任务默认并发为 1，向导默认处理周期为一小时。同一 OpenSync 实例内，使用同一服务地址和账号的连接共享限频与冷却，目录路径和应用密码可以不同。速率取当前打开的连接中的最低设定。其他设备和应用也会占用该账号的服务端配额。[坚果云访问限制](https://help.jianguoyun.com/?p=2064)
- 单次目录请求最多返回 750 个文件和目录。OpenSync 按 `Link` 响应头中的 `rel="next"` 请求后续页面，完整列完该目录后才参与同步比对。服务端返回 429 或 503 时，连接按 `Retry-After` 进入共享冷却。短冷却可在当前读取请求内重试，长冷却由调度器安排下次同步。[坚果云分页实现](https://github.com/nutstore/obsidian-nutstore-sync/blob/main/src/api/webdav.ts)
- WebDAV 单文件上传默认上限为 500 MB，采用整文件 PUT。下载接口支持按偏移读取，同步引擎跨重试保留下载临时文件仍需要可校验的远端内容哈希。[坚果云上传限制](https://help.jianguoyun.com/?p=2064)

---

## 二、OneDrive 配置指南

`opensync` 支持两种 Microsoft Identity Platform v2.0 授权方式与 **Microsoft Graph Delta API** 增量同步，授权成功后自动探测并保存 `drive_id` / `drive_type`（兼容个人版、商业版与 SharePoint 文档库，亦可在表单中显式指定 SharePoint / 商业版 `drive_id`）：

- **方式一：OAuth 授权码流（推荐，支持 Client Secret 客户端密钥）**：适用于标准 Azure Web 机密客户端，无需开启公共客户端流，使用本地回调 `http://localhost:53682/`（与 `rclone` 默认一致，无需公网 HTTPS）。
- **方式二：在线设备码流（Device Code Flow，无需密钥）**：属于公共客户端流，无需配置回调地址与客户端密钥，但**必须**在 Azure 门户开启「允许公共客户端流 = 是」，否则微软会返回 `AADSTS70002`。

### 1. 国际版（Global）与 世纪互联中国版（21Vianet）

添加网盘时请先选择账号所属区域：

| 区域选项 | 适用账号 | 登录认证端点 | Graph API 端点 | 代理建议 |
| --- | --- | --- | --- | --- |
| **`global`（国际版）** | 个人 Microsoft 账号、国际版 Microsoft 365 商业版 / 教育版 | `https://login.microsoftonline.com` | `https://graph.microsoft.com/v1.0` | 国内网络若访问缓慢或超时，建议继承全局代理或配置单网盘代理 |
| **`cn`（21Vianet 世纪互联）** | 由世纪互联运营的中国版 Microsoft 365 商业版 | `https://login.chinacloudapi.cn` | `https://microsoftgraph.chinacloudapi.cn/v1.0` | 建议将单网盘代理设为 `direct` 直连 |

### 2. 创建 Azure 应用注册（Microsoft Entra ID）

1. 登录对应的 Azure 门户：
   - 国际版：[https://portal.azure.com](https://portal.azure.com)
   - 世纪互联版：[https://portal.azure.cn](https://portal.azure.cn)
2. 搜索并进入 **Microsoft Entra ID**（旧称 Azure Active Directory）→ 左侧 **管理 → 应用注册（App registrations）** → 点击 **+ 新注册（New registration）**。
3. 填写基础信息：
   - **名称**：如 `opensync`
   - **受支持的帐户类型（Supported account types）**：个人 + 商业版通用请选择 **「任何组织目录中的帐户和个人 Microsoft 帐户」**（若仅限本企业单租户，后续在 `opensync` 的 `Tenant ID` 中填写目录租户 ID）。
   - **重定向 URI（Redirect URI）**：
     - 若使用 **方式一（OAuth 授权码 + 客户端密钥）**：平台选 **Web**，地址填 `http://localhost:53682/`（如已配置自有公网 HTTPS 反向代理，也可填 `https://<你的域名>/app/opensync/api/v1/oauth/onedrive/callback` 实现自动回传）。
     - 若仅使用 **方式二（设备码授权）**：重定向 URI 可留空。
   - 点击 **注册（Register）**。
4. 在应用 **概述（Overview）** 页复制 **「应用程序(客户端) ID（Application (client) ID）」**。
5. **按所选授权方式二选一配置**：
   - **方式一（推荐 · 创建客户端密钥 Client Secret）**：
     - 进入左侧 **管理 → 证书和密码（Certificates & secrets）** → **客户端密码（Client secrets）** → **+ 新建客户端密码**。
     - 创建后**立即复制「值（Value）」一列**（注意：**不是「机密 ID / Secret ID」**，离开页面后「值」将隐藏）。
   - **方式二（设备码 · 开启公共客户端流）**：
     - 进入左侧 **管理 → 身份验证（Authentication）** → 向下滚动至 **高级设置（Advanced settings）** → 将 **「允许公共客户端流（Allow public client flows）」** 切换为 **「是（Yes）」** → 点击 **保存（Save）**。
6. **添加 Microsoft Graph 委托权限**：
   - 进入左侧 **管理 → API 权限（API permissions）** → **+ 添加权限（Add a permission）** → **Microsoft Graph** → **委托的权限（Delegated permissions）**。
   - 搜索并勾选以下 3 项权限后点击 **添加权限**：
     - `Files.ReadWrite.All`（读写 OneDrive 文件）
     - `offline_access`（签发 `refresh_token` 以支持后台长期自动续期）
     - `User.Read`（读取基本用户信息）

### 3. 在 `opensync` 完成授权

#### 方式一：OAuth 授权码（客户端密钥，推荐）

1. 在 `opensync` 进入 **网盘管理 → 添加网盘 → OneDrive**，选择服务区域（`global` 或 `cn`），保持默认页签 **「OAuth 授权码（客户端密钥，推荐）」**。
2. 填入 **Azure Client ID** 与 **客户端密钥（Value）**，确认 **回调地址** 与 Azure 中配置的一致（默认 `http://localhost:53682/`）。
3. 点击 **「生成微软授权链接」**，在打开的微软登录页登录并同意授权。
4. 授权后会跳转至 `http://localhost:53682/?code=...&state=...`（页面提示无法连接属正常现象），**完整复制浏览器地址栏 URL** 粘贴到下方输入框并点击 **「换取 Token」**。
5. 系统会自动填充 **Token JSON** 并调用 Graph `/me/drive` 自动识别 **Drive ID** 与 **Drive Type**（如需同步指定 SharePoint 文档库，可在此覆盖 `drive_id`），点击 **「保存网盘配置」** 即可。

#### 方式二：在线设备码授权（无需密钥）

1. 切换到 **「在线设备码（无需密钥）」** 页签，填入已开启公共客户端流的 **Azure Client ID**（单租户按需填写 `Tenant ID`）。
2. 点击 **「获取设备码」**，复制一次性 **设备验证码（User Code）** 并打开微软验证页（如 `https://microsoft.com/devicelogin`）粘贴确认。
3. 后台自动轮询通过后将自动填入 **Token JSON** 与 **Drive ID / Drive Type**，点击 **「保存网盘配置」** 即可。

### 4. Graph Delta 增量游标与 Token 自动刷新

- `opensync` 使用 Microsoft Graph `/me/drive/root/delta`（或 `/drives/{drive_id}/root/delta`）拉取远端增量变更，仅处理任务 `remote_path` 前缀内的文件变化，大幅减少列举流量与 API 消耗。
- 当 OAuth Access Token 距过期不足 2 分钟时，`OneDriveDeltaClient` 与 `rclone` 后端会自动持分网盘锁使用 `refresh_token` 换新并加密回写 SQLite，避免长驻增量同步中途报 `401`。
- 每次拉取后返回的 `@odata.deltaLink` 持久化在 `sync_tasks.remote_cursor` 中，默认每 `120` 秒（`delta_interval_sec`）增量轮询一次。
- 当长时间未同步导致游标失效（Graph 返回 HTTP `410 Gone` 或 `resyncRequired`）时，引擎会自动清空游标并无缝回退为一次全量列举以重建远端树与最新游标，无需人工介入。

### 5. OneDrive 文件名限制与大小写不敏感处理

OneDrive 对文件名有严格的保留字符规范，`opensync` 在上传前会自动通过 `ValidateOneDriveFilename` 预检并在日志中给出可读中文提示（而非盲目重试）：

- **禁用字符**：`"`、`*`、`:`、`<`、`>`、`?`、`/`、`\`、`|` 以及 ASCII 控制字符（`< 0x20` 或 `0x7f`）。
- **首尾限制**：文件名或目录名不能以 **空格** 开头或结尾，也不能以 **句点（`.`）** 结尾，不能为 `.` 或 `..`。
- **Windows 保留设备名**：不允许使用 `CON`、`PRN`、`AUX`、`NUL`、`COM0`–`COM9`、`LPT0`–`LPT9`（无论是否带扩展名，如 `CON.txt` 同样被禁止）。
- **纯大小写改名**：由于 OneDrive 路径大小写不敏感，当你将本地文件 `Photo.JPG` 改为 `photo.jpg` 时，同步引擎会自动拆分为两步服务端移动（`Photo.JPG → .opensync.tmp.<rand> → photo.jpg`），避免目标同名碰撞错误。

---

## 三、夸克网盘配置指南

> [!CAUTION]
> **非官方协议与数据安全风险声明（使用前必读）**
>
> 夸克网盘未提供官方开放 API 平台。`opensync` 的 `internal/provider/quark` 为 **Apache-2.0 纯 Go 零外部依赖实现**（参考 MIT 许可的 `OpenSync-fnOS` 协议思路并独立适配，不含任何 AGPL/OpenList 代码），支持 **夸克 App 扫码登录** 与 **浏览器 Cookie** 两种方式鉴权。
>
> 非官方协议天然存在以下风险：
> - 服务端接口调整、风控策略收紧、触发图形验证码或 HTTP `429` 频繁限流；
> - Cookie 过期导致任务暂停；
> - 非会员账号的下载/上传速率受夸克服务端策略限制。
>
> **强烈建议仅将夸克网盘作为辅助同步或第二副本，切勿将其作为重要数据的唯一冷备介质！**

### 1. 方式一：夸克 App 扫码登录（推荐，免手动抓包）

1. 打开 `opensync` → **网盘管理 → 添加网盘 → 夸克网盘**（或对已有夸克网盘点击 **「编辑 / 扫码续期」**），保持默认 **「扫码登录」** 页签。
2. 点击 **「生成登录二维码」**，后端通过纯 Go 二维码生成器向 `uop.quark.cn` 申请登录会话（`POST /api/v1/remotes/quark/qr/start`）并返回 SVG 二维码，同时前端定时轮询状态（`GET /api/v1/remotes/quark/qr/{sid}`；关闭弹窗时自动调用 `DELETE /api/v1/remotes/quark/qr/{sid}` 清理会话）。
3. 打开手机 **夸克 App** 扫描屏幕二维码并点击确认登录。
4. 确认后系统自动换取完整登录态 Cookie、校验 `/1/clouddrive/member` 并展示账号昵称、会员类型与空间容量。
5. 如全局配置了代理，请保持 **单网盘代理覆盖** 为 **`direct`**（默认已自动设为 `direct`），点击 **「保存网盘配置」** 即可（Cookie 将以 AES-256-GCM 加密存入 SQLite）。

### 2. 方式二：从 `pan.quark.cn` 获取浏览器 Cookie

如果不方便使用扫码登录，也可以手动提取浏览器 Cookie：

1. 在电脑桌面浏览器（Chrome / Edge / Firefox）打开并登录 **[https://pan.quark.cn](https://pan.quark.cn)**。
2. 按 **`F12`** 打开开发者工具，切换到 **Network（网络）** 面板，勾选 **Fetch/XHR** 过滤（或直接在过滤框输入 `drive-pc.quark.cn`）。
3. 按 **`F5`** 刷新网页，在请求列表中点击任意一条发往 `drive-pc.quark.cn` 的接口（例如 `member` 或 `sort`）。
4. 在右侧 **Headers（标头）→ Request Headers（请求标头）** 中找到 **`Cookie:`** 一行，**完整复制其右侧全部值**（须包含 `__pus`、`__puus` 等核心登录态字段）。
5. 打开 `opensync` → **网盘管理 → 添加网盘 → 夸克网盘**，切换到 **「手动粘贴 Cookie」** 页签：
   - 将完整字符串粘贴到 **浏览器 Cookie** 输入框；
   - 点击 **「校验 Cookie」**，后端实时验证并展示**账号昵称、会员类型与已用/总容量**；
   - 确认 **单网盘代理覆盖** 为 **`direct`** 后点击 **「保存网盘配置」**。

### 3. `__puus` 自动刷新与 45 分钟长传保活机制

夸克桌面协议会在部分响应的 `Set-Cookie` 头中滚动下发新的会话票据（尤其是 `__puus`）。如果客户端不更新，旧 Cookie 会较快失效。

`opensync` 在 `quark.CookieStore` 与传输层内置了双重保活机制：
- **全链路 `Set-Cookie` 自动回写**：每一次 API 调用与文件下载响应都会自动解析 `Set-Cookie`；一旦检测到 `__puus` 或其他会话 Cookie 更新，立即合并并通过回调重新以 **AES-256-GCM** 加密持久化回 SQLite（`remotes.config_enc`）。
- **45 分钟长传保活**：大文件长时间上传期间，客户端按 45 分钟周期主动执行会话保活，避免上传耗时过长导致 `__puus` 过期。

### 4. 单遍哈希秒传、跨重启分片续传与原子覆盖替换

夸克驱动（`internal/provider/quark/transfer.go`）采用完整的三段式上传与断点下载架构：

1. **单次顺序读盘计算 `MD5 + SHA1`（零临时盘落盘）**：执行器端到端保留 `io.ReadSeeker`，上传前只需顺序读取本地文件一遍同时算出 `MD5` 与 `SHA1`，原地回卷读取，彻底消除大文件落盘 `/tmp` 副本。
2. **预上传 + 秒传校验**：依次请求 `POST /1/clouddrive/file/upload/pre` 与 `POST /1/clouddrive/file/upload/update/hash`；若服务端返回 `finish == true`，**直接秒传命中，0 上传流量秒级完成**！
   - *提示*：如果为夸克网盘开启了 `rclone crypt` 客户端加密，每个文件都会使用随机 Nonce 在本地加密，因此密文不会命中云端秒传，将自动走分片上传通道。
3. **阿里云 OSS 分片上传 + 跨重启断点续传**：未命中秒传时，按服务端返回的 `part_size`（缺省回退 `10 MiB`）逐片向 `/1/clouddrive/file/upload/auth` 申请 OSS 签名，`PUT` 上传分片并收集 `ETag`，最后调用 `/1/clouddrive/file/upload/finish` 合并落盘。对于非加密任务，执行器在 `<dataDir>/upload_resume/` 持久化分片断点状态并通过 `provider.WithUploadResumePath` 透传，中断或进程重启后自动跳过已上传分片继续续传。
4. **原子覆盖替换**：更新远端已存在的同名文件时，驱动先完成新文件上传校验后再替换旧文件，避免上传中断导致远端历史文件损坏或丢失。
5. **流式 `Range` 断点下载**：通过 `/1/clouddrive/file/download` 获取临时直链，携带 `Cookie`、`Referer: https://pan.quark.cn/` 与 `Range: bytes=<offset>-` 流式下载至 `.opensync.tmp.<ulid>`，下载完成后原子重命名落盘。

### 5. 保守限频默认值与并发调优建议

为避免触发夸克风控，驱动内置了标准库令牌桶限流器与 **4096 条目 `path ↔ fid` LRU 缓存**（任务启动时预热已有映射，大幅减少目录探测请求）：

| 参数 | 默认值 | 推荐调优范围 | 说明 |
| --- | --- | --- | --- |
| **网盘 API 限频（`rate_limit_qps`）** | **`2.0` QPS** | `1.0` – `3.0` QPS | 夸克目录扫描与秒传元数据查询均走此令牌桶。海量小文件或频繁 429 时请调低至 `1.0`–`1.5`；SVIP 账号可谨慎试探 `3.0`，不建议超过 `4.0`。 |
| **任务并发传输数（`concurrency`）** | **`2`** | `1` – `2`（普通）<br>`2` – `3`（SVIP） | 过高的并发上传/下载极易触发限速或 429 封禁，建议保持在 `1`–`2`。 |
| **定时全量扫描间隔（`scan_interval_sec`）** | `1800` 秒（30 分钟） | `1800` – `7200` 秒 | 夸克无原生增量 Delta 接口，需分页遍历远端目录；若同步目录文件数超过数万，建议将全量扫描间隔适当调大，日常本地变更交由 `fsnotify` 实时触发。 |

### 6. `401` / `429` 风控熔断与一键续期

- **429 限流自动退避**：当收到 HTTP `429` 或业务码 `31023`（请求过于频繁）时，驱动自动执行指数退避（**`30s → 2m → 8m`**，上限 `10m`，若服务端返回更大的 `Retry-After` 则优先遵守）。重试耗尽后任务会安全暂停，**所有已完成文件均已原子提交进 `tree_baseline`**，绝不白传。
- **401 / Cookie 失效即时熔断**：当 API 返回 HTTP `401` 或业务码 `31001` / `31002` / `41001`（未登录 / 登录失效）时，系统立即将该夸克网盘状态置为 **`auth_expired`**，自动暂停所有关联同步任务，并在总览页与网盘卡片顶部显示红色告警横幅。普通 HTTP `403` 可能是风控或 CDN 拒绝直链，只有响应体明确表示未登录 / 登录失效时才会熔断。
- **CDN 直链下载失败**：CDN 返回 `401` / `403` / `412` 时会刷新直链并重试一次；仍失败只让当前文件失败，不会把整个连接标记为凭据过期。
- **一键无损续期（扫码或粘贴 Cookie）**：
  1. 在 `opensync` 网盘卡片上点击 **「立即更新凭据 / Cookie」**（或 **「编辑 / 更新凭据」**）；
  2. 直接用夸克 App **扫码续期**，或重新复制 `pan.quark.cn` 最新 Cookie 粘贴并校验；
  3. 点击 **「保存更新」**，网盘状态自动恢复为 **就绪（`ready`）**，前往任务列表恢复同步即可从上次已提交的基准断点继续传输，无需重传历史文件。

---

## 四、UC 网盘配置指南

> [!CAUTION]
> **非官方协议与数据安全风险声明**
>
> UC 网盘与夸克网盘共享同源的阿里云 PDS 网盘桌面协议，`opensync` 通过 `internal/provider/quark` 的 **UC Profile**（端点 `https://pc-api.uc.cn`、`pr=UCBrowser`、`Referer: https://drive.uc.cn/`）纯 Go 零依赖实现。同样属于非官方协议，存在限流、风控与 Cookie 失效风险，**请勿将其作为重要数据的唯一冷备介质**。

### 1. 从 `drive.uc.cn` 获取浏览器 Cookie

1. 在电脑桌面浏览器打开并登录 **[https://drive.uc.cn](https://drive.uc.cn)**。
2. 按 **`F12`** 打开开发者工具，切换到 **Network（网络）** 面板，在过滤框输入 `pc-api.uc.cn`。
3. 按 **`F5`** 刷新页面，点击任意发往 `pc-api.uc.cn` 的请求（如 `member` 或 `sort`）。
4. 在 **Request Headers（请求标头）** 中复制完整的 **`Cookie:`** 值（须包含 `__pus`、`__puus` 等核心字段）。
5. 打开 `opensync` → **网盘管理 → 添加网盘 → UC 网盘**：
   - 粘贴 Cookie 并点击 **「校验 Cookie」**，确认返回账号昵称与空间容量；
   - 保持 **单网盘代理覆盖** 为 **`direct`**，按需开启 `rclone crypt` 加密后点击保存。

### 2. 核心能力与调优建议

- **与夸克对等的完整传输能力**：自动捕获 `Set-Cookie` 刷新 `__puus` 并加密回写 SQLite、45 分钟长传保活、单遍 `MD5 + SHA1` 秒传、阿里云 OSS 分片上传 + 跨重启断点续传（非加密模式）、原子覆盖替换、流式 `Range` 断点下载与原生 `rclone crypt` 加密。
- **推荐参数**：默认限频 `2.0 QPS`、任务并发 `2`、全量扫描间隔 `1800`–`7200` 秒；如遇 429 限流可调低至 `1.0`–`1.5 QPS`。

---

## 五、123 云盘配置指南

`opensync` 内置纯 Go 零外部依赖的 **123 云盘双协议驱动（`internal/provider/pan123`）**，支持 **开放平台 OpenAPI（推荐）** 与 **个人账号 Web** 两种接入方式，均完整支持稳定 `FID` 零流量移动、MD5 秒传、跨重启分片续传与 `rclone crypt` 客户端加密。

### 1. 方式一：开放平台 OpenAPI（推荐）

开放平台使用 123 云盘官方 API（`https://open-api.123pan.com`），稳定可靠且无验证码风控干扰：

1. 在 123 云盘开放平台申请应用并获取 **`Client ID`** 与 **`Client Secret`**（也可直接填入已签发的 `Access Token`）。
2. 进入 `opensync` → **网盘管理 → 添加网盘 → 123 云盘**，选择协议模式 **「开放平台 OpenAPI（推荐）」**。
3. 填入 `client_id` 与 `client_secret`（如已开通直链服务，可按需开启 **直链下载加速 `use_direct_link`**，并选填直链签名密钥 `direct_link_key` 与链接有效时长 `direct_link_ttl`，默认 `30` 分钟）。
4. 点击 **「校验账号」**（调用 `POST /api/v1/remotes/pan123/verify`），确认显示账号信息与空间配额。
5. 建议将 **单网盘代理覆盖** 设为 **`direct`**，按需配置 `rclone crypt` 加密后保存。
6. **自动特性**：
   - **Token 自动续期**：在 `access_token` 临近过期（提前 10 分钟安全余量）时自动调用开放平台换新并加密持久化回 SQLite；
   - **≤1 MiB 小文件单步直传**：小文件无需走多步预创建与轮询，直接走单步上传通道以降低延迟和 API 消耗。

### 2. 方式二：个人账号 Web 协议

若暂未申请开放平台开发者资质，可切换至 **「个人账号（Web 协议）」** 页签：

1. 填写 123 云盘登录账号（手机号/邮箱）与登录密码，点击 **「校验账号」** 并保存。

> [!WARNING]
> **个人 Web 协议提示**：个人账号接口属于非官方 Web 协议，若账号触发 123 云盘异地或高频安全风控（报错提示需要短信验证码或微信登录验证），请先在电脑浏览器登录 123 云盘官方网页完成安全验证后再回 `opensync` 重试或更新凭证；长期生产使用强烈建议切换为 **开放平台 OpenAPI**。

### 3. 防截断保护、跨重启续传与调优参数

- **分页 fail-closed 防截断校验**：列举目录分页时，若接口中途报错、游标异常或返回条目与服务端计数存在不一致，驱动会立即中止并返回错误（`ErrInconsistentListing`），**绝不把残缺的远端列表交给同步引擎**，彻底避免因接口异常导致本地文件被误判删除。
- **跨重启分片断点续传**：非加密大文件上传时通过 `<dataDir>/upload_resume/` 持久化已上传分片状态，中断或重启后跳过已完成分片续传。
- **推荐参数**：默认 API 限频 `3.0 QPS`（开放平台内置分接口令牌桶限流）、任务并发 `3`；单网盘代理建议设为 `direct`。

---

## 六、SFTP 配置指南

`opensync` 按需引入 `rclone/backend/sftp` 并结合自研 **TOFU 主机公钥校验模块（`internal/provider/sftp_hostkey.go`）**，可将任意 Linux 服务器、VPS 或支持 SSH/SFTP 的其他 NAS 作为同步目标。

### 1. 连接与认证配置

进入 **网盘管理 → 添加网盘 → SFTP**，按需填写：

| 字段 | 必填 | 说明 |
| --- | :---: | --- |
| **主机（`host`）** | 是 | 目标服务器 IP 或域名（支持 IPv6） |
| **端口（`port`）** | 否 | SSH 端口，默认 `22` |
| **用户名（`user`）** | 是 | SSH 登录用户名 |
| **密码（`pass`）** | 二选一 | SSH 登录密码；认证方式会以 `auth_mode` 记录，切换方式时会清理不再使用的旧凭据 |
| **PEM 私钥（`key_pem`）** | 二选一 | 直接粘贴 OpenSSH / PEM 私钥内容（经 AES-256-GCM 加密存库，不在磁盘残留明文私钥文件） |
| **私钥口令（`key_file_pass`）** | 否 | 若 `key_pem` 设置了 Passphrase，在此填写口令 |
| **主机公钥（`host_keys`）** | 推荐 | 固定服务器 SSH 主机公钥（TOFU 防中间人攻击），强烈建议点击一键抓取并核对指纹 |

### 2. TOFU 主机公钥一键抓取与校验（推荐）

为防止公网或复杂网络环境中的 SSH 中间人攻击（MITM），`opensync` 提供了内置的 TOFU（Trust On First Use）主机公钥抓取工具：

1. 填好 **主机（`host`）** 与 **端口（`port`）** 后，点击表单中的 **「抓取主机公钥」**（调用 `POST /api/v1/remotes/sftp/hostkey`）。
2. 后端会发起一次仅执行 SSH 密钥交换的探测连接（**不会发送任何密码或私钥**），抓取目标服务器呈现的公钥、密钥算法（如 `ssh-ed25519`）以及 **`SHA256` 指纹**。
3. 核对指纹与目标服务器本机输出一致（可在目标服务器执行 `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub` 交叉验证），点击确认自动填入 **`host_keys`**。
4. `host_keys` 兼容完整 OpenSSH `known_hosts` 行（`host algo base64 [comment]`）与裸公钥（`algo base64`），支持多行或逗号分隔多把公钥（如同时固定 Ed25519 与 RSA 公钥），保存后每次连接都会严格校验主机公钥。
5. 抓取流程会沿用连接配置的代理（HTTP CONNECT / SOCKS5）；非法指纹或无法解析的 `host_keys` 会被明确拒绝，不会降级为未固定模式。留空 `host_keys` 则表示明确不固定主机公钥。

### 3. 能力与建议

- **完整能力**：原生支持服务端移动/改名（零流量）、精确保留文件 `mtime`、视远端 Shell 环境支持 MD5/SHA1 校验和，以及原生 `rclone crypt` 端到端加密。
- **远端路径（`remote_path`）**：在创建同步任务时，填写目标用户目录的相对路径或绝对路径（如 `/data/backup` 或 `backup/nas`）。
- **限频（`rate_limit_qps`）**：`0` 表示不限速；大于 `0` 时按连接共享的“操作级”令牌桶限流（每次列举、读取、写入等操作消耗一个令牌），与传输带宽限速相互独立。

---

## 七、SMB 配置指南

`opensync` 按需引入 `rclone/backend/smb`，适合在家庭或办公局域网内与 **Windows 共享文件夹、群晖/威联通/飞牛等其他 NAS 或 Samba 服务器** 建立双向同步。

### 1. 连接配置

进入 **网盘管理 → 添加网盘 → SMB**，填写以下字段：

| 字段 | 必填 | 说明 |
| --- | :---: | --- |
| **主机（`host`）** | 是 | 局域网内 SMB 服务器 IP 或主机名 |
| **端口（`port`）** | 否 | 默认 `445` |
| **用户名（`user`）** | 否 | SMB 登录账号（匿名共享可留空，但强烈建议使用专用账号） |
| **密码（`pass`）** | 否 | SMB 登录密码（加密存库） |
| **域 / 工作组（`domain`）** | 否 | 默认 `WORKGROUP`，AD 域环境填写实际域名 |
| **SPN（`spn`）** | 否 | Kerberos 服务主体名，仅在需要自定义 SPN 的企业域环境填写 |

### 2. 路径填写与使用建议

- **共享名包含在任务的 `remote_path` 中**：SMB 连接本身位于服务器根级别，创建同步任务时请在 **远端路径** 填上共享文件夹名及子目录（例如 `/Public/NAS-Backup`），也可直接点击远端目录浏览器逐级选择。
- **安全建议**：SMB 仅建议在可信局域网或加密 VPN（如 WireGuard / Tailscale）中使用，切勿将 445 端口直接暴露到公网。
- **能力特性**：支持服务端零流量改名/移动、保留 `mtime`、自动兼容 Windows/SMB 大小写不敏感路径的纯大小写改名，并完整支持 `rclone crypt` 端到端加密。

---

## 八、S3 兼容对象存储配置指南

`opensync` 内置 **纯 Go 零外部依赖的 AWS Signature Version 4 S3 驱动（`internal/provider/s3`）**，未引入庞大的 AWS SDK v2，在保持单二进制约 ~30 MB 的同时兼容主流公有云与自建对象存储。

### 1. 主流 S3 服务商配置参考

| 服务商 | `Endpoint` 示例 | `Region` 默认值 | Path-Style | `list_version` | `disable_http2` | `etag_md5` |
| --- | --- | --- | --- | :---: | :---: | :---: |
| **AWS S3** | 留空（按 Region 生成 `https://s3.<region>.amazonaws.com`） | `us-east-1` | `false` | `2` | 否 | `auto` |
| **Cloudflare R2** | `https://<account_id>.r2.cloudflarestorage.com` | `auto` | `true` | `2` | 否 | `auto` |
| **MinIO（自建）** | `http://<NAS或服务器IP>:9000` | `us-east-1` | `true` | `2` | 否 | `auto` |
| **阿里云 OSS** | `https://oss-cn-hangzhou.aliyuncs.com` | `oss-cn-hangzhou` | `false` | `2` | 否 | `auto` |
| **腾讯云 COS** | `https://cos.ap-guangzhou.myqcloud.com` | `ap-guangzhou` | `false` | `1` | 否 | `auto` |
| **Backblaze B2** | `https://s3.us-west-004.backblazeb2.com` | `us-west-004` | `false` | `2` | 否 | `auto` |
| **Ceph RGW** | `https://s3.example.com` | `us-east-1` | `true` | `1` | 否 | `auto` |
| **SeaweedFS** | `http://<NAS或服务器IP>:8333` | `us-east-1` | `true` | `1` | 否 | `auto` |
| **Garage** | `http://<NAS或服务器IP>:3900` | `garage` | `true` | `2` | 否 | `auto` |
| **RustFS** | `http://<NAS或服务器IP>:9000` | `us-east-1` | `true` | `2` | 否 | `auto` |
| **华为云 OBS** | `https://obs.cn-north-4.myhuaweicloud.com` | `cn-north-4` | `false` | `1` | 否 | `auto` |
| **火山引擎 TOS** | `https://tos-s3-cn-beijing.volces.com` | `cn-beijing` | `false` | `2` | 是 | `auto` |
| **其他 S3 兼容** | `https://s3.example.com` | `us-east-1` | `true` | `auto` | 否 | `auto` |

### 2. 必填与高级参数说明

进入 **网盘管理 → 添加网盘 → S3 对象存储**：

- **基础字段**：`bucket`（存储桶名）、`access_key_id`、`secret_access_key`、`endpoint`、`region`（留空时使用所选预设的默认值）；除 AWS S3 外，Endpoint 均为必填。支持选填临时凭证 **`session_token`**。
- **一键校验**：点击 **「测试 / 校验 S3 配置」**（调用 `POST /api/v1/remotes/s3/verify`），校验签名鉴权与存储桶访问权限。
- **高级选项**：
  - `force_path_style`：留空自动智能识别（对 MinIO、IP 地址、`localhost` 等自动启用 Path-Style，AWS/OSS/COS 默认 Virtual-Host），也可显式设为 `true` 或 `false`；
  - `list_version`：可选 `auto`、`1`、`2`；Ceph、SeaweedFS、腾讯云 COS 与华为云 OBS 默认使用 V1，其余预设默认 V2 或自动；
  - `disable_http2`：火山引擎 TOS 默认禁用 HTTP/2，其他预设默认启用；
  - `etag_md5`：可选自动、信任、不信任；部分网关的分片对象 ETag 不是 MD5，误用会导致校验失败，通常保持自动即可；
  - `chunk_size`：分片上传每片大小，默认 `8 MiB`（符合 S3 规范最低 `5 MiB`）；
  - `upload_concurrency`：单文件并发上传分片数，默认 `3`（上限 `16`）；
  - `acl`、`storage_class`、`server_side_encryption`、`directory_markers`：按云厂商策略按需填写；
  - 支持单网盘代理覆盖（例如自建内网 MinIO 设为 `direct`，海外 S3/R2 走代理）。

### 3. 核心特性

- **分片上传 + `ListParts` 跨重启断点续传**：超过分片阈值的大文件自动走 S3 Multipart Upload；非加密任务下，执行器在 `<dataDir>/upload_resume/` 保存 `UploadId` 与文件头指纹，中断或重启后驱动调用 S3 `ListParts` 核对云端已落盘分片并直接跳过已传分片续传，大幅节省大文件流量。
- **服务端移动（`CopyObject + DeleteObject`）**：本地改名或跨目录移动时，S3 驱动直接在云端完成对象复制并清理旧键，零 NAS 上下行流量。
- **端到端加密**：完整支持 `rclone crypt` 包装；脱离 `opensync` 时可直接使用官方 `rclone` 的 `s3` + `crypt` 后端在线解密恢复（详见 [rclone crypt 独立解密恢复指南](RCLONE_CRYPT_DECRYPT.md)）。

### 4. 兼容性限制

- **大于 5 GiB 的对象移动**：S3 `CopyObject` 单次复制上限为 5 GiB，超过该大小必须使用 `UploadPartCopy` 分段复制；服务端未实现 `UploadPartCopy` 时，移动会明确失败。
- **华为云 PFS**：并行文件系统请使用 `list_version=1`；华为云 OBS 预设已默认 V1，PFS 场景不要改为 V2。
- **火山引擎 TOS**：按官方 rclone 指南禁用 HTTP/2（`disable_http2=true`），否则可能出现连接或传输异常。
- **Garage**：`region` 必须与 Garage 服务端配置中的 `s3_region` 完全一致，预设默认值为 `garage`。
- **自签名证书**：局域网 MinIO、Ceph 等服务使用自签名 HTTPS 时，可临时开启 `insecure_skip_verify`；生产环境建议改用受信任证书。

---

## 九、天翼云盘（189PC）配置指南

`opensync` 内置纯 Go 的 **天翼云盘 189PC 驱动（`internal/provider/cloud189`）**，支持个人云与家庭云、目录批量移动 / 删除、MD5 秒传与分片上传。

1. 进入 **网盘管理 → 添加网盘 → 天翼云盘**，选择 **个人云** 或 **家庭云**。
2. 填写天翼账号（手机号 / 邮箱）与密码；若账号开启异地登录保护，在「短信验证码 / 设备 ID」中填入收到的短信验证码。
3. 点击 **「校验账号并获取会话」**，成功后会自动回填 `access_token`、`refresh_token`、`session_key`、`session_secret` 等会话凭据。
4. 家庭云可填写 `family_id`（留空自动选择默认家庭云）；个人云根目录默认 `-11`，也可填写自定义 `root_folder_id`。

> 也可以直接填写 `refresh_token` 替代账号密码。勾选「启用秒传」后，相同内容文件可跳过实际上传；分片上传并发数建议保持默认 `3`。

---

## 十、移动云盘（中国移动云盘 · 新个人云）配置指南

`opensync` 内置纯 Go 的 **中国移动云盘 139 新个人云驱动（`internal/provider/cloud139`）**，支持扫码登录、`Authorization` 手动填写、令牌自动续期、SHA-256 秒传、并行分片、断点续传与覆盖写原子交换。

1. 进入 **网盘管理 → 添加网盘 → 移动云盘**。
2. 推荐使用 **「扫码登录」**：点击「获取移动云盘扫码二维码」，使用中国移动云盘 App 或微信扫码并在手机端确认；成功后会自动回填 `Authorization`。
3. 也可切换到 **「手动填写 Authorization」**：登录 `yun.139.com`，打开浏览器开发者工具（F12）→ 网络 → 任意个人云接口请求头，复制完整的 `Authorization`；可带 `Basic ` 前缀，也可只粘贴 Base64 值。
4. 可选配置根目录 ID（默认 `/`）、单文件上限模式（PC 协议 500 GB / 网页协议 50 GB）、删除方式（回收站 / 永久删除）与分片上传并发数（1~6，默认 2）。
5. 点击 **「校验凭证并查看容量」** 验证账号与配额；驱动会在令牌剩余不足 15 天时自动调用续期接口。

> 并行分片依赖 SHA-256 中间态寄存器；若服务端拒绝并行上传，驱动会自动降级为串行分片。覆盖写会先备份旧文件再发布新文件，失败时保留原文件。

---

## 十一、115 网盘配置指南

在 **网盘管理 → 添加网盘 → 115 网盘** 中选择登录方式。

- **个人 Cookie（CK）**。在 115 网页版登录本人账号，从浏览器开发者工具的网络请求头复制 Cookie，粘贴包含 `UID`、`CID`、`SEID` 的内容。有 `KID` 时一并粘贴。点击「校验 Cookie 并查看容量」。Cookie 失效后，在连接设置中粘贴新的 Cookie。
- **115 App 扫码授权（PKCE）**。填写 115 开放平台应用的 AppID，获取二维码后用 115 App 扫码确认。向导自动回填 Token。
- **手动填写 Token**。点击「获取 Token」打开 OpenList Token，在页面选择 115 网盘授权。将取得的开放平台令牌粘贴回向导。仅填写 Access Token 时，过期后需手动替换。填写 Refresh Token 可以自动续期。 [OpenList Token](https://api.oplist.org/)

根目录 CID 默认为 `0`。两种协议都支持 SHA1 秒传和 OSS 分片上传，分片按顺序发送。编辑已有连接时，切换 Cookie 和开放平台协议需在同步历史选项中选择重建基线。

---

## 十二、阿里云盘 OpenAPI 配置指南

`opensync` 内置纯 Go 的 **阿里云盘 Open 驱动（`internal/provider/aliyundrive`）**，支持资源库 / 备份盘 / 默认盘、SHA1 + proof_code 秒传、分片上传、跨重启续传与北京内网 OSS 上传。

1. 在阿里云盘开放平台申请应用，获得 **`client_id`** 与 **`client_secret`**。
2. 进入 **网盘管理 → 添加网盘 → 阿里云盘**，在「阿里云盘网页授权」页签填写同一应用的 `client_id` 与 `client_secret`。默认回调地址为 `oob`，授权页会直接显示授权码；如应用后台要求固定回调地址，请改为该地址。
3. 点击 **「生成阿里云盘授权链接」**，在浏览器登录并同意授权，把授权码或完整回调 URL 粘贴回页面，点击 **「换取 Token」**。成功后会自动填入 `access_token`、`refresh_token` 与过期时间。
4. 点击 **「校验 Token 并发现 Drive ID」**，成功后会自动回填 `drive_id` 与最新 Token。
5. 如果已有自行获取的 Refresh Token，可切换到「手动 Token / 在线刷新」页签；「在线续期地址」默认使用 `https://api.oplist.org/alicloud/renewapi`，使用自建应用凭据时可留空。
6. 可选填写 `root_folder_id`、删除方式（回收站 / 永久删除）、秒传开关、内网上传与上传并发数。

> 覆盖写时驱动会先把旧文件移入回收站，再创建新文件；即使后续上传失败，旧版本仍可在回收站恢复。若需要永久删除，请使用连接设置中的删除操作，而不是依赖覆盖写。

---

## 十三、百度网盘 OpenAPI 配置指南

`opensync` 内置纯 Go 的 **百度网盘 OpenAPI 驱动（`internal/provider/baidupan`）**，支持预上传秒传、分片上传、跨重启续传、动态上传域名与官方 / `crack` 下载模式。

1. 在百度网盘开放平台创建应用，获得 **AppKey（`client_id`）** 与 **SecretKey（`client_secret`）**。
2. 进入 **网盘管理 → 添加网盘 → 百度网盘**，在「百度网盘网页授权」页签填写同一应用的 AppKey 与 SecretKey。默认回调地址为 `oob`，授权页会直接显示授权码；如应用后台要求固定回调地址，请改为该地址。
3. 点击 **「生成百度网盘授权链接」**，在浏览器登录并授权，把授权码或完整回调 URL 粘贴回页面，点击 **「换取 Token」**。成功后会自动填入 `access_token`、`refresh_token` 与过期时间。
4. 点击 **「校验 Token 并查看账号」**，成功后会自动回填昵称、会员等级与根路径；`root_path` 默认 `/`，建议填写应用目录（如 `/apps/opensync`）。
5. 如果已有自行获取的 Refresh Token，可切换到「手动 Token / 在线刷新」页签；「在线续期地址」默认使用 `https://api.oplist.org/baiduyun/renewapi`，使用自建应用凭据时可留空。
6. 下载方式可选 **official（官方）** 或 **crack（第三方直链，需自备 UA）**；上传域名默认动态获取，获取失败时回退到官方 PCS 域名。

> Refresh Token 与 AppKey/SecretKey 必须来自同一个百度应用。通过 `https://api.oplist.org/baiduyun/callback` 获取的令牌属于 OpenList 内置应用，此时 AppKey/SecretKey 必须留空；使用自建应用时，必须用该应用自己的回调地址换取令牌，并填写对应的 AppKey/SecretKey。百度 Refresh Token 只能使用一次，重复使用会返回 `refresh token has been used`，随后可能触发百度安全策略并提示 `Please try again later`。OpenSync 会为同一连接共享续期会话；仍应避免多个 OpenSync 连接、实例或多个外部程序同时使用同一令牌。触发安全策略后需等待百度解除限制并重新授权。

> 百度网盘 OpenAPI 不支持 0 字节文件，遇到空文件时 OpenSync 会返回明确错误而不是创建假记录；请在上传前排除空文件，或改用其他云盘保存。

---

## 十四、联通云盘（沃盘）配置指南

1. 登录沃盘网页版，在浏览器开发者工具的「网络」中查找登录响应里的 `refresh_token`。也可登录沃盘 H5，在「应用 → 会话存储空间」中获取令牌。[沃盘网页版](https://pan.wo.cn/) · [沃盘 H5](https://panservice.mail.wo.cn/h5/wocloud_ai/login) · [OpenList 取令牌图解](https://doc.oplist.org/guide/drivers/wopan)
2. 在 OpenSync 的添加连接向导中选择 **联通云盘（沃盘）**，填写 **Refresh Token**。可同时填写 **Access Token**，也可单独使用至少 16 字节的 Access Token。仅填写 Access Token 时，到期后需手动更新。
3. 根目录 ID 默认 `0`。家庭空间需填写 **家庭空间 ID**，可从联通智家 App 的家庭邀请链接中读取 `groupId`。指定子目录时填目录列表返回的 `id`。家庭空间所需的根目录 ID 以账号实际返回为准。
4. 保存连接后点击 **测试连接**，再选择同步目录。OpenSync 会加密保存续期返回的新令牌。默认直连，每秒最多发起约 3 个接口请求，可在连接设置中调整。

沃盘的接口使用浏览器 User-Agent。遇到 HTTP 403 时，检查连接代理或在高级配置中填写当前浏览器的 User-Agent。HTTP 401 和沃盘的 `9999` 响应会触发一次续期，网关返回的 HTTP 403 会显示诊断信息。

上传按网页协议顺序发送分片。常规分片为 8 MiB，末尾不足 8 MiB 的余量合并到末片。网络错误时可重传当前分片，应用重启后需重新上传。覆盖时驱动先上传临时文件，再把旧版本改名备份，确认新版本已发布后才清理备份。扫描遇到遗留的 `.opensync.tmp.wopan.recovery.*` 会暂停该次同步，可按错误中的路径在沃盘网页核对并恢复文件。

同步依赖目录枚举、对象 ID、大小和服务端创建时间。沃盘接入目前没有远端增量游标、内容哈希或修改时间写入能力。启用客户端加密后，OpenSync 仍可直接同步，离线解密需先下载密文目录。[rclone crypt 独立解密指南](RCLONE_CRYPT_DECRYPT.md)

实现采用沃盘网页的旧版协议。目录、令牌轮换、分片和文件操作已在模拟服务上验证，个人和家庭账号的线上表现仍需真实账号确认。[OpenList 沃盘驱动](https://github.com/OpenListTeam/OpenList/tree/main/drivers/wopan) · [wopan-sdk-go](https://github.com/OpenListTeam/wopan-sdk-go) · [沃盘网页上传实现](https://pan.wo.cn/js/app.fed41285e32f93629919.js)

---

## 十五、城通网盘 OpenAPI 配置指南

1. 登录城通网盘后台，在 **开放接口登录密钥管理** 中生成或查看开放接口专用 Session。
2. 进入 **网盘管理 → 添加网盘 → 城通网盘**，在 **开放接口 Session** 中粘贴密钥，再选择 **公共空间** 或 **私有空间**。
3. 根目录 ID 可留空，默认使用所选空间的根目录 `d0`。也可以填写目录 ID（例如 `d123456`），把整个连接限制在该目录下。随后在任务中选择同步目录。

| `config` 字段 | 用途 |
| --- | --- |
| `session` | 开放接口 Session，必填。出现认证失效时，在后台生成新密钥并编辑连接。 |
| `cloud_type` | `public` 为公共空间，也是默认值。`private` 为私有空间。 |
| `root_folder_id` | 空间内的根目录 ID，可用纯数字或 `d` 前缀格式。 |

驱动标识为 `ctfile`，默认请求速率为 3 QPS。同步通过目录分页扫描获取变更，下载使用城通返回的直链，节点支持 HTTP Range 时可从已有偏移继续读取。删除会把文件或目录移入城通回收站。

上传先用完整文件 MD5 和大小申请秒传。需要传输内容时，驱动按块读取数据并发送一个流式 `multipart/form-data` 请求。公开 OpenAPI 未描述独立分片提交或跨重启续传。覆盖同名文件时，OpenSync 在新文件上传并校验后切换名称。若服务端状态无法确认，错误会给出临时文件或备份的位置，以便在城通后台查看。账号配额、单文件上限和下载速度由城通决定。[城通 OpenAPI 文档](https://openapi.ctfile.com/)
