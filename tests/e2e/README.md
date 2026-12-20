# tests/e2e：v0.1 验收清单第 1～17 条

设计稿 19.7 的第 1～17 条，一条一个 Go 测试（`TestRow01Deploy` … `TestRow17AuditTamper`），一条命令跑完，每条输出打勾、失败原因或跳过原因。每条用到的接口和表见 [docs/acceptance.md](../../docs/acceptance.md)。第 18 条（自举）靠人看；第 19、20 条（压测）另有命令（issue #32）。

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

其它变量：`HUM_BIN` 用现成的 `hum` 二进制（默认现编 `./cmd/hum`）；`HUM_E2E_IMPORT_REPO` 给第 3 条换一个本地 git 仓当导入源（要完整历史）；`HUM_E2E_IMPORT_BRANCH` 指定第 3 条导入源的哪个本地分支（不设就导源仓当前 HEAD）；`HUM_E2E_SERVER_LOG=1` 把进程内服务端的日志打到 stderr；`HUM_E2E_REPORT` 是结果表写到哪个文件（`run.sh` 自己设）。`HUM_E2E_STRICT=1` 时有一条跳过就算整次失败（不然 go test 把跳过当通过，CI 会在没跑的条目上变绿），`HUM_E2E_ALLOW_SKIP` 列可以跳过的条号（逗号分隔，CI 里是 `1`：进程内没有 docker compose，第 1 条由 compose smoke 那个工作流跑）。

第 3 条默认导入仓根下 hum 自己的完整 git 历史（`git rev-parse --is-shallow-repository` 为 `false`）。浅克隆或没有 git 仓时，在临时目录造一个 4 提交的小仓，结果的 `note:` 会注明退回原因，明确这次没有验证 hum 的完整历史。显式设置 `HUM_E2E_IMPORT_REPO` 优先于默认选择。CI 的 checkout 用 `fetch-depth: 0`；若 HEAD 是游离的，测试会把当前 HEAD 的全部可达历史拉到临时裸仓的 `e2e-import` 分支，再交给只接受分支名的导入器，无需设置 `HUM_E2E_IMPORT_BRANCH`，源仓不增加分支。

提交计数核对两项：首父链提交数等于导入变更集数；`git rev-list --count <源提交>` 的全部可达提交数等于首父链提交数加导入结果里的 `side_commits_mapped`（旁支提交的 `git_map` 关系 2）。导入器逐个首父提交从核心重算树哈希，测试保持 `tree_mismatches = 0` 的断言。文件读回经 HTTP 按 `git:<sha>` 读：首个提交全量核；之后每个首父提交只核相对上一个首父提交变了的路径（`git diff-tree -r --name-only -z`），在该提交里已删掉的路径要读成不存在；最后对源头提交全量核 `git:<head>` 和 `main` 两遍。git 那边的内容由一个常驻的 `git cat-file --batch` 供给，路径一律用 `-z` 列、按 NUL 切，非 ASCII 和带空格的文件名不会被转义。结果还记录导入任务用时、文件读回用时与整条用时。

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

## 注意

- 第 17 条会手改一条操作记录，而且不改回去（原值已经没了）。对着外部 humd 跑完以后，那个库的 `hum audit verify` 会一直报这条，所以只对测试用的库跑。
- 第 14 条是纯函数测试，跑的是这份代码里 `internal/merge` 的 90 组标准答案，和对着哪个服务端无关。
- 第 15 条没有 Claude Code，用 MCP 官方 Go SDK 的客户端经 stdio 跟 `hum mcp` 说话，和 Claude Code 挂上 `hum mcp` 走的是同一条路。
- 第 13 条推到的是本地的裸仓，没推 GitHub（推 GitHub 要部署时配的凭据，D22）。
