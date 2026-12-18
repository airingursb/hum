# hum v0.1 接口定稿草稿

hum（Hosted Unified Mainline）是给 agent 用的版本化文件库，代码和文档都能放（12-18 定，原来定位是代码平台）：内容只在服务端放一份，人和很多 agent 同时往里写，每次改动都有版本。服务端 `humd`，命令行 `hum`，Go 写。第一个使用方是一个由很多 agent 和后台程序同时写的大知识库仓。

这个目录是周六上午三个人一起定接口用的草稿，照方案页（第 6 节数据模型、第 7 节写入、第 8 节读取、第 9 节接口、第 12 节 git 桥、第 13 节钥匙和审计、第 15 节事件、第 19 节 v0.1 范围）起草。设计稿（方案页）暂时不在本仓。12-18 方案改版后已跟上：加了保留策略（「只保留最近几版」，第 6.13 节）和「内容没变不出新版本」（第 7.14 节）。


## 一、有哪些文件

| 文件 | 行数 | 是什么 |
|---|---|---|
| `migrations/0001_init.sql` | 约 790 | 第一个数据库迁移（goose 格式，PG 15 以上）。建 31 张表：v0.1 要用的 27 张，加保留策略的 4 张（其中 `pruned_ranges`、`retention_progress` 和 `blobs` 的两列、`pv_blob` 索引是给 v0.2 回收作业建的，v0.1 一直空着，注释写明了）。开头注释列了推迟的表和对应章节；每张表和关键列都有英文注释，带章节号。Down 按相反顺序删光 |
| `api/openapi.yaml` | 约 2870 | OpenAPI 3.1 接口定义。v0.1 的 43 个接口操作写全（另有 1 个 webhook 推送格式），包括路径、参数、请求体、响应、错误；每个操作用 `x-hum-ops` 标需要钥匙上有哪些操作，`x-hum-errors` 标会返回哪些错误码；v0.1 以后的接口只在 `info.description` 里列名字；`webhooks` 一节是推送给接收方的事件格式 |
| `docs/errors.md` | 约 165 | 错误码全表：码、HTTP 状态、命令行退出码、什么时候出、下一步命令、是否 v0.1；还有冲突的结构和与第 7 节旧名字的对照 |
| `internal/apierr/codes.go` | 约 170 | 错误码常量和对照表（HTTP 状态、退出码、能不能原样重发、默认下一步命令），`package apierr` |
| `internal/core/*.go` | 约 1770 | 核心层的接口、类型、错误、注释，没有实现，`package core`。见下 |
| `docs/DECISIONS.md` | 约 310 | 周六要定的 36 条，每条写了「建议」和理由；D27～D36 是 12-18 改版后新加的 |

这次没写、但 hum 仓里会有的目录：

| 目录 | 谁写 | 是什么 |
|---|---|---|
| `tools/genrepo/` | 同伴二 | 造数脚本：造一份「像知识库仓」的假数据（几千个平铺目录、每个几个到十几个小文件），模拟几类写入方同时写，给验收第 19、20 条用。只放通用逻辑，目录数、写入速率、写入方个数从命令行传，不提交任何公司的数字和名字 |
| `tests/e2e/` | 同伴二 | 验收第 1～17 条和第 19、20 条的脚本（19、20 跑得久，单独一个命令） |

`internal/core` 拆成几个文件：

| 文件 | 内容 |
|---|---|
| `core.go` | `Service` 总接口（由下面几个接口拼成）、哈希类型、操作和身份类型、`Caller`（谁在调）、`Idempotency`（幂等结果怎么写）、分页、初值常量 |
| `read.go` | `Reader`：解析版本名、列线、读文件（整读或按行）、列目录、文件历史、读单条变更、两个版本比差异、git 提交号反查、活跃改动提示、查一个路径的保留策略。读到被回收的版本怎么表示（单个读回 410，批量读、列目录、历史、差异里标出来）也在这里 |
| `draft.go` | `Drafts`：开草稿（声明路径、定基线、返回活跃改动提示）、查草稿、上传、写入一批改动、改声明范围、同步基线、解决冲突、放弃、恢复、过期清理 |
| `merge.go` | `Merger`（合入：给出新版本号；内容和主线一样时给出当前版本号和 `Unchanged`；或者结构化的冲突）、`FileMerger.Merge3`（单文件三方合并，验收第 14 条的 90 组用例测的就是它）、冲突结构 |
| `errors.go` | `core.Error`（带错误码、下一步命令、details）和各码的 details 类型 |
| `keys.go` | `Keys`：认钥匙、发钥匙（只能比自己窄）、查、列、吊销、`humd bootstrap` 发第一把 |
| `admin.go` | `Repos`（建仓、列仓）、`Audit`（翻操作记录、校验哈希链，含哈希的拼法）、`Bridge`（git 导入导出要用的底层写入，含导出时按当时的规则集跳过保留策略路径） |
| `retention.go` | 保留策略：`.hum/merge.yaml` 的解析结果、规则和规则集的类型、`GET /retention` 的返回、回收作业的接口（v0.2 才实现，先占位）和初值 |
| `events.go` | 事件类型和格式（12-18 加了 `draft.state_changed`，预留 `retention.pruned`） |
| `deps.go` | 核心层依赖的外部件：对象存储、ID 生成、事件通知 |

所有方法第一个参数都是 `context.Context`。

## 二、怎么用

**数据库**：把 `migrations/` 拷进仓，用 goose 跑：

```sh
goose -dir migrations postgres "$HUM_PG_DSN" up     # 建表
goose -dir migrations postgres "$HUM_PG_DSN" down   # 删光（只在开发时用）
```

迁移跑完已经有三行初始数据：主线 `main`（版本号 0）、根目录 `/`、操作记录链头。第一把钥匙用 `humd bootstrap` 发（见 DECISIONS D7）。

**接口**：`api/openapi.yaml` 可以拿 Redocly 看、校验，也可以用它生成命令行的客户端代码或者给同伴一写假服务端（方案第 19.9 节：「同伴一先对着假服务端写」）。

```sh
npx @redocly/cli lint api/openapi.yaml
npx @redocly/cli preview-docs api/openapi.yaml
```

**Go**：`internal/core` 和 `internal/apierr` 的模块路径按 `github.com/airingursb/hum` 写的（`core` 引用了 `github.com/airingursb/hum/internal/apierr`），仓的模块名不一样就改这一处引用。实现放在别的包里（比如 `internal/store/pg` 实现 `core.Service`），接口层（`internal/api`）只依赖 `core.Service`。

**三处要保持一致**：错误码在 `internal/apierr/codes.go`、`api/openapi.yaml` 的 `ErrorCode`、`docs/errors.md` 三处都有。建议在 `internal/api` 加一个测试：读另外两份文件，检查 `apierr.Specs` 里每个码都在。

## 三、校验结果（2026-12-18 晚上跑的）

工具都装在 `/private/tmp` 下的临时目录，跑完已删，没改任何全局配置。

| 校验 | 怎么跑的 | 结果 |
|---|---|---|
| SQL | 临时 PostgreSQL 16.15 和 18.6 各起一个，goose v3.22.1 跑 `up` → `down` → `up` | **通过**（12-18 改版后重跑）。31 张表建出来，三行初始数据对；`down` 后剩 0 张表；再 `up` 也成功。改版前跑过一组样例数据，第 6.10 节的几条主要查询（按版本读文件、列目录、文件历史、活跃改动提示两条、按哈希认钥匙）都查得出对的结果，同目录下大小写只差的两个文件会被唯一索引挡住。改版后另跑了保留策略的样例：编译一套规则、查「第 N 版时用哪套规则」、按第 8.6 节查被回收的区间、草稿按「无改动」关掉；规则两个数都不写会被检查约束挡住；查内容哈希还有没有人用走的是 `pv_blob` 索引，找到期的待删内容走的是 `blobs_reclaim` 索引 |
| OpenAPI | `npx @redocly/cli@latest lint`（Redocly CLI 2.96.0，默认推荐规则），改版后重跑 | **通过**，0 个错误，2 个警告：`/healthz` 和 `/readyz` 没写 4xx 响应。这两个接口不要钥匙、本来就不会回 4xx，警告保留 |
| Go | 临时模块（`go 1.23`，Go 1.23.12），拷入 `internal/core` 和 `internal/apierr`，`gofmt -l`、`go build ./...`、`go vet ./...`，改版后重跑 | **通过**，三项都没有输出 |
| 三处错误码一致 | 脚本比对 `codes.go`、`openapi.yaml`、`errors.md` | **通过**，40 个码三处都有 |

## 四、验收清单（第 19.7 节 20 条）对到哪

| # | 验什么 | 接口 | 表 | 核心层 |
|---|---|---|---|---|
| 1 | 能自己部署 | `GET /healthz`、`GET /readyz` | 全部（迁移 0001） | — |
| 2 | 能发钥匙、能建仓 | `POST /keys`、`POST /repos`；第一把钥匙 `humd bootstrap` | `access_keys`、`repos`、`audit_log` | `Keys.IssueKey`、`Keys.Bootstrap`、`Repos.CreateRepo` |
| 3 | 导入 git 历史，提交数和每个文件对得上 | `POST /imports`、`GET /imports/{id}`、`GET /resolve` | `bridge_jobs`、`refs`（`legacy/<仓>`）、`changesets`、`changeset_files`、`paths`、`path_versions`、`dir_versions`、`blobs`、`git_map`、`git_commits` | `Bridge.EnsureLegacyRef`、`AppendImported`、`SnapshotToMain` |
| 4 | 读：`ls`、`cat --lines`、`log`、按版本号读 | `GET /tree`、`GET /files?lines=`、`POST /files:batchGet`、`GET /history`、`ref=main@N`、`GET /changesets/{seq}`、`GET /refs` | `paths`、`path_versions`、`dir_versions`、`changesets`、`changeset_files`、`blobs` | `Reader.*` |
| 5 | 开草稿 → 写入 → 提交，版本号加 1 | `POST /drafts`、`POST /drafts/{id}/uploads:check`、`PUT /drafts/{id}/uploads/{sha256}`、`POST /drafts/{id}/changes`、`POST /drafts/{id}/merge` | `drafts`、`draft_scopes`、`draft_files`、`draft_revisions`、`draft_file_revs`、`uploads`、`blobs`、`refs`、`changesets`、`changeset_files`、`path_versions`、`dir_versions` | `Drafts.OpenDraft`、`Upload`、`WriteChanges`、`Merger.Merge` |
| 6 | 改同一文件不同地方，两边都合进 | `POST /drafts/{id}/merge`（响应 `auto_merged`） | 同上 | `FileMerger.Merge3`（`text` 策略） |
| 7 | 冲突给结构化结果 | `POST /drafts/{id}/merge` 回 409 `MERGE_CONFLICT`，details 是 `ConflictDetails`（文件、行号、三方内容、下一步命令）；`GET /drafts/{id}/conflicts`；`POST /drafts/{id}/resolve` | `draft_conflicts` | `Merger.Merge`、`Drafts.Conflicts`、`Resolve` |
| 8 | 20 个进程同时提交，全部合进、版本号连续 | `POST /drafts/{id}/merge`；抢不到回 409 `REF_MOVED`，命令行重试 | `refs.version`（CAS）、`changesets` 主键 | `MergeCASAttempts`（见 DECISIONS D24） |
| 9 | 同一个提交发两次，只多一个版本 | 所有写接口的 `Idempotency-Key` 头；重放带 `Idempotent-Replayed: true` | `idempotency_keys` | `core.Idempotency` |
| 10 | 只给 `docs/` 的钥匙写 `src/` 被拒 | 403 `PATH_FORBIDDEN` | `access_keys.paths` | `Keys.Authenticate`、`Caller` |
| 11 | 两份草稿都往 CHANGELOG.md 末尾加一行，都合进 | `POST /drafts/{id}/merge` | `merge_rules`（从 `/<仓>/.hum/merge.yaml` 编译） | `StrategyAppend` |
| 12 | B 开草稿时返回里带上 A 的草稿 | `POST /drafts` 响应的 `active_changes`；`GET /active-changes`；读文件响应也带 | `drafts.last_active_at`、`draft_files`、`draft_scopes` | `Reader.ActiveChanges` |
| 13 | 同一段历史导出两次，git 哈希一样；推到 GitHub。另用一个测试仓配一条保留策略，那些路径不出现在导出里、只改了它们的变更集不出 git 提交（12.11） | `POST /exports`、`GET /exports/{id}`；配保留策略就是合入一个改了 `/<仓>/.hum/merge.yaml` 的草稿（要 admin 钥匙），`GET /retention` 核对生效 | `bridge_jobs`、`changesets.author_name/author_email`、`git_map`、`git_commits`、`export_trees`、`repos.last_exported_*`、`retention_rule_sets`、`retention_rules` | `Bridge.ChangesetsSince`、`RetentionRulesAt`、`RecordExport`；`HumConfigParser` |
| 14 | scion 的 90 组三方合并用例全过 | 无（纯函数测试） | 无 | `FileMerger.Merge3` |
| 15 | Claude Code 用 `hum mcp` 读文件 → 开草稿 → 提交 | `hum mcp` 在命令行这边，调的是第 4、5 条的同一批接口，不加新接口 | 同第 4、5 条 | — |
| 16 | 合入后 webhook 收到事件；接收方挂了恢复后补推 | `POST /webhooks`、`GET /webhooks`、`DELETE /webhooks/{id}`；`webhooks` 一节的事件格式；`GET /events` | `outbox`、`webhooks`（`cursor` 记推到哪） | `events.go` |
| 17 | 手改一条操作记录，`hum audit verify` 报出是哪条 | `POST /audit:verify`、`GET /audit` | `audit_log`、`audit_chain_head` | `Audit.VerifyAudit`（`first_failure`） |
| 18 | 周日下午起的改动都经 hum 合入再导出到 GitHub | 第 5、13 条的接口 | 同第 5、13 条 | — |
| 19 | 几千个平铺目录不变慢：一个目录下 300 个和 3,000 个子目录时，各量几百次「写一个文件并合入」和「列这个大目录」，3,000 个时的 p99 不超过 300 个时的 1.5 倍（建议阈值） | `POST /drafts` → `POST /drafts/{id}/changes` → `POST /drafts/{id}/merge`；`GET /tree?path=<大目录>/` | `path_versions`（`pv_head_dir`、`pv_live_name`，以及新加的 `pv_blob` 写入代价）、`dir_versions`（`dv_head_dir`、`live_children`）、`paths` | `Merger.Merge`、`Reader.ListTree`。造数用 `tools/genrepo/` |
| 20 | 照知识库仓的写法连续写 30 分钟：几类写入方同时写（高频改写配了保留策略的小 JSON、往追加文件末尾加行、偶尔整篇改文档、少量故意冲突、一部分内容和当前版本完全一样）。核：每个幂等键正好对应一个变更集或一次「无改动」、除故意冲突外没有草稿停在有冲突、追加文件每行都在、版本号连续、`hum audit verify` 通过、内容没变的写入回 `unchanged: true` 且版本号不加 | 第 5 条的接口；`POST /drafts/{id}/merge` 的 `unchanged`；`POST /audit:verify`；`GET /drafts?state=conflicted` | `idempotency_keys`、`changesets`、`drafts.merged_unchanged`、`audit_log.result = 3`（无改动）、`merge_rules`（只追加）、`retention_rules` | `MergeResult.Unchanged`、`StrategyAppend`、`MergeCASAttempts`。造数用 `tools/genrepo/` |

## 五、和方案不一样、或者方案没写的地方

全部在 `docs/DECISIONS.md`，周六先过那份。最要紧的五条：幂等记录统一保留 14 天（D1）、仓 = 顶层目录（D2）、开草稿默认用主线最新版且不认 `main-green`（D3）、钥匙格式 `hum_` + 随机串只存哈希（D4）、错误码按第 9 节的名字统一（D5）。12-18 改版后新加的里最要紧的：保留策略不给默认值、至少写一个数（D27），这类路径默认不导出到 git、v0.1 就做（D28），「内容没变」的返回格式（D29），回收作业的表 v0.1 先建空着（D32），变更日志不压、哈希编码不改（D33）；后台写的数据分三类那条（D34）待用户确认。
