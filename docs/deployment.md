# 部署指南

新部署的最短启动步骤见 [README](../README.md#快速启动)。本篇说明部署方式、持久化、配置、数据库和公网访问；已有部署请先阅读[升级指南](upgrading.md)。

## 使用 Compose 部署

推荐使用仓库提供的 Compose 模板，默认拉取固定版本的 GHCR 镜像。需要 Docker Engine 和 Compose v2 及以上版本，镜像提供 `linux/amd64`、`linux/arm64`，由 Docker 选择对应架构。

| 模板 | 数据库 | 说明 |
| --- | --- | --- |
| [docker-compose.yml.example](../docker-compose.yml.example) | SQLite，或已有的 PostgreSQL | 单个应用容器；连接外部数据库时启用模板中的两行，见[连接已有 PostgreSQL](#连接已有-postgresql) |
| [docker-compose.postgres.yml.example](../docker-compose.postgres.yml.example) | 内置 PostgreSQL | 同时启动数据库容器，见 [PostgreSQL Compose](#postgresql-compose) |

最短步骤见 [README](../README.md#快速启动)：下载模板为 `docker-compose.yml`，创建 `data`、`uploads`，执行 `docker compose up -d`。

模板中的 `${变量}` 由项目目录的 `.env` 覆盖，常用项如下；本机试用可不创建此文件：

```dotenv
PUID=1000
PGID=1000
TZ=Asia/Shanghai
APP_URL=https://oneimg.example.com
PASSKEY_RP_NAME=OneImg
```

`PASSKEY_RP_ID` 和 `PASSKEY_ORIGINS` 默认从 `APP_URL` 推导，需要单独设置时写入 `data/.env`，或取消模板中对应两行的注释后再写入此文件。

修改后执行 `docker compose up -d` 重建容器，用 `docker compose logs --tail 100 oneimg` 查看启动日志。停止服务使用 `docker compose down`，不会删除绑定挂载的 `data`、`uploads` 和命名卷；不要在需要保留数据时执行 `docker compose down -v` 或额外清理目录。

`edge` 随主线构建更新；`latest` 指向最高的正式版本。两者都不适合用来固定版本。升级时先完成备份，再修改模板中的镜像 tag，执行 `docker compose pull` 和 `docker compose up -d`，见[通用升级流程](upgrading.md#通用升级流程)。

### 从源码构建

检出已审阅的版本，在 `docker-compose.yml` 中注释 `image:` 行并启用 `build: .`：

```bash
git clone --branch v4.5.1 --depth 1 https://github.com/Xm798/oneimg.git
cd oneimg
cp docker-compose.yml.example docker-compose.yml
mkdir -p data uploads
docker compose up -d --build
```

也可以单独构建镜像 `docker build -t oneimg:local .`，再把 Compose 或 `docker run` 中的镜像名替换为 `oneimg:local`。生产 Dockerfile 按顺序构建前端和 Go 后端，并提供 CGO / WebP 运行库。需要直接构建二进制或进行本地开发时，见[开发指南](development.md#工具链与项目结构)，不要只复制二进制而忽略运行库和持久化目录。

## 使用 docker run

不使用 Compose 时，以下命令以 SQLite 启动，在当前目录创建持久化目录并映射端口 `8080`：

```bash
mkdir -p data uploads

docker run -d \
  --name oneimg \
  --restart unless-stopped \
  --stop-timeout 40 \
  -p 8080:8080 \
  -e PUID=1000 \
  -e PGID=1000 \
  -e TZ=Asia/Shanghai \
  -e APP_URL=http://localhost:8080 \
  -v "$(pwd)/data:/app/data" \
  -v "$(pwd)/uploads:/app/uploads" \
  ghcr.io/xm798/oneimg:v4.5.1
```

连接 PostgreSQL 时增加 `-e DB_TYPE=postgres` 和 `-e DATABASE_URL=...`，要求见[连接已有 PostgreSQL](#连接已有-postgresql)。连接地址含密码，不要写进 shell 历史或公开脚本，可改用 `--env-file` 指向权限为 `0600` 的文件。初始密码用 `docker exec oneimg cat /app/data/.initial_admin_password` 读取。

## 健康检查与停止

镜像自带健康检查，在容器内执行 `./main healthcheck` 访问 `/healthz`，端口按应用的规则读取，因此无论 `SERVER_PORT` 写在容器环境变量还是 `data/.env` 中都会跟随。用 `docker inspect --format '{{.State.Health.Status}}' oneimg` 查看结果。从外部监控时可直接请求免认证的 `/healthz`：数据库可用返回 `200`，不可用返回 `503`。

收到停止信号后，应用不再接受新连接，先等待最多 25 秒让进行中的上传等请求完成；仍未结束的请求会被取消，再等待最多 12 秒后关闭数据库。期间再次收到停止信号会立即退出。Docker 默认 10 秒后强制结束容器，因此 Compose 模板设置了 `stop_grace_period: 40s`，`docker run` 对应 `--stop-timeout 40`。自行编写的部署配置应保留同样的时间。

## 持久化与文件权限

以下是默认容器布局，宿主机目录可改，但容器路径应与应用配置一致：

| 宿主机目录 | 容器目录 | 内容 |
| --- | --- | --- |
| `./data` | `/app/data` | SQLite 数据库、应用 `.env`、本地缩略图、用户头像（数据库所在目录的 `avatars/`），以及初始化 / 恢复文件 |
| `./uploads` | `/app/uploads` | 本地图片主文件和视频原文件 |

默认数据库路径为 `/app/data/data.db`。远端存储的媒体不在这些目录中，需要独立备份；数据库与配置仍需保留。备份应保持数据库、配置和媒体一致，操作见[升级指南](upgrading.md#通用升级流程)。

头像、初始管理员密码和恢复码由 `STATE_DIR` 承载。SQLite 未设置此项时仍使用数据库所在目录；PostgreSQL 默认 `./data`。缩略图仍在 `data/thumbnails`，本地媒体仍在 `uploads`，设置 `STATE_DIR` 不会移动这些文件或改变 URL，也不改变 `.env` 的查找位置。使用 PostgreSQL 仍须持久化应用配置、状态与媒体。

容器默认以 root 执行入口脚本，每次启动会把 `/app/data`、`/app/uploads` 中属主不匹配的文件改为 `PUID:PGID`，再以该身份运行应用，默认 `1000:1000`。Linux 上可用以下命令确认需要使用的属主：

```bash
id -u
id -g
```

不要同时设置 Compose 的 `user` 或 `docker run --user` 来依赖入口脚本修复权限：非 root 启动时会跳过属主调整。挂载目录必须允许预期的权限操作；如启动时报 `chown` 失败，应先核对宿主目录及文件系统权限，不要将数据库或配置改为全局可写。

### 本地目录未挂载时的删除

删除本地图片时，如果文件不存在，并且 `uploads` 目录也不存在或为空，删除会失败并保留记录，以免 `uploads` 未挂载时误删记录。先恢复挂载再重试；如果目录本来就是空的，在其中放入任意一个文件后重试。

`uploads` 中有其他内容时，OneImg 认为文件已经删除，并移除记录，即使文件所在的子目录已不存在。未挂载期间上传过文件，`uploads` 就不再为空，因此删除图片前应确认挂载正常。

### 缩略图或动图首帧缺失时的删除

缩略图和动图首帧由主文件生成，恢复备份时可以整体缺失。在所有类型的存储中，它们不存在并且无法确认所在位置是否可用时，不影响删除图片；只有主文件必须确认已不存在。存储明确拒绝删除，或列表显示文件仍然存在时，删除仍会失败。

如果 FTP 账号对 `thumbnails` 没有读取和删除权限，OneImg 无法区分缩略图是否缺失，删除图片后可能留下缩略图文件。请给账号授予该目录的读写权限。

### FTP 目录为空或无法列出时的删除

FTP 服务器拒绝删除主文件时，OneImg 通过目录列表判断文件是否已经不存在。没有读取权限的目录也可能返回空列表，因此空列表不算文件已删除：

- 某一级上级目录的列表中有其他内容，但没有通向该文件的下一级目录：视为文件已不存在，移除记录。
- 文件所在的目录存在但列表为空（例如其中最后一个文件已删除）：OneImg 写入一个名称以 `.tmp` 结尾的小文件，再次列目录后将其删除。能列出这个文件才移除记录。
- 登录目录或其下第一级目录为空，文件所在的目录已不存在且它的上级目录为空，或仍然无法确认：删除失败并保留记录，因为存储卷可能没有挂载。

确认挂载和目录权限正常后仍然失败时，在路径中仍然存在的最深一级目录里放入任意一个文件，再重试删除。例如 `uploads/2026/12` 已被手工删除，`uploads/2026` 也为空时，把文件放进 `uploads/2026`。

### 临时目录

multipart 上传和远程导入都先把文件写入系统临时目录（容器内为 `/tmp`，可用 `TMPDIR` 修改），处理后删除。远程导入同时占用的临时空间最多为 `max(256 MiB, 2 × 单文件大小限制)`。该目录必须可写且留有相应空间；若把 `/tmp` 挂载为 `tmpfs`，这部分空间会占用内存。

## 配置来源与优先级

三种配置位置用途不同，不能混用：

| 位置 | 谁读取 | 实际作用 |
| --- | --- | --- |
| Compose 项目根目录的 `.env` | Docker Compose | 为模板里的 `${变量}` 插值；不会自动把全部变量传入容器 |
| 容器环境变量 | 容器中的应用 / 入口脚本 | 仅 `docker run -e`、Compose `environment` 等显式传入的值可见 |
| 持久化应用配置 `data/.env` | OneImg | 首次启动自动生成，保存应用默认配置和稳定密钥 |

Compose 模板只对 `PUID`、`PGID`、`TZ`、`APP_URL`、`PASSKEY_RP_NAME`（取消注释后还有 `PASSKEY_RP_ID`、`PASSKEY_ORIGINS`），以及数据库连接用的 `POSTGRES_PASSWORD` / `DATABASE_URL` 使用插值。将 `TRUSTED_PROXIES`、`IMAGE_MAX_PIXELS` 或 `IMAGE_MAX_DIMENSION` 只写进项目根目录的 `.env` **不会生效**；使用模板时，应修改宿主机持久化目录中的 `data/.env`。

应用选择配置文件的顺序是：`ONEIMG_ENV_FILE` 指定的路径 → 工作目录中已存在的 `.env` → `data/.env`。这是选择一个文件，不是依次合并三个文件。标准镜像工作目录为 `/app`，通常使用 `/app/data/.env`；直接运行源码时要特别注意根目录 `.env` 可能被当成应用配置。

选定文件只补充进程中尚未设置的变量，**进程环境变量优先于文件**。即使显式传入空值，也可能遮蔽持久化值；不要传入空的 `CONFIG_SECRET` 或 `SESSION_SECRET`。Compose 已传入的 `APP_URL` 等字段，应在 Compose 的配置来源修改，而不是期待修改 `data/.env` 覆盖它们。

| 常用应用配置 | 默认值 / 用途 |
| --- | --- |
| `SERVER_PORT` | `8080`，应用监听端口；更改时同步容器端口映射，镜像的健康检查自动跟随 |
| `APP_URL` | 标准部署为 `http://localhost:8080`；公网填写浏览器实际访问的地址 |
| `SQLITE_PATH` | `./data/data.db`，相对于应用工作目录 |
| `DB_TYPE` | `sqlite`；可选 `postgres`，未知值停止启动 |
| `DATABASE_URL` | PostgreSQL 必填，详见[数据库选择](#数据库选择) |
| `STATE_DIR` | SQLite 默认数据库目录，PostgreSQL 默认 `./data` |
| `DEFAULT_USER` / `DEFAULT_PASS` | 新库初始化使用；默认 `admin` / 空，不用于重置已有账号 |
| `SESSION_SECRET` | 首次生成并持久化，保持稳定 |
| `CONFIG_SECRET` | 首次生成并持久化，用于敏感配置和 Passkey 凭据加密，必须保留；为空时启动日志给出警告，个人 Token、Passkey 和加密的存储凭据不可用 |
| `TRUSTED_PROXIES` | 空，不信任转发身份；仅填写真实代理的 IP / CIDR |
| `IMAGE_MAX_PIXELS` | `40000000`，图像像素预算，只能降低 |
| `IMAGE_MAX_DIMENSION` | `16384`，单边尺寸上限，只能降低 |

上传开关、单文件大小、压缩、存储桶等界面设置保存在数据库中，不等同于上述进程配置；后台不能提高进程级图像预算。

修改配置后的启动方式也不同：

- 只修改持久化应用文件：`docker restart oneimg`，或 `docker compose restart oneimg`。
- 修改 Compose 插值文件 / `environment`：`docker compose up -d`，让 Compose 按新环境重建容器。
- 修改 `docker run -e` 参数：备份并停止旧容器，按原挂载和新参数重建。单纯 `docker restart` 不会更新容器环境变量。

不要为排查配置覆盖而输出完整 `.env` 或 `docker inspect` 环境列表到公开日志。

## 数据库选择

SQLite 为默认数据库，无需额外配置。v4.5.0 起可选择 PostgreSQL 16、17、18，此前版本不包含此能力。PostgreSQL 首期只支持单个 OneImg 实例直连标准服务器、专用数据库和 `public` schema；连接池代理、多实例、读写分离及早期 PostgreSQL 数据库直接升级尚未支持。

| 配置 | 默认值 | 规则 |
| --- | --- | --- |
| `DB_TYPE` | `sqlite` | 只接受 `sqlite` / `postgres` |
| `DATABASE_URL` | 空 | `postgres://` / `postgresql://`，包含一个主机和数据库名 |
| `SQLITE_PATH` | `./data/data.db` | 仅 SQLite 使用 |
| `STATE_DIR` | 按数据库推导 | 保留头像、初始密码和恢复码 |
| `DB_MAX_OPEN_CONNS` | `10` | PostgreSQL 最大连接数，必须大于 0 |
| `DB_MAX_IDLE_CONNS` | `5` | 非负，不能超过最大连接数 |
| `DB_CONN_MAX_LIFETIME` | `30m` | 正持续时间 |
| `DB_CONN_MAX_IDLE_TIME` | `5m` | 正持续时间 |

SQLite 每个数据库文件只支持单个应用进程访问，默认启用 WAL 模式，运行时会在 `data.db` 同目录生成 `data.db-wal` 和 `data.db-shm` 伴随文件；数据库目录必须位于本地文件系统，不支持 NFS、SMB 等网络文件系统。不要让多个 OneImg 实例或外部写入进程同时打开同一个 SQLite 文件；备份方法见[SQLite 备份与恢复](#sqlite-备份与恢复)。

PostgreSQL URL 的 `connect_timeout` 默认 5 秒，支持 1–300 秒；初次连接检查也受此限制。连接失败或结构迁移失败会停止启动，不能通过自动创建 SQLite 绕过失败。已有业务对象但没有受支持迁移标记的 PostgreSQL schema 会被拒绝，应按[停机迁移](upgrading.md#sqlite-迁移到-postgresql)重新准备空目标。

PostgreSQL 会话时区固定 UTC；统计日、周、月、年边界使用应用时区，因此切换时保留原 `TZ`。已有 SQLite 部署不能只修改 `DB_TYPE` 后启动，应先完成迁移。

### PostgreSQL Compose

[PostgreSQL 模板](../docker-compose.postgres.yml.example)同时启动应用和固定版本 `postgres:17.11`。数据库只接入内部网络，不映射宿主机端口，也不能访问外网；应用同时接入可访问远端存储的普通网络。

```bash
curl -fsSLo docker-compose.yml https://raw.githubusercontent.com/Xm798/oneimg/v4.5.1/docker-compose.postgres.yml.example
mkdir -p data uploads
echo "POSTGRES_PASSWORD=$(openssl rand -hex 32)" > .env
chmod 600 .env
docker compose up -d
docker compose logs --tail 100 oneimg
```

模板用 `POSTGRES_PASSWORD` 同时初始化数据库和拼出应用的 `DATABASE_URL`（`postgres:5432`、`sslmode=disable`），因此密码只能含字母和数字。显式 `disable` 仅适用于这个内部网络；把数据库移到其他主机时，改用[连接已有 PostgreSQL](#连接已有-postgresql)。

数据库首次初始化后，修改 `.env` 中的密码不会改变已有角色的密码。数据库保存在命名卷 `postgres-data`，与 `data`、`uploads` 分别持久化；不要使用 `docker compose down -v` 删除仍需保留的数据库卷。

### 连接已有 PostgreSQL

为 OneImg 准备专用的 UTF-8 数据库和应用角色，角色需有 `public` 的建表、建索引和序列使用权限。使用 [SQLite 模板](../docker-compose.yml.example)时，取消 `DB_TYPE`、`DATABASE_URL` 两行的注释，在项目目录的 `.env` 中写入连接地址并设为 `chmod 600`：

```dotenv
DATABASE_URL=postgresql://oneimg:URL_ENCODED_PASSWORD@db.example.com:5432/oneimg?sslmode=verify-full&connect_timeout=5
```

密码中的保留字符须进行 URL 百分号编码。头像、初始密码和恢复码默认仍写入 `/app/data`，`data` 和 `uploads` 照常持久化。

未指定 `sslmode` 时采用 `verify-full`，验证 CA 和主机名；公共 CA 签发的证书使用镜像内置的根证书。私有 CA 使用 `sslrootcert`，双向 TLS 可再配置 `sslcert`、`sslkey`，证书须挂载到容器内（例如 `/run/certs/ca.pem`），私钥只向运行用户开放。仅显式 `sslmode=disable` 关闭 TLS，用于隔离网络；不支持 `require`、跳过主机名验证或旧的跳过证书校验开关。

### SQLite 备份与恢复

尚未合并的写入保存在 `data.db-wal` 中，应用运行期间只复制 `data.db` 会丢失这部分数据。使用以下任一方式：

- 停止 OneImg 和其他写入进程，复制完整的 `data` 与 `uploads`；如果仍有 `data.db-wal` 和 `data.db-shm`，与 `data.db` 一起复制。
- 用 `sqlite3 data/data.db ".backup '/backup/oneimg.db'"` 或 `VACUUM INTO '/backup/oneimg.db'` 生成独立的一致副本。镜像不含 `sqlite3`，需在宿主机安装后执行。Docker Desktop 等在虚拟机中运行容器的环境，应先停止应用再备份：WAL 要求所有进程位于同一主机。副本只包含数据库，配置、头像、缩略图和本地媒体仍需另外备份。

恢复时先停止应用，保留现有目录的副本，再把备份恢复到空目录。不要用备份的 `data.db` 覆盖仍有旧 `data.db-wal`、`data.db-shm` 的目录：它们属于被替换的数据库，与备份混用可能损坏数据。

### PostgreSQL 备份与恢复

停止 OneImg 和其他写入进程，使数据库、配置和媒体处于同一停机点。使用该数据库版本的工具创建备份；Compose 示例：

```bash
mkdir -p backup
docker compose exec -T postgres pg_dump -U oneimg -d oneimg -Fc > backup/oneimg.dump
```

同时备份应用 `.env`、`STATE_DIR`、`data/thumbnails`、`uploads` 和远端媒体，限制备份权限。`pg_dump` 不包含服务器角色、TLS 文件或本地媒体。先在独立空数据库用 `pg_restore --exit-on-error` 验证恢复，再按原配置和文件路径启动隔离应用；不要向仍在服务的数据库覆盖恢复。备份、恢复时避免把连接密码放入命令历史或日志。

## 远程导入的出站网络

从 URL 导入图片时，服务端拒绝连接内网、回环、链路本地、CGNAT、文档 / 测试、基准测试、多播和保留地址，包括嵌入此类 IPv4 的 NAT64（`64:ff9b::/96`）和 6to4 地址；每次连接（含重定向）都会在建立前按实际 IP 再检查一次。

这项检查不能识别所有网络拓扑，不是完整的 SSRF 防护。仅有 IPv6 且使用 DNS64 网络特定前缀（非 `64:ff9b::/96`）时，内网主机名可能被合成为全局 IPv6 地址并经 NAT64 访问到内网。此类部署必须让 DNS64 不为特殊用途 IPv4 合成地址（RFC 6147 §5.1.4），或在出站防火墙中阻断应用访问内网。

## 反向代理与可信地址

公网部署应使用 HTTPS，将 `APP_URL` 设置为实际访问的公开 Origin（协议、主机及非标准端口），而不是容器地址。限制后端端口的可达范围，让流量经预期入口进入。

宿主机上的反向代理可把端口映射改为 `127.0.0.1:8080:8080`，避免绕过代理直接访问。经 Docker 端口发布时应用看到的来源是网桥网关而不是 `127.0.0.1`，因此 `TRUSTED_PROXIES` 仍按下文实际拓扑填写，不能设为 `127.0.0.1`。

`TRUSTED_PROXIES` 接受英文逗号分隔的明确 IP / CIDR；拒绝主机名、非法值和全网 CIDR，配置错误会在监听前终止启动。例如，仅在代理确实从应用所在网络命名空间的 loopback 连接时，可在持久化应用配置中写：

```dotenv
TRUSTED_PROXIES=127.0.0.1,::1
```

Docker 里的代理来源不一定是宿主机的 `127.0.0.1`，应按实际拓扑填写，不要直接照抄，不自动信任 Docker 网段或全部私网。入口还必须覆盖客户端自带的转发头，防止伪造来源影响限流。

代理应正确转发 `GET`、`HEAD` 和单段 `Range`，并保留媒体响应的安全头。使用独立 CDN、静态文件服务或存储直链时，应分别核对 Range 和[历史 SVG 响应策略](upgrading.md#历史-svg-出口与缓存)，不能认为应用内的保护会自动覆盖外部出口。

## Passkey

| 配置 | 默认值 | 要求 |
| --- | --- | --- |
| `APP_URL` | `http://localhost:8080` | 生产使用公开 HTTPS Origin |
| `PASSKEY_RP_ID` | 从 `APP_URL` 提取主机名 | 只写域名，不含协议和端口，长期保持稳定 |
| `PASSKEY_ORIGINS` | `APP_URL` 的 Origin | 多个精确 Origin 用英文逗号分隔，包含非标准端口，不含路径 |
| `PASSKEY_RP_NAME` | `OneImg` | 浏览器提示中的名称 |
| `CONFIG_SECRET` | 首次生成 | 保存在应用配置中；丢失或改变会导致已有加密数据无法读取 |

例如 `https://oneimg.example.com:8443` 是 Origin，RP ID 仍为 `oneimg.example.com`。`http://localhost:8080` 只适合本机测试，其 Passkey 不能直接迁移到生产域名。

新部署无需手工生成密钥。从 v4.5.2 或更早版本升级且一直缺少 `CONFIG_SECRET` 的部署，应[沿用原 `SESSION_SECRET` 的值](upgrading.md#升级至-v452-之后版本的密钥与凭据)；其他缺少该值的部署先生成一个固定值，再安全写入持久化应用配置并备份；不要替换已有有效密钥：

```bash
openssl rand -base64 32
```

按[配置来源与优先级](#配置来源与优先级)重启后，启动日志会显示 Passkey 是否启用及禁用原因；配置无效时仍可使用密码登录。不要用轮换密钥来解决 Origin 或 RP ID 配置错误。

登录后在“账户设置”添加、重命名或撤销 Passkey。添加和撤销需当前密码，每个账号最多绑定 10 个；管理员在具备对应权限时可撤销其他用户的 Passkey。密码始终保留作为登录与恢复方式。
