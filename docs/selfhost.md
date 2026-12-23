# hum 托管 hum 自己：切换手册

验收清单第 18 条（issue #33）：周日下午起，三个人的 agent 只通过 hum 改 hum，GitHub 上的 `airingursb/hum` 变成 hum 导出的副本。这份手册写的是那天下午照着做的步骤，和切换前的一次彩排。依据是设计稿第 12.8 节的通用迁移步骤，第 12.10 节末尾写了 v0.1 自举是其中最简单的一种：不做影子运行，一次切过去；因为一直往 GitHub 导出，随时能退回。

下面命令里的 `$HUM` 指 humd 的地址（比如 `https://hum.example.com`），`admin.key` 是存管理员钥匙的文件（`chmod 600`）。钥匙一律用 `HUM_KEY_FILE` 从文件读，不写在命令行上，免得留在 shell 历史里。

## 0. 切换前要齐的

| 要什么 | 在哪 |
|---|---|
| 一台三个人都连得到的机器，装了 docker | 谁来出、放哪，由 Airing 定 |
| humd 能导入、导出（真服务端接上 git 桥） | PR #49 |
| 一条命令起整套服务 | `deploy/`，PR #45 |
| GitHub 细粒度令牌：只勾 `airingursb/hum`，Contents 读写，设过期时间 | Airing 在 GitHub 设置里生成，只放在那台机器上的一个文件里（第 1 步） |
| 命令行能建仓、导入、导出（`hum repo create` / `hum import-git` / `hum export-git`） | #43、#53（issue #22） |

## 1. 起服务

在那台机器上：

```sh
git clone https://github.com/airingursb/hum.git && cd hum
cp deploy/.env.example deploy/.env
```

改 `deploy/.env`：

- `HUM_PG_PASSWORD`、`HUM_S3_SECRET_KEY`：各自运行一次 `openssl rand -hex 24`，换成生成的随机值。密码直接插入 PostgreSQL DSN 和 SeaweedFS JSON 配置，hex 只含 `0-9`、`a-f`，无需额外转义或 URL 编码，也避免 base64 的 `/`、`+`、`=` 在 DSN 中造成解析问题。
- `HUM_MASTER_KEY`：`openssl rand -hex 32` 的结果。丢了它，已注册的 webhook 密钥就解不开了，单独存一份。
- `HUM_PUBLIC_URL`、`HUM_S3_PUBLIC_ENDPOINT`：三个人从外面访问用的地址。
- `HUM_BIND`：默认 `127.0.0.1`，humd 和 S3 的映射端口只供本机访问。同机的 HTTPS 反向代理可以直接连接；需要其它机器直连这两个端口时，显式设置 `HUM_BIND=0.0.0.0`，并给两个公开地址配置客户端能访问的 HTTPS 入口。
- `HUM_GIT_HOST=github.com`、`HUM_GIT_USERNAME=airingursb`：凭据只会发给 `github.com`，请求里写别的远端地址也拿不到它。
- 令牌不写进 `.env`，单独放一个文件，用 `HUM_GIT_PASSWORD_FILE_HOST=./git_password` 指过去；compose 把它挂成容器里的 `/run/secrets/git_password`，`docker inspect` 看不到。humd 在容器里是 uid 65532，文件要它能读：`sudo chown 65532 deploy/git_password && chmod 400 deploy/git_password`。`deploy/.env` 里还有别的密钥，也 `chmod 600`。不用 docker、直接跑 humd 的，用 `HUM_GIT_PASSWORD_FILE=<文件>`，效果一样。
- `HUM_GIT_COMMITTER_NAME` / `HUM_GIT_COMMITTER_EMAIL`：导出提交的提交者，比如 `hum` / `hum@ursb.me`。**切换后不要再改**：提交者是提交号的一部分，改了以后同一段历史再导出，提交号会对不上。

```sh
docker compose -f deploy/docker-compose.yml up -d --wait
curl -fsS $HUM/readyz      # {"status":"ok",...,"pg":"ok","object_store":"ok"}
```

对外开放前在前面加一层 https（Caddy、nginx 都行），humd 本身只说 http。

compose 为 humd 留 `30s` 停机宽限时间，覆盖 `HUM_SHUTDOWN_TIMEOUT` 默认的 `20s`。`deploy/git_password` 和 `*.key` 已加入 git 与 Docker 的忽略规则，避免工作区里的凭据进入提交或镜像构建上下文。

## 2. 管理员钥匙和仓

```sh
(umask 077; docker compose -f deploy/docker-compose.yml exec -T humd humd bootstrap \
  --principal user:airing --author-name Airing --author-email airing@ursb.me 2>/dev/null \
  | grep -oE 'hum_[A-Za-z0-9_-]{43}' > admin.key)
```

钥匙只在 bootstrap 的标准输出里出现这一次，日志走标准错误，别把两者存进同一个文件。它能做所有事，另存一份进密码管理器，平时不用。

```sh
docker compose -f deploy/docker-compose.yml exec -T -e HUM_KEY="$(cat admin.key)" humd \
  humd repo create hum --export-remote https://github.com/airingursb/hum.git
```

## 3. 每个人一把钥匙

每个人一把，只管 `/hum/`，能读、写、合入（不给 `--ops` 时默认就是这三样）。agent 用的就是这把，合入记在这个人名下。

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key hum key create --paths /hum/ --kind person --name siyao \
  --principal user:siyao --author-name <GitHub 上的名字> --author-email <GitHub 上的邮箱> --out siyao.key
```

`--principal` 和两个 `--author-*` 一定要写：不写的话这把钥匙记在发钥匙的人（管理员）名下，这个人的合入在操作记录里算成管理员的，导出到 GitHub 的提交作者也会是管理员。作者邮箱用这个人在 GitHub 上认的邮箱，GitHub 才会把提交挂到他名下。

把 `.key` 文件私下交给本人，交完把管理员手里这份删掉。之后谁的钥匙丢了就 `hum key revoke <key>`，不影响别人。

v0.1 里 agent 直接用这个人的钥匙。想让每个 agent 用自己的短期钥匙（撤一个不影响这个人），发钥匙时加 `--ops read,write,merge,issue`，本人再用自己的钥匙签：`hum key create --paths /hum/ --kind session --session <会话名> --ttl 12h --out agent.key`。会话名在整个部署里唯一（v0.3 起，D51），只能用字母、数字和 `._:-`，最多 200 个字符；带上一段随机的部分，比如 `review-$(openssl rand -hex 4)`，免得和别人起的 `review` 撞上回 409。

## 4. 导入（切换那一刻做）

导入要求仓里还是空的，所以**切换那一刻再导入**，这样 GitHub 上到那时为止的提交都在里面，不用补同步。导入前在群里说一声「GitHub 停写」。

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key hum import-git https://github.com/airingursb/hum.git --to /hum/ --wait
```

`--wait` 等任务结束再打结果；断了用 `hum import-git --job <job_id> --wait` 接着看，任务本身在服务端继续跑。

核对（第 3 条）：任务结果里的 `commits_imported` = `git rev-list --first-parent --count main`，`tree_mismatches` 是 0；`hum cat /hum/README.md` 和 GitHub 上一样。导入以后，hum 记下 GitHub 当时的头提交，之后的导出都接在它后面，GitHub 那边只会快进，不用强推。

**导入完马上合入第一笔、导出一次**，再通知大家 `git pull`。原因：导入时 GitHub 的头提交在 hum 里对应的是旧历史线（`hum resolve-git hum <它>` 回 `legacy/hum@N`），第 5 步开草稿要的是主线版本，`--base legacy/hum@N` 会被拒。第一笔合入导出以后，GitHub 的头提交就对应 `main@2` 了，大家拉下来再按第 5 步走。第一笔改什么都行，比如在 README 里写一句「源头已经搬到 hum」：

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key
export HUM_SERVER HUM_KEY_FILE
export HUM_DRAFT=$(hum draft new "docs: hum is now the source" --paths /hum/README.md | jq -r .draft_id)
hum cat /hum/README.md | jq -r .content > README.md   # hum cat 打的是 JSON，正文在 .content
printf '\n> 从切换这天起，源头是 hum；GitHub 上是 hum 导出的副本，别直接往这里推。\n' >> README.md
hum write /hum/README.md --from README.md && hum submit
hum export-git /hum/ --wait
```

## 5. 每个人的 agent 改成走 hum

在自己电脑上：

```sh
export HUM_SERVER=$HUM HUM_KEY_FILE=~/.hum/siyao.key
hum whoami
```

命令行一轮写入。**草稿要开在本地克隆所在的那个版本上**：`hum write` 不带 `--base-blob` 时，拿草稿里当前的内容当基线；草稿开在最新的 main 上、而本地克隆落后的话，这次写入会把克隆没看到的别人的改动直接盖掉，既不合并也不报冲突（#58）。所以先 `git pull`，再把克隆的 HEAD 换成 hum 的版本号当草稿的起点：

```sh
git pull --ff-only
base=$(hum resolve-git hum "$(git rev-parse HEAD)" | jq -r '"\(.ref)@\(.seq)"')
export HUM_DRAFT=$(hum draft new "fix: ..." --paths /hum/internal/merge/ --base "$base" | jq -r .draft_id)
hum write /hum/internal/merge/diff3.go --from internal/merge/diff3.go
hum submit
```

这样合入时，克隆之后别人改过的文件会走三方合并，合不上就回冲突，不会丢。

用 MCP 的 agent（Claude Code 等）加一个 `hum mcp` 服务，环境变量同上：

```sh
claude mcp add hum -e HUM_SERVER=$HUM -e HUM_KEY_FILE=$HOME/.hum/siyao.key -- hum mcp
```

MCP 那边同理：`hum_draft_open` 带 `base: "main@N"`（克隆对应的版本），或者每次 `hum_write` 带 `base_blob`。

本机的 git 克隆从这时起只用来读和跑测试：`git pull` 拿到的是 hum 导出的副本。不要再往 GitHub 推。克隆只会跟到最后一次导出，所以导出越勤，上面说的落后越少（第 6 步）。

## 6. 合入以后导出到 GitHub

每次合入以后都导出一次（克隆靠它跟上，见第 5 步）：

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key hum export-git /hum/ --wait
```

不给 `--push` 就推到建仓时登记的远端；导出要管理员权限，所以只有拿管理员钥匙的人做。

导出是确定的：同一段历史谁来导、导几次，提交号都一样。有人绕过 hum 直接往 GitHub 推了，导出会拒绝推送并报「远端被 hum 以外的人改过」（`ErrRemoteMoved`），这时先停下来，决定把那个提交导进 hum 还是覆盖掉。

## 7. 第 18 条怎么核

周日晚上：

1. GitHub 上切换以后的每个提交，说明末尾都有 `Hum-Changeset: main@N`，提交者是第 1 步配的那个身份。
2. 随便挑几个，`hum resolve-git hum <提交号>` 回的 `main@N` 和尾注一致。
3. `git ls-remote https://github.com/airingursb/hum.git main` 等于最后一次导出任务结果里的 `head`。
4. `hum audit verify` 通过。

## 8. 退回 GitHub

GitHub 一直有到最后一次导出为止的全部历史，所以退回就是：先导出一次，在群里说「回到 GitHub」，大家改回直接推 GitHub。hum 里最后一次导出之后合入的改动，导出一次就到了 GitHub，不会丢。

## 彩排（切换前做一次）

用同一台机器，换一个仓名：

1. `humd repo create hum-rehearsal --export-remote <一个空的私有仓，或服务器上的裸仓 /var/lib/hum/git/rehearsal.git>`。
2. 按第 4 步导入 `airingursb/hum`，只是 `--to /hum-rehearsal/`。
3. 一个人按第 5 步改一个文件、合入；第 6 步导出到彩排远端。
4. 按第 7 步核一遍；再导出一次，确认提交号不变、远端没有新提交。
5. 删掉彩排用的远端。hum 里的 `hum-rehearsal` 留着不碍事。

12-19 凌晨在本机按这份手册彩排过一次（humd 用 #49、命令行用 `siyao/cli-patch`，源仓是 `siyao/cli-patch` 那段 58 个主线提交的历史，GitHub 换成本机的裸仓）：导入 58 个提交、11,342 个文件核对无差；`hum cat` 读出的 README 和 git 逐字节一样；按第 3 步发的钥匙写一笔、合入；导出推上去是快进，作者是这个人、提交者是 hum、说明末尾有 `Hum-Changeset: main@2`；再导出一次不产生新提交；操作记录校验通过。彩排里查出的三个问题已经修了：`HUM_GIT_WORKDIR` 目录不存在时导入导出全失败（#49）；`hum resolve-git` 只认 40 位完整提交号（#54）；第 3 步发钥匙没写 `--principal` 和作者，钥匙会记在管理员名下（本手册）。

12-19 中午在切换要用的那台服务器上，用真的 GitHub 私有仓又彩排了一次（导入 `/hum-rehearsal/`，导出到 GitHub main 的一份本地拷贝）：用令牌拉取私有仓、4 个提交 105 个文件核对无差；写一笔合入后导出是快进，提交者是 hum、说明末尾有尾注；再导出不产生新提交；`hum resolve-git` 用 7 位短号查得到；操作记录校验通过。令牌往 GitHub 真推一个临时分支再删掉也试过。

`deploy/smoke.sh` 每次 CI 都在容器里跑一遍这套的缩小版（建一个小 git 仓、导入、改一笔、导出，核对是快进），彩排主要验的是 GitHub 那一段：凭据、网络、私有仓。
