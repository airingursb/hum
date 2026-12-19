# 保留策略回收：对象存储配置和恢复手册

回收作业（设计稿 6.13，v0.2）会删掉超出保留范围的旧版本：先删区间行，宽限期过后再删对象存储里的内容。本文写部署方要做的两件事：

1. 对象存储开了版本保留时，给旧版本配生命周期规则，否则回收不省空间（第 1 节）。
2. 保留规则配错、回收了不该回收的版本时，怎么停下来、怎么恢复（第 2 节）。

依据：提案「保留策略回收作业（v0.2）」的 Q10、Q14、4.1、4.4、4.7，设计稿 16.3。本文写的管理接口、`hum retention` 命令、`HUM_RETENTION*` 变量、`retention_queue` 表和 `repos.retention_hold_*` 列随回收作业一起上线（表和列随 R2 迁移 `0003_retention_prune.sql`），在那之前的版本里没有。

## 1. 对象存储旧版本的生命周期规则

**结论**：对象存储开了版本保留（16.3 要求开），就要给 `blobs/` 前缀配一条「非当前版本保留 N 天后清除」的规则。N 至少取「回收宽限期 + PG 备份能恢复到的最远天数」，推荐 30 天。用本地目录（`HUM_FS_DIR`）的部署不适用本节。

### 1.1 为什么要配

- humd 删对象时发的是不带版本号的 `DELETE`（`internal/store/s3store.go` 的 `Delete`）。桶开了版本保留时，这个请求只加一个删除标记，原来的内容变成「非当前版本」，仍然占空间、仍然计费。
- 不配规则，回收作业删掉的内容一直留在桶里，回收省不下空间。
- 关掉版本保留也不行：16.3 靠版本保留找回误删，第 2.4 节的恢复也靠它。

### 1.2 N 怎么选

记：

- G：回收宽限期，`HUM_RETENTION_GRACE`，默认 7 天。区间行删掉以后至少再过 G 才删对象。
- W：PG 能恢复到的最远时间点距今的天数。按时间点恢复（PITR）就是 WAL 归档保留的天数；只有逻辑备份（#113）就是最老那份备份的天数。取两者中大的。

要求 **N ≥ G + W**，推荐取 30 天（和草稿恢复窗口一致），W 超过 23 天时按公式调大。

理由：

1. PG 恢复到 W 天内的某个时间点，那时库里引用的内容，对象可能在那之后被删了；恢复后 `blobs.reclaimed_at` 是空的，读的时候要能取到对象。删对象到现在不超过 W 天，所以 N ≥ W 就能找回。
2. 规则配错常常是过了一段时间才发现的。从区间行被删开始算，内容在宽限期内还在原处（第 2.3 节），宽限期过后还在旧版本里留 N 天（第 2.4 节）。N 再加上 G，是给「发现晚了、又要从 PG 备份对比哪些版本被删」留出余量。
3. N 越大越安全，代价是被回收的内容多占 N 天空间。按成本调，不要小于 G + W。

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

回收作业默认关（`HUM_RETENTION=off`，Q10 选 B）。打开前的检查清单在第 2.6 节。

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
| `pruned_ranges` | `ref_id, path_id, from_seq, to_seq, parent_id, name_fold, change_count, rule_set_seq, pruned_at` | 读，删行 |
| `paths` | `path_id, path` | 读：按仓前缀选路径 |
| `changeset_files` | `ref_id, seq, path_id, op, new_blob, new_mode` | 读：每个版本的内容哈希和权限位 |
| `blobs` | `sha256, level, size, reclaim_after, reclaimed_at, purged_at` | 读 `size`；写 `reclaim_after` |
| `path_versions` | `ref_id, path_id, from_seq, to_seq, parent_id, name_fold, blob, mode, size` | 插行 |

不用动的：`dir_versions`（回收不删目录行，提案 4.7）、`changesets`、`changeset_files`、`audit_log`（回收一行都不删，13.10）。

前提：

- 第 2.2 节的暂停已经生效。回收批次和这里的事务都改 `pruned_ranges`，暂停保证两边不会同时改。
- 合入可以照常进行：合入只改 `to_seq IS NULL` 的当前行（`pgcore/merge.go`），这里只插已结束的行。
- 先在一份恢复出来的库（PITR 或 #113 逻辑备份）上整个演练一遍，再到正式库上做。

用 `psql` 跑。所有写操作在一个事务里，任何一条检查失败整个事务回滚、什么都不改。

1. 设参数，选出要恢复的段（只读，可以先单独跑看结果）：

   ```sql
   \set ON_ERROR_STOP on
   -- repos.prefix，带结尾的 /
   \set repo_prefix '/demo/'
   -- 错误规则合入的时间，略往前取
   \set pruned_since '2026-12-18T00:00:00Z'

   SELECT p.path, pr.from_seq, pr.to_seq, pr.change_count,
          pr.rule_set_seq, pr.pruned_at
     FROM pruned_ranges pr
     JOIN paths p ON p.path_id = pr.path_id
    WHERE pr.ref_id = 1                              -- main；legacy/* 不回收（D32）
      AND starts_with(p.path, :'repo_prefix')
      AND pr.pruned_at >= :'pruned_since'
    ORDER BY p.path, pr.from_seq;
   ```

   - 只想恢复部分路径的，在 `WHERE` 里加 `AND p.path LIKE '/demo/logs/%'` 这类条件。
   - 相邻的段会合并成一行（6.13），一行 `pruned_ranges` 可能一部分是更早按正确规则回收的。这种行整行恢复，第 2 步会检查它的内容是否都还在；更早那部分的内容已经删了的，第 2 步会报出来。

2. 检查（不改数据，最后 `ROLLBACK`）：列出这些段里每个版本，以及内容是否还在。PG 的只读事务里不能建临时表，所以这里用普通 `BEGIN`，靠最后的 `ROLLBACK` 保证什么都不留：

   ```sql
   BEGIN;

   CREATE TEMP TABLE restore_ranges ON COMMIT DROP AS
   SELECT pr.*
     FROM pruned_ranges pr
     JOIN paths p ON p.path_id = pr.path_id
    WHERE pr.ref_id = 1
      AND starts_with(p.path, :'repo_prefix')
      AND pr.pruned_at >= :'pruned_since';
   ```

   ```sql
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

   ROLLBACK;
   ```

   - 全是 `ok`：直接做第 3 步。
   - 有 `reclaimed`：先做第 2.4 节，把这些对象取回、清掉 `reclaimed_at`，再回来从第 2 步重跑。
   - 有 `purged`：管理员彻底删除过（13.9），不恢复，在第 1 步的条件里把这些路径排除。
   - 有 `missing_row`：不应该出现，停下来查。

3. 写入事务：

   ```sql
   BEGIN;

   -- 先锁住要恢复的 pruned_ranges 行，再按同样的条件取出来
   SELECT count(*) AS locked_ranges
     FROM (SELECT 1
             FROM pruned_ranges pr
             JOIN paths p ON p.path_id = pr.path_id
            WHERE pr.ref_id = 1
              AND starts_with(p.path, :'repo_prefix')
              AND pr.pruned_at >= :'pruned_since'
              FOR UPDATE OF pr) l;

   CREATE TEMP TABLE restore_ranges ON COMMIT DROP AS
   SELECT pr.*
     FROM pruned_ranges pr
     JOIN paths p ON p.path_id = pr.path_id
    WHERE pr.ref_id = 1
      AND starts_with(p.path, :'repo_prefix')
      AND pr.pruned_at >= :'pruned_since';
   ```

   ```sql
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

   用的是 `HUM_RETENTION=off` 停的，改回 `on` 逐个重启。

### 2.4 宽限期过了、还在旧版本保留期内：从对象存储取回

前提：对象存储开了版本保留（第 1 节），对象被删不到 N 天。

1. 列出要取回的对象键。在第 2.3 节第 2 步的事务里、`ROLLBACK` 之前（`restore_rows` 已建好）跑：

   ```sql
   SELECT encode(b.sha256, 'hex') AS sha256, b.level, b.compression, b.reclaimed_at,
          'blobs/l' || b.level || '/' || substr(e.h, 1, 2) || '/' || substr(e.h, 3, 2) || '/' || e.h
            || CASE WHEN b.compression = 1 THEN '.zst' ELSE '' END AS object_key
     FROM blobs b
     CROSS JOIN LATERAL (SELECT encode(b.sha256, 'hex') AS h) e
    WHERE b.sha256 IN (SELECT DISTINCT blob FROM restore_rows)
      AND b.reclaimed_at IS NOT NULL
      AND b.purged_at IS NULL
    ORDER BY b.reclaimed_at;
   ```

   键的格式和 `internal/store/objstore.go` 的 `BlobKey` 一致：`blobs/l{level}/{前2位}/{3～4位}/{64位十六进制}[.zst]`。

2. 对每个键，看旧版本还在不在：

   ```sh
   aws s3api list-object-versions --bucket "$BUCKET" --prefix "$KEY" \
     --query '{v: Versions[].[VersionId,IsLatest,LastModified], m: DeleteMarkers[].[VersionId,IsLatest]}'
   ```

   - 有一个 `IsLatest=true` 的删除标记，下面有一个旧版本：能找回，做第 3 步。
   - 只有删除标记，或者什么都没有：旧版本已被生命周期规则清掉，这份内容回不来。把用到它的路径从第 2.3 节第 1 步的条件里排除。

3. 删掉删除标记，旧版本就重新变成当前版本：

   ```sh
   aws s3api delete-object --bucket "$BUCKET" --key "$KEY" --version-id "$DELETE_MARKER_VERSION_ID"
   aws s3api head-object   --bucket "$BUCKET" --key "$KEY"     # 200 才算取回
   ```

   MinIO：`mc ls --versions ALIAS/BUCKET/$KEY` 看版本，`mc rm --version-id <标记的版本号> ALIAS/BUCKET/$KEY` 删标记。

   `--version-id` 一定要写**删除标记**的版本号。写成旧版本的版本号，会把内容本身永久删掉。

4. 核内容（`compression = 0` 的对象存的是原文）：

   ```sh
   aws s3 cp "s3://$BUCKET/$KEY" - | sha256sum     # 应当等于第 1 步的 sha256 列
   ```

5. 取回且核对过的，在库里清掉回收标记：

   ```sql
   BEGIN;
   UPDATE blobs
      SET reclaimed_at = NULL, reclaim_after = NULL
    WHERE (sha256, level) IN (
          (decode('<sha256 十六进制>', 'hex'), 1)
          -- 每个取回的对象一行
    )
      AND reclaimed_at IS NOT NULL;
   -- 更新的行数应当等于取回的对象数
   COMMIT;
   ```

   只写真的取回了的对象。清掉了 `reclaimed_at` 但对象不在，读这个版本会报 503，`humverify` 会报内容缺失。

6. 回到第 2.3 节，从第 2 步重跑，这时应当全是 `ok`。

### 2.5 回不来的情况

- 对象删了超过 N 天（或桶没开版本保留、用的是 `HUM_FS_DIR` 又没有快照）：内容没了。
- 还剩下的：`changesets`、`changeset_files` 一行不删，谁在什么时候改了这个路径、每一版的哈希都还在（13.11）；读这个版本回 410 `VERSION_PRUNED`。
- 冷备 git bundle 里也没有：保留策略下的路径在导出时就跳过了（12.11 第 7 条）。

### 2.6 打开回收作业前的检查清单

回收作业默认关（`HUM_RETENTION=off`，Q10 选 B）。v0.1 已经能配保留规则并编译入库，只是不回收；升级到 v0.2 后一打开，这些规则下已经超出保留范围的旧版本会被批量回收。打开前逐条确认：

1. humd 已升级到带回收作业的版本，迁移 `0003_retention_prune.sql` 已跑（`HUM_MIGRATE=auto` 启动时自动跑）。
2. 对象存储：版本保留已开，第 1.3 节的规则已配，并按第 1.3 节第 4 步验证过。用 `HUM_FS_DIR` 的，确认有文件系统快照，或接受宽限期过后删掉的内容回不来。
3. 定好 N：查清 PG 的 PITR 保留天数和逻辑备份保留天数，N ≥ `HUM_RETENTION_GRACE` + 两者中大的。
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
