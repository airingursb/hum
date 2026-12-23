# 十四、评审、检查与发布

**评审规则写在仓里，按目录定谁来批；判定在 hum 服务端做，审批绑在草稿的某一个修订上；检查结果作为「验证证据」挂在修订上；主线之外再维护一条「绿线」（最近一个通过检查的版本）；合入后的检查失败时自动二分找出坏的变更集、按目录配置自动回退。** hum 不借别的代码托管平台的合并请求页面当评审界面：评审由 hum 自己做，v0.1 用命令行，网页评审页放后面。

v0.1 做到哪：没有评审规则文件，「评审」就是钥匙不带合入权的草稿，由有合入权的人用命令行看改动、再合入（14.5）。评审规则、审批表、验证证据、绿线、合入后检查、发布线和标签都在 v0.1 之后（第十九节；对应的表 `approvals`、`attestations`、`pointers` v0.1 不建，见 docs/DECISIONS.md 的 D25）。

## 14.1 评审规则文件

每个顶层目录一份 `.hum/review.yaml`，跟着版本走；改它本身要管理员批（13.3）。

```yaml
# /app/.hum/review.yaml (example, group names are placeholders)
rules:
  - paths: ["services/api/**", "packages/core/**"]
    owners: ["group:backend"]
    min_approvals: 1
    require_attestations: ["ci:unit"]   # a passing check must be attached to this revision
  - paths: ["**/migrations/**"]
    owners: ["group:backend"]
    min_approvals: 2
    human_only: true                    # only people count, agent approvals do not
    allow_auto_merge: false             # any auto three-way merge sends it back to review
  - paths: ["docs/**", "**/*.md"]
    auto_approve: docs_only             # docs-only changes may pass without people
  - paths: ["**/*.ts", "**/*.go"]
    auto_approve: comments_only         # comment-only changes may pass (directives excluded)
pre_merge_checks:                       # optional: run before merge, on the merged result
  - paths: ["services/api/**"]
    check: "ci:api-integration"
post_merge:                             # what to do when a post-merge check fails
  - paths: ["services/**"]
    on_failure: revert                  # revert | notify
    revert_only_agent: true             # default: auto-revert only agent changesets
green_checks: ["ci:unit", "ci:build"]   # main-green advances when these pass
```

| 字段 | 意思 | 多条规则命中同一个文件时 |
|---|---|---|
| `paths` | 路径通配，相对这个顶层目录 | — |
| `owners` | 谁的批准算数：`group:` / `user:` / `app:`（评审 agent 用应用身份） | 每条规则各自要满足 |
| `min_approvals` | 至少几个有效批准 | 各自满足（等于取最大） |
| `human_only` | 只认人的批准，agent 的不算 | 任一条为真就为真 |
| `auto_approve` | `docs_only` / `comments_only`：满足条件可以不等人 | 所有命中的规则都允许自动过、且条件成立才自动过 |
| `require_attestations` | 这个修订上必须挂着哪些通过的检查（14.6） | 取并集 |
| `allow_auto_merge` | 合入时如果服务端对这个文件做了自动合并，要不要退回评审（14.4） | 任一条为 false 就为 false；`human_only` 的规则默认就是 false |
| `pre_merge_checks` | 合入前要跑的检查，在合并后的结果上跑（14.8） | 取并集 |
| `post_merge` | 合入后检查失败时自动回退还是只通知（14.9） | 有一条要求 `notify` 就只通知 |
| `green_checks` | 推进绿线要哪些检查通过（14.7） | 按顶层目录各自算 |

**判定一步一步怎么走**（`GET /drafts/{id}/review-status` 返回的就是这一步的结果）：

1. 取草稿当前修订 r 改到的每个文件 F。
2. 读**主线最新版本**上的 `review.yaml`，不读草稿里的那份。为什么：草稿要是顺手把评审规则改松了，不能用改松了的规则来审它自己。按当前规则判，和权限的做法一样（13.3）。
3. 对每个 F 找出命中的规则，按上表合成一条「最严」的要求。
4. F 算过了，当且仅当：自动过的条件成立（14.2）；或者有效批准够数（14.3）。有效批准指：批准人在 `owners` 里、`human_only` 时只算人、**作者自己的批准不算**（建议）、批准时记下的文件内容和现在一致。
5. F 要求的验证证据都在，并且是「通过」（14.6）。
6. 所有文件都过了 → 草稿进「可合入」。否则留在「评审中」，返回还差谁批、哪些文件已经自动过、缺哪些证据。
7. 合入时把这一刻的判定结果作为「审批快照」写进 `changesets.approvals`（不进变更集哈希），以后追查能看到「这几个文件是规则自动放行的」。

## 14.2 只改文档、只改注释怎么认

- **只改文档**：改到的文件全都命中规则里 `auto_approve: docs_only` 的路径。
- **只改注释**：对 TS、Go、Python 等，用 tree-sitter（通用的语法解析库）把改前、改后两个版本解析成语法树，去掉注释节点后比较，一样就算只改注释。**解析失败就当成改了逻辑。**

**指令型注释不算「只改注释」**（另一个 agent 指出的第 6 条硬伤，判为真 bug）。下面这些写在注释里，但会改变编译、检查、代码生成的行为，一旦增删改，就当成改了逻辑：

| 语言 / 工具 | 例子 | 会改什么 |
|---|---|---|
| Go | `//go:build`、`// +build`、`//go:generate`、`//go:embed`、`//go:linkname` | 哪些文件参加编译、生成代码、嵌入文件 |
| TypeScript | `@ts-ignore`、`@ts-expect-error`、`@ts-nocheck`（所有 `@ts-` 开头的） | 关掉类型检查 |
| 检查工具 | `eslint-disable…`、`nolint` | 关掉代码检查 |
| SQL 代码生成 | sqlc 的 `-- name:` | 生成哪个函数 |
| 各种代码生成标记 | 生成文件头上的「自动生成、不要手改」标记等 | 工具认不认这是生成文件 |

- 这份清单放在 hum 仓里一个单独的文件，可以按部署追加；判断规则是「注释内容以清单里任何一个前缀开头」。
- **注释里出现大段自然语言指令也不自动过**：注释能藏给 agent 看的提示词（让读这段代码的 agent 去做别的事）。判断标准先用简单的：新增的注释超过一定长度、或者含有命令式句子，就交给人看。具体阈值待定。
- **高危目录默认关掉 `comments_only`**：规则里写了 `human_only` 的路径，就算配了 `comments_only` 也不生效。
- 自动过的判断结果记进审批快照，评审页上能看到「这几个文件是规则自动放行的、按的是哪一条」。

## 14.3 审批绑定修订

表的字段以第 6.6 节为准（`approvals`，v0.1 不建）：

```sql
CREATE TABLE approvals (
  approval_id   text PRIMARY KEY,               -- 'ap_' + ULID
  draft_id      text     NOT NULL,
  rev           int      NOT NULL,              -- revision the reviewer looked at
  reviewer      text     NOT NULL,              -- 'user:..' / 'app:..'
  key_id        text     NOT NULL,
  reviewer_kind smallint NOT NULL,              -- 1 human 2 agent
  decision      smallint NOT NULL,              -- 1 approve 2 request changes
  files         jsonb    NOT NULL,              -- {path: "sha256:..."} at approval time
  comment       text,
  created_at    timestamptz NOT NULL
);
CREATE INDEX approvals_draft ON approvals (draft_id);
```

- 批准时记下当时每个文件的内容哈希。
- 草稿又交了新修订：新修订没碰到的文件，之前的批准继续有效；碰到的文件，这部分批准作废、要重新批。判断方法：拿批准里记的文件哈希和草稿现在的内容比，不一样的就不算。不会出现「批完又偷偷改了」的情况，交新修订时也不用回头改审批表。
- agent 也可以当评审人（比如专门做代码评审的 agent），用它自己的应用身份批，钥匙要有 `review` 操作；但 `human_only` 的规则只认人。
- 「要求修改」不会被新修订自动清掉：作者交了新修订后，评审人要再表态一次（批准或继续要求修改），这一条才不再挡合入（建议）。

## 14.4 合入时自动合并出的内容要再审

另一个 agent 指出的第 2 条硬伤（判为真 bug）：草稿批准时看的是「草稿基线上的改动」，合入时如果主线在这期间也改了同一个文件，服务端会做三方合并或只追加合并，合出来的新内容**没人看过、没扫过密钥、没跑过检查**。做法：

1. 合入时只要对某个文件做了自动合并，合出来的内容一律重扫密钥（13.8）、过一遍语法检查（能解析的语言）。
2. 这个文件命中的规则 `allow_auto_merge: false`（`human_only` 和高危目录默认如此）：不直接合入，而是把合并结果写成草稿的一个新修订（作者记成 hum 服务端、来源写「合入时自动合并」），草稿退回「评审中」。新修订碰到的文件按 14.3 批准作废，评审人看的就是合并后的样子。
3. 这个文件配了合入前检查：在合并结果上重跑（14.8）。
4. 都不涉及的普通文件：照常合入，变更集里 `auto_merged_files` 记下有几个文件是自动合出来的（不进变更集哈希，和 `migrations/0001_init.sql` 一致），审批快照里记是哪几个文件，评审页能看到「这是自动合的」。

## 14.5 评审在哪做

| 阶段 | 在哪 | 能做什么 |
|---|---|---|
| v0.1 | 命令行 | 钥匙上的 `merge` 操作（能不能自己合入）就是唯一的评审开关：`hum key create --paths docs/ --can-merge=false` 发给 agent，它交的草稿合不进去（回 403 `MERGE_NOT_ALLOWED`，草稿状态不变，见 docs/DECISIONS.md 的 D11）；有合入权的人看草稿改动（按修订看 diff）再用同一个接口合入。命令名以第十节为准 |
| v0.1 之后 | 命令行 + 接口 | `review.yaml` 判定、批准和要求修改（`POST /drafts/{id}/approvals`）、查还差谁（`GET /drafts/{id}/review-status`）、验证证据；没有合入权时提交会把草稿转成「评审中」。评审 agent 直接调接口：读草稿 diff、写批准 |
| 以后 | 网页评审页 | 按草稿、按修订看 diff（按文件、按行）；「上次批过以后又改了什么」；行级评论；按目录列出该谁批；验证证据和检查结果；合入按钮 |

行级评论以后另建一张表（草稿、修订、路径、行范围、内容、作者、是否已解决），评论绑在修订上，修订变了评论按行号挪到新位置、挪不了的标「过期」（建议）。

接入方的例子：接入方如果已经有自己的 AI 代码评审程序，改成经 hum 接口读草稿 diff、写批准（用一把带 `review` 操作的服务钥匙）；人工评审以后用 hum 的网页评审页。不需要把草稿导出成预览分支、再到别的托管平台上开合并请求。

## 14.6 验证证据（attestations）

从另一个 agent 的分析里采纳：检查结果要做成一等数据，绑在「哪个草稿、哪个修订、基于哪个基线版本」上，不能只是一个「CI 绿了」的标记。

表的字段以第 6.6 节为准（`attestations`，v0.1 不建）：

```sql
CREATE TABLE attestations (
  attestation_id text PRIMARY KEY,              -- 'at_' + ULID
  subject_kind   smallint NOT NULL,             -- 1 draft rev 2 ref version 3 merge result
  repo_id        smallint NOT NULL,             -- repo every watch entry lies in
  draft_id       text,                          -- set when subject_kind is 1 or 3
  draft_rev      int,
  ref_id         smallint NOT NULL,             -- line the base belongs to
  base_seq       bigint   NOT NULL,             -- 1: draft base; 2: checked version; 3: main version merged onto
  check_name     text     NOT NULL,             -- 'ci:unit', 'local:go-test'
  watch_prefixes text[]   NOT NULL,             -- paths this check cares about
  status         smallint NOT NULL,             -- 1 pass 2 fail 3 error 4 skipped
  view_hash      bytea,                         -- hash of the exact content checked
  reporter       text     NOT NULL,
  key_id         text     NOT NULL,             -- key must have the 'attest' op
  self_reported  boolean  NOT NULL,             -- true = agent ran it locally
  url            text,                          -- where the logs are
  summary        text,
  created_at     timestamptz NOT NULL
);
CREATE INDEX att_draft ON attestations (draft_id, draft_rev);
CREATE INDEX att_ref   ON attestations (repo_id, check_name, ref_id, base_seq) WHERE subject_kind = 2;
```

- **两种来源**：agent 在本机跑过的检查，交改动时一起附上（`self_reported = true`，用会话钥匙提交）；流水线跑的，用构建钥匙或服务钥匙提交（`self_reported = false`）。规则里 `require_attestations` 默认只认流水线报的，可以写明哪些检查接受自报。
- **v0.2 的范围**　自报和 CI 都通过[证据接口](09-api-v1.md#92-全部接口)单独提交。随改动附上证据和按证据自动放行留待后续版本。服务端按钥匙种类填写 `self_reported`。个人和会话钥匙为 `true`，服务和构建钥匙为 `false`。
- **评审时看哪次检查**　只有草稿仍开着，且证据上的修订号等于当前修订号，`current` 才为 `true`。例如，CI 检查第 2 个修订期间，作者提交了第 3 个修订。CI 随后报告的 `rev: 2` 即使是 `pass`，也只保留在第 2 个修订下，不能算第 3 个修订通过。同步基线同样生成新修订，旧证据随之失效。
- **核对受检内容**　两种写入请求都可带 `url`、`summary` 和 `view_hash`。提供 `view_hash` 时，服务端取受检修订或主线版本在 `watch` 范围内的每个文件，按绝对路径的字节序排序，每个文件编码成「UTF-8 路径 + 一个 `0x00` 字节 + 32 字节内容哈希」，拼接后计算 SHA-256（`core.ViewHashOf`）。目录和受检内容里不存在的路径不计入。结果不符返回 400 `INVALID_ARGUMENT`，`field` 是 `view_hash`，不写入证据（[D44](../DECISIONS.md#d44-绿线与验证证据v02)）。
- **合入后检查**　主线证据与草稿证据共用这张表。检查 `main@N` 时，`subject_kind = 2`，`base_seq = N`。这类证据的 `current` 始终为 `true`，检查是否通过要看 `status`。

## 14.7 绿线

从另一个 agent 的分析里采纳：把「最新合入」和「验证过的版本」分开。

- 绿线 `main-green` 不是一条线，自己不存变更集，只是一个指向主线某个版本的指针，存在 `pointers` 表里（`kind = 1`，第 6.3 节），**只往前走**。**每个仓各一条**，按这个仓 `.hum/review.yaml` 的 `green_checks` 和这个仓的证据推进：一个仓的检查变红，不拖住别的仓。推进时对那一行比较并交换，防两个后台任务同时挪；只有后台作业能推进，管理员也不能手动改。
- 推进时只认主线上的 CI 证据。某项必需检查失败，之前的通过记录就不能再用于该版和后续版本。该检查再次通过后，从通过的版本起重新计算有效区间。检查结果的有效区间按配置里的路径计算，详见 [7.10](07-write-path.md#710-绿线怎么推进)。
- agent 可以指定 `base: "main-green"`（声明路径所在仓的绿线）或 `main-green/<仓>`，在主线最新版本尚未通过检查时从已验证的版本开工。基线可能较旧，合入时冲突也可能更多。省略 `base` 仍取主线头（[D44](../DECISIONS.md#d44-绿线与验证证据v02)）。高危目录无论哪种都在合并后的结果上跑合入前检查。
- 绿线推进时发 `ref.green_advanced` 事件（第十五节）。
- v0.1 不建 `pointers`，指定 `main-green` 返回 `INVALID_ARGUMENT`（D3、D25）。v0.2 可用 `GET /pointers` 查看各仓绿线及其依据。某个仓首次推进前，指定它的绿线开草稿返回 `NOT_FOUND`。

## 14.8 合入前检查

1. 草稿当前修订的批准齐了，命中 `pre_merge_checks` 的，hum 发 `check.requested` 事件。事件里不带钥匙（第 15.2 节）：流水线用自己的服务钥匙换一把只读构建钥匙，范围是「这个草稿这个修订」（13.1）。
2. 流水线用这把钥匙取快照（第八节的快照包，或者按路径读），跑检查，把结果作为验证证据挂回这个修订（`POST /drafts/{id}/attestations`）。
3. 合入时如果这些路径发生了自动合并，按 14.4 写成新修订，检查在新修订上重跑（或者在合并结果上跑，记成 `subject_kind = 3` 的证据）。
4. 检查没过，草稿留在「评审中」，发事件通知作者和原 agent 会话。

没配合入前检查的目录，不等任何检查，批准齐了就能合；靠合入后检查和绿线兜住。

## 14.9 合入后检查、自动二分、自动回退

**合入后检查**：合入发 `changeset.merged` 事件 → 订阅的流水线用构建钥匙取 main@N 的快照构建、测试 → 结果写回 hum，记成一条 `subject_kind = 2`、`base_seq = N` 的验证证据（14.6），同时发 `ci.result` 事件。

**自动二分**（找出第一个让检查变红的变更集）：

1. 某个检查 P 在 main@N 失败，上一次在 main@M 成功（M < N）。
2. 候选 = M 和 N 之间、**碰到了 P 关心的路径**的变更集（P 关心哪些路径，来自检查的配置，也就是证据里的 `watch_prefixes`），按版本排好。没碰到这些路径的跳过。
3. 候选只剩一个 → 就是它。否则取中间那个 k，用构建钥匙对 main@k 跑 P。
4. 通过 → M = k；失败 → N = k。回到第 3 步。
5. 找到第一个坏的变更集 X，发 `bisect.found` 事件（带 X 的来源：人、会话、工单）。

```mermaid
flowchart TD
  S["P 在 main@N 失败，上次在 main@M 通过"] --> C["候选：M 和 N 之间碰了 P 关心路径的变更集"]
  C --> Q{"候选只剩一个？"}
  Q -->|是| F["找到 X，发 bisect.found"]
  Q -->|否| K["取中间的 k，对 main@k 跑 P"]
  K -->|通过| M2["M = k"]
  K -->|失败| N2["N = k"]
  M2 --> C
  N2 --> C
```

两处要注意：检查本身不稳定（时好时坏）会把二分带偏，建议边界上各重跑一次再下结论；「只看碰到 P 路径的变更集」假设别处的改动不影响 P，跨目录依赖会漏，这时退回逐个跑。

**自动回退**：按目录配置（`post_merge.on_failure`）：

- `revert`：hum 调 `POST /revert` 生成回滚草稿（变更集种类「回滚」，内容是 X 的反向改动），按评审规则走合入，发 `revert.created` 事件。默认只对 agent 写的变更集开（`revert_only_agent`），人写的只通知。回滚草稿合不进去（后面又有人改了同一处）就改成通知。
- `notify`：只通知作者和写它的那个 agent 会话去修。
- 两种都发事件。接入方的对接件订阅后，可以把消息续给原会话，或在自己的工单系统里建一张修复单（第 15.5 节）。

## 14.10 发布线、标签和发版

**发布线**：要长期维护的版本开一条 `release/<名字>`（`refs.kind = 2`，v0.1 预留），从主线某个版本分出（`refs.fork_ref_id`、`fork_seq`）。发布线只存分出以后的改动，不复制主线的数据。

读发布线（另一个 agent 说「发布线会让索引失效」，判为说过头了）：

1. 读一个文件：先在发布线上按区间表点查；查到就用（包括「在发布线上被删了」这种记录，建议用一行空内容的区间表示）；查不到，再查父线在 `fork_seq` 那一刻的这个文件。两次都走索引的点查。
2. 列目录：发布线上这个目录的结果、和父线在分出时这个目录的结果合并，发布线覆盖父线，被删的去掉。

**拣选**（把主线上某个修复带进发布线）：取主线变更集 X 的改动，对发布线现在的头做三方合并（基线 = X 改之前，一边 = 发布线现在，另一边 = X 改之后），生成发布线上的一个新变更集，种类「拣选」，记下来自 main@X。合不上就和普通草稿一样进「有冲突」。

**标签**：标签是 `pointers` 表里 `kind = 2` 的一行（第 6.3 节），名字写成 `tag/<名字>`，唯一、打了不能挪；谁打的记在 `moved_by`，说明写在 `reason` 里。打标签发 `tag.created` 事件；导出到 git 时在对应提交上打同名标签。

**发版**：hum 不管怎么发版，只发事件。订阅 `tag.created` 的程序去构建、发包。

接入方的例子：原来用多个 git 仓、靠「推进子模块指针」把它们拼在一起发版的团队，搬上 hum 以后这些仓是一棵树里的普通目录，不再需要推进子模块指针，发版流程只打标签；发版脚本里记 git 提交号的地方改成记变更集号（main@N）。
