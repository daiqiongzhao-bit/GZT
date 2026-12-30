# 企业任务通知管理 · 安装部署手册

> 适用版本：v0.42.5+ ｜ 单二进制架构：Go 后端 + Vue 前端合并在一个可执行文件里
> 部署完成后通过 `http://<你的服务器地址>:8080` 访问；默认账号见 README「账号初始化」章节，**首次登录后请立即修改密码**。

## 一、服务器要求

| 项 | 要求 |
|----|------|
| 系统 | Linux（CentOS / Ubuntu / Debian 均可），64 位 |
| 资源 | **最低 1 核 512MB 内存 / 1GB 磁盘**，实际占用极小 |
| Docker 方式 | 需安装 Docker Engine 20.10+（或 Docker Desktop） |
| 二进制方式 | 无需任何运行时依赖（连数据库都是内嵌的） |

---

## 二、方式 A：Docker 部署（推荐，最简单）

### 1. 获取镜像（二选一）

**A1. 直接用现成镜像（最快，无需源码）：**

```bash
docker pull daiqiongzhao/gzt:latest
```

**A2. 或从源码自己构建（可改代码/品牌）：**

```bash
git clone https://github.com/daiqiongzhao-bit/GZT.git
cd GZT
```

### 2. 准备 `.env` 配置文件（可选，推荐）

> **自 v0.9.3 起密钥可全自动**：容器在数据卷 `/data/secrets.env` **首次启动会自动生成强随机 JWT/AES 密钥并持久化**，
> 之后每次启动复用。因此**纯 UI / 无 SSH（群晖 / Portainer / NAS）部署可完全跳过本步**，直接到「3. 创建 compose」。
> 只有当你希望**自己掌控密钥**时才需在项目目录新建 `.env`：

```bash
# 服务端口（容器内）
APP_PORT=8080
# JWT 签名密钥：建议 openssl rand -hex 32 生成
JWT_SECRET=改成你的随机密钥-至少16位
# AES 加密密钥：建议 openssl rand -hex 32 生成
AES_KEY=改成你的另一个随机密钥-32位
```

> ⚠️ 密钥规则（v0.9.3+）：
> - **可选**：`.env` 留空/不建 → 应用首次启动自动生成并持久化到数据卷，无需任何配置。
> - 显式注入时**两者必须同时提供**，且**不能是弱默认值**，否则启动被拒。
> - **禁止对已运行过的数据卷更换密钥**：注入与数据卷 `secrets.env` 不一致会拒启（保护既有会话与密文）。
>   如需重置，删除数据卷 `/data/secrets.env` 后重启（旧会话/密文随之作废）。

### 3. 创建 `docker-compose.yml`

```yaml
services:
  shift-workbench:
    image: daiqiongzhao/gzt:latest        # 用现成镜像；若源码构建则改为 build: .
    container_name: shift-workbench
    ports:
      - "8090:8080"                        # 左边可改成任意对外端口
    environment:
      APP_PORT: "8080"
      DB_PATH: "/data/swb.db"
      JWT_SECRET: "${JWT_SECRET:-}"        # 留空即由应用自动生成/复用数据卷密钥
      AES_KEY: "${AES_KEY:-}"
      TZ: "Asia/Shanghai"
      TRUSTED_PROXIES: "${TRUSTED_PROXIES:-127.0.0.1,::1}"
      HOME: "/root"
      WECOM_CLI: "/usr/local/bin/wecom-cli"
      WECOM_CONFIG_DIR: "/root/.config/wecom"
      WECOM_OUT_DIR: "/data/wecom-out"
    volumes:
      - /opt/swb/data:/data                # 数据持久化目录（含数据库/备份/密钥 secrets.env）
      - /root/.config/wecom:/root/.config/wecom
      - /opt/swb/wecom-out:/data/wecom-out
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:8080/health"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s
    restart: unless-stopped
```

### 4. 启动

```bash
docker compose up -d
```

### 5. 完成

浏览器访问 `http://你的服务器IP:8090`，用默认账号登录，然后**立即修改密码**。

---

## 三、方式 B：单二进制部署（轻量 / 无 Docker 环境）

### 1. 获取二进制

- 从构建机编译：`cd backend && CGO_ENABLED=0 go build -ldflags="-s -w" -o swb .`
- 或直接向维护者索取编译好的 `swb` 文件（跨平台 x64）。

### 2. 运行

```bash
# 一次性运行
APP_PORT=8090 \
DB_PATH=/data/swb.db \
JWT_SECRET=你的随机密钥 \
AES_KEY=你的随机密钥 \
./swb
```

### 3. 用 systemd 守护（推荐，开机自启 + 崩溃自动拉起）

创建 `/etc/systemd/system/swb.service`：

```ini
[Unit]
Description=GZT Enterprise Task Notification
After=network.target

[Service]
WorkingDirectory=/opt/swb
Environment=APP_PORT=8090
Environment=DB_PATH=/data/swb.db
Environment=JWT_SECRET=你的随机密钥
Environment=AES_KEY=你的随机密钥
ExecStart=/opt/swb/swb
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload
systemctl enable --now swb
```

---

## 四、环境变量说明

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `APP_PORT` | 8080 | 容器内监听端口（对外用 compose 的 `ports` 映射） |
| `DB_PATH` | `swb.db` | SQLite 数据库文件路径（Docker 下 `/data/swb.db`） |
| `JWT_SECRET` / `AES_KEY` | 首次启动自动生成 | 数据卷 `/data/secrets.env` 自动生成强随机密钥并持久化；显式注入须两者同时提供且为强值，禁止对已有数据卷更换 |
| `BACKUP_DIR` | `backups` | 自动备份目录（Docker 下 `/data/backups`） |
| `TZ` | `Asia/Shanghai` | 时区，影响每日重置 / 09:00 汇总 / 逾期判定 |
| `CORS_ORIGINS` | 同源 + localhost + 插件白名单 | 允许的跨域来源（逗号分隔，无需 `*`） |
| `TRUSTED_PROXIES` | `127.0.0.1,::1` | 可信反代 IP/CIDR；宿主机 Nginx 经 Docker 网桥转发时填网关 IP，防 XFF 伪造 |
| `RBAC_ENFORCE` | `on` | 默认正式拦截，排障时可临时设 `log` |
| `MANUAL_PDF_PATH` | 镜像内置 `/usr/local/share/gzt/manual.pdf` | 裸二进制运行时可指定手册 PDF 路径 |

---

## 五、首次登录与安全

1. 默认账号：`admin / admin123`，登录后立即在 **设置 → 个人信息** 改密码。
2. 在 **设置 → 人员管理** 创建各部门账号（普通员工只看得见本部门数据，账号 = 工号）。
3. 建议在 **设置 → 备份** 开启自动备份（可按范围：全部/班表/任务/人员）。
4. 生产环境建议用 Nginx / Caddy 反代到 443 端口（HTTPS），插件与浏览器通知更安全。

---

## 六、升级

- **Docker 方式（现成镜像）**：
  ```bash
  docker compose pull          # 拉新镜像
  docker compose up -d         # 重启即完成，数据不丢
  ```
- **源码构建方式（改过代码时）**：
  ```bash
  git pull
  # ⚠️ 必须用 --no-cache 全量重建，否则 Docker 层缓存会复用旧的「前端构建」层，
  #    导致镜像内嵌入陈旧/不完整的 dist（路由分块丢失、界面停留在旧版）。
  docker compose build --no-cache
  docker compose up -d
  ```
- **二进制方式**：停服务 → 替换 `swb` 文件 → 启动，数据库自动迁移，无需人工操作。

---

## 七、备份与恢复

- 备份即**整库快照**（账号/任务/班表/日志/历史全部在内），可在 **设置 → 备份** 手动备份、下载、还原；也可**按范围备份**（只导班表 / 任务 / 人员）。
- 还原会覆盖当前数据，操作前请确认。
- 支持 **WebDAV 异地备份**（坚果云 / Nextcloud / 群晖）。

---

## 八、常见问题

| 问题 | 解决 |
|------|------|
| 端口被占用 | 改 docker-compose 左侧端口或 `APP_PORT` |
| 登录提示"账号锁定" | 等 15 分钟自动解除；或超管在 **设置→人员** 点「解锁登录」 |
| 忘记管理员密码 | 见下文"重置管理员密码" |
| 数据目录权限 | Docker 挂载目录需可写：`chmod -R 755 /opt/swb/data` |

**重置管理员密码（忘了密码时）**：停服务 → 用 `sqlite3 /data/swb.db "UPDATE users SET password_hash='$2a$10$..."` 手工写入新哈希（或找维护者协助），一般生产建议直接**用备份还原**更省事。

---

## 九、功能速览（v0.42.x）

- **排班管理**：整月日历 / 整部门矩阵视图、班次颜色可配、Excel/CSV 导入导出、法定节假日只读联动、可视化排班规则引擎（连休/连上/每班最少人数/特殊工作日/固定班次，生成预览+校验+版本草稿回滚）
- **任务通知**：每日/月度/单次任务（班次多选、按周执行）、周期自动重置、逾期/执行中/即将开始四段状态、Webhook 每天 09:00 汇总 + 到点提醒 + @ 当班、企业微信智能表格联动、部门广播与站内信
- **工作台**：完整知识库（FTS5 全文检索、标签、回收站、统计、评论、版本回滚、模板库、双向链接、附件 ≤100MB、Markdown/Word 导入导出）、工作日志、交接接力、一键打包 zip
- **组织权限**：部门树、三级角色 RBAC（默认正式拦截 fail-closed）、部门数据隔离、账号 = 工号、全局登录审计
- **品牌与安全**：Logo 跟随、AES-256 加密、强密钥首启自动生成、JWT 三端鉴权、登录限流与可信代理白名单、强制改密、操作审计（含来源/IP）
- **概览看板**：今日当班、今日任务（含今日逾期）、本月进度、数据趋势、推送运行看板
- **备份**：整库/按范围自动备份、备份演练校验、原子还原与失败自动回滚、WebDAV 异地备份
- **终端**：网页 / PWA / 浏览器插件三端，插件支持弹窗登录、班次与任务查看、勾选完成、逾期与今日待办切换

> 💾 **数据目录说明**：除 `swb.db` 外，工作台附件存放在同数据目录下的 `workspace_attachments/` 子目录。做**整机备份或迁移**时请**连库文件带附件目录一并拷贝**（页面也可用「一键打包 zip」导出可见数据+附件）；还原时保持 DB 与附件目录的相对关系一致即可。



---

## 安全与代理配置补充（v0.42.2 之后安全加固版起）

1. **RBAC 默认正式拦截（on）**：升级后历史默认 `log`（仅观察不拦截）会在首次启动时一次性迁移为 `on`，超管之后仍可在后台手动切换。环境变量 `RBAC_ENFORCE` 仅在排障时临时强制覆盖（设置后会覆盖后台开关，平时建议不配置）。
2. **反向代理与登录限流防绕过**：服务端只信任 `TRUSTED_PROXIES` 中列出的代理 IP/CIDR 发来的 `X-Forwarded-For` / `X-Real-IP`，其余直连请求一律按真实连接对端 IP 处理。默认值为 `127.0.0.1,::1`。如果 Nginx 在宿主机上通过 Docker 网桥网关转发（容器看到来源 IP 是 `172.17.0.1` 等网关地址），请在 `.env` 中配置 `TRUSTED_PROXIES=172.17.0.1`（按实际网关地址修改），这样既能保留真实用户 IP，又不会放开外部伪造 `X-Forwarded-For`。
3. **非 Docker 裸二进制运行的使用手册**：手册 PDF 不再嵌入二进制。Docker 镜像内置在 `/usr/local/share/gzt/manual.pdf`（无需配置）；直接用二进制运行时，请把仓库 `docs/manual.pdf` 放到二进制工作目录的 `manual.pdf`（或 `./docs/manual.pdf`），或用环境变量 `MANUAL_PDF_PATH` 指定绝对路径，否则网页 `/manual.pdf` 与启动自动种入知识库会跳过。

4. **备份导入与还原加固**：导入 `.db` 单文件上限 2 GiB，入库前强制做 `PRAGMA integrity_check` 与临时副本演练迁移校验；还原期间普通 `/api` 请求短暂返回 `503`（维护守卫），采用 `VACUUM INTO` 生成回滚快照、先关闭连接再原子替换主库文件，重开失败自动回滚原库，还原后自动补齐 RBAC 权限树并刷新时区与权限缓存。Web 机器人推送单次超时为 10 秒并校验 HTTP 状态码。
