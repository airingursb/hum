# tests/e2e：v0.1 验收清单第 1～17 条，v0.2 回收第 21、22 条，保密级别第 23～25、27～29 条，大文件第 30 条

设计稿 19.7 的第 1～17 条，一条一个 Go 测试（`TestRow01Deploy` … `TestRow17AuditTamper`），一条命令跑完，每条输出打勾、失败原因或跳过原因。每条用到的接口和表见 [docs/acceptance.md](../../docs/acceptance.md)。第 18 条（自举）靠人看；第 19、20 条（压测）另有命令（issue #32）。v0.2 加的第 21、22 条（保留策略回收，#119 R9）见下面「v0.2 回收的两条」。v0.2 加的第 23～25 条（保密级别，#118 第 7 节）见下面「v0.2 保密级别的三条」；第 27～29 条（级别遮蔽探测）见「v0.2 级别遮蔽探测」。

## 怎么跑

```sh
tests/e2e/run.sh                    # 在 55441 端口起一个临时 PG，进程内起 humd，跑完停掉 PG
tests/e2e/run.sh -run 'Row0[5-7]'   # 后面的参数原样交给 go test
tests/e2e/run.sh -race              # 进程内的服务端开竞争检测
```

输出长这样（每条一行，下面一行是原因或核过的内容，`note:` 是不影响结论的发现）：

```
 5  ✓     write and merge: draft, write, submit, main +1
          hum draft new, write, submit: main 2 -> 3, file readable, draft merged
13  skip  deterministic export; retention paths skipped
          partial: two exports ... give the same 3 commit ids; missing: ... RecordExport is a stub ...
```

最后一段 `worked around in setup` 列出为了让各条能跑、在进程内绕过去的缺口（比如还没有 `POST /repos`）。完整日志的位置打印在最后一行。有一条失败时退出码非零。

## 对着哪个服务端

| 设了什么 | 服务端 |
|---|---|
| `HUM_E2E_URL` + `HUM_E2E_ADMIN_KEY` | 已经在跑的 humd（真部署）。第 17 条要改库，再设 `HUM_E2E_PG_DSN`（那个 humd 用的库） |
| `HUM_TEST_PG_DSN` | 在这个 PG 上建一个新库 `hum_e2e_<随机>`，进程内起 humd（`internal/testserver`），跑完删库 |
| 都没设 | `run.sh` 用 `scripts/dev-pg.sh` 起临时 PG：端口 `HUM_DEV_PG_PORT`（默认 55441），目录 `HUM_DEV_PG_DIR`（默认 `/tmp/hum-e2e-pg`），跑完停掉；设 `HUM_E2E_KEEP_PG=1` 不停 |

其它变量：`HUM_BIN` 用现成的 `hum` 二进制（默认现编 `./cmd/hum`）；`HUM_E2E_IMPORT_REPO` 给第 3 条换一个本地 git 仓当导入源（要完整历史；不设就导仓根下 hum 自己的完整历史，见下文）；`HUM_E2E_IMPORT_BRANCH` 指定第 3 条导入源的哪个分支（不设就导源仓的默认分支；源仓 HEAD 是游离的，比如 CI 里的检出，没有默认分支，要设这个）；`HUM_E2E_SERVER_LOG=1` 把进程内服务端的日志打到 stderr；`HUM_E2E_LEVELS=required` 是保密级别的严格模式（见下面「严格模式」）；`HUM_E2E_REPORT` 是结果表写到哪个文件（`run.sh` 自己设）。`HUM_E2E_STRICT=1` 时有一条跳过就算整次失败（不然 go test 把跳过当通过，CI 会在没跑的条目上变绿），`HUM_E2E_ALLOW_SKIP` 列可以跳过的条号（逗号分隔，CI 里是 `1,23,24,25,27,28,29`：进程内没有 docker compose，第 1 条由 compose smoke 那个工作流跑；第 23～25、27～29 条在级别实现做完前记缺口 skip，也列在里面，打开 `HUM_E2E_LEVELS=required` 时从 CI 里去掉）。

第 3 条默认导入仓根下 hum 自己的完整 git 历史（`git rev-parse --is-shallow-repository` 为 `false`）。浅克隆或没有 git 仓时，在临时目录造一个 4 提交的小仓，照样跑完全部检查，但 `note:` 注明退回原因，并记一条缺口「hum 自己的完整历史」，这一条的结果是 partial，不是 ok。显式设置 `HUM_E2E_IMPORT_REPO` 优先于默认选择。CI 的 checkout 用 `fetch-depth: 0`；若 HEAD 是游离的，测试会把当前 HEAD 的全部可达历史拉到临时裸仓的 `e2e-import` 分支，再交给只接受分支名的导入器，无需设置 `HUM_E2E_IMPORT_BRANCH`，源仓不增加分支。

提交核对按 hum 存下来的映射做，不只比导入结果里的计数：首父链提交数等于导入变更集数；之后对源头可达的每个提交调一次 `GET /resolve`，首父提交要 `one_to_one`、`seq` 沿首父链严格递增，旁支提交要 `side_merge`、`seq` 等于合并它的那个首父合并提交的变更集（git 侧用 `git rev-list <其余父> ^<首父>` 独立算）；首父数加旁支数要等于 `git rev-list --count <源提交>`，也等于导入结果里的 `side_commits_mapped`。导入器逐个首父提交从核心重算树哈希，测试保持 `tree_mismatches = 0` 的断言。文件读回经 HTTP 按 `git:<sha>` 读：首个提交全量核；之后每个首父提交只核相对上一个首父提交变了的路径（`git diff-tree -r --name-only -z`），在该提交里已删掉的路径要读成不存在；最后对源头提交全量核 `git:<head>` 和 `main` 两遍。git 那边的内容由一个常驻的 `git cat-file --batch` 供给，路径一律用 `-z` 列、按 NUL 切，非 ASCII 和带空格的文件名不会被转义。结果还记录导入任务用时、文件读回用时与整条用时。

在开发机上验证指定的完整克隆（源仓的 remote 可以是本机裸仓，测试只读取本地历史）：

```sh
export HUM_TEST_PG_DSN="$(cat ~/.hum-pg-dsn)"
HUM_E2E_IMPORT_REPO="$HOME/hum" go test -count=1 -v ./tests/e2e/ -run '^TestRow03Import$'
go test -count=1 ./...
```

直接 `go test ./tests/e2e/` 也行：不设上面任何一个变量，所有验收条都跳过，不连库、不编 `hum`；源仓选择回归测试仍会运行。

## 三种结果怎么读

- **✓**：按 19.7「怎么验」那一列验过了，用的是用户会用的入口（`hum` 命令、`hum mcp`、HTTP 接口）。
- **✗**：哪里不对，原因写在下一行。
- **skip**：缺东西没法验完。以 `partial:` 开头的，是行为已经验过（列在 `missing:` 前面），只是用户入口还没做（列在 `missing:` 后面，写明是哪个 PR 或 issue）；这时测试会在进程内直接调核心层或存储层把行为验掉，所以核心层坏了照样报 ✗。等入口做好，测试会发现路由已经在了，提示把这一条改成走路由。

## 进程内的服务端

`internal/testserver` 把现有的包按 humd 的样子接起来：`store.Open` + `store.Migrate`（新库）→ `store.FSStore`（临时目录，`/_objects/` 下发签名下载）→ `store.ULIDs` → `merge.Merger` → `events.Dispatcher`（核心层提交后叫醒它，`store.Listener` 听 `hum_events` 也叫醒它；推送前按订阅钥匙的路径过滤，`store.KeyAccess`）→ `store.EventsAPI`（`GET /events`、`/webhooks`）→ `gitbridge.Runner` 加 `store.JobStore`（`/imports`、`/exports`，任务存 `bridge_jobs`）→ `pgcore.Service` → `api.Server` 挂在 `httptest.Server` 上，第一把管理员钥匙用 `Bootstrap` 发。它不是 `cmd/humd`（issue #23）。三处只适合测试：webhook 签名密钥明文存（`store.PlainSecrets`，humd 用 `HUM_MASTER_KEY` 的密钥盒）；webhook 地址允许 http；每次一个新库，关的时候删掉。

第 3、13 条的导入导出在服务端跑（`POST /imports`、`POST /exports`），源仓和导出用的裸仓都在本机临时目录，所以对着外部 humd 跑时，那个 humd 要能读写这台机器的这些目录。第 3、13、16 条没有对应的 `hum` 命令时会记一条 `note:`，直接调接口。

## v0.2 回收的两条（第 21、22 条）

回收作业只在 `cmd/humd` 里跑（R6），`internal/testserver` 不跑它，所以这两条各自现编一个 `./cmd/humd`（`HUM_HUMD_BIN` 用现成的），在 `HUM_TEST_PG_DSN` 上建一个自己的库 `hum_e2e_r2x_<随机>`，`humd migrate`、`humd bootstrap` 之后起 `humd serve`，跑完停掉、删库（`DROP DATABASE ... WITH (FORCE)`，要 PostgreSQL 13 及以上）。只设了 `HUM_E2E_URL` 时这两条跳过（外部 humd 改不了它的 `HUM_RETENTION`）。humd 的日志在临时目录的 `humd-r2x-*/humd.log`。

- **21**：先不开回收起 humd，合入 `.hum/merge.yaml`（`state/**` 只留 1 版）后把 `state/s.json` 合 4 版、`docs/a.md`（没规则）合 2 版，核 `GET /retention` 还没回收过。然后带 `HUM_RETENTION=on`、`HUM_RETENTION_MIN_AGE=1ms`、`HUM_RETENTION_GRACE=1ms` 重启 humd（一开始就开回收的话，建仓期间的定时轮次可能先剪掉版本）。回收循环启动时跑一轮、之后每分钟一轮（`core.RetentionTick`，不能配），重启后马上跑一轮，最多等 90 秒。核：`pruned_ranges` 记下丢掉的 3 版；最新一版能读；`GET /retention` 的 `oldest_kept` 挪到最新一版；`docs/a.md` 两版都能读。`GET /retention` 的 `pruned_ranges`/`pruned_changes` 和表里一致算过；还是 0/0 算缺口（这两个数归 R3，`Reader.Retention` 还没查 `pruned_ranges`），不是 0 又对不上算失败。读丢掉的旧版本：回 410 `VERSION_PRUNED` 算过，读出来像文件不存在算缺口（R3 还没合）；读出旧内容算失败。`GET /admin/retention`、`hum retention status` 还没有时算缺口（R7）：路由不存在（404 `no such endpoint`）或回 503 `UNAVAILABLE`（#135 的占位路由，按错误码判断）都算还没有；其它非 200 算失败。
- **22**：不设 `HUM_RETENTION`（默认关），同样的仓，重启后等 3 秒。核：`pruned_ranges`、`retention_queue` 都是空的，没有 `blobs` 被标回收，`leases` 里没有 `retention-prune`；4 版 `state/s.json` 都能按 `main@N` 读出原内容；`GET /retention` 的 `oldest_kept` 还是第一版、回收计数 0；`GET /admin/retention` 回 200 时要 `enabled=false`；路由不存在或回 503 `UNAVAILABLE` 时不核（R7 还没做），其它非 200 算失败。

## v0.2 保密级别的三条（第 23～25 条）

#118 第 7 节的验收用例 ★1、★3、★4，在 `rows_levels_test.go`，对着进程内的服务端跑（对外部 humd 也能跑，只是少几项要查库的核对）。级别的名字和编号从 `GET /levels` 取（默认 1 internal、2 restricted 且隐藏），策略文件照 13.2 写 `/<仓>/.hum/policy.yaml` 的 `rules[].prefix`、`classification`，钥匙用 `POST /keys` 的 `max_level`；第一把 2 级的钥匙由管理员钥匙签（D43 的例外）。

实现在 K-A #157、K-2 #158、K-3 #159、K-4 #160、补存作业 K-5（Airing）和 I-6（siyao）里，没合之前这三条记缺口（skip，`partial:`）。缺口只认三种明确没做的信号：`POST /keys` 回的钥匙没有 `max_level`（或 pgcore 的占位 400「max_level is not supported yet」）；`GET /files` 回的文件没有 `level`；`GET /admin/reclassifications` 是 404「no such endpoint」或 503 `UNAVAILABLE` 占位。前两个都有了（钥匙带回要的级别、受限目录下的文件读回受限级别）才算级别「生效」，跟级别有关的核对只在生效后跑，跑了就严格判；`level` 在但不是策略写的级别算失败（策略没在合入时编译）。和级别无关、任何级别都该成立的核对（D41）一直严格判。

- **23（★1 受限查重）**：两把 `max_level=2` 的钥匙 A、B，路径各盖一个受限目录（不相交）。A 上传内容并合入；B 在自己的草稿里对同一哈希 `uploads:check` 要得到 `need: true`、直接 `new_blob` 要得到 422 `BLOB_MISSING`；B 再上传同样内容、写入、合入，三个响应和 B 传一份等长的全新内容比，状态码和字段（逐层的键和类型）一样，上传响应的 `size`、`is_text`、`state` 也一样。级别生效后，进程内再查库：这份内容在 `blobs` 里只有一行、在 2 级，对象存储里只有一个对象；对外部 humd 查不到库，这一项由 K-2 的核心测试覆盖。
- **24（★3 读不到当不存在）**：路径盖住整个仓、`max_level=1` 的钥匙读受限目录下的文件，和读同目录下一个不存在的（同样长的）文件名，状态码、响应头（`Date`、`X-Request-Id` 除外）、响应体（`request_id` 和路径本身除外）逐字节一样，回 404 时不提级别；批量读两者都 `exists: false`、条目逐字节一样。**待 K-3 定**：现在读不存在的文件单读回的是 200 `exists: false`，8.3 第 3 条写的是 404。这条不替 K-3 选，按现状比：不存在的路径回 404 `NOT_FOUND` 或 200 `exists: false` 都接受（回的是后者时记一条 `note:`），受限文件要和它逐字节一样；别的回法是 ✗。K-3 定了以后把这里收紧成定下的那一种。判「级别生效」的探测也把 200 `exists: false` 算成藏住了。
- **25（★4 内部调到受限）**：`notes/a.md` 在内部级别合两版，管理员钥匙（`max_level=2`）合入改了 `.hum/policy.yaml` 的草稿把 `notes/` 调到受限（同一份策略里先有一个受限的 `probe/`，用来判断级别是否生效）。生效后先用不带 `admin` 的钥匙合同样的改动，要 403 `OP_FORBIDDEN`、`need: admin`。管理员合入后立刻：`max_level=1` 的钥匙读老版本、第二版、最新版都 404；`max_level=2` 的钥匙读老版本成功，`GET /admin/reclassifications` 能看到这个前缀 1→2 的作业时记下它还没做完。然后把作业做完（进程内直接调 `ReclassifyStep`，`internal/testserver` 不跑后台循环；外部 humd 等它自己的循环，最多 90 秒），再核两把钥匙的读不变，进程内查库：这个前缀下所有历史 `path_versions` 的内容都有 2 级的 `blobs` 行。校验作业的 `level_coverage`（S-3）不在这棵树里，不跑，查库这一步是同一个条件。
## v0.2 级别遮蔽探测（第 27～29 条）

提案 #118 第 7 节 ★2，扩展 #82 的安全探测，在 `rows_levels_probe_test.go`。高权限钥匙先造一个带受限目录的仓（文件、两个版本、变更集说明、没合的草稿、事件）和一个整仓受限的仓，合入 `.hum/policy.yaml`（规则的 `prefix` 按 13.2 写绝对路径 `/<仓>/xxx/`）；所有受限名字、内容、内容哈希、说明记成敏感词表，低权限钥匙的每个响应体和响应头（`Link`、`Location`、`ETag`、`X-Hum-*` 等全部头）、webhook 投递体都做子串扫描。

词表还会用高权限钥匙读一遍 `/tree`（深度 8）、`/diff`、`/repos`，把名字带敏感词的条目上所有像 id 或哈希的字段收进来。现在的 `TreeEntry`、`DiffEntry` 只有 `blob`（就是内容的 sha256，已在词表里），**目录没有哈希、接口不出路径 id，所以这两样目前没覆盖**；以后接口加了这类字段，会自动进词表。分页游标是不透明串，没有解码扫描。

每个探测按状态码分类上报（`200×n, 404×n, …`）。不是 200/403/404 的（5xx、429、400、路由不存在）单独列成 note；严格的条（27，和策略生效后的 28）遇 5xx 直接 ✗，不算「没出现敏感词」。夹具的钥匙和没合的草稿在整个包跑完后吊销、放弃（`atSuiteEnd`），不在建它的那一条结束时清，因为后面几条还要用。

第 27 条现在是 ✗，是 v0.1 的真泄漏：`draft.created` 事件的 `data.active_changes` 把别人草稿的路径和标题发给路径范围不含它们的钥匙（`GET /events` 和 webhook）。修复在 #173（分支 `yuting/events-active-changes-scope`）（store 侧按读者路径过滤），合入后这条转绿；不当缺口处理。

| 条 | 测试 | 验什么 |
|---|---|---|
| 27 | `TestRow27ProbePathScopedKey` | 路径范围不含受限目录的钥匙：`/tree`（深度 1、2、8，逐页）、`/history`、`/changesets/{seq}`、`/diff`、`/active-changes`、`/drafts*`、`/repos`、`/resolve`、`/retention`、`/events`、webhook 都不出现敏感词。路径范围是 v0.1 就有的，出现就是 ✗ |
| 28 | `TestRow28ProbeLowLevelKey` | 路径盖住、`max_level` 1 的钥匙，同样一组接口 |
| 29 | `TestRow29ProbeSessionAgentRules` | 会话钥匙：`agent_read: deny` 读写都拒；`agent_read: labels` 少一个键就拒；人的钥匙不受影响 |

第 27、28 条除了上面这些读接口，还查 #118 4.5 列为要藏的读提示：`hints=true` 读受限文件和公开文件时回的 `active_changes`、`POST /files:batchGet`（`hints: true`）回的 `active_changes`，以及这把钥匙自己 `POST /drafts`（声明整个仓、声明 `pub/`）回的 `active_changes`；开出来的草稿当场放弃。

第 28、29 条要级别实现（#130 的 K-A #157、K-2 #158、K-3 #159、K-4 #160，接入层 I-6）。策略是否生效和第 24、25 条一样看两种信号，任一个成立就算生效：行为上，`max_level` 1 的钥匙读受限文件回 404/403 或 200 `exists: false`；线上字段上，高级别钥匙回来带 `max_level: 2`、它 `GET /files` 读这个文件报 `level == 2`。线上字段说生效、`max_level` 1 的钥匙却读到内容，第 28、29 条直接 ✗（第 27 条和级别无关，只记 `note:`）。两种信号都没有才算没生效，这时扫出的敏感词记成缺口（skip `partial:`，写明等哪张 PR）；生效以后任何接口出现敏感词都是 ✗，泄漏不算缺口。缺口只认明确的信号：路由不存在、503 `UNAVAILABLE`、`max_level` 被以 `max_level is not supported yet` 拒绝或被丢、上面那次探测；`max_level` 的其它 400（比如超过最高档）是 ✗。第 29 条只有「200 读到 / 写入合入成功」这种明确没拦的才在策略没生效时记缺口；5xx、429、网络错误直接 ✗，其它拒法不对的（错的状态码、带 `need_level`）不管策略生没生效都是 ✗。

### 严格模式：`HUM_E2E_LEVELS=required`

默认情况下第 23～29 条遇到级别实现没做完的信号记缺口（skip `partial:`）。设 `HUM_E2E_LEVELS=required` 后，这几条凡是记了缺口的一律 ✗，失败原因列出全部缺口和已经核过的内容；第 1～22 条不受影响。I-6 合入、级别整套做完以后在 CI 里打开它，防止哪一块退回去以后只剩一条 skip 没人看。只认 `required` 这一个值，设成别的（比如 `require`、`1`）第 23～29 条直接 ✗，免得拼错了悄悄没开。

```sh
HUM_E2E_LEVELS=required tests/e2e/run.sh -run 'Row2[3-9]'
```

## v0.2 上传内存（第 30 条）

`TestRow30UploadMemory`（`rows_upload_memory_test.go`）验证路线图 20.2「上传 2 GB 文件时 humd 内存峰值不随文件大小涨」的单次上传部分：8、32、96 MiB 三档，每档先重启 humd（Go 进程用过的内存不马上还，同一个进程里前一档的峰值会盖住后一档），量空闲基线，再传两次，每次走完上传、写进草稿、合入、按下载链接读回并核对哈希，期间每 10 ms 读 `/proc/<pid>/status` 的 `VmRSS`。最大一档比最小一档多出的峰值超过 32 MiB 就失败。只在 Linux 上跑。

2 GB 那一档要走分片直传，接口和实现做完前这一条记缺口（skip `partial:`），所以在 CI 的 `HUM_E2E_ALLOW_SKIP` 里。

## 注意

- 第 17 条会手改一条操作记录，而且不改回去（原值已经没了）。对着外部 humd 跑完以后，那个库的 `hum audit verify` 会一直报这条，所以只对测试用的库跑。
- 第 14 条是纯函数测试，跑的是这份代码里 `internal/merge` 的 90 组标准答案，和对着哪个服务端无关。
- 第 15 条没有 Claude Code，用 MCP 官方 Go SDK 的客户端经 stdio 跟 `hum mcp` 说话，和 Claude Code 挂上 `hum mcp` 走的是同一条路。
- 第 13 条推到的是本地的裸仓，没推 GitHub（推 GitHub 要部署时配的凭据，D22）。
