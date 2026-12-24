# OpenSync

[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/fnOS-x86%20%7C%20arm64-green.svg)](#安装)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](go.mod)

**OpenSync 是运行在 fnOS（飞牛 NAS）上的原生云盘同步应用。** 不需要 Docker，安装后即可把 NAS 共享目录与夸克、天翼云盘、移动云盘、联通云盘、115 网盘、阿里云盘、百度网盘、城通网盘、光鸭云盘、华为云空间、OneDrive、Google Drive、Box、Azure Blob、Seafile、WebDAV、S3 等云盘连接起来，支持双向同步、仅上传备份和仅下载恢复。

![OpenSync 主界面](docs/screenshots/dashboard.png)

## 为什么选择 OpenSync

- **原生 fnOS 应用**：`.fpk` 直接安装，支持 x86 与 arm64，严格应用层目录沙箱（仅访问已授权路径），不额外暴露局域网端口。
- **真正的双向同步**：本地与云端同时修改也能正确合并，改名、移动不会重复传输整个文件。
- 公有网盘、WebDAV、SFTP、SMB、S3 / Azure Blob 对象存储与 Seafile 都在一个界面里管理。
- **同步保护**支持只读试运行、冲突处理和批量删除熔断。新建任务默认仅上传、忽略删除并跳过冲突。
- **端到端加密可选**：开启后云端只保存密文，必要时可用官方 `rclone` 独立解密恢复。
- **大文件与弱网友好**：阿里云盘、百度网盘、115 网盘、天翼云盘支持秒传与分片上传；阿里云盘、百度网盘支持跨重启断点续传。
- **手机也能管理**：响应式界面适配手机浏览器；认证过期、限流、TrimACL 权限断链等问题会显示中文诊断与修复建议。
- **轻量省心**：单个静态二进制，内置 Web 界面；实时监听本地变更，空闲时几乎不占资源。

## 界面预览

| 连接总览 | 新建云端连接 |
| --- | --- |
| ![连接总览](docs/screenshots/dashboard.png) | ![新建连接](docs/screenshots/connection-wizard.png) |

| 任务列表 | 连接设置与加密 |
| --- | --- |
| ![任务列表](docs/screenshots/tasks.png) | ![连接设置](docs/screenshots/settings.png) |

| 同步冲突处理 | 7×24 同步计划 |
| --- | --- |
| ![冲突处理](docs/screenshots/conflicts.png) | ![同步计划](docs/screenshots/schedule.png) |

手机浏览器访问同一界面时也会自动切换为移动布局：

<img src="docs/screenshots/mobile.png" alt="移动端界面" width="360">

平板与桌面端同样支持宽屏布局：

<img src="docs/screenshots/tablet.png" alt="平板端界面" width="720">

> 截图中的云盘、目录与文件均为演示数据。

## 安装

**系统要求**：fnOS ≥ `1.2.0401`，Intel/AMD（x86）或 ARM64 机型。

1. 打开 [GitHub Releases](https://github.com/chenbin3625/OpenSync-fnOS/releases)，按 NAS 架构下载安装包：
   - Intel / AMD：`opensync-<版本>-x86.fpk`
   - ARM64：`opensync-<版本>-arm.fpk`
2. 使用 **fnOS 管理员账号** 登录，进入 **应用中心 → 手动安装**，上传 `.fpk` 并完成安装。
3. 安装完成后，管理员桌面会出现 **OpenSync** 图标。点击图标即可打开管理界面。

> 应用仅对 fnOS 管理员显示，普通用户不会看到入口。

## 快速上手

### 1. 添加一个云端连接

点击左侧 **添加**，选择云盘类型，按向导完成授权：

- **OneDrive / Google Drive**：浏览器 OAuth 授权，支持国际版、世纪互联与共享云端硬盘。
- **夸克 / UC 网盘**：扫码登录或粘贴浏览器 Cookie，凭证过期后可在应用内重新认证。
- **123 云盘**：开放平台 `client_id` / `client_secret`，或个人账号方式。
- **天翼云盘**：个人云 / 家庭云账号密码或 `refresh_token`，支持短信二次验证与秒传。
- **移动云盘**：中国移动云盘扫码登录或填写 `Authorization`，支持令牌自动续期、SHA-256 秒传与分片续传。
- **联通云盘（沃盘）** 支持个人空间、家庭空间和分片上传，使用网页 `refresh_token` 自动续期。
- **115 网盘**：个人 Cookie（CK）、115 开放平台 App 扫码或手动填写 Token。
- **阿里云盘 / 百度网盘**：使用开放平台应用完成网页授权（默认 `oob` 授权码回填），也支持手动 `refresh_token`；阿里云盘支持资源库 / 备份盘 / 默认盘，百度网盘支持官方或 `crack` 下载模式。
- **城通网盘**使用「开放接口登录密钥管理」生成的 Session，可选公共空间或私有空间。
- **Dropbox**：Dropbox 网页授权（BYOC App + 回调 URL），也支持导入 rclone Token。
- **MEGA / pCloud**：账号密码、2FA 或 OAuth Token。
- **iCloud Drive**：Apple ID + 主密码网页授权（支持设备推送 / 短信 2FA），也可导入 rclone 生成的 `trust_token`；约 30 天需要重新授权。
- **Box**：推荐 Box App JWT 服务账号；也支持导入 rclone / BYOC OAuth Token。JWT 由 OpenSync 自动签发，避免 60 天 Refresh Token 失效。
- **Azure Blob**：支持 Account Key、SAS URL、Connection String、Entra 服务主体和 Managed Identity；目录改名使用服务端 Copy + Delete。
- **Seafile**：账号密码 + 2FA 换取 Auth Token，支持普通与加密资料库；加密库的 Range 下载会退化为整文件下载。[Box / Azure / Seafile 接入指南](docs/BOX_AZURE_SEAFILE_GUIDE.md)
- **华为云空间**使用已启用云盘服务的华为应用完成网页 OAuth，也支持导入 rclone Token JSON。[华为云空间接入指南](docs/HUAWEI_DRIVE_GUIDE.md)
- **光鸭云盘**：光鸭 App 扫码登录（推荐），也可导入 Access Token / Refresh Token；大文件走 OSS 分片上传。
- **WebDAV / SFTP / SMB / S3 / Azure Blob**：填写地址、账号与密钥即可。

如果只想先添加网盘连接，可勾选 **「仅保存网盘连接，暂不创建同步任务」**；之后在连接页点击 **新建任务** 再选择本地目录和同步策略。

保存后建议点击 **测试连接**，确认网络、账号与配额正常。所有密码、Token、Cookie 与私钥都会使用本机主密钥加密保存。

### 2. 授权 NAS 本地目录

OpenSync 只能访问你在 fnOS 中明确授权的共享目录。

- 新建或编辑任务时，点击 **授权新目录**，通过系统目录选择器勾选共享文件夹。
- 如果当前环境无法唤起系统选择器，可前往 **应用中心 → OpenSync → 应用设置** 勾选可访问目录，再回到应用刷新。

> **权限与沙箱说明**：为避免 fnOS btrfs TrimACL 卷上因 `chmod` 触发 `<exclude inheritance permissions>` 导致子目录权限继承中断，OpenSync 采用与 fnOS 官方应用（`trim.sync_server`、`trim.photos` 等）一致的 `run-as: root` 运行方式；所有本地文件访问均在应用层经由 `TRIM_DATA_ACCESSIBLE_PATHS` 与 Go `os.OpenRoot` 严格限制在已授权目录内，禁止越权访问未授权路径。

### 3. 创建同步任务

点击 **新建任务**，依次选择：

1. **本地目录**：NAS 上要同步的文件夹。
2. **云端目录**：云盘中的目标路径。
3. **同步模式**默认采用安全备份预设。已有任务沿用原策略。
   - **双向同步**：两边任意一侧的修改都会同步到另一侧。
   - **仅上传**：把 NAS 文件备份到云端，适合照片、资料归档。
   - **仅下载**：把云端文件拉回 NAS，适合换机恢复或异地备份。
   - **镜像上传**以 NAS 为源，补齐、覆盖并清理云盘目标目录。
   - **镜像下载**以云盘为源，补齐、覆盖并清理 NAS 目标目录。清理文件可移入 `.opensync_trash` 或直接删除。
4. **冲突策略**在镜像模式下以源端为准。其他模式可选择保留两份、本地优先、云端优先或跳过。
5. **实时监听**：开启后本地文件变化会自动触发同步；关闭则按设定的轮询周期检查。

安全备份预设采用 **仅上传、忽略删除、跳过冲突**。删除或重命名 NAS 文件时会保留云端原件。单侧修改仍可更新同名文件，此预设不保存历史版本。

保存时可选 **立即启动**、**按计划运行** 或 **保存并暂停**。首次使用建议先保存并暂停，在 **任务列表 → 更多 → 试运行** 核对清单，再恢复任务。试运行不会写入同步目录，镜像内容核对可能消耗下载流量。正式执行时会重新扫描。

创建时可测试过滤规则。若要排除 `sub/` 并保留其中的 `keep.txt`，请在 `sub/` 后另起一行写 `!sub/keep.txt`。仅写 `!keep.txt` 不会重新打开已排除的目录。策略模板保存在当前浏览器，复制任务时需重新选择路径。

镜像同步让目标端与源目录保持一致，目标端独有的文件会被清理，包括任务创建前就存在的文件。忽略规则和文件过滤继续生效。日常同步走增量：本地监听只刷新变更路径，支持 Delta 且未开启压缩/加密的网盘按处理周期（或任务级增量间隔）拉取增量游标，不支持 Delta 的网盘在本地监听已知变更时只局部刷新本地变更涉及的远端脏目录，其余需要检测远端变更的任务按定时轮询间隔列举远端目录（仅上传且实时监听完整时不周期轮询）；首次同步、游标失效或本地缓存/监听基准重建时会自动回退全量扫描，并默认每 30 天（全局「目录树全量重扫周期」）或点击「全量重扫」做一次完整核对。首次执行或更改镜像范围后，如果计划涉及删除或覆盖，请在 **任务列表 → 查看镜像执行计划** 核对后批准；批准时会重新核对文件，没有可靠版本标记时会读取内容进行校验。源目录在同步范围内为空、计划触发批量或整目录删除保护时，也会先全量复核再等待确认。

建议将目标目录专用于镜像同步。同一连接内，镜像上传目标与其他写入目录重叠时会阻止运行。不同连接可能指向同一云盘，需自行核对目录。部分云盘不提供原子条件操作，无法保护最后一次检查之后由其他客户端并发写入的内容。

镜像上传遇到同名文件和目录互换时，会在删除旧目标前重新核对整批替换上传所需的空间。无法查询云端配额或无法预估压缩后的文件大小时，任务会停止替换并保留旧目标。请先备份同名目标并移出镜像范围，再重新试运行。

### 4. 查看进度与处理冲突

- **总览**：查看今日同步量、实时速率、最近同步文件与连接健康状态。
- **任务列表**：暂停、恢复、编辑、删除任务，或执行全量重扫。
- **历史记录**支持按相对路径查询文件状态，并重试同一任务中最多 100 条失败的上传或下载。重试前会重新核对当前文件和规则。
- **同步冲突**按任务策略处理。选择保留两份时会生成 `原文件名.conflict-YYYYMMDD-HHMMSS.扩展名`，可在冲突中心逐条对比、保留本地、保留云端或删除副本。

## 日常使用

### 传输保护与恢复

在任务菜单的 **传输空间** 查看容量，在 **校验历史** 查看抽样回读量及因预算不足而未检查的文件。单次抽样回读默认上限为 1 GiB。可在 **全局设置 → 带宽限速** 配置每周分时限速。

在任务菜单的 **本地回收站** 查找已移入回收站的文件，可恢复到原位置或同卷的授权目录。恢复到镜像下载范围前需先暂停对应任务，恢复同步后文件仍可能再次被清理。跨卷恢复会保留回收站原件。

### 通知与待处理事项

在 **待处理中心** 按连接或任务查看异常。标为已读后，问题仍会保留到状态恢复。**总览** 可查看最近一次成功同步时间、连续失败次数和已知的凭据有效期。

需要离线提醒时，在 **全局设置 → 通知** 选择事件，配置 Webhook、企业微信机器人或 SMTP 邮件，并发送测试消息。外部通知默认关闭。

### 配置备份与诊断

在 **全局设置 → 系统与维护 → 配置备份与恢复** 可手动导出、预检导入或启用自动备份。自动备份需要单独的已授权目录，不能与同步目录相同或互相包含。保存设置和立即备份时需要验证 fnOS 管理员密码，定时备份自动执行。请另行保管独立恢复口令，换机导入时需要使用。

配置备份包含连接凭据、任务和全局设置，不包含同步文件和基线。分享诊断报告时，保留默认隐私选项可隐藏连接名称、文件路径和错误原文。

### 同步计划与限速

在 **计划** 页按 7×24 网格设置允许同步的时段；在 **设置** 页可分别限制上传、下载带宽，避免同步占满家庭网络。处理周期、API 速率与限速也可按连接单独调整。

### 增量扫描与全量校验

开启实时监听后，OpenSync 只刷新发生变化的目录；支持增量接口的网盘按连接的 **处理周期** 拉取远端 delta，不支持 Delta 的网盘在本地监听已知变更时只局部刷新本地变更涉及的远端脏目录，并按处理周期（扫描间隔）周期列举远端目录及全量重扫兜底。任务级定时/增量间隔默认跟随连接，只有特殊任务才需要在「高级设置」中覆盖。全局设置中的 **目录树全量重扫周期**（默认 30 天，可在 1–365 天之间调整）用于定期兜底校验，避免每轮同步都全盘遍历。

### 防止误删

- 单轮检测到大规模删除时，任务会进入 **熔断待确认** 状态，不会直接删除文件；核实后可手动放行。
- 删除策略可选：同步删除、移入本地回收站（`.opensync_trash`）或忽略删除。
- 回收站与传输日志会按保留天数自动清理。

### 加密与恢复

在连接的 **设置 → 数据加密** 中开启 `rclone crypt` 后，云端文件名与内容均为密文。该格式不绑定本应用，随时可以按 [rclone crypt 独立解密恢复指南](docs/RCLONE_CRYPT_DECRYPT.md) 使用官方 `rclone` 恢复数据。

### 压缩

任务设置中可开启 **客户端压缩**，选择 `gzip` 或 `zstd`。云端使用标准 `rclone compress` 布局，可与 `rclone crypt` 叠加；首次同步后不能切换压缩布局或算法，只能调整压缩级别。恢复时可使用官方 `rclone` 的 `compress` remote 读取，任务级压缩与加密都不会绑定本应用。

### 网络代理

全局设置中可配置 HTTP / HTTPS / SOCKS5 代理，并允许单个云盘强制直连或使用独立代理。适合国内直连夸克、UC、123 云盘，同时通过代理访问 OneDrive、Google Drive 的场景。

## 支持的云盘与协议

| 类型 | 认证方式 | 双向同步 | 客户端加密 | 说明 |
| --- | --- | :---: | :---: | --- |
| OneDrive | OAuth / Device Code | 支持 | 支持 | 国际版、世纪互联、SharePoint |
| Google Drive | OAuth / PKCE / `rclone authorize` | 支持 | 支持 | 支持共享云端硬盘 |
| Dropbox | OAuth Token / BYOC | 支持 | 支持 | 官方 API，DropboxHash 内容校验 |
| MEGA | 账号密码 / 2FA | 支持 | 支持 | 非官方 `go-mega` 接口，允许重复文件名 |
| pCloud | OAuth Token / 账号密码 | 支持 | 支持 | 美国 / 欧洲区域，按区域选择哈希 |
| iCloud Drive | Apple ID + 2FA + `trust_token` | 支持 | 支持 | 仅 Drive；trust token 约 30 天需重新授权 |
| 夸克网盘 | 扫码登录 / Cookie | 支持 | 支持 | 纯 Go 实现，支持分片续传 |
| UC 网盘 | Cookie | 支持 | 支持 | 与夸克共用驱动 |
| 123 云盘 | 开放平台 / 个人账号 | 支持 | 支持 | 支持秒传与分片续传 |
| 天翼云盘 | 账号密码 / Refresh Token | 支持 | 支持 | 个人云 / 家庭云，支持秒传 |
| 移动云盘 | App 扫码 / Authorization | 支持 | 支持 | 新个人云，支持秒传与分片续传 |
| 联通云盘（沃盘） | Refresh Token / Access Token | 支持 | 支持 | 个人空间 / 家庭空间，支持分片上传 |
| 115 网盘 | 个人 Cookie / App 扫码 / 开放平台 Token | 支持 | 支持 | 分片上传、STS 自动续期 |
| 阿里云盘 | 开放平台 OAuth / Token | 支持 | 支持 | 资源库 / 备份盘 / 默认盘 |
| 百度网盘 | 开放平台 OAuth / Token | 支持 | 支持 | 分片续传；不支持 0 字节文件 |
| 城通网盘 | 开放接口 Session | 支持 | 支持 | 公共 / 私有空间，支持 MD5 秒传与流式 multipart 上传 |
| 华为云空间 | 华为账号 OAuth Token | 支持 | 支持 | 华为 Drive REST API，支持增量扫描和分片续传 |
| WPS 云盘 | 浏览器 Cookie | 支持 | 支持 | 个人 / 企业空间，隐藏文件名自动映射 |
| 迅雷云盘 | Refresh Token / Access Token | 支持 | 支持 | 云盘直传；推荐使用 Refresh Token |
| 光鸭云盘 | App 扫码 / Access Token / Refresh Token | 支持 | 支持 | OSS 分片上传；同名覆盖采用旧文件暂存与失败回滚 |
| PikPak | Refresh Token / 账号密码 | 支持 | 支持 | OSS 分片上传与跨重启续传 |
| WebDAV | 账号密码 / Bearer Token / 坚果云应用密码 | 支持 | 支持 | Nextcloud、OwnCloud、OpenList、坚果云分页预设 |
| SFTP | 密码 / PEM 私钥 | 支持 | 支持 | 首次连接记录主机公钥 |
| SMB | 账号密码 | 支持 | 支持 | 局域网 NAS / Windows 共享 |
| S3 | Access Key / Secret Key | 支持 | 支持 | AWS、Cloudflare R2、MinIO、阿里云 OSS、腾讯云 COS、Backblaze B2、Ceph、SeaweedFS、Garage、RustFS、华为云 OBS、火山引擎 TOS 等 |
| Box | JWT / OAuth Token | 支持 | 支持 | SHA1 校验、原生服务端移动；OAuth Refresh Token 60 天有效 |
| Azure Blob | Account Key / SAS / Connection String / Entra / MSI | 支持 | 支持 | MD5、Range、分片；无原生 Move，使用 Copy + Delete |
| Seafile | 账号 Token / 2FA | 支持 | 支持 | 普通与加密资料库；无内容 Hash、无 Delta、无断点续传 |

详细的账号申请与参数填写说明见 [多云盘接入指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md)。

## 常见问题

**看不到共享目录？**
请先确认目录已在 fnOS 应用设置中授权，然后回到应用刷新目录列表。

**同步或浏览目录时遇到 fnOS TrimACL 权限错误（`permission denied` / 权限不足）？**
在 fnOS 的 btrfs TrimACL 存储卷中，若曾使用脚本、Docker 容器或第三方工具对共享目录内的文件/子目录执行过 `chmod`，内核 `trim_acl_chmod()` 会重写 `system.trim_acl` 并写入 `<exclude inheritance permissions>`，截断父目录权限继承。可按以下任一方式修复：

1. **Web 界面修复（推荐）**：打开飞牛 **文件管理**，对授权根目录重新保存权限并勾选 **「应用到子文件夹和文件」**。
2. **SSH 命令行排查与修复**：
   ```bash
   # 递归检查目录内被写入 <exclude inheritance permissions> 的异常条目
   sudo getfattr -R -n system.trim_acl "/vol1/1000/你的共享目录"

   # 恢复单个异常文件或目录的 TrimACL 权限继承
   sudo /usr/trim/bin/trimacl -b "/vol1/1000/你的共享目录/异常路径"
   ```
3. **日常建议**：请勿在 fnOS TrimACL 共享目录内直接运行 `chmod`，如需调整权限请统一通过飞牛 Web 界面或 `trimacl` 命令操作。

**云端提示认证失败或凭据过期？**
在连接总览点击 **重新认证**，或到 **设置 → 账号与凭据** 更新 Token / Cookie。夸克、UC、123 的个人 Web 接口属于非官方协议，可能出现限流或风控，不建议作为唯一备份。

**同步时出现 `.conflict-*` 文件？**
表示本地和云端同时修改了同一个文件。OpenSync 默认两份都保留，不会覆盖任何一侧；在 **历史记录 → 同步冲突** 中处理即可。

**同步速度慢或频繁失败？**
检查连接处理周期、任务轮询间隔、连接限速与 API 速率限制；部分云盘会对高频请求限流，适当降低并发或 QPS 通常可以恢复。

**卸载或迁移后如何恢复加密数据？**
只要保留加密密码，即可使用官方 `rclone` 独立解密，不依赖 OpenSync 本身。

## 更多文档

| 文档 | 内容 |
| --- | --- |
| [多云盘接入指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md) | WebDAV、OneDrive、夸克、UC、123、天翼、移动云盘、沃盘、115、阿里云盘、百度网盘、城通网盘、SFTP、SMB、S3 配置 |
| [华为云空间接入指南](docs/HUAWEI_DRIVE_GUIDE.md) | 应用授权、Token 导入和同步限制 |
| [Box / Azure / Seafile 接入指南](docs/BOX_AZURE_SEAFILE_GUIDE.md) | JWT / Token、五种 Azure 认证、Seafile 2FA 与加密资料库 |
| [Google Drive BYOC 教程](docs/GDRIVE_BYOC_GUIDE.md) | 自建 GCP 凭证、发布应用、PKCE 回调与代理配置 |
| [rclone crypt 恢复指南](docs/RCLONE_CRYPT_DECRYPT.md) | 不依赖本应用，使用官方 rclone 解密恢复 |
| [性能基准](docs/PERF_BENCHMARK.md) | 端到端基准：场景、指标、连续运行稳定性与版本回归对比 |
| [技术设计](docs/DESIGN.md) | 架构、三树同步模型、数据库与 API 设计 |
| [更新日志](CHANGELOG.md) | 版本变化记录 |

## 开发与构建

环境要求：Go 1.26+、Node.js 22+、npm。

```bash
# 安装前端依赖并构建内嵌 Web 界面
make web-install
make web

# 构建本地二进制并启动开发模式（127.0.0.1:8080）
make build
make dev

# 运行测试
make test
```

开发模式可指定允许访问的本地目录：

```bash
go run ./cmd/opensync --dev --listen 127.0.0.1:8080 \
  --dev-folders /tmp/test-sync
```

打包 `.fpk`：

```bash
make fpk-stage
```

贡献流程与测试要求见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 许可与合规

本项目基于 [Apache License 2.0](LICENSE) 开源。所有第三方依赖均与 Apache-2.0 兼容，不包含 AGPL / GPL 代码。

夸克、UC、123 云盘的个人 Web 协议属于非官方接口，存在限流、风控与失效风险；请勿将其作为唯一冷备介质。
