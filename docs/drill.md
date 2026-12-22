# 每月恢复演练手册

对应设计 16.3「每月一次恢复演练」，issue #116。用到三个命令行：

| 命令 | 做什么 | 说明 |
|---|---|---|
| `tools/humbackup` | `export` 写逻辑导出，`restore` 把导出建成一个新库并重算区间表 | [internal/store/backup/README.md](../internal/store/backup/README.md) |
| `tools/humverify` | 只读校验：内容、变更集链和操作记录链、区间表 | [tools/humverify/README.md](../tools/humverify/README.md) |
| `tools/humbundle` | 给每个仓打冷备 git bundle，放对象存储 | `tools/humbundle/main.go` 文件头注释 |

同样的流程在 `tests/drill/` 里有一份自动化的版本（造一段历史 → 导出 → 恢复 → 校验 → 两边按仓的最高级别打 bundle → 按仓、级别、日期读回 bundle，克隆后逐版本比树 → 旧格式的 bundle 键也能读回 → 改坏一行区间表确认校验能报出来），改了 backup、verify、gitbridge 之后跑它。它有两种规模：

| 规模 | 怎么跑 | 历史 | 用在 |
|---|---|---|---|
| 小 | 默认 | 3 个仓，并发合入 60 笔（6 个 agent × 10） | CI，约 15 秒内 |
| 完整 | `HUM_DRILL_FULL=1` | 3 个仓，并发合入 320 笔（8 × 40），主线约 330 个版本 | 每月演练前先在测试数据上跑一遍 |

```sh
HUM_TEST_PG_DSN=... go test -count=1 ./tests/drill/                                   # 小规模（CI）
HUM_TEST_PG_DSN=... HUM_DRILL_FULL=1 go test -count=1 -v ./tests/drill/ -args -drill.out=/path/to/keep   # 完整规模
```

`-short` 时跳过。它生成的 JSON 和 Markdown 报告（报告里记了用的规模）可以当作下面演练记录的格式参考。

演练测试覆盖多级别存放：对象存储用 `store.OpenLevelRouter` 打开，主目录之外给级别 2 单独一个目录（相当于 `HUM_FS_DIR` 加级别配置里级别 2 的 `storage.dir`）；造完历史、导出之前，把只有 `kb` 仓引用的内容对象移到级别 2（`blobs.level` 改成 2，对象搬到级别 2 的键、落在级别 2 的目录里）。于是 `kb` 的最高级别是 2，`app`、`edge` 是默认级别 1。演练核：主目录里没有级别 2 的内容对象；两边库上 `kb` 的 `RepoLevel` 都是 2，bundle 键在 `backup/bundles/l2/` 下，文件只在级别 2 的目录里、主目录里没有；`app`、`edge` 的是 1，键在 `backup/bundles/l1/` 下，文件只在主目录里；校验读 `kb` 的内容、打 bundle、按仓/级别/日期读回克隆比树都要从各自的目录读到。报告的 bundle 表多一列「所在目录」。

演练测试直接调库函数（`backup.Export`/`Restore`、`verify.Run`、`gitbridge` 的 `Bundle`/`OpenRepoBundle`），bundle 的级别用和 humbundle 相同的口径在各自的库上算（`store.RepoLevel`，见第 4 步），不经过命令行；`tools/humbackup`、`tools/humverify`、`tools/humbundle` 的参数接线只在各 tools 自己的测试和下面的手工演练里覆盖。

## 准备

1. **演练库 `DRILL_DSN`**：一个新的、空的 PostgreSQL 库，版本和生产相同。只给演练用，演练完删掉。
2. **生产库的只读入口 `PROD_DSN`**：只读副本，用来在生产数据上跑同样的校验，判断问题出在源头还是备份（见「失败了怎么判断」）。humverify 的会话都是只读的。
3. **对象存储**：和生产同一个桶（或它的只读副本）。`humbackup restore` 只读导出文件；`humverify` 读内容对象 `blobs/...`；`humbundle` 会**往桶里写** bundle，所以演练时每次都要给 `-key`，用演练专用的文件名（见第 4 步）。环境变量和 humd 相同：`HUM_FS_DIR`，或 `HUM_S3_ENDPOINT`、`HUM_S3_BUCKET`、`HUM_S3_ACCESS_KEY`、`HUM_S3_SECRET_KEY`；还有级别配置 `HUM_LEVELS_FILE`，用生产 humd 的那份：bundle 放在仓的最高级别的存储里，各级别的后端和前缀由它给。
4. **一把生产的管理员钥匙 `HUM_KEY`**：`access_keys` 随导出恢复，生产钥匙在恢复出来的库上照常能用；humbundle 需要一把路径覆盖整个仓的钥匙。
5. **humd 的导出提交者**：`HUM_GIT_COMMITTER_NAME`、`HUM_GIT_COMMITTER_EMAIL`，必须和生产 humd 的完全相同（humd 没设时是 `hum` / `hum@localhost`）。提交者是每个导出提交 id 的一部分，填错了 bundle 头提交就对不上。
6. **导入过的仓**要能连到它的 `export_remote`（只 fetch，不 push）；humbundle 从那里取导入前的历史。git 凭据用 `HUM_GIT_HOST`、`HUM_GIT_USERNAME`、`HUM_GIT_PASSWORD(_FILE)`、`HUM_GIT_SSH_COMMAND`。
7. 一个记录目录 `$REC`（例如 `drill-2026-12/`），每一步的输出都存进去，记下每步开始和结束的时间。

下面用的变量：

```sh
export HUM_BACKUP_PREFIX=backups/hum          # 生产逻辑导出的前缀
export HUM_GIT_COMMITTER_NAME=... HUM_GIT_COMMITTER_EMAIL=...   # 生产 humd 的
MONTH=$(date -u +%Y-%m)
```

## 步骤

### 1. 用最近一份逻辑导出建库（16.3 第 1、2 步）

```sh
date -u +%FT%TZ > $REC/1-start
HUM_PG_DSN=$DRILL_DSN humbackup restore --migrate > $REC/1-restore.out 2> $REC/1-restore.err
echo $? > $REC/1-exit
date -u +%FT%TZ > $REC/1-end
```

- `--migrate` 先跑迁移，再恢复。恢复在一个事务里：核 schema 版本、核目标库是空的、按 `index.json` 的链导入每次导出、重算并核每条线的变更集哈希链和操作记录哈希链、从 `changeset_files` 重算 `path_versions` 和 `dir_versions`、推 identity 序列。任何一处不对整体回滚，退出码 1。
- 看：退出码 0，stdout 是 `restored <prefix>`。
- 记：耗时；导出链（`<prefix>/index.json` 里每次导出的 id、是否全量、水位 `upto`）；最后一份清单 `<prefix>/<id>/manifest.json` 里每张表的行数和字节数；恢复后各表行数：

```sh
psql $DRILL_DSN -c "SELECT name, head_seq FROM refs ORDER BY name" > $REC/1-refs.txt
psql $DRILL_DSN -c "SELECT 'changesets', count(*) FROM changesets UNION ALL SELECT 'changeset_files', count(*) FROM changeset_files
  UNION ALL SELECT 'path_versions', count(*) FROM path_versions UNION ALL SELECT 'dir_versions', count(*) FROM dir_versions
  UNION ALL SELECT 'blobs', count(*) FROM blobs UNION ALL SELECT 'audit_log', count(*) FROM audit_log" > $REC/1-rows.txt
```

### 2. 校验新库（16.3 第 3、4 步的链和内容部分）

```sh
humverify --pg-dsn $DRILL_DSN --full --seed $(date -u +%Y%m%d) --out $REC/2-verify-main.json 2> $REC/2-verify-main.txt
```

- 这一次跑全部三项：`content`（每个 `blobs` 行读回对象，核长度、sha256、git blob sha1）、`audit`（操作记录链和每条线的变更集链从头重算）、`tree`（`--full`：主线每条区间行和变更日志核对，外加 `--versions`（默认 5）个版本整棵树重建比对）。
- 每条 legacy 线（`1-refs.txt` 里 `legacy/...`）再各跑一次树检查：

```sh
humverify --pg-dsn $DRILL_DSN --full --checks tree --ref legacy/<repo> --versions -1 --out $REC/2-verify-legacy-<repo>.json
```

- `--versions -1` 每个版本都重建比对，代价是「版本数 × 现存文件行」；legacy 线和小仓可以用，长的主线用默认值，`--full` 的区间检查已覆盖每个版本的文件。
- 看：退出码 0，stderr 摘要以 `hum verify OK` 开头。摘要里如果有 `not hash-checked`，说明有压缩对象没核哈希，这一次不算通过。
- 记：每次的摘要行、耗时、`--seed`（同一个 seed 在同样的数据上挑同样的内容和版本，可以复现）。

### 3. 能读写（16.3 第 5 步）

在恢复出来的库上起一个 humd，确认能读、能写，记下从第 1 步开始到第一次写成功的时间。

- 起之前看有没有没跑完的 git 作业：`SELECT job_id, kind, state FROM bridge_jobs WHERE state IN (1, 2)`（1 排队、2 在跑）。`bridge_jobs` 随导出恢复，humd 起来后会接着跑这些作业，导出作业会推到 `export_remote`。有的话先在演练库里把它们标成失败，或者不给 humd git 凭据。
- 不设 `HUM_MASTER_KEY`：humd 不起 webhook 投递，演练库的写入不会发给真实的订阅方（`webhooks` 行照样恢复，`secret_enc` 原样保留）。
- `HUM_LISTEN` 只听本机，不让客户端连上来。
- 用生产钥匙做一次读（`hum cat --ref main <路径>`）和一次写（开草稿、写一个演练专用路径、合入）。被吊销的钥匙应当认证失败。
- 记：从第 1 步开始到第一次合入成功的时间，和「恢复写入 1 小时内」比。

### 4. 两份 bundle 比头提交（16.3 第 3 步的树哈希部分）

bundle 存在仓的**最高级别**的存储里（13.4、#148），键带级别段：`backup/bundles/l{级别}/<仓>/<文件名>`。级别是仓前缀下任一条区间行（任何线）引用的内容对象里最大的 `blobs.level`；没有这样的行时取级别配置的默认级别（不给 `HUM_LEVELS_FILE` 时是 1）。humbundle 自己按这个口径算，`-key` 的级别段必须和它算的一致，否则报错退出（退出码 1），不写对象。所以先在演练库上查每个仓的级别：

```sh
level() {  # 空输出表示仓下没有区间行，用默认级别
  psql $DRILL_DSN -Atc "SELECT max(b.level) FROM repos r JOIN paths p ON starts_with(p.path, r.prefix) AND NOT p.is_dir
    JOIN path_versions pv ON pv.path_id = p.path_id JOIN blobs b ON b.sha256 = pv.blob WHERE r.name = '$1'"
}
```

对每个仓，在演练库上打一份 bundle，写到演练专用的文件名下（`-key` 只能配一个 `-repo`）：

```sh
for r in <仓名...>; do
  L=$(level $r); L=${L:-1}
  HUM_PG_DSN=$DRILL_DSN humbundle -repo $r -key backup/bundles/l$L/$r/drill-$MONTH-restored.bundle >> $REC/4-bundle-restored.jsonl
done
```

- 不要不带 `-key` 跑：默认键是 `backup/bundles/l{级别}/<仓>/<UTC 日期>.bundle`，会覆盖当天生产的冷备 bundle。
- 级别有自己存储的（级别配置里给了 `dir` 或桶和前缀），对象实际在那个级别的后端里、前面加上它的前缀；没给的级别和主后端同一处。
- 每行 JSON 里有 `key`、`level`（bundle 放在哪一级的存储）、`head`（bundle 头提交）、`seq`（最后一个涉及这个仓的主线版本）、`commits`（hum 生成的提交数）、`size`、`source_head`（导入仓的导入头）、`committer`。
- bundle 的头提交是从区间表和变更日志重建出来的：hum 按导出规则从 `main@<cutover>` 起逐个变更集建提交；仓导出过的话，重建到 `repos.last_exported_seq` 时必须得到记录的 `last_exported_sha`，否则报 `re-export does not reproduce the recorded commit`，退出码 1。

和当天生产的冷备 bundle 比：

当天生产的冷备在 `backup/bundles/l{级别}/<仓>/<UTC 日期>.bundle`（级别同上）；分级存放之前写的冷备在 `backup/bundles/<仓>/<UTC 日期>.bundle`，在主后端。代码里按仓、级别、日期读冷备用 `gitbridge.OpenRepoBundle`：先找带级别的键，没有再找旧键。

```sh
git bundle list-heads <当天冷备>.bundle          # 冷备头提交
git clone -q <当天冷备>.bundle cold && git -C cold log -1 --format=%B   # 头提交的 Hum-Changeset: main@N 就是它的 seq
```

- 两份 `seq` 相同：头提交**必须相同**。
- `seq` 不同（逻辑导出和冷备 bundle 不是同一时刻做的）：较早的那个头提交必须是较晚那个的祖先。在含较晚那份的克隆里 `git merge-base --is-ancestor <较早的头> <较晚的头>`，退出码 0。导出规则是确定的，同一段历史建出的提交 id 相同。

### 5. 克隆 bundle，抽查文件（16.3 第 4 步）

把第 4 步写的 `backup/bundles/l{级别}/<repo>/drill-$MONTH-restored.bundle`（JSON 里的 `key`，在该级别的存储里）下载到本地，然后：

```sh
git clone -q restored-<repo>.bundle c && git -C c fsck --strict
git -C c rev-list --count HEAD                 # 应等于下面两数之和
git -C c rev-list --count <source_head>        # 导入历史的提交数（只对导入过的仓）
                                               # + 第 4 步 JSON 里的 commits
```

- 抽一批文件，用 `hum cat --ref main@N <路径>`（N 取 `git log` 里某个提交的 `Hum-Changeset: main@N`）读出内容，和 `git -C c show <提交>:<仓内路径>` 比 sha256。
- 自动化演练（`tests/drill/`）在这一步对克隆里的**每个**提交做整棵树比对：带 `Hum-Changeset` 的提交比 `main@N`，导入的提交按 `git_map` 一对一比 `legacy/<repo>@N`，旁支提交在 hum 里只有 `git_map` 行，不比。bundle 用 `OpenRepoBundle` 按仓、级别、日期读回，核读到的键就是写的键（带级别段）；再把同样的字节放到另一天的旧格式键 `backup/bundles/<repo>/<日期>.bundle` 下，核旧键也能读回，且同一天并存的旧键不会挡住带级别的键。

### 6. 收尾

- 删演练库；删各级别存储里 `backup/bundles/l*/<仓>/drill-$MONTH-*.bundle`（或留到下个月演练再删）。只删 `drill-` 开头的，同目录下按日期命名的是生产冷备。
- 写演练记录（下一节）。

## 失败了怎么判断：备份坏了，还是恢复坏了

先把同一个检查在生产只读副本上跑一遍，用**同一个 `--seed`、同一个 `--ref`**：

```sh
humverify --pg-dsn $PROD_DSN --full --seed <同一个> --out $REC/x-verify-prod.json
```

| 现象 | 生产上同样的检查 | 判断 |
|---|---|---|
| restore 报某个文件 `sha256` 或行数和清单不符 | — | 导出文件坏了（存储损坏或被改）：备份坏了。换上一条导出链（`--full` 开的新链）再恢复 |
| restore 报 schema 版本不符 | — | 恢复环境的问题：目标库迁移版本和导出时不同。用导出时的版本恢复，再迁移 |
| restore 报 `not empty` | — | 目标库不是空库 |
| restore 报变更集链或操作记录链对不上 | `--checks audit` 通过 | 导出文件被改过且清单一起改了，或导出漏了行：备份坏了 |
| restore 报变更集链或操作记录链对不上 | `--checks audit` 也失败 | 生产库本身的链已经坏了，备份照实带过来：按 16.4「拿库外锚点比，查是谁改的库」处理 |
| verify `content` 报 `object_missing`、`sha256_mismatch` | 同样的哈希也失败 | 内容对象不在逻辑导出里，在对象存储里：对象存储的问题，从版本保留或冷备 bundle 找回 |
| verify `content` 只在演练库失败 | 通过 | 演练环境连的桶不对（不是同一个桶或副本没同步完） |
| verify `tree` 只在演练库失败 | 通过 | 区间表是恢复时从 `changeset_files` 重算的：要么导出的 `changeset_files`/`paths` 不全（备份坏了），要么重算有 bug（恢复坏了）。用下面的「对照演练」分开 |
| verify `tree` 两边都失败 | 失败 | 生产区间表已经和变更日志不一致；生产上按 16.4 处理，`backup.Rebuild` 可以单独重算区间表 |
| bundle `seq` 相同、头提交不同 | — | 先核两边 `committer` 一致；再在两份克隆里逐个比 `Hum-Changeset`，找第一个不同的提交，看那个变更集在两个库里是否相同 |
| 演练库 humbundle 报 `re-export does not reproduce the recorded commit` | 生产上同样跑一次通过 | 恢复出来的变更日志和生产导出时用的不同：备份或恢复坏了，用对照演练分开 |
| humbundle 报 `remote ... does not have the imported head` | — | git 远端的问题（远端缺导入历史或连不上），和备份无关 |

**对照演练**（分开「导出文件坏了」和「导出/恢复代码坏了」）：在生产库的一份副本上（PITR 恢复出来的库，演练期间不再写入）现做一次全量导出，写到演练自己的前缀，再恢复到另一个空库：

```sh
HUM_PG_DSN=$COPY_DSN humbackup export --full --prefix drill/$MONTH/hum
HUM_PG_DSN=$DRILL2_DSN humbackup restore --migrate --prefix drill/$MONTH/hum
```

- 这次导出要用演练自己的 `--prefix`：不带 `--full` 的导出会接在该前缀的 `index.json` 后面做增量，写进生产前缀会把副本的导出接到生产的链上。
- 然后在副本和 `DRILL2_DSN` 上各跑第 2 步的 humverify、第 4 步的 humbundle（两边 `-key` 不同，比如 `drill-$MONTH-copy.bundle` 和 `drill-$MONTH-control.bundle`，级别段都按第 4 步查）。副本和新库的 bundle 头提交必须逐仓相同（`seq` 相同）。
- 对照演练通过、正式演练失败：代码没问题，生产的导出文件有问题（备份坏了）。
- 对照演练也失败：导出或恢复的代码有问题（恢复坏了）；`tests/drill/` 应能在测试数据上复现，复现不了就把失败的表、版本、路径补进它的造数。

## 演练记录放哪

- 每次演练一个目录 `$REC`，内容：每步的起止时间、退出码、stdout/stderr（`1-restore.*`、`1-refs.txt`、`1-rows.txt`、`2-verify-*.json`、`4-bundle-restored.jsonl`、抽查结果），外加一页 `summary.md`：结论（通过/失败）、用的是哪条导出链的哪份导出（`index.json` 里的 id）、各步耗时、从开始到能写的时间、bundle 头提交和 `seq`、发现的问题和处理。格式可参考 `go test ./tests/drill/ -args -drill.out=...` 生成的报告。
- 目录放进备份桶旁边的演练前缀 `drill/<YYYY-MM>/record/`（演练 bundle 不在这里，在第 4 步的 `backup/bundles/l{级别}/` 下）；生产的统计数字和仓名不放进 hum 的代码仓。
- 16.3 第 6 步要求「演练结果写一条操作记录；超过一个月没演练就告警」：v0.1 的这三个命令行都不写操作记录，也没有演练过期告警，目前靠上面的记录目录和人工排期。
