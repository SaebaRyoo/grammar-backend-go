# Grammar Backend

独立的 Go 后端，支持网页、小程序与移动端共用 API，包含 `/api/v1/admin` 管理业务接口。构建与运行使用 Go，管理页面由相邻的 Next.js 项目 `../grammar` 提供。

## 技术栈

- Gin：HTTP 路由、CORS、恢复与请求日志中间件。
- GORM + PostgreSQL：数据访问和事务，复杂聚合、行锁保留显式 PostgreSQL SQL。
- Viper：配置文件和环境变量，环境变量优先。
- Zerolog：JSON 结构化日志；不记录密码、token、请求正文或题目内容。
- Cobra：`serve`、`migrate`、`cleanup`、`worker`、`healthcheck`、`admin-access`、`credits-access` 命令。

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

## 运营管理台

管理 UI 位于相邻 Next.js 项目 `../grammar`：`app/admin` 提供原生管理布局与页面路由，`components/admin`、`lib/admin` 保存组件与请求逻辑，与学习端共用一次构建和同一个前端镜像。本项目提供 `/api/v1/admin` 接口、管理会话鉴权及授权 CLI。

在本项目目录执行以下命令，将示例邮箱替换为已在学习端注册的运营账号。

```sh
go run ./cmd/grammar --config .env migrate
go run ./cmd/grammar --config .env admin-access grant operator@example.com
go run ./cmd/grammar --config .env serve
```

再按[网页项目说明](../grammar/README.md#本地启动)启动 Next.js，打开 `http://localhost:3001/admin` 并使用该账号登录。管理页面请求同源 `/api/v1/admin/...`，由 Next.js 通用 API gateway 转发到 Go。Go 的 `/admin` 不再提供页面。

撤权使用 `admin-access revoke operator@example.com`，之后的管理请求会立即重新校验权限。Docker 部署可以运行 `docker compose exec api /app/grammar admin-access grant operator@example.com`。无限积分授权继续使用 `credits-access grant operator@example.com`，撤销使用 `credits-access revoke operator@example.com`。管理页面调整复用已有数据库、账号、授权和学习记录，无需搬迁或重置数据。

### 运营功能与统计口径

- **概览**支持近 7、14、30 个北京时间自然日。活跃学习者是发生过任一运营事件的去重身份。多天的活跃人数按整个区间去重。训练完成率为本期创建且截至查询时已完成的训练数除以本期创建数。环比截止到上一周期的相同本地时刻，分母为零时显示横线。
- **事件明细**支持按类型过滤和游标翻页。浏览与推荐点击从新版学习网页上线后开始采集。注册、创建训练、训练答题、完成训练和随堂自测直接来自已提交的业务记录，包括数据库已有的历史。重复提交同一答案只产生一条对应的答题记录。
- **课程管理**提供全部语法课程的浏览、推荐点击、答题统计和首页推荐开关。最近加入的推荐排在前面，学习首页与规则页在打开或重新获得焦点时获取推荐列表。
- **学员管理**支持按姓名、邮箱搜索和筛选待跟进名单。训练次数与答题次数为累计值。跟进标记供管理员协作使用。

### 运营接口

管理端使用独立的 HttpOnly 会话 Cookie，仅发送至 `/api/v1/admin`。学员与管理员可以在同一浏览器分别登录、退出。访客练习只在学习端登录或注册时归入学员账号。升级后管理员首次进入后台需重新登录。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| POST | `/api/v1/analytics/events` | 采集 `page_view` 或 `featured_click`，成功或重复提交返回 204 |
| GET | `/api/v1/featured-rules` | 学习端读取已排序的 `ruleIds` |
| POST | `/api/v1/admin/auth` | `action: "login"` 携带邮箱和密码，成功返回 `{user}`；`action: "logout"` 退出后台 |
| GET | `/api/v1/admin/me` | 读取当前管理员 |
| GET | `/api/v1/admin/overview?days=7` | 当前周期、对比周期、逐日趋势、事件构成和课程排行 |
| GET | `/api/v1/admin/events?days=7&type=page_view` | 事件明细，下一页用 `cursor` 参数传回 `nextCursor` |
| GET | `/api/v1/admin/courses?days=7` | 课程推荐状态与时段内统计 |
| POST | `/api/v1/admin/courses/:id/featured` | 设置推荐，提交 `{"featured":true}` 或 `{"featured":false}` |
| GET | `/api/v1/admin/learners?q=&page=1` | 搜索并分页读取学员，可加 `followup=true` |
| POST | `/api/v1/admin/learners/:id/followup` | 设置跟进状态，提交 `{"followup":true}` 或 `{"followup":false}` |

网页事件提交 `{ "id": "<UUID>", "type": "page_view", "page": "lesson", "ruleSlug": "present-simple-2" }`。身份由服务端从现有会话确定，事件按服务器接收时间入库。同一身份每分钟最多接收 120 个新网页事件，重试沿用事件 UUID。采集字段仅包含预定义页面类别和可选的公开课程标识。网页尊重浏览器的 Do Not Track 设置。游客登录时已采集的访问与练习一起归入账户。

## API

推荐新客户端使用 `/api/v1`；网页已有 `/api` 路径兼容。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/content/:filename` | 材料配图等静态资源，可独立于网页服务使用 |
| GET | `/healthz` | PostgreSQL 与服务就绪检查 |
| GET/POST | `/api/v1/auth` | 当前身份；login/register/logout |
| GET | `/api/v1/providers` | 可用出题服务 |
| GET | `/api/v1/scenario-categories` | AI 场景分类、所属主题及中英文示例 |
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
  "scenarioCategories": ["shopping", "transport"],
  "provider": "deepseek",
  "count": 10,
  "timeZone": "Asia/Shanghai"
}
```

`scenes` 支持多选 `work`、`life`、`gaming`、`history`、`custom`；题量至少覆盖每个所选语法点和场景。选中 `custom` 时增加 `customScene`（3–300字），并使用 DeepSeek 或 OpenAI。自定义场景可以与内置场景组合。本地题库只支持内置场景。

AI 练习从 `data/scenario-cards.json` 取材。每张卡给出人物关系、地点、交际目的、障碍、语体和适配语法。课程和所选章节决定实际考点与难度。可选的 `scenarioCategories` 使用分类接口返回的 ID。上例将生活题限定在购物和交通，职场题仍从职场主题取材。省略分类时，由系统在各主题中搭配。首次出题时会为整次训练选好卡片，后续补题和重试沿用这份安排。

整套题目按所选场景轮换分配，后续批次从已生成题数继续，避免每批重新从第一个场景开始。每题围绕分配到的一个场景出题。训练详情与历史记录均返回 `scenes`。旧客户端仍可提交单值 `scene`，响应中的 `scene` 为首个场景。新增 `004-multi-scenes.sql` 迁移保存数组并补齐旧记录，部署前执行 `migrate`。

保持薄弱点加权、每点至少1题、每批最多5题、重复句式检查和失败批次重试。提示词建议约三成题目使用适合当前等级的较长句，实际比例可以浮动。DeepSeek 默认，OpenAI 可选；本地题库须显式选择 `bank`，不静默降级。真实 AI 请求仍受模型服务可用性及响应质量影响。

首次返回的题目不含答案或解析；提交 `{questionId,choice}` 后返回本题结果。语法正确率基于已提交答题记录计算。

AI 每批生成后，会通过当前所选模型发起独立的内容审校请求。审校输入包含四个选项分别填回后的完整句子、知识点和原始解析，隐藏预设答案索引；模型先逐项判断语法和语境，再由代码核对答案唯一性、原答案及解析一致性。未通过的题目单独重写一次并再次审校，通过的题目沿用原内容。审校响应缺项或服务失败时，该批次会返回可重试错误。此流程用于新生成和后续补充的题目，既有题目与答题记录不自动改写。

`011-ai-review.sql` 为模型用量新增 `purpose` 和 `validation_error`。部署本轮改动时先执行 `migrate`。管理台用“题目生成”“内容审校”区分调用，并显示校验说明。生成、重写和审校的实际 token 均计入供应商成本，积分试算按已确认的批次价目结算。独立审校会增加模型调用和等待时间，教学准确性仍需要持续抽查。

## 独立场景表达

`POST /api/v1/expression` 创建一份自主表达练习，与选择题训练独立。请求包含 `requestId`（客户端 UUID，重试沿用）、`topic`、`level`（A1–C1）、`provider`（deepseek/openai）和 `language`（zh/en）。`topic` 使用场景分类 ID，或用 `custom` 并填写 3–200 字的 `customTopic`。服务端提供具体场景、角色、交流对象、2–3 个交际目标和 5–8 个可选词汇，不预设语法考点，也不提前生成答案或句型提示。

`GET /api/v1/expression/:id` 恢复本人练习。`POST /api/v1/expression/:id/feedback` 提交 `{ "text": "..." }`（最多 1,500 字符），返回交际目标完成情况、实际使用的语法、错误修正与可选润色、保留原意的修改版和一种参考表达。允许不同的合理说法，不以词汇是否全部使用或是否匹配参考答案判错。模型只能引用用户原文中实际出现的片段来提出修正与分析语法；结构不合格的反馈会返回可重试错误。

启用前执行 `migrate` 应用 `012-expression-practice.sql`。场景与反馈默认保存 7 天，沿用 `QUESTION_RETENTION_DAYS`，清理命令的 `expressions` 为待清理或已清理的独立练习数。访客登录后练习归入账户。创建按身份和 `requestId` 防重，相同文字的反馈重试复用已保存结果；失败保留之前提交的文字与反馈。每身份滚动 24 小时最多创建 20 份场景，每份最多反馈 5 个版本。独立练习目前不走选择题训练的积分试算，也不计入其规则正确率；模型调用仍会产生供应商费用，用量写入现有模型日志。上线计费前需为该入口单独配置计费策略。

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

独立 Compose 提供 `migrate`、`api`、`cleanup`，默认 API 仅映射到宿主机 `127.0.0.1:8080`；由 Nginx/Caddy 提供公开 HTTPS。数据库在 Docker 宿主机时可用 host.docker.internal（已配置 host-gateway），数据库须允许容器网络连接。Dockerfile 的构建与运行阶段只处理 Go 项目，镜像包含 Go 二进制及其数据资源；配置从服务器 `.env` 注入。

也可在相邻网页项目中使用本地联合 Compose，一起编排 web/API/清理服务。网页项目自己的镜像提供学习端与管理 UI；本项目可以独立构建和部署。

```sh
docker compose logs -f api cleanup
docker compose run --rm --no-deps api cleanup --dry-run
```

## GitHub Actions 自动部署

`.github/workflows/deploy.yml` 在 PR 中运行隔离 PostgreSQL 集成测试和 Go Docker 构建，推送 `main` 后检查成功才使用 `easingthemes/ssh-deploy@v5.1.0` 同步源码，在服务器构建镜像、执行迁移并启动学习与管理 API、清理任务。管理 UI 随网页仓库的 Next.js 发布。服务器 `.env`、三个 GitHub Secrets 和部署路径配置见[自动部署说明](docs/deployment.md)。

## 验证

```sh
go test ./...
go vet ./...
# 使用专用测试库；测试会运行迁移并清理自己创建的账户/训练。
TEST_DATABASE_URL=postgresql://... go test -race ./...
```

包含旧密码/登录兼容、用户隔离、并发与幂等答题、CORS、移动端 token、AI模拟、题量分配和长句比例浮动、过期清理保留统计等测试。生产库不要用作测试库。


## 增量生成与答题

009 迁移增加AI出题的积分试算。管理台增加「计费试算」「模型价目表」「积分流水」。初始五档积分是示例价格，供应商费率留空，实际收款为0。模型成本按每次请求的有效费率版本和返回用量计算，包括失败重试；缺少费率或用量时标为待核对，按币种分别汇总。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| POST | `/api/v1/billing/quotes` | 用训练参数获取整套试算，或传 `sessionId` 获取剩余题目的试算 |
| GET | `/api/v1/billing/account` | 当前学员或访客的试算汇总 |
| GET | `/api/v1/billing/ledger?page=1` | 当前身份的试算流水 |
| POST | `/api/v1/training/:id/billing/cancel` | 暂停后续生成，释放剩余预留 |
| GET | `/api/v1/admin/billing/overview?days=30` | 试算与模型成本统计 |
| GET / POST | `/api/v1/admin/billing/prices` | 读取或发布模型价目版本 |
| GET | `/api/v1/admin/billing/ledger?q=&page=1` | 按姓名、邮箱或训练编号检索流水 |
| GET | `/api/v1/admin/billing/usage?days=30&provider=&page=1` | 调用用量、校验结果、交付状态和费率版本 |

报价有效期15分钟，创建训练时传 `quoteId` 锁定积分价并对重复请求防重。预留有效期24小时，每批保存与交付记账在同一事务内完成。后续生成失败后，未确认报价就尝试补题会返回 `BILLING_CONFIRMATION_REQUIRED`；重新获取报价并在补题请求中带上新的 `quoteId` 即可继续。提前确认报价会恢复预留，实际出题仍在剩余可答题不超过两题时触发。学习端与管理端使用各自独立的登录会话。旧客户端首次创建训练未传报价时，服务端自动创建试算报价。

008 迁移为 `training_questions` 新增可空的 `structure` JSONB 字段。新生成的 AI 题目在作答前就返回结构标注，首次保存与后续批次追加使用相同字段。填空题的 `structure.sentence` 是按顺序排列的 `{text, role, kind?}` 片段，文本拼接必须与含 `___` 的原题完全一致；整句选择题的 `structure.options` 按原顺序包含四组片段。后端校验原文、空白完整性和术语枚举，公开接口只输出这些定型字段。前端根据术语显示中英文教学说明。已有题目可以没有该字段，结构标注的教学准确性需要持续抽查。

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
