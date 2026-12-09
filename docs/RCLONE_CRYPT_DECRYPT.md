# rclone crypt 独立解密恢复指南（零厂商锁定）

`opensync` 的客户端加密直接基于开源 `rclone/backend/crypt` 实现，**100% 遵循标准 `rclone crypt` 加密格式，无任何私有魔改或厂商锁定**。

即使未来卸载 `opensync`、NAS 硬件损坏或更换操作系统，只要你妥善保管了自己设置的 **加密密码（`password`）** 和 **盐值密码（`password2`，如已配置）**，随时都可以在任意 Linux / macOS / Windows 电脑上使用官方开源 `rclone` CLI 独立列出、校验并完整解密恢复全部云端文件。

> [!TIP]
> 在 `opensync` 界面中，任意开启了客户端加密的网盘卡片上都有一个 **「解密指南」** 按钮（**网盘管理 → 点击「解密指南」**），会自动根据该网盘的底层驱动、`filename_encryption`、`directory_name_encryption` 与是否启用盐值生成定制化的 `rclone.conf` 模板和一键复制命令。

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

- **支持官方 `rclone` CLI 在线直连解密（6 种）**：**WebDAV、OneDrive、Google Drive、SFTP、SMB、S3 对象存储**，官方上游 `rclone` 原生内置对应驱动，可直接流式列举与解密恢复。
- **离线本地解密 / WebDAV 桥接解密（7 种）**：**夸克网盘、UC 网盘、123 云盘、天翼云盘、115 网盘、阿里云盘、百度网盘**，官方上游 `rclone` 暂未内置对应驱动，可通过网盘客户端或网页将加密目录下载到本地后使用 `rclone` 的 `local` 后端离线解密（永久有效、零锁定），或通过 OpenList / AList 的 WebDAV 桥接在线解密。

> **注意 `remote =` 路径对齐**：`opensync` 在同步任务级别将 `crypt` 挂载于任务指定的 `remote_path`（例如 `/NAS-Sync/Photos`）。因此下方 `[myremote-crypt]` 中的 `remote` 必须精确指向**该同步任务对应的远端目录**，不能多一层也不能少一层。

### 示例 A：WebDAV（Nextcloud / OwnCloud / OpenList / 坚果云）

坚果云使用第三方应用密码。OpenSync 的坚果云预设支持 WebDAV 目录续页。使用下列通用 rclone CLI 配置恢复大型目录时，请通过坚果云客户端下载完整的加密目录，再用本文的本地解密方式检查和恢复。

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
   - 检查 `[myremote-crypt]` 的 `remote =` 路径是否指向了正确的同步任务根目录（注意 S3 须包含 `<bucket>/` 前缀、SMB 须包含 `<share>/` 前缀，且避免拼错大小写）。
   - 检查 `filename_encryption` 是否与在 `opensync` 中选择的一致（`standard` / `obfuscate` / `off`）。
   - 核对 `password` 与 `password2` 是否都经过了 `rclone obscure` 编码，且明文不含多余空格或换行符。
2. **文件能列出明文名字，但复制下载时报 `failed to authenticate decrypted block - bad password?`**
   - 说明加密主密码（`password`）或盐值（`password2`）不匹配；请核对是否遗漏了盐值，或检查原始备份口令是否存在大小写 / 特殊字符差异。
3. **忘记加密密码怎么办？**
   - `rclone crypt` 属于强端到端客户端加密（NaCl SecretBox + Scrypt 密钥派生），**没有任何后门或找回机制**。请务必在开启加密时将密码与盐值双份离线备份（例如密码管理器 + 纸质妥善保存）。
