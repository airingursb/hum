# 20. Roadmap after v0.1 and adopter onboarding

> Note for the public edition: the original section 20.4 (effort estimates on the adopter's side) only related to the original internal context and is not in the public edition.

This section is written as two tracks whose people, timelines and code never mix:

- **The hum roadmap**: Airing's personal project, built on weekends in personal time. It only says what each version does and how to tell it is done, **with no person-days and no dates**.
- **Adopter onboarding phases**: using the fictional adopter from section 15.6 as an example, how many phases a team needs to move its repos onto hum, with each phase's preconditions and exit criteria. **The first and main target is knowledge-base repos** (section 2.7); code repos come later. Moving repos and writing adapters is the adopter's own job.

**Conclusion**: knowledge-base repos come first, so hum's roadmap moves up what they need. v0.2 fills in the foundation so daily multi-person use does not break, and at the same time adds directory confidentiality levels, the follower `hum follow` and the retention prune job. v0.3 adds secret scanning, purge, garbage collection, read audit and sending conflicts back. After that come snapshot bundles and build keys (v0.4), the review web UI (v0.5), git compatibility (v0.6), and release lines and CI integration (v0.7). On the adopter side: first ask about builds, get permissions and set levels (phase 0), then deploy and run in shadow run (phase 1); knowledge-base repos switch first (phase 2, no dependency on builds, needs hum v0.3); code repos switch one at a time (phase 3, depends on the build platform's answer). Each repo has a rollback window after cutover, and once everything has switched the original platform is frozen (phase 4). Content written by background programs is proposed to be handled in three kinds (section 15.11).

## 20.1 How the two tracks are split

| Track | Who does it | Where the code lives | Pace |
|---|---|---|---|
| hum itself | Airing and two peers | `github.com/airingursb/hum` (private, open source later) | No person-days, no dates; each version is finished before moving on |
| Adopter adapter | The adopter's team | The adopter's own repo | Scheduled by the adopter |
| Adopter migration | The adopter's team | The adopter's own hum deployment | Scheduled by the adopter; the adopter's data lives only in its own deployment |

The two tracks connect only through what hum exposes publicly: the HTTP API, event push (webhooks), MCP and the CLI. If an adopter needs a general capability in hum, it goes on hum's roadmap. hum holds no adopter-specific code, and adapters do not change hum's code. hum's repo, tests and dev environment **never contain any adopter's code or data**; tests use only synthetic data and public repos.

## 20.2 hum itself: what each version after v0.1 does

v0.1 is the version built this weekend (section 19): reads, drafts, merge, three-way merge and append-only, per-path permissions, active-change hints, access keys, idempotency, event push, the CLI, `hum mcp`, git import, deterministic export (including skipping paths with "keep only the latest few versions"), retention config and tables, the audit hash chain, and docker compose deployment. The rest comes later. Below is the order in which what v0.1 did not do goes into later versions.

**Three reasons for the order**

### Correctness first

When merge writes wrong data, it goes into history and is hard to fix later. So v0.2 first closes the gaps in the merge transaction, adds stacked drafts, backup and verification, so that hum is safe to use when it hosts its own code.

### Then the first adopter's priorities

The first target is knowledge-base repos (section 2.7), and the three things they need move up to v0.2: **directory confidentiality levels** (knowledge-base repos often hold meeting transcripts and group chat summaries and may need to be treated as restricted; the adopter needs this already for its shadow import); **the follower** (several of the adopter's services rely on scheduled pulls into local copies, which must be replaced on cutover day); **the retention prune job** (knowledge-base repos always have some program-generated copies that agents must read as files, such as a CLAUDE.md generated from config, proposed to use "keep only the latest 1 version"; once switched, their old versions need collecting and cannot pile up). Code repos switch later, so the review page, local git shell, snapshot bundles and release lines stay later.

### Scaling waits for metrics

Multiple instances, partitioning, a cache layer and on-demand checkout are done only when the signals in section 16 show up, not in advance. At v0.1's scale (a few hundred merges a day), one instance and one database are enough.

| Version | Theme | Main content |
|---|---|---|
| v0.1 | This weekend | Section 19 |
| v0.2 | Daily multi-person use without breakage, ready for knowledge-base repos | Merge gap fixes, stacked drafts, green line, session keys, backup; directory confidentiality levels, `hum follow`, retention prune |
| v0.3 | Ready for restricted content | Secret scanning, purge, garbage collection, read audit, sending conflicts back, complete events |
| v0.4 | Snapshot bundles and build keys | Snapshot bundles, read-only build keys |
| v0.5 | Web UI and review | Browsing, review page, review.yaml, approvals bound to revs, OIDC |
| v0.6 | git compatibility | Local git shell, read-only git clone, moving from other platforms, checkout by dependencies |
| v0.7 | Release lines and CI integration | Release lines, tags, pre-merge checks, auto-bisect, auto-revert |
| v0.8 | Syntax-tree merge | Append-style conflicts in Go and TS |
| v1.0 | API final, ready to go public | API v1 has no more breaking changes, soak-tested and load-tested |
| Driven by metrics | Done when the signal shows up, not scheduled in a version | Multi-instance scaling, on-demand checkout, cache layer, etc. |

```mermaid
flowchart LR
  v01["v0.1 this weekend"] --> v02["v0.2 daily multi-person use, ready for knowledge-base repos"]
  v02 --> v03["v0.3 ready for restricted content"]
  v03 --> v04["v0.4 snapshot bundles and build keys"]
  v04 --> v05["v0.5 web UI and review"]
  v05 --> v06["v0.6 git compatibility"]
  v06 --> v07["v0.7 release lines and CI integration"]
  v07 --> v08["v0.8 syntax-tree merge"]
  v08 --> v10["v1.0 API final, ready to go public"]
  v10 -.-> scale["Driven by metrics: multiple instances, on-demand checkout, cache layer"]
```

**v0.2 · Daily multi-person use without breakage, ready for knowledge-base repos**

| What | Details | Why this version | See |
|---|---|---|---|
| Two more checks in the merge transaction | In the same directory, no two file names may be equal after case folding (`Foo.ts` and `foo.ts`); the same name cannot be a file on one side and a directory on the other (`bar` and `bar/baz.ts`). Do Unicode case folding in the application, store it in a column, and put a unique index on "currently valid rows"; do not use PG's `lower()`, which only handles ASCII. If v0.1 already did this, this version only adds test cases | As written now it will certainly merge two files that overwrite each other (section 22 critical flaw 1), and they overwrite each other on checkout on macOS | Sections 6 and 7 |
| Complete stacked drafts | Stack on someone else's draft; fork from a rev of a draft; a child draft merges into its parent, and the parent then merges into mainline. Rules: a child draft's base is some rev of its parent; when the parent submits a new rev, the child gets a hint and does not follow automatically | Needed when several agents split one task; v0.1 only did the simplest stacking | Section 7 |
| Green line + attestations table | Add a "green line" `main-green` to the line pointers: the latest mainline version that passed checks, advanced automatically when a checks-passed event arrives. A new table `attestations` records verification evidence, bound to (draft, rev, base seq): which checks ran, on which base, a link to results. External CI writes it through the API. Whether agents start from the green line or mainline by default is open (section 23) | Separates "latest merge" from "verified version", so a red mainline does not drag others down; v0.5's "auto-pass only with evidence" needs this table | Sections 5, 6, 14 |
| Short-lived session keys | A party holding a long-lived service key (for example the adopter's adapter) issues short-lived keys for a session. The key binds the person, session, agent kind, model and external ticket reference; provenance fields come from the key, not trusted request headers; revoked when the session ends, max lifetime proposed at 12 hours. Allowed: create and edit only this session's drafts, upload content, request merge; not allowed: approve, change policy, purge | Needed when the adopter switches writers over in phase 2; needed for any deployment where "a platform issues keys for a swarm of agents" | Section 13 |
| Rate limits per key and per session | Separate counters for read, write and merge; over the limit, pause this session's writes and send an event to the key owner | One runaway agent can slow down the whole platform | Sections 13 and 16 |
| Chunked upload of large files | Up to 100 MB: streamed upload through the API; above 100 MB: sign a chunked upload URL valid for 5 minutes, upload directly to this draft's own staging area, and a background job reads it back to verify when done. Hash and compress while receiving, never the whole file in memory. 2 GB limit per file | v0.1 reads the whole thing into memory, so large files blow up the instance (critical flaw 7) | Section 9 |
| Direct commits by background programs | `POST /commit`: the server creates a temporary draft, auto-approves by rules and merges at once, in one request. Precondition: the key has write permission on these paths in policy, and the rules allow it to skip review | Most writes to knowledge-base repos come from background programs; without this it takes three steps | Section 7 |
| A third merge strategy and structural merge | Add "regenerate" to per-path merge strategies (lock files, generated code: regenerated by rule at merge); merge JSON files structurally (changes to different keys on both sides are both kept) | v0.1 has only three-way merge and append-only | Section 7 |
| Directory confidentiality levels | The policy file labels directories with levels, three by default (e.g. public / internal / restricted); the number and names are configurable. Content is stored under per-level prefixes, which can be separate buckets with separate encryption keys; the same content is stored once per level, with no dedup across levels. Snapshot bundles, local caches and derived data all carry levels and are filtered by the requester's permissions | Any deployment storing restricted content needs it; the first target, knowledge-base repos, may need to be treated as restricted, and the adopter needs this already for the phase 1 shadow import | Section 13 |
| Masking | When someone without read permission lists directories, views history or diffs, or receives events, names and content under restricted paths are masked; they only see "there are changes here you cannot see" | Blocking content but not names leaks information through file names | Section 13 |
| No client-visible dedup in restricted directories | When a client calls `POST /drafts/{id}/uploads:check` to ask which content is missing, restricted directories always answer "please upload". The server still dedups internally, it just does not tell the client. Uploads go into the draft staging area first; when changes are submitted, content is attached to paths, its level becomes known, and it is archived under that level's prefix | People at the same level but in different groups could use hashes to probe whether content exists in each other's directories (critical flaw 5); at upload time it is not yet known which directory the content will attach to | Sections 9 and 13 |
| Permissions judged by current rules | Reading historical versions is also judged by today's rules, not the rules at the time. When a directory's level goes up, a background job copies that directory's historical content into the new level's prefix | Critical flaw 7: if judged by historical rules, old versions stay readable after permissions tighten | Section 13 |
| Follower `hum follow` | `hum follow <prefix> <dir>` checks out by version at start, then pulls events by cursor and downloads only changed files; after a disconnect it resumes from the last cursor. The followed directory is read-only; to write, submit a draft | Old services that still read local files cannot all change at once; it is faster than a scheduled git pull and never edits a stale copy that then fails to push. Knowledge-base repos switch first, and on cutover day several of the adopter's scheduled-pull copies must be replaced, so it is in v0.2 | Sections 8 and 10 |
| Retention prune job | Per the `retention:` section of `.hum/merge.yaml`, prune old versions beyond range on paths with "keep only the latest few versions": delete interval rows, write `pruned_ranges`, delete content after the grace period; reads return 410 `VERSION_PRUNED`; listing old version directories and viewing history mark them "pruned"; `hum log` collapses pruned entries into one. Bases of open drafts, versions pointed to by the green line and tags, and repos in a rollback window are not pruned | Knowledge-base repos hold some copies that programs rewrite repeatedly, whose original lives elsewhere, and that agents must still read as files; v0.1 only records config without pruning, so old content keeps piling up; the first user switches knowledge-base repos first. Self-hosters will have similar content too | 6.13, 7.13, 8.6 |
| Backup, verification, restore drills | Every day, dump the change log (changes, files in changes, drafts, policies, approvals) to files in object storage; the interval table and derived data can be recomputed and are not dumped. Every day read back a random 1% of content to verify hashes, and all of it once a month; every week recompute each line's hash chain from the start. Restore drill script: rebuild a database from the logical dump, recompute tree hashes, and compare with exported git commits. Also, every day write one git bundle per repo (a single file holding a repo's whole git history) to object storage as a cold backup | hum hosts its own code from v0.1, so its data must not be lost; have backups before putting others' content in | Section 16 |

How to tell it is done:

- Both groups of cases for critical flaw 1: the later-submitted draft is rejected with a structured conflict.
- Three levels of stacked drafts: the child merges into the parent, the parent merges into mainline, and the result matches the hand-computed one; after forking from a rev, further changes to the original draft do not affect the fork.
- A mainline version that fails checks does not advance the green line; after a draft submits a new rev, attestations on the old rev no longer count.
- After a session key expires or is revoked, the next request is rejected; forging provenance in request headers does not change the recorded provenance.
- When uploading a 2 GB file, `humd`'s peak memory does not grow with file size.
- Property tests for merge (randomly generate base / cur / mine, assert no change is lost and conflicts never silently overwrite) go into CI.
- On an empty machine, the restore drill script rebuilds from backup, and tree hashes and exported commits all match.
- Two keys at the same level in different groups: after A uploads restricted content, B asking about the same hash gets "please upload"; people without permission cannot see names of restricted paths when listing directories or viewing history.
- After the follower is disconnected for 10 minutes and reconnects, it pulls only the missing files, and the directory tree hash matches mainline.
- The data generation script writes a batch of paths with "keep only the latest few versions": after the prune job runs, each path keeps only the configured number of versions; reading an earlier version returns 410 `VERSION_PRUNED` with the earliest version still present; the base version of an open draft is still readable; `hum audit verify` still passes; commit ids exported to git are exactly the same before and after pruning.

**v0.3 · Ready for restricted content: scanning, deletion, read audit, sending conflicts back**

| What | Details | Why this version | See |
|---|---|---|---|
| Secret scanning | Text content is scanned synchronously on upload: common token formats, private key headers, high-entropy strings, custom rules. Hits are marked "suspected secret": they can stay in the draft for the agent to keep editing, but cannot merge into any line; an admin releases them after confirming a false positive. New content produced by auto-merge at merge time is rescanned. Old history is also scanned on import, producing a report only | Once a secret is committed to git it is very hard to truly delete; auto-merged content was never seen by anyone (critical flaw 2) | Section 13 |
| Purge | Started by an admin with a stated reason (kept for audit); find every change, draft and snapshot bundle that references this content; delete the objects in object storage and stamp a deletion time in the content table; the change log itself is not changed (the hash chain stays intact), and reads return a "purged" placeholder; related snapshot bundles and derived data are rebuilt, and an event is broadcast so every instance and client invalidates its cache | Mistakenly committed secrets and personal data must be erasable without breaking tamper evidence | Section 13 |
| Garbage collection | Content not attached to any path and content of expired drafts is marked by the collection job and deleted after a grace period (proposed 7 days); anything referenced by any valid change, draft or snapshot bundle is not deleted | Without collection, staging areas and expired drafts keep taking storage | Section 16 |
| Read audit | Writes and admin ops go into PG and are kept long-term; read details (who, which session, which version, which paths) go to object storage as one compressed JSONL file per hour, kept 180 days (adjustable); read summaries go into PG hourly, kept 2 years. Alerts: one identity reads more restricted files in an hour than 3 times its count for the same hour over the past 14 days, or reads a restricted top-level directory it has never touched | Read volume is large; putting all details into PG would be tens of millions of rows a day; bulk reads of restricted content must be detectable | Section 13 |
| Sending conflicts back to the agent | When some file cannot merge at merge time: the draft goes into "conflicted" and a `draft.conflict` event is sent with the conflict list. `hum sync` moves the draft's base to the latest mainline: what can auto-merge is merged, text files that cannot are written with conflict markers, binaries keep both sides, and after the agent fixes them it runs `hum submit` again | Subscribers (for example the adopter's adapter) rely on this event to send conflicts back to the original session | Sections 7 and 15 |
| Complete events | Besides merges, add events for draft conflicts, check results, policy changes and purges; subscribers catch up by cursor without loss | v0.1 only pushes merges | Section 15 |

How to tell it is done:

- Four security tests pass: guess a hash to get content; change a path to bypass permissions; read a restricted directory with a key lacking restricted read permission; bypass secret scanning.
- After purge: reading history returns the placeholder, the `hum audit verify` hash chain is intact, and snapshot bundles no longer contain the content.
- When two drafts auto-merge into content containing a secret, the merge is rejected.
- Orphan content is deleted after the grace period, and no referenced content is lost.
- Create a conflict on purpose: the subscriber receives `draft.conflict`, and after `hum sync` conflict markers appear in the right files and lines.

**v0.4 · Snapshot bundles, build keys** (the follower, sending conflicts back and complete events are already in v0.2 and v0.3)

| What | Details | Why this version | See |
|---|---|---|---|
| Snapshot bundles | All files under a prefix at a version are packed as `tar.zst` into object storage; a sandbox downloads the nearest bundle, then uses `GET /diff` to apply later changes. When to pack: the prefix has changes and more than 10 minutes have passed since the last pack, or no recent enough bundle exists at request time. Packing filters by the requester's permissions, and bundle names carry the level. Snapshot bundles are derived data; if lost they can be rebuilt | Sandboxes installing dependencies, building and testing need a whole directory at once; fetching files one by one is too slow | Section 8 |
| Read-only build keys | Can only read snapshot bundles of a given prefix at a given version (or a draft rev), valid for one build. CI exchanges its own long-lived key for one, or hum signs one and passes it along when it triggers CI | Needed for builds and pre-merge checks to fetch code from hum; cloud sandboxes need no long-lived keys either | Sections 13 and 14 |

How to tell it is done:

- A directory assembled from a snapshot bundle + diff has the same tree hash as reading directly at that version.
- A build key reading another prefix or another version is rejected; after expiry it is rejected.

**v0.5 · Web UI and review**

| What | Details | Why this version | See |
|---|---|---|---|
| Web UI: browsing | Directories, files, reading by version, history, blame (which change last touched each line); history and blame show the session id and external ticket reference attached to each change (these two are the change's intent) | v0.1 has no web UI; people can only look through the CLI | Section 11 |
| Web UI: review page | Diffs per draft and per rev (by file, by line); line-level comments; approvers assigned per directory; shows attestations and "these files were auto-approved by rules"; a merge button | We do not borrow another platform's merge requests, so review has to be built here; the adopter switching code repos (phase 3) depends on it | Section 14 |
| Review rules file | `.hum/review.yaml`: approvers per directory, `human_only` (only people's approvals count), whether doc-only / comment-only changes can pass automatically, whether this directory allows auto-merge at merge time, "auto-pass only with attestations" | The decision must live in hum, not in the UI | Section 14 |
| Recognizing comment-only changes | Use tree-sitter (a general syntax parsing library) to parse before and after into syntax trees, drop comment nodes and compare; only if equal is it a comment-only change; if parsing fails, treat it as a logic change. Directive comments always count as logic changes: `//go:`, `// +build`, `@ts-`, `eslint-`, `nolint`, sqlc's `-- name:`, and various codegen markers; large blocks of natural-language instructions in comments do not pass automatically either; high-risk directories turn this rule off by default | Critical flaw 6: `//go:generate` and `@ts-ignore` change behavior, and comments can hide prompt injection | Section 14 |
| Approvals bound to revs | An approval records (draft, rev, approver, verdict, content hashes of the files at approval time, time). For files a new rev does not touch, earlier approvals stay valid; for touched ones they are voided and need approving again. Agents can be approvers too, but `human_only` accepts only people | Prevents quietly changing things after approval | Section 14 |
| Auto-merge goes back to review | For `human_only` and high-risk directories, if any auto-merge happens at merge time (the merged content is not what was seen at approval), it goes back to review; for directories with pre-merge checks, checks rerun on the merge result | Critical flaw 2: newly auto-merged content was reviewed by nobody | Sections 7 and 14 |
| OIDC single sign-on | People log in to the web UI with any standard OIDC provider (OIDC: a general single sign-on protocol); access keys are still used by agents and programs; people can issue keys for themselves in the web UI | Login for people is only needed once there is a web UI | Section 13 |
| Rename detection | Derived data: compute from the change log which "delete + add" pairs are really renames, and join history and blame across renames; the algorithm can change and can be fully recomputed | Needed when browsing history | Section 6 |

How to tell it is done:

- A draft that only adds one `//go:generate` line is not auto-approved.
- After approval, submitting a new rev voids approvals on touched approved files and keeps the untouched ones.
- When a draft in a `human_only` directory auto-merges at merge time, it goes back to review.
- An agent key trying to approve under a `human_only` rule is rejected.
- Log in end to end with a public OIDC provider, and complete "view diff → line comment → approve → merge" in the web UI.

**v0.6 · git compatibility**

| What | Details | Why this version | See |
|---|---|---|---|
| Local git shell | `hum checkout` creates a local-only `.git` in the workspace whose HEAD is the deterministic export of the base version, connected to no remote. `git rev-parse`, `git diff`, `vitest --changed` and IDE change markers all work. People used to git commit as usual inside the shell, and `hum submit` submits the cumulative changes of local commits as one draft | Many tools and scripts expect `.git`; without it, all of them would need changing after moving to hum | Sections 10 and 12 |
| Read-only git clone | Others can `git clone` a repo on hum directly (fetch protocol) and get the same commit ids as the deterministic export. Proposal: reads only, all writes go through drafts; whether to support push is open | In v0.1 you must export to GitHub first and then clone | Section 12 |
| Moving from other platforms | `hum import-git <scope>` becomes a purely local operation; `hum import-mr <link>` turns an unmerged merge request on another platform into a draft (used at cutover); old commit ids map to hum versions through `/resolve`, and the mapping table is kept forever | Needed to migrate any repo | Section 12 |
| Checkout by dependencies | Each top-level directory has a `.hum/workspace.yaml` listing common checkout combinations (which dependency directories this directory needs to build); later inferred from pnpm workspace and `go.mod` automatically | With on-demand checkout you do not know which dependencies to bring for it to build | Section 10 |
| Client completeness | Local cache stored by sha256, default limit 10 GB, least recently used evicted first; paths normalized to Unicode NFC, rejecting `..`, control characters and overlong paths; honor `.gitignore` plus `.humignore`; on machines where many people share one system account, the cache directory can point to a personal directory | v0.1's client only covers reads and writes; working locally for a long time needs these | Section 10 |

How to tell it is done:

- In the local git shell, `git diff` output matches `hum diff`; two local commits are submitted as one draft.
- Commit ids from `git clone` are exactly the same as the deterministic export.
- Using a public TS multi-package repo as the example: after checking out a subproject per `workspace.yaml`, dependencies install and it builds.
- Turn an unmerged merge request on a public repo into a draft; its content matches the original merge request's diff.

**v0.7 · Release lines and CI integration**

| What | Details | Why this version | See |
|---|---|---|---|
| Release lines | `release/<name>` branches off some mainline version and stores only changes after the branch point. Reading a file: check the release line first, and if absent, the parent line's state at the branch point, which is two indexed point lookups; listing a directory merges two result sets. Hotfixes use cherry-pick: merge a mainline change into the release line as a new change | Only needed when old versions are maintained long-term; v0.1 has only mainline | Sections 6 and 14 |
| Tags | Record (tag name, line, seq); export to git creates a same-named tag | Packaging and builds rely on tags | Section 14 |
| Pre-merge checks | Send an event when a draft requests merge; external CI uses a read-only build key to fetch this rev's snapshot bundle, runs, and writes results into the attestations table; checks required by review.yaml must pass before merge | Only possible once there are build keys (v0.4) and the attestations table (v0.2) | Section 14 |
| Post-merge checks and auto-bisect | Post-merge check results are recorded as (line, seq, pipeline, status, link). If a pipeline fails at mainline version N and last succeeded at version M: run at the midpoint only among changes between M and N that touch paths this pipeline cares about, and find the first failing change | With more agents, a red mainline must be traced to its cause automatically | Section 14 |
| Auto-revert | Configured per directory: automatically create a revert draft and merge it (on by default only for agent changes), or just notify the author and the original session to fix it | Same as above | Section 14 |

How to tell it is done:

- Reading a file on a release line that was not changed after branching equals the parent line's content at the branch point; the exported release branch after cherry-pick has matching git tree hashes.
- Plant a bad change among a dozen or so changes; auto-bisect finds it; after the revert draft merges, checks pass again.
- A draft whose pre-merge checks failed cannot merge; after checks pass, submitting a new rev requires running them again.

**v0.8 · Syntax-tree merge**

What: merge Go and TS "each side appends a section" conflicts by syntax tree: imports, standalone functions, export lists, route tables, unit tests. When two drafts each add a function at the end of the same file, a line merge conflicts while a syntax-tree merge keeps both. Cross-file semantic conflicts (one side changes a function signature, the other calls it with the old one) cannot be solved by the merge algorithm; they rely on the green line and "run pre-merge checks on the merge result". Symbol indexing is not done in hum; it is left to an external code index service.

How to tell it is done: a set of "each side adds an import / function / route" cases all conflict with line merge and all pass with syntax-tree merge; when changes land in the same function, a conflict is still reported, never silently merged.

**v1.0 · API final, ready to go public**

What: write API v1 as a spec, after which it only grows and never changes; write deployment and operations manuals for outsiders; fault soak tests and load tests.

How to tell it is done:

- Fault soak: merge continuously for 12 hours, randomly killing processes ten or so times along the way; not one merge that returned success is lost, and seqs are contiguous.
- Load test: simulate 1,000 agent sessions doing 10 merges and 500 file reads per second for 1 hour; file read p99 under 300 ms and merge p99 under 3 seconds (these two are initial values from the technical design, see section 16).
- Access count gate: how many times one merge and one read by path may touch PG and object storage, asserted in CI, so no operation degrades into something proportional to repo size.
- Someone who was not involved follows the deployment docs, brings it up on an empty machine, and runs the acceptance script end to end.
- For when and how to go public see section 18; before going public, go through the checklist in 18.6.

**Driven by metrics (not scheduled in a version)**

| When (signal) | What |
|---|---|
| Peak file reads exceed 2,000 per second, or object storage read costs climb noticeably | Add a regional cache layer that answers the same API, invisible to consumers |
| The interval table `path_versions` exceeds 500 million rows | Hash partition by `path_id` |
| Merge retry rate stays above 30% for a long time | Batched merge: merge several non-conflicting drafts at the same moment in one transaction, each draft still its own change; only after that consider a single-writer queue (which needs leader election with multiple instances) |
| A workspace exceeds 200,000 files and checkout and change scanning get noticeably slow | A resident process watching file changes (FSEvents on macOS); later a virtual folder with on-demand checkout: mount the repo as a folder and download a file only when it is opened. This part is local-heavy and can be written separately in Rust, talking to the server only through the HTTP API |
| hum's database exceeds 200 GB, or its writes slow down other services on the same database | At the deployment level: move to a dedicated PG instance. hum creates no cross-database foreign keys and makes no cross-schema queries, so moving only changes the connection string |
| One API server instance cannot keep up | Multiple instances: the API layer is stateless and scales horizontally; merge relies on compare-and-swap on the mainline row, which is already correct with multiple instances; background jobs use PG advisory locks + a lease table to pick one instance to run |
| A user's Go code imports across paths on hum | A few read-only endpoints of a Go module proxy (zip per version). Whether an adopter has such imports is checked in phase 0 (20.3) |
| File-level active-change hints are not enough | Line-level hints: compute a diff on every change submitted and tell you which lines others changed |

## 20.3 Adopter onboarding phases

When an adopter moves its repos onto hum, **the first and main target is knowledge-base repos** (reasons in section 2.7). It goes in phases 0 to 4:

- The original git hosting platform (the "original platform" below) is used for only three things during migration: importing old history; shadow run (the original platform is still the source, hum follows by importing and only reconciles, section 12.3); and pushing changes back during each repo's rollback window after cutover. After that it is frozen as a read-only archive, no longer written to and not used as a mirror.
- The biggest unknown is builds: if the adopter's build platform only fetches code from the original platform, whether it can fetch from hum instead must be asked in the first week.
- Knowledge-base repos do not go through builds, so they switch first without waiting for the build platform's answer. They are often most of the adopter's commit volume; once they switch, most of the problems with write conflicts, clones and scheduled-pull copies go away.
- Content written by background programs in knowledge-base repos is proposed to be handled in three kinds (section 15.11): kind 1, copies whose original lives elsewhere move into the adopter's own database, and only those agents must read as files go in hum with "keep only the latest 1 version"; kind 2, summaries, timelines and notes are knowledge agents need to read, so they stay in hum with full history and "append-only" merge; kind 3, registry records go into the adopter's own database, and materials that are themselves docs go in hum.

```mermaid
flowchart TB
  p0["Phase 0: ask about builds, get permissions, set levels<br>start work that does not depend on hum in parallel"]
  p1["Phase 1: adapter + deployment + shadow run<br>needs hum v0.3"]
  p2["Phase 2: knowledge-base repos switch first (main target)<br>no dependency on builds; needs hum v0.3"]
  q{"Can the build platform fetch code from another source?"}
  p3a["Phase 3: code repos switch one at a time<br>build platform fetches directly from hum"]
  p3b["Phase 3: code repos switch one at a time<br>pipeline adds a 'fetch code from hum' step"]
  p4["Phase 4: freeze the original platform, scale by metrics<br>every repo is past its rollback window"]
  p0 --> p1 --> p2 --> q
  q -- "yes" --> p3a --> p4
  q -- "no" --> p3b --> p4
```

**Which hum version each phase needs**

| Adopter phase | Which hum capabilities it needs | Minimum version |
|---|---|---|
| Phase 0 | None required; an import prototype can use whatever version exists, on the adopter's own resources | v0.1 |
| Phase 1 | Import, deterministic export (v0.1); directory confidentiality levels, masking, backup and verification (v0.2); read audit, secret scanning (report on import) (v0.3) | v0.3 |
| Phase 2 | Short-lived session keys, direct commits from background programs, rate limits, the follower, the retention prune job (for copies that must be files) (v0.2); purge, garbage collection, sending conflicts back, complete events (v0.3). Cloud sandboxes fetching whole directories first pack from a followed directory, and switch once v0.4's snapshot bundles arrive | v0.3 |
| Phase 3 | Review page, review.yaml (v0.5); local git shell, import-mr, checkout by dependencies (v0.6); release lines, tags, pre- and post-merge checks (v0.7) | v0.7 |
| Phase 4 | Requests driven by metrics | — |

> When hum's version is not ready, the adopter's phase waits; nobody writes a separate copy of hum features in the adopter's repos. The adopter's deployment is pinned to a version number and upgrades at its own pace.

**What each phase does, its preconditions, and how to tell it is done**

**Phase 0 · Ask about builds, get permissions, set levels**

- Preconditions: none.
- What:
  1. In week 1, ask a few things: whether the build platform and pipelines "can fetch code from a source other than the original platform"; once code leaves the original platform, whether and how to hook up the scans attached to it (security, open-source compliance); check whether the adopter's Go services import each other by original platform paths.
  2. Decide the adopter's owner and staffing; decide which repo the adapter lives in and its service name; decide whether this hum deployment's PG goes in a shared database or a dedicated instance.
  3. Get the original platform to grant an app credential full read on every repo to move (for import and shadow run), and exempt it from per-IP read limits too.
  4. Write two design docs: the adapter (identity-for-key exchange, session key issuance, confidentiality level mapping, event subscriptions) and the machine data boundary (split into three kinds: which paths belong to which kind; how to build the database tables for kinds 1 and 3; which kind-1 items agents must read as files and stay in hum with "keep only the latest 1 version"; section 15.11); at the same time decide what level the knowledge-base repos are managed at.
  5. Start in parallel, without depending on hum: move kind-1 and kind-3 machine data of the knowledge-base repos into the adopter's own database; shut down the direct-push path into the knowledge-base repos so background writes all go through one write service and app identity (so switching to hum later only changes one place); clean up branches untouched for a long time.
  6. Inventory git calls in each repo's scripts (for example writing commit ids at release); check whether each repo actually has LFS objects.
- How to tell it is done: builds and scans have answers (either yes or no counts); where PG lives is decided; original platform read permission is granted; the adapter design doc is final; the three-kind split of machine data is decided and moving kinds 1 and 3 has started; the knowledge-base repos' confidentiality level is decided.

**Phase 1 · Adapter + deployment + shadow run**

- Preconditions: hum ≥ v0.3; phase 0's PG and original platform read permission are in place.
- What:
  1. Deploy the adopter's hum instance: PG as decided in phase 0; S3-compatible object storage; metrics converted through OpenTelemetry into the adopter's own metrics format, with alerts going to the adopter's own alerting platform; accessible only on the adopter's internal network.
  2. Adapter: exchange the adopter's login tickets for hum access keys; issue hum short-lived session keys for sessions (the CLI exchanges the person's own login ticket plus a session id; the adapter checks in the session registry that the session belongs to that person and gets the account type; for sessions started on someone's behalf by bots or team devices, the starter signs for the person asking, following the "per-turn key" in section 15.7); map the adopter's machine keys to hum long-lived service keys; map the adopter's confidentiality levels to hum directory confidentiality levels; subscribe to hum events and turn them into the adopter's own notifications; the adopter's CLI forwards to `hum` and fills in login and provenance fields for it.
  3. Import the full history of every repo to move, knowledge-base repos first, mapping authors to the adopter's accounts, and keep the commit id mapping table forever. Knowledge-base repos are archived at the level decided in phase 0 on import; imported old history lines are not pruned by default (6.13).
  4. Shadow run: the original platform is still the source; hum follows by importing (push event callbacks, or polling the default branch head every 1 to 2 minutes) and compares tree hashes commit by commit.
  5. Agents start using the read API to fetch files on demand (read-only), no longer cloning whole repos.
  6. Complete the pre-launch security checklist item by item and keep records: people use single sign-on, background jobs use app identities; directory-level permissions and confidentiality levels, with restricted directories by default only for listed people and apps; reads and writes audited and exportable; storage encrypted with daily backups; writes scanned for secrets, with purge available. Have a security review of any new write entry point before launch.
  7. On-call: at least 2 people rotating, with a runbook covering handling and rollback steps for every failure in section 16.
- How to tell it is done: shadow run has zero differences for 14 consecutive days (initial value); this deployment's backup restore drill passes; every item on the security checklist has a record.

**Phase 2 · Knowledge-base repos switch first**

- Preconditions: hum ≥ v0.3; phase 1 exit criteria met; kind-1 and kind-3 machine data already moved into the adopter's database (otherwise it gets carried into hum as is; for anything not yet moved, at least configure "keep only the latest 1 version" on those paths).
- What:
  1. Switch writers over (the table and order in section 15.11). First the bot main programs and scheduled scripts that push directly: kind 2 (summaries, timelines, notes) switches to calling `POST /commit` with a service key, with the paths configured "append-only" in `.hum/merge.yaml`; kind 1 is already in the database, and only the few items that must be files go through `POST /commit` with "keep only the latest 1 version". Then the background write queue: material registry records are already in the database, and the rest goes through hum: filing, design registration and review write-backs switch to service-to-service `POST /commit` calls, the write queue's write id becomes the Idempotency-Key, the base commit is replaced by the matching hum version, and each file carries its base content hash. The backend for sessions fetching and handing back files switches to hum with the commands unchanged (hum also records each content's git sha1, so the manifest format is unchanged; on push, the base sha1 maps to the base content and the commit id maps to the Idempotency-Key). Cloud sandboxes submit drafts directly (the base is the version at pack time), and failed merges go back to the original session. Each service's local copy switches to `hum follow` or direct reads.
  2. Conflicts go back to agents: the adapter receives `draft.conflict` and looks at the draft's source session; if the session is still alive, it posts a message continuing the original session telling it to `hum sync`, finish, and resubmit; if the session has ended, it creates a fix-conflict ticket in the adopter's task system assigned to the draft author.
  3. Cutover: before cutover, shadow run has zero differences for 14 consecutive days; announce it 1 day in advance; in the cutover window, last sync → hum becomes the source → turn on the writer switches → freeze the knowledge-base repos read-only on the original platform.
  4. Watch through one rollback window: conflict rate, error rate, write latency.
- How to tell it is done: 2 consecutive weeks with zero lost writes and zero differences; conflicts are handled automatically or sent back to agents and no longer pile up; old versions on paths with retention configured are pruned per config; no rollback in the rollback window.

**Phase 3 · Code repos switch one at a time**

- Preconditions: the build platform has answered; hum ≥ v0.7; phase 2 exit criteria met.
- What:
  1. Builds fetching code: if the build platform can take another source, fetch directly from hum; if not, add a step to the pipeline "use a read-only build key to download the snapshot bundle for this version and prefix from hum", then build and release as usual. Pre-merge checks work the same way, fetching the draft's rev.
  2. Review: people review on hum's review page; the adopter's AI code review program switches to reading draft diffs and writing approvals and attestations through the API.
  3. Roll out the local git shell to everyone; fix the git calls in scripts found by the phase 0 inventory one by one.
  4. Submodules under the main repo are folded into the same namespace as ordinary directories; release programs no longer commit "bump submodule", and only tag and trigger releases.
  5. Go module imports: if phase 0 found any, either wait for hum's Go module proxy or vendor the dependencies into the repo.
  6. Switch the remaining consumers: sandboxes switch to snapshot bundles + read by path; knowledge distillation merges switch to submitting drafts; code indexing switches to subscribing to merge events for incremental updates; change logs on web pages switch to calling hum's history API.
  7. Order: switch one small repo first and walk the whole "hum → pipeline → release" path end to end; then switch the rest one by one; the main repo last. Every repo goes through: 14 days of shadow run with zero differences → cutover window → watch through the rollback window → freeze. For unmerged merge requests on the original platform, merge what can be merged before cutover and turn the rest into drafts with `hum import-mr`.
- How to tell it is done: every repo has switched with no rollback in its rollback window, and builds and releases are unaffected.

**Phase 4 · Freeze the original platform, scale by metrics**

- Preconditions: all repos have switched.
- What:
  1. Once each repo is past its rollback window, the old repo on the original platform is frozen as a read-only archive: old links still open, and hum's `/resolve` maps old commit ids to hum versions.
  2. Cold backup: one git bundle per repo per day into object storage; a restore drill once a month. Without the original platform as a fallback, drills go from "should" to "must".
  3. Raise scaling requests to hum based on the signals in section 16 and at the end of 20.2.
- How to tell it is done: every repo is past its rollback window; everything on the original platform is read-only; restore drills run monthly.

**Rollback window**

No mirror. Rollback is only available in a window after each repo's cutover (initial value 14 days):

```mermaid
flowchart TB
  r1["Problem found, decide to roll back"]
  r2["Freeze this repo's lines on hum<br>no more merges accepted"]
  r3["Export changes merged since cutover as git commits in one go and push them back to the original platform<br>push permission on the original platform is needed only now; push back only to the original repo at the same level"]
  r4["Unfreeze the original platform, switch writer switches back to the original platform"]
  r5["In-progress drafts stay in hum, exported as patches to their authors<br>not moved into the original platform"]
  r1 --> r2 --> r3 --> r4 --> r5
```

Past the window, recovery relies only on hum's own backups, so during each repo's watch period keep a close eye on three things: conflict rate, build success rate and error rate. Why no mirror: a continuous mirror has to keep writing back to the original platform, deal with export lag and non-atomic cross-repo export, and a mirror would also carry restricted directories and purged content out (section 22).

## 20.5 What the adopter does in the first few weeks

| When | What | Waits for hum? |
|---|---|---|
| Week 1 | Decide the owner; ask whether the build platform can fetch code from another source; find out how scans hook up after leaving the original platform; check how many places Go services import each other by path, and actual LFS usage per repo; get the original platform to grant an app credential full read; decide where the adapter lives, its service name, and where PG lives | No |
| Weeks 1 to 3 | Write the adapter design doc (identity-for-key exchange, how session keys are issued, how confidentiality levels map, which events to subscribe to and what notifications to send) and the machine data boundary design doc (three kinds, section 15.11); decide what level the knowledge-base repos are managed at; write the plan for this deployment (services, PG, object storage, monitoring and alerts, on-call); check the capabilities the adapter needs against hum's API definition, and raise anything missing for hum's roadmap | No, only reads hum's API definition |
| Weeks 2 to 4 | Move kind-1 and kind-3 machine data of the knowledge-base repos into the adopter's own database; shut down the direct-push path into the knowledge-base repos and route it through the unified write service; clean up branches untouched for a long time; inventory git calls in each repo's scripts | No, all within existing systems |
| From week 4 | On its own resources, bring up a hum test deployment accessible to only a few people; import the knowledge-base repos' history with whatever hum version exists, verifying import speed, memory, and per-commit tree hash checks; use hum's data generation script at the scale of its own knowledge-base repos to run acceptance items 19 and 20 (scale passed only as a parameter); connect no writers and do not open it to others | Needs hum v0.1; importing code repos waits for original platform read permission |
