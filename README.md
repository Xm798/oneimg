# OneImg

[![Build](https://github.com/Xm798/oneimg/actions/workflows/build.yaml/badge.svg?branch=master)](https://github.com/Xm798/oneimg/actions/workflows/build.yaml)
[![Docs](https://img.shields.io/badge/Docs-xm798.github.io%2Foneimg-0f172a)](https://xm798.github.io/oneimg/)
[![GHCR](https://img.shields.io/badge/GHCR-ghcr.io%2Fxm798%2Foneimg-2496ED?logo=docker&logoColor=white)](https://github.com/Xm798/oneimg/pkgs/container/oneimg)
![Arch](https://img.shields.io/badge/arch-amd64%20%7C%20arm64-475569?logo=linux&logoColor=white)
![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
![Vue](https://img.shields.io/badge/Vue-3-42B883?logo=vuedotjs&logoColor=white)
![Database](https://img.shields.io/badge/database-SQLite%20%7C%20PostgreSQL-336791?logo=postgresql&logoColor=white)

自托管图片与视频托管服务，基于 Go 与 Vue 3。默认 SQLite 单容器运行，可选 PostgreSQL。项目源自 [onexru/oneimg](https://github.com/onexru/oneimg) 与 [mikusaa/oneimg](https://github.com/mikusaa/oneimg)，现独立维护。

完整手册见 [文档站](https://xm798.github.io/oneimg/)。

![OneImg 图库](docs/public/images/gallery.webp)

## 功能

- **上传与处理**：文件选择、拖拽、粘贴与图片 URL 导入；内容哈希去重；WebP 转换、压缩、缩略图、无损移除元数据、动图首帧，以及可选 MP4 / WebM 原文件上传播放（不依赖 FFmpeg）。
- **多种存储**：本地存储、S3 / Cloudflare R2 / Backblaze B2、WebDAV 与 FTP；本地存储可配 CDN 域名，每个 S3 / R2 / B2 存储可单独配置直链域名。
- **图库与外链**：按日期分组，按类型、标签、存储、上传者与关键词筛选；单条及批量复制 URL、Markdown、HTML、BBCode 外链。
- **账号与集成**：多账号分级权限，密码与 Passkey 登录，带 scope 的个人访问令牌（PAT）与 OpenAPI 3.1 REST API。
- **数据库**：默认 SQLite（WAL），可选 PostgreSQL，内置停机迁移与校验命令。
- **界面与统计**：浅色 / 深色主题与移动端适配，按日/周/月/年统计上传趋势、数量、体积与分布。

## 快速启动

依赖 Docker Engine 与 Docker Compose v2+，提供 `linux/amd64`、`linux/arm64` 镜像。

### SQLite（默认）

```bash
mkdir oneimg && cd oneimg
curl -fsSLo docker-compose.yml https://raw.githubusercontent.com/Xm798/oneimg/master/docker-compose.yml.example
mkdir -p data uploads
docker compose up -d
```

### PostgreSQL

```bash
mkdir oneimg && cd oneimg
curl -fsSLo docker-compose.yml https://raw.githubusercontent.com/Xm798/oneimg/master/docker-compose.postgres.yml.example
mkdir -p data uploads
echo "POSTGRES_PASSWORD=$(openssl rand -hex 32)" > .env
chmod 600 .env
docker compose up -d
```

### 首次登录

启动后访问 `http://localhost:8080`。默认管理员为 `admin`，查看初始随机密码：

```bash
docker compose exec oneimg cat /app/data/.initial_admin_password
```

首次登录需修改密码并重新登录。公网部署时，在 `.env` 中设置 `APP_URL=https://oneimg.example.com` 并配置 HTTPS 反向代理，详见 [部署文档](https://xm798.github.io/oneimg/deployment/)。

## 文档

| 章节 | 地址 |
| --- | --- |
| 部署与运维 | [xm798.github.io/oneimg/deployment](https://xm798.github.io/oneimg/deployment/) |
| 使用手册 | [xm798.github.io/oneimg/guide/upload](https://xm798.github.io/oneimg/guide/upload/) |
| 接口文档 | [xm798.github.io/oneimg/api](https://xm798.github.io/oneimg/api/) |
| 开发文档 | [xm798.github.io/oneimg/development](https://xm798.github.io/oneimg/development/) |
| AI / LLM 索引 | [llms.txt](https://xm798.github.io/oneimg/llms.txt) · [llms-full.txt](https://xm798.github.io/oneimg/llms-full.txt) · [openapi.yaml](https://xm798.github.io/oneimg/openapi.yaml) |
| 发布记录 | [GitHub Releases](https://github.com/Xm798/oneimg/releases) |

## 界面预览

<table>
  <tr>
    <td width="50%"><img src="docs/public/images/upload.webp" alt="上传页"></td>
    <td width="50%"><img src="docs/public/images/detail.webp" alt="文件详情"></td>
  </tr>
  <tr>
    <td align="center">上传</td>
    <td align="center">文件详情</td>
  </tr>
  <tr>
    <td><img src="docs/public/images/stats.webp" alt="统计页"></td>
    <td><img src="docs/public/images/settings.webp" alt="系统设置"></td>
  </tr>
  <tr>
    <td align="center">统计</td>
    <td align="center">系统设置</td>
  </tr>
  <tr>
    <td><img src="docs/public/images/gallery-dark.webp" alt="深色主题"></td>
    <td><img src="docs/public/images/mobile.webp" alt="移动端"></td>
  </tr>
  <tr>
    <td align="center">深色主题</td>
    <td align="center">移动端</td>
  </tr>
</table>

## 许可证

以 [MIT 许可证](LICENSE)发布，衍生自 [onexru/oneimg](https://github.com/onexru/oneimg)（MIT）与 [mikusaa/oneimg](https://github.com/mikusaa/oneimg)（后者经作者同意以 MIT 许可证收录）。第三方依赖与图标字体适用各自许可证。
