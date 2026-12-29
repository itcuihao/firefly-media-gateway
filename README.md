<div align="center">
  <img src="icon.png" width="120" alt="Firefly Media Gateway" />
</div>

# firefly-media-gateway

A self-hosted media storage gateway that uses Telegram as unlimited storage backend. Provides unified upload, access, deletion and metadata management via REST and S3-compatible APIs, with a built-in admin console.

自托管的媒体存储网关，通过 Telegram 作为无限存储后端，提供统一的上传、访问、删除与元数据管理接口，支持 REST API 和 S3 兼容 API，内置管理控制台。

## 功能

- 统一上传接口（图片/视频）
- 统一访问接口（二进制流式代理，支持 Range）
- 元数据入库（默认 SQLite，可配置 PostgreSQL）
- Provider 抽象（`tg` 已实现，`r2` 占位）
- 基础 Bearer Token 鉴权
- S3 兼容 API
- 内嵌管理 UI（`/admin/`，Vue 3 + Naive UI）

## API

### REST API

- `POST   /api/v1/media/upload` — 上传文件
- `POST   /api/v1/media/extract-clips` — 从已上传的视频提取动态 WebP
- `POST   /api/v1/media/extract-frames` — 从已上传的视频提取 JPEG 静帧
- `GET    /api/v1/media/{mediaId}` — 获取媒体二进制内容
- `GET    /api/v1/media/{mediaId}/meta` — 获取元数据
- `GET    /api/v1/media/{mediaId}/stream` — 流式代理（支持 Range）
- `DELETE /api/v1/media/{mediaId}` — 删除文件
- `GET    /api/v1/media` — 列举文件
- `GET    /api/v1/health` — 健康检查

提取接口需要 Bearer Token。使用 `media_id` 或本图库的 `source_url` 指定视频。抽帧传入 `timestamps`（最多 12 个，单位为秒），抽片可传入 `clips`（最多 6 个，每段提供 `start_sec` 和 `end_sec`，时长 0.5–8 秒）。`preview_only: true` 返回内嵌图片供预览，设为 `false` 会保存结果。后台 API 沙盒默认仅预览。

抽帧的 `timestamps` 可省略或传空数组；此时服务端按视频时长的 15%、30%、50%、70%、85% 自动抽取，30% 帧标记为推荐封面。传入的时间点会限制在视频末尾前 0.1 秒内。响应同时返回视频的 `duration_sec`、`width`、`height` 元数据，调用方无需再下载源视频探测。

普通 multipart 上传可在查询参数或表单中传入 `no_resize=true`，跳过 `usage=cover` 的服务端封面缩放。分片上传可在 `POST /api/v1/media/upload/init` 的 JSON 中传入 `"no_resize": true` 或 `"skipResize": true`。API 沙盒的「保留原图」也会关闭浏览器端 WebP 转换。

分片上传封面时，客户端传入的 `sha256` 用于校验原文件。启用缩放时，服务端在处理封面后按最终文件的 SHA-256 去重。对于可读取尺寸的图片，即使跳过缩放，单边超过 16,384 像素或总像素超过 40,000,000 时也会返回 HTTP 413。

### S3 兼容 API

- `GET    /s3` — 列举兼容桶入口
- `GET    /s3/{bucket}?list-type=2&prefix={project}/{usage}/&max-keys=20` — 列举对象
- `PUT    /s3/{bucket}/{project}/{usage}/{filename}` — 单次 PutObject 上传
- `HEAD   /s3/{bucket}/{key}` — 获取对象元数据
- `GET    /s3/{bucket}/{key}` — 下载对象，返回重定向
- `DELETE /s3/{bucket}/{key}` — 删除对象

SDK 端点以 `/s3` 结尾，启用 Path-Style。下载或删除已有对象时，优先使用列举返回的 Key。桶名是兼容入口，列举按项目和用途前缀筛选。当前单次 PutObject 可用，分页令牌及完整 S3 Multipart Upload 工作流尚未实现。

写请求使用网关令牌鉴权。S3 兼容层仅识别签名请求中的 Access Key，未校验 AWS 签名。S3 读接口也未应用 REST 的私有媒体规则。含私有媒体的部署应在入口限制 `/s3` 的访问范围，并通过 REST 媒体接口分发私有内容。

## 上传限制与流式分片

- 图片：`jpg/jpeg/png/webp/gif/svg/avif`，最大 `10MB`
- 视频：`mp4/webm/mov/mkv`，最大 `2GB`（超过 15MB 自动并发分片存储至 Telegram，透明支持 HTTP Range 拖拽点播）
- 音频：`mp3/ogg/wav/aac/flac/m4a`，最大 `50MB`
- 文档与归档：`pdf/doc/docx/xls/xlsx/ppt/pptx/csv/txt/zip/rar/7z`，最大 `500MB`

## 鉴权

以下接口需要在请求头中携带 Token：

```text
Authorization: Bearer <MEDIA_GATEWAY_TOKEN>
```

`GET /api/v1/media/{mediaId}` 与 `GET /api/v1/media/{mediaId}/stream` 均返回媒体二进制内容，需要鉴权。`/stream` 会代理底层 provider 的文件流，单文件与分片大文件均支持透传 `Range` 请求。

## 数据库

默认使用无 CGO 的 SQLite，数据库文件为 `data/media_gateway.db`，启动时自动建表，无需额外配置。

如需 PostgreSQL：

```text
DATABASE_DRIVER=postgres
DATABASE_URL=postgres://user:pass@host:5432/dbname?sslmode=disable
```

PostgreSQL 初始化 SQL：`migrations/001_init.sql`

核心表：`media_assets`

---

## 部署

### 架构概览

```
┌─────────────────────────────────────────────────────────────────┐
│                        业务方 / SDK                              │
└────────────────────────────┬────────────────────────────────────┘
                             │
        ┌────────────────────┴────────────────────┐
        │                                         │
   ┌────▼────┐                              ┌────▼────┐
   │  Mode 1 │                              │  Mode 2 │
   │  Worker │                              │ Go +    │
   │  Only   │                              │ Worker  │
   └──────────┘                              └────┬────┘
        │                                        │
        │                                  ┌────▼────┐
        │                                  │   Go    │
        │                                  │  Direct │
        │                                  └──────────┘
        │                                        │
        └────────────────┬───────────────────────┘
                         │
                   ┌─────▼─────┐
                   │ Telegram  │
                   │  Storage  │
                   └───────────┘
```

| 模式 | 组件 | 优点 | 缺点 |
|------|------|------|------|
| **Worker Only** | CF Workers | 无服务器、全球加速 | 无枚举能力 |
| **Go + Worker** | Go 后端 + Workers | 完整功能、边缘加速 | 需管理服务器 |
| **Go Direct** | Go 后端直连 TG | 完整功能、无依赖 | 无边缘加速 |

### 前置准备

| 项目 | 说明 |
|------|------|
| Telegram Bot Token | 从 [@BotFather](https://t.me/BotFather) 创建 Bot 获取 |
| Telegram Chat ID | 创建群组/频道，将 Bot 加入，获取群组 ID（负数，如 `-1001234567890`） |
| MEDIA_GATEWAY_TOKEN | 自定义一个强密钥，用于 API 鉴权 |
| 服务器 + 域名 | 运行 Docker，提供公网访问（`PUBLIC_BASE_URL`） |
| Cloudflare 账号 | 仅 Worker 相关模式需要（免费版即可） |

---

### 快速启动（Go Direct，最简模式）

```bash
cp .env.example .env
# 编辑 .env，填写 TELEGRAM_BOT_TOKEN / TELEGRAM_CHAT_ID / MEDIA_GATEWAY_TOKEN
docker compose up --build
```

服务默认监听 `http://localhost:8080`。

> Docker 三阶段构建自动完成：Node.js 编译前端 → Go 编译二进制（`go:embed` 嵌入前端）→ Distroless 运行镜像。

#### 本地运行（不走 Docker）

```bash
cp .env.example .env
set -a; source .env; set +a
GOCACHE="$(pwd)/.gocache" GOMODCACHE="$(pwd)/.gomodcache" go run ./cmd/server
```

---

### 模式 1：Worker Only（轻量模式）

```bash
cd workers
npm install

# 配置 secrets
wrangler secret put TELEGRAM_BOTS_CONFIG
# 输入: {"bot1":{"token":"xxx","default_group":"-100xxx"}}

# 可选：鉴权 token
wrangler secret put AUTH_TOKEN

# 部署
npm run deploy
```

**环境变量：**

| 变量 | 必填 | 说明 |
|------|------|------|
| `TELEGRAM_BOTS_CONFIG` | 是 | JSON 格式多 Bot 配置 |
| `AUTH_TOKEN` | 否 | API 鉴权 Token |

**API 端点：**

```
POST   /upload           # 上传文件
GET    /get              # 获取文件 URL
DELETE /delete           # 删除文件
GET    /health           # 健康检查
```

---

### 模式 2：Go + Worker（推荐）

```
┌─────────────────┐
│   S3 / HTTP     │
└────────┬────────┘
┌────────▼────────┐
│  Go Backend     │
│  - 元数据 CRUD  │
│  - S3 Gateway   │
└────────┬────────┘
┌────────▼────────┐
│  CF Worker      │
│  - 上传/下载代理 │
└────────┬────────┘
┌────────▼────────┐
│  Telegram       │
└─────────────────┘
```

#### 1. 部署 Worker

```bash
cd workers
npm install
wrangler secret put TELEGRAM_BOTS_CONFIG
wrangler secret put AUTH_TOKEN
npm run deploy
```

#### 2. 部署 Go 后端

```bash
docker build -t firefly-media-gateway .

docker run -d \
  -e STORAGE_MODE=proxy \
  -e WORKER_BASE_URL=https://your-worker.workers.dev \
  -e WORKER_AUTH_TOKEN=your_worker_token \
  -e MEDIA_GATEWAY_TOKEN=your_api_token \
  -e PUBLIC_BASE_URL=https://your-api.com \
  -v media_gateway_data:/app/data \
  -p 8080:8080 \
  firefly-media-gateway
```

**环境变量：**

| 变量 | 必填 | 说明 |
|------|------|------|
| `STORAGE_MODE` | 是 | 设为 `proxy` |
| `WORKER_BASE_URL` | 是 | Worker 服务 URL |
| `WORKER_AUTH_TOKEN` | 是 | Worker 鉴权 Token |
| `MEDIA_GATEWAY_TOKEN` | 是 | Go API 鉴权 Token |
| `PUBLIC_BASE_URL` | 是 | 公共访问 URL |
| `DATABASE_DRIVER` | 否 | `sqlite` 或 `postgres`，不填时根据 `DATABASE_URL` 自动判断 |
| `DATABASE_URL` | 否 | 不填默认 SQLite: `data/media_gateway.db` |

---

### 模式 3：Go Direct（直连模式）

**环境变量：**

| 变量 | 必填 | 说明 |
|------|------|------|
| `STORAGE_MODE` | 是 | 设为 `direct` |
| `TELEGRAM_BOTS_CONFIG` | 是* | JSON 格式多 Bot 配置 |
| `TELEGRAM_BOT_TOKEN` | 是* | 单 Bot Token（兼容） |
| `TELEGRAM_CHAT_ID` | 是* | 单 Bot Chat ID（兼容） |
| `MEDIA_GATEWAY_TOKEN` | 是 | Go API 鉴权 Token |
| `PUBLIC_BASE_URL` | 是 | 公共访问 URL |
| `DATABASE_DRIVER` | 否 | `sqlite` 或 `postgres`，不填时根据 `DATABASE_URL` 自动判断 |
| `DATABASE_URL` | 否 | 不填默认 SQLite: `data/media_gateway.db` |

\* 多 Bot 配置时使用 `TELEGRAM_BOTS_CONFIG`，单 Bot 时使用 `TELEGRAM_BOT_TOKEN` + `TELEGRAM_CHAT_ID`

**单 Bot：**

```bash
docker run -d \
  -e STORAGE_MODE=direct \
  -e TELEGRAM_BOT_TOKEN=123456:ABC-DEF \
  -e TELEGRAM_CHAT_ID=-1001234567890 \
  -e MEDIA_GATEWAY_TOKEN=secret \
  -e PUBLIC_BASE_URL=https://api.example.com \
  -v media_gateway_data:/app/data \
  -p 8080:8080 \
  firefly-media-gateway
```

**多 Bot：**

```bash
docker run -d \
  -e STORAGE_MODE=direct \
  -e TELEGRAM_BOTS_CONFIG='{"bot1":{"token":"xxx","default_group":"-100xxx"},"bot2":{"token":"yyy","default_group":"-100yyy"}}' \
  -e MEDIA_GATEWAY_TOKEN=secret \
  -e PUBLIC_BASE_URL=https://api.example.com \
  -v media_gateway_data:/app/data \
  -p 8080:8080 \
  firefly-media-gateway
```

---

### 客户端使用示例

#### cURL

```bash
# 上传文件
curl -X POST https://api.example.com/api/v1/media/upload \
  -H "Authorization: Bearer $TOKEN" \
  -F "file=@image.jpg" \
  -F "project=myproject" \
  -F "usage=cover"

# 获取文件
curl https://api.example.com/api/v1/media/{asset_id} \
  -H "Authorization: Bearer $TOKEN"

# 删除文件
curl -X DELETE https://api.example.com/api/v1/media/{asset_id} \
  -H "Authorization: Bearer $TOKEN"
```

#### AWS S3 SDK (Go)

```go
cfg, _ := config.LoadDefaultConfig(context.TODO(),
    config.WithRegion("us-east-1"),
    config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
        os.Getenv("MEDIA_GATEWAY_TOKEN"), "dummy", "",
    )),
)
client := s3.NewFromConfig(cfg, func(o *s3.Options) {
    o.BaseEndpoint = aws.String("https://api.example.com/s3")
    o.UsePathStyle = true
})

// 上传
_, err := client.PutObject(context.TODO(), &s3.PutObjectInput{
    Bucket: aws.String("media-assets"),
    Key:    aws.String("myproject/cover/image.jpg"),
    Body:   bytes.NewReader(data),
})

// 下载
resp, _ := client.GetObject(context.TODO(), &s3.GetObjectInput{
    Bucket: aws.String("media-assets"),
    Key:    aws.String("myproject/cover/image.jpg"),
})
```

---

### 生产部署（CI/CD）

GitHub Actions 在发版时通过 SSH 检出通过测试的提交，构建镜像，并在该镜像内验证 FFmpeg 和 ffprobe，再用生产 Compose 更新容器。有本地追踪文件改动时，发布会停止并保留这些改动。

#### 1. 服务器准备

```bash
# 克隆仓库到部署目录
git clone https://github.com/your-org/firefly-media-gateway.git /opt/firefly-media-gateway
cd /opt/firefly-media-gateway

# 创建 .env（不进 git）
cp .env.example .env
# 编辑填写必要配置，不设 DATABASE_URL 则默认 SQLite
```

`.env` 示例：

```bash
STORAGE_MODE=direct
TELEGRAM_BOT_TOKEN=xxx
TELEGRAM_CHAT_ID=-100xxx
MEDIA_GATEWAY_TOKEN=your_strong_secret
PUBLIC_BASE_URL=https://your-domain.com
```

生产 Compose 默认监听宿主机 `127.0.0.1:9090`，持久化 `/app/data` 并把应用磁盘缓存额度设为 3 GiB。可在 `.env` 中设置 `HOST_PORT` 和 `CACHE_MAX_GB`。如有其他机器需要直接访问容器端口，可显式设置 `HOST_BIND_IP=0.0.0.0` 并控制网络访问。应用设置了 `CACHE_MAX_BYTES` 时，该值优先于 `CACHE_MAX_GB`。

在 `jkt1`，`deploy/nginx/firefly-media.conf.template` 管理现有的 `/etc/nginx/conf.d/firefly-media.conf`，沿用两个域名已有的 Certbot 证书。部署账户需要能写该目录并重载 NGINX，宿主机需要 `python3` 解析健康检查响应。新容器就绪后，部署脚本验证本机端口和两个 NGINX HTTPS 入口都返回本次提交号。站点内容一致时跳过重载，有变动时先通过 `nginx -t` 再重载。

启动或健康检查失败时，脚本尝试恢复上一个运行镜像和发布端口。站点校验、重载或 HTTPS 探测失败时，脚本也会恢复原 NGINX 配置。当前仍是单容器切换，发布和回滚期间可能有短暂中断。回滚范围是应用镜像、端口和站点配置，数据卷和数据库由应用继续使用。

在有上游分支的服务器检出中，也可以通过 `bash scripts/update.sh` 快进更新并执行同一部署流程。GitHub Actions 检出的分离 HEAD 通过再次运行工作流发布。

#### 2. 配置 GitHub Secrets

在仓库 Settings → Secrets and variables → Actions 中添加：

| Secret | 说明 |
|--------|------|
| `DEPLOY_HOST` | 服务器 IP |
| `DEPLOY_USER` | SSH 用户名 |
| `DEPLOY_SSH_KEY` | SSH 私钥 |
| `DEPLOY_PORT` | SSH 端口（可选，默认 22） |

#### 3. CI/CD 与自动化版本 Tag 规范

本项目采用清晰受控的按需发版机制：

- **日常开发合并到 `main`**：GitHub Actions 仅运行自动化代码测试（`go test` 与 `go vet`），**不生成任何 Tag，不触发生产环境部署**，保证主分支时刻处于健康可发布状态。
- **按需触发发版（创建 Tag 并自动部署）**：当决定发布上线时，只需在提交说明中使用 **`release:` 前缀**（或包含 `[release]`）：

| 发版 Commit 示例 | 触发行为 | 对应版本递增 | 效果说明 |
| :--- | :--- | :--- | :--- |
| `release: fix: 修复流式播放偶发超时` | 触发发版 | **Patch +1**（修订号） | `v0.2.1` ➔ `v0.2.2` 并部署 |
| `release: feat: 增加 WebDAV 协议支持` | 触发发版 | **Minor +1**（次版本号） | `v0.2.1` ➔ `v0.3.0` 并部署 |
| `release: feat!: 重构底层存储驱动` | 触发发版 | **Major +1**（主版本号） | `v0.2.1` ➔ `v1.0.0` 并部署 |
| `release: v1.0.0` | 触发发版 | **指定版本** | 直接发布为 `v1.0.0` 并部署 |
| `release: 2026中秋维护版` | 触发发版 | **默认 Patch +1** | `v0.2.1` ➔ `v0.2.2` 并部署 |

也可手动打 Tag 推送触发部署：

```bash
git tag v1.0.0
git push github v1.0.0
```

或在 GitHub Actions 页面手动点击触发（`workflow_dispatch`）。

---

### 验证部署

```bash
# Go 后端
curl https://your-api.com/api/v1/health

# Worker
curl https://your-worker.workers.dev/health
```

### 故障排查

| 问题 | 解决方案 |
|------|----------|
| Worker 上传失败 | 检查 `TELEGRAM_BOTS_CONFIG` JSON 格式是否正确 |
| Go 无法连接 Worker | 检查 `WORKER_BASE_URL` 和 `WORKER_AUTH_TOKEN` |
| S3 列举返回空 | 检查数据库连接和索引 |
| 文件 URL 404 | 检查 `PUBLIC_BASE_URL` 配置 |
| SQLite 错误 | 确认 `/app/data` 目录有写权限 |
