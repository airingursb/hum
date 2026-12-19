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

- 对象存储接口没有「列目录」，所以用 `index.json` 记链；它最后写，导出中途失败不会进链。同一前缀同一时间只能有一个导出在跑。
- 行用 PostgreSQL 的 `row_to_json` 导出、`json_populate_recordset` 导入：bytea 是 `\x` 十六进制，时间带微秒和时区，jsonb 原样嵌套。往返后审计链、变更集链的哈希不变（测试里 `VerifyAudit` 在新库通过）。
- 导入时核对：表头的表名、模式、schema 版本和清单一致；列名和目标库的列完全一致；文件 sha256、行数和清单一致。任何一处不对，整个恢复回滚。
- schema 版本必须相同：目标库要跑到导出时的迁移版本（`--migrate` 跑到最新；若导出之后又加了迁移，要先用旧版本恢复、再迁移）。

## 导哪些表、为什么

按水位**增量**的四张（只增不改、会长得很大）：

| 表 | 增量条件 | 为什么 |
|---|---|---|
| `changesets` | 每条线 `seq > 上次水位` | 变更日志本体；按线加 refs 行锁顺序提交，`seq` 不会晚到 |
| `changeset_files` | 同上 | 重算区间表的唯一来源 |
| `audit_log` | `id > 上次水位` | 操作记录链；`id` 在 `audit_chain_head` 行锁下分配，不会晚到 |
| `paths` | `path_id > 上次水位`，**外加**新变更集和所有草稿用到的路径及其所有上级目录 | 区间表和草稿都按 `path_id` 引用；`paths` 在合入事务外插入，小号可能晚提交，所以补上被引用的那些，恢复时 `ON CONFLICT DO NOTHING` 去重 |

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
| `webhooks` | 订阅和投递游标 |
| `merge_rules`、`retention_rule_sets`、`retention_rules` | 由 `.hum/merge.yaml` 编译来的规则；能从内容重算但要读对象存储、跑解析器，量小，直接导 |
| `git_map`、`git_commits` | git 提交到变更集的映射、导入提交的原始元数据（12.2，要永久保留，按 sha 重建旧提交）；`git_map` 的导出行会补旧 seq，没有单调列，所以整表 |
| `pruned_ranges`、`retention_progress` | 保留策略回收过的范围（重算区间表后要据此删掉已回收的区间）和进度 |
| `bridge_jobs` | 导入/导出作业的状态和进度 |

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

在一个事务里：核 schema 版本、核目标库是空的（只允许 0001 的三行种子：main、根目录、空审计链头，会被换掉）→ 按依赖顺序导入（整表的取链上最后一次，增量的取链上每一次）→ `Rebuild` → 把 `paths`、`outbox` 的 identity 序列推到已有最大值之后 → 提交。出错整体回滚。

## 已知限制

- 整表导出的表每次都全量，`blobs`、`draft_file_revs`、`git_commits` 大了以后增量导出也不小；要再省就得给它们加单调列（要改表，归 contract）。
- 导出在一个 REPEATABLE READ 只读事务里读完所有表，表很大时这个事务会开得久（16.7 说的长事务问题）；建议在只读副本上跑。
- 重算在内存里放 `paths` 全表、`blobs` 的大小和每条线的活区间，千万级路径要几 GB 内存。
- 同一前缀不支持多个导出并发写 `index.json`。
- 冷备 git bundle（16.3 表里第四行）和每月演练里「和 bundle 头比树哈希」不在这里做。
