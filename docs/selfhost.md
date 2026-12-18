# hum 托管 hum 自己：切换手册

验收清单第 18 条（issue #33）：周日下午起，三个人的 agent 只通过 hum 改 hum，GitHub 上的 `airingursb/hum` 变成 hum 导出的副本。这份手册写的是那天下午照着做的步骤，和切换前的一次彩排。依据是设计稿第 12.8 节的通用迁移步骤，第 12.10 节末尾写了 v0.1 自举是其中最简单的一种：不做影子运行，一次切过去；因为一直往 GitHub 导出，随时能退回。

下面命令里的 `$HUM` 指 humd 的地址（比如 `https://hum.example.com`），`$ADMIN` 指管理员钥匙。

## 0. 切换前要齐的

| 要什么 | 在哪 |
|---|---|
| 一台三个人都连得到的机器，装了 docker | 谁来出、放哪，由 Airing 定 |
| humd 能导入、导出（真服务端接上 git 桥） | PR #49 |
| 一条命令起整套服务 | `deploy/`，PR #45 |
| GitHub 细粒度令牌：只勾 `airingursb/hum`，Contents 读写，设过期时间 | Airing 在 GitHub 设置里生成，只放进那台机器的 `deploy/.env` |
| 命令行能建仓、导入、导出（`hum repo create` / `hum import-git` / `hum export-git`） | `siyao/cli-patch`（issue #22） |

## 1. 起服务

在那台机器上：

```sh
git clone https://github.com/airingursb/hum.git && cd hum
cp deploy/.env.example deploy/.env
```

改 `deploy/.env`：

- `HUM_PG_PASSWORD`、`HUM_S3_SECRET_KEY`：换成随机值。
- `HUM_MASTER_KEY`：`openssl rand -hex 32` 的结果。丢了它，已注册的 webhook 密钥就解不开了，单独存一份。
- `HUM_PUBLIC_URL`、`HUM_S3_PUBLIC_ENDPOINT`：三个人从外面访问用的地址。
- `HUM_GIT_HOST=github.com`、`HUM_GIT_USERNAME=airingursb`、`HUM_GIT_PASSWORD=<上面的令牌>`：凭据只会发给 `github.com`，请求里写别的远端地址也拿不到它。
- `HUM_GIT_COMMITTER_NAME` / `HUM_GIT_COMMITTER_EMAIL`：导出提交的提交者，比如 `hum` / `hum@ursb.me`。**切换后不要再改**：提交者是提交号的一部分，改了以后同一段历史再导出，提交号会对不上。

```sh
docker compose -f deploy/docker-compose.yml up -d --wait
curl -fsS $HUM/readyz      # {"status":"ok",...,"pg":"ok","object_store":"ok"}
```

对外开放前在前面加一层 https（Caddy、nginx 都行），humd 本身只说 http。

## 2. 管理员钥匙和仓

```sh
docker compose -f deploy/docker-compose.yml exec humd humd bootstrap \
  --principal user:airing --author-name Airing --author-email airing@ursb.me
```

打出来的钥匙只显示这一次。它能做所有事，存进密码管理器，平时不用。

```sh
docker compose -f deploy/docker-compose.yml exec -e HUM_KEY="$ADMIN" humd \
  humd repo create hum --export-remote https://github.com/airingursb/hum.git
```

## 3. 每个人一把钥匙

每个人一把，只管 `/hum/`，能读、写、合入（不给 `--ops` 时默认就是这三样）。agent 用的就是这把，合入记在这个人名下。

```sh
HUM_SERVER=$HUM HUM_KEY=$ADMIN hum key create --paths /hum/ --kind person --name siyao \
  --principal user:siyao --author-name <GitHub 上的名字> --author-email <GitHub 上的邮箱> --out siyao.key
```

`--principal` 和两个 `--author-*` 一定要写：不写的话这把钥匙记在发钥匙的人（管理员）名下，这个人的合入在操作记录里算成管理员的，导出到 GitHub 的提交作者也会是管理员。作者邮箱用这个人在 GitHub 上认的邮箱，GitHub 才会把提交挂到他名下。

把 `.key` 文件私下交给本人。之后谁的钥匙丢了就 `hum key revoke <key>`，不影响别人。

## 4. 导入（切换那一刻做）

导入要求仓里还是空的，所以**切换那一刻再导入**，这样 GitHub 上到那时为止的提交都在里面，不用补同步。导入前在群里说一声「GitHub 停写」。

```sh
HUM_SERVER=$HUM HUM_KEY=$ADMIN hum import-git https://github.com/airingursb/hum.git --to /hum/ --wait
```

`--wait` 等任务结束再打结果；断了用 `hum import-git --job <job_id> --wait` 接着看，任务本身在服务端继续跑。

核对（第 3 条）：任务结果里的 `commits_imported` = `git rev-list --first-parent --count main`，`tree_mismatches` 是 0；`hum cat /hum/README.md` 和 GitHub 上一样。导入以后，hum 记下 GitHub 当时的头提交，之后的导出都接在它后面，GitHub 那边只会快进，不用强推。

## 5. 每个人的 agent 改成走 hum

在自己电脑上：

```sh
export HUM_SERVER=$HUM HUM_KEY_FILE=~/.hum/siyao.key
hum whoami
```

命令行一轮写入：

```sh
export HUM_DRAFT=$(hum draft new "fix: ..." --paths /hum/internal/merge/ | jq -r .draft_id)
hum write /hum/internal/merge/diff3.go --from internal/merge/diff3.go
hum submit
```

用 MCP 的 agent（Claude Code 等）加一个 `hum mcp` 服务，环境变量同上：

```sh
claude mcp add hum -e HUM_SERVER=$HUM -e HUM_KEY_FILE=$HOME/.hum/siyao.key -- hum mcp
```

本机的 git 克隆从这时起只用来读和跑测试：`git pull` 拿到的是 hum 导出的副本。不要再往 GitHub 推。

## 6. 合入以后导出到 GitHub

每次合入（或者攒几次）以后导出一次：

```sh
HUM_SERVER=$HUM HUM_KEY=$ADMIN hum export-git /hum/ --wait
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
2. 按第 4 步导入 `airingursb/hum`（`"repo":"hum-rehearsal"`）。
3. 一个人按第 5 步改一个文件、合入；第 6 步导出到彩排远端。
4. 按第 7 步核一遍；再导出一次，确认提交号不变、远端没有新提交。
5. 删掉彩排用的远端。hum 里的 `hum-rehearsal` 留着不碍事。

12-19 凌晨在本机按这份手册彩排过一次（humd 用 #49、命令行用 `siyao/cli-patch`，源仓是 `siyao/cli-patch` 那段 58 个主线提交的历史，GitHub 换成本机的裸仓）：导入 58 个提交、11,342 个文件核对无差；`hum cat` 读出的 README 和 git 逐字节一样；按第 3 步发的钥匙写一笔、合入；导出推上去是快进，作者是这个人、提交者是 hum、说明末尾有 `Hum-Changeset: main@2`；再导出一次不产生新提交；操作记录校验通过。彩排里查出的两个问题已经修了：`HUM_GIT_WORKDIR` 目录不存在时导入导出全失败（#49）；`hum resolve-git` 只认 40 位完整提交号（#54）。

`deploy/smoke.sh` 每次 CI 都在容器里跑一遍这套的缩小版（建一个小 git 仓、导入、改一笔、导出，核对是快进），彩排主要验的是 GitHub 那一段：凭据、网络、私有仓。
