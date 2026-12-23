# 六、数据模型

hum 的数据只有三样是「真」的，其余都能从它们重算：

| 真数据 | 是什么 | 怎么存、怎么用 |
|---|---|---|
| 变更日志 | 每条线（主线 main、发布线、旧历史线）上的改动按顺序连续编号，一次合入就是一个变更集，写作 `main@1043` | 每个变更集带一串链式哈希（每一条的哈希都算进了上一条的哈希），改了中间任何一个，后面全对不上 |
| 区间表 | `path_versions` 记「某个文件在第几版到第几版之间是什么内容」 | 读某版某文件、列某版某目录，都是一次走索引的查询。不存 git 那种目录树对象 |
| 内容对象 | 文件内容本身 | 按 sha256 存进对象存储（任何兼容 S3 接口的都行，开发用本机磁盘或 MinIO），同样的内容只存一份。PG 里只登记大小、git 的 sha1 等元数据 |

草稿、钥匙、幂等记录、操作记录、待发事件这些是写入和管理要用的状态，也在同一个 PG 库里。

一个例外是配了「只保留最近几版」的路径（6.13）：它们的变更日志照样全留、哈希链不断，但更早版本的区间行和内容会被后台作业回收，只留一条「这里有过几次改动」的记录。这是按路径主动选的，不是丢数据。

hum 自带建表：部署的人给一个空的 PG 库（或库里一个空 schema），`humd` 启动时用 goose（Go 的建表迁移工具）跑 `migrations/` 下的迁移文件。hum 的库是放独立实例还是和别的系统共用一个实例，由部署的人自己定；建议单独一个实例，理由见 6.12 最后一行。

> 本节是终态设计，表比 v0.1 多。v0.1 实际建哪些表、每张表有哪些列，以 `migrations/0001_init.sql` 为准；两边不一样的地方在各表下面注明，取舍理由见 `docs/DECISIONS.md`。

## 6.1 表一览

「量级」一栏是按一个写入很密的部署估算的：比如一个由很多后台程序和 agent 同时写的大知识库仓，每天上万次合入、每次改几个文件、主干上百万个文件。这里只写各表之间的相对量级，读量和峰值倍数都是假设。最后一列写这个周末的 v0.1 建不建、用不用。

| 分组 | 表 | 放什么 | 量级（估算） | v0.1 |
|---|---|---|---|---|
| 版本线和变更日志 | `refs` | 每条线的头版本号、头哈希、比较并交换用的版本计数、冻结标记 | 几十行 | 建、用（只有 main 和导入的旧历史线） |
| 版本线和变更日志 | `pointers` | 每个仓的绿线 `main-green` 指向的主线版本，预留标签 | 几十到几千行 | 不建，v0.2 由迁移 0005 创建（D44） |
| 版本线和变更日志 | `changesets` | 变更集元数据、来源（人、钥匙、会话、模型、工单）、链式哈希 | 每次合入一行 | 建、用 |
| 版本线和变更日志 | `changeset_files` | 每个变更集改了哪些文件、改前改后的内容哈希、是不是自动合出来的 | 合入次数 × 平均每次改的文件数 | 建、用 |
| 文件状态 | `paths` | 路径登记（文件和目录），带「折叠大小写后的名字」 | 和主干文件数同量级（百万级） | 建、用 |
| 文件状态 | `path_versions` | 区间表：某文件在 [from_seq, to_seq) 这段版本里是什么内容 | 和 changeset_files 同量级 | 建、用 |
| 文件状态 | `dir_versions` | 目录存在的区间、下面还有几项 | 远小于文件 | 建、用 |
| 内容 | `blobs` | 内容对象登记：大小、压缩后大小、git sha1、行数、保密级别、扫描状态 | 不超过 changeset_files（同样的内容只登记一次） | 建、用 |
| 内容 | `uploads` | 上传暂存区：按草稿分开，内容挂到路径之前先放这里 | 和打开的草稿数同量级 | 建、用（只做流式上传） |
| 草稿 | `drafts` | 草稿：基线、状态、叠在谁上、合进谁、从哪个修订分叉、过期时间 | 同时打开几千个；合入或过期后保留 1 年 | 建、用 |
| 草稿 | `draft_scopes` | 开草稿时声明的路径范围（活跃改动提示也用它） | 每个草稿几行 | 建、用 |
| 草稿 | `draft_files` | 草稿现在的样子：每个改过的路径一行 | 每个草稿几到几百行 | 建、用 |
| 草稿 | `draft_revisions` | 每交一次改动留一行修订记录 | 每个草稿几到几十行 | 建、用 |
| 草稿 | `draft_file_revs` | 每个修订改了哪些文件（按文件存，不存成一列 JSON） | draft_files 的几倍 | 建、用 |
| 草稿 | `draft_conflicts` | 草稿上还没解决的冲突（结构化，给 agent 照着处理） | 很少 | 建、用 |
| 草稿 | `approvals` | 审批，绑在（草稿, 修订, 每个文件当时的内容哈希）上 | 每个修订几行 | 不建（第十四节，见 D25） |
| 草稿 | `attestations` | 检查结果及受检对象（草稿修订和基线，或主线版本） | 每个修订几行 | 不建，v0.2 由迁移 0005 创建（D44） |
| 接入和审计 | `access_keys` | 访问钥匙：路径范围、能做的操作、过期时间、谁签发、给哪个会话 | 几千行（短期会话钥匙过期后定期清） | 建、用 |
| 接入和审计 | `write_pauses` | 写入暂停：一个 agent 会话（或没有会话号的会话钥匙）被限流暂停写入时记一行，解除时填解除时间和人（9.8） | 每个被暂停过的会话一行，很少 | v0.2 建（0008，D47） |
| 接入和审计 | `idempotency_keys` | 幂等记录：按（人, 方法, 路径, 客户端给的键）定位，存请求体哈希和当时的结果 | 和写请求数同量级，保留 14 天 | 建、用 |
| 接入和审计 | `audit_log` + `audit_chain_head` | 操作记录（写和管理操作），每条存前一条的哈希，串成一条链 | 和写请求数同量级；按月分区，长期保留 | 建、用（先不分区） |
| 接入和审计 | `outbox` | 待发事件，和业务写入在同一个事务里写 | 和写请求数同量级，投递完保留 30 天 | 建、用 |
| 接入和审计 | `webhooks` | 推送地址，连同每个地址的投递进度 | 几十行 | 建、用（原来单列的 `webhook_deliveries` 并进这张表，见 D19） |
| 规则 | `merge_rules` | 按路径的合并方式（三方合并 / 只追加 / 重新生成…），从 `.hum/merge.yaml` 编译来 | 几百行 | 建、用（三方合并和只追加） |
| 规则 | `acl_rules` | 按主体的目录权限（第十三节） | — | 不建（v0.1 只看钥匙上的路径范围和操作，见 D25；v0.2 也不做按主体的规则，见 D43） |
| 保密级别（13.4，v0.2） | `policy_sets` + `policy_rules` + `policy_head` | 目录的保密级别和 agent 读的条件，从 `.hum/policy.yaml` 编译来；`policy_head` 是规则的版本号，每个请求查一次 | 几百行 | v0.2 建（0004） |
| 保密级别（13.4，v0.2） | `levels_used`、`reclassify_jobs` | 写过的级别编号（启动时核对级别配置）；级别变更后的补存作业 | 几行到几千行 | v0.2 建（0004） |
| 保留策略（6.13） | `retention_rule_sets` | 每次 `.hum/merge.yaml` 的 `retention:` 段被合入，记一行「从第几版起用这一套」；段删掉也记一行（规则数 0） | 几十到几百行 | 建、用（只编译，不回收） |
| 保留策略（6.13） | `retention_rules` | 按路径的保留策略：保留最近几版、最近几天、导不导出到 git。旧的规则集不删，导出和回收要查「第 N 版时是哪套规则」 | 几百到几千行 | 建、用（导出时跳过这类路径） |
| 保留策略（6.13） | `pruned_ranges` | 被回收的版本区间：某路径在 [from_seq, to_seq) 之间一直存在、有过几次改动、内容已回收 | 每个配了策略的路径一两行（相邻的区间会并成一行） | 建表，v0.1 一直是空的，回收作业 v0.2 做（见 D32） |
| 保留策略（6.13） | `retention_progress` | 回收作业每个仓看到第几版了、上次按天数全扫是什么时候 | 每个仓一行 | 建表，v0.1 一直是空的，v0.2 用（见 D32） |
| git 桥和派生数据 | `repos` | 仓：命名空间里的一个顶层前缀，带导入来源、导出目标、旧历史线、模式（第五节和第十二节叫「挂载点」mount） | 几十行 | 建、用 |
| git 桥和派生数据 | `git_map` | git 提交号 → 变更集 | 和导入的旧提交数同量级，起步就是几万到几十万行 | 建、用 |
| git 桥和派生数据 | `git_commits`、`export_trees` | 旧提交的原始元数据；导出器每个目录的 git 树哈希 | 旧提交数；目录数 | 建、用（第十二节） |
| git 桥和派生数据 | `bridge_jobs` | 导入、导出这类后台任务的进度和结果 | 每次导入导出一行 | 建、用（见 D22） |
| git 桥和派生数据 | `snapshots` | 快照包登记（第八节） | 每个常用前缀保留几份 | 不建（见 D25） |
| git 桥和派生数据 | `leases` | 后台任务租约：多实例时谁在跑哪个后台任务 | 几十行 | 建、用 |

## 6.2 通用约定

| 约定 | 怎么做 | 为什么 |
|---|---|---|
| 一个部署一个命名空间 | 表里不带租户列。一个 `humd` 部署就是一棵树，顶层目录是「仓」（`/hum/`、`/kb/`）。多租户以后要的话再加列（待确认） | hum 是自己部署的，一份部署一个团队，先不背每张表都带租户列的复杂度 |
| 不建外键 | 「引用哪张表」写在字段说明里；孤儿行由校验作业查（第十六节） | 热路径表写入多，外键检查要加锁、拖慢合入事务；以后给大表分区时外键也是麻烦 |
| 哈希 | sha256 和 sha1 都存 `bytea`（32 / 20 字节）。接口里写成 `sha256:<64 位十六进制>` | 比存十六进制文本省一半空间，索引更小 |
| 编号 | 版本号 `seq` 用 `bigint`，每条线从 1 开始连续加一；草稿、钥匙、上传等用「前缀 + ULID」的文本（ULID：按时间排序的 128 位随机编号），前缀是 `d_` 草稿、`k_` 钥匙、`u_` 上传、`wh_` 推送地址、`j_` 导入导出任务，以后的 `ap_` 审批、`at_` 验证证据，如 `d_01JF…`、`k_01JF…` | 版本号一眼看出新旧；ULID 不用中心发号，按时间排序方便翻页。钥匙前缀用 `k_`，见 docs/DECISIONS.md 的 D4 |
| 枚举 | 一律 `smallint`，每个值的意思写在字段说明里，Go 里定义成常量 | 比 PG 的 enum 类型好加值，不用改类型 |
| 时间 | `timestamptz`，一律存 UTC；进哈希的时间用 RFC 3339 微秒精度的 UTC 文本 | 哈希要能在任何机器上重算出来 |
| 路径 | 以 `/` 开头、不以 `/` 结尾的绝对路径，统一成 Unicode NFC（一种统一字符写法的规则；macOS 文件名用的是 NFD，不统一会出现「看着一样的两个文件」）；不能有 `..`、控制字符；整条不超过 4,096 字节，每一段不超过 255 字节 | 和 git 的规则对齐，导出时不出错 |
| 折叠大小写的名字 | `name_fold` = 路径最后一段先做 NFC，再做 Unicode 大小写折叠（Go 里用 `golang.org/x/text/cases` 的 `Fold`），再做一次 NFC。在应用里算好存进列，不用 PG 的 `lower()` | `lower()` 只管 ASCII，管不住「Ä」和「ä」这类。算法写进迁移说明，以后改算法要整列重算 |
| 迁移 | goose 的 SQL 迁移文件，`migrations/0001_init.sql` 起。表结构周六上午三人一起定，之后改要三人都同意；以后加表、加列走新的迁移文件，不改 0001（D25） | 见第十九节分工 |

## 6.3 版本线和变更日志

### refs：每条线一行

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| ref_id | smallint | 主键 | 线的编号；main 固定是 1（迁移文件里预先插好这一行） |
| name | text | 非空，唯一 | `main` / `release/2026-12` / `legacy/hum` |
| kind | smallint | 非空 | 1 主线，2 发布线（v0.1 预留），3 旧历史线（只读） |
| fork_ref_id | smallint | 可空 | 发布线从哪条线分出（refs.ref_id） |
| fork_seq | bigint | 可空 | 分出时那条线的版本号 |
| head_seq | bigint | 非空，默认 0 | 头版本号；0 表示空线 |
| head_hash | bytea | 非空 | 头版本的链式哈希；空线是 32 个零字节 |
| version | bigint | 非空，默认 0 | 每移动一次加一，比较并交换用（见 7.4） |
| frozen | boolean | 非空，默认 false | 冻结写入（迁移切换窗口、事故时用） |
| frozen_reason | text | 可空 | 为什么冻结，谁冻的 |
| created_at | timestamptz | 非空 |  |

为什么 `version` 和 `head_seq` 分开：现在每次移动两个都加一，看起来重复；但以后冻结、解冻、改 fork 这类管理动作也要让正在算合并的人「作废重来」，单独一个计数器语义更清楚，比较并交换只看它。

### pointers：绿线和标签

> v0.1 不建表，开草稿指定 `main-green` 或 `tag/*` 返回 `INVALID_ARGUMENT`（D3、D25）。v0.2 的[迁移 0005](../../migrations/0005_green_line.sql)创建空表。每个仓各有一条绿线（`kind = 1`），`name` 只能是 `main-green`，由后台作业首次推进这个仓时插入。`seq` 是主线版本号，`version` 用于比较并交换，`reason` 中的 `attestations` 列出本次推进依据的证据编号。`kind = 2` 预留给 `tag/` 后带名称的标签，v0.2 不写入；主键带了 `repo_id`，标签按仓还是全局等做标签时另定（D44）。

绿线（`main-green`）指「最近一个通过检查的主线版本」，标签指一个固定版本。它们不是线，自己没有变更集，只是指向某条线的某个版本，所以单独一张表，不塞进 `refs`。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| repo_id | smallint | 非空，和 name 一起做主键 | 指针属于哪个仓。绿线按仓各算一条（14.2，D44） |
| name | text | 非空，和 repo_id 一起做主键 | `main-green`、`tag/v0.1` |
| kind | smallint | 非空 | 1 绿线（只能往前挪），2 标签（建了不能挪） |
| ref_id | smallint | 非空 | 指向哪条线 |
| seq | bigint | 非空 | 指向这条线的哪个版本 |
| version | bigint | 非空，默认 0 | 挪绿线时比较并交换用，防两个后台任务同时挪 |
| moved_by | text | 非空 | 谁挪的。绿线只有后台作业 `app:humd` 能挪，管理员也不能手动改（D44） |
| reason | jsonb | 可空 | 凭哪几条验证证据挪的（attestation_id 列表） |
| moved_at | timestamptz | 非空 |  |

索引：`(ref_id, seq)`，查「某版本上有哪些标签」。

### changesets：一次原子改动

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| ref_id, seq | smallint, bigint | 联合主键 | 哪条线的第几版 |
| hash | bytea | 非空，唯一 | 链式哈希 = sha256(上一个的 hash ‖ 本次的规范编码)，编码见下 |
| parent_hash | bytea | 非空 | 上一个变更集的 hash（第一个是 32 个零字节） |
| kind | smallint | 非空 | 1 普通，2 回滚，3 导入，4 拣选（从别的线拿一个改动过来），5 彻底删除留下的占位。v0.1 只用 1 和 3 |
| message | text | 非空 | 说明。合入时统一成 UTF-8、`\n` 换行、去掉行尾空格和首尾空行，导出 git 时直接拼（12.4） |
| author | text | 非空 | 主体名：人是 `user:<名字>`，后台程序是 `app:<名字>`；从钥匙上取，不信请求头。导入的旧提交用映射好的身份，映射不到写 `import:<邮箱>` |
| author_name | text | 非空 | 显示名快照，导出 git 时用（12.4）。合入时从钥匙上抄，导入时从 git 提交里取。迁移文件比早一版的 6.9 多出的列，见 D8 |
| author_email | text | 非空 | 邮箱快照，用途同上（D8）。导出只读变更集，不回头查钥匙（钥匙会被改或撤） |
| on_behalf_of | text | 可空 | 后台程序代谁写（钥匙允许代写时才记） |
| actor_kind | smallint | 非空 | 1 人，2 agent，3 后台程序，4 导入（来源未知） |
| key_id | text | 可空 | 用哪把钥匙写的（access_keys.key_id）；导入时为空 |
| agent_session | text | 可空 | agent 会话号，从短期会话钥匙上取 |
| agent_runtime | text | 可空 | `claude-code` / `codex` / …，从钥匙上取 |
| agent_model | text | 可空 | 模型名，从钥匙上取 |
| ticket | text | 可空 | 工单号或需求名（任意文本，hum 不解释） |
| labels | jsonb | 可空 | 签发钥匙的一方写进钥匙的额外标签，只允许「字符串 → 字符串」。例：接入方的对接件写 `{"source":"sync-bot"}` |
| draft_id, draft_rev | text, int | 可空 | 从哪个草稿的哪个修订合进来的 |
| auto_merged_files | int | 非空，默认 0 | 有几个文件是合入时自动合出来的（评审页、告警用） |
| approvals | jsonb | 可空 | 合入那一刻的审批快照（谁批的、哪些文件是规则自动放行的）。v0.1 一直为空 |
| file_count | int | 非空 | 改了几个文件 |
| created_at | timestamptz | 非空 | 合入时间，进哈希；导出 git 时截到秒（12.4） |

索引：`(ticket) WHERE ticket IS NOT NULL`、`(agent_session) WHERE agent_session IS NOT NULL`，给「这张单、这个会话改过什么」用。

链式哈希的规范编码（第一版，写成文本、逐行，文件按路径字节序排）。空值写 `-`；说明和标签不直接进编码，进它们的 sha256，避免换行、转义带来的歧义：

```
hum-changeset-v1
ref main
seq 1043
parent 9f2c...e1            (hex of parent_hash)
kind 1
author user:alice
on-behalf-of -
actor 2
key k_01JF...
session s_7f3a...
runtime claude-code
model claude-opus-5-5
ticket HUM-12
draft d_01JF... 3
created 2026-12-19T10:00:00.123456Z
message-sha256 4b1d...      (sha256 of message bytes, hex)
labels-sha256 -             (sha256 of labels as JSON with sorted keys, or -)
file /hum/README.md M 1a2b... 3c4d... 1 1
file /hum/docs/new.md A - 5e6f... - 1
file /hum/old.txt D 7a8b... - 1 -

hash = sha256(parent_hash || utf8(the text above, lines joined by "\n", trailing "\n"))
op letters: A add, M modify, D delete, P mode only
mode numbers: 1 normal, 2 executable, 3 symlink, 4 gitlink (external submodule)
```

注意 `approvals`、`auto_merged_files` 不进哈希：它们是合入时顺带记的说明，不是「改了什么」。编码有版本号（`hum-changeset-v1`），以后改编码只对新变更集生效，重算时按每行自己的版本走。

### changeset_files：每个变更集改了哪些文件

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| ref_id, seq, path_id | smallint, bigint, bigint | 联合主键 | 哪个变更集、哪个路径（paths.path_id，只登记文件，不登记目录） |
| op | smallint | 非空 | 1 新增，2 修改，3 删除，4 只改权限位（接口里叫 `chmod`） |
| old_blob | bytea | 可空 | 改之前的 sha256（新增时为空） |
| new_blob | bytea | 可空 | 改之后的 sha256（删除时为空） |
| old_mode, new_mode | smallint | 可空 | 1 普通（100644），2 可执行（100755），3 软链（120000），4 外部子模块（160000） |
| merge_kind | smallint | 非空，默认 0 | 这个文件的结果怎么来的：0 直接用草稿的，1 三方合并自动合出，2 只追加方式合出，3 结构化合并合出（以后），4 语法树合并合出（以后） |
| renamed_from | bigint | 可空 | 派生作业事后识别出的改名来源 path_id（合入时不填；v0.1 一直为空） |

索引：`cf_path_hist (path_id, ref_id, seq DESC)`，查一个文件的历史、查「某段版本里谁碰过这些路径」。

## 6.4 文件状态：路径登记和区间表

### paths：路径登记

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| path_id | bigint | 主键，自增（identity） |  |
| path | text | 非空 | NFC 规范化后的完整路径，如 `/hum/internal/merge/diff3.go`；根目录是 `/` |
| is_dir | boolean | 非空 | 是目录还是文件 |
| parent_id | bigint | 可空 | 所在目录的 path_id；顶层目录的父是根 `/`；只有根那一行为空 |
| name | text | 非空 | 最后一段 |
| name_fold | text | 非空 | 最后一段折叠大小写后的样子（6.2） |
| depth | smallint | 非空 | 第几层（根是 0，顶层目录也就是仓是 1） |

约束和索引：`UNIQUE (path, is_dir)`（不是只对 path 唯一：同一个名字在历史上可以先当文件、后当目录，各占一行；同一时刻只能有一个在用，由合入时的检查保证）；`(parent_id)`；`(path text_pattern_ops)`，查某个前缀下的所有路径（目录历史、导出用）。根目录 `/` 那一行由迁移文件预先插好。

路径登记只增不删，和版本无关，所以在合入事务外面先登记（`INSERT … ON CONFLICT DO NOTHING`），事务里只用 path_id。合入失败留下的没用的路径行无害。

### path_versions：区间表

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| ref_id, path_id, from_seq | smallint, bigint, bigint | 联合主键 | 从第几版开始是这个内容 |
| to_seq | bigint | 可空 | 到第几版（不含）为止；空 = 到现在仍有效 |
| parent_id | bigint | 非空 | 冗余存一份所在目录，列目录用 |
| name_fold | text | 非空 | 冗余存一份，做「同一目录不能有只差大小写的两个文件」的唯一索引 |
| blob | bytea | 非空 | 内容 sha256 |
| mode | smallint | 非空 | 同 changeset_files |
| size | bigint | 非空 | 冗余存一份大小，列目录不用再查 blobs |

索引：

- `pv_head_dir (ref_id, parent_id) WHERE to_seq IS NULL`：列最新版本的目录。
- `pv_dir_hist (ref_id, parent_id, from_seq)`：列历史版本的目录。
- `pv_live_name UNIQUE (ref_id, parent_id, name_fold) WHERE to_seq IS NULL`：同一目录下「当前有效」的文件不能折叠后同名。这是最后一道防线，主检查在合入算法里（7.4），因为它还要管「文件和目录同名」，一个索引跨不了两张表。
- `pv_blob (blob)`：查「这份内容还有没有版本在用」，保留策略回收（6.13 第 4 步，v0.2）和通用垃圾回收（v0.3）要用。v0.1 的查询不用它，但在最大的表上事后补建很慢，所以现在就建，写入代价在压测里看（见 D32）。

文件删除就是把它的区间关掉（填上 `to_seq`），不写新行。只改权限位也是关旧区间、开新区间（内容哈希不变）。同一个变更集里「Foo.ts 改名成 foo.ts」时，**先关旧区间、再写新区间**，否则唯一索引会拦。

### dir_versions：目录存在的区间

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| ref_id, dir_id, from_seq | smallint, bigint, bigint | 联合主键 | dir_id 是 paths 里 is_dir = true 的那行 |
| to_seq | bigint | 可空 | 空 = 现在还存在 |
| parent_id | bigint | 非空 | 上一级目录 |
| name_fold | text | 非空 | 同上 |
| live_children | int | 非空 | 下面直接有几项（文件 + 子目录）；只对仍有效的那一行维护 |

索引：`dv_head_dir (ref_id, parent_id) WHERE to_seq IS NULL`、`dv_dir_hist (ref_id, parent_id, from_seq)`、`dv_live_name UNIQUE (ref_id, parent_id, name_fold) WHERE to_seq IS NULL`。

和 git 一样不存空目录：目录下最后一项删掉，目录的区间也关掉；以后再有文件放进来，开一个新区间。根目录 `/` 不登记区间。

## 6.5 内容：登记和上传暂存区

### blobs：内容对象登记

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| sha256, level | bytea, smallint | 联合主键 | 同一份内容在不同保密级别下各存一份，不跨级别去重（防试探，见 8.3） |
| size | bigint | 非空 | 原始大小 |
| stored_size | bigint | 非空 | 对象存储里实际大小 |
| compression | smallint | 非空 | 0 不压缩，1 zstd。建议 100 MB 以上的大文件不压缩（多是已经压过的二进制，挂到路径时不想同步重压 2 GB） |
| git_sha1 | bytea | 非空 | sha1("blob " ‖ 十进制大小 ‖ "\0" ‖ 内容)，导出 git 时不用重读内容 |
| is_text | boolean | 非空 | 能不能按文本三方合并、按行读（不能的按行读回 `NOT_TEXT`） |
| line_count | int | 可空 | 文本行数（按行读时返回总行数用；第一次按行读时算好回填） |
| scan_state | smallint | 非空，默认 0 | 0 不扫（v0.1），1 未扫，2 干净，3 疑似密钥，4 管理员已放行 |
| purged_at | timestamptz | 可空 | 彻底删除后只留这一行做记录（以后做，13.9） |
| reclaim_after | timestamptz | 可空 | 保留策略回收作业删掉引用它的区间行时填：过了这个时间再核一次「还有没有别的引用」，没有就删对象（6.13）。v0.2 用 |
| reclaimed_at | timestamptz | 可空 | 内容因为保留策略被回收的时间；和 `purged_at`（管理员彻底删除）分开记，两者读到时的错误码也不同（`VERSION_PRUNED` 和 `PURGED`，都是 410）。v0.2 用 |
| created_at | timestamptz | 非空 |  |

索引：`blobs_reclaim (reclaim_after) WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL`，回收作业找到期的内容（v0.2 用，v0.1 先建，见 D32）。

对象存储里的位置：`blobs/l{level}/{前两位}/{三四位}/{sha256 十六进制}`，压缩的加 `.zst` 后缀。保密级别 `level`：0 公开、1 内部、2 受限（名字和档数在第十三节定，v0.1 全部是 1）。

### uploads：上传暂存区

一种更直接的做法是：内容先按哈希传进全局的存储。问题是这时还不知道它要挂到哪个目录、属于哪个保密级别，「服务端有没有这份内容」还会被拿去试探别人仓里有没有某个文件。所以改成先进「这个草稿自己的暂存区」，交改动、挂到路径上、定了级别以后再归档（流程见 7.3，接口挂在草稿下面，见 D12）。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| upload_id | text | 主键 | `u_` + ULID |
| draft_id | text | 非空 | 传给哪个草稿；别的草稿用不了 |
| key_id | text | 非空 | 谁传的 |
| sha256 | bytea | 非空 | 客户端声明的哈希 |
| size | bigint | 非空 | 客户端声明的大小（算 git sha1 要先知道大小） |
| state | smallint | 非空 | 1 接收中，2 已收齐待校验，3 已校验，4 已挂到路径，5 作废（哈希对不上、过期） |
| staging_key | text | 非空 | 对象存储里的暂存位置 `staging/l{level}/{draft_id}/{upload_id}`，级别取草稿声明范围里最高的一档（v0.2，13.4）；之前写的没有 `l{level}` 段 |
| multipart_id | text | 可空 | 分块直传时 S3 的分块上传编号（以后做，给 100 MB 以上的上传用） |
| git_sha1, is_text, compression, stored_size | — | 可空 | 校验时算出来，归档时抄进 blobs |
| created_at, expires_at | timestamptz | 非空 | 没挂上路径的，过期后进回收（建议宽限 7 天；v0.1 不做暂存区回收） |

索引：`(draft_id, sha256)`，交改动时按哈希找这个草稿自己传过的内容；`(state, expires_at)`，回收作业用。

## 6.6 草稿

### drafts

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| draft_id | text | 主键 | `d_` + ULID |
| ref_id | smallint | 非空 | 最终要合进哪条线（v0.1 只有 main） |
| base_seq | bigint | 非空 | 开工时基于这条线的第几版（叠在别的草稿上时，是那个草稿的基线） |
| base_from | smallint | 非空 | 基线是怎么选的：1 主线最新，2 绿线（v0.1 预留），3 指定版本。只做记录，合入算法不看它 |
| stacked_on | text | 可空 | 叠在哪个草稿上：这个草稿看到的「底」是那个草稿的当前样子 |
| stacked_on_rev | int | 可空 | 最近一次跟到了那个草稿的第几个修订 |
| target_kind | smallint | 非空，默认 1 | 做完合进哪里：1 合进线（ref_id），2 合进父草稿（= stacked_on，这就是「子草稿」，v0.1 预留） |
| forked_from, forked_from_rev | text, int | 可空 | 从哪个草稿的哪个修订分叉出来的（v0.1 预留） |
| rev | int | 非空，默认 0 | 当前修订号；每交一次改动加一，比较并交换用（对不上回 412 `REV_MISMATCH`） |
| state | smallint | 非空 | 1 进行中，2 评审中，3 可合入，4 有冲突，5 已合入，6 已放弃，7 已过期，8 已并入父草稿（状态机见 7.1）。v0.1 用 1、4、5、6、7 |
| review_requested | boolean | 非空，默认 false | 申请过评审没有；交了新修订后据此自动回到「评审中」。v0.1 一直是 false |
| title | text | 可空 |  |
| owner | text | 非空 | 主体名（从钥匙取） |
| key_id | text | 非空 | 开草稿用的钥匙 |
| agent_session, agent_runtime, agent_model | text | 可空 | 从钥匙取；冲突事件按这个推回原会话 |
| ticket | text | 可空 |  |
| kind | smallint | 非空，默认 1 | 1 普通，2 后台直接提交建的临时草稿（7.8，v0.1 以后） |
| last_active_at | timestamptz | 非空 | 最近一次交改动、同步、读草稿的时间；活跃改动提示按它判过期 |
| expires_at | timestamptz | 非空 | 默认最后一次改动后 14 天 |
| merged_seq | bigint | 可空 | 合成了哪个版本 |
| merged_unchanged | boolean | 非空，默认 false | true = 每个文件都和主线 `main@merged_seq` 一样，草稿关成「已合入」但没出变更集（7.4 第 7a 步、7.14）。迁移文件比早一版的 6.9 多出的列，见 D29 |
| closed_at | timestamptz | 可空 | 进终态的时间；放弃、过期后 30 天内可恢复 |
| created_at, updated_at | timestamptz | 非空 |  |

索引：`(stacked_on) WHERE stacked_on IS NOT NULL`（底下的草稿变了，找叠在它上面的）；`(state, expires_at)`（过期作业）；`(agent_session)`；`(owner, state)`。

为什么「叠草稿」和「子草稿」用同一列 `stacked_on`：两者看到的「底」都是另一个草稿，跟上那个草稿的做法也一样（7.6）；区别只在做完合进哪里，用 `target_kind` 分。少一套逻辑。

### draft_scopes：开草稿时声明的路径范围

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| draft_id, prefix | text, text | 联合主键 | 以 `/` 结尾的是目录前缀（`/hum/internal/merge/`），否则是单个文件。v0.1 不支持通配符 |

索引：`(prefix text_pattern_ops)`，给「别人声明的范围在不在我要的范围里面」那种前缀查询用（6.10）。

规则：范围必须落在钥匙的路径范围里；往草稿里交范围外的改动直接拒（`OUT_OF_DRAFT_SCOPE`，下一步命令是扩大范围）。范围有三个用处：一开工就查权限；活跃改动提示；提前预判冲突。

### draft_files：草稿现在的样子

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| draft_id, path_id | text, bigint | 联合主键 |  |
| base_blob | bytea | 可空 | 草稿第一次碰这个路径时，它在草稿「底」里的内容（空 = 当时不存在）。合入时三方合并的「共同祖先」就是它 |
| base_mode | smallint | 可空 |  |
| new_blob | bytea | 可空 | 草稿里的新内容；空 = 删除 |
| new_mode | smallint | 可空 |  |
| rev | int | 非空 | 最近一次在第几个修订改的 |

索引：`df_path (path_id)`，活跃改动提示查「还有哪些草稿改了这个文件」。

### draft_revisions 和 draft_file_revs：每个修订

| 表.字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| draft_revisions.draft_id, rev | text, int | 联合主键 |  |
| draft_revisions.kind | smallint | 非空 | 1 交改动，2 同步到新基线（自动合），3 解决冲突，4 子草稿并进来（v0.1 预留），5 跟上底下的草稿，6 分叉建立（v0.1 预留） |
| draft_revisions.author, key_id, agent_session | text | author 非空 | 谁交的这个修订（子草稿并进来时是子草稿的作者） |
| draft_revisions.base_seq | bigint | 非空 | 这个修订时草稿的基线版本 |
| draft_revisions.message | text | 可空 | 这一轮改了什么（给评审看） |
| draft_revisions.idem_key | text | 可空 |  |
| draft_revisions.created_at | timestamptz | 非空 |  |
| draft_file_revs.draft_id, rev, path_id | text, int, bigint | 联合主键 | 这个修订改了这个文件 |
| draft_file_revs.base_blob, new_blob, base_mode, new_mode | — | 可空 | 这个修订之后这个文件的状态（和 draft_files 同义） |

为什么不把每个修订改了什么存成 `draft_revisions` 上一列 JSON，而是拆成 `draft_file_revs`：分叉（从第 r 个修订复制）、读草稿的历史修订（`draft/d_…@r3`）、评审「第 2 到第 3 修订改了什么」，都要「第 r 个修订时每个文件是什么」。按文件存，就是「每个路径取 rev ≤ r 的最后一行」，一条查询；存 JSON 得在应用里把修订逐个重放。

### draft_conflicts：没解决的冲突

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| draft_id, path_id | text, bigint | 联合主键 | 一个路径同时只有一条 |
| rev | int | 非空 | 在第几个修订上发现的 |
| kind | smallint | 非空 | 冲突种类（7.5 那张表里的编号）：1 两边都改，2 一边改一边删，3 两边都新增，4 二进制，5 权限位，6 要重新生成（预留），7 只差大小写撞名，8 文件和目录撞名，9 底下的草稿没了 |
| against | text | 非空 | 和谁冲突：`main@1042` 或 `draft/d_…@r5` |
| base_blob, target_blob, draft_blob | bytea | 可空 | 三方的内容：共同祖先（base）、要合进去的那一边（target）、草稿自己（draft）。三方一律用这三个名字，不用 ours / theirs，见 D9 |
| detail | jsonb | 可空 | 冲突段落（行号）、撞名的另一个路径、该重新生成的命令等，形状见 7.5 |
| created_at | timestamptz | 非空 |  |

只能被「明确的解决」清掉（7.5）：普通交改动碰了这个路径但没说「我在解决冲突」，会被拒（409 `CONFLICT_UNRESOLVED`）。这样 agent 不会不小心用自己的旧内容盖掉对面的改动。

### approvals：审批（字段在这里定，规则在第十四节）

> v0.1 不建这张表（见 D25）；v0.1 没有评审，没有 `merge` 操作的钥匙合入直接回 403 `MERGE_NOT_ALLOWED`（D11）。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| approval_id | text | 主键 | `ap_` + ULID |
| draft_id, rev | text, int | 非空 | 批的是哪个修订 |
| reviewer, key_id | text | 非空 | 谁批的 |
| reviewer_kind | smallint | 非空 | 1 人，2 agent（「必须人批」的规则只认 1） |
| decision | smallint | 非空 | 1 批准，2 要求修改 |
| files | jsonb | 非空 | 批的时候每个文件的内容哈希 `{"/hum/a.go":"sha256:…"}`。之后的修订没碰的文件，这条审批继续算数；碰了的就不算（第十四节） |
| comment | text | 可空 |  |
| created_at | timestamptz | 非空 |  |

索引：`(draft_id)`。用文件哈希判断「还算不算数」，交新修订时就不用回头改审批表。

### attestations：验证证据

> v0.1 不建表（D25）。v0.2 由迁移 0005 建表，每次上报新增一行，原记录不改不删。`subject_kind = 1` 时必须填 `draft_id` 和 `draft_rev`，`subject_kind = 2` 时两列都为空。合并结果（`subject_kind = 3`）预留，接口暂不接收。`current` 在查询时计算，不存入表（[D44](../DECISIONS.md#d44-绿线与验证证据v02)）。
>
> 下表中 `watch_prefixes` 和 `self_reported` 两项在 v0.2 以迁移 0005 为准。`watch_prefixes` 保存上报的 `watch`，至少一项。服务端按这个范围核对可选的 `view_hash`（32 字节）。绿线作业按 `green_checks` 配置的路径计算有效区间，不采用上报的路径。`self_reported` 取决于钥匙种类（14.6）。

「检查通过了」要绑在具体内容上才有意义。证据绑在（草稿、修订号、基线版本）上，或者绑在主线的某个版本上。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| attestation_id | text | 主键 | `at_` + ULID |
| subject_kind | smallint | 非空 | 1 草稿修订本身（草稿的视图），2 主线的某个版本，3 合并结果（草稿修订合到主线某版之后的样子，需人审和高风险目录用） |
| repo_id | smallint | 非空 | `watch_prefixes` 全部所在的仓，服务端填。跨仓的上报回 `INVALID_ARGUMENT`。这个仓的绿线只用这个仓的证据（D44） |
| draft_id, draft_rev | text, int | 可空 | subject_kind 为 1、3 时填 |
| ref_id | smallint | 非空 |  |
| base_seq | bigint | 非空 | 1：草稿这个修订的基线版本；2：被检查的主线版本；3：合并时主线的版本 |
| check_name | text | 非空 | 检查的名字，如 `go-test`、`lint` |
| watch_prefixes | text[] | 非空 | 这项检查关心哪些路径（推进绿线时用：这些路径之后没变，结论就还成立） |
| status | smallint | 非空 | 1 通过，2 失败，3 出错（检查本身没跑成），4 跳过 |
| view_hash | bytea | 可空 | 被检查内容的指纹：watch_prefixes 下每个文件编码成「UTF-8 绝对路径 + `0x00` + 32 字节内容哈希」，按路径字节序拼接后算 sha256（14.6）；有它就能核对「确实是在这份内容上跑的」 |
| reporter, key_id | text | 非空 | 谁报的；钥匙要有 `attest` 操作 |
| self_reported | boolean | 非空 | true = agent 在本机自己跑的、交改动时顺手附上的；评审规则可以只认 CI 报的 |
| url, summary | text | 可空 | 结果链接、一句话结论 |
| created_at | timestamptz | 非空 |  |

索引：`(draft_id, draft_rev)`；`(repo_id, check_name, ref_id, base_seq) WHERE subject_kind = 2`（按仓推进绿线，7.10）。CI 在主线某版本上的结果不另建一张表，就是 subject_kind = 2 的证据。

## 6.7 钥匙、幂等、操作记录、事件

### access_keys：访问钥匙

每把钥匙像一张「角色卡」：能读写哪些路径、能做哪些操作、能不能自己合入、什么时候过期。人用的长期钥匙、后台程序用的长期服务钥匙、替某个 agent 会话签的短期会话钥匙、构建用的只读钥匙，都是这张表的行，只是字段取值不同。签发和校验的规矩在第十三节。

钥匙里存「路径列表 + 操作列表」两个数组，不用一列 JSON 加几个布尔列：判权限只要「路径前缀 + 操作」，签子钥匙时算「是不是子集」也最简单（见 D6）。钥匙格式、只存哈希、不缓存见 D4。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| key_id | text | 主键 | `k_` + ULID。公开的编号，在操作记录、事件、报错里指代这把钥匙；和钥匙明文没关系，推不出明文 |
| secret_sha256 | bytea | 非空，唯一 | 整串明文（含 `hum_` 前缀）的 sha256。明文是 `hum_` + 43 个 base64url 字符（32 字节随机数），只在签发时给一次；库里不存原文，每个请求按它查一次 |
| name | text | 可空 | 给人看的名字 |
| principal | text | 非空 | 这把钥匙代表谁：`user:alice` / `app:sync-bot` |
| author_name, author_email | text | 非空 | 写进变更集、导出 git 时用的名字和邮箱（12.4）；子钥匙继承父钥匙的。见 D8 |
| kind | smallint | 非空 | 1 人的长期钥匙，2 长期服务钥匙，3 短期会话钥匙，4 只读构建钥匙（v0.1 预留） |
| paths | text[] | 非空 | 能碰哪些路径前缀：`/` 表示全部；以 `/` 结尾的是目录，否则是单个文件。例：`{/hum/docs/}` |
| ops | text[] | 非空 | 能做哪些操作。v0.1 认 `read`、`write`、`merge`（自己合入）、`admin`、`issue`（替别人签钥匙）；`review`（批别人的草稿）、`attest`（报验证证据）、`act_for`（后台程序代人写，记 on_behalf_of）预留 |
| max_level | smallint | 非空，默认 1 | 最多能碰哪个保密级别（第十三节；v0.1 不检查） |
| parent_key_id | text | 可空 | 由哪把钥匙签出来的；子钥匙的路径、操作、过期时间都不能超过父钥匙；撤父钥匙连带撤子钥匙 |
| issued_by | text | 非空 | 签发人（主体名） |
| agent_session, agent_runtime, agent_model, ticket | text | 可空 | 短期会话钥匙上必填会话号；写入时来源字段从这里取，不信请求头 |
| labels | jsonb | 可空 | 签发方加的标签（字符串到字符串），原样记进变更集。例：接入方的对接件写账号类型 |
| expires_at | timestamptz | 可空 | 短期会话钥匙必填，建议最长 12 小时；长期钥匙可空 |
| revoked_at, revoked_by, revoked_reason | timestamptz, text, text | 可空 | 什么时候、谁、为什么撤的 |
| last_used_at | timestamptz | 可空 | 按分钟粗略更新，不每次写 |
| created_at | timestamptz | 非空 |  |

索引：`(principal)`；`(parent_key_id)`（撤父钥匙时连带撤子钥匙）；`(agent_session)`；`(expires_at) WHERE revoked_at IS NULL`（清理）。

钥匙在请求头里这样带：`Authorization: Bearer hum_…`。服务端不缓存钥匙，每个请求按 `secret_sha256` 查一次库（唯一索引，很便宜），撤销下一个请求就生效（D4）。量大以后要缓存，再按「最多缓存 30 秒、收到 `key.revoked` 事件就丢」加。第一把管理员钥匙不走接口，在服务器上跑 `humd bootstrap` 打出来（D7）。

### write_pauses：写入暂停（v0.2）

同一个 agent 会话一小时内撞上自己的限流额度 10 次，写入被暂停（9.8）；表在 `migrations/0008_write_pauses.sql`（D47）。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| subject | text | 主键 | 暂停记在谁身上：会话钥匙带会话号时是 `session:<principal>/<agent_session>`，同一个会话新签的钥匙也被盖住；否则是 `key:<key_id>`（`core.WritePauseSubject`）。只有会话钥匙会被暂停 |
| key_id | text | 非空 | 触发暂停的那把钥匙，`SESSION_PAUSED` 的 `details.key_id` 就是它 |
| reason | text | 非空 | 为什么暂停；v0.2 只有 `rate_limited` |
| paused_at | timestamptz | 非空 | 这次（或最近一次）暂停从什么时候开始 |
| resumed_at, resumed_by | timestamptz, text | 可空，两个一起空或一起有 | `hum key resume` 解除的时间和解除人（主体名）；为空表示还在暂停 |

- 一个主体一行：解除过又被暂停，就覆盖这一行（`resumed_*` 清空）；每次暂停、解除都有操作记录（`key.pause`、`key.resume`），历史看操作记录。
- `Authenticate` 查钥匙时用同一条查询按主键带出「还在暂停」的那一行，填进 `Caller.WritesPausedAt`，不多一次往返。
- `access_keys` 不加列。方案里给服务钥匙单独配额度的 `access_keys.rate_limits` 先不加，等有了配置入口再说（D47）。

### idempotency_keys：幂等记录

幂等（同一个请求重放多次，只生效一次）。记录按「人 + 方法 + 路径 + 客户端给的 Idempotency-Key」定位，请求体的哈希另存一列，用来判「同一个键配了不同的请求体」这种客户端 bug（回 422 `IDEM_KEY_REUSED`）。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| scope_hash | bytea | 主键 | sha256(主体名 ‖ "\n" ‖ 方法 ‖ "\n" ‖ 路由模板 ‖ "\n" ‖ Idempotency-Key) |
| principal, method, route, idem_key | text | 非空 | 明文存一份，排查用 |
| request_sha256 | bytea | 非空 | 请求体规范化后的 sha256 |
| state | smallint | 非空 | 1 处理中（占位），2 已完成 |
| locked_until | timestamptz | 可空 | 处理中的占位最多占到什么时候（建议 60 秒）；过了就当上一次处理已经死掉，可以接手 |
| status_code | smallint | 可空 | 当时返回的 HTTP 状态 |
| response | bytea | 可空 | 当时返回的响应体，按接口层发出的原样字节存，重放时逐字节相同（0001 写的是 jsonb，会重排键、去空白，0002 改成 bytea，见 D37）。只存成功和确定性的 4xx；`REF_MOVED`、`IDEM_IN_PROGRESS`、`RATE_LIMITED`、5xx 不存 |
| created_at | timestamptz | 非空 | 所有写入一律保留 14 天（和草稿过期时间一样长），之后由每天的清理作业删（见 D1） |

索引：`(created_at)`，清理用。处理流程见 7.7：接口层先占一行，核心层在业务的同一个事务里写最终结果（D21）。

### audit_log：操作记录，带哈希链

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| id | bigint | 主键 | 链上的序号，从 1 连续往上；从 `audit_chain_head` 锁住后取，不用自增序列 |
| at | timestamptz | 非空 |  |
| principal, key_id, on_behalf_of, agent_session | text | principal 非空 | 谁做的 |
| action | text | 非空 | `draft.create`、`draft.changes`、`draft.scope`、`draft.rebase`、`draft.resolve`、`draft.merge`、`draft.abandon`、`draft.restore`、`key.issue`、`key.revoke`、`key.pause`、`key.resume`、`repo.create`、`import.start`、`export.start`、`webhook.create`、`ref.freeze`、`policy.change`、`blob.purge`、`retention.prune`… |
| target | text | 非空 | 对象：`draft/d_…`、`main@1043`、`key/k_…`、`repo/hum`、`webhook/wh_…` |
| result | smallint | 非空 | 1 成功，2 被拒或失败（被拒的写操作也记，权限试探要能查到），3 无改动（写入被接受，但内容和当前版本一样，没出新版本，7.14、D29） |
| error_code | text | 可空 | result 为 2 时的错误码 |
| idem_key | text | 可空 | 请求带的幂等键 |
| detail | jsonb | 可空 | 关键参数（不含文件内容和钥匙原文） |
| prev_hash | bytea | 非空 | 前一条的 hash（第一条是 32 个零字节） |
| hash | bytea | 非空 | sha256(prev_hash ‖ 本条的规范编码)。编码叫 `hum-audit-v1`，写法同变更集：逐行「字段名 值」，空值写 `-`，detail 进它的 sha256；逐行的拼法写在 `internal/core/admin.go` 的注释里 |

`on_behalf_of`、`error_code`、`idem_key` 三列是迁移文件比早一版的 6.9 多出的（D18）。

`audit_chain_head` 只有一行：`(id bigint, hash bytea)`，记链头。写操作记录时在业务事务的**最后一步**对这一行 `SELECT … FOR UPDATE`，拿到 id 和 hash，插入新记录，更新链头，紧接着提交。所以这一行只在提交前被锁约 1 毫秒。迁移文件预先插好链头（id 0、32 个零字节）。

为什么不用自增 id 加后台补哈希：自增号的分配顺序和事务提交顺序不一样（id 100 可能比 id 99 先提交），后台补链要处理「空洞还会不会被填上」，比一行锁复杂得多。量大了以后再拆成按天、按线的多条链，每天把各链的头哈希写进一条总记录（以后）。`hum audit verify` 从头重算，报出第一条对不上的 id。

和变更集链的分工：变更集链证明「代码历史没被改」；操作记录链证明「谁在什么时候做过什么管理动作没被改」（发钥匙、冻结、改策略、被拒的写入）。两条链都要验。

### outbox、webhooks：待发事件

一种做法是三张表：待发事件、推送地址、每个地址的投递进度（`webhook_deliveries`）。hum 按订阅顺序投、失败就停在原地等重试，只需要记「推到第几条了」，所以投递进度直接放在推送地址那一行上，不单建 `webhook_deliveries`（见 D19）。

| 表.字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| outbox.event_id | bigint | 主键，自增 | 事件游标；`GET /events` 和 webhook 都按它走 |
| outbox.type | text | 非空 | `changeset.merged`、`draft.created`、`draft.revised`、`draft.conflict`、`draft.state_changed`、`draft.needs_review`、`attestation.added`、`ref.green_advanced`、`policy.changed`、`key.revoked`、`retention.pruned`、`session.paused`、`session.resumed`…（全表在第十五节；v0.1 发前五种，见 D20） |
| outbox.schema | smallint | 非空，默认 1 | 载荷格式的版本号 |
| outbox.ref_id, seq, draft_id | — | 可空 | 按这些过滤 |
| outbox.prefixes | text[] | 非空，默认空 | 这个事件涉及的顶层到第二层目录，按前缀订阅用 |
| outbox.paths | text[] | 可空 | 涉及的全部路径，投递时按订阅方钥匙的权限过滤用 |
| outbox.actor | jsonb | 非空 | 来源，从钥匙上取：主体、钥匙号、会话、运行环境、模型、工单、标签 |
| outbox.payload | jsonb | 非空 | 事件内容，不带文件内容和密钥（路径清单最多 200 个，超出带 `files_truncated: true`，给链接回查） |
| outbox.created_at | timestamptz | 非空 | 投递完保留 30 天 |
| webhooks.hook_id | text | 主键 | `wh_` + ULID |
| webhooks.key_id | text | 非空 | 注册时用的钥匙；投递时按这把钥匙能读的路径过滤事件，钥匙撤了或过期，推送就暂停 |
| webhooks.url, types, prefixes | text, text[], text[] | url 非空；types、prefixes 默认空 | 推到哪、订哪些类型和前缀；空 = 全部类型 / 钥匙能读的全部路径 |
| webhooks.secret_enc | bytea | 非空 | 签名用的密钥，用服务端主密钥 `HUM_MASTER_KEY` 加密后存（签名要用原文，所以不能只存哈希）；原文只在创建时给一次 |
| webhooks.owner | text | 非空 | 谁建的 |
| webhooks.state | smallint | 非空，默认 1 | 1 正常，2 重试中，3 暂停 |
| webhooks.cursor | bigint | 非空 | 已成功推到哪个事件（收到 2xx 才往前挪）；创建时设成当时最新的 event_id，不补推以前的 |
| webhooks.attempts, next_attempt_at, last_status, last_error | — | — | 当前这一条推了几次、下次什么时候再推（指数退避，最长 10 分钟）、上次的结果 |
| webhooks.created_at | timestamptz | 非空 |  |

`outbox` 和业务写入在同一个事务里写，所以「合入成功但事件没发」不会发生。每个推送地址按事件编号顺序推，推不出去就不往前挪，接收方恢复后从断点补推（验收清单第 16 条）；每个推送地址同一时刻只有一个实例在推（拿租约 `webhook:<hook_id>`）。事务里顺带 `pg_notify('hum_events', event_id)`，各实例收到通知马上推、刷新缓存，不用干等轮询。`event_id` 是自增列，两个事务可能分到 10 和 11、11 先提交，读的一方先看到 11 就会把游标挪过 10、再也推不到它；所以写 outbox 的事务在分编号之前先拿同一把事务级咨询锁（键是 "humoutbx" 的 ASCII），从拿锁起一个一个分号、一个一个提交，看得见的编号以下都已经定了。这把锁放在事务最后拿（草稿行锁、`audit_chain_head` 之后，pgcore 在提交前统一写 outbox），免得拿着它再去等别的行锁而死锁。签名头 `Hum-Signature: t=<时间戳>,v1=<HMAC-SHA256>`，投递细节在第十五节。

## 6.8 规则、仓和派生数据

### merge_rules：按路径的合并方式

来源是每个仓顶层的 `.hum/merge.yaml`（跟着版本走、改它要评审，写法见 7.5）。改了这个文件的那次合入，在同一个事务里重新编译这个仓的规则行。同一个文件里的 `retention:` 段编译进 `retention_rules`（6.13），和合并方式各自匹配、互不影响。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| repo_id, ord | smallint, int | 联合主键 | 在文件里的顺序，靠前的先匹配；都没匹配上按三方合并 |
| pattern | text | 非空 | 相对仓根的路径模式，支持 `*`、`**` |
| strategy | smallint | 非空 | 1 按行三方合并（默认），2 只追加，3 重新生成（不自动合，退回去重新生成；v0.1 预留），4 按 JSON 键合并（以后），5 语法树合并（以后），6 不合（两边都改就算冲突，二进制默认） |
| options | jsonb | 可空 | 如 JSON 数组按哪个字段对齐、重新生成用什么命令 |
| allow_auto_merge | boolean | 非空，默认 true | false = 这里只要发生自动合并就退回评审（第十四节的需人审、高风险目录会把它设成 false）。v0.1 一直是 true |
| source_seq | bigint | 非空 | 来自哪个版本的 merge.yaml |

### policy_sets、policy_rules、policy_head：保密级别（第十三节，v0.2）

从每个仓的 `.hum/policy.yaml` 编译来，写法在 13.2，表在 `migrations/0004_levels.sql`。v0.1 不建（D25），权限只看钥匙的 `paths` 和 `ops`。v0.2 不做按主体的规则，所以不叫 `acl_rules`、没有主体和权限位两列（D43）。规则永远按**当前**版本的策略判，读历史版本也一样（8.3）。

| 表 | 字段 | 说明 |
|---|---|---|
| policy_sets | 主键 `(repo_id, source_seq)`，`default_level`、`rule_count`、`file_sha256`、`created_at` | 每次合入改了编译结果就记一行；判定只用每个仓 `source_seq` 最大的那一行；旧的留着查审计、算哪些前缀变了级别 |
| policy_rules | 主键 `(repo_id, source_seq, ord)`，`prefix`（绝对路径，以 `/` 结尾）、`level`（空 = 继承）、`agent_read`（0 继承上级，默认值；1 允许 2 要标签 3 不许）、`agent_labels` | 最长前缀匹配 |
| policy_head | 单行，`version`、`updated_at` | 改了规则的合入在同一个事务里推进；每个请求比一次，不一样就重载（13.3） |
| levels_used | 主键 `level`，`first_used` | 写进过 `blobs` 的级别编号；级别配置里缺了其中一个，humd 拒绝启动（另外几处启动时核对的级别列见 13.4） |
| reclassify_jobs | 主键 `job_id`（`j_` + ULID），`prefix`、`from_level`、`to_level`、`source_seq`、`state`（1 待做 2 在做 3 做完 4 被取代 5 失败）、`phase`、`cursor_path`、`cursor_text`、`copied`、`skipped`、`last_error`、时间列 | 级别变更后把前缀下历史和草稿里的内容补存到新级别（13.4），断点续做。阶段 1（各条线的历史）按 `paths.path_id` 分批，`cursor_path` 记做到哪；阶段 2（草稿和上传）用 `upload_id`/`draft_id` 当游标，是文本，放不进 `cursor_path`，记在 `cursor_text`（K-5 用） |

`access_keys.max_level`、`blobs.level` 在 0001 就有，v0.2 起才按它们判；`repos.export_max_level` 是 0004 加的。

### repos：仓

仓就是命名空间里的一个顶层目录 `/<名字>/`，在这张表里登记；所有写入的路径都必须落在某个登记过的仓下面，否则回 `INVALID_PATH`（见 D2）。第五节和第十二节把它叫「挂载点」（mount），指的是同一个东西，不另建表。

| 字段 | 类型 | 约束 / 默认 | 说明 |
|---|---|---|---|
| repo_id | smallint | 主键 |  |
| prefix | text | 非空，唯一 | `/hum/`（带结尾斜杠）；v0.1 只允许顶层一级目录 |
| name | text | 非空，唯一 |  |
| mode | smallint | 非空 | 1 正常（hum 是源头），2 跟随（迁移期，外部 git 仓是源头，hum 只导入对账；v0.1 预留），3 冻结（v0.1 预留） |
| remote_url | text | 可空 | 上一次导入的源 git 仓地址（12.2） |
| default_branch | text | 可空 | 从 remote_url 导入的是哪个分支 |
| export_remote | text | 可空 | 导出推到哪个 git 远端（比如 GitHub 上的副本）；空 = 只导出不推 |
| export_rule_version | smallint | 可空 | 第一次导出时冻结的导出规则版本（12.4） |
| legacy_ref_id | smallint | 可空 | 旧历史在哪条旧历史线（refs.ref_id，名字是 `legacy/<仓名>`） |
| cutover_seq | bigint | 可空 | 在 main 的哪个版本切成 hum 为源头（导入快照那个变更集，kind 3） |
| last_exported_seq, last_exported_sha | bigint, bytea | 可空 | 导出到哪了；上一个导出的 git 提交号是下一次导出的父提交 |
| export_max_level | smallint | 可空 | 导出到 git 时允许的最高保密级别，仓里有路径高于它就拒绝导出；空 = 部署默认（0004，D43） |
| created_at | timestamptz | 非空 |  |

`remote_url`、`default_branch`、`export_rule_version` 三列是迁移文件比早一版的 6.9 多出的。

### git_map、git_commits、export_trees、bridge_jobs：git 桥

细节在第十二节，这里只列字段。

| 表 | 字段 | 说明 |
|---|---|---|
| git_map | 主键 `(repo_id, git_sha)`，`ref_id`、`seq`、`relation`；索引 `(ref_id, seq)` | git 提交号 → 变更集，永久保留，老链接能一直查（12.2，`GET /resolve`）。`relation`：1 一对一，2 被这个合并提交带进来的旁支提交，3 导出生成的，4 草稿预览提交（预留）。导出时被跳过的变更集（只改了配了保留策略、导出跳过的路径，12.11）不记行；要问「main@N 对应哪个 git 提交」，取 `seq <= N` 的最后一条关系 3 的行（D31） |
| git_commits | 主键 `(repo_id, git_sha)`，`tree_sha`、`parents`（bytea[]）、作者和提交者的名字、邮箱、时间、时区（分钟）、`message`（原始字节）、`extra_headers`（gpgsig、mergetag 等原样） | 导入的旧提交的原始元数据，逐字节保存，任何一个旧提交都能原样重建出同一个提交号（12.2） |
| export_trees | 主键 `(repo_id, dir_id)`，`tree_sha1`、`entries` | 导出器状态（12.4）：截至 `repos.last_exported_seq` 每个目录的 git 树哈希，只重算改了的路径上的目录；仓的前缀目录就是根树。有它，导出器换个实例也能接着导，不用克隆 |
| bridge_jobs | 主键 `job_id`（`j_` + ULID），`kind`（1 导入，2 导出）、`repo_id`、`state`（1 排队，2 进行中，3 成功，4 失败）、`params`、`progress`、`result`、`error_code`、`error`、`created_by`、`key_id`、几个时间列；索引 `(state, created_at)` | `POST /imports`、`POST /exports` 背后的后台任务。导入进度要在进程重启、临时盘清空后还能接着跑，所以记在库里（D22）。导入的 `result` 里要有「树哈希对不上的数」，必须是 0 |

### snapshots、leases

| 表 | 字段 | 说明 |
|---|---|---|
| snapshots | `snapshot_id` 主键、`ref_id`、`seq`、`prefix`、`exclude_hash`（排除了哪些目录的指纹）、`max_level`、`object_key`、`size`、`file_count`、`manifest_sha256`、`created_at`；索引 `(ref_id, prefix, exclude_hash, max_level, seq DESC)` | 快照包登记（8.5）；派生数据，丢了能重做。v0.1 不建（D25） |
| leases | `name` 主键（任务名，如 `webhook:<hook_id>`、`bridge:<job_id>`、`gc:idempotency`、`retention-prune`、以后的 `green-advance`）、`holder`（实例号）、`until`、`version` | 多个 humd 实例时，后台任务谁拿到租约谁跑；租约到期没续就换人 |

## 6.9 建表语句草稿（migrations/0001）

下面是终态设计的建表草稿，也是周六上午定表结构的起点；索引和字段的意思见上面各表。注释用英文（代码块里中文对不齐）。

**v0.1 实际建表以 `migrations/0001_init.sql` 为准。** 那份文件已经按 `docs/DECISIONS.md` 的建议起草好，每一列都带了 `COMMENT ON` 说明。和下面这份草稿的差别：

| 差别 | 迁移文件里怎么做 | 依据 |
|---|---|---|
| v0.1 不建的表 | `pointers`、`approvals`、`attestations`、`acl_rules`、`snapshots`、`read_audit_hourly`（读操作按小时汇总，13.6）都不在 0001 里。0005 增加 `pointers` 和 `attestations`，只有两张表都为空时才允许回退 | D25、D44 |
| `webhook_deliveries` | 不建，投递进度并进 `webhooks` | D19 |
| 多出的表 | `git_map`、`git_commits`、`export_trees`（第十二节）写全了；另加 `bridge_jobs`（导入导出任务） | D22 |
| 多出的列 | `changesets.author_name/author_email`、`access_keys.author_name/author_email`（D8）；`drafts.merged_unchanged`（D29）；`audit_log.on_behalf_of/error_code/idem_key`（D18）；`outbox.schema/paths/actor`（D19）；`access_keys.revoked_by`；`repos.remote_url/default_branch/export_rule_version`（D22、12.4） | 见各条 |
| 钥匙 | `secret_hash` 改名 `secret_sha256` 并加唯一索引；`grants`、`can_merge`、`can_act_for` 换成 `paths text[]` + `ops text[]`；钥匙号前缀 `k_` | D4、D6 |
| 预先插好的行 | 空的 main 线（ref_id 1）、根目录 `/`、操作记录链头（id 0、32 个零字节） | 6.3、6.4、6.7 |

下面的草稿已经按迁移文件改过列名和类型；两边再有出入时，以迁移文件为准。为以后留的列（叠草稿合进父草稿、分叉、保密级别、密钥扫描、彻底删除）在迁移文件里照样建了，标「reserved」，v0.1 代码不读。

```sql
-- +goose Up
CREATE TABLE refs (
  ref_id        smallint PRIMARY KEY,
  name          text     NOT NULL UNIQUE,
  kind          smallint NOT NULL,              -- 1 main, 2 release, 3 legacy
  fork_ref_id   smallint,
  fork_seq      bigint,
  head_seq      bigint   NOT NULL DEFAULT 0,
  head_hash     bytea    NOT NULL,              -- 32 zero bytes when empty
  version       bigint   NOT NULL DEFAULT 0,    -- CAS counter
  frozen        boolean  NOT NULL DEFAULT false,
  frozen_reason text,
  created_at    timestamptz NOT NULL DEFAULT now()
);

-- pointers: not created in v0.1 (migrations/0001_init.sql); see DECISIONS D3, D25
CREATE TABLE pointers (
  name      text PRIMARY KEY,                   -- 'main-green', 'tag/v0.1'
  kind      smallint NOT NULL,                  -- 1 green (forward only), 2 tag (immutable)
  ref_id    smallint NOT NULL,
  seq       bigint   NOT NULL,
  version   bigint   NOT NULL DEFAULT 0,
  moved_by  text     NOT NULL,
  reason    jsonb,
  moved_at  timestamptz NOT NULL
);
CREATE INDEX pointers_target ON pointers (ref_id, seq);

CREATE TABLE changesets (
  ref_id            smallint NOT NULL,
  seq               bigint   NOT NULL,
  hash              bytea    NOT NULL UNIQUE,
  parent_hash       bytea    NOT NULL,
  kind              smallint NOT NULL,          -- 1 normal 2 revert 3 import 4 cherry-pick 5 purge
  message           text     NOT NULL,
  author            text     NOT NULL,
  author_name       text     NOT NULL,          -- display name snapshot for git export (DECISIONS D8)
  author_email      text     NOT NULL,          -- email snapshot for git export (DECISIONS D8)
  on_behalf_of      text,
  actor_kind        smallint NOT NULL,          -- 1 human 2 agent 3 service 4 import
  key_id            text,
  agent_session     text,
  agent_runtime     text,
  agent_model       text,
  ticket            text,
  labels            jsonb,
  draft_id          text,
  draft_rev         int,
  auto_merged_files int      NOT NULL DEFAULT 0,
  approvals         jsonb,
  file_count        int      NOT NULL,
  created_at        timestamptz NOT NULL,
  PRIMARY KEY (ref_id, seq)
);
CREATE INDEX cs_ticket  ON changesets (ticket) WHERE ticket IS NOT NULL;
CREATE INDEX cs_session ON changesets (agent_session) WHERE agent_session IS NOT NULL;

CREATE TABLE paths (
  path_id   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  path      text     NOT NULL,                  -- NFC, absolute, no trailing slash
  is_dir    boolean  NOT NULL,
  parent_id bigint,
  name      text     NOT NULL,
  name_fold text     NOT NULL,                  -- NFC(casefold(NFC(name)))
  depth     smallint NOT NULL,
  UNIQUE (path, is_dir)
);
CREATE INDEX paths_parent ON paths (parent_id);
CREATE INDEX paths_prefix ON paths (path text_pattern_ops);

CREATE TABLE changeset_files (
  ref_id       smallint NOT NULL,
  seq          bigint   NOT NULL,
  path_id      bigint   NOT NULL,
  op           smallint NOT NULL,               -- 1 add 2 modify 3 delete 4 mode
  old_blob     bytea,
  new_blob     bytea,
  old_mode     smallint,
  new_mode     smallint,                        -- 1 normal 2 exec 3 symlink 4 gitlink
  merge_kind   smallint NOT NULL DEFAULT 0,     -- 0 as-is 1 diff3 2 append 3 json 4 ast
  renamed_from bigint,
  PRIMARY KEY (ref_id, seq, path_id)
);
CREATE INDEX cf_path_hist ON changeset_files (path_id, ref_id, seq DESC);

CREATE TABLE path_versions (
  ref_id    smallint NOT NULL,
  path_id   bigint   NOT NULL,
  from_seq  bigint   NOT NULL,
  to_seq    bigint,                             -- NULL = still live
  parent_id bigint   NOT NULL,
  name_fold text     NOT NULL,
  blob      bytea    NOT NULL,
  mode      smallint NOT NULL,
  size      bigint   NOT NULL,
  PRIMARY KEY (ref_id, path_id, from_seq)
);
CREATE INDEX pv_head_dir ON path_versions (ref_id, parent_id) WHERE to_seq IS NULL;
CREATE INDEX pv_dir_hist ON path_versions (ref_id, parent_id, from_seq);
CREATE UNIQUE INDEX pv_live_name ON path_versions (ref_id, parent_id, name_fold) WHERE to_seq IS NULL;
-- "is this blob still used by any version?"; needed by retention reclaim (v0.2) and GC (v0.3).
-- Created now because building it later on a large table is slow; cost to be checked in the load test.
CREATE INDEX pv_blob ON path_versions (blob);

CREATE TABLE dir_versions (
  ref_id        smallint NOT NULL,
  dir_id        bigint   NOT NULL,
  from_seq      bigint   NOT NULL,
  to_seq        bigint,
  parent_id     bigint   NOT NULL,
  name_fold     text     NOT NULL,
  live_children int      NOT NULL,
  PRIMARY KEY (ref_id, dir_id, from_seq)
);
CREATE INDEX dv_head_dir ON dir_versions (ref_id, parent_id) WHERE to_seq IS NULL;
CREATE INDEX dv_dir_hist ON dir_versions (ref_id, parent_id, from_seq);
CREATE UNIQUE INDEX dv_live_name ON dir_versions (ref_id, parent_id, name_fold) WHERE to_seq IS NULL;

CREATE TABLE blobs (
  sha256      bytea    NOT NULL,
  level       smallint NOT NULL,                -- 0 public 1 internal 2 restricted
  size        bigint   NOT NULL,
  stored_size bigint   NOT NULL,
  compression smallint NOT NULL,                -- 0 none 1 zstd
  git_sha1    bytea    NOT NULL,
  is_text     boolean  NOT NULL,
  line_count  int,
  scan_state  smallint NOT NULL DEFAULT 0,
  purged_at   timestamptz,
  reclaim_after timestamptz,                    -- set by the retention prune job (v0.2)
  reclaimed_at  timestamptz,                    -- object deleted because of retention, not purge
  created_at  timestamptz NOT NULL,
  PRIMARY KEY (sha256, level)
);
CREATE INDEX blobs_reclaim ON blobs (reclaim_after)
  WHERE reclaim_after IS NOT NULL AND reclaimed_at IS NULL;

CREATE TABLE uploads (
  upload_id    text PRIMARY KEY,
  draft_id     text     NOT NULL,
  key_id       text     NOT NULL,
  sha256       bytea    NOT NULL,
  size         bigint   NOT NULL,
  state        smallint NOT NULL,               -- 1 receiving 2 received 3 verified 4 attached 5 void
  staging_key  text     NOT NULL,
  multipart_id text,
  git_sha1     bytea,
  is_text      boolean,
  compression  smallint,
  stored_size  bigint,
  created_at   timestamptz NOT NULL,
  expires_at   timestamptz NOT NULL
);
CREATE INDEX uploads_draft ON uploads (draft_id, sha256);
CREATE INDEX uploads_gc    ON uploads (state, expires_at);

CREATE TABLE drafts (
  draft_id         text PRIMARY KEY,
  ref_id           smallint NOT NULL,
  base_seq         bigint   NOT NULL,
  base_from        smallint NOT NULL,           -- 1 main head 2 green 3 explicit
  stacked_on       text,
  stacked_on_rev   int,
  target_kind      smallint NOT NULL DEFAULT 1, -- 1 into ref, 2 into parent draft
  forked_from      text,
  forked_from_rev  int,
  rev              int      NOT NULL DEFAULT 0,
  state            smallint NOT NULL,           -- see 7.1
  review_requested boolean  NOT NULL DEFAULT false,
  title            text,
  owner            text     NOT NULL,
  key_id           text     NOT NULL,
  agent_session    text,
  agent_runtime    text,
  agent_model      text,
  ticket           text,
  kind             smallint NOT NULL DEFAULT 1, -- 1 normal 2 direct-commit temp
  last_active_at   timestamptz NOT NULL,
  expires_at       timestamptz NOT NULL,
  merged_seq       bigint,
  merged_unchanged boolean  NOT NULL DEFAULT false, -- merged without a changeset (7.14, DECISIONS D29)
  closed_at        timestamptz,
  created_at       timestamptz NOT NULL,
  updated_at       timestamptz NOT NULL
);
CREATE INDEX drafts_stacked ON drafts (stacked_on) WHERE stacked_on IS NOT NULL;
CREATE INDEX drafts_expiry  ON drafts (state, expires_at);
CREATE INDEX drafts_session ON drafts (agent_session);
CREATE INDEX drafts_owner   ON drafts (owner, state);

CREATE TABLE draft_scopes (
  draft_id text NOT NULL,
  prefix   text NOT NULL,                       -- ends with '/' for a directory
  PRIMARY KEY (draft_id, prefix)
);
CREATE INDEX draft_scopes_prefix ON draft_scopes (prefix text_pattern_ops);

CREATE TABLE draft_files (
  draft_id  text   NOT NULL,
  path_id   bigint NOT NULL,
  base_blob bytea,
  base_mode smallint,
  new_blob  bytea,                              -- NULL = delete
  new_mode  smallint,
  rev       int    NOT NULL,
  PRIMARY KEY (draft_id, path_id)
);
CREATE INDEX df_path ON draft_files (path_id);

CREATE TABLE draft_revisions (
  draft_id      text     NOT NULL,
  rev           int      NOT NULL,
  kind          smallint NOT NULL,              -- 1 changes 2 rebase 3 resolve 4 fold 5 follow-stack 6 fork
  author        text     NOT NULL,
  key_id        text,
  agent_session text,
  base_seq      bigint   NOT NULL,
  message       text,
  idem_key      text,
  created_at    timestamptz NOT NULL,
  PRIMARY KEY (draft_id, rev)
);

CREATE TABLE draft_file_revs (
  draft_id  text   NOT NULL,
  rev       int    NOT NULL,
  path_id   bigint NOT NULL,
  base_blob bytea,
  base_mode smallint,
  new_blob  bytea,
  new_mode  smallint,
  PRIMARY KEY (draft_id, path_id, rev)
);

CREATE TABLE draft_conflicts (
  draft_id    text     NOT NULL,
  path_id     bigint   NOT NULL,
  rev         int      NOT NULL,
  kind        smallint NOT NULL,
  against     text     NOT NULL,                -- 'main@1042' or 'draft/d_x@r5'
  base_blob   bytea,
  target_blob bytea,
  draft_blob  bytea,
  detail      jsonb,
  created_at  timestamptz NOT NULL,
  PRIMARY KEY (draft_id, path_id)
);

-- approvals, attestations: not created in v0.1; see DECISIONS D25
CREATE TABLE approvals (
  approval_id   text PRIMARY KEY,
  draft_id      text     NOT NULL,
  rev           int      NOT NULL,
  reviewer      text     NOT NULL,
  key_id        text     NOT NULL,
  reviewer_kind smallint NOT NULL,              -- 1 human 2 agent
  decision      smallint NOT NULL,              -- 1 approve 2 request changes
  files         jsonb    NOT NULL,              -- {path: "sha256:..."}
  comment       text,
  created_at    timestamptz NOT NULL
);
CREATE INDEX approvals_draft ON approvals (draft_id);

CREATE TABLE attestations (
  attestation_id text PRIMARY KEY,
  subject_kind   smallint NOT NULL,             -- 1 draft rev 2 ref version 3 merge result
  draft_id       text,
  draft_rev      int,
  ref_id         smallint NOT NULL,
  base_seq       bigint   NOT NULL,
  check_name     text     NOT NULL,
  watch_prefixes text[]   NOT NULL,
  status         smallint NOT NULL,             -- 1 pass 2 fail 3 error 4 skipped
  view_hash      bytea,
  reporter       text     NOT NULL,
  key_id         text     NOT NULL,
  self_reported  boolean  NOT NULL,
  url            text,
  summary        text,
  created_at     timestamptz NOT NULL
);
CREATE INDEX att_draft ON attestations (draft_id, draft_rev);
CREATE INDEX att_ref   ON attestations (check_name, ref_id, base_seq) WHERE subject_kind = 2;

CREATE TABLE access_keys (
  key_id         text PRIMARY KEY,              -- 'k_' + ULID (DECISIONS D4)
  secret_sha256  bytea    NOT NULL UNIQUE,      -- sha256 of the full plaintext 'hum_' + 43 base64url chars
  name           text,
  principal      text     NOT NULL,
  author_name    text     NOT NULL,             -- DECISIONS D8
  author_email   text     NOT NULL,
  kind           smallint NOT NULL,             -- 1 user 2 service 3 session 4 build (read-only)
  paths          text[]   NOT NULL,             -- {'/hum/docs/'}; '/' = everything (DECISIONS D6)
  ops            text[]   NOT NULL,             -- read write merge admin issue; review attest act_for reserved
  max_level      smallint NOT NULL DEFAULT 1,
  parent_key_id  text,
  issued_by      text     NOT NULL,
  agent_session  text,
  agent_runtime  text,
  agent_model    text,
  ticket         text,
  labels         jsonb,
  expires_at     timestamptz,
  revoked_at     timestamptz,
  revoked_by     text,
  revoked_reason text,
  last_used_at   timestamptz,
  created_at     timestamptz NOT NULL
);
CREATE INDEX keys_principal ON access_keys (principal);
CREATE INDEX keys_parent    ON access_keys (parent_key_id);
CREATE INDEX keys_session   ON access_keys (agent_session);
CREATE INDEX keys_expiry    ON access_keys (expires_at) WHERE revoked_at IS NULL;

CREATE TABLE idempotency_keys (
  scope_hash     bytea PRIMARY KEY,             -- sha256(principal \n method \n route \n key)
  principal      text     NOT NULL,
  method         text     NOT NULL,
  route          text     NOT NULL,
  idem_key       text     NOT NULL,
  request_sha256 bytea    NOT NULL,
  state          smallint NOT NULL,             -- 1 in progress 2 done
  locked_until   timestamptz,
  status_code    smallint,
  response       bytea,                         -- body bytes as sent; jsonb in 0001, bytea since 0002 (D37)
  created_at     timestamptz NOT NULL
);
CREATE INDEX idem_gc ON idempotency_keys (created_at);

CREATE TABLE audit_log (
  id            bigint PRIMARY KEY,
  at            timestamptz NOT NULL,
  principal     text     NOT NULL,
  key_id        text,
  on_behalf_of  text,                           -- DECISIONS D18
  agent_session text,
  action        text     NOT NULL,
  target        text     NOT NULL,
  result        smallint NOT NULL,              -- 1 ok 2 denied/failed 3 unchanged (7.14)
  error_code    text,                           -- error code when result = 2
  idem_key      text,
  detail        jsonb,
  prev_hash     bytea    NOT NULL,
  hash          bytea    NOT NULL
);
CREATE TABLE audit_chain_head (
  one  boolean PRIMARY KEY DEFAULT true CHECK (one),
  id   bigint NOT NULL,
  hash bytea  NOT NULL
);

CREATE TABLE outbox (
  event_id   bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  type       text   NOT NULL,
  schema     smallint NOT NULL DEFAULT 1,       -- payload format version
  ref_id     smallint,
  seq        bigint,
  draft_id   text,
  prefixes   text[] NOT NULL DEFAULT '{}',
  paths      text[],                            -- all touched paths, for permission filtering
  actor      jsonb  NOT NULL,                   -- provenance from the key
  payload    jsonb  NOT NULL,
  created_at timestamptz NOT NULL
);
CREATE INDEX outbox_gc ON outbox (created_at);
-- webhooks carries its own delivery cursor; no webhook_deliveries table (DECISIONS D19)
CREATE TABLE webhooks (
  hook_id         text PRIMARY KEY,
  key_id          text    NOT NULL,             -- events are filtered by this key's paths
  url             text    NOT NULL,
  types           text[]  NOT NULL DEFAULT '{}',-- empty = all types
  prefixes        text[]  NOT NULL DEFAULT '{}',-- empty = all the key can read
  secret_enc      bytea   NOT NULL,             -- encrypted with HUM_MASTER_KEY
  owner           text    NOT NULL,
  state           smallint NOT NULL DEFAULT 1,  -- 1 active 2 retrying 3 paused
  cursor          bigint  NOT NULL,             -- last event_id acknowledged with 2xx
  attempts        int     NOT NULL DEFAULT 0,
  next_attempt_at timestamptz,
  last_status     int,
  last_error      text,
  created_at      timestamptz NOT NULL
);

CREATE TABLE merge_rules (
  repo_id          smallint NOT NULL,
  ord              int      NOT NULL,
  pattern          text     NOT NULL,
  strategy         smallint NOT NULL,           -- 1 diff3 2 append 3 regenerate 4 json 5 ast 6 none
  options          jsonb,
  allow_auto_merge boolean  NOT NULL DEFAULT true,
  source_seq       bigint   NOT NULL,
  PRIMARY KEY (repo_id, ord)
);

-- retention: keep only recent versions of some paths (6.13)
CREATE TABLE retention_rule_sets (
  repo_id    smallint NOT NULL,
  source_seq bigint   NOT NULL,                 -- main seq whose .hum/merge.yaml produced this set
  rule_count int      NOT NULL,                 -- 0 = retention section removed from that seq on
  created_at timestamptz NOT NULL,
  PRIMARY KEY (repo_id, source_seq)
);
CREATE TABLE retention_rules (
  repo_id       smallint NOT NULL,
  source_seq    bigint   NOT NULL,              -- old sets are kept: export and prune ask "rules at seq N"
  ord           int      NOT NULL,              -- first match wins
  pattern       text     NOT NULL,              -- relative to repo root, supports * and **
  keep_versions int,                            -- NULL = no limit by count
  keep_days     int,                            -- NULL = no limit by age; at least one is set
  export_mode   smallint NOT NULL DEFAULT 1,    -- 1 skip in git export (only value for now)
  PRIMARY KEY (repo_id, source_seq, ord),
  CHECK (keep_versions IS NOT NULL OR keep_days IS NOT NULL),
  CHECK (keep_versions IS NULL OR keep_versions >= 1),
  CHECK (keep_days IS NULL OR keep_days >= 1)
);
CREATE TABLE pruned_ranges (
  ref_id          smallint NOT NULL,
  path_id         bigint   NOT NULL,
  from_seq        bigint   NOT NULL,
  to_seq          bigint   NOT NULL,            -- exclusive; the file existed during the whole range
  parent_id       bigint   NOT NULL,            -- for listing old versions of a directory
  name_fold       text     NOT NULL,
  change_count    int      NOT NULL,            -- how many versions were dropped (the "K changes")
  first_at        timestamptz NOT NULL,         -- time of the changeset at from_seq
  last_at         timestamptz NOT NULL,         -- time of the last dropped version
  reclaimed_bytes bigint   NOT NULL DEFAULT 0,  -- size of the dropped versions (before dedup)
  rule_set_seq    bigint   NOT NULL,            -- retention_rule_sets.source_seq that allowed it
  pruned_at       timestamptz NOT NULL,
  PRIMARY KEY (ref_id, path_id, from_seq)
);
CREATE INDEX pr_dir ON pruned_ranges (ref_id, parent_id, from_seq);
CREATE TABLE retention_progress (
  repo_id       smallint PRIMARY KEY,
  last_seq      bigint NOT NULL DEFAULT 0,      -- changesets up to here already looked at
  last_sweep_at timestamptz                     -- last full sweep for keep_days rules
);

CREATE TABLE repos (
  repo_id           smallint PRIMARY KEY,
  prefix            text     NOT NULL UNIQUE,
  name              text     NOT NULL UNIQUE,
  mode              smallint NOT NULL,          -- 1 normal 2 follow (migration) 3 frozen
  remote_url        text,                       -- source of the last import (12.2)
  default_branch    text,
  export_remote     text,
  export_rule_version smallint,                 -- frozen at the first export (12.4)
  legacy_ref_id     smallint,
  cutover_seq       bigint,
  last_exported_seq bigint,
  last_exported_sha bytea,
  created_at        timestamptz NOT NULL
);

CREATE TABLE leases (
  name    text PRIMARY KEY,
  holder  text   NOT NULL,
  until   timestamptz NOT NULL,
  version bigint NOT NULL DEFAULT 0
);
-- git_map, git_commits, export_trees, bridge_jobs: in migrations/0001_init.sql (section 12, 6.8)
-- snapshots, acl_rules: later migrations (8.5, 13)
-- seed rows: main (ref_id 1, empty), root path '/', audit chain head (id 0, 32 zero bytes)
-- v0.1 note: pruned_ranges and retention_progress stay empty until the prune job ships in v0.2
```

## 6.10 常用查询

写成 SQL 是为了说清楚「走哪个索引、查几次」；Go 里用 sqlc 照着生成。`$N` 都是参数。

| 要做的事 | 怎么查 | 走哪个索引、代价 |
|---|---|---|
| 读 main@N 的一个文件 | 见下面 Q1：`from_seq <= N` 倒序取一行，再看 `to_seq` 是不是大于 N | 主键倒序扫，只读一行。早一版只写了「from_seq ≤ N 且 to_seq 为空或大于 N」，没写排序和只取一行，评审时有意见指出会多扫，改成了现在这样 |
| 一次读一批文件 | Q1 的批量版：`path_id = ANY($ids)` 加 `DISTINCT ON (path_id)` | 一次查询拿一批 |
| 列 main 最新版的一个目录 | Q2：文件从 `path_versions`、子目录从 `dir_versions`，都用「当前有效」那个部分索引，两组结果合起来按名字排序 | 两次索引查询，和目录大小成正比 |
| 列 main@N 的一个目录 | Q3：`pv_dir_hist` 取 `from_seq <= N` 的行，再筛 `to_seq` | 要扫这个目录历史上所有行。热门大目录的很老版本会慢，这是 6.11 里接受的代价 |
| 一个文件最近 50 次改动 | Q4 | `cf_path_hist` |
| 某版本区间里谁碰过这些路径 | Q5：合入重试、草稿同步都用它 | `cf_path_hist`，按路径逐个点查 |
| 读草稿视图里的一个文件 | 先查 `draft_files`；没有就看 `stacked_on`，有就递归去那个草稿查；都没有就按 Q1 读 `main@base_seq` | 叠了几层就多几次点查（叠的层数有上限，见 7.6） |
| 读草稿第 r 个修订 | Q6：每个路径取 `rev <= r` 的最后一行 | `draft_file_revs` 主键 |
| 某路径上活跃的草稿（活跃改动提示） | Q7：两路，一路查「改过这些文件的」，一路查「声明的范围盖住这些路径、或在我的范围里面的」 | `df_path` 和 `draft_scopes_prefix` |
| 发布线上读一个文件 | 先在发布线上按 Q1 查（发布线只存分出以后的改动）；没有、也没被删过，再去父线按 Q1 查 `fork_seq` 那一刻 | 两次点查，都走索引。评审时有意见说「叠加查询让索引失效」，说过头了。列目录是两组结果合并（以后做） |

```
-- Q1: one file at main@N
SELECT blob, mode, size, to_seq
  FROM path_versions
 WHERE ref_id = $main AND path_id = $p AND from_seq <= $N
 ORDER BY from_seq DESC
 LIMIT 1;
-- exists iff a row came back AND (to_seq IS NULL OR to_seq > $N)

-- Q1 batch
SELECT DISTINCT ON (path_id) path_id, blob, mode, size, to_seq
  FROM path_versions
 WHERE ref_id = $main AND path_id = ANY($ids) AND from_seq <= $N
 ORDER BY path_id, from_seq DESC;

-- Q2: list a directory at main head (files, then subdirectories)
SELECT p.name, v.blob, v.mode, v.size
  FROM path_versions v JOIN paths p USING (path_id)
 WHERE v.ref_id = $main AND v.parent_id = $dir AND v.to_seq IS NULL;
SELECT p.name
  FROM dir_versions d JOIN paths p ON p.path_id = d.dir_id
 WHERE d.ref_id = $main AND d.parent_id = $dir AND d.to_seq IS NULL;

-- Q3: list a directory at main@N
SELECT p.name, v.blob, v.mode, v.size
  FROM path_versions v JOIN paths p USING (path_id)
 WHERE v.ref_id = $main AND v.parent_id = $dir
   AND v.from_seq <= $N AND (v.to_seq IS NULL OR v.to_seq > $N);

-- Q4: last 50 changes of a file
SELECT f.seq, f.op, f.old_blob, f.new_blob, c.author, c.agent_session, c.ticket, c.created_at
  FROM changeset_files f JOIN changesets c USING (ref_id, seq)
 WHERE f.path_id = $p AND f.ref_id = $main
 ORDER BY f.seq DESC
 LIMIT 50;

-- Q5: did anything in (h, h2] touch these paths?
SELECT DISTINCT path_id
  FROM changeset_files
 WHERE ref_id = $main AND seq > $h AND seq <= $h2 AND path_id = ANY($paths);

-- Q6: draft d at revision r
SELECT DISTINCT ON (path_id) path_id, base_blob, new_blob, new_mode
  FROM draft_file_revs
 WHERE draft_id = $d AND rev <= $r
 ORDER BY path_id, rev DESC;

-- Q7a: active drafts that modified these files
SELECT f.path_id, d.draft_id, d.title, d.owner, d.agent_session, d.ticket, d.last_active_at
  FROM draft_files f JOIN drafts d USING (draft_id)
 WHERE f.path_id = ANY($paths)
   AND d.state IN (1, 2, 3, 4)
   AND d.draft_id <> $me
   AND d.last_active_at > now() - $hint_ttl;

-- Q7b: active drafts whose declared scope covers or lies under what I asked for
--   $ancestors = every ancestor prefix of every asked path, e.g. '/hum/', '/hum/internal/', ...
--   $asked     = one asked prefix; escape % and _ before LIKE
SELECT s.prefix, d.draft_id, d.title, d.owner, d.agent_session, d.ticket, d.last_active_at
  FROM draft_scopes s JOIN drafts d USING (draft_id)
 WHERE (s.prefix = ANY($ancestors) OR s.prefix LIKE $asked || '%')
   AND d.state IN (1, 2, 3, 4)
   AND d.draft_id <> $me
   AND d.last_active_at > now() - $hint_ttl;
```

## 6.11 为什么用区间表，不用 git 那种目录树

### git 的做法

每次提交都要把改动路径上的每一层目录对象重写一遍。目录下平铺的东西越多，每次重写的清单越大。举个例子：一个知识库仓的某个目录下平铺着几千个需求目录，任何一个需求里改一个文件，这份几千项的清单就整份重写一次；提交一多，光是这些目录对象就能在历史里攒到几个 GiB。

### 区间表的做法

只记「哪个文件变了」：改一个文件就是关一个旧区间、开一个新区间，写入量只和改了几个文件有关，和目录多大无关。按路径查历史天然快（一个索引）。

| 代价和取舍 | 说明 |
|---|---|
| 代价 1 | 没有现成的「整个版本的哈希」。导出 git 时由导出器按目录算（`export_trees` 记每个目录上次算好的树哈希，只重算改了的那几条路径）。 |
| 代价 2 | 列很老版本的大目录要扫这个目录历史上的所有区间，比读一个目录对象慢。 |
| 为什么能接受 | 读老版本的整个目录很少见（回滚、二分查错用快照包）；整版哈希导出时本来就要算。真慢了再加「目录检查点」：每隔一段版本给大目录存一份清单，读老版本从最近的检查点往后补（以后）。 |
| 目录改名 | 改名一个有 2,000 个文件的目录，是 2,000 个区间关掉、2,000 个新开，共 4,000 行，一个事务的事；git 里也是 2,000 个文件变了。评审时有意见担心「目录改名写放大」，不算问题。 |

## 6.12 增长和分区

| 表 | 增长（按写入很密的部署估算） | 什么时候分、怎么分 |
|---|---|---|
| changeset_files、path_versions | 每年各约「每天合入次数 × 平均每次改的文件数 × 365」行；每天上万次合入、每次改几个文件，一年就是几千万行 | 单表 5 亿行以内不分区。超过后 `path_versions` 按 path_id 哈希分区（查询都带 path_id 或 parent_id，哈希分区后单文件查询只碰一个分区），`changeset_files` 按 seq 范围分区 |
| 导入的旧历史 | 旧提交数 × 平均每次改的文件数，通常远小于主线一年的增长 | 可以忽略 |
| audit_log | 和写请求数同量级 | 按月分区（v0.1 先不分）。分区不影响哈希链，链按 id 走 |
| 读操作的记录 | 读请求通常比写请求多得多，峰值时每条都进 PG，很快就是最大的表 | 不进 PG：明细按小时写成压缩文件放对象存储，PG 只存按小时的汇总（第十三节） |
| 配了「只保留最近几版」的路径 | 变更集、`changeset_files`、操作记录照常每次写一行，不少；`path_versions` 只剩每个路径最近几版加上 `pruned_ranges` 里一两行 | 变更日志的量和不配策略一样；省的是区间表的历史行和对象存储里的旧内容（6.13）。变更日志本身要不要也压，见 6.13 末尾「没选的做法」。内容没变的写入本来就不出版本（7.14） |
| outbox、idempotency_keys、uploads | 和写请求数同量级，但有保留期 | 每天删过期的行；量大了按天分区、整个分区删 |
| refs 那一行 | 每次合入改一次，PG 会留下旧行版本，等回收（vacuum：PG 清理旧行版本的后台动作） | 不是量的问题，是「回收被卡」的问题：同一个库里任何一条长事务都会让这一行的旧版本清不掉，越积越慢。所以 hum 的库建议单独一个实例；和别人共用时，所有账号都要设空闲事务超时（`idle_in_transaction_session_timeout`），并监控回收落后量（7.11、第十六节） |

## 6.13 保留策略：只保留最近几版

这是 hum 的一项通用能力：给某些路径配「只保留最近几版」，更早版本的内容由后台作业回收，只留一条「这里有过几次改动」的记录。它适合的是**别处已有原件、随时能重新生成、旧版本没人看、但又必须以文件形式给 agent 读**的副本。这一节写它的配置、数据模型、回收作业和对别处的影响。**都是建议**，周六上午定表结构时一起过。

起因是多写入方的知识库仓：这类仓里大部分提交是后台程序写的，其中不少是别处已有原件的副本，旧版本留着只花钱。第 15.11 节建议接入方先把后台写的数据分三类：别处有原件的副本（外部文档的快照、从别的系统同步来的负责人和范围、由配置生成的说明文件）放进接入方自己的数据库，只有必须以文件给 agent 读的才放 hum、配「只保留最近 1 版」；讨论摘要、时间线、会议纪要本身就是知识，留在 hum、完整保留历史；登记记录（比如材料登记）放进接入方自己的数据库（建议，待接入方确认，见 docs/DECISIONS.md 的 D34）。照这个分法，保留策略在一个接入方那里只管第一类里必须是文件的那部分；它主要是给所有部署的通用能力。

### 什么内容适合配

别处有原件、能重新生成的文件副本：从文档平台抓下来的快照、从配置表生成的说明文件、同步过来的负责人名单。旧版本留着只花钱，要看历史去原件那边看。

### 什么内容不该配

历史本身就是内容的：讨论摘要、时间线、会议纪要、人写的文档、评审签字版，这些完整保留。要按字段查询的登记记录，本质是一张表，放数据库比放文件合适，hum 不替它做查询。

### 为什么不改写历史

git 的做法是改写历史，提交号全变、所有副本重做。hum 不改变更日志：变更集和每个文件的改前改后哈希都留着，哈希链照样能核；回收的只是内容和区间表里的旧行。

### 配置写在哪：和合并方式放在同一个文件

写在每个仓顶层的 `.hum/merge.yaml`，和按路径的合并方式（`rules:`，7.5）并列一段 `retention:`。两段各自从上往下、第一条匹配的生效，互不影响：一个路径可以同时是「只追加」合并、「只保留最近几版」保存。没匹配上的路径一律全部保留（默认）。（建议）

```yaml
# /kb/.hum/merge.yaml   (example knowledge-base repo; paths are made up)
rules:
  - paths: ["**/timeline.md", "**/chat-digest.md"]
    strategy: append            # bots only add lines at the end
  - paths: ["**/*"]
    strategy: text

retention:
  - paths: ["topics/*/state/**"]
    keep_versions: 20           # keep the latest 20 versions of each file
    keep_days: 7                # and every version replaced in the last 7 days
  - paths: ["topics/*/owners.json"]
    keep_versions: 5
  # export: skip               # the default and, for now, the only choice (see 12.11)
  # not listed = keep every version
```

| 字段 | 意思 | 说明 |
|---|---|---|
| paths | 相对仓根的路径模式，支持 `*`、`**` | 和合并方式同一套写法 |
| keep_versions | 每个文件保留最近几版（当前那一版算在里面） | 至少 1；不给默认值。和 `keep_days` 至少写一个，只写一个时另一个就是「不按它限」（见 D27） |
| keep_days | 最近几天里被替换掉的版本都保留 | 至少 1。两个都写时取宽的那个：满足任一条就保留 |
| export | 导出到 git 时怎么处理 | 现在只有 `skip`（不导出）一种，也是默认，理由见 12.11 和 D28；字段先留着 |

- **合入时校验**：写错了（两个都没写、数字小于 1、模式写不对）这次合入直接拒，回 400 `INVALID_ARGUMENT`，`details` 指到哪一行。
- **改它要人批**：把保留调少、或者给新路径加策略，会让旧内容被回收、回不来，所以 `retention:` 段的改动按 `human_only`（只认人批）处理（第十四节）。v0.1 没有评审：合入时比较草稿里和主线上 `retention:` 段编译后的结果，不一样就要求钥匙有 `admin` 操作，没有回 403 `OP_FORBIDDEN`（`need: admin`）；只改 `rules:` 那一段不受影响（见 D30）。（建议）
- **什么时候生效**：改了这个文件的那次合入，在同一个事务里把新规则编译进 `retention_rules`，并在 `retention_rule_sets` 记一行「从第几版起用这一套」。旧的规则集不删：导出和回收都要问「第 N 版时是哪套规则」，取 `source_seq <= N` 的最新一套（12.11 和下面的回收第 2 步）。
- **调宽了不会找回来**：把 `keep_versions` 从 5 改成 50，已经回收的内容回不来，只是之后少回收一些。

### 数据模型

| 东西 | 回收以后还在不在 | 为什么 |
|---|---|---|
| 变更集 `changesets` | 在，一行不少 | 哈希链要能从头核到尾；「谁在什么时候改过」也是审计要的 |
| 每个变更集改了哪些文件 `changeset_files` | 在，一行不少 | 里面只有路径号和改前改后的内容哈希，没有内容；变更集的哈希是拿这些行算的（6.3），删了就核不了链 |
| 区间表 `path_versions` | 被回收的那几版的行**删掉**，换成 `pruned_ranges` 里一行 | 区间行是「读某版某文件」要查的；留着指向一份已经删了的内容没有意义，还会拖慢列老版本目录 |
| 被回收的区间 `pruned_ranges` | 新增，一个路径通常一两行 | 记「这个文件在 [from_seq, to_seq) 之间一直存在、有过 K 次改动、内容已回收」；下一次回收接着上一段的尾巴，就把这一行的 `to_seq` 往后挪、K 加上去，不另起一行 |
| 内容 `blobs` 和对象存储 | 没有别的地方再用到的，过一段宽限期后删对象，`blobs` 那一行留着、填 `reclaimed_at` | 同一份内容可能被别的路径、别的草稿用着（按内容去重），所以不能直接删，要先核引用 |
| 操作记录 `audit_log` | 在。每次写入照常记一条；回收作业每个删了区间行的批次再记一条 `retention.prune` | 操作记录证明「谁做过什么」，和内容留不留无关；每次写入一行，量取决于配了策略的路径写得多勤 |

`pruned_ranges` 只收「文件一直存在」的连续一段：中间被删过再加回来，就分成两段，这样列老版本目录时能说准「那时这里有没有这个文件」。字段见 6.9 的建表语句。

### 回收作业怎么跑（v0.2）

humd 里的后台循环，拿租约 `retention-prune`（6.8 的 `leases`），多实例时只有一个在跑。**默认关**：部署配置 `HUM_RETENTION=on` 才跑（D42）。v0.1 已经能配规则，升级到 v0.2 不会在没人决定的情况下开始回收；部署方先看 `GET /admin/retention` 的待删量再打开。`HUM_RETENTION_MIN_AGE`、`HUM_RETENTION_GRACE` 覆盖最短保留期和宽限期的初值。宽限期不能短于 1 分钟，配得更短 humd 报错不启动：宽限期太短，刚删完区间行的内容可能在同一轮就被删掉，在路上的写入和读请求来不及。

每个事务的第一条语句续租并核对：`UPDATE leases SET until = 当前时间 + 租约时长, version = version + 1 WHERE name = 'retention-prune' AND holder = 本实例`，改到的不是 1 行就回滚、这一轮结束。作业里和当前时间比较的地方都用作业传进来的时间，不用数据库的 `now()`。一步一步：

1. **排队**。待处理队列 `retention_queue`（每个路径一行，带到期时间 `due_at`）记下「这个路径什么时候要再看一次」。两路往里排：① 增量：从 `retention_progress.last_seq` 往后读 `changeset_files`，改过、而且当时匹配某条保留策略的路径排进去，马上到期；② 规则集变了：把仓里匹配新规则集的文件路径分批全部排进去（一次最多 `RetentionSweepPaths` 个，游标记在 `retention_progress`），这样规则收紧后不再被写的路径也会被处理。全扫游标是 `path_id`（`retention_progress.sweep_after_id`），按主键顺序扫：全扫只要求每个路径覆盖一次；用路径文本时，排序规则不同会漏路径或重复扫，`COLLATE "C"` 又用不上索引（D42）。处理完一个路径后（第 3 步），因最短保留期或 `keep_days` 留下的版本，按其中最早到期的时间重新排队；因受保护版本留下的，一天后再看；都不是就删掉队列行。所以只配了 `keep_versions` 的路径、写了几版就不再写，旧版本也会到期回收。不再每天全扫。
2. **按路径定「留哪些」**。保留几版、几天，用主线头那一套规则；资格（下面倒数第二条）按每一版当时的规则集判。一个路径匹配几条规则时取 `Ord` 最小的那条（也就是文件里最靠上的那条）；结尾的 `**` 匹配一段或多段，不匹配零段。回收作业、`GET /retention`、git 导出（12.11）都用 `merge.RetentionMatcher` 判，三处对同一个路径判出同一条规则（#131，D42）。**主线头的规则集里这个路径已经没有规则了（规则删了或改窄了），整个路径都不回收**，删掉它的队列行。否则读这个路径在主线上的全部区间行。下面任一条满足就留：
   - 最新的那一行（不管还有没有效）；
   - 最近 `keep_versions` 行；
   - 被替换的时间（`to_seq` 那个变更集的合入时间）在最近 `keep_days` 天里；
   - 被替换不到一个最短保留期（部署配置 `HUM_RETENTION_MIN_AGE`，建议初值 24 小时）：给跟随器、事件订阅方、导出器留时间读到；
   - 盖住了一个「受保护的版本」：还开着的草稿当前的基线版本（叠草稿沿链取到底）、绿线和标签指的版本（绿线每个仓一条，只保护这个仓下的路径，D44）、还没过期的快照包的版本。草稿历史修订的基线不算；
   - 它那段版本里有任何一版，这个路径**没有**落在保留策略里（按当时的规则集判）：那几版是按普通文件导出到 git 的，以后重导要用到内容（12.11）；
   - 它所在的仓在暂停中（`repos.retention_hold_until` 晚于当前时间）：迁移的回退窗口（第十二节）和管理员手动暂停共用这一列。暂停中的仓整批不处理。

   其余的就是要回收的，按「首尾相接」并成一段一段。
3. **一批一个事务**（每批最多 500 个路径）：删掉这些区间行；在 `pruned_ranges` 新写一行，或者和紧挨着的左右两段接上；被删的行引用的内容哈希，在 `blobs` 里填 `reclaim_after = 当前时间 + 宽限期`（建议 7 天，和通用垃圾回收一样）；更新队列。这一批删了区间行（`Rows > 0`）才记一条操作记录 `retention.prune`（哪个仓、用的哪套规则、多少路径、多少行、这批区间清单的 sha256，不写路径），并写一条待发事件 `retention.pruned`（数量、版本范围、最多 200 个路径），各实例收到后丢掉这些路径旧版本的缓存；一行没删的批次两样都不写。作业没有钥匙，这两条的操作人都是系统身份 `app:humd`。

   和左右两段接上时各列这样取：`from_seq`、`first_at` 取最左一段的；`to_seq`、`last_at` 取最右一段的（`last_at` 是最近被回收的那一版的时间）；`change_count`、`reclaimed_bytes` 相加；`rule_set_seq` 取这一次的；`pruned_at` 留最早一段的，也就是这一段第一次回收的时间，之后再接上也不改。部署手册（#134，`deploy/retention.md`）按 `last_at` 筛最近回收的段，不按 `pruned_at`：一段被反复接长，`pruned_at` 一直是第一次的时间。
4. **删内容**（同一个作业的第二段，一批最多 1000 个）：**有任何仓在暂停，这一步整步跳过**（被回收的内容没有记是从哪个仓来的，挑不出暂停仓的那部分）。否则加行锁取 `reclaim_after` 已过、还没回收的内容，再核一次引用（按 sha256，不分保密级别）：`path_versions` 里还有没有行用它（走 `pv_blob` 索引，任何线、任何路径都算）；开着的草稿，以及 30 天恢复窗口内已放弃或已过期的草稿，它们的 `draft_files`、`draft_file_revs`、`draft_conflicts` 和还没过期的上传还有没有用它。已合入的草稿和过了恢复窗口的草稿不算：它们的行要留一年，算上的话几乎所有旧内容一年内都删不掉。都没有就在事务里删对象存储里对应级别下的对象，填 `reclaimed_at`；删失败的留到下一轮；还有引用就清掉 `reclaim_after`，不删。

几点说明：

- 中途挂了没关系：每批是一个事务。删对象在事务里、拿着 `blobs` 的行锁做：核完引用到删之间没有空档。删完了但事务没提交，下一轮再核、再删一次（删不存在的对象没事）。
- 写入方复用已有内容（按内容去重命中 `blobs` 里已有的一行）分两种情况（D42 Q11）：
  - **已打标记**（`reclaim_after` 或 `reclaimed_at` 不为空）：在写入事务里、提交引用之前，按 `(sha256, level)` 顺序一条语句加 `blobs` 行锁，锁下重读这一行，不直接复用（否则会指向已删或马上要删的对象）。第 4 步取行用 `FOR UPDATE SKIP LOCKED`，和写入方拿的是同一把行锁，两边互斥。锁下读到的是三种情况之一：
    - 已经不带标记（别的写入方或回收作业刚清掉）：什么都不做。
    - 只打了标记、还没回收：查一下对象在不在（回收作业删了对象但事务没提交时，行还是这个样子、对象却没了），不在就用手里的内容重新写；然后清掉 `reclaim_after`。
    - 已回收（`reclaimed_at` 有值）：写入方在事务外存内容或查到这一行时，回收作业正拿着行锁，随后删了对象、提交，写入方才拿到锁。这时在锁下按「已回收的行」的老路径（`ensureBlobsAt`：先写对象，再把行改回可用）重新存一份。
    任何时候都不会只清标记而对象不在。手里没有内容的写入（`copy_from` 复制别处的内容、git 导入引用之前 `PutBlob` 存的内容）对象不在时不能重写：`copy_from` 回 410 `VERSION_PRUNED`，details 只带 `path`、`version`（D42 Q2）；导入回 `BLOB_MISSING`，导入器重新 `PutBlob`。`copy_from` 和导入不要求某一个级别：内容任何一个级别还有可用、不带标记的副本就不加锁，都带标记时锁住这些副本，留下一份对象还在的、清掉它的标记。
    要过这道检查的写入：`WriteChanges` 和 `Resolve` 的内联内容、上传（`new_blob`）、`copy_from`；合入、变基、叠草稿跟随时三方合并出的内容；合入时把草稿内容按路径级别归档的那一份（`archiveOverlay`）；`AppendImported` 引用的内容。读的时候本来就被别的引用指着的内容（取目标一方、改权限、合入时草稿或主线原样的一方、导入快照从旧历史线拿的内容）不用查：那条引用只能被回收作业删掉，删的时候会把标记推到至少一个宽限期之后。
    加锁顺序：先草稿行（合入是 `refs`、本草稿、叠在上面的草稿；导入是旧历史线的 `refs`），再这些 `blobs` 行（这一条语句），再同一事务里新插入或改回可用的 `blobs` 行（都已在锁里，或是新行），最后 `audit_chain_head` 和待发事件锁。改策略的合入在 `UPDATE policy_head` 之前加完 `blobs` 行锁：回收作业拿着 `blobs` 行再等 `policy_head` 的共享锁，反过来就会互等。同一事务插入、改回多行 `blobs` 时也按 `(sha256, level)` 排序。实现见 `internal/core/pgcore/reuse.go` 的 `reviveBlobs`。
  - **未打标记**（`reclaim_after` 为空）：不加锁。前提是写入事务在宽限期内提交：第 4 步只取 `reclaim_after <= 当前时间` 的行，而 `reclaim_after` 至少比打标记的时间晚一个宽限期，所以写入方读到「未打标记」之后，这一行最早也要过一个宽限期才会被取到；那时写入事务已经提交，核引用时能看到它写下的 `draft_files` 等引用，不删。宽限期默认 7 天，远大于任何写入事务的时长。
  - 回收作业和写入方的事务都显式用 READ COMMITTED：第 4 步拿到行锁后核引用的语句，看得到在它之前提交的写入。
- 出错只结束出错的那一步：列仓（`RetentionRepos`）或某个仓的一批（`PruneBatch`）出错，记日志后照样做第 4 步删内容；排队（第 1 步）出错和租约丢了（`ErrRetentionLeaseLost`）才结束整轮。下一轮从头再来。
- 为什么区间行马上删、内容等宽限期：区间行删了，读的人马上拿到明确的 410；内容晚几天删，给「刚好在路上」的读请求和缓存留余地，也给误配规则时留一个抢救窗口。
- **规则配错了怎么恢复**：合入错规则后最短保留期（24 小时）内，再合一次改回来就行。已经开始回收、还在宽限期内：先 `POST /admin/retention:hold`（`hum retention hold`）暂停这个仓，返回时这个仓没有在途批次、之后不再删任何对象；改回规则；按部署手册（#134，`deploy/retention.md`）用 SQL 从 `changeset_files` 重建区间行、删掉对应的 `pruned_ranges`、清掉 `reclaim_after`；再 `release`。宽限期过了，还能在对象存储旧版本的保留期内取回对象（第十六节）。两者都过了就回不来，只剩变更记录和哈希。恢复接口（`POST /admin/retention:restore`）放到 v0.3。
- **对象存储开了版本保留时**（16.3）：删对象只加删除标记，旧版本还占空间。要给旧版本对象配生命周期规则（建议保留 30 天后清除），回收才真正省空间。怎么配见部署手册（#134，`deploy/retention.md`）。
- 管理接口：`GET /admin/retention`（回收进度、是否打开、是否暂停、待删量）、`POST /admin/retention:hold`、`POST /admin/retention:release`。权限照 `POST /exports`：钥匙要带 admin，paths 要盖住整个仓前缀 `/<仓>/`，否则 403 `PATH_FORBIDDEN`（第九节，D42）。状态里队列和回收段数是这个仓的；待删量（`reclaim_pending`、`reclaim_pending_bytes`、`reclaimed`）是所有仓合计：`blobs` 不记仓，`pruned_ranges` 没有内容哈希，按仓分不出来。
- **暂停一个仓会让整个部署停删对象**：第 4 步有任何仓在暂停就整步跳过，所以 hold 一个仓，所有仓的内容都暂时不删（状态里 `reclaim_held` 为真）。只是推迟删除，不丢数据；没有仓在暂停后照常删。
- 核引用要按内容哈希查区间表，所以 6.9 给 `path_versions` 加了 `pv_blob` 索引；通用垃圾回收（v0.3）也用它。它是最大那张表上多一个索引，成本要在压测里看（验收清单第 19、20 条；压测显示明显变慢的话，可以先删掉这个索引，回收作业上线前再建，见 D32）。没选「在 `blobs` 上记引用计数」：那样每次合入都要多改几行计数，常见内容（比如空文件）会变成人人都要抢的一行。

### 对别处的影响

| 哪里 | 影响 | 详见 |
|---|---|---|
| 合入算法 | **没有影响**。合入要的三样内容：主线头的那一版（最新一版永远留）、草稿记的基线内容（被草稿引用着，回收第 4 步不会删）、草稿里的新内容。合并方式、撞名检查、比较并交换都不变。`.hum/merge.yaml` 改了的那次合入顺带重编译保留规则，和重编译合并规则是同一步 | 7.4、7.13 |
| 读 | 读被回收的版本回 410 `VERSION_PRUNED`，带这个路径最早还能读的版本；列老版本目录时，这类文件照样列出来，标「内容已回收」；看历史时连续被回收的几次并成一条 | 8.6、9.7 |
| 「确定版本的结果不变」 | 对这类路径只在保留期内成立：过期以后，同一个 `main@N` 读出来从内容变成 410。别的路径不受影响 | 8.2 |
| 导出到 git | 这类路径默认不导出；这样导出的提交号和回收没关系，照样每次都一样（D28） | 12.11 |
| 审计、彻底删除 | 操作记录、哈希链都不受影响；彻底删除照常可用，和回收是两件事（彻底删除读到回 410 `PURGED`） | 13.9、13.11 |
| 旧历史线 | 导入的旧历史线 `legacy/…` 不回收：导入的提交号要能原样导出、和原平台的存档对得上（D42）。核引用时旧历史线的区间行照样算 | 12.2 |
| 备份 | 每天的逻辑备份照常导变更日志；被回收的内容不在任何备份里，这是配置这个策略的本意 | 第十六节 |

### 没选的做法

- **把 `changeset_files` 也删掉、只留一条汇总**：能再省一些行，但变更集的哈希是拿这些行算的，删了就核不了哈希链；要做就得把规范编码改成「文件清单的哈希」，这件事要在 v0.1 写死编码之前定。这些行只有哈希、每行很小，所以不做，保持 `hum-changeset-v1` 的编码（见 D33）。
- **只保留最近几版的内容、区间行全留**：读老版本时要先查到区间行、再发现内容没了，判断慢一步，列老版本目录也不会变快。
- **按版本数定死、不支持按天数**：有的副本一天改几百次，保留 20 版只覆盖几分钟；按天数能保证「昨天的样子还能看」。
