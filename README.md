# hum

**hum = Hosted Unified Mainline**（托管统一主线）。给 agent 用的版本化文件库，代码和文档都能放。

> **这个仓的源头是 hum 自己**（2026-12-19 起）：改动在 hum 里开草稿、合入，GitHub 上的 `main` 是 hum 导出的副本，别直接往这里推、也别在这里合 PR。怎么参与见 [docs/selfhost.md](./docs/selfhost.md) 第 5 步；agent 的用法见 [docs/agents.md](./docs/agents.md)。

- 内容只在服务端放一份，不用整仓克隆，按路径和版本读。
- 人和很多 agent 同时往里写：每人开一份「草稿」，合入时只在主线上做一次比较并交换，不抢整仓锁；冲突返回结构化结果，agent 能自己处理。
- 每次合入得到一个连续的版本号，谁、哪个 agent、为了什么改的都记下来，操作记录带哈希链。
- 能和 git 互相导入导出，随时能退回 git。

服务端 `humd`，命令行 `hum`（自带 `hum mcp`，给 agent 当 MCP 工具用），Go 写，数据放 PostgreSQL 和 S3 兼容的对象存储。

**现状**：v0.1 开发中。现在仓里只有接口定义、建表语句、错误码和核心层接口，还没有实现。v0.1 的范围和 20 条验收见设计稿第十九节，每条对到哪些接口和表见 [docs/acceptance.md](./docs/acceptance.md)。

## 目录结构

带 ✓ 的是已经有的，其余是 v0.1 要建的。

```
hum/
├── api/openapi.yaml        ✓ 接口定义（OpenAPI 3.1），先改它再改代码
├── migrations/             ✓ 建表（goose 格式，PostgreSQL 15+）
├── cmd/
│   ├── humd/               ✓ 服务端入口：读配置、建表、发第一把钥匙、建仓、起服务
│   └── hum/                  命令行，含 hum mcp
├── internal/
│   ├── core/               ✓ 核心层接口和类型：读、草稿、合入、钥匙、审计、保留策略、事件
│   ├── apierr/             ✓ 错误码常量和对照表
│   ├── merge/              ✓ 三方合并、只追加等按路径的合并方式
│   ├── api/                  HTTP 接口、幂等
│   ├── auth/                 访问钥匙
│   ├── events/               待发事件、webhook
│   ├── store/                PostgreSQL、对象存储，实现 core.Service
│   ├── gitbridge/            git 导入、导出
│   ├── audit/                操作记录哈希链
│   └── testserver/         ✓ 进程内把各层接起来的测试用服务端（不是 humd）
├── deploy/                 ✓ docker compose：humd + PostgreSQL + SeaweedFS（S3 兼容）
├── testdata/golden/        ✓ 三方合并标准用例（保留原许可声明）
├── tests/e2e/              ✓ 验收清单第 1～17 条，一条命令跑完（见 tests/e2e/README.md）
├── tools/genrepo/          ✓ 造数和压测脚本：验收第 19、20 条（平铺大目录、多个写入方同时写）
├── scripts/                ✓ hum-write-changed.sh：把 git 克隆里改了的文件写进草稿（#58）
└── docs/
    ├── design/               设计稿，一节一个文件
    ├── DECISIONS.md        ✓ 已定和待定的取舍
    ├── errors.md           ✓ 错误码全表
    ├── acceptance.md       ✓ v0.1 验收清单对到哪些接口和表
    └── agents.md           ✓ agent 怎么用 hum（MCP 和命令行，基线、冲突、写回）
```

`internal/core` 里各文件：

| 文件 | 内容 |
|---|---|
| `core.go` | `Service` 总接口、哈希、操作和身份类型、`Caller`、幂等、分页、初值常量 |
| `read.go` | 读：解析版本名、读文件、列目录、历史、差异、活跃改动提示、保留策略查询 |
| `draft.go` | 草稿：开、写入、改声明范围、同步基线、解决冲突、放弃、恢复 |
| `merge.go` | 合入（新版本号、内容没变、或结构化冲突）、单文件三方合并 |
| `errors.go` | `core.Error` 和各错误码的 details 类型 |
| `keys.go` | 访问钥匙：认、发、查、吊销，`humd bootstrap` 发第一把 |
| `admin.go` | 建仓、操作记录和哈希链校验、git 导入导出要的底层写入 |
| `retention.go` | 保留策略（「只保留最近几版」）的配置和类型 |
| `events.go` | 事件类型和格式 |
| `deps.go` | 核心层依赖的外部件：对象存储、ID 生成、事件通知 |

## 构建和检查

```sh
go build ./...
go vet ./...
gofmt -l .                                   # 没有输出才对

npx @redocly/cli lint api/openapi.yaml       # 校验接口定义
npx @redocly/cli preview-docs api/openapi.yaml

# 存储层测试要连真的 PostgreSQL：起一个临时库，把连接串交给测试；不设 HUM_TEST_PG_DSN 这些测试就跳过
HUM_TEST_PG_DSN="$(scripts/dev-pg.sh start)" go test ./...
scripts/dev-pg.sh clean                      # 用完停掉并删数据目录

tests/e2e/run.sh                             # 验收清单第 1～17 条：自己起临时库，每条打印 ✓、✗ 或跳过原因

goose -dir migrations postgres "$HUM_PG_DSN" up     # 建表（humd 也能在启动时调 internal/store.Migrate 自己跑）
goose -dir migrations postgres "$HUM_PG_DSN" down   # 删光，只在开发时用
```

建表后自带三行初始数据：主线 `main`（版本号 0）、根目录 `/`、操作记录链头。第一把钥匙用 `humd bootstrap` 发。

## 本机跑起来

配置全走环境变量，完整清单在 `cmd/humd/config.go` 开头。对象存储二选一：`HUM_S3_*`（S3 兼容），或 `HUM_FS_DIR`（本机目录，只用来开发）。

```sh
export HUM_PG_DSN="postgres://hum@localhost:5432/hum?sslmode=disable"
export HUM_FS_DIR=./data/objects
export HUM_MASTER_KEY="$(openssl rand -hex 32)"   # 加密 webhook 密钥；不设就不发 webhook

go build -o bin/ ./cmd/humd ./cmd/hum
bin/humd migrate                                  # serve 默认也会先建表，HUM_MIGRATE=off 关掉
bin/humd bootstrap --principal user:me --author-name Me --author-email me@example.com
export HUM_KEY=<上一步打出来的钥匙>
bin/humd repo create demo                         # 接口层还没有 POST /repos，先用这个
bin/humd serve                                    # 默认听 :8080；/healthz 看进程，/readyz 看库和对象存储

export HUM_SERVER=http://127.0.0.1:8080
export HUM_DRAFT=$(bin/hum draft new "first" --paths /demo/ | jq -r .draft_id)
echo hello | bin/hum write /demo/hello.txt --from -
bin/hum submit
```

## 造数和压测：tools/genrepo

给验收第 19、20 条用。连一台已经起好的 `humd`，全程走 HTTP 接口；仓要先用 `humd repo create` 建好，钥匙要管理员的。规模数字都从命令行传，仓里只放小的默认值。

```sh
export HUM_SERVER=http://127.0.0.1:8080 HUM_KEY_FILE=./admin.key

# 第 19 条：一个目录下先放 300 个子目录，量「写一个文件并合入」和「列这个目录第一页」各 300 次，
# 再加到 3000 个子目录量一遍，比两次的 p99（默认不超过 1.5 倍算过）
go run ./tools/genrepo flat --repo demo --small 300 --large 3000 --samples 300

# 第 20 条（验收用这一条，不要改短）：几类写入方同时写 30 分钟，写完逐条核对。
# --pg-dsn 要指向同一个 humd 的库，少了它 20.a.server、20.f.server 跑不了，报告判 FAIL
go run ./tools/genrepo soak --repo demo --duration 30m --pg-dsn "$HUM_PG_DSN"

# 只想试一下机制：跑 30 秒，20.duration 会是 SKIPPED，要加 --allow-skip 才退出 0，结果不算第 20 条通过
go run ./tools/genrepo soak --repo demo --duration 30s --pg-dsn "$HUM_PG_DSN" --allow-skip
```

- 两个命令都在屏幕上打一份 Markdown 小结，另把完整结果写成 JSON（`--out`，默认放临时目录）；`soak` 还把每次写入的结果逐行记进 `.outcomes.jsonl`。全部检查通过才退出 0。
- `soak` 的写入方：高频改写配了「只保留最近几版」的小 JSON、往「只追加」文件末尾加行、偶尔整篇改文档、少量故意冲突、写回和当前内容一样的内容。个数和速率见 `genrepo soak -h`。它会改写仓里的 `.hum/merge.yaml`，所以要用专门测试的仓。
- 有几项检查要用的接口还没做（`POST /audit:verify`、`GET /drafts?state=`、`GET /changesets/{seq}`）：先试接口，接口没有就用 `--pg-dsn` 直接查库（只读）；两样都没有的检查标成 SKIPPED 并写原因。
- 有一项 SKIPPED，整份报告就判 FAIL、退出 1，小结首行列出跳过了哪几项。自己试跑、只想看机制时加 `--allow-skip` 放行，首行会写明「不是完整验收」；验收不加这个开关。

## 参与开发

先读 [AGENTS.md](./AGENTS.md)：改动规矩、提交信息格式（Conventional Commits）、不能放进仓的东西。

## 许可

还没定，倾向 Apache-2.0。
