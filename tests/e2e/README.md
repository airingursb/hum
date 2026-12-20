# tests/e2e：v0.1 验收清单第 1～17 条，v0.2 回收第 21、22 条

设计稿 19.7 的第 1～17 条，一条一个 Go 测试（`TestRow01Deploy` … `TestRow17AuditTamper`），一条命令跑完，每条输出打勾、失败原因或跳过原因。每条用到的接口和表见 [docs/acceptance.md](../../docs/acceptance.md)。第 18 条（自举）靠人看；第 19、20 条（压测）另有命令（issue #32）。v0.2 加的第 21、22 条（保留策略回收，#119 R9）见下面「v0.2 回收的两条」。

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

其它变量：`HUM_BIN` 用现成的 `hum` 二进制（默认现编 `./cmd/hum`）；`HUM_E2E_IMPORT_REPO` 给第 3 条换一个本地 git 仓当导入源（要完整历史，比如 hum 自己的克隆；默认在临时目录造一个小仓）；`HUM_E2E_IMPORT_BRANCH` 指定第 3 条导入源的哪个分支（不设就导源仓的默认分支；源仓 HEAD 是游离的，比如 CI 里的检出，没有默认分支，要设这个）；`HUM_E2E_SERVER_LOG=1` 把进程内服务端的日志打到 stderr；`HUM_E2E_REPORT` 是结果表写到哪个文件（`run.sh` 自己设）。`HUM_E2E_STRICT=1` 时有一条跳过就算整次失败（不然 go test 把跳过当通过，CI 会在没跑的条目上变绿），`HUM_E2E_ALLOW_SKIP` 列可以跳过的条号（逗号分隔，CI 里是 `1,21`：进程内没有 docker compose，第 1 条由 compose smoke 那个工作流跑；第 21 条在 R3、R7 合入前是 partial 跳过，它们合入后从列表里去掉）。

直接 `go test ./tests/e2e/` 也行：不设上面任何一个变量，所有条都跳过，不连库、不编 `hum`。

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

## 注意

- 第 17 条会手改一条操作记录，而且不改回去（原值已经没了）。对着外部 humd 跑完以后，那个库的 `hum audit verify` 会一直报这条，所以只对测试用的库跑。
- 第 14 条是纯函数测试，跑的是这份代码里 `internal/merge` 的 90 组标准答案，和对着哪个服务端无关。
- 第 15 条没有 Claude Code，用 MCP 官方 Go SDK 的客户端经 stdio 跟 `hum mcp` 说话，和 Claude Code 挂上 `hum mcp` 走的是同一条路。
- 第 13 条推到的是本地的裸仓，没推 GitHub（推 GitHub 要部署时配的凭据，D22）。
