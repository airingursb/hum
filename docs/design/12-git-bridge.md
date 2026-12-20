# 12. Git bridge: import, export, moving over from other platforms

The git bridge (code in `internal/gitbridge/`; git object encoding and hashing are computed with the Go standard library, fetch and push call the local `git` command, and v0.1 does not pull in go-git yet, see 12.12) handles traffic between hum and the git world: it moves a git repo in with its full history; it exports hum's mainline as git commits, with the same history always exporting to the same commit hashes; and during migration it runs alongside the original platform and reconciles commit by commit. It calls the server core's Go interfaces directly, not HTTP.

A "mount" here means a prefix in the namespace that maps to an external git repo, e.g. `/hum/` ↔ `github.com/airingursb/hum`. In the schema a mount is one row of the `repos` table (a repo = a top-level directory in the namespace, see D2 in docs/DECISIONS.md), so "mount" and "repo" mean the same thing below. Import, shadow run and export all work per mount (namespace layout in section 5).

## 12.1 What the git bridge does

| Job | What it does | When it is used | v0.1 |
|---|---|---|---|
| Import old history | Import the full history of a git repo's default branch into a legacy line `legacy/<repo>`, verifying commit by commit | Once, when each repo moves in | yes |
| Shadow run | The original platform is still the source; for each new commit there, hum imports it as a changeset on the mainline, exports it again and compares tree hashes with the original commit | Observation period before the switch | later |
| Deterministic export | Export the mainline per mount as git commits, with the same history always exporting to the same commit hashes; can push to any git remote | Pushing a copy to GitHub, cold backup, push-back during rollback, local git shell | yes |
| Submodule pointers | A submodule in a parent repo that points at another mount is a normal directory in hum; export turns it back into a submodule pointer | Exporting repos with submodules | later |
| Draft preview branches | Export a rev of a draft as a git branch, for check pipelines that only understand git | When pre-merge checks are configured and the checks can only fetch code from git | later |
| Cold backup git bundles | Every day, make a git bundle per mount (a git-format file holding a whole repo's history) and put it in object storage | Even if hum is completely down, the code can be read with git | later |
| Push-back during rollback | Export changesets merged after the switch as commits and push them back to the original platform | Going back to the original platform within the rollback window after the switch | later |

## 12.2 Importing old history (legacy line)

For each mount's default branch, follow first parents (first-parent: at a merge commit, only walk back along its first parent) from oldest to newest, and import into a read-only legacy line `legacy/<repo>`:

1. **Fetch the repo**: fetch a full copy of the source repo with the credentials from the deployment (once per repo). The import API `POST /imports` only accepts URLs the server can reach; the server fetches on its own, and credentials come from the deployment config, never through the API (see D22 in docs/DECISIONS.md). Fetched git objects are processed as a stream, never held whole in memory, and do not rely on the local disk persisting (hum may run on ephemeral disk): import is a background job, progress is recorded in PG's `bridge_jobs.progress`, and after a process restart it resumes from the last imported commit. A copy of the raw pack is also stored in object storage; the first full cold backup bundle uses it (12.7).
2. **One commit, one changeset**: each commit on the main path becomes a changeset on the legacy line, whose content is its diff against its first parent (equivalent to `git diff-tree -r --no-renames`). Renames are first treated as "delete + add", and a background rename detection job backfills them later.
3. **Merge commits** are also one changeset each, holding the net change they bring in. The side-branch commits they bring in do not become changesets; they are recorded in the `git_map` mapping table as "brought in by this merge" (relation 2), with their raw metadata stored in `git_commits`. So any commit hash in an old link can still be resolved to the version it landed in.
4. **Authors**: matched using the author mapping from the deployment (email → identity in hum); if there is no match, the name and email are kept as is (`changesets.author` is recorded as `import:<email>`). The source field is marked "imported (source unknown)" (`actor_kind = 4`); whether it was written by an agent is guessed from the commit message and trailers (e.g. `Co-authored-by`), as a guess only, not a guarantee. The author name and email git needs are copied straight from the original commit into `changesets.author_name` and `author_email` (see D8 in docs/DECISIONS.md).
5. **Verify each commit**: recompute this version's git tree hash from the interval table; it must equal the original commit's tree hash, and if not, stop and report which commit. This is also the most important replay test (section 17): import a whole repo, export it again, compare tree hashes commit by commit, and it must be 100% identical.
6. **Secret scan** (later): scan historical content during import, reporting only, not blocking (the old content is already on the original platform anyway).
7. **Record an "import snapshot" on the mainline**: write a changeset on the mainline (kind = import, `changesets.kind = 3`) whose content equals the head of the legacy line; this seq is recorded in `repos.cutover_seq`, and `repos.last_exported_seq` and `last_exported_sha` are set to this seq and the source repo's head commit. The source repo's head commit has only its legacy line row in `git_map` (relation 1); this mainline version gets no row of its own (the primary key is repo + commit hash, see 12.13). From here on, the mainline history for this prefix starts here, and on export the first commit's parent is the source repo's head commit (12.4), so pushing back to the original remote is a fast-forward and does not rewrite history.

**Why old history goes on its own line instead of being spliced into the mainline**: the mainline is one line shared by every repo in the unified namespace. Interleaving several repos' histories by time into one line produces an order that is arbitrary and meaningless; and the commit hashes already on the original platform must stay unchanged, so old history should never be "regenerated" in the first place. The mainline starts at the import snapshot (or the start of the shadow run); earlier history is on the legacy line, and `/history` and `/blame` cross this switch point automatically. Deployments with only one repo (like hum hosting itself) do the same; there is only one set of rules.

During import the legacy line `legacy/<repo>` is frozen, and writes to it get 423 `FROZEN` (in v0.1 this is the only time a line is frozen).

| Also note | How it is handled |
|---|---|
| LFS (large files stored outside git, with only a pointer file in the repo) | Pointer files are imported as is (they are the repo's content, which keeps tree hashes matching); v0.1 does not fetch the LFS objects themselves. Whether to also move LFS objects into object storage, and how to read them later, is to be confirmed |
| Tags | (later) Imported into the tag table, pointing at the matching changeset; tags pointing at side-branch commits land on the merge that brought them in, per `git_map` |
| Branches other than the default | Not imported. Unmerged branches are handled at the switch (12.8 step 3) |
| Submodules | The legacy line keeps submodule pointers as is (which keeps tree hashes matching), see 12.5 |
| Multiple root commits, empty commits, mode bits changed back and forth, symlinks | All must be imported as is and exported as is. Round trips are tested with the edge-case repo shipped with CarterT27/scion (built with 15 kinds of edge cases) |

Tables the git bridge uses (full columns in section 6 and `migrations/0001_init.sql`; only the columns the git bridge cares about are listed here):

```sql
-- repos: a namespace prefix <-> an external git repo ("mount" in this section, DECISIONS D2)
--   prefix              e.g. /hum/
--   mode                1 normal (hum is the source), 2 follow (reserved: shadow run,
--                       external git is the source), 3 frozen (reserved). See 12.8.
--   remote_url          source repo used by the last import
--   default_branch      branch imported from remote_url
--   export_remote       where exports are pushed (NULL = do not push)
--   export_rule_version frozen at first export (12.4)
--   legacy_ref_id       which legacy line holds the old history
--   cutover_seq         main seq of the import snapshot changeset (kind 3)
--   last_exported_seq, last_exported_sha

-- git_map (repo_id, git_sha, ref_id, seq, relation): git sha -> changeset, kept forever
--   relation 1 = one-to-one, 2 = side commit brought in by this merge,
--            3 = generated by export, 4 = draft preview commit (reserved)
--   changesets skipped by export get no row (12.11, DECISIONS D31)

-- export_trees (repo_id, dir_id, tree_sha1, entries): exporter state (12.4)
-- bridge_jobs: import / export background jobs, progress survives restarts (DECISIONS D22)

-- raw metadata of imported commits
CREATE TABLE git_commits (
  repo_id         smallint    NOT NULL,
  git_sha         bytea       NOT NULL,
  tree_sha        bytea       NOT NULL,
  parents         bytea[]     NOT NULL,   -- all parents, in order
  author_name     text        NOT NULL,
  author_email    text        NOT NULL,
  author_time     timestamptz NOT NULL,
  author_tz       smallint    NOT NULL,   -- offset in minutes
  committer_name  text        NOT NULL,
  committer_email text        NOT NULL,
  committer_time  timestamptz NOT NULL,
  committer_tz    smallint    NOT NULL,
  message         bytea       NOT NULL,   -- raw bytes, not normalized
  extra_headers   bytea,                  -- gpgsig, mergetag, encoding ... raw
  PRIMARY KEY (repo_id, git_sha)
);
```

`message` and `extra_headers` store raw bytes with no normalization at all, so any old commit can be rebuilt from hum exactly, with the same commit hash (cold backups and replay tests need this).

## 12.3 Shadow run: the original platform is still the source

A repo in active use cannot be switched in one go. First, hum runs alongside the original platform for a while, only reconciling and accepting no writes:

1. At the start, write the repo's current head on the original platform to the mainline as the "import snapshot" changeset (12.2 step 7) and record the matching commit hash. The mount enters "shadow" mode (`repos.mode = 2`, follow).
2. After that, each new commit on the original platform's default branch is imported as a changeset on the mainline, numbered in arrival order, with a one-to-one entry in `git_map`. Prefer the original platform's push webhook as the trigger; if that is unavailable, poll the default branch head every 1 to 2 minutes (confirm the frequency with the original platform so it does not hit its rate limit).
3. Shadow export: export this mainline changeset again as a git commit by the rules in 12.4, **without pushing**, and only compare its tree hash with the commit on the original platform; they must match. On mismatch, alert and switch the mount to "paused"; continue only after a human has found the cause.
4. During this time the prefix is read-only in hum, and writes get 423 `MOUNT_READ_ONLY` (this code is reserved in v0.1 and only returned once the shadow run is built). Reads return the same content as the original platform, so agents can switch to reading from hum early, validating the read path first.

## 12.4 Deterministic export: how commit hashes come out the same every time

Goal: **the same changeset with the same parent always exports to the same commit hash**. Exporter retries, another instance taking over, or a re-export a month later never fork the remote; draft revs and preview branch commit hashes map one to one; cold backup bundles can be compared with the remote commit by commit. How: every field of a commit comes only from the changeset itself and the frozen rules, never from changing values like "what time is it now" or "what is this machine called". The rules follow the "rules for exporting to git commits" written in CarterT27/scion (section G4 of its git gateway design, designed but not implemented), written into the docs before the code.

### Each field of a commit

| Field | Rule | Why |
|---|---|---|
| tree | Use the interval table to compute every file under this mount prefix at this changeset's version. Directory entries are sorted git's way: by the byte order of the name, with directories compared as if the name had a trailing `/`. Mode bits are only `100644` (normal), `100755` (executable), `120000` (symlink), `160000` (submodule pointer); directories are `40000`. Empty directories do not appear (git does not store empty directories). Paths that the rule set at that version configures as "keep only the last few versions" with export mode `skip` are left out of the tree (12.11) | git tree hashes are sensitive to sort order and how mode bits are written; one byte off and the commit hash changes |
| parent | The mount's previously exported commit. First export: the source repo head commit matching the import snapshot; a brand-new repo (never imported) has no parent on its first export. Only changesets that touch this prefix produce commits; other repos' changesets are skipped; changesets that only change "not exported" paths are skipped too (12.11). Always exactly one parent, never a merge commit | The mainline is a straight line; pushing back to the original remote is a fast-forward |
| author name and email | The author's display name and email are written into the changeset at merge time (`changesets.author_name`, `author_email`, copied from the key, see D8 in docs/DECISIONS.md); export only reads the values in the changeset and never looks up the user table or key at export time. Written by a person: that person. Written by an agent session: the person who delegated to it (agent and model go in trailers). Written by a service key: the key name + a uniform email configured by the deployment (e.g. `<key name>@noreply.<deployment domain>`).<br>Sanitizing: remove `<`, `>`, newlines and control characters, collapse runs of whitespace into one space, trim leading and trailing whitespace; if the name is empty after sanitizing, use the part of the email before `@` | People rename and leave; looking up the user table at export time would make a commit from a year ago export differently. git does not allow angle brackets or newlines in names |
| author time | The changeset's merge time, truncated to seconds, with time zone always `+0000` | Not the export time; does not follow the export machine's time zone |
| committer | A platform identity fixed in the deployment config (e.g. `hum <hum@noreply.<deployment domain>>`); time equal to the author time | Shows "this was exported by hum"; does not use the name of the exporter's instance |
| Commit message | Normalized at merge time and stored in the changeset: UTF-8; line endings unified to `\n`; trailing whitespace removed from each line; leading and trailing blank lines removed. On export = message body + one blank line + trailer block + a final `\n`.<br>Trailer block: first keep any trailers already in the message as is (e.g. `Co-authored-by`), then add hum's in a fixed order: `Hum-Changeset: main@1236` (always), `Hum-Draft: d_…@r1`, `Hum-Session: …`, `Hum-Agent: claude-code/<model>`, `Hum-Ticket: …` (the last four only when present). A deployment can add its own rules (e.g. an adopter requires "the commit message ends with the ticket ID"); the rules go in config and are frozen with the export rule version | Normalizing once at merge time makes export pure concatenation; trailers let the git side find the changeset and session again |
| Extra commit headers | None by default. The CarterT27/scion design adds a commit header line with the changeset ID, leaving the message untouched; whether GitHub and other platforms accept such headers needs testing, and if they do it becomes an option | To be confirmed |
| Encoding header, signature | No `encoding` header (always UTF-8); no signing | The signature is inside the commit object, so changing the signing key would change the commit hash |
| File content | Raw bytes, no line ending conversion; each file's git blob hash is computed at upload and stored in `blobs.git_sha1` | Tree hashes can be computed on export without re-reading content |

**Rules are frozen once used**. Rules have a version number, and a mount records which version it used on its first export (`repos.export_rule_version`). Changing the rules later means a new version that only applies to later commits; commits already exported are never re-exported. Imported old commits keep their original hashes and are never regenerated.

### Export, step by step

1. Read the mount's `last_exported_seq` and `last_exported_sha` from `repos`; read each directory's tree hash from the last export from `export_trees`.
2. In seq order, take the changesets after `last_exported_seq` that touch this prefix.
3. For one changeset: list the paths it changed, and from the leaves upward recompute only the directory levels on those paths. Subdirectory hashes come from `export_trees`, file hashes from `blobs.git_sha1`, and no file content is read. This gives the new root tree hash.
4. Build the commit object per the table above and compute the commit hash.
5. Verify: this root tree hash = the tree hash recomputed directly from the interval table. Every exported commit is compared at export time; on mismatch, stop and alert (it means a bug in merge or export).
6. If pushing to a remote: pack the new objects (new content, new trees, new commits) and push to the default branch with the "expected old head". If the remote head is not what we last pushed (someone bypassed hum and pushed directly), the push fails: switch the mount to "paused" and alert, and a human decides whether to import that commit back into hum as a draft (`hum import-git --as-draft`) or overwrite it.
7. After a successful push (or when not pushing, just recording), write `git_map` (relation 3), update `export_trees` and `repos.last_exported_*` in the same transaction.

The export API is `POST /exports`; like import it is a background job, progress and result are recorded in `bridge_jobs`, and push credentials come from the deployment config (see D22 in docs/DECISIONS.md).

No dependence on local disk: all exporter state is in PG, and after a restart or instance change it resumes from `export_trees` without re-cloning. This matters for large repos: a knowledge base repo written for years by many background programs and agents can have several GiB of commit and tree objects alone.

Guarded by three kinds of tests (section 17): golden tests (export the same changeset twice, same commit hash, acceptance checklist item 13); replay tests (import a whole repo and export it again, comparing tree hashes commit by commit); round-trip consistency on the edge-case repo.

## 12.5 Submodule pointers

When one repo references another through a submodule and both have moved into hum, the submodule location in the unified namespace is just a normal directory. One change can edit files in both the parent and the child repo and merge atomically as one changeset, with no more separate "bump the submodule pointer" commits.

| Case | On import | In the mainline | On export |
|---|---|---|---|
| The submodule's repo has also moved into hum (it is another mount, under the parent repo's prefix) | The parent repo's legacy line keeps the submodule pointer as is (which keeps tree hashes matching) | A normal directory, with content from the child repo's mount | Export the child repo's new commit first, then the parent repo's commit, with this location in the parent tree written as a `160000` submodule pointer to the just-exported child commit. If one changeset changes both parent and child: each side gets one commit, and both trailers carry the same `Hum-Changeset` |
| The submodule's repo is not in hum (an external submodule) | Kept as is | An "external submodule" entry whose content is the other repo's commit hash; hum does not fetch the other repo's content | Written as a submodule pointer as is |

- The `.gitmodules` file is treated as a normal file, and hum does not change it. If a repo's URL changes (e.g. the original platform is frozen), changing it is a normal change.
- Export order follows the parent-child relation between mounts: a child mount always exports a given changeset before its parent mount.
- When the local git shell has only checked out part of the tree, a submodule location is computed from the checked-out content and no pointer is written (10.7).
- v0.1 allows only one level of repos (top-level directories like `/hum/`, not `/team/hum/`, see D2 in docs/DECISIONS.md), so child mounts under a parent repo's prefix only come once multiple levels are allowed.

> Some deployments stop exporting a mirror to the original platform after the switch, and this section seems unnecessary for them. But hum is general: exporting to GitHub, cold backup bundles and pushing back to the original platform during rollback all need repos with submodules restored to the shape git expects, so this stays, just after v0.1.

## 12.6 Draft preview branches (for pre-merge checks)

Some check pipelines can only fetch code from a git repo. When a directory is configured with "run checks before merge" and the checks only understand git, the exporter exports the draft's current rev as a branch on the remote and the pipeline runs as usual:

1. Branch name `hum-draft/<draft ID>`.
2. The commit's parent = the exported commit of the draft's base version (export up to that version first if needed); tree = the base plus the draft's current rev changes; author is the draft owner; time is when this rev was written; message is the draft title plus trailers `Hum-Draft: d_…@r3` and `Hum-Base: main@1234`. It follows the rules in 12.4, so "draft d at rev r (on base b)" maps to exactly one commit hash, and check results map back precisely.
3. The pipeline result is attached back as an attestation (draft, rev, base version), see section 14.
4. When the draft gets a new rev: the branch points straight at the new commit (this branch belongs to hum only and can be force-pushed).
5. Delete the branch after the draft is merged, abandoned or expired. Branches are only created for drafts that need checks, so branches do not pile up on the remote again.

Avoid git where possible: if the pipeline can instead fetch this rev's snapshot archive from hum with a read-only key (`GET /snapshots?ref=draft/d_…@r3`), no preview branch is needed. Deployments that keep no original platform mirror after the switch take the snapshot archive route (12.10). v0.1 does neither.

## 12.7 Cold backup git bundles

The cost of centralizing is having only one copy. Once the original platform is frozen, the safety net of "everyone has a clone" is gone, so every day a git bundle per mount goes into object storage, and even if hum is completely down, the code can be read with plain git.

1. The first full bundle: the source repo's raw pack from import or the switch (stored in 12.2 step 1).
2. Then one incremental bundle per day: only the commits newly exported the previous day (git bundle supports incremental bundles that "assume certain commits as prerequisites"). Mounts with no new commits get no bundle that day.
3. Proposal: also make a full bundle every month, so a restore does not have to chain incrementals from day one.
4. Storage: `backups/bundles/<mount>/<date>.bundle` in object storage, with retention separate from hum's data (how long to keep is open).
5. Restore: `git clone` the most recent full bundle, then `git fetch` the later incrementals in date order.
6. Checked as part of the monthly restore drill (section 16): for a repo restored from bundles, the head commit's tree hash = the tree hash recomputed in hum for the same version.

Because export is deterministic, commit hashes in the bundle, on the remote and in the local git shell (when all directories are checked out) are the same, and the three can check each other.

## 12.8 Moving over from another code platform: general steps

Move one mount at a time, never all at once. Each mount goes through the steps below (starting from step 0, preparation):

```mermaid
flowchart LR
    S0["0 Inventory and preparation<br>who writes, how builds fetch code,<br>what access the original platform must grant"] --> S1["1 Import old history<br>compare tree hashes commit by commit,<br>100% identical"]
    S1 --> S2["2 Shadow run<br>original platform is the source, hum follows and only reconciles;<br>switch the read path first"]
    S2 --> S3["3 Cutover window<br>about 15 minutes; hum becomes the source"]
    S3 --> S4["4 Observation and rollback window<br>can go back to the original platform within the window"]
    S4 --> S5["5 Freeze the original platform<br>read-only archive; old links still open"]
    S4 -.->|rollback, see 12.9| S2
```

| Step | What happens | Done when | Original platform | This prefix in hum |
|---|---|---|---|---|
| 0 Inventory and preparation | List the repos to move and where they go in the namespace; check for submodules and LFS; list every writer (people, agents, background programs, release scripts) and how they write, and give each writer a "use hum / use the original platform" switch; find where build and check pipelines fetch code; repos no longer in use are not moved, only registered in the mapping table so old links still redirect to the original platform; request access from the original platform (full read, push events or permission to poll, making the default branch read-only at the switch, pushing on rollback) | The writer list and switches exist; original platform access is in place | In normal use | Does not exist |
| 1 Import old history | Import into the legacy line per 12.2, write the import snapshot on the mainline | Tree hashes 100% identical commit by commit; secret scan report produced (later) | In normal use | Importing, read-only |
| 2 Shadow run | Follow and reconcile commit by commit per 12.3; readers (agents, builds, various services) start reading from hum; run one backup restore drill | N consecutive days with zero differences (N set by the deployment, e.g. 14 days); backup restore drill passed; all writer switches work | In normal use, the source | Shadow, read-only (writes get `MOUNT_READ_ONLY`) |
| 3 Cutover window | Notify all writers the day before; list unmerged merge requests: merge what can be merged, and turn the rest into drafts with `hum import-git --branch <branch> --as-draft`. Within the window: make the original platform's default branch read-only (or allow only hum to push); hum does a final sync, importing the original platform's latest commits into the mainline and checking tree hashes match; switch the mount to "primary"; flip the writer switches so everyone uses hum | Tree hashes match; all writers have switched | Default branch read-only | Primary, hum is the source |
| 4 Observation and rollback window | Watch conflict rate, error rate and build success rate; run verification daily; roll back per 12.9 if needed | The window ends (length set by the deployment, e.g. 14 days) without a rollback | Read-only; pushed to only on rollback | Primary |
| 5 Freeze the original platform | Freeze the repo on the original platform as a read-only archive; old links are translated to changesets via `git_map` and `/resolve`; the safety net becomes hum's own backups and cold backup bundles | — | Read-only archive | Primary |

### Mount states

| State | Source | Writable in hum | Entered by | Can go to |
|---|---|---|---|---|
| Importing | Original platform | No | Starting an import | Shadow (all verification passed) |
| Shadow | Original platform | No (`MOUNT_READ_ONLY`) | Import finished; or rollback finished | Cutting over, Paused |
| Paused | Original platform | No | Shadow run mismatch; or export found the remote pushed to directly, bypassing hum | Shadow (after the cause is found and things are realigned) |
| Cutting over | Neither side accepts writes (a few minutes) | No (`FROZEN`) | Cutover window starts | Primary; or back to Shadow (this cutover abandoned) |
| Primary | hum | Yes | Cutover finished | Rolling back (only within the rollback window) |
| Rolling back | Being handed back to the original platform | No (`FROZEN`) | Decision to roll back | Shadow |

```mermaid
stateDiagram-v2
    [*] --> importing: start import
    importing --> shadow: all verification passed
    shadow --> cutting_over: cutover window starts
    shadow --> paused: reconciliation mismatch / remote pushed directly
    paused --> shadow: cause found, realigned
    cutting_over --> primary: cutover finished
    cutting_over --> shadow: cutover abandoned
    primary --> rolling_back: decide to roll back within the window
    rolling_back --> shadow: push-back finished
```

The state names in the diagram map to the table: importing = Importing, shadow = Shadow, paused = Paused, cutting_over = Cutting over, primary = Primary, rolling_back = Rolling back.

**How it is stored**: section 6 and v0.1's `repos.mode` have only three values: 1 normal (= "Primary" above, also the state of repos created directly without migration), 2 follow (= Shadow, reserved), 3 frozen (reserved). During v0.1 imports, "Importing" is represented by freezing the `legacy/<repo>` line (writes get `FROZEN`) and the job state in `bridge_jobs`. The other states in the table (Importing, Paused, Cutting over, Rolling back) and the rollback window deadline will be added in a new migration file when the shadow run is built (new tables and columns go in new migration files, 0001 is never changed, see D25 in docs/DECISIONS.md).

## 12.9 Rollback: going back to the original platform within the window

1. **Stop only this prefix**: switch the mount to "Rolling back", and writes under this prefix get 423; other repos keep writing as usual. The whole mainline is not frozen: in the unified namespace the mainline is shared by every repo, and freezing the whole line would drag other repos down, so it stops per prefix.
2. Wait for in-flight merges to finish.
3. Export the changesets merged since the switch that touch this prefix as commits per the rules in 12.4 (the first one's parent is the original platform's head at the switch), and push them back to the original platform's default branch in one go with the "expected old head". For a changeset that changed several repos at once, only the part in this prefix is exported; the other repos' parts stay in hum untouched.
4. Lift the read-only setting on the original platform's default branch and restore the original permissions; flip the writer switches back to the original platform.
5. Paths configured as "keep only the last few versions" (12.11): these files exist on the original platform, and a normal export push would show them as "deleted". So on rollback push-back these paths are handled as "full export", with every version's content; the prune job leaves this repo's content alone during the rollback window (6.13), so the content is all there. The commit hashes of this push-back differ from normal exports and are only used for rollback (proposal).
6. In-progress drafts (touching this prefix) stay in hum, and each is also exported as a patch file (based on the exported commit of the draft's base, in git patch format) and delivered to its author via an event; the author resubmits it on the original platform. Drafts are not moved to the original platform.
7. Switch the mount back to "Shadow"; hum keeps importing from and reconciling with the original platform, and the switch can be tried again later.

**Why rollback is only within the window**: once the window passes, the original platform is frozen as an archive, and hum has merged many changes and has many open drafts, so pushing everything back at once is risky and a lot of work. If a deployment chooses to "keep exporting the mainline to the original platform as a mirror", it can roll back any time; deployments without a mirror can only rely on hum's own backups and cold backup bundles once the window passes, so each repo's observation period must be watched closely.

## 12.10 Example: a team moving over from another git hosting platform

A team keeps several repos on a git hosting platform (e.g. GitLab, GitHub), including one large knowledge base repo written by many background programs and agents at once, which moves first (for why the knowledge base repo goes first and code repos later, see section 2.7). The team decided a few things:

| Item | What this team does |
|---|---|
| Keep an original platform mirror or not | **No.** People, agents, builds and review all work directly against hum. The original platform is used for only three things during migration: importing old history, the shadow run, and push-back within the rollback window after the switch. After that it is frozen as a read-only archive, no longer written to and no longer a mirror |
| Rollback window | A period after each repo's switch (e.g. 14 days). On rollback, in-progress drafts stay in hum and are exported as patches for their authors, not moved back to the original platform |
| Cold backup | A daily git bundle per mount in object storage. Without the original platform as a safety net, the monthly restore drill goes from "should" to "must" |
| How long the shadow run lasts | N consecutive days with zero differences, plus a passed backup restore drill and switches for all writers, before switching |
| Old links | `git_map` is kept forever, and `/resolve` translates old commit hashes to changesets; old links still open after the old repo on the original platform is frozen |
| Submodules | The main repo's few submodules are normal directories in hum. Separate "bump the submodule pointer" commits used to be frequent; they are gone, and releasing only needs a tag and a release trigger. Submodule pointers only need restoring for rollback push-back and cold backup bundles |
| Draft preview branches | Not used (there is no original platform mirror to push to). Pre-merge checks instead have the pipeline fetch the rev's snapshot archive from hum with a read-only build key |

The three things during migration that still touch the original platform, and the access it must grant:

| When | What | What the original platform must grant |
|---|---|---|
| At import (once per repo) | Import old history | Full read on the repos being moved for the adapter's app credential |
| During the shadow run | The original platform is still the source; hum follows and compares tree hashes commit by commit | Same as above; push event callbacks, or permission to poll the default branch head every 1 to 2 minutes. Many hosting platforms rate-limit reads (e.g. limiting how many repos an IP or account can read in a period), and fetching many repos at once easily hits it; confirm the polling frequency with the original platform and stagger each repo's polling if needed |
| Within the rollback window after the switch | The old repo on the original platform is frozen read-only; to roll back, export the changesets merged since the switch as commits in one go, push them back, then unfreeze | Push access only for an actual rollback; whether the default branch can be made read-only or allow only hum to push is to be confirmed |

Order:

1. **First, settle the few things we are least sure of**: whether build and release pipelines can fetch code from a source other than the original platform, which is the biggest unknown; how code scans attached to the original platform (e.g. scans required for security or compliance) get connected once the code leaves it; whether services reference each other's code by original platform URLs (e.g. Go module paths written as `git.example.com/team/lib`), in which case, without the original platform, hum must provide the few read-only endpoints of a Go module proxy, or the dependencies must be vendored into the repo. All to be confirmed.
2. **Switch the knowledge base repo first**: it has no build; its readers are background jobs, long-running services and agent working directories, which all change to reading hum directly or using the follower (card 11 in 11.2), without waiting on the build question.
3. **Then switch one small code repo** and get the whole "hum → build pipeline → release" path working: issue a read-only build key (the ticket builds use to fetch code) to the build pipeline, scoped only to reading the prefix to build, and after subscribing to merge events use it to fetch the snapshot of `main@N`.
4. **Switch the remaining code repos one by one, and the main repo with submodules last.**

What the adopter's adapter is responsible for in the migration (section 15): the original platform's app credential lives in the config of the adopter's deployment, and hum itself only knows "a git URL + credentials"; the author mapping (original platform commit email → adopter account → hum identity) is generated by the adapter and handed to the import; unmerged merge requests are handled by the adapter fetching the branch and then calling `hum import-git --branch … --as-draft` to turn it into a draft; places in release scripts that record git commit hashes (e.g. `gitHead` written into package metadata) switch to recording changeset IDs.

**v0.1's bootstrap is the simplest run of these steps**: `airingursb/hum` on GitHub is the original platform. On Saturday, import the full history (step 1, acceptance checklist item 3); no shadow run; switch Sunday afternoon (step 3), and if GitHub got new commits after Saturday, re-import at the switch as the final sync. From then on, the three people's agents change hum only through hum, and the copy on GitHub becomes a copy exported from hum, pushed with `hum export-git` after every merge, with matching hashes (acceptance checklist items 13 and 18). Because export to GitHub never stops, going back to GitHub is possible any time, with no rollback window limit.

## 12.11 Exporting paths that keep only the last few versions

For paths configured as "keep only the last few versions" (6.13), old versions' content will sooner or later be reclaimed. Export to git needs "every file's content at every commit", so the two clash: once content is reclaimed, those commits can never be exported to the same hashes again. So we must decide whether these paths are exported.

| Option | Pros | Cons |
|---|---|---|
| A. Not exported by default (proposal) | Exported git commits depend only on paths that are never reclaimed, so reclaiming has no effect on them and "the same history always exports to the same hashes" still holds; changesets that only change these paths produce no git commit, so the exported git history is no longer interleaved with long runs of program-generated copy changes | The git side cannot see these state files. Whoever needs them reads them through hum (read by path, follower) |
| B. Export only the latest content | The git side can see these files too | "Latest" depends on when the export runs: the same commit exported today and next month has different content and so a different commit hash, and deterministic export is lost; keeping determinism would mean putting these files in a separate "once-a-day state commit", and the git history would no longer map one to one onto hum changesets |

**Proposal: choose A, these paths are not exported to git by default** (`export: skip`, currently the only value, stored as `retention_rules.export_mode = 1`). Reasons: hum's deterministic export is the shared foundation of cold backups, rollback and the local git shell, and a storage choice must not make it nondeterministic; and these copies have originals elsewhere, so keeping them in hum for agents to read is enough. If someone really wants to see them in git, a later export type can be added that "opens a separate git repo holding only these copies, with a daily snapshot", without touching the main export. To be confirmed (section 23; v0.1's approach in D28 in docs/DECISIONS.md).

### Detailed rules

1. **Judge by the rules in effect then, not now**. When exporting version N, use the rule set in effect at version N (the latest set in `retention_rule_sets` with `source_seq <= N`). The rules live in the repo and are versioned with it, so export still depends only on the history itself; another instance or a re-export a month later gives the same result. This does not contradict "permissions are judged by the current rules" (section 13): that is about who can read; this is about what the exported content is.
2. **At the version where a rule is added**: these files disappear from the exported tree, which looks like a deletion on the git side; **at the version where a rule is removed**: these files reappear with their content at that time. A trailer `Hum-Retention: skip <pattern>` is added to the commit message to explain why, for people on the git side.
3. **Changesets that only change these paths produce no git commit** and get no `git_map` row (a skipped changeset has no commit hash of its own; forcing a row in would mean inventing a hash or changing the primary key, see D31 in docs/DECISIONS.md). To answer "which git commit does `main@N` map to", take the last export row (relation 3) in `git_map` with `seq <= N`: its tree is the same as the exported tree of `main@N`. Export progress is still recorded in `repos.last_exported_seq` (skipped changesets count as seen); `/resolve` and trailers can still map git commits back to changesets.
4. **Reclaiming never touches content export needs**: if any version in a span of versions has this path not under a "not exported" rule, that span is not reclaimed (6.13 prune step 2). So history already exported as normal files always has its content available for a later re-export.
5. **Imported old history is not affected**: the legacy line keeps original commit hashes and is never regenerated (12.2), and legacy lines are not pruned by default either.
6. **Shadow run reconciliation**: the shadow run compares "the original platform's commit" with "the full tree of the same version in hum" (including these paths), computed directly from the interval table, not through export; the comparison happens at import time, when all content is still there.
7. **Cold backup git bundles do not include these paths**: their change log is in the daily logical backup, and by policy only the last few versions of content are kept anyway.
8. **Push-back to the original platform during rollback**: see 12.9 step 5; pushed back as a full export, only for rollback.

v0.1 implements rules 1 to 3 (skip on export): export rules are frozen once used (12.4), and adding "skip" later would make already-exported commits mismatch. If time runs out and this moves to v0.2, no deployment may configure a `retention:` block until it is done (7.13).

## 12.12 The v0.1 implementation (first version of `internal/gitbridge`)

Where it differs from section 4.5, and a few things the design did not cover that the code does this way for now (proposal, to go over together on Saturday):

| Item | Approach | Why |
|---|---|---|
| No go-git | Encoding and hashing of blobs, trees and commits are written with the standard library (`crypto/sha1`, `compress/zlib`), with tests comparing one by one against `git hash-object`, `git mktree`, `git write-tree` and `git commit-tree`; fetching the source repo, reading source objects (`git rev-list --first-parent`, `git cat-file --batch`) and pushing (`git push --force-with-lease`) call the local `git`, so the deployment image must include `git` | What section 4.5 wanted go-git for is "compute hashes, read and write objects", and the standard library is enough for that; pushing through git's own protocol implementation is least likely to go wrong. Switching to go-git only means replacing the fetch, object read and push parts in `git.go`; encoding and export rules stay |
| Environment for calling `git` | Isolated from local config: `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_TERMINAL_PROMPT=0`; `GIT_ALLOW_PROTOCOL` allows only `https:file` for import, plus `ssh` for export; accepted URLs are https (without username or password) and absolute paths on the server, and export also accepts `ssh://…` and `user@host:path`; absolute paths can also be written as `file:///absolute/path` (or `file://localhost/…`), which the server turns into the plain path before checking and handing it to git, with no `..` allowed in the path; other hostnames and `file://` URLs with a query or fragment are rejected; URLs containing a username or password are rejected outright (D22) | Credentials come only from the deployment config: https usernames and passwords go to a credential helper through the child process's environment variables, ssh uses `GIT_SSH_COMMAND`, and none of them go on the command line, into the URL or to disk |
| Computing diffs on import | Compare the two trees ourselves (skipping subtrees with the same hash); the result equals `git diff-tree -r --no-renames` (tests compare commit by commit); delete before add, so file-to-directory and directory-to-file changes are right; mode bits like `100664` that git stopped writing long ago cannot be stored in hum, so the offending commit is reported directly | No `git diff-tree` process per commit; object reads use one long-running `git cat-file --batch`, and content is streamed to `PutBlob` without being held whole in memory |
| Import verification | Two checks per commit: the tree hash updated locally from the diff = the source commit's tree hash; then recompute it from the core by `legacy/<repo>@N` with `ListTree` + `BlobInfo`, which must also match (configurable to every N commits, default every commit). Finally, compare once more on the mainline import snapshot | Section 12.2 step 5, acceptance item 3 |
| Exporter starting point | At the start of each export, recompute the tree at the starting version from the core via the interval table (`ListTree` + `BlobInfo`, removing "not exported" paths by that version's retention rules), then for each changeset recompute only the directories it touched; `export_trees` is written but never read | `core.Bridge` has no method to read `export_trees`; recomputing the starting point once costs one repo's file count, and in return there is no dependence on local disk and switching instances changes nothing |
| Push | Each time, create a temporary empty repo, shallow-fetch the remote head (`--depth=1`), write only the objects new in this export (loose objects), push with the "expected old head", and delete it afterwards | Section 12.4 step 6; no local state kept |
| Remote behind, or pushed but not recorded | If the remote head is some commit hum exported earlier (`git_map` relation 3, e.g. an earlier export that was not pushed): re-export from that version and push the missing commits, and the recomputed commit hashes must match the recorded ones; if the remote head is not in `git_map`: compute forward as usual, and if it is among the computed commits (the push succeeded but `RecordExport` did not record it), keep pushing and record it; if not, someone bypassed hum and pushed directly, so stop and report an error, without overwriting | A direct use of deterministic export |
| The version where retention rules change | Recompute the whole tree from the core by that version's rules (paths a rule adds disappear, paths a rule removes reappear with their content at that time), and add `Hum-Retention: skip <pattern>` to the commit message, only for patterns newly added at this version, not for removed ones; changesets that only change "not exported" paths produce no commit (D31). The rule set is fetched from the core again only at versions that change `.hum/merge.yaml` | Section 12.11 rules 1 to 3 |
| Commit message | An existing trailer block (the last paragraph, not the first, where every line looks like `key: value`) is kept as is, and hum's trailers are appended to that same paragraph; `Hum-Agent` is written as `<runtime>/<model>`, or just whichever one exists; `Hum-Retention` comes after the lines from 12.4; if both the author name and the part before `@` are empty, use the principal name (`user:…`), and if that is empty too, use `hum` | Section 12.4 did not cover these |
| Submodule pointer content | Stored as a 40-character lowercase hex commit hash (written this way on import, read this way on export) | The core only says "the content is the other repo's commit hash" |
| Jobs | `Runner` takes `POST /imports` and `POST /exports` (requires `admin`), running only one job per repo at a time; progress is written to `bridge_jobs.progress` once per commit, and after a process restart an import resumes from `last_git_sha` (`git_map` is idempotent anyway); `JobStore` is an interface, with an in-memory version for tests and single-process use, and a PG version implemented by the storage layer | D22 |
| Import and export need the whole repo's paths | When starting an import or export job, besides `admin`, the key's paths must cover the whole repo root `/<repo>/` (`/<repo>/` or `/`), otherwise 403 `PATH_FORBIDDEN` (`details.path` is the repo root); when a queued job actually runs, it checks again with the re-authenticated key (at the start of `Import` and `Export`), and a job whose key was narrowed in the meantime fails outright, reading and pushing nothing | Both import and export read the core through `ListTree` as the caller: an admin key covering only `/hum/docs/` sees only half the tree, and the next export would delete every other file from the mirror and push that as a fast-forward. v0.1 rejects this for now; allowing it later needs jobs to run with a whole-repo view |

Things the core layer needs to support (to settle together on Saturday):

1. `SnapshotToMain`, besides `cutover_seq`, also sets `repos.last_exported_seq` and `last_exported_sha` to the import snapshot's seq and the source repo head commit. The first exported commit's parent needs it (12.4), and `core.Bridge` has no other way to get the source repo head commit hash; if it is not set, export fails outright instead of guessing.
2. `git_map`'s primary key is (repo, commit hash). The source repo head commit already has a relation 1 row on the legacy line, so another relation 1 row for the import snapshot would collide with the primary key. Proposal: record nothing for the mainline, and `/resolve` still lands on the legacy line.
3. `ImportedChangeset.SideCommits` has only commit hashes, not the side commits' raw metadata, so they cannot be written to `git_commits` (which 12.2 step 3 requires).
4. `ExportRecord.ChangedTrees` is keyed by directory path (`/<repo>/docs/`, root is `/<repo>/`), while the table has `dir_id`, which the core translates; when a directory is deleted entirely, `ExportRecord` has no way to say "delete this row"; `export_rule_version` is not in `ExportRecord` either (gitbridge's `ExportRuleVersion` is 1 for now).
5. `core.Changeset` lacks the `git_commits` field from the API definition. `GitCommits` is added now, and the API layer returns `git_commits` from it (an empty array if none; also empty for changesets skipped by export, per the proposal in D31); the PostgreSQL core's `Changeset` does not fill it yet and needs to look up this version's commit hashes from `git_map (ref_id, seq)` (relations 1, 2, 3).
6. When export finds the remote pushed to directly, bypassing hum, or a tree hash mismatch, there is no dedicated error code; the job records `INTERNAL` with an explanation for now; section 12.4 step 6 wants the mount switched to "paused", but v0.1 has no such state (12.8).

## 12.13 The git bridge methods on the core side (`internal/core/pgcore`, v0.1)

How the three write methods in `core.Bridge` work in the PostgreSQL core, and the places the design did not cover that are settled this way for now (proposal, to go over together on Saturday). The numbering follows the git bridge implementation section (12.12, on the `siyao/gitbridge` branch), and the items listed there under "things the core layer needs to support" are answered here one by one.

### Importing one commit: `AppendImported`

| Item | Approach | Why |
|---|---|---|
| Where it writes | The next version on the legacy line `legacy/<repo>`, kind = import (`kind = 3`), sharing the same interval table write code as merge (close file intervals, open file intervals, maintain directory intervals) | Section 12.2 step 2; only one set of interval table write logic |
| Parent | The first parent must be the commit matching the legacy line head (`git_map` relation 1); when the legacy line is empty it must be a root commit. Otherwise return `INVALID_ARGUMENT`, naming the expected commit hash | Follows first parents along one line; if it connects wrongly, better to stop |
| Repeated calls | If the commit hash is already in `git_map` (relation 1), return that changeset directly and write nothing; if it is a side commit (relation 2), return `ALREADY_EXISTS` | After a restart, the import process resumes from where it left off (D22) |
| Content | Every file's content must be stored with `PutBlob` first, otherwise `BLOB_MISSING`; paths must be under this repo; deleting a file not on the legacy line returns `INVALID_ARGUMENT`; files identical to the current ones are skipped; an empty commit also writes a changeset with no files | Section 12.2 "empty commits must be imported as is" |
| Author, time, message | `author` = `import:<email>` (the name if the email is empty), `author_name` and `author_email` copied as is, `actor_kind = 4`, no key ID. The changeset time is the committer time (author time if absent). The message is normalized by the same rules as merge and stored in `changesets.message`; the raw bytes go into `git_commits.message` | The deployment config has no "email → hum identity" mapping yet, so everything is recorded as `import:<email>` for now; guessing from trailers whether an agent wrote it is not done yet either |
| `git_map`, `git_commits` | In the same transaction, write the commit itself (relation 1) and side commits (relation 2, existing rows are not overwritten); the commit's own raw metadata goes into `git_commits` | Section 12.2 step 3 |
| Raw metadata of side commits (12.12 item 3) | `ImportedChangeset` gets an optional `SideCommitMeta`; when given, it is also written to `git_commits`; side commits without it only get the `git_map` row. The git bridge does not fill this field yet | The existing fields are unchanged; the git bridge just needs to fill it in |
| A changeset's `git_commits` (12.12 item 5) | `Changeset` looks up the relation 1, 2 and 3 commit hashes from `git_map (ref_id, seq)`, sorts them by commit hash bytes and fills `GitCommits`; an empty list if none (also empty for changesets skipped by export, D31). Draft previews (relation 4, reserved) are not listed | `git_map` already has every commit a changeset maps to; nothing is stored separately |
| Names that differ only in case | git allows `README` and `readme` in the same directory, hum does not (6.2); such a commit returns `CASE_COLLISION`, naming the commit | Blocked by the interval table's "live name in the same directory" unique index; importing such a repo needs a rename in the source repo first |
| Bytes that cannot be stored | Names and emails in `git_commits` are text columns: non-UTF-8 bytes are replaced with the replacement character, and `\0` is replaced too, so these two columns are no longer byte-for-byte identical in that case (the message and extra commit headers are bytea and stay byte-for-byte identical) | The schema uses text; if it actually comes up, add a migration to make them bytea |
| Events, ops log | Imported commits send no events and write no ops log entries (`EnsureLegacyRef` writes one `import.start`) | A repo has tens of thousands of commits; recording each one is useless |
| Frozen during import (not listed in 12.12, required by 12.2) | `EnsureLegacyRef` freezes the legacy line when creating it (`refs.frozen`, reason `git import in progress`), and calling it again before the import snapshot is written keeps it frozen; `AppendImported` is not blocked by the freeze | Section 12.2 "the legacy line is frozen during import", without adding a `Bridge` method |

### The import snapshot on the mainline: `SnapshotToMain`

| Item | Approach | Why |
|---|---|---|
| What it writes | One changeset of kind = import on the mainline that makes the content under this repo prefix exactly equal to the legacy line head: what the legacy line head has is added or changed to match, and anything extra under this prefix on the mainline is deleted (the same applies if someone wrote to this prefix on the mainline during import). The author is the calling admin key, `actor_kind = 4`. Sends `changeset.merged` (`kind = import`, `draft = null`) and writes the ops log entry `import.snapshot` | Section 12.2 step 7; everything on the mainline must be visible to subscribers |
| Head commit | The commit hash passed in must be the commit matching the legacy line head (`git_map` relation 1), otherwise `INVALID_ARGUMENT`; when the mainline is frozen, `FROZEN` | A snapshot can only be taken of the fully imported head |
| Repeated calls | Already snapshotted: if the legacy line head equals what is under this prefix on the mainline, return that changeset directly; if the legacy line got new imported commits (the final sync in section 12.8 step 3) and the mainline has not moved since the snapshot, take another snapshot and update `cutover_seq` and the export starting point; if the mainline has moved, return `ALREADY_EXISTS` (another snapshot would overwrite what was written in hum); if what is passed in is not the legacy line head, also `ALREADY_EXISTS` | The import job can call it again after a restart; the final sync before cutover must be able to reach the mainline |
| Export starting point (12.12 item 1) | In the same transaction, write `repos.cutover_seq` and set `last_exported_seq` and `last_exported_sha` to the snapshot's seq and the source repo head commit. Export starts after the snapshot, and the first exported commit's parent is the source repo head commit | Section 12.4 "the parent on first export = the source repo head commit matching the import snapshot"; there is no other place in `core.Bridge` to get it |
| `git_map` primary key conflict (12.12 item 2) | **The mainline snapshot gets no `git_map` row**. The source repo head commit has only its legacy line row (relation 1), and `/resolve` and `git:<commit hash>` land on `legacy/<repo>@N`; which commit this mainline version maps to is found from `repos.cutover_seq` and `last_exported_sha` before the first export. No migration needed | One commit hash maps to one version, so the primary key need not change; the snapshot's content is identical to the legacy line head, so landing on the legacy line loses nothing. Section 12.2 step 7's "`git_map` records it as one-to-one with the source repo head commit" is changed accordingly |
| `.hum/merge.yaml` | If the snapshot brings in this file, it is compiled on the spot (merge rules, retention rule set, with the rule set's `source_seq` = the snapshot's seq), the same as on merge; if the file is invalid, return `INVALID_ARGUMENT` (`ConfigInvalidDetails`) and the snapshot is not written | Mainline rules come only from files on the mainline (6.13); import does not bypass checks beyond D30 |
| Unfreeze | The legacy line is unfrozen (snapshot written = import done). Calling `EnsureLegacyRef` again afterwards does not freeze it again | Sections 12.2 and 12.8: "Importing" lasts only until the snapshot |
| Not done yet | During import, this prefix on the mainline is not made read-only (the table in section 12.8 says "Importing, read-only"); the snapshot deletes any extra changes instead; `repos.remote_url` and `default_branch` have no way to be passed in and stay empty | Making it read-only must wait until `repos.mode` has an "Importing" state (12.8 says to add it with a new migration) |

### Recording export progress: `RecordExport`

| Item | Approach | Why |
|---|---|---|
| What it writes | In one transaction, write `git_map` (relation 3), `export_trees`, `repos.last_exported_seq` (= `SkippedThrough`, at least this commit's seq) and `last_exported_sha` | Section 12.4 step 7 |
| Matching directories (12.12 item 4) | `ChangedTrees` is keyed by directory paths ending in `/` (`/<repo>/` is the root), which the core translates to `dir_id`; directories outside this repo or never registered return `INVALID_ARGUMENT`. When `ChangedTrees` has no root and `RootTreeSHA` is not empty, the root row is updated from `RootTreeSHA` | The table has `dir_id`, and the git bridge only knows paths |
| Directory deleted entirely | An all-zero tree hash, or 0 for this directory in `TreeEntries`, deletes that row | `ExportRecord` had no way to say "delete this row"; no new field, just a convention |
| Advance without a commit | `CommitSHA` all zero = record progress only: changesets up to `SkippedThrough` have been seen and produced no commit (D31); only `last_exported_seq` is updated | Skipped changesets get no `git_map` row |
| Repeated or backward records | The same commit already recorded at the same seq: recording it again is not an error; if progress has already passed it (remote behind, pushing old commits again), nothing changes. The same commit hash already recorded against another version or another relation (e.g. an imported old commit) returns `ALREADY_EXISTS`; a commit never recorded whose seq is not after the progress returns `INVALID_ARGUMENT`; `SkippedThrough` beyond the mainline head also returns `INVALID_ARGUMENT` | Progress never moves backward; the 12.12 row "remote behind, or pushed but not recorded" must be replayable |
| Export rule version (12.12 item 4) | `ExportRecord` gets `RuleVersion` (0 treated as 1). The first record writes it to `repos.export_rule_version`; a different version later returns `INVALID_ARGUMENT` | Section 12.4 "rules are frozen once used" |
| Not stored | `Pushed` has no column to store it, so the core does not record it (whether it was pushed is in `bridge_jobs.result`); `export_trees` is stored by the core, but `core.Bridge` has no method to read it yet, so the git bridge recomputes the starting point from the interval table every time (12.12) | Add a read method when needed |
