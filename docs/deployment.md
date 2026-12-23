# 后端 GitHub Actions 自动部署

按照[这篇文章](https://www.dev.ryozhu.top/2025/02/23/yun-wei/shi-yong-github-actions-docker-zi-dong-hua-bu-shu-nestjs/)的方式，使用 `easingthemes/ssh-deploy@v5.1.0` 同步源码，在服务器运行 Docker Compose 构建和启动服务。本仓库发布 Go 学习与管理 API、迁移命令和清理 worker；原生 `/admin` 管理 UI 位于网页仓库 `grammar`，随 Next.js 学习端一起构建和发布。

## 1. 准备服务器和配置

服务器安装 Docker Engine、Docker Compose v2、rsync 和 OpenSSH。部署用户需要有 Docker 权限，并将部署 SSH 公钥加入其 `~/.ssh/authorized_keys`。

```sh
mkdir -p /home/deploy/apps/grammar-backend
```

参考本仓库的 `.env.example`，在服务器手动创建并编辑 `/home/deploy/apps/grammar-backend/.env`，填写现有数据库的 `DATABASE_URL`、学习网页的公开 HTTPS `APP_URL`、模型密钥等。数据库在宿主机时，可用 `host.docker.internal` 并允许 Docker 网络连接；在其他服务器时填写容器可访问的地址。不要使用容器内的 `localhost`。

Action 的 `EXCLUDE` 排除 `.env` 和 `.env.*`，不会上传本机配置或覆盖服务器的 `.env`，示例配置文件也不会同步。自定义部署路径时，将 `.env` 放在对应目录。

## 2. 配置 GitHub

仓库为 [SaebaRyoo/grammar-backend-go](https://github.com/SaebaRyoo/grammar-backend-go)。在 Settings → Environments 创建 `production`，部署分支设为 `main`；不设置人工审批即可自动发布。

在 Environment 或 Repository Secrets 中添加三项：

| Secret               | 内容                            |
| -------------------- | ------------------------------- |
| `SERVER_HOST`        | 服务器公网 IP 或 SSH 主机名     |
| `SERVER_USERNAME`    | 部署用户，例如 `deploy`         |
| `SERVER_PRIVATE_KEY` | 部署 SSH 私钥全文，包含首尾标记 |

可选 Environment / Repository Variables：

| Variable      | 默认值                              |
| ------------- | ----------------------------------- |
| `SERVER_PORT` | `22`                                |
| `DEPLOY_PATH` | `/home/deploy/apps/grammar-backend` |

路径填写服务器上的绝对路径。前端仓库配置相同的服务器信息，默认部署目录为 `/home/deploy/apps/grammar-web`，两个仓库使用不同目录。

## 3. 工作流和发布顺序

`.github/workflows/deploy.yml` 在 PR 中执行 `go vet`、使用 PostgreSQL 16 专用测试库运行 `go test -race`，并构建生产 Docker 镜像。Docker 构建使用 Go 1.26，构建与运行阶段只处理本 Go 项目。推送 `main` 后检查成功才部署，也可在 Actions 中手动运行 `main`。管理 UI 的检查、Next.js 构建与发布由网页仓库的 CI 完成。

部署直接使用 `easingthemes/ssh-deploy@v5.1.0`：

1. `SCRIPT_BEFORE` 创建部署目录。
2. `SOURCE: ./` 将源码同步到 `TARGET: DEPLOY_PATH`。
3. `SCRIPT_AFTER` 进入部署目录，首次自动创建外部网络 `grammar-production`。
4. 构建 `grammar-backend:production`，运行 `migrate`，成功后启动 `api`、`cleanup` 并等待服务就绪。

首次先发布后端并等待成功，再发布前端。两端随后可以独立发布。后端在共享网络中的别名为 `grammar-api`，前端使用 `http://grammar-api:8080` 连接。后端只将端口映射到宿主机 `127.0.0.1:8080`。

宿主机 Nginx 使用前端仓库的 `nginx/grammar.conf` 提供 HTTPS，整站代理到 `127.0.0.1:3001`。后端 `APP_URL` 填写相同的 HTTPS 域名，例如 `https://grammar.example.com`，末尾不加斜杠。保留 Next.js 对 `/api/*` 的转发，让学习端和 `/api/v1/admin` 管理端的会话保持独立。

启用 AI 队列时先完成 `013-ai-jobs.sql` 迁移并更新全部 API，再发布支持轮询的网页和 App。并发配置、重启恢复及排队情况查询见 [AI 队列上线检查](ai-queue-capacity.md#接口与上线检查)。

从旧联合 Compose 切换时，先停止旧的 `web`、`api`、`cleanup`，释放端口并避免重复 worker；保留现有 PostgreSQL 和数据卷。

## 4. 常用命令

在服务器部署目录执行：

```sh
cd /home/deploy/apps/grammar-backend
docker compose -f compose.production.yaml ps
docker compose -f compose.production.yaml logs --tail 100 api cleanup
```

手动更新时先构建镜像，迁移成功后再更新服务。SSH 工作流通过标准输入传递脚本，迁移命令用 `-T` 关闭伪终端，并用 `</dev/null` 防止容器读走后续命令。

```sh
docker compose -f compose.production.yaml build api &&
  docker compose -f compose.production.yaml run --rm --no-deps -T migrate </dev/null &&
  docker compose -f compose.production.yaml up -d --no-build --wait --wait-timeout 120 api cleanup
```

本地部署继续使用 README 中的 `compose.yaml`，相邻网页项目的联合 Compose 可一起编排两个项目；自动部署使用 `compose.production.yaml`。继续使用现有 PostgreSQL、账号、管理员与无限积分授权和学习记录，管理 UI 调整无需搬迁或重置数据。`admin-access`、`credits-access` 命令继续在后端执行。
