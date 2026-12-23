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

## AI 任务队列

详见 [AI 任务队列改造与并发压测记录](docs/ai-queue-capacity.md)，包含 100 人和 500 人同时提交的实测数据、复测命令和上线检查清单。

首次 AI 出题、补题、场景生成、文字批改共用 PostgreSQL 的 `ai_jobs` 表和同一个并发上限。AI 调度随 `serve` 启动。无需另装 Redis，现有 `worker` 负责定时清理。题库训练和普通选择题判分仍即时处理。

升级时先停止旧版 API 接收新任务，等在途请求结束后运行 `go run ./cmd/grammar --config .env migrate`，确认 `013-ai-jobs.sql` 已应用，重启全部 API，再发布网页和 App。旧版 API 不参与队列调度，混跑会绕过全局限制。

| 配置项 | 默认值 | 说明 |
| --- | ---: | --- |
| `AI_CONCURRENCY` | 20 | 同一数据库下所有 API 共用的模型调用并发上限，范围 1–256。所有实例使用相同值。 |
| `AI_QUEUE_CAPACITY` | 1000 | 等待和执行中的任务数上限，范围 1–10000。达到上限时新任务返回 429 和 `AI_QUEUE_FULL`，不为被拒绝的首次训练预留积分。 |

按入队先后调度。每批出题或补题预留最多 5 个模型调用名额，单个场景生成或文字批改预留 1 个。默认配置下，纯出题可同时执行 4 批，纯文字批改可同时执行 20 份。等候模型时不占用数据库连接。开始执行后任务超时为 150 秒，排队时间单独计算。正常停机时未完成的工作回到队列，进程意外退出后由其他 API 在 3 分钟的租约到期后接手。恢复时优先复用已保存的结果，未保存的模型调用可能重发。任务结束后清空输入，清理程序会删除已结束超过 24 小时的任务记录。

模型并发上限只约束同时在途的请求。请结合供应商的并发、每分钟请求量和令牌配额调整。上限过高可能触发供应商限流，队列过长会增加用户等待时间。

### 异步调用

1. 对 `/training`、`/training/:id/refill`、`/expression` 和 `/expression/:id/feedback` 加上 `/api/v1` 前缀，发送带有 `Prefer: respond-async` 请求头的 POST。网页的 `/api` 前缀也支持该协议。
2. 收到 HTTP 202 和 `{"jobId":"…","state":"queued"}` 后，保持原登录或访客身份，按 `Retry-After` 指定的秒数请求 `GET /api/v1/ai/jobs/:id`。等待中或执行中继续返回 202 和 `queued` 或 `running`。请轮询任务，避免再次提交业务请求。
3. 完成后返回原业务的 HTTP 200 或 201 和最新训练或场景数据，失败时返回对应错误。其他用户、无效编号或已清理的任务返回 404。关闭页面会停止轮询，已接收的任务仍会执行。

未发送 `Prefer` 的客户端仍同步等待结果，排队较久时可能超过客户端或网关的超时限制。并发重复提交相同报价、相同补题游标或同一份场景请求时，异步客户端可以复用进行中的任务。与进行中任务冲突的不同内容会返回 409。

## 教材开放题批改

先在后端运行 `go run ./cmd/grammar --config .env migrate` 应用 `015-textbook-review.sql`，再更新全部 API 实例。服务编译时嵌入 `internal/grammar/egiu5.json`，由网页项目 `scripts/egiu/import_book.py` 从同一份教材生成。旧实例无法处理 `textbook` 任务。

`POST /api/v1/textbook/review` 接受同一练习中的一至多份开放题作答。请求示例如下。

```json
{"exercise":"8.3","language":"zh","answers":{"2":"I haven't travelled by bus this week."}}
```

题号和示例由服务端核对。每小题最多 500 个字符，每个身份每小时最多 60 次提交，使用共享 AI 队列中的一个名额。优先使用已配置的 DeepSeek，未配置时使用 OpenAI。使用 `Prefer: respond-async` 时按上文轮询。成功响应中的 `reviews` 数组按 `n` 标识小题，包含 `correct`、`comment` 和 `correction`。返回题号缺失、重复或与提交不符时整批报错，可保留草稿重试。

教材批改不创建训练记录。任务结束时清除输入，反馈保存在 `ai_jobs.textbook_result`，随已完成的队列任务一起清理。浏览器自行保存教材进度。

## 数据兼容

混合条件句已并入「条件句」（21）。快照保留原课程 27 和章节编号，并以 `mergedInto` 标记为兼容入口；公开目录显示 48 课，旧课程 API 路径返回合并后的课程。已有训练与生成计划沿用原编号，学习正确率及运营统计按合并后的课程汇总。部署后运行现有 `migrate` 同步课程元数据，再重启 API 加载新目录；无需删除或重写历史答题。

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
| GET | `/api/v1/scenes` | 13 个内置场景的 ID、中英文名称和图标 |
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
  "scenes": ["travel", "food"],
  "provider": "deepseek",
  "count": 10,
  "timeZone": "Asia/Shanghai"
}
```

训练页和场景表达共用一层场景。多选时按 `scenes` 中的顺序轮换，跨批次继续，每个语法点和每个场景至少有一题。内置场景的 ID 见 `GET /api/v1/scenes`。还可选 `custom` 并提供 3–300 字的 `customScene`，需用 DeepSeek 或 OpenAI。历史记录继续支持单值 `scene` 和旧场景 ID。

### 词库与出题

`data/vocabulary.json` 保存了四册 English Vocabulary in Use 中的短词条及其来源。按教材单元归类，共 362 个单元，忽略大小写去重后有 8,155 个单词和短语。其中 239 个主题单元覆盖 13 个场景，包含 6,234 个不同词条。另外 123 个单元以时间、构词、搭配等通用内容为主，保留在 `shared`，可供自定义场景检索。单元号仅在后端用于追溯和轮换。

`data/vocabulary-glossary.json` 为上述词条提供中文常用义和常见变形。部分释义及词形取自 [ECDICT](https://github.com/skywind3000/ECDICT)（`ecdict.csv` Git blob `0e527e22e0e0d22f012b0ed251a8dddd5891773b`，[MIT 许可](data/ECDICT-LICENSE.txt)），另补充和修订了短语、搭配与常用义。维护词库时同步更新此文件：`word` 填小写原词，`meaning` 填中文释义，`forms` 可选，列出小写变形。`TestGlossaryCoversGrammarCatalog` 检查词条覆盖。启动时只索引语法词库内的词条，按完整单词匹配，较长的短语优先。查词无需模型调用或数据库迁移。

- 选择题先分配语法点与场景，再按课程等级选册。A1 和 A2 对应初级，A1 优先单个词。B1、B2、C1 依次对应中级、中高级和高级。这是按册估算的难度。
- AI 生成时，每题从同一单元取 3 个候选词或短语，优先轮换单元、减少重复。内置场景默认要求正确完整句包含至少一个候选词或短语，接受 `data/vocabulary-glossary.json` 中为该词条列出的变形。例如 `check in` 可以匹配 `checked in`。匹配按完整单词进行，忽略大小写、连字符和标点。只出现在干扰项或解析中的词不计入。
- 每题每轮沿用原语法小节、难度和场景。因选词、重复或内容审校累计被拒 2 次后，从同场景、同难度的词库另选最多 3 个词，找不到新词时沿用原词。累计被拒 3 次后，最后一次生成仅将候选词作为提示。网络和格式错误不计入这两个门槛。换词只影响当前题本轮的重写，保存在训练计划中的原选词保持不变。
- 自定义描述按中英文关键词匹配主题，优先使用描述中明确提到的词。没有匹配主题时，检索该册全部单元，仍无匹配时仅提供可选的时间词。自定义场景以用户原文为准。
- 本地题库用 `data/question-bank.json` 中的动作搭配与语法模板组题。启动时校验每个方括号中的词都来自对应场景和难度的词库，题目生成时随机轮换搭配。

### 场景和分级词汇示例

| 场景 | A1–A2 | B1 | B2 | C1 |
| --- | --- | --- | --- | --- |
| 居家与日常 `home` | living room | central heating | do the ironing | penthouse |
| 人物与关系 `relationships` | cousin | friendship | make friends | rift |
| 饮食与餐厅 `food` | menu | ingredients | side dish | nutrition label |
| 购物与消费 `shopping` | receipt | refund | credit limit | contactless |
| 旅行与交通 `travel` | return ticket | package holiday | guesthouse | scheduled flight |
| 校园与学习 `school` | textbook | do research | thesis | academic journal |
| 职场与商务 `work` | office | interview | customer care | notice period |
| 运动与休闲 `leisure` | guitar | tournament | marathon | glowing review |
| 身体与健康 `health` | dentist | sore throat | immune system | prescription |
| 科技与媒体 `digital` | send a text | attachment | privacy settings | soundbite |
| 自然与环境 `nature` | forest | endangered animals | global warming | bird sanctuary |
| 社会与文化 `society` | festival | election | democracy | centenary |
| 对话与情感 `conversation` | Thank you | I see what you mean | small talk | compromise |

### 重建词库

更新词库时，在安装了 `pdfplumber` 的 Python 环境中从后端目录运行以下命令。目录应包含初级和高级第 3 版、两册中级第 4 版的英文原名 PDF。脚本按这四版的索引版式读取，过滤音标、占位符和残缺条目，并同步网页与 App 的 `data/scenes.json`。

```sh
python3 scripts/import_vocabulary.py /path/to/books --client ../grammar --client ../grammar-app
```

运行时只读取本地 JSON。更新场景后，重新构建后端及客户端，运行 `migrate` 同步数据库的场景名称，重启服务。

### 生成与审校

训练按薄弱点加权，每个语法点至少分配 1 题。默认使用 DeepSeek，也可以选 OpenAI。使用本地题库需显式选择 `bank`，模型出错时不会自动切到题库。提示词建议约三成题目使用适合当前等级的较长句，实际比例可以浮动。

首次返回的题目不含答案或解析。提交 `{questionId,choice}` 后返回本题结果。语法正确率基于已提交答题记录计算。

首批和后续补题每轮最多处理 5 题。每题独立生成并审校，两个步骤都计入 AI 任务队列的全局并发上限。

语法出题和审校共用 [审校标准](internal/grammar/question_rubric.json)，涵盖题型、考点、场景、上下文、解析和重复性。新增标准时，在 JSON 里加一个英文键和对应的判断说明。服务端会自动生成审校结果模板并核对所有键。文件随 Go 程序编译，修改后重新构建并重启后端即可。

- 本地先核对训练计划、必填字段、长度上限、四个互异选项、答案索引、空白标记和指定词。没有空白的题干交给审校判断是否明确要求选择整句，允许 `Pick the best sentence.` 等多种表达。
- 相同的填空题干或正确完整句会被直接拦截。其他句子按词序相似度选取最多 4 个例句供审校对照，包括同批正在审校的其他例句。相似度只用于排序。词汇练习也使用这套查重方式。
- 审校时隐藏预设答案索引，提供场景、语法小节、解析、结构标注及四个选项各自组成的完整句子。服务端要求唯一有效选项与答案一致，其他选项均明确无效，且每项标准都返回 `pass`。出现 `fail` 或 `uncertain` 时，反馈包含对应的标准和审校意见。审校漏项或格式有误时，对同一份草稿再审校一次。
- 审校同时判断句子成分和从句划分，明确保留现有标注或提供修正版。服务端检查标注能否还原原文、空白是否完整、标签和层级是否合法。修正标注不能改写题干和选项。正常流程仍为每题一次生成、一次审校，审校输入会多用一些 token。
- AI 题目通过审校后，服务端在保存前随机打乱四个选项，并同步更新正确答案索引和选项的句子结构标注。本地题库使用相同的逻辑。每题只打乱一次，正确答案可以留在原位或连续出现在同一位置。继续练习、补题或复盘时，已保存题目的选项顺序保持不变。
- 单题未达标时只重写该题，每题每轮最多生成 4 次，含首次。换词或将词汇改为可选时，丢弃要求使用旧词的反馈。每份新草稿都要重新检查题型、语法小节、答案唯一性和解析一致性。并发通过审校的题目入选前会再次互相查重。
- 每轮最长等待 2 分钟。该轮结束时按计划顺序一次返回通过的题目，保留已交付题目的顺序及答题记录。达到重试上限或审校不可用的题目会留在服务端计划中，下次补题时优先处理。只有本轮没有新题通过时才会因出题质量失败，未通过审校的草稿不会展示给学习者。

`011-ai-review.sql` 为模型用量新增 `purpose` 和 `validation_error`。待补题号保存在现有生成计划中。管理台区分题目生成与内容审校，记录实际 token 和校验说明。单题请求会增加模型调用次数，供应商成本可能上升。学习者按确认的报价结算，重写及重新审校不另扣积分。每组按已交付比例累计取整，再扣除已结算值，同一报价拆分交付的最终积分与整组交付一致。

## 词汇练习

网页入口为 `/vocabulary`。部署时先执行 `go run ./cmd/grammar --config .env migrate` 应用 `014-vocabulary-practice.sql`，重启全部 API 实例，再发布网页。迁移新增两张词汇表，并把 `vocabulary` 加入任务队列。旧版调度器不能领取这种新任务。

| 请求 | 行为 |
| --- | --- |
| GET `/api/v1/vocabulary` | 获取词库、册别、单元预览、可用模型、个人词汇记录和最近未完成的练习 |
| POST `/api/v1/vocabulary` | 创建并保存选词计划，按身份和 `requestId` 防重，返回练习 ID 和实际题数 |
| GET `/api/v1/vocabulary/:id` | 恢复当前身份的练习，隐藏未答题的答案和解析 |
| POST `/api/v1/vocabulary/:id/refill` | 传 `generatedCount`。首轮及剩余可答题不超过 2 题时，通过 AI 队列生成最多 5 题 |
| POST `/api/v1/vocabulary/:id/answer` | 传 `questionId` 和 `answer`，选择题提交选项原文，词形题提交英文单词。重复提交沿用第一次结果 |

```json
{
  "requestId": "57175294-07a6-4663-bfc4-20139e893100",
  "source": "evu", "book": "intermediate",
  "scope": "scenes", "scenes": ["travel", "food"],
  "mode": "mixed", "count": 10, "provider": "deepseek"
}
```

按单元练习使用 `scope=unit` 和正整数 `unit`，可选非主题单元。按本册薄弱词练习使用 `scope=weak`。这两种范围都省略 `scenes`。服务端按词库、册别、单元和词条统计，最近一次答错的词进入复习，答对后移出。访客登录时迁移词汇记录。清理过期练习时删除题干、解析、计划与输入内容，保留词条及答题结果。

单次 1–30 词，按可用词数缩短。选择题、词形题分别检查选项和可接受答案，生成后独立审校。每题每轮最多尝试 4 次，综合练习连续失败时可改为同一词的语境选词。部分通过时先交付合格题目，剩余词条下轮继续。模型调用计入队列与服务日志，和场景表达一样单独限流，不扣语法训练积分。每个身份 24 小时内最多创建 20 组，每小时最多提交 30 轮出题任务。供应商会按实际用量计费。

### 增加词库

在 `data/vocabulary-sources.json` 追加独立来源，使用稳定的 `id`、展示名 `name`、数据文件名 `file` 和册别数组 `books`。每册配置 `id`、`name`、`level` 及综合练习的题型序列 `mix`。可用题型为 `context`、`collocation`、`form`、`confusable`，重复条目提高相应题型的比例。无分册的词库可以只配置一册。

数据文件放入 `data/`，使用与现有词表相同的数组结构，例如 `[{"book":"starter","unit":1,"scene":"travel","words":["boarding pass","departure"]}]`。每册内单元号唯一，场景沿用现有 ID，非主题内容填写 `shared`。重启 API 即可加载，无需修改网页。新增来源只影响词汇练习。语法和场景表达继续使用原有词库。

## 独立场景表达

`POST /api/v1/expression` 创建一份自主表达练习，与选择题训练独立。请求包含 `requestId`（客户端 UUID，重试沿用）、`topic`、`level`（A1–C1）、`provider`（deepseek/openai）和 `language`（zh/en）。`topic` 使用内置场景 ID，或用 `custom` 并填写 3–200 字的 `customTopic`。生成前服务端按主题和等级提供最多 8 个候选词。模型生成具体场景、角色、交流对象、2–3 个交际目标和 5–8 个可选词汇。内置场景的词汇提示至少包含一个候选词。场景表达不预设语法考点，也不提前生成答案或句型提示。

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

独立 Compose 提供 `migrate`、`api`、`cleanup`，默认 API 仅映射到宿主机 `127.0.0.1:8080`。生产环境由宿主机 Nginx 提供 HTTPS，整站代理到 Next.js，再由 Next.js 转发 `/api/*` 到 Go。数据库在 Docker 宿主机时可用 host.docker.internal（已配置 host-gateway），数据库须允许容器网络连接。Dockerfile 的构建与运行阶段只处理 Go 项目，镜像包含 Go 二进制及其数据资源；配置从服务器 `.env` 注入。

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

报价有效期 15 分钟，创建训练时传 `quoteId` 锁定积分价并对重复请求防重。预留有效期 24 小时，通过的题目、待补题号和积分结算在同一事务内保存。部分交付后保留余下预留。若整轮失败并已释放预留，再次补题需要确认新报价并带上新的 `quoteId`，否则返回 `BILLING_CONFIRMATION_REQUIRED`。提前确认报价会恢复预留，实际出题仍在剩余可答题不超过两题时触发。旧客户端首次创建训练未传报价时，服务端自动创建试算报价。学习端与管理端使用各自独立的登录会话。

008 迁移为 `training_questions` 新增可空的 `structure` JSONB 字段。新生成的 AI 题目在作答前就返回结构标注，首次保存与后续批次追加使用相同字段。填空题的 `structure.sentence` 是按顺序排列的 `{text, role, kind?}` 片段，文本拼接必须与含 `___` 的原题完全一致；整句选择题的 `structure.options` 按原顺序包含四组片段。后端校验原文、空白完整性和术语枚举，公开接口只输出这些定型字段。前端在展开时将成分和类型显示在对应片段下。已有题目可以没有该字段，结构标注的教学准确性需要持续抽查。

公开题目可带 `glosses.sentence`（含空白的题干）与 `glosses.options`（按选项顺序排列，无命中为 `null`）。每个匹配项为 `{start, text, word, meaning}`，`start` 是对应可见字符串中的 UTF-16 起始偏移，`text` 是原文，`word` 为词库原词。作答前只匹配可见文本；提交答案和恢复训练时，填空题的 `attempt.glosses` 按填入正确选项后的整句重新匹配。无匹配的字段省略。

AI 训练会先保存整套题目的固定计划（语法点配额和目标题数），但首次只生成最多5题，成功后立即返回201进入答题。显式选择本地题库时仍即时准备全部题目。

响应中的 `questionCount` 是整套目标题数，`generatedCount` 是当前已生成题数；`generationStatus` 为 `pending`、`generating`、`failed` 或 `complete`（该状态指题目生成结束，并不表示已经全部答完）。训练完成仍由 `completedAt` 和目标总题数判断。`generationError` 提供可重试提示，不包含私有生成计划。

剩余可答题不超过 2 题时，客户端可以请求补题。

```http
POST /api/v1/training/:id/refill
Content-Type: application/json
Authorization: Bearer <token>

{"generatedCount":5}
```

- HTTP 201 表示已追加 1 至 5 题。后续请求使用响应里的 `generatedCount`，不能假定每轮固定增加 5。
- 返回200：已有新题、目标全部生成，或缓冲区仍充足，无需再调用模型；响应为最新训练。
- 异步请求返回 202 和 `jobId` 时按上方协议查询任务。旧同步客户端重复补题收到 202 和训练快照时，按 `Retry-After` 稍后重试相同请求。
- HTTP 502 表示本轮没有新题通过或模型服务不可用。已有题目和答案保留，可重试补题。
- 返回410：训练已经过期，停止生成和答题。

补题与评分使用独立请求，模型生成期间不持有评分所需的训练行锁。队列中的训练唯一键、客户端已知题数游标和追加事务共同防止重复交付。生成计划存入 PostgreSQL，页面刷新或服务重启后可继续。客户端拿到补题响应时应合并追加的题目，不重置当前选项和解析，不把缓冲区耗尽当作整套完成。

后续批次始终沿用原语法点配额，并把已接受的完整例句传给模型进行跨批次去重；不会把用户答案或个人账户信息传给模型。模型的语义质量仍存在自然波动，分批本身不应降低既有校验标准。本次新增003迁移；旧训练默认标为已完整生成，不重做已有题目。
