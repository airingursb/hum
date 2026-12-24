# 七、写入：草稿与合入

所有写入都走同一条路：开一个服务端的草稿 → 往草稿里交改动（每次生成一个修订） → 申请合入。合入时耗时的判断（逐文件三方合并、撞名检查）都放在事务外面做，事务里只对主线那一行做一次 CAS（比较并交换：编号没被别人抢先才写入），所以没有长时间持有的锁，也不需要排队。

```mermaid
flowchart TD
  open["开草稿<br>选基线、声明路径范围<br>返回别的草稿也在改哪些文件"]
  upload["传内容<br>1 MB 以内随交改动带上<br>更大的先传进这个草稿的暂存区"]
  change["交改动<br>每个文件带基线哈希<br>生成修订 r1、r2…"]
  reread["重读文件再改<br>hum cat 或 hum sync"]
  submit["申请合入：预检<br>修订号、钥匙、冲突、底下的草稿"]
  decide["读主线头 h，事务外逐文件判断<br>按路径的合并方式三方合并、撞名检查"]
  conflict["返回结构化冲突 409 MERGE_CONFLICT<br>草稿进「有冲突」，带下一步命令"]
  fix["agent 处理冲突<br>hum sync 或 hum resolve，生成新修订"]
  same["所有文件都和主线一样<br>不出新版本，200 unchanged: true"]
  cas["事务里对主线那一行做一次 CAS"]
  done["主线 +1<br>写变更集、发 changeset.merged 事件"]
  retry["被别人抢先<br>只重查 h 之后新合入碰过的文件"]
  moved["5 次都被抢先<br>409 REF_MOVED，带同一个幂等键重试"]

  open --> upload --> change
  change -->|"基线哈希对不上 BASE_MISMATCH"| reread
  reread --> change
  change --> submit
  submit --> decide
  decide -->|"合不上"| conflict
  conflict --> fix
  fix --> submit
  decide -->|"一个文件都不剩"| same
  decide -->|"合得上"| cas
  cas -->|"成功"| done
  cas -->|"影响 0 行"| retry
  retry -->|"最多 5 次"| decide
  retry -->|"用完"| moved
```

几个词先说清楚：

- **草稿**（draft）：服务端上的一份改动工作区，合入前只有主人（和有评审权的人）看得到。
- **修订**（revision）：往草稿里每交一次改动，修订号加 1（r1、r2…）。
- **基线**（base）：草稿开始时对着的那个版本；每个文件的**基线哈希**是"我改之前看到的内容"的哈希。
- **合入**（merge）：把草稿的改动变成主线上的一个新版本（一个变更集）。

本节的错误码名字以 `docs/errors.md` 为准（和第九节一致），第 7 节早先写法和现在名字的对照见 `docs/errors.md` 第七节，取舍见 docs/DECISIONS.md 的 D5。

## 7.1 草稿的状态

| 编号 | 状态 | 意思 | 能交改动吗 | 能合入吗 |
|---|---|---|---|---|
| 1 | 进行中 | 正在改 | 能 | 能（钥匙能合入、评审规则允许时） |
| 2 | 评审中 | 等人批 | 能（交了之后还是评审中，碰了的文件要重新批） | 审批齐了就能 |
| 3 | 可合入 | 当前修订的审批齐了，或规则允许自动过 | 能（交了之后按评审规则回到评审中或进行中） | 能 |
| 4 | 有冲突 | 合入或同步时有文件合不上，或底下的草稿变了合不上 | 能，但冲突的文件必须带"我在解决冲突" | 不能，先解决 |
| 5 | 已合入 | 记下 `merged_seq` | 终态 | 终态 |
| 6 | 已放弃 | 主动放弃 | 终态，30 天内可恢复 | 终态，30 天内可恢复 |
| 7 | 已过期 | 最后一次改动后 14 天没动 | 终态，30 天内可恢复 | 终态，30 天内可恢复 |
| 8 | 已并入父草稿 | 子草稿做完、改动已成为父草稿的一个修订 | 终态 | 终态 |

编号就是 `drafts.state` 的取值；接口里用英文名：`open`、`in_review`、`mergeable`、`conflicted`、`merged`、`abandoned`、`expired`、`folded`。v0.1 只会出现 1、4、5、6、7。

状态图（和下面的全表一一对应）：

```mermaid
stateDiagram-v2
  state "进行中 open" as open
  state "评审中 in_review" as in_review
  state "可合入 mergeable" as mergeable
  state "有冲突 conflicted" as conflicted
  state "已合入 merged" as merged
  state "已放弃 abandoned" as abandoned
  state "已过期 expired" as expired
  state "已并入父草稿 folded" as folded

  [*] --> open : 开草稿
  open --> open : 交改动，或同步无冲突
  open --> in_review : 申请评审，或要人批
  in_review --> mergeable : 当前修订的审批齐了
  in_review --> in_review : 交了新修订
  mergeable --> in_review : 交了新修订，或需人审目录发生自动合并
  open --> in_review : 需人审目录发生自动合并
  open --> conflicted : 合入、同步或跟上时合不上
  in_review --> conflicted : 合入、同步或跟上时合不上
  mergeable --> conflicted : 合入、同步或跟上时合不上
  conflicted --> open : 最后一个冲突解决，没申请过评审
  conflicted --> in_review : 最后一个冲突解决，申请过评审
  open --> merged : 合入成功
  in_review --> merged : 合入成功
  mergeable --> merged : 合入成功
  open --> folded : 子草稿并进父草稿
  in_review --> folded : 子草稿并进父草稿
  mergeable --> folded : 子草稿并进父草稿
  open --> abandoned : 主动放弃
  in_review --> abandoned : 主动放弃
  mergeable --> abandoned : 主动放弃
  conflicted --> abandoned : 主动放弃
  open --> expired : 14 天没动
  in_review --> expired : 14 天没动
  mergeable --> expired : 14 天没动
  conflicted --> expired : 14 天没动
  abandoned --> open : 30 天内恢复
  expired --> open : 30 天内恢复
  merged --> [*]
  folded --> [*]
```

状态转换（全表）：

| 从 | 到 | 什么时候 |
|---|---|---|
| （无） | 进行中 | 开草稿（7.2），包括叠草稿、子草稿、分叉 |
| 进行中 | 进行中 | 交改动（修订号 +1）；同步到新基线且没有冲突 |
| 进行中 | 评审中 | 申请评审；或申请合入但钥匙不能自己合入、或评审规则要求有人批 |
| 评审中 | 可合入 | 当前修订的审批齐了（每次审批后重算） |
| 评审中 / 可合入 | 评审中 | 交了新修订（申请过评审就自动回到评审中，不用再申请；没碰的文件，旧审批继续算数） |
| 进行中 / 可合入 | 评审中 | 合入时某个需人审的目录发生了自动合并：合出来的内容存成新修订，退回评审（7.4 第 7 步） |
| 进行中 / 评审中 / 可合入 | 有冲突 | 合入时有文件合不上；同步时有文件合不上；底下的草稿交了新修订或被放弃，跟过去时合不上（7.6） |
| 有冲突 | 进行中 / 评审中 | 最后一个冲突被解决（看 `review_requested` 回到哪个） |
| 进行中 / 评审中 / 可合入 | 已合入 | 合入成功（包括"内容没变"的合入，见 7.14） |
| 进行中 / 评审中 / 可合入（子草稿） | 已并入父草稿 | 子草稿并进父草稿成功（7.6） |
| 任何非终态 | 已放弃 | 主动放弃 |
| 任何非终态 | 已过期 | 后台任务：`expires_at` 到了（默认最后一次改动后 14 天） |
| 已放弃 / 已过期 | 进行中 | 30 天内恢复；恢复后基线不变，合入时照常判冲突 |

"能不能合入"每次合入时现算（审批、钥匙、冲突、底下的草稿），状态里的"评审中 / 可合入"只用来显示和发通知，不当判断依据。这样状态和实际情况对不上时也不会合错。

> **v0.1 的做法**：还没有评审规则（第十四节），"能不能合入"只看钥匙有没有 `merge` 这个操作（钥匙里存操作列表，`merge` 取代了早先设想的 `can_merge` 列，见 docs/DECISIONS.md 的 D6）。有 `merge` 的钥匙直接合；没有的钥匙申请合入，回 403 `MERGE_NOT_ALLOWED`，草稿状态不变，由一把有 `merge`、对这些路径有写权的钥匙用同一个接口执行合入（等于批准）。表里"钥匙不能自己合入就转成评审中"等 v0.2 做评审时再加，见 docs/DECISIONS.md 的 D11。

## 7.2 开草稿

请求（接口细节见第九节；接口路径都在 `/api/v1/` 下面，下文省略前缀）：

```
POST /drafts
Idempotency-Key: s_7f3a:12:1
{
  "base":  "main",                        // "main" (default) | "main@1030"; "main-green" is rejected in v0.1
  "stacked_on": null,                     // or "d_01JA..." to stack on another draft (7.6)
  "paths": ["/hum/internal/merge/", "/hum/api/openapi.yaml"],
  "title": "diff3: handle missing trailing newline",
  "ticket": "HUM-12"
  // later: "into": "parent" (child draft of stacked_on), "fork_from": "draft/d_01JB...@r3"
}
=> 201
{
  "draft_id": "d_01JF...", "state": "open", "rev": 0,
  "base": { "ref": "main", "seq": 1030, "requested": "main", "stacked_on": null, "stacked_on_rev": null },
  "paths": ["/hum/internal/merge/", "/hum/api/openapi.yaml"],
  "expires_at": "2027-01-02T09:41:07Z",
  "active_changes": [ ...see 7.9... ]
}
```

`paths` 是草稿声明要改的范围（文件，或以 `/` 结尾的目录前缀，不支持通配符），存在 `draft_scopes` 里。

| 步骤 | 做什么 | 失败时 |
|---|---|---|
| 1 | 验钥匙；来源（人、会话、模型、工单、标签）从钥匙上取，请求体里的 `ticket` 只在钥匙没带时才用 | 401 `UNAUTHENTICATED` / `KEY_EXPIRED` |
| 2 | 声明的范围必须落在钥匙能写的路径里（按当前规则） | 403 `PATH_FORBIDDEN` |
| 3 | 定基线。没写或写 `main` 取主线头，`main@N` 取指定版本，`stacked_on` 沿用底下草稿的基线（7.6）。v0.2 起，`base: "main-green"` 取声明路径所在仓的绿线指向的主线版本（7.10），声明的路径跨仓回 `INVALID_ARGUMENT`；`main-green/<仓>` 取指定仓的绿线。绿线尚未推进过就报错，不改用主线头。省略 `base` 仍取主线头（D3、D44） | v0.1 指定绿线回 400 `INVALID_ARGUMENT`。v0.2 绿线尚不存在、指定版本或底下的草稿不存在回 404 `NOT_FOUND`。底下的草稿已关回 409 `DRAFT_CLOSED` |
| 4 | 写 `drafts`、`draft_scopes`、操作记录、幂等记录 | — |
| 5 | 按声明的范围查活跃改动提示（7.9），放进响应 | 查不出来不影响开草稿 |

agent 默认基于主线头还是绿线：v0.1 默认主线头。基于绿线的好处是别人把主干打红了不连累你；代价是基线旧一点，合入时冲突略多。v0.2 已定：默认仍是主线头，要用绿线显式传 `base: "main-green"`（D44）；`base` 是字符串，加取值不破坏老客户端（见 docs/DECISIONS.md 的 D3）。

## 7.3 往草稿里交改动

### 先把内容传上去：按草稿分开的暂存区

最直接的做法是内容先按哈希存进对象存储，但这时还不知道它要挂到哪个目录、属于哪个保密级别（第 13.4 节：0 公开、1 内部、2 受限）。所以改成下面几步，上传的内容先挂在草稿下面（见 docs/DECISIONS.md 的 D12）：

| 步骤 | 做什么 | 为什么 |
|---|---|---|
| ① 问缺哪些 | `POST /drafts/{id}/uploads:check`，带（路径, sha256, 大小）。服务端先确认调用方对这个路径有写权，然后**只看这个草稿自己传过、已校验的内容**（`uploads` 里 state 3、4）：传过的回"不用传"，没传过的一律回"请上传"，不管库里别处有没有这份内容、是哪个保密级别。这个接口只读，不用带幂等键 | 钥匙只管一部分路径，库里别处的内容它不一定能读；"库里有就不用传"会把它读不到的内容的存在和本身都交出去（#94）。服务端内部照样去重（第③步），只是不告诉客户端。代价是库里已有的内容要再传一次，流量多一点（D41） |
| ② 传 | **1 MB 以内**：不单独传，交改动时直接放在请求里。<br>**100 MB 以内**：`PUT /drafts/{id}/uploads/{sha256}`，必须带 `Content-Length`。服务端边收边算 sha256 和 git sha1、判断是不是文本、zstd 压缩，写进 `staging/{draft}/{upload}`（v0.2 起是 `staging/l{级别}/{draft}/{upload}`，级别取草稿声明范围里最高的一档，13.4；登记在 `uploads` 表），不整份进内存。算出的哈希和声明的不一样 → 422 `HASH_MISMATCH`，删掉。<br>**100 MB 以上**（以后做；第一版单文件上限 2 GB）：服务端签 5 分钟有效的分块上传地址，客户端直传到同一个暂存区；传完通知服务端，后台读回去校验哈希 | 大文件不经过 humd 进程，不会把实例撑爆；客户端拿不到存储的凭据，只拿到"往这一个位置传这一个对象"的短期地址 |
| ③ 挂到路径上 | 交改动时把内容挂到具体路径，这时才知道级别，再从暂存区归档到 `blobs/l{级别}/…`：这个级别已经有同样的内容，就删掉暂存那份（内部去重）；没有就在存储里复制过去、登记 `blobs` | 解决"上传时还不知道要挂到哪个目录"的顺序问题 |
| ④ 回收 | （以后做）没挂上路径的暂存内容、过期草稿的内容，由回收作业标记，过了宽限期（建议 7 天）再删 | v0.1 不做垃圾回收，暂存区先只增不删 |

①的回答只当建议：客户端按「不用传」跳过上传后，交改动若回 422 `BLOB_MISSING` 列出的正是这份内容（服务端收紧 `new_blob` 只认本草稿的上传，见 #94；或检查和交改动之间内容被回收），`hum write` 就补传一次，再交一次改动。第二次换一个由第一次派生的幂等键（第一次的 `BLOB_MISSING` 是存下来的确定性结果，同一个键重发只会重放它；派生而不是随机，同一条命令带同一个 `--idempotency-key` 重跑仍然幂等）。只补一次，不循环。

一个改动的内容可以从四处来：

| 来源 | 写法 | 能用吗 |
|---|---|---|
| 请求里直接带 | `"content_b64"`（解码后 1 MB 以内） | 能 |
| 这个草稿传过的 | `"new_blob": "sha256:…"`，这个草稿的暂存区里有、已校验 | 能 |
| 库里已有的 | `"new_blob": "sha256:…"`，`blobs` 里已有、但这个草稿没传过 | **各级别都不能**，回 `BLOB_MISSING`：否则"不传也能交成功"本身就泄露了"这段内容存在"，也绕过了对来源路径的读权检查（#94、D41）。别的草稿传过的也不算 |
| 从另一个路径复制 | `"copy_from": {"path": "…", "version": "main@1030"}`，服务端先确认调用方能读那个路径 | 能（改名、还原旧版本都走这个） |

### 交改动的请求

```
POST /drafts/d_01JF.../changes
Idempotency-Key: s_7f3a:12:2
{
  "expected_rev": 2,
  "message": "handle files without trailing newline",
  "changes": [
    { "path": "/hum/internal/merge/diff3.go", "op": "modify",
      "base_blob": "sha256:1a2b...", "content_b64": "cGFja2FnZSBtZXJnZQ..." },
    { "path": "/hum/testdata/big.bin", "op": "add",
      "base_blob": null, "new_blob": "sha256:9e8f...", "mode": "file" },
    { "path": "/hum/docs/old.md", "op": "delete", "base_blob": "sha256:7a8b..." },
    { "path": "/hum/docs/new.md", "op": "add", "base_blob": null,
      "copy_from": { "path": "/hum/docs/old.md", "version": "main@1030" } },
    { "path": "/hum/scripts/run.sh", "op": "chmod", "base_blob": "sha256:5c6d...", "mode": "exec" }
  ],
  "attestations": [   // later (attestations table is not in v0.1)
    { "check": "go-test", "status": "pass", "watch": ["/hum/internal/merge/"], "summary": "ok 1.2s" }
  ]
}
=> 200
{ "draft_id": "d_01JF...", "rev": 3, "state": "open", "base_seq": 1030,
  "changed": [ ... ], "active_changes": [ ... ] }
```

`op` 只有四种：`add`、`modify`、`delete`、`chmod`（只改权限位）。`mode` 取 `file`、`exec`、`symlink`、`gitlink`。`base_blob` 改、删、改权限位时必填，新增时是 `null`（见 docs/DECISIONS.md 的 D13）。改名 = `delete` + 带 `copy_from` 的 `add`，改名关系由后台事后识别（`renamed_from`，v0.1 一直为空）。一次最多 1000 个文件（初值）。`attestations` 是 agent 在本机跑过的检查，记成"自己报的"证据（`self_reported = true`），可选，以后做。

### 服务端按顺序检查

| # | 检查 | 不过时 |
|---|---|---|
| 1 | 钥匙有效；每个路径都有写权（按当前规则）、级别不超过钥匙的上限；没超限流 | 401 `UNAUTHENTICATED` / `KEY_EXPIRED`；403 `PATH_FORBIDDEN`；429 `RATE_LIMITED` |
| 2 | 草稿是这个主体的、还没进终态 | 403 `OP_FORBIDDEN`；409 `DRAFT_CLOSED` |
| 3 | 每个路径都在草稿声明的范围里 | 422 `OUT_OF_DRAFT_SCOPE` |
| 4 | 路径规则：统一成 NFC（Unicode 的一种标准写法，服务端规范化，响应里回规范化后的路径）；不能有 `..`、控制字符；长度限制（6.2）；和草稿当前视图比，同一目录下折叠大小写后不能重名、同一个名字不能既是文件又是目录 | 400 `INVALID_PATH`；409 `CASE_COLLISION`；409 `FILE_DIR_CONFLICT` |
| 5 | 叠草稿：底下的草稿有了新修订还没跟上 → 先跟上（7.6），再往下检查 | 跟上时有冲突 → 409 `MERGE_CONFLICT`（草稿进"有冲突"） |
| 6 | 修订号：`expected_rev` 必须是最新修订 | 412 `REV_MISMATCH`：先拉最新的草稿再交（防两个进程同时往一个草稿里写） |
| 7 | 基线哈希：`base_blob` 必须等于这个路径在草稿当前视图里的内容（草稿里改过就看草稿；没改过就看底：叠在别的草稿上就看那个草稿，否则看基线版本） | 409 `BASE_MISMATCH`，返回现在的内容哈希。这一步保证 agent 不会覆盖它没看过的内容 |
| 8 | 这个路径在 `draft_conflicts` 里有没解决的冲突，改动却没带 `"resolve": true` | 409 `CONFLICT_UNRESOLVED`（解决冲突的写法见 7.5） |
| 9 | 内容能从上面四处之一拿到；不能用的来源（受限级别下"库里已有的"）当作没有 | 422 `BLOB_MISSING`，列出缺哪些 |
| 10 | （以后）密钥扫描在上传时已经做过：疑似密钥的内容可以进草稿，但合不进任何线 | — |

都过了，在一个事务里：

1. `UPDATE drafts SET rev = rev + 1, last_active_at = now(), expires_at = now() + 14 天 … WHERE draft_id = $d AND rev = $expected_rev`：草稿那一行也做一次 CAS，影响 0 行就是被别的进程抢先了，回 412 `REV_MISMATCH`。
2. 写 `draft_files`（有就更新，没有就插入；`base_blob` 记成第 7 步核对过的那个内容）、`draft_file_revs`、`draft_revisions`。
3. 带 `resolve` 的改动：删掉对应的 `draft_conflicts` 行；没有冲突了就把状态从"有冲突"改回去。
4. 申请过评审的，状态回到"评审中"。旧审批不用改：审批里记了每个文件当时的哈希，没碰的文件照样算数，碰了的自然不算（第十四节）。
5. 写 `attestations`（如果带了，以后）、`outbox`（`draft.revised`）、幂等记录、操作记录。

提交后，后台任务让叠在这个草稿上的草稿跟上来（7.6）。

## 7.4 合入算法

核心想法：耗时的判断放事务外，事务里只做一次 CAS。用一张表一步步写，再给一段照着写代码的伪代码。接口是 `POST /drafts/{id}/merge {rev}`（`hum submit`）。

| 步 | 做什么 | 为什么、要注意什么 |
|---|---|---|
| 0 | 幂等：同一个键重放直接返回上次的结果（7.7） | — |
| 1 预检 | 不加锁地查：修订号对得上；不是子草稿（子草稿走"并进父草稿"）；没有叠在还没合入的草稿上；没有还开着的子草稿；没有没解决的冲突；钥匙有 `merge`、对每个文件有写权（按当前规则）；评审满足（v0.1 只看钥匙）；线没冻结；改了 `.hum/merge.yaml` 里 `retention:` 段的草稿，v0.1 要钥匙带 `admin`（见 7.13）；（可选，默认关）基线落后主线不超过门槛；（以后）没有疑似密钥的内容、大小频率没超 | 任一不过直接返回对应错误码（`REV_MISMATCH`、`USE_FOLD`、`STACK_NOT_READY`、`CHILD_DRAFTS_OPEN`、`CONFLICT_UNRESOLVED`、`MERGE_NOT_ALLOWED`、`PATH_FORBIDDEN`、`REVIEW_REQUIRED`、`FROZEN`、`OP_FORBIDDEN`、`BASE_TOO_OLD`），不进后面的步骤。`BASE_TOO_OLD` 的门槛没定，v0.1 默认不开（见 docs/DECISIONS.md 的 D10） |
| 2 登记路径 | 草稿新增的路径、新出现的上级目录，在 `paths` 里登记（`ON CONFLICT DO NOTHING`） | 和版本无关，放事务外，让事务更短 |
| 3 读主线头 | 读 `refs`：头版本 h、计数 v（`refs.version`）、头哈希 | 不加锁 |
| 4 逐文件判断 | 一次批量查出草稿每个路径在 main@h 的内容 cur（6.10 Q1 批量版）。对每个路径 P，base = 草稿记的 `base_blob`，mine = 草稿里的新内容：<br>· cur == base → 用 mine（主线没动过这个文件）<br>· cur == mine → 把 P 从这次改动里去掉（两边改成一样了）<br>· 否则按 P 的合并方式合并（base, cur, mine）：成功用合并结果，失败记为冲突<br>"等于"指内容哈希和权限位都相等；权限位单独做一次三方判断（只有一边改了就用那一边的）。最后结果和 cur 完全一样的路径也去掉。`.hum/merge.yaml` 写错了在这一步发现，回 400 `INVALID_ARGUMENT` | 每个文件都拿 `base_blob` 和 cur 比，不靠"基线版本以来有没有人碰过"来偷懒：叠草稿的底合入时可能被自动合过，草稿记的 `base_blob` 不一定等于 main@base_seq（7.6），只有逐文件比才不会错 |
| 5 撞名检查 | 按"合入以后的样子"检查每个受影响的目录：当前有效的文件名和子目录名，折叠大小写后不能重复（新加 `Foo.ts` 而 `foo.ts` 还在 → `CASE_COLLISION`；新加文件 `bar` 而目录 `bar/` 下还有东西，或新加 `bar/baz.ts` 而文件 `bar` 还在 → `FILE_DIR_CONFLICT`）。这次一起删掉的不算（只改大小写的改名可以过） | 只查和新加的名字折叠后相同的那几项，走 `pv_live_name`、`dv_live_name` 两个索引；文件和目录在两张表，一个唯一索引管不了，所以在这里查。两个索引是最后一道防线 |
| 6 有冲突就停 | 有冲突 → 草稿进"有冲突"，写 `draft_conflicts`（对面是 main@h），发 `draft.conflict` 事件，返回 409 `MERGE_CONFLICT` 和结构化冲突（7.5） | 冲突不在服务端排队，退回写它的那个会话 |
| 7 自动合并的复查 | （以后，v0.1 没有评审）有文件是自动合出来的（第 4 步走了合并）：<br>· 这个路径的合并方式配了 `allow_auto_merge: false`（需人审目录、高风险目录）→ 把合出来的内容存成草稿的新修订（kind = 同步），草稿退回"评审中"，返回 409 `REVIEW_REQUIRED` 并列出这些文件<br>· 合出来的内容重新做密钥扫描；配了合入前检查的目录，在合并结果上重跑检查（证据的 `subject_kind = 3`） | 自动合出来的新内容没人看过、没扫过，不能直接进主线 |
| 7a 没有改动就不出版本 | 第 4 步去掉"和 cur 一样"的路径以后，如果一个文件都不剩：不建变更集、不动主线，草稿按"已合入、无改动"关掉（`merged_seq = h`、`merged_unchanged = true`），返回 200 和当前版本号 h，带 `"unchanged": true`（7.14） | 写入的内容和当前版本完全一样时不产生新版本，是通用规则 |
| 8 上传合并结果 | 合出来的新内容按哈希存进对应级别 | 按内容寻址，重试时重复传也没事；事务失败留下的没人引用的内容由回收作业清 |
| 9 算哈希 | 拼变更集记录（seq = h+1、`created_at` 定好），新哈希 = sha256(头哈希 ‖ 规范编码)（6.3） | 在事务外算 |
| 10 事务 | 见下面伪代码。CAS 失败（影响 0 行）→ 回滚，回到第 3 步，但只重新判断"h 之后新合入的变更集碰过的路径"（6.10 Q5），撞名检查对新的头重做一次；最多 5 次（初值，`core.MergeCASAttempts`），还不行回 409 `REF_MOVED` | 事务里只有写，估计每次 5～20 毫秒，上线后实测 |
| 11 提交后 | 各实例收到 `pg_notify` 刷新缓存；后台任务推 webhook、导出 git | 都是可以重做的后续动作 |

```
func Merge(ctx, draftID, rev, idemKey) (Result, error):
  // step 1: precheck, no locks
  d := loadDraft(draftID)
  check d.rev == rev                       else REV_MISMATCH
  check d.target_kind == IntoRef           else USE_FOLD            // reserved code, child drafts are later
  check d.stacked_on == nil                else STACK_NOT_READY
  check !hasOpenChildren(d)                else CHILD_DRAFTS_OPEN   // reserved code
  check !hasConflicts(d)                   else CONFLICT_UNRESOLVED
  check key.has("merge")                   else MERGE_NOT_ALLOWED   // draft state unchanged in v0.1
  check key.canWrite(all paths, current rules) else PATH_FORBIDDEN
  check reviewSatisfied(d, rev)            else REVIEW_REQUIRED     // v0.1: always true
  check !refFrozen(d.ref_id)               else FROZEN
  check !changesRetention(d) || key.has("admin") else OP_FORBIDDEN  // v0.1, see 7.13
  files := draftFiles(d)
  ensurePaths(files)                       // step 2, outside tx

  changed := allPaths(files)               // first attempt: decide every file
  for attempt := 1; attempt <= 5; attempt++ {
    h, v, headHash := readRef(d.ref_id)    // step 3
    cur := readAt(d.ref_id, h, changed)    // step 4: batch Q1 at main@h
    for p in changed {
      base, mine := files[p].base, files[p].new
      switch {
      case cur[p] == base: out[p] = asIs(mine)
      case cur[p] == mine: delete(out, p)
      default:             out[p], conflict[p] = mergeFile(ruleFor(p), base, cur[p], mine)
      }
    }
    collide := nameCheck(d.ref_id, out)    // step 5: against live rows, after applying out
    if len(conflict) + len(collide) > 0 {
      markConflicted(d, rev, "main@"+h, conflict, collide)   // step 6
      return 409 MERGE_CONFLICT
    }
    if auto := autoMergedNotAllowed(out); len(auto) > 0 {    // step 7, later
      saveAsNewRevision(d, out, kind=Rebase); setState(d, InReview)
      return 409 REVIEW_REQUIRED
    }
    if len(out) == 0 {                     // step 7a: nothing differs from main@h
      closeDraftNoChange(d, rev, h)        // state merged, merged_seq = h, merged_unchanged = true, no changeset
      res := {seq: h, unchanged: true, changeset_hash: null, dropped: allPaths(files)}
      saveIdempotentResult(idemKey, 200, res)
      return 200 res
    }
    putMergedBlobs(out)                    // step 8, content-addressed, safe to repeat
    cs := buildChangeset(d, rev, seq=h+1, parent=headHash, out)   // step 9
    cs.hash = sha256(headHash || encode(cs))

    tx := begin()                          // step 10
    n := tx.exec(`UPDATE refs SET head_seq=$h+1, head_hash=$hash, version=version+1
                  WHERE ref_id=$r AND version=$v AND NOT frozen`)
    if n == 0 {
      tx.rollback()
      if refFrozen(d.ref_id) { return 423 FROZEN }
      h2 := readRef(d.ref_id).head_seq
      changed = touchedSince(d.ref_id, h, h2, allPaths(files))   // Q5: usually empty
      continue                             // name check is redone on the new head anyway
    }
    tx.insertChangeset(cs); tx.insertChangesetFiles(cs)
    tx.closeIntervals(r, h+1, out)         // UPDATE path_versions SET to_seq=h+1 ... (close first)
    tx.openIntervals(r, h+1, out)          // INSERT path_versions (then the new rows)
    tx.applyDirDeltas(r, h+1, out)         // deepest directory first
    n = tx.exec(`UPDATE drafts SET state=5, merged_seq=$h+1, closed_at=now()
                 WHERE draft_id=$d AND rev=$rev AND state IN (1,2,3)`)
    if n == 0 { tx.rollback(); return 412 REV_MISMATCH }
    tx.exec(`UPDATE drafts SET stacked_on=NULL, stacked_on_rev=NULL, base_seq=$h+1
             WHERE stacked_on=$d AND target_kind=1`)   // drafts stacked on me now sit on main
    if touchesHumConfig(out) { tx.recompileRules(out) } // .hum/merge.yaml (merge + retention), .hum/policy.yaml
    tx.insertOutbox("changeset.merged", ...); tx.exec(SELECT pg_notify('hum_events', ...))
    tx.saveIdempotentResult(idemKey, 200, result)
    tx.appendAudit("draft.merge", ...)     // locks audit_chain_head, keep it last
    tx.commit()
    return 200 {seq: h+1, unchanged: false, changeset_hash: cs.hash,
                auto_merged: autoMerged(out), attempts: attempt}
  }
  return 409 REF_MOVED                     // not stored as the idempotent result; retry with same key
```

合入成功的响应里 `unchanged` 字段一直有（平时是 `false`），`attempts` 是这次用了几次 CAS；`dropped` 列出因为"两边已经一样"被去掉的路径（见 docs/DECISIONS.md 的 D29）。

v0.1 的限制：每个路径的合并方式（各仓 `.hum/merge.yaml` 编译出的规则）和这次草稿自己改的 `.hum/` 配置，每次合入只在预检时按当时的主线头算一次，第 10 步 CAS 失败回到第 3 步重来时不重新读。所以重来之前要是别人合入改了某个 `.hum/merge.yaml`，这次重新判断的文件仍按旧的合并方式合。很少见，先写明；以后可以在 h 越过了碰过 `.hum/` 路径的变更集时重新读规则。

### 目录区间怎么维护（第 10 步里的 applyDirDeltas）

1. 在事务外，按 main@h 的状态算好每个目录的变化：新加的文件让所在目录 `live_children` +1；删掉的文件 −1。目录在 h 时不存在、这次有新文件放进去 → 这个目录要新开区间，并让它的上级目录 +1（一路往上，直到遇到已存在的目录）。目录减到 0 → 要关掉它的区间，并让它的上级目录 −1（一路往上）。修改、只改权限位不影响计数。
2. 事务里从最深的目录往上做：关区间 `UPDATE dir_versions SET to_seq = h+1 WHERE … AND to_seq IS NULL`；开区间 `INSERT`（`from_seq = h+1`）；其余 `UPDATE … SET live_children = live_children + $delta`。
3. 能在事务外算，是因为 CAS 成功就说明主线还停在 h，算的时候用的状态就是写的时候的状态。

### 为什么这样是对的

| 问题 | 回答 |
|---|---|
| 为什么不会丢改动 | CAS 保证"第 4 步判断时看到的主线"就是"写进去时的主线"；中间有人合入了，这次作废重来。验收清单第 8 条（20 个进程同时合入，版本号连续、一个不丢）就是测这个。 |
| 为什么不是全局锁 | `refs` 那一行只在事务里的几毫秒被锁住；第 4 步可能要几十毫秒（要做三方合并时更久），这段时间不占锁。 |
| 撞名检查会不会有漏网 | 检查读的是"当前有效"的行，可能比 h 还新；如果比 h 新，CAS 一定失败、重来时再查一遍。CAS 成功就说明检查时看到的就是 h。两个部分唯一索引再兜一层。 |
| 热门文件 | 很多草稿同时改同一个文件（比如 `CHANGELOG.md`、知识库里多个写入方共同维护的一份分工表 JSON）时，靠按路径的合并方式消化（只追加、按 JSON 键合并）；合不上的退回给 agent，不在服务端排队。 |
| 不同的线 | 合进发布线和合进 main 各锁各的那一行，互不影响。 |
| 事务里还会失败吗 | 草稿在第 1 步之后又被交了修订（另一个进程）→ `UPDATE drafts … WHERE rev = $rev` 影响 0 行，整个事务回滚，返回 412 `REV_MISMATCH`。唯一索引撞了（理论上不该发生）→ 回滚，按撞名冲突返回，同时告警，因为说明第 5 步有 bug。 |

## 7.5 冲突：怎么分、怎么回给 agent、怎么解决

### 按路径配合并方式

每个仓顶层放 `.hum/merge.yaml`，跟着版本走、改它要评审；合入时编译进 `merge_rules`（6.8）。没写的默认按行三方合并（和 git 一样的 diff3），二进制直接算冲突。从上往下，第一条匹配的生效。

```yaml
# /hum/.hum/merge.yaml
rules:
  - paths: ["CHANGELOG.md", "docs/decisions/log.md"]
    strategy: append            # both sides only appended at the end: keep both, main's part first
  - paths: ["go.sum"]
    strategy: regenerate        # never auto-merge; send back with the command to rerun
    command: "go mod tidy"
  - paths: ["api/openapi.yaml", "migrations/**"]
    strategy: text
    allow_auto_merge: false     # any auto-merge here goes back to review
  - paths: ["**/*.png", "**/*.zip"]
    strategy: none              # both changed = conflict
  - paths: ["**/*"]
    strategy: text              # line-based three-way merge (diff3)
```

```yaml
# /kb/.hum/merge.yaml   (example knowledge-base repo written by many agents; paths are made up; json strategy is later)
rules:
  - paths: ["topics/*/owners.json"]
    strategy: json              # three-way merge by key; arrays aligned by the given field
    array_keys: { scopes: id }
  - paths: ["topics/*/timeline.md"]
    strategy: append
  - paths: ["**/*.md", "**/*.txt"]
    strategy: text
```

同一个文件里还可以写一段 `retention:`，按路径配"只保留最近几版"，和合并方式各自匹配、互不影响，写法和数据模型见 6.13，写入和合入上的影响见 7.13。

| 方式 | 怎么合 | v0.1 |
|---|---|---|
| `text` 按行三方合并 | diff3：base 到 cur、base 到 mine 的改动不重叠就都要，重叠就冲突。边角（末尾有没有换行、改了相邻的行、两边改成一样）一律以 CarterT27/scion 的 90 组标准答案为准。任一方不是文本 → 冲突 | 做 |
| `append` 只追加 | cur = base + X、mine = base + Y（两边都只在末尾加了东西）→ 结果 = base + X + Y；X 末尾没有换行就先补一个。草稿加的已经以主线加的整行开头（Y = X + Z，X 以换行结尾，比如草稿从主线拿过 X 再接着写）→ 结果 = base + Y，不重复 X。base 要么为空、要么以换行结尾，否则不算"只在末尾加"。不满足"只在末尾加"→ 退回按行三方合并。任一方是二进制或超过行合并的大小上限 → 整文件冲突，和 `text` 一样 | 做 |
| `regenerate` 重新生成 | 两边都改了就不合，冲突里带上 `command`，让 agent 在合好的其他文件上重新生成 | 以后 |
| `json` 按键合并 | 按键三方合并；数组按 `array_keys` 指定的字段对齐，没指定就整体比较 | 以后 |
| `ast` 语法树合并 | Go、TS 的"各追加一段"类冲突：import、独立函数、导出列表、路由、单测。用语法树判断两边加的是不是互不相干的节点 | 以后（更靠后） |
| `none` 不合 | 两边都改就冲突 | 做 |

为什么先做"按路径配方式"、语法树合并往后放：按路径配方式成本很低（只追加就几十行代码），却能解决最常见的热门文件问题；语法树合并要每种语言一套，还解决不了跨文件的语义冲突（一个草稿改了函数签名，另一个按旧签名新增了调用，两边都能合进去）。跨文件的问题合并算法管不了，靠两件事：绿线（7.10）；需人审和高风险目录在合并结果上重跑检查（7.4 第 7 步）。

### 冲突的种类

| 编号 | kind | 情况 | 处理 |
|---|---|---|---|
| — | — | 主线改了、草稿没改 | 不算冲突，草稿读到的就是主线的新内容 |
| — | — | 两边改成一样 | 不算冲突，这个路径从变更集里去掉 |
| — | — | 两边都改了，按方式能自动合 | 用合并结果；`changeset_files.merge_kind` 记下是怎么合的，评审能看到"这是自动合的" |
| 1 | `both_modified` | 两边都改了同一段（文本） | 冲突，带冲突段落 |
| 2 | `modify_delete` | 一边删了、一边改了 | 冲突（不自动选） |
| 3 | `add_add` | 两边都新增了同一个路径、内容不同 | 冲突 |
| 4 | `binary` | 二进制或软链，两边都改了 | 冲突 |
| 5 | `mode` | 两边把权限位改成不同的（内容另算；只有一边改权限位就用那一边的） | 冲突 |
| 6 | `regenerate` | 配了重新生成的文件两边都改了 | 冲突，带命令（以后） |
| 7 | `case_collision` | 合入后同一目录有两个折叠大小写后同名的项 | 冲突，带另一个路径 |
| 8 | `file_dir` | 同一个名字一个当文件、一个当目录 | 冲突，带另一个路径 |
| 9 | `stack_parent_gone` | 叠在上面的草稿，底下的草稿被放弃或过期，两边都改过的文件 | 冲突，让上面的草稿自己决定留不留底下那部分（7.6） |

编号就是 `draft_conflicts.kind` 的取值。

### 以结构化对象回给 agent

不往文件里插 `<<<<<<<` 标记（那是客户端在本机的事），服务端返回一个对象：哪个文件、哪几行、原来是什么、两边各改成了什么、对面是谁改的、下一步命令。agent 照着处理，再调"按某种方式解决"的接口。

```
HTTP/1.1 409 Conflict
{
  "error": {
    "code": "MERGE_CONFLICT",
    "message": "2 paths could not be merged into main@1042",
    "next": ["hum conflicts d_01JF...", "hum sync d_01JF..."],
    "retryable": false,
    "details": {
      "draft_id": "d_01JF...", "rev": 3, "base_seq": 1030, "against": "main@1042",
      "conflicts": [
        {
          "path": "/hum/internal/merge/diff3.go",
          "kind": "both_modified",
          "strategy": "text",
          "base":   "sha256:1a2b...",
          "target": "sha256:3c4d...",
          "draft":  "sha256:5e6f...",
          "target_changes": [
            { "seq": 1037, "author": "user:bob", "agent_session": "s_91c2...",
              "draft_id": "d_01JC...", "ticket": "HUM-9" }
          ],
          "hunks": [
            {
              "base_lines":   { "from": 40, "to": 42 },
              "target_lines": { "from": 40, "to": 43 },
              "draft_lines":  { "from": 40, "to": 41 },
              "base":   "if len(a) == 0 {\n\treturn b\n}\n",
              "target": "if len(a) == 0 {\n\treturn b, nil\n}\n\n",
              "draft":  "if a == nil { return b }\n",
              "truncated": false
            }
          ],
          "resolve": ["draft", "target", "content"]
        },
        {
          "path": "/hum/go.sum",
          "kind": "regenerate",
          "strategy": "regenerate",
          "command": "go mod tidy",
          "resolve": ["content"]
        },
        {
          "path": "/hum/docs/Readme.md",
          "kind": "case_collision",
          "other_path": "/hum/docs/README.md",
          "resolve": ["target", "content"]
        }
      ]
    }
  }
}
```

字段说明：

- `base` 是三方的共同祖先，`target` 是合进去的那一边（主线，或子草稿的父草稿），`draft` 是草稿自己。不用 git 的 ours / theirs，因为它们在 git 的 rebase 和 merge 里意思是反的，agent 常常分不清哪边是哪边（见 docs/DECISIONS.md 的 D9）。
- 行号从 1 开始，`from`、`to` 两头都含。冲突段落的文本超过一定长度只给行号、不给内容（`truncated: true`），agent 按行区间去读（第八节）。
- `resolve` 列出这个冲突能用的 `take` 取值（见下面"怎么解决"）。撞名冲突要改名时，没有单独的取值：用交改动把它改成别的名字（`delete` + 带 `copy_from` 的 `add`，带 `"resolve": true`）。
- 同样的内容也存在 `draft_conflicts` 里，`GET /drafts/{id}/conflicts`（`hum conflicts`）随时能再取，事件 `draft.conflict` 里也是这个对象。

### 怎么解决

| 做法 | 接口 | 服务端做什么 |
|---|---|---|
| 同步到新基线（最常用） | `POST /drafts/{id}/rebase` `{expected_rev, to: "main" \| "main@N"}`（`hum sync`；`main-green` 以后才认） | 对草稿改过的每个文件：新底的内容 cur 等于 `base_blob` → 不动；否则按方式合并：合得上就把 `base_blob` 改成 cur、新内容改成合并结果；合不上就写 `draft_conflicts`（`base_blob` 先不动）。草稿的 `base_seq` 挪到新版本，生成一个新修订（kind = 同步）。有冲突时新修订照样提交，草稿进"有冲突"，回 409 `MERGE_CONFLICT`。客户端拿到冲突后在本机文件里写冲突标记给 agent 改 |
| 按方式解决 | `POST /drafts/{id}/resolve` `{expected_rev, resolutions: [{path, take: "draft" \| "target" \| "content", content_b64 / new_blob / copy_from}]}`（`hum resolve`，命令行里 `content` 写作 `--take file`，意思是"用我本地这个文件"） | 对每个冲突路径：`base_blob` 改成冲突记下的 target（意思是"我已经看过对面的版本了"）；新内容按 `take` 定：`draft` 留自己的、`target` 用对面的（等于放弃这个文件上的改动，草稿里这一行删掉）、`content` 用给的新内容。删 `draft_conflicts` 行，生成新修订（kind = 解决冲突）。全解决了状态回去 |
| 交改动时顺带解决 | 交改动的条目里加 `"resolve": true` | 等于 `take = content`；基线哈希要对上草稿当前视图 |

为什么普通交改动不能顺手清冲突：agent 很可能拿着冲突前的旧文件直接再交一遍，那就把对面的改动悄悄盖掉了。必须明确说"我在解决"，而且解决时 `base_blob` 会换成对面的内容，下一次合入才不会再撞同一处。

## 7.6 叠草稿、从修订分叉、子草稿合进父草稿

`stacked_on` 这个字段三种用法共用，"跟上底下的草稿"也是同一套做法，区别见表。

| 项 | 叠草稿 | 子草稿 | 分叉 |
|---|---|---|---|
| 什么时候用 | A 改接口定义；B 写后端、C 写前端，都要基于 A 的改动 | 一个 agent 把活拆给几个子 agent，各开子草稿，做完合进父草稿，父草稿再整体合入 | 想试两种方案：从某个修订分出一个平行草稿，留一个、放弃一个 |
| 开法 | `"stacked_on": "d_A…"` | `"stacked_on": "d_P…", "into": "parent"`（以后） | `"fork_from": "draft/d_D…@r3"`（以后） |
| 字段 | `stacked_on` = A，`target_kind` = 1 | `stacked_on` = P，`target_kind` = 2 | `forked_from` = D、`forked_from_rev` = 3；`stacked_on`、`base_seq` 抄 D 在 r3 时的 |
| 看到的"底" | A 的当前样子 | P 的当前样子 | 和 D 无关了：复制 D 在 r3 时的文件状态（6.10 Q6），生成自己的 r1 |
| 做完合进哪 | 主线；A 没合入时 B 不能合（409 `STACK_NOT_READY`） | P：成为 P 的一个新修订，子草稿进"已并入父草稿" | 主线 |

### 跟上底下的草稿

1. A 交了新修订（事件 `draft.revised`）→ 后台任务找出所有 `stacked_on = A` 的草稿 B。B 下一次被操作时如果还没跟上，也会先当场跟上。
2. 对 A 这次改了、B 也改过的文件：base = B 的 `base_blob`，cur = A 的新内容，mine = B 的内容，按方式三方合并。合得上 → B 的 `base_blob` 改成 cur、新内容改成合并结果；合不上 → 写 B 的 `draft_conflicts`（`against = draft/A@r5`），B 进"有冲突"，事件推回 B 的会话。
3. A 改了、B 没改的文件：不用动，B 读的时候直接看到 A 的新内容。
4. B 的 `stacked_on_rev` 记成 A 的新修订号；有文件变了就给 B 生成一个新修订（kind = 跟上底下的草稿）。

| 底下的草稿 A 发生了什么 | 叠在上面的 B 怎么办 |
|---|---|
| A 合入成为 main@M | 在 A 的合入事务里：B 的 `stacked_on` 清空、`base_seq` = M。B 记的 `base_blob` 是 A 的内容；A 合入时如果某个文件被自动合过，主线上的内容和 A 的不一样，B 合入时会按 `base_blob` 正常三方合并，不会出错（这就是 7.4 第 4 步坚持逐文件比的原因） |
| A 放弃或过期 | B 的 `stacked_on` 清空、基线改成主线头。A 和 B 都改过的文件一律记成冲突 `stack_parent_gone`，让 B 自己决定留不留 A 的那部分；A 改了、B 没改的文件，B 看到的直接变回主线的内容（事件里写明哪些文件"变回去了"） |
| A 有冲突 | B 不受影响；A 解决冲突产生新修订后，B 照常跟上 |

### 子草稿并进父草稿

`POST /drafts/{子}/fold {expected_rev}`（`hum fold`，以后做），和合入同样的思路，只是 CAS 打在父草稿那一行上：

1. 预检：子草稿没有冲突、修订号对得上、已经跟上父草稿的最新修订；调用方能往父草稿交改动（和交改动同一套权限：父草稿主人的钥匙）。
2. 读父草稿的修订号 pr。
3. 对子草稿改过的每个文件：base = 子草稿的 `base_blob`，cur = 父草稿当前视图，mine = 子草稿内容，按 7.4 第 4 步同样判断。因为子草稿已经跟上，通常 cur == base，直接用 mine。
4. 事务：`UPDATE drafts SET rev = pr + 1 … WHERE draft_id = $父 AND rev = $pr`；写父草稿的 `draft_files`（父草稿原来没改过的文件，`base_blob` 填父草稿底里的内容）、`draft_file_revs`、`draft_revisions`（kind = 子草稿并进来，作者记子草稿的作者）；子草稿进"已并入父草稿"；发事件、写操作记录。
5. 父草稿的其他子草稿照常"跟上底下的草稿"。

父草稿还有开着的子草稿时，父草稿不能合入（409 `CHILD_DRAFTS_OPEN`，预留码）；可以先放弃子草稿，或把它们改成基于主线的普通草稿（`hum draft detach`，以后）。子草稿直接申请合入主线回 409 `USE_FOLD`（预留码）。

叠的层数：最多 4 层（初值，`core.MaxStackDepth`）。读草稿视图是逐层往下找，层数多了每次读都要多几次查询；实际协作里叠两三层已经很少见。

> v0.1 做叠草稿（周日 Airing 那一块）。子草稿和分叉的字段（`target_kind = 2`、`forked_from`、`forked_from_rev`）在 v0.1 的表里先定好、标成预留，功能放后面。

### v0.1 实现说明（`internal/core/pgcore/stack.go`）

| 事 | 做法 |
|---|---|
| 读 B 的视图 | 逐层往下拼：最底下那层草稿的 `base_seq` 上的主线 + 每层草稿自己的 `draft_files`，上层盖下层。B 的 `base_seq`、`ref_id` 在开草稿和每次跟上时从底下抄过来；读的时候以底层为准，所以底下 rebase 了而 B 还没跟上时，读到的也是对的 |
| B 的旧修订（`draft/B@r2`） | B 那一修订的文件盖在 A **当前**的样子上，不回溯 A 当时的修订（限制）。叠不叠、叠在谁上也按 B **现在**的 `stacked_on` 算：`draft_revisions` 里没有记 `stacked_on_rev`，所以 B 已经不叠了（A 放弃、过期或合入）以后再读 B 的旧修订，只看到 B 自己的文件盖在 B 现在的基线上，看不到当时 A 的文件（v0.1 限制） |
| 开叠草稿 | 底下的草稿要对调用方可见（看不到回 `NOT_FOUND`），要开着或有冲突（否则 `DRAFT_CLOSED`）；算上新的一层超过 `MaxStackDepth` 回 `INVALID_ARGUMENT`；`base` 参数忽略，`base_from` 抄底下的 |
| 什么时候跟上 | 只在 B 被操作时当场跟上：B 交改动之前（单独一个事务）、B 调 rebase（`POST /drafts/{B}/rebase`，`to` 只能空着或写 `draft/<A>`）。第 1 步的后台任务没做 |
| 跟上做什么 | 只看 B 自己改过、`base_blob` 和底下当前样子对不上的文件；已经有冲突且冲突里记的底下内容没变的，不重算。合得上的写成新行（和底下一样了就把这行去掉），合不上的写冲突（`against = draft/A@rN`，冲突表里只替换重算过的路径）。有文件变了才出 `follow_stack` 修订；`stacked_on_rev`、`base_seq` 每次都更新 |
| 交改动时跟上 | 跟上出了新修订，调用方带的 `expected_rev` 还是跟上之前的号也算对（每个文件照样按 `base_blob` 检查）；跟上出了冲突不让这次交改动失败，草稿进"有冲突"、结果里 `state` 是 conflicted，冲突的文件照常要先解决才能改。跟上时自动合并的文件放进结果的 `auto_merged`（`with_seq` 为 0，`with_ref` 是 `draft/A@rN`） |
| B 能不能合入 | `stacked_on` 不空就回 409 `STACK_NOT_READY`（`details.below` 是 A 的状态）。A 一合入，B 就不再叠着了，所以不会出现"A 已合入但 B 还挂着"的情况 |
| A 合入（含"内容没变"的合入） | 合入事务里把开着/有冲突的 B 的 `stacked_on`、`stacked_on_rev` 清空，`base_seq` = A 合入后的主线版本；不发事件、不出修订 |
| A 放弃或过期 | 同一事务里：B 不再叠着，`base_seq` = 主线头，`base_from` = 1；A 这一摞（含 A 底下的层）改过、B 也改过的文件写成 `stack_parent_gone` 冲突（base = B 记的 `base_blob`，target = 主线头上的内容，可选 draft/target/content）；只有 A 改过的文件直接变回主线。发 `draft.conflict`、`draft.state_changed`，操作记录 `draft.unstack` 的 detail 里列出变回去的文件（事件里没有这个字段） |
| A 底下还有 Z，A 放弃了 | 照上表 B 回到主线头，不改叠到 Z 上（按设计；以后可以考虑） |
| 恢复一个叠着的 B | 底下已合入：`base_seq` 改成那次合入的版本；底下已放弃或过期：按上表处理 |
| 草稿差异（`GET /drafts/{B}/diff`，不带 `against`） | 和底下草稿的当前样子比，只列 B 自己的改动 |
| 操作记录 | 跟上时有变化记 `draft.follow`；显式 rebase 记 `draft.rebase` |

## 7.7 幂等

agent 超时重试很常见：多 agent 写的仓里，常能看到说明一字不差、内容重复的提交，就是"请求其实成功了、客户端以为失败又发了一遍"。幂等保证同一个请求只生效一次。

| 规则 | 说明 |
|---|---|
| 哪些接口要带 | 所有写接口都要带 `Idempotency-Key` 请求头，没带回 400 `IDEM_KEY_REQUIRED`。上传内容按哈希寻址，天然幂等，不用带；只读的 POST（`uploads:check`、`files:batchGet`）也不用带 |
| 键怎么生成 | hum 命令行生成：在 agent 会话里是 `<会话号>:<第几轮>:<这一轮第几次写>`；人直接敲命令时是这次命令一个 ULID（一种按时间排序的 26 位 ID）。重试时用同一个键 |
| 记录怎么定位 | 按"人 + 方法 + 路由 + 键"算 `scope_hash`（6.7），请求体的 sha256 另存。方法和路由算进去，是因为同一个键用在两个接口上时（客户端 bug 或键撞了），不能把另一个接口的结果返回去 |
| 同键同请求体 | 直接返回当时的状态码和结果，响应头带 `Idempotent-Replayed: true` |
| 同键不同请求体 | 422 `IDEM_KEY_REUSED`：客户端 bug，换键 |
| 保留多久 | 统一 14 天，和草稿过期时间一样长（`core.IdempotencyTTL`，见 docs/DECISIONS.md 的 D1） |

处理流程：

1. 收到写请求，`INSERT … (state = 处理中, locked_until = now() + 10 秒) ON CONFLICT DO NOTHING`；请求还在跑就每 1/3 租约把 `locked_until` 往后续，所以慢请求不会被抢，进程死了 10 秒内就能被接手。
2. 插进去了 → 正常处理。**业务写入和"已完成 + 结果"在同一个事务里提交**，所以"写成功了但幂等记录没记上"不会发生（见 docs/DECISIONS.md 的 D21）。
3. 没插进去（已有记录）→ 请求体哈希不一样，回 422 `IDEM_KEY_REUSED`；已完成，回放结果；处理中且没过 `locked_until`：先在服务端等一会儿（每 200 毫秒看一次，最多一个租约再多 2 秒；进程在关停时不等），等到对方做完就回放结果、等到租约过期就接手，还没结果才回 409 `IDEM_IN_PROGRESS` 带 `Retry-After`（12-23 起；之前是立刻回 409）。这样实例被杀后客户端换个实例重发，不处理 409 也能拿到结果；处理中但过了期（上一次处理的进程死了），用 `UPDATE … WHERE locked_until < now()` 抢过来重新处理。
4. 哪些结果存下来当"最终结果"：2xx（包括"内容没变"的合入，7.14），和重放也会得到同样结果的 4xx（权限不够、基线对不上、冲突）。**不存**：409 `REF_MOVED`、409 `IDEM_IN_PROGRESS`、429 `RATE_LIMITED`、5xx。这些情况删掉占位行，客户端带同一个键重试时会重新处理。

## 7.8 后台程序直接提交

> v0.2 做（#84，D45）。v0.1 往主线写只有"开草稿 → 交改动 → 合入"这一条路，`drafts.kind = 2`（临时草稿）先在表里留着。

后台程序（比如一个知识库仓里定时建档、登记、回写结果的程序）不想管草稿，用 `POST /commit` 一次请求完成：服务端建一个临时草稿（`kind = 2`）、交改动、按规则判、马上合入，一个幂等键管三步。

```
POST /commit
Idempotency-Key: kb-indexer:wq_88213
{
  "ref": "main",
  "base": "main@1030",              // the version the caller read; default = head
  "message": "kb: register design doc for HUM-12",
  "ticket": "HUM-12",
  "on_conflict": "keep_draft",      // "keep_draft" (default) | "abandon"
  "changes": [ { "path": "/kb/topics/foo/owners.json", "op": "modify",
                 "base_blob": "sha256:...", "content_b64": "..." } ]
}
```

- 前提：钥匙对这些路径有 `write` 和 `merge`，写入还要过级别和 agent 条件（13.3、4.4 的 CanWrite，和开草稿一样在建临时草稿之前判，不过就 403 `PATH_FORBIDDEN`，什么都不建）。不加新的 op：能走这条的钥匙本来就能三步走完，没多给权力。v0.5 有评审规则（第十四节）以后，还要规则允许这个主体免评审，否则回 `REVIEW_REQUIRED`、草稿留在"评审中"。
- `changes` 和 `POST /drafts/{id}/changes` 的一样（同样最多 1000 条），只有一处不同：临时草稿在这次请求之前不存在、没有上传，按 D41 `new_blob` 一律回 422 `BLOB_MISSING`。内容只能内联（单个文件解码后 ≤ 1 MB，整个请求在服务端上限内）或 `copy_from`，大文件走三步（开草稿、上传、合入）。`resolve: true` 回 400 `INVALID_ARGUMENT`：临时草稿还没有冲突可解。草稿的范围自动取 `changes` 里的路径；标题取 `message` 的第一行（最多 200 个字符），变更集的说明用完整的 `message`。
- `base` 是调用方读文件时的版本：`base_blob` 对着它核，对不上回 409 `BASE_MISMATCH`，临时草稿放弃。之后主线上别人改过同一个文件，合入时照常三方合并（7.4），不是直接报基线对不上。
- 合入成功：200，返回合入的结果加 `draft_id`。内容和主线一样时照 7.14 回 `unchanged: true`、`seq` 是当前头，不出变更集。
- 合不上：409 `MERGE_CONFLICT`，details 照 9.4，另带 `draft_state`。默认（`keep_draft`）临时草稿进"有冲突"、14 天过期，调用方或人可以接着 `hum conflicts`、`hum resolve`、`hum submit`；`on_conflict: "abandon"` 就放弃，`draft_state` 是 `abandoned`，`next` 是 `hum draft restore <草稿>`（冲突照样记下，恢复后能看到、接着解决）。两种情况这个草稿都离开了这次提交，从此是草稿主人的普通草稿，同一个键以后再用也碰不到它。
- 崩溃和重试：三步各自一个事务，和现有代码一样。临时草稿的 `commit_scope` 记下这次请求的幂等记录（`scope_hash`），`kind = 2` 里唯一；`commit_request` 记下请求本身的哈希。重试时先按 `commit_scope` 找回上次的临时草稿：还是 rev 0 就写入，写过了就直接合入。所以进程在写完、合入之前退出，同一个键重发，最后也只有一个临时草稿，主线只 +1。
  - 这两列只在提交"进行中"时有值：合入、内容没变、合不上（留下或放弃）、出错放弃、过期、被人手动放弃或恢复，都在同一个事务里清掉。所以按 `commit_scope` 找到的一定是还在进行中的草稿，不会是已经交给人处理的冲突草稿。
  - 同一个键、请求体不一样（幂等记录因为可重试的错误被释放了，或者过期了，键又拿来发别的内容）：哈希对不上，上次那个进行中的临时草稿放弃（不发事件，能恢复），另开一个新的，合入的是这次的内容。放弃老草稿在同一个事务里记一条操作记录 `draft.abandon`，记在这次请求的调用方名下、带这个幂等键，`detail` 带 `draft`、`from`、`to` 和 `reason: request_changed`。
  - 幂等记录已经有了最终结果时又调到核心（接入层本来会直接回放）：什么都不建，回 `IDEM_IN_PROGRESS`。
  - 另一个带同一个键的请求接手了（前一个的租约过期）、把草稿推进了或者已经合完（`REV_MISMATCH`、`DRAFT_CLOSED`）：前一个回 `IDEM_IN_PROGRESS`（可以重发，重发拿到存下的结果），不动草稿。两个请求同时都没找到草稿、同时建，后建的撞上唯一约束，就接着用先建的那个；先建的那个请求体不一样（同一个键、不同请求体同时到）时，后建的回 `IDEM_IN_PROGRESS`，不放弃先建的草稿，不然两个请求会互相放弃对方的草稿，谁也合不进去。
  - 幂等记录已经没了（过期，或者被释放）以后，同一个键、同样的请求体再发：上次的结果已经查不到，按新请求处理，另开一个临时草稿再跑一遍。上次已经合入时：`base` 写的是调用方当时读的版本（`hum commit` 就这么发），同样的改动在三方合并里遇上自己，回 `unchanged: true`，主线不动；`base` 用默认的当前头，`base_blob` 对不上，回 409 `BASE_MISMATCH`，新开的临时草稿放弃。这不是毛病：一个键只在幂等记录还在的 14 天里保证只生效一次，过了这个时间要重放，先重新读、换新键。
  - 没有幂等记录（直接调核心，比如测试；接口的写请求一定带键）时两列都不填：没有键就没法续做，这个临时草稿从一开始就不算"进行中"。中途失败留下的草稿是主人的普通草稿，能写、能放弃，进活跃改动提示，过期照常发事件。
- 临时草稿一离开"打开"状态，这次请求的最终结果就在同一个事务里存进幂等记录：合入成功、内容没变、留下冲突、放弃都是。写入或合入因为确定的原因失败（`BASE_MISMATCH`、`FROZEN`、`PATH_FORBIDDEN` 这类 4xx），临时草稿放弃、错误存成结果、操作记录记一条失败的 `commit`，也在一个事务里；主线没动，也不发事件（这个草稿从没公布过）。`REF_MOVED`、5xx 不是最终结果，草稿留着等重试。
- 进行中只有这次提交能写：`commit_scope`、`commit_request` 还有值时，临时草稿只由这次 `POST /commit`（同一个键、同样请求体的重试也算）写入、合入。别人经普通草稿接口改它（交改动、上传、改范围、同步、解决冲突、合入、放弃、恢复，或者开一个叠在它上面的草稿），不管是不是建它的那把钥匙、是不是管理员，一律回 423 `FROZEN`，`details` 是 `ref: draft/<草稿>`、`reason`，`next` 是 `hum draft show <草稿>`，草稿不动。草稿离开这次提交（留下冲突交给主人等，两列清掉）以后，这些接口照常能用，主人可以接着解决、合入。读（`GET /drafts/{id}`、差异、冲突）不受影响。用 `FROZEN` 不加新码：423 就是"暂时锁住"，退出码 7 是"等状态变化"；`DRAFT_CLOSED` 说草稿已关闭、`OP_FORBIDDEN` 说钥匙缺权限，都会让调用方去恢复草稿或换钥匙，走错路。
- 列表：`GET /drafts` 不带 `kind` 时，临时草稿只在没合入、没放弃时出现（留下来的冲突草稿照常列，后台程序一天几百次成功的写入不进"已合入"列表）；`kind=commit` 只列临时草稿，`kind=draft` 只列普通草稿。`GET /drafts/{id}` 带 `kind`。
- 事件：成功只发 `changeset.merged`（带 `draft_id`）；内容没变、冲突时放弃发 `draft.state_changed`；留下冲突只发 `draft.conflict`。不发 `draft.created`、`draft.revised`，免得刷屏。进行中的临时草稿不进活跃改动提示，进程退出后没人重试、放到过期也不发 `draft.state_changed`（它从来没被宣布过）。操作记录只有合入（或失败）那一步记一条 `commit`，建草稿和写入不单独记，被拒也只记一条；写入照常留一个修订，带幂等键。例外是同一个键换了请求体时放弃老草稿的那一条 `draft.abandon`（见上）。
- 设计稿原来的 `on_behalf_of` 要预留的 `act_for` 权限，v0.2 不收（带了回 400 `INVALID_ARGUMENT`），做 `act_for` 时再加。
- 和已有写入队列的对应：很多团队的后台程序原来就有一个写入队列，每一行是"整份文件 + 读的时候的基线提交 + 写入号"，对上来就是 `changes` + `base` + `Idempotency-Key`。
- 后台程序写的数据建议分三类（建议，待接入方确认，见第 15.11 节和 docs/DECISIONS.md 的 D34）：沉淀和流水（每轮的讨论摘要、时间线、会议纪要）留在 hum、完整保留历史，走这条、配"只追加"；别处有原件的副本（外部文档的快照、从别的系统同步来的字段、由配置生成的文件）和登记记录进接入方自己的数据库，其中必须以文件给 agent 读的副本走这条、配"只保留最近 1 版"（6.13）。
- 后台程序反复写同样内容时，按 7.14 不产生新版本，调用方拿到 `unchanged: true` 就知道这次不用往下游通知。

## 7.9 活跃改动提示

因为所有进行中的草稿都在服务端，hum 能做到 git 做不到的事：开工时就告诉你"这个文件另一个草稿也在改"。**只提示、不拦人**，提示带过期时间。

| 项 | 怎么做 |
|---|---|
| 什么时候给 | 开草稿时（按声明的范围）；交改动后（按这次改的文件）；读文件时（读接口的 `hints` 默认是 true，命令行也默认带）；`hum status`；单独查用 `GET /active-changes?paths=…` |
| 算哪些草稿 | 状态是进行中、评审中、可合入、有冲突的，且最近活跃时间在有效期内（`last_active_at` 加有效期没过）。两路：改过这些文件的（`draft_files`）；声明的范围盖住这些路径、或落在我声明的范围里的（`draft_scopes`）。查法见 6.10 Q7 |
| 给什么 | 响应里的 `active_changes` 字段（见下面的例子）：草稿号、标题、主人、会话、工单、修订号、状态、是"已经改了"还是"只是声明了范围"、最近活跃时间、提示的过期时间 |
| 有效期 | 初值 2 小时（`core.ActiveHintTTL`）：对方 2 小时没动静就不再提示（它的草稿还在，只是不打扰你）。见 docs/DECISIONS.md 的 D14 |
| 权限 | 只提示调用方能读的路径；对方草稿的标题、工单也只在这种情况下给 |
| 粒度 | 先做到文件级和声明的目录级。行级要每次交改动都算 diff，以后看值不值 |

```
"active_changes": [
  {
    "path": "/hum/internal/merge/diff3.go",
    "draft_id": "d_01JC...", "title": "diff3: speed up hunk search",
    "owner": "user:bob", "agent_session": "s_91c2...", "ticket": "HUM-9",
    "rev": 4, "state": "open",
    "how": "modified",                    // "modified" | "declared"
    "scope": null,                        // the declared prefix when how = "declared"
    "last_active_at": "2026-12-19T09:41:07Z",
    "expires_at":     "2026-12-19T11:41:07Z"
  }
]
```

为什么不学 Lit 的硬锁（它让一个 agent 锁住文件一段时间）：agent 中途挂了，锁就卡住别人，到期前谁也动不了。hum 只借它"提示带过期时间"这一点。冲突真发生了，合入时照常判、退回去。

## 7.10 绿线怎么推进

绿线 `main-green` = 最近一个通过所有必需检查的主线版本。它是 `pointers` 表里的一行，只往前挪。

| 项 | 做法 |
|---|---|
| 必需检查在哪配 | 每个仓各算一条绿线。作业读取主线头上这个仓的 `.hum/review.yaml` 的 `green_checks`，每项检查有名称和关注的路径。没有配置检查的仓没有绿线 |
| 写入证据 | `POST /drafts/{draft_id}/attestations` 指定受检修订 `rev`，服务端从该修订取基线。`POST /attestations` 指定受检版本 `main@N`。两者都要求 `Idempotency-Key`。钥匙缺少 `attest` 返回 403 `OP_FORBIDDEN`，有任一 `watch` 项超出钥匙范围就返回 403 `PATH_FORBIDDEN` |
| 写入事务 | 提供了 `view_hash` 就核对受检内容（14.6）。校验通过后，在同一个事务里插入证据、`attestation.added` 事件、`attestation.add` 操作记录和幂等记录 |
| 哪些结果能推进绿线 | 只看这个仓在主线版本上的 CI 结果（`repo_id` 是这个仓、`subject_kind = 2` 且 `self_reported = false`）。同一版本同一检查有多次结果时取最新一条，记录都保留。`error` 和 `skipped` 既不延长也不截短有效区间 |
| 通过结果在哪些版本有效 | 从检查通过的版本起，到下次修改该检查配置所列路径的前一版为止。若期间该检查在 `main@N` 判为 `fail`，上次通过的有效区间就截止在 N 的前一版。即使路径没变，N 也不能成为绿线 |
| 何时计算 | 主线新增证据或变更集后，humd 调用 `AdvanceGreen`。事务开始时先续租 `green-advance`，失去租约就回滚，向作业返回 `ErrGreenLeaseLost` |
| 怎样推进 | 每个仓分别把各项必需检查的有效区间取交集。在交集里选出比这个仓当前绿线新且不超过主线头的最大版本。没有这样的版本就不动。首次推进插入这个仓的 `pointers` 行，以后按 `version` 比较并交换。事务同时在 `reason` 中记录证据编号，每推进一个仓写一条 `ref.green_advanced` 事件和 `app:humd` 的 `pointer.move` 操作记录。只有这个作业能推进，管理员也不能手动改 |
| 和回收的先后 | 推进作业上线之前，6.13 的回收作业要先能保护各仓绿线指向的版本 |
| 失败了怎么办 | 某项检查在 main@N 失败、上一次通过是 main@M：在 M 和 N 之间、碰了它关心路径的变更集上二分，找出第一个坏的；再按目录配置生成回滚草稿或通知作者的会话（第十四节） |
| 草稿怎么用绿线 | 开草稿时 `base: "main-green"`（声明路径所在仓的绿线）或 `main-green/<仓>`；合入时照常对主线头合并（7.4），绿线只是开工的起点 |

> v0.1 不建这两张表（D25），传 `main-green` 返回 400 `INVALID_ARGUMENT`（D3）。v0.2 的[契约草案](../DECISIONS.md#d44-绿线与验证证据v02)只约定证据读写和绿线推进，自动二分与回滚另见 14.9。

## 7.11 吞吐估算，为什么不上单写入者排队器

| 项 | 数 | 怎么来的 |
|---|---|---|
| 事务耗时 | 每次 5～20 毫秒 | 估计，上线后实测 |
| 单条线上限 | 每秒 50～200 次合入 | 估算：1 秒 ÷ 每次 5～20 毫秒 |
| 设计峰值 | 每秒 10 次 | 第 1.4 节的设计目标：每天 3 万次合入，平均每秒 0.35 次，按 30 倍留峰值（假设） |
| 被抢先的概率 | 约 4 成 | 推算：第 3 步到第 10 步约 50 毫秒，每秒 10 次合入时，这段时间里有别人合入的概率 |
| 平均每次合入跑几次事务 | 约 1.6 次 | 推算：被抢先后只重查新合入碰过的路径，几乎都碰不上，只需要再跑一次事务 |

实际部署的量各家不一样，多数团队远到不了设计峰值；按自己的量重新估（第 1.4 节）。

有一种建议是一开始就上"单写入者排队器"（所有合入交给一个进程按顺序做）。不采纳，理由：

1. 提这个建议时估的写入量远低于设计峰值，按那个量抢一行根本不是问题，和"要排队"前后矛盾。
2. 单写入者在多实例下还要选主（谁是那个写入者、它挂了谁接），比一行 CAS 复杂得多，周末做不完也审不动。
3. 它担心的真风险是"同一个库里别人的长事务卡住 `refs` 那一行的回收"。这个风险成立，但排队器解决不了它（排队器照样要更新那一行）。要做的是：hum 的库建议单独一个实例；和别人共用时，所有账号都设空闲事务超时，并监控回收落后量（第十六节）。

真到了重试率长期很高（信号：长期超过 30%，初值），先上"批量合入"：后台任务把同一时刻互不冲突的几个草稿放进一个事务里合，每个草稿还是各自一个变更集。排队器作为再往后的手段留着。

## 7.12 这一节用到的错误码

每个错误码都配一条能照抄的下一步命令（学 Lit）。返回格式和完整错误码表以第九节和 `docs/errors.md` 为准，这里只列写入相关的；命令名以第十节为准。名字按第九节统一，第 7 节早先的几个名字（`PATH_INVALID`、`FILE_DIR_COLLISION`、`STACK_PARENT_OPEN`、`REF_FROZEN`、`IDEMPOTENCY_KEY_REUSED`、`IDEMPOTENCY_IN_PROGRESS`、`BLOB_NOT_UPLOADED`、`NEEDS_REVIEW`）已经改掉，对照见 `docs/errors.md` 第七节，取舍见 docs/DECISIONS.md 的 D5。

| 码 | HTTP | 意思 | 下一步命令 | v0.1 |
|---|---|---|---|---|
| `INVALID_ARGUMENT` | 400 | 参数不对，比如 v0.1 不认的版本名 `main-green`；合入的草稿里 `.hum/merge.yaml` 写错了（details 指到哪一行） | `hum <命令> --help` | 是 |
| `INVALID_PATH` | 400 | 路径不合规则（有 `..`、控制字符、超长，或不在任何仓下面） | `hum help paths`，按返回的原因改路径 | 是 |
| `IDEM_KEY_REQUIRED` | 400 | 写请求没带幂等键 | 用命令行（会自己带） | 是 |
| `PATH_FORBIDDEN` | 403 | 钥匙没有这个路径的权限（响应里写缺哪条） | `hum key show` 看自己的范围，找签发人 | 是 |
| `OP_FORBIDDEN` | 403 | 钥匙没有这个操作；v0.1 里改了 `retention:` 段的草稿，合入要带 `admin` 的钥匙 | `hum key show` | 是 |
| `MERGE_NOT_ALLOWED` | 403 | 钥匙有 `write` 没有 `merge`，却去合入；v0.1 草稿状态不变 | 请有合入权的人跑 `hum submit <草稿> --rev <修订号>` | 是 |
| `BASE_MISMATCH` | 409 | 交改动时基线哈希对不上（返回现在的哈希） | `hum cat <路径> --ref draft/<草稿>` 重读后再改；或 `hum sync <草稿>` | 是 |
| `BASE_TOO_OLD` | 409 | 基线落后主线太多；门槛没定，v0.1 默认不开 | `hum sync <草稿>` | 是（默认关） |
| `MERGE_CONFLICT` | 409 | 合入、同步或跟上底下草稿时有文件合不上（带结构化冲突） | `hum conflicts <草稿>`，然后 `hum sync` / `hum resolve` | 是 |
| `CONFLICT_UNRESOLVED` | 409 | 还有冲突没解决就合入，或改冲突文件没说"在解决" | `hum resolve <草稿> <路径> --take draft\|target\|file` | 是 |
| `CASE_COLLISION` | 409 | 只差大小写（或 Unicode 折叠后一样）的同名 | 改名，或 `hum resolve <草稿> <路径> --take target` | 是 |
| `FILE_DIR_CONFLICT` | 409 | 同一个名字一边当文件、一边当目录 | 同上 | 是 |
| `REF_MOVED` | 409 | CAS 重试 5 次都被抢先 | 稍等后带同一个幂等键重试：`hum submit <草稿>` | 是 |
| `DRAFT_CLOSED` | 409 | 草稿已经合入、放弃或过期 | `hum draft show <草稿>`；`hum draft new`；30 天内可 `hum draft restore <草稿>` | 是 |
| `STACK_NOT_READY` | 409 | 叠在还没合入的草稿上；或底下的草稿有更新还没跟上 | `hum draft show <底下的草稿>`，等它合入 | 是 |
| `IDEM_IN_PROGRESS` | 409 | 同一个键的上一次请求还在处理（带 `Retry-After`） | 按 `Retry-After` 等一下，用同一个键重试 | 是 |
| `REV_MISMATCH` | 412 | `expected_rev` 不是最新修订：另一个进程先写了 | `hum draft show <草稿>` 拿最新修订号再交 | 是 |
| `IDEM_KEY_REUSED` | 422 | 同一个键、请求体不一样 | 客户端 bug：换一个键 | 是 |
| `BLOB_MISSING` | 422 | 引用的内容没传到这个草稿 | 重新 `hum write <路径> --draft <草稿>`（命令行会自动补传） | 是 |
| `HASH_MISMATCH` | 422 | 上传的内容算出来的哈希和声明的不一样，传坏了 | 重新上传 | 是 |
| `OUT_OF_DRAFT_SCOPE` | 422 | 改动不在草稿声明的范围里 | `hum draft scope <草稿> --add <前缀>` | 是 |
| `FROZEN` | 423 | 这条线被冻结；或者草稿是 `POST /commit` 还在进行中的临时草稿（7.8） | `hum refs` 看原因，等解冻；临时草稿用 `hum draft show <草稿>`，等那次提交结束 | 是 |
| `REVIEW_REQUIRED` | 409 | 评审没满足，或需人审目录发生了自动合并（已退回评审） | `hum review request <草稿>` | 预留（第十四节） |
| `CHILD_DRAFTS_OPEN` | 409 | 还有开着的子草稿 | `hum draft list --parent <草稿>` | 预留 |
| `USE_FOLD` | 409 | 子草稿不能直接合入主线 | `hum fold <子草稿>` | 预留 |

## 7.13 保留策略和写入、合入

"只保留最近几版"（6.13）是存法，不是写法：**写入和合入一点都不变**。下面逐项写清楚为什么不变、哪里顺带要做什么。

| 环节 | 有没有影响 | 说明 |
|---|---|---|
| 开草稿、交改动 | 没有 | 交改动带的是"我改之前看到的内容哈希"（7.3）。这类路径读到的一般是最新一版，最新一版永远留着 |
| 合入算法（7.4） | 没有 | 第 4 步要的三样：主线头的内容（最新一版，永远留）、草稿记的基线内容（草稿引用着，回收时不删）、草稿的新内容。撞名检查看的是"当前有效"的行，回收只删已经结束的旧区间，碰不到。比较并交换、重试、事件都不变 |
| 合并方式 | 没有 | 两段配置各自匹配：一个路径可以是"只追加"合并 + "只保留最近几版"。讨论摘要、时间线这类追加文件通常两样都配 |
| 基线很旧的草稿 | 没有 | 回收作业不回收"还开着的草稿的基线版本上仍有效的那一版"（6.13 回收第 2 步），所以草稿视图里没改的文件照样能读到基线那一版；草稿关了以后才会被回收 |
| 改 `.hum/merge.yaml` 的那次合入 | 多一步 | 在合入事务里把 `retention:` 段编译进 `retention_rules`，在 `retention_rule_sets` 记一行（和重编译合并规则是同一步，见 7.4 伪代码的 `recompileRules`）。写错了这次合入回 400 `INVALID_ARGUMENT`（details 带文件、行号、字段、原因）。`retention:` 段有改动的草稿按"只认人批"处理（6.13）：v0.1 没有评审，合入时比较草稿和主线上这一段编译后的结果，不一样就要求钥匙带 `admin`，没有回 403 `OP_FORBIDDEN`（`need: admin`）；只改 `rules:` 那一段不受影响（见 docs/DECISIONS.md 的 D30） |
| 后台程序直接提交（7.8） | 没有 | 这类路径主要就是后台程序在写，照常 `POST /commit`，带幂等键和基线哈希 |
| 幂等、操作记录、事件 | 没有 | 每次写入照常记幂等、记操作记录、发 `changeset.merged`；回收作业另外发 `retention.pruned`（第十五节，v0.2） |

### 后台回收作业放在哪一版

| 版本 | 做什么 | 为什么 |
|---|---|---|
| v0.1（这个周末） | 解析 `retention:` 段、合入时校验和编译；建 `retention_rule_sets`、`retention_rules`、`pruned_ranges`、`retention_progress` 四张表和 `blobs` 的两列（`reclaim_after`、`reclaimed_at`，后两张表和两列 v0.1 一直是空的，见 docs/DECISIONS.md 的 D32）；导出到 git 时跳过这类路径（12.11，见 D28）；`GET /retention` 查一个路径用的是哪条策略（第九节） | 表结构和导出规则要一开始就定：导出一旦用过就冻结（12.4），以后再改"导不导出这类路径"会让已经导出过的提交号对不上 |
| v0.2 | 回收作业（6.13 的四步）；读被回收版本回 410 `VERSION_PRUNED`；列老版本目录、看历史时显示"已回收"；只针对"被回收作业放掉的内容"核引用、删对象 | 知识库这类仓里总有一部分程序生成、别处有原件、又必须以文件给 agent 读的副本（例子：由一份配置生成的说明文件，建议配"只保留最近 1 版"）。接入方如果先把这类知识库仓切到 hum，回收作业要在它切过来之前就有（第 20.3 节）。通用的垃圾回收仍在 v0.3 |

如果周末时间不够，导出时跳过这类路径可以挪到 v0.2，但前提是：在它做好之前，任何部署都不配 `retention:` 段（不然前面导出的提交和后面对不上）。建议还是 v0.1 就做。

## 7.14 内容没变的写入不产生新版本

通用规则：**写入的内容和当前版本完全一样时，不产生新版本，直接返回当前版本号**。后台程序常常"到点就整份重写一遍"，内容其实没变；git 里这会变成一个空提交或者一次没意义的改动，hum 里直接不算。能去掉多少这类写入要看各家的程序。

| 情况 | 怎么处理 |
|---|---|
| 草稿里有的文件没变、有的变了 | 没变的文件不进变更集（7.4 第 4 步本来就这样），变了的照常合入；去掉的路径列在响应的 `dropped` 里 |
| 草稿里所有文件都和主线当前一样 | 不建变更集、主线版本号不加；草稿按"已合入、无改动"关掉（`merged_seq` = 当前版本号，`merged_unchanged = true`，`GET /drafts/{id}` 会返回这一列，免得看草稿的人去找一个不存在的变更集）；返回 200 `{"unchanged": true, "seq": 当前版本号, "changeset_hash": null, ...}`（7.4 第 7a 步）。用 200，不用 204（没有响应体）或 304（缓存用的），免得客户端多一种分支 |
| 平时的合入 | 响应里 `unchanged` 字段一直有，平时是 `false`，客户端不用判断字段在不在 |
| 后台直接提交 `POST /commit`（以后） | 同上，一次请求内判断。调用方拿到 `unchanged: true` 就知道这次不用往下游通知 |
| 幂等 | "无改动"也是最终结果，按 7.7 存下来，同一个键重放回同样的结果 |
| 事件 | 不发 `changeset.merged`（没有新版本）；发 `draft.state_changed`（带 `unchanged: true`） |
| 操作记录 | 照常记一条，结果写"无改动"（`result = unchanged`），谁在什么时候写过还是查得到 |
| "只追加"方式 | 不受影响：真加了行内容就变了；加了零行就是没变 |
| 只改权限位 | 权限位变了算改动，照常出版本 |
| 往草稿里交的内容和草稿现在一样 | 这一条只管主线。草稿里多一个修订没有副作用，合入时第 7a 步会兜住，v0.1 不特别处理 |

比较按内容哈希和权限位做，不用读内容，成本可以忽略，v0.1 就做（验收清单第 20 条里会混一部分"内容没变"的写入来验）。细节见 docs/DECISIONS.md 的 D29。
