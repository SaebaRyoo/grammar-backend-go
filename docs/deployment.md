# 后端 GitHub Actions 自动部署

GitHub Runner 构建 API 镜像，通过 SSH 检查服务器状态，再用 rsync 发送本次需要的文件。服务器离线导入镜像。生产数据库由后端 Compose 管理，日常发布复用已有容器。原生 `/admin` 管理 UI 随网页仓库 `grammar` 的 Next.js 学习端发布。

## 1. 准备服务器和配置

服务器安装 Docker Engine、Docker Compose v2、Bash、rsync 和 OpenSSH。接口检查脚本需要 curl。部署用户需要有 Docker 权限，并将部署 SSH 公钥加入其 `~/.ssh/authorized_keys`。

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

首次部署前准备好目录和 `.env`。自定义路径时使用不含空格的绝对路径。工作流同步 `compose.production.yaml`、`deploy.sh`、`check-api.sh` 和必要的镜像压缩包，保留服务器配置和其他文件。旧版流程留下的源码不会再自动更新。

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

### 日常发布

1. 构建任务将 API 镜像、Compose 文件和脚本打包为 `backend-release`，保留 7 天。CI 测试仍使用独立的 PostgreSQL 服务。
2. 部署任务的 `publish.sh` 核对服务器目录、`.env` 和 CPU 架构，上传 Compose 文件和脚本。通过 `bash deploy.sh probe` 判断是否需要传输 PostgreSQL 镜像。
3. 服务器导入 API 镜像，确保共享网络 `grammar-production` 存在。下表说明 PostgreSQL 的处理方式。
4. 数据库健康后，临时容器执行 `migrate`。迁移失败时终止发布，保留原有应用。成功时使用 `--no-deps` 单独更新 `api`，等健康检查通过后更新 `cleanup`。
5. 服务器导入新镜像前给当前后端镜像加上临时标签 `deploy-old-<镜像 ID>`。`api` 和 `cleanup` 都就绪后删除临时标签，正常情况下每个服务只保留 `production` 版本。发布失败时保留临时标签，下一次成功发布时重试清理。此流程不处理 PostgreSQL 镜像和数据。回退代码重新发布前，请确认旧版应用兼容当前数据库结构。

| 探测结果 | 服务器状态 | 动作 |
| --- | --- | --- |
| `reuse` | 已有 PostgreSQL 容器 | 运行中的容器保持原样，停止的容器用 `start` 启动，等待健康检查 |
| `cached` | 容器不存在，已有指定版本的本地镜像 | 用本地镜像创建容器 |
| `bootstrap` | 容器和指定版本的镜像均不存在 | Runner 按固定摘要下载对应架构的镜像，传送 `postgres.tar.gz`，服务器导入并创建容器 |

### 迁移与数据同步

每次部署按文件名检查 `grammar_schema_migrations`。新增结构变更要创建新的编号 SQL 文件，修改已登记文件不会重新执行。首次应用 `016-seed-state.sql` 后，课程和场景各同步一次，校验值写入 `grammar_seed_state`。之后分别比较课程资料和场景文件的 SHA-256。文件内容未变时，跳过对应的写入。校验值、基础数据和新 SQL 处于同一事务，失败时一起回滚。若以后更改同步逻辑而未修改源文件，可在新的版本迁移中删除对应的校验记录来触发重新同步。

只有业务代码变化时，迁移日志中的 `sql_applied` 应为 `0`，`content_synced` 和 `scenes_synced` 都应为 `false`。

### 单独更新 PostgreSQL

生产镜像固定在 PostgreSQL 17.12 Alpine。普通部署保留已有容器，包括旧版 `postgres:17-alpine` 标签启动的容器。变更 PostgreSQL 镜像、宿主机端口或数据库容器配置时，先备份并确认维护时间。更新版本时同步修改工作流中的 `pg_image` 版本及摘要和两份 Compose 的镜像标签。确认提交已进入 `main` 后，在 GitHub Actions 中手动运行后端工作流，勾选 `update_postgres`。这次部署将传输数据库镜像并允许 Compose 按配置变化重建 PostgreSQL 容器，可能短暂断开数据库连接。大版本升级需要单独迁移数据。修改初始化环境变量不会重置已有库的密码。

### 发布顺序与重试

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

日常手动部署时，从目标 Actions 运行下载 `backend-release`，把其中的 `compose.production.yaml`、`deploy.sh`、`check-api.sh` 和 `grammar-backend.tar.gz` 放进部署目录，执行 `bash deploy.sh`。若 `bash deploy.sh probe` 返回 `bootstrap`，请使用 Actions 自动发送数据库镜像。要核对发布前后是否复用同一个数据库容器，两次执行 `docker compose -f compose.production.yaml ps -aq postgres` 对比 ID。

自动部署使用 `compose.production.yaml`。`compose.yaml` 供需要从源码构建的独立 Docker 环境使用。本机日常开发直接执行 [Go 启动命令](../README.md#本地运行)。

## 5. 服务器接口检查

在服务器部署目录按需执行以下命令。任一请求失败时，脚本返回非零状态。前端只转发 `/api/*`，因此 `--web` 会跳过后端专用的 `/healthz`。

```sh
bash check-api.sh
bash check-api.sh --web
# 把示例域名换成你的实际站点
bash check-api.sh --web https://grammar.example.com
```

以下请求可以直接在服务器上执行，无需登录或调用模型。预期 HTTP 状态码均为 200。

```sh
BASE=http://127.0.0.1:8080
# 服务与 PostgreSQL 连接正常时返回 {"status":"ok"}
curl -fsS --max-time 10 "$BASE/healthz"

# 返回 storage、bank 和模型密钥配置状态。此接口不验证密钥能否实际调用模型。
curl -fsS --max-time 10 "$BASE/api/v1/providers"

# 检查场景目录，响应中应有 work 等场景
curl -fsS --max-time 10 "$BASE/api/v1/scenes"

# 使用免费题库试算，不创建训练，预期 mode=free、maxCredits=0
curl -fsS --max-time 10 "$BASE/api/v1/billing/quotes" \
  -H 'Content-Type: application/json' \
  -d '{"ruleIds":[2],"scene":"work","provider":"bank","count":5}'

# 检查 Next.js 到 Go 的转发
curl -fsS --max-time 10 http://127.0.0.1:3001/api/v1/providers
```

如果 `8080` 检查通过而 `3001` 失败，检查前端容器、共享网络和 `GO_API_URL`。如果两个端口都正常但公网请求失败，检查域名、证书及宿主机 Nginx 配置。
