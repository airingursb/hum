# v0.1 验收清单对到哪

设计稿第 19.7 节的 20 条验收，每条用到哪些接口、表和核心层接口。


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

## v0.2 加的行

#119 第 6 节 R9。设计稿 19.7 只有 v0.1 的 20 条，这两条接着编号；e2e 里是 `TestRow21RetentionPrune`、`TestRow22RetentionOffByDefault`，各自起一个 `cmd/humd` 进程（见 [tests/e2e/README.md](../tests/e2e/README.md)）。

| # | 验什么 | 接口 | 表 | 核心层 |
|---|---|---|---|---|
| 21 | 开了回收（`HUM_RETENTION=on`，很小的 `HUM_RETENTION_MIN_AGE`，`HUM_RETENTION_GRACE` 取 humd 允许的最小值 1m），一个目录配 `keep_versions: 1`，合入多版后跑一轮：旧版本进 `pruned_ranges`，最新一版能读，没配规则的文件每版都在；`GET /retention` 的 `oldest_kept` 挪到最新一版、回收计数变大；读旧版本回 410 `VERSION_PRUNED`（R3）；`hum retention status` 能看到进度（R7） | `POST /drafts/{id}/merge`（改 `.hum/merge.yaml`）、`GET /retention`、`GET /files?ref=main@N`、`GET /admin/retention` | `retention_queue`、`retention_progress`、`pruned_ranges`、`path_versions`、`blobs.reclaim_after/reclaimed_at`、`leases`（`retention-prune`） | `RetentionJobs.EnqueueRetention`、`PruneBatch`、`ReclaimBlobs`；`Reader.Retention`；`RetentionAdmin.RetentionStatus` |
| 22 | 不设 `HUM_RETENTION`（默认关，D42），同样的仓一版不删：没有队列、没有 `pruned_ranges`、没有标回收的内容、不拿 `retention-prune` 租约，每版都能按 `main@N` 读 | 同第 21 条 | 同第 21 条 | 同第 21 条 |

#85、#181 第 7 节（路线图 20.2「上传 2 GB 文件时 humd 内存峰值不随文件大小涨」）。e2e 里是 `TestRow30UploadMemory`，起自己的 `cmd/humd` 进程。

| # | 验什么 | 接口 | 表 | 核心层 |
|---|---|---|---|---|
| 30 | 8、32、96 MiB 三档上传（都在单次 `PUT` 的 100 MB 以内），每档用一个新起的 humd，各传两次，每次走完上传、写进草稿、合入、按下载链接读回并核对哈希；每 10 ms 读一次 humd 的 `VmRSS`，各档峰值减去该进程的空闲基线。最大一档比最小一档多出的峰值不超过 32 MiB。2 GB 那一档要走分片直传，接口和实现（#207 等）做完前记缺口 | `PUT /drafts/{id}/uploads/{sha256}`、`POST /drafts/{id}/changes`、`POST /drafts/{id}:merge`、`GET /files` 和下载链接 | `uploads`、`blobs` | `Upload` 边收边算哈希、直接写对象存储 |
