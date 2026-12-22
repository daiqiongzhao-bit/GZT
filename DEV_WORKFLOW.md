# GZT 开发运维工作流（服务器版）

> 适用前提：本地仓库已删除，**所有开发/提交/推送都在服务器 `49.51.200.165:/opt/gzt-build` 上完成**。
> 推送到 GitHub 后由 **GitHub Actions 自动构建并推送 Docker 镜像**，本地/客户端只需拉取镜像。

---

## 一、环境概览

| 项 | 值 |
|---|---|
| 服务器 | `root@49.51.200.165`（主机名 `VM-4-14-debian`） |
| 代码目录 | `/opt/gzt-build`（git remote → `daiqiongzhao-bit/GZT`） |
| 当前版本 | 以 `backend/internal/config/config.go` 的 `AppVersion` 为准（`/api/version` 可查） |
| 数据目录 | `/opt/swb/data`（线上容器已停用，改由使用方本地拉取镜像部署） |
| 镜像 | `daiqiongzhao/gzt:{latest \| vX.Y.Z}`，双架构 `linux/amd64` + `linux/arm64` |
| 自动构建 | `.github/workflows/docker.yml`，secrets 已配置 `DOCKERHUB_USERNAME` / `DOCKERHUB_TOKEN` |

版本号**唯一真相源**是 `config.go` 的 `AppVersion`，`/api/version` 返回它，Dockerfile 构建时也从它注入前端。其他位置（`package.json` / `manifest.json` / git tag）只是元数据或发布标记，不作为依据。

---

## 二、日常开发流程

```bash
cd /opt/gzt-build

# 1. 改代码（后端 Go / 前端 Vue 均可）

# 2. 本地测试（至少跑 handlers 包；改动面大时跑全量）
cd backend && go test ./internal/handlers/ -count=1
# 或： go test ./... -count=1

# 3. 提交并推送
cd /opt/gzt-build
git add -A
git commit -m "feat/fix: 改动说明"
git push origin main        # 推送后 GitHub Actions 自动构建 → 更新 latest
```

**注意**：workflow 里**没有跑测试**，测试必须在 push 前本地完成（见上第 2 步）。

---

## 三、版本发布流程

版本号规则见 `VERSION.md`（bug 修复 → 修订号 +1；新功能 → 次版本 +1 且修订号归零；一次发布只做一件事）。发布步骤如下：

```bash
cd /opt/gzt-build

# 1. 升版本号（唯一真相源）
sed -i 's/AppVersion: "v0.41.22"/AppVersion: "v0.41.23"/' backend/internal/config/config.go

# 2. 同步 compose 镜像 pin（使用方按 tag 部署时用）
sed -i 's|daiqiongzhao/gzt:v0.41.22|daiqiongzhao/gzt:v0.41.23|' docker-compose.yml

# 3. 提交版本号
git add -A && git commit -m "chore: 版本号升至 v0.41.23"

# 4. 打 tag 并推送（tag 推送触发 Actions 构建 版本tag + latest）
git tag -a v0.41.23 -m "v0.41.23"
git push origin main
git push origin v0.41.23
```

### ⚠️ 不要再跑 `release.sh`

`VERSION.md` 里"使用 release.sh、不要手动打 tag"是**旧流程，已过时**。原因：

- `release.sh` 会自己 `git tag` + `git push` + 本地 `buildx build --push`，与 GitHub Actions **重复构建同一 tag**（浪费且 digest 不一致）；
- `release.sh --deploy` 还会尝试重启**已停用的线上容器**（`shift-workbench`）。

**新流程以本文档为准**：版本号手动改 `config.go` → 打 tag → push，构建交给 GitHub Actions。

---

## 四、自动构建机制

workflow 文件：`.github/workflows/docker.yml`

| 触发事件 | 构建的镜像 tag |
|---|---|
| `push` 到 `main` | `daiqiongzhao/gzt:latest` |
| `push` `v*.*.*` 标签 | `daiqiongzhao/gzt:<版本>` + `latest` |

- 构建平台：`linux/amd64,linux/arm64`（buildx，无需 QEMU）
- 版本注入：Dockerfile 从 `config.go` 读取 `AppVersion`，tag 与 `/api/version` 保持一致
- 凭据：`DOCKERHUB_USERNAME` / `DOCKERHUB_TOKEN` 已通过 GitHub API 加密写入仓库 secrets，**不要删除**

查看构建状态：

```bash
# GitHub 网页：仓库 → Actions 标签页
# 或用 API（服务器上已配置 git credential）：
USER=$(sed -E 's#https://([^:]+):.*#\1#' /root/.git-credentials | head -1)
PASS=$(sed -E 's#https://[^:]+:([^@]+)@.*#\1#' /root/.git-credentials | head -1)
curl -s -u "$USER:$PASS" "https://api.github.com/repos/daiqiongzhao-bit/GZT/actions/runs?per_page=5"
```

---

## 五、使用方拉取部署

```bash
# 最新开发版（push main 后自动更新）
docker pull daiqiongzhao/gzt:latest

# 指定稳定版本
docker pull daiqiongzhao/gzt:v0.41.22
```

`docker-compose.yml` 模板、环境变量、首次登录、备份恢复等见 `DEPLOY.md`。启动后界面左下角应显示对应版本号。

---

## 六、注意事项

1. **测试先行**：workflow 不跑测试，push 前务必本地 `go test ./internal/handlers/`。
2. **版本号单一来源**：只改 `config.go` 的 `AppVersion`，其他位置不必手动同步。
3. **数据卷勿删**：`/opt/swb/data` 含数据库与自动生成的密钥 `secrets.env`，删除会导致旧会话/密文作废。
4. **本地无仓库**：`/workspace/shift-workbench` 已删除，不要在沙箱本地找代码；所有操作 SSH 到服务器进行。
5. **构建耗时**：多架构构建约数分钟；推送后用 `docker manifest` 或 GitHub Actions 状态确认结果。
6. **镜像 tag 差异**：`latest` 由 `push main` 滚动更新；版本 tag 只在打 tag 时生成，两者内容一致但构建批次可能不同，属正常。
