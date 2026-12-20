# hum error codes (v0.1 draft)

This is every error code the hum API returns. The source of truth in code is `internal/apierr/codes.go`; the `ErrorCode` schema in `api/openapi.yaml` lists the same set. Keep the three in sync (proposal: a test in `internal/api` checks that the codes match exactly).

Sources: design section 7.12 (the error table in the write section) and section 9.7 (the error table in the API section). The two use different names in a few places. This file uses the section 9 names; the mapping is at the end, and the reasons are in D5 of `DECISIONS.md`.

## 1. What an error looks like

Every error has the same shape:

```json
{
  "error": {
    "code": "PATH_FORBIDDEN",
    "message": "key k_01JF... cannot write /hum/src/main.go",
    "next": ["hum key show"],
    "details": { "path": "/hum/src/main.go", "need": "write", "key_paths": ["/hum/docs/"] },
    "request_id": "req_01JF...",
    "retryable": false
  }
}
```

- `code`: the error code, UPPER_SNAKE. Once shipped, its meaning never changes.
- `message`: an English explanation for humans. It may change; programs must not parse it.
- `next`: copyable next commands. The server has already filled the placeholders in angle brackets. An agent reading an error should look here first.
- `details`: structured data specific to each code, `{}` when there is none. The shape for each code is in the "details" column below; the API file has a matching schema.
- `request_id`: same as the `X-Request-Id` response header. Include it when reporting a problem.
- `retryable`: `true` means resending as-is (with the same Idempotency-Key) is safe.

The four fields `code`, `message`, `next`, `details` are always present. `request_id` and `retryable` are extras that old clients may ignore.

**Handling new codes**: v1 will add codes. A client that sees a code it does not know handles it by HTTP status: on 429 and 503, back off and resend with the same Idempotency-Key; do not resend other 4xx; treat 5xx as an internal error.

## 2. CLI exit codes

The `hum` CLI maps every error code to an exit code, so an agent knows what to do from the exit code alone (section 9.10):

| Exit code | Meaning | What to do |
|---|---|---|
| 0 | Success | |
| 1 | Internal error, or an unclassified error | Report it with the request_id |
| 2 | Bad arguments, or the request itself must change | Fix the command and retry; do not resend as-is |
| 3 | Identity or permission problem | Do not retry; ask someone for a key or a wider scope |
| 4 | Conflict, or the content you saw is stale | Follow `next`: re-read, sync, resolve conflicts |
| 5 | Target does not exist or is closed | Pick another target, or restore the draft |
| 6 | Safe to resend as-is | The CLI has already retried 3 times (initial value); run the same command again, same Idempotency-Key |
| 7 | Waiting on a person or a state change | Do not retry; wait for someone else to act |

## 3. Codes returned in v0.1 (32)

Also note: **a merge whose content is identical to mainline is not an error**. When every file in the draft matches the current mainline version, no new version is created; the server returns 200 with `unchanged: true` and `seq` set to the current version (design section 7.14, see DECISIONS D29).

"Idempotency-Key" means the `Idempotency-Key` header on write requests; resending with the same key takes effect only once (section 7.7). A "draft" is the workspace for one change; others cannot see it before it is merged (section 7). The "base" is the mainline version the draft started from.

| Code | HTTP | Exit code | When | Next commands (`next`) | details | v0.1 |
|---|---|---|---|---|---|---|
| `INVALID_ARGUMENT` | 400 | 2 | A parameter is missing, malformed or has an unknown value (for example the version name `main-green`, which v0.1 does not know); the merged draft has a broken `.hum/merge.yaml` (for example a retention rule with neither number set, a number below 1, or a bad path pattern) | `hum <command> --help` | `{}` or `{field}`; for a broken config, `ConfigInvalidDetails`: `file`, `line`, `field`, `reason` | yes |
| `INVALID_PATH` | 400 | 2 | The path is invalid: contains `..`, `.`, an empty segment, control characters, a backslash, is too long, uses a reserved name, or is not under any repo | `hum help paths` | `InvalidPathDetails`: `path`, `reason` | yes |
| `IDEM_KEY_REQUIRED` | 400 | 2 | A write request has no Idempotency-Key | `hum <command>` (the CLI sets it itself) | `{}` | yes |
| `UNAUTHENTICATED` | 401 | 3 | No key, a wrong key, or a revoked key | `export HUM_KEY=<key>`; `hum auth set --key-file <file>` | `{}` | yes |
| `KEY_EXPIRED` | 401 | 3 | The key has expired (most common with session keys) | Ask the issuer to run `hum key create …` again | `{key_id, expired_at}` | yes |
| `PATH_FORBIDDEN` | 403 | 3 | The key's path scope does not cover this path. Acceptance item 10 asks for exactly this | `hum key show` | `PathForbiddenDetails`: `path`, `need`, `key_id`, `key_paths` | yes |
| `OP_FORBIDDEN` | 403 | 3 | The key lacks this op (for example writing with only read); in v0.1, merging a draft that changes the retention part of `.hum/merge.yaml` needs an admin key (see DECISIONS D30) | `hum key show` | `PathForbiddenDetails`: `need`, `key_ops` | yes |
| `MERGE_NOT_ALLOWED` | 403 | 3 | The key has write but not merge, and tried to merge. The draft state is unchanged | Have someone with merge run `hum submit <draft> --rev <rev>` | `PathForbiddenDetails` | yes |
| `NOT_FOUND` | 404 | 5 | The path, version, draft, change, key, job or repo does not exist | `hum ls <parent>`; `hum draft list` | `{}` or `{kind, id}` | yes |
| `ALREADY_EXISTS` | 409 | 5 | A repo with that name already exists; the repo has already been imported | `hum repo list` | `{kind, id}` | yes (new) |
| `BASE_MISMATCH` | 409 | 4 | The `base_blob` sent with a write differs from the file's current content in the draft: you edited stale content | `hum cat <path> --ref draft/<draft>`; `hum sync <draft>` | `BaseMismatchDetails`: `expected`, `actual` for each path | yes |
| `BASE_TOO_OLD` | 409 | 4 | The base is too far behind mainline. The threshold is open; off by default in v0.1 (see D10) | `hum sync <draft>`; `hum submit <draft>` | `{base_seq, head_seq, limit}` | yes (off by default) |
| `MERGE_CONFLICT` | 409 | 4 | A three-way merge of some file fails during merge or sync. Acceptance item 7 | `hum conflicts <draft>`; `hum sync <draft>`; `hum resolve <draft> <path> --take draft\|target\|file` | `ConflictDetails` (see part 6) | yes |
| `CONFLICT_UNRESOLVED` | 409 | 4 | The draft still has unresolved conflicts, and the request writes the same file again or merges | `hum conflicts <draft>`; `hum resolve …` | `{paths}` | yes |
| `CASE_COLLISION` | 409 | 4 | Two paths differ only in case (or are equal after Unicode folding) and collide in the same directory | `hum conflicts <draft>`; `hum resolve <draft> <path> --take target` | `CollisionDetails`: `path`, `other_path` (when writing into a draft; at merge time it goes inside `ConflictDetails`) | yes |
| `FILE_DIR_CONFLICT` | 409 | 4 | One side treats `a` as a file, the other treats `a/` as a directory | Same as above | `CollisionDetails`: `path`, `other_path` | yes |
| `REF_MOVED` | 409 | 6 | During a merge someone else advanced mainline first, and the server still lost after retrying 5 times (initial value) | `hum submit <draft>` (same Idempotency-Key) | `RefMovedDetails`: `ref`, `attempts`, `head_seq` | yes |
| `DRAFT_CLOSED` | 409 | 5 | The draft is merged, abandoned or expired, and can no longer be written | `hum draft show <draft>`; `hum draft restore <draft>`; `hum draft new …` | `DraftClosedDetails`: `state`, `merged_seq`, `restore_until` | yes |
| `STACK_NOT_READY` | 409 | 7 | The draft below in the stack is not merged yet, so the one above cannot merge; or the one below has updates not yet picked up | `hum draft show <below>`; `hum submit <below>` | `StackDetails`: `draft_id`, `stacked_on` (the draft below), `below` (state of the draft below) | yes |
| `IDEM_IN_PROGRESS` | 409 | 6 | The previous request with the same Idempotency-Key is still being processed; the response carries a `Retry-After` header | Wait `Retry-After` seconds and resend as-is | `{}` | yes |
| `SECRET_NOT_REPLAYABLE` | 409 | 2 | A key create (`POST /keys`) or webhook create (`POST /webhooks`) already succeeded once, and is resent with the same Idempotency-Key and the same body. The plaintext (key secret, signing secret) is only in the first response and is not stored in the idempotency record, so a replay cannot return it. The server answers with this code instead of the original 201, and does not create a second one (see DECISIONS D40) | Key: `hum key revoke <key_id>`; webhook: `hum webhook rm <webhook_id>`; then create it again (the CLI uses a new Idempotency-Key) | Key: `{key_id}`; webhook: `{webhook_id}`. This is the one the first request created | yes (new) |
| `REV_MISMATCH` | 412 | 4 | The request's `expected_rev` is not the draft's current rev: another process wrote first | `hum draft show <draft>` | `RevMismatchDetails`: `expected`, `current` | yes |
| `TOO_LARGE` | 413 | 2 | A write exceeds a limit: inline content over 1 MB, a single upload over 100 MB, a batch over 1000 files (all initial values); a request body over the server limit (humd default 32 MiB) also returns this | Split it and write in smaller pieces | `{limit, actual}`; for the request body limit only `{limit}` | yes |
| `IDEM_KEY_REUSED` | 422 | 2 | The same Idempotency-Key was sent with a different body; this is a client bug | Use a new key (and report the problem) | `{}` | yes |
| `BLOB_MISSING` | 422 | 4 | The write references content that was not uploaded to this draft | `hum write <path> --draft <draft>` (uploads the missing content) | `BlobMissingDetails`: `missing[]` | yes |
| `HASH_MISMATCH` | 422 | 6 | The hash of the uploaded content differs from the one in the URL: the upload was corrupted | Upload again | `HashMismatchDetails`: `expected`, `actual`, `size` (bytes received) | yes |
| `NOT_TEXT` | 422 | 2 | A line-based read of a binary file | `hum cat <path>` (without `--lines`) | `{path}` | yes |
| `OUT_OF_DRAFT_SCOPE` | 422 | 3 | The written path is outside the scope declared when the draft was opened | `hum draft scope <draft> --add <path>` | `ScopeDetails`: `paths`, `scope` | yes |
| `FROZEN` | 423 | 7 | The ref is frozen (in v0.1 only `legacy/<repo>` is frozen, during import) | `hum refs` | `{ref, reason}` | yes |
| `RATE_LIMITED` | 429 | 6 | Requests are too fast; the response carries `Retry-After` and `RateLimit-*` headers | Wait a moment and resend as-is | `{}` | yes |
| `INTERNAL` | 500 | 1 | Server error | Report it with the request_id; a write request may be resent once with the same Idempotency-Key | `{}` | yes |
| `UNAVAILABLE` | 503 | 6 | Temporary problems such as a database failover or an object storage error; features the deployment has not enabled (events, webhooks, git import/export) also return it (09 9.7) | Back off and resend as-is | `{}` | yes |

Notes:

- `hum resolve --take file` is the CLI form; it means "use the content of my local file", and is `take: content` in the API. The API always names the three sides of a conflict `base` (common ancestor), `target` (the side being merged into) and `draft` (the draft itself), never ours/theirs; see D9.
- `RATE_LIMITED`, `UNAVAILABLE`, `REF_MOVED`, `IDEM_IN_PROGRESS`, `HASH_MISMATCH` and `INTERNAL` are marked safe to resend as-is; for `INTERNAL`, resending only once is recommended.
- In v0.1 `MERGE_NOT_ALLOWED` only rejects, and the draft is unchanged. The "turn it into pending review" behavior in section 7.1 waits for v0.2, when review ships; see D11.
- `SECRET_NOT_REPLAYABLE` is an exception to "same key, same body returns the original result" (section 9.6): for the two create endpoints whose responses carry plaintext, the idempotency record stores the result without the plaintext. A replay returns 409 with the id of what the first request created, so the caller can revoke or delete it and create it again. The replay response still carries the `Idempotent-Replayed: true` header.

## 4. Codes defined now, returned from v0.2

"Retention" means configuring "keep only the last N versions" for some paths in a repo's `.hum/merge.yaml`; content of older versions is reclaimed by a background job (design section 6.13). v0.1 only does the config, the tables, and skipping on export; the prune job ships in v0.2, so v0.1 never returns this code. But the shape it reports is fixed now, so the API does not change when v0.2 adds it.

| Code | HTTP | Exit code | When | Next commands (`next`) | details | v0.1 |
|---|---|---|---|---|---|---|
| `VERSION_PRUNED` | 410 | 5 | Reading an old version of a path under a retention rule, when that version has already been reclaimed by the prune job (section 8.6). Batch reads, directory listings, history and diffs do not fail the whole request; they only mark the affected files | `hum cat <path> --ref <oldest readable version>`; `hum log <path>` | `VersionPrunedDetails`: `path`, `version`, `pruned` (the pruned range `from`, `to`, `changes`), `oldest_kept` (the oldest version still readable), `rule` (which rule) | no (code defined now, sent from v0.2) |

Why 410 and not 404: 404 means "nothing here", so an agent would assume the path is wrong and look elsewhere. 410 means "it existed, but is gone", and the next command sends it straight to the oldest version still available.

How it differs from the reserved `PURGED` (also 410): `PURGED` is a manual purge by an admin and carries the deletion record id; `VERSION_PRUNED` is automatic reclaim by a rule and carries the oldest version still kept. If the same content hits both, `PURGED` is reported. Neither should be retried.

## 5. Reserved codes (not returned in v0.1)

These names are taken now so they are not later used to mean something else.

| Code | HTTP | Exit code | When it will be returned | Source |
|---|---|---|---|---|
| `REVIEW_REQUIRED` | 409 | 7 | Merge rules require a review that has not happened | Section 14 (section 7 calls it `NEEDS_REVIEW`) |
| `CHECKS_REQUIRED` | 409 | 7 | Merge rules require check results that are not there yet | Sections 7.10, 14.8 |
| `SECRET_BLOCKED` | 409 | 4 | A secret was found in the written content | Section 13.8 |
| `PURGED` | 410 | 5 | The content has been purged | Section 13.9 |
| `MOUNT_READ_ONLY` | 423 | 7 | The repo is still in its shadow-run period and read-only | Section 12.3 |
| `SESSION_PAUSED` | 429 | 7 | The agent session is paused | Section 9.8 |
| `CHILD_DRAFTS_OPEN` | 409 | 7 | The draft still has child drafts not folded back | Section 7.6 |
| `USE_FOLD` | 409 | 2 | A child draft must be folded back with fold; it cannot merge straight into mainline | Section 7.6 |

## 6. Conflict shape (`MERGE_CONFLICT` details)

Acceptance item 7 requires "the error code, file, line numbers, both sides' content and the next command". The shape (section 7.5):

```json
{
  "draft_id": "d_01JFR2K9Q8AB3CD4EF5GH6JK7M",
  "rev": 3,
  "base_seq": 1030,
  "against": "main@1042",
  "conflicts": [{
    "path": "/hum/internal/merge/diff3.go",
    "kind": "both_modified",
    "strategy": "text",
    "base": "sha256:…", "target": "sha256:…", "draft": "sha256:…",
    "target_changes": [{ "seq": 1037, "author": "user:bob", "agent_session": "s_91c2", "ticket": "HUM-9" }],
    "hunks": [{
      "base_lines": {"from": 40, "to": 42}, "target_lines": {"from": 40, "to": 43}, "draft_lines": {"from": 40, "to": 41},
      "base": "…", "target": "…", "draft": "…", "truncated": false
    }],
    "resolve": ["draft", "target", "content"]
  }]
}
```

Values of `kind`: `both_modified` (both sides changed the same spot), `modify_delete` (one side changed, the other deleted), `add_add` (both sides created a file with the same name and different content), `binary` (both sides changed a binary file), `mode` (the two sides changed the permission bits differently), `case_collision`, `file_dir`, `regenerate` (reserved: a generated file must be regenerated), `stack_parent_gone` (the draft below was abandoned).

`GET /drafts/{id}/conflicts` returns the same object, and so does the `draft.conflict` event.

## 7. Mapping from the old section 7 names

| Name in section 7.12 | Name used | Why |
|---|---|---|
| `PATH_INVALID` | `INVALID_PATH` | Section 9 spelling, lines up with `INVALID_ARGUMENT` |
| `FILE_DIR_COLLISION` | `FILE_DIR_CONFLICT` | Section 9 spelling |
| `STACK_PARENT_OPEN` | `STACK_NOT_READY` | Section 9 spelling; also covers "the draft below has updates not yet picked up" |
| `REF_FROZEN` | `FROZEN` | Section 9 spelling |
| `IDEMPOTENCY_KEY_REUSED` | `IDEM_KEY_REUSED` | Section 9 spelling |
| `BLOB_NOT_UPLOADED` | `BLOB_MISSING` | Section 9 spelling |
| `NEEDS_REVIEW` | `REVIEW_REQUIRED` (reserved) | Section 9 and 14 spelling |
| `CONFLICT_UNRESOLVED` | Kept | Not in section 9, but the write flow needs it |
| `IDEM_IN_PROGRESS` (409 + Retry-After) | Keep the section 7 behavior | Section 9 says "wait 30 seconds, then return 503"; holding the connection gains nothing |

HTTP statuses follow section 9: `OUT_OF_DRAFT_SCOPE`, `NOT_TEXT` and `HASH_MISMATCH` are all 422.
