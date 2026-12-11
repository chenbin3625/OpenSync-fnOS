# 大文件块级增量同步调研

> 状态：调研结论，2026-12-10。需求编号 GAP-17（P2），来源于 OpenSync 与群晖 Cloud Sync 的对比审查。
> 本文不改业务代码。代码行号基于 `origin/main` 的 `7bd86bbd`。

## 1. 结论

**建议不立项。** 原因如下：

1. OpenSync 支持的 25 个驱动里，只有 S3、SFTP、SMB 和少数 WebDAV 服务端在协议层有"只传改动部分"的能力。OneDrive、Google Drive、Dropbox 和全部国内网盘的公开或逆向接口都只能整文件上传。"秒传"按整文件哈希命中，文件改了 1 字节就失效。
2. 开启 rclone crypt 后，任何后端都做不了块级增量。crypt 每次加密都用新的随机 nonce，整份密文都会变。如果为增量而复用 nonce，会破坏 XSalsa20 的安全性。如果改用私有格式，又违背了"100% 标准 rclone crypt 格式"的承诺。
3. 下载方向（远端改动拉回本地）在所有云盘上都做不了。原因是云盘不提供分块哈希，不把整个文件读一遍，就无法知道远端改了哪一段。
4. 剩下唯一安全可行的组合是"S3、不加密、上传方向"。这需要约 10–15 人日，还要先改动默认开启的版本历史抓取逻辑，否则省下的上行流量会被一次 1 GB 的下行抵消（见 §4.1）。
5. Cloud Sync 同样没有这个能力，不构成竞品差距。

建议的后续动作（都不属于本需求的开发范围）：

- 把"覆盖上传前整文件下载远端旧版本"作为独立问题评估（§4.1）。它对所有驱动都生效，在默认配置下让每次大文件覆盖上传的流量翻倍，比块级增量更值得优先处理。
- 实测一次百度网盘 `precreate` 返回的 `block_list` 是否真的会跳过未改动分片（§3.3）。如果会，现有代码已经能自动受益，无需开发。
- 把 S3 块级增量上传留在 P3 待办，触发条件是有用户反馈"S3 上的大文件（虚拟磁盘、VeraCrypt 容器、数据库文件）频繁小改动"。

## 2. 现状

### 2.1 传输路径

- 后端接口 `provider.Backend`（[backend.go:497-509](../internal/provider/backend.go)）只有两个数据方法：`Put(ctx, path, r, size, modTime)` 整流写入，`Open(ctx, path, offset)` 从某个偏移量读到文件末尾。没有按范围写入或服务端拼接的接口。
- 上传 `uploadFile` 把整个本地文件流交给 `backend.Put`（[executor.go:1865](../internal/engine/executor.go)），同时用 tee 在流上计算本地哈希。
- 下载 `downloadFileAtomic` 先写临时文件再原子 rename（[executor.go:1989](../internal/engine/executor.go)）。`offset` 只用于断点续传（[executor.go:2048](../internal/engine/executor.go)），不用于增量。
- 断点续传状态在加密和压缩任务上是禁用的（[executor.go:1857](../internal/engine/executor.go)）。

### 2.2 baseline 与哈希模型

`BaselineEntry`（[types.go:104-125](../internal/engine/types.go)）每个文件只记录一组整文件元数据：本地明文的大小、mtime、dev/ino、整文件哈希；远端的大小（加密时为密文大小）、mtime、整文件哈希和 ETag。数据库里没有任何分块级信息。

### 2.3 版本历史会额外下载一份远端文件

版本历史默认开启（[config.go:125](../internal/config/config.go)）。覆盖上传前，只要远端已有同名文件，执行器就会调用 `captureRemoteVersion`（[executor.go:1844-1849](../internal/engine/executor.go)）。`CaptureRemotePath` 用 `backend.Open(ctx, path, 0)` 把远端旧文件整份下载到本地归档（[version_manager.go:265](../internal/api/version_manager.go)）。

因此在默认配置下，修改一个 1 GB 文件并上传，实际产生约 1 GB 下行和 1 GB 上行。下载方向的版本抓取只是本地磁盘复制，不走网络。

## 3. 各云盘的可行性

### 3.1 块级增量需要哪些条件

要做到"只传改动的部分"，必须同时满足两个条件：

- **上传方向**：服务端能把一个新对象的一部分写成"沿用旧对象的某段字节"，也就是服务端拼接或原地写入；或者服务端能按分块去重。
- **下载方向**：客户端不读完整个远端文件，就能知道哪一段变了。这要求服务端暴露分块哈希。远端支持 Range GET 只解决"能读一段"，解决不了"该读哪一段"。

客户端可以把上次同步内容的分块签名保存在本地，用来判断本地哪些块变了。这一步只需要本地磁盘 I/O，不受云盘限制。所以真正的瓶颈是服务端的能力。

### 3.2 可行性总表

"上传增量"和"下载增量"两列只针对**不加密、不压缩**的任务。开启 crypt 或 compress 后所有行都不可行，见 §4.2。

| 驱动 | 相关服务端能力 | 上传增量 | 下载增量 | 主要限制 |
| --- | --- | --- | --- | --- |
| S3 / 兼容存储 | `UploadPartCopy` + `x-amz-copy-source-range` | **可行** | 基本不可行 | 非末尾分片 ≥ 5 MiB（AWS），最多 10000 片；并发写保护依赖 `x-amz-copy-source-if-match`，R2 不支持；各兼容实现需逐一验证 |
| SFTP | 协议支持按偏移写入（`WriteAt`） | 技术可行，不推荐 | 不可行 | rclone 的 `OpenWriterAt` 会 `O_TRUNC` 截断文件，需绕开 rclone 自己实现；原地写不是原子操作，中途失败会损坏远端文件 |
| SMB | 协议支持按偏移写入 | 技术可行，不推荐 | 不可行 | 同 SFTP（rclone 同样 `O_TRUNC`）；rclone smb 没有服务端复制，无法先复制再修补 |
| WebDAV | 部分服务端支持 Partial PUT 或 PATCH | 仅少数服务端 | 不可行 | 只有 Apache mod_dav（`PUT` + `Content-Range`）和带 PartialUpdate 插件的 SabreDAV（`PATCH` + `X-Update-Range`）支持；Nextcloud、坚果云、Alist 等均不支持或未见文档；不支持的服务端可能忽略 `Content-Range`，直接造成数据损坏 |
| OneDrive | `createUploadSession` | 不可行 | 不可行 | 会话把字节写入临时存储，所有字节上传完才生成新文件，不能引用旧文件内容；分片必须顺序上传；只提供整文件 QuickXorHash |
| Google Drive | `files.update` 上传媒体 | 不可行 | 不可行 | 内容更新就是整份替换；resumable 只用于续传同一次上传；只提供整文件 MD5 |
| Dropbox | `upload_session` | 不可行 | 不可行 | 桌面客户端有 4 MiB 块级同步，但公开 API 没有开放；`content_hash` 由块哈希合成，API 只返回合成后的最终值 |
| pCloud | 曾有 `file_open`/`file_pwrite` | 不可行 | 不可行 | rclone 注释记录该接口已被 pCloud 关闭，返回 2003 Access denied |
| MEGA、iCloud Drive | — | 不可行 | 不可行 | MEGA 协议自带端到端加密；iCloud 只能整文件上传 |
| 华为云盘 | resumable 上传（`Content-Range`） | 不可行 | 不可行 | Range 只用于同一会话内续传，每次都是新会话 |
| 百度网盘 | `precreate` 携带每片 MD5 的 `block_list`，响应返回待传分片序号 | **待实测** | 不可行 | 官方文档描述响应的 `block_list` 是"需要上传的分片"，但社区实现普遍观察到总是返回全部分片；分片 4/16/32 MiB，取决于会员等级 |
| 阿里云盘 | `pre_hash` + `content_hash`（SHA1）+ `proof_code` 秒传；分片直传 OSS 预签名 URL | 不可行 | 不可行 | 秒传按整文件 SHA1 匹配；预签名 URL 只能 PUT 本次上传的分片，不能做 `UploadPartCopy` |
| 115 | SHA1 秒传 + 二次范围校验；STS 凭证直传 OSS | 不可行 | 不可行 | STS 凭证只指向本次的上传对象，旧文件在网盘自己的去重存储里，对客户端不可寻址 |
| 夸克 / UC | `update/hash` 秒传 + OSS 分片 | 不可行 | 不可行 | 同 115 |
| 123 云盘 | `etag`（MD5）+ `reuse` 秒传 + 分片 | 不可行 | 不可行 | 秒传按整文件 MD5 匹配 |
| 天翼云盘 | `fileMd5` + `sliceMd5` 秒传 + 分片 | 不可行 | 不可行 | `sliceMd5` 是"各分片 MD5 再做一次 MD5"，只用于整文件匹配 |
| 移动云盘 | SHA-256 秒传 + 分片 | 不可行 | 不可行 | 秒传按整文件 SHA-256 匹配 |
| PikPak / 迅雷 | GCID 秒传（分块 SHA1 树）+ OSS/S3 分片 | 不可行 | 不可行 | GCID 由块哈希构成，但服务端只按最终 GCID 匹配 |
| 光鸭、城通、WPS、联通沃盘 | 整文件哈希秒传或无秒传 + 分片 | 不可行 | 不可行 | 没有引用旧内容的接口 |

"秒传"只在目标内容已经整体存在于服务端时有用，比如重命名、复制、回滚到旧版本、多人上传同一个文件。文件被修改后，整文件哈希已经变了，秒传不会命中。

### 3.3 百度网盘需要实测的一点

[`baidupan/upload.go`](../internal/provider/baidupan/upload.go) 已经按每片 MD5 发送 `block_list`，并用 `resolvePendingParts` 只上传服务端返回的分片序号，没有返回的分片直接标记为已完成。如果百度服务端确实按分片 MD5 去重，那么修改 1 MiB 只需重传 1–2 个分片，现有代码已经自动受益。网上资料说法不一，也没有官方证据，建议实测：上传 1 GB 文件，改 1 MiB 后再上传，看 `precreate` 返回的 `block_list` 长度。这只需要观察，不需要开发，约 0.5 人日。

### 3.4 S3 方案的细节

S3 的 `UploadPartCopy` 可以把旧对象的某个字节范围复制成新分片上传的一片，数据不经过客户端。块级增量上传的流程如下：

1. 上次同步时，按 S3 分片大小（默认 8 MiB，[s3/types.go:26](../internal/provider/s3/types.go)）保存本地内容的分片签名。
2. 本次上传前，重新计算本地文件的分片签名并和上次比较，标出改动的分片。
3. `CreateMultipartUpload`。未改动的分片用 `UploadPartCopy` 从旧对象复制，并带 `x-amz-copy-source-if-match: <baseline ETag>`；改动的分片用 `UploadPart` 上传。
4. `CompleteMultipartUpload`。AWS 在 2024-11 起支持在这一步带 `If-Match`，可以防止覆盖期间被别人改过的对象。

限制：

- AWS 要求除末尾外每片 5 MiB–5 GiB；阿里云 OSS 要求每片大于 100 KB；腾讯云 COS 要求 1 MB–5 GB。
- Cloudflare R2 支持 `UploadPartCopy` 和 `x-amz-copy-source-range`，但不支持 `x-amz-copy-source-if-match`。在 R2 上，扫描之后远端被改动时，可能把新旧内容拼在一起，因此必须退回整文件上传，或者只在 `upload_only` 模式下开放。
- MinIO、B2、Wasabi 等兼容实现的支持情况要逐一验证，不支持时回退到整文件上传。
- 如果改动是"在中间插入"而不是"原地覆盖"，固定分片之后的所有分片都会错位。要处理这种情况，需要内容定义分块（CDC）加任意范围复制，复杂度会明显上升。

下载方向：S3 multipart 对象的 ETag 是 `md5(各片 md5)-片数`，不是内容哈希（[s3/types.go:185](../internal/provider/s3/types.go) 也因此对它返回 `HashNone`）。只有上传时带了附加校验和（`x-amz-checksum-*`）的对象，才能用 `GetObjectAttributes` 的 `ObjectParts` 拿到每片的校验和。这要求远端修改方也用同样的分片边界和校验和上传，实际上只有 OpenSync 自己上传的对象满足，所以下载方向基本不可行。

## 4. 成本、收益与对现有模型的影响

### 4.1 版本历史抓取会抵消上传增量

§2.3 提到，覆盖上传前默认会把远端旧文件整份下载到本地归档。即使上传只传 8 MiB，这一步仍然要下载 1 GiB，块级增量在默认配置下几乎没有收益。要让增量有意义，还要做以下任一件事：

- 用服务端复制保存旧版本（S3 `CopyObject` 到版本前缀，或依赖 bucket 自带的版本控制）。这样版本归档的存放位置和恢复流程都要随之改变。
- 对大文件跳过远端版本抓取，或者让用户为大文件单独设置这个行为。

这个问题与块级增量无关，所有驱动都受影响：默认配置下，每次覆盖上传的网络流量都是文件大小的两倍。建议单独开需求评估。

### 4.2 加密（rclone crypt）场景：任何后端都不可行

OpenSync 的加密直接使用 rclone crypt（[RCLONE_CRYPT_DECRYPT.md](RCLONE_CRYPT_DECRYPT.md)），格式如下：

- 文件头 32 字节：8 字节魔数加 24 字节 nonce。nonce 在**每次加密时**从系统 CSPRNG 重新生成（[cipher.go:733](../third_party/rclone/backend/crypt/cipher.go)）。
- 正文按 64 KiB 明文分块，每块用 XSalsa20-Poly1305 加密，附加 16 字节认证标签。第 i 块使用的 nonce 是"文件 nonce + i"（[cipher.go:36-41](../third_party/rclone/backend/crypt/cipher.go)）。

因此：

1. 明文只改 1 字节，重新加密后新文件的 nonce 不同，**所有密文块都会变**。远端没有一段旧密文可以复用，即使是 S3 也帮不上忙。
2. 如果强行复用旧 nonce，只重新加密改动的块，那么第 i 块会用同一个密钥和同一个 nonce 加密两段不同的明文。XSalsa20 是流密码，同一 nonce 下两段密文异或就得到两段明文的异或，这是密码学上不可接受的错误。
3. 如果为每块单独生成随机 nonce，又成了私有格式，违背"100% 标准 rclone crypt 格式、零厂商锁定"的承诺，用户无法再用标准 rclone 解密。
4. crypt 不提供任何哈希（[crypt.go:580](../third_party/rclone/backend/crypt/crypt.go)），远端只能比较密文大小和 ETag。

压缩（rclone compress）同理：明文的任何修改都会改变其后全部压缩输出。

**结论**：加密或压缩任务只能整文件传输。1 GiB 明文的 crypt 密文为 1,073,741,824 + 32 + 16,384 × 16 = 1,074,003,968 字节，约多 256 KiB。

### 4.3 非加密场景的成本和收益

收益取决于三件事同时成立：文件很大、只是局部原地修改、后端是 S3。NAS 上常见的大文件中：

- 照片、视频、压缩包：写一次后基本不改，或者整份重写，没有收益。
- Office 文档：保存时整份重写 zip 容器，通常也不大，没有收益。
- 虚拟机磁盘、VeraCrypt 容器、SQLite 或其他数据库文件、PST、Lightroom 目录：会受益。但这些文件在使用中一直被打开，在这种状态下做同步本身就有一致性风险，通常更适合用快照或备份工具处理。

fnOS 用户主要使用国内网盘（百度、阿里、115、夸克、123 等），按 §3.2 都无法受益。

成本：

- 本地 I/O 不变。生成分块签名需要读一遍整个本地文件，现在上传时 tee 计算哈希也是读一遍。
- 每个文件需要额外存一份分块签名。8 MiB 分片、32 字节哈希时，1 GiB 文件约 4 KiB；如果用 64 KiB 小块，约 576 KiB。
- 请求数会增加：1 GiB / 8 MiB = 128 片，对应约 126 次 `UploadPartCopy` 请求。按请求计费的存储（AWS、OSS）会有少量费用。

### 4.4 对 baseline 和哈希校验模型的影响

- **新增分块签名表**：可以新建 `block_signatures(task_id, rel_path, block_size, algo, blocks BLOB, ...)` 一类的表。签名只有在以下条件都成立时才有效：baseline 的 `Size`、`LocalModTimeNs`、`LocalHash` 与签名生成时一致，且远端当前 ETag 等于 baseline 的 `RemoteETag`。任何一项不一致就作废，回退到整文件上传。签名还要随 baseline 一起处理移动、删除、`deleteBaselineSubtree` 等路径。
- **本地整文件哈希**：增量上传时，不再把整条流交给 `Put`，tee 算哈希的方式要改成单独读一遍文件。结果仍写入 `LocalHash`，模型不变。
- **远端哈希**：S3 multipart 对象的 ETag 本来就不是 MD5，现有代码已把它当作 `HashNone`（[s3/types.go:185](../internal/provider/s3/types.go)）。增量上传不会让远端校验能力变差，但也无法在完成后用 ETag 校验整文件内容。如果开启了 `StrictHashVerification`，要么在 `CreateMultipartUpload` 时要求 CRC64NVME FULL_OBJECT 校验和，要么上传后用 Range GET 抽查改动段。CRC64NVME 能否覆盖 `UploadPartCopy` 生成的分片，需要实测确认。
- **冲突检测**：增量上传是"旧对象 + 本地改动"拼接出来的。如果扫描之后远端被他人修改，拼出来的就是两份内容的混合。这比整文件覆盖更危险，所以必须依赖 `x-amz-copy-source-if-match` 和 `CompleteMultipartUpload` 的 `If-Match`。现有 `verifyRemoteVersion` 是"先检查再写"，两步之间有时间窗口，用在这里不够。
- **下载方向**：即使将来实现，也应保持"写临时文件、整文件哈希校验、原子 rename"的流程（[executor.go:1989](../internal/engine/executor.go)）。做法是先把本地旧文件复制到临时文件（可以用 reflink），再用 Range GET 修补改动段。哈希校验不需要改动。

## 5. 1 GB 文件修改 1 MB 的预计传输量

假设：文件 1 GiB（1024 MiB），在文件中间**原地覆盖**连续 1 MiB，文件长度不变。改动区域可能正好落在一个分块内，也可能跨两个分块，所以给出区间。表中只算文件数据，不算 API 元数据请求。

| 方案 | 适用后端 | 上行 | 下行 | 备注 |
| --- | --- | --- | --- | --- |
| 现状：整文件上传（版本历史开启，默认） | 所有远端已有该文件的驱动 | 1024 MiB | 1024 MiB | 下行来自 §2.3 的远端旧版本抓取 |
| 现状：整文件上传（版本历史关闭） | 所有 | 1024 MiB | 0 | |
| 现状：整文件下载 | 所有 | 0 | 1024 MiB | 本地版本抓取只是磁盘复制 |
| 秒传 | 国内网盘、PikPak 等 | 1024 MiB | 0 | 改动后整文件哈希变化，秒传不命中，等同整文件上传 |
| crypt 加密，任何方案 | 所有 | ≈1024.25 MiB | 同左（下载时） | 密文多 32 B 文件头和每 64 KiB 一个 16 B 标签；nonce 更换后全部密文都变 |
| S3 `UploadPartCopy`，8 MiB 分片（现有默认） | S3 / 兼容存储 | 8–16 MiB | 0 | 另有约 126 次服务端复制请求，数据不经客户端；前提是版本历史改为服务端复制或跳过 |
| S3 `UploadPartCopy`，5 MiB 分片（AWS 最小值） | S3 | 5–10 MiB | 0 | 1 GiB / 5 MiB ≈ 205 片 |
| 同上，但版本历史仍整份下载 | S3 | 8–16 MiB | 1024 MiB | 说明 §4.1 必须先处理 |
| 百度 `block_list` 分片去重（如果服务端支持，待实测） | 百度网盘 | 普通 4–8 / 会员 16–32 / 超级会员 32–64 MiB | 0 | 如果不支持则为 1024 MiB |
| SFTP、SMB 原地写，Apache WebDAV Partial PUT，SabreDAV PATCH | 少数自建服务 | ≈1 MiB（按 64 KiB 对齐为 1–1.06 MiB） | 0 | 非原子，失败会损坏远端；不推荐 |
| 下载增量（任何云盘） | 云盘不暴露分块哈希 | 0 | 1024 MiB | 无法定位改动段，只能整份下载 |
| 下载增量（只限 OpenSync 自己用 per-part 校验和上传的 S3 对象） | S3 | 0 | 8–16 MiB | 第三方修改的对象不满足条件；收益场景很窄 |
| 参考：rsync over SSH（服务端运行 rsync） | 不适用于云盘 | ≈1 MiB（改动数据） | ≈0.4–1.2 MiB（远端发来的块签名） | 签名按约 32 KiB 块、每块 12–36 B 估算；OpenSync 经 rclone 访问远端，服务端不能运行 rsync |
| 参考：Dropbox 桌面客户端 | 不对第三方开放 | 4–8 MiB | 4–8 MiB | 4 MiB 块级同步，只有官方客户端可用 |

如果改动是**插入或删除**（文件长度变化），固定边界的分块之后会全部错位：S3 方案要重传改动点之后的所有分片，平均约 512 MiB。要处理这种情况，需要内容定义分块（CDC）加任意范围复制，本文不建议。

## 6. 候选方案与工作量

人日按熟悉本仓库的一名开发者估算，包含单元测试、用 httptest 桩做故障注入，以及在一种真实兼容存储上做冒烟测试。

| 方案 | 范围 | 工作量 | 收益覆盖 | 建议 |
| --- | --- | --- | --- | --- |
| A. 百度 `block_list` 实测 | 只观察，不改代码 | 0.5 人日 | 百度用户；如果服务端支持则零开发即可受益 | **建议做** |
| B. 版本历史抓取优化 | 大文件跳过远端版本抓取或改为服务端复制，所有驱动适用 | 3–5 人日 | 所有开启版本历史的覆盖上传，下行减少 1 倍文件大小 | **建议单独立项评估**（不属于本需求） |
| C. S3 块级增量上传 | 不加密、不压缩、S3 驱动、上传方向；含分块签名表、`UploadPartCopy`、条件写、能力探测与回退，并依赖 B | 10–15 人日（不含 B） | 只限 S3 上原地修改的大文件 | 暂缓，列入 P3 |
| D. SFTP / SMB / WebDAV 原地写 | 绕开 rclone 自己实现，加服务端能力探测 | 8–12 人日 | 极少数自建服务 | 不建议：非原子，失败会损坏远端，与"安全优先"的设计相冲突 |
| E. 下载方向增量 | S3 per-part 校验和 + Range GET 修补 | 8–10 人日（在 C 之上） | 只限 OpenSync 自己上传的 S3 对象 | 不建议 |
| F. 加密下的块级增量 | 需要私有 crypt 格式 | 20 人日以上，并有兼容性和安全审计成本 | — | 不建议：破坏标准 rclone crypt 兼容承诺 |
| G. 改用私有分块存储格式（类似 restic/kopia） | 远端不再是可直接浏览的文件 | 数十人日 | — | 不建议：违背"远端是普通文件"的产品定位，属于备份工具的范畴 |

方案 C 的工作量拆分：

| 工作项 | 人日 |
| --- | --- |
| `Backend` 新增可选接口（如 `PartialUpdater`）及能力探测，不支持时自动回退 | 1.5 |
| 分块签名表的迁移、读写，以及随 baseline 的移动、删除、失效处理 | 2.5 |
| 执行器上传路径：签名比较、改动分片判定、本地整文件哈希改为独立计算 | 2 |
| S3 客户端：`UploadPartCopy`（带 `x-amz-copy-source-range` / `-if-match`）、`CompleteMultipartUpload` 的 `If-Match`、错误分类 | 2.5 |
| 断点续传状态扩展（记录哪些分片是复制的） | 1 |
| 测试：签名失效、并发修改 412、兼容实现不支持时回退、分片边界、末尾分片、文件长度变化 | 3 |
| 在 AWS、阿里云 OSS、MinIO、R2 上做兼容性冒烟 | 1.5 |
| 合计 | 约 14 |

## 7. 是否立项

**不立项。** 理由：

1. 收益只覆盖"S3 + 不加密 + 上传方向 + 原地修改的大文件"这一种组合。fnOS 用户的主力云盘（国内网盘、OneDrive、Google Drive）全部无法受益，加密任务也无法受益。
2. 实现这个组合需要约 14 人日，还要先处理版本历史抓取（3–5 人日）。它还新增了一类拼接式写入，在并发修改时比整文件覆盖更危险，对兼容存储的条件写支持也不一致。
3. Cloud Sync 也没有这个能力，没有竞品压力。

这个结论需要重新评估的触发条件：

- 有多个用户反馈 S3 上的大文件被频繁小幅修改；
- 或者某个主流国内网盘开放了服务端分片复制或分片去重接口（方案 A 的实测结果为"支持"时，百度会自动受益，无需立项）。

## 8. 参考资料

代码（本仓库，`7bd86bbd`）：

- [internal/engine/executor.go](../internal/engine/executor.go)：`uploadFile`（1787）、`downloadFileAtomic`（1989）、版本抓取调用（1844–1849）、续传条件（1857）
- [internal/provider/backend.go](../internal/provider/backend.go)：`Backend` 接口（497–509）、各驱动 `PreferredHash`（130–420）
- [internal/api/version_manager.go](../internal/api/version_manager.go)：`CaptureRemotePath` 整份下载远端旧版本（265）
- [internal/provider/s3/](../internal/provider/s3/)：分片默认 8 MiB、最多 10000 片、multipart ETag 视为 `HashNone`
- [internal/provider/baidupan/upload.go](../internal/provider/baidupan/upload.go)：`precreate` 的 `block_list` 与 `resolvePendingParts`
- [third_party/rclone/backend/crypt/cipher.go](../third_party/rclone/backend/crypt/cipher.go)：64 KiB 分块、每次加密随机 nonce
- [third_party/rclone/backend/sftp/writerat.go](../third_party/rclone/backend/sftp/writerat.go)、[smb/smb.go](../third_party/rclone/backend/smb/smb.go)：`OpenWriterAt` 以 `O_TRUNC` 打开
- [third_party/rclone/backend/pcloud/pcloud.go](../third_party/rclone/backend/pcloud/pcloud.go)：`OpenWriterAt` 因服务端返回 2003 被禁用
- [third_party/rclone/backend/webdav/webdav.go](../third_party/rclone/backend/webdav/webdav.go)：只把 Nextcloud 的 `PATCH` 用于重算哈希，不用于部分写入

外部资料：

- AWS S3 [UploadPartCopy](https://docs.aws.amazon.com/AmazonS3/latest/API/API_UploadPartCopy.html)、[分片上传限制](https://docs.aws.amazon.com/AmazonS3/latest/userguide/qfacts.html)、[GetObjectAttributes](https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetObjectAttributes.html)、[条件写入](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html)、[2024-11 If-Match 公告](https://aws.amazon.com/about-aws/whats-new/2024/11/amazon-s3-functionality-conditional-writes/)、[附加校验和](https://docs.aws.amazon.com/AmazonS3/latest/userguide/checking-object-integrity-upload.html)
- Cloudflare R2 [S3 API 兼容性](https://developers.cloudflare.com/r2/api/s3/api/)、[限制](https://developers.cloudflare.com/r2/platform/limits/)
- 阿里云 OSS [UploadPartCopy](https://help.aliyun.com/en/oss/developer-reference/uploadpartcopy)、[分片上传](https://help.aliyun.com/en/oss/user-guide/multipart-upload)；腾讯云 COS [Upload Part - Copy](https://intl.cloud.tencent.com/document/product/436/8287)
- Backblaze B2 [复制操作说明](https://www.backblaze.com/docs/cloud-storage-migrate-objects-to-the-enterprise-web-console)
- Microsoft Graph [driveItem: createUploadSession](https://learn.microsoft.com/en-us/graph/api/driveitem-createuploadsession?view=graph-rest-1.0)
- Google Drive [Manage uploads](https://developers.google.com/workspace/drive/api/guides/manage-uploads)、[files.update v3](https://developers.google.com/workspace/drive/api/reference/rest/v3/files/update)
- [RFC 9110 §14.5 Partial PUT](https://www.rfc-editor.org/rfc/rfc9110.html#section-14.5)、[IETF Byte Range PATCH 草案](https://www.ietf.org/archive/id/draft-ietf-httpapi-patch-byterange-04.html)
- [SabreDAV HTTP PATCH](https://sabre.io/dav/http-patch/)、[webdavfs DAV 服务端要求](https://github.com/miquels/webdavfs/blob/master/DAV-requirements.md)、[Nextcloud chunked upload](https://docs.nextcloud.com/server/stable/developer_manual/client_apis/WebDAV/chunking.html)、[Nextcloud #40968](https://github.com/nextcloud/server/issues/40968)
- [rclone crypt 文件格式](https://rclone.org/crypt/)、[rclone 论坛：rsync 式增量传输讨论](https://forum.rclone.org/t/delta-transfer-algorithm-rsync-style-possible/38922)
- 百度网盘开放平台[文档首页](https://pan.baidu.com/union/doc)（预上传章节）、[bypy-next 上传流程说明](https://github.com/Lucas-lyh/bypy-next/blob/master/README.md)
- librsync [签名大小公式](https://github.com/librsync/librsync/issues/257)
- Dropbox 块级同步：[Dropbox 论坛](https://www.dropboxforum.com/discussions/101001014/block-level-sync-for-veracrypt-not-working-post-83-4-152-update/372717/replies/372823)、[Stack Overflow：API 不支持差分上传](https://stackoverflow.com/questions/12758013/dropbox-differential-incremental-uploads-using-rest-api)

国内网盘（阿里云盘、115、夸克、123、天翼、移动、PikPak、迅雷等）的上传协议细节来自本仓库驱动实现（`internal/provider/<driver>/upload.go`），它们大多基于逆向或非公开接口，没有可引用的官方文档。
