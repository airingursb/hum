# 13. Identity, permissions, confidentiality levels and audit

**This section answers four questions: who is making the request (identity), what they may do on which paths (permissions), which directories need extra protection (confidentiality levels), and how to find out afterwards who did what and whether anyone tampered with it (audit and tamper evidence).** hum itself does not depend on any organization's own login system: v0.1 has only **access keys** issued by hum, and OIDC (the common single sign-on protocol) comes later. An adopter's own login tickets, machine keys, session registry and similar credentials are exchanged for hum keys by the adopter's adapter (a program the adopter writes and deploys, section 15.5; how keys are exchanged is in section 15.7).

v0.1 does only: access keys (with path scope, allowed ops, whether they can merge on their own, expiry), permission checks by key path scope, the audit log hash chain, and `hum audit verify`. Directory confidentiality levels and masking, secret scanning, purge, and per-group permission rule files all come after v0.1 (scope in design section 19). What follows is the final design; each subsection marks how far v0.1 goes.

## 13.1 Identity: four kinds of key

Every request in hum must carry a key. A key is like a "role card" (borrowed from Lit): it states which paths it can read and write, which ops it can do, whether it can merge on its own, when it expires, and who it comes from. **Request provenance (person, session, model, account type, ticket) always comes from the key; request headers are never trusted.** We do not use "the client sends a session ID in a header and the server verifies it": verification happens once, when the key is issued, and after that every request trusts only the key.

| Kind | For whom | How to get one | Can do | Cannot do | Lifetime |
|---|---|---|---|---|---|
| Person key | People: terminal, IDE, a future web UI | v0.1: an admin issues one to the person with `hum key create`. Later: `hum login` via OIDC; a successful login gets a key | Read and write within the person's permissions; approve reviews; issue short-lived session keys for their own agent sessions | Anything beyond the person's permissions | Set by the person; keys from OIDC should follow the login session |
| Long-lived service key | Background programs (automated writes such as indexing or write-back) | Issued by an admin, bound to an app name `app:<name>` | Write only the paths the rules give this app; when it may "write on behalf of", record on whose behalf | Approve reviews, change rules, purge | Never expires on its own; can be revoked any time |
| Short-lived session key | One agent session | Issued for the session by a key with the issue op (the person, or the service key of the adopter's adapter). At issue time the person, session ID, agent kind, model, account type and ticket are written into the key | Create drafts, submit changes to **drafts of its own session**, upload content, request merge (merge on its own only if the key has merge) | Approve reviews, change rules, purge, issue other keys | Follows the session and is revoked when it ends; at most 12 hours suggested |
| Read-only build key | One build or one pre-merge check | The pipeline exchanges its own service key for one (events carry no keys, section 15.2) | Read only a snapshot of a **given prefix at a given version** (or a given revision of a draft) | Any write; reading other versions or prefixes | One build |

**What a key looks like and how it is stored** (see D4 in docs/DECISIONS.md):

- Plaintext = `hum_` + 43 base64url characters (32 random bytes). The random string carries no meaning and does not reveal whose key it is; the `hum_` prefix lets secret scanners recognize it. The plaintext is returned only once, at issue, and no one can see it afterwards.
- Key ID = `k_` + ULID (a time-sortable 26-character ID). It is unrelated to the plaintext. Logs, audit and errors refer to keys by key ID, so printing it leaks no part of the plaintext.
- The database stores only the sha256 of the whole plaintext (including the `hum_` prefix) (`access_keys.secret_sha256`, unique index). Authenticating a key = hash it, look up one row by hash. 32 random bytes need no salted slow hash.
- Revocation takes effect immediately: key lookups are **not cached**; every request hits the database, so the next request after revocation is rejected (401). Why no cache: a one-minute cache means a leaked key works for one more minute. Looking up one row by hash is cheap; at our scale a cache is not needed.
- Send it in requests as `Authorization: Bearer hum_…`.
- When issuing a child key, its scope can only be narrower than the issuing key's (paths a subset, ops a subset, expiry no later than the parent's). When the parent key is revoked, the child keys it issued become invalid with it.

Key table (matches `migrations/0001_init.sql`; paths and ops are two lists, see D6 in docs/DECISIONS.md):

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

- The `merge` op is exactly "can it merge on its own". The CLI form `hum key create --paths docs/ --can-merge=false` is shorthand for `--ops read,write` (D6).
- `author_name` and `author_email` are the author name and email written into commits on git export. They are copied into `changesets` at merge and inherited by child keys (D8).
- The first admin key does not go through the API: run `humd bootstrap --principal user:<name> --author-name … --author-email …` on the server. It refuses to run if the table already has any key (D7).

**"Write on behalf of"**: when a background program writes for a person (e.g. writing back a review verdict), the request carries `on_behalf_of`. It is honored only if the key has the `act_for` op (reserved in v0.1), otherwise 403. When honored, the changeset records both "which program" and "on whose behalf" (`changesets.on_behalf_of`), and the audit log has an `on_behalf_of` column too. Why this field: many teams' background programs all commit with the same bot email, and an email is not an identity; audit cannot tell which program wrote, or for whom.

**OIDC later**: hum accepts only standard OIDC. A person runs `hum login`, signs in once in the browser, and gets a person key stored locally. Group membership (which drives per-group directory permissions) comes from OIDC claims, or from a group table the deployer configures; open. hum does not call an adopter's own identity service to verify identity; an adopter who wants its own login system exchanges its credentials for hum keys in the adapter (section 15.7).

> hum's own credentials for external systems (PG account, object storage account) are deployment config: server-side only, via environment variables or a config file, never in the client. The client **never gets object storage credentials**; otherwise it could bypass directory permissions and read content directly.

## 13.2 Writing permission rules

In v0.1 permissions have one layer: the path scope and ops on the key. A second layer comes later: **one `.hum/policy.yaml` per top-level directory**, granting permissions per group, person or app. The rule file is versioned, and changing it requires admin approval (in the review rules of design section 14, this file always requires admin approval). At merge, in the same transaction, it is compiled into the `acl_rules` table (not created in v0.1, see D25 in docs/DECISIONS.md).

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

## 13.3 The decision, step by step

| Step | What it does | On failure |
|---|---|---|
| ① Authenticate key | Look up one row by sha256 | Missing, revoked or expired → 401 (`UNAUTHENTICATED` / `KEY_EXPIRED`, see docs/errors.md), no retry |
| ② Set provenance | Person, session, agent kind, model, account type and ticket all come from the key; anything self-reported in headers is ignored | — |
| ③ Key scope | Path is within the key's path prefixes, op is in the key's ops list | Path outside → 403 `PATH_FORBIDDEN`; op missing → 403 `OP_FORBIDDEN`; has write but not merge and tries to merge → 403 `MERGE_NOT_ALLOWED`. The response says which one is missing |
| ④ Directory rules (after v0.1) | Longest-prefix match against the **current** rules, explicit deny wins; restricted level is unreadable by default unless a rule grants it | 403 |
| ⑤ Extra conditions for agent reads | If the key is a session key, check the matched rule's `agent_read`: allow / only with given labels / deny | 403 |
| ⑥ Allow | Effective permission = key scope ∩ this person's (or app's) permission in the rules ∩ agent conditions | — |

```mermaid
flowchart TD
  A["① Authenticate key: look up one row by sha256"] -->|missing / revoked / expired| X1["401"]
  A --> B["② Set provenance: all from the key"]
  B --> C["③ Key scope: path prefix, ops"]
  C -->|out of scope| X2["403 PATH_FORBIDDEN / OP_FORBIDDEN"]
  C --> D["④ Directory rules (after v0.1): current rules, longest prefix, explicit deny wins"]
  D -->|rules do not grant| X3["403"]
  D --> E["⑤ Extra conditions for agent reads: agent_read"]
  E -->|denied / labels do not match| X4["403"]
  E --> F["⑥ Allow: key scope ∩ rule permission ∩ agent conditions"]
```

Some details:

- **Always decide by the current rules, never historical ones.** Reading a very old version is still judged by today's rules. Why: if we judged by "the rules at that version", a person whose access was revoked could still read old versions, and raising a directory's confidentiality level would leave old versions exposed. The cost: content someone could see back then they now cannot, which is correct.
- **When listing a directory, subdirectories without permission simply do not appear**; no 403. An error would tell the caller "there is a directory here".
- **Authorize before serving content**: content is stored by hash, and if anyone could fetch by hash, directory permissions would be bypassed. So content is available only via "path + version": the server first confirms you can read the path and that the path has this hash at this version, then returns the content or signs a download URL valid for 5 minutes. Content already in the client cache can be used directly once the hash appears in a directory listing.
- **Every path is checked on write**: a draft declares its path scope when opened (borrowed from Lit's "declare scope first"). When submitting changes, any path outside the declared scope (`OUT_OF_DRAFT_SCOPE`) or the key scope (`PATH_FORBIDDEN`) rejects the whole request; no partial success.
- **How rules refresh**: each humd instance compiles the rules into an in-memory prefix tree. After a rule file merges, a `policy.changed` event fires (design section 15), and each instance recompiles on receipt. On startup, or after missing an event, an instance compares against the max `source_seq` in `acl_rules` and reloads if behind.
- **Who can change rules**: `.hum/policy.yaml`, `.hum/review.yaml` and `.hum/merge.yaml` always require admin approval; however broad an agent's key, it cannot merge such changes itself. v0.1 has no review yet and guards only the `retention:` section of `merge.yaml`: if a draft changes that section, the merging key must have `admin`, otherwise 403 `OP_FORBIDDEN` (see D30 in docs/DECISIONS.md).

## 13.4 Directory confidentiality levels

hum uses a generic set of levels, three by default; deployers can rename them and add more. Level numbers are stored in `blobs.level`, `acl_rules.classification` and `access_keys.max_level`. v0.1 does not check levels; all content is stored as "1 internal".

| Number | Level | Meaning | Where content is stored (object storage prefix) | Client dedup (asking "do you have this hash" before upload) |
|---|---|---|---|---|
| 0 | Public | Anyone can read, including anonymous users (the deployer must turn it on) | `blobs/l0/…` | Answers truthfully |
| 1 | Internal | Readable by people and apps with permission | `blobs/l1/…` | Answers truthfully within the same level |
| 2 | Restricted | Unreadable by default, only if a rule explicitly grants it | `blobs/l2/…` (a separate bucket and separate encryption key suggested) | **Always answers "please upload"**; the server still dedups internally |

Mapping an adopter's own classification scheme onto these three levels is the job of the adopter's adapter (section 15.10). A requirement like "only agents run with a compliant account may read" is written as `agent_read: labels` plus the label `account: compliant` (the example in 13.2).

Rules:

- Each path's level is set by the policy file (`classification`); if unset, it inherits from the nearest parent.
- The same content is stored once per level; **no cross-level dedup** (`blobs` has primary key (sha256, level)). Pre-upload dedup also checks only within the same level.
- When a file moves from an internal directory to a restricted one, or a directory's level is raised: the content is stored again under the new level's prefix. A background job copies the content of every historical version of that directory to the new level; until it finishes, reads of old versions are also judged by the new level.
- Snapshot bundles, local caches and derived data (blame, rename detection) all carry a level and are filtered by the requester's permissions. Snapshot bundles are built separately per permission, with the level in the bundle name.
- Only the rule file sets the level; a level declared by the client on upload does not count (see the upload order in 13.5).

**Masking** (two places CarterT27/scion states it did not cover, which are exactly the holes for restricted directories):

- A restricted directory's name must not appear in parent directory listings seen by people without permission (already covered in 13.3).
- Changesets that touch only restricted directories: when someone without permission views history, the message, author and file list are masked, leaving only "main@N: a change you cannot see". For changesets touching several directories, only the files they cannot see are masked.
- Events (design section 15) are filtered by the same rules: paths a subscriber cannot see do not appear in the payload.
- The server's own runtime logs never record raw paths of restricted directories, only path hashes (following CarterT27/scion's ops docs), so directory names do not leak through logs. The audit database (13.6) records raw paths, but only admins can read it.

## 13.5 Hash probing on restricted directories

The problem (the 5th critical flaw pointed out by another agent, judged a real bug): two people both have "restricted" level permission but belong to different groups and cannot see each other's directories. If the pre-upload dedup endpoint answers truthfully, A can ask "do you have this hash" with the hash of some content and learn whether B's side has it (e.g. a contract, or a secret). Judging by level alone, people at the same level but in different groups can probe each other this way. And if "at upload time we do not yet know which directory the content will go under", there is no way to know which level to check at upload time.

Approach:

1. **No client-visible dedup for the restricted level**: `POST /drafts/{id}/uploads:check` always answers "please upload" for restricted paths. The server still dedups internally after receiving (identical content stored once), it just does not tell the client. Cost: large files in restricted directories get uploaded repeatedly; a bit more traffic.
2. **Uploads go into the draft's own staging area first** (the `uploads` table), not into any level's real prefix. Each draft has its own staging area, invisible to other drafts; "does the server have this content" is never answered across drafts (see D12 in docs/DECISIONS.md).
3. **Content is attached to a path only when changes are submitted**; only then is the level known, and the content is archived from staging into that level's prefix. This removes the upload ordering problem.
4. **Content can be read only via "path + version"** (13.3); there is no endpoint that fetches content by hash.
5. Errors leak nothing: uploading content that already exists elsewhere returns exactly the same as uploading new content. Whether response time differs because of internal dedup, and whether that can be used to probe, is to be confirmed (the restricted level could always take the full write path to remove the difference).

v0.1 has only one level, so `uploads:check` answers truthfully.

## 13.6 Audit: what to record and where

| What | Fields | Where | Retention |
|---|---|---|---|
| Write and admin ops | Time, key ID, principal, on behalf of, session ID, agent kind, model, account type, ticket, action (create draft, submit changes, merge, approve review, change rules, issue and revoke keys, purge, freeze a line…), target (line, draft, revision, path list), Idempotency-Key, result code, previous hash, this entry's hash | PG `audit_log` (13.7) | Long term |
| Read op details | Who, which key, which session, which version, which paths, how many bytes | One compressed JSONL file per hour in object storage | 180 days (adjustable) |
| Read op rollup | `read_audit_hourly(hour, principal, agent_session, prefix, classification, files, bytes)` | PG (not created in v0.1, D25) | 2 years |

- **Read details do not go into PG**: per the design targets, peaks of several hundred reads per second (the load-test volume of layer ⑫ in section 17.1); putting them all in PG would mean tens of millions of rows a day.
- **Alerts**: one identity reads more restricted files in an hour than 3× its count for the same hour over the past 14 days; or it reads a restricted top-level directory it has never touched.
- **Exportable**: admins export by time, principal and prefix for security review. If the deployer has a central audit platform, details are forwarded there too.
- **Rejected writes are recorded too** (`result = 2`, with `error_code`), so permission probing is visible (D18).
- **v0.1**: only the write and admin op records and the hash chain; read audit and alerts come later.
- **Paths set to "keep only the last few versions" are still recorded on every write** (6.13): the audit log proves "who did what", unrelated to whether content is kept. One entry per changeset; volume depends on how often such paths are written. A write with unchanged content creates no version, but the audit log still records one entry with `result = 3` "unchanged" (7.14). The prune job also records one `retention.prune` per batch (13.11). We do not switch to recording only rollups (see D33 in docs/DECISIONS.md).

## 13.7 Audit log hash chain and hum audit verify

Borrowed from Lit: each audit entry carries the previous entry's hash, forming a chain, so tampering with an entry in the middle is detectable afterwards.

The table matches `migrations/0001_init.sql` (no partitioning in v0.1, see D18 in docs/DECISIONS.md):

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

Provenance fields other than the session (agent kind, model, account type, ticket) are not duplicated in the audit log: they are in the key table via `key_id`, and the ones relevant to merges are also copied onto the changeset.

Writing one entry:

1. In the same transaction as the business write: `SELECT … FROM audit_chain_head FOR UPDATE` to get the previous entry's ID and hash. IDs do not use a database sequence, because sequences skip numbers.
2. This entry's `id` = previous + 1; `hash` = sha256(previous hash ‖ this entry as text in a fixed format). The fixed format is called `hum-audit-v1` and is documented in a comment in `internal/core/admin.go`: one field per line in a fixed order (id, time, principal, key, on behalf of, session, action, target, result, error code, Idempotency-Key), times normalized to UTC microseconds, empty values written as `-`, and for `detail` only the sha256 of its canonical JSON (keys sorted by bytes, no extra whitespace). The first entry's "previous hash" is 32 zero bytes.
3. Write the entry, update `audit_chain_head`, and commit together with the business write. If the business write fails, no entry remains; if the entry fails, the business write rolls back.

Cost: every write op contends for the `audit_chain_head` row (locked about 1 ms). At the design target volume (at most a dozen or so merges per second, section 16.8), contending for one row is not a problem; it is the same judgment as "merge does only one compare-and-swap on the mainline row". If it really becomes a bottleneck, partition by month, or split into several chains by top-level directory (proposal, not done now).

How `hum audit verify` checks:

1. Read in `id` order from the first entry (or from the latest verified anchor, see 13.10).
2. For each entry, recompute `hash` and compare with the stored one; check that this entry's `prev_hash` equals the previous entry's `hash`; check that IDs do not skip; finally check that `audit_chain_head` matches the last entry.
3. Stop at the first mismatch and output JSON: which entry (ID, time, action), and which check failed (`content_changed` the entry's content was changed / `chain_broken` the chain is broken / `gap` entries are missing / `head_mismatch` the chain head does not match). This is item 17 of the acceptance checklist in design section 19: "manually edit an audit entry in the database; `hum audit verify` reports which one".
4. The same command also verifies each line's changeset hash chain (13.10); add `--audit-only` to check only the audit log.

> A plain hash chain only catches "changed one entry without changing the rest". Someone with direct database access can recompute the whole chain after some entry, and `verify` will not catch it. Hence the two measures in 13.10: write the chain head outside the database daily; later, optionally switch to a keyed hash (Lit uses HMAC-SHA256) with the key kept out of the database.

## 13.8 Secret scanning

Not in v0.1. Later:

| When to scan | What happens on a hit |
|---|---|
| Synchronously, when text content is uploaded | The content is marked "suspected secret": it can be stored in a draft (the agent can keep editing to remove it), but cannot merge into any line (`SECRET_BLOCKED`); it is released only after an admin confirms a false positive (marked "released"). An event also notifies the submitter and their agent session |
| New content produced by auto-merge at merge time | Content produced by three-way or append-only merge is newly created by the server and unseen by anyone, so it is **always rescanned** (the 2nd critical flaw pointed out by another agent). On a hit the whole draft goes back to "conflicted" and is not merged |
| When importing old git history | Scan once and produce a report, do not block (old content already lives in the original git; hum only warns) |
| After rules are updated | Optional: rescan the latest mainline version in full and produce a report |

What is scanned: common token formats (cloud providers' access keys, common platform tokens, the first line of private key files) + high-entropy strings (strings that look random) + rules the deployer adds. Values of `blobs.scan_state`: 0 not scanned (always this in v0.1) / 1 queued / 2 clean / 3 suspected secret / 4 released. The pre-merge check requires every new content in the draft to be "clean" or "released".

## 13.9 Purge

Not in v0.1. Once a secret or personal data is committed to git, it is hard to truly delete. hum aims for "content can be wiped completely, a deletion record is kept, and the history hash chain stays intact".

| Step | What it does |
|---|---|
| ① Admin starts it | `POST /admin/purge` with a reason; with an Idempotency-Key; records one audit entry |
| ② Find all references | Which changesets, draft revisions, snapshot bundles, derived data and cold-backup git bundles use this content (look up by sha256 in `changeset_files`, `draft_files`, `path_versions`) |
| ③ Delete content from object storage | Delete the copy under every level prefix; for buckets with versioning, delete the old versions too |
| ④ Keep a record | Mark `blobs.purged_at`, keeping only this row (size, git sha1, who deleted, why) |
| ⑤ Invalidate caches | Emit a `blob.purged` event; instance memory caches and client local caches drop the content on receipt; affected snapshot bundles and derived data are rebuilt |
| ⑥ Later reads | Reading this path at this version returns 410 `PURGED` (a "purged" placeholder), with the deletion time and record ID |

- **The change log itself is not altered**: changesets record content hashes, not content, so deleting content does not affect the hash chain; history can still be verified.
- **Effect on exported history**:
  - hum can still compute the original git commit hashes: git tree hashes need only each file's git sha1, and the `blobs` row keeps it. So `git_map`, old links and "the same history always exports the same hashes" are unaffected.
  - But content already pushed to an external git remote (e.g. GitHub) or packed into a cold-backup git bundle cannot be deleted by hum: that is a complete git history, and deleting means rewriting history and changing all commit hashes. hum provides the steps (the list of affected commits, how to rewrite with a tool like `git filter-repo`), and a person runs that process separately.
  - After a purge, a full export can no longer produce this object. Whether to export a git repo with a "missing object", or substitute placeholder content (changing all commit hashes from that commit on), is open; leaning toward the former plus an explanatory file, to keep commit hashes.
  - Cold-backup git bundles: rebuild the affected ones after a purge.
- If an adopter migrated from a git hosting platform (e.g. GitLab, GitHub) and still has the old repo or archive there during migration, hum cannot delete the same content there either; the adopter handles it the original platform's way (rewrite history or delete the archive).

## 13.10 Tamper evidence

- **Changeset hash chain**: the hash of each changeset on each line = sha256(parent changeset hash ‖ this changeset's metadata ‖ its file list sorted by path (path, op, hash before, hash after, mode bits)). The encoding is called `hum-changeset-v1`, stored in `changesets.hash`, with the line head in `refs.head_hash`. Change any changeset in history and every later hash breaks.
- **Retention pruning does not break the chain**: pruning deletes only interval rows and content; changesets and each changeset's file list (hashes only) are never deleted, so the changeset hash chain and `hum audit verify` still verify from start to end (13.11, D33 in docs/DECISIONS.md).
- **A daily anchor**: every day, write each line's head hash and the audit chain's latest ID and hash as an audit entry, and also write a copy outside the database (proposal: a file in versioned object storage, or push to an external receiver subscribed to the `audit.anchor` event). This lets you check afterwards whether history was edited directly in the database: even if the chain in the database is recomputed wholesale, it will not match the anchor outside. Deployers with a central audit platform send a copy there.
- **Optional later: a keyed hash**. Replace sha256 with HMAC-SHA256, with the key only in humd's config and never in the database. Someone who can edit the database but cannot get the config cannot compute a new chain. Cost: lose the key and you cannot verify the old chain, so a rotation policy is needed. v0.1 uses plain sha256, which is enough for acceptance item 17.
- **Verify on export**: for every exported git commit, the tree hash recomputed from the interval tables must equal the exported tree hash (the verification job in design section 16).

## 13.11 Retention, audit and purge

"Keep only the last few versions" (6.13) also makes content disappear, so its relation to audit and purge needs spelling out.

| Aspect | Purge (13.9) | Retention pruning (6.13) |
|---|---|---|
| Who starts it | An admin, manually, with a reason | The `retention:` section of the repo's `.hum/merge.yaml`; a background job applies it automatically. Changes to the rules themselves need human approval (in v0.1 only a key with `admin` can merge them, D30) |
| What is deleted | One piece of content, at any path and any version, **including the current version** | Only old versions beyond the retention window on paths with a policy; the current version, the base versions of open drafts, and versions pointed to by the green line and tags are kept |
| Why | The content should not exist at all (secrets, personal data) | The content is fine; old versions just are not read and not worth keeping forever |
| Later reads | 410 `PURGED`, with the deletion record ID | 410 `VERSION_PRUNED`, with the earliest remaining version |
| Interval tables | Untouched; only the content row gets `purged_at` | Old interval rows are deleted and replaced by one `pruned_ranges` row |
| Client caches, external copies | An event tells every place to delete; external git remotes need a separate manual history rewrite | Not chased: old content already local stays usable; these paths are not exported to git by default, so there are no external copies (12.11) |
| Change log and hash chain | Unchanged | Unchanged |
| Audit log | One `purge` entry, with the reason | One `retention.prune` per batch: repo, which rule set, how many paths, rows and bytes, and the sha256 of this batch's interval list; which intervals were pruned is in `pruned_ranges` |

- **They can stack**: if a piece of content is both pruned and purged, reads report the purge (`PURGED` wins), since that is the stronger conclusion.
- **An auditor who needs "what was the content of an old version"**: on paths with a policy, past the retention window the content cannot be verified, only "who changed it when, and the hashes before and after". That cost is accepted when the policy is set; paths whose content must be kept long term (e.g. documents signed off in review) should not have one. Each deployment decides which paths may have one.
- **Raising the confidentiality level**: when a directory goes from internal to restricted, its content must be copied under the new level (13.4). Old versions already pruned need not move; pruning actually reduces what an upgrade has to move.
- **Restricted directories**: the `retention.prune` audit entry does not record raw paths of restricted directories, only counts and the list hash. `GET /retention` returns 404 to anyone without read permission on the path, same as reading a file (13.5).
