# GZT 开发与发布工作流

本文档面向所有开发者（开源仓库通用），介绍本地开发、测试与版本发布流程。构建和镜像推送全部由 GitHub Actions 完成。

---

## 一、技术栈与环境要求

| 项 | 说明 |
|---|---|
| 后端 | Go（版本以 `backend/go.mod` 为准）+ Gin + GORM + SQLite |
| 前端 | Vue 3 + Vite + pnpm 9 |
| 容器 | Docker / Docker Compose |
| 唯一镜像仓库 | Docker Hub：`daiqiongzhao/gzt`（`linux/amd64` + `linux/arm64`） |

版本号**唯一真相源**是 `backend/internal/config/config.go` 的 `AppVersion`（`vX.Y.Z`）。
`/api/version`、前端界面左下角版本、镜像 tag 都以此为准。
`extension/manifest.json`、两份 `extension.zip` 以及 `frontend/package.json` 的 `version` 由 `tools/pack_extension.py` 自动同步/检查，不要手工单独改某一处。

---

## 二、日常开发流程

1. 克隆仓库到任意本地目录：`git clone https://github.com/daiqiongzhao-bit/GZT.git && cd GZT`
2. 修改后端 Go 或前端 Vue 代码。
3. 如果改动了 `extension/` 下任何文件，或要升级版本号，执行插件打包脚本（同时会同步 `frontend/package.json` 的 `version`）：
   ```bash
   python3 tools/pack_extension.py
   ```
4. **提交前本地自测**：
   ```bash
   cd backend && go vet ./... && go test ./... -count=1
   cd ../frontend && pnpm install --frozen-lockfile && pnpm build
   ```
5. 提交并推送到 `main`：
   ```bash
   git add -A
   git commit -m "feat/fix: 改动说明"
   git push origin main
   ```
6. 推送后 GitHub Actions 会自动执行 `test`（插件包一致性检查、前端构建、`go vet`、`go test`、`govulncheck`）和 `build`（测试通过后构建推送 `latest` 双架构镜像）。可在仓库 **Actions** 页面查看结果，或使用 GitHub CLI：
   ```bash
   gh run list --repo daiqiongzhao-bit/GZT --limit 5
   ```

> Dependabot 依赖 PR 若因分支落后于修复后的 CI 而失败，或彼此存在 lockfile 冲突，可在 main 上批量升级依赖并跑通同一套门禁后统一关闭这些 PR（附说明），避免逐条 rebase/合并产生噪声。

> 注意：`test` 和 `build` 是两个独立步骤，Actions 工作目录里不会自动把 `frontend/public` 之外的手工产物带进去，因此插件 zip 务必先本地运行 `pack_extension.py` 再提交，否则 CI 的 `pack_extension.py --check` 会直接拦截。

---

## 三、版本发布流程（稳定版 tag）

版本号规则见 `VERSION.md`。发布步骤：

1. 修改 `backend/internal/config/config.go` 的 `AppVersion` 为新版本号（例如 `v0.42.5`）。
2. 同步根目录 `docker-compose.yml` 的镜像 pin（如 `image: daiqiongzhao/gzt:v0.42.5`）。
3. 运行打包脚本，同步插件 manifest / zip 与前端 `package.json` 版本：
   ```bash
   python3 tools/pack_extension.py
   ```
4. 跑通本地测试（同上文「日常开发流程」第 4 步）。
5. 提交、打同名 annotated tag 并推送：
   ```bash
   git add -A && git commit -m "chore: 版本号升至 v0.42.5"
   git tag -a v0.42.5 -m "v0.42.5"
   git push origin main
   git push origin v0.42.5
   ```
   - Git tag 与 `config.go` 的 `AppVersion` **必须完全一致**，CI 会强制校验，不一致会拒绝构建，防止 tag 与 `/api/version` 错位或覆盖旧版本镜像。
   - tag 推送触发 CI 构建并推送 `daiqiongzhao/gzt:v0.42.5` 和 `daiqiongzhao/gzt:latest` 双架构镜像。

---

## 四、部署与数据说明

- 部署模板见根目录 `docker-compose.yml` 和 [DEPLOY.md](./DEPLOY.md)。
- 容器内数据目录为 `/data`（数据库、`secrets.env` 自动生成的密钥、知识库附件都在这里），**切勿在升级时删除挂载的数据卷目录**，否则会导致数据丢失、已有会话失效和加密配置无法解密。
- 使用方升级：把 compose 里的镜像 tag 改成目标版本（如 `daiqiongzhao/gzt:v0.42.5`），执行 `docker compose pull && docker compose up -d`；回滚时把 tag 改回旧版本号即可。
- 镜像通过 `pack_extension.py` 打包的 `extension.zip` 供网页端「下载插件」分发；操作手册 PDF 位于镜像 `/usr/local/share/gzt/manual.pdf`（可用 `MANUAL_PDF_PATH` 环境变量覆盖路径），不嵌入二进制。
