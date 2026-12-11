# rclone crypt 独立解密恢复指南（零厂商锁定）

`opensync` 的客户端加密直接基于开源 `rclone/backend/crypt` 实现，**100% 遵循标准 `rclone crypt` 加密格式，无任何私有魔改或厂商锁定**。

即使未来卸载 `opensync`、NAS 硬件损坏或更换操作系统，只要你妥善保管了自己设置的 **加密密码（`password`）** 和 **盐值密码（`password2`，如已配置）**，随时都可以在任意 Linux / macOS / Windows 电脑上使用官方开源 `rclone` CLI 独立列出、校验并完整解密恢复全部云端文件。

> [!TIP]
> 最省事的方式是在 OpenSync 中直接**导出 rclone 配置**：进入 **网盘管理 → 选择加密连接 → 连接设置 → 「查看 rclone 解密指南」→「导出 rclone 配置」**，再次输入 fnOS 管理员密码后，即可得到已填好 `password` / `password2`（rclone obscure 格式）、`filename_encryption`、`directory_name_encryption`、各同步任务远端目录以及客户端压缩层的完整 `rclone.conf` 片段。详见下文「一键导出 rclone 配置」一节。

---

## 一键导出 rclone 配置（推荐）

导出接口为 `POST /api/v1/remotes/{id}/crypt-export`，界面入口见上方提示。导出规则：

- **需要二次验证**：必须再次输入当前登录 fnOS 的管理员账号密码（由系统 `unix_chkpwd` 校验）。连续输错 5 次会锁定 1 分钟。
- **按同步任务生成**：该连接下每个同步任务对应一个 `opensync-xxxxxx-taskN` 远端，`remote =` 已精确指向任务的远端目录；S3 自动加上 Bucket 前缀，Azure Blob 自动加上 Container 前缀。连接下还没有任务时，会生成一个指向网盘根目录的模板，需要手动改成实际目录。
- **自动叠加压缩层**：任务开启了客户端压缩时，会额外生成 `type = compress` 段，并把加密段改名为 `…-crypt`。**始终使用不带 `-crypt` 后缀的那个远端名**访问明文。
- **不导出网盘账号凭证**：WebDAV / SFTP / SMB 密码、S3 Secret、Azure Key / SAS / Connection String、Box JWT / OAuth Token、Seafile Auth Token / Library Key 等不会写入导出内容。文件中以注释给出需要补全的项（例如 `pass = <用 rclone obscure 生成的 WebDAV 密码>`），请自行补全。
- **两种模式**：
  - **在线直连**（`remote`）：底层段为官方 rclone 原生驱动（WebDAV、SFTP、SMB、S3、Azure Blob、Box、Seafile、OneDrive、Google Drive、Dropbox、MEGA、pCloud、iCloud Drive），补全凭证后可直接在线列举、下载或挂载。
  - **离线解密**（`local`）：底层段为 `type = local`，指向当前目录下的 `./opensync-encrypted/`。先用网盘客户端或网页把加密目录**按原路径**下载到 `./opensync-encrypted/` 下（例如任务远端目录为 `/NAS-Sync/Photos`，下载后应为 `./opensync-encrypted/NAS-Sync/Photos/…`），再在 `opensync-encrypted` 的上级目录运行 rclone。夸克、UC、123、天翼、115、阿里云盘、百度网盘等官方 rclone 未内置的网盘只能使用此模式。

> [!WARNING]
> `rclone obscure` 只是可逆的混淆，**不是加密**。任何拿到导出文件的人都能还原出加密密码与盐值。请像对待密码本身一样保管导出的 `rclone.conf`，用完后可删除。

导出后的使用示例（离线模式）：

```bash
# 1. 保存导出内容
mkdir -p ~/opensync-restore && cd ~/opensync-restore
# 把导出的内容粘贴进 rclone.conf，或在界面中点击「下载」

# 2. 把云端加密目录按原路径下载到 ./opensync-encrypted/ 下

# 3. 列出、解密恢复（远端名以导出内容为准）
rclone --config ./rclone.conf lsf -R opensync-abc123-task1:
rclone --config ./rclone.conf copy opensync-abc123-task1: ./decrypted/ --progress
```

---

## 加密原理与元数据说明

- **加密算法**：每个文件采用标准 `rclone crypt` 布局——32 字节文件头（魔数 `RCLONE\x00\x00` + 24 字节随机 Nonce）+ 每 64 KiB 分块使用 NaCl SecretBox（XSalsa20 流加密 + Poly1305 16 字节认证标签 MAC）。因此云端密文体积略大于本地明文（0 字节文件加密后为 32 字节）。
- **文件名加密**：默认 `filename_encryption = standard`、`directory_name_encryption = true`（EME-AES 加密后转 Base32）；也可在添加网盘时选用 `obfuscate` 或 `off`。
- **同步引擎兼容性**：`opensync` 的 `tree_baseline` 会**分别记录本地明文元数据（大小/mtime/哈希）与远端密文元数据（密文大小/mtime/ETag）**，两端独立比对，确保明文未变时不会触发无意义的重复加密上传。

---

## 第一步：安装官方开源 `rclone`

在任意电脑上安装官方 [rclone](https://rclone.org/downloads/)：

```bash
# macOS (Homebrew)
brew install rclone

# Linux (官方安装脚本)
curl https://rclone.org/install.sh | sudo bash

# Windows (winget)
winget install Rclone.Rclone
```

查看当前系统 `rclone.conf` 配置文件路径：

```bash
rclone config file
# 典型路径：
# - Linux / macOS: ~/.config/rclone/rclone.conf
# - Windows:       %APPDATA%\rclone\rclone.conf
```

---

## 第二步：使用 `rclone obscure` 生成配置密文

`rclone.conf` 中的 `password`（加密主密码）与 `password2`（盐值密码）不能直接填明文，必须先通过 `rclone obscure` 混淆编码：

```bash
# 1. 对加密主密码执行 obscure（建议使用单引号避免 Shell 解析 $ ! 等特殊字符）
rclone obscure '你的加密主密码'

# 2. 如果你在 opensync 中填写了盐值（password2），对盐值同样执行 obscure
rclone obscure '你的盐值密码'

# 若密码含单引号或不想留在终端历史中，可从标准输入交互读取：
rclone obscure -
```

将输出的两段字符串分别记为 `<OBSCURED_PASSWORD>` 和 `<OBSCURED_PASSWORD2>`。

> [!IMPORTANT]
> 如果你在 `opensync` 中**没有填写盐值（`password2` 留空）**，那么在 `rclone.conf` 中**不要写 `password2` 这一行**（填写错误或多余的 `password2` 会导致解密失败）。

---

## 第三步：编写 `rclone.conf`（多云盘存储驱动示例）

打开 `rclone config file` 显示的配置文件，先配置底层存储段 `[myremote]`，再追加加密包装段 `[myremote-crypt]`：

- **支持官方 `rclone` CLI 在线直连解密**：**WebDAV、OneDrive、Google Drive、SFTP、SMB、S3、Azure Blob、Box、Seafile**，官方上游 `rclone` 原生内置对应驱动，可直接流式列举与解密恢复。
- **离线本地解密 / WebDAV 桥接解密**：**夸克网盘、UC 网盘、123 云盘、天翼云盘、115 网盘、阿里云盘、百度网盘、城通网盘**，官方上游 `rclone` 暂未内置对应驱动，可通过网盘客户端或网页将加密目录下载到本地后使用 `rclone` 的 `local` 后端离线解密，或通过支持对应网盘的 WebDAV 桥接在线解密。

> **注意 `remote =` 路径对齐**：`opensync` 在同步任务级别将 `crypt` 挂载于任务指定的 `remote_path`（例如 `/NAS-Sync/Photos`）。因此下方 `[myremote-crypt]` 中的 `remote` 必须精确指向**该同步任务对应的远端目录**，不能多一层也不能少一层。

### 示例 A：WebDAV（Nextcloud / OwnCloud / OpenList / 坚果云）

坚果云使用第三方应用密码。官方 rclone 的通用 WebDAV 配置只读取坚果云目录的第一页，每页最多 750 项。恢复超过此上限的单层目录时，请先用坚果云客户端同步完整的加密目录，再按本文的本地解密方式恢复。

```ini
[myremote]
type = webdav
url = https://dav.example.com/remote.php/dav/files/alice/
# vendor 可选：nextcloud | owncloud | other（OpenList / 坚果云 / 标准 WebDAV 填 other）
vendor = nextcloud
user = alice
# 用 `rclone obscure '你的WebDAV密码'` 生成
pass = <OBSCURED_WEBDAV_PASS>

[myremote-crypt]
type = crypt
remote = myremote:NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

### 示例 B：OneDrive（国际版 / 世纪互联）

先在终端运行 `rclone authorize "onedrive"`（或用 `rclone config` 交互创建 `[myremote]`）获取 `token` JSON 与 `drive_id`：

```ini
[myremote]
type = onedrive
# 国际版填 global，中国世纪互联版填 cn
region = global
drive_type = personal
drive_id = <你的 drive_id，可通过 rclone config 自动探测>
token = {"access_token":"...","token_type":"Bearer","refresh_token":"...","expiry":"..."}

[myremote-crypt]
type = crypt
remote = myremote:NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

### 示例 C：Google Drive

先在终端运行 `rclone authorize "drive"`（若使用 BYOC 凭证则运行 `rclone authorize "drive" "<client_id>" "<client_secret>"`）：

```ini
[myremote]
type = drive
scope = drive
# 如使用个人 BYOC 凭证可填以下两项（非必须但建议一致）
client_id = <可选：你的 GCP Client ID>
client_secret = <可选：你的 GCP Client Secret>
# 若同步目标位于共享云端硬盘，补充 team_drive = <Shared Drive ID>
token = {"access_token":"...","token_type":"Bearer","refresh_token":"...","expiry":"..."}

[myremote-crypt]
type = crypt
remote = myremote:NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

### 示例 D：夸克 / UC / 123 / 天翼 / 115 / 阿里云盘 / 百度网盘（离线本地解密 / WebDAV 桥接解密）

由于官方上游 `rclone` 暂未内置上述网盘驱动，脱离 `opensync` 独立解密这些网盘上的密文有两种零锁定方案：

#### 方式 1：下载密文目录到本地后离线解密（最通用、永久有效）

1. 通过对应网盘的网页版或官方客户端，将远端加密同步目录（例如 `/NAS-Sync/Photos`）完整下载到电脑本地目录 `./encrypted/`。
2. 在 `rclone.conf` 中使用官方 `local` 后端包装该本地目录：

```ini
[mycloud-local]
type = local

[myremote-crypt]
type = crypt
remote = mycloud-local:./encrypted
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

#### 方式 2：通过 OpenList / AList 的 WebDAV 在线直连解密

如果你在本地运行了 OpenList / AList 并挂载了上述网盘，可直接参考 **示例 A（WebDAV）** 将 `url` 指向 `http://<ip>:5244/dav/<对应挂载目录>`，`vendor = other`，再套上 `[myremote-crypt]` 即可直接在线流式解密。

### 示例 E：SFTP（官方 `rclone` 原生直连解密）

官方 `rclone` 原生支持 SFTP，可按你的认证方式选择密码或私钥文件：

```ini
[myremote]
type = sftp
host = 192.168.1.10
port = 22
user = alice
# 方式 1：密码认证（用 `rclone obscure '你的SSH密码'` 生成）
pass = <OBSCURED_SSH_PASS>
# 方式 2：私钥认证（如使用私钥，可去掉 pass 并改填以下项）
# key_file = ~/.ssh/id_ed25519
# key_file_pass = <可选：私钥口令的 rclone obscure 密文>
# 可选：指定服务器主机公钥（TOFU 防 MITM）
# host_keys = ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI...

[myremote-crypt]
type = crypt
remote = myremote:/data/NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

### 示例 F：SMB（局域网 NAS / Windows 共享，官方 `rclone` 原生直连解密）

> **注意路径包含共享名**：官方 `rclone` 的 SMB 远端路径第一段必须是**共享文件夹名**（如 `Public`），其后拼接任务子路径。

```ini
[myremote]
type = smb
host = 192.168.1.20
port = 445
user = alice
# 用 `rclone obscure '你的SMB密码'` 生成
pass = <OBSCURED_SMB_PASS>
domain = WORKGROUP

[myremote-crypt]
type = crypt
remote = myremote:Public/NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

### 示例 G：S3 对象存储（AWS S3 / Cloudflare R2 / MinIO / 阿里云 OSS / 腾讯云 COS / B2）

> **注意路径包含 Bucket 名**：在 `opensync` 中 `bucket` 配置在网盘连接里；而在官方 `rclone` 的 `s3` 驱动中，Bucket 名需要作为 `[myremote-crypt]` 的 `remote` 第一级路径（即 `myremote:<你的Bucket名>/<任务的remote_path>`）。

```ini
[myremote]
type = s3
# 可选：AWS | Cloudflare | Minio | Alibaba | TencentCOS | Other 等
provider = Other
access_key_id = <你的 Access Key ID>
secret_access_key = <你的 Secret Access Key>
region = us-east-1
# AWS S3 可留空 endpoint；R2 / MinIO / OSS / COS / B2 填入对应 Endpoint
endpoint = https://s3.example.com
# 如为 MinIO 或需要 Path-Style 访问，取消下一行注释：
# force_path_style = true

[myremote-crypt]
type = crypt
remote = myremote:my-backup-bucket/NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>
```

---

## 叠加客户端压缩（compress）时的配置

如果同步任务开启了**客户端压缩**，OpenSync 的写入顺序是「先压缩、再加密」：明文 → `compress`（gzip / zstd）→ `crypt` → 网盘。因此恢复时需要在 `crypt` 段**外面**再套一层 `compress` 段，从最外层的 `compress` 远端读取：

```ini
[myremote]
type = webdav
# ……底层存储段同上……

# 内层：解密（remote 指向同步任务的远端目录）
[myremote-crypt]
type = crypt
remote = myremote:NAS-Sync/Photos
filename_encryption = standard
directory_name_encryption = true
password = <OBSCURED_PASSWORD>
password2 = <OBSCURED_PASSWORD2>

# 外层：解压（remote 指向上面的加密段）
[myremote-plain]
type = compress
remote = myremote-crypt:
# 与任务设置一致：gzip 或 zstd
mode = gzip
# gzip 默认 -1，zstd 默认 2；只影响新写入的文件，读取时不需要完全一致
level = -1
```

然后对 `myremote-plain:` 执行 `rclone ls` / `rclone copy` / `rclone mount` 即可得到原始文件。

注意事项：

- **zstd 模式需要 rclone v1.72.0 及以上版本**；gzip 模式从 v1.54 起即可使用。
- 压缩层在加密层内部，`crypt` 解出的文件名形如 `photo.jpg.AAAAAAABLmE.gz` / `.zst`，另带一个同名 `.json` 元数据文件。不要直接对 `myremote-crypt:` 做 `copy`，否则得到的是压缩包加元数据，而不是原始文件。
- 同一连接下，有的任务压缩、有的不压缩，需要为每个任务分别配置；导出功能会自动处理这一点。

---

## `filename_encryption` 模式对照表

请确保 `rclone.conf` 中的 `filename_encryption` 和 `directory_name_encryption` 与创建网盘时的设置完全一致：

| `filename_encryption` 值 | 含义 | `directory_name_encryption` | 适用场景 |
| --- | --- | --- | --- |
| **`standard`**（默认推荐） | 标准 EME-AES 文件名加密（密文文件名呈随机小写字母+数字） | `true`（目录名同步加密） | 隐私保护最强；大多数网盘首选 |
| **`obfuscate`** | 轻度字符移位混淆，长度几乎不膨胀 | `true` | 存在超长中文路径、担心触发网盘路径长度上限时 |
| **`off`** | **仅加密文件内容**，文件名与目录名保持明文（密文文件会带 `.bin` 后缀） | `false`（设为 `off` 时目录名自动不加密） | 希望在网盘网页端直接浏览目录结构但保护文件内容时 |

---

## 第四步：验证、列举与完整解密恢复命令

配置好 `rclone.conf` 后，在终端执行以下命令验证并恢复文件：

```bash
# 1. 列出解密后的顶层目录（最快验证密码、盐值与路径是否正确）
rclone lsd myremote-crypt:/

# 2. 递归列出全部解密后的明文文件路径与明文大小
rclone ls myremote-crypt:/

# 3. 列出详细信息（含修改时间与明文大小）
rclone lsl myremote-crypt:/

# 4. 将加密文件完整解密并恢复到本地 ./decrypted/ 目录（带实时进度与 4 并发）
rclone copy myremote-crypt:/ ./decrypted/ --progress --transfers 4

# 5. 使用 cryptcheck 验证本地明文与云端密文的加密完整性（逐文件核对随机 Nonce 与内容一致）
rclone cryptcheck ./decrypted/ myremote-crypt:/

# 6. （可选）查询单个云端密文文件名对应的原始明文路径
rclone cryptdecode myremote-crypt: <云端密文路径>

# 7. （可选）以只读磁盘方式临时挂载浏览解密文件（需安装 FUSE / WinFsp）
rclone mount myremote-crypt:/ /mnt/decrypted --read-only
```

---

## 常见问题排查

1. **`rclone ls myremote-crypt:/` 输出为空，或提示 `Skipping undecryptable file name`**
   - 检查 `[myremote-crypt]` 的 `remote =` 路径是否指向了正确的同步任务根目录（注意 S3 须包含 `<bucket>/` 前缀、Azure Blob 须包含 `<container>/` 前缀、SMB 须包含 `<share>/` 前缀，且避免拼错大小写）。
   - 检查 `filename_encryption` 是否与在 `opensync` 中选择的一致（`standard` / `obfuscate` / `off`）。
   - 核对 `password` 与 `password2` 是否都经过了 `rclone obscure` 编码，且明文不含多余空格或换行符。
2. **文件能列出明文名字，但复制下载时报 `failed to authenticate decrypted block - bad password?`**
   - 说明加密主密码（`password`）或盐值（`password2`）不匹配；请核对是否遗漏了盐值，或检查原始备份口令是否存在大小写 / 特殊字符差异。
3. **忘记加密密码怎么办？**
   - `rclone crypt` 属于强端到端客户端加密（NaCl SecretBox + Scrypt 密钥派生），**没有任何后门或找回机制**。请务必在开启加密时将密码与盐值双份离线备份（例如密码管理器 + 纸质妥善保存）。
