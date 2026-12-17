# strm-gen

> 面向混合媒体库（115 网盘 + 局域网 NAS）的多数据源轻量 `.strm` 生成服务。

## 为什么做 strm-gen

在 Emby/Jellyfin 容器化 + 混合存储（115 网盘 + 本地机械硬盘 NAS）的实际环境中，全量依赖网盘 API 列目录或直接挂载 NAS 存在明显痛点：

1. **115 大存量全量扫库风控高、耗时长**：数万级文件逐目录调 OpenList `/api/fs/list`（`refresh=true`）极易触发风控且扫描慢。
2. **CD2 本地挂载在 Docker 中的脆性**：CD2 重启或短暂掉线会导致容器内 bind mount 句柄失效，即使有 `:rslave` 也可能中断播放或要求重启容器。
3. **局域网 NAS 直挂 Emby 的两大问题**：
   - Docker 挂载 NFS 一旦 NAS 重启/断联，容器内目录变空或出现 Stale file handle，Emby 扫库会直接清空元数据，必须重启容器重建；
   - NAS 机械硬盘常年休眠，Emby 刷海报墙或定时扫库会频繁唤醒硬盘。

`strm-gen` 延续 **单二进制、CGO 关闭、零额外第三方依赖、严格配置校验、热加载、Cron 调度、基线与同步删除安全护栏** 底座，并提供 **现代响应式 WebUI（浅色/深色主题 + 内置登录认证与 API Key）**。

## 三大数据源矩阵

| 数据源 | 类型标识 | 核心原理 | 输出 `.strm` 形态 | 典型适用场景 |
| --- | --- | --- | --- | --- |
| **数据源 A** | `openlist` | 保留原 OpenList/Alist API 扫描（默认） | `alist_url` / `alist_path` / `path_replace` | 115 日常追更小目录、其它网盘、需要 302 签名直链 |
| **数据源 B** | `tree_115` | 流式解析 115 导出的目录树 `.txt`（UTF-16LE/BE/UTF-8，支持 glob 自动选最新） | `cd2_webdav`（`http://.../dav/...`）或 `mount_path`（`/mnt/115/...`） | 115 几万级冷存量库铺底、扫描阶段零 API 请求；走 WebDAV HTTP 摆脱 CD2 重启掉挂载 |
| **数据源 C** | `local_fs` | 扫描本地路径（含 NFS/SMB 挂载；自动识别挂载类型，含哨兵校验、防循环软链、远程挂载并发 stat 与失效中止） | `http_url`（局域网静态 HTTP 直链）或 `local_path` | 局域网 NAS 资源：`.strm` + NFO/海报落本地 SSD，Emby 浏览零唤醒，播放时按需 HTTP 拉流 |

## 快速开始

### 方式一：从源码构建

需要 Go 1.24+：

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o strm-gen .
cp config.example.yaml config.yaml   # 按需编辑任务与数据源
./strm-gen --config config.yaml
```

交叉编译（示例：ARM64 NAS）：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o strm-gen-linux-arm64 .
```

### 方式二：Docker Compose

首次部署时，在项目目录的 `.env` 中设置 `STRM_GEN_SETUP_TOKEN`。可用 `openssl rand -hex 32` 生成令牌，然后通过本机或 HTTPS 访问 WebUI 完成初始化。

```bash
mkdir -p ./config && cp config.example.yaml ./config/config.yaml
docker compose up -d
```

容器内只能看到挂载进去的目录；`tasks[].target_dir`、数据源 B 的 `tree_file` / `mount_root`、数据源 C 的 `source_dir` / `sentinel_file` 必须与挂载路径一致；`TZ` 决定 Cron 定时执行的时区。

命令行参数：`--config` 指定配置文件路径（默认 `config.yaml`）；`--debug` 输出调试日志；`--version` 输出版本号并退出。

## 登录认证与安全性

- **首次引导**：通过环境变量 `STRM_GEN_SETUP_TOKEN` 提供一次性初始化令牌（长度至少 16 位，建议 `openssl rand -hex 32`）。创建管理员或选择「暂不开启认证」时均须输入令牌；该接口与登录共用按 IP 的失败限流。初始化完成后可以移除该环境变量。直接设置 `STRM_GEN_AUTH_PASSWORD` 时使用环境变量提供的密码登录。
- **免认证模式**：通过 `enabled: false` 或 `STRM_GEN_AUTH_DISABLED=1` 显式关闭认证后，业务接口匿名可访问，但修改管理员密码、API Key、会话时长或认证策略需要：
  - 配置了长度至少 16 位的 `STRM_GEN_SETUP_TOKEN`，并在请求头携带 `X-Setup-Token`（WebUI 不携带该头，相关控件会禁用，需通过 API 操作）；或
  - 未配置有效 `STRM_GEN_SETUP_TOKEN` 时，所有凭据与认证策略变更均被拒绝（403），WebUI 对应控件锁定；如需重新启用认证或修改凭据，请编辑 `config.yaml`（`server.auth.enabled` / `password_hash`）并重启服务，或先配置环境变量令牌后重启。此行为防止局域网内他人匿名植入凭据或锁定管理员，属对旧版免认证模式可匿名改配置的刻意收敛。
- **安全护栏**：支持登录失败 IP 滑动窗口限流（5 分钟 10 次失败，初始化令牌与免认证模式 `X-Setup-Token` 失败共用该限流）、修改密码自动吊销旧会话并签发会话级 Cookie（≤12 小时，不勾选「保持登录」的等价语义）、`HttpOnly + SameSite=Lax` Session Cookie、可选 Bearer API Key 供脚本自动化调用。
- **反向代理**：位于 Nginx/Caddy 等反向代理后时，请设置 `STRM_GEN_TRUSTED_PROXIES`（逗号分隔的可信代理 IP 或 CIDR，例如 `127.0.0.1,172.16.0.0/12`）；仅来自可信代理的请求才会读取 `X-Forwarded-For` / `X-Real-IP` 作为登录限流依据，否则所有用户会共享代理 IP 的限流配额。
- **环境变量托管**：Docker 部署可通过 `STRM_GEN_AUTH_USERNAME`、`STRM_GEN_AUTH_PASSWORD`、`STRM_GEN_AUTH_DISABLED`、`STRM_GEN_API_KEY` 覆盖认证配置。

## 配置说明（核心字段）

完整示例见 [config.example.yaml](./config.example.yaml)，配置解析启用严格模式（`KnownFields(true)`）：

- **全局按需校验**：仅当存在**启用中**的 `openlist` 任务时才要求填写 `alist.base_url` 与 `alist.token`；仅当存在启用中的 `tree_115 (cd2_webdav)` 任务且未通过 `public_url` 完全独立覆盖时才要求填写 `cd2.webdav_url`。
- **通用保护字段**：
  - `only_new`: 首次运行建立基线快照（`baselines/<task_id>.json`），后续仅处理新增或变化条目（`tree_115` 条目大小为 `-1`）。
  - `sync_delete` + `min_videos_for_delete`: 扫描视频数低于阈值（默认 `1`）、扫描出错或健康检查失败（如 `sentinel_file` 缺失、目录树截断）时自动阻断同步删除；跨所有数据源禁止多任务 `target_dir` 重叠开启 `sync_delete`。
  - `tree_115` 的同步删除还要求校验本次扫描的目录树。确认导出完整后，为选中的目录树文件生成同名 `.sha256` 校验文件，例如 `sha256sum < "$tree_file" > "$tree_file.sha256"`。校验失败或 glob 回退到较旧文件时，任务仍可生成 `.strm`，并跳过同步删除。每次导出后需重新生成对应的校验文件。

## HTTP API

| 方法 | 路径 | 说明 | 认证 |
| --- | --- | --- | --- |
| GET | `/api/version` | 获取版本号 | 公开 |
| GET | `/api/auth/status` | 获取认证开关、初始化状态与登录态 | 公开 |
| POST | `/api/auth/setup` | 首次创建管理员或跳过认证 | 初始化令牌（`setup_token`） |
| POST | `/api/auth/login` / `logout` | 登录签发 Cookie / 注销会话 | 公开 |
| POST | `/api/auth/password` | 修改管理员用户名与密码 | 需认证；免认证模式需 `X-Setup-Token` |
| PUT | `/api/auth/settings` | 开关认证、调整会话时长、设置 API Key | 需认证；免认证模式需 `X-Setup-Token` |
| GET / PUT | `/api/config` | 读取 / 保存配置并热加载（自动保留密码哈希） | 需认证 |
| GET | `/api/tasks` | 任务列表（含运行状态、统计、下次定时） | 需认证 |
| POST | `/api/tasks/{id}/run` | 手动异步触发指定任务 | 需认证 |
| POST | `/api/sources/test` | 统一源连通性测试（`openlist` / `tree_115` / `cd2` / `local_fs`） | 需认证 |
| POST | `/api/alist/test` | OpenList 连接测试（向后兼容） | 需认证 |

## 从 v2.x 升级说明

1. 二进制入口由 `openlist-strm` 更名为 `strm-gen`（容器内为 `/app/strm-gen`）。
2. Compose 服务名和容器名改为 `strm-gen`，发布镜像为 `ghcr.io/jinlin-teck/strm-gen`。可在旧实例运行时准备新镜像。启动新实例前停止旧服务，再将原配置目录和输出目录挂载到新容器的原位置，避免两套调度同时写入。
3. 旧版 `config.yaml` 中已有 `openlist` 任务和 `only_new` 基线可直接使用。未配置登录密码的实例请在升级前设置 `STRM_GEN_SETUP_TOKEN`，也可以在容器环境中提供 `STRM_GEN_AUTH_PASSWORD`。若旧实例使用 `enabled: false` 免认证模式且希望继续通过 WebUI/API 修改认证配置，请同时配置至少 16 位的 `STRM_GEN_SETUP_TOKEN`（API 请求需携带 `X-Setup-Token` 请求头），否则需编辑 `config.yaml` 并重启服务。
4. Docker 挂载建议：`/mnt/115:/mnt/115:rslave`（数据源 B）、`/mnt/nas:/mnt/nas:ro`（数据源 C）、本地 SSD 产物目录挂载到 `target_dir`；Emby 容器只需挂载本地 SSD 产物目录。
