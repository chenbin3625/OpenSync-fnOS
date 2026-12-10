# opensync 详细技术设计方案

> 基于已确认决策定型：**方案 B（Go 原生 fpk + rclone 当库 + 自研三树同步引擎）**｜**开源**｜**当前共 24 个存储驱动，新增 WPS、迅雷、PikPak、Dropbox、MEGA、pCloud、iCloud Drive**｜**仅管理员使用、单用户、无应用内鉴权**｜**后端 Go + 前端 React / TypeScript / Semi Design**。

> [!NOTE]
> **v0.6.0 架构演进同步说明（保留下方初稿设计脉络）**
> - **存储驱动**：rclone 按需引入 10 个轻量后端（`webdav`、`onedrive`、`drive`、`sftp`、`smb`、`crypt`、`dropbox`、`mega`、`pcloud`、`iclouddrive`，严禁 `backend/all`）；新增 3 个纯 Go 零外部依赖驱动：`internal/provider/quark`（夸克网盘 + UC Profile）、`internal/provider/pan123`（123 云盘开放平台 OpenAPI + 个人 Web 双协议）与 `internal/provider/s3`（纯 Go SigV4 S3 兼容对象存储，未引入 AWS SDK v2）；均参考 MIT 许可思路独立适配并保持 Apache-2.0 零 AGPL 合规。
> - **夸克 App 扫码登录与长传保活**：新增零依赖纯 Go 二维码与 CAS 扫码登录接口（`/api/v1/remotes/quark/qr/*`）、45 分钟长传保活及原子覆盖替换。
> - **SFTP TOFU 主机公钥校验**：新增 `internal/provider/sftp_hostkey.go` 与 `POST /api/v1/remotes/sftp/hostkey`，支持不发送凭据抓取 SSH 服务器公钥与 SHA256 指纹并归一化写入 `host_keys`。
> - **跨重启大文件分片断点续传**：执行器为非加密任务在 `<dataDir>/upload_resume/` 持久化每任务每文件断点状态，经 `provider.WithUploadResumePath` 透传给夸克/UC、123 云盘与 S3（`rclone crypt` 模式因随机 Nonce 自动跳过分片续传）。
> - **fnOS 友好的权限与路径沙箱模型**：`config/privilege` 采用与 fnOS 官方应用（`trim.sync_server`、`trim.photos`、`trim.media`、`trim.docs` 等）一致的 `"run-as": "root"`（保留 `opensync` 账号标识），彻底规避 fnOS btrfs TrimACL 卷中任意 `chmod()` 触发内核 `trim_acl_chmod()` 写入 `<exclude inheritance permissions>` 导致非 root 应用用户权限继承断裂的问题；同时在应用层保持严格的路径沙箱（仅允许访问 `TRIM_DATA_ACCESSIBLE_PATHS` / `trim.file.getSharedAccessibleFolders` 授权目录，并经 `os.OpenRoot` 封闭文件系统操作）。
> - **fnOS 友好展示路径**：`internal/fnos` 接入 `trim.file.convertPath`（带 60 秒 TTL 缓存与子路径推导），在 `/api/v1/system/folders` 返回 `display_path`。

---

## 一、方案定型与相对初稿的关键调整

### 1.1 更新后的技术选型总表

| 层 | 最终选型 | 相对初稿的变化与关键理由 |
| --- | --- | --- |
| 开源许可 | **Apache-2.0** | 与 rclone（MIT）、Semi Design（MIT）、`modernc.org/sqlite`（BSD-3）完全兼容。**合规红线**：严禁引入任何 AGPL-3.0 / GPL 源码；`quark`、`pan123`、`s3` 均为纯 Go 标准库实现（参考 MIT 许可的 `OpenSync-fnOS` 思路/协议并独立适配） |
| 应用形态 | 原生 fpk，`run-as: root` + 应用层路径沙箱，`x86` + `arm` 双包 | 与 fnOS 官方应用（`trim.sync_server`、`trim.photos` 等）一致：在 fnOS btrfs TrimACL 上，任意 `chmod()` 会触发内核 `trim_acl_chmod()` 写入 `<exclude inheritance permissions>` 并截断父目录对 `package` 用户的 ACL 继承；改为 `run-as: root` 后由 `TRIM_DATA_ACCESSIBLE_PATHS` + `os.OpenRoot` 强制收口授权边界，二进制采用 `CGO_ENABLED=0` 静态编译 |
| 存储访问层 | rclone 当 Go 库（**按需 import 10 个轻量后端**）+ 3 个纯 Go `fs.Fs` 驱动 | 只空白引入 `webdav`、`onedrive`、`drive`、`sftp`、`smb`、`crypt`、`dropbox`、`mega`、`pcloud`、`iclouddrive`，**严禁引入 `backend/all`**，纯 Go `s3` 未引入 AWS SDK v2；用 `config.SetData` 接管 rclone 配置到 SQLite，彻底消灭磁盘上的 `rclone.conf` |
| 支持存储 | 首发 4 家 → **v0.6.0 九大驱动**（WebDAV、夸克、UC、123 云盘、OneDrive、Google Drive、SFTP、SMB、S3） | 覆盖公有网盘、个人/商业云盘、局域网共享与 S3 对象存储；针对 Google Drive 提供 BYOC/公网回调与代理，针对夸克提供扫码登录与 `__puus` 自动续期，针对 SFTP 提供 TOFU 公钥校验 |
| 访问控制 | **仅管理员、无多用户、无登录页** | `app/ui/config` 设 `"allUsers": false`，只监听 `$TRIM_APPDEST/app.sock`。不建用户表、不做 JWT/Session、不调 `trim.file.checkUserACL`；仅保留 10 行网关防误入中间件校验 `X-Trim-Isadmin == "true"`（`--dev` 模式可关） |
| 状态库 | SQLite WAL（`modernc.org/sqlite`）+ 读写分离连接池 | 写库 `MaxOpenConns(1)` 消除 `SQLITE_BUSY`，读库 `MaxOpenConns(4)` 保证同步扫描期间前端查询零阻塞；`cache_size=-16000` 控内存 |
| 代理支持 | 全局 + 单网盘级 `HTTP/HTTPS/SOCKS5` 代理 | **新增刚需**：国内 NAS 访问 Google Drive / OneDrive / 海外 S3 可走代理，夸克 / UC / 123 云盘 / 内网存储支持 `direct` 直连 |
| 前端栈 | **React 18 + TypeScript + Vite + Semi Design** | 替换 Vue 3；使用 `@douyinfe/semi-ui`、`zustand`、`@tanstack/react-query`；`vite.config.ts` 设 `base: './'` + `HashRouter` 适配 fnOS 统一网关路径前缀，`go:embed` 打进单二进制 |
| 客户端加密 | rclone `crypt` 兼容格式 | 通过自定义 `config.Storage` + `fs.Register("quark"/"uc"/"pan123"/"s3")` 让 `rclone/backend/crypt` 原生包装全部已注册后端，用户脱离本应用也能用开源 `rclone` 解密 |

### 1.2 系统总体架构

```mermaid
flowchart TB
    Browser["管理员浏览器 (fnOS 桌面 iframe / 独立页)"]
    Gateway["fnOS 统一网关 (校验登录态, 注入 X-Trim-Isadmin)"]
    Sock["Unix Socket: $TRIM_APPDEST/app.sock (0600, peer UID 0)"]

    subgraph Binary["opensync 单 Go 二进制 (run-as: root + 路径沙箱, ~30 MB)"]
        HTTP["HTTP / WebSocket 服务 + AdminOnly 中间件 + go:embed React/Semi UI"]
        FNOS["fnOS 适配层 (getSharedAccessibleFolders / convertPath 60s缓存 / TRIM_DATA_ACCESSIBLE_PATHS)"]
        Sched["任务调度器 (Cron + fsnotify 防抖 + 限流)"]
        Engine["三树同步引擎 (扫描 -> Diff -> 拓扑执行 -> 逐文件提交 Baseline)"]
        Pool["传输工作池 (全局/任务限速 + 跨重启分片断点 upload_resume + 代理注入)"]

        subgraph Provider["统一存储层 (provider.Backend + rclone config.SetData)"]
            Crypt["可选加密层 (rclone/backend/crypt)"]
            Rclone6["轻量 rclone 后端 (WebDAV / OneDrive / GDrive / SFTP+TOFU / SMB)"]
            PureGo3["纯 Go 零依赖驱动 (夸克&UC / 123云盘 / SigV4 S3)"]
        end

        DB[("SQLite WAL ($TRIM_PKGVAR/state.db)")]
    end

    LocalFS[("NAS 授权共享目录")]
    Cloud[("9 大云盘与存储后端")]

    Browser --> Gateway --> Sock --> HTTP
    HTTP --> Sched
    HTTP --> FNOS
    HTTP --> DB
    Sched --> Engine
    Engine --> DB
    Engine --> Pool
    Pool --> Crypt
    Crypt --> Rclone6 & PureGo3
    Pool --> LocalFS
    Rclone6 & PureGo3 --> Cloud
```

---

## 二、SQLite 数据库表结构设计

### 2.1 连接池与 PRAGMA 规范

- 数据库路径：`$TRIM_PKGVAR/state.db`；凭据加密主密钥：`$TRIM_PKGETC/master.key`（首次启动自动生成 32 字节随机 AES-256-GCM 密钥，权限 `0600`）。
- 读写分离双连接池（避免高并发同步写库阻塞前端页面查询）：
  - **写池（`writeDB`）**：`MaxOpenConns(1)`，`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000; PRAGMA foreign_keys=ON; PRAGMA cache_size=-16000; PRAGMA temp_store=MEMORY;`
  - **读池（`readDB`）**：`MaxOpenConns(4)`，`PRAGMA query_only=ON; PRAGMA busy_timeout=5000; PRAGMA cache_size=-8000;`

### 2.2 ER 关系概览

```mermaid
erDiagram
    remotes ||--o{ sync_tasks : "绑定"
    sync_tasks ||--o{ tree_baseline : "基准树"
    sync_tasks ||--o{ tree_local : "本地树"
    sync_tasks ||--o{ tree_remote : "远端树"
    sync_tasks ||--o{ sync_runs : "执行批次"
    sync_tasks ||--o{ sync_actions : "动作队列"
    sync_tasks ||--o{ conflicts : "冲突记录"
    sync_runs ||--o{ transfer_logs : "传输明细"
```

### 2.3 完整建表 DDL（Schema v1）

```sql
-- 1. 网盘连接配置
CREATE TABLE remotes (
    id                TEXT PRIMARY KEY,              -- ULID
    name              TEXT NOT NULL UNIQUE,          -- 用户命名，如 "家庭 OneDrive"
    driver            TEXT NOT NULL,                 -- webdav | quark | uc | pan123 | onedrive | gdrive | sftp | smb | s3
    config_enc        BLOB NOT NULL,                 -- AES-256-GCM 加密后的 JSON（含 token/cookie/pass）
    proxy_url         TEXT NOT NULL DEFAULT '',      -- 空则继承全局代理，"direct" 表示强制直连
    crypt_enabled     INTEGER NOT NULL DEFAULT 0,    -- 0/1
    crypt_config_enc  BLOB,                          -- 加密存储的 rclone crypt 参数（password/password2/filename_encryption）
    rate_limit_qps    REAL NOT NULL DEFAULT 0,       -- API 请求限频（夸克默认 2.0，其余 0 表示按内置默认）
    polling_interval_sec INTEGER NOT NULL DEFAULT 1800, -- 连接处理周期：远端变更检测节奏（10–86400 秒）
    status            TEXT NOT NULL DEFAULT 'ready', -- ready | auth_expired | error
    last_error        TEXT NOT NULL DEFAULT '',
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL
);

-- 2. 同步任务
CREATE TABLE sync_tasks (
    id                    TEXT PRIMARY KEY,          -- ULID
    name                  TEXT NOT NULL,
    remote_id             TEXT NOT NULL REFERENCES remotes(id) ON DELETE RESTRICT,
    local_path            TEXT NOT NULL,             -- 规范化绝对路径，必须在 fnOS 授权目录内
    remote_path           TEXT NOT NULL,             -- 远端根路径，如 "/NAS-Sync/Photos"
    mode                  TEXT NOT NULL,             -- upload_only | download_only | bidirectional
    conflict_policy       TEXT NOT NULL DEFAULT 'keep_both_rename_local',
                                                     -- keep_both_rename_local | local_wins | remote_wins | skip
    delete_policy         TEXT NOT NULL DEFAULT 'propagate',
                                                     -- propagate | trash_local | ignore_delete
    ignore_rules_json     TEXT NOT NULL DEFAULT '[]',-- gitignore 风格规则数组
    watch_enabled         INTEGER NOT NULL DEFAULT 1,-- 是否开启 fsnotify
    scan_interval_sec     INTEGER NOT NULL DEFAULT 1800, -- 任务级扫描覆盖；0 表示跟随连接处理周期
    delta_interval_sec    INTEGER NOT NULL DEFAULT 120,  -- 任务级增量覆盖；0 表示跟随连接处理周期
    concurrency           INTEGER NOT NULL DEFAULT 3,-- 任务并发传输数
    bandwidth_up_kbps     INTEGER NOT NULL DEFAULT 0,-- 0 表示不限（服从全局限速）
    bandwidth_down_kbps   INTEGER NOT NULL DEFAULT 0,
    mass_delete_threshold REAL NOT NULL DEFAULT 0.5, -- 单轮删文件占比熔断阈值（且绝对值 >= 50）
    enabled               INTEGER NOT NULL DEFAULT 1,
    status                TEXT NOT NULL DEFAULT 'idle',
                                                     -- idle | scanning | diffing | running | paused | circuit_open | error
    last_error            TEXT NOT NULL DEFAULT '',
    remote_cursor         TEXT NOT NULL DEFAULT '',  -- OneDrive deltaLink / GDrive startPageToken
    cursor_updated_at     INTEGER NOT NULL DEFAULT 0,
    local_scan_gen        INTEGER NOT NULL DEFAULT 0,-- 递增扫描代数，快速判定删除
    remote_scan_gen       INTEGER NOT NULL DEFAULT 0,
    last_sync_at          INTEGER NOT NULL DEFAULT 0,
    next_sync_at          INTEGER NOT NULL DEFAULT 0,
    created_at            INTEGER NOT NULL,
    updated_at            INTEGER NOT NULL
);

-- 3. 基准树（上次双端达成一致的权威状态）
CREATE TABLE tree_baseline (
    task_id          TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path         TEXT NOT NULL,                  -- POSIX 相对路径，不带前导 '/'，如 "docs/a.pdf"
    parent_path      TEXT NOT NULL,                  -- 父目录相对路径，根目录为 ""
    entry_type       TEXT NOT NULL,                  -- file | dir
    size             INTEGER NOT NULL DEFAULT 0,     -- 本地明文大小
    local_mtime_ns   INTEGER NOT NULL DEFAULT 0,
    local_dev        INTEGER NOT NULL DEFAULT 0,     -- 设备号（配合 ino 识别本地改名/移动）
    local_ino        INTEGER NOT NULL DEFAULT 0,
    local_hash_algo  TEXT NOT NULL DEFAULT '',       -- md5 | sha1 | quickxor
    local_hash       TEXT NOT NULL DEFAULT '',       -- 明文哈希
    remote_id        TEXT NOT NULL DEFAULT '',       -- OneDrive ItemID / GDrive FileID / Quark fid
    remote_size      INTEGER NOT NULL DEFAULT 0,     -- 远端对象大小（开 crypt 时为密文大小）
    remote_mtime_ns  INTEGER NOT NULL DEFAULT 0,     -- 远端真实 mtime（WebDAV 上传后 Stat 回写）
    remote_hash_algo TEXT NOT NULL DEFAULT '',
    remote_hash      TEXT NOT NULL DEFAULT '',
    remote_etag      TEXT NOT NULL DEFAULT '',
    synced_at        INTEGER NOT NULL,
    PRIMARY KEY (task_id, rel_path)
);
CREATE INDEX idx_base_parent    ON tree_baseline(task_id, parent_path);
CREATE INDEX idx_base_local_ino ON tree_baseline(task_id, local_dev, local_ino) WHERE local_ino != 0;
CREATE INDEX idx_base_remote_id ON tree_baseline(task_id, remote_id) WHERE remote_id != '';

-- 4. 本地树（由扫描器与 fsnotify 维护）
CREATE TABLE tree_local (
    task_id      TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path     TEXT NOT NULL,
    parent_path  TEXT NOT NULL,
    entry_type   TEXT NOT NULL,                      -- file | dir
    size         INTEGER NOT NULL DEFAULT 0,
    mtime_ns     INTEGER NOT NULL DEFAULT 0,
    dev          INTEGER NOT NULL DEFAULT 0,
    ino          INTEGER NOT NULL DEFAULT 0,
    hash_algo    TEXT NOT NULL DEFAULT '',
    hash         TEXT NOT NULL DEFAULT '',
    scan_gen     INTEGER NOT NULL DEFAULT 0,
    dirty        INTEGER NOT NULL DEFAULT 0,         -- fsnotify 标脏，供增量校验优先处理
    PRIMARY KEY (task_id, rel_path)
);
CREATE INDEX idx_local_parent ON tree_local(task_id, parent_path);
CREATE INDEX idx_local_gen    ON tree_local(task_id, scan_gen);
CREATE INDEX idx_local_ino    ON tree_local(task_id, dev, ino) WHERE ino != 0;

-- 5. 远端树（由 Delta/Changes 游标与分页列举维护）
CREATE TABLE tree_remote (
    task_id          TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    rel_path         TEXT NOT NULL,
    parent_path      TEXT NOT NULL,
    entry_type       TEXT NOT NULL,                  -- file | dir
    remote_id        TEXT NOT NULL DEFAULT '',
    remote_parent_id TEXT NOT NULL DEFAULT '',
    size             INTEGER NOT NULL DEFAULT 0,
    mtime_ns         INTEGER NOT NULL DEFAULT 0,
    hash_algo        TEXT NOT NULL DEFAULT '',
    hash             TEXT NOT NULL DEFAULT '',
    etag             TEXT NOT NULL DEFAULT '',
    scan_gen         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (task_id, rel_path)
);
CREATE INDEX idx_remote_parent ON tree_remote(task_id, parent_path);
CREATE INDEX idx_remote_gen    ON tree_remote(task_id, scan_gen);
CREATE INDEX idx_remote_id     ON tree_remote(task_id, remote_id) WHERE remote_id != '';

-- 6. 同步批次记录
CREATE TABLE sync_runs (
    id             TEXT PRIMARY KEY,                 -- ULID
    task_id        TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    trigger_type   TEXT NOT NULL,                    -- manual | schedule | watch | delta
    status         TEXT NOT NULL,                    -- running | success | partial | failed | cancelled | circuit_open
    files_scanned  INTEGER NOT NULL DEFAULT 0,
    uploaded_cnt   INTEGER NOT NULL DEFAULT 0,
    downloaded_cnt INTEGER NOT NULL DEFAULT 0,
    moved_cnt      INTEGER NOT NULL DEFAULT 0,
    deleted_cnt    INTEGER NOT NULL DEFAULT 0,
    conflict_cnt   INTEGER NOT NULL DEFAULT 0,
    failed_cnt     INTEGER NOT NULL DEFAULT 0,
    bytes_up       INTEGER NOT NULL DEFAULT 0,
    bytes_down     INTEGER NOT NULL DEFAULT 0,
    error_summary  TEXT NOT NULL DEFAULT '',
    started_at     INTEGER NOT NULL,
    finished_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_runs_task ON sync_runs(task_id, started_at DESC);

-- 7. 持久化动作队列（支持崩溃恢复与重试）
CREATE TABLE sync_actions (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id        TEXT NOT NULL REFERENCES sync_runs(id) ON DELETE CASCADE,
    task_id       TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    phase         INTEGER NOT NULL,                  -- 10:mkdir 20:move 30:transfer 40:delete_file 50:rmdir
    action_type   TEXT NOT NULL,                     -- mkdir_local | mkdir_remote | move_local | move_remote
                                                     -- upload | download | delete_local | delete_remote | conflict_keep_both
    rel_path      TEXT NOT NULL,
    target_path   TEXT NOT NULL DEFAULT '',          -- move 目标路径或 conflict 副本路径
    entry_type    TEXT NOT NULL DEFAULT 'file',
    size          INTEGER NOT NULL DEFAULT 0,
    state         TEXT NOT NULL DEFAULT 'pending',   -- pending | running | done | failed | skipped
    retry_count   INTEGER NOT NULL DEFAULT 0,
    next_retry_at INTEGER NOT NULL DEFAULT 0,
    error_msg     TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
);
CREATE INDEX idx_actions_run_phase ON sync_actions(run_id, state, phase, id);

-- 8. 冲突记录
CREATE TABLE conflicts (
    id                 TEXT PRIMARY KEY,
    task_id            TEXT NOT NULL REFERENCES sync_tasks(id) ON DELETE CASCADE,
    run_id             TEXT NOT NULL,
    rel_path           TEXT NOT NULL,
    conflict_type      TEXT NOT NULL,                -- modify_modify | create_create | modify_delete | type_mismatch
    resolution_applied TEXT NOT NULL,                -- keep_both_rename_local | local_wins | remote_wins | skipped
    conflict_copy_path TEXT NOT NULL DEFAULT '',     -- 产生的冲突副本相对路径
    local_meta_json    TEXT NOT NULL,                -- 冲突时刻本地 size/mtime/hash 快照
    remote_meta_json   TEXT NOT NULL,                -- 冲突时刻远端 size/mtime/hash/id 快照
    status             TEXT NOT NULL DEFAULT 'open', -- open | acknowledged | resolved
    created_at         INTEGER NOT NULL,
    resolved_at        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_conflicts_status ON conflicts(status, created_at DESC);

-- 9. 单文件传输与操作日志
CREATE TABLE transfer_logs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id     TEXT NOT NULL,
    run_id      TEXT NOT NULL,
    action_type TEXT NOT NULL,
    rel_path    TEXT NOT NULL,
    target_path TEXT NOT NULL DEFAULT '',
    bytes       INTEGER NOT NULL DEFAULT 0,
    duration_ms INTEGER NOT NULL DEFAULT 0,
    status      TEXT NOT NULL,                       -- ok | failed | skipped
    error_msg   TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE INDEX idx_tlogs_task_time ON transfer_logs(task_id, created_at DESC);
CREATE INDEX idx_tlogs_status    ON transfer_logs(status, created_at DESC);

-- 10. 全局配置（KV）
CREATE TABLE app_settings (
    key        TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);
```

---

## 三、三树同步引擎：状态机、Diff 规则与防错防线

### 3.1 任务执行状态机

```mermaid
stateDiagram-v2
    [*] --> IDLE
    IDLE --> SCANNING : 定时/手动/fsnotify/Delta触发
    SCANNING --> DIFFING : 本地树与远端树刷新完成
    SCANNING --> AUTH_EXPIRED : 收到401/Cookie失效/Token撤销
    SCANNING --> ERROR : 不可恢复IO或网络错误
    DIFFING --> IDLE : 差异为空
    DIFFING --> CIRCUIT_OPEN : 触发大量删除熔断阈值
    DIFFING --> EXECUTING : 生成持久化动作队列(sync_actions)
    EXECUTING --> IDLE : 动作全部完成(或仅剩可重试软错已记录)
    EXECUTING --> PAUSED : 管理员手动暂停或进程优雅停机
    EXECUTING --> AUTH_EXPIRED : 传输中途凭据失效
    PAUSED --> EXECUTING : 管理员恢复(继续未完成动作)
    CIRCUIT_OPEN --> EXECUTING : 管理员确认放行
    CIRCUIT_OPEN --> IDLE : 管理员中止并重置扫描
    AUTH_EXPIRED --> IDLE : 管理员重新授权/更新Cookie
    ERROR --> IDLE : 退避后重试或管理员手动重试
```

### 3.2 扫描与增量更新策略

1. **本地树扫描**：
   - **日常增量**：`fsnotify` 监听已授权任务目录下的所有子目录，收到事件后进入 **3 秒防抖窗口** + **稳定性检查**（文件 `size` 与 `mtime` 连续 1 秒不变才标脏，防止上传写到一半的文件）；引擎自己下载/重命名写入的路径放入带 TTL 的 **Echo Suppression Set（回声抑制集合）**，忽略自身产生的事件。
   - **定时全量校验**：按目录层级遍历，给本轮访问到的条目写入新 `local_scan_gen`，扫描结束后 `DELETE FROM tree_local WHERE task_id=? AND scan_gen < ?`，即可 O(N) 精准清理已删文件，不需将整棵树加载到内存。
   - **inotify 配额保护**：启动和添加任务时读取 `/proc/sys/fs/inotify/max_user_watches`；当总监听目录数达到上限 80% 时，不再添加新 watch，向 UI 发送 `system.warning` 告警，剩余目录自动无缝退化为定时扫描。
2. **远端树扫描**：
   - **连接级处理周期**：`remotes.polling_interval_sec`（默认按驱动为 120s 或 1800s，范围 10–86400s）是同一连接下所有任务默认的远端变更检测节奏；任务级 `scan_interval_sec` / `delta_interval_sec` 为 0 时继承，非 0 时仅在任务「高级设置」中覆盖。
   - **OneDrive / Google Drive（增量游标优先）**：首次全量列举拿到初始游标（`deltaLink` / `startPageToken`），之后按连接处理周期拉取增量变化直接局部更新 `tree_remote`；若游标过期（OneDrive 返回 `410 Gone`），自动回落一次全量列举并刷新游标。
   - **WebDAV / 夸克（受控限速分页列举）**：按 BFS 逐目录拉取，严格经过后端令牌桶限流；每个目录拉完即事务落库 `tree_remote`，若中途中断（如限流或停机），下次能按 `parent_path` 断点续扫。

### 3.3 变更判定分级算法（避免无效哈希与误传）

对比某一边（以本地为例）当前元数据与 `tree_baseline`：

1. **Level 0 — 快速跳过**：`size == base.size && mtime_ns == base.local_mtime_ns`（WebDAV 等秒级精度后端使用 ±1s 容差窗口）→ 判定 `Unchanged`。
2. **Level 1 — 懒哈希校验**：若 `size == base.size` 但 `mtime_ns` 变化，按远端支持的首选哈希（GDrive→MD5、OneDrive→QuickXorHash、Quark→MD5）计算本地文件哈希：
   - 若哈希等于 `base.local_hash` → 内容未变，仅更新 `tree_baseline.local_mtime_ns`，**免重传**。
   - 若哈希不等（或 `size` 已变）→ 判定 `Modified`。
3. **Level 2 — 开启 `crypt` 加密时的特殊判定**（防深坑）：
   - 开启 rclone `crypt` 后，远端保存的是密文，无法直接与本地明文比对哈希，且密文体积略大于明文（固定头 32B + 每 64KB 块 16B MAC，由 `crypt.EncryptedSize` 决定）。
   - 因此 `tree_baseline` 必须**分别记录**：本地侧（`size`, `local_mtime_ns`, `local_hash`）与远端侧（`remote_size` 密文大小, `remote_mtime_ns`, `remote_etag` / `remote_hash` 密文哈希）。
   - 判定逻辑完全独立：本地是否变更只对比 `local_*`，远端是否变更只对比 `remote_*`！上传成功后，立刻对远端密文对象 `Stat` 一次，把真实的 `remote_size`/`remote_mtime_ns`/`remote_etag` 回写进 `tree_baseline`。

### 3.4 移动 / 改名识别算法（两阶段归并）

在逐目录 Diff 产出原始 `Created` 与 `Deleted` 集合后，执行一轮归并：
- **本地移动识别**：对每个 `LocalDeleted(pathA)`，在 `LocalCreated` 中查 `dev == base.local_dev && ino == base.local_ino`；命中 `pathB` 且文件大小/哈希一致 → 合并为 `LocalMoved(pathA -> pathB)`。
- **远端移动识别**：对每个 `RemoteDeleted(pathA)`，在 `RemoteCreated` 中查 `remote_id == base.remote_id`（仅对 `HasFileID == true` 的 OneDrive / GDrive / Quark 生效）；命中 `pathB` → 合并为 `RemoteMoved(pathA -> pathB)`。
- **WebDAV 降级**：WebDAV 无稳定 `remote_id`，远端改名自然按 `Delete + Create` 处理；但**本地改名**若检测到 WebDAV 支持 `MOVE` 方法，仍可下发 `move_remote` 实现 0 流量改名。
- **大小写互改处理**：若 `strings.EqualFold(pathA, pathB)`（如 `Photo.JPG -> photo.jpg`），对大小写不敏感网盘（OneDrive）分两步执行：`Photo.JPG -> .fn_tmp_<rand> -> photo.jpg`。

### 3.5 三树核心决策矩阵（双向模式 `bidirectional`）

> 符号说明：`U` 未变，`C` 新建，`M` 修改，`D` 删除，`R` 移动/改名。

| 本地 vs 基准 | 远端 vs 基准 | 双向同步默认动作 | 说明与边界 |
| --- | --- | --- | --- |
| `U` | `U` | 无操作 | 跳过 |
| `C` / `M` | `U` | **上传本地 → 远端** | 上传成功后原子更新 `tree_baseline` |
| `U` | `C` / `M` | **下载远端 → 本地** | 先写临时文件，校验后原子 `os.Rename` |
| `D` | `U` | 按 `delete_policy`：**删远端**（或忽略） | `trash_local` 仅作用于本地删除 |
| `U` | `D` | 按 `delete_policy`：**删本地**（或移入本地回收站 `.opensync_trash/`） | 可避免远端误删导致本地秒丢 |
| `R(A→B)` | `U` | **远端移动 A→B**（不支持则上传 B + 删 A） | 若移动同时伴随内容修改则走上传 B + 删 A |
| `U` | `R(A→B)` | **本地 `os.Rename(A→B)`** | 0 流量 |
| `C` / `M` | `C` / `M` | 先比内容指纹；若一致则仅合并 Baseline；**不一致 → 冲突** | 默认将本地改名 `name.conflict-YYYYMMDD-HHMMSS.ext` 上传，远端原名下载到本地 |
| `M` | `D` | **Modify-Delete 冲突** | **安全优先**：默认保留修改方（把本地重新上传到远端），并写入 `conflicts` 通知用户，不静默删除修改 |
| `D` | `M` | **Modify-Delete 冲突** | **安全优先**：默认保留修改方（把远端重新下载到本地），并写入 `conflicts` 通知用户 |
| `D` | `D` | 仅清理 `tree_baseline` | 双端均已删，自然收敛 |
| `R(A→B)` | `R(A→C)` | 若 `B==C` 仅更新 Baseline；否则按冲突保留 | 双端移向不同路径 |
| 文件 vs 目录 | 目录 vs 文件 | **类型冲突** | 本地重命名带 `.conflict-` 后缀，避免目录覆盖文件 |

**单向模式裁剪规则（沿用同一套三树框架，不另写一套引擎）**：
- `upload_only`（仅上传）：忽略远端的 `C`/`M`/`R`/`D` 方向下推，所有本地 `C`/`M`/`R` 单向推送远端；远端被外部修改时按配置选择「强制以本地覆盖」或「跳过并记冲突」；本地删除按 `delete_policy` 决定是否同步删除远端。
- `download_only`（仅下载）：对称逻辑，仅把远端变更单向拉取到本地。

### 3.6 执行阶段拓扑顺序与安全防线

1. **五阶段严格顺序（`sync_actions.phase`）**：
   - `Phase 10`：`mkdir_local` / `mkdir_remote`（按路径深度**从浅到深**）
   - `Phase 20`：`move_local` / `move_remote`（检测交换环 `A↔B`，自动插入临时路径 `A→tmp→B` 破环）
   - `Phase 30`：`upload` / `download` / `conflict_keep_both`（并发工作池执行）
   - `Phase 40`：`delete_file`（本地或远端）
   - `Phase 50`：`rmdir`（按路径深度**从深到浅**，仅删除确实已空的目录）
2. **逐文件原子提交 Baseline**：
   - 每个 `action` 成功结束后，在单个 SQLite 事务内同步更新 `tree_baseline` + 将 `sync_actions.state` 置为 `done` + 写入 `transfer_logs`。
   - 任何时候断电、杀进程、网盘限流，已完成文件均已沉淀进 `tree_baseline`，重启后不会重复传输。
3. **原子落盘**：
   - 下载到本地一律先写入同目录隐藏临时文件 `.opensync.tmp.<ulid>`，下载并校验完哈希/大小后再 `os.Rename` 覆盖目标文件，且保持原始权限兼容 NAS 其他用户读写（见第八节真机权限验证）。
4. **大量删除熔断（Mass Delete Guard）**：
   - 若本轮 Diff 算出任意一端待删文件数 ≥ 50 **且** 占该任务基线总文件数 ≥ 50%（典型诱因：存储卷掉挂载、网盘接口 bug 返回空列表），立刻阻止执行，把任务置为 `circuit_open` 并推送高优告警，必须由管理员人工核查后决定放行或重置。
5. **跨重启大文件分片断点续传（v0.6.0）**：
   - 执行器为非加密任务在 `<dataDir>/upload_resume/` 维护每任务每文件断点状态文件（按 `task_id` + `rel_path` 哈希命名），通过 `provider.WithUploadResumePath(ctx, statePath)` 透传给 **夸克/UC、123 云盘、S3**，任务中断或进程重启后跳过已传分片继续续传；上传成功或遇到不可重试错误时自动清理状态文件。
   - 当任务启用 `rclone crypt` 时，因每次加密均生成随机 24 字节 Nonce 导致密文流不可跨重启复用，执行器自动跳过分片续传，仍保留单文件级原子提交断点。

---

## 四、存储后端实现要点（首发 4 家 → v0.6.0 九大驱动）

### 4.1 统一存储层封装与 rclone 裁剪

在 `internal/provider` 定义极薄的统一接口，把底层 rclone `fs.Fs` 差异收敛在一处：

```go
type Capabilities struct {
    HasFileID          bool
    SupportsServerMove bool
    SupportsDelta      bool
    SupportsSetModTime bool
    PreferredHash      hash.Type // hash.MD5 | hash.QuickXor | hash.None
    CaseInsensitive    bool
    AllowsDuplicateName bool     // Google Drive 为 true
    DefaultConcurrency int
    DefaultQPS         float64
}

type DeltaChange struct {
    RemoteID       string
    ParentID       string
    RelPath        string // 若驱动只返回 ID（如 GDrive），由上层用 tree_remote 还原路径
    EntryType      string // file | dir
    Deleted        bool
    Size           int64
    ModTime        time.Time
    Hash           string
    ETag           string
}

type Backend interface {
    Capabilities() Capabilities
    FS() fs.Fs // 底层（或已套 crypt 的）rclone fs.Fs
    DeltaList(ctx context.Context, cursor string) (changes []DeltaChange, nextCursor string, resetRequired bool, err error)
    TestConnection(ctx context.Context) error
    Close() error
}
```

**四个关键工程设计**：
1. **按需引入 rclone 后端**：仅 import `backend/webdav`、`backend/onedrive`、`backend/drive`、`backend/sftp`、`backend/smb`、`backend/crypt`、`backend/dropbox`、`backend/mega`、`backend/pcloud`、`backend/iclouddrive`（共 10 个轻量后端），**严禁引入 `backend/all`**，并在 `go.mod` 中锁定 rclone 具体版本；S3 未引入 AWS SDK v2 而采用零依赖纯 Go SigV4 实现。
2. **自定义 `config.Storage` 接管 rclone 配置**：启动时调用 `config.SetData(sqliteStorage)`。当 `oauthutil` 刷新 OneDrive/GDrive Token、123 云盘刷新开放平台 Token 或夸克/UC 驱动更新 `__puus` Cookie 时，自动经由 `config.Storage.SetValue` 或持久化回调加密写回 `remotes.config_enc`，彻底无 `rclone.conf` 文件并发冲突。
3. **统一 `crypt` 加密包装**：自研纯 Go 驱动（`quark`、`uc`、`pan123`、`s3`）均通过 `fs.Register` 注册进 rclone 注册表。当任务关联的网盘开启 `crypt_enabled=1` 时，`sqliteStorage` 动态暴露虚拟段 `crypt_<remote_id>` 指向 `<remote_id>:<root>`，再通过 `fs.NewFs(ctx, "crypt_<remote_id>:")` 实例化，**全部 9 个驱动自动获得完全一致且与开源 rclone 互通的加密能力**。
4. **独立 HTTP Transport 与代理注入**：每个 `Backend` 通过 `fs.AddConfig(ctx)` 注入独立 `fs.ConfigInfo`（带专属 `Proxy`、限速器与超时配置），不同网盘可独立选择「走代理」或「直连」（例如夸克/UC/123 云盘/内网 MinIO 设为 `direct`，Google Drive / OneDrive 走代理）。

### 4.2 九大存储驱动能力矩阵（v0.6.0）

| 存储驱动 | 底层实现 | 授权方式 | 稳定 FileID | 服务端改名 / 移动 | 原生校验哈希 | 增量游标 / 断点续传 | 关键特性与注意点 |
| --- | --- | --- | :---: | :---: | --- | --- | --- |
| **WebDAV** | `rclone/backend/webdav` | URL + 账号密码 / Bearer Token | 否 | 视服务端（`MOVE`） | Nextcloud / OwnCloud | 分页列举 | 支持自签名证书；上传后自动 `Stat` 校准远端真实 `mtime` |
| **夸克网盘** | 纯 Go `internal/provider/quark` | **夸克 App 扫码登录** / Cookie | 是 (`fid`) | 是 | `MD5` / `SHA1`（单遍秒传） | 限速分页 + **OSS 跨重启分片续传** | 自动刷新 `__puus`、45 分钟长传保活、原子覆盖替换、429 退避与 `auth_expired` 熔断 |
| **UC 网盘** | 纯 Go `internal/provider/quark`（UC Profile） | 浏览器 Cookie（`pr=UCBrowser`） | 是 (`fid`) | 是 | `MD5` / `SHA1`（单遍秒传） | 限速分页 + **OSS 跨重启分片续传** | 自动刷新 `__puus`、45 分钟长传保活、原子覆盖替换 |
| **123 云盘** | 纯 Go `internal/provider/pan123` | **开放平台 OpenAPI** / 个人账号 Web | 是 (`FID`) | 是 | `MD5`（支持秒传） | fail-closed 分页 + **跨重启分片续传** | OpenAPI 自动续期、≤1 MiB 小文件单步直传、可选直链签名鉴权、防列表截断 |
| **OneDrive** | `rclone/backend/onedrive` | OAuth 授权码 / Device Code | 是 (`ItemID`) | 是 | `QuickXorHash` | **Graph Delta** | 支持国际版/世纪互联、SharePoint/商业版 `drive_id`、Token 自动刷新、文件名预检 |
| **Google Drive** | `rclone/backend/drive` | BYOC PKCE / 公网 HTTPS 回调 / `rclone authorize` | 是 (`FileID`) | 是 | `MD5` | **Changes API** | 支持共享云端硬盘 `team_drive`、Changes 路径还原、Token 自动刷新、跳过虚拟 Docs |
| **SFTP** | `rclone/backend/sftp` + `sftp_hostkey.go` | 密码 / PEM 私钥 + **TOFU `host_keys`** | 否 | 是 | 视服务端 | 目录列举 | 内置不传凭据一键抓取主机公钥与 SHA256 指纹、保留 `mtime` |
| **SMB** | `rclone/backend/smb` | 账号密码（支持 `domain` / `spn`） | 否 | 是 | 无 | 目录列举 | 局域网 NAS / Windows 共享、保留 `mtime`、大小写不敏感两步改名 |
| **S3 对象存储** | 纯 Go SigV4 `internal/provider/s3` | Access Key + Secret Key（可选 STS Token） | 否 | 是（`CopyObject+DeleteObject`） | `MD5`（单段 ETag） | ListObjectsV2 + **`ListParts` 跨重启续传** | 兼容 AWS/R2/MinIO/OSS/COS/B2、Path-Style/Virtual-Host 自动识别、未引入 AWS SDK v2 |

> 下方 1)–4) 保留首发 4 家后端的初稿详细设计，4.3 补充 v0.6.0 新增的 5 种驱动实现要点。

#### 1) WebDAV
- **Vendor 适配**：建连时让用户选服务端类型（`标准 WebDAV` / `Nextcloud` / `OwnCloud` / `OpenList / AList`），对 Nextcloud/OwnCloud 自动启用 `X-OC-Mtime` 与服务端校验和。
- **mtime 失真处理**：大量 WebDAV（包括 OpenList）忽略客户端上传的 mtime，返回的是服务器落盘时间。引擎在每次上传后对目标对象 `Stat` 一次，把**远端真实 mtime 与 ETag** 记入 `tree_baseline.remote_mtime_ns`，杜绝下次扫描误判远端被修改。
- **HTTPS 证书**：提供「允许自签名证书（仅限局域网）」开关，方便用户接自家 NAS 上的 OpenList / Nextcloud。

#### 2) OneDrive
- **免回调授权（Device Code Flow）与 OAuth 授权码流**：
  - 后端调 Microsoft Identity Platform `POST /{tenant}/oauth2/v2.0/devicecode`（Scope: `Files.ReadWrite.All offline_access User.Read`），向前端返回 `user_code` 与 `verification_uri`（`https://microsoft.com/devicelogin`），同时后台按 `interval` 轮询 `/token`；v0.5.0+ 同时支持 OAuth 授权码流与公网回调。
  - 支持国际版（`global`）和世纪互联（`cn`）；支持显式配置 SharePoint / 商业版 `drive_id`。
- **增量同步**：直接调用 Graph API `/drives/{drive_id}/root/delta`（支持绑定子目录过滤，把不在 `remote_path` 前缀下的变更丢弃）。拿到 `deltaLink` 持久化到 `sync_tasks.remote_cursor`；收到 HTTP `410` 时清空游标触发一次全量重扫；Access Token 距过期不足 2 分钟时持分网盘锁自动刷新并回写 SQLite。
- **文件名预检**：上传前拦截含 `" * : < > ? / \ |` 或以空格/`.` 结尾的文件名，在 `transfer_logs` 给出可读中文错误，而不是盲目重试。

#### 3) Google Drive
- **授权现实与三轨方案**：
  - **关键限制**：Google 的 Device Code Flow **不支持**完整 `drive` 权限；且完整 `drive` 属于 Google Restricted Scope，开源项目无法低成本通过每年一次的 CASA Tier 2 审计，也不能把公开 Client Secret 硬编码在开源仓库中。
  - 因此提供 **3 种免自建中转服务器的务实接入方式**：
    1. **BYOC（自带 GCP Desktop App 凭证，主推）**：前端提供 3 步图文向导引导用户在 Google Cloud Console 创建「桌面应用」OAuth 客户端 → 填入 `client_id` + `client_secret` → 应用生成带 PKCE 的授权链接（`redirect_uri=http://127.0.0.1:53682/`）→ 用户在浏览器点同意后，地址栏跳到 `http://127.0.0.1:53682/?code=...`（即使本机端口无服务，浏览器地址栏仍有完整 URL）→ 复制地址栏粘回 NAS 页面 → 后端解析 `code` 换取 Token。
       - **必标警示**：向导中必须醒目提醒用户在 GCP OAuth 同意屏幕点击「发布应用（进入生产状态，无需提交验证）」，否则处于「测试（Testing）」状态时 Google 签发的 `refresh_token` 会 **7 天强制过期**。
    2. **HTTPS 公网回调（可选）**：如果用户已给 fnOS 配置 HTTPS 域名，可直接建 Web App 并使用 `<origin>/app/opensync/api/v1/oauth/gdrive/callback` 自动回跳。
    3. **导入 rclone Token JSON（极客快捷通道）**：用户在任意电脑运行 `rclone authorize "drive"` 后把输出 JSON 直接粘贴导入。
- **增量同步**：调用 Drive v3 `changes.getStartPageToken` 与 `changes.list`（配置 `supportsAllDrives=true` 兼容共享云端硬盘）。因为 Changes API 按 `fileId` 返回而非完整路径，借助 `tree_remote` 中的 `(remote_id, remote_parent_id)` 索引原地重建相对路径，并在 Token 临近过期时自动刷新。
- **专有边界处理**：
  - **虚拟文档跳过**：`mimeType` 为 `application/vnd.google-apps.*`（非 folder/shortcut）时默认跳过并记录，避免反复下载 0 字节文件或破坏在线协作文档。
  - **同目录重名文件**：列举时检测到相同 `(parent_id, name)`，默认仅纳入 `modifiedTime` 最新的文件，其余在日志和 UI 标出「远端存在重名文件，已跳过」，绝不误覆盖或误删。

#### 4) 夸克网盘（纯 Go 零依赖 `internal/provider/quark`）
- **合规与风险声明**：夸克无官方开放平台，接口基于 `drive-pc.quark.cn` 协议纯 Go 独立实现（Apache-2.0，零 AGPL 代码）。UI 在添加和任务卡片中均明确标注「非官方协议，存在限流与失效风险，不建议作为唯一冷备介质」。
- **夸克 App 扫码登录与 Cookie 自动保活**：
  - 支持 **夸克 App 扫码登录**（纯 Go 二维码生成 + `uop.quark.cn` CAS 扫码轮询，端点 `/api/v1/remotes/quark/qr/*`）与手动粘贴浏览器 `Cookie` 两种方式（校验 `/1/clouddrive/member` 获取昵称与空间容量）。
  - 封装统一 HTTP Client 拦截器：每次响应解析 `Set-Cookie`，一旦服务端下发新的 `__puus`（或会话 Cookie），立即合并旧 Cookie 并通过持久化回调加密写回 SQLite；长传过程按 **45 分钟周期（`KeepaliveInterval`）** 主动保活。
  - 请求固定携带桌面端 `User-Agent`、`Referer: https://pan.quark.cn/`、`Origin: https://pan.quark.cn`。
- **`path ↔ fid` 映射缓存**：
  - 夸克所有写操作均依赖 `fid`（根目录为 `"0"`）。驱动内维护带并发锁的 4096 条目 LRU 路径缓存，大幅削减目录逐级探测 API 调用。
- **三段式秒传 / 跨重启分片上传 / 原子覆盖替换**：
  1. 流式读取本地文件（保留 `io.ReadSeeker` 零 `/tmp` 副本），**单次顺序读盘同时计算 `MD5` + `SHA1`**。
  2. `POST /1/clouddrive/file/upload/pre` + `POST /1/clouddrive/file/upload/update/hash`；若返回 `finish == true`，**秒传成功，0 流量完成**。
  3. 未命中秒传则按 `part_size` 调用 `upload/auth` 获取 OSS 签名 → `PUT` 上传分片并收集 `ETag` → 调用 `upload/finish` 合并；配合 `provider.WithUploadResumePath` 落盘已传分片实现**跨重启断点续传**；覆盖远端同名文件时先完成新文件上传校验再原子替换旧文件。
- **下载与断点续传**：
  - `POST /1/clouddrive/file/download` 获取临时直链，使用带 `Cookie` + `Referer` + `Range` 头的流式下载器落盘到 `.opensync.tmp.<ulid>`；支持按已落盘偏移 `Range: bytes=<offset>-` 断点续传。
- **删除/移动/改名与风控熔断**：
  - `rename` / `move` / `delete` 轮询异步 `task_id` 完成后才提交 `tree_baseline`；默认令牌桶 `2.0 QPS`，429 指数退避（30s → 2m → 8m，上限 10m），401/403 立即置 `auth_expired` 暂停关联任务。

### 4.3 v0.6.0 新增存储驱动实现要点

- **UC 网盘（`internal/provider/quark` UC Profile）**：与夸克共享阿里云 PDS 网盘驱动内核，通过 `ProfileFor("uc")` 切换端点至 `https://pc-api.uc.cn`、`pr=UCBrowser`、`Referer: https://drive.uc.cn/`；完整复用 `__puus` 自动续期、45 分钟长传保活、单遍 MD5+SHA1 秒传、OSS 跨重启分片续传、原子覆盖替换与 `rclone crypt` 包装。
- **123 云盘（`internal/provider/pan123`）**：纯 Go 零外部依赖双协议驱动，支持 **开放平台 OpenAPI**（`client_id` + `client_secret` 自动提前 10 分钟续期、≤1 MiB 小文件单步直传、可选直链签名鉴权下载）与 **个人账号 Web** 双协议；具备稳定 `FID`、MD5 秒传、分页 fail-closed 防截断校验（异常时返回 `ErrInconsistentListing` 绝不误判删除）、`<dataDir>/upload_resume/` 跨重启分片续传与 `rclone crypt` 包装。
- **SFTP（`rclone/backend/sftp` + `internal/provider/sftp_hostkey.go`）**：支持密码与 PEM 私钥（`key_pem` / `key_file_pass`）认证、服务端移动与 `mtime` 保留；新增 `FetchSFTPHostKey` 在初始 SSH 密钥交换阶段即中止握手并抓取主机公钥与 SHA256 指纹，`NormalizeSFTPHostKeys` 将 OpenSSH `known_hosts` 行与裸公钥归一化写入 `host_keys` 供 rclone 严格校验。
- **SMB（`rclone/backend/smb`）**：按需引入轻量 SMB 后端，支持 `host`/`port`/`user`/`pass`/`domain`/`spn`，具备服务端移动、保留 `mtime`、大小写不敏感路径保护与 `rclone crypt` 包装。
- **S3 对象存储（`internal/provider/s3` + `internal/provider/rclone_s3.go`）**：零外部依赖纯 Go AWS SigV4 实现（未引入 AWS SDK v2），兼容 AWS S3 / Cloudflare R2 / MinIO / 阿里云 OSS / 腾讯云 COS / Backblaze B2；支持 Path-Style / Virtual-Host 自动识别、多并发分片上传结合远端 `ListParts` 跨重启断点续传、`CopyObject + DeleteObject` 服务端移动，并注册为 `rclone` `s3` 驱动无缝衔接 `rclone crypt`。

---

## 五、后端工程结构与 API 设计

### 5.1 Go 项目目录结构

```text
opensync/
├── cmd/
│   └── opensync/
│       └── main.go                  # 入口：参数解析(--dev/--socket)、初始化DB/Engine/HTTP、优雅停机
├── internal/
│   ├── api/                         # HTTP REST + WebSocket (net/http 或 chi + coder/websocket)
│   │   ├── router.go
│   │   ├── middleware_admin.go      # 10 行 X-Trim-Isadmin 网关守卫
│   │   ├── handlers_system.go
│   │   ├── handlers_remotes.go
│   │   ├── handlers_tasks.go
│   │   ├── handlers_conflicts.go
│   │   └── ws_hub.go                # 500ms 节流广播进度与事件
│   ├── config/                      # 环境变量、主密钥管理(AES-GCM)、全局设置
│   ├── engine/                      # 核心三树同步引擎
│   │   ├── scheduler.go             # 任务调度 + 并发控制
│   │   ├── scanner_local.go         # 本地扫描 + fsnotify 防抖 + 回声抑制
│   │   ├── scanner_remote.go        # Delta/Changes 增量 + 分页限速列举
│   │   ├── diff.go                  # 三树 3x3 Diff + Move 归并 + 熔断检查
│   │   ├── executor.go              # 五阶段拓扑执行器 + 原子落盘 + 逐文件提交 Baseline
│   │   ├── transfer_pool.go         # 全局/任务带宽限速 + 进度采集
│   │   └── engine_fuzz_test.go      # 随机化模型测试（10,000+ 种子）
│   ├── fnos/                        # fnOS Open API (getSharedAccessibleFolders / convertPath 60s缓存) + 路径越界校验
│   ├── provider/                    # 存储抽象层（9 大驱动）
│   │   ├── backend.go               # Backend 接口 & Capabilities & WithUploadResumePath
│   │   ├── factory.go               # 驱动工厂、代理注入与 crypt 包装
│   │   ├── rclone_storage.go        # 实现 rclone config.Storage（读写 SQLite）
│   │   ├── rclone_backend.go        # 按需引入 10 个轻量 rclone 后端 (webdav/onedrive/drive/sftp/smb/crypt/dropbox/mega/pcloud/iclouddrive)
│   │   ├── rclone_quark.go          # 夸克 / UC 的 rclone fs.Fs 适配层
│   │   ├── rclone_pan123.go         # 123 云盘的 rclone fs.Fs 适配层
│   │   ├── rclone_s3.go             # 纯 Go S3 的 rclone fs.Fs 适配层
│   │   ├── sftp_hostkey.go          # SFTP TOFU 主机公钥抓取与归一化校验
│   │   ├── oauth_onedrive.go        # OneDrive Device Code / 授权码流程
│   │   ├── oauth_gdrive.go          # Google Drive PKCE BYOC 换码流程
│   │   ├── oauth_refresh.go         # OneDrive / GDrive OAuth Token 自动刷新
│   │   ├── delta_onedrive.go        # Graph Delta 封装
│   │   ├── delta_gdrive.go          # Drive Changes 封装
│   │   ├── quark/                   # 夸克网盘 & UC 网盘纯 Go 实现（含纯 Go QR 扫码登录）
│   │   ├── pan123/                  # 123 云盘纯 Go 实现（开放平台 OpenAPI + 个人 Web 双协议）
│   │   └── s3/                      # S3 对象存储纯 Go SigV4 实现（分片上传 + ListParts 续传）
│   ├── store/                       # SQLite 读写分离连接池 + 迁移 + Repository
│   └── webui/                       # go:embed dist/* 静态文件服务
├── web/                             # React + TypeScript + Vite + Semi Design 前端源码
├── fpk/                             # fnOS 打包模板（manifest, config/, app/, cmd/）
├── .github/workflows/release.yml    # 前端构建 + x86/arm64 交叉编译 + fnpack 打包
└── Makefile
```

### 5.2 单管理员无鉴权守卫（极简但防越权）

不建设任何账号、密码、Token 体系；在 Unix Socket 模式下只做一层对 fnOS 网关头的核验：

```go
func AdminOnlyMiddleware(devMode bool) func(http.Handler) http.Handler {
    return func(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
            if devMode {
                next.ServeHTTP(w, r)
                return
            }
            if !strings.EqualFold(r.Header.Get("X-Trim-Isadmin"), "true") {
                http.Error(w, `{"code":"FORBIDDEN","message":"仅限 fnOS 管理员访问"}`, http.StatusForbidden)
                return
            }
            next.ServeHTTP(w, r)
        })
    }
}
```

### 5.3 REST API 与 WebSocket 契约

所有接口挂载在相对前缀 `./api/v1`（通过 fnOS 网关时为 `/app/opensync/api/v1`），统一返回 `{ "data": ..., "error": { "code": "...", "message": "..." } }`。

| 分组 | 方法与路径 | 说明 |
| --- | --- | --- |
| **系统与目录** | `GET /api/v1/system/info` | 应用版本、架构、Go 版本、inotify 已用/上限、fnOS 开放 API 状态与支持的存储驱动列表 |
| | `GET /api/v1/system/folders?path=` | 列出已授权根目录（优先调 `trim.file.getSharedAccessibleFolders`，降级读 `TRIM_DATA_ACCESSIBLE_PATHS`）及子目录；通过 `trim.file.convertPath`（60 秒 TTL 缓存与子路径推导）返回 `display_path` 并严格校验路径越界 |
| | `GET /PUT /api/v1/system/settings` | 读写全局代理（HTTP/SOCKS5）、全局上下行限速、分时段限速、日志保留天数、回收站保留天数 |
| | `POST /api/v1/system/proxy/test` | 测试代理到 `graph.microsoft.com` / `www.googleapis.com` / `drive-pc.quark.cn` 连通性与延迟 |
| | `GET /api/v1/system/diagnostics` | 导出脱敏诊断包（自动抹除所有 token/cookie/密码/私钥/S3密钥，含配置摘要+最近日志） |
| **网盘连接** | `GET /POST /api/v1/remotes` | 列出 / 新增网盘（返回时敏感凭据脱敏） |
| | `PUT /DELETE /api/v1/remotes/:id` | 更新凭据（如夸克扫码/Cookie 续期）/ 删除网盘（有关联任务时拒绝） |
| | `POST /api/v1/remotes/:id/test` | 测试连通性并返回配额/昵称 |
| | `GET /api/v1/remotes/:id/browse?path=` | 浏览远端目录，用于任务配置时挑选远端同步路径 |
| | `POST /api/v1/remotes/oauth/onedrive/device` & `GET .../device/:sid` | 启动与轮询 OneDrive 设备码流（返回 `user_code`、`verification_uri` 与授权结果） |
| | `POST /api/v1/remotes/oauth/onedrive/auth-url` & `.../exchange` | OneDrive OAuth 授权码流生成链接与换取 Token（配合 `GET /api/v1/oauth/onedrive/callback` 公网回调） |
| | `POST /api/v1/remotes/oauth/gdrive/auth-url` & `.../exchange` | Google Drive BYOC PKCE 生成授权 URL 与换取 Token（配合 `GET /api/v1/oauth/gdrive/callback` 公网回调） |
| | `POST /api/v1/remotes/quark/verify` | 校验夸克 / UC Cookie 有效性并返回账号与空间信息 |
| | `POST /api/v1/remotes/quark/qr/start`、`GET .../qr/{sid}`、`DELETE .../qr/{sid}` | 夸克 App 扫码登录：启动并生成纯 Go SVG 二维码、轮询扫码状态、取消清理会话（v0.6.0） |
| | `POST /api/v1/remotes/pan123/verify` | 校验 123 云盘开放平台（`open_api`）或个人账号（`web`）凭据并返回账号与空间信息（v0.6.0） |
| | `POST /api/v1/remotes/sftp/hostkey` | SFTP TOFU 主机公钥抓取：不发送登录凭据，返回公钥、算法与 SHA256 指纹（v0.6.0） |
| | `POST /api/v1/remotes/s3/verify` | 校验 S3 兼容存储 Endpoint / Region / Bucket / SigV4 凭据与读写权限（v0.6.0） |
| **同步任务** | `GET /POST /api/v1/tasks` | 列出 / 创建同步任务 |
| | `GET /PUT /DELETE /api/v1/tasks/:id` | 任务详情 / 修改策略 / 删除任务（可选清理三树状态） |
| | `POST /api/v1/tasks/:id/run` | 立即触发一次同步 |
| | `POST /api/v1/tasks/:id/pause` & `/resume` | 暂停 / 恢复任务（恢复时断点续跑） |
| | `POST /api/v1/tasks/:id/circuit/approve` | 管理员确认放行大量删除熔断 |
| | `POST /api/v1/tasks/:id/rescan` | 强制全量重扫（清空游标重新校验双端） |
| | `GET /api/v1/tasks/:id/runs` & `GET /api/v1/tasks/:id/actions` | 分页查询任务执行历史批次与持久化动作队列（`sync_actions`） |
| | `GET /api/v1/transfers/active` | 查询当前正在传输的文件列表快照 |
| **冲突与日志** | `GET /api/v1/conflicts?status=open&task_id=` | 查询冲突列表 |
| | `POST /api/v1/conflicts/:id/resolve` | 处理冲突：`acknowledge`（保留两份标记已读）/ `keep_local` / `keep_remote` / `delete_copy` |
| | `GET /api/v1/logs?task_id=&status=&q=&cursor=` | 检索单文件传输与错误日志 |
| **实时推送** | `WS /api/v1/ws` | 单连接全双工事件推送（服务端心跳 30s，进度消息 500ms 合并节流） |

**WebSocket 推送事件类型**：
- `transfer.snapshot`：当前活动传输列表（`taskId`, `relPath`, `direction`, `bytesDone`, `bytesTotal`, `speedBps`, `etaSec`）+ 全局实时上下行速率 + 任务级批次进度（`taskId`, `direction`, `filesDone`, `filesTotal`, `bytesDone`, `bytesTotal`）；
- `task.state`：任务状态变更（`idle`/`scanning`/`running`/`circuit_open`/`error` 及汇总计数）；
- `conflict.new`：新冲突产生（驱动顶部 Badge 红点提醒）；
- `remote.alert`：网盘凭据过期（尤其是夸克 Cookie 失效或 GDrive 7 天测试 Token 过期）；
- `system.alert`：inotify 配额逼近上限或大量删除熔断提醒。

---

## 六、前端设计（React + TypeScript + Semi Design）

### 6.1 工程配置与 fnOS 网关适配要点

- **核心依赖**：`react` 18+、`typescript`、`vite`、`@douyinfe/semi-ui`、`@douyinfe/semi-icons`、`react-router-dom`（`HashRouter`）、`zustand`（WS 实时态）、`@tanstack/react-query`（服务端状态缓存）、`@trimjs/web-app`（动态探测加载）。
- **网关子路径防踩坑（必做）**：
  - `vite.config.ts` 必须配置 `base: './'`，确保打包后的 JS/CSS 相对引用在 `/app/opensync/` 下不出现 404。
  - 前端计算网关根路径工具：基于 `window.location.pathname` 规范化目录前缀，所有 `fetch` 请求发往 `${basePath}api/v1/...`，WebSocket 连接 `ws(s)://${location.host}${basePath}api/v1/ws`。
- **桌面 iframe 适配**：
  - fnOS 桌面应用窗口默认尺寸较紧凑（约 960×640 起步），采用 Semi Design `Layout` + **可折叠左导航（默认 200px，窄屏自动折叠为 60px 图标栏）**，信息密度适中，表单优先用 `SideSheet`（抽屉）而非重型居中 Modal。
  - 支持亮色/暗色主题切换（操作 `document.body.setAttribute('theme-mode', 'dark')`）。
- **fnOS 目录授权双轨兼容**：
  - 检测宿主环境支持 `@trimjs/web-app` 且 fnOS ≥ 1.2.0401 时，在「选择本地目录」旁提供「授权新目录」按钮，直接调起 `pickSharedFile`；
  - 老系统或浏览器直连场景下，自动展示简洁引导提示（前往「应用中心 → 本应用 → 应用设置」添加授权目录），并调用 `/api/v1/system/folders` 刷新目录树。

### 6.2 五大页面信息架构

| 页面 | Semi Design 核心组件 | 核心功能与交互 |
| --- | --- | --- |
| **总览（Dashboard）** | `Card`, `Descriptions`, `Progress`, `Banner`, `Tag` | 顶部异常横幅（Cookie 过期 / 熔断 / inotify 告警）；实时总上传/下载速率与活动传输进度条；各网盘健康状态；今日传输统计与快捷触发 |
| **同步任务（Tasks）** | `Table`, `SideSheet`, `Steps`, `TreeSelect`, `Switch`, `Tag` | 任务状态列表（支持一键同步/暂停/查历史）；新建/编辑抽屉含：本地授权目录选择器、远端目录异步懒加载浏览器、同步模式（双向同步初期可带 `Beta` 标）、排除规则预置勾选（`.DS_Store`, `@eaDir`, `#recycle`, `*.tmp`, `.git`）、冲突与删除策略、限速设置 |
| **网盘管理（Remotes）** | `CardGroup`, `Modal`, `Steps`, `Input`, `Typography.Copyable`, `Banner` | 4 大网盘专属配置向导：WebDAV 表单、OneDrive 设备码（一键复制码 + 打开登录页 + 自动轮询进度）、Google Drive 3 步 BYOC 向导（含“务必发布应用防 7 天过期”红字提示）+ rclone Token 导入 Tab、夸克 Cookie 粘贴与一键续期弹窗；可选开启 rclone `crypt` 加密（强制勾选“我已备份密码与盐值”） |
| **冲突与日志（Activity）** | `Tabs`, `Table`, `Popover`, `Button`, `Empty` | Tab 1 **冲突中心**：展示本地与远端元数据对比，一键操作（保留两份并标已读 / 覆盖对端 / 删除冲突副本）；Tab 2 **传输历史与失败重试**：按任务、状态、文件名过滤 |
| **系统设置（Settings）** | `Form`, `InputNumber`, `Select`, `Button` | 全局代理配置 + 一键测速 Google/OneDrive；全局上下行限速；回收站与日志自动清理周期；导出脱敏诊断包；版本与开源许可信息 |

---

## 七、fpk 目录结构、配置文件与生命周期脚本

### 7.1 fpk 打包目录树

```text
fpk-build/
├── manifest                     # 应用清单（x86 / arm 分别替换 platform 字段）
├── ICON.PNG                     # 商店图标
├── ICON_256.PNG                 # 桌面图标
├── config/
│   ├── privilege                # run-as: root（与 fnOS 官方应用一致，配合应用层路径沙箱）
│   └── resource                 # api-scope: ["trim.file.sharedAccess"]
├── cmd/
│   ├── main                     # start / stop / status 生命周期脚本
│   ├── install_init             # 首次安装初始化目录权限
│   └── uninstall_init           # 卸载清理（保留还是清理用户数据依 fnOS 约定）
└── app/
    ├── bin/
    │   └── opensync         # CGO_ENABLED=0 静态 Go 单二进制（内嵌 React dist）
    └── ui/
        ├── config               # 统一网关与桌面入口配置（allUsers: false）
        └── images/
            └── icon_256.png
```

### 7.2 关键配置文件模板

**1. `manifest`（打包脚本按架构生成 `x86` / `arm` 两份）**

```ini
appname               = opensync
version               = 0.1.0
display_name          = OpenSync
desc                  = 开源轻量的 fnOS 多云盘双向同步工具，支持 WebDAV、夸克网盘、OneDrive 与 Google Drive。
platform              = x86
source                = thirdparty
maintainer            = your-name
maintainer_url        = https://github.com/your-org/opensync
distributor           = your-name
desktop_uidir         = ui
desktop_applaunchname = opensync.main
os_min_version        = 1.2.0401
micro_app             = true
```

**2. `config/privilege`**

```json
{
  "defaults": {
    "run-as": "root"
  },
  "username": "opensync",
  "groupname": "opensync"
}
```

> [!NOTE]
> **为何采用 `"run-as": "root"` + 应用层路径沙箱**：
> 在 fnOS 的 btrfs TrimACL 卷上，任何进程（如脚本、容器或第三方工具）对文件/目录调用 `chmod()` 时，内核 `trim_acl_chmod()` 会覆盖 `system.trim_acl` 并写入 `<exclude inheritance permissions>`，从而截断应用中心在父目录上授予非 root 应用用户（`run-as: package`）的权限继承，导致扫描或读写触发 `permission denied`。fnOS 官方应用（`trim.sync_server`、`trim.photos`、`trim.media`、`trim.docs`、`trim.fileversion` 等）均使用 `"run-as": "root"`。OpenSync 保持 `disable_authorization_path = false`，并在应用层通过 `TRIM_DATA_ACCESSIBLE_PATHS` / `trim.file.getSharedAccessibleFolders` 校验与 `os.OpenRoot` 严格限制所有同步读写仅落在已授权目录内；同时 `app.sock` 以 `0600`（root 属主）监听并校验对端 UID 为 `0`、网关头 `X-Trim-Isadmin == "true"`，不暴露任何局域网端口。

**3. `config/resource`**

```json
{
  "api-scope": [
    "trim.file.sharedAccess"
  ]
}
```

**4. `app/ui/config`**

```json
{
  ".url": {
    "opensync.main": {
      "title": "OpenSync",
      "desc": "NAS 与云盘多向同步",
      "icon": "images/icon_{0}.png",
      "type": "iframe",
      "gatewayPrefix": "/app/opensync",
      "gatewaySocket": "app.sock",
      "url": "/app/opensync",
      "allUsers": false
    }
  }
}
```

**5. `cmd/main`（原生 Go 二进制生命周期脚本）**

```bash
#!/bin/bash
set -euo pipefail

BIN="${TRIM_APPDEST}/bin/opensync"
SOCK="${TRIM_APPDEST}/app.sock"
VAR_DIR="${TRIM_PKGVAR}"
ETC_DIR="${TRIM_PKGETC}"
PID_FILE="${VAR_DIR}/app.pid"
LOG_FILE="${VAR_DIR}/logs/app.log"

is_running() {
    [ -f "$PID_FILE" ] || return 1
    local pid
    pid=$(cat "$PID_FILE" 2>/dev/null || true)
    [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

case "${1:-}" in
    start)
        if is_running; then
            exit 0
        fi
        mkdir -p "${VAR_DIR}/logs" "${ETC_DIR}"
        rm -f "${SOCK}"
        nohup "${BIN}" \
            --socket="${SOCK}" \
            --data-dir="${VAR_DIR}" \
            --etc-dir="${ETC_DIR}" \
            >> "${LOG_FILE}" 2>&1 &
        echo $! > "${PID_FILE}"

        # 等待 Unix Socket 就绪（最多 10 秒）
        for _ in $(seq 1 50); do
            if [ -S "${SOCK}" ] && is_running; then
                exit 0
            fi
            sleep 0.2
        done
        echo "opensync failed to start, check ${LOG_FILE}" >&2
        exit 1
        ;;
    stop)
        if ! is_running; then
            rm -f "${PID_FILE}" "${SOCK}"
            exit 0
        fi
        pid=$(cat "$PID_FILE")
        # 发送 SIGTERM 触发 Go 优雅停机（落盘断点、关闭 SQLite）
        kill -TERM "$pid" 2>/dev/null || true
        for _ in $(seq 1 50); do
            if ! kill -0 "$pid" 2>/dev/null; then
                rm -f "${PID_FILE}" "${SOCK}"
                exit 0
            fi
            sleep 0.2
        done
        kill -KILL "$pid" 2>/dev/null || true
        rm -f "${PID_FILE}" "${SOCK}"
        exit 0
        ;;
    status)
        if is_running && [ -S "${SOCK}" ]; then
            exit 0
        fi
        exit 1
        ;;
    *)
        echo "Usage: $0 {start|stop|status}" >&2
        exit 1
        ;;
esac
```

> **注意**：需在真机确认 `TRIM_APPDEST` 指向的是 `target/` 还是其子目录，确保 `app.sock` 恰好落在 fnOS 网关文档要求的 `target/app.sock` 位置，且 socket 文件权限允许 fnOS 网关进程读写（必要时在 Go 中 `os.Chmod(sockPath, 0666)` 或依真机验证结果调整为 `0660`）。

---

## 八、测试方案与真机前置验证

### 8.1 动手写业务代码前的真机验证清单（Phase 0 必做）

在 fnOS 真机上用最小 Hello World fpk 一次性验证 6 件事（均可在 1~2 天内完成）：

1. **目录权限与 TrimACL 继承（已完成真机定型）**：真机实测确认在 fnOS btrfs TrimACL 卷上，任意 `chmod()` 会触发内核 `trim_acl_chmod()` 写入 `<exclude inheritance permissions>` 并切断父目录对 `package` 用户的 ACL 继承；因此最终采用与官方应用一致的 `run-as: root`，配合应用层 `TRIM_DATA_ACCESSIBLE_PATHS` + `os.OpenRoot` 路径沙箱，同时避免在同步写入阶段对 TrimACL 卷调用破坏继承的 `chmod()`。
2. **`app.sock` 与网关透传**：确认 `$TRIM_APPDEST/app.sock` 路径与权限、确认普通用户打开桌面时看不到图标（`allUsers: false`），且手工请求 `/app/opensync/` 时 `X-Trim-Isadmin` 确实为 `false`。
3. **WebSocket 透传**：在局域网直连、桌面 iframe 内嵌、外网 FN Connect / 反向代理三种方式下测试 `/app/opensync/api/v1/ws` 长连接保活。
4. **授权目录动态感知**：管理员在 fnOS「应用设置」增删授权目录后，验证应用是否会被重启，以及 `trim.file.getSharedAccessibleFolders` 能否实时反映变更。
5. **inotify 上限**：实测 `cat /proc/sys/fs/inotify/max_user_watches`（决定默认告警阈值）。
6. **前端 `@trimjs/web-app` 调起 `pickSharedFile`**：实测在 iframe 中唤起系统文件选择器并返回合法路径。

### 8.2 三层自动化测试金字塔

1. **单元测试（每次 PR 必跑）**：
   - 三树 Diff 决策矩阵覆盖全部 25+ 组合（含 `upload_only`、`download_only`、`bidirectional`、各类冲突、大小写改名、类型冲突、大量删除熔断）。
   - `crypt` 密文大小与基准树元信息独立判定测试（验证明文不变不重传、密文变化能被检出）。
   - 夸克驱动 HTTP Mock 套件：覆盖分页列举、秒传命中、分片上传与重试、`Set-Cookie` 动态刷新 `__puus` 落库、429 退避、`auth_expired` 熔断。
   - WebDAV / OneDrive / GDrive 专项边界测试（WebDAV mtime 不可写、OneDrive `410 Gone`、GDrive 同目录重名与虚拟 Docs 跳过）。
2. **基于属性的随机化模型测试（双向同步准出核心）**：
   - 搭建可控的内存模拟后端 `FaultyMemBackend`，支持按配置切换不同网盘画像：
     - 画像 A（OneDrive/GDrive 风格）：有 FileID、有 Hash、支持服务端 Move、支持 Delta；
     - 画像 B（WebDAV 风格）：无 FileID、无 Hash、不可设 mtime；
     - 画像 C（Quark 风格）：有 FileID、有 MD5、无 Delta、随机注入 429 与限流；
     - 画像 D（Crypt 加密风格）：在 A/B/C 上套真实 `rclone/backend/crypt`。
   - 对每个随机种子生成 200~500 步双端并发扰动（创建、覆盖写、追加、截断、改名、跨目录移动、删文件、删非空目录、文件变目录），并在执行过程中**随机注入网络超时与 `context.Cancel` 模拟中途断电**。
   - 每次收敛后断言 **4 条铁律不变量**：
     1. **幂等性**：再执行一轮同步产生的 `sync_actions` 必须严格为 0；
     2. **最终一致性**：两端所有非忽略路径的目录结构与文件内容字节级完全一致；
     3. **零静默数据丢失**：任一端最后一次写入的有效版本，要么成为最终共识版本，要么完整保存于 `.conflict-*` 副本中；
     4. **中断可恢复**：中途强制取消后重启，不产生残缺临时文件，不漏步，最终收敛。
   - **发版准出线**：CI 夜间跑满 **10,000+ 随机种子零失败** 后，正式在 UI 中将「双向同步」从 `Beta` 升级为稳定默认项。
3. **端到端真机回归（发版前）**：
   - 在 x86 与 arm64 两台环境实测：10 万小文件同步（验证 SQLite 内存占用 < 100MB、UI 查询流畅）、单文件 10GB 分片断点续传、夸克强制改坏 Cookie 触发暂停→重新粘贴 Cookie 一键续传、开 `crypt` 后用官方 `rclone` CLI 解密验证 100% 互通。

---

## 九、里程碑与开发排期（约 10–12 周）

> 假设 1~2 名熟悉 Go + React 的开发者并行推进；优先早出可用安装包，再稳步解锁双向同步。

| 阶段 | 周期 | 核心交付物 | 阶段验收标准 |
| --- | --- | --- | --- |
| **Phase 0：真机冒烟与工程闭环** | 第 1 周 | 完成第 8.1 节 6 项真机验证；初始化 Go + React/Semi 仓库与 GitHub Actions 自动产出 `x86` / `arm` 双架构 `.fpk` | 最小 fpk 在 fnOS 真机安装成功，管理员能经网关打开 Semi 页面、WS 连通、能调起授权目录，普通用户无入口且 API 返回 403 |
| **Phase 1：底座与三大 rclone 后端** | 第 2–4 周 | SQLite 读写分离层与全套表结构；`config.SetData` + 按需裁剪 rclone；WebDAV、OneDrive（设备码+Delta）、Google Drive（BYOC+Changes）、全局代理、`crypt` 加密；单向同步引擎（仅上传/仅下载） | 真机上可完成 WebDAV/OneDrive/GDrive 的授权建连、加密与非加密单向同步、断点恢复与基础限速 |
| **Phase 2：自研夸克网盘后端** | 第 5–6 周 | 洁净室实现 `internal/provider/quark`（列表缓存、Cookie `__puus` 自动续期、单遍 MD5+SHA1 三段式秒传/分片上传、Range 下载续传、限频与风控熔断） | 夸克大文件秒传与分片上传稳定，Cookie 自动刷新持久化生效，人为制造 401/429 能优雅暂停并续传 |
| **Phase 3：React + Semi Design 完整前端** | 第 7–8 周 | 5 大主界面、4 大网盘专属配置向导、WS 实时速度/进度、冲突处理中心、传输历史检索、`@trimjs/web-app` 目录授权、脱敏诊断包导出 | 所有配置与排错闭环均可在 fnOS 桌面窗口内完成，无需碰命令行 |
| **Phase 4：双向三树引擎与随机化测试** | 第 9–10 周 | 完善双向 Diff、改名/移动追踪、冲突命名、大量删除熔断、fsnotify 防抖与回声抑制；跑通 4 种画像 10,000+ 种子随机化模型测试 | 随机化测试 10,000 种子 0 失败；4 条核心不变量全绿 |
| **Phase 5：真机压测与开源发布** | 第 11–12 周 | x86 + arm64 十万文件压测与内存调优；完善开源文档（README、Google Drive BYOC 图文教程、夸克风险说明、rclone crypt 解密教程）；发布 `v0.1.0` | `v0.1.0` 开源发版（单向同步默认开放，双向同步带 Beta 开关）；社区公测稳定后发 `v0.2.0` 正式默认开启双向同步 |
