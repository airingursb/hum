# 保留策略回收：对象存储配置和恢复手册

回收作业（设计稿 6.13，v0.2）会删掉超出保留范围的旧版本：先删区间行，宽限期过后再删对象存储里的内容。本文写部署方要做的两件事：

1. 对象存储开了版本保留时，给旧版本配生命周期规则，否则回收不省空间（第 1 节）。
2. 保留规则配错、回收了不该回收的版本时，怎么停下来、怎么恢复（第 2 节）。

依据：提案「保留策略回收作业（v0.2）」的 Q10、Q14、4.1、4.4、4.7，设计稿 16.3。本文写的管理接口、`hum retention` 命令、`HUM_RETENTION*` 变量、`retention_queue` 表和 `repos.retention_hold_*` 列随回收作业一起上线（表和列随 R2 迁移 `0003_retention_prune.sql`），在那之前的版本里没有。

## 1. 对象存储旧版本的生命周期规则

**结论**：对象存储开了版本保留（16.3 要求开），就要给 `blobs/` 前缀配一条「非当前版本保留 N 天后清除」的规则。N 不能小于 PG 备份能恢复到的最远天数，建议取「回收宽限期 + 这个天数」，推荐 30 天。用本地目录（`HUM_FS_DIR`）的部署不适用本节。

### 1.1 为什么要配

- humd 删对象时发的是不带版本号的 `DELETE`（`internal/store/s3store.go` 的 `Delete`）。桶开了版本保留时，这个请求只加一个删除标记，原来的内容变成「非当前版本」，仍然占空间、仍然计费。
- 不配规则，回收作业删掉的内容一直留在桶里，回收省不下空间。
- 关掉版本保留也不行：16.3 靠版本保留找回误删，第 2.4 节的恢复也靠它。

### 1.2 N 怎么选

记：

- G：回收宽限期，`HUM_RETENTION_GRACE`，默认 7 天。区间行删掉以后至少再过 G 才删对象。
- W：PG 能恢复到的最远时间点距今的天数。按时间点恢复（PITR）就是 WAL 归档保留的天数；只有逻辑备份（#113）就是最老那份备份的天数。取两者中大的。

必要条件是 **N ≥ W**。建议取 **N = G + W**，推荐 30 天（和草稿恢复窗口一致），W 超过 23 天时按公式调大。

理由：

1. N ≥ W 是必要条件。PG 恢复到 W 天内的某个时间点，那时库里引用的内容，对象可能在那之后被删了；恢复后 `blobs.reclaimed_at` 是空的，读的时候要能取到对象（做法见第 2.6 节）。删对象到现在不超过 W 天，所以 N ≥ W 就能找回。
2. G + W 是保守取值，多出的 G 是余量。规则配错常常是过了一段时间才发现的，发现以后还要拿 PG 备份对比哪些版本被删、再去对象存储取回，这些都要时间。
3. S3 的生命周期规则按天执行，满 N 天的旧版本实际被清除可能再晚一天左右。这只会多留，不会提前删，不影响上面的下限。
4. N 越大越安全，代价是被回收的内容多占 N 天空间。按成本调，不要小于 W。

### 1.3 S3 的配置

规则只管 `blobs/` 前缀。同一个桶里的其它东西（逻辑备份、冷备 bundle、审计锚点文件，见 16.2、13.10）要不要清旧版本、留多久，单独定，不要被这条规则带走。

1. 确认桶开了版本保留：

   ```sh
   aws s3api get-bucket-versioning --bucket "$BUCKET"
   # {"Status": "Enabled"}；没开就先开：
   aws s3api put-bucket-versioning --bucket "$BUCKET" \
     --versioning-configuration Status=Enabled
   ```

2. 写规则文件 `lifecycle.json`（N = 30 的例子）：

   ```json
   {
     "Rules": [
       {
         "ID": "hum-blobs-noncurrent",
         "Status": "Enabled",
         "Filter": { "Prefix": "blobs/" },
         "NoncurrentVersionExpiration": { "NoncurrentDays": 30 },
         "Expiration": { "ExpiredObjectDeleteMarker": true }
       }
     ]
   }
   ```

   - `NoncurrentVersionExpiration.NoncurrentDays`：从对象变成非当前版本（也就是 humd 删它）那天起算，满 N 天清除。
   - `ExpiredObjectDeleteMarker`：旧版本都清掉以后，只剩一个删除标记的，把标记也删掉，免得 `ListObjectVersions` 越来越慢。

3. 应用规则。`put-bucket-lifecycle-configuration` 会**整体替换**桶上已有的规则，桶上原来有规则的，先取出来合进同一个文件：

   ```sh
   aws s3api get-bucket-lifecycle-configuration --bucket "$BUCKET"   # 先看已有的
   aws s3api put-bucket-lifecycle-configuration --bucket "$BUCKET" \
     --lifecycle-configuration file://lifecycle.json
   ```

   兼容 S3 的实现（自建的对象存储、各家云的 S3 兼容接口）加 `--endpoint-url <地址>`。

4. 验证。对兼容实现这一步不能省，各家对 `NoncurrentVersionExpiration` 的支持程度不一样，有的接受了规则但不执行：

   1. `get-bucket-lifecycle-configuration` 读回来，和写进去的一样。
   2. 在测试桶里配同样的规则，但把 `NoncurrentDays` 设成 1；在 `blobs/` 下写一个对象、删掉它，`list-object-versions --prefix <这个键>` 能看到一个旧版本和一个删除标记。
   3. 两三天后再 `list-object-versions`：旧版本没了，才算这个实现支持这条规则。

MinIO（及用 `mc` 管理的兼容实现）的等价命令：

```sh
mc version enable  ALIAS/BUCKET
mc ilm rule add    ALIAS/BUCKET --prefix "blobs/" --noncurrent-expire-days 30 --expire-delete-marker
mc ilm rule ls     ALIAS/BUCKET
```

本仓 `deploy/docker-compose.yml` 里的 SeaweedFS 是单机试用的，humd 建桶时没开版本保留，删对象就是真删。正式部署用的对象存储按本节配。

### 1.4 本地目录（`HUM_FS_DIR`）

- 不适用本节。`FSStore.Delete` 直接删文件（`internal/store/fsstore.go`），没有旧版本，也就没有生命周期规则可配。
- 后果：宽限期过后被删的内容，只能从文件系统层面的快照或备份找回；没有快照就回不来。
- `HUM_FS_DIR` 只用于开发和单机试用。要开回收作业的部署用对象存储；一定要用本地目录的，自己配文件系统快照，保留天数照 1.2 节的 N 选。

## 2. 规则配错后的恢复手册

**结论**：

1. 发现规则配错，先暂停回收（`POST /api/v1/admin/retention:hold`），再改回规则。
2. 宽限期内（对象还没删），用第 2.3 节的 SQL 把区间行重建出来，内容还在，不用动对象存储。
3. 宽限期过了、还在对象存储旧版本保留期（N 天）内，先按第 2.4 节从旧版本取回对象，再跑第 2.3 节的 SQL。
4. 两者都过了，内容回不来，只剩变更记录和哈希（13.11）。
5. 整库按时间点恢复到回收之前的，库里不知道对象已删，按第 2.6 节批量去掉删除标记。

回收作业默认关（`HUM_RETENTION=off`，Q10 选 B）。打开前的检查清单在第 2.7 节。

### 2.1 时间线

一个版本从「被错误规则匹配」到「回不来」经过这几段（初值，部署可以改）：

| 阶段 | 多长 | 这时候它在哪 | 怎么恢复 |
|---|---|---|---|
| 被替换不到 `HUM_RETENTION_MIN_AGE` | 24h | 区间行还在 | 改回规则即可（合入要 admin，D30） |
| 区间行已删，`blobs.reclaim_after` 还没到 | `HUM_RETENTION_GRACE`，7 天 | `pruned_ranges` 里；对象还在 | 2.2 + 2.3 |
| 对象已删，`blobs.reclaimed_at` 已填 | 对象存储旧版本保留期 N 天 | 对象存储的非当前版本里 | 2.2 + 2.4 + 2.3 |
| 以上都过了 | — | 没有了 | 回不来 |

加规则之前的版本不会被回收（提案 4.6：资格条件要求这一段一直在 `ExportSkip` 规则下），所以配错规则只影响加规则之后、又超出保留范围的那些版本。

### 2.2 先暂停

1. 暂停这个仓的回收。任选一种：

   ```sh
   hum retention hold demo --until 2026-12-31T00:00:00Z --reason "rule misconfigured, restoring"
   ```

   ```sh
   curl -sS -X POST "$HUM_SERVER/api/v1/admin/retention:hold" \
     -H "Authorization: Bearer $HUM_KEY" \
     -H "Idempotency-Key: hold-demo-$(date +%s)" \
     -H "Content-Type: application/json" \
     -d '{"repo":"demo","until":"2026-12-31T00:00:00Z","reason":"rule misconfigured, restoring"}'
   ```

   - 要 admin 钥匙。`until` 留够做完恢复的时间，做完再手动解除，不要等它自己到期。
   - 接口返回时，这个仓没有在途的回收批次，之后的批次在开头就会看到暂停（提案 4.3 第 0 步）。
   - 只要有一个仓在暂停，删内容那一步对**所有仓**整步跳过（提案 4.4 第 1 步）。所以暂停一个仓，就够保证没有任何对象再被删。

2. 管理接口用不了时（比如 humd 起不来、钥匙不在手边），等价办法是把所有 humd 实例的 `HUM_RETENTION` 改成 `off` 后逐个重启。要等**所有**实例都重启完才算停住：还开着的实例会抢到租约 `retention-prune` 接着跑。

   这样停的，所有实例都重启完以后，再在库里给这个仓写上暂停。第 2.3 节第 3 步的写入事务会检查它，没有暂停就不让写：

   ```sql
   UPDATE repos
      SET retention_hold_until  = '2026-12-31T00:00:00Z',
          retention_hold_reason = 'rule misconfigured, restoring'
    WHERE prefix = '/demo/';
   -- 应当更新 1 行
   ```

3. 看状态，确认停住了：

   ```sh
   hum retention status demo     # 或 GET /api/v1/admin/retention?repo=demo
   ```

   `hold_until` 是刚设的时间，`reclaim_pending` 和 `reclaimed` 两个数之后不再变化。

4. 改回规则：改 `/demo/.hum/merge.yaml` 的 `retention:` 段，合入（要 admin）。**必须在解除暂停之前合入**，否则解除后作业会按错的规则再回收一遍。

5. 判断走哪一节：跑第 2.3 节的第 1、2 步（只读）。第 2 步报出有 `reclaimed_at` 不为空的内容，先做第 2.4 节。

### 2.3 宽限期内：重建区间行

做什么：对每个要恢复的 `pruned_ranges` 行（ref `[from_seq, to_seq)`，一个路径），按 `changeset_files` 里这段时间内这个路径的每一次改动，重建一行 `path_versions`；然后删掉这一行 `pruned_ranges`，清掉这些内容的 `blobs.reclaim_after`。

涉及的表和列（`migrations/0001_init.sql`，`retention_queue` 和 `repos.retention_hold_*` 随 R2 迁移）：

| 表 | 用到的列 | 读还是写 |
|---|---|---|
| `repos` | `repo_id, prefix, retention_hold_until` | 读：确认在暂停，`FOR SHARE` 锁住这一行 |
| `retention_rule_sets` | `repo_id, source_seq, rule_count, created_at` | 读：找错误规则集的 `source_seq` |
| `pruned_ranges` | `ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, last_at, rule_set_seq, pruned_at` | 读，删行 |
| `paths` | `path_id, path` | 读：按仓前缀选路径 |
| `changeset_files` | `ref_id, seq, path_id, op, new_blob, new_mode` | 读：每个版本的内容哈希和权限位 |
| `blobs` | `sha256, level, size, reclaim_after, reclaimed_at, purged_at` | 读 `size`；写 `reclaim_after` |
| `path_versions` | `ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size` | 插行 |

不用动的：`dir_versions`（回收不删目录行，提案 4.7）、`changesets`、`changeset_files`、`audit_log`（回收一行都不删，13.10）。

前提：

- 第 2.2 节的暂停已经生效，而且离到期还有一小时以上。回收批次和这里的事务都改 `pruned_ranges`，暂停保证两边不会同时改。第 3 步的事务开头会检查这一条，并用 `FOR SHARE` 锁住 `repos` 那一行：和回收作业每批开头（提案 4.3 第 0 步）一样，`hold`、`release` 改 `repos` 的那条 `UPDATE` 要等恢复事务结束，事务进行中暂停不会被解除或改短。
- 合入可以照常进行：合入只改 `to_seq IS NULL` 的当前行（`pgcore/merge.go`），这里只插已结束的行。
- 先在一份恢复出来的库（PITR 或 #113 逻辑备份）上整个演练一遍，再到正式库上做。

用 `psql` 跑。所有写操作在一个事务里，任何一条检查失败整个事务回滚、什么都不改。

1. 设参数，选出要恢复的段（只读，可以先单独跑看结果）。

   先找错误规则集。2.2 第 4 步改回的那一套是最新一行，它下面那一行是配错的；连着配错了几次的，取最早配错的那一行：

   ```sql
   \set ON_ERROR_STOP on
   -- repos.prefix，带结尾的 /
   \set repo_prefix '/demo/'

   SELECT s.source_seq, s.rule_count, s.created_at
     FROM retention_rule_sets s
     JOIN repos r ON r.repo_id = s.repo_id
    WHERE r.prefix = :'repo_prefix'
    ORDER BY s.source_seq DESC
    LIMIT 5;
   ```

   用那一行的 `source_seq` 和 `created_at` 设参数，选出要恢复的段：

   ```sql
   -- 错误规则集的 source_seq
   \set bad_rule_seq 42
   -- 错误规则集的 created_at，略往前取
   \set pruned_since '2026-12-18T00:00:00Z'

   SELECT p.path, pr.from_seq, pr.to_seq, pr.change_count,
          pr.rule_set_seq, pr.last_at, pr.pruned_at
     FROM pruned_ranges pr
     JOIN paths p ON p.path_id = pr.path_id
    WHERE pr.ref_id = 1                              -- main；legacy/* 不回收（D32）
      AND starts_with(p.path, :'repo_prefix')
      AND (pr.rule_set_seq >= :bad_rule_seq
           OR pr.pruned_at >= :'pruned_since'
           OR pr.last_at   >= :'pruned_since')
    ORDER BY p.path, pr.from_seq;
   ```

   - 只想恢复部分路径的，在 `WHERE` 里加 `AND p.path LIKE '/demo/logs/%'` 这类条件。第 2、3 步的条件要跟着一起改。
   - 为什么不只按 `pruned_at` 筛：回收接着上一段的尾巴时，不另起一行，而是把那一行的 `to_seq` 往后挪、`change_count` 加上去（设计稿 6.13「数据模型」）。0001 的注释只说 `last_at` 是「最后一个被回收的版本的时间」，没说接段时 `pruned_at` 改不改；按不改算，被错误规则接长的老段 `pruned_at` 还是第一次回收的时间，只按它筛会漏掉。
   - 为什么不只按 `last_at` 筛：`last_at` 是那个版本的变更集时间，不是回收的时间。规则收紧（比如 `keep_versions` 从 20 改成 1）会回收错误规则合入之前写的版本，这些段的 `last_at` 早于 `pruned_since`。
   - 三个条件选中的都是错误规则合入之后新写或接长过的段：`rule_set_seq` 不小于 `bad_rule_seq`，说明那次回收用的是错误规则集或之后的；`pruned_at`、`last_at` 不早于 `pruned_since`，说明是那之后回收的。所以取并集，不会多选只按正确规则回收过的段。
   - 仍可能漏的情况：接段时 `pruned_at`、`rule_set_seq` 都不更新，而且新接上的版本都写于错误规则合入之前。核对办法：在恢复到错误规则合入之前的库上导出 `pruned_ranges` 的 `(path_id, from_seq, to_seq)`，和正式库比，`to_seq` 变了的行也要恢复，把它们的 `path_id` 加进条件。
   - 相邻的段会合并成一行，一行 `pruned_ranges` 可能一部分是更早按正确规则回收的。这种行整行恢复，第 2 步会检查它的内容是否都还在；更早那部分的内容已经删了的，第 2 步会报出来。

2. 检查（不改数据，最后 `ROLLBACK`）：列出这些段里每个版本，以及内容是否还在。PG 的只读事务里不能建临时表，所以这里用普通 `BEGIN`，靠最后的 `ROLLBACK` 保证什么都不留：

   ```sql
   BEGIN;

   CREATE TEMP TABLE restore_ranges ON COMMIT DROP AS
   SELECT pr.*
     FROM pruned_ranges pr
     JOIN paths p ON p.path_id = pr.path_id
    WHERE pr.ref_id = 1
      AND starts_with(p.path, :'repo_prefix')
      AND (pr.rule_set_seq >= :bad_rule_seq
           OR pr.pruned_at >= :'pruned_since'
           OR pr.last_at   >= :'pruned_since');

   -- 每个版本一行：from = 这次改动的 seq，to = 下一次改动的 seq 或段尾
   CREATE TEMP TABLE restore_rows ON COMMIT DROP AS
   SELECT r.ref_id, r.path_id,
          cf.seq                                         AS from_seq,
          coalesce(lead(cf.seq) OVER w, r.to_seq)        AS to_seq,
          r.parent_id, r.name_fold,
          cf.new_blob                                    AS blob,
          cf.new_mode                                    AS mode,
          cf.op,
          r.from_seq                                     AS range_from
     FROM restore_ranges r
     JOIN changeset_files cf
       ON cf.ref_id  = r.ref_id
      AND cf.path_id = r.path_id
      AND cf.seq >= r.from_seq
      AND cf.seq <  r.to_seq
   WINDOW w AS (PARTITION BY r.ref_id, r.path_id, r.from_seq ORDER BY cf.seq);

   -- 内容状态：missing_row = blobs 里没有这一行；reclaimed = 对象已删，要走 2.4
   SELECT encode(x.blob, 'hex') AS sha256,
          b.level, b.reclaim_after, b.reclaimed_at, b.purged_at,
          CASE WHEN b.sha256 IS NULL        THEN 'missing_row'
               WHEN b.purged_at IS NOT NULL THEN 'purged'
               WHEN b.reclaimed_at IS NOT NULL THEN 'reclaimed'
               ELSE 'ok' END AS state
     FROM (SELECT DISTINCT blob FROM restore_rows) x
     LEFT JOIN blobs b ON b.sha256 = x.blob
    ORDER BY state, sha256;

   -- 要从对象存储取回的对象（第 2.4 节用），写进 reclaimed-objects.txt，
   -- 每行：sha256 十六进制、level、compression、对象键
   \pset tuples_only on
   \pset format unaligned
   \pset fieldsep ' '
   \o reclaimed-objects.txt
   SELECT e.h, b.level, b.compression,
          'blobs/l' || b.level || '/' || substr(e.h, 1, 2) || '/' || substr(e.h, 3, 2) || '/' || e.h
            || CASE WHEN b.compression = 1 THEN '.zst' ELSE '' END
     FROM blobs b
     CROSS JOIN LATERAL (SELECT encode(b.sha256, 'hex') AS h) e
    WHERE b.sha256 IN (SELECT DISTINCT blob FROM restore_rows)
      AND b.reclaimed_at IS NOT NULL
      AND b.purged_at IS NULL
    ORDER BY b.reclaimed_at, e.h;
   \o
   \pset format aligned
   \pset tuples_only off

   ROLLBACK;
   ```

   - 全是 `ok`：直接做第 3 步。`reclaimed-objects.txt` 是空的。
   - 有 `reclaimed`：先做第 2.4 节，把这些对象取回、清掉 `reclaimed_at`，再回来从第 2 步重跑。
   - 有 `purged`：管理员彻底删除过（13.9），不恢复，在第 1 步的条件里把这些路径排除。
   - 有 `missing_row`：不应该出现，停下来查。

3. 写入事务：

   ```sql
   BEGIN;

   -- 锁住仓那一行（FOR SHARE，和回收作业 4.3 第 0 步一样）：
   -- hold、release 的 UPDATE repos 要等这个事务结束
   SELECT repo_id, retention_hold_until
     FROM repos
    WHERE prefix = :'repo_prefix'
      FOR SHARE;

   CREATE TEMP TABLE restore_repo ON COMMIT DROP AS
   SELECT repo_id, retention_hold_until
     FROM repos
    WHERE prefix = :'repo_prefix';

   -- 这个仓必须在暂停，而且离到期还有一小时以上，否则回滚
   DO $$
   DECLARE n bigint;
   BEGIN
     SELECT count(*) INTO n FROM restore_repo;
     IF n <> 1 THEN RAISE EXCEPTION 'repo_prefix matches % repos', n; END IF;
     SELECT count(*) INTO n FROM restore_repo
      WHERE retention_hold_until IS NULL
         OR retention_hold_until <= now() + interval '1 hour';
     IF n > 0 THEN
       RAISE EXCEPTION 'repo is not held for at least another hour: hold it first (2.2)';
     END IF;
   END $$;

   -- 锁住要恢复的 pruned_ranges 行，再按同样的条件取出来
   SELECT count(*) AS locked_ranges
     FROM (SELECT 1
             FROM pruned_ranges pr
             JOIN paths p ON p.path_id = pr.path_id
            WHERE pr.ref_id = 1
              AND starts_with(p.path, :'repo_prefix')
              AND (pr.rule_set_seq >= :bad_rule_seq
                   OR pr.pruned_at >= :'pruned_since'
                   OR pr.last_at   >= :'pruned_since')
              FOR UPDATE OF pr) l;

   CREATE TEMP TABLE restore_ranges ON COMMIT DROP AS
   SELECT pr.*
     FROM pruned_ranges pr
     JOIN paths p ON p.path_id = pr.path_id
    WHERE pr.ref_id = 1
      AND starts_with(p.path, :'repo_prefix')
      AND (pr.rule_set_seq >= :bad_rule_seq
           OR pr.pruned_at >= :'pruned_since'
           OR pr.last_at   >= :'pruned_since');

   CREATE TEMP TABLE restore_rows ON COMMIT DROP AS
   SELECT r.ref_id, r.path_id,
          cf.seq                                  AS from_seq,
          coalesce(lead(cf.seq) OVER w, r.to_seq) AS to_seq,
          r.parent_id, r.name_fold,
          cf.new_blob                             AS blob,
          cf.new_mode                             AS mode,
          cf.op,
          r.from_seq                              AS range_from
     FROM restore_ranges r
     JOIN changeset_files cf
       ON cf.ref_id = r.ref_id AND cf.path_id = r.path_id
      AND cf.seq >= r.from_seq AND cf.seq < r.to_seq
   WINDOW w AS (PARTITION BY r.ref_id, r.path_id, r.from_seq ORDER BY cf.seq);

   -- 检查，任何一条不过就报错，整个事务回滚
   DO $$
   DECLARE n bigint;
   BEGIN
     -- a. 每一段的版本数等于 change_count
     SELECT count(*) INTO n FROM restore_ranges r
      WHERE r.change_count <> (SELECT count(*) FROM restore_rows x
                                WHERE x.ref_id = r.ref_id AND x.path_id = r.path_id
                                  AND x.range_from = r.from_seq);
     IF n > 0 THEN RAISE EXCEPTION '% ranges: change_count does not match changeset_files', n; END IF;

     -- b. 每一段的第一个版本从段首开始
     SELECT count(*) INTO n FROM restore_ranges r
      WHERE NOT EXISTS (SELECT 1 FROM restore_rows x
                         WHERE x.ref_id = r.ref_id AND x.path_id = r.path_id
                           AND x.from_seq = r.from_seq);
     IF n > 0 THEN RAISE EXCEPTION '% ranges: no change at from_seq', n; END IF;

     -- c. 段里没有删除，哈希和权限位都有
     SELECT count(*) INTO n FROM restore_rows
      WHERE op = 3 OR blob IS NULL OR mode IS NULL;
     IF n > 0 THEN RAISE EXCEPTION '% rows: delete or missing blob/mode inside a range', n; END IF;

     -- d. 内容都还在：blobs 里有一行没被删除、没被回收
     SELECT count(DISTINCT x.blob) INTO n FROM restore_rows x
      WHERE NOT EXISTS (SELECT 1 FROM blobs b
                         WHERE b.sha256 = x.blob
                           AND b.reclaimed_at IS NULL AND b.purged_at IS NULL);
     IF n > 0 THEN RAISE EXCEPTION '% blobs reclaimed or purged: do 2.4 first', n; END IF;

     -- e. 和现有区间行不重叠
     SELECT count(*) INTO n FROM restore_ranges r
      WHERE EXISTS (SELECT 1 FROM path_versions pv
                     WHERE pv.ref_id = r.ref_id AND pv.path_id = r.path_id
                       AND pv.from_seq < r.to_seq
                       AND (pv.to_seq IS NULL OR pv.to_seq > r.from_seq));
     IF n > 0 THEN RAISE EXCEPTION '% ranges overlap path_versions', n; END IF;
   END $$;

   -- 重建区间行
   INSERT INTO path_versions (ref_id, path_id, from_seq, to_seq,
                              parent_id, name_fold, blob, mode, size)
   SELECT x.ref_id, x.path_id, x.from_seq, x.to_seq,
          x.parent_id, x.name_fold, x.blob, x.mode,
          (SELECT b.size FROM blobs b
            WHERE b.sha256 = x.blob AND b.reclaimed_at IS NULL AND b.purged_at IS NULL
            ORDER BY b.level LIMIT 1)
     FROM restore_rows x;

   -- 删掉对应的 pruned_ranges 行
   DELETE FROM pruned_ranges pr
    USING restore_ranges r
    WHERE pr.ref_id = r.ref_id AND pr.path_id = r.path_id AND pr.from_seq = r.from_seq;

   -- 这些内容又有人引用了，不再等着删
   UPDATE blobs b
      SET reclaim_after = NULL
    WHERE b.sha256 IN (SELECT DISTINCT blob FROM restore_rows)
      AND b.reclaimed_at IS NULL
      AND b.purged_at IS NULL;

   -- 看一眼数字再提交：插入的行数 = 删掉的段的 change_count 之和
   SELECT (SELECT count(*) FROM restore_rows)              AS rows_inserted,
          (SELECT sum(change_count) FROM restore_ranges)   AS changes_in_ranges,
          (SELECT count(*) FROM restore_ranges)            AS ranges_deleted;

   COMMIT;   -- 数字不对就 ROLLBACK
   ```

   - 开头的检查不过（没暂停、暂停不到一小时就到期），先按 2.2 第 1 步把暂停延长，再从 `BEGIN` 重跑。事务里锁着 `repos` 这一行，这时候发 `hum retention hold` 会等到事务结束才返回，所以延长要在事务外做。
   - 每一个 `[from_seq, to_seq)` 首尾和左右保留下来的行正好接上：左边那行的 `to_seq` 是段首，右边那行的 `from_seq` 是段尾，所以不用改别的行。
   - 段里一个版本的 `size` 取 `blobs.size`，同一份内容各级别的 `size` 一样。
   - 这里不写操作记录。操作记录是一条哈希链（13.10），手工插行会让 `hum audit verify` 失败。在 hold 的 `reason` 和工单里记下恢复了哪个仓、哪些段、谁做的。
   - 不用动 `retention_queue`：规则已经改回，作业再处理这些路径时按新规则判，不会再回收。

4. 做完跑校验：

   ```sh
   humverify -full                 # #114 的校验作业：区间表对变更日志、和 pruned_ranges 不重叠、内容在
   hum audit verify                # 变更集链和操作记录链，应当不受影响
   hum cat /demo/<某个恢复的路径> --ref main@<段里的某个 seq>   # 读得到，不再是 410
   hum retention status demo       # pruned_ranges、pruned_changes 减少
   ```

   `humverify` 有任何报错，不要解除暂停，先查清楚。

5. 解除暂停：

   ```sh
   hum retention release demo      # 或 POST /api/v1/admin/retention:release {"repo":"demo"}
   ```

   如果 2.2 第 2 步用的是关闭 `HUM_RETENTION`，这里改回 `on` 并逐个重启。那时在库里写的暂停也要解除：用上面的 `release`，接口还用不了的，在库里清掉：

   ```sql
   UPDATE repos
      SET retention_hold_until = NULL, retention_hold_reason = NULL
    WHERE prefix = '/demo/';
   ```

### 2.4 宽限期过了、还在旧版本保留期内：从对象存储取回

前提：对象存储开了版本保留（第 1 节），对象被删不到 N 天。第 2.2 节的暂停在生效，取回过程中不会有对象再被删。

原则：先核后恢复。只有下载下来、哈希和 `blobs.sha256` 对得上的那个版本才拿来恢复；只对核对通过的对象改库。

1. 要取回的对象清单：第 2.3 节第 2 步已经写进 `reclaimed-objects.txt`，每行 `sha256 十六进制、level、compression、对象键`。键的格式和 `internal/store/objstore.go` 的 `BlobKey` 一致：`blobs/l{level}/{前2位}/{3～4位}/{64位十六进制}[.zst]`，`compression = 1` 的带 `.zst`。

2. 逐个对象核对、恢复。下面的脚本对清单里每个对象做一轮：

   1. `list-object-versions` 列出这个键的全部数据版本和删除标记。可能有多个删除标记、多个非当前版本（被删、又写回同样内容、又被删）。只认键完全相同的，`<哈希>` 和 `<哈希>.zst` 前缀相同，不能混。
   2. 数据版本从新到旧，逐个用 `get-object --version-id` 下载。
   3. `compression = 1` 的先 `zstd -dc` 解压再 `sha256sum`，`compression = 0` 的直接算，和清单里的 `sha256` 比。取第一个对上的版本。
   4. 用这个版本恢复：它上面没有更新的数据版本（正好压在最上面的一个或几个删除标记下面），就删掉这些删除标记；否则用 `copy-object --copy-source "bucket/key?versionId=<id>"` 把它复制成新的当前版本。
   5. 再下载当前版本核一遍，对上才算取回，写进 `restored-objects.txt`。

   ```bash
   #!/usr/bin/env bash
   # 用法：BUCKET=<桶> bash restore-objects.sh reclaimed-objects.txt
   # 兼容 S3 的实现另设 AWS_ENDPOINT_URL=<地址>（aws cli 2.13 起认这个变量）。
   # 输入每行：<sha256 十六进制> <level> <compression> <对象键>
   # 输出：restored-objects.txt 每行 <sha256> <level>：核对通过、已是当前版本
   #       lost-objects.txt     每行 <sha256> <level> <对象键>：没有一个版本核得过（2.5）
   set -euo pipefail
   : "${BUCKET:?set BUCKET}"
   in=${1:?usage: restore-objects.sh reclaimed-objects.txt}
   work=$(mktemp -d)
   trap 'rm -rf "$work"' EXIT
   : > restored-objects.txt
   : > lost-objects.txt

   # check KEY COMPRESSION SHA256 [VERSION_ID]
   # 下载这个版本（不给版本号就是当前版本），compression = 1 的先解压，
   # 算 sha256 和 blobs.sha256 比，对上返回 0。
   check() {
     local got
     rm -f "$work/obj"
     aws s3api get-object --bucket "$BUCKET" --key "$1" \
       ${4:+--version-id "$4"} "$work/obj" > /dev/null 2>&1 || return 1
     if [ "$2" = 1 ]; then
       got=$(zstd -dcq "$work/obj" | sha256sum) || return 1
     else
       got=$(sha256sum < "$work/obj")
     fi
     [ "${got%% *}" = "$3" ]
   }

   # list KEY Versions|DeleteMarkers
   # 这个键（整键相同才算）的数据版本或删除标记，每行「LastModified VersionId」，新的在前。
   # 列不出来（网络、权限）就整个脚本退出，不当成「回不来」。
   list() {
     local out
     out=$(aws s3api list-object-versions --bucket "$BUCKET" --prefix "$1" \
             --query "$2[?Key=='$1'].[LastModified,VersionId]" --output text) || exit 1
     printf '%s\n' "$out" | grep -v -e '^None$' -e '^$' | sort -r || true
   }

   while read -r sha level comp key <&3; do
     [ -n "${key:-}" ] || continue
     ok=0
     for round in 1 2 3; do
       list "$key" Versions > "$work/versions"
       list "$key" DeleteMarkers > "$work/markers"

       # 数据版本从新到旧逐个下载核对，取第一个对上的
       cand='' cand_at=''
       while read -r at vid <&4; do
         if check "$key" "$comp" "$sha" "$vid"; then cand=$vid cand_at=$at; break; fi
       done 4< "$work/versions"
       [ -n "$cand" ] || break

       # 上面没有更新的数据版本：删掉压在它上面的删除标记（只删删除标记的版本号）
       if ! awk -v t="$cand_at" '$1 > t {f = 1} END {exit !f}' "$work/versions"; then
         awk -v t="$cand_at" '$1 > t {print $2}' "$work/markers" > "$work/above"
         while read -r mid <&4; do
           aws s3api delete-object --bucket "$BUCKET" --key "$key" \
             --version-id "$mid" > /dev/null
         done 4< "$work/above"
       fi

       # 上面有更新的数据版本，或删了标记当前版本仍不对：复制成新的当前版本
       if ! check "$key" "$comp" "$sha"; then
         aws s3api copy-object --bucket "$BUCKET" --key "$key" \
           --copy-source "$BUCKET/$key?versionId=$cand" > /dev/null
       fi

       # 当前版本核对通过才算取回；不过就重新列一遍再来
       if check "$key" "$comp" "$sha"; then ok=1; break; fi
     done
     if [ "$ok" = 1 ]; then
       echo "$sha $level" >> restored-objects.txt
     else
       echo "$sha $level $key" >> lost-objects.txt
     fi
   done 3< "$in"

   wc -l restored-objects.txt lost-objects.txt
   ```

   - `delete-object --version-id` 只会拿到删除标记的版本号。手工做时也一样：`--version-id` 写成数据版本的版本号，会把内容本身永久删掉。
   - 多次删除叠加：同一个键上可能压着几个删除标记，只删最上面那个，`head-object` 仍是 404。脚本一次删掉核对通过的版本之上的全部删除标记，删完再核当前版本；还不对（比如列的时候又多出一个标记），重新列、重新核，最多三轮。手工做也照这个办：重复「列版本、下载核对、删它上面的标记」，直到当前版本是核对通过的真实版本。
   - 一个版本都核不过（只剩删除标记、什么都没有、或者剩下的版本内容对不上）的，进 `lost-objects.txt`，属于第 2.5 节「回不来」。把用到它们的路径从第 2.3 节第 1 步的条件里排除。
   - `copy-object` 单次最多复制 5 GB，更大的对象用分段复制（`create-multipart-upload` + `upload-part-copy`）。
   - MinIO 用 `mc`：`mc ls --versions ALIAS/BUCKET/<键>` 列版本，`mc cat --version-id <id> ALIAS/BUCKET/<键>` 下载核对，`mc rm --version-id <删除标记的版本号> ALIAS/BUCKET/<键>` 删标记，`mc cp --version-id <id> ALIAS/BUCKET/<键> ALIAS/BUCKET/<键>` 复制成当前版本。也可以给 aws cli 设 `AWS_ENDPOINT_URL` 直接跑上面的脚本。

3. 只对 `restored-objects.txt` 里的对象，在库里清掉回收标记。更新的行数和文件行数对不上就回滚：

   ```sql
   \set ON_ERROR_STOP on
   BEGIN;

   CREATE TEMP TABLE restored (sha256_hex text, level smallint) ON COMMIT DROP;
   \copy restored FROM 'restored-objects.txt' WITH (FORMAT text, DELIMITER ' ')

   DO $$
   DECLARE want bigint; got bigint;
   BEGIN
     SELECT count(DISTINCT (sha256_hex, level)) INTO want FROM restored;
     UPDATE blobs b
        SET reclaimed_at = NULL, reclaim_after = NULL
       FROM restored r
      WHERE b.sha256 = decode(r.sha256_hex, 'hex')
        AND b.level = r.level
        AND b.reclaimed_at IS NOT NULL;
     GET DIAGNOSTICS got = ROW_COUNT;
     IF got <> want THEN
       RAISE EXCEPTION 'updated % blobs, restored-objects.txt has %', got, want;
     END IF;
     RAISE NOTICE 'cleared reclaimed_at on % blobs', got;
   END $$;

   COMMIT;
   ```

   `lost-objects.txt` 里的对象不要写进来。清掉了 `reclaimed_at` 但对象不在，读这个版本会报 503，`humverify` 会报内容缺失。

4. 回到第 2.3 节，从第 2 步重跑，这时应当全是 `ok`（排除掉的路径不算）。

### 2.5 回不来的情况

- 对象删了超过 N 天（或桶没开版本保留、用的是 `HUM_FS_DIR` 又没有快照）：内容没了。
- 还剩下的：`changesets`、`changeset_files` 一行不删，谁在什么时候改了这个路径、每一版的哈希都还在（13.11）；读这个版本回 410 `VERSION_PRUNED`。
- 冷备 git bundle 里也没有：保留策略下的路径在导出时就跳过了（12.11 第 7 条）。

### 2.6 整库按时间点恢复以后：批量去掉删除标记

PG 整库按时间点恢复（PITR）或从逻辑备份恢复到时间点 T0，而 T0 之后回收作业删过对象：恢复出来的库里，这些内容的 `blobs.reclaimed_at` 是空的，区间行也在，库认为对象还在；对象存储里它们压在删除标记下面，读的时候报 503，`humverify` 报内容缺失。对象被删不到 N 天的，按下面去掉删除标记。

1. 恢复出来的库上起 humd 时，所有实例先设 `HUM_RETENTION=off`，做完本节再打开。恢复出来的库里有 `reclaim_after` 已经过了的内容，一打开，删内容那一步会接着删。

2. 列出 T0 之后产生的、`blobs/` 下的删除标记，按键去重，拆成第 2.4 节脚本要的格式（`sha256 level compression 键`）：

   ```sh
   # T0，UTC，到秒
   SINCE=2026-12-18T00:00:00
   aws s3api list-object-versions --bucket "$BUCKET" --prefix blobs/ --output text \
       --query 'DeleteMarkers[].[LastModified,Key]' \
     | awk -v t="$SINCE" '$1 != "None" && substr($1, 1, 19) >= t {print $2}' \
     | sort -u \
     | awk -F/ '{h = $5; c = 0; if (h ~ /\.zst$/) {sub(/\.zst$/, "", h); c = 1}
                 print h, substr($2, 2), c, $0}' > marked-objects.txt
   wc -l marked-objects.txt
   ```

   桶大时这一步要翻很多页，aws cli 会自动翻完。`LastModified` 在 text 输出里是 UTC 的 ISO 时间，按前 19 个字符和 `SINCE` 比。

3. 和恢复出来的库对一遍，只留库里认为对象还在的（`reclaimed_at`、`purged_at` 都是空的）。T0 之前就回收了的，库里 `reclaimed_at` 有值，不在结果里，不去动它：

   ```sql
   \set ON_ERROR_STOP on
   BEGIN;

   CREATE TEMP TABLE marked (sha256_hex text, level smallint, compression smallint, object_key text)
     ON COMMIT DROP;
   \copy marked FROM 'marked-objects.txt' WITH (FORMAT text, DELIMITER ' ')

   \pset tuples_only on
   \pset format unaligned
   \pset fieldsep ' '
   \o pitr-objects.txt
   SELECT m.sha256_hex, m.level, m.compression, m.object_key
     FROM marked m
     JOIN blobs b
       ON b.sha256 = decode(m.sha256_hex, 'hex')
      AND b.level = m.level
      AND b.compression = m.compression
    WHERE b.reclaimed_at IS NULL
      AND b.purged_at IS NULL
    ORDER BY m.object_key;
   \o
   \pset format aligned
   \pset tuples_only off

   ROLLBACK;
   ```

4. 用第 2.4 节第 2 步的脚本处理 `pitr-objects.txt`：逐个下载核对，核对通过的删掉压在上面的删除标记（或复制成当前版本）：

   ```sh
   BUCKET=<桶> bash restore-objects.sh pitr-objects.txt
   ```

   这里**不跑** 2.4 第 3 步：库里 `reclaimed_at` 本来就是空的。

5. `lost-objects.txt` 不是空的：这些内容在 T0 之后被删、又超过了 N 天，或者核不过，回不来（2.5）。库里仍认为它们在，读会报 503；记进工单，`humverify -full` 会把它们列出来。
6. 跑 `humverify -full`，没有内容缺失（或只剩第 5 步记下的那些），再按第 2.2 节第 4 步确认规则是对的，然后打开 `HUM_RETENTION`。

### 2.7 打开回收作业前的检查清单

回收作业默认关（`HUM_RETENTION=off`，Q10 选 B）。v0.1 已经能配保留规则并编译入库，只是不回收；升级到 v0.2 后一打开，这些规则下已经超出保留范围的旧版本会被批量回收。打开前逐条确认：

1. humd 已升级到带回收作业的版本，迁移 `0003_retention_prune.sql` 已跑（`HUM_MIGRATE=auto` 启动时自动跑）。这个迁移里有两个 `ALTER TABLE`（`retention_progress`、`repos`），要拿 `ACCESS EXCLUSIVE` 锁：库里有长事务时它会排队，排队期间对 `repos` 的读写都被挡住，humd 的请求跟着卡住。在低峰执行，执行前用 `pg_stat_activity` 看一眼有没有跑了很久的事务。
2. 对象存储：版本保留已开，第 1.3 节的规则已配，并按第 1.3 节第 4 步验证过。用 `HUM_FS_DIR` 的，确认有文件系统快照，或接受宽限期过后删掉的内容回不来。
3. 定好 N：查清 PG 的 PITR 保留天数和逻辑备份保留天数，记两者中大的为 W。N 不能小于 W，建议取 `HUM_RETENTION_GRACE` + W（第 1.2 节）。
4. `HUM_RETENTION_MIN_AGE`、`HUM_RETENTION_GRACE` 用默认值（24h、7 天）或更大。0 只用于测试。
5. 列出每个仓当前生效的规则，让仓的负责人逐条确认：

   ```sql
   SELECT r.name AS repo, rr.source_seq, rr.ord, rr.pattern,
          rr.keep_versions, rr.keep_days
     FROM repos r
     JOIN LATERAL (SELECT max(source_seq) AS seq
                     FROM retention_rule_sets s
                    WHERE s.repo_id = r.repo_id) head ON head.seq IS NOT NULL
     JOIN retention_rules rr
       ON rr.repo_id = r.repo_id AND rr.source_seq = head.seq
    ORDER BY r.name, rr.ord;
   ```

   最新一套 `rule_count = 0` 的仓（规则段已删）不会出现在结果里，也不会被回收。

6. 正在迁移回退窗口里的仓（12.9），先 `hum retention hold` 到窗口结束。
7. 打开前跑一遍 `humverify -full` 和 `hum audit verify`，都通过，留作回收前的基线。
8. 在一份恢复出来的库上把第 2.3 节演练一遍，确认 SQL 在这个版本的表结构上能跑。
9. 所有 humd 实例设 `HUM_RETENTION=on`，逐个重启。之后第一天看 `hum retention status <仓>` 和 humd 日志：`pruned_ranges` 增长的仓和规则对得上；宽限期（7 天）到之前，任何意外都可以按第 2.3 节恢复。
