# AGENTS.md

给在这个仓里干活的 agent（Claude Code、Codex 等）和人看的规矩。`CLAUDE.md` 是指向本文件的软链，只改这一份。

## hum 是什么

给 agent 用的版本化文件库，代码和文档都能放：内容只在服务端放一份，人和很多 agent 同时往里写，每次改动都有版本。服务端 `humd`，命令行 `hum`，Go 写。目录结构和怎么跑见 [README.md](./README.md)。

## 动手前先读

1. [README.md](./README.md)：目录结构、怎么构建。
2. [docs/design/](./docs/design/)：设计稿，改到哪一块就先读哪一节。
3. [docs/DECISIONS.md](./docs/DECISIONS.md)：已定和待定的取舍。和设计稿冲突时以已定的 DECISIONS 为准。

## 改动规矩

- **接口先改定义**：改接口先改 `api/openapi.yaml`，再改代码。
- **表结构只加新迁移**：`migrations/` 里已经合进 main 的文件不改，改表就新建下一个编号的文件，Up 和 Down 都要写。编号跟着合入顺序走：合之前看一眼 `main` 上最大的编号，被别人先占了就改成下一个，goose 不接受后补的小编号。
- **错误码三处一致**：`internal/apierr/codes.go`、`api/openapi.yaml` 的 `ErrorCode`、`docs/errors.md`，加一个码三处都要加。
- **改了设计就改文档**：行为和设计稿不一样了，同一个提交里改 `docs/design/` 对应那一节，或在 `docs/DECISIONS.md` 加一条。
- **提交前跑**：
  ```sh
  gofmt -l .          # 没有输出才对
  go vet ./...
  go build ./...
  go test ./...
  ```
  改了 `api/openapi.yaml` 再跑 `npx @redocly/cli lint api/openapi.yaml`。

## 提交信息：Conventional Commits

格式：

```
<类型>(<范围>): <一句话说做了什么>

<正文：为什么这么改，可选>

<脚注：关联、不兼容说明、Co-Authored-By，可选>
```

- **类型**只用这几个：

  | 类型 | 用在 |
  |---|---|
  | `feat` | 新功能 |
  | `fix` | 修 bug |
  | `docs` | 只改文档 |
  | `refactor` | 不改行为的重构 |
  | `test` | 只加、改测试 |
  | `perf` | 性能 |
  | `build` | 构建、依赖、`go.mod` |
  | `ci` | CI 配置 |
  | `chore` | 其它杂事 |

- **范围**写改的是哪块，取目录名：`api`、`core`、`merge`、`store`、`gitbridge`、`audit`、`events`、`auth`、`cli`、`humd`、`migrations`、`deploy`、`design`。跨好几块就不写范围。
- **标题**用英文，小写开头，祈使句（`add`，不是 `added`），不加句号，不超过 72 个字符。
- **一个提交只做一件事**。改了接口又顺手修了个无关的 bug，就拆成两个提交。
- **不兼容的改动**在类型后加 `!`，并在脚注写 `BREAKING CHANGE: <改了什么、怎么迁>`。
- agent 写的提交在最后加 `Co-Authored-By:` 一行，写清是哪个模型。

例子：

```
feat(core): reject merges whose base is older than the retention window
fix(store): keep path_versions intervals closed on rename
docs(design): describe retention reclaim in 6.13
build: pin goose to v3.22.1
feat(api)!: rename BASE_TOO_OLD to BASE_EXPIRED

BREAKING CHANGE: clients matching on BASE_TOO_OLD must switch to BASE_EXPIRED.
```

## 用 issue 分工

这个仓由几个人各自带着 agent 同时写，最容易出的事是两边做了同一件事、或改了同一个目录。下面几条就是防这个的。

### 一件事一张 issue

- 每件要做的事先有一张 issue，写清做什么、对应设计稿哪一节、怎么算做完。改错字、格式这类几分钟的小事可以不开。
- issue 用标签分归属，和设计稿 19.3 的目录归属一致：

  | 标签 | 归谁 | 目录 |
  |---|---|---|
  | `core` | 服务端核心 | `cmd/humd/`、`internal/core/`、`internal/merge/` |
  | `access` | 接入层和客户端 | `cmd/hum/`、`internal/api/`、`internal/auth/`、`internal/events/`、`internal/client/`、`internal/mcpserver/` |
  | `storage` | git 桥、存储、部署、测试 | `internal/store/`、`internal/gitbridge/`、`internal/audit/`、`migrations/`、`deploy/`、`tests/e2e/`、`testdata/`、`tools/` |
  | `contract` | 三人一起 | `api/openapi.yaml`、`migrations/0001_init.sql`、`internal/core/*.go` 的接口、`docs/errors.md`、本文件 |

- 一个版本的 issue 都挂在同名里程碑下（比如 `v0.1`）。大的 issue 拆成子 issue，挂在父 issue 下面。

### 动手前先查三处

人和 agent 都一样，开工前跑一遍：

```sh
gh issue view <号>                  # 有没有人认领（assignee）、评论里有没有人说在做
gh pr list --state open             # 有没有 PR 在做同一块，包括草稿 PR
git fetch && git branch -r          # 有没有分支在做同一块（分支名里带 issue 号）
```

三处都没人在做，才认领。**发现已经有人做了一部分，停下来在 issue 里说，不要另写一份。** agent 遇到这种情况要停下来告诉人，不自己决定重写、合并还是丢掉别人的代码。

### 认领和放手

- 认领：把自己设成 assignee（`gh issue edit <号> --add-assignee @me`），并在 issue 里留一句「我开始做，分支 `<分支名>`」。
- 开工后尽早推分支、开草稿 PR（`gh pr create --draft`），正文写 `Closes #<号>`。别人看 PR 列表就知道谁在做什么、做到哪了。
- 做到一半不做了：在 issue 里说清做到哪、分支留不留，再取消 assignee。
- 一个人同时认领的 issue 别太多，手上做着的就一两张，其余留给别人挑。

### 别人归属的活

- 不替别人做已经认领的 issue。想帮忙先在那张 issue 里问，对方同意了再动手。
- 还没人认领、但标签归别人的 issue：先在 issue 里说一声，等对方回复。周末时间紧的话，对方 2 小时没回复可以先做，并在 issue 里写明。
- 为了联调需要别人那块的临时实现（比如假服务端、桩代码），放在自己的目录或测试文件里，不往对方目录里写正式实现。
- 做着做着发现要改别人的目录：在对应 issue 里 @ 对方，说要改什么、为什么，对方同意了再改，或请对方改。

### 改共享约定

`contract` 那几个文件（接口定义、建表、核心接口、错误码、本文件）三个人都在用：

- 单独一个 PR，不和功能代码混在一起，打 `contract` 标签。
- 和别的 PR 一样，作者自己判断没问题就可以合，不用等别人点同意。
- 先合进 `main`，各自的分支再 rebase 上来用，不要在功能分支里顺手改约定。

## 分支和合入

- **`main` 只经 PR 合入**，不直接推，不 force push。合入前 CI 要绿，并且跟上最新的 `main`。
- **作者自己判断没问题就可以合**：三个人是平等的，不用等别人点同意，点过同意之后又推了新提交也不用重新批。别人有意见照样在 PR 里提，作者看了再定。
- **分支名** `<人>/<issue 号>-<做什么>`，比如 `airing/12-merge-config`、`siyao/20-api-idem`。一张 issue 一个分支、一个 PR；一个 PR 只关它自己那张 issue。
- **从最新的 `main` 拉分支**。要叠在别人还没合的 PR 上，就把 PR 的目标分支设成那个分支，并在正文写明「叠在 #<号> 上」；那个 PR 合进 `main` 后，改回目标 `main`。
- **合入方式用 Squash and merge**：一个 PR 在 `main` 上变成一个提交，提交标题就是 PR 标题，所以 PR 标题也按 Conventional Commits 写，末尾带 `(#<PR 号>)`。
- **自己的分支**可以 rebase、`git push --force-with-lease`；**别人的分支不推**，有意见在 PR 里评论，或者自己另开分支。
- **合完就删分支**。草稿 PR 放了几天没动的，在 PR 里问一句还要不要。
- **联调分支**（比如 `<人>/integration`）只用来把几个没合的 PR 拼在一起试，不往里加新代码，也不合进 `main`。

## 绝对不放进仓的东西

- 密钥、令牌、钥匙、`.env`。
- 任何公司或雇主的内部数据：内部系统名、内部域名、统计数字、同事名字、内部文档原文。造数脚本只放通用的生成逻辑，规模参数从命令行传。
- 从别的项目抄来的代码。可以借鉴别人的思路，不复制代码；照着用到的第三方测试数据要保留它的许可声明（比如 `testdata/golden/` 用的 Apache-2.0 用例）。
