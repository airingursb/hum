# 15. Events and adapters

**hum only pushes events out and only talks to the outside through its API; it has no built-in notifications, builds or login for any organization.** Every merge, conflict, review, check result and so on is first written to the "outbox" table in the same transaction as the business write, then pushed to the subscriber's webhook (on a change, hum sends an HTTP request to the subscriber's URL). Failed pushes are retried, and subscribers can also pull by cursor.

An "adapter" is a separate program written by the organization that deploys hum: it turns the organization's login into hum keys, and subscribes to hum events to send notifications and trigger builds. 15.1 to 15.5 cover hum's own event mechanism and the general way to write an adapter; from 15.6 on, a fictional adopter is used as an example to walk through everything one adapter needs and how its existing writers move over.

What v0.1 covers: the outbox table, webhook push and retry, pulling events by cursor, and at least the two types `changeset.merged` and `draft.conflict` (acceptance checklist item 16: the receiver goes down first and gets the backlog pushed after it recovers). For the key issuing API, v0.1 only requires `hum key create` to work; the adopter's adapter is entirely out of v0.1.

## 15.1 Why write to the database first, then push

- **Nothing is lost**: the event and the merge commit in the same transaction. If the merge succeeds, the event is in the table; if the merge rolls back, the event does not exist. There is never "merged but not notified" or "notified but not actually merged".
- **Merges are not slowed down**: the merge transaction writes one more row; a background job does the pushing, so a slow or dead subscriber does not affect merges.
- **Catch-up works**: a subscriber that is down for a while comes back and catches up from its own cursor; the events are still in the table (kept 30 days after delivery).
- No message queue is needed for wake-up: the webhook itself is the notification; to go faster later, add long polling (`GET /events?wait=`).

## 15.2 All event types

Types marked "v0.1" are needed this weekend; the rest come with their features. An event name never changes once published; fields can be added, and removing a field means marking it deprecated first (the same rule as the API).

| Type | When it is sent | Main contents of `data` | Who subscribes (examples) | When |
|---|---|---|---|---|
| `changeset.merged` | A new changeset appears on any line: draft merge, direct background commit, revert, cherry-pick, import | line, seq, changeset hash, kind, draft ID and rev, changed files (path, op, hashes before and after), top-level directories touched, whether it was auto-merged | builds, indexing, followers, notifications | v0.1 |
| `draft.conflict` | Some files fail to merge | draft ID, rev, which version it conflicts with, structured conflict list (file, line numbers, three-way content hashes, next command) | the adapter sends the conflict back to the original agent session | v0.1 |
| `draft.created` | A draft is created | draft ID, base, declared path scope, active-change hints (which files other drafts are also changing) | boards | proposed v0.1 |
| `draft.revised` | A draft gets a new rev | draft ID, new rev, which paths this rev changed | review page, review agents | proposed v0.1 |
| `draft.state_changed` | A draft's state changes (in review, mergeable, abandoned, expired, restored) | from which state to which, reason | boards, reminders | later |
| `review.requested` | A draft enters "in review" | draft, rev, who still has to approve, which files were auto-approved | reminders to reviewers | later |
| `review.decided` | Someone approves or requests changes | reviewer, human or agent, decision, the rev it is bound to | notify the author and session | later |
| `check.requested` | A draft needs pre-merge checks (14.8) | draft, rev, check names, prefixes to fetch. **No key included**; the subscriber exchanges its own service key for a build key | pipelines | later |
| `attestation.added` | A verification attestation is attached to a rev or a mainline version | check name, result, source (self-reported / CI), link | review page | later |
| `ci.result` | A post-merge check on a mainline version has a result | line, version, check name, result, link | boards | later |
| `ref.green_advanced` | The green line moves forward | from which version to which | agents starting work, boards | later |
| `bisect.found` | Automatic bisect finds the first bad changeset | check name, the bad changeset, its source (person, session, ticket) | notify the author and session | later |
| `revert.created` | A revert draft was generated automatically | which changeset is reverted, revert draft ID | notifications | later |
| `ref.created` / `ref.frozen` / `ref.unfrozen` | A release line is opened; a line is frozen or unfrozen | line name, where it branched from, reason | ops, release | later |
| `tag.created` | A tag is created | tag name, line, version | release program | later |
| `policy.changed` | `.hum/policy.yaml` or another rule file is merged | which rule files changed, which version the new rules come from | each humd instance refreshes permissions (internally this path is used too) | later |
| `blob.secret_suspected` | The secret scan finds a match | draft, path, matched rule name (**not** the matched content) | notify the submitter and session | later |
| `blob.purged` | A piece of content was purged | content hash, deletion record ID | instances and clients invalidate caches | later |
| `key.revoked` | A key is revoked | key ID, principal, reason | the adapter syncs state | later |
| `audit.anchor` | Once a day: each line's head hash and the ops log chain head (13.10) | line names, versions, hashes; latest ops log ID and hash | keep an anchor copy outside the database | later |
| `import.completed` | A git import of a repo finishes | repo, how many commits were imported, verify result | ops | later |

## 15.3 What payloads look like

All events share one envelope: ID (globally increasing, also the cursor), type, schema version, time, source (taken from the key, 13.1) and `data`. All values below are made up.

```
{
  "id": 88213,
  "type": "changeset.merged",
  "schema": 1,
  "at": "2026-12-20T07:31:02.114Z",
  "actor": {
    "principal": "user:alice",
    "on_behalf": null,
    "key_id": "k_01JF8Z3",
    "session": "s_9f2c",
    "runtime": "claude-code",
    "model": "example-model",
    "account": "compliant",
    "ticket": "TASK-42"
  },
  "data": {
    "ref": "main",
    "seq": 1043,
    "hash": "b3f1...e9",
    "kind": "normal",
    "draft": { "id": "d_01JF8Z9", "rev": 3 },
    "auto_merged_with": 1041,
    "prefixes": ["/app/"],
    "files": [
      { "path": "/app/services/api/merge.go", "op": "modify",
        "old": "sha256:7a1c...", "new": "sha256:c09e..." },
      { "path": "/app/CHANGELOG.md", "op": "modify",
        "old": "sha256:11aa...", "new": "sha256:42bd...", "strategy": "append" }
    ],
    "files_truncated": false
  }
}
```

```
{
  "id": 88214,
  "type": "draft.conflict",
  "schema": 1,
  "at": "2026-12-20T07:31:05.402Z",
  "actor": { "principal": "user:bob", "session": "s_77ab", "runtime": "codex", "ticket": "TASK-57" },
  "data": {
    "draft": { "id": "d_01JF90A", "rev": 2, "base": "main@1039" },
    "against": "main@1043",
    "conflicts": [
      { "path": "/app/services/api/merge.go", "kind": "both_modified",
        "lines": [120, 134],
        "base": "sha256:7a1c...", "theirs": "sha256:c09e...", "ours": "sha256:5d0f...",
        "next": "hum sync d_01JF90A && hum conflicts d_01JF90A" }
    ]
  }
}
```

- With many files, only the first few are included and `files_truncated: true`; the subscriber then calls `GET /changesets/{ref}/{seq}` for the full list (how many to include is open).
- **Events never carry file content, keys or the raw text of secret scan matches**, only hashes and paths. To get content, read by "path + version" (13.3), with the usual permission checks on read.
- Paths the subscriber cannot read do not appear in `files`; if a changeset touches only paths the subscriber cannot see, the event shows it only the line and seq, with the message and such redacted (13.4).
- `next` in a conflict is a next-step command that can be copied as is (borrowed from Lit); command names follow section 10.

## 15.4 Outbox table: no loss, retry, signing

```sql
CREATE TABLE outbox (
  event_id    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, -- global cursor
  type        text        NOT NULL,
  ref_id      smallint,
  seq         bigint,
  prefixes    text[]      NOT NULL DEFAULT '{}',  -- top-level dirs touched, for filtering
  paths       text[],                             -- for permission filtering at delivery
  actor       jsonb       NOT NULL,
  payload     jsonb       NOT NULL,
  created_at  timestamptz NOT NULL
);
CREATE TABLE subscriptions (
  sub_id          text PRIMARY KEY,               -- 'sub_' + ULID
  key_id          text        NOT NULL,           -- events are filtered by this key's rights
  url             text        NOT NULL,
  types           text[]      NOT NULL,
  prefixes        text[]      NOT NULL DEFAULT '{}',
  secret_enc      bytea       NOT NULL,           -- current signing secret, encrypted
  secret_prev_enc bytea,                          -- previous secret during rotation
  cursor          bigint      NOT NULL DEFAULT 0, -- last event_id acknowledged
  state           smallint    NOT NULL,           -- 1 active 2 retrying 3 paused
  attempts        int         NOT NULL DEFAULT 0,
  next_attempt_at timestamptz,
  last_error      text,
  created_at      timestamptz NOT NULL
);
```

**Delivery, step by step**:

1. The background job splits work by subscription: only one job instance pushes for a given subscription at a time (via a PG lease), which keeps order.
2. Take the next event with `event_id > cursor` whose type and prefix match. Only take events where "every lower ID is settled": `event_id` is an identity column, and the order IDs are assigned differs from commit order, so when 11 is read, 10 may not be committed yet. Every transaction that writes the outbox takes the same transaction-level advisory lock before getting an ID and holds it until commit (6.7), so no new event can appear below a visible ID. The cursor only moves to IDs that have been read and never skips past one that is not yet committed.
3. Filter and redact by the **current** permissions of the key bound to the subscription (by current rules, 13.3). If the key is revoked or expired, the subscription becomes "paused" and pushing stops.
4. Sign and send the request. The receiver answers 2xx → the cursor moves forward and `attempts` resets to zero.
5. No 2xx or a timeout → `attempts + 1`, schedule the next try with exponential backoff (proposal: start at a few seconds, at most once every 10 minutes), state "retrying". **Later events for the same subscription wait too**: order matters more than speed, and a subscriber that sees "merge 1043, then merge 1042" will go wrong.
6. Pushes keep failing and the oldest undelivered event is close to the retention limit: the subscription becomes "paused" and an alert fires (section 16). Once the subscriber recovers, it can set the subscription back to "active" and pushing resumes from the cursor; or it can pull on its own.

**At-least-once delivery**: after a network blip, a subscriber may get the same event twice. Subscribers dedupe by event ID. There is no "exactly once": that would need a two-phase commit between the subscriber and hum, which costs far more than dedup.

**Pulling**: `GET /events?after=<cursor>&types=&prefix=&wait=30`, with the same permission filtering; `wait` is long polling, waiting at most this long before returning if there are no new events. Followers (15.11) and subscribers that cannot expose a public address use it.

**Retention**: once an event has been delivered to every subscription, it is kept 30 more days and then cleared.

**Signing and verification**:

| Header | Contents |
|---|---|
| `Hum-Event-Id` | event ID |
| `Hum-Event-Type` | event type |
| `Hum-Delivery-Attempt` | which push attempt this is |
| `Hum-Signature` | `t=<Unix seconds at send time>,v1=<hex of HMAC-SHA256(secret, t + "." + raw request body)>`; during secret rotation there are two `v1` values, one for the new secret and one for the old |

How the receiver verifies:

1. With its stored subscription secret, compute HMAC-SHA256 over `t + "." + the raw bytes received`. **Verify first, parse JSON after**; never compute it over re-serialized content.
2. Compare against each `v1` in constant time (against timing attacks); if none matches → reject.
3. `t` more than 5 minutes from now (proposal) → reject, against replay.
4. Dedupe by `Hum-Event-Id` and answer 2xx after processing. If processing is slow, answer 2xx first and do the work asynchronously, so hum does not time out.

The subscription secret is generated when the subscription is registered and returned only once; it is stored encrypted in the database (hum needs it to compute signatures, so storing only a hash is not enough). Who can register a subscription: only keys with the "subscribe" right; webhook URLs are https-only by default, and deployers can configure a ban on internal addresses, so nobody can use hum to probe the internal network.

The v0.1 implementation (`internal/events`) goes one step further than the above and bans internal addresses by default:

- **Scheme**: by default only `https://` is pushed, checked before every send, so `http://` URLs stored earlier in the database cannot be pushed either; only when the deployment turns on "allow http" (`Config.AllowHTTP`) are `http://` URLs pushed.
- **Address**: the default HTTP client checks, at connect time, the IP the hostname actually resolved to, and rejects loopback, link-local (including the cloud metadata address 169.254.169.254), private ranges (10/8, 172.16/12, 192.168/16, fc00::/7), the shared address space 100.64.0.0/10 (including some cloud vendors' metadata address 100.100.100.200, and Tailscale), 192.0.0.0/24, the benchmarking range 198.18.0.0/15, the reserved range 240.0.0.0/4 (including broadcast 255.255.255.255), unspecified addresses (0.0.0.0/8, ::) and multicast; hostnames that resolve to internal addresses, or switch what they resolve to, are blocked the same way. IPv6 forms that carry an IPv4 address (IPv4-mapped `::ffff:a.b.c.d`, IPv4-compatible `::a.b.c.d`, IPv4-translated `::ffff:0:a.b.c.d`, NAT64 `64:ff9b::/96`, 6to4 `2002::/16`) have the IPv4 address extracted and checked by the same rules; local-use NAT64 `64:ff9b:1::/48` and Teredo `2001::/32`, where the IPv4 position is not fixed or is obfuscated, are rejected as whole ranges. Deployments whose receivers are on the internal network turn on "allow internal" (`Config.AllowInternal`). The default client does not use a proxy, because a proxy would connect on hum's behalf and the check could not see it; if you swap in your own client, you have to do this check yourself.
- **Prefixes**: a subscription's `prefixes` and `GET /events?prefix=` read the same way as key scopes (13.3): a prefix ending in `/` is a directory and covers every path under it; one not ending in `/` matches only that one file. So `"/app"` does not get events for files under `/app/`; for the directory, write `"/app/"`. Registration does not reject prefixes without `/` (they can legitimately mean a single file); v0.1 has no subscriptions in use yet, so this is written down here first.
- **Errors**: `GET /webhooks` shows `last_status` and `last_error` to the subscriber, so `last_error` is only ever "refused by policy", "delivery failed" or "receiver answered 5xx": a timeout is written as "delivery failed" like a failed connection, never the raw "timeout", "connection refused" or "no route to host", which reveal whether a port is open (with "allow internal" on, those differences could be used to scan ports); the raw text goes only to the server log.

## 15.5 What an adapter is and how to write one

An adapter = a program the organization deploying hum writes and deploys itself, in any language. It talks to hum through **only three things**: the HTTP API, events (webhook or pull) and MCP. hum has no plugin hooks and loads no external code. Why: hum must be deployable and open-sourceable on its own, and must not change because some organization's login system changed; an adapter going down does not take hum with it.

An adapter usually does four things:

### Key exchange

The organization's own login (SSO ticket, machine key, session registration) → a hum key. The adapter holds a service key with the "issue" right and issues narrower keys on behalf of a person or a session.

### Event subscription

Register a webhook; on merge, conflict, review, check and other events, send the organization's own notifications, trigger its own builds, open tickets and continue agent sessions.

### Rule alignment

Map the organization's confidentiality levels and org structure to hum's directory levels and groups; changes to rule files also go through a draft and review.

### Source attribution

When issuing a key, write the session ID, agent kind, model, account type and ticket into it; every later hum record takes these from the key.

**The general key exchange API** (fields follow `issueKey` in `api/openapi.yaml`; key format in D4 in docs/DECISIONS.md):

```
POST /api/v1/keys
Authorization: Bearer hum_...   (connector's service key, has "issue")
Idempotency-Key: s_9f2c:issue:1
{
  "kind": "session",
  "principal": "user:alice",
  "paths": ["/app/", "/docs/"],
  "ops": ["read", "write"],
  "expires_in": 43200,
  "labels": { "account": "compliant" },
  "agent_session": "s_9f2c",
  "agent_runtime": "claude-code",
  "agent_model": "example-model",
  "ticket": "TASK-42"
}
-> 201 { "key": { "key_id": "k_01JF8Z3...", "expires_at": "...", ... }, "secret": "hum_..." }
DELETE /api/v1/keys/{key_id}            revoke (cascades to keys it issued)
GET    /api/v1/keys?principal=user:alice   list, never returns secrets
```

- If `ops` does not include `merge`, the key cannot merge on its own; it can only submit drafts for someone else to merge.
- The issue right itself is scoped: the adapter's service key states which principals it may issue for (e.g. `user:*`), which paths and the maximum lifetime. An issued key's paths must be covered by the issuer's paths, its ops must be a subset of the issuer's ops, and it may not expire later than the issuer. Anything beyond → 403.
- **An issued key never has more rights than that person has under the rules**: the check is "key scope ∩ the person's rule permissions" (13.3 step 6), so an adapter issuing too broadly gains nothing.
- Issuing and revoking are both written to the ops log; audit shows which key issued for whom.

**Steps to write an adapter**:

1. An admin gives the adapter a long-lived service key with the "issue" and "subscribe" rights, with an issuing scope set to the organization's needs.
2. Decide what the organization's people are called in hum (e.g. `user:<email local part>`) and how groups sync into hum (OIDC claims, or the adapter writes the group table; API open).
3. Build a key exchange endpoint for the organization's own clients: check the organization login → call `POST /keys` → hand the hum key back to the client.
4. Register subscriptions and implement the signature verification and dedupe by ID from 15.4.
5. Write the organization's confidentiality levels as `.hum/policy.yaml` in each top-level directory, submit it as a draft and have an admin approve it.
6. Wrap `hum` in a thin shell inside the organization's own client (e.g. add a `code` subcommand to the organization CLI that forwards to `hum …` and fills in the key).

## 15.6 The example adopter's adapter: where it lives, what it has

From here through 15.11, a fictional adopter is used to walk through an adapter end to end. It is an R&D team where many agents and background programs work together (the kind in section 2.1), with one large knowledge base repo `/kb/` and a few code repos. Its adapter **lives in its own repo and is maintained by it, not necessarily open source**; hum itself does not know it exists.

The adopter's existing users:

| User | Identity used today |
|---|---|
| People | the organization's SSO ticket |
| Local agents (Claude Code, Codex, etc.) | the person's login ticket + the organization's session ID (reported to the organization's session registry when the session starts) |
| Bots and team devices that start sessions for others | the starter's own service identity + the person asking |
| Cloud sandboxes | no keys inside the sandbox; the platform acts on its behalf |
| Background programs | the organization's machine key |
| Build and release pipelines | the pipeline's own app identity |

```mermaid
flowchart TB
  subgraph users["The adopter's existing users"]
    direction LR
    U1["People<br>organization login ticket"]
    U2["Local agents<br>with session ID"]
    U3["Bots and team devices that start sessions"]
    U4["Background programs<br>machine keys"]
    U5["Build and release pipelines"]
  end
  subgraph adapter["Adopter adapter (in the adopter's own repo)"]
    direction LR
    A1["Key exchange<br>login ticket → person key; session ID → short-lived session key; issue keys for sandboxes and builds"]
    A2["Event receiver<br>verify signature, dedupe, turn into notifications, session continuations, tickets, builds, index updates"]
    A3["Rule sync<br>organization confidentiality levels → directory levels; group members; account type labels"]
    A4["Thin CLI shell<br>organization CLI subcommand forwards to hum and fills in the key"]
    A5["Migration tools<br>import original platform history, shadow reconciliation, push back within the rollback window"]
  end
  subgraph core["hum itself (open source)"]
    direction LR
    H1["humd<br>keys, drafts, merge, permissions, events, audit"]
    H2["hum and hum mcp<br>CLI and local MCP server"]
  end
  subgraph base["Infrastructure from the adopter"]
    direction LR
    B1["PG"]
    B2["S3-compatible object storage"]
  end
  users -- "login tickets, machine keys, session IDs" --> adapter
  adapter -- "only HTTP API, events, MCP" --> core
  core -- "SQL, S3 API" --> base
```

The migration tools are only used while moving off the original platform, and stop once the move is done (sections 12.8 to 12.10, section 20).

## 15.7 How the adopter's identities become hum keys

Two principles:

### Session reporting credential: log in once, get a credential that can only write the person's own sessions

The person logs in once and the CLI silently exchanges the login ticket for a credential stored locally. It is a meaningless random string, and the database stores only its sha256; it can only write to **sessions under the person's own name**; once revoked, the next request is rejected, and the result is not cached; this string is never sent to the SSO system for checking; re-exchanging on the same device invalidates the old one immediately; each person can exchange only a few times per hour (initial value set by the adopter).

### Per-round key: issue a key for the person asking that lives for one round only

A bot that starts sessions for others issues, on behalf of the person asking, a key that lives for one round with very narrow rights, puts it in the child process, and revokes it when the round ends. Rights are inherited from the person asking and are never admin (not even if that person is an admin); audit shows which key it was and for whom it was issued; if a key cannot be issued, nothing is injected, and it **never falls back to a broader credential**.

| Who | What the adopter side has | How the adapter exchanges it | Resulting hum key | Expires |
|---|---|---|---|---|
| People | the organization's SSO ticket; a session cookie on the web | the organization CLI calls the adapter with the login ticket; the adapter asks the organization's identity service who it is and which groups they are in; issues a person key | person key (`kind: person`), principal `user:<email local part>`, with the "issue" right (can only issue for the person's own sessions) | follows the login ticket; when it expires, the CLI silently re-exchanges with a new ticket |
| Agent sessions (local) | the person's login ticket + session ID (from the session registry) + the ticket currently claimed | the adapter checks the session registry: the session belongs to this person and is still running; reads the agent kind, model and account type (organization-approved account / personal account). If anything does not match, it **does not issue**: source info is taken from the key, and a key should not carry unverified source info | short-lived session key (`kind: session`): can only create and change this session's drafts, upload content and request merges; read/write scope = the person's permissions ∩ account type; cannot approve reviews, change rules or purge | revoked when the session ends (the adapter calls revoke when the session end is reported); at most 12 hours |
| Sessions started by bots and team devices | the starter's own service identity + the person asking | the starter calls the adapter to "issue for the person asking" (per-round key): the adapter checks that the starter is on the allow list and the person asking is not a guest; the key's principal is the person asking, with "who started it" recorded separately | same as above, principal is the person asking | revoked when the round ends |
| Cloud sandboxes | — (no keys inside the sandbox) | the platform side holds the session's short-lived session key and fetches a snapshot for the sandbox according to the session's rights and workspace config; when the sandbox is done, the platform collects the changes and test results, submits a draft in the session's name, and attaches the test results as "self-reported" attestations | the key stays on the platform side; the sandbox itself cannot read or write hum | — |
| Background programs | the organization's machine key (only its hash is stored) | one long-lived hum service key per app, issued by an admin and kept in the organization's encrypted config; the old header meaning "writing on behalf of whom" maps to hum's `on_behalf_of` | long-lived service key (`kind: service`), principal `app:<app name>`, writes only the paths the rules grant it | does not expire, can be revoked |
| Builds, pre-merge checks | the pipeline's own app identity | on `changeset.merged` / `check.requested`, the adapter issues a read-only build key for this build and passes it along when triggering the pipeline | read-only build key (`kind: build`): reads only the given prefix at the given version (or draft rev) | one build |
| hum's own connections to PG and object storage | PG account, object storage service account | — (deployment config) | not a key; server side only, kept in encrypted config | — |

Old practices to retire: background programs pushing to the git repo with some person's personal token; commit emails set to a bot email, which is just an email and not an identity. After moving to hum, every write maps to a key.

When the account type is unavailable (the session registry does not record which kind of account the agent uses), the account type is labeled "unknown" and treated as "not an approved account".

## 15.8 Upload flow

"Upload" covers two things: who is writing (which decides which directories can be written and whom the changeset is recorded as) and how content gets into storage (clients must never get storage credentials, or they could bypass directory permissions). Below is hum's general flow first, then what the adopter needs to watch for.

| Step | What happens |
|---|---|
| ① Ask what is missing | The client computes each content's sha256 and calls `POST /drafts/{id}/uploads:check` with the paths to write. The server determines the level by path and only checks within that level; restricted always answers "please upload" (13.5) |
| ② Send content: up to 100 MB | Stream upload through the hum API, first into this draft's own staging area; hashing, compression and secret scanning happen while receiving, without holding the whole thing in memory |
| ② Send content: over 100 MB | Upload directly to object storage: hum signs multipart upload URLs valid for 5 minutes, uploading into the same staging area; after the upload, a background job reads it back to verify the hash. Single file limit 2 GB |
| ③ Attach to paths when submitting changes | Only now is the level known; archive from staging into that level's prefix; if that level already has the same content, discard the staged copy (server-side dedup) |
| ④ Reclaim | Content never attached to a path, and content of expired drafts, is marked by the prune job and deleted after the grace period (proposal: 7 days) |

- Small files (up to 1 MB) can be put directly in the request that submits changes, saving a round trip.
- v0.1 has no confidentiality levels or prune job, so it can write directly to the final prefix; but the API is shaped as "staging first", so callers do not have to change later (proposal).
- Why staging first: at upload time it is not yet known which directory the content will attach to or which confidentiality level it belongs to; that is only settled when changes are submitted.

What the adopter needs to watch for: confirm that the object storage's S3-compatible API is good enough (multipart upload, conditional writes), and add a translation layer in this deployment if not; of the "internal" and "restricted" level prefixes, "restricted" should preferably use a separate bucket and a separate encryption key; the adopter's clients (CLI, sandboxes) never get object storage credentials.

## 15.9 Notifications and builds: using events

| hum event | What the example adopter's adapter does |
|---|---|
| `draft.conflict` | Look at the session in the draft's key: if the session is still alive (team devices, cloud sandboxes), continue the original session with a message "draft d_… conflicts with main@N on these files; resolve them with the next-step command and submit again", picking up the original context; if the session has ended, open a fix-the-conflict ticket in the adopter's own task system and assign it to the draft author (15.11) |
| `review.requested` | Remind reviewers based on "who still has to approve": a copyable command first, the web link after |
| `review.decided` | Notify the author and the original session |
| `changeset.merged` | Trigger the build pipelines for the directories touched, with a read-only build key; tell the adopter's code index and search services to update incrementally |
| `check.requested` | Trigger the pre-merge check pipeline with a build key for this draft rev; write the result back as an attestation |
| `bisect.found` / `revert.created` | Notify the author and continue the original session; post a message in the directory owners' group |
| `blob.secret_suspected` | Notify the submitter and continue the original session so the agent fixes it |
| `tag.created` | The release program only tags and triggers the release (14.10) |
| `key.revoked` | Sync device and session state on the adopter's side |

**Builds fetching code from hum is the biggest unknown for adopting code repos**: many build platforms only accept a particular git hosting platform. The intended flow is "merge → the adapter triggers the pipeline with a build key → the pipeline downloads the snapshot archive of this prefix at main@N → build → release → write the result back". Whether the build platform can take another code source must be confirmed first; if not, add a "fetch code from hum" step to the pipeline, or use export to a git remote as a stopgap (section 12). The knowledge base repo has no build, is not affected, and can switch first.

## 15.10 Mapping the adopter's confidentiality levels

hum's directory confidentiality levels are a general three-tier scheme: public, internal, restricted (section 13.4). The adopter maps its own levels onto them; below is one common mapping:

| What the adopter calls it | Written in hum as | Notes |
|---|---|---|
| Internal | level "internal" | if the adopter rules "AI on personal accounts may not process internal material", the internal level also gets `agent_read: labels` |
| Secret, confidential | level "restricted" | by default nobody can read it unless a rule explicitly grants it; no client dedup checks |
| "AI may read only when using an organization-approved account" | `agent_read: labels` + `agent_read_labels: { account: compliant }` | when issuing a session key, the adapter writes the label `account` from the account type in the session registry: approved / personal / unknown |
| "AI may never read" (e.g. the meeting transcript directory) | `agent_read: deny` | — |
| No public material | do not use the "public" level | — |

- Once merged into one directory tree, levels are set per directory, no longer per repo; each original repo's level becomes the starting value for its top-level directory.
- If the knowledge base repo contains meeting transcripts and chat digests, under "when unclear, go higher" consider handling the whole repo as restricted, or mark those directories restricted separately.
- The adapter generates rule files as drafts, and the adopter's platform admin approves them.

## 15.11 Moving the adopter's existing writers over

**Who writes the example adopter's knowledge base repo today** (qualitative):

| Writer | Volume | How it writes | Whose identity |
|---|---|---|---|
| A main bot program and its scheduled scripts, pushing directly | the most | builds commits with a temporary index and merge-tree and pushes directly; when it cannot get the lock, it writes anyway by default | one person's personal token |
| Background write queue | second most | a database queue plus one file lock for the whole repo; three-way merge; on a rejected push, rebase and retry a few times | a bot email + a repo token |
| Human commits | very few | — | the person |

The direct-push path mainly does: discussion distillation, external doc refreshes, to-do backfill, and syncing owners and scope from the task system. The write queue mainly does: material registration, requirement filing and session hand-back.

The problem: the two kinds of writers cannot see each other's locks and coordinate only by "the push got rejected, merge again"; queue rows that fail to merge sit in the table waiting for someone to replay them, and failed pushes retry forever; copies everywhere are kept fresh by scheduled pulls. On hum this collapses into one place: every write submits a draft and does one compare-and-swap on the mainline row, and copies subscribe to events instead.

The existing interfaces are often already close: a queue row is already "whole file + base commit + write ID"; the sync tool for session hand-back already works by content hash (a git blob sha1 manifest, a per-file "which content is the base", commit IDs against duplicate writes). These map one to one onto hum's "base content hash + Idempotency-Key", so the move happens mostly on the adopter's server side and the client protocol barely changes. hum records a git sha1 for every piece of content, so the manifest format can stay the same.

**Background-written data falls into three categories** (proposal):

| Category | Examples | Where it goes | Why |
|---|---|---|---|
| Category 1: copies whose original lives elsewhere | external doc snapshots, owners and scope synced from the task system, explainer files generated from config (e.g. each directory's CLAUDE.md), to-do backfill | **not in hum**; in the adopter's own database. Only what agents must read as files (e.g. a generated CLAUDE.md) goes in hum, with "keep only the last 1 version" (section 6.13) | the original lives elsewhere and can be regenerated any time; old versions are useless |
| Category 2: records that are knowledge themselves | per-round chat digests, discussion timelines, meeting minutes | **stays in hum, with full history**; writers switch to calling `POST /commit` with a service key, an Idempotency-Key and the base hash; the paths use the "append-only" merge strategy | agents read them, the history is the content, not machine data to clean up |
| Category 3: registration records | material registration ("this material is attached to this requirement") | records go into the adopter's own database; the material itself, if it is a document, goes in hum | it is essentially a table queried by field |

**How each user moves over** (by "which step of the switch to hum"; schedule in section 20):

| User | Today | Changes to | When |
|---|---|---|---|
| Category 1 writers | push directly to the knowledge base repo | write to the adopter's own database; what must be a file is written to hum with "keep only the last 1 version" | before the knowledge base repo switches |
| Category 2 writers | push directly to the knowledge base repo | call hum's `POST /commit` with a service key | when the knowledge base repo switches (first batch) |
| Category 3 writers | write queue | records go to the adopter's own database; material docs move with the knowledge base repo | records before the knowledge base repo switches |
| Requirement filing, tech design registration, review write-back | write queue | a background job calls hum's direct background commit `POST /commit` with a service key: the queue's write ID becomes the Idempotency-Key, the base commit becomes the matching hum version, and each file carries its base content hash | when the knowledge base repo switches |
| Session fetch and hand-back | pull: the server reads git objects from a local mirror. Push: each file carries its base git blob sha1, commit IDs prevent duplicate writes, the server compares under the lock and then enqueues | pull: the server fetches the manifest and content from hum by version instead. Push: base sha1 maps to hum's base hash, the commit ID maps to the Idempotency-Key, submit a draft and then merge | when the knowledge base repo switches |
| Cloud sandbox write-back | three-way merge under the lock against the base from packaging time; any conflict aborts the whole write, then enqueue | the platform submits a draft in the session's name (base = the version at packaging time) and merges per section 7; failures go back to the original session | when the knowledge base repo switches |
| Sandbox code fetch | full repo clone | snapshot archive + read by path (section 8) | when code repos switch |
| Each service's local copy | scheduled pulls | services that can read hum on demand read it directly; those that still need local files use the follower `hum follow` (see below) | when the knowledge base repo switches |
| Knowledge distillation merges | push directly under the lock; or push a branch and open a merge request | submit a draft and merge; anything a human should look at goes through hum review (section 14) | when code repos switch |
| Code index, search services | scheduled repo pulls | subscribe to `changeset.merged` for incremental updates | when code repos switch |
| Release program | commits "bump submodule", creates tags | tags only (14.10) | when code repos switch |
| AI code review | reads the merge request and head commit hash | reads the draft diff and writes approvals through the hum API | when code repos switch |
| Web change history | reads git log | calls hum's history API | when code repos switch |

**Order for moving the knowledge base repo's writers over** (ranked by "volume and blast radius", proposal):

| Order | Writer / reader | Why it is here | What counts as done |
|---|---|---|---|
| 1 | Main bot program and scheduled scripts pushing directly | the largest volume, uses one person's personal token, writes anyway when it cannot get the lock, the main source of conflicts | category 1 writes to the adopter's database (the adopter's own migration, not waiting on hum); category 2 calls hum's `POST /commit`; nobody holds a token that can push directly to the knowledge base repo anymore, and every write maps to a service key and carries an Idempotency-Key |
| 2 | Background write queue (material registration, filing, session hand-back) | second largest; one file lock for the whole repo, so slow writers can hold it for a long time; conflicts pile up | material registration records go to the database; filing and session hand-back go through hum, with the write ID used as is for the Idempotency-Key, so duplicate submits do not write twice; the queue table no longer piles up |
| 3 | People editing files locally and handing them back | the human entry point; low volume but errors are the most visible; the client protocol barely changes, the server side changes | base sha1 matches hum's base hash; merge failures still return the conflict list |
| 4 | Review sign-off write-back | low volume, but it writes on behalf of people, so it must carry `on_behalf_of` | the written-back changeset records "app identity writing on behalf of whom"; the rule that hand-edited content is not overwritten stays |
| 5 | Services reading local copies | once all writes have moved, old copies become "may read stale data" and must keep up; each service re-clones on every new instance, and clone timeouts make the service unavailable | services that can read hum on demand read it directly; those that still need local files use `hum follow`; no more full clones. Readers of categories 1 and 3 read the adopter's database instead |

1 and 2 first go through "dual write and reconcile" during the shadow run (12.3): the same write both pushes to git and submits to hum, and the results are compared until they match for a sustained period before switching. 3 to 5 can switch on the cutover day. The detailed schedule is in section 20.

Also, hum has a general rule (7.14): when the written content is exactly the same as the current version, no new version is created and the current seq is returned. The "write it even if nothing changed" commits from background programs disappear because of this.

**Roughly what the knowledge base repo's `.hum/merge.yaml` looks like** (a sketch; paths are made up):

```yaml
# /kb/.hum/merge.yaml  (sketch; paths are made up)
rules:
  - paths: ["topics/*/context/digest/**", "topics/*/context/timeline.md"]
    strategy: append            # category 2: full history kept, bots only add at the end
  - paths: ["**/*"]
    strategy: text

retention:
  - paths: ["topics/*/CLAUDE.md"]   # category 1 that must stay a file: generated from config
    keep_versions: 1                # the original lives in the adopter's database
  # digests, timelines, meeting notes: not listed = every version kept
```

**Recording the source: trace every change to a person, session, model, account and ticket**

- The check happens once, when the adapter issues the short-lived session key (15.7); after that hum takes these only from the key and ignores request headers.
- They are written into the changeset's source fields; when exported as git commits they become trailers at the end of the commit message (section 12), so rules like "the commit message ends with the task ID" are still met.
- Background program writes: the author is recorded as the app identity; when writing on behalf of someone (e.g. review write-back) it carries `on_behalf_of`, recording whom it wrote for.
- The old situation where "most commits carry one person's name but are really a background program" no longer happens on hum.

**How conflicts get back to the agent**

1. Some files fail to merge: the draft goes to "conflicted", and hum sends `draft.conflict` with a structured conflict list.
2. The adapter receives it and looks at the session in the draft's key: if the session is still alive, it continues the original session with a message, picking up the original context; if the session has ended, it opens a fix-the-conflict ticket in the adopter's task system and assigns it to the draft author.
3. The agent runs `hum sync` (or the adopter CLI subcommand that forwards to it): the draft's base moves to the latest mainline, whatever can be auto-merged is merged, text files that cannot are written with conflict markers, and binaries keep both sides; after fixing, submit again and merge. Conflicts do not queue on the server; active-change hints at the start of work avoid some of them up front.

**Follower: for services that still read local files**

- Some of the adopter's code reads local directories directly and cannot all be changed at once. The follower `hum follow <prefix> <dir>` (a general command in hum itself) checks out by version on start, then pulls `GET /events` by cursor and downloads only the changed files; after a reconnect it resumes from the last cursor.
- The followed directory is read-only; to write, submit a draft.
- It is faster than scheduled git pulls, and "edited an old copy and the push got rejected" no longer happens.
- The follower uses a read-only service key that reads only the prefix it follows.

**What the adopter can do before moving to hum** (independent of hum):

1. Unify writes to the knowledge base repo into one path first: retire direct pushes, and route all background writes through one write service (no clones, advance only if the main branch head has not moved). Conflicts drop a lot right away, and moving to hum later means changing only one place.
2. Move categories 1 and 3 out of git into the adopter's own database first. These two categories often make up the bulk of commits to the knowledge base repo.
