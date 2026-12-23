# 九、接口 v1

humd 对外只有一套 HTTP + JSON 接口，命令行 `hum`、本机 MCP 服务 `hum mcp`、以后的网页、各接入方的对接件都调这一套，没有走后门的私有接口。接口定义的源头是仓里的 `api/openapi.yaml`（OpenAPI：一种描述 HTTP 接口的标准格式），周六上午三人一起定，之后改要三人都同意。下面是这一节的说明和例子，字段、错误码以 `api/openapi.yaml` 和 `docs/errors.md` 为准；几处起草时没对齐的地方怎么定的，见 `docs/DECISIONS.md`（下文写作「见 Dx」）。

hum 的接口挂在 `/api/v1` 下。接入方想把它挂到自己网关的别的前缀下（比如 `/api/code/v1/*`），在网关上转到 humd 的 `/api/v1/*` 就行，要不要在接入方自己的接口登记处登记是接入方的事（第十五节）。

## 9.1 通用约定

| 事 | 约定 | 为什么 |
|---|---|---|
| 前缀 | 所有接口挂在 `/api/v1` 下；健康检查 `/healthz`、`/readyz` 不带前缀、不要钥匙 | 根路径留给以后的网页和服务端 MCP（`/mcp`） |
| 身份 | 请求头 `Authorization: Bearer hum_…`。钥匙明文是 `hum_` 加 43 个 base64url 字符（32 字节随机数）；服务端只存整串明文的 sha256，不存明文；另有一个和明文无关的钥匙号 `k_<ULID>`（ULID：一种按时间排序的 26 位 ID），日志和操作记录里用它指代钥匙。不缓存，每个请求查一次库，吊销下一个请求就生效（见 D4）。钥匙的种类（人用的长期钥匙、短期会话钥匙、后台程序的长期服务钥匙、构建用钥匙）、范围和怎么签发见第十三节 | 来源（人、会话、模型、工单）只从钥匙里取，请求头里自报的不信；明文里不放钥匙号，日志里打出钥匙号不会泄露明文 |
| 格式 | 请求和返回都是 UTF-8 的 JSON。内容哈希一律写成 `sha256:<64 位十六进制>`；git 提交号是 40 位十六进制；时间一律 RFC 3339、UTC，精确到秒；只有 `GET /audit` 的 `at` 写到微秒，和哈希链里算哈希用的精度一致（D18），客户端拿返回的字段就能自己重算 | 带前缀是为了以后换哈希算法时不歧义 |
| 路径 | 统一命名空间里的绝对路径，以 `/` 开头（比如 `/hum/docs/a.md`）；目录前缀以 `/` 结尾。服务端收到后先转成 Unicode NFC 再处理，返回的是转换后的路径，规则见 10.4。命令行可以接受相对写法（`docs/`），自己补成 `/<当前仓>/docs/`（见 D23） | macOS 文件名是 NFD，不统一会出现「看着一样的两个文件」 |
| 仓 | 仓 = 命名空间里的一个顶层目录 `/<名字>/`，在 `repos` 表里登记。所有写入的路径都必须落在某个登记过的仓下面，否则 400 `INVALID_PATH`（`reason: outside_repo`）。v0.1 只允许一层（见 D2） | git 导入导出按仓做，「一个 git 仓 = 一个顶层目录」最简单 |
| 版本写法 | 凡是收版本的参数（`ref`、`from`、`to`、`base`）v0.1 认这几种：`main`（主线最新）、`main@123456`、`legacy/<仓>` 和 `legacy/<仓>@88`（导入的旧历史线）、`draft/d_01JF…`（草稿最新修订）和 `draft/d_01JF…@r3`、`git:<7～40 位提交号>`（按对照表换成变更集，见第十二节）。`main-green`（绿线：最近一个通过检查的主线版本）、`tag/*`、`release/*` 是以后的写法，v0.1 传了回 400 `INVALID_ARGUMENT`，不悄悄退回主线（见 D3） | 版本号一直往上加，一眼看出新旧；传了不认的名字就报错，免得 agent 以为对着绿线写、其实对着最新主线 |
| 读到的版本 | 凡是按 `main`、`draft/d_…` 这种会动的名字读，响应头都带实际读到的版本：主线是 `X-Hum-Seq: 123456`，草稿是 `X-Hum-Draft-Rev: 3`；返回体里也有 `seq`（和 `draft_rev`）字段。客户端接下来的读用 `main@123456` | 保证一次任务里看到的是同一个版本 |
| 幂等 | 写接口必须带 `Idempotency-Key` 头，重放的响应带 `Idempotent-Replayed: true`；规则和例外见 9.6 | agent 超时重试很常见 |
| 请求号 | 每个响应都带 `X-Request-Id`，错误返回体里的 `request_id` 和它一样，查日志用 | — |
| 客户端版本 | 客户端带 `User-Agent: hum/0.1.0 (…)`；服务端在响应头 `Hum-Server-Version` 回自己的版本 | 出问题时知道是哪一版对哪一版 |

## 9.2 全部接口

路径省略了 `/api/v1` 前缀（健康检查本来就不带）。「要什么权限」指钥匙上要有的操作，取值是 `read`（读）、`write`（写）、`merge`（合入）、`admin`（管理）、`issue`（签发钥匙），这五种 v0.1 就生效；`review`（评审）、`attest`（挂验证证据）、`act_for`（替别人做）先预留（见 D6）。另外还要路径落在钥匙的路径范围里、目录权限也允许（第十三节）。「v0.1」一列：「有」是这个周末做，「后面」是 v0.1 之后（第二十节）。

| 类 | 方法和路径 | 做什么 | 要什么权限 | v0.1 |
|---|---|---|---|---|
| 读 | `GET /refs` | 列出各条线（主线、发布线、旧历史线）和它们的头版本、头哈希、冻结没有 | read | 有（只有 `main` 和 `legacy/<仓>` 线） |
| 读 | `GET /tree` | 列目录。参数 `ref`、`path`（以 `/` 结尾；`/` 列出各仓）、`depth`（默认 1，上限 8）、`cursor`、`limit`。返回名字、类型、内容哈希、大小、权限位。没权限的子目录直接不出现 | read | 有 |
| 读 | `GET /files` | 读单个文件。参数 `ref`、`path`、`lines`（可选，按行区间读，可以多段，比如 `10-40,80-`，见 D17）、`hints`（默认带活跃改动提示）。文本文件内容放 `content`，二进制放 `content_b64`，超过 1 MB 的给 5 分钟有效的下载地址 `download_url` | read | 有 |
| 读 | `POST /files:batchGet` | 批量读：`{ref, files: [{path, lines?}], hints?}`，一次最多 100 个文件（初值）。只读的 POST，不用幂等键。不存在的文件回 `exists: false`；有一个路径在钥匙范围外，整个请求回 `PATH_FORBIDDEN`。v0.2 起隐藏级别读不到的路径也回 `exists: false`（8.3） | read | 有 |
| 读 | `GET /diff` | 两个版本之间某个前缀下每个路径的净改动。参数 `from`（不含）、`to`（含）、`prefix`、`format`（`files` 只列文件 / `unified` 带逐行 diff） | read | 有 |
| 读 | `GET /changesets/{seq}` | 一个变更集的元数据（说明、来源、评审快照）、改了哪些文件、对应的 git 提交号。参数 `ref` 默认 `main`：线名里有斜杠（`legacy/hum`），放进路径要转义，所以放查询参数（见 D16） | read（只列有权限的文件；一个都看不到时 v0.2 起回占位 `{hidden: true, ref, seq, created_at}`，13.4） | 有 |
| 读 | `GET /history` | 某个文件的改动历史，新的在前。参数 `path`、`ref`、`expand`、`cursor`、`limit`。跨过导入快照自动接上旧历史线（第十二节）；每条带会话号和工单号。v0.1 只做主线上的单个文件 | read | 有 |
| 读 | `GET /blame` | 逐行来源：每行最后是哪个变更集、哪个会话、哪张单改的 | read | 后面 |
| 读 | `GET /resolve` | 旧 git 提交号换变更集。参数 `repo`（仓名）、`git`（提交号，至少 7 位，在仓里要唯一） | read | 有 |
| 读 | `GET /active-changes` | 活跃改动提示：给一组路径或前缀（`paths`，逗号分隔，最多 100 个），返回哪些进行中的草稿也在改它们；`exclude_draft` 排除自己的草稿（9.5） | read | 有 |
| 读 | `GET /retention` | 查一个路径的保留策略（6.13）。参数 `path`、`ref`（默认 `main`）。返回：匹配的是哪个仓、哪一条（`pattern`、`keep_versions`、`keep_days`、`export`）、这套规则从第几版起生效（`rule_set_seq`）；最早还能读的版本 `oldest_kept`；被回收过几段、合计几次改动（v0.1 都是 0，v0.2 回收作业打开后是真实数字）。没匹配任何策略时返回 `{"path": …, "keep": "all"}`。命令行 `hum retention show <路径>` | read | 有（回收作业在 v0.2，v0.1 的 `oldest_kept` 就是这个路径的第一版） |
| 读 | `GET /snapshots` | 某前缀最近的快照包（某个版本下这个前缀所有文件打成的一个压缩包）的下载地址，给沙箱和构建用 | read | 后面 |
| 上传 | `POST /drafts/{id}/uploads:check` | 给一组 `{path, sha256, size}`，回每一个要不要上传（`need`）。只读的 POST，不用幂等键；钥匙要对每个路径有写权限。只按这个草稿回答，不跨草稿回答「服务端有没有这份内容」，防止拿哈希去探别人仓里有没有某个文件（见 D12、第十三节）。v0.1 只有一个保密级别，照实回答；以后受限目录永远回「请上传」 | write | 有 |
| 上传 | `PUT /drafts/{id}/uploads/{sha256}` | 上传一份内容到这个草稿的暂存区（流式，100 MB 以内，必须带 `Content-Length`）。服务端边收边算哈希，对不上回 `HASH_MISMATCH`、什么都不留。按内容寻址，不用幂等键，同样内容再传一遍回 200。合入时才变成全局内容；草稿放弃时暂存区一起清掉 | write | 有 |
| 上传 | `POST /blobs/{sha256}:uploadUrl` | 100 MB 以上：签 5 分钟的分片直传地址，直传对象存储的暂存区，传完服务端读回校验 | write | 后面 |
| 草稿 | `POST /drafts` | 开草稿：声明路径范围、基线、标题、工单；可选叠在别的草稿上（最多叠 4 层）。返回里带活跃改动提示 | write | 有（叠草稿周日做） |
| 草稿 | `GET /drafts` | 列草稿，最近有动静的在前。参数 `owner`（不填是自己的）、`state`（不填是没结束的）、`prefix`、`cursor`、`limit` | read | 有 |
| 草稿 | `GET /drafts/{id}` | 草稿详情：状态、修订号、基线、路径范围、改了哪些文件、未解决的冲突个数、`merged_seq`、`merged_unchanged`。草稿主人、对草稿全部路径有 `merge` 的钥匙能看 | read | 有 |
| 草稿 | `GET /drafts/{id}/diff` | 草稿某个修订相对基线（或相对更早的修订）的改动。参数 `rev`、`against`（`base` / `r2`）、`format` | read | 有 |
| 草稿 | `GET /drafts/{id}/conflicts` | 还没解决的冲突，和 `MERGE_CONFLICT` 的 `details` 是同一个对象；没有冲突时列表为空。命令行 `hum conflicts` 用（见 D15） | read | 有 |
| 草稿 | `POST /drafts/{id}/changes` | 往草稿里写一批改动，生成新修订（9.4） | write | 有 |
| 草稿 | `POST /drafts/{id}/scope` | 扩大或缩小声明的路径范围（`add`、`remove`，带 `expected_rev`），会重新查钥匙、重新给提示；不生成新修订。去掉的前缀里还有改过的文件回 `INVALID_ARGUMENT` | write | 有 |
| 草稿 | `POST /drafts/{id}/rebase` | 把基线挪到新版本（命令行叫 `hum sync`；`to` 默认 `main`）：能合的合掉；合不上的记成冲突，新修订照样写下、草稿变成「有冲突」，返回 409 `MERGE_CONFLICT` | write | 有 |
| 草稿 | `POST /drafts/{id}/resolve` | 解决冲突：每个路径选一种方式，`draft`（用草稿自己的）/ `target`（用要合进去的那一边的，等于放弃草稿在这个路径上的改动）/ `content`（直接给解好的内容）。生成一个新修订；冲突都解完草稿回到「打开」（见 D9） | write | 有 |
| 草稿 | `POST /drafts/{id}/merge` | 合入（命令行叫 `hum submit`）：带上要合的修订号；规则满足就直接合（第七节的合入算法）。钥匙没有 `merge` 回 403 `MERGE_NOT_ALLOWED`，草稿不变（见 D11） | merge | 有 |
| 草稿 | `POST /drafts/{id}/abandon` | 放弃草稿（30 天内能恢复） | write（只能放弃自己的；`admin` 可以放弃别人的） | 有 |
| 草稿 | `POST /drafts/{id}/restore` | 恢复被放弃或过期的草稿（关闭后 30 天内）。基线不变，冲突到合入或同步时再出来 | write | 有 |
| 草稿 | `POST /drafts/{id}/fork` | 从这个草稿的某个修订派生一个平行草稿（想试两种做法时用） | write | 后面 |
| 草稿 | `POST /drafts/{id}/children` | 开子草稿：子草稿合入时合进父草稿，不进主线 | write | 后面 |
| 草稿 | `POST /drafts/{id}/fold` | 把子草稿收回父草稿 | write | 后面 |
| 草稿 | `POST /drafts/{draft_id}/attestations` | 提交 `rev`、`check`、`status`、`watch`，`watch` 全部在同一个仓里。服务端取该修订的基线。修订不存在返回 404 `NOT_FOUND`，草稿已关闭返回 409 `DRAFT_CLOSED` | attest，覆盖全部 `watch` | v0.2（[D44](../DECISIONS.md#d44-绿线与验证证据v02)） |
| 草稿 | `GET /drafts/{draft_id}/attestations` | 查当前修订的证据。可用 `rev` 指定修订，或用 `all=true` 查全部修订。每条结果带 `current` | read，能读该草稿 | v0.2 |
| 主线 | `POST /attestations` | 提交 `version`、`check`、`status`、`watch`，`watch` 全部在同一个仓里。`version` 只接受 `main@N`，传 `main` 返回 400 `INVALID_ARGUMENT`，N 超过主线头返回 404 `NOT_FOUND` | attest，覆盖全部 `watch` | v0.2 |
| 主线 | `GET /attestations?version=main@N` | 查指定版本的证据，可按 `check` 过滤。两种证据查询都按时间从新到旧返回 | read，只列能读全 `watch` 的记录 | v0.2 |
| 读 | `GET /pointers` | 每个仓一条：`main-green` 指向的版本、推进者、推进时间和所用的证据编号。仓的绿线首次推进前不列出。可用 `repo` 只查一个仓 | read | v0.2 |
| 直接写 | `POST /commit` | 后台程序一次请求完成写入：建临时草稿 → 写入 → 按规则自动放行 → 合入 | write + merge，且规则允许免评审 | 后面 |
| 直接写 | `POST /revert` | 给指定变更集生成回滚草稿 | write | 后面 |
| 评审 | `POST /drafts/{id}/approvals` | 批准或要求修改，绑定修订号和当时那些文件的内容哈希 | review | 后面 |
| 评审 | `GET /drafts/{id}/review-status` | 还差谁批、哪些文件规则自动放行、缺哪些验证证据 | read | 后面 |
| 管理 | `POST /repos` | 建仓（仓 = 命名空间里的一个顶层目录，带合并方式、权限这些配置，见第五节和 D2）。建仓不建目录，第一次合入文件时才出现；重名回 409 `ALREADY_EXISTS`。v0.2 加可选字段 `export_max_level`：这个仓导出到 git 时允许的最高级别（第二十二节、D43） | admin | 有 |
| 管理 | `GET /repos` | 列出钥匙能读的仓 | read | 有 |
| 管理 | `GET /whoami` | 当前这把钥匙的信息（不带明文）；`hum key show` 不带钥匙号时用 | 不要额外权限 | 有 |
| 管理 | `POST /keys` | 签发钥匙：路径要被自己的路径覆盖、操作是自己操作的子集、过期不晚于自己。明文只在这次返回里出现一次。会话钥匙要带 `agent_session` 和 `expires_in`（建议最长 12 小时）。第一把管理员钥匙不走接口，在服务器上跑 `humd bootstrap` 打出（见 D7）。v0.2 加 `max_level`：不高于自己的，带 `admin` 的可以签到配置里最高的一档；`labels` 要是自己 labels 的子集，带 `admin` 的除外（13.3、D43） | issue | 有 |
| 管理 | `GET /keys` | 列出自己签的钥匙（`admin` 看全部），从不带明文 | issue | 有 |
| 管理 | `GET /keys/{id}` | 看一把钥匙（不带明文）。钥匙自己、签发链上的人、`admin` 能看 | 不要额外权限 | 有 |
| 管理 | `DELETE /keys/{id}` | 吊销这把钥匙和它签出的所有钥匙，下一个请求就生效。签发链上的人、`admin` 能吊销 | issue | 有 |
| 管理 | `POST /keys/{id}/resume` | 解除这把钥匙所在会话的写入暂停（9.8）：暂停记在会话（`principal` + `agent_session`）上，解除后这个会话的所有钥匙都能写；钥匙已过期、已吊销也照样解除。要幂等键，没有请求体，返回这把钥匙（`writes_paused_at` 变成 `null`）。签发链上的人、`admin` 能调，和吊销同一套判法（看不到的钥匙回 404）；钥匙自己、同一个会话的钥匙不能给自己解除（403 `OP_FORBIDDEN`）。没在暂停的钥匙回 200、原样返回，操作记录记一条 `unchanged`，不发事件。`Key` 从 v0.2 起带 `writes_paused_at`、`writes_paused_reason`，`GET /keys/{id}`、`GET /keys` 都看得到。命令行 `hum key resume <钥匙>`（D47） | issue | v0.2 |
| 管理 | `POST /imports`、`GET /imports/{id}` | 从一个 git 仓导入全部历史（后台任务），查进度和校验结果。服务端自己去拉，只收它访问得到的地址（https 或服务器上的路径），拉取凭据放部署配置、不从接口传（见 D22） | admin | 有 |
| 管理 | `POST /exports`、`GET /exports/{id}` | 把某个仓的主线确定性地导出成 git 提交并推到指定远端（后台任务），查进度。推送凭据同样放部署配置 | admin | 有 |
| 管理 | `GET /mounts` | 各挂载（命名空间前缀 ↔ 外部 git 仓）的模式：影子 / 主 / 冻结，导出落后多少 | admin | 后面 |
| 管理 | `POST /refs/{name}:freeze`、`:unfreeze` | 冻结、解冻一条线（切换窗口、事故） | admin | 后面 |
| 管理 | `GET /audit` | 按编号往后翻操作记录（参数 `after`、`principal`、`action`、`limit`） | admin | 有 |
| 管理 | `POST /audit:verify` | 从头重算操作记录的哈希链和各条线的变更集链，报出第一条对不上的。只读的 POST，不用幂等键 | admin | 有 |
| 管理 | `POST /admin/purge` | 彻底删除某份内容（第十三节） | admin | 后面 |
| 管理 | `GET /admin/retention` | 一个仓的回收作业状态（参数 `repo`）：部署打开了没有（`enabled`）、暂停到什么时候、有没有因为某个仓暂停而整体停删内容（`reclaim_held`）、队列里多少路径、回收了多少段和多少次改动、等宽限期的待删量（待删量是所有仓合计，按仓分不出来）。钥匙的 paths 要盖住整个仓前缀 `/<仓>/`，否则 403 `PATH_FORBIDDEN`。命令行 `hum retention status <仓>`（6.13，D42） | admin | v0.2 |
| 管理 | `POST /admin/retention:hold`、`:release` | 暂停、恢复一个仓的回收（`{repo, until, reason}`、`{repo}`，要幂等键）。`until` 必须晚于现在，否则 400 `INVALID_ARGUMENT`。hold 返回时这个仓没有在途批次，之后这个仓不再回收；只要有一个仓在暂停，整个部署都不删对象（只推迟，不丢数据）。钥匙的 paths 要盖住整个仓前缀 `/<仓>/`，否则 403 `PATH_FORBIDDEN`。命令行 `hum retention hold <仓> --until … --reason …`、`hum retention release <仓>` | admin | v0.2 |
| 读 | `GET /levels` | 这个部署的保密级别：每档的编号、名字、是否隐藏，以及路径和新钥匙的默认级别。其它接口里级别都是整数，名字从这里查（13.4） | read | v0.2 |
| 管理 | `GET /admin/reclassifications` | 级别变更后的补存作业和进度。参数 `prefix`、`state`、`cursor`、`limit`（13.4） | admin | v0.2 |
| 健康 | `GET /healthz`、`GET /readyz` | 活着没有；PG 和对象存储连得上没有 | 不要钥匙 | 有 |
| 订阅 | `GET /events` | 按编号拉事件（`after`），长轮询（`wait` 最长 60 秒）；可按类型、前缀过滤（第十五节） | read（只给有权限路径上的事件） | 有 |
| 订阅 | `POST /webhooks`、`GET /webhooks`、`DELETE /webhooks/{id}` | 注册、列出、删除推送地址；推送带签名（签名密钥只在注册时返回一次），失败会重试 | admin | 有 |

## 9.3 读的例子

### 按行区间读一个文件

agent 往往只要看一个函数，没必要把几千行的文件整份拿回来。按行区间读在服务端切好再返回，很便宜。

```
GET /api/v1/files?ref=main&path=/hum/internal/merge/diff3.go&lines=10-40
Authorization: Bearer hum_…

200 OK
X-Hum-Seq: 1236
{
  "ref": "main",
  "seq": 1236,
  "draft_rev": null,
  "path": "/hum/internal/merge/diff3.go",
  "exists": true,
  "blob": "sha256:9f2c...e1",
  "mode": "file",
  "size": 6120,
  "is_text": true,
  "total_lines": 212,
  "ranges": [
    { "from": 10, "to": 40, "text": "func Merge3(base, ours, theirs []byte) (Result, error) {\n..." }
  ],
  "active_changes": [
    { "path": "/hum/internal/merge/diff3.go", "draft_id": "d_01JFQ8...",
      "owner": "user:peer1", "agent_session": "s_9c...", "ticket": "hum#40",
      "title": "append-only strategy", "rev": 2, "state": "open", "how": "modified",
      "last_active_at": "2026-12-19T09:12:03Z", "expires_at": "2026-12-19T11:12:03Z" }
  ]
}
```

| 情况 | 返回 |
|---|---|
| 不带 `lines` | 整份内容：文本放 `content`，二进制放 `content_b64`；超过 1 MB 的都不带内容，改带 `download_url`（5 分钟有效） |
| 带 `lines` | 返回 `ranges`，每段带实际的起止行；可以多段（`10-40,80-`，`80-` 表示到文件末尾）。`blob` 永远是整个文件的哈希，可以直接当后面写入的 `base_blob` 用（见 D17） |
| `lines` 超出文件行数 | 截到最后一行，`to` 回实际的，`truncated: true`；起始行超出就回空内容，不报错 |
| 二进制文件带 `lines` | 422 `NOT_TEXT` |
| 行怎么数 | 按 `\n` 分行，从 1 数起；`\r\n` 的 `\r` 留在行尾不去掉（内容按字节原样存） |
| 没权限 | 钥匙路径范围盖不住：一律 403 `PATH_FORBIDDEN`，写清缺哪条权限。盖住了但级别或 agent 条件不过：隐藏的档（默认是受限）回 404，和不存在一样，不带 `details`；其它档回 403，只有级别不够时 `details` 带 `need_level`、`path_level`，agent 条件不过不带（第 8.3 节、第十三节，D43） |
| 要读的版本已被保留策略回收 | 410 `VERSION_PRUNED`，`details` 里带最早还能读的版本（8.6；码先定，回收作业 v0.2 才有） |

内容只能通过「路径 + 版本」拿，没有「按哈希直接下载」的接口：谁都能按哈希取，就等于绕过了目录权限。服务端先确认你对这个路径有读权限、这个路径在这个版本确实是这个哈希，再给内容或签下载地址。客户端本机缓存里已经有这个哈希的，拿到目录清单就够了，不用再下载（第八节）。

### 列目录

```
GET /api/v1/tree?ref=main@1236&path=/hum/internal/&depth=1&limit=200

200 OK
{
  "ref": "main", "seq": 1236, "path": "/hum/internal/",
  "entries": [
    { "name": "api",   "type": "dir" },
    { "name": "core",  "type": "dir" },
    { "name": "merge", "type": "dir" },
    { "name": "doc.go", "type": "file", "mode": "file",
      "blob": "sha256:41ab...07", "size": 312 }
  ],
  "next_cursor": null
}
```

排序按名字的 UTF-8 字节序。`depth` 大于 1 时目录项带 `children`；`depth` 上限初值 8，防止一次把整个仓列出来（估算：初值，按实测调）。游标里记着版本号，翻第二页读的还是第一页那个版本。

## 9.4 写的例子

### 开草稿

```
POST /api/v1/drafts
Idempotency-Key: sess-7f3a:turn-4:1
{
  "title": "diff3: keep trailing newline",
  "paths": ["/hum/internal/merge/"],
  "base": "main",
  "stacked_on": null,
  "ticket": "hum#42"
}

201 Created
{
  "draft_id": "d_01JFR2K9Q8...",
  "state": "open",
  "rev": 0,
  "base": { "ref": "main", "seq": 1234, "requested": "main",
            "stacked_on": null, "stacked_on_rev": null },
  "paths": ["/hum/internal/merge/"],
  "expires_at": "2027-01-02T10:00:00Z",
  "active_changes": [
    { "path": "/hum/internal/merge/diff3.go", "draft_id": "d_01JFQ8...",
      "owner": "user:peer1", "agent_session": "s_9c...", "ticket": "hum#40",
      "title": "append-only strategy", "rev": 2, "state": "open", "how": "modified",
      "last_active_at": "2026-12-19T09:12:03Z", "expires_at": "2026-12-19T11:12:03Z" }
  ]
}
```

- `paths` 是这个草稿打算改的路径范围（学 Lit 的「先声明意图」），文件或以 `/` 结尾的目录前缀，不支持通配符，最多 200 个。开的时候就对着钥匙查一遍权限，范围外的路径直接 403，不用等写到一半才发现；也靠它算活跃改动提示。之后往范围外写回 422 `OUT_OF_DRAFT_SCOPE`，要扩范围就再开草稿或用 `hum draft scope --add`（对应 `POST /drafts/{id}/scope`，会重新查权限、重新给提示）。
- `base` 不填时用主线最新版，`base.requested` 记着客户端要的是什么（没传就是 `main`），`base.seq` 是实际用的版本号。v0.1 没有检查结果，也就没有绿线，传 `main-green` 回 400 `INVALID_ARGUMENT`；v0.2 已定默认仍是主线最新版，绿线要显式传 `main-green` 或 `main-green/<仓>`（见 D3、D44、第二十三节）。
- `stacked_on` 填另一个草稿号就是叠草稿：基线跟着那个草稿的最新修订走（这时 `base` 不看），那个草稿没合入之前这个草稿不能合入（第七节）。最多叠 4 层。
- `ticket` 只在钥匙上没带工单号时才用；来源以钥匙为准。
- 草稿 14 天没有动静就过期（`expires_at`），过期或放弃后 30 天内能恢复。

### 往草稿里写

```
POST /api/v1/drafts/d_01JFR2K9Q8.../changes
Idempotency-Key: sess-7f3a:turn-4:2
{
  "expected_rev": 0,
  "message": "keep trailing newline in Merge3",
  "changes": [
    { "path": "/hum/internal/merge/diff3.go", "op": "modify",
      "base_blob": "sha256:9f2c...e1", "new_blob": "sha256:c07d...5a", "mode": "file" },
    { "path": "/hum/internal/merge/diff3_test.go", "op": "add",
      "content_b64": "cGFja2FnZSBtZXJnZQo...", "mode": "file" },
    { "path": "/hum/internal/merge/old.go", "op": "delete",
      "base_blob": "sha256:77e0...3b" }
  ]
}

200 OK
{
  "draft_id": "d_01JFR2K9Q8...",
  "rev": 1,
  "state": "open",
  "base_seq": 1234,
  "changed": [
    { "path": "/hum/internal/merge/diff3.go",      "op": "modify", "rev": 1,
      "base_blob": "sha256:9f2c...e1", "new_blob": "sha256:c07d...5a", "mode": "file" },
    { "path": "/hum/internal/merge/diff3_test.go", "op": "add",    "rev": 1,
      "base_blob": null, "new_blob": "sha256:5b19...c2", "mode": "file" },
    { "path": "/hum/internal/merge/old.go",        "op": "delete", "rev": 1,
      "base_blob": "sha256:77e0...3b", "new_blob": null }
  ],
  "auto_merged": [],
  "active_changes": []
}
```

| 字段 | 说明 |
|---|---|
| `expected_rev` | 我以为草稿现在是第几个修订。不是最新的 → 412 `REV_MISMATCH`，防两个进程同时往一个草稿里写 |
| `op` | `add` / `modify` / `delete` / `chmod`（只改权限位）。改名 = 删旧路径 + 用 `copy_from` 加新路径，v0.1 不单独做改名操作；改名识别由后台作业事后做 |
| `base_blob` | 这个路径在草稿当前视图里的内容（草稿里改过就看草稿，没改过就看草稿的基线版本）。`modify`、`delete`、`chmod` 必须带，`add` 不带；对不上 → 409 `BASE_MISMATCH`，`details` 里有每个路径的 `expected` 和 `actual`。这一条保证 agent 不会覆盖它没看过的内容 |
| `content_b64` / `new_blob` / `copy_from` | `add`、`modify` 三选一给新内容（见 D13）：1 MB 以内可以直接带内容（base64）；更大的先 `PUT /drafts/{id}/uploads/{sha256}` 传进这个草稿的暂存区再引用哈希，引用了没传到这个草稿的 → 422 `BLOB_MISSING`；`copy_from` 是从某个版本的某个文件拷（`{path, version}`） |
| `mode` | `file` / `exec` / `symlink`（内容是指向的目标）/ `gitlink`（外部子模块，内容是对方的提交号，见第十二节） |
| `resolve` | 填 `true` 表示这次写入顺便解决这个文件上没解决的冲突（等于 `take: content`） |
| `message` | 这次修订的说明，可选 |

一次最多 1000 个改动（初值）。服务端检查顺序（任何一步不过就整批拒，不会只写进一半）：钥匙的路径范围 → 草稿主人和草稿状态 → 草稿声明的范围 → 路径规则（10.4）→ 叠在下面的草稿是否已跟上 → `expected_rev` → 每个路径的 `base_blob` → 这些文件上有没有没解决的冲突（有就回 409 `CONFLICT_UNRESOLVED`，除非这条改动带 `resolve: true`）→ 内容是否已上传。都过了才写一个新修订、修订号加 1、记下幂等结果。以后有了评审，以前的批准里涉及这次改了的文件的那部分会作废（第十四节）；v0.1 没有评审。

### 合入（`hum submit`）

```
POST /api/v1/drafts/d_01JFR2K9Q8.../merge
Idempotency-Key: sess-7f3a:turn-5:1
{ "rev": 1 }

200 OK
{
  "merged": true,
  "unchanged": false,
  "ref": "main",
  "seq": 1237,
  "changeset_hash": "sha256:e3b1...9d",
  "auto_merged": [
    { "path": "/hum/internal/merge/diff3.go", "with": "main@1235", "with_seq": 1235, "strategy": "text" }
  ],
  "dropped": [],
  "attempts": 1
}
```

- `rev` 必须等于草稿当前的修订号。
- `auto_merged` 列出合入时和主线上别人的改动自动三方合并过的文件，评审和事后追查都能看到「这是自动合的」。`dropped` 列出两边已经是同样内容、从这次改动里去掉的路径。`attempts` 是比较并交换（先比对主线头还是不是我以为的那个版本，是才写入）跑了几次：第七节的算法在事务外先把每个文件合好，再对主线头做一次比较并交换；抢输了只重新判断这期间被别人改过的文件，最多 5 次（初值），用完回 409 `REF_MOVED`，客户端带同一个幂等键再试（见 D24）。
- **内容没变**：草稿里每个文件都已经和主线当前版本一样时，不建变更集、主线版本号不加，照样回 200，`unchanged: true`、`seq` 是当前主线版本号、`changeset_hash` 是 `null`、`dropped` 列出全部路径。`unchanged` 字段一直都有（平时是 `false`），客户端不用判断字段在不在。草稿关成「已合入」，`GET /drafts/{id}` 里 `merged_unchanged: true`；操作记录照记一条，结果是「无改动」（`unchanged`）；不发 `changeset.merged` 事件，只发 `draft.state_changed`（带 `unchanged: true`）；幂等照存（7.14，见 D29）。只改权限位算改动，照常出版本。
- 钥匙没有 `merge` → 403 `MERGE_NOT_ALLOWED`，草稿状态不变，有 `merge` 的人用同一个接口合（v0.1 还不会把草稿转成「待评审」，见 D11）。
- 草稿改了仓里 `.hum/merge.yaml` 的 `retention:` 段（保留策略）：合入时比较草稿里和主线上这一段编译后的结果，不一样就要求钥匙有 `admin`，没有回 403 `OP_FORBIDDEN`（`need: admin`）。这是 v0.1 没有评审时「这一段只认人批」的替代（6.13，见 D30）。`.hum/merge.yaml` 写错了（保留策略两个数都没写、数字小于 1、路径模式写错等）回 400 `INVALID_ARGUMENT`，`details` 指到哪个文件哪一行（见 D27）。

### 合不上：结构化冲突

```
409 Conflict
{
  "error": {
    "code": "MERGE_CONFLICT",
    "message": "1 path could not be merged into main@1238",
    "next": [
      "hum conflicts d_01JFR2K9Q8...",
      "hum sync d_01JFR2K9Q8...",
      "hum resolve d_01JFR2K9Q8... /hum/internal/merge/diff3.go --take draft|target|file"
    ],
    "details": {
      "draft_id": "d_01JFR2K9Q8...",
      "rev": 1,
      "base_seq": 1234,
      "against": "main@1238",
      "conflicts": [
        {
          "path": "/hum/internal/merge/diff3.go",
          "kind": "both_modified",
          "strategy": "text",
          "base":   "sha256:9f2c...e1",
          "target": "sha256:a4e8...10",
          "draft":  "sha256:c07d...5a",
          "target_changes": [
            { "seq": 1238, "author": "user:peer1", "agent_session": "s_9c...",
              "draft_id": "d_01JFQ8...", "ticket": "hum#40" }
          ],
          "hunks": [
            { "base_lines":   { "from": 31, "to": 33 },
              "target_lines": { "from": 31, "to": 32 },
              "draft_lines":  { "from": 31, "to": 34 },
              "base": "...", "target": "...", "draft": "...", "truncated": false }
          ],
          "resolve": ["draft", "target", "content"]
        }
      ]
    },
    "request_id": "req_01JFR3...",
    "retryable": false
  }
}
```

冲突的三方一律叫 `base`（共同祖先）、`target`（要合进去的那一边，通常是主线）、`draft`（草稿自己），不用 ours / theirs：这两个词在 git 里 rebase 和 merge 时意思是反的，agent 和人都常搞错；hum 里永远是草稿往线上合，这三个名字不会有歧义（见 D9）。`target_changes` 写清对面那一边是谁、哪个会话、哪张单改的。`hunks` 里每段文字太长时不带全文、`truncated: true`，按行区间去读。

冲突的种类：`both_modified`（两边都改了同一处、合不上）、`modify_delete`（一边改一边删，不自动选）、`add_add`（两边各自新建了同一个路径、内容不同）、`binary`（二进制文件两边都改了）、`mode`（权限位两边改得不一样）、`case_collision`（只差大小写）、`file_dir`（同一路径一边是文件一边是目录）、`regenerate`（预留：按路径配了「重新生成」的文件，比如锁文件，不合、退回重新生成）、`stack_parent_gone`（叠在下面的草稿被放弃了）。agent 照着 `hunks` 改了再写（带 `resolve: true`），或者调 `POST /drafts/{id}/resolve` 选一种方式，再重新合入。`GET /drafts/{id}/conflicts` 和事件 `draft.conflict` 里也是这同一个对象。

## 9.5 活跃改动提示

平台知道每个进行中的草稿在改什么，所以不必等合入才撞上：读文件、开草稿、扩草稿范围时，顺带告诉你「这几个文件别的草稿也在改」。**只提示，不拦人**：Lit 用的是硬锁（文件「租约」），agent 中途挂了锁就卡住别人；hum 只借它「提示带过期时间」这一点。

```
GET /api/v1/active-changes?paths=/hum/internal/merge/,/hum/docs/merge.md

200 OK
{
  "items": [
    { "path": "/hum/internal/merge/diff3.go", "draft_id": "d_01JFQ8...",
      "owner": "user:peer1", "agent_session": "s_9c...", "ticket": "hum#40",
      "title": "append-only strategy", "rev": 2, "state": "open", "how": "modified",
      "last_active_at": "2026-12-19T09:12:03Z", "expires_at": "2026-12-19T11:12:03Z" },
    { "path": "/hum/docs/merge.md", "draft_id": "d_01JFQC...",
      "owner": "user:peer2", "agent_session": null, "ticket": null,
      "title": "merge docs", "rev": 0, "state": "open", "how": "declared",
      "scope": "/hum/docs/",
      "last_active_at": "2026-12-19T10:01:40Z", "expires_at": "2026-12-19T12:01:40Z" }
  ]
}
```

| 规则 | 说明 |
|---|---|
| 粒度 | 先做到文件级。每条带 `how`：`modified` 是对方草稿已经改了这个文件；`declared` 是对方只声明了包含它的路径（打算改、还没写），这时 `scope` 写着对方声明的那个前缀（见 D14）。行级要每次写入时算 diff，以后看值不值 |
| 过期 | 每条提示带 `expires_at` = 那个草稿最后一次动静（`last_active_at`）+ 提示有效期（初值 2 小时，见 7.9）。过期的不再出现，草稿本身不受影响，接着写又会出现 |
| 算哪些草稿 | 状态是打开、评审中、可合入、有冲突的，并且在提示有效期内有过动静 |
| 不出现的 | 自己这个草稿（`exclude_draft`；开草稿、扩范围时自动排除）；已合入、已放弃、已过期的草稿；你没有读权限的路径（不暴露别人在改受限目录） |
| 怎么用 | agent 看到提示可以先等对方合入再开工、改成叠在对方草稿上、或者直接改别的文件；人可以按 `owner`、`ticket` 去找对方商量 |

## 9.6 幂等

「幂等」指同一个请求重发多少次，效果都和发一次一样。

1. 写接口必须带 `Idempotency-Key` 头（最长 200 个字符）。不带 → 400 `IDEM_KEY_REQUIRED`；超过 200 个字符 → 400 `INVALID_ARGUMENT`，两种都不占用幂等键。`hum` 命令行和 `hum mcp` 自动生成：有会话时是 `<会话>:<轮次>:<第几次写>`，没有会话时是一个 ULID；重试时用同一个键。不用带的只有两类：只读的 POST（`POST /files:batchGet`、`POST /drafts/{id}/uploads:check`、`POST /audit:verify`），和按内容寻址的上传 `PUT /drafts/{id}/uploads/{sha256}`（同样内容再传一遍本来就只回 200）。
2. 幂等记录的范围 = sha256(钥匙背后的人或程序 ‖ 方法 ‖ 路由 ‖ `Idempotency-Key`)，另存请求体的 sha256。这样同一个键用在不同接口上不会互相撞，不同的人用了同一个键也互不影响（见 D21）。
3. 同一个键、同样的请求体 → 直接返回当时的结果（状态码和返回体都一样），响应头带 `Idempotent-Replayed: true`，不再执行一遍；同一个键、请求体不一样 → 422 `IDEM_KEY_REUSED`（这是客户端的 bug）。
   - **例外：响应里带明文的两个创建接口**（`POST /keys` 的钥匙明文、`POST /webhooks` 的签名密钥）。明文只在第一次的响应里给，幂等记录里存的是去掉明文的结果，`idempotency_keys` 里永远没有能用的密钥（D4、D38 照样成立）。所以第一次已经成功、同一个键同样的请求体再来，不回当时的 201，回 409 `SECRET_NOT_REPLAYABLE`，`details` 是第一次建出来的那一个（`{key_id}` 或 `{webhook_id}`），响应头照样带 `Idempotent-Replayed: true`；调用方吊销那把钥匙（或删掉那个推送地址）再重新建。照样不会建出第二个。第一次没成功（比如 403）存的是错误本身，重放还是逐字节一样（见 D40）。
4. 同一个键的第一次请求还在处理中，第二次到了 → 立刻回 409 `IDEM_IN_PROGRESS`，带 `Retry-After`；客户端等这么多秒后带同一个键再发。不挂住连接等第一次做完：挂着占连接，还让客户端分不清是不是真的服务不可用（见 D5）。
5. 谁来写：接口层收到写请求先占一行（状态「处理中」，租约 60 秒）；核心层在业务的同一个数据库事务里写最终结果（提交事务前把结果编码成响应存进去）。结果和业务数据同一事务落库，进程在两者之间崩掉也不会出现「改了但没记」或「记了但没改」（见 D21）。
6. 保留期：一律 14 天（`idempotency_keys.expires_at` = 创建时间 + 14 天，代码常量 `core.IdempotencyTTL`，见 D1）。过期以后重发也不会多生效，真正的第二道保险是状态检查：往草稿里写带 `expected_rev` 和 `base_blob`，合入带 `rev`；14 天后草稿要么已合入（重发得到 409 `DRAFT_CLOSED`，`details` 里有 `merged_seq`），要么已过期。

## 9.7 错误码

**写法定成全大写加下划线**（比如 `MERGE_CONFLICT`），HTTP 状态码就是响应本身的状态，不在返回体里重复。理由：在 JSON 和日志里一眼能和字段名（全小写）分开、好搜；Lit 也这么写（见 D5）。

所有错误返回体都是同一个样子：

```
{
  "error": {
    "code": "PATH_FORBIDDEN",
    "message": "key k_01JFR3ZB8W... cannot write /hum/cmd/humd/main.go",
    "next": ["hum key show"],
    "details": { "path": "/hum/cmd/humd/main.go", "need": "write",
                 "key_id": "k_01JFR3ZB8W...", "key_paths": ["/hum/docs/"] },
    "request_id": "req_01JFR3...",
    "retryable": false
  }
}
```

| 字段 | 一定有吗 | 说明 |
|---|---|---|
| `code` | 有 | 错误码，发出去以后意思永远不改 |
| `message` | 有 | 给人看的英文说明，会改，程序不要解析它 |
| `next` | 有 | 能照抄的下一步命令（学 Lit：报错带固定错误码，再附「建议怎么办」），尖括号里的占位由服务端填成真值。agent 读到错误先看这一栏 |
| `details` | 有 | 每个码自己的结构化信息，没有就是 `{}`；各码的形状见下表和 `api/openapi.yaml` |
| `request_id` | 附加 | 和响应头 `X-Request-Id` 一样，报问题时带上 |
| `retryable` | 附加 | `true` 表示原样重发（带同一个幂等键）是安全的 |

下表是全部错误码（32 个 v0.1 会返回的、2 个 v0.2 才返回的、7 个预留的），和 `docs/errors.md`、`internal/apierr` 是同一份。「退出码」是命令行 `hum` 遇到这个码时的退出码（9.10）。第 7.12 节早先用过的几个名字和这里的对照，见 `docs/errors.md` 第七节。

| HTTP | 错误码 | 什么时候出 | 下一步命令（`next`） | 退出码 | v0.1 |
|---|---|---|---|---|---|
| 400 | `INVALID_ARGUMENT` | 参数缺了、格式不对、取值不认（比如 v0.1 不认的版本名 `main-green`）；合入的草稿里 `.hum/merge.yaml` 写错了（`details` 是 `file`、`line`、`field`、`reason`） | `hum <命令> --help` | 2 | 有 |
| 400 | `INVALID_PATH` | 路径不合规：有 `..`、`.` 段、空段、控制字符、反斜杠，超长（整条 4,096 字节 / 每段 255 字节），落在保留路径（`.git/`、`.hum/local/`），不是绝对路径，或者不在任何仓下面。`details` 是 `path`、`reason` | `hum help paths`（路径规则见 10.4） | 2 | 有 |
| 400 | `IDEM_KEY_REQUIRED` | 写接口没带 `Idempotency-Key` | 用 `hum` 命令行跑（会自动带） | 2 | 有 |
| 401 | `UNAUTHENTICATED` | 没带钥匙、钥匙不对，或已被吊销 | `export HUM_KEY=<钥匙>`；`hum auth set --key-file <文件>` | 3 | 有 |
| 401 | `KEY_EXPIRED` | 钥匙过期（会话钥匙最常见）。`details` 是 `key_id`、`expired_at` | 让发钥匙的人重签：`hum key create --paths <前缀> --ops <操作>`；会话钥匙由对接件重签 | 3 | 有 |
| 403 | `PATH_FORBIDDEN` | 路径不在钥匙的路径范围里，或目录权限不给。`details` 是 `path`、`need`、`key_id`、`key_paths` | `hum key show` 看范围；找有权限的人签一把范围更大的 | 3 | 有 |
| 403 | `OP_FORBIDDEN` | 钥匙没有这个操作（比如只读钥匙去写、普通钥匙去签发钥匙）；草稿改了保留策略那一段，合入的钥匙没有 `admin`（见 D30）。`details` 带 `need`、`key_ops` | `hum key show` | 3 | 有 |
| 403 | `MERGE_NOT_ALLOWED` | 钥匙有 `write` 没有 `merge`，却去合入（签发时 `--can-merge=false`）。草稿状态不变 | 把草稿号交给有合入权限的人：`hum submit <草稿> --rev <修订>` | 3 | 有 |
| 404 | `NOT_FOUND` | 路径、版本、草稿、变更集、钥匙、后台任务、仓不存在；钥匙路径范围盖住、但隐藏级别（默认是受限）读不到的也回这个，不暴露存不存在 | `hum ls <上级目录>`；`hum draft list` | 5 | 有 |
| 409 | `ALREADY_EXISTS` | 建仓重名；仓已经导入过 | `hum repo list` | 5 | 有 |
| 409 | `BASE_MISMATCH` | 写入时某个文件的 `base_blob` 和草稿当前视图对不上（有人先改了，或者你手里是旧内容）。`details` 带每个路径的 `expected` 和 `actual` | `hum cat <路径> --ref draft/<草稿>` 重新读；`hum sync <草稿>` | 4 | 有 |
| 409 | `BASE_TOO_OLD` | 草稿基线落后主线太多（门槛按版本数或天数配）：落后太多时三方合并慢、评审看的内容也已过时。v0.1 码先定义、默认不开（门槛 = 不限，见 D10）。读到按「只保留最近几版」回收掉的旧版本不回这个，回 410 `VERSION_PRUNED` | `hum sync <草稿>`，再 `hum submit <草稿>` | 4 | 有（默认关） |
| 409 | `MERGE_CONFLICT` | 合入或同步时有文件三方合并合不上。`details` 是结构化冲突（9.4） | `hum conflicts <草稿>`；`hum sync <草稿>`；`hum resolve <草稿> <路径> --take draft\|target\|file` | 4 | 有 |
| 409 | `CONFLICT_UNRESOLVED` | 草稿里还有没解决的冲突，又去写同一个文件（没带 `resolve: true`）或去合入。`details` 是 `paths` | `hum conflicts <草稿>`；`hum resolve …` | 4 | 有 |
| 409 | `CASE_COLLISION` | 写入或合入后同一目录会有只差大小写的两个名字（比如 `Foo.ts` 和 `foo.ts`）。用 Unicode 大小写折叠判，不用 PG 的 `lower()`（它只管 ASCII）。`details` 是 `path`、`other_path` | `hum conflicts <草稿>`；`hum resolve <草稿> <路径> --take target`，或 `hum mv` 改名其中一个 | 4 | 有 |
| 409 | `FILE_DIR_CONFLICT` | 同一路径一边是文件、一边是目录（一个加了 `bar`，一个加了 `bar/baz.ts`）。`details` 是 `path`、`other_path` | 同上 | 4 | 有 |
| 409 | `REF_MOVED` | 合入时比较并交换重试 5 次（初值）都被别人抢先（主线非常忙）。`details` 是 `ref`、`attempts`、`head_seq` | 原命令再跑一次（幂等键不变）：`hum submit <草稿>` | 6 | 有 |
| 409 | `DRAFT_CLOSED` | 草稿已合入、已放弃或已过期，不能再写、再合。`details` 是 `state`、`merged_seq`、`unchanged`、`restore_until` | `hum draft show <草稿>`；关闭 30 天内可 `hum draft restore <草稿>`；或 `hum draft new …` | 5 | 有 |
| 409 | `STACK_NOT_READY` | 叠在下面的草稿还没合入，上面这个不能合入；或者下面的有更新，上面的还没跟上 | `hum draft show <下面的草稿>`；先合下面那个：`hum submit <下面的草稿>` | 7 | 有 |
| 409 | `IDEM_IN_PROGRESS` | 同一个幂等键的上一个请求还在处理，响应头带 `Retry-After`（9.6） | 等 `Retry-After` 秒后原样重发 | 6 | 有 |
| 409 | `SECRET_NOT_REPLAYABLE` | 建钥匙或建推送地址的请求已经成功过，又用同一个幂等键、同样的请求体重发；明文只给一次，重放拿不回来（9.6 第 3 条的例外，D40）。`details` 是 `key_id` 或 `webhook_id` | `hum key revoke <key_id>` 或 `hum webhook rm <webhook_id>`，再重新建 | 2 | 有（新加） |
| 412 | `REV_MISMATCH` | `expected_rev` 不是草稿最新的修订号（别的进程刚往这个草稿里写过）。`details` 是 `expected`、`current` | `hum draft show <草稿>` 拿最新修订，再写 | 4 | 有 |
| 413 | `TOO_LARGE` | 一次写入超过上限：内联内容超过 1 MB、单个上传超过 100 MB（v0.1 没有分片）、一批超过 1000 个文件（都是初值）。`details` 是 `limit`、`actual`。另外凡是读请求体的接口（所有写接口和只读的 POST），整个请求体超过服务端上限（humd 默认 32 MiB）也回这个码，这时 `details` 只有 `limit` | 拆小再写；以后走分片上传 | 2 | 有 |
| 422 | `IDEM_KEY_REUSED` | 同一个幂等键、请求体不一样 | 换一个新键（这是客户端的 bug，报给 hum） | 2 | 有 |
| 422 | `BLOB_MISSING` | 写入引用的内容还没上传到这个草稿。`details` 是 `missing[]` | 先上传再写；`hum write <路径> --draft <草稿>` 会自动补传 | 4 | 有 |
| 422 | `HASH_MISMATCH` | 上传的内容算出来的 sha256 和地址里的对不上（多半是传输被截断）。`details` 是 `expected`、`actual` | 重新上传：`hum write <路径> --draft <草稿>` | 6 | 有 |
| 422 | `NOT_TEXT` | 对二进制文件按行读、或要逐行 diff | `hum cat <路径>`（去掉 `--lines`，整份读） | 2 | 有 |
| 422 | `OUT_OF_DRAFT_SCOPE` | 写的路径不在开草稿时声明的范围里。`details` 是 `paths`、`scope` | `hum draft scope <草稿> --add <路径>` | 3 | 有 |
| 423 | `FROZEN` | 这条线被冻结（v0.1 只有导入期间会冻结 `legacy/<仓>`；以后还有切换窗口、事故处理）。`details` 是 `ref`、`reason` | 等解冻；`hum refs` 看状态 | 7 | 有 |
| 429 | `RATE_LIMITED` | 超过限流（9.8）。响应头带 `Retry-After` 和 `RateLimit-*` | 按 `Retry-After` 秒数等，再带同一个幂等键重试 | 6 | 有 |
| 500 | `INTERNAL` | 服务端 bug | 带 `request_id` 报 bug；写操作可以带同一个幂等键重试一次 | 1 | 有 |
| 503 | `UNAVAILABLE` | 暂时不可用（PG 切主、对象存储出错） | 带同一个幂等键重试，指数退避 | 6 | 有 |
| 410 | `VERSION_PRUNED` | 这个路径配了「只保留最近几版」，要读的版本已经被回收作业回收（6.13）。`details` 带 `path`、`version`、被回收的那一段 `pruned`（`from`、`to`、`changes`）、最早还能读的版本 `oldest_kept`、用的哪条策略 `rule`；批量读、列目录、看历史、比差异里只标在那几个路径上，不让整个请求失败（8.6） | `hum cat <路径> --ref <oldest_kept>`；`hum log <路径>` 看改动记录 | 5 | 后面（码先定，回收作业 v0.2 做） |
| 429 | `SESSION_PAUSED` | 同一个会话一小时内撞上自己的额度 10 次（初值），这个会话的写入被暂停，已发事件 `session.paused`。之后这个会话的写接口（要幂等键的那些）、上传、合入都回它，读照常，直到有人解除。只有会话钥匙会被暂停；没有会话号的会话钥匙按钥匙记。`details` 是 `key_id`（触发暂停的那把）、`agent_session`、`paused_at`、`reason`（v0.2 只有 `rate_limited`）。不带 `Retry-After` | 等钥匙主人或签发人处理：`hum key resume <key_id>` | 7 | v0.2（D47） |
| 409 | `REVIEW_REQUIRED` | 评审规则要求的批准没齐（第十四节）。`details` 写还差谁 | `hum review status <草稿>` | 7 | 预留 |
| 409 | `CHECKS_REQUIRED` | 规则要求的检查没过，或者这个修订、这个基线上还没有验证证据 | `hum review status <草稿>` 看缺哪项，跑完检查再合 | 7 | 预留 |
| 409 | `SECRET_BLOCKED` | 草稿里有疑似密钥的内容（能存进草稿，合不进任何线）；自动合并出的新内容也会重扫 | 去掉密钥后 `hum write`；确认是误报找管理员放行 | 4 | 预留 |
| 409 | `CHILD_DRAFTS_OPEN` | 草稿还有没收回的子草稿（7.6） | 列出子草稿，先收回 | 7 | 预留 |
| 409 | `USE_FOLD` | 子草稿要收回父草稿，不能直接合入主线（7.6） | 改用收回子草稿的命令 | 2 | 预留 |
| 410 | `PURGED` | 这份内容已被彻底删除，只剩记录（第十三节） | 不重试 | 5 | 预留 |
| 423 | `MOUNT_READ_ONLY` | 这个前缀还在影子运行，源头是别的 git 平台，hum 里只能读（第十二节） | 照旧在原平台改；切换后再用 hum | 7 | 预留 |

几处说明：

- **路径撞名分两处报**：路径本身不合法，写入时就回 400 `INVALID_PATH`；和线上已有的名字只差大小写，要到写入或合入时才知道，回 409 `CASE_COLLISION`。
- **为什么 `VERSION_PRUNED` 是 410 不是 404**：404 的意思是「这里没有」，agent 会以为路径写错了去别处找；410 的意思是「有过、但没了」，下一步命令直接让它去读最早还在的那一版。它和预留的 `PURGED`（也是 410）的区别：`PURGED` 是管理员手动彻底删除，`VERSION_PRUNED` 是规则自动回收；同一份内容两样都碰上时报 `PURGED`。两种都不该重试。
- **合入时内容和主线完全一样不是错误**，回 200 带 `unchanged: true`（9.4）。
- **部署没开的功能回 503 `UNAVAILABLE`**：事件（`GET /events`）、推送地址（`/webhooks`）、git 导入导出（`/imports`、`/exports`）不在核心里，由 humd 按部署配置接上（`internal/api` 里的 `Events`、`Webhooks`、`Jobs` 接口）。没接上时这些接口在验完钥匙和权限后回 503 `UNAVAILABLE`，`message` 写「<功能> is not enabled on this server」，`details` 为空，不占用幂等键。没有单独设「未实现」的码，免得多一个码；客户端照 503 退避，管理员从报错和服务端日志看出是配置没开。
- **路径里的编号格式不对当作找不到**：`/imports/{job_id}`、`/exports/{job_id}`、`DELETE /webhooks/{hook_id}` 的编号不符合格式时直接回 404 `NOT_FOUND`，不调后端、不占用幂等键；`GET /imports/{job_id}` 查到的是导出任务（或反过来）也回 404。
- **`DELETE /webhooks/{hook_id}` 回 204、没有返回体**；同一个幂等键重放也是 204 空体，幂等记录里的返回体存空。
- **`SESSION_PAUSED` 和 `RATE_LIMITED` 都是 429**：`RATE_LIMITED` 等 `Retry-After` 秒后原样重发就行；`SESSION_PAUSED` 要等人解除，不该重试（退出码 7）。两个码都在占幂等键之前判，都不存进幂等记录，所以解除以后用同一个幂等键重发，照常执行一次（D47）。
- **客户端对没见过的错误码按 HTTP 状态处理**：429 和 503 退避后用同一个幂等键重试；其它 4xx 不重试；5xx 当内部错误。所以 v1 里加新错误码不算破坏兼容。

## 9.8 分页、限流、接口版本

### 分页

- 会很长的列表（`/tree`、`/history`、`/drafts`、`/keys`、`/admin/reclassifications`）都用游标分页：参数 `limit`（默认 100、上限 1,000，初值）和 `cursor`；返回 `next_cursor`，为 `null` 表示到头了。不用页码：数据一直在变，页码翻着翻着会漏、会重。
- 游标是不透明的字符串，客户端原样带回、不要解析。列目录的游标里记着版本号，所以第二页读的还是第一页那个版本，中途主线动了也不乱。
- 事件和操作记录本来就有一直往上加的编号，直接按编号翻：参数 `after`（返回编号比它大的），返回里的 `next_after` 下次当 `after` 传。
- 每个接口的排序固定：列目录按名字字节序；历史按版本号从新到旧；草稿按最后动静时间从新到旧、再按草稿号；事件和操作记录按编号从旧到新。

### 限流（初值，上线后按实测调）

| 谁 | 写请求 | 合入 | 上传 | 读文件 |
|---|---|---|---|---|
| 每个短期会话钥匙（一个 agent 会话） | 每分钟 60 次 | 每分钟 10 次 | 每小时 200 MB | 每分钟 3,000 个 |
| 每个人（他名下所有钥匙合计） | 会话额度的 5 倍 | 会话额度的 5 倍 | 会话额度的 5 倍 | 会话额度的 5 倍 |
| 长期服务钥匙（后台程序） | 每把钥匙单独一份，默认会话额度的 5 倍 | 同左 | 同左 | 同左 |

会话额度按 `principal` + `agent_session` 算：同一个会话先后用的几把钥匙（15.7 的每轮钥匙）共用一份。服务钥匙「按钥匙单独配」要等有了配置入口再做（D47），在那之前每把服务钥匙都用默认值。会话每小时 200 MB 的上传额度比单个文件的上限小得多，大文件要用人的钥匙或服务钥匙传。

上传按字节计（`upload_bytes`，#92），不按次数计：`new_blob` 只认本草稿传过的内容以后，库里已有的内容也要重传（D41），按次数计会让正常的重传先撞上限流。遮蔽不影响计数。

超限回 429 `RATE_LIMITED`，带 `Retry-After`；每个响应带 `RateLimit-Limit`、`RateLimit-Remaining`、`RateLimit-Reset` 头，客户端可以提前放慢。计数放在单个 humd 进程的内存里（v0.2 也只做单实例）；多实例以后改成放 PG 或 Redis，或按钥匙固定落到一个实例，上多实例时再定（D26、D47）。

**暂停写入**（v0.2，D47）：同一个会话一小时内撞上自己的额度 10 次（初值），接入层调核心的 `PauseWrites`，把这个会话的写入暂停，在同一个事务里写一条 `key.pause` 操作记录和一条 `session.paused` 事件。暂停记在 `write_pauses` 表里（6.7），按会话记，不按钥匙记：每轮钥匙一轮一把，只停一把，下一轮换新钥匙就绕过去了。暂停以后：

- 这个会话的写接口（要幂等键的那些，包括签钥匙、吊销钥匙、`POST /keys/{id}/resume`）、上传（`PUT .../uploads/{sha256}`）、合入都回 429 `SESSION_PAUSED`；读照常（`uploads:check` 按读计，也照常）。`Authenticate` 查钥匙时顺带查出暂停状态，不多一次往返。
- 签发链上的钥匙或管理员跑 `hum key resume <钥匙>`（`POST /keys/{id}/resume`）解除，写一条 `key.resume` 操作记录和一条 `session.resumed` 事件。不会自动解除。
- 不顺着签发链连带：人的钥匙和服务钥匙只限流、不暂停，所以不会出现「父钥匙被暂停」。
- 已经在暂停的会话再被要求暂停，什么都不做。
- `session.*` 事件只推给被暂停钥匙签发链上的钥匙和管理员（D47 第 3 条）：这两种事件不带路径，按路径过滤（D38）决定不了，投递时按 `key_id` 沿签发关系往上找。

怎么计（每个接口算哪一类）：

| 接口 | 算哪一类、算几个 | 暂停时拦不拦 |
|---|---|---|
| 读接口：`GET /refs`、`/tree`、`/files`、`/diff`、`/changesets/{seq}`、`/history`、`/resolve`、`/active-changes`、`/retention`、`/levels`、`/drafts`、`/drafts/{id}`、`/drafts/{id}/diff`、`/drafts/{id}/conflicts`、`/repos`、`/keys`、`/keys/{id}`、`/imports/{id}`、`/exports/{id}`、`/audit`、`/admin/*` 的读、`/events`、`/webhooks`，以及只读的 POST `uploads:check`、`audit:verify` | 读文件 1 个 | 不拦 |
| `POST /files:batchGet` | 读文件，按请求里的文件数（最多 100） | 不拦 |
| 要幂等键的写接口（草稿的写、建仓、签钥匙、吊销钥匙、`/keys/{id}/resume`、导入导出、回收暂停、推送地址） | 写请求 1 次 | 拦 |
| `POST /drafts/{id}/merge` | 写请求 1 次 + 合入 1 次 | 拦 |
| `PUT /drafts/{id}/uploads/{sha256}` | 上传，按 `Content-Length` 的字节数 | 拦 |
| `/healthz`、`/readyz`、`/whoami` | 不计 | 不拦 |

- 上传（`PUT .../uploads/{sha256}`）按 `Content-Length` 计进上传额度。没有字节可计的上传（空文件、没带长度、长度超过上限，后两种会回 400 或 413）记 1 次写请求，不白送。计数在服务端看内容之前，所以这个草稿已经有的内容再传一遍（回 200）照样计。
- 带同一个幂等键重发的写请求（9.6）也计 1 次写请求：限流在查幂等记录之前，服务端这时还不知道是不是重放。被限流的请求没占幂等键，等 `Retry-After` 后原样重发就行。
- 只有短期会话钥匙会被暂停，而且只算这个会话自己额度的超限：因为「这个人合计」的额度满了而被拒，是同一个人别的会话用掉的，不算这个会话超限。人的钥匙和服务钥匙只限流、不暂停。
- 长轮询（`GET /events?wait=`）在开始时计 1 次读，等多久都不再计。
- 一个请求要扣好几个额度（会话、这个人合计；合入既算写请求也算合入），全扣得下才放行，扣不下就一个都不扣；`Retry-After` 取所有不够的额度里要等最久的那个。限流在读请求体之前，被拒的写请求不会先把请求体收完；`files:batchGet` 例外，要先读请求体才知道读几个文件。

### 接口版本

- 大版本写在路径里（`/api/v1`）。v1 里只加不改：可以加接口、加可选参数、加返回字段、加错误码、加枚举值；不能改名、删字段、改字段意思。
- 客户端必须容忍没见过的字段和没见过的枚举值（比如冲突种类多了一种，就当「别的冲突」处理），不能因为多一个值整个解析失败。
- 真要不兼容的改动就开 `/api/v2`，v1 和 v2 并存一段时间（多久待定），响应头 `Deprecation` 告诉老客户端该升级了。
- 服务端版本（`Hum-Server-Version`）和接口版本是两回事：humd 0.1、0.2、1.0 都可以只提供 `/api/v1`。

## 9.9 MCP 工具清单

`hum mcp` 是本机起的一个 MCP 服务（MCP：agent 调外部工具的通用协议），走标准输入输出，用官方 Go SDK 写（成熟度待确认）。它不自己做事，每个工具就是调一个或几个上面的接口，钥匙和幂等键由它填。怎么挂到 Claude Code、Codex 见 10.9。服务端直接提供 MCP（给云端沙箱这类连本机命令都没有的 agent）放后面。

| 工具名 | 参数 | 做什么 | 对应接口 | v0.1 |
|---|---|---|---|---|
| hum_read | `path`，`ref`?，`lines`? | 读一个文件，可以只读几行；返回里带活跃改动提示 | `GET /files` | 有 |
| hum_read_many | `paths[]`，`ref`? | 一次读多个文件 | `POST /files:batchGet` | 有 |
| hum_list | `path`，`ref`?，`depth`? | 列目录 | `GET /tree` | 有 |
| hum_log | `path`，`limit`? | 看一个文件的改动历史 | `GET /history` | 有 |
| hum_diff | `from`，`to`，`prefix` | 两个版本之间的差异 | `GET /diff` | 有 |
| hum_show | `changeset`（如 `main@1237`） | 看一个变更集 | `GET /changesets/{seq}?ref=…` | 有 |
| hum_active | `paths[]` | 哪些草稿也在改这些路径 | `GET /active-changes` | 有 |
| hum_draft_open | `title`，`paths[]`，`base`?，`stacked_on`?，`ticket`? | 开草稿 | `POST /drafts` | 有 |
| hum_draft_status | `draft` | 看草稿状态、修订号、改了什么、有哪些冲突 | `GET /drafts/{id}` + `/diff` + `/conflicts` | 有 |
| hum_write | `draft`，`path`，`content`，`base_blob`? | 写一个文件（不带 `base_blob` 时用它上次读到的哈希）。内容超过 1 MB 报错，让 agent 改用命令行 | `POST /drafts/{id}/changes` | 有 |
| hum_delete | `draft`，`path` | 删一个文件 | `POST /drafts/{id}/changes` | 有 |
| hum_submit | `draft`，`rev`? | 合入；合不上返回结构化冲突 | `POST /drafts/{id}/merge` | 有 |
| hum_sync | `draft`，`to`? | 把草稿基线挪到最新，返回自动合了什么、还剩哪些冲突 | `POST /drafts/{id}/rebase` | 有 |
| hum_resolve | `draft`，`path`，`take`（`draft` / `target` / `content`），`content`? | 解决一个冲突 | `POST /drafts/{id}/resolve` | 有 |
| hum_abandon | `draft` | 放弃草稿 | `POST /drafts/{id}/abandon` | 有 |
| hum_review_status | `draft` | 还差谁批、缺什么证据 | `GET /drafts/{id}/review-status` | 后面 |

表里没列的几个可选参数：`hum_list`、`hum_log` 收 `cursor`（翻页），`hum_delete` 收 `base_blob`，`hum_abandon` 收 `reason`。成功时每个工具返回对应接口的返回体，原样不改；`hum_draft_status` 返回 `{"draft": …, "diff": …, "conflicts": …}`，三个值分别是三个接口的原样返回体。`hum_write`、`hum_resolve` 的 `content` 是文本，超过 1 MB 在本机就报 413 `TOO_LARGE`，不发到服务端。

工具故意保持十来个：只放 agent 改代码、改文档要用的，管理类（发钥匙、建仓、导入导出、操作记录）不进 MCP，只能用命令行。原因：MCP 里的工具会被 agent 自己决定调用，管理操作不该让它自己去点。工具出错时返回的就是 9.7 那个错误对象，`next` 里的命令 agent 可以照着做。

保密级别（13.4，v0.2）也照原样走：`hum_list`、`hum_read`、`hum_read_many` 的返回里带接口给的 `level`（编号），`hum_show` 碰到一个文件都看不到的变更集返回接口的占位 `{hidden: true, ref, seq, created_at}`，`hum mcp` 不改、不补。读类工具（`hum_read`、`hum_read_many`、`hum_list`、`hum_log`、`hum_diff`、`hum_active`）的描述里写明「读不到的隐藏级别路径和不存在一样」，`hum_read` 还写明级别不够时的 `PATH_FORBIDDEN` 带 `need_level`、要换钥匙，`hum_show` 写明 `hidden: true` 的意思，`hum_list` 写明每一项带级别。命令行那边怎么显示级别见 10.1。

## 9.10 命令行输出约定

| 约定 | 说明 |
|---|---|
| 默认 JSON | 成功时标准输出是一个 JSON 对象（接口返回体原样，加 `"ok": true`）；失败时标准输出是 9.7 那个错误对象（加 `"ok": false`）。agent 不用猜格式，读一个对象就行 |
| `-H` 给人看 | 表格、颜色、相对时间；`-H` 的格式不保证稳定，脚本别解析它 |
| 标准错误输出 | 只放进度和调试信息（`-v` 打开），从不放结果 |
| 从不弹交互 | 不问「确定吗」、不让输密码：钥匙从环境变量 `HUM_KEY` 或 `--key-file` 读；危险操作要显式加参数（比如 `--yes`）。学 Lit：agent 卡在一个等输入的提示上，整轮就废了 |
| 长列表 | 加 `--jsonl` 时一行一个对象，边拿边输出（翻页由命令行自己做） |
| 一次跑一批 | （后面）`hum batch` 从标准输入读，每行一条 JSON 命令，每行回一条结果，省掉反复起进程 |

退出码（和 `docs/errors.md` 第二节、`internal/apierr` 是同一份）：

| 退出码 | 意思 | 对应的错误码 | 调用方怎么办 |
|---|---|---|---|
| 0 | 成功 | — | — |
| 1 | 内部错误、没归类的错 | `INTERNAL`，以及没见过的 5xx 码 | 看错误对象，带 `request_id` 报问题 |
| 2 | 参数不对，或者请求本身要改 | 参数解析失败、`INVALID_ARGUMENT`、`INVALID_PATH`、`IDEM_KEY_REQUIRED`、`TOO_LARGE`、`IDEM_KEY_REUSED`、`NOT_TEXT`；预留的 `USE_FOLD`；没见过的其它 4xx 码 | 改命令再试，别原样重发 |
| 3 | 身份或权限 | `UNAUTHENTICATED`、`KEY_EXPIRED`、`PATH_FORBIDDEN`、`OP_FORBIDDEN`、`MERGE_NOT_ALLOWED`、`OUT_OF_DRAFT_SCOPE` | 不重试，找人发钥匙或改范围 |
| 4 | 冲突、看到的内容过期 | `BASE_MISMATCH`、`BASE_TOO_OLD`、`MERGE_CONFLICT`、`CONFLICT_UNRESOLVED`、`CASE_COLLISION`、`FILE_DIR_CONFLICT`、`REV_MISMATCH`、`BLOB_MISSING`；预留的 `SECRET_BLOCKED` | 照 `next` 重新读、同步、解决冲突 |
| 5 | 不存在或已关闭 | `NOT_FOUND`、`ALREADY_EXISTS`、`DRAFT_CLOSED`；v0.2 的 `VERSION_PRUNED`；预留的 `PURGED` | 换目标，或恢复草稿 |
| 6 | 稍后原样重发 | `REF_MOVED`、`IDEM_IN_PROGRESS`、`HASH_MISMATCH`、`RATE_LIMITED`、`UNAVAILABLE`；没见过的 429、503 码 | 原样重跑（幂等键不变） |
| 7 | 要等人或等状态 | `STACK_NOT_READY`、`FROZEN`；v0.2 的 `SESSION_PAUSED`；预留的 `REVIEW_REQUIRED`、`CHECKS_REQUIRED`、`MOUNT_READ_ONLY`、`CHILD_DRAFTS_OPEN` | 别重试，等别人动作 |

命令行自己会对退出码 6 的情况先退避重试 3 次（初值，间隔周六一起定，见 D1）再报给调用方，所以 agent 看到 6 时已经是重试过的。
