# 后端 GitHub Actions 自动部署

GitHub Runner 构建后端镜像并下载同架构的 `postgres:17-alpine`，通过 `easingthemes/ssh-deploy@v5.1.0` 将两个镜像和生产 Compose 文件传到服务器。服务器通过 `docker image load` 离线导入，部署期间无需访问 Docker Hub、GCR 或 Go 模块代理。原生 `/admin` 管理 UI 随网页仓库 `grammar` 的 Next.js 学习端发布。

## 1. 准备服务器和配置

服务器安装 Docker Engine、Docker Compose v2、rsync 和 OpenSSH。部署用户需要有 Docker 权限，并将部署 SSH 公钥加入其 `~/.ssh/authorized_keys`。

```sh
mkdir -p /home/deploy/apps/grammar-backend
```

本机直接运行 Go，按 [.env.example](../.env.example) 配置本机 `.env`，默认连接 `127.0.0.1:5432`。服务器独立维护 `.env`，参考 [.env.production.example](../.env.production.example) 配置。两端通过相同的五个 `POSTGRES_*` 字段生成连接串。

在服务器部署目录的 `.env` 中填写公开 HTTPS `APP_URL`、模型密钥和以下数据库配置。已有 `.env` 时保留其他配置，补齐缺少的变量即可。将密码填在等号后，含 `$` 或 `#` 等字符时用单引号包裹。

```dotenv
POSTGRES_HOST=postgres
POSTGRES_PORT=5432
POSTGRES_USER=postgres
POSTGRES_PASSWORD=
POSTGRES_DATABASE=grammar
POSTGRES_HOST_PORT=5433
```

- `POSTGRES_PASSWORD` 必填。`POSTGRES_DATABASE` 传给官方镜像的 `POSTGRES_DB`。迁移、API 和清理任务共用 Go 配置加载逻辑。密码直接填写原文，Go 负责转义。旧的完整连接串不再读取，升级时请先补齐分项配置。
- `POSTGRES_PORT` 是应用连接端口，容器默认访问 `postgres:5432`。宿主机通过 `127.0.0.1:5433` 访问，若宿主机端口占用只调整 `POSTGRES_HOST_PORT`。PostgreSQL 只接入后端项目网络，API 同时接入前端共享网络。
- 服务器使用 `/usr/local/docker-volumes/postgre:/var/lib/postgresql/data`。首次部署前确认宿主机目录可供 Docker 挂载。同一台机器上的多个 PostgreSQL 实例不能同时使用这个目录，即使端口不同。
- 复用旧目录时需确认 PostgreSQL 主版本为 17，并使用已有的账号和密码。修改 `.env` 不会重设密码，也不会在已初始化的目录中创建新数据库。若目标库尚不存在，先创建它再执行迁移。
- 空目录会初始化新库。若要保留旧库的账户、学习记录和授权，请先备份旧库，单独启动新库并完成恢复，再运行应用迁移。应用迁移负责建表和更新课程，不会自动复制旧库。

首次部署前准备好目录和 `.env`。自定义部署路径时，将 `.env` 放在对应目录。工作流只同步 `grammar-backend.tar.gz` 和 `compose.production.yaml`，保留服务器配置和目录内的其他文件。旧版流程留下的源码不会再自动更新。

在服务器执行 `docker version --format '{{.Server.Arch}}'` 查看 Docker 引擎的 CPU 架构。默认构建 `amd64` 镜像。如果输出为 `arm64`，在 GitHub 仓库的 Settings → Secrets and variables → Actions → Variables 设置 **Repository variable** `SERVER_ARCH=arm64`。构建任务在进入 `production` 环境前运行，因此该变量需要设在仓库级别。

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

`.github/workflows/deploy.yml` 在 PR 中执行 `go vet`、使用 PostgreSQL 17 专用测试库运行 `go test -race`，并构建生产 Docker 镜像。Docker 构建使用 Go 1.26。推送 `main` 后检查成功才部署，也可在 Actions 中手动运行 `main`。管理 UI 的检查、Next.js 构建与发布由网页仓库的 CI 完成。

发布顺序如下。

1. 构建任务使用 `docker image save` 导出目标架构的 `grammar-backend:production` 和 `postgres:17-alpine`，压缩后与 Compose 文件一起保存为本次运行的 `backend-release` 产物，保留 7 天。PR 只运行检查和构建。
2. 部署任务下载该产物，检查服务器的 `.env` 和 CPU 架构，然后通过 rsync 同步文件。
3. 服务器检查 Compose 配置，导入镜像，删除已导入的压缩包，首次部署时创建外部网络 `grammar-production`。
4. 启动 `postgres` 并等待 TCP 健康检查通过，随后运行 `migrate`。迁移成功后更新 `api` 和 `cleanup` 并等待服务就绪。

传输中断时，可在产物有效期内重跑失败的部署任务。若产物已过期，或改了 `SERVER_ARCH`，请在 Actions 中从 `main` 重新运行整个工作流以构建新镜像。

首次先发布后端并等待成功，再发布前端。两端随后可以独立发布。后端在共享网络中的别名为 `grammar-api`，前端使用 `http://grammar-api:8080` 连接。后端只将端口映射到宿主机 `127.0.0.1:8080`。

宿主机 Nginx 使用前端仓库的 `nginx/grammar.conf` 提供 HTTPS，整站代理到 `127.0.0.1:3001`。后端 `APP_URL` 填写相同的 HTTPS 域名，例如 `https://grammar.example.com`，末尾不加斜杠。保留 Next.js 对 `/api/*` 的转发，让学习端和 `/api/v1/admin` 管理端的会话保持独立。

启用 AI 队列时先完成 `013-ai-jobs.sql` 迁移并更新全部 API，再发布支持轮询的网页和 App。并发配置、重启恢复及排队情况查询见 [AI 队列上线检查](ai-queue-capacity.md#接口与上线检查)。

从旧联合 Compose 切换时，先停止旧的 `web`、`api`、`cleanup`，释放端口并避免重复 worker；保留现有 PostgreSQL 和数据卷。

## 4. 常用命令

在服务器部署目录执行：

```sh
cd /home/deploy/apps/grammar-backend
docker compose -f compose.production.yaml ps
docker compose -f compose.production.yaml logs --tail 100 postgres
docker compose -f compose.production.yaml logs --tail 100 api cleanup
```

手动部署时，从目标 Actions 运行下载 `backend-release`，解压后把其中两个文件放入部署目录。首次部署先创建外部网络。SSH 工作流通过标准输入传递脚本，迁移命令用 `-T` 关闭伪终端，并用 `</dev/null` 防止容器读走后续命令。

```sh
docker network inspect grammar-production >/dev/null 2>&1 || docker network create grammar-production
docker compose -f compose.production.yaml config --quiet &&
  docker image load --input grammar-backend.tar.gz &&
  docker compose -f compose.production.yaml up -d --no-build --pull never --wait --wait-timeout 120 postgres &&
  docker compose -f compose.production.yaml run --rm --no-deps -T migrate </dev/null &&
  docker compose -f compose.production.yaml up -d --no-build --pull never --wait --wait-timeout 120 api cleanup
```

自动部署使用 `compose.production.yaml`。`compose.yaml` 仅供需要从源码构建的独立 Docker 环境使用。本机日常开发直接执行 [Go 启动命令](../README.md#本地运行)。
