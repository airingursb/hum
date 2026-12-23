# 周六上午要定的事（hum v0.1）

这份是起草 `migrations/0001_init.sql`、`api/openapi.yaml`、`docs/errors.md`、`internal/apierr`、`internal/core` 时遇到的、方案各节没对齐或者没写到的地方。每条写了现在稿子里是怎么做的（「建议」），以及为什么。周六上午三个人过一遍：同意就照稿子写，不同意就改稿子，改完这几份文件要一起改。

几个词先说清楚：

- **草稿**（draft）：一次改动的工作区，合入前只有自己看得到（第 7 节）。
- **基线**（base）：草稿开始时对着的那个主线版本。
- **幂等键**（Idempotency-Key）：写请求头里带的一个字符串，同一个键重发只生效一次（第 7.7 节）。
- **线**（ref / line）：一串按版本号排好的变更，`main` 是主线，`legacy/<仓>` 是导入的老历史。
- **钥匙**（access key）：调接口用的凭证，自带路径范围和能做的操作（第 13.1 节）。
- **CAS**（compare-and-swap，比较后交换）：更新时带上「我以为现在是几」，对不上就不改，用来防两个人同时改。

前五条是方案页开头列出的「各节还没对齐的几处」，第二部分是起草时自己发现的，第三部分（D27 起）是 12-18 方案改版后新加的：hum 改成「给 agent 用的版本化文件库，代码和文档都能放」，第一个使用方是一个大知识库仓，加了「只保留最近几版」和「内容没变不出新版本」两样通用能力。

12-18 新加的两个词：

- **保留策略**（retention）：在仓的 `.hum/merge.yaml` 里给某些路径配「只保留最近几版」，更早版本的内容由后台作业回收，只留一条「这里有过几次改动」的记录（方案第 6.13 节）。v0.1 只做配置、建表、导出时跳过这些路径，回收作业在 v0.2。
- **回收**（prune）：后台作业把超出保留范围的旧版本从区间表里删掉、过一段宽限期再删内容。读到被回收的版本回 410 `VERSION_PRUNED`。

---

## 一、方案页开头列的五处

### D1. 幂等记录保留多久

- 分歧：第 6、7 节写统一 14 天；第 9 节写「挂在草稿上的写入保留到草稿可恢复期结束（最长 14 + 30 天），不挂草稿的保留 7 天」。
- **建议：统一 14 天。** 表 `idempotency_keys.expires_at = 创建时间 + 14 天`，代码常量 `core.IdempotencyTTL`。
- 理由：
  1. 一个数好记、好测，清理任务只按一个时间删。
  2. 过期以后重发也不会多生效：草稿的写入带 `expected_rev`（草稿版本号的 CAS）和 `base_blob`，合入带 `rev`；14 天后草稿要么已合入（重发得到 `DRAFT_CLOSED`，里面有 `merged_seq`），要么已过期。真正的第二道保险是这些状态检查，不是幂等记录。
  3. 第 9 节按草稿算保留期，要在幂等表里多存一个草稿号并跟着草稿状态改过期时间，多一份同步逻辑，换来的只是 30 天恢复期里的重放能拿回原响应，用处不大。
- 要一起定：命令行自己重试的次数（初值 3 次）和间隔。

### D2. 「仓」是什么

- 分歧：第 6 节用 `repos` 表，把仓定义成「命名空间里的顶层前缀」；第五节的词表和第九节的 `hum repo create` 还没按这个写。
- **建议：仓 = 顶层目录 `/<名字>/`，在 `repos` 表里登记。** 所有写入的路径都必须落在某个登记过的仓下面，否则 `INVALID_PATH`（`reason: outside_repo`）。v0.1 只允许一层（`/hum/`，不允许 `/team/hum/`）。
- 理由：
  1. git 导入导出按仓做（`legacy/<仓>` 线、`git_map` 按仓分），和「一个 git 仓 = 一个顶层目录」一一对应最简单。
  2. `.hum/merge.yaml`（合并策略）按仓放在 `/<仓>/.hum/` 下，仓的边界清楚了它才有归属。
  3. 第 6 节的 `mounts` 其实就是这张表，不另建。
- 接口：`POST /repos`（建仓，要 admin）、`GET /repos`。建仓不建目录，第一次合入文件时才出现。
- 要一起定：第五节词表里「仓」那一行改成这个定义；以后要不要允许多层（`/team/hum/`）放到 v0.2 再说。

### D3. 开草稿不写基线时用什么

- 分歧：第 7 节写「绿线做出来前先用主线最新版」；第 9、13 节标了待定。还有一处小冲突：没定义的版本名，第 7 节写「退回主线」，第 8 节写「报错」，第 9 节把 `main-green` 当别名列了出来。
- **建议：默认用主线最新版。v0.1 不认 `main-green`、`tag/*`、`release/*`，传了就回 `INVALID_ARGUMENT`。**
- 理由：
  1. 绿线（`main-green`，指「最近一次检查全过的主线版本」）要靠检查结果，v0.1 不做检查结果，也就没有绿线；`pointers` 表这次不建。
  2. 传了不认的名字就报错，比悄悄退回主线安全：agent 以为自己对着绿线写，其实对着最新主线，出了问题查不出来。
  3. v0.2 加绿线时，默认值要不要改成绿线，到时再定；接口里 `base` 字段已经是字符串，加取值不破坏老客户端。（已由 D44 定：默认仍是主线最新版。）
- 开草稿的响应里 `base.requested` 记着客户端要的是什么（没传就是 `main`），`base.seq` 是实际用的版本号。

### D4. 钥匙格式

- 分歧：第 6 节写钥匙号 `hk_`、明文 `hum_<钥匙号>_<随机>`；第 13 节写 `humk_`；第 9 节没写，引用第 13 节。第 6 节说服务端缓存钥匙 30 秒，第 13 节说不缓存。
- **建议：**
  - 明文 = `hum_` + 43 个 base64url 字符（32 字节随机数）。
  - 库里只存整串明文的 sha256（`access_keys.secret_sha256`，唯一索引），不存明文。
  - 钥匙号 = `k_` + ULID（一种按时间排序的 26 位 ID），和明文没关系，用来在日志、审计里指代钥匙。
  - 不缓存，每个请求查一次库（主键查询，很便宜）；吊销下一个请求就生效。
- 理由：
  1. 明文里不放钥匙号，日志里打出钥匙号不会泄露明文的任何部分；`hum_` 前缀够密钥扫描工具认出来。
  2. 只存哈希：库被拖走也拿不到能用的钥匙。32 字节随机数不需要加盐慢哈希。
  3. 不缓存：v0.1 请求量小，换来吊销立刻生效，验收第 10 条也好测。
- 钥匙怎么带：`Authorization: Bearer hum_…`。

### D5. 错误码写法和名字

- 分歧：第 7.12 节和第 9.7 节的名字有七处不一样（`PATH_INVALID` / `INVALID_PATH` 等），HTTP 状态也有几处不同。
- **建议：全大写下划线（UPPER_SNAKE）；名字按第 9 节；第 7 节独有的 `CONFLICT_UNRESOLVED` 保留；`IDEM_IN_PROGRESS` 用第 7 节的做法（立刻回 409 带 `Retry-After`），不用第 9 节的「挂 30 秒再回 503」。** 全表和对照表见 `docs/errors.md`。
- 理由：第 9 节是对外接口那一节，名字以它为准，改动面最小；挂住连接 30 秒没有好处，占连接还让客户端分不清是不是真的服务不可用。
- 另加了一个码 `ALREADY_EXISTS`（409），建仓重名、重复导入时用，两节都没写到。
- 错误体：`{"error":{"code","message","next","details"}}` 四个必有；另加 `request_id`、`retryable` 两个可选字段。第 9 节示例里的 `http` 字段去掉了（和 HTTP 状态重复）。

---

## 二、起草时发现的其它地方

### D6. 钥匙里存什么：路径列表 + 操作列表

- 分歧：第 6 节的 `access_keys` 用一个 `grants` JSON 加 `can_merge`、`can_act_for` 几个布尔列；第 13、15 节用 `paths` 和 `ops` 两个列表。
- **建议：`paths text[]` + `ops text[]`。** 操作取值 v0.1 认 `read`、`write`、`merge`、`admin`、`issue`；`review`、`attest`、`act_for` 先预留。`merge` 这个操作代替 `can_merge` 列。
- 理由：验收第 2、10 条（`--paths docs/`、写 `src/` 被拒）只要「路径前缀 + 操作」就够；两个数组判起来最简单，发子钥匙时「子集」也好算。
- 命令行：`hum key create --paths docs/ --can-merge=false`（验收第 2 条的写法）留作简写，等价于 `--ops read,write`。

### D7. 第一把管理员钥匙怎么来

- 方案没写。
- **建议：服务器上跑 `humd bootstrap --principal user:<名字> --author-name … --author-email …`**，打出一把 `paths=["/"]`、五种操作都有的钥匙，只打这一次。表里已有任何钥匙时拒绝再跑。接口里没有对应的端点。
- 理由：不走网络，不用在配置文件里放明文密钥。

### D8. 导出 git 时的作者名和邮箱存哪

- 方案第 12.4 节要求导出确定（同样的历史导两次提交哈希一样），但 `changesets` 只有 `author`（`user:alice` 这种），没有 git 要的名字和邮箱。
- **建议：钥匙上存 `author_name`、`author_email`；合入时抄到 `changesets.author_name`、`author_email`。** 导出只读变更表，不回头查钥匙（钥匙会被改或删）。
- 导入的老历史，名字邮箱直接用 git 提交里的。

### D9. 冲突三方叫什么

- 分歧：第 7 节叫 `base`、`target`、`draft`；第 9、15 节的例子用了 `ours`、`theirs`。
- **建议：一律 `base`（共同祖先）、`target`（要合进去的那一边，通常是主线）、`draft`（草稿自己）。** 解决冲突时 `take` 取 `draft`、`target`、`content`（命令行里叫 `file`）。
- 理由：ours / theirs 在 git 里 rebase 和 merge 时意思是反的，agent 和人都常搞错；hum 里永远是草稿往线上合，三个名字不会有歧义。

### D10. 基线太旧（`BASE_TOO_OLD`）

- 第 7 节提了「基线落后太多就拒」，门槛没写。
- **建议：码先定义，v0.1 默认关（门槛 = 不限）。** 配置项留着，跑起来看实际落后多少再定。

### D11. 没有合入权限时草稿怎么办

- 第 7.1 节写「钥匙没有合入权限时，提交会把草稿转成待评审」。v0.1 不做评审。
- **建议：v0.1 直接回 403 `MERGE_NOT_ALLOWED`，草稿状态不变；有 `merge` 的人用同一个接口合。** 「转待评审」等 v0.2 做评审时再加。

### D12. 上传内容挂在草稿下面

- 分歧：第 7 节是 `POST /drafts/{id}/uploads:check` 和 `PUT /drafts/{id}/uploads/{sha256}`；第 9 节是 `/blobs/...`。
- **建议：按第 7 节，挂在草稿下面。** 上传的内容先放在这个草稿的暂存区（`uploads` 表），合入时才变成全局内容。
- 理由：「这个内容服务端有没有」不跨草稿回答，防止拿哈希去探别人仓里有没有某个文件（第 13.5 节）；草稿放弃时暂存区一起清掉。v0.1 只有一个保密级别，所以 `check` 照实回答（这一句由 D41 取代）。
- 单次上传上限 100 MB（初值），不做分片上传，分片放到 v0.2。

### D13. 写入一条改动的字段

- **建议：按第 9 节的字段：`path`、`op`（`add` / `modify` / `delete` / `chmod`）、`base_blob`、`mode`（`file` / `exec` / `symlink` / `gitlink`），新内容三选一：`content_b64`（不超 1 MB）、`new_blob`（已上传）、`copy_from`（从某个版本的某个文件拷）。另加 `resolve: true`，表示这次写入顺便解决这个文件上的冲突。**
- `base_blob` 是关键：改和删都要带，等于说「我改的是我看过的那份」，对不上就 `BASE_MISMATCH`，保证 agent 不会盖掉自己没看过的内容。
- 改名 = 删旧的 + 用 `copy_from` 加新的，v0.1 不单独做改名操作。

### D14. 活跃改动提示

- 第 7.9 节：别人的草稿也在改同一路径时，在读文件、开草稿的返回里提示一下，不拦。
- **建议：字段名 `active_changes`；每条带 `how`：`modified`（对方已经改了这个文件）或 `declared`（对方只是声明了包含它的路径）；有效期 2 小时（初值，第 9 节例子里写了 24 小时，以第 7 节为准）。** 单独的查询接口 `GET /active-changes`。验收第 12 条用的就是它。

### D15. 方案表里没列、但稿子里加了的接口

| 接口 | 为什么加 |
|---|---|
| `GET /drafts/{id}/conflicts` | 冲突除了在报错里返回一次，要能随时再查；命令行 `hum conflicts` 用 |
| `POST /drafts/{id}/scope` | 命令行 `hum draft scope --add` 要用（`OUT_OF_DRAFT_SCOPE` 的下一步命令就是它） |
| `POST /drafts/{id}/restore` | 第 7.1 节写了「30 天内可恢复」，没接口 |
| `GET /keys/{id}`、`GET /whoami` | `hum key show`（`PATH_FORBIDDEN` 的下一步命令）要用 |
| `GET /imports/{id}`、`GET /exports/{id}` | 导入导出是后台任务，要能查进度和校验结果 |
| `GET /healthz`、`GET /readyz` | 验收第 1 条「健康检查通过」 |

### D16. 按版本号读单条变更

- **建议：`GET /changesets/{seq}?ref=main`**（`ref` 默认 `main`），不用 `/refs/{ref}/changesets/{seq}`。
- 理由：线的名字里有斜杠（`legacy/hum`），放进路径要转义，容易出错。

### D17. 按行读

- **建议：`GET /files?lines=10-40,80-` 和批量读 `POST /files:batchGet` 都支持多段，返回 `ranges[]`，每段带实际的起止行。`blob` 永远是整个文件的哈希。** 二进制文件按行读回 `NOT_TEXT`。超 1 MB 的文件整读时给 5 分钟有效的下载链接。

### D18. 操作记录（审计）的表和算法

- 分歧：第 6 节是 `audit_log` + `audit_chain_head`（单行，存最新一条的号和哈希）；第 13 节写的是按月分区的 `audit_writes`。
- **建议：按第 6 节，不分区。** 每条记录的哈希 = sha256(上一条哈希 + 本条内容按固定顺序拼成的文本)，具体拼法写在 `internal/core/admin.go` 的注释里。另加三列 `on_behalf_of`、`error_code`、`idem_key`，被拒的写入也记（`result = denied`）。
- 理由：v0.1 数据量小，分区是以后的事；单行链头加行锁，并发写入时链不会分叉。验收第 17 条「手动改一条，`hum audit verify` 报出是哪条」靠重算这条链。

### D19. 事件推送的表

- 分歧：第 6 节有 `outbox` + `webhooks` + `webhook_deliveries` 三张表；第 15 节是一张 `subscriptions` 带投递状态。
- **建议：`outbox`（待推送的事件，两节字段取并集）+ `webhooks`（一张表，订阅信息和投递进度放一起，每个订阅一个游标）。不建 `webhook_deliveries`。**
- 理由：按订阅顺序投、失败就停在原地等重试（第 15 节的语义），只需要记「推到第几条了」，不用每次投递一行。验收第 16 条「接收方挂了，恢复后补推」靠这个游标。
- 签名：`Hum-Signature: t=<时间戳>,v1=<HMAC-SHA256>`；签名密钥在库里用部署配置的主密钥 `HUM_MASTER_KEY` 加密存（第 15 节）。
- 退避上限 10 分钟（初值）。

### D20. v0.1 推哪些事件

- **建议：五种：`changeset.merged`、`draft.conflict`（这两种是必须的）、`draft.created`、`draft.revised`、`draft.state_changed`（顺手做，给接入方看进度；`draft.state_changed` 是 12-18 加的，「内容没变」那种合入靠它通知，见 D29）。`retention.pruned` 预留给 v0.2 的回收作业。** 事件里不带文件内容，文件超过 200 个只带前 200 个加 `files_truncated: true`。拉取接口 `GET /events?after=…&wait=…`（长轮询，最长 60 秒）和推送用同一个格式。

### D21. 幂等记录谁来写

- **建议：接口层收到请求先占一行（状态「处理中」，租约 60 秒）；核心层在业务的同一个数据库事务里写最终结果。** 写法：接口层把一个 `Idempotency` 结构传给核心层的写方法，里面带一个把结果编码成响应的函数，核心层在提交事务前调用它。
- 理由：结果和业务数据同一事务落库，进程在两者之间崩掉也不会出现「改了但没记」或「记了但没改」。
- 幂等范围 = sha256(钥匙主体 + 方法 + 路由 + 键)，不同的人用同一个键互不影响。
- 不经过核心层的写（12-18 补）：`POST /imports`、`POST /exports` 插 `bridge_jobs`，`POST /webhooks`、`DELETE /webhooks/{hook_id}` 改 `webhooks`，由 `internal/store` 在同一个事务里调 `Idempotency.Encode` 写结果（`gitbridge.IdemJobStore`、`store.EventsAPI`），和核心层一样；接口层事后的 `Complete` 就成了空操作。
- 例外：`POST /keys` 和 `POST /webhooks` 存的结果不带明文，重放回 409 `SECRET_NOT_REPLAYABLE`，见 D40。

### D22. git 导入导出

- **导入**：`POST /imports` 只收服务端能访问到的地址（https 或服务器上的路径），服务端自己去拉。命令行「从本地目录导入」v0.1 不做。拉取用的凭据放部署配置，不从接口传。
- **导出**：`POST /exports`，推送凭据同样放部署配置。
- 两者都是后台任务，加了一张 `bridge_jobs` 表记进度和结果（方案没有这张表）。
- 导入只取第一父链（first-parent）进 `legacy/<仓>`，旁支提交记在 `git_map` 里指到合并它的那一条；导完把最后的树作为一条「导入快照」变更写到 `main`，每条提交的树哈希都要和原仓对上（验收第 3 条）。

### D23. 接口里的路径一律写绝对路径

- **建议：接口里路径都是 `/hum/docs/a.md` 这种以 `/` 开头的绝对路径，目录前缀以 `/` 结尾。命令行可以接受相对写法（`docs/`），自己补成 `/<当前仓>/docs/`。** 服务端统一转成 NFC（Unicode 的一种标准写法，避免同一个字两种编码），返回的是转换后的路径。
- 验收第 2、10 条里写的 `docs/`、`src/` 是命令行的写法。

### D24. 20 个进程同时合入（验收第 8 条）

- 稿子里的做法：合入先在事务外把每个文件合好，再对主线头做一次 CAS；抢输了只重新判断这期间被别人改过的文件，服务端最多重试 5 次（初值）；还不行回 `REF_MOVED`（退出码 6），命令行带同一个幂等键再重试 3 次。
- 要一起定：20 个并发时 5 + 3 次够不够。建议周六晚上联调时先跑一遍验收第 8 条看实际重试了几次，不够再调初值，不改结构。

### D25. 推迟到 v0.1 以后的表

`pointers`（绿线和标签）、`approvals`（评审）、`attestations`（检查结果）、`acl_rules`（按目录的权限）、`snapshots`（打包快照）、`read_audit_hourly`（读操作统计）这次不建，迁移文件开头写了。保留策略的四张表 v0.1 建，见 D32。第 6.9 节里为以后留的列（比如 fork、保密级别）保留了，标「reserved」，v0.1 代码不读。

**建议：照这样。** 以后加表走新的迁移文件，不改 0001。

### D26. 其它初值汇总

都标了「初值」，跑起来再调，改的时候只改常量：

| 什么 | 初值 | 在哪 |
|---|---|---|
| 草稿不活动多久过期 | 14 天 | `core.DraftTTL` |
| 放弃 / 过期后多久内能恢复 | 30 天 | `core.DraftRestoreWindow` |
| 活跃改动提示有效期 | 2 小时 | `core.ActiveHintTTL` |
| 幂等记录保留 | 14 天 | `core.IdempotencyTTL` |
| 幂等「处理中」租约 | 60 秒 | `core.IdempotencyLease` |
| 草稿最多叠几层 | 4 | `core.MaxStackDepth` |
| 合入时服务端抢主线头的次数 | 5 | `core.MergeCASAttempts` |
| 命令行自动重试次数 | 3 | 命令行 |
| 内联内容上限 | 1 MB | `core.InlineContentLimit` |
| 单次上传上限 | 100 MB | `core.MaxUploadSize` |
| 一次写入最多几个文件 | 1000 | 接口 `maxItems` |
| 批量读最多几个文件 | 100 | 接口 `maxItems` |
| 分页默认 / 最大 | 100 / 1000 | `core.DefaultPageLimit` / `MaxPageLimit` |
| 列目录最多几层 | 8 | `core.MaxTreeDepth` |
| 下载链接有效期 | 5 分钟 | `core.DownloadURLLifetime` |
| 行合并（`text`、`append`）单侧最大字节 | 16 MiB | `merge.MaxTextBytes`，超过按整文件冲突；合入时先按部署配置 `HUM_MERGE_MAX_TEXT_BYTES`（默认同值、不能更大）判，不读内容（#85） |
| 行合并单侧最多行数 | 1048576 | `merge.MaxLines`，每行一个切片头，限住拆行的内存 |
| 行合并最大编辑距离 | 2000 行 | `merge.MaxEditDistance`，Myers 每轮存一份前沿，内存随它的平方涨（到上限约 16 MB）；超过按整文件冲突 |
| 冲突段落内联文字上限 | 16 KiB | `merge.HunkTextLimit`，一段的 base + 主线 + 草稿超过就只给行号、`truncated: true`，agent 按行区间读 |
| 会话钥匙最长有效期 | 12 小时（建议） | 发钥匙时检查 |
| 事件长轮询最长 | 60 秒 | 接口 `wait` |
| 事件里最多带几个文件 | 200 | `core.EventFilesLimit` |
| webhook 重试退避上限 | 10 分钟 | 部署配置 |
| 限流 | 按钥匙、进程内存里计数 | v0.1 单实例够用，多实例时再放进 PG 或 Redis |
| 保留策略：版本被替换后最短保留多久才可回收 | 24 小时 | `core.RetentionMinAge`（部署配置 `HUM_RETENTION_MIN_AGE`），v0.2 用 |
| 保留策略：区间行删掉到内容删掉的宽限期 | 7 天 | `core.RetentionGracePeriod`（部署配置 `HUM_RETENTION_GRACE`），v0.2 用 |
| 保留策略：回收作业每批几个路径 | 500 | `core.RetentionBatchPaths`，v0.2 用 |
| 保留策略：回收作业租约时长 | 2 分钟 | `core.RetentionLeaseTTL`，v0.2 用 |
| 保留策略：回收作业多久醒一次 | 1 分钟 | `core.RetentionTick`，v0.2 用 |
| 保留策略：排队一轮最多看几个变更集 | 5000 | `core.RetentionEnqueueSeqs`，v0.2 用 |
| 保留策略：规则变化全扫一轮最多几个路径 | 10000 | `core.RetentionSweepPaths`，v0.2 用 |
| 保留策略：删内容一批几个 | 1000 | `core.RetentionReclaimBatch`，v0.2 用 |
| 保留策略：因受保护版本留下的路径多久再看 | 24 小时 | `core.RetentionDeferRecheck`，v0.2 用 |

---

## 三、12-18 方案改版后新加的

### D27. 保留策略的默认值和下限（第二十三节第 28 行）

- 分歧：第二十三节第 28 行的建议 A 写的是「两个都必须写，没有默认」；第 6.13 节的字段表写的是「至少写一个，两个都写时取宽的那个」，它的示例里 `owners.json` 那条只写了 `keep_versions: 5`。
- **建议：不给默认值，`keep_versions`、`keep_days` 至少写一个，每个至少 1；只写一个时另一个就是「不按它限」。** 一个都没写、或数字小于 1，这次合入回 400 `INVALID_ARGUMENT`，details 指到哪一行（`ConfigInvalidDetails`）。全局最短保留期 24 小时、宽限期 7 天，部署配置可调。
- 理由：这个能力会让内容回不来，不给默认值，逼配的人想清楚；但「两个都必须写」对「只保留最近 1 版」这种最常见的写法很别扭（还得编一个天数），所以只要求至少一个。表上的检查约束 `CHECK (keep_versions IS NOT NULL OR keep_days IS NOT NULL)` 就是按这个写的；如果周六定成「两个都必须写」，改成两个 `NOT NULL` 即可。
- 「别处已有原件的副本」这类路径建议配 `keep_versions: 1`（第 6.13 节）。

### D28. 配了保留策略的路径导不导出到 git（第二十三节第 29 行）

- **建议：照第 12.11 节的 A，默认不导出（`export: skip`，现在唯一的取值），v0.1 就做。**
- 理由：导出规则一旦用过就冻结（第 12.4 节）；内容回收以后同一个提交就导不出一样的哈希，B（只导最新内容）会让同一个提交今天导和下个月导内容不同。v0.1 不做的话，在它做好之前任何部署都不能配 `retention:` 段，不然前后导出的提交对不上。
- 怎么做：导出第 N 版时按第 N 版时生效的规则集判（`retention_rule_sets` 里 `source_seq <= N` 的最新一套），不按现在的；规则加上的那一版这些文件在 git 里看起来是被删了，去掉的那一版重新出现，提交说明加一行 `Hum-Retention: skip <模式>`；只改了这类路径的变更集不出 git 提交。核心层接口是 `Bridge.RetentionRulesAt`。
- 验收第 13 条已经改成要验这一点（另用一个测试仓配一条保留策略）。

### D29. 「内容没变」怎么返回（第 7.4 节第 7a 步、第 7.14 节）

- 方案定了「不建变更集、主线版本号不加、返回 200 和当前版本号，带 `unchanged: true`」，下面是方案没写死、稿子里补上的：
- **建议：**
  - 合入的响应里 `unchanged` 字段**一直有**（平时是 `false`），客户端不用判断字段在不在；`unchanged: true` 时 `seq` 是当前主线版本号（不是加 1），`changeset_hash` 是 `null`，`dropped` 里列出全部路径。HTTP 状态就是 200，不用 204 或 304：204 没有响应体，304 是缓存用的，都会让客户端多一种分支。
  - 草稿关成「已合入」，另加一列 `drafts.merged_unchanged = true`（第 6.9 节没有这一列），`GET /drafts/{id}` 返回 `merged_unchanged`，免得看草稿的人去找一个不存在的变更集。
  - 操作记录照记一条，`result` 取新值 3「无改动」（`unchanged`）。
  - 不发 `changeset.merged`，发 `draft.state_changed`（带 `unchanged: true`）。v0.1 原来没有这种事件，这次加上（D20）。
  - 幂等照存，重放回同样的结果。
  - 「只改权限位」算改动，照常出版本。
- v0.1 往主线写只有合入这一条路（后台直接提交 `POST /commit` 在 v0.1 以后），以后加 `POST /commit` 时同样适用。
- 没定的一处：**往草稿里写的内容和草稿现在的内容一样时（`POST /drafts/{id}/changes`），要不要也不出新的草稿修订版本**。方案只说了主线。建议 v0.1 不管：草稿里多一个修订没有副作用，合入时第 7a 步会兜住。

### D30. 谁能改保留策略那一段

- 第 6.13 节：把保留调少或给新路径加策略，会让旧内容被回收、回不来，所以 `retention:` 段的改动按「只认人批」处理；v0.1 没有评审，只有带管理权的钥匙能合入改了这一段的草稿。
- **建议：合入时比较草稿里和主线上 `retention:` 段编译后的结果，不一样就要求钥匙有 `admin`，没有回 403 `OP_FORBIDDEN`（`need: admin`）。** 只改 `rules:`（合并方式）那一段不受影响。
- 理由：用现成的码，不新加；`MERGE_NOT_ALLOWED` 的意思是「缺 merge」，在这里不贴切。

### D31. 导出时跳过的变更集在 git_map 里记不记

- 第 12.11 节写「git_map 里记一行『跳过』（关系取值周六定）」。
- **建议：不记。** `git_map` 的主键是（仓, git 提交号），被跳过的变更集没有自己的提交号，硬塞一行就得编一个号或改主键。要问「main@N 对应哪个 git 提交」，取 `git_map` 里 `seq <= N` 的最后一条导出行（关系 3）就是：它的树和 main@N 导出的树一样。导出进度照旧记在 `repos.last_exported_seq`（跳过的也算看过，见 `ExportRecord.SkippedThrough`）。`GET /resolve`（git 提交号查变更集）不受影响。
- 要一起定：`GET /changesets/{seq}` 里的 `git_commits` 字段，对被跳过的变更集是返回空，还是返回「上一个导出提交」。建议返回空，免得人以为那个提交就是这次改动。

### D32. 回收作业才用的表和列，v0.1 建不建

- 第 7.13、19.4 节：v0.1 只做配置、表、导出跳过，回收作业放 v0.2。
- **建议：都建，v0.1 不写、不读。** 包括 `pruned_ranges`、`retention_progress` 两张表，`blobs.reclaim_after`、`blobs.reclaimed_at` 两列，`path_versions` 上的 `pv_blob` 索引，`blobs` 上的 `blobs_reclaim` 部分索引。迁移文件开头和每张表的注释都写明了「v0.1 一直是空的」。
- 理由：
  1. 第 19.3 节写的是「保留策略那四张表也在这时定，v0.1 只建不用回收」。
  2. `pv_blob` 加在最大那张表上，等数据多了再建很慢；代价是每次合入多维护一个索引，要在验收第 19、20 条的压测里看。如果压测显示明显变慢，可以先删掉这个索引，回收作业上线前再建。
  3. 读接口返回「已回收」的结构（单个读回 410、批量读和列目录里标 `pruned`、历史里并成一条 `kind: pruned`）现在就写进接口定义，v0.2 加回收作业时接口不用改。
- 顺带定：导入的旧历史线 `legacy/…` 默认不回收（第 6.13 节写了「待确认」），建议 v0.2 做回收作业时再定。

### D33. 变更日志要不要也压（第 6.13 节「没选的做法」第一条）

- 第 6.13 节说，删掉被回收版本的 `changeset_files` 行能再省一些，但变更集的哈希是拿这些行算的，要做就得把规范编码改成「文件清单的哈希」，**这件事要在 v0.1 写死编码之前定**。
- **建议：不做，保持现在的编码（`hum-changeset-v1` 直接拿每个文件的改前改后哈希算）。** 这些行只有哈希，每行很小；回收以后哈希链照样能从头核到尾，`hum audit verify` 和验收第 17 条都不受影响。
- 同理，配了保留策略的路径的写入，操作记录照常每次记一条，不改成只记汇总（第 13 节写了「待确认」）。

### D34. 后台程序写的数据分三类（第二十三节第 30 行，**待用户确认**）

- 这一条是给第一个使用方的建议，不是 hum 的接口问题，用户还没确认。
- 建议的分法（第 15.11 节）：
  1. 别处已有原件的副本（外部文档的快照、从别的系统同步来的字段、由配置生成的文件）：挪进使用方自己的数据库；必须以文件给 agent 读的才放 hum，配 `keep_versions: 1`。
  2. 沉淀和流水（每轮群聊摘要、群聊时间线、会议纪要）：本身就是知识，留在 hum、完整保留历史，用「只追加」合并。
  3. 登记记录（材料登记）：本质是要能查的表，记录进使用方自己的数据库；材料本身是文档的放 hum。
- 另外两个选项：B 全部留在 hum、配「只保留最近几版」（12-18 先定过的做法）；C 全部进使用方自己的数据库（旧方案）。
- **对这批草稿的影响：** 不管选哪个，hum 这边的表、接口、错误码都不用改，保留策略是通用能力。只影响使用方的改接工作量，和保留策略会被用得多不多（选 B 的话 `pv_blob` 索引的代价、回收作业的量都会大很多，D32 的压测要按 B 的量来跑）。
- 要在使用方开始改接之前由用户定。

### D35. 命令行读旧版本的参数叫什么

- 分歧：第 8.6 节的例子写 `hum cat <路径> --version main@N`、`hum ls --version main@N`；第十节命令表写的是 `--ref`。
- **建议：统一用 `--ref`**（第十节是命令行那一节，接口参数也叫 `ref`）。`docs/errors.md` 和接口文件里的下一步命令都按 `--ref` 写了。

### D36. 验收第 19、20 条要的东西

- 第 19 条（几千个平铺目录不变慢）、第 20 条（照知识库仓的写法连续写 30 分钟）靠同伴二写的造数脚本 `tools/genrepo/`，接口上不加东西。
- 第 20 条要核「每个幂等键正好对应一个变更集」：内容没变的写入没有变更集，脚本要把 `unchanged: true` 的那部分单独数（对应草稿 `merged_unchanged`、操作记录 `result = unchanged`）。
- **建议：** 造数脚本只放通用逻辑，规模数字从命令行传，不提交公司的数字和名字（第 19.7 节已经这么写）。第 19 条的阈值「3,000 个目录时 p99 不超过 300 个时的 1.5 倍」是建议值，跑出来再定。

### D37. 幂等记录里的响应体存原样字节

- 分歧：`migrations/0001_init.sql` 和第 6.7 节把 `idempotency_keys.response` 定成 `jsonb`；接口层重放时要回「和第一次逐字节相同」的响应体（`Idempotent-Replayed: true`，`internal/api` 的测试按字节比）。`jsonb` 存进去会重排键（先按长度再按名字）、去掉空白、去掉重复键，读出来的字节和当时发出的不一样。
- **建议：改成 `bytea`，存接口层发出的原样字节。** 0001 已经在 main 上，不改它，加 `migrations/0002_idempotency_response_bytes.sql`（Up 把列转成 `bytea`，Down 转回 `jsonb`）。
- 影响：核心层在业务事务里写最终结果时（D21）写的是 `Idempotency.Encode` 给的字节，不要先转成 JSON 值再存；`internal/store` 的 PG 实现按字节读写。

### D38. 事件按钥匙的路径过滤到什么程度

- 分歧：第 9 节说 `GET /events`「只给有权限路径上的事件」；第 15.3 节说「一个变更集全是订阅方看不到的路径，这条事件对它只剩线和版本号」。
- **建议：拉取和推送同一个规则（`internal/store` 的 `visibleTo`）：** 钥匙盖住 `/` 的原样给；事件碰到的路径（`outbox.paths`，没有就用 `outbox.prefixes`）一个都读不到的，整条不给（按第 9 节，不发只剩线和版本号的空壳）；读得到一部分的，`paths`、`prefixes` 和 `data` 里凡是绝对路径、或者带 `path` 字段的数组元素，读不到的删掉；不碰任何路径的事件（比如草稿过期）只给盖住 `/` 的钥匙。推送时每条事件都按订阅钥匙**现在**的路径算，钥匙撤了、过期了订阅改「暂停」（第 15.4 节第 3 步）。
- 推送签名密钥：注册时生成 32 字节随机数，返回它的 base64url（不补 `=`，43 个字符）；HMAC 的密钥就是这串字符本身的字节，接收方照原样用返回的字符串。库里存的是 `HUM_MASTER_KEY` 加密后的字节。
- webhook 地址默认只许 https；部署可以打开 http（`HUM_WEBHOOK_ALLOW_HTTP`，本地测试用）。默认也不许发到本机、内网、链路本地、云上元数据这类内部地址（建连时按解析出的地址查，IPv6 里嵌的 IPv4 按嵌的那个算），要发得单独打开 `HUM_WEBHOOK_ALLOW_INTERNAL`，和 http 的开关分开（#62，第 15.4 节）。

### D39. docker compose 里的对象存储用 SeaweedFS，不用 MinIO

- 原定：第 16 节、第 19 节和验收第 1 条写的是「humd + PG + MinIO」。
- 变化：MinIO 社区版 2025 年 10 月起不再发安装包和镜像，2026 年仓库归档，安全修复只给商业版。官方下载地址现在回 `410 Gone`（12-19 实测）。
- **决定：`deploy/docker-compose.yml` 默认用 SeaweedFS**（Apache-2.0，单容器带 S3 接口，项目从 2012 年起一直在维护）。humd 只用标准 S3 接口，换成 Garage、RustFS、Ceph RGW 或云厂商的对象存储只改 `HUM_S3_*` 几个变量。
- 影响：humd 新增 `HUM_S3_CREATE_BUCKET=true`（启动时桶不存在就建，给 compose 和测试用）和 `humd health`（容器健康检查，运行镜像里没有 curl）。

### D40. 带明文的创建接口，幂等记录里不存明文（#48，Airing 定）

- 分歧：D21 和第 9.6 节要求重放回「和第一次逐字节相同」的响应；`POST /keys` 的响应里有钥匙明文，`POST /webhooks` 的响应里有签名密钥。照原样存，`idempotency_keys.response` 里就有 14 天能用的明文，和 D4「库里只存 sha256」、D38「签名密钥加密存」相抵。
- **决定（Airing 在 #48 定的 C 方案，两个接口都这样）：**
  - 幂等记录里存去掉明文的结果（`{"key": {...}}`、`{"webhook": {...}}`，没有 `secret`）。`idempotency_keys` 里任何时候都没有能用的密钥，D4 和 D38 照样成立。
  - 第一次已经成功、同一个键同样的请求体再来：回 409 `SECRET_NOT_REPLAYABLE`，`details` 是 `{key_id}` 或 `{webhook_id}`（第一次建出来的那一个），响应头带 `Idempotent-Replayed: true`，`next` 是吊销或删掉它的命令。调用方吊销钥匙（或删掉推送地址）后重新建。照样不会建出第二行；请求体不一样还是 422 `IDEM_KEY_REUSED`。
  - 这是第 9.6 节「逐字节相同」的唯一例外。第一次的结果是错误（比如 403）时存的是错误本身，重放逐字节一样。
  - 退出码 2：按 HTTP 状态猜码的老客户端遇到不认识的 409 也是 2，新旧一致。命令行看到这个码会提示「钥匙已经建过，先吊销再跑一次」。
- 编号：D37、D38 在 #48 那一串分支上，D39 在 #49 上，都还没进 `main`，这条接着从 D40 编。
- 影响：`core.Idempotency.Encode` 给的是**要存的**结果；对这两个接口，它和这次发出去的响应只差 `secret`。核心层和 `internal/store` 照旧把 `Encode` 给的字节在业务事务里存下（D21、D37），不用改。

### D41. `new_blob` 只认这个草稿传过的内容（#94，Airing、siyao、sosonawang 定）

- 问题：`new_blob` 和 `uploads:check` 原先把 `blobs` 里已归档的内容都算「有」，不核对调用方能不能读到这份内容原来所在的路径。D12 和第 13.5 节只防了「受限级别」，同一级别里按路径限读的情况没防住。
- **决定（#94 评论里的 a 方案）：** `new_blob`（写改动、解冲突 `take=content`）只认这个草稿 `uploads` 里已校验的上传（state 3、4）；`uploads:check` 对没在这个草稿传过的内容一律回 `need: true`。别的草稿传过的、库里已归档的都不算。服务端归档时照样按哈希去重，不多存一份。
- 代价：库里已有的内容要再传一次。`copy_from` 不受影响，它会查调用方对来源路径的读权，改名、还原旧版本照旧走它。
- 影响：客户端拿到 `BLOB_MISSING` 就补传再重试（`hum write` 在 #93 里已经这样做）。接口字段不变；`openapi.yaml` 里 `uploads:check` 的说明已在 #182 改好。

### D42. 保留策略回收作业（v0.2）的接口和行为（#119、#129，Airing 定，接入层几条 siyao 定）

- 依据：#119 的回收作业提案第 8 节。Airing 同意第 8 节全部推荐；标「siyao」的几条是接入层的事，siyao 在 #119 定。编号：D41 在 #108 的分支上，还没进 `main`，这条从 D42 编。
- **Q1 核引用算哪些草稿**：开着的草稿，加上 30 天恢复窗口内已放弃或已过期的草稿；已合入的、过了恢复窗口的不算。
- **Q2 非主线上读到已回收的内容**（已关闭草稿的修订、草稿 diff）：回 410 `VERSION_PRUNED`，不加新码。`VersionPrunedDetails` 的必填字段从 `[path, version, pruned, oldest_kept]` 放宽成 `[path, version]`，没有回收段时不给 `pruned`、`oldest_kept`；这时 `next` 是 `hum draft show <草稿>`、`hum log <路径>`（siyao）。草稿 diff 那一头标 `pruned: true`。读已回收对象不再回 503。
- **Q3 到期以后谁来触发**：新表 `retention_queue`（迁移 0003），每个路径一行，带到期时间；处理完按下一个保留版本的到期时间重新排队。不再每天全扫。
- **Q4 规则收紧后**：规则集一变，就把匹配新规则集的路径分批全部排队。
- **Q5 保留几版、几天**：用主线头那一套规则；资格（这段版本里每一版都在 `export: skip` 规则下）按每一版当时的规则集判。
- **Q6 规则配错后的恢复**：v0.2 只做暂停接口、宽限期和运维 SQL 手册；恢复接口 `POST /admin/retention:restore` 放到 v0.3。
- **Q7 回退窗口存在哪**：`repos.retention_hold_until`、`retention_hold_reason`，和管理员手动暂停共用。管理接口 `GET /admin/retention`、`POST /admin/retention:hold`、`POST /admin/retention:release`，权限照 `POST /exports`、`POST /imports`：钥匙要带 admin（否则 403 `OP_FORBIDDEN`），钥匙的 paths 要盖住整个仓前缀 `/<仓>/`（否则 403 `PATH_FORBIDDEN`）。hold 的 `until` 必须晚于现在，否则 400 `INVALID_ARGUMENT`；hold、release 的 `x-hum-errors` 按现有写接口带上 `TOO_LARGE`、`UNAVAILABLE`（siyao），`GET /admin/retention` 照 `GET /exports/{id}` 带 `UNAVAILABLE`。
  - hold 的副作用：只要有一个仓在暂停，整个部署都不删对象（Q15，状态里 `reclaim_held` 为真），不只是这个仓。停删只推迟删除，不丢数据；没有仓在暂停后照常删。
  - hold 只要求钥匙覆盖该仓前缀（Airing 在 #135 确认）。`until` 最多比现在晚 `HUM_RETENTION_MAX_HOLD`（部署配置，默认 30 天），超过回 400 `INVALID_ARGUMENT`：一把只管一个仓的 admin 钥匙不能把整个部署的删除无限期停下。
- **Q8 旧历史线 `legacy/*`**：不回收。
- **Q9 草稿的哪些基线受保护**：开着的草稿当前的 `base_seq`，叠草稿沿链取到底；历史修订的基线不算。
- **Q10 默认开不开**：默认关，部署配置 `HUM_RETENTION=on` 才跑；不加「马上跑一轮」的接口。`GET /admin/retention` 的结果带 `enabled`（作业开没开）和 `reclaim_held`（因为某个仓在暂停，删内容整步跳过）（siyao）。
  - 结果里队列、`last_seq`、`pruned_ranges`、`pruned_changes` 是这个仓的；`reclaim_pending`、`reclaim_pending_bytes`、`reclaimed` 是**所有仓合计**，每个仓查到的都一样。原因：`blobs` 不记仓，`pruned_ranges` 没有内容哈希列，同一份内容还可能被几个仓共用，按仓分不出来（和 Q15 整步跳过是同一个原因）。
- **Q11 删对象在事务里还是事务外**：在事务里，拿着 `blobs` 行锁删。写入方复用已有内容分两种情况（#162 审查）：
  - 复用已打标记的行（`reclaim_after` 或 `reclaimed_at` 不为空）：按哈希顺序加 `blobs` 行锁，在锁下重新写对象、清空这两列。回收作业取行用 `FOR UPDATE SKIP LOCKED`，两边拿同一把行锁，互斥。`copy_from` 复制的内容在 `blobs` 里已打标记时，也走这条加锁的路径，不直接复用（#162 评审）。
  - 复用未打标记的行（`reclaim_after` 为空）：不加锁。前提是写入事务在宽限期内提交。回收作业只处理 `reclaim_after <= 当前时间` 的行，`reclaim_after` 至少比打标记的时间晚一个宽限期；写入方读到「未打标记」之后，这一行最早也要过一个宽限期才会被回收作业取到，那时写入事务已经提交，回收作业核引用时能看到它写下的引用，不删。宽限期默认 7 天，远大于任何写入事务的时长。
  - 回收作业和写入方的事务都显式用 READ COMMITTED：回收作业拿到行锁后核引用的语句，看得到在它之前提交的写入。
- **Q12 `retention.pruned` 带不带路径**：带。`data` 是 `{repo, rule_set_seq, path_count, version_count, bytes, from_seq, to_seq, files, files_truncated}`：数量字段不叫 `paths`（别的事件里 `paths` 都是路径数组）；路径清单照 `changeset.merged` 叫 `files`，最多 200 个，`files_truncated` 必填；版本范围用整数 `from_seq`、`to_seq`。按钥匙过滤（D38）时只删 `files` 里看不到的路径，数量和范围是整批的（siyao）。
- **Q13 `oldest_kept` 的意思**：这个路径在主线区间表里最早那一行的版本，和 `GET /retention`、8.6 的例子一致（siyao）。
- **Q14 对象存储旧版本**：部署文档要求给旧版本对象配生命周期规则，建议保留 30 天后清除，怎么配见部署手册（#134，`deploy/retention.md`，还没合）。
- **Q15 有仓暂停时删内容**：v0.2 整步跳过；prune 照常。
- **规则匹配**（#131）：一个路径匹配多条规则时取 `Ord` 最小的那条；结尾的 `**` 匹配一段或多段，不匹配零段（`docs/**` 不匹配名叫 `docs` 的文件）。回收作业、`GET /retention`、git 导出统一用 `merge.RetentionMatcher`，三处对同一个路径判出同一条规则。
- **全扫游标**（#132）：规则集变化后的全扫按路径分批，游标记在 `retention_progress.sweep_after_id`，存 `path_id`，按主键顺序扫。全扫只要求每个路径覆盖一次，顺序没有语义；按路径文本排序时，库的默认排序规则下排序和比较可能对不上，会漏路径或重复扫，`COLLATE "C"` 又用不上索引（#144 审查），所以用 `path_id`。游标之后插入、`path_id` 更小的路径由增量那一路覆盖。
- **审计和事件**：`PruneBatch` 删了区间行（`Rows > 0`）才写一条 `retention.prune` 操作记录和一条 `retention.pruned` 事件；一行没删的批次两样都不写。作业没有钥匙，这两条的操作人都写系统身份 `principal=app:humd`（合 `Principal` 的格式 `app:<名字>`），事件 `actor` 的其它字段为空。
- Go 接口：占位的 `core.RetentionAdmin` 改名 `core.RetentionJobs`（`EnqueueRetention`、`PruneBatch`、`ReclaimBlobs`、`RetentionRepos`，都带 `RetentionRun{Holder, Now, LeaseTTL}`），只有 humd 调；另加 `core.RetentionAdmin`（`RetentionStatus`、`HoldRetention`、`ReleaseRetention`）给接入层。作业里和当前时间比较的 SQL 都用 `RetentionRun.Now`。每个作业事务开头续租并核对 `retention-prune` 租约，核不上回 `core.ErrRetentionLeaseLost`。`ErrRetentionLeaseLost` 是普通的哨兵错误，不是 `*core.Error`，只在 humd 的循环里用 `errors.Is` 判，不会传到 API。
- **为什么两个接口都不嵌进 `core.Service`**（和 #119 提案 3a 不同，3a 是嵌进去）：`core.Service` 是 pgcore 对外的整体接口，`var _ core.Service = (*Service)(nil)` 要求 pgcore 全部实现；接入层的 `api.Core`、git 桥都从它取一部分用。`RetentionJobs` 没有 `Caller`、不判权限、每个事务要续租，只该 humd 的后台循环调，放进 `core.Service` 就成了拿到服务的谁都能调的入口，所以 humd 用 pgcore 的具体类型调它。`RetentionAdmin` 只有接入层用；嵌进 `core.Service` 的话，这份只有接口的 contract 一合，pgcore 就编不过（实现在后面几步才写），所以也不嵌。`api.Core` 加嵌 `core.RetentionAdmin` 放在 R7，和三个管理接口的处理函数、pgcore 的实现一起到位。
- 接入层要跟着改（R7）：`internal/api` 的事件类型白名单和 `cmd/hum` 加 `retention.pruned`，否则 `types=` 过滤和 webhook 订阅回 400；`VersionPrunedDetails` 的 `pruned`、`oldest_kept` 为空时不输出；`api.Core` 加嵌 `core.RetentionAdmin`。
- **合入顺序**：R7（`VersionPrunedDetails` 为空的字段不输出）要在任何会对草稿场景回 410 的 pgcore 代码之前合入，或者和它在同一个版本里合入。否则草稿场景的 410 会带出空的 `pruned`、`oldest_kept`，不合 openapi。
- 新初值见 D26 表。

### D43. 目录保密级别：v0.2 的做法（#130，Airing 定，接入层几条 siyao 定）

- 背景：第 13.2～13.5 节写了级别、策略文件和遮蔽，第 20 节 v0.2 要做。#130 的提案列了 13 个待定问题，Airing 同意全部推荐；siyao 补了接入层几条（下面标「siyao」的），和提案原文不一样的地方以这里为准。
- **决定：**
  - **级别**：档数、名字、每档是否隐藏（`conceal`）、归档是否固定耗时（`constant_time_archive`）、存储位置放部署配置 `HUM_LEVELS_FILE`；不给就是默认三档 0 public / 1 internal / 2 restricted，路径和新钥匙默认 1，只有 2 隐藏（第 23 节第 12 题选 B）。接口里级别一律是整数；响应里不带 `*_name`，客户端查 `GET /levels`（siyao）。
  - **Q1 不做按主体的规则**：v0.2 不做 13.2 的 `read:`/`write:` 主体列表和 `group:`。「明确给了谁」= 签发方给钥匙 `max_level` 加上路径范围。表叫 `policy_rules`，不叫 `acl_rules`；以后要主体再加表。
  - **Q2 子目录不能比上级低**，解析报 `INVALID_ARGUMENT`（`ConfigInvalidDetails`，`reason: below_parent_level`）。`.hum/policy.yaml`、`.hum/merge.yaml` 本身的级别 = 文件里出现的最高级别，读不到最高级别的人看不到这两个文件。
  - **规则没写 `agent_read` 就继承上级**：取前缀更短、写了 `agent_read` 的那条，都没写就是允许。表里 `policy_rules.agent_read` 存 0 表示继承（`core.AgentInherit`，列默认值 0），不能存成 1（允许）：否则从表重载规则时，只写了级别的子目录会把上级的 `deny` 放开。
  - **Q3 子钥匙的 `labels`**（siyao）：不写照旧继承父钥匙的，写 `{}` 表示不带；写了就必须是父钥匙 labels 的子集（键值都一样），带 `admin` 的可以任意给；否则 403 `OP_FORBIDDEN`、`need: admin`。检查放 `internal/auth` 的 `CheckNarrower`。
  - **Q4 `admin` 不越过级别**：`admin` 管操作，不管内容级别。现有「`admin` 直接放行」「钥匙盖住 `/` 直接放行」的地方都要先看级别。
  - **Q5 一个文件都看不到的变更集**回 200 占位（siyao）：openapi 里是单独的 `HiddenChangeset`（`hidden: true`、`ref`、`seq`、`created_at`），和 `Changeset` 用 `oneOf`，不放宽 `Changeset` 的必填字段。`HistoryEntry` 不加 `hidden`：历史本来就是按能读的路径查的。
  - **Q6 写入不隐藏**：往隐藏级别写、钥匙不够，回 403 `PATH_FORBIDDEN`，details 不带级别。
  - **Q7**：`constant_time_archive` 的级别归档时已有同样内容也照样拷一次，新旧内容耗时一致（13.5 第 5 条）。隐藏级别的大文件照样签 5 分钟的下载地址；v0.2 不做经 humd 转发的下载。
  - **Q8 不加错误码**（siyao 定细节）：`PathForbiddenDetails` 的 `need` 仍是 `Op`（read/write/issue），级别另放 `need_level`、`path_level`（整数），只在不隐藏的级别上填；隐藏级别读不到回 404，不带 details。
  - **判定顺序**（siyao 改了提案 4.4 第 4 步）：钥匙路径范围盖不住，一律 403 `PATH_FORBIDDEN`，不论级别，免得只管 `/kb/docs/` 的钥匙拿 404/403 的差别猜出 `/kb/` 下受限目录的名字；盖住了但级别或 agent 条件不过：隐藏级别当作不存在（单读 404、批量 `exists: false`、列目录不出现），其余 403 `PATH_FORBIDDEN`；只有级别检查不过才带 `need_level`、`path_level`，agent 条件不过不带（级别够，带了也不说明该改什么）。
  - **Q9** 级别上调后低级别里的旧副本 v0.2 不删，归 v0.3 的垃圾回收，按（sha256, level）核引用。上调后一段时间里低级别的桶还留着受限内容的副本（只有服务端读得到），运维要知道。
  - **Q10 导出**：每个仓一个 `repos.export_max_level`（0004 加列），仓里有路径高于它就拒绝导出（403 `PATH_FORBIDDEN`）。不做「导出时跳过受限路径」，那样提交号会随当前级别变（12.4）。设置入口：`POST /repos` 加可选字段 `export_max_level`，以及 `humd repo create --export-max-level`（siyao 做）。
  - **Q11 规则刷新**：每个请求查一次 `policy_head.version`（可以并进 `Authenticate` 那条查询，一次往返），和内存里的不一样就重载；`policy.changed` 事件只用来提前加载。合入在预检时记下 `policy_head.version`，事务里发现变了就回 409 `REF_MOVED`，客户端用同一个幂等键重试。
  - **Q12 判定函数**放新包 `internal/core/policy`（`Compile`、`CanRead`、`CanReadDir`、`CanWrite`），pgcore、`internal/store` 的事件过滤、校验作业都 import 它；`internal/auth` 继续不依赖 `internal/core`。类型和接口在 `internal/core/policy.go`。
  - **Q13 已有钥匙**：迁移不改数据，已有钥匙（包括管理员的）`max_level` 都是 1。为了已有部署能签出第一把 2 级的钥匙（siyao）：带 `admin` 的钥匙可以签高于自己级别的钥匙，上限是配置里最高的一档，记审计；`admin` 钥匙自己仍按自己的 `max_level` 读。不带 `admin` 的，`max_level` 高于自己回 403 `PATH_FORBIDDEN`（`need: issue`、`need_level`）。
  - **管理接口**统一 `/admin/` 前缀（siyao）：补存作业的进度是 `GET /admin/reclassifications`，分页用 `cursor`/`limit`/`next_cursor`（9.8）。
  - **事件**：加 `policy.changed`、`reclassify.done` 两个类型，和别的事件一样按订阅钥匙**现在**能读的路径过滤（D38）。`internal/api/events.go` 的 `eventTypes` 和 `cmd/hum/events.go` 也要加，否则 `types=` 过滤和推送订阅会回 400（siyao 在 I-6 做）。
  - **启动检查**：humd 启动时核对级别配置，库里用到的级别编号有一个不在配置里就拒绝启动：`levels_used`、`access_keys.max_level`、当前生效的策略（每个仓 `source_seq` 最大那一组的 `policy_rules.level`、`policy_sets.default_level`）、`repos.export_max_level`。只查前两处的话，删掉一档后判定和导出会碰到不认识的编号（13.4）。
  - **限流**：#92 已经按字节计上传（`upload_bytes`），不用改；#108 以后重传变多（D41），按次数计会误伤，所以要一直按字节。
- 对象 key：`blobs/l{level}/…` 不变；暂存区改成 `staging/l{level}/{draft_id}/{upload_id}`，级别取草稿声明范围里最高的一档（没声明范围或范围里有隐藏级别就取最高档）。由 `internal/store` 按前缀路由到各级别的桶或目录。
- 编号：D41 在 #108 的分支上还没进 `main`，D42 是回收作业（#129），这条从 D43 编。
- 影响：0004 迁移、openapi、`docs/errors.md`、`internal/core` 的类型和接口在 #130 C-0 里一起改；pgcore 的实现（K-0～K-5）、接入层（I-6、I-7）、存储（S-1～S-5）各自开 issue。设计稿 6.1、6.5、6.8、7.3、8.1、8.3、9.2、9.3、9.7、9.8、13.2、13.3、13.4、13.5、15.2、22 节随这一条改了。

### D44. 绿线与验证证据（v0.2）

- **决定（契约，Airing 12-20 定了原「待定」七条）**　每个仓各有一条绿线（`main-green`）。只有这个仓配置的全部必需检查都有有效的 CI 通过记录，主线版本才能成为这个仓的绿线。后台作业选其中最新的一版。草稿上的检查结果只对受检修订有效，不能用来推进绿线。
  - **记录证据**　迁移 [0005](../migrations/0005_green_line.sql) 建 `attestations` 和 `pointers` 两张表。每次检查的结果单独存一行，重跑也保留原记录。服务端根据钥匙设置 `self_reported`。个人和会话钥匙提交的结果算自报，服务和构建钥匙提交的结果算 CI 证据。一条证据的 `watch` 必须全部落在同一个仓里，这个仓记在 `repo_id`；跨仓回 400 `INVALID_ARGUMENT`。
  - **判断草稿证据是否有效**　写入时必须指定实际检查的 `rev`，服务端从这个修订取 `base_seq`。读取时，只有草稿未关闭且 `draft_rev` 等于当前修订号，`current` 才为 `true`。同步基线也会生成新修订。草稿未关闭时，晚到的旧修订结果仍记在原修订上，返回 `current: false`（[14.6](design/14-review-and-release.md#146-验证证据attestations)）。
  - **推进绿线**　后台作业对每个仓分别计算，只用这个仓主线版本上的 CI 证据。某项必需检查在 `main@N` 的判定结果为 `fail` 时，该项检查之前的通过记录最多有效到 N 的前一版。N 不在所有必需检查有效区间的交集里，这个仓的绿线就不能指向 N。后续版本满足全部检查时可以继续推进（[7.10](design/07-write-path.md#710-绿线怎么推进)）。
  - **读取绿线**　某个仓的 `main-green` 在首次推进时创建。此前 `GET /pointers` 的列表里没有它，按它读或开草稿返回 404 `NOT_FOUND`。每次推进都在 `reason` 里记下所依据的证据编号，每项必需检查一个。
- **已定的七条**
  1. **开草稿的默认基线**　省略 `base` 仍用主线最新版（D3）。要用绿线就显式传 `base: "main-green"`。
  2. **绿线的范围**　每个仓一条，按 14.2。接口和事件里的仓一律写仓名（`RepoName`，如 `kb`），不写前缀。`pointers` 的主键是（`repo_id`, `name`），每个仓一行 `main-green`；`attestations` 加 `repo_id`，推进作业只读本仓的证据和本仓 `.hum/review.yaml` 的 `green_checks`。版本写法：`main-green/<仓>` 指这个仓的绿线，和 `legacy/<仓>` 同一种写法；带路径的调用（读文件、列目录、看历史、带前缀的差异、开草稿）也接受只写 `main-green`，取路径所在仓的绿线，路径跨仓回 400 `INVALID_ARGUMENT`；不带路径的地方只写 `main-green` 回 400 `INVALID_ARGUMENT`；用 `main-green/A` 读、列、看历史或比较 B 仓的路径同样回 400 `INVALID_ARGUMENT`。`GET /pointers?repo=` 给的仓不存在、或钥匙在这个仓下读不到任何路径，都回同一个 404 `NOT_FOUND`，不暴露仓是否存在。`ref.green_advanced` 的 `prefixes` 是 `/<仓>/`，按 D38 投递：钥匙在这个仓下能读到任何路径就收得到。标签以后也落在同一张表，按仓还是全局另定。理由：全局一条的话，任何一个仓的 CI 变红，所有仓的绿线都推不动。
  3. **先失败后通过**　同一版本同一项检查有多条结果时，按最新一条算。失败和通过两条记录都保留。
  4. **快照哈希**　取受检内容在 `watch` 范围内的每个文件，按绝对路径的字节序排序。每个文件编码成「UTF-8 路径 + 一个 `0x00` 字节 + 32 字节内容哈希」，全部拼接后算 SHA-256（`core.ViewHashOf`，写进 14.6）。核对不符回 400 `INVALID_ARGUMENT`，details 的 `field` 是 `view_hash`，不另加错误码。
  5. **构建钥匙**（v0.4）　签发时绑定一个检查对象：某个草稿的某个修订，或主线的某个版本 `main@N`（合入后检查和二分用，14.9）。写证据时除了校验 `attest` 操作和 `watch` 的路径范围，还核对对象：草稿号和修订号、或版本号要和签发时的一致，否则回 403 `OP_FORBIDDEN`。
  6. **手动推进**　只有后台作业能推进绿线，管理员也不能手动改。客户端只能查。
  7. **回收作业保护绿线**　和绿线一起做。推进作业上线之前，6.13 的回收作业要先能保护各仓绿线指向的版本：一个仓的绿线只保护这个仓下的路径（6.13 第 2 步）。
- **理由**　改动合入主线后，CI 可能还没跑完，也可能已经失败。保留上一次通过检查的版本，开草稿时就能选它作基线。草稿也可能在 CI 返回前又改过，只按草稿号记结果会把旧内容的检查结论用到新内容上。这两条规则对应[路线图 20.2](design/20-roadmap.md#202-hum-本体v01-之后每一版做什么)的两项验收。
- **实现范围**　[接口定义](../internal/core/attest.go)把证据读写、指针查询、检查配置解析和绿线推进分开。只有 humd 调用 `GreenJobs` 的 `AdvanceGreen`。本次只约定行为，[9.2 的五个新接口](design/09-api-v1.md#92-全部接口)在处理函数实现前返回 503 `UNAVAILABLE`。

### D49. 合入 `.hum/policy.yaml` 和按级别检查写入的几条细则（K-1 #176，第 1、2、5、6 条 Airing 定，第 3、4 条随实现定，sosonawang 审过）

- 背景：K-1 让合入 `/<repo>/.hum/policy.yaml` 真正生效（写 `policy_sets`、`policy_rules`，挪 `policy_head`，建重新分级作业，发 `policy.changed`），草稿的每次写入都按 `policy.CanWrite` 判。实现时碰到下面几处 D43 没写到的地方。
- **决定：**
  1. 改 `.hum/policy.yaml` 让它自身的级别变了时，`/<repo>/.hum/` 的历史一起重新分级：建补存作业，出现在 `policy.changed` 的 `changed_prefixes` 里。
  2. `copy_from` 不降级：高级别的源拷到更低级别的目标回 403 `PATH_FORBIDDEN`（`need_level` 是源的级别，`path_level` 是目标的），写入、解决冲突时查，合入预检再查一次。同级、从低拷到高照旧。要降级只能改 `.hum/policy.yaml` 再加补存作业。
  3. 合入时 `copy_from` 带进来的内容，只要同一份字节在不高于目标路径级别的某一档已经有存活副本就放行：这份字节在那一档本来就读得到，复制没有把内容往下搬。
  4. `.hum/policy.yaml` 合入时固定不自动合并（合并方式 none）：主线和草稿都改过就报冲突，规则表只按落进主线的那份文本编译。
  5. git 导入还不会编译策略文件。在那之前：导入的提交新增或修改 `/<repo>/.hum/policy.yaml` 回 400 `INVALID_ARGUMENT`；做快照时 legacy 头上有这个文件，或快照会删掉 main 上的这个文件，也回 `INVALID_ARGUMENT`。改策略走普通草稿合入。
  6. `.hum/merge.yaml` 同样固定不自动合并，两边都改过就报冲突。
- 影响：`internal/core/pgcore` 的 `mergepolicy.go`、`writepolicy.go`、`import.go`，设计稿 13.4。

### D51. Discussion, version notes, activity feed and agent sessions (v0.3, #195; contract draft, Airing; sosonawang reviewed)

- Context: the web UI prototype (the "expression" side: people and agents talking about one tree) needs threads, notes, a cross-repo feed and sessions as a resource. 14.5 already sketches line comments bound to a revision ("map forward, mark outdated"). Numbering: written as D44 before the green line (#201) took D44 on `main`; D45 to D50 are taken by other open PRs, so this one is D51. Written in English at the author's request.
- **Release: v0.3.** The API is useful before the web UI (v0.5): agents read version notes before starting and reply to review comments through the CLI/MCP. Approvals, attestations, inbox/mentions and search stay out (14.3, 14.6, later).
- **Threads** (`th_<ULID>`, comments `cm_<ULID>`): one anchor, exactly one of `draft` (optional `rev`), `line` (path + version or draft revision + line range), `version` (`main@N` + prefix), `path` (file or directory, must exist at the head of main). Moving names are pinned at creation. Endpoints: `POST/GET /threads`, `GET /threads/{id}`, `POST /threads/{id}/comments`, `POST /threads/{id}/resolve` and `/reopen`, `PATCH/DELETE /comments/{id}`.
  - **Visibility = a file at the anchor.** Each thread stores `paths` (the anchor's path or prefix; for draft anchors the draft's declared paths). For draft anchors these are the draft's declared paths when the thread is created; a later scope change does not move them. A key sees the thread only while, for every entry, it may read the entry itself now, as a file at that path is read: the key's `paths` cover the whole entry and the level and agent condition at the entry pass (current policy, 13.3/D43; `policy.CanRead` on the prefix). Not "some path under it" (`CanReadDir`, the D38 default for prefixes: a key for `/kb/public/` would see threads on `/kb/`) and not "every path under it" (`CanReadSubtree`: hardly anyone would see a thread on `/`). siyao asked for this to be named in the review of #197, Airing chose it; draft and draft-line anchors also need the draft to be readable (owner, or `merge` on all its paths, as GET /drafts/{id}). Version anchors carry a required `prefix` instead of "all files of the changeset", so a big changeset does not make its thread invisible to everyone, and the author decides where the conversation is classified, as with a file. A thread the key may not see is always 404 (ids name no path, 403 would confirm existence); creating one on an anchor the key cannot read answers like a read (uncovered 403 PATH_FORBIDDEN, concealed 404).
  - **Commenting needs `read`, not `write`.** A comment changes no content and gates nothing; read-only reviewers and review agents must be able to talk; requiring `write` would push people to hand out broader keys. Gating merges stays with `merge` now and `review` approvals later (14.3). Resolve/reopen: the starter, the anchored draft's owner, or a key with `write` on all the thread's paths (else 403 OP_FORBIDDEN, `need: write`). Edit: author only. Delete: author or `admin`; deleted comments stay as tombstones. Here and for notes, the starter or author is the author: the key's session if a session key wrote it, or a key of the author's principal without `agent_session` (the person behind the session). Another session of the same principal is not the author (sosonawang's review of #197: matching on the principal alone let one agent edit or delete what the person or another of their agents wrote).
  - **Line anchors survive new versions by mapping on read.** The thread stores the origin (pinned version, path, blob, line range) and never changes it. `position` is computed per request for `at` (default: head of main, or the draft's current revision) from a line diff of the origin blob and the blob at `at`: `current` (same numbers), `moved` (new numbers), `outdated` with `reason` (`changed`, `deleted`, `pruned`, `not_text`). Nothing is rewritten on merge, so there is no background job and no race with merges; renames are not followed until rename detection (v0.5).
- **Version notes** (`vn_<ULID>`): `POST /notes` on `main@N` (`main` pinned) with a required `prefix`, at most 4000 characters, immutable (delete and repost); `GET /notes?path=&from_seq=&to_seq=` newest version first; `DELETE /notes/{id}` by the author (as for comments) or admin. **Creating needs `write` on the prefix**, unlike comments: a note is a broadcast that every agent working under the prefix reads before it starts, so it is closer to changing the tree than to a reply. Visibility as threads (prefix readable now, as a file there). The prefix must exist at `main@N`. Checks run in this order: read (not covered 403, concealed 404), exists (404, the same answer as concealed, so a write key cannot tell a hidden directory from a missing one by posting notes), write (403). siyao's review of #197, Airing chose it.
- **Activity** (`GET /activity`): not a new store. It is the event log behind `GET /events`, newest first, with filters the pull API has not (`repo`, `prefix`, `types`, `principal`, `session`, `actor_kind`, `draft_id`, `after` for refresh) and two display fields (`repo`, `title`). Same ids, same envelope, same D38 filtering, so a client can switch between the feed and the cursor without translation. Needs a storage change: the outbox is kept 30 days after delivery today; v0.3 keeps rows at least `HUM_ACTIVITY_DAYS` (default 180) (storage to confirm). `title` is read at query time, so text of a deleted comment or note disappears from the feed.
- **New events** (all webhook-compatible, same envelope): `thread.created`, `comment.added` (with `comment_id` and a 280-character `excerpt`), `thread.state_changed`, `note.created`, and `import.completed` / `export.completed` (15.2 names) so the feed can show jobs. D38 is extended: thread and note events go only to keys that may see the thread or note now, which for draft anchors is stricter than the path filter other draft events use. Thread and note events are all or nothing: a key that may not see the thread or note gets no event, never one with the entries it cannot read taken out, so the storage filter for these types lands before pgcore writes them. When a comment or note is deleted, reads through `GET /events` and `GET /activity` send its `excerpt` as the empty string (siyao's review of #197, Airing chose it). Excerpts already delivered to a webhook cannot be recalled when a comment is deleted. `EventActor` gains optional `actor_kind` (`agent` for session keys), used by the feed's People/Agents filter. Comment edits and deletes send no event (audit only).
- **Agent sessions**: a session is every key carrying the same `agent_session`; `GET /sessions`, `GET /sessions/{id}`, `GET /sessions/{id}/timeline`. Visible to `admin` and to the issuer chain of any of its keys. Otherwise by the caller: a key without `agent_session` (a person's or a service's) sees the sessions of its own principal; a session key sees only its own session, never the principal's other sessions (sosonawang's review of #197: a session key and the person share the principal, so matching on it let any agent read all of that person's sessions). Others 404. `keys` lists only the keys the caller may see as GET /keys/{key_id} (the key itself, its issuer chain, admin), not every key of the session. `counts` are for the whole session; `drafts` and `merges` lists and timeline entries are filtered by what the caller may read now; without `admin` the timeline has no `detail`, and never hashes. Session ids are 1 to 200 letters, digits and `._:-` (the same pattern on `IssueKeyRequest.agent_session` and `SessionId`, so every issued id can be read back by `GET /sessions/{id}`); ids issued before v0.3 outside the pattern still list, and reading one by id is 404 (siyao's review of #197, Airing chose it). To make the id a resource, POST /keys now rejects an `agent_session` already carried by another principal's key with 409 `ALREADY_EXISTS`, details `{kind: agent_session, id}` with the caller's own id and nothing about the other principal. Adapters put a random part in their ids (the runtime's own session id), so the 409 cannot be used to find another principal's sessions by guessing; so must people issuing session keys by hand (`docs/selfhost.md`): a plain name such as `review` collides as soon as two people pick it.
  - **Ids already shared across principals.** Keys issued before v0.3 may share an `agent_session` across principals. The migration changes no key. Such an id is then one session per (principal, id): GET /sessions lists each, and GET /sessions/{id} answers the one the caller may see; when the caller may see more than one (admin, or an issuer of keys on both), it needs `principal=` and without it is 400 INVALID_ARGUMENT naming the principals it may see. New keys may not add another principal to such an id.
- **Rate classes (9.8).** Creating threads, commenting, resolving, reopening, editing and deleting comments, posting and deleting notes are writes in the access layer: each costs one `write` and is stopped while a session's writes are paused (D47), although the op they need is `read`. This keeps comment spam to the write budget. `GET /threads` costs one `read_files` per line thread whose `position` it computes, not one for the whole list.
- No new error codes: NOT_FOUND, PATH_FORBIDDEN, OP_FORBIDDEN, INVALID_ARGUMENT, NOT_TEXT, VERSION_PRUNED, ALREADY_EXISTS cover it. Audit actions: `thread.create`, `comment.add`, `comment.edit`, `comment.delete`, `thread.resolve`, `thread.reopen`, `note.create`, `note.delete`.
- Impact: this contract PR adds the openapi paths and schemas, the six event-type constants in `internal/core/events.go` with the `internal/api` and `cmd/hum` whitelists (the enum test requires them), and 503 placeholder routes in `internal/api` (like the retention admin routes). Tables (`threads`, `comments`, `version_notes`, outbox keep time), the pgcore implementation and handlers get their own issues. Design sections 14.5 and 15.2 follow when this merges; until then this entry wins where they differ: 14.5 moves comments to new line numbers when a revision lands, while here the origin stays and the position is computed on read; 15.2's `import.completed` carries imported commit counts and check results, while here `import.completed` and `export.completed` (not in 15.2) carry `JobCompletedData`. `actor_kind` on events is part of this contract but is not sent until the v0.3 implementation.
