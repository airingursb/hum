# 7. Writes: drafts and merge

All writes take the same path: open a draft on the server → submit changes to it (each creates a revision) → request a merge. The slow decisions at merge time (per-file three-way merge, name collision checks) all happen outside the transaction. Inside the transaction there is only one CAS on the mainline row (compare-and-swap: write only if no one took the number first), so no lock is held for long and nothing queues.

```mermaid
flowchart TD
  open["Open draft<br>pick base, declare path scope<br>returns which files other drafts are also changing"]
  upload["Upload content<br>up to 1 MB rides along with the changes<br>larger goes to this draft's staging area first"]
  change["Submit changes<br>each file carries its base hash<br>creates revisions r1, r2…"]
  reread["Re-read the file, then edit<br>hum cat or hum sync"]
  submit["Request merge: precheck<br>rev, key, conflicts, draft below"]
  decide["Read mainline head h, decide per file outside the tx<br>three-way merge by path strategy, name collision check"]
  conflict["Return structured conflict 409 MERGE_CONFLICT<br>draft goes to conflicted, with next commands"]
  fix["Agent handles the conflict<br>hum sync or hum resolve, creates a new revision"]
  same["Every file equals mainline<br>no new version, 200 unchanged: true"]
  cas["One CAS on the mainline row inside the tx"]
  done["Mainline +1<br>write changeset, emit changeset.merged event"]
  retry["Beaten by someone else<br>recheck only files touched by merges after h"]
  moved["Beaten 5 times<br>409 REF_MOVED, retry with the same Idempotency-Key"]

  open --> upload --> change
  change -->|"base hash mismatch BASE_MISMATCH"| reread
  reread --> change
  change --> submit
  submit --> decide
  decide -->|"does not merge"| conflict
  conflict --> fix
  fix --> submit
  decide -->|"no files left"| same
  decide -->|"merges"| cas
  cas -->|"success"| done
  cas -->|"0 rows affected"| retry
  retry -->|"at most 5 times"| decide
  retry -->|"exhausted"| moved
```

A few terms first:

- **Draft**: a workspace of changes on the server. Before merge, only its owner (and people with review rights) can see it.
- **Revision**: each submission of changes to a draft bumps the revision number by 1 (r1, r2…).
- **Base**: the version the draft started from. Each file's **base hash** is the hash of "the content I saw before editing".
- **Merge**: turn the draft's changes into a new version (one changeset) on mainline.

Error code names in this section follow `docs/errors.md` (consistent with design section 9). For the mapping between the earlier names in section 7 and the current ones, see section 7 of `docs/errors.md`; for the reasoning, see D5 in docs/DECISIONS.md.

## 7.1 Draft states

| Number | State | Meaning | Can submit changes? | Can merge? |
|---|---|---|---|---|
| 1 | Open | Being edited | Yes | Yes (when the key can merge and review rules allow) |
| 2 | In review | Waiting for approval | Yes (stays in review; touched files need re-approval) | Once approvals are complete |
| 3 | Mergeable | Approvals for the current revision are complete, or the rules allow auto-pass | Yes (goes back to in review or open per review rules) | Yes |
| 4 | Conflicted | Some file did not merge during merge or sync, or the draft below changed and did not merge | Yes, but conflicted files must carry "I am resolving the conflict" | No, resolve first |
| 5 | Merged | Records `merged_seq` | Terminal | Terminal |
| 6 | Abandoned | Abandoned on purpose | Terminal, restorable within 30 days | Terminal, restorable within 30 days |
| 7 | Expired | No activity for 14 days after the last change | Terminal, restorable within 30 days | Terminal, restorable within 30 days |
| 8 | Folded into parent | Child draft done; its changes became a revision of the parent draft | Terminal | Terminal |

The number is the value of `drafts.state`. The API uses English names: `open`, `in_review`, `mergeable`, `conflicted`, `merged`, `abandoned`, `expired`, `folded`. v0.1 only ever produces 1, 4, 5, 6 and 7.

State diagram (one-to-one with the full table below):

```mermaid
stateDiagram-v2
  state "Open open" as open
  state "In review in_review" as in_review
  state "Mergeable mergeable" as mergeable
  state "Conflicted conflicted" as conflicted
  state "Merged merged" as merged
  state "Abandoned abandoned" as abandoned
  state "Expired expired" as expired
  state "Folded into parent folded" as folded

  [*] --> open : open draft
  open --> open : submit changes, or sync without conflict
  open --> in_review : request review, or needs approval
  in_review --> mergeable : approvals for current revision complete
  in_review --> in_review : new revision submitted
  mergeable --> in_review : new revision submitted, or auto-merge in a review-required directory
  open --> in_review : auto-merge in a review-required directory
  open --> conflicted : does not merge on merge, sync or follow
  in_review --> conflicted : does not merge on merge, sync or follow
  mergeable --> conflicted : does not merge on merge, sync or follow
  conflicted --> open : last conflict resolved, review never requested
  conflicted --> in_review : last conflict resolved, review requested
  open --> merged : merge succeeds
  in_review --> merged : merge succeeds
  mergeable --> merged : merge succeeds
  open --> folded : child draft folded into parent
  in_review --> folded : child draft folded into parent
  mergeable --> folded : child draft folded into parent
  open --> abandoned : abandoned
  in_review --> abandoned : abandoned
  mergeable --> abandoned : abandoned
  conflicted --> abandoned : abandoned
  open --> expired : 14 days idle
  in_review --> expired : 14 days idle
  mergeable --> expired : 14 days idle
  conflicted --> expired : 14 days idle
  abandoned --> open : restored within 30 days
  expired --> open : restored within 30 days
  merged --> [*]
  folded --> [*]
```

State transitions (full table):

| From | To | When |
|---|---|---|
| (none) | Open | Open a draft (7.2), including stacked drafts, child drafts and forks |
| Open | Open | Submit changes (rev +1); sync to a new base without conflicts |
| Open | In review | Request review; or request merge when the key cannot merge on its own, or review rules require approval |
| In review | Mergeable | Approvals for the current revision complete (recomputed after each approval) |
| In review / Mergeable | In review | New revision submitted (if review was requested, it goes back to in review automatically, no new request needed; old approvals still count for untouched files) |
| Open / Mergeable | In review | At merge, an auto-merge happened in a review-required directory: the merged content is saved as a new revision and goes back to review (7.4 step 7) |
| Open / In review / Mergeable | Conflicted | A file does not merge at merge; a file does not merge at sync; the draft below submitted a new revision or was abandoned and following it does not merge (7.6) |
| Conflicted | Open / In review | Last conflict resolved (`review_requested` decides which) |
| Open / In review / Mergeable | Merged | Merge succeeds (including an "unchanged content" merge, see 7.14) |
| Open / In review / Mergeable (child draft) | Folded into parent | Child draft folded into parent successfully (7.6) |
| Any non-terminal | Abandoned | Abandoned on purpose |
| Any non-terminal | Expired | Background job: `expires_at` reached (default 14 days after the last change) |
| Abandoned / Expired | Open | Restored within 30 days; the base stays the same after restore, and merge checks conflicts as usual |

"Can it merge" is computed fresh on every merge (approvals, key, conflicts, draft below). The "in review / mergeable" states are only for display and notifications, never for decisions. That way, a state that disagrees with reality never causes a wrong merge.

> **v0.1 approach**: there are no review rules yet (design section 14). "Can it merge" looks only at whether the key has the `merge` op (keys store an ops list; `merge` replaces the earlier `can_merge` column idea, see D6 in docs/DECISIONS.md). A key with `merge` merges directly. A key without it that requests merge gets 403 `MERGE_NOT_ALLOWED` and the draft state is unchanged; a key with `merge` and write permission on those paths then runs the merge through the same endpoint (which amounts to approval). "Key cannot merge on its own → goes to in review" in the table comes with review in v0.2, see D11 in docs/DECISIONS.md.

## 7.2 Opening a draft

Request (endpoint details in design section 9; all endpoint paths are under `/api/v1/`, and the prefix is omitted below):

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

`paths` is the scope the draft declares it will change (files, or directory prefixes ending in `/`; no wildcards), stored in `draft_scopes`.

| Step | What it does | On failure |
|---|---|---|
| 1 | Verify the key; provenance (person, session, model, ticket, labels) comes from the key; the `ticket` in the request body is used only if the key has none | 401 `UNAUTHENTICATED` / `KEY_EXPIRED` |
| 2 | The declared scope must fall within paths the key can write (by the current rules) | 403 `PATH_FORBIDDEN` |
| 3 | Pick the base: omitted or `main` takes the mainline head; `main@N` is used as is; `stacked_on` makes a stacked draft (7.6) whose base follows the draft below. `main-green` (the green line, 7.10) is accepted only later: v0.1 has no green line, so passing it returns 400 `INVALID_ARGUMENT` instead of silently falling back to the mainline head (see D3 in docs/DECISIONS.md) | 400 `INVALID_ARGUMENT`; version or draft below not found 404 `NOT_FOUND`; draft below closed 409 `DRAFT_CLOSED` |
| 4 | Write `drafts`, `draft_scopes`, the audit entry, the idempotency record | — |
| 5 | Look up active-change hints for the declared scope (7.9) and put them in the response | Failure to look them up does not fail opening the draft |

Should agents default to the mainline head or the green line: v0.1 defaults to the mainline head. Basing on the green line means someone else breaking trunk does not drag you down; the cost is an older base and slightly more conflicts at merge. Once v0.2 has the green line, we decide whether to change the default; `base` is a string, so adding values does not break old clients (see D3 in docs/DECISIONS.md).

## 7.3 Submitting changes to a draft

### Upload content first: a per-draft staging area

The simplest approach would be to store content in object storage by hash right away, but at that point we do not yet know which directory it will go under or which confidentiality level it belongs to (section 13.4: 0 public, 1 internal, 2 restricted). So it works in the steps below instead, with uploaded content held under the draft first (see D12 in docs/DECISIONS.md):

| Step | What it does | Why |
|---|---|---|
| ① Ask what is missing | `POST /drafts/{id}/uploads:check` with (path, sha256, size). The server first confirms the caller can write the path, then checks the path's current confidentiality level: **restricted always answers "please upload"**; for other levels, if `blobs` already has it at that level (and it was not purged), or this draft uploaded it before, it answers "no upload needed". This endpoint is read-only and needs no Idempotency-Key | People who also have restricted permission but are in a different group must not be able to probe by hash whether the other side's directories hold some content. The server still dedups internally; it just does not tell the client. Public and internal levels are readable by everyone by default, so the probing risk of hash dedup is acceptable. v0.1 has only one confidentiality level and answers truthfully |
| ② Upload | **Up to 1 MB**: no separate upload; put it directly in the submit request.<br>**Up to 100 MB**: `PUT /drafts/{id}/uploads/{sha256}`, `Content-Length` required. The server computes sha256 and git sha1 as it receives, detects whether it is text, compresses with zstd, and writes to `staging/{draft}/{upload}` (registered in the `uploads` table), never holding the whole thing in memory. If the computed hash differs from the declared one → 422 `HASH_MISMATCH`, and the upload is deleted.<br>**Over 100 MB** (later; the first version caps a single file at 2 GB): the server signs multipart upload URLs valid for 5 minutes, and the client uploads directly to the same staging area; when done it notifies the server, and a background job reads it back to verify the hash | Large files do not pass through the humd process, so they cannot blow up an instance. The client never gets storage credentials, only a short-lived URL for "upload this one object to this one location" |
| ③ Attach to a path | When changes are submitted, content is attached to a specific path; only then is the level known, and it is archived from staging into `blobs/l{level}/…`: if that level already has the same content, the staged copy is deleted (internal dedup); otherwise it is copied within storage and registered in `blobs` | Solves the ordering problem of "at upload time we do not yet know which directory it goes under" |
| ④ Reclaim | (later) Staged content never attached to a path, and content of expired drafts, are marked by the prune job and deleted after a grace period (proposal: 7 days) | v0.1 has no garbage collection; the staging area only grows for now |

Content for a change can come from four places:

| Source | Syntax | Allowed at restricted level? |
|---|---|---|
| Inline in the request | `"content_b64"` (at most 1 MB decoded) | Yes |
| Uploaded to this draft | `"new_blob": "sha256:…"`, present in staging and verified | Yes |
| Already in the store | `"new_blob": "sha256:…"`, already in `blobs` at this level | **No**: otherwise "submit succeeds without uploading" itself leaks "this content exists" |
| Copied from another path | `"copy_from": {"path": "…", "version": "main@1030"}`; the server first confirms the caller can read that path | Yes (renames and restoring old versions both use this) |

### The submit request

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

`op` has only four values: `add`, `modify`, `delete`, `chmod` (mode bits only). `mode` is one of `file`, `exec`, `symlink`, `gitlink`. `base_blob` is required for modify, delete and chmod, and is `null` for add (see D13 in docs/DECISIONS.md). A rename = `delete` + `add` with `copy_from`; the rename relation is detected afterwards in the background (`renamed_from`, always empty in v0.1). At most 1000 files per request (initial value). `attestations` are checks the agent ran locally, recorded as self-reported evidence (`self_reported = true`); optional, later.

### Server checks, in order

| # | Check | On failure |
|---|---|---|
| 1 | Key valid; write permission on every path (by the current rules) and level within the key's maximum; not over the rate limit | 401 `UNAUTHENTICATED` / `KEY_EXPIRED`; 403 `PATH_FORBIDDEN`; 429 `RATE_LIMITED` |
| 2 | Draft belongs to this principal and is not terminal | 403 `OP_FORBIDDEN`; 409 `DRAFT_CLOSED` |
| 3 | Every path is within the draft's declared scope | 422 `OUT_OF_DRAFT_SCOPE` |
| 4 | Path rules: normalized to NFC (a standard Unicode form; the server normalizes and returns the normalized path); no `..` or control characters; length limits (6.2); against the draft's current view, no two names in one directory may be equal after case folding, and one name cannot be both a file and a directory | 400 `INVALID_PATH`; 409 `CASE_COLLISION`; 409 `FILE_DIR_CONFLICT` |
| 5 | Stacked draft: the draft below has a new revision not yet followed → follow it first (7.6), then continue | Conflict while following → 409 `MERGE_CONFLICT` (draft goes to conflicted) |
| 6 | Rev: `expected_rev` must be the latest revision | 412 `REV_MISMATCH`: fetch the latest draft first, then submit (prevents two processes writing one draft at once) |
| 7 | Base hash: `base_blob` must equal this path's content in the draft's current view (if the draft changed it, look at the draft; if not, look at what is below: the draft it stacks on if any, otherwise the base version) | 409 `BASE_MISMATCH`, returning the current content hash. This step guarantees an agent never overwrites content it has not seen |
| 8 | The path has an unresolved conflict in `draft_conflicts` but the change lacks `"resolve": true` | 409 `CONFLICT_UNRESOLVED` (how to resolve: see 7.5) |
| 9 | Content is available from one of the four sources above; a disallowed source (the "already in the store" source at restricted level) counts as missing | 422 `BLOB_MISSING`, listing what is missing |
| 10 | (later) Secret scanning already ran at upload: suspected secrets may enter the draft but cannot merge into any line | — |

If all pass, in one transaction:

1. `UPDATE drafts SET rev = rev + 1, last_active_at = now(), expires_at = now() + 14 days … WHERE draft_id = $d AND rev = $expected_rev`: the draft row also gets a CAS; 0 rows affected means another process got there first, and the server returns 412 `REV_MISMATCH`.
2. Write `draft_files` (upsert; `base_blob` is recorded as the content verified in check 7), `draft_file_revs`, `draft_revisions`.
3. Changes with `resolve`: delete the matching `draft_conflicts` rows; if no conflicts remain, move the state out of "conflicted".
4. If review was requested, the state goes back to "in review". Old approvals need no update: each approval records the hash of every file at that time, so untouched files still count and touched ones naturally do not (design section 14).
5. Write `attestations` (if present, later), `outbox` (`draft.revised`), the idempotency record, the audit entry.

After commit, a background job makes drafts stacked on this one follow it (7.6).

## 7.4 Merge algorithm

Core idea: slow decisions go outside the transaction; inside it there is only one CAS. A table walks through it step by step, followed by pseudocode to write the code from. The endpoint is `POST /drafts/{id}/merge {rev}` (`hum submit`).

| Step | What it does | Why, and what to watch |
|---|---|---|
| 0 | Idempotency: replaying the same key returns the previous result (7.7) | — |
| 1 Precheck | Lock-free checks: rev matches; not a child draft (child drafts fold into the parent); not stacked on an unmerged draft; no open child drafts; no unresolved conflicts; key has `merge` and write permission on every file (by the current rules); review satisfied (v0.1 looks only at the key); line not frozen; a draft that changes the `retention:` section of `.hum/merge.yaml` needs a key with `admin` in v0.1 (see 7.13); (optional, off by default) base is not behind mainline by more than a threshold; (later) no suspected secrets, size and frequency within limits | Any failure returns the matching error code (`REV_MISMATCH`, `USE_FOLD`, `STACK_NOT_READY`, `CHILD_DRAFTS_OPEN`, `CONFLICT_UNRESOLVED`, `MERGE_NOT_ALLOWED`, `PATH_FORBIDDEN`, `REVIEW_REQUIRED`, `FROZEN`, `OP_FORBIDDEN`, `BASE_TOO_OLD`) and stops. The `BASE_TOO_OLD` threshold is not set; off by default in v0.1 (see D10 in docs/DECISIONS.md) |
| 2 Register paths | Paths the draft adds, and newly appearing parent directories, are registered in `paths` (`ON CONFLICT DO NOTHING`) | Independent of version; done outside the transaction to keep it short |
| 3 Read mainline head | Read `refs`: head seq h, counter v (`refs.version`), head hash | No lock |
| 4 Decide per file | Batch-read the content cur of every draft path at main@h (batch form of 6.10 Q1). For each path P, base = the draft's recorded `base_blob`, mine = the draft's new content:<br>· cur == base → use mine (mainline did not touch this file)<br>· cur == mine → drop P from this change (both sides made it the same)<br>· otherwise merge (base, cur, mine) with P's merge strategy: on success use the result, on failure record a conflict<br>"Equal" means content hash and mode bits are both equal; mode bits get their own three-way decision (if only one side changed them, take that side). Paths whose final result is identical to cur are dropped too. A broken `.hum/merge.yaml` is caught here and returns 400 `INVALID_ARGUMENT` | Every file compares `base_blob` with cur; no shortcut based on "has anyone touched it since the base version": when the draft below a stack merged, it may have been auto-merged, so the draft's recorded `base_blob` does not necessarily equal main@base_seq (7.6). Only a per-file comparison is always right |
| 5 Name collision check | Check each affected directory "as it will be after the merge": live file and subdirectory names must not repeat after case folding (adding `Foo.ts` while `foo.ts` still exists → `CASE_COLLISION`; adding file `bar` while directory `bar/` still has entries, or adding `bar/baz.ts` while file `bar` still exists → `FILE_DIR_CONFLICT`). Names deleted in the same change do not count (a case-only rename passes) | Only the entries that fold to the same name as the new ones are checked, via the `pv_live_name` and `dv_live_name` indexes. Files and directories live in two tables, so one unique index cannot cover both, hence this check. The two indexes are the last line of defense |
| 6 Stop on conflict | Conflicts → draft goes to "conflicted", write `draft_conflicts` (other side is main@h), emit a `draft.conflict` event, return 409 `MERGE_CONFLICT` with structured conflicts (7.5) | Conflicts do not queue on the server; they go back to the session that wrote them |
| 7 Recheck auto-merges | (later; v0.1 has no review) Some files were auto-merged (step 4 used a merge):<br>· the path's merge strategy sets `allow_auto_merge: false` (review-required and high-risk directories) → save the merged content as a new draft revision (kind = sync), move the draft back to "in review", return 409 `REVIEW_REQUIRED` listing these files<br>· rescan the merged content for secrets; for directories with pre-merge checks, rerun them on the merge result (evidence `subject_kind = 3`) | New auto-merged content has not been seen or scanned by anyone, so it cannot go straight into mainline |
| 7a No changes, no version | If no files remain after step 4 drops the paths "equal to cur": create no changeset, leave mainline alone, close the draft as "merged, unchanged" (`merged_seq = h`, `merged_unchanged = true`), return 200 with the current seq h and `"unchanged": true` (7.14) | A write whose content is identical to the current version creates no new version; this is a general rule |
| 8 Upload merge results | Store new merged content by hash under the right level | Content-addressed, so repeated uploads on retry are harmless; unreferenced content left by a failed transaction is cleaned by the prune job |
| 9 Compute hash | Assemble the changeset record (seq = h+1, `created_at` fixed); new hash = sha256(head hash ‖ canonical encoding) (6.3) | Computed outside the transaction |
| 10 Transaction | See the pseudocode below. CAS failure (0 rows affected) → roll back and return to step 3, but redecide only "paths touched by changesets merged after h" (6.10 Q5), and redo the name check against the new head; at most 5 times (initial value, `core.MergeCASAttempts`), then 409 `REF_MOVED` | The transaction only writes; estimated 5–20 ms each, to be measured after launch |
| 11 After commit | Each instance refreshes its cache on `pg_notify`; background jobs push webhooks and export to git | All follow-ups are safe to redo |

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

A successful merge response always has the `unchanged` field (normally `false`); `attempts` is how many CAS attempts it took; `dropped` lists paths removed because "both sides were already equal" (see D29 in docs/DECISIONS.md).

v0.1 limitation: each path's merge strategy (rules compiled from each repo's `.hum/merge.yaml`) and the `.hum/` config this draft itself changes are computed once per merge, at precheck, against the mainline head at that time. They are not re-read when a step 10 CAS failure returns to step 3. So if someone else merges a change to some `.hum/merge.yaml` before the retry, files redecided on retry still merge with the old strategy. Rare; documented for now. Later, rules can be re-read when h passes a changeset that touched a `.hum/` path.

### Maintaining directory intervals (applyDirDeltas in step 10)

1. Outside the transaction, compute each directory's delta from the state at main@h: an added file gives its directory `live_children` +1; a deleted file −1. If a directory did not exist at h and gets a new file now → open a new interval for it, and give its parent +1 (all the way up, until an existing directory). If a directory drops to 0 → close its interval, and give its parent −1 (all the way up). Modify and chmod do not affect counts.
2. In the transaction, work from the deepest directory upward: close intervals with `UPDATE dir_versions SET to_seq = h+1 WHERE … AND to_seq IS NULL`; open intervals with `INSERT` (`from_seq = h+1`); everything else `UPDATE … SET live_children = live_children + $delta`.
3. This can be computed outside the transaction because a successful CAS means mainline is still at h, so the state used for computing is the state at write time.

### Why this is correct

| Question | Answer |
|---|---|
| Why no change is lost | CAS guarantees that "the mainline seen at step 4" is "the mainline at write time"; if someone merged in between, this attempt is discarded and redone. Acceptance item 8 (20 processes merging at once, seqs contiguous, none lost) tests exactly this. |
| Why it is not a global lock | The `refs` row is locked only for a few milliseconds inside the transaction. Step 4 may take tens of milliseconds (longer with three-way merges), and holds no lock during that time. |
| Can the name check miss something | The check reads "live" rows, which may be newer than h. If they are newer, the CAS is sure to fail, and the retry checks again. A successful CAS means the check saw exactly h. Two partial unique indexes add another layer. |
| Hot files | When many drafts change the same file at once (e.g. `CHANGELOG.md`, or a shared ownership JSON file in a knowledge base maintained by several writers), per-path merge strategies absorb it (append-only, merge by JSON key); what does not merge goes back to the agent, and nothing queues on the server. |
| Different lines | Merging into a release line and merging into main each lock their own row and do not affect each other. |
| Can the transaction still fail | The draft got another revision after step 1 (another process) → `UPDATE drafts … WHERE rev = $rev` affects 0 rows, the whole transaction rolls back, and 412 `REV_MISMATCH` is returned. A unique index violation (should never happen) → roll back, return it as a name collision conflict, and alert, since it means step 5 has a bug. |

## 7.5 Conflicts: classification, reporting to the agent, resolution

### Merge strategy per path

Each repo has `.hum/merge.yaml` at its top level. It is versioned and changing it requires review; at merge it is compiled into `merge_rules` (6.8). Unlisted paths default to line-based three-way merge (diff3, same as git), and binaries are a conflict. Rules are matched top down; the first match wins.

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

The same file can also have a `retention:` section that configures "keep only the last few versions" per path. It is matched independently of merge strategies. For syntax and data model see 6.13; for its effect on writes and merges see 7.13.

| Strategy | How it merges | v0.1 |
|---|---|---|
| `text` line-based three-way merge | diff3: if the changes base→cur and base→mine do not overlap, keep both; if they overlap, conflict. Edge cases (trailing newline or not, adjacent changed lines, both sides changing to the same thing) always follow CarterT27/scion's 90 golden cases. Either side not text → conflict | Yes |
| `append` append-only | cur = base + X, mine = base + Y (both sides only appended at the end) → result = base + X + Y; if X lacks a trailing newline, add one first. Not "append-only at the end" → fall back to line-based three-way merge | Yes |
| `regenerate` regenerate | If both sides changed it, do not merge; the conflict carries `command` so the agent regenerates on top of the other merged files | Later |
| `json` merge by key | Three-way merge by key; arrays aligned by the field given in `array_keys`, otherwise compared as a whole | Later |
| `ast` syntax tree merge | "Each side appended a block" conflicts in Go and TS: imports, standalone functions, export lists, routes, unit tests. Uses the syntax tree to decide whether the two sides added unrelated nodes | Later (further out) |
| `none` no merge | Both sides changed it → conflict | Yes |

Why per-path strategies first and AST merge later: per-path strategies are cheap (append-only is a few dozen lines) yet solve the most common hot-file problem. AST merge needs one implementation per language and still cannot catch cross-file semantic conflicts (one draft changes a function signature, another adds a call with the old signature, and both merge cleanly). Cross-file problems are beyond any merge algorithm; two things cover them: the green line (7.10), and rerunning checks on merge results in review-required and high-risk directories (7.4 step 7).

### Kinds of conflict

| Number | kind | Situation | Handling |
|---|---|---|---|
| — | — | Mainline changed it, the draft did not | Not a conflict; the draft reads mainline's new content |
| — | — | Both sides changed it to the same thing | Not a conflict; the path is dropped from the changeset |
| — | — | Both sides changed it, and the strategy auto-merges | Use the merge result; `changeset_files.merge_kind` records how it merged, so review can see "this was auto-merged" |
| 1 | `both_modified` | Both sides changed the same region (text) | Conflict, with the conflicting hunks |
| 2 | `modify_delete` | One side deleted, the other modified | Conflict (no automatic choice) |
| 3 | `add_add` | Both sides added the same path with different content | Conflict |
| 4 | `binary` | Binary or symlink, both sides changed | Conflict |
| 5 | `mode` | Both sides changed mode bits differently (content is separate; if only one side changed mode bits, take that side) | Conflict |
| 6 | `regenerate` | A file configured to regenerate was changed by both sides | Conflict, with the command (later) |
| 7 | `case_collision` | After merge, one directory has two entries with the same name after case folding | Conflict, with the other path |
| 8 | `file_dir` | One name used as a file on one side and a directory on the other | Conflict, with the other path |
| 9 | `stack_parent_gone` | For a stacked draft whose draft below was abandoned or expired, files both changed | Conflict; the upper draft decides whether to keep the part from below (7.6) |

The number is the value of `draft_conflicts.kind`.

### Reporting to the agent as a structured object

No `<<<<<<<` markers are inserted into files (that is the client's local business). The server returns an object: which file, which lines, what the original was, what each side changed it to, who changed the other side, and the next commands. The agent follows it, then calls the "resolve this way" endpoint.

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

Fields:

- `base` is the common ancestor of the three sides, `target` is the side being merged into (mainline, or the parent draft for a child draft), and `draft` is the draft itself. We do not use git's ours / theirs, because their meaning flips between git rebase and merge, and agents often cannot tell which side is which (see D9 in docs/DECISIONS.md).
- Line numbers start at 1, and `from` and `to` are both inclusive. If a conflicting hunk's text exceeds a certain length, only line numbers are given, not content (`truncated: true`), and the agent reads by line range (design section 8).
- `resolve` lists the `take` values this conflict accepts (see "Resolution" below). A name collision that needs a rename has no dedicated value: rename it via submit changes (`delete` + `add` with `copy_from`, with `"resolve": true`).
- The same content is stored in `draft_conflicts`, available again any time via `GET /drafts/{id}/conflicts` (`hum conflicts`); the `draft.conflict` event carries the same object.

### Resolution

| Approach | Endpoint | What the server does |
|---|---|---|
| Sync to a new base (most common) | `POST /drafts/{id}/rebase` `{expected_rev, to: "main" \| "main@N"}` (`hum sync`; `main-green` accepted only later) | For each file the draft changed: if the new base content cur equals `base_blob` → leave it; otherwise merge by strategy: if it merges, set `base_blob` to cur and the new content to the merge result; if not, write `draft_conflicts` (`base_blob` unchanged for now). The draft's `base_seq` moves to the new version and a new revision is created (kind = sync). On conflict the new revision is still committed, the draft goes to "conflicted", and 409 `MERGE_CONFLICT` is returned. After getting the conflicts, the client writes conflict markers into the local files for the agent to edit |
| Resolve by choice | `POST /drafts/{id}/resolve` `{expected_rev, resolutions: [{path, take: "draft" \| "target" \| "content", content_b64 / new_blob / copy_from}]}` (`hum resolve`; on the CLI `content` is written `--take file`, meaning "use my local file") | For each conflicted path: set `base_blob` to the target recorded in the conflict (meaning "I have seen the other side's version"); the new content follows `take`: `draft` keeps its own, `target` takes the other side's (which drops the change on this file; the draft row is deleted), `content` uses the given new content. Delete the `draft_conflicts` rows and create a new revision (kind = resolve). Once all are resolved, the state goes back |
| Resolve while submitting changes | Add `"resolve": true` to a change entry | Same as `take = content`; the base hash must match the draft's current view |

Why a normal submit cannot clear conflicts on the side: an agent may well resubmit the old pre-conflict file as is, silently overwriting the other side's change. It must explicitly say "I am resolving", and on resolve `base_blob` switches to the other side's content, so the next merge does not hit the same spot again.

## 7.6 Stacked drafts, forks from a revision, folding child drafts into a parent

The `stacked_on` field is shared by three uses, and "following the draft below" works the same way for all; the differences are in the table.

| Item | Stacked draft | Child draft | Fork |
|---|---|---|---|
| When to use | A changes the API definition; B writes the backend and C the frontend, both building on A's changes | An agent splits work among sub-agents, each opens a child draft, folds it into the parent when done, and the parent merges as a whole | Try two approaches: fork a parallel draft from some revision, keep one and abandon the other |
| How to open | `"stacked_on": "d_A…"` | `"stacked_on": "d_P…", "into": "parent"` (later) | `"fork_from": "draft/d_D…@r3"` (later) |
| Fields | `stacked_on` = A, `target_kind` = 1 | `stacked_on` = P, `target_kind` = 2 | `forked_from` = D, `forked_from_rev` = 3; `stacked_on` and `base_seq` copied from D at r3 |
| What is "below" | A as it is now | P as it is now | Unrelated to D from then on: copies D's file state at r3 (6.10 Q6) and creates its own r1 |
| Merges into | Mainline; B cannot merge while A is unmerged (409 `STACK_NOT_READY`) | P: becomes a new revision of P, and the child draft goes to "folded into parent" | Mainline |

### Following the draft below

1. A submits a new revision (event `draft.revised`) → a background job finds all drafts B with `stacked_on = A`. If B has not followed yet the next time it is operated on, it follows on the spot first.
2. For files A changed this time that B also changed: base = B's `base_blob`, cur = A's new content, mine = B's content; three-way merge by strategy. If it merges → set B's `base_blob` to cur and the new content to the merge result; if not → write B's `draft_conflicts` (`against = draft/A@r5`), B goes to "conflicted", and the event is pushed back to B's session.
3. Files A changed that B did not: nothing to do; B reads A's new content directly.
4. Record A's new rev in B's `stacked_on_rev`; if any file changed, create a new revision for B (kind = follow the draft below).

| What happened to draft A below | What stacked draft B does |
|---|---|
| A merged as main@M | In A's merge transaction: clear B's `stacked_on`, set `base_seq` = M. B's recorded `base_blob` is A's content; if some file was auto-merged when A merged, mainline's content differs from A's, and B's merge does a normal three-way merge by `base_blob` without error (this is why 7.4 step 4 insists on per-file comparison) |
| A abandoned or expired | Clear B's `stacked_on` and move its base to the mainline head. Files both A and B changed are all recorded as `stack_parent_gone` conflicts, letting B decide whether to keep A's part; files A changed and B did not revert to mainline content in B's view (the event lists which files "reverted") |
| A conflicted | B is unaffected; once A resolves the conflict with a new revision, B follows as usual |

### Folding a child draft into the parent

`POST /drafts/{child}/fold {expected_rev}` (`hum fold`, later). Same idea as merge, but the CAS hits the parent draft's row:

1. Precheck: the child draft has no conflicts, rev matches, it has followed the parent's latest revision; the caller can submit changes to the parent (same permissions as submit: the parent owner's key).
2. Read the parent's rev pr.
3. For each file the child changed: base = the child's `base_blob`, cur = the parent's current view, mine = the child's content; decide as in 7.4 step 4. Since the child has followed, usually cur == base, so mine is used directly.
4. Transaction: `UPDATE drafts SET rev = pr + 1 … WHERE draft_id = $parent AND rev = $pr`; write the parent's `draft_files` (for files the parent had not changed, `base_blob` is the content below the parent), `draft_file_revs`, `draft_revisions` (kind = child folded in, author recorded as the child's author); the child goes to "folded into parent"; emit events and write the audit entry.
5. The parent's other child drafts "follow the draft below" as usual.

While the parent has open child drafts, the parent cannot merge (409 `CHILD_DRAFTS_OPEN`, reserved code); abandon the child drafts first, or turn them into normal drafts based on mainline (`hum draft detach`, later). A child draft requesting merge into mainline directly gets 409 `USE_FOLD` (reserved code).

Stack depth: at most 4 levels (initial value, `core.MaxStackDepth`). Reading a draft view walks down level by level, so more levels mean more queries per read; in real collaboration, stacks of two or three are already rare.

> v0.1 does stacked drafts (Airing's part on Sunday). The fields for child drafts and forks (`target_kind = 2`, `forked_from`, `forked_from_rev`) are defined in the v0.1 tables and marked reserved; the features come later.

### v0.1 implementation notes (`internal/core/pgcore/stack.go`)

| Topic | Approach |
|---|---|
| Reading B's view | Assembled level by level: mainline at the bottom draft's `base_seq` + each level's own `draft_files`, upper levels overriding lower. B's `base_seq` and `ref_id` are copied from below when the draft is opened and on every follow; reads trust the bottom level, so they are correct even when the lower draft rebased and B has not followed yet |
| B's old revisions (`draft/B@r2`) | B's files at that revision are laid over A as it is **now**, without going back to A's revision at that time (limitation). Whether B is stacked, and on what, is also taken from B's **current** `stacked_on`: `draft_revisions` does not record `stacked_on_rev`, so once B is no longer stacked (A abandoned, expired or merged), reading B's old revisions shows only B's own files over B's current base, not A's files from then (v0.1 limitation) |
| Opening a stacked draft | The draft below must be visible to the caller (otherwise `NOT_FOUND`) and open or conflicted (otherwise `DRAFT_CLOSED`); if the new level exceeds `MaxStackDepth`, `INVALID_ARGUMENT`; the `base` parameter is ignored and `base_from` is copied from below |
| When to follow | Only on the spot when B is operated on: before B submits changes (in a separate transaction), and when B calls rebase (`POST /drafts/{B}/rebase`, `to` must be empty or `draft/<A>`). The background job in step 1 is not built |
| What following does | Looks only at files B changed whose `base_blob` differs from what is below now; conflicts already recorded whose below-content has not changed are not recomputed. What merges is written as new rows (rows equal to below are dropped); what does not merge is written as conflicts (`against = draft/A@rN`, replacing only the recomputed paths in the conflict table). A `follow_stack` revision is created only if some file changed; `stacked_on_rev` and `base_seq` are updated every time |
| Following during submit | If following created a new revision, an `expected_rev` from before the follow still counts as correct (every file is still checked by `base_blob`). If following produced conflicts, this submit does not fail: the draft goes to "conflicted", the result's `state` is conflicted, and conflicted files must be resolved before they can be changed as usual. Files auto-merged during the follow go into the result's `auto_merged` (`with_seq` is 0, `with_ref` is `draft/A@rN`) |
| Can B merge | If `stacked_on` is not empty, 409 `STACK_NOT_READY` (`details.below` is A's state). Once A merges, B is no longer stacked, so "A merged but B still hangs on it" never happens |
| A merges (including "unchanged content" merges) | In the merge transaction, clear `stacked_on` and `stacked_on_rev` of open/conflicted B, and set `base_seq` = mainline version after A's merge; no event, no revision |
| A abandoned or expired | In the same transaction: B is no longer stacked, `base_seq` = mainline head, `base_from` = 1. Files changed both by A's stack (including levels below A) and by B are written as `stack_parent_gone` conflicts (base = B's recorded `base_blob`, target = content at mainline head, choices draft/target/content); files only A changed revert to mainline. Emits `draft.conflict` and `draft.state_changed`; the `draft.unstack` audit entry's detail lists the reverted files (the event has no such field) |
| A has Z below it, and A is abandoned | Per the table above, B goes back to the mainline head rather than restacking onto Z (by design; may revisit later) |
| Restoring a stacked B | Below already merged: `base_seq` becomes that merge's version; below abandoned or expired: handled as in the table above |
| Draft diff (`GET /drafts/{B}/diff`, no `against`) | Compared against the draft below as it is now; lists only B's own changes |
| Audit log | Following with changes records `draft.follow`; explicit rebase records `draft.rebase` |

## 7.7 Idempotency

Agent timeout retries are common: in repos written by many agents you often see commits with word-for-word identical messages and duplicate content, which is "the request actually succeeded, the client thought it failed and sent it again". Idempotency guarantees the same request takes effect only once.

| Rule | Detail |
|---|---|
| Which endpoints need it | Every write endpoint must carry the `Idempotency-Key` header; missing it returns 400 `IDEM_KEY_REQUIRED`. Content uploads are hash-addressed and naturally idempotent, so they need none; read-only POSTs (`uploads:check`, `files:batchGet`) need none either |
| How keys are generated | The hum CLI generates them: in an agent session `<session ID>:<turn>:<write number in this turn>`; when a person runs a command directly, one ULID (a time-sortable 26-character ID) per command. Retries reuse the same key |
| How records are located | `scope_hash` is computed from "person + method + route + key" (6.7), and the sha256 of the request body is stored separately. Method and route are included because if one key is used on two endpoints (client bug or key collision), one endpoint's result must not be returned for the other |
| Same key, same body | Return the original status code and result, with response header `Idempotent-Replayed: true` |
| Same key, different body | 422 `IDEM_KEY_REUSED`: client bug, use a new key |
| How long it is kept | 14 days across the board, same as draft expiry (`core.IdempotencyTTL`, see D1 in docs/DECISIONS.md) |

Processing flow:

1. On a write request, `INSERT … (state = processing, locked_until = now() + 60 seconds) ON CONFLICT DO NOTHING`.
2. Inserted → process normally. **The business write and "done + result" commit in the same transaction**, so "write succeeded but the idempotency record is missing" cannot happen (see D21 in docs/DECISIONS.md).
3. Not inserted (record exists) → body hash differs: 422 `IDEM_KEY_REUSED`; done: replay the result; processing and `locked_until` not passed: immediately 409 `IDEM_IN_PROGRESS` with `Retry-After` (no hanging connection); processing but expired (the previous process died): take it over with `UPDATE … WHERE locked_until < now()` and reprocess.
4. Which results are stored as "final": 2xx (including "unchanged content" merges, 7.14), and 4xx that a replay would reproduce (insufficient permission, base mismatch, conflict). **Not stored**: 409 `REF_MOVED`, 409 `IDEM_IN_PROGRESS`, 429 `RATE_LIMITED`, 5xx. In these cases the placeholder row is deleted, and a client retry with the same key is processed again.

## 7.8 Direct commits from background programs

> v0.1 does not have this endpoint (the only way to write to mainline is "open draft → submit changes → merge"); `drafts.kind = 2` (ephemeral draft) is kept in the table for now. What follows is the later design.

Background programs (e.g. a program in a knowledge base repo that periodically creates entries, registers items and writes back results) do not want to manage drafts. They use `POST /commit` to do it in one request: the server creates an ephemeral draft (`kind = 2`), submits the changes, applies the rules, and merges right away.

```
POST /commit
Idempotency-Key: kb-indexer:wq_88213
{
  "ref": "main",
  "base": "main@1030",              // the version the caller read; default = head
  "message": "kb: register design doc for HUM-12",
  "ticket": "HUM-12",
  "on_behalf_of": "user:alice",     // only if the key has act_for (reserved op)
  "on_conflict": "keep_draft",      // "keep_draft" (default) | "abandon"
  "changes": [ { "path": "/kb/topics/foo/owners.json", "op": "modify",
                 "base_blob": "sha256:...", "content_b64": "..." } ]
}
```

- Prerequisites: the key has `write` and `merge` on these paths; review rules let this principal skip review (design section 14).
- `base` is the version the caller read the file at: the ephemeral draft uses it as its base. If someone else later changed the same file on mainline, merge does a normal three-way merge rather than reporting a base mismatch outright.
- If it does not merge: by default the ephemeral draft is kept (goes to "conflicted", expires in 14 days), and the draft ID and structured conflicts are returned so the caller can sync and resolve; `on_conflict: "abandon"` abandons it instead.
- Mapping to existing write queues: many teams' background programs already have a write queue where each row is "whole file + base commit at read time + write ID", which maps to `changes` + `base` + `Idempotency-Key`.
- Proposal for splitting what background programs write into three kinds (proposal, pending confirmation by adopters, see section 15.11 and D34 in docs/DECISIONS.md): accumulated records and logs (per-round discussion summaries, timelines, meeting notes) stay in hum with full history, go through this endpoint, and use "append-only"; copies whose originals live elsewhere (snapshots of external documents, fields synced from other systems, files generated from config) and registry records go into the adopter's own database, except that copies agents must read as files go through this endpoint with "keep only the last 1 version" (6.13).
- When a background program repeatedly writes the same content, per 7.14 no new version is created; a caller that gets `unchanged: true` knows not to notify downstream.

## 7.9 Active-change hints

Because every draft in progress lives on the server, hum can do what git cannot: tell you at the start "another draft is also changing this file". **Hints only, never blocks**; hints expire.

| Item | How |
|---|---|
| When given | On opening a draft (by declared scope); after submitting changes (by the files changed); on reads (the read API's `hints` defaults to true, and the CLI sends it by default); `hum status`; on demand via `GET /active-changes?paths=…` |
| Which drafts count | State open, in review, mergeable or conflicted, and last active within the TTL (`last_active_at` plus the TTL not passed). Two sources: drafts that changed these files (`draft_files`); drafts whose declared scope covers these paths, or falls within my declared scope (`draft_scopes`). Query in 6.10 Q7 |
| What is given | The `active_changes` field in the response (see the example below): draft ID, title, owner, session, ticket, rev, state, whether it "already changed" or "only declared scope", last active time, hint expiry |
| TTL | Initial value 2 hours (`core.ActiveHintTTL`): if the other side is idle for 2 hours, it is no longer hinted (its draft is still there, it just stops bothering you). See D14 in docs/DECISIONS.md |
| Permissions | Only paths the caller can read are hinted; the other draft's title and ticket are given only in that case |
| Granularity | File level and declared directory level first. Line level would need a diff on every submit; later, if worth it |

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

Why not copy Lit's hard locks (it lets an agent lock a file for a while): if the agent dies halfway, the lock blocks everyone until it expires. hum borrows only its "hints expire" idea. When a conflict really happens, merge detects it as usual and sends it back.

## 7.10 How the green line advances

The green line `main-green` = the latest mainline version that passed all required checks. It is one row in the `pointers` table and only moves forward.

| Item | Approach |
|---|---|
| Where required checks are configured | `green_checks` in the repo's top-level `.hum/review.yaml`: each entry gives a check name and the paths it cares about (design section 14) |
| Who reports results | CI, with a key that has the `attest` op, reports a piece of evidence for main@N (`subject_kind = 2`) |
| What counts as a valid pass | If check c passed at main@p, it is valid from p through "the version before the next changeset that touches a path c cares about" (in those versions, the content c cares about is identical to p). If c reports a failure at some version in between, validity ends at the version before the failure |
| Advance algorithm | A background job (holding the `green-advance` lease) runs after new evidence or a new merge:<br>1. For each required check, compute its valid ranges within (current green line, mainline head] (possibly several).<br>2. Intersect the valid ranges of all checks; the largest version in the intersection is the new green line candidate.<br>3. If the candidate is newer than the current green line → CAS-update the `pointers` row, record in `reason` which evidence it relied on, emit a `pointer.moved` event |
| What happens on failure | Some check failed at main@N, and last passed at main@M: bisect over the changesets between M and N that touch its paths to find the first bad one; then, per directory config, create a revert draft or notify the author's session (design section 14) |
| How drafts use the green line | Open a draft with `base: "main-green"`; merge still merges against the mainline head as usual (7.4); the green line is only the starting point |

> The green line and attestations both come after v0.1: the `pointers` and `attestations` tables are not created in v0.1 (see D25 in docs/DECISIONS.md), and passing `main-green` in v0.1 returns 400 `INVALID_ARGUMENT` (D3).

## 7.11 Throughput estimate, and why no single-writer queue

| Item | Number | Source |
|---|---|---|
| Transaction time | 5–20 ms each | Estimate, to be measured after launch |
| Per-line ceiling | 50–200 merges per second | Estimate: 1 second ÷ 5–20 ms each |
| Design peak | 10 per second | Design target from section 1.4: 30,000 merges a day, 0.35 per second on average, with 30× headroom for peaks (assumption) |
| Probability of being beaten | About 40% | Derived: steps 3 to 10 take about 50 ms; the chance someone else merges in that window at 10 merges per second |
| Average transactions per merge | About 1.6 | Derived: after being beaten, only paths touched by the new merges are rechecked; they almost never overlap, so one more transaction suffices |

Real deployment volumes vary, and most teams are far below the design peak; re-estimate with your own volume (section 1.4).

One proposal was to use a "single-writer queue" from the start (all merges handed to one process, done in order). Rejected, for these reasons:

1. The write volume estimated when proposing it was far below the design peak; at that volume, contention on one row is no problem at all, which contradicts "we need a queue".
2. A single writer across multiple instances needs leader election (who is the writer, who takes over when it dies), far more complex than one row CAS; it could not be built or reviewed over a weekend.
3. The real risk it worries about is "someone else's long transaction in the same database blocks vacuum of the `refs` row". That risk is real, but a queue does not solve it (the queue still updates that row). What to do: run hum's database on its own instance if possible; when shared, set an idle-in-transaction timeout on every account and monitor vacuum lag (design section 16).

If the retry rate stays high for a long time (signal: above 30% for a long time, initial value), first add "batch merge": a background job merges several mutually non-conflicting drafts from the same moment in one transaction, each still its own changeset. A queue stays in reserve as a later measure.

## 7.12 Error codes used in this section

Every error code comes with a next command you can copy (borrowed from Lit). The response format and full error code table follow design section 9 and `docs/errors.md`; only write-related codes are listed here, and command names follow design section 10. Names are unified per design section 9. Several earlier names in section 7 (`PATH_INVALID`, `FILE_DIR_COLLISION`, `STACK_PARENT_OPEN`, `REF_FROZEN`, `IDEMPOTENCY_KEY_REUSED`, `IDEMPOTENCY_IN_PROGRESS`, `BLOB_NOT_UPLOADED`, `NEEDS_REVIEW`) were renamed; for the mapping see section 7 of `docs/errors.md`, for the reasoning see D5 in docs/DECISIONS.md.

| Code | HTTP | Meaning | Next command | v0.1 |
|---|---|---|---|---|
| `INVALID_ARGUMENT` | 400 | Bad argument, e.g. the version name `main-green` that v0.1 does not accept; a broken `.hum/merge.yaml` in the draft being merged (details point to the line) | `hum <command> --help` | Yes |
| `INVALID_PATH` | 400 | Path breaks the rules (contains `..`, control characters, too long, or not under any repo) | `hum help paths`, fix the path per the returned reason | Yes |
| `IDEM_KEY_REQUIRED` | 400 | Write request without an Idempotency-Key | Use the CLI (it sends one itself) | Yes |
| `PATH_FORBIDDEN` | 403 | The key lacks permission on this path (the response says which rule is missing) | `hum key show` to see your scope, ask the issuer | Yes |
| `OP_FORBIDDEN` | 403 | The key lacks this op; in v0.1, merging a draft that changes the `retention:` section needs a key with `admin` | `hum key show` | Yes |
| `MERGE_NOT_ALLOWED` | 403 | The key has `write` but not `merge` and tried to merge; in v0.1 the draft state is unchanged | Ask someone with merge rights to run `hum submit <draft> --rev <rev>` | Yes |
| `BASE_MISMATCH` | 409 | Base hash mismatch on submit (returns the current hash) | `hum cat <path> --ref draft/<draft>` to re-read, then edit; or `hum sync <draft>` | Yes |
| `BASE_TOO_OLD` | 409 | Base too far behind mainline; threshold not set, off by default in v0.1 | `hum sync <draft>` | Yes (off by default) |
| `MERGE_CONFLICT` | 409 | Some file did not merge during merge, sync or following the draft below (with structured conflicts) | `hum conflicts <draft>`, then `hum sync` / `hum resolve` | Yes |
| `CONFLICT_UNRESOLVED` | 409 | Merging with unresolved conflicts, or changing a conflicted file without saying "resolving" | `hum resolve <draft> <path> --take draft\|target\|file` | Yes |
| `CASE_COLLISION` | 409 | Same name differing only in case (or equal after Unicode folding) | Rename, or `hum resolve <draft> <path> --take target` | Yes |
| `FILE_DIR_CONFLICT` | 409 | One name used as a file on one side and a directory on the other | Same as above | Yes |
| `REF_MOVED` | 409 | CAS beaten on all 5 retries | Wait a moment, then retry with the same Idempotency-Key: `hum submit <draft>` | Yes |
| `DRAFT_CLOSED` | 409 | Draft already merged, abandoned or expired | `hum draft show <draft>`; `hum draft new`; within 30 days `hum draft restore <draft>` | Yes |
| `STACK_NOT_READY` | 409 | Stacked on an unmerged draft; or the draft below has updates not yet followed | `hum draft show <draft below>`, wait for it to merge | Yes |
| `IDEM_IN_PROGRESS` | 409 | The previous request with the same key is still processing (with `Retry-After`) | Wait per `Retry-After`, retry with the same key | Yes |
| `REV_MISMATCH` | 412 | `expected_rev` is not the latest revision: another process wrote first | `hum draft show <draft>` for the latest rev, then submit | Yes |
| `IDEM_KEY_REUSED` | 422 | Same key, different request body | Client bug: use a new key | Yes |
| `BLOB_MISSING` | 422 | Referenced content was not uploaded to this draft | Rerun `hum write <path> --draft <draft>` (the CLI re-uploads automatically) | Yes |
| `HASH_MISMATCH` | 422 | The hash computed from uploaded content differs from the declared one; the upload is corrupt | Upload again | Yes |
| `OUT_OF_DRAFT_SCOPE` | 422 | The change is outside the draft's declared scope | `hum draft scope <draft> --add <prefix>` | Yes |
| `FROZEN` | 423 | This line is frozen | `hum refs` for the reason, wait for unfreeze | Yes |
| `REVIEW_REQUIRED` | 409 | Review not satisfied, or an auto-merge happened in a review-required directory (sent back to review) | `hum review request <draft>` | Reserved (design section 14) |
| `CHILD_DRAFTS_OPEN` | 409 | Child drafts are still open | `hum draft list --parent <draft>` | Reserved |
| `USE_FOLD` | 409 | A child draft cannot merge into mainline directly | `hum fold <child draft>` | Reserved |

## 7.13 Retention, writes and merges

"Keep only the last few versions" (6.13) is about storage, not writes: **writes and merges do not change at all**. Below, item by item, is why nothing changes and what needs doing along the way.

| Stage | Affected? | Notes |
|---|---|---|
| Open draft, submit changes | No | A submit carries "the content hash I saw before editing" (7.3). Reads on these paths usually get the latest version, and the latest version is always kept |
| Merge algorithm (7.4) | No | Step 4 needs three things: the content at the mainline head (the latest version, always kept), the draft's recorded base content (referenced by the draft, never pruned), and the draft's new content. The name check looks at "live" rows, and pruning deletes only old, closed intervals, so it never touches them. Compare-and-swap, retry and events are unchanged |
| Merge strategies | No | The two config sections match independently: a path can be "append-only" merge + "keep only the last few versions". Append files like discussion summaries and timelines usually have both |
| Drafts with a very old base | No | The prune job never prunes "the version still live at the base version of an open draft" (6.13 prune step 2), so unchanged files in the draft view can still read the base version; it can be pruned only after the draft closes |
| The merge that changes `.hum/merge.yaml` | One extra step | In the merge transaction, compile the `retention:` section into `retention_rules` and record a row in `retention_rule_sets` (the same step as recompiling merge rules, see `recompileRules` in the 7.4 pseudocode). If broken, this merge returns 400 `INVALID_ARGUMENT` (details carry file, line, field and reason). Drafts that change the `retention:` section are treated as "human approval only" (6.13): v0.1 has no review, so at merge it compares the compiled result of this section in the draft and on mainline; if they differ, the key must have `admin`, otherwise 403 `OP_FORBIDDEN` (`need: admin`). Changing only the `rules:` section is unaffected (see D30 in docs/DECISIONS.md) |
| Direct commits from background programs (7.8) | No | Background programs are the main writers of these paths; they use `POST /commit` as usual, with an Idempotency-Key and base hashes |
| Idempotency, audit log, events | No | Every write records idempotency and the audit entry and emits `changeset.merged` as usual; the prune job additionally emits `retention.pruned` (design section 15, v0.2) |

### Which version gets the background prune job

| Version | What it does | Why |
|---|---|---|
| v0.1 (this weekend) | Parse the `retention:` section, verify and compile it at merge; create the four tables `retention_rule_sets`, `retention_rules`, `pruned_ranges`, `retention_progress` and two columns on `blobs` (`reclaim_after`, `reclaimed_at`; the last two tables and the two columns stay empty in v0.1, see D32 in docs/DECISIONS.md); skip these paths on git export (12.11, see D28); `GET /retention` shows which policy a path uses (design section 9) | The schema and the export rule must be fixed from the start: once export is used it is frozen (12.4), and later changing "whether these paths are exported" would make already-exported commit hashes mismatch |
| v0.2 | The prune job (the four steps in 6.13); reading a pruned version returns 410 `VERSION_PRUNED`; listing old version directories and viewing history show "pruned"; reference checks and object deletion only for "content released by the prune job" | Knowledge base repos always have some generated copies whose originals live elsewhere but that agents must read as files (example: a description file generated from a config, proposal: "keep only the last 1 version"). If an adopter moves such a knowledge base repo to hum first, the prune job must exist before the move (section 20.3). General garbage collection is still v0.3 |

If the weekend runs short, skipping these paths on export can move to v0.2, on one condition: until it is done, no deployment configures a `retention:` section (otherwise earlier exported commits and later ones will not match). The proposal is still to do it in v0.1.

## 7.14 Writes with unchanged content create no version

General rule: **when the written content is identical to the current version, no new version is created and the current seq is returned**. Background programs often "rewrite the whole file on a schedule" when the content has not actually changed; in git this becomes an empty commit or a meaningless change, while hum simply does not count it. How many such writes this removes depends on each team's programs.

| Case | Handling |
|---|---|
| Some files in the draft unchanged, some changed | Unchanged files do not enter the changeset (7.4 step 4 already does this); changed ones merge as usual; dropped paths are listed in the response's `dropped` |
| Every file in the draft equals current mainline | No changeset, mainline seq not bumped; the draft closes as "merged, unchanged" (`merged_seq` = current seq, `merged_unchanged = true`; `GET /drafts/{id}` returns this column so readers do not look for a changeset that does not exist); returns 200 `{"unchanged": true, "seq": <current seq>, "changeset_hash": null, ...}` (7.4 step 7a). 200, not 204 (no body) or 304 (for caching), so clients have one less branch |
| Normal merges | The response always has the `unchanged` field, normally `false`, so clients need not check whether the field exists |
| Direct background commit `POST /commit` (later) | Same as above, decided within one request. A caller that gets `unchanged: true` knows not to notify downstream |
| Idempotency | "Unchanged" is also a final result, stored per 7.7; replaying the same key returns the same result |
| Events | No `changeset.merged` (no new version); emit `draft.state_changed` (with `unchanged: true`) |
| Audit log | Records one entry as usual, with result "unchanged" (`result = unchanged`), so who wrote when is still traceable |
| "Append-only" strategy | Unaffected: actually appending lines changes the content; appending zero lines means no change |
| Mode bits only | A mode bit change counts as a change and creates a version as usual |
| Content submitted to a draft equals the draft's current content | This rule only covers mainline. An extra draft revision has no side effects, and step 7a catches it at merge; v0.1 does nothing special |

The comparison uses content hashes and mode bits, without reading content, so the cost is negligible; done in v0.1 (acceptance item 20 mixes in some "unchanged content" writes to verify it). Details in D29 in docs/DECISIONS.md.
