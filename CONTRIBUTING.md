# 贡献指南（Contributing to opensync）

感谢你关注并参与 `opensync` 的开发！在提交 Issue 或 Pull Request 之前，请仔细阅读以下合规红线、本地开发流程与测试验收标准。

---

## 一、开源许可与洁净室合规红线（必读）

本项目采用 **[Apache License 2.0](LICENSE)** 开源。为了确保整个仓库（尤其是二进制分发 `.fpk`）不存在许可证传染风险，所有贡献必须严格遵守以下规则：

1. **严禁引入或复制 AGPL / GPL 代码**：
   - 夸克网盘驱动（`internal/provider/quark`）及任何未来新增的非官方协议驱动，**必须采用洁净室方式独立实现**。
   - **绝对禁止**从 OpenList、AList 或其他 AGPL-3.0 / GPL-3.0 协议项目中复制、改写或“参考搬运”源代码。
2. **依赖许可证白名单**：
   - 新增的 Go 模块（`go.mod`）或前端依赖（`web/package.json`）必须使用与 Apache-2.0 兼容的宽松开源协议（如 `MIT`、`Apache-2.0`、`BSD-2-Clause`、`BSD-3-Clause`、`ISC`、`MPL-2.0`）。
3. **严禁引入 `rclone/backend/all`**：
   - 为保持依赖可控，只允许按需空白引入所需 rclone 后端（当前为 `webdav`、`onedrive`、`drive`、`sftp`、`smb`、`crypt`、`dropbox`、`mega`、`pcloud`、`iclouddrive`），禁止引入 `github.com/rclone/rclone/backend/all`。
4. **安全与隐私底线**：
   - 任何测试夹具、日志样本或诊断报告中，严禁提交真实的 OAuth `client_secret`、`refresh_token`、网盘密码、夸克 `Cookie`（含 `__puus` / `__pus`）或加密密码。
   - 新增配置字段若包含敏感凭据，必须同步更新 `store.MaskRemoteSecrets` 与 `internal/api/handlers_phase3.go` 中的诊断包脱敏规则。

---

## 二、本地开发环境搭建

### 环境依赖

- **Go**：`1.26+`（参见 [go.mod](go.mod)）
- **Node.js**：`22+` 及 `npm`
- **Shell 工具**（修改 `fpk/` 或 `scripts/` 时）：`bash`、`python3`、`shellcheck`
- **fnpack CLI**（可选）：仅在本地产出最终 `.fpk` 文件时需要

### 常用开发命令

```bash
# 1. 安装前端依赖并首次构建嵌入式静态资源
make web-install
make web

# 2. 启动 Go 后端本地调试模式（默认监听 http://127.0.0.1:8080，跳过 X-Trim-Isadmin 校验）
make dev

# 3. 若需要指定本地可浏览/同步的测试目录，可直接启动：
mkdir -p /tmp/fncs-local
go run ./cmd/opensync --dev --listen 127.0.0.1:8080 --dev-folders /tmp/fncs-local

# 4. 前端热更新开发（另开终端，将 API 代理到 127.0.0.1:8080）
cd web && npm run dev
```

### 仓库核心目录速览

```text
opensync/
├── cmd/opensync/      # 程序入口、命令行参数与优雅停机
├── internal/
│   ├── api/               # REST API、WebSocket Hub、AdminOnly 中间件、脱敏诊断包
│   ├── config/            # 构建元信息、全局设置、AES-256-GCM 主密钥管理
│   ├── engine/            # 三树同步引擎（Scanner / Watcher / Diff / 5 阶段 Executor / 限速）
│   ├── fnos/              # fnOS Open API、目录沙箱校验、inotify 与回收站清理
│   ├── provider/          # rclone SQLiteConfigStorage、WebDAV/OneDrive/GDrive 适配与 Delta
│   │   └── quark/         # 夸克网盘洁净室独立实现（Apache-2.0）
│   ├── store/             # SQLite WAL 读写分离连接池、Schema 迁移与 Repository
│   └── webui/             # go:embed 前端构建产物
├── web/                   # React 18 + TypeScript + Vite + Semi Design 前端源码
├── fpk/                   # fnOS 打包清单、权限声明与生命周期脚本
├── scripts/               # stage-fpk.sh 与图标生成脚本
└── docs/                  # 设计文档与各云盘 / 解密用户教程
```

---

## 三、Pull Request 测试与验收要求

提交 PR 前，请根据改动范围完成以下本地验证（与 GitHub Actions CI 保持一致）：

### 1. 所有 PR 必跑

```bash
# Go 全量单元测试 + 数据竞态检测
go test -race ./...

# 前端 TypeScript 类型检查与生产打包（修改 web/ 时必跑）
cd web && npm run build
```

### 2. 涉及同步引擎 / 状态库改动必跑

若修改涉及 `internal/engine/`（三树 Diff、改名归并、冲突处理、执行器、Watcher、限速）或 `internal/store/`（Schema、批量读写、事务提交），请额外执行：

```bash
# 10,000 随机种子双向同步模型压测（校验幂等性、收敛性、零丢数据、崩溃恢复 4 条不变量）
make stress-10k

# 10 万文件规模 SQLite & Diff 性能与内存基准
make bench-100k
```

### 3. 涉及 `fpk/` 或 `scripts/` 改动必跑

```bash
bash -n fpk/cmd/main fpk/cmd/install_init fpk/cmd/uninstall_init scripts/stage-fpk.sh
shellcheck fpk/cmd/main fpk/cmd/install_init fpk/cmd/uninstall_init scripts/stage-fpk.sh
python3 -m json.tool fpk/config/privilege > /dev/null
python3 -m json.tool fpk/config/resource > /dev/null
python3 -m json.tool fpk/app/ui/config > /dev/null
make fpk-stage
```

---

## 四、提交规范与 Issue 反馈

- **Commit 风格**：推荐使用 Conventional Commits（例如 `feat(engine): ...`、`fix(quark): ...`、`docs(gdrive): ...`、`test(store): ...`），单次 PR 聚焦一个明确目标。
- **提交 Bug Issue**：
  1. 在 fnOS 中进入 **「系统设置 → 诊断与维护 → 导出脱敏诊断包 (.zip)」**，导出后确认无敏感隐私信息再随 Issue 附上。
  2. 注明 fnOS 版本、NAS 架构（`x86` / `arm`）、`opensync` 版本号、涉及的网盘类型与复现步骤。
  3. 若遇到双向同步一致性异常，请尽量提供失败的随机种子（`seed`）或最小目录复现用例，便于补充回归测试。
