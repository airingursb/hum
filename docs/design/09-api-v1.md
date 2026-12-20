# 9. API v1

humd exposes a single HTTP + JSON API. The `hum` CLI, the local MCP server `hum mcp`, the future web UI, and every adopter's adapter all call this same API; there are no private back-door endpoints. The source of truth for the API definition is `api/openapi.yaml` in the repo (OpenAPI: a standard format for describing HTTP APIs), defined by all three of us on Saturday morning; later changes need all three to agree. Below are this section's explanations and examples; for fields and error codes, `api/openapi.yaml` and `docs/errors.md` win. For how the few points that were out of sync during drafting were settled, see `docs/DECISIONS.md` (written below as "see Dx").

hum's API lives under `/api/v1`. An adopter that wants to expose it under a different prefix on its own gateway (e.g. `/api/code/v1/*`) just forwards to humd's `/api/v1/*` at the gateway; whether to register it in the adopter's own API registry is the adopter's business (section 15).

## 9.1 General conventions

| Topic | Convention | Why |
|---|---|---|
| Prefix | All endpoints live under `/api/v1`; health checks `/healthz` and `/readyz` have no prefix and need no key | The root path is kept for the future web UI and server-side MCP (`/mcp`) |
| Identity | Request header `Authorization: Bearer hum_…`. The plaintext key is `hum_` plus 43 base64url characters (32 random bytes); the server stores only the sha256 of the full plaintext, never the plaintext; there is also a key ID `k_<ULID>` unrelated to the plaintext (ULID: a time-sortable 26-character ID), used to refer to the key in logs and the audit log. No caching: every request hits the database, so a revocation takes effect on the next request (see D4). Key kinds (long-lived person keys, short-lived session keys, long-lived service keys for background programs, build keys), scope and issuance are in section 13 | Provenance (person, session, model, ticket) comes only from the key; self-reported request headers are not trusted; the plaintext does not contain the key ID, so logging the key ID never leaks the plaintext |
| Format | Requests and responses are UTF-8 JSON. Content hashes are always written as `sha256:<64 hex digits>`; git commit IDs are 40 hex digits; times are always RFC 3339, UTC, to the second; only `at` in `GET /audit` goes to microseconds, matching the precision used to compute hashes in the hash chain (D18), so clients can recompute from the returned fields | The prefix avoids ambiguity if the hash algorithm changes later |
| Paths | Absolute paths in the unified namespace, starting with `/` (e.g. `/hum/docs/a.md`); directory prefixes end with `/`. The server normalizes to Unicode NFC before processing and returns the normalized path; rules in 10.4. The CLI accepts relative forms (`docs/`) and expands them to `/<current repo>/docs/` itself (see D23) | macOS file names are NFD; without normalization you get "two files that look identical" |
| Repos | A repo = a top-level directory `/<name>/` in the namespace, registered in the `repos` table. Every written path must fall under a registered repo, otherwise 400 `INVALID_PATH` (`reason: outside_repo`). v0.1 allows one level only (see D2) | git import and export work per repo; "one git repo = one top-level directory" is simplest |
| Version syntax | Every parameter that takes a version (`ref`, `from`, `to`, `base`) accepts these forms in v0.1: `main` (latest mainline), `main@123456`, `legacy/<repo>` and `legacy/<repo>@88` (imported legacy line), `draft/d_01JF…` (latest draft rev) and `draft/d_01JF…@r3`, `git:<7–40 digit commit ID>` (mapped to a changeset via the mapping table, see section 12). `main-green` (green line: the latest mainline version that passed checks), `tag/*` and `release/*` are future forms; in v0.1 they return 400 `INVALID_ARGUMENT` instead of silently falling back to mainline (see D3) | Seqs only go up, so newer vs. older is obvious at a glance; an unrecognized name is an error, so an agent never thinks it is writing against the green line when it is actually on latest mainline |
| Version read | Whenever you read by a moving name like `main` or `draft/d_…`, the response header carries the version actually read: `X-Hum-Seq: 123456` for mainline, `X-Hum-Draft-Rev: 3` for drafts; the body also has `seq` (and `draft_rev`). Later reads by the client use `main@123456` | Guarantees a task sees one consistent version |
| Idempotency | Write endpoints must carry an `Idempotency-Key` header; replayed responses carry `Idempotent-Replayed: true`; rules and exceptions in 9.6 | Agents retry on timeout all the time |
| Request ID | Every response carries `X-Request-Id`; `request_id` in error bodies matches it, for log lookup | — |
| Client version | Clients send `User-Agent: hum/0.1.0 (…)`; the server returns its own version in the `Hum-Server-Version` response header | When something breaks, you know which version talked to which |

## 9.2 All endpoints

Paths omit the `/api/v1` prefix (health checks never had it). "Permission" means the op the key must have, one of `read`, `write`, `merge`, `admin`, `issue` (issue keys); these five are in effect in v0.1; `review`, `attest` (attach attestations) and `act_for` (act on behalf of others) are reserved (see D6). In addition, the path must fall within the key's path scope and directory permissions must allow it (section 13). The "v0.1" column: "Yes" is built this weekend, "Later" is after v0.1 (section 20).

| Category | Method and path | What it does | Permission | v0.1 |
|---|---|---|---|---|
| Read | `GET /refs` | List the lines (mainline, release lines, legacy lines) with their head version, head hash, and whether frozen | read | Yes (only `main` and `legacy/<repo>` lines) |
| Read | `GET /tree` | List a directory. Parameters `ref`, `path` (ending with `/`; `/` lists the repos), `depth` (default 1, max 8), `cursor`, `limit`. Returns name, type, content hash, size, mode. Subdirectories without permission simply do not appear | read | Yes |
| Read | `GET /files` | Read one file. Parameters `ref`, `path`, `lines` (optional, read by line ranges, multiple ranges allowed, e.g. `10-40,80-`, see D17), `hints` (active-change hints on by default). Text file content goes in `content`, binary in `content_b64`; over 1 MB you get a `download_url` valid for 5 minutes | read | Yes |
| Read | `POST /files:batchGet` | Batch read: `{ref, files: [{path, lines?}], hints?}`, up to 100 files at a time (initial value). A read-only POST, no Idempotency-Key needed. Missing files return `exists: false`; if any path is outside the key's scope, the whole request returns `PATH_FORBIDDEN` | read | Yes |
| Read | `GET /diff` | Net change per path under a prefix between two versions. Parameters `from` (exclusive), `to` (inclusive), `prefix`, `format` (`files` lists files only / `unified` includes line diffs) | read | Yes |
| Read | `GET /changesets/{seq}` | A changeset's metadata (message, provenance, review snapshot), which files it changed, and the matching git commit ID. Parameter `ref` defaults to `main`: line names contain slashes (`legacy/hum`) that would need escaping in the path, so it is a query parameter (see D16) | read (lists only files you have permission for) | Yes |
| Read | `GET /history` | A file's change history, newest first. Parameters `path`, `ref`, `expand`, `cursor`, `limit`. Crosses the import snapshot automatically into the legacy line (section 12); each entry carries the session ID and ticket. v0.1 does single files on mainline only | read | Yes |
| Read | `GET /blame` | Per-line origin: which changeset, session and ticket last changed each line | read | Later |
| Read | `GET /resolve` | Map an old git commit ID to a changeset. Parameters `repo` (repo name), `git` (commit ID, at least 7 digits, unique within the repo) | read | Yes |
| Read | `GET /active-changes` | Active-change hints: given a set of paths or prefixes (`paths`, comma-separated, up to 100), return which in-progress drafts are also changing them; `exclude_draft` excludes your own draft (9.5) | read | Yes |
| Read | `GET /retention` | Look up the retention for a path (6.13). Parameters `path`, `ref` (default `main`). Returns: which repo and which rule matched (`pattern`, `keep_versions`, `keep_days`, `export`), the version this rule set took effect from (`rule_set_seq`); the oldest still-readable version `oldest_kept`; how many ranges and how many changes in total have been pruned (all 0 in v0.1). With no matching rule it returns `{"path": …, "keep": "all"}`. CLI: `hum retention show <path>` | read | Yes (the prune job is in v0.2; in v0.1 `oldest_kept` is the path's first version) |
| Read | `GET /snapshots` | Download URL for the latest snapshot bundle of a prefix (all files under the prefix at a version, packed into one archive), for sandboxes and builds | read | Later |
| Upload | `POST /drafts/{id}/uploads:check` | Given a list of `{path, sha256, size}`, say for each whether it needs uploading (`need`). A read-only POST, no Idempotency-Key needed; the key needs write permission on every path. Answers only for this draft, never across drafts about "does the server have this content", to stop anyone probing by hash whether a file exists in someone else's repo (see D12, section 13). v0.1 has only one confidentiality level and answers truthfully; later, restricted directories always answer "please upload" | write | Yes |
| Upload | `PUT /drafts/{id}/uploads/{sha256}` | Upload one piece of content into this draft's staging area (streamed, up to 100 MB, `Content-Length` required). The server hashes as it receives; on mismatch it returns `HASH_MISMATCH` and keeps nothing. Content-addressed, so no Idempotency-Key; uploading the same content again returns 200. It becomes global content only on merge; abandoning the draft clears the staging area too | write | Yes |
| Upload | `POST /blobs/{sha256}:uploadUrl` | Over 100 MB: sign a 5-minute multipart direct-upload URL into the object storage staging area; the server reads it back to verify afterwards | write | Later |
| Drafts | `POST /drafts` | Open a draft: declare path scope, base, title, ticket; optionally stack on another draft (up to 4 levels). The response includes active-change hints | write | Yes (stacked drafts on Sunday) |
| Drafts | `GET /drafts` | List drafts, most recently active first. Parameters `owner` (default: your own), `state` (default: not closed), `prefix`, `cursor`, `limit` | read | Yes |
| Drafts | `GET /drafts/{id}` | Draft details: state, draft rev, base, path scope, changed files, number of unresolved conflicts, `merged_seq`, `merged_unchanged`. Visible to the draft owner and to keys with `merge` on all the draft's paths | read | Yes |
| Drafts | `GET /drafts/{id}/diff` | Changes in a draft rev relative to the base (or an earlier rev). Parameters `rev`, `against` (`base` / `r2`), `format` | read | Yes |
| Drafts | `GET /drafts/{id}/conflicts` | Unresolved conflicts, the same object as the `details` of `MERGE_CONFLICT`; an empty list when there are none. Used by the CLI's `hum conflicts` (see D15) | read | Yes |
| Drafts | `POST /drafts/{id}/changes` | Write a batch of changes into the draft, producing a new draft rev (9.4) | write | Yes |
| Drafts | `POST /drafts/{id}/scope` | Widen or narrow the declared path scope (`add`, `remove`, with `expected_rev`); re-checks the key and re-issues hints; does not create a new draft rev. Removing a prefix that still has changed files returns `INVALID_ARGUMENT` | write | Yes |
| Drafts | `POST /drafts/{id}/rebase` | Move the base to a new version (CLI: `hum sync`; `to` defaults to `main`): what merges cleanly is merged; what does not is recorded as conflicts, the new draft rev is still written, the draft becomes "conflicted", and 409 `MERGE_CONFLICT` is returned | write | Yes |
| Drafts | `POST /drafts/{id}/resolve` | Resolve conflicts: pick one strategy per path, `draft` (keep the draft's version) / `target` (take the side being merged into, i.e. drop the draft's change on this path) / `content` (supply resolved content directly). Produces a new draft rev; once all conflicts are resolved, the draft returns to "open" (see D9) | write | Yes |
| Drafts | `POST /drafts/{id}/merge` | Merge (CLI: `hum submit`): carries the draft rev to merge; merges directly if the rules are met (merge algorithm in section 7). A key without `merge` gets 403 `MERGE_NOT_ALLOWED` and the draft is unchanged (see D11) | merge | Yes |
| Drafts | `POST /drafts/{id}/abandon` | Abandon a draft (restorable within 30 days) | write (only your own; `admin` can abandon others') | Yes |
| Drafts | `POST /drafts/{id}/restore` | Restore an abandoned or expired draft (within 30 days of closing). The base is unchanged; conflicts surface at merge or sync time | write | Yes |
| Drafts | `POST /drafts/{id}/fork` | Fork a parallel draft from a draft rev (for trying two approaches) | write | Later |
| Drafts | `POST /drafts/{id}/children` | Open a child draft: when the child merges, it merges into the parent draft, not the mainline | write | Later |
| Drafts | `POST /drafts/{id}/fold` | Fold a child draft back into its parent | write | Later |
| Drafts | `POST /drafts/{id}/attestations` | Attach an attestation: which check ran, on which base, the result and a link, bound to (draft, draft rev, base version) | attest (CI service key) | Later |
| Direct write | `POST /commit` | Background programs write in one request: create a temporary draft → write → auto-pass by rules → merge | write + merge, and rules allow skipping review | Later |
| Direct write | `POST /revert` | Generate a revert draft for a given changeset | write | Later |
| Review | `POST /drafts/{id}/approvals` | Approve or request changes, bound to the draft rev and the content hashes of the files at that time | review | Later |
| Review | `GET /drafts/{id}/review-status` | Who still needs to approve, which files auto-pass by rule, which attestations are missing | read | Later |
| Admin | `POST /repos` | Create a repo (a repo = a top-level directory in the namespace, with config such as merge strategies and permissions; see section 5 and D2). Creating a repo does not create a directory; it appears with the first merged file; a duplicate name returns 409 `ALREADY_EXISTS` | admin | Yes |
| Admin | `GET /repos` | List repos the key can read | read | Yes |
| Admin | `GET /whoami` | Info about the current key (no plaintext); used by `hum key show` without a key ID | No extra permission | Yes |
| Admin | `POST /keys` | Issue a key: its paths must be covered by your own, its ops a subset of yours, its expiry no later than yours. The plaintext appears only once, in this response. Session keys must carry `agent_session` and `expires_in` (proposed maximum 12 hours). The first admin key does not go through the API; run `humd bootstrap` on the server to print it (see D7) | issue | Yes |
| Admin | `GET /keys` | List keys you issued (`admin` sees all), never with plaintext | issue | Yes |
| Admin | `GET /keys/{id}` | View one key (no plaintext). Visible to the key itself, anyone up its issuance chain, and `admin` | No extra permission | Yes |
| Admin | `DELETE /keys/{id}` | Revoke this key and every key it issued, effective on the next request. Anyone up its issuance chain, and `admin`, can revoke | issue | Yes |
| Admin | `POST /imports`, `GET /imports/{id}` | Import a git repo's full history (background job); check progress and verification results. The server fetches it itself and accepts only addresses it can reach (https or a path on the server); fetch credentials live in deployment config and are never passed through the API (see D22) | admin | Yes |
| Admin | `POST /exports`, `GET /exports/{id}` | Deterministically export a repo's mainline as git commits and push to a given remote (background job); check progress. Push credentials also live in deployment config | admin | Yes |
| Admin | `GET /mounts` | Mode of each mount (namespace prefix ↔ external git repo): shadow / primary / frozen, and how far the export lags | admin | Later |
| Admin | `POST /refs/{name}:freeze`, `:unfreeze` | Freeze or unfreeze a line (cutover windows, incidents) | admin | Later |
| Admin | `GET /audit` | Page forward through the audit log by ID (parameters `after`, `principal`, `action`, `limit`) | admin | Yes |
| Admin | `POST /audit:verify` | Recompute the audit log hash chain and each line's changeset chain from the start, reporting the first entry that does not match. A read-only POST, no Idempotency-Key needed | admin | Yes |
| Admin | `POST /admin/purge` | Purge a piece of content (section 13) | admin | Later |
| Health | `GET /healthz`, `GET /readyz` | Is it alive; can it reach PG and object storage | No key | Yes |
| Subscribe | `GET /events` | Pull events by ID (`after`), long polling (`wait` up to 60 seconds); filter by type and prefix (section 15) | read (only events on paths you have permission for) | Yes |
| Subscribe | `POST /webhooks`, `GET /webhooks`, `DELETE /webhooks/{id}` | Register, list and delete push URLs; pushes are signed (the signing secret is returned only once, at registration); failures are retried | admin | Yes |

## 9.3 Read examples

### Read a file by line range

An agent often only needs to look at one function; there is no need to fetch a several-thousand-line file in full. Reading by line range is sliced on the server before returning, so it is cheap.

```
GET /api/v1/files?ref=main&path=/hum/internal/merge/diff3.go&lines=10-40
Authorization: Bearer hum_…

200 OK
X-Hum-Seq: 1236
{
  "ref": "main",
  "seq": 1236,
  "draft_rev": null,
  "path": "/hum/internal/merge/diff3.go",
  "exists": true,
  "blob": "sha256:9f2c...e1",
  "mode": "file",
  "size": 6120,
  "is_text": true,
  "total_lines": 212,
  "ranges": [
    { "from": 10, "to": 40, "text": "func Merge3(base, ours, theirs []byte) (Result, error) {\n..." }
  ],
  "active_changes": [
    { "path": "/hum/internal/merge/diff3.go", "draft_id": "d_01JFQ8...",
      "owner": "user:peer1", "agent_session": "s_9c...", "ticket": "hum#40",
      "title": "append-only strategy", "rev": 2, "state": "open", "how": "modified",
      "last_active_at": "2026-12-19T09:12:03Z", "expires_at": "2026-12-19T11:12:03Z" }
  ]
}
```

| Case | Response |
|---|---|
| No `lines` | Full content: text in `content`, binary in `content_b64`; anything over 1 MB has no content and carries `download_url` instead (valid 5 minutes) |
| With `lines` | Returns `ranges`, each with the actual start and end lines; multiple ranges allowed (`10-40,80-`, where `80-` means to end of file). `blob` is always the hash of the whole file and can be used directly as `base_blob` for a later write (see D17) |
| `lines` beyond the file's line count | Truncated to the last line, `to` returns the actual value, `truncated: true`; a start line beyond the end returns empty content, not an error |
| `lines` on a binary file | 422 `NOT_TEXT` |
| How lines are counted | Split on `\n`, counting from 1; the `\r` of `\r\n` stays at the end of the line (content is stored byte for byte) |
| No permission | Ordinary directories return 403 `PATH_FORBIDDEN`, stating which permission is missing; restricted directories return 404, revealing nothing about existence (section 13) |
| The requested version was pruned by retention | 410 `VERSION_PRUNED`, with the oldest still-readable version in `details` (8.6; the code is defined now, the prune job arrives in v0.2) |

Content can only be fetched by "path + version"; there is no "download by hash" endpoint: if anyone could fetch by hash, that would bypass directory permissions. The server first confirms you have read permission on the path and that the path really has this hash at this version, then returns the content or signs a download URL. If the client's local cache already has the hash, the directory listing is enough and no download is needed (section 8).

### List a directory

```
GET /api/v1/tree?ref=main@1236&path=/hum/internal/&depth=1&limit=200

200 OK
{
  "ref": "main", "seq": 1236, "path": "/hum/internal/",
  "entries": [
    { "name": "api",   "type": "dir" },
    { "name": "core",  "type": "dir" },
    { "name": "merge", "type": "dir" },
    { "name": "doc.go", "type": "file", "mode": "file",
      "blob": "sha256:41ab...07", "size": 312 }
  ],
  "next_cursor": null
}
```

Sorted by the UTF-8 byte order of names. When `depth` is greater than 1, directory entries carry `children`; the `depth` cap starts at 8 to stop listing the whole repo in one go (estimate: initial value, tune by measurement). The cursor records the seq, so page two reads the same version as page one.

## 9.4 Write examples

### Open a draft

```
POST /api/v1/drafts
Idempotency-Key: sess-7f3a:turn-4:1
{
  "title": "diff3: keep trailing newline",
  "paths": ["/hum/internal/merge/"],
  "base": "main",
  "stacked_on": null,
  "ticket": "hum#42"
}

201 Created
{
  "draft_id": "d_01JFR2K9Q8...",
  "state": "open",
  "rev": 0,
  "base": { "ref": "main", "seq": 1234, "requested": "main",
            "stacked_on": null, "stacked_on_rev": null },
  "paths": ["/hum/internal/merge/"],
  "expires_at": "2027-01-02T10:00:00Z",
  "active_changes": [
    { "path": "/hum/internal/merge/diff3.go", "draft_id": "d_01JFQ8...",
      "owner": "user:peer1", "agent_session": "s_9c...", "ticket": "hum#40",
      "title": "append-only strategy", "rev": 2, "state": "open", "how": "modified",
      "last_active_at": "2026-12-19T09:12:03Z", "expires_at": "2026-12-19T11:12:03Z" }
  ]
}
```

- `paths` is the path scope this draft intends to change (learned from Lit's "declare intent first"): files or directory prefixes ending in `/`, no wildcards, up to 200. Permissions are checked against the key at open time, so out-of-scope paths get 403 right away instead of being discovered halfway through writing; active-change hints are also computed from it. Writing outside the scope later returns 422 `OUT_OF_DRAFT_SCOPE`; to widen the scope, open another draft or use `hum draft scope --add` (maps to `POST /drafts/{id}/scope`, which re-checks permissions and re-issues hints).
- When `base` is omitted, the latest mainline version is used; `base.requested` records what the client asked for (`main` if not given), and `base.seq` is the seq actually used. v0.1 has no check results and therefore no green line, so passing `main-green` returns 400 `INVALID_ARGUMENT`; whether the default should become the green line when v0.2 adds it is decided then (see D3, section 23).
- Setting `stacked_on` to another draft ID makes a stacked draft: the base follows that draft's latest draft rev (`base` is ignored), and this draft cannot merge until that one has (section 7). Up to 4 levels.
- `ticket` is used only when the key carries no ticket; provenance comes from the key.
- A draft expires after 14 days without activity (`expires_at`), and can be restored within 30 days of expiring or being abandoned.

### Write into a draft

```
POST /api/v1/drafts/d_01JFR2K9Q8.../changes
Idempotency-Key: sess-7f3a:turn-4:2
{
  "expected_rev": 0,
  "message": "keep trailing newline in Merge3",
  "changes": [
    { "path": "/hum/internal/merge/diff3.go", "op": "modify",
      "base_blob": "sha256:9f2c...e1", "new_blob": "sha256:c07d...5a", "mode": "file" },
    { "path": "/hum/internal/merge/diff3_test.go", "op": "add",
      "content_b64": "cGFja2FnZSBtZXJnZQo...", "mode": "file" },
    { "path": "/hum/internal/merge/old.go", "op": "delete",
      "base_blob": "sha256:77e0...3b" }
  ]
}

200 OK
{
  "draft_id": "d_01JFR2K9Q8...",
  "rev": 1,
  "state": "open",
  "base_seq": 1234,
  "changed": [
    { "path": "/hum/internal/merge/diff3.go",      "op": "modify", "rev": 1,
      "base_blob": "sha256:9f2c...e1", "new_blob": "sha256:c07d...5a", "mode": "file" },
    { "path": "/hum/internal/merge/diff3_test.go", "op": "add",    "rev": 1,
      "base_blob": null, "new_blob": "sha256:5b19...c2", "mode": "file" },
    { "path": "/hum/internal/merge/old.go",        "op": "delete", "rev": 1,
      "base_blob": "sha256:77e0...3b", "new_blob": null }
  ],
  "auto_merged": [],
  "active_changes": []
}
```

| Field | Description |
|---|---|
| `expected_rev` | The draft rev I think the draft is at. If it is not the latest → 412 `REV_MISMATCH`, which stops two processes writing into one draft at once |
| `op` | `add` / `modify` / `delete` / `chmod` (mode only). Rename = delete the old path + add the new path with `copy_from`; v0.1 has no separate rename op; rename detection is done afterwards by a background job |
| `base_blob` | This path's content in the draft's current view (the draft's version if the draft changed it, otherwise the draft's base version). Required for `modify`, `delete`, `chmod`, not for `add`; mismatch → 409 `BASE_MISMATCH`, with `expected` and `actual` for each path in `details`. This guarantees an agent never overwrites content it has not seen |
| `content_b64` / `new_blob` / `copy_from` | `add` and `modify` give new content in exactly one of these (see D13): up to 1 MB can be inline (base64); larger content is first uploaded with `PUT /drafts/{id}/uploads/{sha256}` into this draft's staging area and then referenced by hash; referencing something not uploaded to this draft → 422 `BLOB_MISSING`; `copy_from` copies a file at some version (`{path, version}`) |
| `mode` | `file` / `exec` / `symlink` (content is the target) / `gitlink` (external submodule, content is its commit ID, see section 12) |
| `resolve` | `true` means this write also resolves the unresolved conflict on this file (same as `take: content`) |
| `message` | Description of this draft rev, optional |

Up to 1000 changes per request (initial value). The server checks in this order (if any step fails, the whole batch is rejected; nothing is half-written): key path scope → draft owner and draft state → the draft's declared scope → path rules (10.4) → whether the draft stacked underneath is up to date → `expected_rev` → each path's `base_blob` → whether these files have unresolved conflicts (if so, 409 `CONFLICT_UNRESOLVED`, unless the change carries `resolve: true`) → whether content has been uploaded. Only when all pass is a new draft rev written, the draft rev incremented, and the idempotent result recorded. Once review exists, the parts of earlier approvals covering files changed here become void (section 14); v0.1 has no review.

### Merge (`hum submit`)

```
POST /api/v1/drafts/d_01JFR2K9Q8.../merge
Idempotency-Key: sess-7f3a:turn-5:1
{ "rev": 1 }

200 OK
{
  "merged": true,
  "unchanged": false,
  "ref": "main",
  "seq": 1237,
  "changeset_hash": "sha256:e3b1...9d",
  "auto_merged": [
    { "path": "/hum/internal/merge/diff3.go", "with": "main@1235", "with_seq": 1235, "strategy": "text" }
  ],
  "dropped": [],
  "attempts": 1
}
```

- `rev` must equal the draft's current draft rev.
- `auto_merged` lists files that were automatically three-way merged with others' changes on the mainline during the merge, so both review and later investigation can see "this was merged automatically". `dropped` lists paths removed from this change because both sides already have the same content. `attempts` is how many times the compare-and-swap (check that the mainline head is still the version I expected, and only then write) ran: the algorithm in section 7 merges each file outside the transaction first, then does one compare-and-swap on the mainline head; on losing, it re-checks only files others changed in the meantime, up to 5 times (initial value), after which it returns 409 `REF_MOVED` and the client retries with the same Idempotency-Key (see D24).
- **No content change**: when every file in the draft already equals the current mainline version, no changeset is created and the mainline seq does not increase; it still returns 200 with `unchanged: true`, `seq` set to the current mainline seq, `changeset_hash` set to `null`, and `dropped` listing every path. The `unchanged` field is always present (normally `false`), so clients need not check whether it exists. The draft closes as "merged", with `merged_unchanged: true` in `GET /drafts/{id}`; the audit log still records an entry with result "no change" (`unchanged`); no `changeset.merged` event is sent, only `draft.state_changed` (with `unchanged: true`); the idempotent result is still stored (7.14, see D29). A mode-only change counts as a change and produces a version as usual.
- A key without `merge` → 403 `MERGE_NOT_ALLOWED`, draft state unchanged; someone with `merge` merges through the same endpoint (v0.1 does not yet move the draft to "in review", see D11).
- If the draft changes the `retention:` section (retention) of the repo's `.hum/merge.yaml`: at merge, the compiled result of this section in the draft is compared with the mainline's; if they differ, the key must have `admin`, otherwise 403 `OP_FORBIDDEN` (`need: admin`). This stands in for "only a person may approve this section" while v0.1 has no review (6.13, see D30). A malformed `.hum/merge.yaml` (retention with neither number set, a number below 1, a bad path pattern, etc.) returns 400 `INVALID_ARGUMENT`, with `details` pointing at the file and line (see D27).

### When it does not merge: structured conflicts

```
409 Conflict
{
  "error": {
    "code": "MERGE_CONFLICT",
    "message": "1 path could not be merged into main@1238",
    "next": [
      "hum conflicts d_01JFR2K9Q8...",
      "hum sync d_01JFR2K9Q8...",
      "hum resolve d_01JFR2K9Q8... /hum/internal/merge/diff3.go --take draft|target|file"
    ],
    "details": {
      "draft_id": "d_01JFR2K9Q8...",
      "rev": 1,
      "base_seq": 1234,
      "against": "main@1238",
      "conflicts": [
        {
          "path": "/hum/internal/merge/diff3.go",
          "kind": "both_modified",
          "strategy": "text",
          "base":   "sha256:9f2c...e1",
          "target": "sha256:a4e8...10",
          "draft":  "sha256:c07d...5a",
          "target_changes": [
            { "seq": 1238, "author": "user:peer1", "agent_session": "s_9c...",
              "draft_id": "d_01JFQ8...", "ticket": "hum#40" }
          ],
          "hunks": [
            { "base_lines":   { "from": 31, "to": 33 },
              "target_lines": { "from": 31, "to": 32 },
              "draft_lines":  { "from": 31, "to": 34 },
              "base": "...", "target": "...", "draft": "...", "truncated": false }
          ],
          "resolve": ["draft", "target", "content"]
        }
      ]
    },
    "request_id": "req_01JFR3...",
    "retryable": false
  }
}
```

The three sides of a conflict are always called `base` (common ancestor), `target` (the side being merged into, usually the mainline) and `draft` (the draft itself), never ours / theirs: in git those two words swap meaning between rebase and merge, and agents and people both get them wrong; in hum a draft always merges into a line, so these three names are unambiguous (see D9). `target_changes` says who changed the other side, in which session and under which ticket. When a hunk's text is too long, `hunks` omits the full text and sets `truncated: true`; read it by line range instead.

Conflict kinds: `both_modified` (both sides changed the same place and it does not merge), `modify_delete` (one side modified, the other deleted; no automatic choice), `add_add` (both sides created the same path with different content), `binary` (both sides changed a binary file), `mode` (both sides changed the mode differently), `case_collision` (names differ only in case), `file_dir` (the same path is a file on one side and a directory on the other), `regenerate` (reserved: a file configured per path as "regenerate", such as a lock file, is not merged but sent back for regeneration), `stack_parent_gone` (the draft stacked underneath was abandoned). The agent edits per `hunks` and writes again (with `resolve: true`), or calls `POST /drafts/{id}/resolve` to pick a strategy, then merges again. `GET /drafts/{id}/conflicts` and the `draft.conflict` event carry this same object.

## 9.5 Active-change hints

The platform knows what every in-progress draft is changing, so you need not wait until merge to collide: when you read a file, open a draft, or widen a draft's scope, it also tells you "other drafts are changing these files too". **Hint only, never block**: Lit uses hard locks (file "leases"), and if an agent dies midway the lock blocks everyone else; hum borrows only its "hints expire" idea.

```
GET /api/v1/active-changes?paths=/hum/internal/merge/,/hum/docs/merge.md

200 OK
{
  "items": [
    { "path": "/hum/internal/merge/diff3.go", "draft_id": "d_01JFQ8...",
      "owner": "user:peer1", "agent_session": "s_9c...", "ticket": "hum#40",
      "title": "append-only strategy", "rev": 2, "state": "open", "how": "modified",
      "last_active_at": "2026-12-19T09:12:03Z", "expires_at": "2026-12-19T11:12:03Z" },
    { "path": "/hum/docs/merge.md", "draft_id": "d_01JFQC...",
      "owner": "user:peer2", "agent_session": null, "ticket": null,
      "title": "merge docs", "rev": 0, "state": "open", "how": "declared",
      "scope": "/hum/docs/",
      "last_active_at": "2026-12-19T10:01:40Z", "expires_at": "2026-12-19T12:01:40Z" }
  ]
}
```

| Rule | Description |
|---|---|
| Granularity | File level first. Each item carries `how`: `modified` means the other draft has already changed this file; `declared` means the other draft has only declared a path containing it (intends to change it, has not written yet), in which case `scope` holds the prefix the other draft declared (see D14). Line level would require computing a diff on every write; we will see later whether it is worth it |
| Expiry | Each hint carries `expires_at` = that draft's last activity (`last_active_at`) + the hint lifetime (initial value 2 hours, see 7.9). Expired hints stop appearing; the draft itself is unaffected, and writing again brings them back |
| Which drafts count | State open, in review, mergeable or conflicted, and active within the hint lifetime |
| What never appears | Your own draft (`exclude_draft`; excluded automatically when opening a draft or widening scope); merged, abandoned and expired drafts; paths you have no read permission for (never reveal that others are changing restricted directories) |
| How to use it | On seeing a hint, an agent can wait for the other draft to merge before starting, stack on the other draft, or change other files instead; people can look up the other side by `owner` and `ticket` to talk it over |

## 9.6 Idempotency

"Idempotent" means that sending the same request any number of times has the same effect as sending it once.

1. Write endpoints must carry an `Idempotency-Key` header (up to 200 characters). Missing → 400 `IDEM_KEY_REQUIRED`; over 200 characters → 400 `INVALID_ARGUMENT`; neither consumes the Idempotency-Key. The `hum` CLI and `hum mcp` generate it automatically: `<session>:<turn>:<write number>` when there is a session, a ULID otherwise; retries reuse the same key. Only two kinds of request need none: read-only POSTs (`POST /files:batchGet`, `POST /drafts/{id}/uploads:check`, `POST /audit:verify`), and the content-addressed upload `PUT /drafts/{id}/uploads/{sha256}` (uploading the same content again already just returns 200).
2. The scope of an idempotency record = sha256(the person or program behind the key ‖ method ‖ route ‖ `Idempotency-Key`), with the sha256 of the request body stored alongside. So the same key used on different endpoints never collides, and different principals using the same key do not affect each other (see D21).
3. Same key, same request body → return the original result directly (same status code and body), with the response header `Idempotent-Replayed: true`, without executing again; same key, different request body → 422 `IDEM_KEY_REUSED` (this is a client bug).
   - **Exception: the two create endpoints whose responses contain plaintext secrets** (the key plaintext from `POST /keys`, the signing secret from `POST /webhooks`). The plaintext is given only in the first response; the idempotency record stores the result with the plaintext removed, and `idempotency_keys` never holds a usable secret (D4 and D38 still hold). So when the first request succeeded and the same key arrives with the same body, it does not return the original 201 but 409 `SECRET_NOT_REPLAYABLE`, with `details` naming the one created the first time (`{key_id}` or `{webhook_id}`), and still with the `Idempotent-Replayed: true` response header; the caller revokes that key (or deletes that push URL) and creates it again. A second one is still never created. If the first request did not succeed (e.g. 403), what is stored is the error itself, and a replay is still byte-for-byte identical (see D40).
4. If the first request with a key is still being processed when a second arrives → immediately return 409 `IDEM_IN_PROGRESS` with `Retry-After`; the client waits that many seconds and resends with the same key. The connection is not held open waiting for the first to finish: holding it ties up connections and leaves the client unable to tell whether the service is really unavailable (see D5).
5. Who writes it: the API layer claims a row as soon as it receives a write request (state "in progress", 60-second lease); the core layer writes the final result in the same database transaction as the business write (encoding the result as a response and storing it before committing). Since the result lands in the same transaction as the business data, a process crash between the two can never produce "changed but not recorded" or "recorded but not changed" (see D21).
6. Retention: always 14 days (`idempotency_keys.expires_at` = creation time + 14 days, code constant `core.IdempotencyTTL`, see D1). Resending after expiry still does not take effect twice; the real second safeguard is state checks: writes into a draft carry `expected_rev` and `base_blob`, merges carry `rev`; after 14 days the draft is either merged (a resend gets 409 `DRAFT_CLOSED`, with `merged_seq` in `details`) or expired.

## 9.7 Error codes

**The format is all caps with underscores** (e.g. `MERGE_CONFLICT`); the HTTP status is the response's own status and is not repeated in the body. Reasons: in JSON and logs it stands out at a glance from field names (all lowercase) and is easy to search; Lit does the same (see D5).

Every error body has the same shape:

```
{
  "error": {
    "code": "PATH_FORBIDDEN",
    "message": "key k_01JFR3ZB8W... cannot write /hum/cmd/humd/main.go",
    "next": ["hum key show"],
    "details": { "path": "/hum/cmd/humd/main.go", "need": "write",
                 "key_id": "k_01JFR3ZB8W...", "key_paths": ["/hum/docs/"] },
    "request_id": "req_01JFR3...",
    "retryable": false
  }
}
```

| Field | Always present? | Description |
|---|---|---|
| `code` | Yes | The error code; once shipped, its meaning never changes |
| `message` | Yes | English description for people; may change; programs must not parse it |
| `next` | Yes | Next commands you can copy (learned from Lit: errors carry a fixed error code plus a "suggested fix"); placeholders in angle brackets are filled with real values by the server. An agent reading an error looks here first |
| `details` | Yes | Per-code structured info, `{}` if none; shapes per code in the table below and in `api/openapi.yaml` |
| `request_id` | Extra | Same as the `X-Request-Id` response header; include it when reporting problems |
| `retryable` | Extra | `true` means resending as-is (with the same Idempotency-Key) is safe |

The table below lists every error code (32 returned in v0.1, 1 returned only from v0.2, 8 reserved), and matches `docs/errors.md` and `internal/apierr`. "Exit code" is the `hum` CLI's exit code when it hits this code (9.10). For how a few names used earlier in section 7.12 map to these, see section 7 of `docs/errors.md`.

| HTTP | Error code | When | Next command (`next`) | Exit code | v0.1 |
|---|---|---|---|---|---|
| 400 | `INVALID_ARGUMENT` | A parameter is missing, malformed or has an unrecognized value (e.g. the version name `main-green`, not recognized in v0.1); the merged draft has a malformed `.hum/merge.yaml` (`details` is `file`, `line`, `field`, `reason`) | `hum <command> --help` | 2 | Yes |
| 400 | `INVALID_PATH` | Invalid path: contains `..`, `.` segments, empty segments, control characters or backslashes; too long (4,096 bytes total / 255 bytes per segment); under a reserved path (`.git/`, `.hum/local/`); not absolute; or not under any repo. `details` is `path`, `reason` | `hum help paths` (path rules in 10.4) | 2 | Yes |
| 400 | `IDEM_KEY_REQUIRED` | A write endpoint was called without `Idempotency-Key` | Run it through the `hum` CLI (which adds it automatically) | 2 | Yes |
| 401 | `UNAUTHENTICATED` | No key, a wrong key, or a revoked key | `export HUM_KEY=<key>`; `hum auth set --key-file <file>` | 3 | Yes |
| 401 | `KEY_EXPIRED` | The key has expired (most common with session keys). `details` is `key_id`, `expired_at` | Ask the issuer to sign a new one: `hum key create --paths <prefix> --ops <ops>`; session keys are re-signed by the adapter | 3 | Yes |
| 403 | `PATH_FORBIDDEN` | The path is outside the key's path scope, or directory permissions deny it. `details` is `path`, `need`, `key_id`, `key_paths` | `hum key show` to see the scope; ask someone with permission to sign one with a wider scope | 3 | Yes |
| 403 | `OP_FORBIDDEN` | The key lacks this op (e.g. a read-only key writing, an ordinary key issuing keys); the draft changes the retention section and the merging key lacks `admin` (see D30). `details` carries `need`, `key_ops` | `hum key show` | 3 | Yes |
| 403 | `MERGE_NOT_ALLOWED` | The key has `write` but not `merge`, yet tried to merge (issued with `--can-merge=false`). Draft state unchanged | Hand the draft ID to someone who can merge: `hum submit <draft> --rev <rev>` | 3 | Yes |
| 404 | `NOT_FOUND` | Path, version, draft, changeset, key, background job or repo does not exist; also returned for restricted directories without permission, revealing nothing about existence | `hum ls <parent dir>`; `hum draft list` | 5 | Yes |
| 409 | `ALREADY_EXISTS` | Duplicate repo name; repo already imported | `hum repo list` | 5 | Yes |
| 409 | `BASE_MISMATCH` | On write, a file's `base_blob` does not match the draft's current view (someone changed it first, or you hold stale content). `details` carries `expected` and `actual` per path | `hum cat <path> --ref draft/<draft>` to re-read; `hum sync <draft>` | 4 | Yes |
| 409 | `BASE_TOO_OLD` | The draft's base lags the mainline too far (threshold configured in versions or days): far behind, three-way merges are slow and what reviewers see is stale. In v0.1 the code is defined but off by default (threshold = unlimited, see D10). Reading an old version pruned under "keep only the last N versions" does not return this; it returns 410 `VERSION_PRUNED` | `hum sync <draft>`, then `hum submit <draft>` | 4 | Yes (off by default) |
| 409 | `MERGE_CONFLICT` | On merge or sync, some files do not three-way merge. `details` is the structured conflict (9.4) | `hum conflicts <draft>`; `hum sync <draft>`; `hum resolve <draft> <path> --take draft\|target\|file` | 4 | Yes |
| 409 | `CONFLICT_UNRESOLVED` | The draft still has unresolved conflicts and you wrote the same file (without `resolve: true`) or tried to merge. `details` is `paths` | `hum conflicts <draft>`; `hum resolve …` | 4 | Yes |
| 409 | `CASE_COLLISION` | After the write or merge, one directory would hold two names differing only in case (e.g. `Foo.ts` and `foo.ts`). Judged by Unicode case folding, not PG's `lower()` (which handles ASCII only). `details` is `path`, `other_path` | `hum conflicts <draft>`; `hum resolve <draft> <path> --take target`, or rename one with `hum mv` | 4 | Yes |
| 409 | `FILE_DIR_CONFLICT` | The same path is a file on one side and a directory on the other (one added `bar`, one added `bar/baz.ts`). `details` is `path`, `other_path` | Same as above | 4 | Yes |
| 409 | `REF_MOVED` | On merge, the compare-and-swap lost to others on all 5 retries (initial value) (the mainline is very busy). `details` is `ref`, `attempts`, `head_seq` | Run the same command again (same Idempotency-Key): `hum submit <draft>` | 6 | Yes |
| 409 | `DRAFT_CLOSED` | The draft is merged, abandoned or expired, and cannot be written or merged again. `details` is `state`, `merged_seq`, `unchanged`, `restore_until` | `hum draft show <draft>`; within 30 days of closing, `hum draft restore <draft>`; or `hum draft new …` | 5 | Yes |
| 409 | `STACK_NOT_READY` | The draft stacked underneath has not merged, so this one cannot; or the one underneath has updates this one has not caught up with | `hum draft show <lower draft>`; merge the lower one first: `hum submit <lower draft>` | 7 | Yes |
| 409 | `IDEM_IN_PROGRESS` | The previous request with the same Idempotency-Key is still being processed; the response carries `Retry-After` (9.6) | Wait `Retry-After` seconds and resend as-is | 6 | Yes |
| 409 | `SECRET_NOT_REPLAYABLE` | A create-key or create-webhook request already succeeded and was resent with the same Idempotency-Key and the same body; the plaintext is given only once and cannot be recovered by replay (the exception in item 3 of 9.6, D40). `details` is `key_id` or `webhook_id` | `hum key revoke <key_id>` or `hum webhook rm <webhook_id>`, then create again | 2 | Yes (new) |
| 412 | `REV_MISMATCH` | `expected_rev` is not the draft's latest draft rev (another process just wrote into this draft). `details` is `expected`, `current` | `hum draft show <draft>` for the latest draft rev, then write | 4 | Yes |
| 413 | `TOO_LARGE` | A write exceeds a limit: inline content over 1 MB, a single upload over 100 MB (v0.1 has no multipart), a batch over 1000 files (all initial values). `details` is `limit`, `actual`. Also, for every endpoint that reads a request body (all write endpoints and read-only POSTs), a whole body over the server limit (humd default 32 MiB) returns this code, with only `limit` in `details` | Split it and write again; use multipart upload later | 2 | Yes |
| 422 | `IDEM_KEY_REUSED` | Same Idempotency-Key, different request body | Use a new key (this is a client bug; report it to hum) | 2 | Yes |
| 422 | `BLOB_MISSING` | Content referenced by the write has not been uploaded to this draft. `details` is `missing[]` | Upload first, then write; `hum write <path> --draft <draft>` uploads missing content automatically | 4 | Yes |
| 422 | `HASH_MISMATCH` | The sha256 computed from uploaded content does not match the one in the URL (usually a truncated transfer). `details` is `expected`, `actual` | Upload again: `hum write <path> --draft <draft>` | 6 | Yes |
| 422 | `NOT_TEXT` | Reading a binary file by line, or asking for a line diff of one | `hum cat <path>` (drop `--lines`, read the whole file) | 2 | Yes |
| 422 | `OUT_OF_DRAFT_SCOPE` | The written path is outside the scope declared when opening the draft. `details` is `paths`, `scope` | `hum draft scope <draft> --add <path>` | 3 | Yes |
| 423 | `FROZEN` | This line is frozen (in v0.1 only `legacy/<repo>` is frozen, during import; later also cutover windows and incident handling). `details` is `ref`, `reason` | Wait for it to unfreeze; `hum refs` to see status | 7 | Yes |
| 429 | `RATE_LIMITED` | Rate limit exceeded (9.8). Response headers carry `Retry-After` and `RateLimit-*` | Wait `Retry-After` seconds, then retry with the same Idempotency-Key | 6 | Yes |
| 500 | `INTERNAL` | Server bug | Report a bug with `request_id`; write ops may retry once with the same Idempotency-Key | 1 | Yes |
| 503 | `UNAVAILABLE` | Temporarily unavailable (PG failover, object storage errors) | Retry with the same Idempotency-Key, exponential backoff | 6 | Yes |
| 410 | `VERSION_PRUNED` | This path is configured to "keep only the last N versions", and the requested version has been pruned by the prune job (6.13). `details` carries `path`, `version`, the pruned range `pruned` (`from`, `to`, `changes`), the oldest still-readable version `oldest_kept`, and which rule applied `rule`; in batch reads, directory listings, history and diffs, only the affected paths are marked, without failing the whole request (8.6) | `hum cat <path> --ref <oldest_kept>`; `hum log <path>` to see change records | 5 | Later (code defined now, prune job in v0.2) |
| 409 | `REVIEW_REQUIRED` | Approvals required by review rules are incomplete (section 14). `details` says who is still needed | `hum review status <draft>` | 7 | Reserved |
| 409 | `CHECKS_REQUIRED` | Checks required by rules have not passed, or this draft rev on this base has no attestation yet | `hum review status <draft>` to see what is missing; run the checks, then merge | 7 | Reserved |
| 409 | `SECRET_BLOCKED` | The draft contains content that looks like a secret (it can be stored in the draft but cannot merge into any line); new content produced by automatic merges is rescanned too | Remove the secret, then `hum write`; if it is a false positive, ask an admin to allow it | 4 | Reserved |
| 409 | `CHILD_DRAFTS_OPEN` | The draft still has child drafts not folded back (7.6) | List the child drafts and fold them first | 7 | Reserved |
| 409 | `USE_FOLD` | A child draft must be folded into its parent and cannot merge directly into the mainline (7.6) | Use the fold-child-draft command instead | 2 | Reserved |
| 410 | `PURGED` | This content has been purged; only the record remains (section 13) | Do not retry | 5 | Reserved |
| 423 | `MOUNT_READ_ONLY` | This prefix is still in shadow run; the source of truth is another git platform, and it is read-only in hum (section 12) | Keep changing it on the original platform; use hum after cutover | 7 | Reserved |
| 429 | `SESSION_PAUSED` | The same session exceeded the limit 10 times within an hour; its writes are paused and the key owner has been notified | Wait for the owner to handle it: `hum key resume <key>` | 7 | Reserved |

Some notes:

- **Path collisions are reported in two places**: if the path itself is invalid, the write returns 400 `INVALID_PATH` right away; a name that differs only in case from an existing name on the line is only known at write or merge time and returns 409 `CASE_COLLISION`.
- **Why `VERSION_PRUNED` is 410 and not 404**: 404 means "nothing here", and an agent would assume the path is wrong and look elsewhere; 410 means "it existed but is gone", and the next command sends it straight to the oldest version still kept. The difference from the reserved `PURGED` (also 410): `PURGED` is a manual purge by an admin, `VERSION_PRUNED` is automatic pruning by rule; when the same content hits both, `PURGED` is reported. Neither should be retried.
- **Merging content identical to the mainline is not an error**; it returns 200 with `unchanged: true` (9.4).
- **Features not enabled in a deployment return 503 `UNAVAILABLE`**: events (`GET /events`), push URLs (`/webhooks`), and git import/export (`/imports`, `/exports`) are not in the core; humd wires them in from deployment config (the `Events`, `Webhooks` and `Jobs` interfaces in `internal/api`). When not wired in, these endpoints return 503 `UNAVAILABLE` after checking the key and permissions, with `message` "<feature> is not enabled on this server", empty `details`, and no Idempotency-Key consumed. There is no separate "not implemented" code, to avoid one more code; clients back off on 503 as usual, and admins see from the error and server logs that the config is off.
- **A malformed ID in the path is treated as not found**: when the ID in `/imports/{job_id}`, `/exports/{job_id}` or `DELETE /webhooks/{hook_id}` does not match the format, return 404 `NOT_FOUND` directly, without calling the backend or consuming the Idempotency-Key; `GET /imports/{job_id}` finding an export job (or vice versa) also returns 404.
- **`DELETE /webhooks/{hook_id}` returns 204 with no body**; replaying with the same Idempotency-Key also returns 204 with an empty body, and the idempotency record stores an empty body.
- **Clients handle unknown error codes by HTTP status**: 429 and 503 back off and retry with the same Idempotency-Key; other 4xx are not retried; 5xx are treated as internal errors. So adding new error codes within v1 is not a breaking change.

## 9.8 Pagination, rate limit, API versioning

### Pagination

- Lists that can get long (`/tree`, `/history`, `/drafts`, `/keys`) use cursor pagination: parameters `limit` (default 100, max 1,000, initial values) and `cursor`; the response returns `next_cursor`, with `null` meaning the end. No page numbers: data keeps changing, and paging by number skips and repeats items.
- The cursor is an opaque string; clients pass it back as-is and must not parse it. Directory listing cursors record the seq, so page two reads the same version as page one even if the mainline moves in between.
- Events and the audit log already have ever-increasing IDs, so they page by ID directly: parameter `after` (return IDs greater than it), and pass the returned `next_after` as `after` next time.
- Each endpoint has a fixed sort order: directory listings by name byte order; history by seq, newest first; drafts by last activity time, newest first, then by draft ID; events and the audit log by ID, oldest first.

### Rate limit (initial values, tuned by measurement after launch)

| Who | Write requests | Uploads | File reads |
|---|---|---|---|
| Each short-lived session key (one agent session) | 60 per minute | 200 MB per hour | 3,000 per minute |
| Each person (all keys under them combined) | 5x the session quota | 5x the session quota | 5x the session quota |
| Long-lived service keys (background programs) | Configured per key | Configured per key | Configured per key |

Exceeding the limit returns 429 `RATE_LIMITED` with `Retry-After`; every response carries `RateLimit-Limit`, `RateLimit-Remaining` and `RateLimit-Reset` headers so clients can slow down early. If the same session exceeds the limit 10 times within an hour, its writes are paused and an event is pushed to notify the key owner (v0.1 only goes as far as 429; pausing and `SESSION_PAUSED` come later). v0.1 counts per key, with counters in the memory of a single humd process; with multiple instances, later move them to PG or Redis, or pin each key to one instance (open, see D26).

### API versioning

- The major version is in the path (`/api/v1`). Within v1, only additions, no changes: you may add endpoints, optional parameters, response fields, error codes and enum values; you may not rename, remove fields or change a field's meaning.
- Clients must tolerate unknown fields and unknown enum values (e.g. a new conflict kind is handled as "other conflict"), never failing to parse the whole response because of one extra value.
- A truly incompatible change opens `/api/v2`; v1 and v2 coexist for a while (how long is open), and the `Deprecation` response header tells old clients to upgrade.
- The server version (`Hum-Server-Version`) and the API version are separate: humd 0.1, 0.2 and 1.0 can all serve only `/api/v1`.

## 9.9 MCP tool list

`hum mcp` is a local MCP server (MCP: the common protocol agents use to call external tools) over standard input/output, written with the official Go SDK (maturity to be confirmed). It does nothing on its own: each tool calls one or more of the endpoints above, filling in the key and Idempotency-Key. How to attach it to Claude Code or Codex is in 10.9. Server-side MCP (for agents without even local commands, such as those in cloud sandboxes) comes later.

| Tool | Parameters | What it does | Endpoint | v0.1 |
|---|---|---|---|---|
| hum_read | `path`, `ref`?, `lines`? | Read a file, optionally just some lines; the response includes active-change hints | `GET /files` | Yes |
| hum_read_many | `paths[]`, `ref`? | Read several files at once | `POST /files:batchGet` | Yes |
| hum_list | `path`, `ref`?, `depth`? | List a directory | `GET /tree` | Yes |
| hum_log | `path`, `limit`? | View a file's change history | `GET /history` | Yes |
| hum_diff | `from`, `to`, `prefix` | Differences between two versions | `GET /diff` | Yes |
| hum_show | `changeset` (e.g. `main@1237`) | View a changeset | `GET /changesets/{seq}?ref=…` | Yes |
| hum_active | `paths[]` | Which drafts are also changing these paths | `GET /active-changes` | Yes |
| hum_draft_open | `title`, `paths[]`, `base`?, `stacked_on`?, `ticket`? | Open a draft | `POST /drafts` | Yes |
| hum_draft_status | `draft` | View the draft's state, draft rev, what changed, and its conflicts | `GET /drafts/{id}` + `/diff` + `/conflicts` | Yes |
| hum_write | `draft`, `path`, `content`, `base_blob`? | Write a file (without `base_blob`, it uses the hash it last read). Content over 1 MB is an error, telling the agent to use the CLI instead | `POST /drafts/{id}/changes` | Yes |
| hum_delete | `draft`, `path` | Delete a file | `POST /drafts/{id}/changes` | Yes |
| hum_submit | `draft`, `rev`? | Merge; on conflict, return a structured conflict | `POST /drafts/{id}/merge` | Yes |
| hum_sync | `draft`, `to`? | Move the draft's base to the latest; return what was auto-merged and which conflicts remain | `POST /drafts/{id}/rebase` | Yes |
| hum_resolve | `draft`, `path`, `take` (`draft` / `target` / `content`), `content`? | Resolve one conflict | `POST /drafts/{id}/resolve` | Yes |
| hum_abandon | `draft` | Abandon a draft | `POST /drafts/{id}/abandon` | Yes |
| hum_review_status | `draft` | Who still needs to approve, which attestations are missing | `GET /drafts/{id}/review-status` | Later |

Optional parameters not in the table: `hum_list` and `hum_log` take `cursor` (paging), `hum_delete` takes `base_blob`, `hum_abandon` takes `reason`. On success each tool returns the matching endpoint's response body unchanged; `hum_draft_status` returns `{"draft": …, "diff": …, "conflicts": …}`, the three values being the unchanged response bodies of the three endpoints. The `content` of `hum_write` and `hum_resolve` is text; over 1 MB it fails locally with 413 `TOO_LARGE` and is never sent to the server.

The tool list is deliberately kept to about a dozen: only what agents need to change code and docs; admin ops (issuing keys, creating repos, import/export, the audit log) are not in MCP and are CLI-only. Reason: agents decide on their own when to call MCP tools, and admin ops should not be something they click on their own. When a tool fails, it returns the error object from 9.7, and the agent can follow the commands in `next`.

## 9.10 CLI output conventions

| Convention | Description |
|---|---|
| JSON by default | On success, standard output is one JSON object (the API response body unchanged, plus `"ok": true`); on failure, standard output is the error object from 9.7 (plus `"ok": false`). Agents need not guess the format; they just read one object |
| `-H` for people | Tables, colors, relative times; the `-H` format is not guaranteed stable, so scripts must not parse it |
| Standard error | Only progress and debug info (enabled by `-v`), never results |
| Never prompts | Never asks "are you sure" or for a password: the key is read from the `HUM_KEY` environment variable or `--key-file`; dangerous ops need an explicit flag (e.g. `--yes`). Learned from Lit: an agent stuck on a prompt waiting for input wastes the whole turn |
| Long lists | With `--jsonl`, one object per line, streamed as fetched (the CLI does the paging itself) |
| Batch runs | (Later) `hum batch` reads standard input, one JSON command per line, and returns one result per line, saving repeated process startups |

Exit codes (matching section 2 of `docs/errors.md` and `internal/apierr`):

| Exit code | Meaning | Error codes | What the caller does |
|---|---|---|---|
| 0 | Success | — | — |
| 1 | Internal error, unclassified error | `INTERNAL`, and unknown 5xx codes | Look at the error object; report the problem with `request_id` |
| 2 | Bad arguments, or the request itself must change | Argument parse failures, `INVALID_ARGUMENT`, `INVALID_PATH`, `IDEM_KEY_REQUIRED`, `TOO_LARGE`, `IDEM_KEY_REUSED`, `NOT_TEXT`; reserved `USE_FOLD`; other unknown 4xx codes | Change the command and try again; do not resend as-is |
| 3 | Identity or permission | `UNAUTHENTICATED`, `KEY_EXPIRED`, `PATH_FORBIDDEN`, `OP_FORBIDDEN`, `MERGE_NOT_ALLOWED`, `OUT_OF_DRAFT_SCOPE` | Do not retry; ask someone to issue a key or change the scope |
| 4 | Conflict, or stale view of content | `BASE_MISMATCH`, `BASE_TOO_OLD`, `MERGE_CONFLICT`, `CONFLICT_UNRESOLVED`, `CASE_COLLISION`, `FILE_DIR_CONFLICT`, `REV_MISMATCH`, `BLOB_MISSING`; reserved `SECRET_BLOCKED` | Follow `next` to re-read, sync, resolve |
| 5 | Does not exist or is closed | `NOT_FOUND`, `ALREADY_EXISTS`, `DRAFT_CLOSED`; v0.2's `VERSION_PRUNED`; reserved `PURGED` | Change the target, or restore the draft |
| 6 | Resend as-is later | `REF_MOVED`, `IDEM_IN_PROGRESS`, `HASH_MISMATCH`, `RATE_LIMITED`, `UNAVAILABLE`; unknown 429 and 503 codes | Rerun as-is (same Idempotency-Key) |
| 7 | Waiting on a person or a state change | `STACK_NOT_READY`, `FROZEN`; reserved `REVIEW_REQUIRED`, `CHECKS_REQUIRED`, `MOUNT_READ_ONLY`, `SESSION_PAUSED`, `CHILD_DRAFTS_OPEN` | Do not retry; wait for someone else to act |

The CLI itself first backs off and retries 3 times on exit code 6 (initial value; intervals settled together on Saturday, see D1) before reporting to the caller, so when an agent sees 6 the retries have already happened.
