# 端到端性能基准

本目录的基准用于衡量 OpenSync 在**真实同步链路**上的性能：真实 SQLite 状态库、真实扫描/差异/执行器、真实 rclone provider 栈，以及一个进程内启动的磁盘型 WebDAV 服务端。它不依赖任何外部网盘账号，但覆盖网络（本机回环）、磁盘、数据库与云端 API 开销，因此可用于与 Cloud Sync 对比、发现性能回归。

普通 `go test ./...`、`go build ./...` **不会**编译或运行本基准：所有 runner 与场景代码都带 `//go:build e2e_bench` 构建标签。只有不涉及真实同步的报告计算逻辑（中位数、波动率、回归对比、JSON 读写）随普通测试运行。

## 一条命令运行全部基准

```bash
# 快速自检（约 10 秒）
go run -tags e2e_bench ./cmd/perfbench --scale=smoke --out=perf-report-smoke.json

# CI 规模，连续 3 次并检查 10% 波动阈值（推荐）
make bench-e2e
# 等价于：
go run -tags e2e_bench ./cmd/perfbench --scale=ci --runs=3 --out=perf-report.json

# 验收规模：5 GiB 大文件 + 100 MiB 中文件 + 1 万个 1 MiB 小文件
make bench-e2e-full
```

> 首次编译前需要已有前端产物（仓库常规构建同样依赖）：`make web`，或从已构建的工作区复制 `internal/webui/dist/`。

## 规模预设与参数

| 预设 | 大文件 | 中文件 | 小文件 | 用途 |
| --- | --- | --- | --- | --- |
| `full` | 5 GiB | 100 MiB | 10000 × 1 MiB | 验收 / 发布前基准（占盘约 30 GiB） |
| `ci` | 128 MiB | 8 MiB | 400 × 64 KiB | CI、日常回归 |
| `smoke` | 8 MiB | 1 MiB | 40 × 16 KiB | 快速自检 |

所有维度都可以用参数覆盖，例如 `--large-size=1GiB --small-count=2000 --small-size=256KiB`。大文件对象不进入内存，WebDAV 服务端流式写入磁盘。

## 场景

| 场景名 | 说明 | 数据集 |
| --- | --- | --- |
| `first_sync` | 空远端首次全量同步 | 大 + 中 + 小 |
| `partial_modify` | 本地修改中文件与 10% 小文件、远端修改另外 10% 小文件后的增量同步 | 中 + 小 |
| `batch_add` | 批量新增 10% 小文件 | 小 |
| `batch_delete` | 本地批量删除 20% 小文件并传播到远端 | 小 |
| `dir_rename` | 本地目录改名，验证服务端逐个文件移动 | 小 |
| `conflict_both` | 同一批文件两侧同时修改，验证 keep-both 冲突副本 | 小 |
| `restart_recovery` | 初始同步后模拟进程退出（含未完成批次），重启恢复后验证幂等与增量同步 | 大 + 小（≤200 个） |

除 `first_sync` 外，每个场景都会先执行一次**不计入指标**的初始同步，把环境带到稳定基线，然后才开始采样。

## 指标

每次场景运行都会记录：

| 字段 | 含义 |
| --- | --- |
| `duration_ms` | 场景被测阶段的墙钟耗时 |
| `api_requests` | 服务端收到的 HTTP 请求数（只统计被测阶段，不含准备/初始同步） |
| `bytes_up` / `bytes_down` | WebDAV 服务端实际读写的请求/响应负载字节（只统计被测阶段） |
| `cpu_seconds` | 进程用户态 + 内核态 CPU 时间增量 |
| `peak_rss_mb` | 场景期间进程常驻内存峰值（20 ms 采样） |
| `db_growth_bytes` | SQLite 主库 + WAL + SHM 的文件增长量 |

每个场景重复 `--runs` 次，报告同时保存**全部样本**与各指标**中位数**。每次样本都使用全新的临时目录、SQLite 库与 WebDAV 服务端，避免状态与缓存串扰。指标只覆盖被测阶段；文件生成、初始同步、清理都不计入。

## 稳定性（验收标准 2）

连续运行 3 次时，报告的 `duration_spread_pct` 为：

```text
(max(耗时) - min(耗时)) / median(耗时) × 100%
```

默认上限 10%（`--max-spread=10`）。任一场景超限时，控制台以红色标出该场景的波动列并打印警告，命令以非零状态退出；需要继续时使用 `--allow-unstable`。

建议使用 `--scale=ci` 做稳定性验收：更小的 `smoke` 规模下，固定开销（rclone pacer 的 10 ms 间隔、进程调度）占比过高，个别场景可能出现超过 10% 的噪声。

## 与上一版本对比（验收标准 3）

```bash
# 1. 在上一版本上生成基线
git checkout v0.20.0
go run -tags e2e_bench ./cmd/perfbench --scale=ci --runs=3 --label=v0.20.0 --out=baseline-v0.20.0.json

# 2. 回到新版本运行，并指向基线
git checkout -
go run -tags e2e_bench ./cmd/perfbench --scale=ci --runs=3 \
  --label=v0.21.0 --baseline=baseline-v0.20.0.json \
  --out=perf-report.json --compare-out=perf-comparison.json
```

对比规则：

- 按场景名匹配，逐项比较耗时、CPU、内存峰值、API 请求数、上传/下载字节、数据库增长；
- 某项相对基线增长超过 20%（`--threshold=20`）即标记回归，控制台整行输出 **红色** 的 `← 回归`；`--compare-out` 写出的 JSON 中对应 `regression: true`；
- 基线缺失的场景会明确提示，而不是静默跳过；
- 基线指标为 0 时（例如没有下载）不参与百分比判定，避免除零噪声。

## 开发与验证

```bash
# 只跑报告/对比逻辑（普通 go test）
go test ./internal/perfbench/

# 跑端到端 smoke 集成测试（需要 e2e_bench 标签）
go test -tags e2e_bench ./internal/perfbench -run TestEndToEndBenchmarkSmokeAllScenarios -v

# 全仓测试与静态检查（e2e_bench 代码不在默认编译范围内）
go test ./...
go vet ./...
go vet -tags e2e_bench ./internal/perfbench ./cmd/perfbench
```

## CI 建议

- 常规 CI：`make bench-e2e-smoke`（快速验证链路），或 `--scale=ci --runs=1` 只做趋势记录；
- 夜间/发布：`--scale=ci --runs=3 --baseline=<上一版本报告>`，自动标红回归；
- `full` 规模需要约 30 GiB 临时磁盘（本地 + 远端各一份），单次运行通常需要数十分钟到一小时以上，不适合共享 CI；
- 基准对机器频率、磁盘与后台负载敏感，比较时请使用同一台机器与同一规模；测量期间请避免同时运行其他重负载任务。
