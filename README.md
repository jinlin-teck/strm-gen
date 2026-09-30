# openlist-strm

从 OpenList/Alist 目录生成 `.strm` 文件的轻量服务，带 WebUI。
基于 [AutoFilm](https://github.com/AkimioJR/AutoFilm) 重构，仅保留 Alist→STRM 功能，感谢 [AutoFilm](https://github.com/AkimioJR/AutoFilm) 作者 [AkimioJR](https://github.com/AkimioJR) 的分享。

> **提示**：如果需要在 Emby/Jellyfin 上完美播放 strm 类型的媒体文件，可参考本人另外一个项目：[StrmTool](https://github.com/jinlin-teck/StrmTool)（Emby/Jellyfin 插件，修改自 faush01/StrmExtract 并适配新版 Emby/Jellyfin）。

## 特性

- **零依赖单二进制**：纯 Go 编写（仅 2 个第三方库，无 CGO），编译产物只有一个约 11MB 的静态二进制 + 一个 `config.yaml` 即可运行，支持 Windows/Linux/macOS 及 ARM 架构交叉编译
- **极小的 Docker 镜像**：两阶段构建（golang → alpine），镜像仅约 27MB
- **资源占用极低**：常驻内存约 20MB，空闲时 CPU 占用趋近于 0（实际运行中 `docker stats` 实测约 19.8MiB / 0.00%），适合长期跑在 NAS 等小设备上
- **灵活适配多种存储方案**：通过 `path_replace` 模式替换 URL 前缀（`url_prefix` → `prefix_to`），同一个 OpenList 源既能生成 Emby 直读的本地明文路径，也能生成 rclone 等网盘挂载路径，配合多任务轻松适配本地存储、网盘或本地+网盘混合的媒体库
- **三种 STRM 内容模式**
  - `alist_url`：生成完整的 OpenList HTTP/HTTPS 直链，可直接播放，也适用于公网播放，播放走代理或 302 跳转，取决于 OpenList 配置
  - `alist_path`：生成 OpenList 内部路径，即去掉 `https://alist.example.com/d` 及签名后、挂载环境中可直接映射的路径，适用于 CloudDrive2、rclone 等挂载后播放
  - `path_replace`：通过替换 URL 前缀生成路径；可以是不带签名的 OpenList HTTP/HTTPS 链接，也可以是 CloudDrive2、rclone 等挂载后的本地路径，还支持多网盘路径转换
- **伴生文件下载**：可选下载字幕（.ass/.srt/.ssa/.sub）、图片（.png/.jpg/.jpeg）、NFO 及自定义后缀文件
- **仅令牌认证**：只使用 OpenList API Token，不支持用户名密码
- **两种触发方式**
  - 定时：6 段 cron（秒 分 时 日 月 星期）
  - 手动：WebUI 按钮或 API 触发指定任务
- **WebUI**：修改全部配置（热加载，无需重启）、查看运行状态与统计、手动运行任务、启用/禁用任务（禁用后任何方式都不会运行）、复制任务（副本默认禁用并清空定时/同步删除，避免与原任务冲突）
- 并发扫描、断点跳过（`overwrite: false` 时跳过已存在文件）、可选同步删除（扫描为 0 或存在失败项时自动跳过，防误删）
- 可选「仅处理新增」（`only_new`）：任务首次运行只建立基线快照，之后只为基线后新增/变化的文件生成 strm，适合不想回溯存量的媒体库

## 快速开始

### 方式一：下载预编译二进制

从 [Releases](https://github.com/jinlin-teck/openlist-strm/releases) 下载对应平台的二进制，然后：

```bash
chmod +x openlist-strm
cp config.example.yaml config.yaml   # 编辑填入 OpenList 地址与令牌
./openlist-strm --config config.yaml
```

### 方式二：从源码构建

需要 Go 1.24+：

```bash
git clone https://github.com/jinlin-teck/openlist-strm.git
cd openlist-strm
go build -o openlist-strm .
cp config.example.yaml config.yaml   # 编辑填入 OpenList 地址与令牌
./openlist-strm --config config.yaml
```

为其他平台交叉编译（示例：ARM 架构 NAS）：

```bash
GOOS=linux GOARCH=arm64 go build -o openlist-strm-linux-arm64 .
```

### 方式三：Docker 运行

#### 使用预构建镜像（推荐）

每次发布 Release 后，GitHub Actions 会自动构建并推送多架构镜像到 GitHub Container Registry：

```bash
# 准备配置
mkdir -p ./config && cp config.example.yaml ./config/config.yaml  # 编辑修改

# 直接拉取运行（strm 输出目录按实际情况挂载，路径需与 config.yaml 中 target_dir 一致）
docker run -d --name openlist-strm \
  -p 8080:8080 \
  -e TZ=Asia/Shanghai \
  -v ./config:/app/config \
  -v /opt/appdata/emby/strm:/opt/appdata/emby/strm \
  ghcr.io/jinlin-teck/openlist-strm:latest
```

镜像同时提供版本标签，例如 `ghcr.io/jinlin-teck/openlist-strm:1.2.0`，可按需固定版本号。

或直接 `docker compose up -d`（见仓库根目录 `docker-compose.yml`，默认使用预构建镜像）。

#### 自行构建镜像

```bash
docker build -t openlist-strm:latest .

mkdir -p ./config && cp config.example.yaml ./config/config.yaml  # 编辑修改

docker run -d --name openlist-strm \
  -p 8080:8080 \
  -e TZ=Asia/Shanghai \
  -v ./config:/app/config \
  -v /opt/appdata/emby/strm:/opt/appdata/emby/strm \
  openlist-strm:latest
```

注意：容器内只能看到挂载进去的目录，`tasks[].target_dir` 必须是已挂载的路径；`TZ` 决定 cron 定时执行的时区。

### 后台运行

```bash
# nohup 简易方式
nohup ./openlist-strm --config config.yaml > openlist-strm.log 2>&1 &

# 或 systemd 服务（/etc/systemd/system/openlist-strm.service）
[Unit]
Description=openlist-strm
After=network-online.target

[Service]
WorkingDirectory=/opt/openlist-strm
ExecStart=/opt/openlist-strm/openlist-strm --config /opt/openlist-strm/config.yaml
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

启动后打开 `http://<主机IP>:8080` 进入 WebUI，之后所有配置均可在 WebUI 中修改（热加载，无需重启）。

> **注意**：WebUI 暂未做鉴权，任何能访问该端口的人都可查看和修改配置（含 OpenList 令牌）。请仅在内网使用，或使用 Nginx 等加认证的反向代理对外暴露。

命令行参数：`--config` 指定配置文件路径（默认 `config.yaml`）；`--debug` 输出调试日志；`--version` 输出版本号并退出。

## 配置说明

见 `config.example.yaml`。关键字段：

| 字段                                        | 说明                                                                                                                                                           |
| ------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `server.listen`                             | WebUI/API 监听地址，默认 `:8080`                                                                                                                               |
| `alist.base_url` / `alist.token`            | OpenList 地址与令牌                                                                                                                                            |
| `alist.wait_time`                           | API 请求最小间隔（毫秒），0 不限速                                                                                                                             |
| `alist.user_agent`                          | HTTP User-Agent，默认浏览器 UA；115 等网盘按 UA 校验下载签名，勿填 Go/curl UA                                                                                  |
| `tasks[].source_dir` / `tasks[].target_dir` | OpenList 源目录 / 本地 strm 输出目录                                                                                                                           |
| `tasks[].mode`                              | `alist_url`（默认）/ `alist_path` / `path_replace`，详见「STRM 内容模式」                                                                          |
| `tasks[].public_url`                        | `alist_url` 模式下把直链域名替换为该公网地址（内网取链、公网播放），留空不替换                                                                                 |
| `tasks[].url_prefix`                        | `path_replace` 模式下被替换的 URL 前缀，如 `https://alist.example.com/d/nas`                                                                                   |
| `tasks[].prefix_to`                         | 前缀替换为，留空即仅去除；可填 `/mnt/rclone/nas` 等挂载路径，或另一个 OpenList 域名前缀                                                                        |
| `tasks[].url_encode`                        | 路径是否 URL 编码，默认 `true`；生成本地明文路径时设为 `false`                                                                                                 |
| `tasks[].with_sign`                         | `path_replace` 模式下 URL 末尾是否附加签名（`?sign=`），默认 `false`；`prefix_to` 仍是 http(s) URL 时开启，替换为本地/挂载路径时保持 `false`（否则路径不存在） |
| `tasks[].cron`                              | 6 段 cron，留空则仅手动触发                                                                                                                                    |
| `tasks[].enabled`                           | 是否启用任务，默认 `true`；禁用后定时/手动触发均不会运行                                                                                                  |
| `tasks[].only_new`                          | 仅处理基线后新增/变化的文件，默认 `false`；开启后首次运行只建立基线快照（存量不生成 strm）                                                                     |
| `tasks[].overwrite`                         | 覆盖已存在的 strm / 伴生文件，默认 `false`（strm 存在即跳过；伴生文件存在且大小一致才跳过）                                                                    |
| `tasks[].concurrency`                       | 任务并发处理数，默认 50                                                                                                                                        |
| `tasks[].video_exts`                        | 视频后缀列表，留空用默认（mp4/mkv/flv/avi/wmv/ts/rmvb/webm/mpg/m2ts/mov）                                                                                      |
| `tasks[].sync_delete`                       | 删除远端已不存在的本地 strm（扫描为 0 或存在失败项时自动跳过；多任务 target_dir 不得重叠）                                                                     |
| `tasks[].download`                          | 伴生文件下载：`enable`/`subtitle`/`image`/`nfo`/`other_ext`/`concurrency`                                                                                      |

## 仅处理新增（only_new）

开启 `only_new` 后，任务首次运行只建立远端文件树基线，不生成存量文件的 strm。后续定时或手动运行仍会全量扫描远端目录，按「路径＋大小」过滤基线内且本地没有产物的文件，仅为新增或大小变化的文件生成 strm、下载伴生文件。本地已有产物仍按 `overwrite` 设置处理，并参与同步删除的保留判定。

基线保存在配置文件旁的 `baselines/<任务ID>.json`，任务存在失败项时不更新，下次运行可重试。服务重启后继续使用基线；修改影响扫描或产物映射的配置后，基线失效，下次运行重新建立。修改名称、cron、启用状态、并发数、覆盖或同步删除策略、令牌、User-Agent 或请求间隔不会重建基线。更换令牌时应确认它仍访问相同的远端文件范围。

## 升级注意事项

本次移除了变动监控和 `raw_url` 模式，**不兼容已移除的配置项，不自动迁移配置或运行状态**。升级前请手动修改配置文件：

1. 删除所有任务中的 `watch_interval`、`watch_mode` 字段，即使值为 `0` 或空字符串也必须删除；保留这些字段会导致配置加载失败。
2. 将 `mode: raw_url` 改为 `alist_url` 或其他受支持模式；保留 `raw_url` 会导致模式校验失败。
3. 原先依赖监控自动执行的任务需要设置 cron；没有 cron 的任务只会手动执行。启动服务或热加载配置不会立即执行任务。
4. 已有 strm 不会因修改模式自动更新。若要替换其中的 CDN 地址，请临时开启 `overwrite: true` 并手动运行，完成后可关闭覆盖。`only_new` 任务修改模式后首次运行只重建基线，需要再运行一次才会更新已有 strm。
5. 旧 `watch-state.json`、`watch-snapshots/` 不再读取，可自行清理。`only_new` 任务会在升级后的首次运行重新建立基线，**当时远端已有的文件，包括升级前尚未处理的新增文件，都会被视为存量**。如果需要先补齐存量，请先关闭 `only_new` 运行一次，再开启它建立基线。

使用 `alist_url` 时，客户端访问 OpenList 下载地址。若 OpenList 配置了 302 跳转，客户端跟随跳转连接上游；若配置了代理，则由 OpenList 转发。跳转本身不能消除上游对 IP、地区或 User-Agent 的限制。

## STRM 内容模式

| 模式           | strm 内容                                 | 用途与特点                                                                                                                               |
| -------------- | ----------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------- |
| `alist_url`    | 完整的 OpenList HTTP/HTTPS 直链（带签名） | 可直接播放；配合 `public_url` 可内网取链、公网播放；播放走代理或 302 跳转，取决于 OpenList 配置                                                            |
| `alist_path`   | OpenList 内部路径（去掉域名前缀与签名）   | 适用于 CloudDrive2、rclone 等挂载到本地后，按该内部路径直接播放                                                                          |
| `path_replace` | 替换 URL 前缀后得到的路径或链接           | 可生成不带签名的 OpenList HTTP/HTTPS 链接，或生成 CloudDrive2、rclone 等挂载后的本地路径，也支持多网盘路径转换                           |

`path_replace` 模式示例：

```
下载链接: https://alist.example.com/d/nas/mnt/.../%E8%8B%B1%E9%9B%84%E6%9C%AC%E8%89%B22%20%281987%29/...1080p.mkv
url_prefix: https://alist.example.com/d/nas
prefix_to: （留空）, url_encode: false
strm 内容: /mnt/.../英雄本色2 (1987)/英雄本色2 (1987) - 1080p.mkv

# rclone 挂载场景：
prefix_to: /mnt/rclone/nas, url_encode: false
strm 内容: /mnt/rclone/nas/mnt/.../英雄本色2 (1987)/英雄本色2 (1987) - 1080p.mkv

# 多网盘路径转换场景：
prefix_to: https://alist-b.example.com/d/nas, url_encode: false
strm 内容: https://alist-b.example.com/d/nas/mnt/.../英雄本色2 (1987)/英雄本色2 (1987) - 1080p.mkv
```

## API

| 方法 | 路径                  | 说明                                       |
| ---- | --------------------- | ------------------------------------------ |
| GET  | `/api/config`         | 读取当前配置                               |
| PUT  | `/api/config`         | 保存配置并热加载                           |
| GET  | `/api/tasks`          | 任务列表（含运行状态、统计、下次触发时间） |
| POST | `/api/tasks/{id}/run` | 手动触发指定任务                           |
| POST | `/api/alist/test`     | 测试连接 `{base_url, token}`               |
| GET  | `/api/version`        | 获取当前版本号                             |
