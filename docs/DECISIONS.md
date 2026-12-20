# Decisions for Saturday morning (hum v0.1)

These are the places where design sections did not line up, or said nothing, found while drafting `migrations/0001_init.sql`, `api/openapi.yaml`, `docs/errors.md`, `internal/apierr` and `internal/core`. Each entry says what the drafts do now ("Proposal") and why. The three of us go through them Saturday morning: if we agree, the drafts stand; if not, we change the drafts, and these files change together.

A few terms first:

- **Draft**: the workspace for one change; only its owner can see it before it is merged (section 7).
- **Base**: the mainline version the draft started from.
- **Idempotency-Key**: a string in the write request header; resending with the same key takes effect only once (section 7.7).
- **Line** (ref / line): a sequence of changes ordered by seq; `main` is mainline, `legacy/<repo>` is imported old history.
- **Key** (access key): the credential for calling the API, carrying its own path scope and allowed ops (section 13.1).
- **CAS** (compare-and-swap): an update carries "what I think the current value is" and does nothing if it does not match; used to stop two people changing the same thing at once.

The first five entries are the "places where sections do not line up yet" listed at the top of the design. Part two was found while drafting. Part three (from D27 on) was added after the 12-18 design revision: hum became "a versioned file store for agents that holds both code and docs", its first user is a large knowledge base repo, and two general capabilities were added, "keep only the last few versions" and "unchanged content creates no new version".

Two terms added on 12-18:

- **Retention**: in a repo's `.hum/merge.yaml`, configure "keep only the last few versions" for some paths; content of older versions is reclaimed by a background job, leaving only a record "there were N changes here" (design section 6.13). v0.1 only does the config, the tables, and skipping these paths on export; the prune job is in v0.2.
- **Prune**: a background job removes old versions outside retention from the interval table, then deletes the content after a grace period. Reading a pruned version returns 410 `VERSION_PRUNED`.

---

## 1. The five items listed at the top of the design

### D1. How long idempotency records are kept

- Disagreement: sections 6 and 7 say a flat 14 days; section 9 says "writes tied to a draft are kept until the draft's restore window ends (at most 14 + 30 days); writes not tied to a draft are kept 7 days".
- **Proposal: a flat 14 days.** Table `idempotency_keys.expires_at = created time + 14 days`, code constant `core.IdempotencyTTL`.
- Reasons:
  1. One number is easy to remember and test, and the cleanup job deletes by one time only.
  2. A resend after expiry still does not take effect twice: draft writes carry `expected_rev` (CAS on the draft rev) and `base_blob`, and merges carry `rev`; after 14 days the draft is either merged (a resend gets `DRAFT_CLOSED`, which has `merged_seq`) or expired. The real second safeguard is these state checks, not the idempotency record.
  3. Section 9's per-draft retention means storing a draft id in the idempotency table and changing the expiry as the draft state changes. That is extra sync logic, and all it buys is getting the original response back on a replay during the 30-day restore window, which is of little use.
- To decide together: how many times the CLI retries on its own (initial value 3) and the interval.

### D2. What a "repo" is

- Disagreement: section 6 uses a `repos` table and defines a repo as "a top-level prefix in the namespace"; the glossary in section 5 and `hum repo create` in section 9 do not follow this yet.
- **Proposal: repo = top-level directory `/<name>/`, registered in the `repos` table.** Every written path must fall under a registered repo, otherwise `INVALID_PATH` (`reason: outside_repo`). v0.1 allows only one level (`/hum/`, not `/team/hum/`).
- Reasons:
  1. git import and export work per repo (the `legacy/<repo>` line, `git_map` split by repo); a one-to-one mapping "one git repo = one top-level directory" is simplest.
  2. `.hum/merge.yaml` (merge rules) lives per repo under `/<repo>/.hum/`; it only has an owner once repo boundaries are clear.
  3. The `mounts` in section 6 is really this table; no separate table.
- API: `POST /repos` (create a repo, needs admin), `GET /repos`. Creating a repo does not create the directory; it appears on the first merge of a file.
- To decide together: change the "repo" row in the section 5 glossary to this definition; whether to allow multiple levels later (`/team/hum/`) is left for v0.2.

### D3. What base to use when opening a draft without one

- Disagreement: section 7 says "use the latest mainline until the green line exists"; sections 9 and 13 mark it open. There is also a small conflict: for an undefined version name, section 7 says "fall back to mainline", section 8 says "error", and section 9 lists `main-green` as an alias.
- **Proposal: default to the latest mainline. v0.1 does not accept `main-green`, `tag/*` or `release/*`; passing one returns `INVALID_ARGUMENT`.**
- Reasons:
  1. The green line (`main-green`, "the latest mainline version where all checks passed") depends on check results. v0.1 has no check results, so no green line; the `pointers` table is not created this time.
  2. Erroring on an unknown name is safer than silently falling back to mainline: the agent would think it is writing against the green line when it is really against the latest mainline, and problems would be impossible to trace.
  3. When v0.2 adds the green line, whether the default changes to the green line is decided then; the `base` field in the API is already a string, so adding values does not break old clients.
- The open-draft response records what the client asked for in `base.requested` (`main` if nothing was passed), and the seq actually used in `base.seq`.

### D4. Key format

- Disagreement: section 6 says key id `hk_`, plaintext `hum_<key id>_<random>`; section 13 says `humk_`; section 9 says nothing and refers to section 13. Section 6 says the server caches keys for 30 seconds; section 13 says no caching.
- **Proposal:**
  - Plaintext = `hum_` + 43 base64url characters (32 random bytes).
  - The database stores only the sha256 of the whole plaintext (`access_keys.secret_sha256`, unique index), never the plaintext.
  - Key id = `k_` + ULID (a time-sorted 26-character ID), unrelated to the plaintext, used to refer to the key in logs and audit.
  - No caching; each request looks it up in the database once (a primary key lookup, cheap); a revocation takes effect on the next request.
- Reasons:
  1. With no key id in the plaintext, printing the key id in logs leaks no part of the plaintext; the `hum_` prefix is enough for secret scanners to recognize.
  2. Hash only: a stolen database yields no usable keys. 32 random bytes need no salted slow hash.
  3. No caching: v0.1 request volume is small, and in exchange revocation is immediate, and acceptance item 10 is easier to test.
- How a key is sent: `Authorization: Bearer hum_…`.

### D5. Error code style and names

- Disagreement: sections 7.12 and 9.7 differ on seven names (`PATH_INVALID` / `INVALID_PATH` and so on), and on a few HTTP statuses.
- **Proposal: UPPER_SNAKE; names follow section 9; keep `CONFLICT_UNRESOLVED`, which only section 7 has; `IDEM_IN_PROGRESS` follows section 7 (return 409 at once with `Retry-After`), not section 9 ("hold for 30 seconds, then return 503").** The full table and the mapping are in `docs/errors.md`.
- Reasons: section 9 is the external API section, so its names win and the change is smallest; holding a connection for 30 seconds has no benefit, ties up the connection, and leaves the client unable to tell whether the service is really unavailable.
- One more code was added, `ALREADY_EXISTS` (409), for a duplicate repo name or a repeat import; neither section mentions it.
- Error body: `{"error":{"code","message","next","details"}}`, all four required; plus two optional fields `request_id` and `retryable`. The `http` field in the section 9 example is dropped (it duplicates the HTTP status).

---

## 2. Other items found while drafting

### D6. What a key stores: a path list + an ops list

- Disagreement: section 6's `access_keys` uses a `grants` JSON plus boolean columns like `can_merge` and `can_act_for`; sections 13 and 15 use two lists, `paths` and `ops`.
- **Proposal: `paths text[]` + `ops text[]`.** v0.1 accepts the ops `read`, `write`, `merge`, `admin`, `issue`; `review`, `attest` and `act_for` are reserved. The `merge` op replaces the `can_merge` column.
- Reasons: acceptance items 2 and 10 (`--paths docs/`, a write to `src/` rejected) only need "path prefix + op"; two arrays are the simplest to check, and "subset" is easy to compute when issuing child keys.
- CLI: `hum key create --paths docs/ --can-merge=false` (the form in acceptance item 2) stays as a shorthand, equivalent to `--ops read,write`.

### D7. Where the first admin key comes from

- The design does not say.
- **Proposal: run `humd bootstrap --principal user:<name> --author-name … --author-email …` on the server**, which prints one key with `paths=["/"]` and all five ops, printed only this once. It refuses to run again if the table already has any key. The API has no matching endpoint.
- Reasons: nothing goes over the network, and no plaintext secret goes in a config file.

### D8. Where git author name and email for export are stored

- Design section 12.4 requires deterministic export (the same history exported twice gives the same commit hashes), but `changesets` has only `author` (like `user:alice`), not the name and email git needs.
- **Proposal: store `author_name` and `author_email` on the key; copy them to `changesets.author_name` and `author_email` on merge.** Export reads only the change table and never goes back to the key (keys may be changed or deleted).
- For imported old history, name and email come straight from the git commit.

### D9. What the three sides of a conflict are called

- Disagreement: section 7 calls them `base`, `target`, `draft`; the examples in sections 9 and 15 use `ours`, `theirs`.
- **Proposal: always `base` (common ancestor), `target` (the side being merged into, usually mainline), `draft` (the draft itself).** When resolving, `take` is `draft`, `target` or `content` (called `file` in the CLI).
- Reasons: in git, ours / theirs mean opposite things in rebase and merge, and agents and people often get them wrong; in hum a draft always merges into a line, so the three names are never ambiguous.

### D10. Base too old (`BASE_TOO_OLD`)

- Section 7 mentions "reject when the base is too far behind", with no threshold.
- **Proposal: define the code now, off by default in v0.1 (threshold = unlimited).** Keep the setting, and decide once we see how far behind bases actually get.

### D11. What happens to a draft without merge permission

- Section 7.1 says "when the key has no merge permission, submit turns the draft into pending review". v0.1 has no review.
- **Proposal: v0.1 returns 403 `MERGE_NOT_ALLOWED` directly, and the draft state is unchanged; someone with `merge` merges it through the same endpoint.** "Turn into pending review" is added in v0.2 along with review.

### D12. Uploaded content hangs under the draft

- Disagreement: section 7 has `POST /drafts/{id}/uploads:check` and `PUT /drafts/{id}/uploads/{sha256}`; section 9 has `/blobs/...`.
- **Proposal: follow section 7, under the draft.** Uploaded content goes into this draft's staging area (the `uploads` table) first, and becomes global content only on merge.
- Reasons: "does the server already have this content" is never answered across drafts, which stops anyone probing with a hash for whether a file exists in someone else's repo (section 13.5); when a draft is abandoned, its staging area is cleared with it. v0.1 has only one confidentiality level, so `check` answers truthfully.
- Single upload limit 100 MB (initial value), no chunked upload; chunking goes to v0.2.

### D13. Fields of one write change

- **Proposal: the section 9 fields: `path`, `op` (`add` / `modify` / `delete` / `chmod`), `base_blob`, `mode` (`file` / `exec` / `symlink` / `gitlink`), and new content as one of three: `content_b64` (up to 1 MB), `new_blob` (already uploaded), `copy_from` (copy from a file at some version). Plus `resolve: true`, meaning this write also resolves the conflict on this file.**
- `base_blob` is the key part: required for modify and delete, it says "I am changing the copy I looked at"; on mismatch it is `BASE_MISMATCH`, which guarantees an agent never overwrites content it has not seen.
- Rename = delete the old one + add the new one with `copy_from`; v0.1 has no separate rename op.

### D14. Active-change hints

- Section 7.9: when someone else's draft is also changing the same path, mention it in the responses for reading a file and opening a draft, without blocking.
- **Proposal: field name `active_changes`; each entry has `how`: `modified` (the other draft has already changed this file) or `declared` (the other draft only declared a path that includes it); valid for 2 hours (initial value; the section 9 example says 24 hours, section 7 wins).** A separate query endpoint `GET /active-changes`. Acceptance item 12 uses it.

### D15. Endpoints not in the design table but added in the drafts

| Endpoint | Why it was added |
|---|---|
| `GET /drafts/{id}/conflicts` | Conflicts are returned once in the error, but must be queryable again at any time; used by `hum conflicts` |
| `POST /drafts/{id}/scope` | Needed by `hum draft scope --add` (it is the next command for `OUT_OF_DRAFT_SCOPE`) |
| `POST /drafts/{id}/restore` | Section 7.1 says "restorable within 30 days" but had no endpoint |
| `GET /keys/{id}`, `GET /whoami` | Needed by `hum key show` (the next command for `PATH_FORBIDDEN`) |
| `GET /imports/{id}`, `GET /exports/{id}` | Import and export are background jobs; progress and verify results must be queryable |
| `GET /healthz`, `GET /readyz` | Acceptance item 1, "the health check passes" |

### D16. Reading one change by seq

- **Proposal: `GET /changesets/{seq}?ref=main`** (`ref` defaults to `main`), not `/refs/{ref}/changesets/{seq}`.
- Reasons: line names contain slashes (`legacy/hum`); putting them in the path needs escaping and is error-prone.

### D17. Reading by line

- **Proposal: both `GET /files?lines=10-40,80-` and the batch read `POST /files:batchGet` support multiple ranges and return `ranges[]`, each with its actual start and end lines. `blob` is always the hash of the whole file.** A line read of a binary file returns `NOT_TEXT`. A full read of a file over 1 MB returns a download link valid for 5 minutes.

### D18. Audit table and algorithm

- Disagreement: section 6 has `audit_log` + `audit_chain_head` (a single row storing the latest entry's id and hash); section 13 has `audit_writes` partitioned by month.
- **Proposal: follow section 6, no partitioning.** Each entry's hash = sha256(previous hash + this entry's content joined in a fixed order); the exact format is in the comments of `internal/core/admin.go`. Three more columns, `on_behalf_of`, `error_code`, `idem_key`; rejected writes are recorded too (`result = denied`).
- Reasons: v0.1 data is small, and partitioning can come later; a single-row chain head with a row lock keeps the chain from forking under concurrent writes. Acceptance item 17, "edit one row by hand and `hum audit verify` reports which", relies on recomputing this chain.

### D19. Event push tables

- Disagreement: section 6 has three tables, `outbox` + `webhooks` + `webhook_deliveries`; section 15 has one `subscriptions` table with delivery state.
- **Proposal: `outbox` (events waiting to be pushed, with the union of both sections' fields) + `webhooks` (one table holding both subscription info and delivery progress, one cursor per subscription). No `webhook_deliveries`.**
- Reasons: delivering in order per subscription and stopping in place to retry on failure (the section 15 semantics) only needs "how far we have pushed", not one row per delivery. Acceptance item 16, "the receiver is down, and events are pushed again after it recovers", relies on this cursor.
- Signature: `Hum-Signature: t=<timestamp>,v1=<HMAC-SHA256>`; the signing secret is stored in the database encrypted with the deployment's master key `HUM_MASTER_KEY` (section 15).
- Backoff cap 10 minutes (initial value).

### D20. Which events v0.1 pushes

- **Proposal: five: `changeset.merged`, `draft.conflict` (these two are required), `draft.created`, `draft.revised`, `draft.state_changed` (done along the way so adopters can see progress; `draft.state_changed` was added on 12-18, and "unchanged content" merges are announced through it, see D29). `retention.pruned` is reserved for the v0.2 prune job.** Events carry no file content; with more than 200 files, only the first 200 are included plus `files_truncated: true`. The pull endpoint `GET /events?after=…&wait=…` (long polling, at most 60 seconds) uses the same format as push.

### D21. Who writes the idempotency record

- **Proposal: the API layer claims a row first when a request arrives (state "in progress", 60-second lease); the core layer writes the final result in the same database transaction as the business data.** How: the API layer passes an `Idempotency` struct to the core layer's write method, carrying a function that encodes the result into the response; the core layer calls it before committing the transaction.
- Reasons: the result and the business data land in the same transaction, so a process crash between them can never leave "changed but not recorded" or "recorded but not changed".
- Idempotency scope = sha256(key principal + method + route + key), so different people using the same key do not affect each other.
- Writes that do not go through the core layer (added 12-18): `POST /imports` and `POST /exports` insert into `bridge_jobs`, and `POST /webhooks` and `DELETE /webhooks/{hook_id}` change `webhooks`; `internal/store` calls `Idempotency.Encode` in the same transaction to write the result (`gitbridge.IdemJobStore`, `store.EventsAPI`), just like the core layer; the API layer's later `Complete` then becomes a no-op.
- Exception: the results stored for `POST /keys` and `POST /webhooks` carry no plaintext, and a replay returns 409 `SECRET_NOT_REPLAYABLE`; see D40.

### D22. git import and export

- **Import**: `POST /imports` only accepts addresses the server can reach (https or a path on the server), and the server fetches them itself. CLI "import from a local directory" is not in v0.1. Fetch credentials go in the deployment config, not through the API.
- **Export**: `POST /exports`; push credentials also go in the deployment config.
- Both are background jobs, with a `bridge_jobs` table added to record progress and results (the design has no such table).
- Import takes only the first-parent chain into `legacy/<repo>`; side-branch commits are recorded in `git_map` pointing to the commit that merged them. After import, the final tree is written to `main` as one "import snapshot" change, and every commit's tree hash must match the original repo (acceptance item 3).

### D23. Paths in the API are always absolute

- **Proposal: every path in the API is absolute and starts with `/`, like `/hum/docs/a.md`; directory prefixes end with `/`. The CLI may accept relative forms (`docs/`) and expands them to `/<current repo>/docs/`.** The server normalizes everything to NFC (a standard Unicode form, so the same character never has two encodings) and returns the normalized path.
- The `docs/` and `src/` in acceptance items 2 and 10 are the CLI form.

### D24. 20 processes merging at once (acceptance item 8)

- What the drafts do: a merge first merges each file outside the transaction, then does one CAS on the mainline head; on losing, it re-checks only the files others changed in the meantime, and the server retries at most 5 times (initial value); if that still fails, it returns `REF_MOVED` (exit code 6), and the CLI retries 3 more times with the same Idempotency-Key.
- To decide together: whether 5 + 3 attempts are enough at 20 concurrent. Proposal: run acceptance item 8 during Saturday night's integration to see how many retries actually happen; if not enough, tune the initial values, not the structure.

### D25. Tables deferred past v0.1

`pointers` (green line and tags), `approvals` (review), `attestations` (check results), `acl_rules` (per-directory permissions), `snapshots` (snapshot bundles), `read_audit_hourly` (read stats) are not created this time; the top of the migration file says so. The four retention tables are created in v0.1; see D32. Columns in section 6.9 kept for later (such as fork and confidentiality level) are kept and marked "reserved"; v0.1 code does not read them.

**Proposal: as above.** Later tables go in new migration files; 0001 is not changed.

### D26. Other initial values

All are marked "initial value", to be tuned once running; changing one means changing only the constant:

| What | Initial value | Where |
|---|---|---|
| How long an inactive draft lives before expiring | 14 days | `core.DraftTTL` |
| How long after abandon / expiry a draft can be restored | 30 days | `core.DraftRestoreWindow` |
| Active-change hint lifetime | 2 hours | `core.ActiveHintTTL` |
| Idempotency record retention | 14 days | `core.IdempotencyTTL` |
| Idempotency "in progress" lease | 60 seconds | `core.IdempotencyLease` |
| Maximum draft stack depth | 4 | `core.MaxStackDepth` |
| Server attempts to win the mainline head on merge | 5 | `core.MergeCASAttempts` |
| CLI automatic retries | 3 | CLI |
| Inline content limit | 1 MB | `core.InlineContentLimit` |
| Single upload limit | 100 MB | `core.MaxUploadSize` |
| Maximum files per write | 1000 | API `maxItems` |
| Maximum files per batch read | 100 | API `maxItems` |
| Page size default / max | 100 / 1000 | `core.DefaultPageLimit` / `MaxPageLimit` |
| Maximum tree listing depth | 8 | `core.MaxTreeDepth` |
| Download link lifetime | 5 minutes | `core.DownloadURLLifetime` |
| Maximum session key lifetime | 12 hours (proposal) | Checked when issuing keys |
| Maximum event long poll | 60 seconds | API `wait` |
| Maximum files per event | 200 | `core.EventFilesLimit` |
| Webhook retry backoff cap | 10 minutes | Deployment config |
| Rate limit | Per key, counted in process memory | Enough for a single v0.1 instance; move to PG or Redis for multiple instances |
| Retention: minimum time after a version is replaced before it can be reclaimed | 24 hours | `core.RetentionMinAge` (deployment config `HUM_RETENTION_MIN_AGE`), used in v0.2 |
| Retention: grace period from removing interval rows to deleting content | 7 days | `core.RetentionGracePeriod`, used in v0.2 |
| Retention: paths per prune job batch | 500 | `core.RetentionBatchPaths`, used in v0.2 |

---

## 3. Added after the 12-18 design revision

### D27. Retention defaults and minimums (section 23, row 28)

- Disagreement: option A in section 23 row 28 says "both must be set, no default"; the field table in section 6.13 says "set at least one; when both are set, the looser wins", and in its example the `owners.json` rule sets only `keep_versions: 5`.
- **Proposal: no defaults; set at least one of `keep_versions`, `keep_days`, each at least 1; when only one is set, the other means "no limit from it".** If neither is set, or a number is below 1, the merge returns 400 `INVALID_ARGUMENT`, with details pointing to the line (`ConfigInvalidDetails`). Global minimum retention 24 hours, grace period 7 days, both adjustable in deployment config.
- Reasons: this capability makes content unrecoverable, so no default forces whoever configures it to think it through; but "both must be set" is awkward for the most common form, "keep only the last 1 version" (you would have to make up a number of days), so only at least one is required. The table's check constraint `CHECK (keep_versions IS NOT NULL OR keep_days IS NOT NULL)` follows this; if Saturday decides "both must be set", change it to two `NOT NULL`s.
- Paths like "copies whose originals live elsewhere" should be configured with `keep_versions: 1` (section 6.13).

### D28. Are paths under retention exported to git (section 23, row 29)

- **Proposal: option A of section 12.11, not exported by default (`export: skip`, currently the only value), done in v0.1.**
- Reasons: export rules are frozen once used (section 12.4); after content is reclaimed, the same commit can no longer be exported with the same hash, and option B (export only the latest content) would make the same commit export different content today and next month. If v0.1 does not do this, no deployment can configure a `retention:` section until it is done, or commits exported before and after would not match.
- How: when exporting version N, judge by the rule set in effect at version N (the latest set in `retention_rule_sets` with `source_seq <= N`), not by today's; in the version where a rule is added, those files look deleted in git, and they reappear in the version where it is removed, with a line `Hum-Retention: skip <pattern>` added to the commit message; change sets that only touch such paths produce no git commit. The core layer interface is `Bridge.RetentionRulesAt`.
- Acceptance item 13 now checks this (with a separate test repo configured with a retention rule).

### D29. How "unchanged content" is returned (section 7.4 step 7a, section 7.14)

- The design settled on "no change set, mainline seq does not go up, return 200 with the current seq and `unchanged: true`". Below is what the design left open and the drafts filled in:
- **Proposal:**
  - The merge response **always has** the `unchanged` field (normally `false`), so clients do not have to check whether it is present; with `unchanged: true`, `seq` is the current mainline seq (not plus 1), `changeset_hash` is `null`, and `dropped` lists every path. The HTTP status is just 200, not 204 or 304: 204 has no body, 304 is for caching, and both would give clients one more branch.
  - The draft is closed as "merged", with an extra column `drafts.merged_unchanged = true` (section 6.9 does not have this column); `GET /drafts/{id}` returns `merged_unchanged`, so someone looking at the draft does not go looking for a change set that does not exist.
  - The audit log still records an entry, with `result` taking a new value 3, "no change" (`unchanged`).
  - No `changeset.merged` is sent; `draft.state_changed` (with `unchanged: true`) is sent instead. v0.1 did not originally have this event; it is added now (D20).
  - Idempotency is stored as usual; a replay returns the same result.
  - "Only the mode bits changed" counts as a change and creates a version as usual.
- In v0.1 the only path to write to mainline is merge (direct background commits via `POST /commit` come after v0.1); the same applies when `POST /commit` is added.
- One thing left open: **when content written into a draft is the same as the draft's current content (`POST /drafts/{id}/changes`), should that also produce no new draft rev**. The design only covers mainline. Proposal: ignore it in v0.1: an extra draft rev has no side effects, and step 7a catches it on merge.

### D30. Who can change the retention section

- Section 6.13: reducing retention, or adding a rule to new paths, makes old content get reclaimed and unrecoverable, so changes to the `retention:` section are "human approval only"; v0.1 has no review, so only a key with admin rights can merge a draft that changes this section.
- **Proposal: on merge, compare the compiled `retention:` section in the draft with the one on mainline; if they differ, the key must have `admin`, otherwise 403 `OP_FORBIDDEN` (`need: admin`).** Changing only the `rules:` section (merge modes) is unaffected.
- Reasons: use an existing code instead of adding one; `MERGE_NOT_ALLOWED` means "lacks merge", which does not fit here.

### D31. Are change sets skipped on export recorded in git_map

- Section 12.11 says "record a 'skipped' row in git_map (relation value decided Saturday)".
- **Proposal: no.** The primary key of `git_map` is (repo, git commit id), and a skipped change set has no commit id of its own; forcing a row in would mean inventing an id or changing the primary key. To answer "which git commit does main@N map to", take the last export row (relation 3) in `git_map` with `seq <= N`: its tree is the same as the exported tree of main@N. Export progress is still recorded in `repos.last_exported_seq` (skipped ones count as seen; see `ExportRecord.SkippedThrough`). `GET /resolve` (git commit id to change set) is unaffected.
- To decide together: for a skipped change set, should the `git_commits` field in `GET /changesets/{seq}` be empty or "the previous exported commit". Proposal: empty, so nobody mistakes that commit for this change.

### D32. Tables and columns only the prune job uses: create them in v0.1 or not

- Sections 7.13 and 19.4: v0.1 does only config, tables and export skipping; the prune job is in v0.2.
- **Proposal: create all of them; v0.1 neither writes nor reads them.** This includes the two tables `pruned_ranges` and `retention_progress`, the two columns `blobs.reclaim_after` and `blobs.reclaimed_at`, the `pv_blob` index on `path_versions`, and the partial index `blobs_reclaim` on `blobs`. The top of the migration file and each table's comment say "always empty in v0.1".
- Reasons:
  1. Section 19.3 says "the four retention tables are also agreed now; v0.1 creates them but does no pruning".
  2. `pv_blob` sits on the largest table, and building it later once there is a lot of data is slow; the cost is one more index to maintain on every merge, which has to be checked in the load tests for acceptance items 19 and 20. If the load tests show a clear slowdown, the index can be dropped for now and built before the prune job ships.
  3. The read API's "pruned" shapes (410 for a single read, `pruned` marked in batch reads and directory listings, merged into one `kind: pruned` entry in history) go into the API definition now, so the API does not change when v0.2 adds the prune job.
- Also decided along the way: imported old history lines `legacy/…` are not pruned by default (section 6.13 says "to be confirmed"); proposal: decide when v0.2 builds the prune job.

### D33. Should the change log be compacted too (section 6.13, first item of "options not chosen")

- Section 6.13 says deleting the `changeset_files` rows of pruned versions would save a bit more, but change set hashes are computed from those rows; doing it would mean changing the canonical encoding to "a hash of the file list", and **this has to be decided before v0.1 fixes the encoding**.
- **Proposal: no; keep the current encoding (`hum-changeset-v1` computed directly from each file's before and after hashes).** These rows hold only hashes and each is small; after pruning, the hash chain can still be verified end to end, and `hum audit verify` and acceptance item 17 are unaffected.
- Likewise, writes to paths under retention still record one audit entry each, not just a summary (section 13 says "to be confirmed").

### D34. Data written by background programs falls into three classes (section 23, row 30, **pending user confirmation**)

- This entry is a proposal for the first user, not an API question for hum, and the user has not confirmed it yet.
- The proposed split (section 15.11):
  1. Copies whose originals live elsewhere (snapshots of external docs, fields synced from other systems, files generated from config): move into the user's own database; only those that must be read by agents as files go into hum, with `keep_versions: 1`.
  2. Accumulated records and logs (per-round group chat summaries, group chat timelines, meeting minutes): these are knowledge themselves; they stay in hum with full history, merged as "append-only".
  3. Registry records (materials registry): really a table that must be queryable; records go into the user's own database; materials that are themselves docs go into hum.
- Two other options: B, keep everything in hum with "keep only the last few versions" (what was first decided on 12-18); C, everything into the user's own database (the old design).
- **Impact on these drafts:** whichever is chosen, hum's tables, API and error codes do not change; retention is a general capability. It only affects the user's integration effort and how heavily retention gets used (with B, the cost of the `pv_blob` index and the prune job's volume are much larger, and the D32 load tests must run at B's volume).
- To be decided by the user before the user starts integration work.

### D35. What the CLI flag for reading old versions is called

- Disagreement: the examples in section 8.6 use `hum cat <path> --version main@N`, `hum ls --version main@N`; the command table in section 10 uses `--ref`.
- **Proposal: use `--ref` everywhere** (section 10 is the CLI section, and the API parameter is also `ref`). Next commands in `docs/errors.md` and the API file all use `--ref`.

### D36. What acceptance items 19 and 20 need

- Item 19 (thousands of flat directories do not slow it down) and item 20 (write the way a knowledge base repo does for 30 minutes straight) rely on the data generator `tools/genrepo/` written by teammate 2; nothing is added to the API.
- Item 20 checks "each Idempotency-Key maps to exactly one change set": writes with unchanged content have no change set, so the script must count the `unchanged: true` ones separately (matching the draft's `merged_unchanged` and the audit log's `result = unchanged`).
- **Proposal:** the data generator holds only generic logic, scale numbers come from the command line, and no company numbers or names are committed (section 19.7 already says this). The item 19 threshold, "p99 at 3,000 directories no more than 1.5x that at 300", is a proposed value, to be decided once it runs.

### D37. The response body in idempotency records is stored as raw bytes

- Disagreement: `migrations/0001_init.sql` and section 6.7 define `idempotency_keys.response` as `jsonb`; on replay the API layer must return a response body "byte for byte identical to the first" (`Idempotent-Replayed: true`; the `internal/api` tests compare bytes). `jsonb` reorders keys on the way in (by length, then by name), strips whitespace and drops duplicate keys, so the bytes read back differ from what was sent.
- **Proposal: change it to `bytea` and store the raw bytes the API layer sent.** 0001 is already on main and is not changed; add `migrations/0002_idempotency_response_bytes.sql` (Up converts the column to `bytea`, Down converts it back to `jsonb`).
- Impact: when the core layer writes the final result in the business transaction (D21), it writes the bytes `Idempotency.Encode` gives, without first turning them into a JSON value; the PG implementation in `internal/store` reads and writes bytes.

### D38. How far events are filtered by the key's paths

- Disagreement: section 9 says `GET /events` "only returns events on paths you have permission for"; section 15.3 says "if a change set touches only paths the subscriber cannot see, the event is reduced to just the line and seq for it".
- **Proposal: pull and push follow the same rule (`visibleTo` in `internal/store`):** a key covering `/` gets the event as is; if the key can read none of the paths the event touches (`outbox.paths`, or `outbox.prefixes` if absent), the whole event is withheld (per section 9; no empty shell with only the line and seq); if it can read some, then in `paths`, `prefixes` and `data`, anything that is an absolute path, or an array element with a `path` field, that it cannot read is removed; events that touch no path (such as draft expiry) go only to keys covering `/`. On push, each event is judged against the subscription key's **current** paths; if the key is revoked or expires, the subscription becomes "paused" (section 15.4, step 3).
- Webhook signing secret: 32 random bytes generated at registration, returned as base64url (no `=` padding, 43 characters); the HMAC key is the bytes of that string itself, and the receiver uses the returned string as is. The database stores the bytes encrypted with `HUM_MASTER_KEY`.
- Webhook URLs allow only https by default; a deployment can enable http (for local testing). Config to forbid internal network addresses is not done yet.

### D39. docker compose uses SeaweedFS for object storage, not MinIO

- Original plan: section 16, section 19 and acceptance item 1 say "humd + PG + MinIO".
- What changed: MinIO community edition stopped publishing packages and images from October 2025, the repo was archived in 2026, and security fixes go only to the commercial edition. The official download URL now returns `410 Gone` (tested on 12-19).
- **Decided: `deploy/docker-compose.yml` uses SeaweedFS by default** (Apache-2.0, a single container with an S3 API, maintained continuously since 2012). humd uses only the standard S3 API; switching to Garage, RustFS, Ceph RGW or a cloud vendor's object storage only changes the `HUM_S3_*` variables.
- Impact: humd adds `HUM_S3_CREATE_BUCKET=true` (create the bucket at startup if missing, for compose and tests) and `humd health` (container health check; the runtime image has no curl).

### D40. Create endpoints that return secrets do not store them in idempotency records (#48, decided by Airing)

- Disagreement: D21 and section 9.6 require a replay to return a response "byte for byte identical to the first"; the `POST /keys` response contains the key plaintext, and the `POST /webhooks` response contains the signing secret. Stored as is, `idempotency_keys.response` would hold plaintext usable for 14 days, which contradicts D4 "the database stores only sha256" and D38 "the signing secret is stored encrypted".
- **Decided (option C, chosen by Airing in #48, for both endpoints):**
  - The idempotency record stores the result with the plaintext removed (`{"key": {...}}`, `{"webhook": {...}}`, no `secret`). `idempotency_keys` never holds a usable secret, so D4 and D38 still hold.
  - When the first request already succeeded and the same key arrives with the same body: return 409 `SECRET_NOT_REPLAYABLE`, with `details` `{key_id}` or `{webhook_id}` (the one the first request created), the `Idempotent-Replayed: true` response header, and `next` the command to revoke or delete it. The caller revokes the key (or deletes the webhook) and creates it again. Still no second row is ever created; a different body is still 422 `IDEM_KEY_REUSED`.
  - This is the only exception to "byte for byte identical" in section 9.6. When the first result was an error (such as 403), the error itself is stored and the replay is byte for byte identical.
  - Exit code 2: an old client guessing by HTTP status also maps an unknown 409 to 2, so old and new agree. On this code the CLI says "the key was already created; revoke it first, then run again".
- Numbering: D37 and D38 are on the #48 branch chain and D39 is on #49, none merged into `main` yet, so this entry continues from D40.
- Impact: `core.Idempotency.Encode` returns the result **to be stored**; for these two endpoints, it differs from the response actually sent only by `secret`. The core layer and `internal/store` still store the bytes `Encode` gives within the business transaction (D21, D37), unchanged.
