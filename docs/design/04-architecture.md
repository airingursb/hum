# 4. Overall architecture

This section shows the **complete end state**: what hum looks like when it is done. In the diagram, solid boxes are built this weekend in v0.1 and dashed boxes come later. The v0.1 diagram split by owner is in section 19.

## 4.1 Layered architecture diagram

From top to bottom: who uses it → client → access layer → server core → git bridge → background jobs → storage → external. In v0.1 the server core, git bridge and background jobs run in one process, `humd`; later they can run separately by role (4.4). The arrows between layers say how they connect.

Legend: blue solid box = hum itself, built in v0.1; white dashed box = hum itself, built later; orange box = adopter adapter (owned by the adopter, not in the hum repo, see section 15); grey box = users, external systems, and infrastructure the deployer provides.

```mermaid
flowchart TB
  classDef oss fill:#e8f1ff,stroke:#2f6fdb,stroke-width:2px,color:#111
  classDef opt fill:#ffffff,stroke:#2f6fdb,stroke-width:1.5px,stroke-dasharray:6 4,color:#111
  classDef int fill:#fff4e0,stroke:#d98b00,stroke-width:1.5px,color:#111
  classDef ext fill:#f2f2f2,stroke:#888888,stroke-width:1px,color:#111

  subgraph layer1["Who uses it: people, agents, programs"]
    direction LR
    U1["People"]
    U2["Local agents"]
    U3["Agents in cloud sandboxes"]
    U4["Background programs"]
    U5["Build / CI"]
    U6["Adopter adapter"]
  end

  subgraph layer2["Client: cmd/hum · local workspace"]
    direction LR
    C1["v0.1:<br>hum CLI · hum mcp"]
    C2["Later:<br>Go SDK · workspace and local cache · local git shell<br>follower · virtual folder · web UI"]
  end

  subgraph layer3["Access layer: internal/api · internal/auth · internal/events"]
    direction LR
    A1["v0.1:<br>HTTP API · access keys · idempotency · event push"]
    A2["Later:<br>short-lived session keys · OIDC single sign-on · rate limit"]
  end

  subgraph layer4["Server core: cmd/humd · internal/core · internal/merge · internal/audit"]
    direction LR
    K1["v0.1:<br>read · drafts · merge engine · merge strategies<br>per-path permissions · active-change hints · audit log"]
    K2["Later:<br>advanced draft usage · review rules · attestations · more merge strategies<br>directory confidentiality levels · secret scanning · purge<br>revert, direct commit from background programs · read audit"]
  end

  subgraph layer5["git bridge: internal/gitbridge"]
    direction LR
    G1["v0.1:<br>import · deterministic export"]
    G2["Later:<br>shadow run · direct git clone<br>old commit ID lookup · draft preview branches"]
  end

  subgraph layer6["Background jobs: v0.1 has only event delivery, running inside humd"]
    direction LR
    J1["v0.1:<br>event delivery"]
    J2["Later:<br>green line advance · build supply · derived data<br>cold backup · verify and clean up · garbage collection"]
  end

  subgraph layer7["Storage: internal/store · migrations · provided by the deployer"]
    direction LR
    S1["v0.1:<br>PG: lines and changes · file state · drafts and keys · audit and events<br>object storage: file content"]
    S2["Later:<br>PG: new tables for approvals, attestations, permission rules, etc.<br>object storage: restricted content, snapshot bundles, cold-backup bundles, etc."]
  end

  subgraph layer8["External: not managed by hum"]
    direction LR
    X1["git remotes"]
    X2["webhook subscribers"]
    X3["Adopter's own systems<br>connected via the adopter adapter"]
  end

  layer1 -->|"CLI / MCP / web / HTTP"| layer2
  layer2 -->|"HTTPS + JSON (API v1, section 9)"| layer3
  layer3 -->|"Go function calls (same process)"| layer4
  layer4 -->|"same process"| layer5
  layer5 -->|"work split by PG leases: only one job of each kind runs at a time"| layer6
  layer6 -->|"SQL / S3 API"| layer7
  layer7 -->|"events, exports"| layer8

  class C1,A1,K1,G1,J1,S1 oss
  class C2,A2,K2,G2,J2,S2 opt
  class U6,X3 int
  class U1,U2,U3,U4,U5,X1,X2 ext
```

**What each layer has** (items marked "later" are dashed boxes):

- **Who uses it**
  - People: type `hum` in a terminal; later, browse and review in the web UI.
  - Local agents: Claude Code, Codex and the like, using the `hum` command or `hum mcp`.
  - Agents in cloud sandboxes: no keys inside the sandbox; they get a snapshot bundle from the platform, and when done the platform submits the draft on behalf of that session.
  - Background programs: use a long-lived service key and do "open draft → write changes → merge" in one request.
  - Build / CI: read-only key; fetch code at a version (or draft rev); write check results back as attestations.
  - Adopter adapter: swaps the adopter's own login for a hum key, signs short-lived keys for sessions, subscribes to events to send notifications and trigger builds (section 15).
- **Client** (`cmd/hum`, local workspace)
  - hum CLI: read files, open drafts, write, merge, view conflicts; JSON output by default, `-H` for humans; never prompts; errors carry an error code and a next command you can copy.
  - hum mcp: starts a local MCP server that exposes read, write, drafts and merge as tools.
  - Go SDK (later): the layer under the CLI, used directly by other Go programs.
  - Workspace and local cache (later): check out the directories to change, plus their dependencies, per `.hum/workspace.yaml`; cache content by sha256; find changed files by size and modification time.
  - Local git shell (later): a `.git` that exists only locally, whose HEAD is the deterministic export of the base version; for tools that expect `.git`; connects to no remote.
  - Follower (later): `hum follow` keeps a local directory up to date from events, for services that still read local files.
  - Virtual folder (later): download a file only when it is opened (on-demand checkout); can be written separately in Rust.
  - Web UI (later): browse code, view draft changes, review pages.
- **Access layer** (`internal/api`, `internal/auth`, `internal/events`)
  - HTTP API: implements `api/openapi.yaml`; when reading `main`, the `X-Hum-Seq` response header returns the seq actually read.
  - Access keys: carry a path scope, allowed ops, whether they may self-merge, and an expiry; the database stores only hashes; `hum key create` issues keys.
  - Idempotency: write requests carry an `Idempotency-Key` header; a request is identified by (principal, method, route, key), and a replay takes effect only once (see D21 in docs/DECISIONS.md).
  - Event push: merges and other events are first written to an outbox table in the database, then pushed to webhooks; failed pushes are retried; subscribers can also pull by cursor.
  - Short-lived session keys (later): signed by the adapter for one session; provenance (person, session, model, account type, ticket) is taken from the key, never from request headers.
  - OIDC single sign-on (later): people log in with their organization's account or GitHub and similar, then exchange it for a key.
  - Rate limit (later): per key, per person, per session; a runaway agent that exceeds the limit has its writes paused and its owner notified.
- **Server core** (`cmd/humd`, `internal/core`, `internal/merge`, `internal/audit`)
  - Read: read files, read line ranges, list directories, view a file's history, read at a seq; permissions are checked before content is returned.
  - Drafts: declare a path scope and record the base version when opening a draft; writes carry the base hash; each write produces a draft rev; stacked drafts.
  - Merge engine: outside the transaction, detect conflicts per file and do three-way merges; inside the transaction, check case collisions and file/directory conflicts, then CAS the mainline row.
  - Merge strategies: three-way merge by default; "append only" configurable per path.
  - Per-path permissions: every read and write is checked against the key's path scope; always judged by current rules, never historical ones (an in-repo permission rules file comes later).
  - Active-change hints: when you open a draft, tells you which of these files other drafts are also changing; a hint only, never a block, and hints expire.
  - Audit log: every write op is recorded; each entry carries the previous entry's hash to form a chain; `hum audit verify` detects tampering.
  - Advanced draft usage (later): fork a parallel draft from a draft rev; merge a child draft into its parent; choose whether to squash on merge.
  - Review rules (later): per directory, who must approve and what passes automatically; approvals bound to a draft rev; how to recognize docs-only or comment-only changes (instruction-like comments do not count).
  - Attestations (later): check results bound to (draft, draft rev, base version), so automatic merges have evidence.
  - More merge strategies (later): regenerate (lock files, generated files), structural merge (JSON and the like), syntax-tree merge (append-style conflicts in Go / TS).
  - Directory confidentiality levels (later): e.g. public / internal / restricted; names of restricted directories, and descriptions of changes that touch only them, are hidden from people without access; restricted content gets no client-visible deduplication.
  - Secret scanning (later): scan on upload; rescan new content produced by automatic merges; any automatic merge in a high-risk directory goes back to review.
  - Purge (later): erase sensitive content committed by mistake, leave a record, keep the hash chain intact.
  - Revert, direct commit from background programs (later): generate a revert draft for a given change; background programs go from opening a draft to merge in one request.
  - Read audit (later): read op details go to object storage, summarized hourly, with alerts on unusual reads.
- **git bridge** (`internal/gitbridge`)
  - Import: bring a git repo in with all its history, into a read-only legacy line, keeping every original commit ID unchanged.
  - Deterministic export: export the mainline as git commits, with the same hashes every time for the same history; push to any git remote (e.g. GitHub), checking the remote branch head before pushing.
  - Shadow run (later): during migration the old hosting platform stays the source of truth; hum follows it, exports, and compares tree hashes commit by commit, reconciling only, never taking over.
  - Direct git clone (later): let git clone straight from hum; in v0.1, push to GitHub first and clone from there.
  - Old commit ID lookup (later): map old commit IDs to hum seqs so old links still open.
  - Draft preview branches (later): export a draft rev as a temporary branch for checks that only understand git.
- **Background jobs** (v0.1 has only event delivery, running inside humd)
  - Event delivery: outbox → webhook; retry with backoff on failure; alert on backlog.
  - Green line advance (later): move the green line to a version once checks pass; on failure, bisect automatically to find the first bad change and generate a revert draft.
  - Build supply (later): merges emit events that trigger pipelines; produce snapshot bundles (all files under a prefix at a version, packed into one archive) for read-only build keys.
  - Derived data (later): blame (per-line origin), rename detection, snapshot bundles; all can be recomputed from the change records.
  - Cold backup (later): a daily git bundle per mount, stored in object storage.
  - Verify and clean up (later): spot-check content against hashes, recompute the hash chain, compare export tree hashes, clean up expired drafts.
  - Garbage collection (later): content not attached to any path, and content of expired drafts, is deleted after a grace period (proposed 7 days).
- **Storage** (`internal/store`, `migrations`, provided by the deployer)
  - PG: lines and changes: lines (mainline, legacy line; later release lines and the green line), change records, which files each change touched.
  - PG: file state: path registry, the `path_versions` interval table (which version ranges each file is valid in).
  - PG: drafts and keys: drafts, draft files, draft revs, access keys, idempotency records.
  - PG: audit and events: audit log (hash chain), pending events, job leases, git mapping table.
  - PG: later tables: approvals, attestations, permission rules, read audit summaries, check results.
  - Object storage: file content stored by sha256, zstd-compressed; S3-compatible API, local disk or MinIO for development.
  - Object storage, later: a separate prefix for restricted content, a draft staging area, snapshot bundles, cold-backup bundles, read audit details, logical backups.
- **External** (not managed by hum)
  - git remotes: GitHub, GitLab or the adopter's own git platform; hold exported copies and cold backups.
  - webhook subscribers: CI, code indexing, notifications; after receiving an event they catch up by cursor, so nothing is lost.
  - Adopter's own systems: notifications, builds, code indexing, session registration and the like, all connected via the adopter adapter.

## 4.2 How a write flows

```mermaid
flowchart TD
  W1["1. agent runs hum draft new --paths src/merge/<br>access layer verifies the key; core records &quot;based on mainline version N&quot;<br>returns what other drafts are changing on these paths"]
  W2["2. agent runs hum write src/merge/diff3.go<br>content is uploaded to object storage by sha256; the draft records only the hash<br>carries the base hash and an Idempotency-Key"]
  W3["3. agent runs hum submit<br>merge engine reads the latest mainline version M<br>files also changed by others between N and M are three-way merged one by one"]
  W4{"Does it merge?"}
  W5["In a transaction, CAS the mainline row: M becomes M+1<br>write the audit log and pending events, return the new seq"]
  W6["Return a structured conflict: error code MERGE_CONFLICT<br>which file and lines + next command"]
  W7["Someone else got there first: re-read the latest and re-check<br>the server retries up to 5 times, then returns REF_MOVED"]
  W1 --> W2 --> W3 --> W4
  W4 -->|"merges"| W5
  W4 -->|"conflicts"| W6
  W5 -.->|"CAS lost to someone else"| W7
  W7 -.-> W3
```

1. The agent runs `hum draft new --paths src/merge/`: the access layer verifies the key → the core records "based on mainline version N" and returns what other drafts are changing on these paths.
2. The agent runs `hum write src/merge/diff3.go`: content is uploaded to object storage by sha256 and the draft records only the hash; the request carries the base hash and an Idempotency-Key.
3. The agent runs `hum submit`: the merge engine reads the latest mainline version M; files also changed by others between N and M are three-way merged one by one.
   - It merges: in a transaction, CAS the mainline row (M → M+1), write the audit log and pending events, return the new seq.
   - It conflicts: return a structured conflict, error code `MERGE_CONFLICT` + which file and lines + next command.
   - Someone else got there first: re-check only the files others changed in the meantime and try again; the server retries up to 5 times (initial value), and if it still loses it returns `REF_MOVED`; the CLI retries with the same Idempotency-Key (see D24 in docs/DECISIONS.md).

Details of the steps and the state machine are in section 7.

## 4.3 What each component does

| Layer | Component | What it does | v0.1 |
|---|---|---|---|
| Client | hum CLI | CLI entry point for every op; JSON output by default; error code + next command; anything that would need confirmation or a password becomes a flag or environment variable | Yes |
| Client | hum mcp | Local MCP server; agents like Claude Code can read and write once attached | Yes |
| Client | Go SDK | Client library under the CLI, released separately for other programs | Later (v0.1 has a copy inside the CLI; whether to split it out is open) |
| Client | Workspace + local cache | Check out dependencies together per `.hum/workspace.yaml`; cache content by sha256 (an earlier draft set a default cap of 10 GB, least recently used evicted first); scan for local changes | Later |
| Client | Local git shell | A local-only `.git` for git-aware tools like `git diff` and IDE change markers | Later |
| Client | Follower | Keeps a local directory up to date from events, replacing scheduled `git pull` | Later |
| Client | Virtual folder | On-demand checkout: download a file only when it is opened | Later (when scale demands it) |
| Client | Web UI | Browse code, view draft diffs, review pages | Later |
| Access layer | HTTP API | API v1; paths, parameters and error codes in section 9 | Yes |
| Access layer | Access keys | An opaque random string (prefixed `hum_`); the database stores only the hash; revoked keys are rejected on the next request; a key carries a path scope, ops, whether it may self-merge, and an expiry (like a role card). Format in D4 of docs/DECISIONS.md | Yes |
| Access layer | Idempotency | Write requests carry an Idempotency-Key; a request is identified by (principal, method, route, key), and a replay returns the first result; the same key with a different body returns 422 `IDEM_KEY_REUSED`; records are kept 14 days | Yes |
| Access layer | Event push | Events go into the outbox in the same transaction as the business write, guaranteeing "if it merged, there is an event" | Yes |
| Access layer | Short-lived session keys | Signed by the adapter for a session; bound to person, session, agent kind, model, account type, ticket; revoked when the session ends (proposed maximum 12 hours) | Later (v0.1 uses ordinary access keys with an expiry instead; open) |
| Access layer | OIDC | Standard single sign-on | Later |
| Access layer | Rate limit | Per key, person, session | Later (to be confirmed) |
| Server core | Read | Read by "path + version"; read line ranges; list directories; file history; stay on one version for a whole task | Yes |
| Server core | Drafts | Open drafts, declare path scope, write changes, draft revs, stacked drafts, abandon, expire | Yes (forking and merging child drafts into parents come later) |
| Server core | Merge engine | Detect conflicts per file → merge → check inside the transaction → CAS the mainline row | Yes |
| Server core | Merge strategies | Three-way merge (accepted against the 90 golden cases from CarterT27/scion), append only | Yes (regenerate, structural merge, syntax-tree merge later) |
| Server core | Per-path permissions | The key's path scope; rules are always judged as they are now. An in-repo permission rules file (granting people and groups per directory) is not in v0.1; only the key's paths and ops are checked (see D25 in docs/DECISIONS.md) | Yes |
| Server core | Active-change hints | When opening a draft, return other drafts on the same paths; hints expire (initial value 2 hours) | Yes |
| Server core | Audit log | Every write op recorded, hash chain, `hum audit verify` | Yes |
| Server core | Review rules | Approvers and auto-pass conditions per directory; approvals bound to a draft rev; old approvals are void for files changed since | Later |
| Server core | Attestations | `attestations` table: check results bound to (draft, draft rev, base version) | Later |
| Server core | Directory confidentiality levels | Control who can read by level; hide names and descriptions of restricted directories; no client-visible deduplication for restricted content | Later |
| Server core | Secret scanning | Scan on upload, rescan automatic merge results | Later |
| Server core | Purge | Erase content, keep the record | Later |
| Server core | Revert, direct commit from background programs, read audit | See the 4.1 diagram | Later |
| git bridge | Import | Import a whole repo with history into the legacy line, commit IDs unchanged | Yes |
| git bridge | Deterministic export | No current time, directory entries sorted by git rules, rules frozen once used; push to any remote | Yes |
| git bridge | Shadow run | Follow the old platform during migration, reconcile only | Later (needed when migrating from another git platform) |
| git bridge | Direct git clone | hum acts as a git server itself (read-only) | Later |
| git bridge | Old commit ID lookup | Old commit ID → hum seq | Later (the `git_map` table is recorded on import in v0.1; reading by commit ID as `git:<commit ID>` is already accepted in v0.1) |
| git bridge | Draft preview branches | For checks that only understand git | Later |
| Background jobs | Event delivery | Outbox → webhook, with retries | Yes |
| Background jobs | Green line advance | Move the green line once checks pass; on failure bisect and generate a revert draft | Later |
| Background jobs | Build supply | Produce snapshot bundles for pipelines and sandboxes; filtered by the requester's permissions | Later |
| Background jobs | Derived data | blame, rename detection, snapshot bundles | Later |
| Background jobs | Cold backup | A daily git bundle per mount | Later |
| Background jobs | Verify and clean up | Daily read back a random 1% of content to verify hashes, full pass monthly; recompute the hash chain weekly; expired drafts | Later |
| Background jobs | Garbage collection | Unreferenced content deleted after the grace period | Later |
| Storage | PG | Metadata and relations; schema in section 6 | Yes |
| Storage | Object storage | File content; S3 API, local disk or MinIO for development | Yes |

## 4.4 Deployment shapes

| Shape | How to start it | Who it suits | Watch out for |
|---|---|---|---|
| Single machine | `docker compose up`: one humd container + PG + SeaweedFS (S3-compatible); object storage can also be swapped for a local directory | Individuals, small teams, development and acceptance (this is what v0.1 delivers) | Background jobs and the API run in the same process; all data lives in the PG and object storage volumes, so backing up those two is enough |
| Multi-instance | humd is stateless; put a load balancer in front and run several replicas for the API; background jobs run on one leader only: leadership is taken with a PG advisory lock and renewed in a lease table, and if the leader dies another takes over once the lease expires. Queries that read at a fixed version can go to a PG read replica (falling back to the primary if the replica has not caught up to that version) | Deployments with many agents that need high availability | Instances must not keep state on local disk (deployment environments often have ephemeral disks); exports of one mount and shadow sync of one repo run on only one instance at a time. Whether background jobs are the same binary with a role flag or a separate binary: open |
| Adopter's own deployment | Deploy on the adopter's own container platform, building images with its own pipeline; whether PG is a separate schema in the adopter's existing database or a separate instance is up to the adopter; object storage uses the adopter's existing S3-compatible storage (first confirm its S3 compatibility is good enough); the adopter adapter is deployed as part of the adopter's backend | Teams that already have their own backend | How many API servers and background job instances to run is sized by the adopter's own load; internal service names, where config lives and where metrics go follow the adopter's own conventions, live in the adapter, and stay out of the hum repo |

> Why hum is a separate service rather than merged into the adopter's existing backend: it is the single source of truth for code and docs, so it needs higher availability than other features and has a different release cadence; when it has problems it does not drag other APIs down with it. Why tables have no foreign keys and no cross-schema queries: when scale demands moving everything to a separate PG instance, only the connection string changes.

## 4.5 Technology choices

| Area | Choice | Why | Alternatives, and why not |
|---|---|---|---|
| Language | Go | (1) hum is mostly a server whose time goes to waiting on the database and storage; the CPU is mostly waiting for responses. Merging text is compute work, but each merge touches only one or two files. Code-hosting servers are mostly written in Go: Gitaly (GitLab's git service), Gitea, Soft Serve. (2) Fast compiles: a change builds in seconds, and agents edit, build and test hundreds of times a day. (3) Reviewing agent-written Go is easier for one person; for code that must not be wrong, like the mainline row comparison or purge, being reviewable matters more than being fast to write. (4) The libraries we need exist in both | Rust: the community implementations modeled on Scion are all Rust, which appeals more to those circles; but lifetimes and async code written by agents compile yet are hard for people to review, and compiles are slow. A heavy local client later (the virtual folder) can be written in Rust on its own; server and client talk only HTTP, so they need not share a language. Detailed comparison in appendix C |
| HTTP | Go standard library net/http | No framework dependency; the standard library router already matches on method + path, which is enough; one less dependency makes deploying and reviewing simpler for outsiders | Third-party web frameworks: hum has no use for their code generation and ecosystems, and they add a dependency |
| API definition | `api/openapi.yaml` | Defined by all three of us on Saturday morning; later changes need all three to agree; the CLI, MCP and docs all follow it | IDLs like Thrift: hum's external interface is HTTP + JSON, OpenAPI is more widely used, and outsiders can generate clients from it |
| Database access | PG + pgx/v5 pool + sqlc (generates type-safe Go code from SQL; generated code is committed) | Key SQL like the merge transaction must be visible at a glance, so we write SQL; sqlc checks at compile time that SQL matches the schema | ORM: key SQL hidden behind the ORM, making it hard to see how many statements a request sends and which row it locks |
| Schema migrations | goose | Migration files are plain SQL, run in numbered order; hum ships them, so the deployer just provides an empty database | — |
| Object storage | S3 API, with two built-in implementations: S3-compatible and local directory (for tests) | S3 is the de facto standard; MinIO and every cloud vendor's object storage support it; the local directory lets unit tests run without a server | Local disk only: unusable for multi-instance or ephemeral-disk deployments (this is where openscion gets stuck). Which S3 client library to use: open |
| Content hash and compression | sha256 as the address, plus git's blob sha1; zstd compression | sha256 resists collisions; sha1 is stored so git export does not need to re-read content | git's sha1 only: sha1 has known collision attacks and is unsuitable as a storage address |
| git read/write | go-git | Used for only two things: computing hashes of blobs, trees and commits, and reading/writing git objects (import, export); not used as a server | Calling the local `git` command: deployments need one more program, and parsing output is error-prone. gitoxide is Rust. Whether go-git round-trips import then export identically in edge cases (permission bits, symlinks, merges with multiple parents) must be verified with replay tests (section 17) |
| MCP | Official MCP Go SDK | Keeps up with protocol updates | Maturity to be confirmed; if it falls short, implement the few methods we need ourselves first |
| Background job scheduling | A small lease implementation built into hum: PG advisory lock + lease table | No separate message queue or scheduler service; PG is already there | Off-the-shelf job scheduling libraries or standalone schedulers: one more dependency or component to deploy |
| Events | PG outbox + webhook; subscribers pull `/events` by cursor | Same transaction as the business write, so never "merged but no event"; if a push fails, subscribers can still catch up themselves | A message queue as the wake-up channel: one more component to deploy; adopters who need it put it in their own adapter |
| Login | v0.1 has only access keys; OIDC later | Keys are the most direct option for agents; OIDC is a common standard that works with any login provider | Integrating one vendor's login system directly: hum would be tied to that vendor and nobody else could deploy it |
| Metrics | OpenTelemetry (a common metrics format) | Every monitoring system can ingest it | A specific monitoring system's library: if needed, translate in the adapter |
| Configuration | Environment variables, config file | Supported by docker compose and every platform | A dedicated encrypted config center: if needed, put it in the adopter's adapter or deployment config |
| Packaging and deployment | One binary + image + docker compose | Outsiders can start it with one command | Helm and the like: add when someone asks |
| In-repo checks | build, vet, unit tests, lint, license headers, dependency-direction guard (fails if code mentions an adopter's internal package names or internal domains) | The open-source repo can run them on its own, without depending on any particular CI | — |

## 4.6 Comparison with Scion

Scion is Anthropic's internal code platform and is not open source; the left column below comes from their 2026-10-13 engineering blog post.

| Scion (Anthropic) | hum | Differences and reasons |
|---|---|---|
| Client `scn` | `hum` CLI + `hum mcp` | hum adds an MCP entry point for agents without a command line |
| One scion-daemon per machine (bounded local cache, laying out files, watching for file changes) | CLI local content cache + workspace metadata (later) | No resident process for now; scan for changes on demand; build one when a workspace exceeds about 200,000 files and scanning becomes noticeably slow (scaling signal, see section 16) |
| Regional cache scion-cache (over 99% hit rate per tier) | Not for now | Same interface, add it when scale demands: file reads peaking above 2,000 per second, or object storage read costs rising noticeably (scaling signal, see section 16) |
| Central service scion-server | humd (API + background jobs) | — |
| Spanner (metadata, Google's globally distributed database) | PG | Two orders of magnitude less load, one database is enough; no foreign keys or cross-schema queries, so moving later only changes the connection string |
| blob storage | S3-compatible object storage | — |
| Changeset = write-ahead log + content pointers | Change records + which files each change touched + content in object storage | Same idea |
| Derived data (blame, path history, commit graph skip lists, copy detection, path search) | Interval table (path state) + derived jobs (blame, rename detection, snapshot bundles) | Path search is left to an external code search service |
| Moving a branch pointer = Spanner single-row compare-and-swap | CAS on the mainline row | Same approach |
| Review tool Antique | hum builds its own: review rules + approvals bound to draft revs (later); review pages later | Does not borrow another platform's merge requests for review |
| Merge queue "matters little at agent scale", no global lock; tests run after merge and before deploy; conflicts handed to Claude to fix | Likewise no global lock and no queue; post-merge checks, green line, automatic bisect and revert (later); conflicts go back to the session that wrote them | Another agent proposed a "single-writer queue" in phase 1; not adopted (section 22) |
| Not covered in the post | Provenance records (person, session, model, account, ticket), per-directory confidentiality levels and audit, two-way interop with git, event push | What hum does beyond Scion |

## 4.7 Existing community implementations

We looked at the 5 implementations modeled on Scion we could find on GitHub: CarterT27/scion was cloned to a temporary directory and its code and docs read (not run, deleted afterwards); for the rest we read only their pages. Lit is not modeled on Scion but is the closest in positioning, so it is listed too (only what its own docs say).

| Project | What it is | Missing what hum must have | Maturity, license |
|---|---|---|---|
| CarterT27/scion | Rust. A full independent rewrite following Anthropic's post: server, one cache process per machine, CLI, git history import; about 129,000 lines and 1,414 tests; metadata in CockroachDB (a distributed database), file content in S3-compatible storage; ships a language-agnostic spec of about 1,800 lines | Cannot export back to git (only a design draft for a git gateway); no review gates, no event subscriptions; login via GitHub; audit records only admin ops; skips submodules on import; restricted directory names and descriptions of commits touching only restricted directories are visible to all readers; one tree object per directory, so flat large directories wait on future sharding | Generated in one day on 10-14 with a Claude Code multi-agent workflow (203 of 207 commits that day), no commits after 10-16; 367 stars, 34 forks; the author states it has not been validated at production scale; Apache-2.0 |
| bnsd55/openscion | Rust. Closest in design: server-side merge, compare-and-swap by version, on-demand checkout, audit log | Single machine only, no automatic failover, roadmap says "horizontal scaling: won't do"; file content on local disk, no object storage support; import from git only, no export back; no review | Self-described alpha (0.x), "not yet ready for production code"; last commit 11-29; MIT or Apache-2.0 |
| feder-cr/git-ai | Go. A fork of Gitaly, GitLab's git server, adding a few Scion ideas on top of ordinary git repos; says of itself "not an implementation of Scion" | Using it means operating a git server yourself (and compiling its bundled git); data is still git trees, so flat large directories are still rewritten whole; no directory-level permissions; object storage only tested on local files, not across machines | 0.4.2, "API may change before 1.0"; last commit early November; MIT |
| tinyhumansai/openscion | Rust. A spec modeled on Scion plus an early core | All data in memory, server-side merge not done yet, no git import or export | Spec marked "draft"; no commits on main since mid-October; GPL-3.0 |
| gitmono-dev/mega | Rust. A git-compatible monorepo server modeled on Google's internal monorepo Piper, 3 years in the making | Archived | Archived read-only on 10-19, no successor repo named; MIT and Apache-2.0 |
| nervosys/Lit | A version control tool written in Rust, package name litvc, 1.6.0 (2026-08-06); describes itself as "a complete git replacement designed for AI agents first, humans second" | Still one local copy per person, not one copy on a server; multiple agents coordinate through hard file "leases"; very broad (claims 100 content types and 65+ commands), and its docs contradict their own numbers (command count is 67 in one place, 65+ in another; test subtotals add to 419 while the total says 424; only 43% of the API is documented) | No visible users; AGPL-3.0 (with a separate commercial license), so using its code means open-sourcing the whole project under AGPL |

**Conclusion: do not fork the code, build our own; but reuse much of CarterT27/scion's design and test assets (4.8), and borrow from a few of the others.** Reasons not to fork CarterT27/scion: it is about 129,000 lines generated by agents in one day, never run in production, with storage tied to CockroachDB; reviewing it over a weekend is harder for one person than writing our own. It has none of what hum must have: git interop, review, events, provenance records, confidentiality-level hiding. Lit is AGPL, so we borrow ideas only (appendix).

Roughly, the fork trade-off looks like this: it would save the storage, read API, derived data and client parts; but we would have to port to PG, object storage, login, provenance fields, restricted hiding, full audit and event subscriptions, then review 129,000 lines of code and dependencies and set up a Rust build and release. The two sides roughly break even, with a lot of uncertainty. hum is a personal project with few hands, so review cost weighs more, and we do not fork.

Other things worth borrowing:

- **openscion** (code readable, design borrowable): about 23–25 durable merges per second on a single line, showing that CAS on one mainline row is enough for the target of 10 per second; its fault soak test (11 process kills in 12 hours, 81,244 merges with none lost) is copied into section 17; its JSON-lines append format for the audit log is a useful reference.
- **git-ai**: "lane-batched merges" — in its own load test, with 50 agents each merging 5 changes and 20% deliberately conflicting, the average attempts per merge dropped from about 27 to 1. If the merge retry rate stays high for long, do batched merges this way (section 7). Conflicts are first resolved by rules or a model automatically and land only after the verification command passes; approver counts configured per change type, the same idea as hum's review rules.
- git-ai's description mentions "OpenAI's Pando"; we found no source, so treat it as unverified.

Trial run (proposal): spend a few days running CarterT27/scion on a personal machine with Docker (CockroachDB + MinIO), import public repos, and run its two bundled load-test scripts to measure import, on-demand checkout and concurrent merges, focusing on how fast tree objects grow under flat large directories. Use public repos only, never any private data.

## 4.8 What we can reuse from CarterT27/scion

It is Apache-2.0: it can be copied, modified and used commercially, as long as the license and copyright notices are kept and modified files say what changed. hum also proposes Apache-2.0, precisely to make this easiest. Test data taken from it goes in `testdata/golden/`, with its license and NOTICE kept in the same directory. The code is Rust and is not used directly; the items below are language-agnostic or usable after rewriting in Go.

| What we take | Where it goes in hum | How we use it |
|---|---|---|
| Spec `SPEC.md` (about 1,800 lines, language-agnostic, with reference algorithms and test lists) | Design docs | Use it as the base draft: write ordering and consistency rules (its 5.3, 5.4), merge state machine (8.4), per-path decisions on whether content is readable and probe prevention (12.5, 12.6), purge flow (13), failure taxonomy (16). The data model follows hum's own (interval table, no stored directory objects), which differs from it |
| Its merge approach (SPEC 8.4, 18.4) | Section 7 drafts and merge | One change is identified by a fixed ID (ChangeId) that stays the same across revs and rebases; before merging, check "has this ID already merged on this line" (unique index), so retries never merge twice; when someone else merges first, back off and retry, re-checking permissions on every retry. Write it this way, plus hum's per-path merge strategies |
| Text three-way merge rules and 90 golden cases (`docs/contracts/line-diff3-v1.md`, `testdata/golden/diff/`) | Merge engine, v0.1 acceptance | Implement the same rules in Go (even how the diff algorithm breaks ties is fixed); the 90 inputs and expected outputs serve directly as acceptance cases; for more cases, run its Rust implementation and compare |
| Rules for exporting to git commits (`docs/git-gateway.md` section G4, design only, not implemented) | Section 12 git bridge | How one change becomes a deterministic git commit: no current time; commits carry an extra change-id line (in the commit header, not the message; whether each git platform accepts it must be tested); directory entries re-sorted by git rules; how to replace odd characters in author names; rules frozen once used; imported old commits keep their original commit IDs. Define the exporter this way so retries never fork |
| git test repos (`corpus/git/`: one synthetic edge-case repo + 2 real small repos, each with a license) | Sections 12 and 17 | The synthetic repo builds 15 kinds of edge cases: various permission bits, symlinks, empty commits, a merge with 4 parents, the executable bit toggled back and forth, submodule pointers, multiple root commits, merging unrelated histories. Use it directly to test "import then export is identical" |
| Test methods and test lists (SPEC section 19, `docs/testing.md`) | Section 17 | Write a separate simplified reference implementation to check answers against; invariant checks (e.g. "every stored piece of content matches its hash"); named fault injection; forced transaction failures; linearizability checks; count storage-layer calls and cap how many PG and object storage reads/writes one op may do, so no op degrades into something proportional to repo size |
| Load-test scripts (`scripts/benchmark-git.py`, `scripts/benchmark-scaling.py`) | Section 17 | Written in Python, driven through the CLI, compared side by side with git, recording CPU, memory and I/O counts, including scenarios with several concurrent CI jobs. Swap the calls for `hum` to measure it |
| Ops and security details (`docs/operations/backup-retention.md`, `docs/PLAN.md` 6.8–6.10) | Sections 13 and 16 | How to write backup retention; logs record path hashes instead of raw paths, so restricted directory names never leak through logs; how to alert when data does not reconcile |
| Its process itself (`docs/PLAN.md`, `.workflow/wave.js`) | How to organize agents to write hum | Write the spec first → produce three architecture options and have a review agent pick one → freeze every interface as compilable stubs → write in waves, one agent per package in parallel, each on its own files → have another agent review against the spec → accept against golden cases. Most of it was committed in one day this way. This weekend's "settle the API, schema, error codes and core Go interfaces on Saturday morning, then three people in parallel" is the same idea |

**Its measured performance** (its own load tests): a full checkout from a single client is about 5x slower than git (a 28,000-file repo, about 15 seconds vs. 3 seconds); with several concurrent CI jobs each fetching about a hundred files, on-demand checkout is 1.5–2.3x faster and commit-and-publish is 4–5x faster; with each fetching over a thousand files, git is faster again. So hum's strength is "many users each taking a small slice"; full checkouts have to rely on snapshot bundles.

> These assets save a good deal of work on the merge engine, export rules, test cases and load-test scripts; hum's own workload is counted separately, see sections 19 and 20.
