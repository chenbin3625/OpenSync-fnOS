# OpenSync-fnOS 与 Synology Cloud Sync 对比

## 研究口径

本文记录 v0.23.0 差距改进之前的功能和测试基线。已交付的改进见 [v0.23.0 更新日志](../CHANGELOG.md#v0230---2026-12-11)。

本文基于当前工作区中的 OpenSync-fnOS 源码、测试和实际运行结果，结合 Synology 当前公开规格、帮助中心、冲突 FAQ、文件属性说明、不同云服务限制说明、白皮书和发布日志整理。

OpenSync-fnOS 的结论以源码行为为准。Cloud Sync 是闭源软件，公开资料只能证明官方声明和可观察行为，不能证明其私有队列、锁、事务、重试和崩溃恢复实现。涉及 Cloud Sync 内部实现的内容均使用“公开资料显示”“官方未公开”这类表述。

本文比较的对象是 DSM 上的 Cloud Sync 文件同步任务，不包含 Hyper Backup、Synology Drive 的协作数据库能力，也不把 Cloud Sync 的同步结果当作备份版本系统。

## 结论摘要

| 维度 | OpenSync-fnOS | Synology Cloud Sync | 主要差异 |
| --- | --- | --- | --- |
| 设计重点 | 面向多种云盘和协议的通用同步引擎，强调可解释的三树差异、动作安全和可恢复执行 | 面向 DSM 的官方云服务连接器，强调 provider 适配、任务向导和官方生态 | OpenSync 更透明可调，Cloud Sync 的 provider 体验和产品集成更完整 |
| 同步方向 | 上传、下载、双向 | 上传、下载、双向 | 功能重合 |
| 变更检测 | 本地 fsnotify 增量、远端 Delta、局部目录扫描、周期全量校验 | 本地事件监控，远端按 provider 使用事件或轮询，具体内部实现未公开 | 两者都有事件加轮询思路，OpenSync 的回退条件和缓存路径可从代码确认 |
| 冲突模型 | baseline、local、remote 三树分类，支持保留双方、指定本地优先、远端优先、跳过 | 默认倾向保留本地修改，远端版本依赖云服务版本控制，非法同名会生成冲突副本 | OpenSync 的冲突类型和动作计划更细，Cloud Sync 的用户体验更偏自动保留副本 |
| 删除保护 | 删除策略、回收目录、版本捕获、批量删除熔断、根目录 inode 绑定 | 单向归档选项、provider 规则、冲突副本和任务级行为 | OpenSync 对误删有更多本地安全闸门，Cloud Sync 的归档语义更接近增量备份 |
| 传输恢复 | 支持 provider multipart、可选跨重启上传状态、下载 Range 续传和原子替换 | 官方明确文件修改按整文件重新同步，具体中断续传实现未公开 | OpenSync 在中断恢复和部分 provider 的分片上传上更有代码证据，不能据此推导 Cloud Sync 没有任何内部续传 |
| 局部修改流量 | 未见通用块级 delta。文件发生修改时通常仍上传完整文件，但中断可从分片或 Range 继续 | 官方明确没有增量更新，局部修改也要重新下载和同步整个文件 | 两者都不是通用块级同步，OpenSync 的优势主要是续传和 provider 分片，不是小范围内容补丁 |
| 一致性 | provider hash、ETag、ID、size、mtime，动作前再次校验版本，可选严格哈希 | 高级一致性检查比较 hash，能力依赖云服务属性 | OpenSync 的动作级前置校验更明确，Cloud Sync 的 hash 能力随 provider 变化 |
| 任务拓扑 | 当前检查代码未见单任务 one-to-many 抽象 | 白皮书支持一个本地目录同步到多个云目的地，当前规格支持一个连接多任务 | Cloud Sync 在多目的地和路径映射方面更强 |
| 过滤 | gitignore 风格规则、默认系统目录排除、最小和最大文件大小 | 文件类别、最大大小、文件名、扩展名黑名单和选择性同步 | Cloud Sync 的分类过滤 UI 更完整，OpenSync 的 glob 规则更适合精细路径控制 |
| 调度和并发 | 任务级并发、同 remote 队列、provider QPS pacer、任务和全局带宽桶 | 计划、轮询周期、连接级流量控制、任务优先级、并发文件数设置 | 两者都有调度和限速，OpenSync 对 429 的自适应行为可从代码核验 |
| 管理与恢复 | SQLite 持久化三棵树、动作队列、运行记录、冲突和版本历史 | DSM 管理界面、日志、Hyper Backup 备份任务设置 | OpenSync 的状态模型可审计，Cloud Sync 的运维整合更成熟 |

## 1. 架构与状态模型

### 1.1 OpenSync-fnOS

OpenSync 的核心是基线树、当前本地树和当前远端树的三树差异。`ComputeDiff` 先把三侧路径归一化，再分别计算本地和远端相对 baseline 的状态，最后生成确定性的动作列表。三树入口和路径集合构造见 [internal/engine/diff.go:27](/root/code/OpenSync-fnOS/internal/engine/diff.go:27) 至 [internal/engine/diff.go:118](/root/code/OpenSync-fnOS/internal/engine/diff.go:118)。

baseline 同时保存本地和远端的独立证据，包括 inode、size、mtime、hash、远端 ID、ETag 和远端表示大小。这样可以把本地明文元数据与加密远端的密文元数据分开比较，结构见 [internal/engine/types.go:101](/root/code/OpenSync-fnOS/internal/engine/types.go:101) 至 [internal/engine/types.go:125](/root/code/OpenSync-fnOS/internal/engine/types.go:125)。

这些状态落在 SQLite 的 `tree_baseline`、`tree_local`、`tree_remote` 三张表，并带有父路径、inode、远端 ID、扫描代次索引。表结构见 [internal/store/migrations.go:72](/root/code/OpenSync-fnOS/internal/store/migrations.go:72) 至 [internal/store/migrations.go:135](/root/code/OpenSync-fnOS/internal/store/migrations.go:135)。数据库采用一个写连接、四个读连接、WAL 和 `synchronous=NORMAL`，见 [internal/store/db.go:13](/root/code/OpenSync-fnOS/internal/store/db.go:13) 至 [internal/store/db.go:45](/root/code/OpenSync-fnOS/internal/store/db.go:45)。

动作计划单独写入 `sync_actions`。动作状态包括 pending、running、done、failed 和 skipped，运行结束或进程中断时会被明确收敛。表结构见 [internal/store/migrations.go:158](/root/code/OpenSync-fnOS/internal/store/migrations.go:158) 至 [internal/store/migrations.go:176](/root/code/OpenSync-fnOS/internal/store/migrations.go:176)。

### 1.2 Cloud Sync

Synology 的 DSM 6.1 白皮书公开了五个架构组件。统一同步框架、文件系统监控、事件或列表监控、Cloud Sync 数据库和 Web UI。白皮书明确本地使用 DSM Inotify，远端根据云服务能力使用事件或列表轮询，数据库记录同步文件状态以减少 API 和不必要传输。

公开资料没有描述 Cloud Sync 的三树字段、动作队列格式、事务提交顺序、线程锁或崩溃恢复算法。可以确认它也依赖本地数据库做一致性判断，无法据此断言它内部采用或没有采用与 OpenSync 相同的 baseline 结构。

来源：[Synology Cloud Sync White Paper](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)

## 2. 同步方向、任务拓扑与路径映射

OpenSync 的任务模型显式提供上传、下载和双向三种模式，并把冲突策略、删除策略、忽略规则、并发和带宽配置放在 `TaskSpec` 中，见 [internal/engine/runtime_iface.go:52](/root/code/OpenSync-fnOS/internal/engine/runtime_iface.go:52) 至 [internal/engine/runtime_iface.go:91](/root/code/OpenSync-fnOS/internal/engine/runtime_iface.go:91)。

OpenSync 当前检查范围内的任务是一个本地根目录和一个远端根目录之间的同步任务。代码中存在可选的后端目录复制接口 [internal/provider/backend.go:511](/root/code/OpenSync-fnOS/internal/provider/backend.go:511) 至 [internal/provider/backend.go:514](/root/code/OpenSync-fnOS/internal/provider/backend.go:514)，但未见把一个任务声明为一个本地目录到多个远端目的地的 one-to-many 连接拓扑。多个目的地需要由上层创建多个任务，且本地路径校验会约束任务之间的重叠关系。

Cloud Sync 当前规格支持双向、仅下载和仅上传。一个连接可包含多个任务，每个任务把一个云端目录和一个 NAS 目录绑定。白皮书还明确描述一个本地目录同步到多个云目的地的 one-to-many 场景，以及不同本地和远端目录之间的路径映射。Cloud Sync 的多任务和多目的地组织能力更接近官方备份与分发产品。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)；[Synology Cloud Sync White Paper](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)

## 3. 变更检测和扫描逻辑

### 3.1 本地变更

OpenSync 使用递归 fsnotify watcher。默认 debounce 为 3 秒，稳定性窗口为 1 秒，监听配额使用率阈值为 80%，单次最多跟踪 64 个正在写入的文件和 256 个脏相对路径，定义见 [internal/engine/watcher.go:18](/root/code/OpenSync-fnOS/internal/engine/watcher.go:18) 至 [internal/engine/watcher.go:35](/root/code/OpenSync-fnOS/internal/engine/watcher.go:35)。

事件到达后会过滤保留目录、应用 ignore 规则、执行 echo suppression，再将路径合并到 dirty 集合。事件过多时设置 overflow，调度器转向更宽的扫描。事件处理见 [internal/engine/watcher.go:619](/root/code/OpenSync-fnOS/internal/engine/watcher.go:619) 至 [internal/engine/watcher.go:718](/root/code/OpenSync-fnOS/internal/engine/watcher.go:718)。正在写入的文件会进行 size 和 mtime 稳定性探测，最多重试 30 次，见 [internal/engine/watcher.go:721](/root/code/OpenSync-fnOS/internal/engine/watcher.go:721) 至 [internal/engine/watcher.go:853](/root/code/OpenSync-fnOS/internal/engine/watcher.go:853)。

当监听覆盖完整、扫描代次没有变化且已有缓存时，OpenSync 只扫描 dirty 路径或直接复用本地树。dirty 路径超过上限、根目录被触碰、监听覆盖不完整或执行手动全量检查时会回退到完整本地扫描，见 [internal/engine/scheduler.go:1722](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:1722) 至 [internal/engine/scheduler.go:1798](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:1798)。

Cloud Sync 白皮书公开了本地 Inotify 监控和“实时”本地变更推送。当前帮助和规格页没有公开 debounce、稳定性探测、监听溢出阈值或本地事件丢失后的恢复算法。公开资料能够支持本地事件驱动这一层，不能和 OpenSync 的具体时间窗口直接等价。

来源：[Synology Cloud Sync White Paper](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)

### 3.2 远端变更

OpenSync 的 provider 能力包含 `SupportsDelta`、远端 ID、服务端移动、preferred hash、QPS 和默认并发。接口见 [internal/provider/backend.go:116](/root/code/OpenSync-fnOS/internal/provider/backend.go:116) 至 [internal/provider/backend.go:128](/root/code/OpenSync-fnOS/internal/provider/backend.go:128)。OneDrive、Google Drive、Huawei Drive 等实现了 Delta 能力，WebDAV、SFTP、SMB、S3 和许多国内网盘默认走列表扫描。

有 cursor 时，OpenSync 优先调用 `DeltaList`，把变更合并到缓存远端树。cursor 过期或变更无法安全映射时会回退完整 BFS。完整 BFS 前先建立新 cursor，使扫描期间发生的变更可由下一轮 Delta 重放。具体逻辑见 [internal/engine/scanner_remote.go:146](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:146) 至 [internal/engine/scanner_remote.go:201](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:201)。

对于不支持 Delta 的上传任务，OpenSync 会根据本地变化的父目录只刷新指定远端目录。完整 BFS 采用目录队列逐层 `List`，见 [internal/engine/scanner_remote.go:204](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:204) 至 [internal/engine/scanner_remote.go:220](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:220)，以及 [internal/engine/scanner_remote.go:698](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:698) 至 [internal/engine/scanner_remote.go:771](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:771)。

Cloud Sync 白皮书把云服务分成事件型 provider 和列表型 provider。当前帮助页允许设置 polling period，公开资料中的最大轮询周期为一天。它没有公开不同版本中具体 cursor、队列和分页实现，能确认的是远端“实时”体验依赖 provider 的事件能力或轮询周期。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)；[Cloud Sync Help](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync?version=7)；[Synology Cloud Sync White Paper](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)

### 3.3 OpenSync 的扫描回退成本

OpenSync 的默认 Delta 间隔为 120 秒，普通轮询间隔为 1800 秒，完整本地和远端校验默认间隔为 72 小时。调度和回退代码见 [internal/engine/scheduler.go:1299](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:1299) 至 [internal/engine/scheduler.go:1310](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:1310)，完整扫描判定见 [internal/engine/scheduler.go:80](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:80) 至 [internal/engine/scheduler.go:125](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:125)。

远端列表扫描自身最多重试 3 次，普通退避从 300 毫秒开始并尊重 Retry-After，见 [internal/engine/scanner_remote.go:39](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:39) 至 [internal/engine/scanner_remote.go:115](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:115)。

## 4. 差异计算、冲突和重命名

### 4.1 OpenSync 的三树差异

OpenSync 先分别判断本地和远端相对 baseline 是 created、modified、deleted、type changed 还是 unchanged，再组合成动作。文件类型冲突、同时改名、双方把同一源文件移动到不同目标、目录和文件互换都有单独路径，差异阶段见 [internal/engine/diff.go:105](/root/code/OpenSync-fnOS/internal/engine/diff.go:105) 至 [internal/engine/diff.go:150](/root/code/OpenSync-fnOS/internal/engine/diff.go:150)。

冲突策略包含保留双方并重命名本地副本、本地优先、远端优先和跳过。冲突类型包含同时修改、同时创建、修改与删除、类型不匹配和移动冲突，定义见 [internal/engine/types.go:44](/root/code/OpenSync-fnOS/internal/engine/types.go:44) 至 [internal/engine/types.go:72](/root/code/OpenSync-fnOS/internal/engine/types.go:72)。

动作执行严格分成目录创建、移动、传输、文件删除、目录删除五个阶段，定义见 [internal/engine/types.go:74](/root/code/OpenSync-fnOS/internal/engine/types.go:74) 至 [internal/engine/types.go:83](/root/code/OpenSync-fnOS/internal/engine/types.go:83)。执行器对冲突采用本地改名、冲突副本上传、远端原版落地或保留的组合动作。冲突会写入数据库并广播事件，见 [internal/engine/executor.go:318](/root/code/OpenSync-fnOS/internal/engine/executor.go:318) 至 [internal/engine/executor.go:369](/root/code/OpenSync-fnOS/internal/engine/executor.go:369)。

这套模型的代价是冲突处理可能放大 I/O。一个双向冲突可能包含一次本地改名、一次冲突副本上传和一次远端版本下载，冲突密集时吞吐下降是预期行为。

### 4.2 Cloud Sync 的公开冲突行为

Synology 帮助页说明本地和云端同时修改时会尽量保留本地改动。远端修改在云服务支持版本控制时保存为 revision。冲突 FAQ 说明 Cloud Sync 会复制并重命名冲突文件，命名通常带客户端名、时间和原因，例如 `CaseConflict`、`TypeConflict`、`TailCharacterConflict`、`WhiteSpaceConflict`。

公开资料能够确认“保留双方数据”和“冲突副本命名”这两个结果，未公开其内部是否采用三树比较、哪一侧先提交、如何保证多步操作的事务性。

来源：[Cloud Sync Help](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync?version=7)；[Cloud Sync File Conflict Resolution FAQ](https://kb.synology.com/en-af/DSM/tutorial/Cloud_Sync_file_conflict_resolution)

### 4.3 同名和大小写

OpenSync 会根据 provider 的大小写敏感能力、远端 ID、规范化路径和 NFC 冲突检查来生成逻辑路径。Google Drive 等允许同目录同名的 provider 会做去重处理，规范化后冲突会中止扫描而不是猜测合并，相关路径见 [internal/engine/scanner_remote.go:334](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:334) 至 [internal/engine/scanner_remote.go:357](/root/code/OpenSync-fnOS/internal/engine/scanner_remote.go:357)。

Cloud Sync 对 Google Drive 等允许重复名称的云服务会给同名文件追加序号。官方 FAQ 也把大小写、末尾空格、末尾句点和类型不同列为冲突原因。Cloud Sync 的处理更偏向让任务继续并产生可见冲突副本，OpenSync 更偏向在无法安全表示时停下来等待处理。

## 5. 删除、覆盖和操作前一致性

### 5.1 OpenSync 的删除保护

OpenSync 提供删除传播、仅放入本地回收目录和忽略删除三种策略，见 [internal/engine/types.go:54](/root/code/OpenSync-fnOS/internal/engine/types.go:54) 至 [internal/engine/types.go:61](/root/code/OpenSync-fnOS/internal/engine/types.go:61)。本地旧版本可由 VersionManager 在覆盖或删除前捕获，`trash_local` 会把文件移动到 `.opensync_trash`，防止同步错误直接丢失最后一个本地副本。

差异计算有 mass delete circuit breaker。默认至少 50 个文件且删除比例达到 50% 才触发，代码见 [internal/engine/diff.go:601](/root/code/OpenSync-fnOS/internal/engine/diff.go:601) 至 [internal/engine/diff.go:650](/root/code/OpenSync-fnOS/internal/engine/diff.go:650)。如果本地根目录 inode 发生变化，或本地目录为空但远端存在大量待删文件，也会停止执行并要求确认，相关路径见 [internal/engine/scheduler.go:1942](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:1942) 至 [internal/engine/scheduler.go:1944](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:1944)。

远端写操作默认会重新 Stat 并比较远端 ID、父目录 ID、size、ETag、hash 和 mtime。远端删除还会验证目录为空，见 [internal/provider/mutation.go:30](/root/code/OpenSync-fnOS/internal/provider/mutation.go:30) 至 [internal/provider/mutation.go:93](/root/code/OpenSync-fnOS/internal/provider/mutation.go:93)。这可以防止扫描完成后被其他程序修改的对象被覆盖，代价是动作前可能多出一次 Stat 或 List 请求。

### 5.2 Cloud Sync 的删除与归档

Cloud Sync 在单向同步中提供不删除目标的 data archive 语义，适合把同步任务作为增量式云端归档。当前规格和白皮书都公开了这一能力。

Cloud Sync 的删除行为会受 provider 规则影响。官方发布日志显示，Dropbox Team Space 在部分版本中把从 NAS 删除的团队目录改为云端归档，Backblaze Object Lock 还可能使远端删除在 retention 期间持续重试。Cloud Sync 公开帮助也说明任务暂停后 NAS 重启会自动恢复。

这些行为说明 Cloud Sync 的删除语义与云厂商的版本、对象锁和团队空间模型耦合较深。它的优势是官方适配，限制是同一删除动作在不同云服务上可能表现不同。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)；[Cloud Sync Help](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync?version=7)；[Cloud Sync Release Notes API](https://www.synology.com/api/releaseNote/findChangeLog?identify=CloudSync&lang=enu)

## 6. 哈希、一致性和误判风险

### 6.1 OpenSync 的哈希策略

OpenSync 默认优先使用 provider preferred hash。对于本地树，文件 identity、size、mtime 和 hash 会从 `tree_local` 缓存复用。baseline 中 size 相同但 mtime 或 inode 漂移时，才触发 Level 1 lazy hash，见 [internal/engine/scanner_local.go:385](/root/code/OpenSync-fnOS/internal/engine/scanner_local.go:385) 至 [internal/engine/scanner_local.go:440](/root/code/OpenSync-fnOS/internal/engine/scanner_local.go:440)。

当本地和远端文件 size 相同且远端有可比较 hash 时，OpenSync 会按需读取本地内容做跨侧 hash，避免把内容相同的文件误报成冲突或重复传输，见 [internal/engine/scanner_local.go:702](/root/code/OpenSync-fnOS/internal/engine/scanner_local.go:702) 至 [internal/engine/scanner_local.go:815](/root/code/OpenSync-fnOS/internal/engine/scanner_local.go:815)。哈希过程中会在开始和结束时检查 size 与 mtime，防止并发修改导致陈旧 hash 写入快照，见 [internal/engine/scanner_local.go:818](/root/code/OpenSync-fnOS/internal/engine/scanner_local.go:818) 至 [internal/engine/scanner_local.go:874](/root/code/OpenSync-fnOS/internal/engine/scanner_local.go:874)。

OpenSync 的严格哈希校验默认关闭。对于没有 hash 的 provider，代码仍可能使用 size 和 mtime 做变更判断。同 size、同 mtime 的内容替换在没有 inode 或 hash 证据时存在漏检窗口。打开 `StrictHashVerification` 后，无 hash 的 create-create 情况会升级为冲突，而不是静默收敛，选项定义见 [internal/engine/types.go:195](/root/code/OpenSync-fnOS/internal/engine/types.go:195) 至 [internal/engine/types.go:212](/root/code/OpenSync-fnOS/internal/engine/types.go:212)。

### 6.2 Cloud Sync 的 hash 能力是 provider 相关的

Cloud Sync 的高级一致性检查会比较云端和 NAS 的 hash、size、mtime，但前提是云服务提供可用的 hash 属性。官方属性表显示，Dropbox、WebDAV、部分 S3 兼容服务和部分对象存储的 hash 或 mtime 能力并不一致。多段上传对象可能没有 hash，Baidu 和 Azure 还曾出现错误 hash 导致重复下载或反复同步。

因此，Cloud Sync 的“高级一致性检查”不是所有云服务都具有相同强度。OpenSync 也受 provider 能力影响，但它把 `PreferredHash`、`SupportsDelta`、`SupportsSetModTime` 等能力暴露成代码级 capability，差异更容易在执行前看到。

来源：[Cloud Sync Supported File Attributes](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync_supported_file_attributes?version=7)；[Cloud Sync Help](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync?version=7)

## 7. 传输粒度、断点续传和局部修改性能

### 7.1 两者都没有被公开证明支持通用块级同步

OpenSync 当前代码没有通用的块级内容 delta 算法。文件被判定为修改后，动作仍然是完整 upload 或完整 download。OpenSync 的优化集中在以下几层。

- 远端支持 multipart 时，单个文件可以按 provider 分片并行上传。
- 上传状态可写入 `upload_resume`，非 crypt、非 compression 任务可在进程重启后让 provider 继续 multipart 会话。
- 下载会把数据写入确定性的临时文件。远端 hash 可用且 provider 支持 Range 时，会按临时文件大小从 offset 继续下载。
- 上传时用 tee reader 在传输路径上计算 hash，避免额外一次完整本地读取。

上传断点状态的注入条件见 [internal/engine/executor.go:1850](/root/code/OpenSync-fnOS/internal/engine/executor.go:1850) 至 [internal/engine/executor.go:1863](/root/code/OpenSync-fnOS/internal/engine/executor.go:1863)。下载 Range、临时文件、size 和 hash 校验见 [internal/engine/executor.go:2022](/root/code/OpenSync-fnOS/internal/engine/executor.go:2022) 至 [internal/engine/executor.go:2141](/root/code/OpenSync-fnOS/internal/engine/executor.go:2141)。

Cloud Sync 当前规格明确写明不执行增量更新。文件只修改一部分时，仍需重新下载和同步整个文件。当前规格还支持部分对象存储调整 upload/download part size，管理员可以设置同时上传和下载的文件数，但官方没有公开其断点状态、分片校验和崩溃恢复细节。

因此，大文件在网络中断后继续传输这一场景，OpenSync 在支持 multipart 或 Range 的 provider 上有更明确的代码优势。大文件只改动很小一段这一场景，两者都不能据此宣称只传输变化块。Cloud Sync 的整文件重传边界是官方明确限制，OpenSync 的整文件修改行为是当前代码模型的直接结果。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)

### 7.2 crypt 和 compression 的性能代价

OpenSync 对 crypt 或 compression 任务关闭跨重启上传 resume，因为远端表示已经不是可直接复用的明文 multipart 布局。下载时也不会把远端密文或压缩表示的 size 与本地明文 size 直接比较，相关条件见 [internal/engine/executor.go:1854](/root/code/OpenSync-fnOS/internal/engine/executor.go:1854) 至 [internal/engine/executor.go:1857](/root/code/OpenSync-fnOS/internal/engine/executor.go:1857)，以及 [internal/engine/executor.go:2119](/root/code/OpenSync-fnOS/internal/engine/executor.go:2119) 至 [internal/engine/executor.go:2124](/root/code/OpenSync-fnOS/internal/engine/executor.go:2124)。

Cloud Sync 公开支持客户端 AES-256 加密和压缩，并提供 Windows/Linux 解密工具。历史白皮书说明每个文件使用随机 AES 会话密钥，再由 RSA 密钥和用户主密码保护。官方基准指出，强 CPU 设备主要受网络或磁盘限制，低端设备开启加密后可能受 CPU 限制。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)；[Synology Cloud Sync White Paper](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)

## 8. 并发、限速、QPS 和资源模型

### 8.1 OpenSync 的两层并发

OpenSync 的传输阶段使用有界 worker pool。任务并发优先采用 `TaskSpec.Concurrency`，否则使用 provider 默认并发，再由 AdaptivePacer 根据远端状态缩放，见 [internal/engine/executor.go:454](/root/code/OpenSync-fnOS/internal/engine/executor.go:454) 至 [internal/engine/executor.go:496](/root/code/OpenSync-fnOS/internal/engine/executor.go:496)。目录创建、移动和删除阶段仍按顺序执行，避免目录依赖和改名环路造成状态破坏。

调度器还按 `remote_id` 建立远端级队列。同一远端的任务会按 high、medium、low 优先级排队，`syncFoldersPerRemote` 默认 1、上限 3，见 [internal/engine/scheduler.go:801](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:801) 至 [internal/engine/scheduler.go:840](/root/code/OpenSync-fnOS/internal/engine/scheduler.go:840)。不同远端可以并行，同一账号的任务不会无限叠加。

AdaptivePacer 是远端级 QPS、429 冷却、AIMD 和 transfer slot 的共享协调器。出现 429 时会降低 QPS、设置冷却时间，并把有效并发降到 1，见 [internal/provider/pacer.go:184](/root/code/OpenSync-fnOS/internal/provider/pacer.go:184) 至 [internal/provider/pacer.go:207](/root/code/OpenSync-fnOS/internal/provider/pacer.go:207)，以及 [internal/provider/pacer.go:309](/root/code/OpenSync-fnOS/internal/provider/pacer.go:309) 至 [internal/provider/pacer.go:371](/root/code/OpenSync-fnOS/internal/provider/pacer.go:371)。

带宽限速采用任务级和全局级两个 token bucket。读流会同时受两层限制，并按真实读字节计入进度，见 [internal/engine/throttle.go:18](/root/code/OpenSync-fnOS/internal/engine/throttle.go:18) 至 [internal/engine/throttle.go:62](/root/code/OpenSync-fnOS/internal/engine/throttle.go:62)，以及 [internal/engine/throttle.go:150](/root/code/OpenSync-fnOS/internal/engine/throttle.go:150) 至 [internal/engine/throttle.go:263](/root/code/OpenSync-fnOS/internal/engine/throttle.go:263)。

### 8.2 Cloud Sync 的公开并发和限速

当前规格页允许管理员设置并发上传和下载文件数，范围为 1 到 20。流量控制可设置上传和下载带宽，帮助页说明同一连接下的多个任务共享连接级流量控制。公开资料没有说明单文件 worker、provider 级分片 worker、全局内存预算和 429 AIMD 逻辑。

Cloud Sync 的白皮书给出过历史基准。20 个 5 GB 大文件使用 3 个并发传输，100,000 个 1 MB 小文件使用 10 个并发传输。5 GB 文件在 1 GbE WebDAV 测试环境中约 13.3 分钟。白皮书版本是 DSM 6.1 和 Cloud Sync v0858，不能当作当前 DSM 7.4 的固定吞吐承诺。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)；[Synology Cloud Sync White Paper](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)

### 8.3 OpenSync 的代码侧基准

当前本机执行的 `TestScale100KComputeDiff` 使用 5000 文件和 1000 目录。steady state 差异计算约 40 ms，incremental churn 约 31 ms，生成 870 个动作和 20 个冲突。这个测试只测内存中的差异模型，不包含云端 API、磁盘传输和网络。

当前本机执行的 SQLite 树测试中，5000 文件的 `ReplaceLocalTree` 约 36 ms，`LoadLocalTree` 约 9 ms，`BatchUpdateBaseline` 约 43 ms，`LoadBaseline` 约 13 ms，500 个变更加 100 个裁剪的增量写约 59 ms。checkpoint 后数据库约 3.02 MB，WAL 峰值约 4.31 MB。这个结果说明状态层有批量写和增量裁剪路径，不能换算成端到端同步速度。

## 9. 过滤、路径和元数据语义

OpenSync 默认排除 `.DS_Store`、`@eaDir`、`#recycle`、`.opensync.tmp.*`、`.opensync_trash` 等系统或引擎路径，并支持 gitignore 风格的规则、否定规则、目录规则和 `**`。文件还可以设置最小和最大 size。当前检查范围内未见按音乐、视频、图片、文档、Google Docs 或 Box Docs 分类的内建黑名单。

本地扫描会跳过 symlink、socket、pipe 和设备节点，权限错误会保留 baseline 并标记 Skipped，避免因为一次权限问题触发远端删除。路径还支持可选 NFC 规范化，并在规范化后发生同名冲突时停止扫描。

Cloud Sync 当前规格支持文件类型、最大大小、文件名、扩展名黑名单和选择性同步。不同云服务帮助页还列出了更严格的通用限制，包括路径长度、文件名长度、末尾句点和空格、系统目录、回收站目录、挂载点、外部存储和 bind mount。Cloud Sync 公开说明通常不保留 UNIX 权限、Windows ACL 和 Mac 扩展属性，多数 provider 也不能完整保留 mtime。

Cloud Sync 对 NFD 文件名可在部分 provider 上下载后转换为 NFC。OpenSync 的 NFC 逻辑更偏向在本地和远端树中建立稳定逻辑路径，Cloud Sync 的 NFD→NFC 功能更偏向 provider 兼容性开关。

来源：[Cloud Sync Technical Specifications](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)；[Working with Different Cloud Services](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync_working_with_different_cloud?version=7)

## 10. 可靠性、重试和崩溃恢复

### 10.1 OpenSync

远端扫描最多尝试三次。动作执行默认最多三次，普通退避为 500 ms 和 1500 ms，RateLimitError 使用 Retry-After 并接入共享 pacer，代码见 [internal/engine/executor.go:1098](/root/code/OpenSync-fnOS/internal/engine/executor.go:1098) 至 [internal/engine/executor.go:1181](/root/code/OpenSync-fnOS/internal/engine/executor.go:1181)。连续 rate limit 会打开运行级短路，后续动作延迟到下一轮。

每个动作成功后提交 baseline 和传输日志。进程启动时，未完成 run 会被标记为 cancelled，未确认的 action 会被标记为 skipped，远端 cursor 会清空，下一轮依赖三树重新扫描和重算，见 [internal/store/runs.go:169](/root/code/OpenSync-fnOS/internal/store/runs.go:169) 至 [internal/store/runs.go:215](/root/code/OpenSync-fnOS/internal/store/runs.go:215)。

这套恢复策略保证状态不会把未完成动作误当成成功，但它不是通用 action-level checkpoint。目录移动、删除、冲突多步操作发生崩溃后，主要依赖下次扫描和临时路径恢复，无法从 `sync_actions` 精确跳到任意一条中间动作继续。

### 10.2 Cloud Sync

公开帮助和规格页没有给出统一的重试次数、退避算法、动作事务和崩溃恢复协议。官方发布日志反复修复 OAuth 变化、错误 hash、重复同步、OneDrive OOM、休眠影响、WebDAV 连接失败、Box 大文件上传和 provider API 变更。这些日志表明 Cloud Sync 的稳定性会随云厂商接口和文件属性变化而演进。

Cloud Sync 可以通过 Hyper Backup 备份和恢复任务与设置，这解决了配置恢复问题。它不等于公开了每个文件动作的崩溃恢复细节。

来源：[Cloud Sync Release Notes API](https://www.synology.com/api/releaseNote/findChangeLog?identify=CloudSync&lang=enu)；[Cloud Sync Help](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync?version=7)

## 11. 不足点和风险点

### 11.1 OpenSync-fnOS 当前不足

1. **未见 one-to-many 任务拓扑。** 当前检查代码以一个本地根目录和一个远端根目录为基本任务，未见把单个任务声明成多个远端目的地的统一配置模型。需要多个目的地时，状态、限速和冲突会分散到多个任务。

2. **未见按文件类别过滤器。** OpenSync 当前是 glob、目录规则和 size 过滤。Cloud Sync 的音乐、视频、图片、文档、Google Docs 和 Box Docs 类别过滤更适合家庭和办公用户直接配置。

3. **provider 能力差异很大。** `SupportsDelta=false` 的 provider 仍需要目录 BFS 或局部 List。WebDAV、SFTP、SMB、S3 和多数国内网盘的远端变更发现成本与目录规模线性相关。

4. **crypt 和 compression 会削弱恢复能力。** 这两类任务不能使用明文 multipart resume，下载也不能直接用明文 size 和 hash 做完整校验。大文件失败后的恢复成本更高。

5. **没有统一的全局内存预算。** 文件级 worker、provider 分片 worker 和分片缓冲可以叠加。高并发、大 part size 和多个任务同时运行时，代码中没有统一的 byte-memory backpressure。

6. **动作队列不是完整断点系统。** `sync_actions` 能审计动作状态，但中断后主要依赖重扫和重算。跨目录移动、删除和冲突的中间状态不能普遍从动作队列精确恢复。

7. **watcher 有固定容量阈值。** dirty file 64、dirty path 256 和 inotify 80% 配额是明确上限。高频批量变更或超大目录会退化为更宽扫描，延迟和 API 成本会突然增加。

8. **无 hash provider 的误检和漏检窗口。** 默认严格哈希关闭，某些 provider 只能依赖 size 和 mtime。启用严格模式后会增加冲突，关闭严格模式后又保留同 size 同 mtime 漏检风险。

9. **mass-delete guard 对小规模灾难性删除不生效。** 默认至少 50 个文件才会触发数量门槛。小于 50 个文件的整目录删除仍依赖根目录 inode、权限跳过和人工检查。

10. **服务端批处理抽象有限。** 通用 `Backend` 主要提供单路径 List、Stat、Put、Open、Mkdir、Delete、Move 和 DeltaList。没有统一的批量移动、批量删除和批量列举接口，大量小文件的请求数受 provider 适配器实现影响。

### 11.2 Cloud Sync 当前可见的不足

1. **文件修改按整文件重传。** 官方规格明确没有增量更新。大文件局部修改会产生完整的上传或下载流量。

2. **高级一致性依赖云端属性。** hash、mtime、ETag 和多段上传属性由 provider 决定。不同云服务的检查强度不一致，错误 hash 可能导致重复同步。

3. **路径和元数据兼容性较严格。** 路径长度、文件名字符、挂载点、外部存储、末尾空格和句点都有 provider 相关限制。UNIX 权限、Windows ACL、Mac 扩展属性和多数 mtime 不会完整保留。

4. **连接级流量共享会影响任务间隔离。** 同一连接下多个任务共享流量控制，单个任务的带宽预算和全局连接预算不能完全独立。

5. **暂停状态有重启语义差异。** 官方规格说明暂停连接在 NAS 重启后会自动恢复，运维人员需要再次手动暂停。

6. **冲突结果可能产生大量副本。** 自动复制重命名能够避免数据丢失，但冲突密集时会增加存储占用、人工清理和后续再同步成本。

7. **官方 provider 适配带来版本耦合。** 发布日志持续修复 OAuth、目录顺序、重复文件、错误 hash、OOM、休眠、WebDAV、Box 和 Dropbox Team Space 行为。稳定性依赖 Synology 对云厂商 API 的持续跟进。

8. **公开资料缺少内部可审计性。** 用户可以看到日志和任务状态，但无法从产品资料核验具体重试次数、动作提交顺序、内存预算、事务边界和崩溃恢复路径。

## 12. 按使用场景的判断

### 大文件和不稳定网络

OpenSync 在 provider 支持 multipart、Range 和 resume 状态时，更容易把中断成本限制在未完成分片或未完成下载尾部。Cloud Sync 的公开限制是文件修改必须整文件重新同步，官方没有公开中断恢复的等价细节。

### 大量小文件

OpenSync 的差异计算和 SQLite 元数据写入在本机测试中较快，但目录创建、移动、删除和远端列表请求仍是主要成本。Cloud Sync 的并发文件数可调，官方 provider 适配和连接级调度更成熟。两者最终吞吐都会受到云服务 QPS、目录分页和元数据 API 延迟影响。

### 高频本地写入

OpenSync 会等待 debounce 和稳定性窗口，写入爆发超过 dirty 上限后转宽扫描。Cloud Sync 公开说明本地使用事件通知，未公开事件合并和溢出细节。需要比较实际延迟时应使用同一目录规模和同一 provider 做实测。

### 双向协作和冲突

OpenSync 更适合需要明确选择本地优先、远端优先、保留双方、跳过和人工处理的场景。Cloud Sync 更适合希望冲突自动产生副本、尽量继续同步并依赖云服务版本控制的场景。

### 多云分发和归档

Cloud Sync 的 one-to-many、连接多任务、data archive 和官方解密工具更完整。OpenSync 当前代码更适合作为单任务、多 provider、可审计执行引擎，多个目的地需要上层额外编排。

## 13. 建议的公平性能测试口径

如果要得到可用于选型的数字，建议把以下变量固定后分别测试 OpenSync 和 Cloud Sync。

1. 相同 NAS CPU、内存、磁盘阵列和网络链路。
2. 相同 provider、相同远端目录、相同 OAuth 或 WebDAV 身份。
3. 5 GB 大文件、100 MB 中等文件、1 MB 小文件三组数据。
4. 初次同步、单次局部修改、批量新增、批量删除、目录重命名和双向冲突六类工作负载。
5. 本地事件到远端可见、远端变化到本地落盘、失败重试完成、进程重启恢复四个延迟指标。
6. 云 API 请求数、实际传输字节、磁盘读写、CPU、内存峰值、WAL 或数据库增长量。
7. 分别测试明文、客户端加密、压缩、无 hash、错误 hash、无 Delta 和限速触发。

OpenSync 的代码侧基准只能回答差异模型和状态库的开销。Cloud Sync 白皮书的历史基准只能作为背景，不能替代同机同 provider 的当前版本实测。

## 14. 证据与资料来源

### OpenSync-fnOS 代码

- [同步差异与五阶段动作](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/diff.go)
- [同步类型、冲突、删除和 baseline](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/types.go)
- [调度、远端队列、Delta 和局部扫描](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/scheduler.go)
- [本地和远端扫描](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/scanner_local.go) 与 [远端扫描实现](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/scanner_remote.go)
- [执行器、重试、上传、下载和恢复](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/executor.go)
- [本地 watcher](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/engine/watcher.go)
- [provider 能力与统一 Backend](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/provider/backend.go)
- [远端动作前版本校验](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/provider/mutation.go)
- [SQLite 状态树和动作队列](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/store/migrations.go) 与 [中断恢复](https://github.com/chenbin3625/OpenSync-fnOS/blob/main/internal/store/runs.go)

### Synology Cloud Sync 资料

- [Cloud Sync Technical Specifications DSM 7.4](https://www.synology.com/en-global/dsm/7.4/software_spec/cloud_sync)
- [Cloud Sync Help DSM 7](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync?version=7)
- [Supported File Attributes](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync_supported_file_attributes?version=7)
- [Working with Different Cloud Services](https://kb.synology.com/en-global/DSM/help/CloudSync/cloudsync_working_with_different_cloud?version=7)
- [File Conflict Resolution FAQ](https://kb.synology.com/en-af/DSM/tutorial/Cloud_Sync_file_conflict_resolution)
- [Synology Cloud Sync White Paper based on DSM 6.1](https://global.download.synology.com/download/Document/Software/WhitePaper/Package/CloudSync/All/enu/Synology_Cloud_Sync_White_Paper-Based_on_DSM-6.1.pdf)
- [Cloud Sync Release Notes API](https://www.synology.com/api/releaseNote/findChangeLog?identify=CloudSync&lang=enu)

发布日志 API 的内容按抓取日 2026-12-10 记录。发布日志用于说明 provider 适配和历史问题类型，不用于推断 Cloud Sync 的私有内部实现。

## 15. 实际验证

本报告生成前在当前工作区运行了以下命令。

```text
go test ./internal/engine ./internal/store
go test ./internal/engine -run TestScale100KComputeDiff -count=1 -v
go test ./internal/store -run TestScale100KSQLiteTrees -count=1 -v
```

三组命令均通过。测试使用当时的 OpenSync-fnOS 工作区。
