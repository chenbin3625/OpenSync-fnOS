# Google Drive BYOC 配置教程

本教程指导你在 Google Cloud Console 创建个人专属的 **桌面应用（Desktop App）OAuth 凭证（BYOC: Bring Your Own Credentials）**，并通过 **PKCE 环回粘贴流** 或 **`rclone authorize` 导入** 将 Google Drive 安全接入 `fn-cloudsync`。

## 为什么推荐使用 BYOC？

1. **Google 官方政策限制**：Google 的 Device Code Flow 不支持完整 Google Drive 读写权限（`https://www.googleapis.com/auth/drive`），且该权限属于 Restricted Scope，开源项目无法在代码中硬编码公共 Client Secret。
2. **独享 API 配额与完全自主可控**：使用个人 GCP 凭证可独享独立的每日 API 调用额度，避免与海量公共用户争抢配额触发限流，且无需依赖任何第三方公网中转服务器。

---

## 第一步：创建 GCP 项目并启用 Google Drive API

1. 访问 [Google Cloud Console](https://console.cloud.google.com/) 并使用你的 Google 账号登录。
2. 点击顶部项目下拉框 → **新建项目（New Project）**，名称可填 `fn-cloudsync`（可随意命名），点击 **创建（Create）** 并切换到该项目。
3. 在左侧菜单进入 **API 和服务 → 库（APIs & Services → Library）**。
4. 搜索 **`Google Drive API`**，点击进入后选择 **启用（Enable）**。

---

## 第二步：配置 OAuth 同意屏幕并「发布应用」

1. 在左侧菜单进入 **API 和服务 → OAuth 同意屏幕（OAuth consent screen）**（新版控制台可能归在 **Google Auth Platform → Overview / Audience** 下）。
2. 如果尚未初始化，选择用户类型为 **外部（External）** 并点击创建：
   - **应用名称（App name）**：如 `fn-cloudsync`
   - **用户支持电子邮件（User support email）**：选择你的 Gmail 邮箱
   - **开发者联系信息（Developer contact information）**：填写你的邮箱
   - 点击 **保存并继续（Save and Continue）**。
3. **范围（Scopes）** 页面可直接点击 **保存并继续**（也可以手动添加 `https://www.googleapis.com/auth/drive`，授权时应用会动态请求此 Scope）。

> [!CAUTION]
> **极其重要：务必点击「发布应用（Publish App）」，否则 `refresh_token` 每 7 天强制过期！**
>
> - Google 对处于 **「测试（Testing）」** 状态的外部 OAuth 应用施加了硬性限制：签发的 `refresh_token` **在 7 天后自动失效**，届时 NAS 后台同步会报错 `invalid_grant` 并中断。
> - 请进入 **OAuth 同意屏幕（或 Google Auth Platform → Audience / 目标对象）**，在 **发布状态（Publishing status）** 处点击 **「发布应用（PUBLISH APP）」** → 确认切换为 **「生产（In production）」**。
> - **不需要提交 Google 审核（无需点 Prepare for verification / Submit for verification）**！只要处于「生产」状态供自己个人使用（不超过未验证应用 100 名用户上限），`refresh_token` 即可长期有效。
> - 仅在首次给自己的 Google 账号授权时，浏览器会出现一次「Google 尚未验证此应用」提示页，点击左下角 **「高级（Advanced）」 → 「转至 fn-cloudsync（不安全）」** 即可放行（这是你自己创建的 GCP 应用，完全安全）。

---

## 第三步：创建桌面应用（Desktop App）OAuth 凭证

1. 在左侧菜单进入 **API 和服务 → 凭据（APIs & Services → Credentials）**（或 **Google Auth Platform → Clients**）。
2. 点击顶部 **+ 创建凭据（Create Credentials） → OAuth 客户端 ID（OAuth client ID）**。
3. **应用类型（Application type）** 务必选择 **桌面应用（Desktop app）**（不要选 Web 应用，桌面应用原生允许任意 `http://127.0.0.1:<port>/` 环回重定向，无需手填 Redirect URI）。
4. 名称可填 `fn-cloudsync-nas`，点击 **创建（Create）**。
5. 复制弹窗中生成的两项凭据并妥善保存：
   - **客户端 ID（Client ID）**：形如 `1234567890-xxxx.apps.googleusercontent.com`
   - **客户端密钥（Client Secret）**：形如 `GOCSPX-xxxxxxxxxxxx`

---

## 第四步：配置局域网代理（国内 NAS 必看）

如果 NAS 所在网络无法直连 Google 服务（`oauth2.googleapis.com` / `www.googleapis.com`），请先配置局域网代理：

1. 打开 `fn-cloudsync` → **系统设置 → 全局代理与云盘连通性测试**。
2. 填入局域网内可用的 HTTP / HTTPS / SOCKS5 代理地址，例如：
   - `http://192.168.1.2:7890`
   - `socks5://192.168.1.2:7891`
   - （如需代理鉴权：`http://user:pass@192.168.1.2:7890`；若全局代理开启但夸克需直连，可在夸克单网盘配置中将代理覆盖设为 `direct`。）
3. 点击 **「测试代理连通性」**，确认 **Google Drive (`www.googleapis.com`)** 显示 **可达** 后点击 **「保存设置」**。
4. 如不想开启全局代理，也可以在添加 Google Drive 网盘时仅在 **「单网盘代理覆盖」** 栏填写上述代理地址。

---

## 第五步：在 fn-cloudsync 中完成 PKCE 环回授权

1. 进入 **网盘管理 → 添加网盘**，选择 **Google Drive**，填写网盘名称（例如 `个人 Google Drive`）。
2. 保持选中 **「BYOC 桌面应用向导（推荐）」** 页签：
   - **Step 1**：粘贴第三步获取的 **Client ID** 与 **Client Secret**（如未配置全局代理，请先在下方 **单网盘代理覆盖** 栏填好代理地址）。
   - **Step 2**：点击 **「生成 PKCE 授权链接」**，应用会生成带 `S256` PKCE 挑战码与 `access_type=offline&prompt=consent` 的授权 URL 并打开新标签页。
   - 在 Google 登录页选择你的账号；若看到未验证警告页，点击 **高级 → 转至 `<你的应用名>`（不安全）**，勾选查看、编辑、创建和删除 Google 云端硬盘文件权限并点击 **继续**。
3. **关键动作 — 复制 `127.0.0.1` 回调地址**：
   - 同意授权后，浏览器会自动跳转到一个形如以下格式的本地地址：
     ```text
     http://127.0.0.1:53682/?state=01J...&code=4/0A...&scope=https://www.googleapis.com/auth/drive
     ```
   - **浏览器页面显示「无法访问此网站 / ERR_CONNECTION_REFUSED」完全正常**（因为 NAS 并不在你当前操作的电脑本机监听 `53682` 端口）。
   - 直接选中并**完整复制浏览器地址栏中的整个 URL**。
4. **Step 3**：切回 `fn-cloudsync` 页面，将复制的 URL 粘贴到 **Step 3 输入框**（前端会自动识别 `code` 参数，后端同时校验 `state` 与 PKCE `code_verifier`），点击 **「换取 Token」**。
5. 看到绿色的 **「Token 已换取并自动填入」** 标签后，按需配置 **rclone crypt 加密**，点击 **「保存网盘配置」**。
6. 保存后建议在网盘卡片上点击 **「测试连通性」** 确认返回 `连通正常`。

> [!TIP]
> 如果你已为 fnOS 配置了公网 HTTPS 域名，且在 GCP 创建的是 Web App 凭证，也可以通过后端 API 传入自定义 `redirect_uri`；但对绝大多数家庭 NAS 场景，上述 **Desktop App + PKCE 环回粘贴** 最简单且无需暴露任何公网端口。

---

## 备选方案：通过 `rclone authorize "drive"` 导入 Token

如果你手头电脑已经安装了开源 `rclone` CLI，可以直接走极客快捷通道：

1. 在任意能访问 Google 的电脑终端执行：
   ```bash
   # 方式 A：使用 rclone 内置 OAuth 客户端（快速体验，共享公共配额）
   rclone authorize "drive"

   # 方式 B：结合你自己的 BYOC Client ID 与 Client Secret（推荐，独享配额）
   rclone authorize "drive" "<你的 Client ID>" "<你的 Client Secret>"
   ```
2. 浏览器自动完成登录同意后，终端会打印类似如下 JSON：
   ```json
   {"access_token":"ya29.a0...","token_type":"Bearer","refresh_token":"1//0e...","expiry":"2026-11-27T12:00:00Z"}
   ```
3. 在 `fn-cloudsync` 的 **添加网盘 → Google Drive** 弹窗中切换至 **「导入 rclone authorize "drive" Token」** 页签，将花括号内的完整 JSON 粘贴进去并保存即可。
   - 若使用方式 B 的自定义凭证，后续建议点击网盘卡片 **「编辑 / 更新凭据」** 同步填入对应的 `Client ID` 和 `Client Secret`，以便 `rclone` 后端在访问令牌到期时自动刷新 Token。

---

## 共享云端硬盘（Shared Drives / Team Drive）说明

- `fn-cloudsync` 的 Google Drive 增量变更客户端（Drive API v3 `changes/startPageToken` 与 `changes`）默认启用 `supportsAllDrives=true` 与 `includeItemsFromAllDrives=true`，并支持通过配置项 `team_drive` 绑定指定的共享云端硬盘。
- 获取共享云端硬盘 ID：在浏览器打开目标共享云端硬盘根目录，URL 形如 `https://drive.google.com/drive/folders/0AxxxxxxxxxxxxPVA`，其中末尾的 `0A...` 即为 `team_drive` ID（该账号须对该共享云端硬盘具有内容管理者或更高读写权限）。

---

## Google Drive 专有边界与安全跳过策略

Google Drive 与传统 POSIX 文件系统存在两项本质差异，`fn-cloudsync` 内置了安全保护机制：

1. **Google Docs / Sheets / Slides 等在线虚拟文档自动跳过**
   - 原因：Google 文档、表格、幻灯片、表单、绘图（MIME 类型为 `application/vnd.google-apps.*`，不含文件夹 `folder` 和快捷方式 `shortcut`）在云端本质上是在线数据库对象，并不存储固定字节的原始二进制文件，无法像普通文件那样做双向字节级同步。
   - 行为：`fn-cloudsync` 默认开启 `skip_gdocs = true` 并在增量 Changes 解析中过滤 `IsGoogleVirtualDoc`，自动跳过此类虚拟文档，避免反复下载 0 字节空文件或破坏云端协作编辑状态。普通上传的 `.docx`、`.xlsx`、`.pdf`、图片、视频等实体文件则完全正常双向同步。

2. **同目录重名文件安全去重（绝不误覆盖或误删）**
   - 原因：Google Drive 以 `fileId` 标识文件，允许在同一个文件夹下同时存在多个完全同名的文件（例如两个都叫 `report.pdf` 的文件）；而 NAS 的 Linux 文件系统不允许同目录重名。
   - 行为：列举时一旦检测到同一父目录下存在同名文件，`fn-cloudsync` 的 `DeduplicateGDriveEntries` 逻辑会**仅纳入 `modifiedTime` 最新的一份参与同步，安全跳过其余较旧的同名副本**，绝不会擅自覆盖或删除你在云端的历史同名文件。建议在 Google Drive 网页端手动重命名或整理同目录重名文件，使其全部纳入同步。

---

## 常见问题排查

| 现象 / 报错 | 常见原因 | 解决方法 |
| --- | --- | --- |
| 正常使用 7 天后报 `invalid_grant` / `auth_expired` | GCP OAuth 同意屏幕停留在 **测试（Testing）** 状态 | 按第二步进入 GCP 点击 **「发布应用（Publish App）」** 切换为生产状态，然后重新走一遍授权更新 Token |
| 授权页提示 `Error 400: redirect_uri_mismatch` | 创建的凭证类型误选了「Web 应用」而非「桌面应用」 | 在 GCP 重新创建类型为 **桌面应用（Desktop app）** 的 OAuth 客户端 ID |
| 授权页提示 `Error 403: access_denied` | 应用处于测试模式且当前账号未加入「测试用户」名单 | 点击 **「发布应用」** 切换至生产状态，或把当前 Google 邮箱添加到测试用户列表 |
| 点击「换取 Token」超时或报 TLS/EOF 错误 | NAS 无法直连 `oauth2.googleapis.com`，未配代理或代理端口不对 | 先在 **系统设置 → 代理测试** 验证 `www.googleapis.com` 可达，并检查代理是否允许局域网设备连接（如 Clash 需开启 `Allow LAN`） |
| 粘贴回调地址提示 `oauth state mismatch` 或会话过期 | 授权会话超过 15 分钟有效期或粘贴了旧一次的回调 URL | 重新点击 **「生成 PKCE 授权链接」**，使用新打开的授权页回调地址 |
