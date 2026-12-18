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
- **表结构只加新迁移**：`migrations/` 里已经合进 main 的文件不改，改表就新建下一个编号的文件，Up 和 Down 都要写。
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

## 分支和推送

- 不往 `main` 直接推大改动：开分支，名字写 `<人>/<做什么>`，比如 `airing/merge-cas`，提 PR 合进 `main`。
- 不对 `main` 做 force push。

## 绝对不放进仓的东西

- 密钥、令牌、钥匙、`.env`。
- 任何公司或雇主的内部数据：内部系统名、内部域名、统计数字、同事名字、内部文档原文。造数脚本只放通用的生成逻辑，规模参数从命令行传。
- 从别的项目抄来的代码。可以借鉴别人的思路，不复制代码；照着用到的第三方测试数据要保留它的许可声明（比如 `testdata/golden/` 用的 Apache-2.0 用例）。
