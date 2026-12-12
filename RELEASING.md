# 发布流程

所有发布都在本地完成，不再依赖 GitHub Actions。

## 发布

```bash
scripts/release --check
scripts/release 0.26.0 --dry-run
scripts/release 0.26.0
```

版本来源是仓库根目录的 `VERSION` 文件。版本不一致时：

```bash
scripts/release 0.26.0 --bump
```

## 前置条件

- `fnpack` 在 `PATH` 中，或放在 `bin/fnpack`。
- 本地能构建前端：`web/` 下执行 `npm ci && npm run build`。
- 本机有 Go 和 `make`。

## 脚本步骤

1. 预检工作区、分支、远端同步、tag 和工具链。
2. 构建前端并写入 `internal/webui/dist`。
3. 执行 shell 语法检查、shellcheck、FPK JSON 校验和 `go test -race ./...`。
4. 更新 `VERSION` 并提交 `chore(release): vX.Y.Z`。
5. 交叉编译 linux/amd64 与 linux/arm64。
6. 用 `stage-fpk.sh` 打包 x86/arm 两个 `.fpk`。
7. 生成 `SHA256SUMS`、`release-manifest.json`、`RELEASE_NOTES.md`。
8. 打 tag、推送、创建 draft release、校验资产后正式发布。

当前沿用 `--nosign` 打包；如需正式签名，在发布机上配置 fnpack 证书后移除 `release-build.sh` 中的 `FNPACK_BUILD_FLAGS`。

## 产物

- `opensync-<version>-x86.fpk`
- `opensync-<version>-arm.fpk`
- `SHA256SUMS`、`release-manifest.json`、`RELEASE_NOTES.md`

## 常用选项

```bash
scripts/release 0.26.0 --build-only --skip-tests
scripts/release 0.26.0 --resume
```

已发布版本不可覆盖或删除；失败时发新的补丁版本。
