# 十、客户端 hum

`hum` 是一个 Go 写的单文件命令行，放在仓里的 `cmd/hum/`。它只走第九节的 HTTP 接口，不碰数据库和对象存储。主要用户是 agent，所以默认输出 JSON、从不弹交互（9.10）；人加 `-H` 看表格。同一个程序里还有 `hum mcp`（本机 MCP 服务，10.9）。

它有两种用法，同一套命令：

### 不落盘：直接读写服务端

不检出任何东西。`hum cat` 读、`hum draft new` 开草稿、`hum write 路径 --from 文件` 或从标准输入写、`hum submit` 合入。agent 只改三五个文件时最省事，也是 `hum mcp` 的做法。

### 工作区：检出一部分目录到本机

`hum checkout` 只把要的目录摆到本机，照常用编辑器改、跑测试；`hum status` 看改了什么，`hum write`（不带路径）把改了的文件都写进草稿，`hum sync` 跟到最新。要编译、跑测试时用这种。

两个动词别弄混：`hum write` 是**写进草稿**（生成一个新修订，别人还看不到），`hum submit` 是**合入主线**。接入方如果想在自己的命令行里再包一层、替它填上自己系统里的身份，见第十五节。

## 10.1 全部命令

「v0.1」一列：「有」是这个周末做，「后面」是 v0.1 之后。所有命令都认 `-H`、`--server`、`--key-file`、`-v`；收版本的地方都认 9.1 的版本写法，参数一律叫 `--ref`（见 `docs/DECISIONS.md` 的 D35）。路径既可以写绝对路径（`/hum/docs/`），也可以写相对当前仓的写法（`docs/`），命令行自己补成绝对路径（见 D23）。

| 类 | 命令 | 做什么 | 例子 | v0.1 |
|---|---|---|---|---|
| 登录 | `hum auth set` | 记下服务端地址和钥匙文件位置（钥匙本身不写进配置，只记文件路径）；不弹交互 | `hum auth set --server https://hum.example.com --key-file ~/.hum/keys/main` | 有 |
| 登录 | `hum auth status` | 当前用的是哪把钥匙、背后是谁、能读写哪些路径、什么时候过期 | `hum auth status -H` | 有 |
| 读 | `hum ls` | 列目录 | `hum ls /hum/internal/ --depth 2` | 有 |
| 读 | `hum cat` | 读一个文件，不落盘；可以只读几行（可以多段）；`--ref` 读历史版本或草稿里的版本 | `hum cat /hum/internal/merge/diff3.go --lines 10-40`<br>`hum cat /hum/go.mod --ref main@1200` | 有 |
| 读 | `hum log` | 一个路径的改动历史，跨过导入点接上旧历史线。被保留策略回收的版本默认并成一条，加 `--expand` 逐条列 | `hum log /hum/internal/merge/diff3.go --limit 20` | 有 |
| 读 | `hum retention show` | 看一个路径配没配「只保留最近几版」、保留多少、最早还能读哪一版（第 6.13 节） | `hum retention show /kb/topics/x/state/owners.json` | 有 |
| 读 | `hum show` | 看一个变更集：说明、来源、改了哪些文件 | `hum show main@1237 --patch` | 有 |
| 读 | `hum diff` | 不带参数：工作区相对基线改了什么；带两个版本：服务端两个版本之间的差异；带草稿号：草稿的改动 | `hum diff`<br>`hum diff main@1230 main@1237 /hum/internal/`<br>`hum diff d_01JFR2` | 有（不带参数时只列文件，同 `hum status`；工作区的 `--patch` 后面） |
| 读 | `hum refs` | 列出各条线和头版本、冻结没有 | `hum refs -H` | 有 |
| 读 | `hum resolve-git` | 旧 git 提交号换成变更集 | `hum resolve-git hum 3f9a2c1` | 有 |
| 读 | `hum blame` | 逐行来源 | `hum blame /hum/internal/merge/diff3.go` | 后面 |
| 工作区 | `hum checkout` | 稀疏检出：只把这些目录的文件摆到本机。`--profile` 按 `.hum/workspace.yaml` 把依赖一起检出（10.6）；本机缓存里有的不下载 | `hum checkout /hum/ --dir ~/work/hum`<br>`hum checkout --profile api` | 有（`--profile`、本机缓存、`--repair` 后面，见 10.2.1） |
| 工作区 | `hum status` | 本机改了什么（和基线比）、当前草稿和修订号、有没有冲突 | `hum status` | 有（10.2.1） |
| 工作区 | `hum sync` | 把草稿基线和工作区跟到最新：只下载变了的文件，本机改动保留，合不上的写冲突标记 | `hum sync`<br>`hum sync d_01JFR2 --to main@1240` | 有（10.2.1） |
| 工作区 | `hum follow` | 跟随器：订阅合入事件，一直把一个本地目录更新到最新主线。给还要读本地文件的服务用，目录只读 | `hum follow /kb/ /srv/kb` | 有 |
| 草稿 | `hum draft new` | 开草稿，先声明路径范围；返回里带活跃改动提示。`--on` 叠在别的草稿上 | `hum draft new "diff3: keep trailing newline" --paths /hum/internal/merge/`<br>`hum draft new "api for B" --paths /hum/api/ --on d_01JFQ8` | 有（`--on` 周日） |
| 草稿 | `hum draft list` / `show` | 列我的草稿；看一个草稿的状态、修订、改动、冲突 | `hum draft list --state open` | 有 |
| 草稿 | `hum draft scope` | 扩大或缩小草稿的路径范围，会重新查权限、重新给提示 | `hum draft scope d_01JFR2 --add /hum/docs/merge.md` | 有 |
| 草稿 | `hum draft abandon` / `restore` | 放弃；关闭后 30 天内恢复 | `hum draft abandon d_01JFR2` | 有 |
| 草稿 | `hum draft fork` | 从某个修订派生一个平行草稿 | `hum draft fork d_01JFR2@r2 "try plan B"` | 后面 |
| 草稿 | `hum draft child` | 开子草稿：`hum submit` 子草稿时合进父草稿，不进主线 | `hum draft child d_01JFR2 "frontend part" --paths /app/web/` | 后面 |
| 草稿 | `hum write` | 写进草稿，生成新修订。带路径：写这几个文件（内容来自工作区的同名文件、`--from` 文件或标准输入）；不带路径：把工作区里改了的文件都写进去。没上传的内容先传进这个草稿的暂存区 | `hum write /hum/internal/merge/diff3.go --from ./diff3.go`<br>`cat x \| hum write /hum/a.md --draft d_01JFR2`<br>`hum write -m "fix eol"` | 有（不带路径的见 10.2.1；带相对路径、从工作区同名文件取内容的后面） |
| 草稿 | `hum rm` / `hum mv` | 在草稿里删除、改名（改名 = 删旧 + 从旧路径拷一份加新） | `hum mv d_01JFR2 /hum/Foo.ts /hum/foo2.ts` | 有 |
| 草稿 | `hum conflicts` | 看草稿里还没解决的冲突：哪个文件、哪几行、两边内容、对面是谁改的 | `hum conflicts d_01JFR2` | 有 |
| 草稿 | `hum resolve` | 按一种方式解决一个冲突：`--take draft`（用草稿自己的）/ `target`（用要合进去的那一边的）/ `file`（用本地这个文件的内容，配 `--from`）；在工作区里删掉冲突标记后不带参数跑也行 | `hum resolve d_01JFR2 /hum/x.go --take target` | 有（工作区里不带 `--take`：10.2.1） |
| 合入 | `hum submit` | 合入主线（子草稿合进父草稿）。在工作区里会先把还没写进草稿的改动写进去。合不上返回结构化冲突和下一步命令 | `hum submit`<br>`hum submit d_01JFR2 --rev 3` | 有（工作区里：10.2.1） |
| 合入 | `hum commit` | 后台程序用：一次请求建临时草稿、写入、合入（`POST /commit`，7.8）。参数是「仓内路径=本地文件」，`--rm` 删除；先在 `--base`（默认主线最新）读这些路径，存在的按 modify 带 `base_blob`，不存在的按 add，并把读到的版本作为 `base` 发出去。路径超过 100 个时按 100 个一批读，第一批之后固定在读到的 `main@N`。要跨次重跑拿回原结果（同一个 `--idempotency-key`），第一次就固定 `--base main@N`，不然重跑读到的是合入之后的主线，同一个键回 `IDEM_KEY_REUSED`，命令行会提示这件事。文件内联，每个不超过 1 MB。合不上默认留下临时草稿（照常 `hum conflicts`、`hum resolve`、`hum submit`），`--abandon-on-conflict` 就放弃 | `hum commit -m "kb: register HUM-12" /kb/topics/foo/owners.json=./owners.json`<br>`hum commit -m "kb: register HUM-12" --base main@1840 --idempotency-key kb:wq_88213 /kb/topics/foo/owners.json=./owners.json`<br>`hum commit -m "drop" --rm /kb/old.md --abandon-on-conflict` | v0.2 |
| 合入 | `hum revert` | 给一个变更集生成回滚草稿 | `hum revert main@1237` | 后面 |
| 评审 | `hum review status` | 还差谁批、哪些文件规则自动放行、缺什么验证证据 | `hum review status d_01JFR2` | 后面 |
| 评审 | `hum review approve` / `request-changes` | 批准或要求修改，绑定当前修订 | `hum review approve d_01JFR2 --rev 3` | 后面 |
| 钥匙和仓 | `hum key create` | 签一把钥匙：路径范围、能做的操作（`--ops read,write,merge,…`）、过期时间、最高保密级别（`--max-level`，v0.2）。`--can-merge=false` 是简写，等于 `--ops read,write`（见 D6）。钥匙明文只打印这一次 | `hum key create --paths /hum/docs/ --can-merge=false --ttl 12h --out ~/.hum/keys/docs` | 有 |
| 钥匙和仓 | `hum key list` / `show` / `revoke` | 列出、查看、吊销（连同它签出的钥匙）。`hum key show` 不带钥匙号时看当前这把 | `hum key show`<br>`hum key revoke k_01JF…` | 有 |
| 钥匙和仓 | `hum key resume` | 恢复被限流暂停的会话钥匙 | `hum key resume k_01JF…` | 后面 |
| 钥匙和仓 | `hum repo create` / `list` | 建仓（命名空间里的一个顶层目录）、列仓 | `hum repo create hum` | 有 |
| git 桥 | `hum import-git` | 把一个 git 仓连全部历史导进来（第十二节）。v0.1 由服务端自己去拉，只收服务端访问得到的地址（https 或服务器上的路径），拉取凭据放服务端的部署配置（见 D22）；加 `--as-draft` 时把一个分支相对主线的累计改动变成一个草稿 | `hum import-git https://github.com/airingursb/hum.git --to /hum/`<br>`hum import-git ./repo --branch feat/x --as-draft` | 有（从本地目录导、`--as-draft` 后面） |
| git 桥 | `hum export-git` | 把一个仓的主线确定性地导出成 git 提交，推到指定远端；`--bundle` 打成一个 git bundle 文件 | `hum export-git /hum/ --push git@github.com:airingursb/hum.git` | 有（`--bundle` 后面） |
| git 桥 | `hum git-shell` | 在工作区里建或重建本地 git 外壳（10.7） | `hum git-shell init` | 后面 |
| 其他 | `hum events` | 按编号拉事件，调试 webhook 用；`--follow` 一直等 | `hum events --types changeset.merged --prefix /hum/ --follow` | 有 |
| 其他 | `hum webhook add` / `list` / `rm` | 注册、列出、删除推送地址 | `hum webhook add https://ci.example/hook --types changeset.merged` | 有 |
| 其他 | `hum audit list` | 按编号往后翻操作记录（`GET /audit`，要 `admin`）；`--jsonl` 一行一条、自己翻完所有页 | `hum audit list --action draft.merge -H` | 有 |
| 其他 | `hum audit verify` | 从头重算操作记录的哈希链，报出第一条被改过的 | `hum audit verify -H` | 有 |
| 其他 | `hum help paths` | 打出路径规则（10.4），`INVALID_PATH` 的下一步命令就是它 | `hum help paths` | 有 |
| MCP | `hum mcp` | 本机起 MCP 服务（标准输入输出），工具清单见 9.9 | `hum mcp` | 有 |

`hum audit verify` 的输出和退出码：标准输出是 `POST /audit:verify` 的报告原样（报告里本来就有 `ok`，不再另加）。链完好时退出码 0。有一处对不上时，报告的 `ok` 是 `false`，命令行再加两项：`next`（下一步去看哪：操作记录链是 `hum audit list --after <编号-1> --limit 2 -H`，变更集链是 `hum show <线>@<号>`，外加一句「和库外的锚点核对、找管理员」，13.10），和 `record`（操作记录链出错时，用 `GET /audit` 读出的那一条现在库里的样子；读不到就不加）；退出码 1。接口本身出错（没权限、连不上）照 9.10 的错误对象和退出码走。

`hum key create` 不给 `--ops` 也不给 `--can-merge` 时，操作是 `read,write,merge`（`--can-merge=false` 才去掉 `merge`，D6）；`--ops` 和 `--can-merge` 不能同时给。种类默认 `person`，带 `--session` 时默认 `session`（会话钥匙必须带 `--ttl`）。`--ttl` 收 Go 的时长写法，外加 `7d` 这样的整天数，最少 1 分钟。给了 `--out` 时明文写进这个新文件（权限 600，文件已存在就拒绝、不覆盖），标准输出里不带 `secret`，换成 `secret_file`。`--principal user:<名>|app:<名>` 是钥匙给谁（不给就是签发人自己，给别人签要 `admin`）；`--author-name`、`--author-email` 是这把钥匙合入的变更集和导出的 git 提交上的作者（不给就沿用签发人的，带了 `--principal` 也一样）。管理员给别人签钥匙时三个都要给，不然那人的合入在操作记录和导出里都算管理员的。`--max-level <级别>` 是这把钥匙能读写的最高保密级别（13.3「签钥匙」、13.4，v0.2）：给数字就当级别编号原样放进 `POST /keys` 的 `max_level`（0 到 32767，超出是参数错误，不发请求；配没配这一档、是不是高于签发人的由服务端判）；给名字先读 `GET /levels` 换成编号，名字不认识报 `INVALID_ARGUMENT`（退出码 2），说明里列出部署配置的全部级别名，不签钥匙。只给编号时不读 `GET /levels`，所以没有 `read` 的签发钥匙也能用编号。不给就不带 `max_level`，服务端取签发人和部署 `key_default` 里小的那个。命令行不收 `labels`，签出的钥匙照接口默认继承父钥匙的 labels。

`hum key create`、`hum key show`、`hum key list`、`hum whoami`（`hum auth status`）的 JSON 输出是接口返回原样，钥匙里带 `max_level`（级别编号）。`-H` 时多一行 `max_level: internal (1)`（`hum key list` 多一列 `MAX_LEVEL`），名字从 `GET /levels` 读；读不到（老的 humd、钥匙没有 `read`）就只打编号，不报错。

`hum show`、`hum diff <草稿>`、`hum diff <从> <到>` 不带 `--patch` 时只出文件清单（JSON 是接口返回原样加 `ok`，`-H` 是一张表）。接口的 `format=unified` 在 `GET /diff` 和 `GET /drafts/{id}/diff` 上都有了（9.2），`hum diff <从> <到> --patch` 和 `hum diff <草稿> --patch` 带上逐行 diff（JSON 里是每条的 `unified`；`-H` 时接口没给逐行 diff 的文件各打一行说明：只改了权限位、空文件、一头内容被保留策略回收、二进制或超过 1 MB，最后一种附上 `hum cat <路径> --ref <版本>`）。`hum show <线>@<号> --patch` 另读一次 `GET /diff`（`from=<线>@<号-1>`、`to=<线>@<号>`、`prefix` 取变更集里这些文件共同的最深目录、`format=unified`）：JSON 是变更集原样加 `ok`，再加一项 `diff`，值是那次 `GET /diff` 的返回原样；`-H` 在文件表后面打出补丁，没有逐行 diff 的文件说明同上。`hum show` 不带线名时当 `main`（`hum show 1237` 就是 `main@1237`）。

保密级别在命令行里怎么显示（13.4，v0.2）。JSON 输出照旧是接口返回原样：级别是编号，命令行不加级别名，也不把服务端没给的路径补回来。级别名都从 `GET /levels` 读，读不到（老的 humd、钥匙没有 `read`）就只打编号，不报错。

- `hum ls -H` 的表在 humd 给了 `level` 时多一列 `LEVEL`（`internal (1)`，`--depth` 展开的子项也有）；老的 humd 不给 `level`，表还是原来三列，也不读 `GET /levels`。看不到的隐藏级别目录接口本来就不列，命令行也不列。不另加 `-l`：`-H` 本来就是给人看的。
- 出错时 details 里有 `need_level`（`PATH_FORBIDDEN`、`OP_FORBIDDEN`、`MERGE_NOT_ALLOWED`），命令行另读 `GET /levels` 和 `GET /whoami`（最多等 5 秒），在提示里写出级别：`hint: /hum/hr/a.md needs level internal (1); this key has public (0); use a key whose max_level is internal or higher (hum key create --max-level internal, from a key that has that level)`。只有 `need_level`、没有 `path_level` 的是签钥匙时 `--max-level` 高于签发钥匙，提示写「a key issues keys only up to its own max_level, unless it has admin」。`GET /whoami` 读不到就不写「this key has」那半句。`-H` 时提示打在 `hint:` 一行；JSON 时标准输出还是接口的错误对象原样，提示和 `SECRET_NOT_REPLAYABLE` 的提示一样打到标准错误（`hum: …`），给读的人看。没有 `need_level` 的（隐藏级别回的 404、写隐藏级别的 403、agent 条件不满足）不加提示，也不多发请求。
- `hum show` 碰到 `hidden: true`（一个文件都看不到的变更集）：JSON 是占位原样加 `ok`；`-H` 打 `changeset main@N  (hidden: no readable files)`、`at:` 和一句「a change you cannot see: your key can read none of its files」，不打空的哈希、种类、作者。带 `--patch` 也不再读 `GET /diff`，JSON 里没有 `diff` 一项。`hum log` 不用改：历史是按能读的路径查的，接口不会回隐藏的条目（13.4）。

`hum resolve-git` 收 `hum resolve-git <仓> <提交号>` 和 `hum resolve-git <提交号>` 两种写法（提交号 7 到 40 位十六进制，前面可以带 `git:`）；不给仓时，命名空间里只有一个仓就用它，有多个就报 `INVALID_ARGUMENT`，下一步是 `hum repo list`。

`hum import-git` / `hum export-git` 对应 `POST /imports`、`POST /exports`，返回的是作业（202）。不带 `--wait` 时打出作业、立刻返回；`--wait` 每隔 `--poll`（默认 2 秒）读一次 `GET /imports/{作业号}`，到成功或失败为止，最多等 `--timeout`（默认 1 小时，到点报 `UNAVAILABLE`，作业照常在服务端跑）。`--job <作业号>` 读一个已有的作业（可以配 `--wait`），不再新开。作业失败时，错误对象的 `code`、`message`、`next` 取作业自己的 `error`，`details.job` 是整个作业，退出码按那个错误码走。`hum export-git` 给 `--push <远端>` 推到这个远端，`--no-push` 只导出不推，两个都不给时按仓的配置走。

`hum events` 不带 `--follow` 时读一页（`--jsonl` 一行一条）；`--follow` 带 `wait=30` 一直拉，每次从上一页的 `next_after` 接着拉，一行一条事件，按 Ctrl-C 退出（退出码 0）。`hum webhook add` 的返回里带签名密钥，只出现这一次；`hum webhook rm` 成功时接口回 204，命令行打出 `{"ok":true,"hook_id":…,"deleted":true}`。`hum webhook create` / `delete` 是 `add` / `rm` 的别名。

`hum auth set` 只写配置文件（默认 `~/.hum/config.yaml`，`HUM_CONFIG` 可以改位置，权限 600），记 `server`、`key_file` 和 `output`，不读不存钥匙本身；`--key-file` 指向的文件必须已经存在，路径存成绝对路径。原文件里的其他行和注释保留。

工作区（`hum checkout`、`hum status`、不带路径的 `hum write`，10.2.1）做出来以前，以及现在还在用 git 克隆的地方，本机用 git 克隆（hum 导出的副本）改代码时，用 `scripts/hum-write-changed.sh` 代替不带路径的 `hum write`（#58 第一步）：按克隆相对 `HEAD` 的改动，改了、新加的（含未跟踪、按 `.gitignore`）逐个 `hum write <前缀><路径> --from <文件> --mode exec|file`，删了的 `hum rm`，改名拆成删旧 + 写新；前缀取 `--prefix` 或 `HUM_PREFIX`，草稿取 `--draft` 或 `HUM_DRAFT`，`--dry-run` 只打印命令。克隆的 `HEAD` 可能不是草稿开的那个版本时一个都不写、退出码 4：有上游没有的本地提交、和 `HUM_BASE_COMMIT` 不是同一个提交、装了 jq 时草稿的 `base` 和 `hum resolve-git` 给 `HEAD` 的版本不一致。草稿要用 `--base` 开在 `HEAD` 对应的版本上，默认的 `base_blob`（草稿视图里的内容）才是本机改之前的内容。

命令故意控制在二十来个（加上子命令）。Lit 号称 65 条以上命令，它自己文档里都对不上数；hum 先把核心做扎实。

### hum follow 与目录树哈希

`hum follow <前缀> <目录>` 把主线指定前缀下的文件同步到本地，供服务只读。比如 `hum follow /kb/ /srv/kb` 把 `/kb/` 下的文件写到 `/srv/kb`。加 `--once` 时，更新到最新主线后打印摘要并退出。已应用的主线版本和事件游标保存在目标目录外的状态文件里，可用 `--state` 指定文件路径。

收到新的合入事件后，客户端按已应用版本与最新主线之间的净差异更新，只核对受影响的路径。断线重连后从保存的游标续拉事件，只下载本地缺少的内容。启动、重连和定期校验时，客户端固定主线版本，用当前钥匙列出前缀下可见的文件和符号链接，再重读本地目录，分别计算并比较整棵目录树的哈希。定期校验默认每 10 分钟一次，`--verify-every=0` 关闭定期校验。

**`hum-tree-v1` 的计算规则**

1. 先写版本标记 `hum-tree-v1`。每个字段（包括版本标记）都先用 8 字节无符号大端整数写出值的字节数，再写值本身。文本用 UTF-8 编码。计算规则变更时须更换版本标记。
2. 每个条目依次写入相对路径、类型和内容摘要三个字段。路径相对于跟随的前缀，用 `/` 分隔，规范化为 Unicode NFC。普通文件没有可执行位时写 `file`，有任一可执行位时写 `exec`，符号链接写 `symlink`。本机的只读限制不计入类型。内容摘要写入 SHA-256 的 32 个原始字节。符号链接只对链接目标字符串本身算摘要，不跟随链接。
3. 按规范化后相对路径的 UTF-8 字节升序排列各项。路径规范化后相同时，按原路径的 UTF-8 字节升序排列。把各项依次接在版本标记之后，对全部字节算 SHA-256，结果写成 `sha256:` 加小写十六进制摘要。
4. 空目录和已回收（`pruned`）的条目不参与计算。遇到已回收的条目，须重新确定目标版本再比对。

当前客户端列目录时遇到 `pruned` 会返回 `VERSION_PRUNED` 错误。批量下载时若单个文件已回收，客户端会告警并跳过该文件，等下次整树校验时再试。

**测试样例**

客户端和将来实现同一哈希的服务端都须通过 [`cmd/hum/testdata/treehash-v1.json`](../../cmd/hum/testdata/treehash-v1.json) 中的全部样例。下表按文件中的顺序列出，每项简写为 `[路径, 类型, 内容]`，字符串沿用 JSON 转义。

| 覆盖点 | 输入清单 | 期望哈希 |
|---|---|---|
| 空清单，只有版本标记 | `[]` | `sha256:afb8ee76acf87c92a07147b1efbdbea42bebec623e1195e910b98be59d49e39f` |
| 普通文件 | `["README.md", "file", "hello\n"]` | `sha256:9e87c145185788d027d31a08da9ca12d2e4fcc12b33018f9a336e74eb03716d2` |
| 未设置可执行位 | `["bin/run.sh", "file", "#!/bin/sh\necho hi\n"]` | `sha256:75653121f8ce0662b3bfef052226c6ecebef0867200ec88ecd1b22cb3065e63f` |
| 同一文件加上可执行位 | `["bin/run.sh", "exec", "#!/bin/sh\necho hi\n"]` | `sha256:ee40ee46bfe34180d642f679002faa81bea2a354d15f174002936b4e411dadd5` |
| 符号链接与同内容的普通文件 | `["docs/latest", "symlink", "v2/index.md"]`<br>`["docs/v2/index.md", "file", "v2/index.md"]` | `sha256:3c63f120f7998bf745b6460fd2eae5bbd23cf60fbb172194559c72a0813ea709` |
| 非 ASCII 路径（NFC） | `["caf\u00e9/men\u00fc.md", "file", "x\n"]` | `sha256:136c867ec0f2c3fadd48d8b4e95e16a521f4aac03b29fd2853bff105c275a95f` |
| 同一路径的分解形式（NFD） | `["cafe\u0301/menu\u0308.md", "file", "x\n"]` | `sha256:136c867ec0f2c3fadd48d8b4e95e16a521f4aac03b29fd2853bff105c275a95f` |
| 按 UTF-8 字节排序 | 见 `cmd/hum/testdata/treehash-v1.json` 第 8 组 | `sha256:9017abc4faa50cd80e1e3b31c20e8196858595d53b603dd5eb45f230befc8a8d` |

## 10.2 工作区元数据：.hum/ 目录放什么

工作区根目录下有一个 `.hum/` 目录。它有两种东西，要分清：

| 位置 | 放什么 | 进不进版本库 |
|---|---|---|
| `.hum/local/state.db` | 客户端的「索引」（SQLite），等于 git 的 `.git/index`：服务端地址；工作区根对应命名空间的哪个前缀；线和基线版本；当前草稿号和修订号；检出了哪些前缀（或用了哪个 profile）；每个文件一行（路径、内容 sha256、权限位、大小、修改时间）；未解决的冲突清单；上次拉事件的编号 | 不进。丢了可以按基线版本重建（`hum checkout --repair`） |
| `.hum/local/lock` | 同一个工作区同一时刻只许一个 `hum` 进程写，防两个 agent 在同一个目录里同时 `hum write` | 不进 |
| `.hum/local/conflicts/` | `hum sync` 遇到二进制冲突时，两边的内容各存一份在这里 | 不进 |
| `.hum/workspace.yaml` | 这个目录要一起检出哪些依赖（10.6） | 进，跟着版本走 |
| `.hum/merge.yaml`、`.hum/review.yaml`、`.hum/policy.yaml` | 按路径配的合并方式和保留策略、评审规则、权限规则（第六、七、十三、十四节） | 进，改它们要更高的权限（比如改保留策略那一段要 `admin`，见 9.4） |

为什么本机状态放 `.hum/local/` 而不是另起一个目录：工作区根就是命名空间里某个目录，那个目录本来就可能有一份进版本库的 `.hum/`（放上面那几个配置文件）。把本机状态固定放进 `.hum/local/`，客户端永远不上传它，服务端也把任何路径里的 `.hum/local/` 当保留路径拒掉（400 `INVALID_PATH`，`reason: reserved`），两者就不会混。

### 10.2.1 v0.1 的工作区（#58 第二步）

v0.1 做到的样子，和上表、10.2、10.3 不一样的地方都写在这里：

- **索引**是一个 JSON 文件 `.hum/local/state.json`，不是 SQLite 的 `state.db`：只用标准库，几百到几万个文件一次读写够快。内容：服务端地址、前缀、线和基线号、当前草稿号和修订号（以及这个草稿是不是本工作区自己开的）、上次写索引的时间、每个文件一项（基线上的哈希和权限位；本工作区写进草稿的哈希和权限位，删了记 `deleted`；上次算哈希时的大小、修改时间、哈希；冲突标记；没摆到本机的原因）、没做完的同步（`pending_sync`，见下面 `hum sync`）。没有「检出了哪些前缀」（一个工作区就是一个前缀）、没有「上次拉事件的编号」。索引先写临时文件、`fsync` 再改名。`.hum/local/lock` 用 `flock`（不支持的系统上用独占创建）；拿到锁以后重新读一遍索引，不用拿锁之前读的那份。`.hum/local/conflicts/` 放二进制冲突里对面那份（`<路径>.target`）。`--repair` 还没有。
- **`hum checkout <前缀> [--dir 目录] [--ref 版本]`**：目录必须不存在或是空的（不给 `--dir` 用前缀最后一段）。第一次 `GET /tree` 定下版本（`main@N`，草稿不能检出），之后逐个目录列到底、`files:batchGet` 每批最多 100 个读内容，超过 1 MB 的按 `download_url` 下载；每个文件都核对 sha256。`exec` 摆成可执行，软链只摆指向工作区里面的，外部子模块不摆（记下原因，以后也不扫）。中途失败时删掉自己建的目录；给的是已有的空目录，就把放进去的东西都删掉，目录留着。本机缓存（10.5）还没有，每次检出都从服务端读。
- **扫描**照 10.3：跳过任何一层的 `.git/`、`.hum/local/`；进版本库的 `.hum/`（`merge.yaml` 这些）照常算文件。`.gitignore`、`.humignore` 支持常用写法（`!`、结尾 `/`、开头或中间的 `/` 锚定、`**`、`*?[]`），索引里有的文件永远不算忽略（和 git 一样）。不带路径的 `hum write` 会把没忽略的新文件都写进去（等于 `git add -A`），构建产物要写进忽略文件。只有「文件不存在」（它或上面哪一层目录没了、不再是目录）才算删除：读不了目录、`lstat` 或读内容出错（权限、`EMFILE`、文件被锁、FIFO 之类不是文件的东西）的路径记成读不了，`hum status` 列在 `unreadable` 里，不算改动；有读不了的路径时 `hum write`、`hum sync`、`hum submit` 一个都不做，报 `INVALID_ARGUMENT` 并列出这些路径（`details.unreadable`）。新文件按 10.4 先查一遍名字，服务端会拒的（`\`、控制字符、不是合法 UTF-8、不在 macOS 上时不是 NFC、某段超过 255 字节或整条超过 4,096 字节、任何大小写的 `.git`）和超过 100 MB 的（v0.1 单次上传上限）不写，`hum status` 列在 `left_out` 里并说原因；同一目录下只差大小写的新文件也不写（`CASE_COLLISION`）。这样不会前几批已经写进草稿、后面一批因为一个名字整批失败。
- **`hum status`**（和不带参数的 `hum diff`）：每个改动的路径和种类（`modified`、`added`、`deleted`、`mode`），已经写进草稿的标 `written`，`unwritten` 是还没写进草稿的个数，其中 `untracked` 是新文件（没写进草稿的 `added`）的个数，`conflicts` 是还有冲突的路径，`left_out`、`unreadable` 见上面「扫描」，`sync_interrupted` 是有没做完的同步；草稿取 `--draft`、索引、`HUM_DRAFT`，读得到时带上状态、修订号和基线。不连服务端也能看本机改动。
- **不带路径的 `hum write`**：把相对「干净的一边」（本工作区上次写进草稿的内容，没写过就是基线）改了的文件写成一个修订（超过 1000 个文件或 12 MB 分几批），`base_blob` 取索引里记的，不读草稿视图（07 写入第 7 步）：基线以后别人合入过的文件，合入时走三方合并或 `MERGE_CONFLICT`，不会被盖掉。超过 1 MB 的和 `hum write <路径>` 一样上传（#93）：先 `uploads:check`，草稿没有的才 `PUT /drafts/{id}/uploads/{sha256}`，再用 `new_blob`；`uploads:check` 说有、写入却报 `BLOB_MISSING` 时，从磁盘再读一遍（哈希变了就停）补传，用由原键派生的幂等键再发一次。可执行位变了带 `--mode exec|file`，只变权限位发 `chmod`。没有草稿时开一个：开在工作区基线上，标题取 `-m`，`--paths` 是这次改的这些文件；之后再改到范围外的文件，本工作区自己开的草稿自动 `scope --add`，别人的草稿报 `OUT_OF_DRAFT_SCOPE`。草稿的基线和工作区不一样时报 `BASE_MISMATCH`，下一步 `hum sync`。还有冲突的文件不写：服务端冲突要 `hum resolve`，本机冲突标记没删掉的跳过。跳过的文件和原因都在输出的 `skipped` 里（包括扫描时 `left_out` 的、改了以后超过 100 MB 的）。
- **工作区里的 `hum sync`**：有活着的草稿就先 `POST /drafts/{id}/rebase`（`--to` 照传），没有就跟到 `--to` 或 `GET /refs` 给的头版本；一个工作区只跟一条线，`--to` 只能是这条线（`<线>@N`、只写 `N`，或只写线名表示头版本），写了别的线报 `INVALID_ARGUMENT`，不会拿那个号挪到本线上；再按 `GET /diff`（旧基线到新基线）和草稿改过的文件，只读这些路径：本机没改的直接换成新内容（有草稿时是 rebase 后的草稿视图），本机改了而干净的一边没动的不碰，两边都动了的用 `internal/merge` 三方合并，合不上写冲突标记（`draft` / `base` / `target`，7.5），二进制的本机留自己的、对面存进 `.hum/local/conflicts/`；本机删了而上游改了的把上游的放回来、本机改了而上游删了的留本机的，都报出来。服务端 rebase 合不上的文件也写成冲突标记（草稿一边是本工作区写进去的内容或本机更新的改动）。有冲突时退出码 4、`MERGE_CONFLICT`，`details` 是这次同步的报告。草稿已合入：写过的内容当干净的一边，跟到最新；草稿放弃或过期：写过的内容算回本机改动，不丢。
  - **中途失败可以接着做**：rebase 之前先把草稿号和 rebase 前的修订号存进索引（`pending_sync`）。rebase 之后读 diff、读内容或摆文件失败时，草稿已经在新基线上、工作区还在旧基线上；再跑 `hum sync` 看到 `pending_sync` 就不再 rebase，直接用 `draft/<id>@r<rebase 前的修订>` 当旧的干净一边，把工作区跟到草稿现在的基线（这次不再用 `--to`，要更新再跑一次），做完清掉 `pending_sync`。没有 `pending_sync` 而草稿基线和工作区不一样（别处挪过）还是 `BASE_MISMATCH`；这时 `hum write` 也报 `BASE_MISMATCH`，下一步 `hum sync`。摆文件摆到一半失败时（有草稿没草稿都一样），已经摆好的文件在索引里先跟到新版本、冲突标记也记下（`pending_sync.placing`），一起存盘；再跑 `hum sync` 时它们不再重摆，已经写了冲突标记的文件不会再套一层标记，只照常报冲突。`placing` 在的时候 `hum write`、`hum submit` 报 `BASE_MISMATCH`，下一步 `hum sync`。`placing` 在的时候 `pending_sync.to` 记的是那次正在摆的版本（`<线>@N`，头版本也记成号）：再跑 `hum sync` 不带 `--to` 就跟到这个版本，不跟到现在的头版本；`--to` 写了别的版本（包括旧基线、只写线名的头版本）报 `INVALID_ARGUMENT`，下一步 `hum sync`（先做完那次，再 `hum sync --to …`）或 `hum sync --to <那个版本>`。不然已经摆好的文件在那个版本、工作区却按旧基线到另一个版本的 diff 同步：在那之后又改回旧内容的文件不在 diff 里，索引和磁盘留在那个版本，基线却记成新的，`hum status` 也看不出来。本机冲突标记没删掉的文件，之后每次 `hum sync` 都照样报成冲突（`local`）。
  - **不往外写**：服务端给的路径先查一遍（不是绝对路径，没有 `.`、`..`、空段、`\`、任何一层的 `.git`、`.hum/local/`），每一层目录 `lstat`：是软链或文件就不写也不删，不跟着软链写到工作区外面或别的地方。`hum sync` 要往这样的目录下摆文件时，那个路径报冲突 `in_the_way`（`local`），上游那份存进 `.hum/local/conflicts/`，其余的文件照常同步；把软链或文件挪开以后再跑 `hum sync` 才摆上。go.mod 是 1.23，没用 `os.Root`。
  - **不盖掉索引外的东西**：上游新加的路径在本机已经有一个索引里没有的东西（被忽略的文件，或一个目录）时不摆、不删、也不写进草稿，报冲突 `in_the_way`（`local`），上游那份存进 `.hum/local/conflicts/<路径>.target`；挪开以后再跑 `hum sync` 才摆上。摆文件时挡路的软链和空目录可以删，有东西的目录不删。
- **工作区里的 `hum resolve <路径>`**（不带 `--take`）：文件里没有冲突标记了，就用它的内容 `take=content` 解决服务端冲突；路径可以写相对当前目录的。
- **工作区里的 `hum submit`**：先做一次不带路径的 `hum write`，有还没解决的冲突或跳过的文件（包括 `left_out` 的新文件：改名或写进 `.humignore`）就不合入；合入成功后把工作区跟到合入的版本（等于一次没有草稿的 `hum sync`），下次 `hum write` 开新草稿。合入的回复丢了（草稿在服务端已经合入、工作区不知道）时再跑 `hum submit`：没有要写的改动就不再写，给了同一个 `--idempotency-key` 就重放那次合入拿回原来的回复，没给就按 `GET /drafts/{id}` 的 `merged_seq`，直接把工作区跟到合入的版本（输出里 `workspace.merged_already`）；之后又改了的文件不在那个草稿里，报 `DRAFT_CLOSED`，先 `hum sync`（改动留着）再 `hum submit`。
- **哪些算工作区的命令**：在工作区里，`hum sync`、`hum submit` 只有在没给草稿号（`HUM_DRAFT` 也没设或就是工作区的草稿）或给的正是工作区的草稿时才按上面那样跑；给了别的草稿就和不在工作区里一样，免得从检出的目录里跑的脚本把工作区的改动写进去。不带路径的 `hum write` 用 `--draft` 换草稿（换过去以后，写进旧草稿的文件相对基线还是改动，一起写进新草稿）；`HUM_DRAFT` 只在工作区还没有草稿时用上。
- **还没做的**：`--profile` 和 `.hum/workspace.yaml`（10.6）、本机内容缓存（10.5）、`hum checkout --repair`、工作区里 `hum diff --patch`、带相对路径的 `hum write <路径>`（D23，内容取工作区同名文件）和其它命令的相对路径、超过 1 MB 的文件在工作区里 `hum resolve`、本地 git 外壳（10.7）。

## 10.3 怎么找出本机改了什么

1. 遍历检出的目录，跳过忽略的文件：树里的 `.gitignore`（和 git 一样的规则）加 `.humignore`（同样写法，给不想写进 `.gitignore` 的规则），以及永远忽略的 `.git/`、`.hum/local/`。`node_modules`、构建产物这样就不会被写上去。
2. 每个文件先比大小和修改时间，和索引里记的一样就当没改。
3. 变了的再算 sha256，和索引里的哈希比；一样就只更新索引里的修改时间（比如 `touch` 过）。
4. 索引里有、磁盘上没有的算删除；磁盘上有、索引里没有、又没被忽略的算新增。
5. 权限位只看可执行位；软链读链接目标，不跟进去。

第一版不做常驻进程盯文件变化。按估算，二十万文件以内这样扫一遍够快；超过二十万文件、检出和扫改动明显变慢时，再做常驻进程（macOS 用 FSEvents，Linux 用 inotify），再往后考虑虚拟文件夹（打开哪个文件才下载哪个，第二十节）。

修改时间有个坑：同一秒内改了两次、大小没变，第 2 步会漏。和 git 一样处理：文件的修改时间和写索引的时间在同一秒内的，下次一律重算哈希。

## 10.4 路径规则

客户端在写入前先查一遍（早报错），服务端再查一遍（以服务端为准）。`hum help paths` 打出这张表。

| 规则 | 为什么 |
|---|---|
| 统一成 Unicode NFC | macOS 文件名是 NFD，不统一会出现「看着一样的两个文件」 |
| 同一目录下不能有只差大小写的两个名字 | macOS、Windows 默认不分大小写，会互相覆盖。用 Unicode 大小写折叠判，不只管 ASCII。写入、合入时在事务里再判一次（9.7 `CASE_COLLISION`） |
| 同一个名字不能既是文件又是目录 | 一个草稿加了 `bar`、另一个加了 `bar/baz.ts`，各自都合法，合到一起就坏了。合入时判（9.7 `FILE_DIR_CONFLICT`） |
| 不能有 `..`、`.` 段、空段、控制字符、`\` | 防跳出目录；`\` 在 Windows 上是分隔符 |
| 整条不超过 4,096 字节，每段不超过 255 字节 | 常见文件系统的上限 |
| 保留路径：任何一层的 `.git/`、`.hum/local/` | 本机状态，不能进版本库 |
| 必须落在某个登记过的仓下面（`/<仓>/…`） | 仓是 git 导入导出和 `.hum/merge.yaml` 的边界（见 D2） |
| 软链：内容是指向的目标；客户端不摆指向工作区外面的软链（除非 `--allow-outside-symlinks`） | 防止一个提交把软链指到 `~/.ssh` 之类的地方 |
| 权限位只有普通、可执行两种（和 git 一样），外加软链、外部子模块两种类型 | 和 git 一一对应，导出时树哈希才能一致 |
| 换行符按字节原样存，不转换 | 保证和 git 的树哈希一致（第十二节） |
| 大文件：100 MB 以上分片上传；单文件上限 2 GB | v0.1 没有分片，单次上传 100 MB 以内 |

## 10.5 本机缓存放哪

| 什么 | 默认位置 | 说明 |
|---|---|---|
| 内容缓存 | `~/.hum/cache/`，环境变量 `HUM_CACHE_DIR` 可改 | 按 sha256 存，同一份内容在多个工作区之间共用，换版本不重下。默认上限 10 GB，最久没用的先删。内容按哈希存，永不失效 |
| 目录清单缓存 | 同上，`manifests/` 下 | 按「前缀 + 确定版本」存，确定版本的清单不会变，也不失效 |
| 配置 | `~/.hum/config.yaml`，`HUM_CONFIG` 可改 | 服务端地址、钥匙文件路径、默认输出格式 |
| 钥匙 | 不规定位置；建议 `~/.hum/keys/`，文件权限 600 | 也可以只用环境变量 `HUM_KEY`；配置文件里只记路径，不记钥匙 |

**大家共用一个系统账号的机器**：比如几个人共用一台开发机、共用同一个 macOS 或 Linux 账号，`~/.hum` 谁都读得到。在各自的个人目录下用时，把 `HUM_CACHE_DIR`、`HUM_CONFIG` 指到自己目录里（可以由接入方按人设置的启动脚本来设）。受限目录的内容只会被有权限的人拉到本机，但落盘以后就只受这台机器的文件权限保护了，这是本机缓存绕不开的限制；对这类目录可以配「不进共享缓存、只放工作区」（以后做）。

## 10.6 .hum/workspace.yaml：按依赖一起检出

按需检出的毛病是：只拿了要改的目录，编译时缺这缺那。每个顶层目录放一份 `.hum/workspace.yaml`，写几个常用的「配置」（profile），`hum checkout --profile <名字>` 一次把要改的目录和它依赖的目录都检出来。它跟着版本走，改它和改代码一样要合入。

下面是一个虚构的例子：某个团队的 TypeScript 单仓（monorepo，一个仓里放多个包）放在 `/app/` 下，有一个接口服务和一个后台任务程序，都依赖一个共用的类型包。

```
# /app/.hum/workspace.yaml  (example: a team's TypeScript monorepo)
root: /app/                      # workspace root maps to this prefix
always:                          # checked out with every profile
  - package.json
  - pnpm-workspace.yaml
  - pnpm-lock.yaml
  - tsconfig*.json
  - .hum/
profiles:
  api:
    edit:                        # what you plan to change (becomes draft paths)
      - services/api/
    deps:                        # read-only deps needed to build and test
      - packages/shared-types/
  worker:
    edit: [services/worker/]
    deps: [packages/shared-types/, packages/queue-client/]
    includes: [api]              # profiles can include other profiles
exclude:
  - "**/node_modules/"
  - "**/dist/"
```

- `edit` 里的目录会自动变成开草稿时声明的路径范围（9.4），`deps` 只检出、不进范围。
- 检出时先列目录拿到每个文件的哈希，本机缓存里有的不下载，只下缺的。
- 上面的依赖关系只是示意，每个仓的真实依赖清单由仓的维护者自己写。
- 以后从 pnpm workspace、`go.mod` 这类文件自动推出依赖，不用手写（第二十节）。

## 10.7 本地 git 外壳（给认 .git 的工具用）

很多工具认 `.git`：`git diff`、`git rev-parse`、`vitest --changed`、IDE 的改动标记、各仓脚本里调 git 的地方（比如发版时写 `gitHead`）。没有 `.git` 它们会报错。本地 git 外壳就是在工作区里建一个只在本机的 `.git`，让这些工具照常工作。v0.1 不做。

| 事 | 做法 |
|---|---|
| HEAD 是什么 | 基线版本按「这次检出的前缀」做的确定性导出（规则见第十二节）。同一个基线、同一组前缀，在任何机器上得到同一个提交号；提交说明尾注里有 `Hum-Changeset: main@1234`。注意：只检出了一部分目录时，这个提交号和服务端整仓导出的提交号不一样（树不一样），它只在本机有意义 |
| 远端 | 没有。不配任何 remote，`git push` 无处可推；`hum` 发现有人加了 remote 会提示 |
| 本地提交 | 可以照常 `git commit`、建本地分支，当作本机的草稿记录。`hum write` 不看提交，只看工作区相对基线的累计改动 |
| `hum sync` 之后 | 先确认本地改动都已写进草稿；再在旧 HEAD 后面接一个新提交（新基线的导出），把草稿的改动作为未提交的改动留在工作区。本地分支不跟着挪，可以删 |
| 历史 | 只放基线导出的那一串提交（每次 `sync` 一个），不放主线全部历史；要看历史用 `hum log` |
| 不能做的 | 不能经它把改动交给 hum（必须 `hum write`）；`git pull`、`git fetch` 没有用 |
| 以后要盘点的 | 使用方各仓脚本里调 git 的地方：只读的（`rev-parse`、`diff`）靠外壳就够；要写或要远端的（推送、打标签）要改成调 hum |

## 10.8 习惯 git 的人怎么用

没有 clone、push、合并请求了，其余习惯尽量不变：本地照常改、照常（在本地 git 外壳里）提交，只是「推分支、开合并请求」换成「写进草稿、合入」。

| git 里 | hum 里 | 差别 |
|---|---|---|
| `git clone` | `hum checkout <前缀>` 或 `--profile` | 只拿要的目录，不拿历史 |
| `git status` / `git diff` | `hum status` / `hum diff` | 有了本地 git 外壳以后 `git status`、`git diff` 也照常能用 |
| `git checkout -b feat` | `hum draft new "…" --paths …` | 草稿会过期，不用删；开的时候就知道别人在不在改这些文件 |
| `git add` + `git commit` | `hum write -m "…"` | 每次写生成一个修订，评审按修订看 |
| `git push` + 开合并请求 | `hum write` 已经在服务端了；要人看的走评审（第十四节） | 没有「推之前先拉」 |
| `git pull --rebase` | `hum sync` | 只下载变了的文件，冲突按文件给 |
| 点「合并」按钮 | `hum submit` | 不排队、不锁仓；合入后主线一条直线 |
| 解冲突后 `git add` | `hum resolve` | 也可以 `--take draft` / `--take target` 一步解；三方叫 `base`、`target`、`draft`，不用 git 里意思会反过来的 ours / theirs |
| `git log` / `git blame` / `git show` | `hum log` / `hum blame` / `hum show` | 每条带会话号、工单号 |
| `git revert` | `hum revert main@N` | 生成回滚草稿，照常合入 |
| `git stash` | 开一个草稿写进去，过后 `hum draft abandon` | 草稿在服务端，换电脑也在 |
| `git cherry-pick` | （后面）合进发布线时「拣选」某个变更集 | 第十四节 |
| `git tag` | （后面）平台记标签，导出时打同名 git 标签 | 第十四节 |
| 本地已有一串 git 提交 | `hum import-git . --branch <分支> --as-draft` | 把分支相对主线的累计改动交成一个草稿；有本地 git 外壳以后就是纯本机操作 |

## 10.9 hum mcp 怎么挂到 Claude Code、Codex

`hum mcp` 用标准输入输出跟 agent 说话，钥匙从环境变量 `HUM_KEY` 或 `HUM_KEY_FILE` 读、服务端地址从 `HUM_SERVER` 读（也可以用 `~/.hum/config.yaml`）。给 agent 的钥匙只给到够用：比如只给它要改的目录、`--can-merge=false`（学 Lit 的「每个 agent 一张角色卡」）。

**Claude Code**：

```
claude mcp add hum \
  -e HUM_SERVER=https://hum.example.com \
  -e HUM_KEY_FILE=$HOME/.hum/keys/agent-docs \
  -- hum mcp
```

或者在项目根放 `.mcp.json`，跟着仓走：

```
{
  "mcpServers": {
    "hum": {
      "command": "hum",
      "args": ["mcp"],
      "env": { "HUM_SERVER": "https://hum.example.com" }
    }
  }
}
```

**Codex**：写进 `~/.codex/config.toml`（共用机器上写进自己那份 Codex 配置，别改共用的）：

```
[mcp_servers.hum]
command = "hum"
args = ["mcp"]
env = { HUM_SERVER = "https://hum.example.com", HUM_KEY_FILE = "/home/me/.hum/keys/agent" }
```

- 挂上以后 agent 就有 9.9 那些 `hum_*` 工具。验收清单第 15 条：Claude Code 挂上 `hum mcp`，自己完成一次「读文件 → 开草稿 → 提交」。
- 一个 `hum mcp` 进程对应一个 agent 会话：它在进程里记住「当前草稿」和「每个文件上次读到的哈希」，所以 `hum_write` 可以不带 `base_blob`。进程重启就忘了，agent 要重新读。
- 一个文件上次「读到」的哈希也包括本会话刚写进草稿的、`hum_sync` 和 `hum_resolve` 之后草稿里的那一版，所以连着两次 `hum_write` 同一个文件不用再读；本会话没见过的文件，`hum_write` 当新增文件写。
- 幂等键是 `mcp-<进程号>-<进程启动时的 ULID>:<第几次写调用>`。加 ULID 是因为进程号会被重用（容器里常常就是 1）：重启后拿到同一个进程号的新进程，不该在 14 天内撞上旧进程的键、拿回旧结果（9.6）。同一次工具调用里 HTTP 客户端自己的重试用同一个键；agent 把同一个工具调用再发一次，`hum mcp` 收到的是一次新调用，用新键，这时靠 `expected_rev` 和 `base_blob` 防止重复生效（9.6 第 6 条）。
- 保密级别（13.4，v0.2）：工具照 9.9 返回接口原样，所以 `hum_list` 的每一项、`hum_read` 的结果带 `level`（编号），`hum_show` 碰到一个文件都看不到的变更集返回的就是占位 `{hidden: true, ref, seq, created_at}`。工具描述里写明：读不到的隐藏级别路径和不存在一样；其它级别不够时是 `PATH_FORBIDDEN`，details 里的 `need_level` 是要的级别，要换钥匙，重试没用；`hidden: true` 是一次看不到的改动，没有更多可读的。MCP 不读 `GET /levels` 去换级别名，也不加命令行那样的提示。
- 会话来源（哪个人、哪个会话、哪个模型）不由 `hum mcp` 自报，而是从钥匙里来：要记到会话级，就用对接件替这个会话签的短期会话钥匙（第十三、十五节）。
