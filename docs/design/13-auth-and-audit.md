# 十三、身份、权限、保密级别与审计

**这一节回答四件事：谁在请求（身份）、他能对哪些路径做什么（权限）、哪些目录要额外保护（保密级别）、事后怎么查清楚谁做了什么、有没有人偷偷改过（审计和防篡改）。** hum 本体不依赖任何组织自己的登录系统：v0.1 只有 hum 自己发的**访问钥匙**，以后加 OIDC（通用的单点登录协议）。接入方自己的登录票、机器钥匙、会话登记这类凭证，都由接入方的对接件换成 hum 的钥匙（对接件是接入方自己写、自己部署的一个程序，第 15.5 节；换钥匙的做法见第 15.7 节）。

v0.1 做的只有：访问钥匙（带路径范围、能做的操作、能不能自己合入、过期时间）、按钥匙路径范围判权限、操作记录哈希链和 `hum audit verify`。目录保密级别和遮蔽、密钥扫描、彻底删除、按组的权限规则文件都在 v0.1 之后（范围见第十九节）。下面写的是终态设计，每小节标了 v0.1 做到哪。

## 13.1 身份：四种钥匙

hum 里每个请求都必须带一把钥匙。钥匙像一张「角色卡」（学 Lit 的做法）：卡上写明能读写哪些路径、能做哪些操作、能不能自己合入、什么时候过期、来源是谁。**请求的来源（人、会话、模型、账号类型、工单）一律从钥匙里取，不信请求头。**「客户端在请求头里带会话号，服务端再去核对」这种做法不用：核对在签发钥匙时做一次，之后每个请求只认钥匙。

| 种类 | 给谁 | 怎么拿到 | 能做什么 | 不能做什么 | 多久失效 |
|---|---|---|---|---|---|
| 人的钥匙 | 人：终端、IDE、以后的网页 | v0.1：管理员 `hum key create` 发给本人。以后：`hum login` 走 OIDC，登录成功换一把 | 按本人权限读写；批评审；给自己的 agent 会话签短期会话钥匙 | 超出本人权限的事 | 人定；OIDC 换来的建议跟登录态走 |
| 长期服务钥匙 | 后台程序（建档、回写这类自动写入） | 管理员签发，绑一个应用名 `app:<名字>` | 只写规则里给这个应用的路径；能「代人写」时记下代谁写 | 批评审、改规则、彻底删除 | 不自动过期，能随时撤 |
| 短期会话钥匙 | 一个 agent 会话 | 由有「签发」权的钥匙（人自己，或接入方对接件的服务钥匙）替这个会话签。签的时候把人、会话号、agent 种类、模型、账号类型、工单写进钥匙 | 建草稿、往**自己会话的草稿**里交改动、上传内容、申请合入（钥匙带合入权时才能自己合） | 批评审、改规则、彻底删除、签别的钥匙 | 跟会话走，会话结束就撤；建议最长 12 小时 |
| 只读构建钥匙 | 一次构建或一次合入前检查 | 流水线用自己的服务钥匙换（事件里不带钥匙，第 15.2 节） | 只读**指定前缀、指定版本**（或某个草稿的某个修订）的快照 | 任何写操作；读别的版本、别的前缀 | 一次构建 |

**钥匙长什么样、怎么存**（见 docs/DECISIONS.md 的 D4）：

- 明文 = `hum_` + 43 个 base64url 字符（32 字节随机数）。随机串没有含义，从里面看不出是谁的；`hum_` 前缀让密钥扫描工具能认出来。明文只在签发那一次返回，之后谁也看不到。
- 钥匙号 = `k_` + ULID（一种按时间排序的 26 位 ID），和明文没有关系，日志、审计、报错里都用钥匙号指代钥匙，打出来不会泄露明文的任何部分。
- 库里只存整串明文（含 `hum_` 前缀）的 sha256（`access_keys.secret_sha256`，唯一索引）。认钥匙 = 算哈希、按哈希查一行。32 字节随机数不需要加盐的慢哈希。
- 撤销立刻生效：认钥匙的结果**不缓存**，每个请求查一次库，撤了之后下一个请求就拒（401）。为什么不缓存：缓存一分钟就意味着被泄露的钥匙还能用一分钟；按哈希查一行很便宜，量级上用不着缓存。
- 请求里这样带：`Authorization: Bearer hum_…`。
- 签发子钥匙时，新钥匙的范围只能比签发它的那把窄（路径是子集、操作是子集、过期时间不晚于父钥匙）。父钥匙撤了，它签的子钥匙一起失效。

钥匙表（和 `migrations/0001_init.sql` 一致；路径和操作用两个列表，见 docs/DECISIONS.md 的 D6）：

```sql
CREATE TABLE access_keys (
  key_id         text        PRIMARY KEY,   -- 'k_' + ULID, shown in audit logs
  secret_sha256  bytea       NOT NULL UNIQUE, -- sha256 of the full plaintext 'hum_...'
  name           text,
  principal      text        NOT NULL,      -- 'user:alice' / 'app:indexer'
  author_name    text        NOT NULL,      -- written into changesets and git export
  author_email   text        NOT NULL,
  kind           smallint    NOT NULL,      -- 1 person 2 service 3 agent session 4 read-only build (reserved)
  paths          text[]      NOT NULL,      -- path prefixes, e.g. {'/kb/docs/'}; '/' = everything
  ops            text[]      NOT NULL,      -- read/write/merge/admin/issue (v0.1); review/attest/act_for (reserved)
  max_level      smallint    NOT NULL DEFAULT 1, -- reserved: highest confidentiality level (13.4)
  parent_key_id  text,                      -- who issued it (access_keys.key_id)
  issued_by      text        NOT NULL,
  agent_session  text,                      -- session keys: provenance
  agent_runtime  text,                      -- claude-code / codex / ...
  agent_model    text,
  ticket         text,
  labels         jsonb,                     -- e.g. {"account":"compliant"}
  expires_at     timestamptz,               -- NULL = no expiry (service keys)
  revoked_at     timestamptz,
  revoked_by     text,
  revoked_reason text,
  last_used_at   timestamptz,               -- written at most once a minute
  created_at     timestamptz NOT NULL
);
CREATE INDEX keys_principal ON access_keys (principal);
CREATE INDEX keys_parent    ON access_keys (parent_key_id);
CREATE INDEX keys_session   ON access_keys (agent_session);
CREATE INDEX keys_expiry    ON access_keys (expires_at) WHERE revoked_at IS NULL;
```

- `merge` 这个操作就是「能不能自己合入」；命令行 `hum key create --paths docs/ --can-merge=false` 是简写，等价于 `--ops read,write`（D6）。
- `author_name`、`author_email` 是导出 git 时写进提交的作者名和邮箱，合入时抄进 `changesets`，子钥匙继承（D8）。
- 第一把管理员钥匙不走接口：在服务器上跑 `humd bootstrap --principal user:<名字> --author-name … --author-email …`，表里已有任何钥匙时拒绝再跑（D7）。

**「代人写」**：后台程序替某个人写（比如评审结论回写）时，请求里带 `on_behalf_of`。只有钥匙带 `act_for` 这个操作时才认（v0.1 先预留），否则 403；认了就在变更集里同时记「哪个程序」和「代谁写」（`changesets.on_behalf_of`），操作记录里也记一列 `on_behalf_of`。为什么要这个字段：很多团队的后台程序都用同一个机器人邮箱提交，一个邮箱不是身份，审计时查不到是哪个程序、代谁写的。

**以后的 OIDC**：hum 只接标准 OIDC，人用 `hum login` 在浏览器里登录一次，换一把人的钥匙存本机。组成员关系（决定按组的目录权限）从 OIDC 的声明里取，或由部署的人配一份组表，待定。hum 不去调接入方自己的身份服务核定身份；接入方要用自己的登录体系，就在对接件里把自己的凭证换成 hum 的钥匙（第 15.7 节）。

> hum 自己连外部系统的凭据（PG 账号、对象存储账号）是部署配置：只在服务端，走环境变量或配置文件，不进客户端。客户端**永远拿不到对象存储的凭据**，不然就能绕开目录权限直接读内容。

## 13.2 权限规则怎么写

v0.1 的权限只有一层：钥匙上的路径范围和操作。以后加第二层：**每个顶层目录一份 `.hum/policy.yaml`**，按组、按人、按应用给权限。规则文件跟着版本走，改它本身要管理员批（第十四节的评审规则里，这个文件固定要求管理员批准）。合入时在同一个事务里把它编译进 `acl_rules` 表（v0.1 不建，见 docs/DECISIONS.md 的 D25）。

```yaml
# /team-notes/.hum/policy.yaml (example, group names are placeholders)
classification: restricted
rules:
  - prefix: "/"
    read:  ["group:core-team"]
    write: ["group:core-team", "app:notes-writer"]
    agent_read: labels           # agents may read only with a matching key label
    agent_read_labels: { account: compliant }
  - prefix: "/meetings/"
    read:  ["group:core-team"]
    agent_read: deny             # no agent may read meeting transcripts
```

```sql
CREATE TABLE acl_rules (
  rule_id        bigint   PRIMARY KEY,
  prefix         text     NOT NULL,   -- '/team-notes/meetings/', may contain '*' per segment
  classification smallint,            -- level 0/1/2 (13.4); NULL = inherit from nearest parent
  principal      text     NOT NULL,   -- 'group:..' / 'user:..' / 'app:..'
  perms          smallint NOT NULL,   -- bits: read / write / review / admin
  agent_read     smallint NOT NULL,   -- 1 allow 2 only-with-labels 3 deny
  agent_labels   jsonb,               -- required key labels when agent_read = 2
  deny           boolean  NOT NULL DEFAULT false,
  source_seq     bigint   NOT NULL    -- main@N whose policy file produced this row
);
```

## 13.3 判定一步一步怎么走

| 步骤 | 做什么 | 不过时 |
|---|---|---|
| ① 认钥匙 | 按 sha256 查一行 | 没有、撤了、过期了 → 401（`UNAUTHENTICATED` / `KEY_EXPIRED`，见 docs/errors.md），不重试 |
| ② 定来源 | 人、会话、agent 种类、模型、账号类型、工单全从钥匙取；请求头里自报的一概不用 | — |
| ③ 钥匙范围 | 路径在钥匙的路径前缀里、操作在钥匙的操作列表里 | 路径不在 → 403 `PATH_FORBIDDEN`；操作不在 → 403 `OP_FORBIDDEN`；有 write 没有 merge 却去合入 → 403 `MERGE_NOT_ALLOWED`。响应里写缺哪一条 |
| ④ 目录规则（v0.1 之后） | 按**当前**规则做最长前缀匹配，明确拒绝优先；受限级别默认谁都不能读，除非规则明确给了 | 403 |
| ⑤ agent 读的额外条件 | 钥匙是会话钥匙时，再看命中规则的 `agent_read`：允许 / 只许带指定标签 / 不许 | 403 |
| ⑥ 放行 | 最终权限 = 钥匙范围 ∩ 这个人（或应用）在规则里的权限 ∩ agent 条件 | — |

```mermaid
flowchart TD
  A["① 认钥匙：按 sha256 查一行"] -->|没有 / 撤了 / 过期| X1["401"]
  A --> B["② 定来源：全从钥匙取"]
  B --> C["③ 钥匙范围：路径前缀、操作"]
  C -->|不在范围| X2["403 PATH_FORBIDDEN / OP_FORBIDDEN"]
  C --> D["④ 目录规则（v0.1 之后）：当前规则、最长前缀、明确拒绝优先"]
  D -->|规则不给| X3["403"]
  D --> E["⑤ agent 读的额外条件：agent_read"]
  E -->|不许 / 标签不符| X4["403"]
  E --> F["⑥ 放行：钥匙范围 ∩ 规则权限 ∩ agent 条件"]
```

几条细则：

- **一律按当前规则判，不按历史规则。**读一个很老的版本，也用现在的规则判能不能读。为什么：要是按「那个版本当时的规则」判，被收回权限的人还能读老版本；目录保密级别调高以后，老版本也就漏了。代价是：某人当年能看的内容现在看不了，这是对的。
- **列目录时，没权限的子目录直接不出现**，不是报 403。报错就等于告诉对方「这里有个目录」。
- **内容先授权、再给**：内容按哈希存，要是谁都能按哈希取，就等于绕过了目录权限。所以内容只能通过「路径 + 版本」拿：服务端先确认你能读这个路径、这个路径在这个版本确实是这个哈希，再返回内容或签一个 5 分钟有效的下载地址。客户端缓存里已经有的内容，拿到目录清单里的哈希就能直接用。
- **写入时每个路径都判一遍**：草稿开的时候声明了路径范围（学 Lit 的「先声明范围」），交改动时超出声明范围（`OUT_OF_DRAFT_SCOPE`）或钥匙范围（`PATH_FORBIDDEN`）的路径整次请求拒掉，不做「部分成功」。
- **规则怎么刷新**：每个 humd 实例在内存里把规则编译成前缀树；规则文件合入后发 `policy.changed` 事件（第十五节），各实例收到就重编译。实例刚启动、或者漏了事件时，按 `acl_rules` 里最大的 `source_seq` 对一下，落后就重载。
- **谁能改规则**：`.hum/policy.yaml`、`.hum/review.yaml`、`.hum/merge.yaml` 这几个文件固定要管理员批，agent 的钥匙再宽也不能自己合这类改动。v0.1 还没有评审，只管住 `merge.yaml` 的 `retention:` 段：草稿改了这一段，合入的钥匙必须带 `admin`，否则 403 `OP_FORBIDDEN`（见 docs/DECISIONS.md 的 D30）。

## 13.4 目录保密级别

hum 用一组通用的级别，默认三档，部署的人可以改名、加档。级别编号存在 `blobs.level`、`acl_rules.classification`、`access_keys.max_level` 里；v0.1 不按级别判，所有内容都按「1 内部」存。

| 编号 | 级别 | 意思 | 内容存哪（对象存储前缀） | 客户端查重（上传前问「这个哈希你有没有」） |
|---|---|---|---|---|
| 0 | 公开 | 谁都能读，包括没登录的（要部署的人打开） | `blobs/l0/…` | 回答真话 |
| 1 | 内部 | 有权限的人和应用能读 | `blobs/l1/…` | 在同一级别里回答真话 |
| 2 | 受限 | 默认谁都不能读，规则明确给了才行 | `blobs/l2/…`（建议单独的桶、单独的加密钥匙） | **永远回答「请上传」**，服务端内部照样去重 |

接入方自己的保密分级怎么对到这三档，由接入方的对接件负责（第 15.10 节）。像「只有用合规账号跑的 agent 才能读」这类要求，写成 `agent_read: labels` 加标签 `account: compliant`（13.2 的例子）。

规则：

- 每个路径的级别由策略文件决定（`classification`），没写就继承最近的上级。
- 同一份内容在不同级别各存一份，**不跨级别去重**（`blobs` 的主键是（sha256, level））；上传前查重也只在同一级别里查。
- 文件从内部目录挪到受限目录，或者目录级别调高：内容在新级别的前缀下再存一份；后台作业把这个目录历史上所有版本的内容都补存到新级别，补完之前读老版本也按新级别判权限。
- 快照包、本机缓存、派生数据（blame、改名识别）都带级别，按请求方权限过滤。快照包按权限分开打，包名里带级别。
- 级别只能由规则文件定，客户端上传时声明的级别不算数（见 13.5 上传顺序）。

**遮蔽**（CarterT27/scion 写明自己没做的两处，正好是受限目录的漏洞）：

- 受限目录的名字不能出现在没权限的人看到的上级目录列表里（13.3 已写）。
- 只改了受限目录的变更集：没权限的人看历史时，说明文字、作者、文件列表都遮掉，只留「main@N：有一次你看不到的改动」。改了多个目录的变更集，只遮掉看不到的那部分文件。
- 事件（第十五节）按同样的规则过滤：订阅者看不到的路径不出现在载荷里。
- 服务端自己的运行日志不记受限目录的原始路径，只记路径的哈希（照 CarterT27/scion 运维文档的做法），目录名不会从日志漏出去；审计库（13.6）记原始路径，但审计库只有管理员能读。

## 13.5 受限目录防哈希试探

问题（另一个 agent 指出的第 5 条硬伤，判为真 bug）：两个人都有「受限」级别的权限，但分属不同的组、看不到对方的目录。如果上传前的查重接口回答真话，A 就能拿一段内容的哈希去问「这个哈希有没有」，从而知道 B 那边有没有这段内容（比如某份合同、某段密钥）。要是只按级别判，同一级别但不同组的人就能这样互相试探；而且如果「上传时还不知道要挂到哪个目录」，上传那一刻根本不知道该按哪个级别查。

做法：

1. **不对客户端查重**：`POST /drafts/{id}/uploads:check` 只认这个草稿自己传过的内容，别的一律回「请上传」；`new_blob` 也只认这个草稿传过的（各级别都这样，D41）。服务端收下以后内部照样去重（同一份内容只存一份），只是不告诉客户端。代价：库里已有的大文件会被重复上传，流量多一点。
2. **上传先进草稿自己的暂存区**（`uploads` 表），不进任何级别的正式前缀。每个草稿一个暂存区，草稿之间互相看不到；「这个内容服务端有没有」不跨草稿回答（见 docs/DECISIONS.md 的 D12）。
3. **交改动时才把内容挂到路径上**，这时才知道级别，再从暂存区归档到对应级别的前缀。这样上传顺序的问题就没有了。
4. **内容只能经「路径 + 版本」读**（13.3），按哈希直接取内容的接口不存在。
5. 报错不泄露：上传一份别处已经有的内容，和上传全新内容，返回完全一样。响应耗时会不会因为服务端内部去重而不同、能不能被拿来试探，待确认（可以在受限级别里固定走完整的写入路径来消掉差别）。

原先打算 v0.1 只有一个级别、`uploads:check` 照实回答；但钥匙按路径限读，同一级别里也有读不到的目录，照实回答会绕过读权（#94），所以 v0.1 起就按第 1 条做（D41）。

## 13.6 审计：记什么、存哪

| 什么 | 记哪些字段 | 存哪 | 保留 |
|---|---|---|---|
| 写和管理操作 | 时间、钥匙编号、主体、代谁写、会话号、agent 种类、模型、账号类型、工单、动作（建草稿、交改动、合入、批评审、改规则、签发和撤销钥匙、彻底删除、冻结线…）、目标（线、草稿、修订、路径列表）、幂等键、结果码、前一条哈希、本条哈希 | PG `audit_log`（13.7） | 长期 |
| 读操作明细 | 谁、哪把钥匙、哪个会话、哪个版本、哪些路径、多少字节 | 每小时一个 JSONL 压缩文件写进对象存储 | 180 天（可调） |
| 读操作汇总 | `read_audit_hourly(hour, principal, agent_session, prefix, classification, files, bytes)` | PG（v0.1 不建，D25） | 2 年 |

- **读明细不进 PG**：按设计目标，峰值每秒几百次读（第 17.1 节第⑫层压测的量），全进 PG 一天就是几千万行。
- **告警**：同一身份一小时读的受限文件数超过它过去 14 天同时段的 3 倍；或者读了它从没碰过的受限顶层目录。
- **能导出**：管理员按时间、主体、前缀导出给安全审查。部署的人如果有统一的审计平台，明细再转一份过去。
- **被拒的写入也记**（`result = 2`，带 `error_code`），这样有人在试探权限能看出来（D18）。
- **v0.1**：只做写和管理操作的记录和哈希链，读审计、告警在后面。
- **配了「只保留最近几版」的路径照样每次写都记**（6.13）：操作记录证明「谁做过什么」，和内容留不留无关。每个变更集一条，量取决于这类路径写得多勤；内容没变的写入不出版本，但操作记录照记一条，`result = 3`「无改动」（7.14）。回收作业每批再记一条 `retention.prune`（13.11）。不改成只记汇总（见 docs/DECISIONS.md 的 D33）。

## 13.7 操作记录哈希链和 hum audit verify

学 Lit：每条操作记录带上前一条的哈希，串成一条链，事后有人改了中间某条能查出来。

表和 `migrations/0001_init.sql` 一致（v0.1 不分区，见 docs/DECISIONS.md 的 D18）：

```sql
CREATE TABLE audit_log (
  id            bigint      PRIMARY KEY,  -- chain position, contiguous from 1, one chain per deployment
  at            timestamptz NOT NULL,
  principal     text        NOT NULL,
  key_id        text,
  on_behalf_of  text,
  agent_session text,
  action        text        NOT NULL,     -- 'draft.create' / 'draft.merge' / 'key.revoke' ...
  target        text        NOT NULL,     -- 'draft/d_...', 'main@1043', 'key/k_...', 'repo/kb'
  result        smallint    NOT NULL,     -- 1 ok 2 denied/failed 3 unchanged
  error_code    text,                     -- error code when result = 2
  idem_key      text,
  detail        jsonb,                    -- key parameters; never file contents or key secrets
  prev_hash     bytea       NOT NULL,
  hash          bytea       NOT NULL      -- sha256(prev_hash || canonical text "hum-audit-v1")
);
CREATE TABLE audit_chain_head (
  one  boolean PRIMARY KEY DEFAULT true CHECK (one),
  id   bigint  NOT NULL,
  hash bytea   NOT NULL
);
```

会话之外的来源字段（agent 种类、模型、账号类型、工单）不在操作记录里重复存：按 `key_id` 查钥匙表就有，合入的那几样也抄在变更集上。

怎么写一条：

1. 和业务写入在同一个事务里：`SELECT … FROM audit_chain_head FOR UPDATE` 拿到上一条的编号和哈希。编号不用数据库序列，序列会跳号。
2. 本条 `id` = 上一条 + 1；`hash` = sha256(上一条哈希 ‖ 本条按固定格式写成的文本)。固定格式叫 `hum-audit-v1`，写在 `internal/core/admin.go` 的注释里：一行一个字段、按固定顺序（id、时间、主体、钥匙、代谁、会话、动作、目标、结果、错误码、幂等键），时间统一成 UTC 微秒，空值写 `-`，`detail` 只取它规范 JSON（键按字节排序、不带多余空白）的 sha256。第一条的「上一条哈希」是 32 个零字节。
3. 写本条，更新 `audit_chain_head`，和业务写入一起提交。业务失败、记录也不留；记录失败、业务也回滚。

代价：所有写操作都要抢 `audit_chain_head` 这一行（锁住大约 1 毫秒）。按设计目标的量（每秒最多十来次合入，第 16.8 节），抢一行不是问题，和「合入只对主线那一行做比较并交换」是同一个判断。真成了瓶颈，再按月份分区，或者按顶层目录分成几条链（建议，现在不做）。

`hum audit verify` 怎么查：

1. 从第一条（或者从最近一个已核对过的锚点，见 13.10）开始，按 `id` 顺序读。
2. 每条重算 `hash`，和库里存的比；再看本条 `prev_hash` 是不是等于上一条的 `hash`；再看编号有没有跳；最后看 `audit_chain_head` 和最后一条对不对得上。
3. 第一处对不上就停，输出 JSON：哪一条（编号、时间、动作）、哪一项对不上（`content_changed` 本条内容被改 / `chain_broken` 链断了 / `gap` 中间少了几条 / `head_mismatch` 链头对不上）。这就是第十九节验收清单第 17 条：「手动改库里一条操作记录，`hum audit verify` 报出是哪条」。
4. 同一条命令顺带核各条线的变更集哈希链（13.10），加 `--audit-only` 只查操作记录。

> 单纯的哈希链只防「改了一条没改后面的」。能直接改库的人可以把某条之后的整段链全部重算一遍，`verify` 就查不出来。所以还要 13.10 的两件事：每天把链头写到库外面；以后可以改成带密钥的哈希（Lit 用的是 HMAC-SHA256），密钥不放库里。

## 13.8 密钥扫描

v0.1 不做。之后：

| 什么时候扫 | 扫到了怎么办 |
|---|---|
| 文本内容上传时，同步扫 | 内容标成「疑似密钥」：可以存进草稿（agent 能接着改掉它），但合不进任何线（`SECRET_BLOCKED`）；管理员确认是误报才放行（标成「已放行」）。同时发事件通知提交人和它的 agent 会话 |
| 合入时自动合并出的新内容 | 三方合并、只追加合并生成的内容是服务端新造的，没人看过，**一律重扫**（另一个 agent 指出的第 2 条硬伤）。扫到就整个草稿退回「有冲突」状态，不合入 |
| 导入 git 旧历史时 | 扫一遍，出报告，不拦（旧内容早就在原来的 git 里了，hum 只负责提示） |
| 规则更新后 | 可选：对主线最新版本全量重扫一遍，出报告 |

扫什么：常见令牌格式（各家云服务的访问钥匙、常见平台的 token、私钥文件开头那一行）+ 高熵字符串（一串看起来很随机的字符）+ 部署的人自己加的规则。`blobs.scan_state` 的取值：0 未扫（v0.1 一直是它）/ 1 排队待扫 / 2 干净 / 3 疑似密钥 / 4 已放行。合入前检查要求草稿里每份新内容都是「干净」或「已放行」。

## 13.9 彻底删除

v0.1 不做。git 里一旦提交了密钥或个人信息，很难真删掉；hum 要做到「内容可以被彻底抹掉、留下删除记录、历史的哈希链不断」。

| 步骤 | 做什么 |
|---|---|
| ① 管理员发起 | `POST /admin/purge`，写明原因；带幂等键；记一条审计 |
| ② 找出所有引用 | 哪些变更集、草稿修订、快照包、派生数据、冷备 git bundle 用到这份内容（按 sha256 查 `changeset_files`、`draft_files`、`path_versions`） |
| ③ 删对象存储里的内容 | 所有级别前缀下的这份都删；开了版本保留的桶要连历史版本一起删 |
| ④ 留记录 | `blobs.purged_at` 打标记，只留这一行（大小、git sha1、谁删的、为什么） |
| ⑤ 作废缓存 | 发 `blob.purged` 事件；各实例内存缓存、客户端本机缓存收到后删掉这份；相关快照包、派生数据重做 |
| ⑥ 之后再读 | 读到这个路径这个版本时返回 410 `PURGED`（「已彻底删除」的占位），带删除时间和记录编号 |

- **变更日志本身不改**：变更集记的是内容的哈希，不是内容，所以删内容不影响哈希链，历史照样能核对。
- **对导出历史的影响**：
  - hum 自己能继续算出原来的 git 提交号：git 的目录树哈希只需要每个文件的 git sha1，而 `blobs` 那一行留着它。所以 `git_map`、旧链接、「同样的历史每次导出哈希都一样」都不受影响。
  - 但已经推到外部 git 远端（比如 GitHub）、或者打进冷备 git bundle 的那份内容，hum 删不掉：那是一份完整的 git 历史，要删就得改写历史、提交号全变。hum 给出操作步骤（受影响的提交列表、用 `git filter-repo` 一类工具怎么改写），由人单独走流程。
  - 删除以后再做完整导出，这个对象拿不出来了。是导出一个「缺对象」的 git 仓，还是换成占位内容（从那个提交往后提交号全变），待定；倾向前者加一份说明文件，保住提交号。
  - 冷备 git bundle：删除后重打受影响的那几份。
- 接入方如果是从某个 git 托管平台（比如 GitLab、GitHub）迁过来的，迁移期还留着原平台上的旧仓或存档，那里的同一份内容 hum 也删不掉，由接入方按原平台的办法处理（改写历史或删存档）。

## 13.10 防篡改

- **变更集哈希链**：每条线上每个变更集的哈希 = sha256(父变更集哈希 ‖ 这个变更集的元数据 ‖ 按路径排好序的文件列表（路径、操作、改前哈希、改后哈希、权限位）)，编码叫 `hum-changeset-v1`，存在 `changesets.hash`，线头存在 `refs.head_hash`。改了历史上任何一个变更集，后面所有的哈希都对不上。
- **保留策略回收不破坏链**：回收只删区间行和内容，变更集和每个变更集的文件清单（只有哈希）一行不删，所以变更集哈希链和 `hum audit verify` 照样从头核到尾（13.11、docs/DECISIONS.md 的 D33）。
- **每天写一次锚点**：每天把各条线的头哈希、操作记录链的最新编号和哈希，写成一条审计记录，同时写到库外面一份（建议：对象存储里开了版本保留的一个文件，或者推给一个订阅了 `audit.anchor` 事件的外部接收方）。事后能核对历史有没有被人直接改库：库里的链就算被整段重算，也对不上库外的锚点。部署方有统一的审计平台的，同步一份过去。
- **以后可选：带密钥的哈希**。把 sha256 换成 HMAC-SHA256，密钥只在 humd 的配置里、不进库。能改库但拿不到配置的人就算不出新的链。代价：密钥丢了就核不了旧链，要轮换策略。v0.1 用普通 sha256，够验收第 17 条。
- **导出时核对**：每次导出 git 提交，用区间表重算的目录树哈希必须等于导出的目录树哈希（第十六节的校验作业）。

## 13.11 保留策略和审计、彻底删除

「只保留最近几版」（6.13）也会让内容消失，所以要说清它和审计、彻底删除的关系。

| 对比项 | 彻底删除（13.9） | 保留策略回收（6.13） |
|---|---|---|
| 谁发起 | 管理员手动发起，写明原因 | 仓里 `.hum/merge.yaml` 的 `retention:` 段，后台作业自动按规则做；规则本身的改动要人批（v0.1 要带 `admin` 的钥匙才能合，D30） |
| 删什么 | 某一份内容，不管在哪个路径、哪个版本，**包括当前版本** | 只删配了策略的路径上、超出保留范围的旧版本；当前版本、开着的草稿的基线版本、绿线和标签指的版本不删 |
| 为什么 | 内容本身不该存在（密钥、个人信息） | 内容没问题，只是旧版本没人看，不值得一直存 |
| 之后读到 | 410 `PURGED`，带删除记录编号 | 410 `VERSION_PRUNED`，带最早还在的版本 |
| 区间表 | 不动，只是内容那一行打 `purged_at` | 删掉旧区间行，换成 `pruned_ranges` 一行 |
| 客户端缓存、外部副本 | 发事件让各处删掉，外部 git 远端要人单独改写历史 | 不追着删：本机已有的旧内容照样能用；这类路径默认不导出到 git，外部本来就没有（12.11） |
| 变更日志和哈希链 | 不改 | 不改 |
| 操作记录 | 一条 `purge`，带原因 | 每批一条 `retention.prune`：仓、用的哪套规则、多少路径、多少行、多少字节、这批区间清单的 sha256；具体哪些区间被回收，查 `pruned_ranges` |

- **两者可以叠加**：一份内容同时被回收和被彻底删除，读到时按彻底删除报（`PURGED` 优先），因为那是更强的结论。
- **审计员要核「某个旧版本当时是什么内容」**：配了策略的路径过了保留期就核不了内容，只能核「谁在什么时候改过、改前改后的哈希」。这是配策略时就接受的代价；需要长期留内容的路径别配（比如评审签字过的文档）。哪些路径能配，由各部署自己定。
- **保密级别升级**：目录从内部升到受限时要把这个目录的内容复制到新级别下（13.4）。已经回收的旧版本不用搬，回收反而让升级要搬的量变少。
- **受限目录**：`retention.prune` 操作记录里不写受限目录的原始路径，只写数量和清单哈希；`GET /retention` 对没权限读这个路径的人回 404，和读文件一样（13.5）。
