# genrepo 验收口径

运行前准备一个专用测试仓、管理员钥匙和已启动的 humd。所有内容均为合成数据，规模由命令行参数指定。

第 19 条默认比较 300 和 3000 个子目录，保留「写一个文件并合入」和「列目录首页」的 p99 检查，并增加 `19.list.full`：完整分页列出整个目录的总耗时除以实际返回的条目数，再比较大目录和小目录的每条目耗时。三个比值都必须不超过 `--threshold`（默认 1.5），`19.count` 另行确认没有漏条目。报告表格列出两档的总耗时、条目数、页数和 ms/entry；JSON 对应 `full_list_ms_per_entry` 和 `full_list_per_entry_ratio`。没有条目或有效耗时不能通过。

第 19 条三个 1.5 倍判定都面向真实规模（300 和 3000 个子目录）。小规模运行只验证测量和报告机制，不能说明扩展性。整页计时取 `--full-list-runs` 次（至少 1 次，0 或负数直接报参数错误）的中位总耗时。只要任一档的中位总耗时低于 `--full-list-min-ms`（默认 20ms），比值就主要由固定开销和抖动决定，所以 `19.list.full` 判 SKIPPED 而不是 FAIL；detail 写明两档总耗时、下限和实测比值。两档都达到下限时才按 `--threshold` 判定。

`19.list.full` 仍是必需检查，与 `Report.Finish()` 的「必需检查跳过不算通过」一致：跳过时报告 FAIL，除非指定 `--allow-skip`。这时报告首行会标明「不是完整验收」。正式验收加 `--acceptance`，`--small` 小于 300、`--large` 小于 3000 或同时指定 `--allow-skip` 时，会在连接服务端前被拒绝。因此验收运行中，真实规模必须实际达到下限，`19.list.full` 才能通过。如果真实规模的小档整页太快、触发了下限，可以调小 `--full-page-limit` 增加页数，也可以在确认机器足够稳定后调低 `--full-list-min-ms`。不允许用 `--allow-skip` 绕过。

```sh
go run ./tools/genrepo flat --repo demo --acceptance --samples 300
```

机制试跑示例：`--small 10 --large 40 --allow-skip`。仓内集成测试用远超实际耗时的 `--full-list-min-ms`，固定让 `19.list.full` 走 SKIPPED，结果不受机器快慢影响。阈值边界和下限边界由单元测试覆盖。

第 20 条 `--duration` 默认 30 分钟。正式验收加 `--acceptance`，显式指定的时长不足 30 分钟或同时指定 `--allow-skip` 会在连接服务端前被拒绝；实际写入时长仍由 `20.duration` 检查。必需检查被跳过会导致报告 FAIL，报告首行列出跳过项。

```sh
go run ./tools/genrepo soak --repo demo --acceptance --pg-dsn "$HUM_PG_DSN"
```

机制试跑可以指定 `--duration 30s --allow-skip`，报告首行会标明跳过项和「不是完整验收」。它不代表第 20 条通过。

小规模集成测试用初始追加文件头的字节数设置 `--append-max-bytes`，使首个成功追加就能覆盖轮转，避免短时运行受到机器负载影响。另有逐次驱动的边界用例，确认低于阈值不轮转、超过阈值后轮转且追加行保留。

## retention：回收作业的造数和验收（#119 R9）

`flat`、`soak` 的用法见仓根 [README.md](../../README.md#造数和压测toolsgenrepo)。这里只写 `retention`。

`genrepo retention` 造一段带保留规则的历史，跑完回收作业，再核对留下了什么。和别的子命令一样走 HTTP 写，但**回收作业在 genrepo 进程里直接调 pgcore**（`EnqueueRetention`、`PruneBatch`、`ReclaimBlobs`），所以要 `--pg-dsn` 指向同一个 humd 的库；要回收内容（删对象）还要 `--fs-dir` 指向 humd 的 `HUM_FS_DIR`（S3 部署不支持，只剪不删）。

```sh
export HUM_SERVER=http://127.0.0.1:8080 HUM_KEY_FILE=./admin.key
# humd 用默认的 HUM_RETENTION=off 起，否则回收租约在 humd 手里，genrepo 拿不到
go run ./tools/genrepo retention --repo demo --pg-dsn "$HUM_PG_DSN" --fs-dir "$HUM_FS_DIR"
# R3（读路径认 pruned_ranges、回 410）没合之前 R.read.pruned 是 SKIPPED，
# R4（写路径「复活」已回收内容，Q11）没合之前 R.revive 是 SKIPPED，都要加 --allow-skip
```

### 造出来的形状

`--dir`（默认 `retention-<run id>`）下每类一个目录，每类 `--files` 个文件，每个文件 `--versions` 版（一版一次合入，所有文件一起改）。`.hum/merge.yaml` 先合入，规则在全部历史之前生效：

| 目录 | 规则 | 作业跑完该剩下 |
|---|---|---|
| `kv/` | `keep_versions: K`，显式 `export: skip` | 最近 K 版 |
| `kd/` | `keep_days: D`（export 取默认） | 只剩最新一版（作业按 `--clock-ahead` 之后的时间跑） |
| `both/` | `keep_versions: K` + `keep_days: D` | 最近 K 版 |
| `forever/` | `keep_days: 36500`（`--huge-keep-days`） | 一版不删 |
| `plain/` | 没有规则 | 一版不删 |

另有三个特别的文件：

- `kv/gap.txt`：中间删掉、下一版再加回来。回收段不能跨过删除。
- `kv/once.txt`：只有一版，没东西可剪。
- `kv/shared.txt`：第一版内容和 `plain/twin.txt` 一模一样（twin 从不改）。剪掉 shared 的第一版后，这份内容 twin 还在用，回收时必须留下。

开着的草稿的 base 版本受保护（Q9），跑之前会读出来，盖住它的版本算「该留」。

### 作业怎么跑

- 自己拿 `retention-prune` 租约（holder `genrepo:<run id>`），跑完释放。拿不到就报错退出这一项。
- `RetentionConfig` 用 `--min-age`、`--grace`（默认都是 1ns）。`run.Now` = 现在 + `--clock-ahead`（默认 72h），这样 `keep_days: 1` 已经过期、`keep_days: 36500` 还远没到。回收那一步再往后挪 `grace + 1s`。
- 顺序同 humd 的一轮（R6），但一直跑到底：Enqueue 到没有新的 changeset；只对 `--repo` 做 PruneBatch 到 Drained；ReclaimBlobs 到一批什么都没做。**ReclaimBlobs 是全库的**，别的仓里到期的内容也会删，用测试部署跑。
- 中途 genrepo 被杀的话，租约要等 `now + clock-ahead + 5m` 才过期，这段时间 humd 自己的回收循环拿不到租约；手工 `DELETE FROM leases WHERE name = 'retention-prune'` 可以提前放掉。

### 检查

| id | 查什么 | 走 |
|---|---|---|
| R.history | 规则和历史都合入了 | client |
| R.rules | 最新规则集正好是写的四条、值对 | pg |
| R.job | 作业跑到底，没有报错 | pg |
| R.read.kept | 每个该留的版本在 `main@<版本>` 读回原内容 | client |
| R.read.latest | 每个路径最新一版在 `main` 读回 | client |
| R.read.pruned | 每个被剪的版本读回 410 `VERSION_PRUNED`。服务端还回 NOT_FOUND / 不存在（R3 没合）时判 SKIPPED 并写明；读回了内容判 FAIL | client |
| R.state | 每个文件在 main 上的 `path_versions` 正好是该留的版本（起止、内容），`pruned_ranges` 正好是被剪的版本（相邻合并后的起止、change_count） | pg |
| R.forever | `forever/`、`plain/` 下没有回收段，版本一个不少 | pg |
| R.invariants | `verify --full` 的七条回收不变量（[retinv](./retinv/retinv.go)），全库所有线 | pg |
| R.reclaim | 被剪版本的内容 `reclaimed_at` 有值、对象没了；twin 的内容没回收、对象还在 | pg + 文件 |
| R.revive | 把一份已回收的内容重新写进 `kv/f-000.txt`：合入后在 main 读得回、`reclaim_after`/`reclaimed_at` 清空、对象重新写了、不变量还全绿（6.13 第 4 步、D42 Q11）。会改历史，所以放在最后。写路径还没实现复活（按提案第 6 节属 R4，Airing 的范围）时，写完内容的 `blobs` 行仍全是已回收，这时判 SKIPPED，detail 写明「gap R4, Airing」并附看到的问题（main 读回 503、`blob_reclaimed` 不变量）；R4 合入后行被清空，按上面的条件判 PASS/FAIL | client + pg |

### 已知缺口

| 检查 | 现状 | 等谁 |
|---|---|---|
| R.read.pruned | 读路径不看 `pruned_ranges`，被剪版本回 NOT_FOUND，不是 410 | R3 |
| R.revive | 写路径重用已回收的 `blobs` 行，不重写对象、不清 `reclaimed_at`，新版本在 main 读回 503 | R4，Airing |

两项合入后去掉 `--allow-skip` 跑一遍，应全 PASS；R.revive 的跳过分支（`retcheck.go`、`retention_test.go`）和 soak 的 `HUM_SOAK_REVERT` 标了 `TODO(R4)`，R4 合入后删掉跳过分支、把 `HUM_SOAK_REVERT` 改成默认开。

`retinv` 是 #140/#142 那几条 verify SQL 的复本，verify 包合进 main 以后改成直接调它。
