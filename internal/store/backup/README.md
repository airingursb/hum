# internal/store/backup：变更日志的逻辑导出与重建

对应设计 16.3「变更日志的逻辑导出」和 issue #101。用在 PG 自己的备份也坏了的时候：从对象存储里的导出文件重建一个库。命令行入口是 `tools/humbackup`。

## 怎么用

```go
w, err := backup.Export(ctx, pool, objects, "backups/hum", backup.Watermark{}) // 全量
w, err  = backup.Export(ctx, pool, objects, "backups/hum", w)                  // 增量，接着上一次
err     = backup.Restore(ctx, emptyPool, objects, "backups/hum")               // 空库（已跑迁移）里重建
err     = backup.Rebuild(ctx, tx)                                              // 只重算区间表（16.3 演练第 2 步）
```

```sh
HUM_PG_DSN=... HUM_FS_DIR=/var/lib/hum/objects humbackup export            # 有导出就增量，没有就全量
HUM_PG_DSN=... HUM_FS_DIR=/var/lib/hum/objects humbackup export --full     # 强制全量，开新链
HUM_PG_DSN=<新空库> HUM_FS_DIR=... humbackup restore --migrate              # 跑迁移后重建
```

对象存储也可以用 S3：设 `HUM_S3_ENDPOINT`、`HUM_S3_BUCKET`、`HUM_S3_ACCESS_KEY`、`HUM_S3_SECRET_KEY`（和 humd 一样）。前缀用 `--prefix` 或 `HUM_BACKUP_PREFIX`，默认 `backups/hum`。

## 文件格式

```
<prefix>/index.json                   导出链：按顺序列出每次导出的 id、是否全量、since/upto 水位
<prefix>/<id>/manifest.json           这次导出：格式版本、schema 版本（goose）、导出时间、每张表的行数和 sha256
<prefix>/<id>/<table>.jsonl           第一行是表头（格式、表名、模式、schema 版本、导出时间、列名），之后每行一个 row_to_json
```

- 对象存储接口没有「列目录」，所以用 `index.json` 记链；它最后写，导出中途失败不会进链。
- 同一时间只能有一个导出在跑：`Export` 开头在一条独立连接上 `pg_try_advisory_lock(0x6862616b /* "hbak" */, hashtext(current_schema()))`，拿不到直接返回 `ErrExportRunning`，结束时释放（导出进程死了，会话断开锁也就没了）。锁按库里 hum 表所在的 schema 区分，同一个 PG 库里的不同 hum（比如测试）互不影响。
- 行用 PostgreSQL 的 `row_to_json` 导出、`json_populate_recordset` 导入：bytea 是 `\x` 十六进制，时间带微秒和时区，jsonb 原样嵌套。往返后审计链、变更集链的哈希不变（测试里 `VerifyAudit` 在新库通过）。
- 导入时核对：表头的表名、模式、schema 版本和清单一致；列名和目标库的列完全一致；文件 sha256、行数和清单一致。任何一处不对，整个恢复回滚。
- 清单里的 sha256 只防**损坏**，不防**篡改**：能写桶的人可以把 `.jsonl` 和清单里对应的 sha256、行数一起改掉。所以恢复在同一个事务里、提交之前，还会重算每条线的变更集哈希链（`hum-changeset-v1`）和操作记录哈希链（`hum-audit-v1`），逐条核 `parent_hash`/`prev_hash`、内容哈希、编号连续，并和 `refs.head_hash`、`audit_chain_head` 对上；不一致就回滚报错（`verify.go`，算法和 pgcore `VerifyAudit` 相同；pgcore 那份不导出、且自开只读事务看不到未提交的行，所以在这里重写了一份，测试里两者互相印证）。
- 哈希链能发现改了中间某行；但能写桶的人如果把某条线从被改那行起往后**整条链连同链头一起重算**，链本身是自洽的，恢复发现不了，只能靠和别处留的哈希（git 导出、审计副本、上一次导出的链头）比对。所以**桶的写权限要和数据库、`HUM_MASTER_KEY` 分开管**：备份桶只给导出任务写、恢复任务读，不给 humd 和日常运维账号写权限，最好开对象锁定（WORM）或版本保留。
- schema 版本必须相同：目标库要跑到导出时的迁移版本（`--migrate` 跑到最新；若导出之后又加了迁移，要先用旧版本恢复、再迁移）。

## 导哪些表、为什么

按水位**增量**的四张（只增不改、会长得很大）：

| 表 | 增量条件 | 为什么 |
|---|---|---|
| `changesets` | 每条线 `seq > 上次水位` | 变更日志本体；按线加 refs 行锁顺序提交，`seq` 不会晚到 |
| `changeset_files` | 同上 | 重算区间表的唯一来源 |
| `audit_log` | `id > 上次水位` | 操作记录链；`id` 在 `audit_chain_head` 行锁下分配，不会晚到 |
| `paths` | `path_id > 上次水位`，**外加**新变更集和所有草稿用到的路径及其所有上级目录 | 区间表和草稿都按 `path_id` 引用；`paths` 在合入事务外插入，小号可能晚提交，所以补上被引用的那些，恢复时 `ON CONFLICT (path_id) DO NOTHING` 去重 |

每次**整表**导出的（会改动的状态，或量不大）：

| 表 | 为什么要 |
|---|---|
| `refs` | 各线头、`version`（CAS）、冻结状态 |
| `repos` | 仓与前缀、导入/导出进度（`cutover_seq`、`last_exported_*`） |
| `blobs` | 内容登记：大小、`git_sha1`、是否文本、级别；读文件和导出 git 都靠它，内容本身在对象存储里不用导 |
| `uploads` | 草稿还没挂到路径上的上传；丢了客户端要重传 |
| `drafts`、`draft_scopes`、`draft_files`、`draft_revisions`、`draft_file_revs`、`draft_conflicts` | 设计里的「草稿三张表」及其附属：开着的草稿、冲突、历次修订都要能接着用 |
| `access_keys` | 钥匙（只有 `secret_sha256`，没有明文）；吊销状态随表带过去 |
| `idempotency_keys` | 16.3 恢复顺序 E「按幂等记录核对事故后成功的合入」；客户端带同一个幂等键重试恢复后照常生效 |
| `audit_chain_head` | 操作记录链头（和 `audit_log` 同一快照） |
| `webhooks` | 订阅和投递游标；`secret_enc` 是用 `HUM_MASTER_KEY` 加密的签名密钥密文，原样导出（见下面「恢复到新机器」） |
| `merge_rules`、`retention_rule_sets`、`retention_rules` | 由 `.hum/merge.yaml` 编译来的规则；能从内容重算但要读对象存储、跑解析器，量小，直接导 |
| `git_map`、`git_commits` | git 提交到变更集的映射、导入提交的原始元数据（12.2，要永久保留，按 sha 重建旧提交）；`git_map` 的导出行会补旧 seq，没有单调列，所以整表 |
| `pruned_ranges`、`retention_progress`、`retention_queue` | 保留策略回收过的范围（重算区间表后要据此删掉已回收的区间）、进度和待处理队列（0003）；队列和进度在同一个快照里，不导队列的话备份时已排队、还没到期的路径恢复后就没人再回收了 |
| `bridge_jobs` | 导入/导出作业的状态和进度 |
| `policy_sets`、`policy_rules`、`policy_head` | 由 `.hum/policy.yaml` 编译来的保密级别规则和它们的版本号（0004）；`policy_head` 和规则在同一个快照里，恢复后各实例按它重载规则 |
| `levels_used` | 写过的级别编号（0004）；humd 启动时拿它核对级别配置 |
| `reclassify_jobs` | 级别变更后的补存作业和游标（0004）；不导的话恢复后补存不会接着做，老版本一直停在旧级别 |
| `pointers`、`attestations` | 绿线和验证证据（0005，16.3 点名要导）；绿线指的版本不回收，恢复后要还在；证据是「在什么内容上跑过什么检查」的记录，只追加，量小，整表导 |
| `purges` | 彻底删除的记录（0006）：谁、什么时候、为什么、记录编号。和 `blobs.purged_at` 一起保证恢复后被抹掉的内容照样读到 410 `PURGED`、照样拒收。**彻底删除之前做的备份里没有这一行**：拿它恢复，读那份内容会因为对象已经删了而报对象缺失（503），不会读出原文；恢复完要在新库上对同一份内容再做一次彻底删除，把记录补回来 |

**不导**的：

| 表 | 为什么 |
|---|---|
| `path_versions`、`dir_versions` | 区间表，`Rebuild` 从 `changeset_files` 重算 |
| `export_trees` | git 导出器的缓存，代码里只写不读；下次导出时重写 |
| `outbox` | 事件只留 30 天，订阅方按游标拉；恢复时把 `event_id` 的序列推到导出时的最大值（和所有 webhook 游标）之后，旧游标不会读到重复号 |
| `leases` | 活着的实例的租约，恢复后的库没有实例持有 |

`TestTablesCoverSchema` 保证：迁移新增的表要么进导出清单，要么进不导清单，否则测试失败。

## 区间表怎么重算

`Rebuild` 按线、按 `(seq, path_id)` 顺序回放 `changeset_files`，和合入路径（pgcore `writeLineFiles` + `applyDirDeltas`，7.4 第 10 步）写法一一对应：

- 有 `old_blob`：把这个路径的活区间在 `seq` 关掉；有 `new_blob`：在 `seq` 开一条新区间，`parent_id`、`name_fold` 取自 `paths`，`size` 取自 `blobs`（同一哈希取最低级别那行），`mode` 取 `new_mode`。
- 新增/删除让父目录的「下面还有几项」加减 1；每个变更集结束后从最深的目录往上处理：计数变了就关旧行开新行，从有到无或从无到有再传给上一级；根目录不记。
- 最后按 `pruned_ranges` 删掉落在已回收范围里的已关闭区间（v0.2 剪枝作业写这张表）。
- 重算前先核每条线：变更集从 1 连续到 `head_seq`，头哈希和头变更集一致。

测试里拿真实合入写出的两张表和重算结果逐行比（`TestRebuildInPlace`、恢复后的比对）。

## 恢复做了什么

在一个事务里：核 schema 版本、核目标库是空的（只允许迁移的种子行：0001 的 main、根目录、空审计链头，0004 的 `policy_head`（`version = 0`），会被换掉）→ 按依赖顺序导入（整表的取链上最后一次，增量的取链上每一次）→ 核 `policy_head` 恰好一行 → 重算并核对变更集链和操作记录链 → `Rebuild` → 把 `paths`、`outbox` 的 identity 序列推到已有最大值之后 → 提交。出错整体回滚。

## 恢复到新机器

- `webhooks.secret_enc` 是 `HUM_MASTER_KEY` 加密的密文，导出、恢复都不解密。新机器上的 humd **必须用同一个 `HUM_MASTER_KEY`**，否则解不开密钥，webhook 投递签不出名（订阅方验签全失败）。master key 丢了，只能让每个订阅方重新建 webhook、换新密钥。
- 所以 master key 要和备份分开保管（不进备份桶），但要保证恢复时拿得到。
- 钥匙（`access_keys`）只存 `secret_sha256`，和 master key 无关，恢复后原来的钥匙照常能用。

## 已知限制

- 整表导出的表每次都全量，`blobs`、`draft_file_revs`、`git_commits` 大了以后增量导出也不小；要再省就得给它们加单调列（要改表，归 contract）。
- 导出在一个 REPEATABLE READ 只读事务里读完所有表，表很大时这个事务会开得久（16.7 说的长事务问题）；建议在只读副本上跑。
- 重算在内存里放 `paths` 全表、`blobs` 的大小和每条线的活区间，千万级路径要几 GB 内存。
- 并发导出的锁在数据库上：两个指向**不同库**却写**同一前缀**的导出不会互斥，仍会互相覆盖 `index.json`；一个前缀只给一个库用。
- 冷备 git bundle（16.3 表里第四行）和每月演练里「和 bundle 头比树哈希」不在这里做。
- 逻辑导出里有 `paths`、`changesets.message`、`audit_log`、`policy_rules.prefix`，会写出受限目录的名字和说明。备份前缀要按部署里最高的一档保护（单独的桶或单独的加密密钥，13.4）。内容本身不在导出里，不用按级别分。
