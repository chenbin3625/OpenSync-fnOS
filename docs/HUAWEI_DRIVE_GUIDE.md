# 华为云空间接入指南

OpenSync 使用华为云空间的 Drive REST API，同步范围是华为账号云盘中的文件和目录。连接使用自有华为应用的 OAuth 凭据，OpenSync 会加密保存 Token，并在需要时自动刷新。

## 通过 WebUI 获取 OAuth Token（推荐）

1. 在 AppGallery Connect 创建 Web 应用，在项目的 API 管理中启用云盘服务，记录 OAuth Client ID 和 Client Secret，并将 `http://127.0.0.1:53682/` 加入应用的授权回调地址。
2. 在浏览器访问华为云空间并登录。第一次使用云盘时，按页面提示接受云盘服务协议。[华为云空间](https://cloud.huawei.com/)
3. 打开 OpenSync 的 **添加网盘 → 华为云空间**，在「华为网页授权」页签填写同一应用的 Client ID 和 Client Secret。
4. 点击「生成华为授权链接」，在浏览器完成登录和授权，再把跳转后的完整回调 URL 粘贴回 OpenSync 换取 Token。Token 会自动填入，无需手动拼接 JSON。

## 通过 rclone 导入（备用）

如果已有 rclone 生成的 Token，可在同一页面的「手动导入 Token」页签粘贴。运行 `rclone config` 新建临时连接并完成授权后，执行 `rclone config show huawei-authorize`，复制 `token =` 后的完整 JSON，确认包含 `refresh_token`。将这次授权用于 OpenSync 后，避免用临时 rclone 连接继续同步同一份 Token，以免两个程序同时刷新。

## 配置 OpenSync

在 **添加 → 华为云空间** 中完成网页授权后，根目录 ID 可选，留空即从账号云盘根目录开始浏览。如果只想先保存连接，可勾选「仅保存网盘连接，暂不创建同步任务」，随后再创建同步任务，并用连接的 **测试连接** 检查授权及目录访问。

使用 API 创建连接时，`driver` 为 `huaweidrive`，`config` 支持以下字段。

| 字段 | 值 |
| --- | --- |
| `client_id` | 已启用云盘服务的华为应用 OAuth Client ID |
| `client_secret` | 同一应用的原始 OAuth Client Secret |
| `token` | 包含 `refresh_token` 的 OAuth Token JSON 字符串。rclone 导出的 JSON 还包含 `access_token`、`token_type` 和 `expiry` |
| `root_folder_id` | 可选的华为目录 ID，默认 `root` |

OAuth 应用需要授予 `https://www.huawei.com/auth/drive` 的读写权限。令牌撤销、刷新失败或更改 Client ID / Client Secret 时，重新授权并替换 Token JSON。[rclone 授权范围](https://rclone.org/huaweidrive/#scopes)

## 同步行为

- 普通任务支持变更游标，过期游标、同步根目录变化、可能影响整棵子树的目录变更或超过 256 页的变更会触发全量扫描。
- 下载支持 Range。有远端 SHA-256 时，任务可以从保留的本地临时文件继续下载，并在完成后校验哈希。达到 20 MiB 的上传使用服务端指定的分片大小，普通任务可以在重试和进程重启后继续服务端仍保留的会话。
- 同步删除文件时，华为会校验文件版本，然后移入回收站。缺少文件版本、删除目录或删除带独立元数据的压缩文件时，条件删除会保留远端项目并报错。[华为 Files:update](https://developer.huawei.com/consumer/cn/doc/HMSCore-References/server-api-filesupdate-0000001050153639)
- 单文件上传上限为 50 GiB。华为记录服务端修改时间，上传使用文件大小与可用的 SHA-256 校验。华为对文件名字符和长度也有限制。[华为 Drive 后端说明](https://rclone.org/huaweidrive/#modification-times-and-hashes)
- 客户端加密使用 OpenSync 的 rclone crypt。加密任务使用目录扫描，大文件上传需要临时空间保存待传的密文。跨进程续传适用于普通任务。

本项目的自动化测试使用模拟服务验证协议行为。实际配置取决于华为账号、应用权限和所在地区的云盘服务可用性。[华为 Files:list](https://developer.huawei.com/consumer/cn/doc/HMSCore-References/server-api-fileslist-0000001050153649) · [华为 Files:resume](https://developer.huawei.com/consumer/cn/doc/HMSCore-References/server-api-filesresume-0000001050153643) · [华为 Files:update.patchresume](https://developer.huawei.com/consumer/cn/doc/HMSCore-References/server-api-filesupdatepatchresume-0000001050153641)
