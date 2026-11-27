# fn-cloudsync

[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/fnOS-x86%20%7C%20arm64-green.svg)](#安装与使用指南)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8.svg)](go.mod)

**开源轻量的 fnOS（飞牛 NAS）原生多云盘双向同步工具**——填补 fnOS 缺少 **NAS ↔ 云盘双向实时同步** 的空位。

- **原生 `.fpk` 应用，零 Docker 依赖**：以 `run-as: package` 低权限运行，支持 `x86`（amd64）与 `arm`（arm64）双架构。
- **极致轻量单静态二进制（~30 MB）**：`CGO_ENABLED=0` 静态编译，内嵌 React 18 + Semi Design 前端（`go:embed`）；按需仅引入 `webdav`、`onedrive`、`drive`、`sftp`、`smb`、`crypt` 六个轻量 rclone 后端（严禁引入 `backend/all`），搭配 3 个纯 Go 零外部依赖驱动（夸克/UC、123 云盘、S3，未引入 AWS SDK v2）。
- **真·三树双向同步引擎**：基于 SQLite WAL 读写分离持久化 `tree_baseline` / `tree_local` / `tree_remote`，支持双向、仅上传、仅下载三种模式，并经过 **10,000+ 随机种子 + 中途崩溃注入** 模型压测验证零静默丢数据。
- **零厂商锁定加密**：全 9 种存储驱动原生兼容开源 `rclone crypt` 格式，随时可脱离本应用用官方 `rclone` CLI 独立解密恢复。
- **单管理员无鉴权网关隔离**：依托 fnOS 统一网关（`$TRIM_APPDEST/app.sock`）与 `allUsers: false` + `X-Trim-Isadmin` 守卫，无应用内登录页与多用户负担。

---

## 核心特性

### 1. 九大存储驱动支持矩阵

| 存储 / 网盘 | 底层实现 | 授权方式 | 稳定 FileID | 服务端改名 / 移动 | 原生校验哈希 | 增量游标 / 分片续传 | 客户端加密 (`crypt`) | 独立代理 / 直连 | 详细配置指南 |
| --- | --- | --- | :---: | :---: | --- | --- | :---: | :---: | --- |
| **WebDAV** | `rclone/backend/webdav` | URL + 账号密码 / Bearer Token | 否 | 视服务端（`MOVE`） | Nextcloud / OwnCloud 支持 | 分页列举（上传后 `Stat` 校准 `mtime`） | 支持 | 支持 | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#一webdav-配置指南) |
| **夸克网盘** | 纯 Go 零依赖 `internal/provider/quark` | **夸克 App 扫码登录** / 浏览器 Cookie（自动刷新 `__puus`） | 是 (`fid`) | 是 | `MD5` / `SHA1`（单遍秒传） | 限速分页 + **OSS 跨重启分片续传** | 支持 | 支持（默认 `direct`） | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#三夸克网盘配置指南) |
| **UC 网盘** | 纯 Go 零依赖 `internal/provider/quark`（UC Profile） | 浏览器 Cookie（自动刷新 `__puus`） | 是 (`fid`) | 是 | `MD5` / `SHA1`（单遍秒传） | 限速分页 + **OSS 跨重启分片续传** | 支持 | 支持（默认 `direct`） | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#四uc-网盘配置指南) |
| **123 云盘** | 纯 Go 零依赖 `internal/provider/pan123` | **开放平台 OpenAPI**（`client_id` + `client_secret`） / 个人账号 Web | 是 (`FID`) | 是 | `MD5`（支持秒传） | fail-closed 分页 + **跨重启分片续传** | 支持 | 支持（默认 `direct`） | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#五123-云盘配置指南) |
| **OneDrive** | `rclone/backend/onedrive` | OAuth 授权码 / Device Code（国际版 / 世纪互联 / SharePoint `drive_id`） | 是 (`ItemID`) | 是 | `QuickXorHash` | **Graph Delta**（OAuth 自动续期） | 支持 | 支持 | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#二onedrive-配置指南) |
| **Google Drive** | `rclone/backend/drive` | BYOC PKCE / 公网 HTTPS 回调 / `rclone authorize`（支持 `team_drive`） | 是 (`FileID`) | 是 | `MD5` | **Changes API**（路径还原 + 自动续期） | 支持 | 支持 | [BYOC 教程](docs/GDRIVE_BYOC_GUIDE.md) |
| **SFTP** | `rclone/backend/sftp` + `sftp_hostkey` | 密码 / PEM 私钥 + **TOFU 主机公钥（`host_keys`）** | 否 | 是 | 视服务端（SSH 哈希） | 目录列举（保留 `mtime`） | 支持 | 直连 SSH | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#六sftp-配置指南) |
| **SMB** | `rclone/backend/smb` | 账号密码（支持 `domain` / `spn`） | 否 | 是 | 无 | 目录列举（保留 `mtime`） | 支持 | 局域网直连 | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#七smb-配置指南) |
| **S3 对象存储** | 纯 Go SigV4 零依赖 `internal/provider/s3` | Access Key + Secret Key（可选 STS Session Token） | 否 | 是（`CopyObject+DeleteObject`） | `MD5`（单段 ETag） | ListObjectsV2 + **`ListParts` 跨重启分片续传** | 支持 | 支持 | [配置指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md#八s3-兼容对象存储配置指南) |

### 2. 三树同步引擎与安全防线

- **改名 / 移动零流量追踪**：本地通过 POSIX `(dev, ino)`、远端通过稳定 `remote_id` 两阶段归并改名与跨目录移动；自动处理互换环（`A ↔ B` 通过临时路径破环）以及 OneDrive / SMB 等大小写不敏感后端的纯大小写改名（两步临时路径中转）。
- **冲突安全保留（Keep-Both 默认）**：双端同时修改或创建不一致时，默认将本地版本重命名为 `原名.conflict-YYYYMMDD-HHMMSS.扩展名` 并上传，远端版本以原名下载，写入**冲突中心**供一键处理（`保留两份标已读` / `保留本地` / `保留远端` / `删除冲突副本`）；也支持 `local_wins`、`remote_wins`、`skip` 策略。
- **大量删除熔断（Mass Delete Guard）**：单轮 Diff 检测到任一端待删文件数 **≥ 50** 且占该任务基准树文件总数 **≥ 50%**（阈值可按任务自定义）时，自动拦截执行并将任务置为 `circuit_open` 告警，防止硬盘掉挂载或云端接口异常导致批量误删；须由管理员核实后显式放行。
- **本地实时监听与回声抑制**：基于 `fsnotify` 递归监听已授权目录，内置 **3 秒防抖** + **1 秒写入稳定性探测**（防止上传未写完的文件）、带 TTL 的 **Echo Suppression Set（回声抑制集合）** 屏蔽自身写入事件，以及 Linux `/proc/sys/fs/inotify/max_user_watches` **80% 配额保护**（逼近上限时发送告警并平滑退化为定时扫描）。
- **五阶段拓扑执行 + 跨重启分片断点续传**：严格按 `Phase 10 mkdir → Phase 20 move → Phase 30 transfer → Phase 40 delete_file → Phase 50 rmdir` 执行；下载先写同目录 `.fncloudsync.tmp.<ulid>`（支持 `Range` 字节级续传）后原子 `os.Rename`；每个动作完成即在单事务内更新 `tree_baseline`。同时，执行器为非加密大文件在 `<dataDir>/upload_resume/` 维护每任务每文件断点状态并通过 `provider.WithUploadResumePath` 透传给 **夸克/UC、123 云盘、S3**，中断或重启后跳过已传分片续传（`rclone crypt` 模式因每次随机 Nonce 自动跳过分片续传）。
- **本地回收站保护与自动维护**：删除策略支持 `propagate`（同步删除）、`trash_local`（远端删除时移入本地 `.fncloudsync_trash/YYYYMMDD-HHMMSS/` 回收站）与 `ignore_delete`（不同步删除）；后台每 12 小时按保留天数自动清理过期传输日志与本地回收站。
- **客户端加密（`rclone crypt`）**：全 9 种存储驱动统一支持端到端加密（`standard` / `obfuscate` / `off`），`tree_baseline` 独立记录本地明文元数据与远端密文元数据（大小、mtime、ETag），明文未变绝不重复加密上传。详见 [rclone crypt 独立解密恢复指南](docs/RCLONE_CRYPT_DECRYPT.md)。
- **全局与单网盘代理**：支持 `HTTP` / `HTTPS` / `SOCKS5` / `SOCKS5H` 全局代理与单网盘独立覆盖（如全局走局域网代理访问 Google Drive / OneDrive，夸克 / UC / 123 云盘单独设为 `direct` 强制直连），内置一键探测连通性与延迟。
- **凭据安全与脱敏诊断包**：所有网盘密码、OAuth Token、夸克/UC Cookie、123 云盘密钥、SFTP PEM 私钥、S3 Secret Key 与加密密码均通过本地 32 字节主密钥（`$TRIM_PKGETC/master.key`，权限 `0600`）以 **AES-256-GCM** 加密存入 `$TRIM_PKGVAR/state.db`，磁盘零明文 `rclone.conf`。设置页支持一键导出脱敏诊断包（`.zip`，自动抹除所有 Token / Cookie / 密码 / 私钥 / 代理认证信息）用于社区排错。

---

## 安装与使用指南

### 1. fnOS 应用中心手动安装（`.fpk`）

> 最低系统要求：**fnOS ≥ `1.2.0401`**（依赖统一网关与共享目录授权 API）。

1. 前往 [GitHub Releases](https://github.com/fn-cloudsync/fn-cloudsync/releases) 根据 NAS CPU 架构下载对应安装包：
   - Intel / AMD 机型：`fn-cloudsync-<version>-x86.fpk`
   - ARM64 机型：`fn-cloudsync-<version>-arm.fpk`
   - （若 Release 仅包含 staged 打包目录 `fn-cloudsync-<version>-fpk-{x86,arm}.tar.gz`，可在装有 `fnpack` 的机器上解压后执行 `fnpack build --nosign` 生成 `.fpk`。）
2. 登录 **fnOS 管理员账号**，打开 **应用中心 → 手动安装**，上传 `.fpk` 完成安装。
3. 安装后仅在管理员桌面显示 **「云盘同步」** 图标，点击即可在桌面 iframe 或独立标签页中打开管理界面。

### 2. 本地共享目录授权（双轨兼容）

`fn-cloudsync` 以低权限 `run-as: package` 运行，**只能访问管理员显式授权的 NAS 共享目录**（并严格做符号链接解析与越界拦截）：

- **方式 A（推荐，fnOS ≥ 1.2.0401 桌面端内置选择器）**：在 **同步任务 → 新建 / 编辑任务** 中点击 **「授权新目录」**，前端通过官方 `@trimjs/web-app` SDK 调起系统 `pickSharedFile` 对话框完成授权，后端通过 fnOS Open API（`trim.file.getSharedAccessibleFolders`）实时刷新目录树，并调用 `trim.file.convertPath`（带 60 秒 TTL 缓存与子路径推导）在 `/api/v1/system/folders` 返回友好展示路径 `display_path`，前端目录选择器优先展示友好路径。
- **方式 B（应用设置兜底）**：如在独立浏览器直连或旧环境无法调起系统选择器，可前往 fnOS **「应用中心 → 云盘同步 → 应用设置」** 勾选需要同步的共享文件夹并保存（系统会注入 `TRIM_DATA_ACCESSIBLE_PATHS`），回到本应用点击刷新即可选择。

### 3. 单管理员安全模型

本应用面向个人与家庭 NAS 管理员设计，不维护独立账号密码或 JWT：

- `fpk/app/ui/config` 声明 `"allUsers": false`，普通 fnOS 用户桌面不显示应用入口。
- 生产环境仅监听 Unix Domain Socket（`$TRIM_APPDEST/app.sock`），不向局域网暴露额外 TCP 端口，所有流量必须经 fnOS 统一网关（`/app/fn-cloudsync/`）转发。
- 后端 `AdminOnlyMiddleware` 对全部页面、REST API 与 WebSocket 强制校验网关注入的 `X-Trim-Isadmin` 请求头（仅接受 `true` / `1`），非管理员或绕过网关的请求统一返回 `403 Forbidden`。

---

## 用户文档索引

| 文档 | 内容说明 |
| --- | --- |
| [Google Drive BYOC 配置教程](docs/GDRIVE_BYOC_GUIDE.md) | GCP 创建桌面应用凭证、**发布应用防 7 天 Token 过期**、PKCE 回调粘贴、代理配置、`rclone authorize` 导入、共享云端硬盘与虚拟文档说明 |
| [多云盘与存储后端接入指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md) | WebDAV、OneDrive、夸克网盘（扫码登录 + Cookie）、UC 网盘、123 云盘（开放平台 + 个人账号）、SFTP（含 TOFU 主机公钥抓取）、SMB 与 S3 兼容对象存储完整配置指南 |
| [rclone crypt 独立解密恢复指南](docs/RCLONE_CRYPT_DECRYPT.md) | 零厂商锁定指南：使用官方开源 `rclone` CLI 配合 `rclone obscure` 独立列出、校验与完整解密恢复全 9 种存储后端的密文文件 |
| [详细技术设计方案](docs/DESIGN.md) | 总体架构、SQLite Schema v1、三树状态机与 Diff 决策矩阵、九大后端架构演进、REST/WS API 契约与测试金字塔 |
| [贡献指南](CONTRIBUTING.md) | 洁净室合规规范、本地开发流程与 PR 测试要求 |
| [更新日志](CHANGELOG.md) | 各版本功能演进记录 |

---

## 开发者快速开始

环境要求：**Go 1.26+**、**Node.js 22+**、**npm**（可选 `fnpack` 用于生成最终 `.fpk` 归档）。

```bash
# 1. 安装前端依赖（web/）
make web-install

# 2. 构建 React + Semi Design 前端并输出至 internal/webui/dist（供 go:embed 打包）
make web

# 3. 本地开发模式启动 Go 后端（跳过 X-Trim-Isadmin 校验，监听 127.0.0.1:8080）
make dev
# 如需指定本地调试可用目录，可直接运行：
# go run ./cmd/fn-cloudsync --dev --listen 127.0.0.1:8080 --dev-folders /tmp/test-sync

# 4. 运行全部 Go 单元测试（含竞态检测 -race）
make test

# 5. 运行 10,000 随机种子双向同步模型压测（验证 4 条核心不变量）
make stress-10k

# 6. 运行 10 万文件规模 SQLite & Diff 性能与内存基准测试
make bench-100k

# 7. 交叉编译静态 linux/amd64 & linux/arm64 二进制并生成 dist/fpk-{x86,arm} 打包目录
#    （若本机已安装 fnpack CLI，会自动产出 .fpk 安装包）
make fpk-stage
```

常用命令行参数（`fn-cloudsync --help`）：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--socket` | `$TRIM_APPDEST/app.sock` | 生产模式 fnOS 网关 Unix Domain Socket 路径 |
| `--gateway-uid` | `FNCS_GATEWAY_UID` 或 `0` | 生产模式信任的网关进程 UID，由内核校验 |
| `--gateway-gid` | `FNCS_GATEWAY_GID` 或 `-1` | 可选的 socket 共享组。默认权限 `0600`，设置组后为 `0660` |
| `--listen` | `127.0.0.1:8080` | `--dev` 模式的 TCP 监听地址 |
| `--gateway-prefix` | `/app/fn-cloudsync` | fnOS 统一网关路径前缀 |
| `--data-dir` | `$TRIM_PKGVAR` 或 `./.dev-data/var` | SQLite WAL 状态库（`state.db`）与分片断点状态（`upload_resume/`）存储目录 |
| `--etc-dir` | `$TRIM_PKGETC` 或 `./.dev-data/etc` | AES-256-GCM 主密钥（`master.key`）存储目录 |
| `--dev` | `false` | 本地开发模式（跳过 `X-Trim-Isadmin` 校验） |
| `--dev-folders` | 空 | `--dev` 模式下逗号分隔的允许同步本地目录白名单 |
| `--version` | `false` | 输出版本、Commit 与构建时间并退出 |

---

## 开源许可与合规声明

- 本项目基于 **[Apache License 2.0](LICENSE)** 开源，所有引入的第三方依赖（`rclone` MIT、`modernc.org/sqlite` BSD-3、`fsnotify` BSD-3、`coder/websocket` ISC、`Semi Design` MIT、`React` MIT 等）均与 Apache-2.0 完全兼容，**零 AGPL / GPL 代码或依赖**。
- **纯 Go 存储驱动合规声明**：`internal/provider/quark`（夸克网盘 / UC 网盘）、`internal/provider/pan123`（123 云盘）与 `internal/provider/s3`（S3 SigV4 对象存储）均使用 Go 标准库纯 Go 实现（Apache-2.0；参考 MIT 许可的 `OpenSync-fnOS` 思路与协议设计并独立适配，未引入 AWS SDK v2），**不包含任何来自 OpenList / AList 或其他 AGPL-3.0 / GPL 项目的源代码**。同时，夸克网盘、UC 网盘及 123 云盘个人 Web 协议均属于非官方接口，存在限流、风控与失效风险，请勿将其作为唯一冷备介质。
