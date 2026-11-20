# Grammar Backend

独立的 Go 后端，支持网页、小程序与移动端共用 API。运行不依赖 Next.js 或 Node.js。

## 技术栈

- Gin：HTTP 路由、CORS、恢复与请求日志中间件。
- GORM + PostgreSQL：数据访问和事务，复杂聚合、行锁保留显式 PostgreSQL SQL。
- Viper：配置文件和环境变量，环境变量优先。
- Zerolog：JSON 结构化日志；不记录密码、token、请求正文或题目内容。
- Cobra：`serve`、`migrate`、`cleanup`、`worker`、`healthcheck` 命令。

## 本地运行

需要 Go 1.26+、现有 PostgreSQL：

```sh
# 本次迁移已生成 .env；新环境首次配置时再复制示例。
test -f .env || cp .env.example .env
# 编辑 .env：DATABASE_URL、APP_URL、模型密钥等；本地 APP_URL=http://localhost:3001
# 本地数据库请使用实际本机地址；host.docker.internal 是容器访问宿主机时使用。
go mod download
go run ./cmd/grammar --config .env migrate
go run ./cmd/grammar --config .env serve
```

默认监听 `:8080`。网页项目的 `.env.local` 设置 `GO_API_URL=http://127.0.0.1:8080`，网页仍使用相对路径 `/api/...`，由 Next.js 转发。生产部署 `APP_URL` 使用公开 HTTPS origin；额外浏览器来源写入 `CORS_ORIGINS`（逗号分隔），不使用通配符。

本次迁移已将原网页项目的数据库/模型配置移入本项目 `.env`，网页侧只保留 `GO_API_URL`。配置路径显式指定，默认 `DATA_ROOT=.`，从后端项目目录执行。本机 8080 已被 Nginx 使用，因此本机 `.env` 设置为 `127.0.0.1:8081`，前端地址已同步；Docker 会覆盖为容器内 `:8080`。

## 数据兼容

复用原有 PostgreSQL 表和 `grammar_schema_migrations` 版本记录。原 Node scrypt 密码、登录 cookie、账户、训练和答题统计保持兼容。不要使用 GORM AutoMigrate 重建这些表；结构变更通过 `db/*.sql` 的版本迁移执行。

`migrate` 幂等，并同步内容种子。题目默认7天过期；删除正文后成绩和规则正确率仍保留。答题有所有者校验、顺序校验、事务锁及幂等处理。

## API

推荐新客户端使用 `/api/v1`；网页已有 `/api` 路径兼容。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/content/:filename` | 材料配图等静态资源，可独立于网页服务使用 |
| GET | `/healthz` | PostgreSQL 与服务就绪检查 |
| GET/POST | `/api/v1/auth` | 当前身份；login/register/logout |
| GET | `/api/v1/providers` | 可用出题服务 |
| POST | `/api/v1/training` | 创建训练 |
| GET | `/api/v1/training/:id` | 读取本人有效训练 |
| POST | `/api/v1/training/:id/refill` | 接近缓冲区末尾时补充下一批题目 |
| POST | `/api/v1/training/:id/answer` | 提交本题答案 |
| GET | `/api/v1/progress?timeZone=Asia/Shanghai` | 成绩摘要、规则统计和连续学习天数 |
| GET | `/api/v1/study/streak?timeZone=Asia/Shanghai` | 只读取连续学习天数和今日打卡状态 |
| POST | `/api/v1/lesson-checks/answer` | 记录笔记随堂自测的一次选答 |
| GET | `/api/v1/rules/stats?timeZone=Asia/Shanghai` | 本人历史与当天正确率 |
| GET | `/api/v1/content` | 全量学习内容快照 |
| GET | `/api/v1/rules` | 规则和分组 |
| GET | `/api/v1/rules/:slug` | 单条语法规则及章节 |
| GET | `/api/v1/materials`、`/api/v1/materials/:slug` | 学习材料 |
| GET | `/api/v1/hubs`、`/api/v1/documents` | 主题与说明内容 |

POST 使用 `Content-Type: application/json`。错误为 `{ "error": "...", "code": "..." }`，常见状态400参数、401身份、403来源、404不存在、409顺序冲突、410过期、429限流、502上游生成失败、503服务配置或数据库错误。

训练或随堂自测提交一题即可自动打卡。随堂自测提交 `{ "sectionId": "1001-1", "choice": 0, "attemptId": "<UUID>", "timeZone": "Asia/Shanghai" }`，每次选答生成一个 UUID，重试沿用原值。自测和学习记录接口均在 `streak` 字段返回打卡结果，单独查询打卡接口时直接返回该对象。

`currentDays` 是当前连续天数，`checkedInToday` 表示今天是否已打卡，`lastStudyDate` 为最近学习的本地日期或 `null`。所有日期按请求中的 IANA 时区计算，省略时按 UTC。同一天答多题算一天，昨天学过则今天可以接续，错过一整天后重新累计。历史训练答题和已过期训练的答题均计入。访客登录或注册后，打卡随训练记录一起归入账户。

### 小程序/移动端身份

```json
{ "action": "login", "email": "you@example.com", "password": "..." }
```

登录/注册返回 `{user,token,expiresAt}`，网页同时设置 HttpOnly cookie。原生客户端保存 token，之后使用：

```http
Authorization: Bearer <token>
```

未登录 GET auth 会返回 `guestToken`，客户端可保存后通过 `X-Guest-Token` 携带；登录时也携带此头，已有访客训练会归入账户。浏览器使用访客 cookie。退出时携带 Bearer token 或登录 cookie，会撤销该登录会话。Bearer token 应存放在平台提供的安全存储中；HTTPS由入口反向代理提供。

### 创建训练

```json
{
  "ruleIds": [2, 5],
  "sectionIds": [],
  "scenes": ["work", "life"],
  "provider": "deepseek",
  "count": 10,
  "timeZone": "Asia/Shanghai"
}
```

`scenes` 支持多选 `work`、`life`、`gaming`、`history`、`custom`；题量至少覆盖每个所选语法点和场景。选中 `custom` 时增加 `customScene`（3–300字），并使用 DeepSeek 或 OpenAI。自定义场景可以与内置场景组合。本地题库只支持内置场景。

整套题目按所选场景轮换分配，后续批次从已生成题数继续，避免每批重新从第一个场景开始。每题围绕分配到的一个场景出题。训练详情与历史记录均返回 `scenes`。旧客户端仍可提交单值 `scene`，响应中的 `scene` 为首个场景。新增 `004-multi-scenes.sql` 迁移保存数组并补齐旧记录，部署前执行 `migrate`。

保持薄弱点加权、每点至少1题、每批最多5题、重复句式检查和失败批次重试。提示词建议约三成题目使用适合当前等级的较长句，实际比例可以浮动。DeepSeek 默认，OpenAI 可选；本地题库须显式选择 `bank`，不静默降级。真实 AI 请求仍受模型服务可用性及响应质量影响。

首次返回的题目不含答案或解析；提交 `{questionId,choice}` 后返回本题结果。语法正确率基于已提交答题记录计算。

## 清理任务

```sh
go run ./cmd/grammar --config .env cleanup --dry-run
go run ./cmd/grammar --config .env cleanup --run
go run ./cmd/grammar --config .env worker
```

`cleanup` 默认仅预览；`worker` 启动时清理一次，成功后24小时再执行，失败后5分钟重试。不要重复安装多套定时任务。日志为JSON，可通过 `LOG_LEVEL` 控制级别。

## Docker

```sh
test -f .env || cp .env.example .env
# 修改 .env 中的数据库地址和公开 APP_URL
docker compose up -d --build
```

独立 Compose 提供 `migrate`、`api`、`cleanup`，默认 API 仅映射到宿主机 `127.0.0.1:8080`；由 Nginx/Caddy 提供公开 HTTPS。数据库在 Docker 宿主机时可用 host.docker.internal（已配置 host-gateway），数据库须允许容器网络连接。镜像不包含 `.env`。

也可在相邻网页项目中使用联合 Compose，一起启动 web/API/清理服务。此项目可以单独构建和部署。

```sh
docker compose logs -f api cleanup
docker compose run --rm --no-deps api cleanup --dry-run
```

## 验证

```sh
go test ./...
go vet ./...
# 使用专用测试库；测试会运行迁移并清理自己创建的账户/训练。
TEST_DATABASE_URL=postgresql://... go test -race ./...
```

包含旧密码/登录兼容、用户隔离、并发与幂等答题、CORS、移动端 token、AI模拟、题量分配和长句比例浮动、过期清理保留统计等测试。生产库不要用作测试库。


## 增量生成与答题

AI 训练会先保存整套题目的固定计划（语法点配额和目标题数），但首次只生成最多5题，成功后立即返回201进入答题。显式选择本地题库时仍即时准备全部题目。

响应中的 `questionCount` 是整套目标题数，`generatedCount` 是当前已生成题数；`generationStatus` 为 `pending`、`generating`、`failed` 或 `complete`（该状态指题目生成结束，并不表示已经全部答完）。训练完成仍由 `completedAt` 和目标总题数判断。`generationError` 提供可重试提示，不包含私有生成计划。

当剩余可答题不超过2题时，客户端可请求：

```http
POST /api/v1/training/:id/refill
Content-Type: application/json
Authorization: Bearer <token>

{"generatedCount":5}
```

- 返回201：追加了一批最多5题，响应为最新训练。
- 返回200：已有新题、目标全部生成，或缓冲区仍充足，无需再调用模型；响应为最新训练。
- 返回202：同一训练正在生成或服务暂忙，按 `Retry-After` 稍后重试相同请求。重复请求不会重复追加。
- 返回502：当前批次生成或校验失败，已有题目和答案保留，可重试当前批次。
- 返回410：训练已经过期，停止生成和答题。

补题与评分使用独立请求，补题不持有评分所需的训练行锁。跨进程 advisory lock、客户端已知题数游标和追加事务共同防重；每进程最多2个补题任务，避免占满连接池。生成计划存入 PostgreSQL，页面刷新或服务重启后可继续。客户端拿到补题响应时应合并追加的题目，不重置当前选项和解析，不把缓冲区耗尽当作整套完成。

后续批次始终沿用原语法点配额，并把已接受的完整例句传给模型进行跨批次去重；不会把用户答案或个人账户信息传给模型。模型的语义质量仍存在自然波动，分批本身不应降低既有校验标准。本次新增003迁移；旧训练默认标为已完整生成，不重做已有题目。
