# 8. Read path and caching

Reads follow just three principles: **read by path and version**, take only what you need, never clone a whole repo; **a read at a fixed version never changes**, so it is safe to cache; **check permission before returning content**, never fetch content by hash alone.

## 8.1 Ways to read

Full API parameters and responses are in section 9 (API paths are all under `/api/v1/`; the prefix is omitted below). This section says what each kind of read looks up and which index it uses. Every place that takes a version accepts the same syntax; the API parameter is `ref` and the CLI flag is `--ref` (see D35 in docs/DECISIONS.md):

| Syntax | Meaning | Can the result change | v0.1 |
|---|---|---|---|
| `main` | Latest mainline version (the default when no version is given) | Yes: the server first resolves it to the head version at that moment, and the `X-Hum-Seq` response header carries the seq actually read | Accepted |
| `main@1043` | Mainline version 1043 | Never | Accepted |
| `legacy/<repo>`, `legacy/<repo>@N` | Old history line imported from git (section 12.2) | The latter never changes | Accepted |
| `main-green` | The version the green line points to (7.10); an error if there is no green line yet, never a silent fallback to main | Yes: also carries `X-Hum-Seq` | Not accepted, 400 `INVALID_ARGUMENT` (see D3) |
| `tag/v0.1` | The version a tag points to | Never (tags cannot move) | Not accepted (later) |
| `release/2026-12@17` | Release line version 17 | Never | Not accepted (later) |
| `draft/d_01JF…` | The draft's current state (readable only by its owner and people with review rights; in v0.1, the owner and keys with `merge` on all of the draft's paths) | Yes: the `X-Hum-Draft-Rev` response header carries the draft rev | Accepted |
| `draft/d_01JF…@r3` | The draft as of rev 3 | Never (a rev's content is never changed again) | Accepted |
| `git:<commit>` | Mapped to a change set through the `git_map` table (works for imported old history and exported commits) | Never | Accepted |

| Scenario | API | How the server looks it up | v0.1 |
|---|---|---|---|
| Read one file | `GET /files?path=&ref=&lines=` (`hum cat`) | Same lookup as the batch read on the next row, with one path | Yes |
| Read several files | `POST /files:batchGet {ref, files: [{path, lines}], hints}` (read-only, no Idempotency-Key needed; at most 100 files per call, initial value) | One batch query on the interval table (batch version of 6.10 Q1), then fetch content by hash from cache or object storage. Up to 1 MB goes inline in the response (text in `content`, binary in `content_b64`); larger content returns a `download_url` valid for 5 minutes. `hints` defaults to true and also returns active-change hints `active_changes` (7.9). Missing files are marked `exists: false`; if any path is outside the key's scope, the whole request returns 403 `PATH_FORBIDDEN` | Yes |
| Read by line range | Same two APIs; each path may carry `lines: "10-40"` (several ranges allowed, comma-separated) (`hum cat <path> --lines 10-40`) | See "Reading by line range" below | Yes |
| List a directory | `GET /tree?ref=&path=&depth=&cursor=&limit=` (`hum ls`) | Files from `path_versions`, subdirectories from `dir_versions`, combined and sorted by the UTF-8 bytes of the name (6.10 Q2, Q3). Returns name, type (`file` / `dir` / `symlink` / `gitlink` external submodule), content hash, size, mode bits. With `depth` above 1, expands level by level (at most 8 levels); a page has 100 entries by default and at most 1000 (initial values, see D26 in docs/DECISIONS.md); beyond that a page cursor is returned, and the cursor pins the version. A single directory is designed for at most 10,000 entries | Yes |
| Read at a version | Every API above takes `ref` | First resolve the syntax to (line, seq); a draft resolves to a "draft view" (the two draft rows in 6.10) | Yes (main, main@N, legacy, draft, git:) |
| Read at the green line | `ref=main-green` | Look up one row in `pointers`, turn it into main@N, then read | Later |
| History of a file or directory | `GET /history?path=&ref=&expand=&limit=&cursor=` (`hum log`) | File: the `cf_path_hist` index in reverse (6.10 Q4); directory: first find all paths under it with the prefix index on `paths`, then query `changeset_files` and merge in reverse seq order. Each entry carries its origin: person, session, model, ticket (change sets carry the session id and ticket id; the session log and ticket description are the "why", no extra field). Crossing the import snapshot version automatically continues into the old history line `legacy/<repo>` | Yes (single file, `main` continuing into `legacy`) |
| One change set | `GET /changesets/{seq}?ref=main` (`ref` defaults to `main`) | Primary key lookup on `changesets` and `changeset_files`; files the key cannot read are not listed. Line names contain slashes (`legacy/hum`), so the line goes in a query parameter, not the path (see D16 in docs/DECISIONS.md) | Yes |
| Diff between two versions | `GET /diff?from=&to=&prefix=&format=` | Take the `changeset_files` in (from, to] whose path is under the prefix, and keep only "the earliest before content" and "the last after content" per path; only hashes are returned, content is fetched on demand; with `format=unified`, text files also get a unified line diff. A draft's diff against its base uses `GET /drafts/{id}/diff`, which reads `draft_files` directly | Yes |
| Line-by-line origin (blame) | `GET /blame?path=&ref=` | Derived data: computed in the background and cached by (file, version); the algorithm can change and be recomputed | Later |
| Whole directory for a build | `GET /snapshots?ref=&prefix=` | Snapshot bundle (8.5): download one bundle, then fill in later changes with `/diff` | Later |
| A git commit id from an old link | `GET /resolve?repo=&git=` | Look up `git_map` (commit id at least 7 characters, must be unique within the repo) | Yes |

### Reading by line range

- Lines start at 1, and `"10-40"` includes both ends; `"10-"` means to end of file; a file may have several ranges (`"10-40,80-"`).
- Lines are split on `\n`; `\r` stays at the end of the line as is (content is stored byte for byte, with no line ending conversion).
- Returns `{path, blob, total_lines, ranges: [{from, to, text}], truncated}`; each range's `to` is the last line actually returned (see D17 in docs/DECISIONS.md). `blob` is the hash of the whole file; the agent uses it as the `base_blob` when it later submits changes. Reading only a few lines is still safe for editing (step 7 of 7.3 checks the hash of the whole file).
- A file that is not text → 422 `NOT_TEXT`. Ranges past the total line count are not an error; only what exists is returned, with `truncated: true`.
- Implementation: if the content is in the instance memory cache, slice it directly; otherwise stream it from object storage and stop at line 40 (a range at the start of a file does not need the whole file). `blobs.line_count` is backfilled the first time it is computed, so later responses can return the total line count without reading again. (Later) large files can cache "byte offsets every thousand lines" to skip ahead when reading the tail.
- Why it is worth doing: an agent reading a large file often needs just one function. Reading by line is cheap and saves the agent's context. Reading by symbol ("give me the Merge function") needs a syntax index; that is left to an external code index service, and hum does not build a second one.

### Reading a release line (later)

A release line stores only the changes made after it forked. To read a file on a release line: first look it up on the release line per 6.10 Q1; if found (including "deleted"), use it; otherwise read the parent line's content at the fork point (`fork_seq`). Both point lookups use an index. Listing a directory merges two result sets: the parent line's directory at `fork_seq`, overlaid with the release line's changes.

## 8.2 Consistency

| Rule | Notes |
|---|---|
| Results at a fixed version never change | Reads at `main@N`, `draft/…@r3`, a tag, or `git:` always return the same result; both client and server can cache them indefinitely. **One exception**: for a path configured with "keep only the last few versions" (6.13), once an old version passes retention, the same `main@N` read goes from content to 410 `VERSION_PRUNED` (8.6). Content already read can still be cached; the server just no longer serves it |
| One task sees one version | When reading `main`, the server first resolves it to the head version at that moment and returns it in the `X-Hum-Seq` response header (also `seq` in the body); the client uses `main@<that seq>` for the rest of its reads. The hum CLI remembers the base version within a workspace and does this automatically |
| Read your own writes | A successful merge returns the new seq; a client that then reads at that seq always sees its write (see next row) |
| Read replicas | Reads at a fixed version may go to a PG read replica; if the replica has not caught up to that version (its `refs.head_seq` is below N), fall back to the primary. The "resolve head version" step for reading `main` always queries the primary |
| Draft view | A draft's current state changes as changes are submitted; it does not change within one draft rev. Draft reads return the draft rev, which is used as `expected_rev` when submitting changes |

## 8.3 Authorize content before returning it

Content is stored by hash. If anyone could fetch content by hash, that would bypass directory permissions: knowing (or guessing) a hash would get you a file you have no right to see. So:

1. **There is no "fetch content by hash" API**. Content is only available through "path + version": the server first confirms the caller can read the path, then confirms the path really has this hash at this version, and only then returns the content or signs a download URL valid for 5 minutes.
2. **Permission is always judged by current rules, not historical ones**. Reading a file at `main@100` uses today's permission rules, not those in force at version 100. Once a directory moves from "internal" to "restricted", its old versions are readable only by people who have restricted access now. (Later) after a level is raised, a background job copies the directory's historical content to the location for the new level.
3. **No permission and does not exist return the same result**. Reading a path without permission returns the same 403 `PATH_FORBIDDEN` whether or not it exists, so it does not leak "there is a file here". When listing a directory, subdirectories without permission are simply left out (not an error), so directory names do not leak.
4. **Hashes in directory listings are also only given after authorization**. Content already in the client's local cache can be used directly once the listing gives its hash, with no download; but the listing itself is given only to those with read permission.
5. **The upload side cannot be probed either**. For restricted directories, the client never sees dedup results: asking "is this missing" always answers "please upload", and a submit cannot reference restricted content "already in the store" (7.3). The same content is stored once per level, with no dedup across levels.
6. **Download URLs**: the URL carries the object's location (including the hash), and anyone holding it can download for 5 minutes. That is the trade-off of a "signed URL" itself: permission was checked before signing, and a 5 minute window is acceptable. Deployments that want it stricter can route large files through humd as well (to be confirmed).

Finer read permissions (for example "a person's own person key can read restricted directories, but the session key they hand to an AI cannot") are governed by the key's `max_level` (the highest confidentiality level it can read) and the rules the issuer writes: issuing rules are in section 13, and how an adopter maps its identities and requirements to keys is in sections 15.7 and 15.10.

## 8.4 Cache tiers

| Tier | What it holds | When it is invalidated | v0.1 |
|---|---|---|---|
| Client machine | Content by sha256 (default cap 10 GB, least recently used evicted first); directory listings by (version, path). When several people share a machine, each has the cache in their own directory (section 10) | Content never goes stale (the hash is the content); listings stored at a fixed version never go stale either. (Later) on a purge, the server sends an event and the client deletes the matching content | Yes (content only) |
| humd instance memory | Hot content (by hash); hot directory listings (by line, seq, directory); "which version is main at now"; compiled merge modes and permission rules | Content and listings at a fixed version never go stale, only evicted by the memory cap. Mainline head and rules: refreshed immediately on `pg_notify` (`changeset.merged`, `policy.changed`). Keys are not cached; each request looks one up in the database by primary key, so a revocation takes effect on the next request (see D4 in docs/DECISIONS.md) | Yes |
| Object storage | The content itself, snapshot bundles | — | Yes |
| Regional cache | The same API, placed close to users | Same as instance memory | When volume calls for it |

Two things to note:

- **The cache is not per person; permission is checked after fetching**. The directory listing cache holds the "full listing", and entries the caller cannot see are removed before returning. Otherwise one directory would be cached several times, once per person, and the copy for someone with permission could easily be sent to someone without it.
- **How multiple instances know to refresh**: in the same transaction that writes `outbox`, call `pg_notify('hum_events', …)`; each instance keeps one connection on `LISTEN`. After the connection drops and reconnects, it reads the missed events by event id, then clears the mainline head cache once more.

Scaling signal (initial value, estimated from the design targets in section 1.4): add the regional cache tier once peak file reads exceed 2,000 per second, or object storage read costs rise noticeably.

## 8.5 Snapshot bundles (later)

Build, test and cloud sandbox scenarios need a whole directory at once (minus large directories like `node_modules`). Fetching files one by one is too slow, so a background job periodically builds "snapshot bundles" for common prefixes: all files under the prefix at a given version, packed into one tar.zst (tar, then zstd compression) in object storage. Users download the latest bundle, then fill in later changes with `GET /diff`. Snapshot bundles are derived data that can be rebuilt if lost; they are not the source of truth. The `snapshots` table is not created in v0.1 (see D25 in docs/DECISIONS.md).

| Item | Approach |
|---|---|
| Who uses it | **Build and pre-merge checks**: the pipeline takes a read-only build key (can only read given prefixes at a given version or draft rev, section 13) and downloads the bundle for that version.<br>**Cloud sandboxes**: no key goes into the sandbox; hum picks the bundle based on the session's permissions and workspace config and hands it to the sandbox; after edits, hum collects the result and submits a draft on behalf of that session.<br>**On-demand checkout**: `hum checkout` works out which prefixes are needed from `.hum/workspace.yaml` (which dependencies must be checked out along with a given directory), downloads bundles first where they exist, then fills in files one by one. A later "virtual folder" (download a file only when it is opened) also uses a bundle as its initial content |
| What is in a bundle | Files sorted by path bytes; fixed mtime, owner (0), mode bits only 0644 / 0755; symlinks stored as is. Packing is deterministic: the same version and prefix always produce an identical bundle. The bundle also has `.hum-snapshot.json`: version, prefix, what was excluded, and each file's path and sha256. Downloaders verify each file against it |
| Where it lives, how it is registered | `snapshots/{line}/{prefix-hash}/{seq}-{exclude-hash}-l{max-level}.tar.zst`, registered in the `snapshots` table (6.8) |
| When it is built | When the prefix has changes and more than 10 minutes have passed since the last bundle; or when someone asks for a bundle and none is recent enough (how many versions behind counts as "recent enough" is open). Only the last few bundles per prefix are kept (how many is open) |
| Permissions | Bundles are built per (prefix, version, exclude rules, max level). Only someone with read permission and a high enough level for everything under the prefix can get the bundle; if not (for example one subdirectory under the prefix is off-limits), either build a dedicated bundle on the spot with their permissions (not cached for others), or fall back to fetching files one by one |
| Bundles for draft revs | Pre-merge checks need the state of "a draft rev" or "the merge result": the latest mainline bundle + main's later changes + the draft's files on top, built on the spot and cached by (draft, rev) |
| Compared with Anthropic's seeds | Anthropic's public article says they tried putting repo snapshots in object storage (called seeds), the same idea. The difference: hum's snapshot bundles are only an accelerator, not the source of truth; if lost, they are rebuilt from the interval table |

Example: an adopter's sandbox needs the whole `/app/` at once (minus large directories) to install dependencies, build and test; it used to clone the whole repo, and now it downloads a snapshot bundle and fills in changes. Whether an adopter's existing build pipeline can fetch code from hum (instead of only knowing one git hosting platform) is the biggest unknown for each adopter, and must be confirmed before adopting; see section 20.

## 8.6 Reading a pruned version

For paths configured with "keep only the last few versions" (6.13), content of older versions is reclaimed by the prune job (v0.2). When a read hits those versions, hum must tell the caller clearly "this existed, but its content has been reclaimed", rather than pretending it does not exist or returning 500. v0.1 has no prune job, so none of this happens yet, but the response shape is fixed now so the API does not change when v0.2 adds it (see D32 in docs/DECISIONS.md).

| Scenario | What is returned | How the server decides |
|---|---|---|
| Read an old version of a file (`hum cat <path> --ref main@N`) | 410 `VERSION_PRUNED`. `details` carries: the path, the requested version, the pruned range (`from` to `to`, `to` exclusive), how many changes that range had, the oldest version of this path still readable `oldest_kept`, and which rule applied | The interval table lookup per 6.10 Q1 finds no row; then look up the row in `pruned_ranges` for (line, path) with `from_seq <= N < to_seq`. If found, it was pruned; only if not is it 404 `NOT_FOUND`. Both are primary key point lookups |
| Some items in a batch read are pruned | The whole request is still 200; those paths are marked individually with `"error": "VERSION_PRUNED"` and the `details` above (in the `pruned` field, `exists` still true), the rest return as usual | Same as above, batched |
| List a directory at an old version (`hum ls --ref main@N`) | Such files are still listed (they really were there then), marked `"pruned": true`, with no content hash or size | Beyond 6.10 Q3, also look up the `pr_dir` index on `pruned_ranges` by (line, directory) and add the rows with `from_seq <= N < to_seq` |
| A file's history (`hum log <path>`) | By default, consecutive pruned changes are merged into one entry: `{"kind":"pruned","pruned":{"from":"main@a","to":"main@b","changes":K,"first_at":…,"last_at":…}}`; with `--expand` (API `expand=true`) each change is listed with who made it and when (the change records are all kept), just without content | History is still read from `changeset_files` (6.10 Q4); entries falling inside `pruned_ranges` are merged |
| Diff between two versions (`GET /diff`) | The file list is returned as usual (hashes are all there); if a line diff is needed and one side's content was pruned, that file is marked `"pruned": true` with no line diff; the rest as usual | — |
| Draft view | Cannot happen: the version on the base of a still-open draft is not pruned (step 2 of pruning in 6.13) | — |
| Client cache verified by content hash | Old content already in the local cache stays usable; hum does not chase it down to delete it (unlike a purge, see 13.11) | — |

Why 410 instead of 404: 404 means "nothing here", so an agent would assume the path is wrong and look elsewhere. 410 means "it existed, but is gone", and the next command tells it straight away to read the oldest version still available:

```
HTTP/1.1 410 Gone
{
  "error": {
    "code": "VERSION_PRUNED",
    "message": "/kb/topics/x/state/owners.json at main@1200 was pruned by retention",
    "next": ["hum cat /kb/topics/x/state/owners.json --ref main@1388",
             "hum log /kb/topics/x/state/owners.json"],
    "retryable": false,
    "details": { "path": "/kb/topics/x/state/owners.json", "version": "main@1200",
                 "pruned": { "from": "main@1003", "to": "main@1388", "changes": 214 },
                 "oldest_kept": "main@1388",
                 "rule": { "repo": "/kb/", "pattern": "topics/*/state/**", "keep_versions": 20, "keep_days": 7 } }
  }
}
```

The error body has no `http` field (it would duplicate the HTTP status; see D5 in docs/DECISIONS.md).

How this differs from a purge: a purge returns 410 `PURGED` (a reserved code; deleted by an admin, carries the deletion record id); a retention prune returns 410 `VERSION_PRUNED` (reclaimed automatically by a rule, carries the oldest version still available). If the same content hits both, `PURGED` is reported. Retrying is not recommended for either.

To find out in advance whether a path will be pruned and how long it is kept: `GET /retention?path=…&ref=…` (`hum retention show <path>`) returns the rule it matches, the oldest version still readable, and how many ranges have been pruned (section 9). If no rule matches, it returns `{"keep": "all"}`; if the key cannot read the path, it returns 404, without leaking whether the path exists.
