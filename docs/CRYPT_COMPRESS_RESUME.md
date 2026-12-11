# 加密 / 压缩任务的断点续传调研与实现

日期：2026-12-11
范围：`internal/provider`（rclone 包装、原生分片后端）、`internal/engine`（传输执行器）、Web 任务/连接设置界面。

## 1. 结论摘要

| 场景 | 上传（跨进程重启） | 下载（Range 续传） |
| --- | --- | --- |
| 明文任务 | 原生分片后端已支持 | 支持 |
| rclone crypt 加密任务 | **有条件支持**：驱动具备原生分片续传时，使用本地密文 spool 续传；否则整文件重传 | **支持**（明文偏移） |
| rclone compress 压缩任务 | 不支持，中断后整文件重传 | **支持**（明文偏移） |
| crypt + compress | 不支持上传续传 | **支持** |

crypt 的关键结论：rclone crypt 的**密文块格式本身可以按块定位**，但 `Cipher.EncryptData` 每次都会生成新的随机文件 nonce，且没有公开 API 注入 nonce；同时 rclone 通用 `fs.Put` 不提供跨进程的分片会话持久化。因此“基于同一个密文流、从加密块边界直接续传”不能只靠现有公开 API 实现。

本次采用的可行路径是：**在本地物化一份完整的密文 spool**（nonce/头部随 spool 一起持久化），再把该 spool 作为可 seek 的字节流交给底层原生分片后端，并沿用其已有的 `UploadResumePath` 断点状态。这样跨重启后密文前缀逐字节不变，原生分片续传是安全的。代价是加密大文件上传会额外占用一份与密文等大的本地临时磁盘空间。

压缩（gzip/zstd）是流式格式并带独立元数据对象，写入端没有可随机定位的表示，故上传续传判定为不可行，仅通过界面提示恢复成本。

## 2. rclone crypt 分块格式

依据 `third_party/rclone/backend/crypt/cipher.go`：

- 文件头：`fileMagicSize` = 8 字节（`RCLONE\x00\x00`）+ `fileNonceSize` = 24 字节随机 nonce，共 `fileHeaderSize` = 32 字节。
- 数据块：每块明文 `blockDataSize` = 64 KiB；每块使用 NaCl secretbox（XSalsa20-Poly1305）加密，块头 `blockHeaderSize` = 16 字节认证开销。
- 每加密一块，nonce 自增一次。块边界是固定的。
- 密文大小：`EncryptedSize(size) = 32 + floor(size/65536)*(16+65536) + (size%65536 > 0 ? 16+size%65536 : 0)`。

因此，只要已知文件 nonce 且明文中对应块未变化，任意块区间都可以确定性地重新生成相同密文。rclone 的 `decrypter` 也支持按明文 offset 打开（`Object.Open` + `fs.RangeOption`），下载侧天然具备 Range 能力。

## 3. 上传续传可行性分析

### 3.1 纯“加密块边界”方案

理论上可持久化 32 字节文件头/24 字节 nonce，记录已完成密文块数，重启后从块 N 继续加密并上传。但落地存在两个硬性障碍：

1. `crypt.Cipher.EncryptData` 内部从 `crypto/rand` 生成 nonce，未提供注入入口；要复用 nonce 必须修改 vendored rclone（`third_party/rclone` 由 `scripts/regenerate-rclone.sh` 重新生成，直接改动会在下次再生成时丢失）。
2. rclone 通用后端（WebDAV、Drive、OneDrive、Dropbox、SFTP、SMB 等）的 `fs.Put` 不会把分片上传会话持久化到磁盘，重启后无法知道已提交的字节/分片。即使密文前缀可复现，也没有可续传的底层会话。

因此，按“加密块边界”直接接入通用 rclone 上传链路不可行（除非同时修改上游 crypt 与每个后端）。

### 3.2 实际采用方案：本地密文 spool + 原生分片续传

本项目为部分驱动实现了自定义 rclone 后端，它们最终委托给支持 `provider.UploadResumePathFromContext` 的原生分片客户端。这些客户端只要求上传源是**可 seek 的字节流**，并且上传内容在重启前后保持一致。

实现步骤（`internal/provider/rclone_crypt_resume.go`）：

1. 对 crypt-only（未叠加压缩）、且驱动具备原生分片续传的任务，当文件 ≥ 8 MiB 时，在 `upload_resume` 目录生成密文 spool：
   - 使用 `crypt.NewCipher(...).EncryptData(...)` 流式加密到临时文件，成功后原子 rename；
   - 同时写 sidecar 元数据（源文件 size、modtime、密文 size、crypt 配置探针）；
   - 随机 nonce 被写入 spool 头部，天然持久化。
2. 把 spool 作为 `io.ReadSeeker/io.ReaderAt` 交给未包装的底层 rclone fs（`crypt.Fs.UnWrap()`），并通过 context 传入与任务/相对路径绑定的确定性状态文件路径。
3. 底层原生分片客户端按已完成的分片数 seek 到对应密文偏移，只上传剩余分片；跨重启时 spool 与状态文件复用，密文前缀逐字节一致。
4. 上传成功后删除 spool、元数据与原生续传状态；不可重试错误时同样清理；取消/可重试错误（如进程被杀）则保留，供下次续传。
5. 源文件 size/modtime 或 crypt 配置（通过文件名加密探针）变化时，旧 spool 自动失效并重新生成，避免把旧内容上传到新版本。

阈值（8 MiB）以下的文件仍走原有流式上传，避免为小文件引入额外的本地加密与磁盘写入。

### 3.3 驱动支持范围

上传续传仅在底层原生客户端持久化分片会话时生效。当前启用列表：

`S3`、`Quark`、`UC`、`123Pan`、`PikPak`、`HuaweiDrive`、`Cloud139`、`AliyunDrive`、`BaiduPan`。

WebDAV、Google Drive、OneDrive、Dropbox、Mega、PCloud、iCloud Drive、SFTP、SMB 等纯 rclone 后端没有跨重启的上传会话，加密上传中断后仍需整文件重传；下载 Range 续传不受此限制。

## 4. 压缩任务的结论

rclone compress（gzip / zstd）的写入是流式的，并且在底层写入数据对象之外还会写独立的压缩元数据（包含原始 size、MD5 等）。它没有可用于续传的可随机写表示；密文 spool 方案也无法直接复用。因此：

- **压缩任务上传不支持跨重启续传**，失败后整文件重传；
- 界面明确提示这一恢复成本；
- 下载侧由 rclone compress 的 `Object.Open` 处理明文 Range（gzip 使用 `sgzip.ReaderAt`，zstd 使用可 seek 的 `SzstdReaderAt`），可以续传。

## 5. 下载 Range 续传实现

远程快照对 crypt / compress 记录的是**存储表示**（密文或压缩后）的 size 与 hash，不能直接拿来当作明文偏移边界。为此新增可选接口 `provider.LogicalStatter`：

- crypt-only：`LogicalInfo` 直接用 `cipher.DecryptedSize(rawSize)` 反推明文大小，无额外远端请求；
- compress（含 crypt+compress 组合）：读取最外层压缩对象的 `Size()` 与元数据 MD5 作为明文 size/hash。

下载执行器（`internal/engine/executor.go`）据此：

1. 使用明文逻辑大小判断本地临时文件是否为可续传前缀；
2. 使用远程存储表示的 hash/ETag/modtime 组成稳定指纹，远程版本变化时自动更换临时文件名，避免把旧前缀拼到新内容上；
3. 从明文偏移调用 `Backend.Open(offset)`（rclone crypt / compress 均按明文偏移打开）；
4. 完成后校验明文总长度；压缩任务额外用元数据 MD5 校验；crypt 每个块由 secretbox 认证，内容完整性与解密正确性由格式本身保证；
5. 可重试中断保留临时文件，下次从断点继续。

## 6. 界面提示

- 连接向导的“数据加密”卡片：提示加密大文件上传续传依赖底层驱动，下载支持 Range 续传。
- 连接向导的“客户端压缩”卡片：提示压缩上传为流式写入，中断后整文件重传，下载支持 Range 续传。
- 任务编辑弹窗：当任务所属连接启用了加密，或任务启用了压缩时，展示统一的“大文件中断恢复”说明。

## 7. 验证方法

- `internal/provider/rclone_crypt_resume_test.go`
  - 使用真实 rclone crypt `Cipher` + 模拟原生分片后端：首次上传在 85% 处中断，第二次只读取约 15% 的密文，验证续传量远小于文件大小的 20%；
  - 复用 spool（nonce/头部不变）；
  - 对最终密文执行 `Cipher.DecryptData`，解密结果与源文件 SHA-256 一致。
- `internal/engine/p1_features_test.go`
  - crypt 下载中断后第二次 `Open` 使用明文偏移（而非 0）；
  - crypt 上传把 spool 路径与原生续传状态路径正确传入后端，并在取消时保留、成功后清理。
- `go test ./...`、`go vet ./...`、`web/` 下 `npm run build`（含 `tsc -b` 类型检查）。

## 8. 限制与后续工作

1. 加密上传续传只在具备原生分片续传的驱动上生效；其余驱动仍会整文件重传。
2. spool 会额外占用一份密文大小的本地磁盘空间，仅在 ≥ 8 MiB 的加密上传中产生，成功/不可重试失败后清理。
3. 若未来需要覆盖所有驱动，需要在上游 rclone crypt 暴露可注入 nonce 的加密入口，并在各后端实现跨进程分片会话持久化；这属于上游改造，本迭代不实施。
4. 压缩上传的块级续传需要新的可随机访问压缩格式，属于格式级变更，本迭代不做。
