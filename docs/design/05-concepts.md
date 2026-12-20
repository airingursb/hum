# 5. Core concepts and namespace

## 5.1 Terms

Every later section uses these terms. Each gets one plain sentence and the closest thing in git. The "How it differs" column is where git habits most often mislead.

| Term | Meaning | Closest in git | How it differs |
|---|---|---|---|
| Tree (unified namespace) | All repos in one hum deployment hang off one directory tree; paths start at `/` | No direct match; like merging several repos into one monorepo | A cross-repo change can merge in one go; no submodules |
| Repo / mount | A top-level directory `/<name>/` in the tree, registered in the `repos` table. It maps to a git repo that can be imported and exported on its own, e.g. `/hum/` ↔ `github.com/airingursb/hum`. Import, export and shadow runs work per repo. Every written path must fall under some registered repo, or the server returns `INVALID_PATH` (see D2 in docs/DECISIONS.md) | A git repo; like a submodule when nested in another repo | A repo is just a part of the tree, not a separate copy. Later, mounts can nest (an old submodule becomes a nested mount); v0.1 allows only one top level |
| Path | An absolute path in the tree, e.g. `/kb/projects/<project>/owners.json`. Every path (directories included) gets an ID in the database | A file path in the working tree | Two file names that differ only in case cannot coexist; the same path cannot be both a file and a directory (checked at merge) |
| Content object (blob) | The content of one file, addressed by sha256; identical content is stored once. The git blob sha1 is stored too, so git export needs no re-read of the content | Blob object | Read only by "path + version", never by hash alone, or directory permissions could be bypassed |
| Line (ref) | A sequence of versions that only grows forward. A line has no merge commits, just one change after another | Branch | Only a few, not created casually: mainline, release lines, legacy lines, the green line |
| Mainline `main` | The line everyone merges into; one per deployment | Default branch `main` | All repos share one mainline and one seq sequence (5.2) |
| Release line `release/<name>` | A line cut from some mainline version, for releases (later) | Release branch | Hotfixes use cherry-pick: a mainline change merges into the release line as a new change |
| Legacy line `legacy/<repo>` | On import, a git repo's old history goes into this read-only line, with every original commit hash unchanged | Git history before import | Read-only. Mainline starts at the import point; history and blame cross the import point automatically |
| Green line | The latest mainline version that passed checks (later). Agents start from it by default, so someone else breaking mainline does not drag you down (whether it is the default: open) | None; some teams hand-tag a "last CI pass" | A background job moves it forward; no one maintains it by hand |
| Change (changeset) | One atomic change: which files changed, content hashes before and after, who made it, for which ticket. Numbered contiguously within each line | Commit | Only one "previous", no merge commits; stores no directory tree; carries a chained hash (see end of this section) |
| Version number (seq) | The contiguous number within a line, written `main@123456`, always increasing | 40-character commit hash | Order is obvious at a glance; git commit hashes are computed only on export |
| Draft | A "change in progress" on the server: based on some version of some line, its content is a set of "path → new content". You declare which paths you will change when you open it. It expires; no need to delete it when done | Local branch + merge request | Lives on the server, visible to others; no push needed; stacking on other drafts and folding a child into a parent are server operations |
| Revision | Each submission of changes to a draft creates a revision: r1, r2… Review looks at diffs per revision; approvals and attestations bind to a revision | Each pushed version in a merge request (Gerrit calls it a patchset) | Old approvals on touched files are void; untouched ones stay |
| Base | Which mainline version the draft started from. When submitting changes, each file also carries "the content hash I saw before editing" (the base hash) | Branch point, merge-base | A base hash mismatch is rejected (`BASE_MISMATCH`), so unseen content is never overwritten |
| Merge (merge / submit) | Turn a draft into a new change on mainline: outside the transaction, decide conflicts and merge per file; inside the transaction, do one CAS on the mainline row (compare-and-swap: write only if no one took the number first) | Merge into main, or push to main | No global lock; if beaten, re-read the latest and retry; conflicts go back to the session that wrote them |
| Conflict object | Structured data returned when a merge fails: which file, which lines, the original (`base`), what mainline changed it to (`target`), what the draft changed it to (`draft`), the next command (for the three-side naming see D9 in docs/DECISIONS.md) | `<<<<<<<` conflict markers in the file | Meant for programs; the agent follows it, then calls the "resolve this way" endpoint |
| Merge strategy | Configured per path: three-way merge (default), append-only (e.g. CHANGELOG.md); later regenerate, structured merge, AST merge | Merge drivers in `.gitattributes` | Configured in the repo and applied by the server at merge; no per-machine setup |
| Retention / keep only the last few versions | Configured per path: how long to keep a file's old versions. Default keeps everything. For paths set to "keep only the last few" (last N versions, or last N days), a background job reclaims older content and keeps only a record that "K changes happened here". Reading a pruned version returns 410 `VERSION_PRUNED`. Meant for state files that background programs rewrite over and over (section 6.13) | None; slimming git means rewriting history (e.g. `git filter-repo`), and every clone must be redone | History is not rewritten: the change records and their hash chain remain, only old content is gone. These paths are not exported to git by default |
| Active-change hints | When you open a draft, tells you "other drafts are also changing these files". Hints only, never blocks; hints expire | None; you collide only at merge | Possible only because the server knows all work in progress |
| Idempotency-Key | A string in the `Idempotency-Key` header of a write request. A request is identified by (person, method, route, key); replaying the same body takes effect once, a different body returns 422 `IDEM_KEY_REUSED`; records are kept 14 days (see D1 and D21 in docs/DECISIONS.md) | None | Agent timeout retries do not create duplicate changes |
| Access key | A key with path scope, allowed ops, whether it can merge on its own, and an expiry; like a role card. There are also long-lived service keys and short-lived session keys | Personal access tokens and deploy keys on hosting platforms | Granted per path, not per repo; provenance (person, session, model) comes from the key |
| Audit log | One entry per write op; each entry carries the previous entry's hash, forming a chain | Local reflog, hosting platform audit log | Tampering with an entry in the middle is detectable (`hum audit verify`) |
| Attestation | The result of one check, bound to (draft, revision, base version) (later) | CI status on a commit | Bound to revision and base; no longer counts once the base changes or files change |
| Workspace | The files checked out locally + metadata recording the base version and content hashes. Dependencies are checked out together per `.hum/workspace.yaml` (later) | Working tree | Just a cache; if lost, fetch again from the server |
| Local git shell | A local-only `.git` in the workspace; HEAD is a deterministic export of the base version, connected to no remote (later) | `.git` directory | Exists only so tools that expect `.git` work; not the source of truth |

**Version syntax**: every API that takes a version accepts the forms below. When reading a moving name like `main`, the response header `X-Hum-Seq` carries the seq actually read; continue with `main@<that seq>` so one task sees one version.

| Syntax | Meaning |
|---|---|
| `main` | Mainline latest |
| `main@123456` | Mainline version 123456; the result never changes, safe to cache |
| `release/2026-12@17` | Version 17 of release line 2026-12 (later; v0.1 returns `INVALID_ARGUMENT`) |
| `legacy/<repo>`, `legacy/<repo>@N` | Latest, or version N, of a repo's legacy line |
| `draft/d_01JF…`, `draft/d_01JF…@r3` | A draft's latest revision, or its revision 3 |
| `git:<commit hash>` | Maps a git commit hash to a hum change via the mapping table |
| Green line syntax | Open (an earlier draft wrote `main-green`); v0.1 has no green line, and `main-green` returns `INVALID_ARGUMENT` (see D3 in docs/DECISIONS.md) |

**Chained hash**: each change carries `hash = sha256(previous change's hash ‖ canonical encoding of this change and its metadata)`. Change one in the middle and every later hash breaks, so tampering is detectable. The audit log chains the same way.

## 5.2 How the namespace is laid out

The rules are generic; every deployment follows them. 5.3 uses a fictional team as an example.

| # | Rule | Why |
|---|---|---|
| 1 | One tree and one mainline per deployment | Cross-repo changes merge atomically in one go; no more "bump the submodule pointer" commits; permissions are per directory. Cost: content of different confidentiality levels shares one tree, so directory permissions (and later directory confidentiality levels) must be done first |
| 2 | Each repo mounts at the top level, named after the repo | A familiar directory layout; the path tells you the repo at a glance |
| 3 | Old submodules become plain directories under their repo | In one tree they are just directories; no pointer needed. Each is still registered as a nested mount and can be exported as its own git repo (nested mounts come after v0.1; v0.1 allows only one top level, see D2 in docs/DECISIONS.md) |
| 4 | Each repo's old history goes into its own legacy line; mainline starts at import | We do not interleave several repos' histories by time into one mainline: the resulting order would be artificial and meaningless. Also, original commit hashes must stay unchanged; old history should never be "regenerated". History and blame cross the import point automatically |
| 5 | All repos share one seq sequence | One change can touch several repos. Seen from one repo, its seqs skip (the changes in between did not touch it); on git export each repo gets only the changes that touched it |
| 6 | Repo config lives in the repo's `.hum/` directory | E.g. `.hum/workspace.yaml` (which dependencies to check out with a directory), `.hum/merge.yaml` (per-path merge strategies and retention), review rules, permission rules. Config changes with the code, gets reviewed with it, and has history. The exact files and their formats are in design sections 7, 10, 13 and 14 |
| 7 | Directory size has a warning limit | At most 10,000 entries per directory; above that, warn and suggest splitting (capacity targets in section 1.4) |
| 8 | Repos no longer needed are not imported, only registered in the mapping table | Old links still redirect to the original hosting platform |

**To be confirmed:**

1. When a nested mount is exported to git, does it export as a plain directory by default, or as a restored submodule pointer? Restoring matters when migrating from a git hosting platform where, for a while after the switch, changes must be pushed back to the original platform and that side still uses submodules (section 12.5).
2. Should one deployment support several unrelated teams (multi-tenancy)? An earlier draft gave every table a `workspace_id` tenant column; the current schema (`migrations/0001_init.sql`) has no tenant column: one deployment is one tree and one tenant (section 6.2). Whether to add it later is open.

## 5.3 Example: laying out a team's repos

A fictional team had these repos on a git hosting platform (e.g. GitLab, GitHub):

- `team-kb`: the team knowledge base, written by several background programs and agents together; the heaviest writer;
- `app`: the main app repo, with two submodules `app-web` (web frontend) and `app-cli` (CLI tool);
- `api-server`, `worker`: two independent server code repos;
- `docs-site`: the public docs site;
- `old-prototype`: a prototype repo long out of use.

On hum they are laid out like this (the full mount table is finalized in the first onboarding phase):

| Prefix on hum | Original repo | Notes |
|---|---|---|
| `/kb/` | team-kb | Knowledge base repo; state files that background programs keep rewriting are set per path to "keep only the last few versions" (section 6.13) |
| `/app/` | app | Main app repo. On export, the two submodule directories below can be removed and replaced with submodule pointers; only needed if changes must be pushed back to the original platform after the switch (see item 1 of "To be confirmed" in 5.2) |
| `/app/web/` | app-web | A former submodule of the main app repo; on hum just a plain directory under `/app/`, each a nested mount (later; v0.1 allows only one top level) |
| `/app/cli/` | app-cli | Same as above |
| `/api-server/`, `/worker/` | Repos of the same name | The remaining code repos |
| `/docs-site/` | docs-site | Docs site |

- The unused repo (`old-prototype`) is not imported, only registered in the mapping table; old links still redirect to the original platform.
- For repos with restricted content (e.g. a directory of customer data), map it to a hum directory confidentiality level before putting it in the tree (section 13.4).
- Switch order: knowledge base repo first (no builds, the most writers, so hum saves the most conflicts and clones), then the small code repos, and the main app repo last (design section 20).
