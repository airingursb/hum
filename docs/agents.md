# agent 怎么用 hum

给接上 hum 的 agent（Claude Code 等）和带它的人看。写的是怎么读、怎么开草稿、怎么写、怎么合入，以及最容易出错的几处。接口和错误码的全集在 [`api/openapi.yaml`](../api/openapi.yaml) 和 [`docs/errors.md`](./errors.md)，命令行在 [设计稿第十节](./design/10-cli.md)，自举（hum 托管它自己）的步骤在 [`docs/selfhost.md`](./selfhost.md)。

## 一、三条规矩

1. **写之前先读，写的时候带上你读到的版本。** hum 用 `base_blob`（你改之前那份内容的 sha256）判断你有没有看过最新的内容。带对了，别人中间改过的文件会走三方合并，合不上就回 `MERGE_CONFLICT`；带错了，或者拿草稿里的内容当基线而你的本地文件其实是旧的，就会把别人的改动悄悄盖掉（#58）。
2. **开草稿时声明路径范围，只写范围里的文件。** 范围外的写回 `OUT_OF_DRAFT_SCOPE`；要扩就 `hum draft scope <草稿> --add <路径>`。开草稿的返回里有 `active_changes`：别的草稿也在改这些路径，只是提示，不上锁。
3. **照错误里的 `next` 做。** 每个错误都带 `code`、`message`、`details`、`next`（下一步命令）和 `retryable`。`retryable: true` 的用同一个幂等键原样重发；`false` 的重发没用。

## 二、用 MCP（`hum mcp`）

接到 Claude Code：

```sh
claude mcp add hum -e HUM_SERVER=<服务端地址> -e HUM_KEY_FILE=$HOME/.hum/<你>.key -- "$(command -v hum)" mcp
```

`hum` 写完整路径：从程序坞打开的桌面应用不读 `~/.zshrc`，找不到 `go install` 装在 `~/go/bin` 里的 `hum`。钥匙文件权限 600，只填文件路径，不要把钥匙本身贴进配置或对话。

一轮写入：

| 步 | 工具 | 要点 |
|---|---|---|
| 读 | `hum_read` / `hum_read_many` / `hum_list` | 读到的 `blob` 会记在这个会话里，后面 `hum_write` 不带 `base_blob` 时就用它 |
| 开草稿 | `hum_draft_open` | `paths` 写要改的文件或目录（目录以 `/` 结尾）；要和本地内容对齐时带 `base: "main@N"` |
| 写 | `hum_write` / `hum_delete` | 一次一个文件，每次生成一个新修订；没读过的文件不带 `base_blob` 就当新文件加；超过 1 MB 的用命令行 |
| 看 | `hum_draft_status` | 草稿状态、修订号、基线、改了什么、有没有冲突 |
| 合入 | `hum_submit` | 成功返回 `main@N`；冲突时 `details` 里逐个列出冲突，`next` 说下一步 |
| 冲突 | `hum_sync`、`hum_resolve` | 先 `hum_sync` 把草稿跟到最新主线，再对每个冲突文件 `hum_resolve`：`take` 是 `draft`（留自己的）、`target`（用主线的）或 `content`（用你给的合好的内容） |
| 放弃 | `hum_abandon` | 30 天内可以用命令行 `hum draft restore` 恢复 |

## 三、用命令行

输出默认是一行 JSON（`"ok": true|false`），给 agent 解析；`-H` 是给人看的表格，格式不保证稳定，不要解析。退出码：0 成功，3 权限或范围不对，4 冲突或修订号对不上，6 可以重试，其他见 `docs/errors.md`。

### 有本机工作区时（`hum checkout`）

工作区命令在 #86 合入以后才有；之前用下一小节的 git 克隆写法。

```sh
hum checkout /hum/ --dir ~/work/hum     # 摆出当前主线，记下基线版本和每个文件的哈希
cd ~/work/hum
# 改、go build、go test
hum status                              # 改了什么
hum write -m "fix: ..."                 # 没有草稿就按工作区基线开一个，把改动都写进去
hum submit                              # 合入；成功后工作区跟到新版本
hum sync                                # 别人合入以后：只下载变了的，本地改动保留，合不上的写冲突标记
```

编译产物要写进 `.gitignore` 或 `.humignore`，不然 `hum write` 会把它也写进去。

### 只有 git 克隆时（hum 导出到 GitHub 的副本）

适用于源头在 hum、往 GitHub 导出的仓。hum 这个仓自己 2026-12-20 起改回以 GitHub 为准（见 README），服务器上的 `/hum/` 是导入的副本、不往回导出，改 hum 本身照常在 GitHub 开 PR。

```sh
git stash push -u && git pull --ff-only && git stash pop   # 克隆有改动时先收起来
base=$(hum resolve-git hum "$(git rev-parse HEAD)" | jq -r '"\(.ref)@\(.seq)"')
export HUM_DRAFT=$(hum draft new "fix: ..." --paths /hum/internal/merge/ --base "$base" | jq -r .draft_id)
# 改、go build、go test
scripts/hum-write-changed.sh --prefix /hum/ --dry-run      # 先看会写哪些文件
scripts/hum-write-changed.sh --prefix /hum/ && hum submit
```

草稿一定要开在克隆所在的那个版本上（`--base`），不要开在最新主线上。克隆只跟到最后一次导出，别直接往 GitHub 推。

`hum write` 能写 100 MB 以内的文件（#93），1 MB 以上的会先上传再写进草稿。

### 后台程序一次写完（`hum commit`，v0.2）

不想管草稿的程序（定时建档、回写结果）用一条命令写完并合入，服务端建临时草稿、写、合一次做完（`POST /commit`，设计稿 7.8，D45）：

```sh
base=main@$(hum refs | jq '.refs[] | select(.name == "main") | .head_seq')   # 任务第一次跑时读一次，比如 main@1840；记下来，重跑时用同一个
hum commit -m "kb: register design doc for HUM-12" --idempotency-key "kb-indexer:wq_88213" --base "$base" \
  /kb/topics/foo/owners.json=./owners.json --rm /kb/topics/foo/old.md
```

- 同一件事重试用同一个 `--idempotency-key`，**并且带同一个 `--base main@N`**：服务端在写和合之间重启过也只合一次，重跑拿回第一次的结果。不带 `--base` 的话，重跑时读到的是第一次合入之后的主线，请求变了，同一个键会回 `IDEM_KEY_REUSED`；`hum commit` 这时会提示带上那次的 `--base` 重跑，或 `hum draft list --kind commit --state merged` 看一下（`-H` 下 `hum commit` 会在 stderr 打出发出去的 `base`）。
- 一次可以改很多文件（`POST /commit` 最多 1000 个改动）；`hum commit` 按 100 个一批读，第一批之后固定在读到的版本上。
- 每个文件不超过 1 MB（内容内联发出去）；更大的走开草稿、`hum write`、`hum submit`。
- 合不上默认留下临时草稿，`hum draft list --kind commit` 能看到，照常 `hum conflicts`、`hum resolve`、`hum submit`；加 `--abandon-on-conflict` 就直接放弃（要找回用 `hum draft restore <草稿>`，冲突还在）。
- 内容没变时返回 `unchanged: true`，主线不动。

## 四、常见错误怎么处理

| 错误码 | 什么意思 | 怎么办 |
|---|---|---|
| `MERGE_CONFLICT`（退出码 4） | 三方合并合不上 | `hum conflicts <草稿>` 看是哪个文件、哪几行；`hum resolve <草稿> <路径> --take draft\|target\|file`；再 `hum submit` |
| `REF_MOVED`（6） | 合入时主线被别人抢先推进，服务端重试几次还没抢到 | 用同一个幂等键再 `hum submit` |
| `REV_MISMATCH` | 草稿被另一个进程先写了 | `hum draft show` 看当前修订，基于它重写 |
| `OUT_OF_DRAFT_SCOPE` | 写的文件不在草稿范围里 | `hum draft scope <草稿> --add <路径>` |
| `PATH_FORBIDDEN`（3） | 钥匙管不到这个路径 | `hum key show` 看自己的范围；要更大的范围找发钥匙的人 |
| `IDEM_IN_PROGRESS` | 同一个幂等键的上一个请求还在跑 | 等 `Retry-After` 秒，原样重发 |
| `BASE_MISMATCH`（工作区，#86） | 草稿的基线和工作区不一样 | `hum sync` |

从 hum 读文件改完再写回时用 `hum cat -H <路径>` 拿原样正文；不带 `-H` 打的是一行 JSON，别把它当文件内容写回去。

写请求都带幂等键（命令行自己生成，也可以 `--idempotency-key` 指定）：断网、超时后用同一个键重发，最多生效一次。

## 五、不要做的事

- 不要把钥匙写进仓库、日志、提交说明或对话；钥匙文件只放本机，权限 600。
- 不要用别人的钥匙，也不要给自己签超出本人范围的钥匙。
- 不要不看就 `hum write`：不带路径时它会把所有没被忽略的新文件都写进草稿。先 `hum status` 看一眼，编译产物和 `node_modules`、`.env` 之类写进 `.gitignore` 或 `.humignore`。
- 源头在 hum 的仓，不要绕过 hum 直接往它导出的 GitHub 副本推：导出那边发现远端被人改过会停下，要人来处理（`docs/selfhost.md` 第 6 步）。
