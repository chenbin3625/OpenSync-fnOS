# 更新日志（Changelog）

本项目遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 规范与 [语义化版本（Semantic Versioning）](https://semver.org/lang/zh-CN/)。

---

## [v0.32.4] - 2026-12-19

### 网盘与对象存储

- 光鸭云盘：修复双向同步模式下本地删除文件不会同步删除云端文件的问题。上传后改用服务端返回的真实远端元数据写入基线，避免下一轮扫描误判远端已修改而重新下载。

---

## [v0.32.3] - 2026-12-18

### 网盘与对象存储

- 移动云盘：修复大目录中上传文件耗时异常（如单张约 4MB 图片显示约 200 秒）的问题。同步运行期间复用目录快照并增量更新，避免每个文件上传前后反复全量分页列举父目录。
- 移动云盘：修复 429 限流被重复计数导致退避时间被放大的问题。

---

## [v0.32.2] - 2026-12-18

### 内部改进

- 清理未使用的内部代码，合并任务默认值、数据读取和网盘接口中的重复逻辑，不影响现有功能与配置。

---

## [v0.32.1] - 2026-12-17

### 界面与安装包

- 优化概览页布局：传输队列和任务列表展示全部条目，不再限制列表高度和显示条数。
- 进度行在窄屏下保持单行布局，文件与进度文字过长时省略并提供完整提示，避免挤压。

---

## [v0.32.0] - 2026-12-16

### 变更（Changed）

- 调整默认同步参数：连接处理周期默认改为支持增量接口的网盘 30 分钟、其他网盘 24 小时（本地变更仍由实时监听立即触发）。
- 全量重扫校验周期默认由 3 天改为 7 天。
- 单连接并行同步目录数默认由 1 改为 2。
- 远端批量提交大小默认由 100 改为 30。
- 139 云盘默认并发数由 2 改为 3。

### 界面与安装包

- 更新界面截图，补充平板与桌面端宽屏布局说明。

---

## [v0.31.2] - 2026-12-16

### 网盘与对象存储

- 百度网盘：完善官方下载接口的文件信息校验。当 filemetas 返回的文件 ID 或大小与当前文件不一致时，在发起下载前直接拒绝，避免下载到其他文件或错误内容。

---

## [v0.31.1] - 2026-12-16

### 网盘与对象存储

- 百度网盘：修复大文件下载时因网盘返回的 MD5 与实际内容不一致而校验失败、反复下载的问题。下载字节数与远端大小一致时接受文件，并用实际内容哈希记录本地基线；仅当下载链接指向其他文件时拒绝。

---

## [v0.31.0] - 2026-12-16

### 同步与冲突处理

- 任务编辑和新建连接向导新增“删除保护总开关”，默认开启。关闭后该任务的批量删除熔断与整目录删除保护、首次镜像同步删除/覆盖确认、配置导入后首次删除确认及未验证空目录的远端删除确认全部停用，计划中的删除与覆盖会直接执行。
- 关闭总开关后，处于熔断状态的任务会自动解除熔断并恢复调度。
- 配置备份导出与导入会保留任务的删除保护总开关设置。

---

## [v0.30.1] - 2026-12-16

### 同步与冲突处理

- 修复修改忽略规则或大小筛选等扫描范围后，双向同步可能误删未改动本地文件的问题。范围变更后两端都会完整扫描，扫描完成前不会传播删除。
- 修复本地文件被替换为同名目录（或反过来）时只删除旧条目、不上传新内容的问题，现在一次同步内完成替换。
- 修复下载完成后立即编辑本地文件可能漏传的问题。
- 修复仅上传任务全部传输失败后，退避结束不再自动重试的问题。

### 网盘与对象存储

- 修复压缩任务覆盖文件时元数据写入失败会删除原有云端副本的问题。新数据和元数据都写入成功后才替换旧副本。
- 修复加密任务断点续传在源文件内容变化但大小和修改时间不变时，仍上传旧内容的问题。续传前会校验源文件内容，并修复大文件进度显示异常。
- 天翼云盘：列表响应结构异常时报错，不再当作空目录处理，避免误删非空目录；批量任务出现跳过项时判定失败并恢复覆盖前的目标文件。
- WPS 云盘：修复 `.config` 与 `_.config` 这类文件名在云端相互覆盖的问题。已有 `_.xxx` 云端文件保持兼容；以两个及以上下划线加点开头的已有云端文件，显示名会少一个下划线。
- 夸克、UC 网盘：修复服务端忽略 Range 请求时断点下载报错的问题。
- 百度网盘：列表 MD5 与下载内容不一致时，改用下载链接附带的文件信息核对，校验仍失败时停止本轮重试并保留原文件。

### 界面与安装包

- 接口返回非 JSON 内容（例如登录失效时的网页）时提示错误，不再误报操作成功；诊断包和配置导出下载同样校验返回类型。
- 启动和卸载脚本会确认进程属于本应用，旧 PID 被其他进程复用时不再误判运行状态或误发信号。

---

## [v0.30.0] - 2026-12-15

### 同步与冲突处理

- 修复部分 Btrfs 设备重启后同步目录被误判为已更换的问题。确认仍是原目录后自动更新设备编号，无法确认时继续阻止操作。
- 已跳过的文件冲突可在同步方向允许时选择保留云端版本。覆盖前会核对两端文件，单向和镜像任务会拒绝违反同步方向的操作。
- 改进移动中断后的恢复，识别已完成的移动，避免重复执行。下载任务扫描时不再改动云端临时文件。
- 加密或压缩任务按原始文件大小过滤。启用大小筛选时需要重新获取云端文件的原始大小，扫描可能耗时更长。

### 网盘与对象存储

- 加强 115、PikPak 等网盘覆盖上传时的目标检查和失败回滚，修复百度网盘、光鸭云盘等目录缓存或分页异常导致的文件列表不准确问题。
- S3 移动和删除文件时核对源文件版本，清理空目录时保留并发新增的文件。无法取得 ETag 时会拒绝需要版本校验的文件删除。
- 修复压缩文件复制或移动失败后可能遗留或丢失元数据的问题。

### 设置与备份

- 后台刷新时保留设置、通知、连接和调度表中未保存的修改。创建连接和重新授权时防止重复提交，关闭向导时保留已关联任务的连接。
- 编辑任务时保留含例外项的忽略规则顺序和重复项。修复执行计划按筛选条件导出 CSV 的问题。
- 配置导入只使用与当前文件、密码和路径匹配的预览结果，失败后保留选择以便重试。手动导出和自动备份的加密文件大小上限统一为 15 MiB。

---

## [v0.29.0] - 2026-12-14

### 同步概览与任务操作

- 连接概览新增同步健康汇总，可按任务查看上次成功时间、连续失败次数和待处理数量，并查看当前连接的凭据有效期。
- 任务列表可直接查看或重新检查删除计划与镜像执行计划。试运行、本地回收站和传输空间入口集中在各任务的操作菜单中。

### 待处理中心

- 待处理列表集中展示凭据、连接、冲突、熔断、容量、任务和备份等重要告警。通知历史按恢复时间展示最近 200 条已恢复的重要告警。
- 支持自动刷新凭据的连接不再提示手动续期。认证失败或连接异常时仍会告警。

---

## [v0.28.1] - 2026-12-14

### 同步保护与健康报告

- 建议使用镜像上传的用户尽快升级。旧版在云端文件与目录同名互换时，可能先删除旧目标，随后因配额不足而上传失败。现在执行这类替换上传前会重新查询配额。无法确认可用空间或上传后的大小时，任务会停止替换并保留原目标。普通上传不受此限制。
- 若网盘不支持查询配额，或启用压缩后无法预估大小，请先备份同名目标并移出镜像目录，再重新试运行。
- 修复清理运行历史后长期未成功提醒可能消失的问题。升级时从现存记录回填首次有效运行时间，已清理的历史无法追溯。

---

## [v0.28.0] - 2026-12-14

- 新建任务默认仅上传、忽略删除并跳过冲突，已有任务沿用原策略。新增同一连接镜像目标冲突保护、路径预检、过滤规则测试、保存并暂停、策略模板、任务复制和云盘能力对比。
- 五种同步模式支持只读试运行。执行计划支持分页和 CSV 导出，历史记录支持按文件查询状态和重试失败传输。
- 增加传输空间预留、抽样回读预算、分时带宽设置和本地回收站恢复。统一排除目录内指定文件的预览和执行结果。
- 增加待处理中心、同步健康报告、凭据到期提醒、站外通知和自动加密配置备份。诊断包默认隐藏连接名及路径。

### 升级与使用提醒

- 镜像上传遇到同名文件与目录互换时，先检查可查询的云端配额，再执行替换。若不同连接指向同一存储，请自行确认目录互不重叠。
- 连接级启动保留已暂停的任务。单文件重试不清除其他待同步事件，也不计为整项任务同步成功。
- 自动备份保存设置和手动执行需要复验 fnOS 管理员密码，按计划执行无需人工干预。备份目录不能与同步目录重叠。请单独保管恢复口令，配置备份不包含同步文件或基线。

---

## [v0.27.0] - 2026-12-14

### 优化与修正

- 首次同步尚无文件基线时，按目标端参与同步的文件计算批量删除比例。删除或移入回收站前重新核验本地文件，远端删除后的状态写入重试会复用已有删除结果。
- 优化目录删除计划和大小写冲突检测，减少重复的路径扫描。处理仅大小写不同的空目录冲突时，支持远端移动的连接可按本地名称完成重命名。
- 优化仅上传任务的轮询和局部扫描，在调度窗口恢复或扫描失败后继续处理待同步的文件变化。
- 应用内更新弹窗可显示随应用打包的更新日志，GitHub 发布说明也使用同一份更新日志。

### 移除

- 移除内置文件版本历史及恢复功能。升级会删除数据库中的旧版本记录和相关设置，应用启动时会清理应用数据目录 `versions` 中的旧归档文件。如需保留归档，请在升级前备份。

---

## [v0.26.0] - 2026-12-14

### 新增

- 新增镜像上传和镜像下载。镜像上传以 NAS 为源，镜像下载以云盘为源，目标端会同步补齐、覆盖并清理多余文件。新建任务默认选中镜像上传。
- S3 兼容对象存储连接支持单独设置 `User-Agent` 后缀，便于识别不同连接的请求。

### 优化与修正

- 云端无法提供可靠的文件版本标识时，镜像任务在执行清理计划前会用内容指纹复核待删除文件。

---

## [v0.25.5] - 2026-12-13

### 优化与修正

- 侧边栏底部导航重构：将「全局历史」与「全局设置」提升为独立导航按钮，并将批量连接操作、同步冲突中心与解密指南收拢至工具栏菜单。
- 概览页 4 项 KPI 指标卡重排：统一卡片样式与图标色块，优化传输速率数值/单位展示、配额进度条及窄屏响应布局。
- 连接历史标签页与全局历史抽屉布局紧凑化：将导出、清理、批量确认与刷新按钮移至头部，筛选条件收拢为单行，桌面端全局历史抽屉改为 `min(1160px, 92vw)` 宽度。
- 全局历史、重授权、任务编辑及新建连接向导抽屉在非提交状态支持点击遮罩层关闭。

### 测试

- `go test -race ./...`、前端生产构建与 37 项前端单测通过。

---

## [v0.25.4] - 2026-12-11

### 优化与修正

- 夸克大文件下载改为每段 50 MiB 的有界 Range 顺序读取，规避 CDN 对大响应限速到约 100 KB/s 的问题；分段续传校验 `Content-Range` 起点，并按服务端返回的总大小收尾，连续空段时返回 `io.ErrUnexpectedEOF`。
- `local_wins` 冲突在写入时直接标记为 `acknowledged` 并记录解决时间，冲突中心不再长期保留已由策略解决的记录；`skipped` 冲突仍保持 `open` 待处理。

### 测试

- `go test ./internal/api ./internal/provider/quark` 通过。

---

## [v0.25.3] - 2026-12-11

### 优化与修正

- 远端移动改为按扫描时版本条件执行：S3 的 CopyObject、UploadPartCopy、CompleteMultipartUpload 与 DeleteObject 携带源 ETag 条件，目标已存在时拒绝覆盖；源在复制后被修改时保留源文件并返回需恢复。
- Azure Blob 条件式 Copy+Delete 通过 vendored rclone 补丁透传 ETag，复制与删除均绑定源版本；目录移动结束后校验源目录为空，避免移动期间新增文件被遗漏。
- 新增 `VersionedMover` 接口，执行器移动远端文件时传入观察到的远端版本，不具备原子条件的后端回退为新鲜校验。
- 历史同步记录清理不再删除仍含未完成检查点的已取消任务；检查点恢复失败回退全量扫描时同步清空内存中的本地/远端树，状态重置失败则直接标记任务失败。
- 共享本地扫描快照中的权限/不支持路径溢出不再发布或复用，回退到任务级完整扫描；跨任务复用持久化快照时按每个任务自身条件重新验证，避免绕过 baseline 防误删门禁。
- 新增 Box、Azure Blob、Seafile 服务商品牌图标；驱动能力提示改用 Popover 并修正窄屏换行，连接向导中的服务商名称不再被挤压。
- 概览页移除重复的连接参数条与能力卡片，保留主内容区的能力信息。

### 测试

- `go test -race ./internal/provider/... ./internal/engine ./internal/store`、前端生产构建与 37 项前端单测通过。

---

## [v0.25.2] - 2026-12-11

### 优化与修正

- 修复 vendored rclone JWT token 调试日志泄漏：不再输出完整 token 响应体，仅记录响应字节数；重建脚本 `scripts/regenerate-rclone.sh` 会校验并保留该修复。

### 测试

- `go test -race ./internal/...`、前端生产构建与 37 项前端单测通过。

---

## [v0.25.1] - 2026-12-11

### 优化与修正

- 修复共享扫描快照缓存替换竞态；权限/不支持路径超过持久化上限时不再复用跨重启快照。
- 手动同步和恢复同步强制完整本地扫描，不再复用旧快照；完整与增量本地扫描补齐 `snapshot_id` 溯源。
- 持久化快照加载前先检查 TTL 元数据，保存失败仍执行淘汰；SQLite 快照条目改为批量写入。
- 本地/远端/baseline 快照在 diff 前统一过滤忽略规则，并复用预过滤 baseline，减少 10 万文件场景的整表复制。
- 默认忽略规则纳入快照 key；删除计划摘要忽略 `snapshot_id`，避免溯源字段变化误判「删除计划已变化」。
- 前端把 Provider Picker 拆为独立 chunk，WebP 不再内联主 JS；弹窗懒加载显示加载状态，恢复扫描/比对阶段的活动文案。
- 云盘能力提示支持鼠标、点击和键盘聚焦；内嵌 WebUI 修正弱 ETag 与非 GET/HEAD 的静态资源语义。
- Box/Azure 编辑支持清空可选字段；Box `impersonate` 纳入敏感字段掩码并支持显式清除；Azure 身份变更时清理旧 client secret，env 模式清理残留 Entra 凭据。
- Azure Copy+Delete 在删除失败时返回 recovery required，并禁止移动到自身子目录；S3 `AccessDenied` 按错误码分类，补充 Azure 401/403/404/429/507 映射。
- 敏感 Box/Azure/Seafile 验证与 Seafile 认证响应统一 `Cache-Control: no-store`。

### 测试

- `go test -race ./internal/...`、前端生产构建与 37 项前端单测通过。

---

## [v0.25.0] - 2026-12-11

### 新增

- 新增 Box（JWT 服务账号 / OAuth Token）、Azure Blob（Account Key / SAS / Connection String / Entra / MSI）和 Seafile（账号 Token / 2FA / 加密资料库）三个 rclone 后端，复用既有 `RcloneBackend`。
- Azure Blob 增加服务端 Copy + Delete 移动回退；文件与目录改名不重新上传内容，复制失败不删除源。
- Seafile 增加 `POST /api/v1/remotes/seafile/auth-token`，支持两步验证换取账号 Auth Token，密码不落库。
- 新增 Box / Azure Blob / Seafile 的连接验证、创建/编辑校验、能力说明、凭据脱敏与接入文档。
- S3 兼容对象存储新增 13 个服务商预设（AWS、Cloudflare R2、MinIO、阿里云 OSS、腾讯云 COS、Backblaze B2、Ceph、SeaweedFS、Garage、RustFS、华为云 OBS、火山引擎 TOS 及其他），按预设填充端点、区域、路径风格、List 版本、ETag 与 HTTP/2 兼容选项。
- S3 增加服务端 Copy 与分片 Copy 路径，兼容厂商 `CopyObject` / `UploadPartCopy` 差异；支持的服务端移动不再重新上传内容。
- 新增驱动默认能力接口 `GET /api/v1/drivers/{driver}/capabilities`。创建连接向导可查看驱动默认能力，已保存连接仍展示实际探测结果。

### 优化与修正

- 同一本地目录的多个任务在首次同步及后续完整本地扫描时复用已完成的扫描快照（强制全量重扫除外）；本地变更、监听重建或过滤配置变化会自动失效。
- 原始扫描快照可持久化到 SQLite。应用重启后仅「仅上传」任务在短期 TTL、监听静默、最近成功同步时间和 baseline 防误删门禁全部通过时复用，并自动补一次全量校验；双向与仅下载任务启动后强制重新扫描本地目录。
- `tree_local` 新增 `snapshot_id` 溯源字段；进程内共享扫描覆盖上传、双向和下载任务，跨重启持久化复用仅用于仅上传任务。Schema 升至 v26。
- 新增 10 万文件规模的共享扫描缓存基准，记录首次扫描与缓存命中后 materialize 的耗时和内存。
- 本地与远端快照在进入 diff 前统一应用当前忽略规则，避免新增忽略规则后仍从远端缓存恢复并下载被忽略路径。
- 快照持久化前校验根目录变更序列；缓存失效判断使用扫描时间与同步时间，避免把已变化或被替换的快照误标为最新。
- 按设备内存限制同时运行的同步任务数量，并随设备内存调整 SQLite 页缓存与临时存储策略，降低 10 万文件场景的内存峰值。
- 前端按标签页和弹窗拆分加载，Semi 组件不再强制打入单一 chunk；内嵌 WebUI 对哈希资源启用 gzip、ETag 与 immutable 缓存，驱动图标改用 WebP。
- 连接设置保存/重置按钮移至设置卡片头部，同步操作文案统一为「启动 / 恢复 / 暂停」，减少首屏和长页面滚动操作。
- Box JWT 由 OpenSync 在打开连接时自动签发首个 access token，避免 rclone `NewFs` 缺少 token 的问题；JWT token 不写回数据库。
- Azure 在 crypt/compress 包裹下自动降级服务端移动能力，避免不完整的 Copy+Delete 状态。
- Seafile 认证识别 HTTP 400 + `X-Seafile-OTP: required` 的两步验证契约，并拒绝认证请求跨主机或从 HTTPS 降级到 HTTP 的重定向。
- Box / Azure / Seafile 验证错误统一映射认证失效、权限不足、配额、限流与配置错误，补齐 rclone `fs.ErrorPermissionDenied` 分类。
- 更新 rclone 裁剪子集，按需引入 `backend/box`、`backend/azureblob`、`backend/seafile` 及其依赖。

### 测试

- `go test ./internal/...`、前端生产构建与 36 项前端单测通过。

---

## [v0.24.0] - 2026-12-11

### 新增

- 115 网盘支持个人 Cookie 登录与手动 Token 录入，保留开放平台模式，并覆盖连接创建、编辑、验真与上传流程。
- 任务列表支持拖拽调整执行顺序；自定义顺序持久化到 SQLite，并随加密配置备份导出/导入，调度器按该顺序处理任务。
- 历史记录支持按连接、任务范围清理同步运行记录与传输日志，提供独立清理入口和确认交互。

### 优化与修正

- 新增任务排序字段迁移，旧任务在未设置顺序时继续按优先级回退；配置备份兼容排序字段。
- 补齐 115 Cookie 上传、任务排序与历史清理的 API、存储和前端回归测试。

### 测试

- `go test -race ./...`、前端单测与生产构建通过。

---

## [v0.23.0] - 2026-12-11

### 新增

- 同一本地目录可同步到不同连接的多个仅上传任务。各目标独立记录进度与错误，并可复用同版本文件的哈希。过滤相同、监听完整的并行首次同步可共用一次目录扫描。
- 支持以口令加密导出连接、任务和全局设置，并在新实例预检和导入。导入任务默认暂停，首次全量同步中的删除需要确认。
- 加密连接可导出供官方 rclone 使用的配置。两种导出均需复验 fnOS 管理员密码。
- 连接详情展示远端增量、内容哈希、服务端移动、修改时间、分片与续传能力。创建任务时提供相关设置建议。
- 任务可排除文件类别并自定义全局类别扩展名。新增通过本地 WebDAV 运行的端到端性能基准和块级增量同步调研。

### 优化与修正

- 删除保护支持任务级数量阈值和整目录删除检测。无哈希云盘可启用内容抽样审计，发现不一致时保留双方版本。
- 歧义路径按路径隔离，云盘名称限制可在同步前检查。同步动作中断后可校验已完成步骤并恢复执行。
- 支持部分云盘的加密续传、传输内存预算、可配置的本地监听阈值及任务级全量重扫周期。任务记录最近一次本地扫描的类型与原因。
- 非增量云盘的列举采用受限并发和局部刷新。夸克、UC、115、123 与阿里云盘可批量提交已重新核对路径和版本的移动与删除。

---

## [v0.22.0] - 2026-12-10

### 优化（Changed）

- **全存储驱动可靠性审查与修复**：覆盖 25 个存储驱动及坚果云预设，统一修正创建、编辑、验真和运行配置之间的校验边界；支持保留合法旧配置，并防止协议或认证方式切换时误删本次提交的有效凭据。
- **连接级请求限频**：让用户配置的 QPS 贯穿直连、rclone crypt、压缩、连接测试和代理探测路径，按连接共享请求令牌和 429 冷却；同一次限流只反馈一次，长 `Retry-After` 交回调度器退避，避免内联阻塞运行和多个客户端叠加后超额。
- **429、重试与厂商错误分类**：统一 HTTP 秒数及日期格式 `Retry-After`、业务限流码、认证失效和云厂商 403/409/429/503 响应的分类与重试边界，覆盖 WebDAV、S3、OneDrive、Google Drive、Dropbox、pCloud、iCloud Drive 及国内网盘的上传、分片、合并和下载路径。

### 修正（Fixed）

- **文件写入和删除确认**：S3 分片合并仅在响应可验证成功时清理续传状态；WPS、迅雷等驱动不再把登录页、404 或未完成的服务端状态误报为成功。
- **凭据续期与持久化**：修复天翼、移动云盘、光鸭等驱动的续期字段无法写入 SQLite、回写失败仍更新内存、刷新响应缺少有效期时保留旧过期时间等问题，并完善 MEGA、Google Drive、OneDrive 和 SFTP 的秘密字段遮蔽与认证校验。
- **目录一致性**：修复夸克、UC、123 云盘和天翼在父目录替换后仍使用缓存旧对象的问题，降低错误移动、覆盖或删除的风险；补齐 OneDrive SharePoint 文档库、Google Drive 共享盘、SMB 共享根和云端根目录的选择与验真。
- **代理和配置兼容**：修复 SFTP、iCloud Drive、MEGA、pCloud 等驱动的连接级代理隔离、认证和缓存行为，并同步更新可复现的 rclone v1.76.0 裁剪补丁。

### 测试（Tests）

- 完成全部驱动的本地配置、直连/加密传输、故障注入和回归验证；`go test ./...`、前端单测、TypeScript 检查、生产构建及 rclone 裁剪重建均通过。

---

## [v0.21.0] - 2026-12-10

### 新增（Added）

- **NFD→NFC 文件名规范化选项**：支持按任务开启将 NFD 分解格式路径规范化为 NFC 逻辑路径进行比对、增量同步与新文件写入，同时在目录树缓存与执行器中保留“逻辑路径 vs 实际本地/远端路径”边界，兼容既有 NFD 文件与目录的读取、覆盖、移动、删除、哈希审计和版本回滚，并拦截同目录 NFC/NFD 同名冲突。
- **新网盘品牌图标**：补充 WPS 云盘、迅雷云盘、光鸭云盘、PikPak、Dropbox、MEGA、pCloud 与 iCloud Drive 官方品牌图标及来源说明。

### 优化（Changed）

- **全局设置分组重构**：将全局设置弹窗拆分为「带宽限速」「同步策略」「保留与归档」「网络与代理」「系统与通知」五个标签页并采用卡片式分组布局，提升设置项可读性与移动端适配。

---

## [v0.20.0] - 2026-12-10

### 新增（Added）

- **文件版本历史与回滚**：在覆盖或删除文件前归档旧版本，支持按任务/路径浏览版本并恢复到本地、云端或双端；版本归档默认保留 30 天，每路径最多 15 份。
- **全库哈希一致性校验**：新增独立的全量内容哈希审计，报告匹配、内容不一致、不可验证与跳过文件；支持严格模式关闭无哈希后端的“大小 + mtime 相同即视为同一文件”回退。
- **任务级客户端压缩**：支持按任务选择 gzip / zstd 压缩，可与 rclone crypt 叠加，云端布局可由上游 rclone compress 读取恢复。
- **任务优先级调度与传输日志条数上限**：支持按任务配置 `high` / `medium` / `low` 优先级，在同一存储连接并行任务队列满时按优先级先到先出调度；全局设置新增传输日志最多保留条数上限（5–100000 条），清理时按时间与条数双维度裁剪。

---

## [v0.19.0] - 2026-12-10

### 新增（Added）

- **光鸭云盘驱动**：支持 App 扫码登录、Access Token / Refresh Token 导入、OSS 分片上传、同名文件暂存替换与失败回滚；不支持原生增量 delta，按目录扫描同步。
- **多网盘应用内 OAuth 授权**：华为云空间、阿里云盘、百度网盘、Dropbox、iCloud Drive 连接向导支持生成授权链接、接收回调或授权码并自动换取 Token，同时保留手动 Token 导入作为备用。

### 修正（Fixed）

- **恢复连接级处理周期**：恢复 `remotes.polling_interval_sec`（SQLite Schema v10），作为连接下所有任务默认的云端变更检测节奏。支持增量接口的网盘按周期拉取 delta，其余网盘按周期比对远端目录；默认值按驱动区分（增量网盘 120 秒，其余 1800 秒），范围 10–86400 秒。
- **任务级轮询改为高级覆盖**：任务 `scan_interval_sec` / `delta_interval_sec` 默认改为 0，表示跟随连接处理周期；仅特殊任务需要在「高级设置」中单独覆盖。迁移会把旧的默认值 1800/120 重置为 0，自定义值保留。
- **全量校验继续使用全局周期**：目录树全量重扫仍只遵循全局 `full_rescan_interval_days`（默认 3 天），作为持久化目录树和增量维护之外的兜底。
- **夸克/UC 直链下载 412/403**：下载请求固定携带 `Range` 与首方 CDN 会话 Cookie，412 自动刷新直链重试，修复部分文件同步时报 `412 Precondition Failed` 或刷新后仍 403。

### 测试（Tests）

- 新增光鸭云盘、各网盘 OAuth 流程与 Schema v10 迁移测试；更新连接处理周期、任务间隔继承/覆盖与全量重扫默认值测试。

---

## [v0.18.1] - 2026-12-10

### 修正（Fixed）

- **夸克网盘误报凭据过期**：API 403 与 CDN 下载 401/403 不再被当成连接凭据失效；仅真实认证响应会标记 `auth_expired`，CDN 403 只让当前文件失败，不再停止整个连接。
- **夸克网盘 401 Cookie 轮换恢复**：服务端在 401 响应中下发新的 `__puus` Cookie 时自动重试一次，无需手动“测试连接”恢复。
- **连接级轮询周期未生效**：`polling_interval_sec` 现在会作为任务扫描/增量间隔的上限；夸克等无增量接口的网盘会按连接设置的周期检查远端，而不是继续使用任务默认的 1800 秒。

### 测试（Tests）

- `go test ./internal/api ./internal/provider/quark -count=1`
- `go test ./internal/provider/... -count=1`

---

## [v0.18.0] - 2026-12-10

### 新增（Added）

- 新增 **WPS 云盘**（浏览器 Cookie，个人 / 企业空间，隐藏文件名双向映射）。
- 新增 **迅雷云盘**（Refresh Token / Access Token，内置验证码签名与纯 Go S3 直传）。
- 新增 **PikPak**（Refresh Token / 账号密码，OSS 分片上传、跨重启续传与 MD5 秒传）。
- 新增 **Dropbox、MEGA、pCloud、iCloud Drive** 四个 rclone 驱动；Dropbox 增加 DropboxHash 本地扫描校验，pCloud 按美国 / 欧洲区域自动选择 MD5 / SHA1。
- 前端向导接入上述 7 个驱动的认证表单、验证接口和连接摘要。
- 支持上述驱动的 `rclone crypt` 加密包装；迅雷上传复用纯 Go S3 直传，不引入 AWS SDK。
- 任务文件过滤支持 **最小 / 最大文件大小** 与 `B / KB / MB / GB` 单位切换；最小大小设为 `1 B` 可跳过 0B 空文件。
- 总览页新增 **整体传输进度** 与 **每个任务的上传 / 下载批次进度**（文件数与字节数）。

### 说明（Notes）

- iCloud Drive 使用网页认证协议，`trust_token` 约 30 天失效，需要人工重新授权；仅支持 iCloud Drive，不支持 iCloud Photos。
- MEGA 使用社区非官方 `go-mega` 实现，连续登录或高频操作可能触发临时限制。
- 迅雷与 WPS 属于非官方客户端协议，协议变动时可能需要跟进适配。
- WPS 不支持隐藏文件名原样落盘，驱动使用 `_.name` 映射并在列表/读写时还原；迅雷暂不支持跨重启上传会话恢复。

### 测试（Tests）

- `go test -race ./internal/provider/... ./internal/api/... ./internal/engine ./internal/store` 通过。
- `go vet ./...`、`npm run build` 与 `CGO_ENABLED=0 go build` 通过。

---

## [v0.17.3] - 2026-12-10

### 修正（Fixed）

- **Delta 网盘任务重启后不自动排程**：进程启动时任务运行态缺少 Delta 能力，`upload_only + watch` 的 Google Drive / OneDrive 任务会一直等到手动运行或 watch 事件才恢复。现在加载任务时会根据网盘驱动能力预置 `supportsDelta`（rclone crypt 仍强制关闭），首次运行后再以实际后端能力校准。

### 测试（Tests）

- 新增重启后按任务规格自动触发 Delta 运行、以及驱动能力映射（含 crypt 禁用）的回归测试。


---

## [v0.17.2] - 2026-12-10

### 修正（Fixed）

- **百度网盘 Refresh Token 重复刷新导致掉线**。同一连接的任务和连接测试现在共享续期会话，并发刷新会合并为一次，避免百度一次性 Refresh Token 被重复消费后触发安全策略；只读网络探测不再刷新令牌。
- **百度网盘在线续期过期时间**。在线续期服务未返回 `expires_in` 时清除旧的 `token_expires_at`，避免每次任务运行都误判为过期并再次刷新。
- **百度网盘重新授权残留旧凭据**。替换 Refresh Token 时同步清除旧 Access Token 与过期时间，避免继续使用旧账号令牌。
- **百度网盘安全策略错误提示**。`Please try again later` / `refresh token has been used` 会附带等待限制解除并重新授权的提示。

### 测试（Tests）

- 新增跨客户端共享续期、只读探测不消费令牌、过期时间清理和重新授权清理回归测试。
- 执行 `go test -race ./...` 与前端 `npm ci && npm run build`。

---

## [v0.17.1] - 2026-12-10

### 变更（Changed）

- **四个新增网盘使用官方品牌图标**。联通云盘、城通网盘和坚果云采用厂商 App Store 发布的 512px 图标，华为云空间采用华为官网「华为云空间」页面提供的云盘图标，并在图标来源清单中记录官方页面与素材地址。
- **WebDAV 坚果云连接显示专属品牌图标**。连接列表、详情、设置、重新认证和 rclone crypt 指南会按 `vendor=nutstore` 显示坚果云图标，其他 WebDAV 服务继续使用通用协议图标。

### 安全性（Security）

- **移除未使用的 `react-router-dom` 依赖**。该项目没有 React Router 导入，删除后在 `npm audit` 中消除由 `react-router` 间接引入的一个高危和一个中危告警，审计结果降为 0 vulnerabilities。

### 测试（Tests）

- 前端执行 `npm ci`、TypeScript 构建与 Vite 打包，生产包包含四个官方品牌图标资源。
- 后端执行 `go test -race ./...`，全部包通过。

---

## [v0.17.0] - 2026-12-10

### 新增（Added）

- **新增联通云盘（沃盘）驱动**。支持个人空间、家庭空间、Refresh Token 自动续期与分片上传，覆盖目录浏览、双向同步、流式下载、改名移动和回收站删除。
- **新增城通网盘驱动**。支持开放接口 Session、公共或私有空间、MD5 秒传、流式 multipart 上传和直链 Range 下载。
- **新增华为云空间驱动**。支持华为 Drive REST API 增量扫描、Range 下载、SHA-256 校验、小文件与分片续传，并在连接向导中提供令牌配置。
- **新增坚果云 WebDAV 预设**。使用应用专用密码连接，内置分页、鉴权探测和符合免费账户配额的默认限速，单目录超过 750 项时自动跟进分页。

### 变更（Changed）

- **OneDrive 个人版任务保护**。新建根目录任务时默认跳过个人保管库，仍可在创建任务时取消勾选。
- **更新日志改为 Markdown 展示**。更新弹窗支持标题、列表、链接、代码块和 GFM 表格，并保持长内容可滚动与移动端自适应。
- 补充沃盘、城通网盘、华为云空间和坚果云的连接向导、文档、品牌图标、配置校验及默认限速。

### 修正（Fixed）

- **华为云空间重复项与下载校验**。新建目录和文件时明确拒绝自动改名，避免并发重试产生重复项；下载位置校验兼容列表响应缺少文件大小的场景。
- **坚果云分页链接校验**。改进了多段 `Link` 响应解析，保持跨页目录完整性，并拒绝不指向当前目录的分页地址。
- **坚果云后端注册提示**。补充自定义 rclone 后端概览元数据，避免启动或执行版本命令时出现无概览数据提示。

### 测试（Tests）

- 新增沃盘鉴权与分片上传、城通网盘会话与秒传、华为云空间增量扫描与续传、坚果云分页与限速回归测试。
- 前端发布前执行 TypeScript 构建与 Vite 打包，后端执行全量单元测试。

---

## [v0.16.0] - 2026-12-10

### 新增（Added）

- **存储连接的同步并发上限**。全局设置支持每个存储连接同时同步 1 至 3 个文件夹，默认 1 个。超出上限的任务按提交顺序等待，各连接独立调度。保存后立即应用，提高上限可启动等待中的任务，降低上限会让已开始的任务继续完成。
- **任务排队状态**。概览和任务列表显示「排队中」，暂停排队任务会取消等待，恢复时重新提交。启动、恢复、全量重扫和删除计划审批的接口均会返回排队状态。

### 变更（Changed）

- 更新 11 个云存储服务的品牌图标，并记录图标来源。

### 修正（Fixed）

- 全量重扫在同一调度锁内清理扫描缓存并提交任务，避免其他同步请求在两步之间启动。

---

## [v0.15.1] - 2026-12-09

### 修正（Fixed）

- **移动云盘上传会话恢复**：`/file/create` 未返回分片地址时先核验远端是否已发布，避免秒传文件被误判为待上传；完成接口响应丢失（会话不存在或已过期）时通过远端文件校验确认结果，已发布则直接成功，未发布才重新创建会话，减少重复上传与断点状态丢失。
- **移动云盘断点续传判断收紧**：上传会话过期识别排除 5xx、鉴权与限流错误，避免临时服务异常误删续传状态；任务取消后上传调度及时退出，不再等待剩余分片。
- **移动云盘凭证校验轻量化**：`Verify` 改为只请求一页列表（单条）探测凭据，不再全量遍历根目录，避免校验连接时产生额外扫描与缓存污染。
- **移动云盘编辑连接根目录重置**：编辑连接时清空根目录会显式提交 `/`，确保服务端重置旧根目录配置；创建连接仍可沿用服务端默认根目录。

### 测试（Tests）

- 新增移动云盘首屏校验、无初始分片地址、完成响应丢失与断点续传恢复测试，以及前端 139 连接配置构建单元测试。
- `go test -race ./internal/provider/cloud139/...`、前端单元测试与构建通过。

---

## [v0.15.0] - 2026-12-09

### 新增（Added）

- **新增中国移动云盘（139）纯 Go 驱动**：支持新个人云扫码登录与 `Authorization` 手动填写，令牌剩余不足 15 天时自动续期，并自动解析账号归属区域主机；支持 PC / Web 客户端模式（单文件 500 GB / 50 GB 上限）。
- **移动云盘上传与数据安全**：支持 SHA-256 秒传、官方并行分片（SHA-256 中间态）、串行分片自动降级、跨重启断点续传、分片地址过期自动刷新；覆盖写采用「旧文件备份 → 发布新文件 → 清理备份」的原子交换流程，删除默认移入回收站，也可切换为永久删除。
- **移动云盘接入连接向导与重新认证**：新增扫码登录、凭证校验与容量展示、根目录、上传并发、删除方式和客户端模式配置，并注册品牌图标、连接摘要与 3.0 QPS 默认限速。
- **引擎与 rclone 桥接支持 SHA-256 哈希**：本地扫描、冲突胜出文件校验、rclone 对象哈希与加密组合均可使用 `sha256`，为移动云盘秒传与一致性校验提供基础。
- **新建任务内联目录选择器**：创建任务时本地源目录与云端远端路径改为表单内联浏览，单击目录即可同步选中路径，减少抽屉往返操作。

### 变更（Changed）

- **弹窗底部操作区响应式收敛**：统一采用右侧操作按钮布局，并在窄屏下允许按钮换行、自动撑满，避免设置、重新认证、更新与创建连接弹窗底部拥挤。

### 修正（Fixed）

- **移动云盘敏感凭据保护**：`authorization` 纳入连接配置脱敏、日志/诊断脱敏与更新时空值保留逻辑，避免令牌出现在界面或错误信息中。
- **移动云盘覆盖写备份可恢复**：临时备份文件改用引擎保留的 `.opensync.tmp.swap.cloud139.*` 前缀，异常中断后不会被当作普通文件同步，并可被远端交换恢复逻辑识别。

### 测试（Tests）

- 新增移动云盘鉴权解析、签名、令牌主动续期与故障回退、区域主机重解析、分页、下载 URL 重试、覆盖写、并行分片中间态、串行降级、断点续传、扫码登录与 API 脱敏回归测试。
- `go test ./...`、`go vet ./...`、前端 `npm run build` 与前端单元测试全部通过。

---

## [v0.14.2] - 2026-12-09

### 修正（Fixed）

- **123 云盘大目录分页修正**：123 云盘 Web 接口对超过单页上限的目录会在中间页返回空 `Next`、末页才返回 `-1`。列表逻辑改为在未收齐 `Total` 时继续翻页，避免 `MobileBackup/2019` 等大目录被误判为「游标异常」并中止同步；重复 ID、总数漂移、提前空页和游标停滞的 fail-closed 校验仍然保留。

### 测试（Tests）

- 新增 123 云盘空 `Next` 中间页与恰好收齐总数的分页回归测试。

---

## [v0.14.1] - 2026-12-09

### 变更（Changed）

- **版本更新检测改为 DoH 直连**：更新检测固定通过 AliDNS、DNSPod、Google、Cloudflare DoH 解析 GitHub API 域名并直接建立 HTTPS 连接，不再继承全局或环境代理，避免共享代理出口耗尽 GitHub API 配额；失败提示同步说明直连策略。
- **版本与更新入口收敛**：全局设置中移除重复的 GitHub Releases 检测区块，统一通过侧边栏或顶部版本按钮查看更新状态、更新日志与下载入口。
- **fnOS 宿主桥接预热与操作反馈**：前端启动时提前探测并预热 fnOS TrimApp 桥接，提升首次调用共享文件选择器和「打开应用设置」的成功率；「打开应用设置」按钮增加加载状态，避免重复点击。

### 测试（Tests）

- 新增 DoH 响应解析、异常响应与更新检测客户端禁用代理的单元测试。

---

## [v0.14.0] - 2026-12-09

### 新增（Added）

- **新增天翼云盘（189PC）纯 Go 驱动**：支持个人云 / 家庭云、账号密码、短信验证与 `refresh_token` / `session_key` 会话持久化，支持目录批量移动、删除与秒传；覆盖写与跨目录移动会先校验目标类型，避免误覆盖目录。
- **新增 115 网盘开放平台（115 Open）纯 Go 驱动**：支持 115 App 扫码授权、`client_id` / `client_secret` 与 Token 模式、SHA1 秒传、OSS 单 PUT / 分片上传、STS 自动续期与共享限速。分片上传强制使用 OSS sequential 模式并按分片顺序发送，上传回调必须返回有效 `file_id` 才算成功。
- **新增阿里云盘 OpenAPI 纯 Go 驱动**：支持资源库 / 备份盘 / 默认盘、官方 OAuth 与第三方 `renewapi` 续期、SHA1 + proof_code 秒传、分片上传、跨重启断点续传与北京内网 OSS 上传；覆盖写失败时旧版本进入回收站而非永久删除。
- **新增百度网盘 OpenAPI 纯 Go 驱动**：支持官方 / `crack` 下载模式、动态上传域名、预上传秒传、分片上传与跨重启续传；文件管理操作改为同步语义（`async=0`），移动冲突默认拒绝覆盖。
- **四家新云盘均接入连接向导、校验、凭据刷新回写与 `rclone crypt` 加密**：新增驱动同时注册为 rclone 后端，可直接与原 `rclone crypt` 流程组合使用；连接设置与重新认证界面支持逐项校验、扫码授权和空间配额展示。
- **GitHub Release 自动提取 CHANGELOG**：发布流水线优先使用 `scripts/extract-changelog.sh` 提取对应版本的中文更新日志作为 Release Notes，缺失时回退到自动生成。

### 变更（Changed）

- **远端覆盖写遗留交换文件可自愈**：全量 / 局部远端扫描新增 `recoverRemoteSwaps`，当基线仍指向 `.opensync.tmp.swap.*` 文件时自动判断是删除已发布交换文件还是恢复被中断的原文件；无法确认时停止同步并提示人工处理，避免误删。夸克覆盖写完成后的清理改用 `context.WithoutCancel` 并返回 `ErrRecoveryRequired`，避免取消任务后交换文件阻塞后续扫描。
- **界面响应式与操作反馈优化**：移动端断点调整为 1024px，任务、历史、连接设置统一使用侧边抽屉；任务列表新增实时传输进度、状态标签与确认弹层；设置与计划页增加未保存更改拦截；概览与连接页新增服务不可用、数据过期及 WebSocket 重连提示。
- **错误诊断增强**：新增 `RemoteErrorNotice` 与 `describeRemoteError`，统一识别认证过期、限流、TrimACL 权限断链、网络不可达等错误，并给出可执行的中文修复建议。
- **百度网盘不再伪装支持空文件**：百度网盘 OpenAPI 实际不允许 0 字节文件，上传时现在返回明确的 `ErrUnsupported`，而不是生成无法入库的假成功记录。

### 修正（Fixed）

- **阿里云盘第三方在线续期协议修正**：`api.oplist.org/alicloud/renewapi` 等第三方续期服务改为 `GET` + `refresh_ui` / `server_use=true` / `driver_txt=alicloud_qr` 查询参数，修复仅配置 Refresh Token 时无法初始化的问题。
- **阿里云盘续传一致性修正**：续传状态新增源文件修改时间校验，并串行化续传状态落盘，避免文件内容变化后复用旧分片产生新旧内容混合；创建接口在冲突重试后仍返回 `exist=true` 时改为报错，不再把未创建成功的对象当作成功。
- **阿里云盘下载与移动安全修正**：下载 URL 为空时不再回退到 `streams_url.jpeg` 预览转码流；同目录改名、跨目录移动和覆盖移动均拒绝用文件覆盖已有目录。
- **115 分片与回调可靠性修正**：修复默认并发大于 1 时未启用 OSS sequential 导致大文件回调校验失败的问题；OSS 返回 203 等非 200 状态或回调体缺失 `file_id` 时不再视为上传成功。
- **天翼云盘错误处理修正**：下载返回 204 等非预期状态时不再返回 `(nil, nil)`；批量移动 / 删除任务部分失败时返回错误，避免把不完整结果写入基线；目录缓存失效后旧请求不再回填陈旧列表。
- **百度网盘路径与 MD5 修正**：不再对完整路径调用 `TrimSpace`，保留合法文件名的首尾空格；非法或掩码 MD5 不再作为可信哈希返回；移动 / 删除改为同步语义并拒绝源目标祖先关系。
- **HTTP 请求错误脱敏**：百度网盘 OAuth、API 与上传请求失败时统一清理错误信息中的 `access_token`、`refresh_token`、`client_secret` 等敏感参数。

### 测试（Tests）

- 新增四家云盘驱动的列表、分页、秒传、分片、断点续传、覆盖写、移动、删除、Token 续期、回调校验与错误分类单元测试；新增阿里云盘第三方续期 GET 协议、续传状态时间校验、115 sequential 分片与回调缺失 `file_id` 的回归测试。
- 新增远端覆盖写交换文件恢复测试与夸克交换文件清理测试；`go test -race ./...`、`go vet ./...` 与前端 `npm run build` 全部通过。

---

## [v0.13.0] - 2026-12-09

### 新增（Added）

- **全局设置新增「目录树全量重扫周期（天）」配置项（默认 3 天）**：支持在 `1~365` 天范围内自定义全量目录树校验重扫周期（`full_rescan_interval_days`），并新增 SQLite v7 迁移为 `sync_tasks` 持久化 `last_full_scan_at`，重启后不丢失全扫计时。
- **本地目录树长期维护与增量局部扫描**：新增 `scanLocalPartialPaths` 与 `LocalWatcher` 完整覆盖/epoch 追踪（`TaskWatchState` / `HasDirty` / `CompleteTasks`）；在实时监听覆盖完整且已建立基线树后，watch 触发仅对变更路径与子目录增量刷新，远端 delta 触发且本地无变更时直接复用持久化 `tree_local`（免全盘 `WalkDir`）。
- **执行后本地树回写与 SQLite 增量差分落盘**：新增 `Store.ApplyLocalDelta` 及引擎层 `TreeDeltaStore` 接口，同步前后均按新旧目录树差异增量写入 `tree_local` / `tree_remote`（无变更时零写库），下载、新建目录、本地移动、删除、回收站及冲突副本等执行变更同步增量回写 `tree_local`。

### 变更（Changed）

- **扩大远端目录树增量复用范围，减少高频全量 BFS**：支持 Delta 的网盘（OneDrive / Google Drive）及开启监听的 `upload_only` 任务不再每 30 分钟强制全量重扫，改由全局全量重扫周期（默认 3 天）兜底校验；非 Delta 网盘（夸克/UC、123、WebDAV、SFTP、SMB、S3）在双向同步（`bidirectional`）的本地 watch 触发以及关闭监听的 `upload_only` 定时轮询中，均改为局部脏目录刷新（`scanRemotePartialDirs`）而非全量远端 BFS。
- **任务编辑界面明确区分定时轮询与全局全量重扫**：任务配置中的 `scan_interval_sec` 文案更新为「定时轮询间隔（秒）」，提示无增量接口的双向/下载同步或未开启实时监听时生效，全量目录树重扫周期统一在「全局设置」调整。

### 测试（Tests）

- 新增 `ApplyLocalDelta` 与 `last_full_scan_at` 持久化测试、`scanLocalPartialPaths` 增量维护测试、双向非 Delta 监听局部扫描与 `TreeDeltaStore` 增量落盘测试、全局 3 天全量重扫调度测试及全局设置 API 测试。

---

## [v0.12.1] - 2026-12-09

### 修正（Fixed）

- **对接飞牛 Open Gateway `/api/v1/trimapp` 协议，实现授权目录免重启实时生效**：更新 `internal/fnos/openapi.go` 请求格式为 `POST /api/v1/trimapp`（携带 `req`、`reqId`、`appName` 与 `Authorization: Bearer <TRIM_API_TOKEN>`），解析 `code != 0` 业务错误并在调用失败时平滑回退到静态 `TRIM_DATA_ACCESSIBLE_PATHS`。在飞牛应用中心新增或移除授权文件夹后，OpenSync 无需重启即可立即生效。
- **补充 `trim.file.path` API Scope 并适配 `semanticPath`**：在 `fpk/config/resource` 中新增 `trim.file.path` 权限范围，更新 `ConvertPath` 为 `/api/v1/trimapp` 协议（`data.path` + `data.language`）并优先解析飞牛返回的 `semanticPath`（如 `存储空间 2/chenbin 的文件/docker`）。

### 变更（Changed）

- **新建任务与连接向导默认策略调整**：新建同步任务（`TaskEditModal`）与新建连接向导（`CreateConnectionWizard`）默认同步方向改为仅上传（`upload_only`），默认删除策略为同步删除（`propagate`），默认冲突策略为本地优先（`local_wins`）。

---

## [v0.12.0] - 2026-12-09

### 变更（Changed）

- **项目正式更名为 OpenSync（`opensync`）**：统一 Go 模块路径（`github.com/chenbin3625/OpenSync-fnOS`）、二进制入口（`cmd/opensync`）、FPK 包名与安装资产命名（`opensync-<version>-<arch>.fpk`），同步修复 GitHub Actions CI 与 Release 流水线构建路径。
- **飞牛 fnOS 运行权限切换为 `run-as: root` + 应用层路径沙箱**：对齐飞牛官方应用（`trim.sync_server`、`trim.photos`、`trim.media` 等），从根源解决外部容器/下载器/脚本执行 `chmod()` 触发 fnOS 内核 `trim_acl_chmod()` 写入 `<exclude inheritance permissions>` 导致的非 root 权限断链与 `permission denied` 问题；所有本地读写仍严格受限于 `TRIM_DATA_ACCESSIBLE_PATHS` 与 Go `os.OpenRoot` 沙箱。
- **root 下新建文件/目录自动继承父目录属主**：新增 `Lchown` 父目录属主继承机制，同步下载和新建的目录/文件自动归属到对应用户（如 `1000:Users`）而非 `root:root`，且绝不调用 `Chmod`，确保完整保留父目录 TrimACL 继承链。

### 新增（Added）

- **本地扫描单点 `EACCES` 优雅跳过与防误删保护**：`ScanLocalWithReport` 与调度器在遍历、元信息读取、懒哈希及跨端哈希阶段遇到单点权限不足时不再中断整次任务，而是跳过受限路径并保留 `Skipped: true` 基线占位（避免传播删除误删云端），最终将运行状态记为 `partial` 并输出含样本路径与 `trimacl -b` 修复指引的中文摘要。
- **前端飞牛 TrimACL 权限断链诊断与一键复制修复命令**：在任务列表、连接历史、全局历史、概览页与目录选择器中自动识别 `permission denied` / `EACCES` / `TrimACL` 错误，展示断链原因、飞牛文件管理 Web 修复方式及可一键复制的 `sudo /usr/trim/bin/trimacl -b` / `sudo getfattr -R -n system.trim_acl` 命令。

### 测试（Tests）

- 新增静态 AST 测试禁止 `internal/engine` 生产代码调用 `Chmod`，新增真实 Linux 内核 `EACCES` 端到端扫描/防误删/执行器包装测试与 root 属主继承测试。

---

## [v0.11.0] - 2026-12-09

### 新增（Added）

- **账号级自适应限流（Adaptive Pacer）**：同一网盘连接共享 QPS 令牌桶、429 全局冷却与 AIMD 自动降速/恢复，支持 `Retry-After`、抖动退避及传输并发槽位；Quark/UC、123Pan、S3 与 rclone 驱动全链路接入。
- **扫描与监听优化**：监听触发的 `upload_only` 非增量任务仅刷新变更目录（上限 16 个），`local_wins` 直接复用远端树；远端扫描对瞬时错误和 429 自动重试；增量游标在本轮远端写入后保留，并将已确认的远端变更回写远端树。

### 变更（Changed）

- **失败退避与限流熔断**：连续 3 次 429 暂停本轮剩余动作并标记延后，调度器按失败次数指数退避（完整扫描 1–30 分钟、部分成功 30 秒–15 分钟），手动同步立即清除退避。
- **冲突策略默认值按任务方向调整**：`upload_only` 默认 `local_wins`，`download_only` 默认 `remote_wins`，双向仍默认 `keep_both_rename_local`。
- **删除安全边界**：上传/下载/移动失败时仅跳过相关删除；`upload_only` 下无关远端删除可继续，避免拆分的重命名留下残留。
- **版本与更新界面**：更新检查缓存缩短到 15 分钟，前端 5 分钟轮询并在窗口聚焦时刷新；设置页与更新弹窗展示实际安装版本和 GitHub 仓库，不再硬编码版本号。

### 修正（Fixed）

- **本地懒哈希一致性**：计算哈希前后复核文件大小与修改时间，扫描期间文件被改写时丢弃旧哈希，避免把并发修改误判为已同步。
- **Quark/UC 列目录一致性**：分页结果不稳定时自动重试，缓存失效与并发请求隔离，fresh 元数据只刷新叶子父目录，减少全根遍历与重复请求。
- **123Pan 限流与秒传**：按全局 QPS 等比缩放写接口限额并保留 `Retry-After`；秒传哈希使用未限速 `ReaderAt`，避免预哈希占用带宽和污染进度。
- **历史动作回收**：启动恢复时关闭已结束批次中遗留的 `pending`/`running` 动作，防止旧动作长期悬挂。
- 默认忽略 `.@#local/`、`.xdl-tmp/` 等 NAS/下载器临时目录。

### 测试（Tests）

- 新增 Adaptive Pacer AIMD/共享冷却、Quark 分页与快照、123Pan 限流/秒传、扫描一致性、增量游标保留、监听局部扫描、限流熔断与退避等回归测试。

---

## [v0.10.1] - 2026-12-09

### 修正（Fixed）

- **修复飞牛 fnOS 1.2 安装报错「执行脚本出错且原因未知」（#25）**：将运行时日志目录与权限初始化从安装前置脚本 `fpk/cmd/install_init` 移至应用目录就绪后执行的 `fpk/cmd/install_callback`，避免低权限 `package` 用户在目录创建前执行 `mkdir` 触发权限拒绝。
- **完善 FPK 生命周期脚本与清单配置**：为 `fpk/cmd/main` 与 `fpk/cmd/install_callback` 增加 `TRIM_TEMP_LOGFILE` 错误诊断输出；补充 `fpk/cmd/upgrade_init` 升级前优雅停服、`fpk/config/privilege` 显式声明 `username`/`groupname`，以及 `fpk/manifest.tmpl` 的 `ctl_stop`、`checkport` 和 `disable_authorization_path=false` 字段。

---

## [v0.10.0] - 2026-12-08

### 修正（Fixed）

- **WebDAV 瞬时 401 自动重试**：打开连接、列目录、Stat、读取、删除、移动等操作遇到 401 时按 500ms、1.5s 间隔重试，避免突发流量或网关抖动误判凭据过期；持续返回 401 时仍明确标记为认证过期。
- **扫描失败快速取消对端扫描**：本地或远端任一侧扫描失败后立即取消另一侧扫描，避免本地权限错误后远端全量遍历继续数分钟；同时修正并行扫描的错误归类，确保任务记录展示真正失败的一侧。

### 变更（Changed）

- **界面布局精简**：移除顶部全局标题栏，将版本与更新入口、主题切换整合到侧边栏底部和空状态；移动端连接菜单迁移到标签栏，窄屏操作区支持换行并优化间距。

### 测试（Tests）

- 新增 WebDAV 瞬时 401 恢复与持续 401 认证过期测试；新增本地扫描失败取消远端扫描、远端扫描失败正确上报测试。

---

## [v0.9.0] - 2026-12-08

### 新增（Added）

- **自动检测 GitHub Releases 并提示更新下载**：
  - 后端新增 `UpdateChecker` 与 `GET /api/v1/system/update`、`GET /api/v1/system/update/download` 接口：支持定期后台检测与手动刷新、6 小时内存缓存与并发去重、SemVer + fnOS 修订号（如 `vX.Y.Z-R`）及 `-dev` 版本比较、按当前运行架构（`amd64`/`arm64`）自动匹配推荐 `.fpk` 安装包，并在代理下载时自动复用已配置的全局代理且严格限制仅允许白名单 Release 资产与 GitHub 官方域名。
  - 前端新增「版本与更新」弹窗（`UpdateModal`），支持版本对比、更新日志预览、一键下载推荐安装包（附 fnOS 覆盖安装说明）、全部发布文件展开列表以及「忽略此版本」操作。
  - 顶栏与全局设置「系统与维护」页接入更新状态提示、非阻塞新版本通知、手动检查更新按钮以及「自动检测新版本」开关（`auto_check_updates`，默认开启）。

---

## [v0.8.2] - 2026-12-20

### 修正（Fixed）

- 同步覆盖、删除和移动前复核文件版本，保护扫描后被修改的文件。绑定同步任务的本地根目录身份，识别同路径的目录替换。
- 冲突处理记录文件版本与处置进度，支持中断后重试。旧冲突记录缺少可验证的版本时，系统会拦截涉及文件的覆盖或清理操作。
- 修复目录重建后的监听恢复和 OneDrive 增量同步的对象识别。加强 S3 分片续传和复制校验，防止 WebDAV 上传失败时误删已有目标。

### 变更（Changed）

- 同一账号重新认证时可选择保留同步历史。调整实时传输面板和任务目录选择，文件操作历史与 CSV 导出以秒为单位显示耗时。
- SQLite 升级到 Schema v6。升级时清除旧远端增量游标，下一轮同步重新执行远端全量扫描。

---

## [v0.8.1] - 2026-11-29

### 变更（Changed）
- **任务本地源目录唯一性与父子嵌套校验改为按网盘连接隔离（SQLite Schema v5）**：
  - 新增数据库迁移 v5（`scope_task_local_path_unique_by_remote`）：移除全局唯一索引 `idx_sync_tasks_local_path`，改建组合唯一索引 `idx_sync_tasks_remote_local_path(remote_id, local_path)`，允许同一本地目录或父子目录同步至不同云盘连接（实现多云盘多副本备份），同时继续禁止同一云盘连接内重复或父子嵌套同步。
  - 后端存储层（`ValidateTaskLocalPathTx`、`CreateTask`、`UpdateTask`）与任务创建/更新接口改为按 `remote_id` 作用域执行路径唯一性与父子嵌套校验，并强化符号链接解析后的双向冲突检测。
  - 前端目录选择器（`FolderPickerModal`）、任务编辑弹窗（`TaskEditModal`）与新建连接向导（`CreateConnectionWizard`）改为仅针对当前网盘连接检测本地目录冲突，并同步更新「当前网盘已同步」状态标签与冲突提示文案。
- **全局历史记录任务筛选器支持区分跨网盘同路径任务**：
  - `GlobalHistoryModal` 在选择「全部连接」时，任务下拉列表自动附加所属网盘名称前缀（`<网盘名> · <本地路径>`），避免同一本地目录同步到多个网盘时选项重名混淆。

### 测试（Tests）
- 新增数据库 v4 → v5 迁移测试 `TestMigrationV4ToV5ScopesLocalPathUniqueByRemote`，扩展 `internal/store/store_test.go` 与 `internal/api/connection_api_test.go` 跨网盘允许及同网盘拦截覆盖，新增前端单元测试 `web/tests/local_path_conflict.test.mjs`。

---

## [v0.8.0] - 2026-11-28

### 新增（Added）
- **实时传输速率图表交互与顶栏速率直显**：
  - `SpeedChart` 新增鼠标/触控悬停吸附、垂直虚线准星、圆点标记及自适应左右翻转详情浮层（展示采样时间、上传速率、下载速率与合计速率），兼容浅色/暗黑主题与实时活动浮层。
  - 顶栏活动按钮常驻展示等宽实时上下行速率（`↑ / ↓`），同步中附带活跃传输数量徽标。
- **已添加存储全局连通性探测**：
  - 重构 `POST /api/v1/system/proxy/test` 与全局设置「网络与代理」页，点击「测试连通性」并发检测全部已添加云端存储的实际可用性（按候选全局代理或单连接 `direct` / 独立代理出口探测，不篡改已保存连接健康状态与凭据）。
- **连接级代理隔离与 rclone 存储隔离**：
  - 引入可复现裁剪补丁（`third_party/rclone`、`scripts/rclone-v1.76.0-proxy.patch`、`scripts/regenerate-rclone.sh`）与隔离配置存储，确保多云盘连接间 HTTP/SOCKS5/direct 代理与凭据完全隔离。
- **任务自然路径唯一化（SQLite Schema v4）与并发安全加固**：
  - 新增数据库迁移 v4：移除冗余 `sync_tasks.name` 列，以规范化后的本地源目录 `local_path` 作为唯一自然标识并阻止重复或父子嵌套目录建任务。
  - 新增数据目录进程互斥锁（`state.db.lock`）防止多实例同时操作同一 SQLite 状态库，并在启动时自动恢复异常中断的同步批次。
  - 强化冲突文件处置互斥控制与批次终态落库一致性，新增 `conflict_exclusion_test.go`、`connectivity_test.go`、`rclone_proxy_test.go`、`rclone_storage_isolation_test.go`、`scheduler_finalization_test.go`、`runs_finalization_test.go`、`state_lock_test.go` 及前端 `web/tests/connectivity.test.mjs`。

### 变更（Changed）
- **界面与布局全面精简优化（对齐群晖 Cloud Sync 风格）**：
  - 移除顶栏「在线」状态标签与主面板顶部连接信息栏，将「立即同步 / 暂停连接 / 恢复连接」操作按钮移至下方连接 Tab 栏右侧。
  - 左侧栏放大的主题色「+ 添加」与「断开」按钮移至顶部（连接列表上方），底部收束为紧凑单行「管理 / 历史记录 / 全局设置」工具条。
  - 顶部 4 张 KPI 卡片与「实时传输速率 / 同步任务概览」双栏卡片改用等高 CSS Grid 布局，消除卡片高度不一致。
  - 移除「任务列表」底部参数明细区、全局历史记录弹窗 Tab 图标与全局设置「允许创建双向同步任务」开关（默认始终开启双向同步）。
  - 新建连接与新建任务默认将本地源目录与远端路径指向根目录，并默认勾选「代码与缓存目录（`.git, node_modules/, __pycache__/`）」过滤项。
  - 统一全站 Semi Design 字体排版、响应式移动端布局与骨架屏/空态反馈组件（`SemiFeedback`、`useViewport`、`useConnectivityTest`）。

### 修正（Fixed）
- 修复「最近同步文件」「任务列表」「文件操作历史」「同步冲突」「执行批次」及全局历史记录弹窗表格未占满可用宽度、列宽挤压竖排换行的问题，并为超长路径与异常信息补齐单行省略及 hover 完整提示。
- 修复 `OverviewTab` 表格列定义与滚动配置每次渲染重建在高频 WebSocket 更新下触发 Semi `Table` 嵌套更新异常（`Maximum update depth exceeded`）的问题。
- 修复代理连通性测试空代理覆写、远程凭据并发更新覆写及冲突解决期间任务状态竞态问题。

---

## [v0.7.0] - 2026-11-27

### 新增（Added）
- **全新「云盘连接为中心」桌面工作台（UI 全面重构）**：
  - 将原多页路由重构为**左侧云盘连接列表 + 右侧五标签详情面板**（总览、任务列表、7×24 排程、连接设置、历史与冲突），支持按连接实时查看健康状态、任务进度与今日同步统计。
  - 新增顶部全局传输活动浮层（`ActivityPopover`）、全局历史与冲突弹窗（`GlobalHistoryModal`）、全局设置弹窗（`GlobalSettingsModal`）、冲突对比处置弹窗（`ConflictDiffModal`）、重新认证弹窗（`ReauthRemoteModal`）、加密解密指南弹窗（`CryptGuideModal`）、双端目录选择弹窗（`FolderPickerModal`）及 9 家存储服务商图标墙与全新连接创建向导（`CreateConnectionWizard`）。
- **连接级 7×24 排程、轮询间隔、限速与任务文件体积上限（SQLite Schema v3）**：
  - 新增数据库迁移 v3：为 `remotes` 表增加 `polling_interval_sec`（默认 120 秒，最小 30 秒）、`bandwidth_up_kbps` / `bandwidth_down_kbps`、`schedule_enabled` 与 `schedule_grid_json`（7×24 布尔矩阵）；为 `sync_tasks` 表增加 `max_file_size_mb` 单文件体积上限过滤。
  - 调度器新增 `IsScheduleAllowed` 排程时间窗控制：在非允许时段自动跳过定时与监听触发，并自动取消跨入禁用时段的非手动同步任务，同时允许管理员手动立即同步；任务未单独配置限速时自动继承连接级上下行限速。
  - 本地扫描器与远端全量/增量（Delta）扫描器统一支持 `max_file_size_mb` 超大文件跳过，修改该阈值时自动重置扫描状态以重新评估。
- **连接级批量控制、级联解除与多维度聚合 API**：
  - 新增连接级一键操作接口：`POST /api/v1/remotes/{id}/pause`（批量暂停）、`POST /api/v1/remotes/{id}/resume`（批量恢复）、`POST /api/v1/remotes/{id}/run`（批量立即同步），以及 `DELETE /api/v1/remotes/{id}?cascade=true` 级联删除连接及关联任务。
  - 新增 `GET /api/v1/runs`（支持按 `remote_id` / `task_id` 筛选运行历史），扩展日志搜索、冲突列表与 `GET /api/v1/system/stats` 支持 `remote_id` 过滤与 `today_by_remote` 按连接聚合今日统计。
  - 补充 `internal/api/connection_api_test.go`、`internal/engine/schedule_and_size_test.go` 与 `internal/store/connection_features_test.go` 专项单元测试。

### 修正（Fixed）
- 统一同步任务各阶段（扫描、哈希、写树、游标更新）的暂停/取消检测逻辑，避免人为暂停或排程取消时被误报为任务失败。

---

## [v0.6.0] - 2026-11-27

### 新增（Added）
- **存储驱动扩展至 9 家**（新增 UC 网盘、123 云盘、SFTP、SMB 与纯 Go S3 对象存储）：
  - **SFTP 后端（`sftp`）**：按需引入 `rclone/backend/sftp` 并新增 `internal/provider/sftp_hostkey.go`，支持密码与 PEM 私钥（`key_pem` / `key_file_pass`）认证、内置 **TOFU 主机公钥一键抓取与归一化校验**（`POST /api/v1/remotes/sftp/hostkey`，写入 `host_keys` 防 MITM）、服务端移动与原生 `rclone crypt` 加密。
  - **SMB 后端（`smb`）**：按需引入 `rclone/backend/smb`，支持局域网 NAS / Windows 共享（`host` / `port` / `user` / `pass` / `domain` / `spn`）、服务端移动、修改时间保留与原生 `rclone crypt` 加密。
  - **纯 Go S3 对象存储后端（`s3`）**：新增零外部依赖纯 Go SigV4 实现 `internal/provider/s3` 与 `rclone` 适配层（未引入 AWS SDK v2，静态单二进制保持约 ~30 MB），兼容 AWS S3、Cloudflare R2、MinIO、阿里云 OSS、腾讯云 COS、Backblaze B2 等；支持 Path-Style / Virtual-Host 智能识别、分片上传与 `ListParts` 跨重启断点续传、服务端 `CopyObject + DeleteObject` 移动、原生 `rclone crypt` 加密与 `POST /api/v1/remotes/s3/verify` 连通性校验。
  - **123 云盘双协议原生后端（`pan123`）**：新增零外部依赖纯 Go 实现 `internal/provider/pan123` 与 `rclone` 适配驱动，完整支持官方 **开放平台 OpenAPI**（`client_id` / `client_secret` 自动续期、≤1 MiB 小文件单步直传与可选直链签名鉴权）与 **个人账号 Web** 双协议；支持稳定 `FID`、MD5 秒传、分页 fail-closed 防截断校验、跨重启分片断点续传、原生 `rclone crypt` 加密与 `POST /api/v1/remotes/pan123/verify` 账号/空间校验。
  - **UC 网盘支持（`uc`）**：扩展纯 Go `internal/provider/quark` 与 `rclone` 驱动多配置画像（`pr=UCBrowser`），完整支持 UC 网盘直连与 `rclone crypt` 加密、Cookie 校验与 `__puus` 自动续期、秒传、跨重启分片续传与原子覆盖替换。
- **夸克网盘扫码登录与长传稳定性增强**：
  - 新增零外部依赖纯 Go 二维码生成与夸克 App 扫码登录流程（`POST /api/v1/remotes/quark/qr/start`、`GET /api/v1/remotes/quark/qr/{sid}`、`DELETE /api/v1/remotes/quark/qr/{sid}`），前端新建与编辑夸克网盘默认支持「扫码登录 / 扫码续期」并保留手动 Cookie 页签。
  - 新增 45 分钟长传保活与同名文件原子覆盖替换，降低大文件长传过期与覆盖中断风险。
- **跨重启大文件分片断点续传**：
  - 执行器为非加密任务在 `<dataDir>/upload_resume/` 持久化每任务每文件的分片断点状态，通过 `provider.WithUploadResumePath` 透传给夸克/UC、123 云盘与 S3，中断或重启后跳过已传分片继续上传（`rclone crypt` 模式因每次随机 Nonce 自动跳过分片续传）。
- **fnOS 友好路径展示（`trim.file.convertPath`）**：
  - 后端集成 fnOS Open API `trim.file.convertPath`（带 60 秒 TTL 缓存与子目录路径推导）并在 `GET /api/v1/system/folders` 返回 `display_path`，前端同步任务目录选择器优先展示友好虚拟路径。
- **脱敏防护与测试覆盖**：
  - 同步扩展 `MaskRemoteSecrets` 与诊断包正则脱敏规则，全面覆盖 `access_token`、`web_password`、`direct_link_key`、`secret_access_key`、`session_token`、`key_pem`、`key_file_pass` 等新增敏感字段；补充 `s3`、`pan123`、`quark`、`sftp_hostkey`、`fnos` 与 `internal/api/drivers_test.go` 端到端单元测试。

### 变更（Changed）
- 更新 [README.md](README.md)、[多云盘与存储后端接入指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md)、[rclone crypt 独立解密恢复指南](docs/RCLONE_CRYPT_DECRYPT.md)、[详细技术设计方案](docs/DESIGN.md) 与 `fpk/manifest.tmpl`，全面同步 9 种存储驱动与 `v0.6.0` 新增接口特性。

---

## [v0.5.0] - 2026-11-27

### 新增（Added）
- **Delta OAuth Token 自动刷新**：`OneDriveDeltaClient` 与 `GDriveDeltaClient` 在 AccessToken 距过期不足 2 分钟时自动持分网盘锁调用 `refresh_token` 换新并回写 SQLite，彻底消除长驻定时增量同步 1 小时后误报 401。
- **Google Drive Changes 增量路径还原**：`RemoteEntry` 与 `tree_remote` 持久化 `remote_parent_id`，`DeltaChange` 透出 `Name` 与 `ParentID`，支持多遍按父子拓扑还原新增目录与文件相对路径，避免无谓退化为全量 BFS。
- **夸克大文件零临时盘流式上传**：`RateLimitedReader` 与 `teeReadSeeker` 端到端保留 `io.ReadSeeker`，夸克单遍 MD5+SHA1 计算后原地回卷上传，彻底消除 >4 MiB 大文件落盘 `/tmp` 副本。
- **动作队列持久化、瞬时重试与字节级断点续传下载**：执行器自动将 `diff.Actions` 落库 `sync_actions` 并暴露 `GET /api/v1/tasks/{id}/actions` 及前端「动作队列」视图；单文件瞬时网络/429 错误支持指数退避重试（最多 3 次）；大文件下载中断时基于固定临时文件与 `Range` 偏移续传。
- **OneDrive 非法文件名预检**：上传、建目录、改名与冲突落盘前自动校验 OneDrive 保留字符并直接给出可读中文提示。
- **真·冲突文件覆盖处理**：`POST /api/v1/conflicts/{id}/resolve` 与冲突中心前端接入真实的「以本地为准（恢复副本覆盖并同步到云端）」与「以远端为准（双端清理冲突副本）」。
- **高级配置与分时段限速**：新增分时段限速策略（支持跨午夜如 `22:00 ~ 08:00`）、OneDrive `drive_id`（SharePoint/商业版）、Google Drive `team_drive`（共享云端硬盘）与公网 HTTPS 回调 `/api/v1/oauth/gdrive/callback`。

### 修正（Fixed）
- 对齐 OneDrive Client ID 必填引导文案与后端校验逻辑，消除空值误导。

---

## [v0.4.0] - 2026-11-27

### 新增（Added）
- **10,000 随机种子压力测试套件**：新增 `TestStressBidirectionalModel`（`OPENSYNC_STRESS_SEEDS=10000`）与 `make stress-10k`，覆盖全部 5 种网盘能力画像（`onedrive_gdrive`、`webdav`、`webdav_no_move`、`quark`、`crypt`）的并发双端扰动与中途崩溃恢复压测。
- **10 万文件规模性能基准**：新增 `TestScale100K`（`OPENSYNC_PERF_100K=1`）与 `make bench-100k`，验证 SQLite WAL 读写分离连接池与三树 Diff 在 10 万级条目下的扫描耗时与内存占用。
- **夜间压测 CI 流水线**：新增 `.github/workflows/stress.yml`（每日 UTC 19:00 / 北京时间 03:00 自动定时触发并支持 `workflow_dispatch` 手动触发），持续守护 `stress-10k` 与 `bench-100k`。
- **完整开源用户文档与教程体系**：
  - 全新开源主页 [README.md](README.md) 与贡献规范 [CONTRIBUTING.md](CONTRIBUTING.md)；
  - [Google Drive BYOC 配置教程](docs/GDRIVE_BYOC_GUIDE.md)（含发布应用防 7 天过期警示、PKCE 回调粘贴与 `rclone authorize` 导入）；
  - [WebDAV / OneDrive / 夸克网盘接入指南](docs/QUARK_AND_ONEDRIVE_GUIDE.md)；
  - [rclone crypt 独立解密恢复指南](docs/RCLONE_CRYPT_DECRYPT.md)。

### 变更（Changed）
- 双向三树同步引擎通过 10,000+ 随机种子压测与 10 万文件基准验证，达到开源生产可用标准。

---

## [v0.3.0] - 2026-11-20

### 新增（Added）
- **完整双向三树同步引擎（Phase 4）**：
  - `tree_baseline` / `tree_local` / `tree_remote` 三树 3×3 决策矩阵，完整覆盖 `bidirectional`、`upload_only`、`download_only` 三种模式。
  - 两阶段移动 / 改名识别：本地按 `(dev, ino)`、远端按 `remote_id` 归并 0 流量移动；支持互换环 `A ↔ B` 临时路径破环，以及 OneDrive 等大小写不敏感网盘的两步纯大小写改名。
  - 冲突安全保留机制：支持 `keep_both_rename_local`（默认，本地副本命名为 `name.conflict-YYYYMMDD-HHMMSS.ext`）、`local_wins`、`remote_wins`、`skip`；Modify-Delete 冲突默认保留修改方不静默丢数据。
  - **大量删除熔断（Mass Delete Guard）**：单轮计划删除文件 ≥ 50 且占比 ≥ 50%（可配置）时自动拦截并置为 `circuit_open`，需管理员显式审批放行。
  - **本地实时监听（`fsnotify`）**：内置 3 秒防抖、1 秒写入稳定性探测、带 TTL 的回声抑制集合（Echo Suppression Set）与 Linux `/proc/sys/fs/inotify/max_user_watches` 80% 配额告警降级。
  - 基于属性的随机化模型测试框架（`TestRandomizedSyncModel`），验证幂等性、字节级收敛、零静默数据丢失与中断可恢复 4 条不变量。

---

## [v0.2.0] - 2026-11-12

### 新增（Added）
- **React 18 + TypeScript + Semi Design 完整前端（Phase 3）**：
  - 五大核心页面：总览（`Dashboard`）、同步任务（`Tasks`）、网盘管理（`Remotes`）、冲突与日志（`Activity`）、系统设置（`Settings`），全部 `go:embed` 内嵌单二进制并适配 fnOS 网关子路径（`base: './'` + `HashRouter`）。
  - 4 大网盘专属配置向导：WebDAV 表单、OneDrive 设备码自动轮询卡片、Google Drive 3 步 BYOC PKCE 向导与 `rclone authorize` 导入页签、夸克 Cookie 校验与一键续期弹窗。
  - 内置 **rclone crypt 独立解密指南弹窗**，按当前网盘配置动态生成 `rclone.conf` 模板与可一键复制的解密命令。
  - 实时 WebSocket 推送（`WS /api/v1/ws`，500ms 节流广播活动传输进度、速率图表与任务状态变更）。
  - 集成 fnOS 官方 `@trimjs/web-app` SDK（支持 `pickSharedFile` 目录授权、`openAppSetting` 与主题同步）及后端 Open API `trim.file.getSharedAccessibleFolders`。
  - **脱敏诊断包导出**：`GET /api/v1/system/diagnostics` 生成 `.zip`（含系统信息、配置、任务、冲突、近期错误与日志尾部，自动正则抹除全部密码、Token、Cookie 与代理凭据）。
  - **自动维护清理循环**：每 12 小时按保留天数自动清理超期传输日志、运行批次与本地 `.opensync_trash/` 过期目录，支持设置页手动触发。

---

## [v0.1.1] - 2026-11-05

### 新增（Added）
- **夸克网盘洁净室后端（Phase 2，`internal/provider/quark`）**：
  - 严格基于 `drive-pc.quark.cn` 协议从零独立实现（Apache-2.0，零 AGPL 代码），同时注册为标准 `rclone` `fs.Fs` 驱动，与 `rclone crypt` 无缝兼容。
  - 浏览器 Cookie 鉴权与 `/1/clouddrive/member` 账号/空间校验；响应拦截器自动捕获 `Set-Cookie` 下发的新 `__puus` 并经 AES-256-GCM 加密回写 SQLite。
  - 单遍顺序读盘同时计算 `MD5 + SHA1`，支持三段式秒传（`upload/pre` → `upload/update/hash`）与阿里云 OSS 分片上传（`upload/auth` → `PUT` → `upload/finish`）。
  - 流式下载支持 `Range: bytes=<offset>-` 断点续传与下载直链自动申请。
  - 4096 条目并发安全 `path ↔ fid` LRU 缓存与异步任务轮询（`move` / `delete`）。
  - 保守默认 2.0 QPS 令牌桶限流、HTTP 429 指数退避（30s → 2m → 8m，上限 10m）及 401/403 `auth_expired` 自动熔断暂停。

---

## [v0.1.0] - 2026-10-28

### 新增（Added）
- **fnOS 原生工程底座与三大 rclone 后端（Phase 0 & Phase 1）**：
  - 原生 `.fpk` 打包模板（`run-as: package`、`allUsers: false`、`trim.file.sharedAccess`）与 GitHub Actions `x86` / `arm` 双架构静态二进制构建流水线。
  - Unix Socket 网关接入（`$TRIM_APPDEST/app.sock`）与 `AdminOnlyMiddleware`（生产模式强制校验 `X-Trim-Isadmin`，本地开发支持 `--dev` 模式）。
  - SQLite WAL 读写分离连接池（`modernc.org/sqlite`，写池单连接 + 读池 4 连接）、Schema v1 全部 10 张表自动迁移、`$TRIM_PKGETC/master.key` AES-256-GCM 凭据加密。
  - 按需裁剪引入 `rclone`（仅 `webdav`、`onedrive`、`drive`、`crypt`），通过内存 `SQLiteConfigStorage` 接管 `config.SetData`，彻底消除磁盘明文 `rclone.conf`。
  - **WebDAV**（Nextcloud / OwnCloud / OpenList / 标准 WebDAV，支持自签名证书开关与上传后 `Stat` 回写远端真实 mtime）。
  - **OneDrive**（国际版 / 21Vianet 世纪互联、Device Code Flow 设备码流、Microsoft Graph Delta 增量同步与 `410 Gone` 自动重扫、文件名合法性预检）。
  - **Google Drive**（BYOC 桌面应用 PKCE 授权流、`rclone authorize` Token 导入、Drive API v3 Changes 增量同步、共享云端硬盘支持、虚拟 Google Docs 跳过与同目录重名去重）。
  - 全局与单网盘级 `HTTP/HTTPS/SOCKS5` 代理配置与连通性测速。
  - 5 阶段拓扑执行器、单向同步（仅上传 / 仅下载）、全局与任务级带宽限速及原子临时文件落盘。
