# OpenSync D 组实现说明

本组覆盖 09、11、15、16、19、20，负责通知、配置备份、健康报告、待处理中心、凭据到期提醒和诊断包隐私导出。

## 实现入口

- `internal/notify/` 提供统一的 12 渠道通知驱动框架（钉钉、飞书/Lark、企业微信机器人、企业微信应用、Telegram、Bark、Server 酱、PushPlus、Gotify、ntfy、SMTP、通用 Webhook），含元数据 schema、严格 URL/域名校验、凭据绑定（`SecretBindings`）、`ClientPool` 代理客户端池和消息格式化。
- `internal/store/migrations.go` 的 29 号迁移创建持久通知事件、通知投递队列、通知设置和自动备份索引，后续迁移新增 `notification_channels`（v2 多渠道表）。
- `internal/store/notifications.go` 提供 v1->v2 幂等迁移、通知渠道 CRUD（本机主密钥加密 `secrets_enc`）、渠道健康度统计、投递队列查询/重试/清理、事件去重、已读标记、健康指标查询及自动备份元数据存储。
- `internal/api/handlers_d_features.go` 注册以下受保护接口。
  - `GET /api/v1/notifications?status=open|all`
  - `POST /api/v1/notifications/read`
  - `GET /api/v1/system/notification-providers`
  - `GET|PUT /api/v1/system/notification-settings`（v2 全局开关与默认事件订阅）
  - `GET|POST /api/v1/system/notification-channels`
  - `PUT|DELETE /api/v1/system/notification-channels/{id}`
  - `POST /api/v1/system/notification-channels/{id}/test`
  - `POST /api/v1/system/notification-channels/test`（草稿测试，不落库）
  - `POST /api/v1/system/notification-test`（应用内或指定已保存渠道 ID）
  - `GET|DELETE /api/v1/system/notification-deliveries`
  - `POST /api/v1/system/notification-deliveries/retry`
  - `GET /api/v1/system/health`
  - `GET /api/v1/system/pending`
  - `GET /api/v1/remotes/credential-expiry`
  - `GET|PUT /api/v1/system/config/auto-backup`
  - `POST /api/v1/system/config/auto-backup/run`
- `internal/api/notification_delivery.go` 将 WebSocket 事件接入持久状态刷新，按全局默认或单渠道事件覆盖路由投递任务。投递引擎按渠道串行保序、跨渠道并发（上限 4），支持 `direct` / 继承全局 / 自定义代理路由（`notify.ClientPool`），失败按指数退避重试，最多 12 次后保留 `last_error` 并置 `due_at=0` 供人工重试或清理，同时更新渠道健康度。
- `internal/api/handlers_phase3.go` 支持 `GET /api/v1/system/diagnostics?privacy=share`。分享模式对连接名称、本地路径、远端路径和日志中的同一路径使用一致代号。默认导出不回显凭据，原有秘密字段清理仍然执行。
- `internal/api/handlers_config_backup.go` 在 `include_settings: true` 的 `.osbak` 加密备份中同时包含 v2 通知全局设置和渠道配置/密钥（剔除运行期健康时间字段，避免状态刷新导致指纹误报），并在导入预览中仅返回数量元数据（`has_notifications`、`notification_channel_count`），导入时支持通过 `import_notifications` 单独控制是否覆盖通知配置。
- `cmd/opensync/main.go` 启动自动备份循环。循环每分钟检查周期，使用 `os.Root`、临时文件、同步、原子改名和写后解密校验。旧文件只在元数据、大小和 SHA-256 均匹配时轮换删除。
- `web/src/components/modals/NotificationSettingsPanel.tsx` 提供全局通知事件和渠道设置。
- `web/src/components/modals/AutomaticBackupPanel.tsx` 提供自动备份目录、周期、保留份数、独立恢复口令和立即执行入口。
- `web/src/components/modals/OperationsCenter.tsx` 和 `web/src/App.tsx` 提供待处理中心、历史通知、筛选和跳转。
- `web/src/components/tabs/OverviewTab.tsx` 展示连接下任务健康、连续失败、长期未成功、凭据有效期和自动刷新能力。
- `web/src/components/modals/GlobalSettingsModal.tsx` 增加通知页、自动备份入口和诊断包分享隐私选项。
- `web/src/lib/operationsApi.ts` 集中维护 D 组新接口和类型。

## 关键行为

通知事件按事件类型和业务键合并。已读只改变阅读状态，恢复事件会保留历史。渠道凭据通过现有本机主密钥加密后保存，API 只返回是否已配置。通知消息不写入完整路径和凭据。SMTP 强制校验主机、端口、地址和 TLS，Webhook 禁止携带 URL 用户信息或重定向。

保存自动备份设置和点击「立即备份」时复验 fnOS 管理员密码，定时执行无须保存管理员密码。自动备份不会把恢复口令放入 `.osbak` 或明文配置。备份目录必须是已授权目录，不能与任何同步任务目录相同、互为父子或嵌套。任务创建、编辑和导入也会检查已启用的自动备份目录。备份使用独立口令，写入后再次打开并校验内容，轮换只删除本策略登记且校验一致的文件。手动导出仍使用一次性输入口令。

更换 SMTP 主机、端口或用户名后须重新输入密码。任务级成功时间和连续失败次数只统计完整任务批次。迁移 31 从现存批次回填首次有效运行时间，排除取消和单文件重试。后续清理历史不会重置长期未成功提醒的计时起点。

健康报告区分启用任务、暂停任务、空闲、部分失败、错误、熔断和长期未成功。没有可靠成功时间时显示未知。计划时段外、暂停或等待首次恢复确认的任务不生成新的长期未成功提醒。退出计划时段不会关闭已有提醒。同一渠道的原始告警仍在重试时，恢复消息会等到告警投递完成后再发送。凭据到期只读取连接配置中可信的 RFC3339 元数据，未知有效期不会倒计时。

## 实际验证

- `web` 目录执行 `./node_modules/.bin/tsc --noEmit -p tsconfig.json`，通过。
- 使用项目声明的 Go 1.26 工具链和临时 `GOCACHE`、`GOMODCACHE` 执行 `go test ./internal/api ./internal/store ./cmd/opensync -run '^$'`，通过，覆盖 Go 编译和迁移初始化。
- `git diff --check` 通过。
- 集成复测执行 `go test -count=1 ./...`，26 个包通过。新增回归覆盖告警重试期间的恢复消息顺序、退出计划时段后保留告警及同步成功后解除告警。

## 未验证限制

- 当前未核实可稳定调用的 fnOS 原生通知中心接口。应用内沿用 WebSocket，站外渠道支持 Webhook、企业微信机器人和 SMTP。
- 需要真实授权目录的自动备份、真实 SMTP TLS、企业微信签名响应和重启后的外部投递仍需在可监听的 fnOS 测试设备验证。
