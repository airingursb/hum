# 10. The hum client

`hum` is a single-binary CLI written in Go, in `cmd/hum/` in the repo. It only uses the HTTP API from section 9 and never touches the database or object storage. Its main users are agents, so it outputs JSON by default and never prompts (9.10); people add `-H` to see tables. The same binary also has `hum mcp` (a local MCP server, 10.9).

It has two modes, with the same set of commands:

### No local files: read and write the server directly

Nothing is checked out. `hum cat` reads, `hum draft new` opens a draft, `hum write path --from file` or stdin writes, `hum submit` merges. This is easiest when an agent changes only a handful of files, and it is how `hum mcp` works.

### Workspace: check out some directories locally

`hum checkout` puts only the directories you need on the local machine; edit with your editor and run tests as usual. `hum status` shows what changed, `hum write` (with no path) writes every changed file into the draft, and `hum sync` catches up to the latest. Use this mode when you need to compile and run tests.

Do not mix up two verbs: `hum write` **writes into the draft** (creates a new rev that others cannot see yet); `hum submit` **merges into mainline**. If an adopter wants to wrap it in its own CLI and fill in identity from its own system, see section 15.

## 10.1 All commands

The "v0.1" column: "yes" means done this weekend; "later" means after v0.1. Every command accepts `-H`, `--server`, `--key-file` and `-v`. Anywhere a version is taken accepts the version syntax from 9.1, and the flag is always `--ref` (see D35 in `docs/DECISIONS.md`). Paths can be absolute (`/hum/docs/`) or relative to the current repo (`docs/`); the CLI completes them to absolute paths (see D23).

| Group | Command | What it does | Example | v0.1 |
|---|---|---|---|---|
| Login | `hum auth set` | Records the server address and key file location (the key itself is not written into config, only the file path); no prompts | `hum auth set --server https://hum.example.com --key-file ~/.hum/keys/main` | yes |
| Login | `hum auth status` | Which key is in use, who is behind it, which paths it can read and write, when it expires | `hum auth status -H` | yes |
| Read | `hum ls` | List a directory | `hum ls /hum/internal/ --depth 2` | yes |
| Read | `hum cat` | Read a file without writing to disk; can read only some lines (several ranges allowed); `--ref` reads a historical version or the version in a draft | `hum cat /hum/internal/merge/diff3.go --lines 10-40`<br>`hum cat /hum/go.mod --ref main@1200` | yes |
| Read | `hum log` | A path's change history, joined across the import point to the old history line. Versions pruned by retention are collapsed into one entry by default; add `--expand` to list them one by one | `hum log /hum/internal/merge/diff3.go --limit 20` | yes |
| Read | `hum retention show` | Whether a path has "keep only the latest few versions" configured, how many are kept, and the earliest version still readable (section 6.13) | `hum retention show /kb/topics/x/state/owners.json` | yes |
| Read | `hum show` | Show a changeset: message, provenance, files changed | `hum show main@1237 --patch` | yes |
| Read | `hum diff` | No arguments: what the workspace changed relative to the base; two versions: the diff between two versions on the server; a draft id: the draft's changes | `hum diff`<br>`hum diff main@1230 main@1237 /hum/internal/`<br>`hum diff d_01JFR2` | yes |
| Read | `hum refs` | List lines with their head versions and whether they are frozen | `hum refs -H` | yes |
| Read | `hum resolve-git` | Map an old git commit id to a changeset | `hum resolve-git hum 3f9a2c1` | yes |
| Read | `hum blame` | Per-line origin | `hum blame /hum/internal/merge/diff3.go` | later |
| Workspace | `hum checkout` | Sparse checkout: put only these directories' files on the local machine. `--profile` checks out dependencies too, per `.hum/workspace.yaml` (10.6); content already in the local cache is not downloaded | `hum checkout /hum/ --dir ~/work/hum`<br>`hum checkout --profile api` | yes |
| Workspace | `hum status` | What changed locally (against the base), the current draft and rev, whether there are conflicts | `hum status` | yes |
| Workspace | `hum sync` | Bring the draft base and the workspace up to the latest: downloads only changed files, keeps local changes, writes conflict markers where merge fails | `hum sync`<br>`hum sync d_01JFR2 --to main@1240` | yes |
| Workspace | `hum follow` | Follower: subscribes to merge events and keeps a local directory updated to the latest mainline. For services that still read local files; the directory is read-only | `hum follow /kb/ /srv/kb` | later |
| Draft | `hum draft new` | Open a draft, declaring the path scope up front; the response includes active-change hints. `--on` stacks it on another draft | `hum draft new "diff3: keep trailing newline" --paths /hum/internal/merge/`<br>`hum draft new "api for B" --paths /hum/api/ --on d_01JFQ8` | yes (`--on` on Sunday) |
| Draft | `hum draft list` / `show` | List my drafts; show a draft's state, revs, changes, conflicts | `hum draft list --state open` | yes |
| Draft | `hum draft scope` | Widen or narrow a draft's path scope; rechecks permissions and gives hints again | `hum draft scope d_01JFR2 --add /hum/docs/merge.md` | yes |
| Draft | `hum draft abandon` / `restore` | Abandon; restore within 30 days of closing | `hum draft abandon d_01JFR2` | yes |
| Draft | `hum draft fork` | Fork a parallel draft from a rev | `hum draft fork d_01JFR2@r2 "try plan B"` | later |
| Draft | `hum draft child` | Open a child draft: `hum submit` on the child merges it into the parent draft, not mainline | `hum draft child d_01JFR2 "frontend part" --paths /app/web/` | later |
| Draft | `hum write` | Write into the draft, creating a new rev. With paths: write these files (content from the same-named file in the workspace, a `--from` file, or stdin); with no path: write every changed file in the workspace. Content not yet uploaded goes into this draft's staging area first | `hum write /hum/internal/merge/diff3.go --from ./diff3.go`<br>`cat x \| hum write /hum/a.md --draft d_01JFR2`<br>`hum write -m "fix eol"` | yes |
| Draft | `hum rm` / `hum mv` | Delete or rename in the draft (rename = delete old + copy from old path to new) | `hum mv d_01JFR2 /hum/Foo.ts /hum/foo2.ts` | yes |
| Draft | `hum conflicts` | Show unresolved conflicts in the draft: which file, which lines, both sides' content, who changed the other side | `hum conflicts d_01JFR2` | yes |
| Draft | `hum resolve` | Resolve one conflict one way: `--take draft` (use the draft's own) / `target` (use the side being merged into) / `file` (use this local file's content, with `--from`); after removing conflict markers in the workspace you can also run it with no arguments | `hum resolve d_01JFR2 /hum/x.go --take target` | yes |
| Merge | `hum submit` | Merge into mainline (a child draft merges into its parent). In a workspace, it first writes any changes not yet in the draft. On failure it returns a structured conflict and the next command | `hum submit`<br>`hum submit d_01JFR2 --rev 3` | yes |
| Merge | `hum revert` | Create a revert draft for a changeset | `hum revert main@1237` | later |
| Review | `hum review status` | Who still needs to approve, which files rules auto-approved, which attestations are missing | `hum review status d_01JFR2` | later |
| Review | `hum review approve` / `request-changes` | Approve or request changes, bound to the current rev | `hum review approve d_01JFR2 --rev 3` | later |
| Keys and repos | `hum key create` | Issue a key: path scope, allowed ops (`--ops read,write,merge,…`), expiry. `--can-merge=false` is shorthand for `--ops read,write` (see D6). The plaintext key is printed only this once | `hum key create --paths /hum/docs/ --can-merge=false --ttl 12h --out ~/.hum/keys/docs` | yes |
| Keys and repos | `hum key list` / `show` / `revoke` | List, show, revoke (along with keys it issued). `hum key show` with no key id shows the current key | `hum key show`<br>`hum key revoke k_01JF…` | yes |
| Keys and repos | `hum key resume` | Resume a session key paused by rate limiting | `hum key resume k_01JF…` | later |
| Keys and repos | `hum repo create` / `list` | Create a repo (a top-level directory in the namespace), list repos | `hum repo create hum` | yes |
| git bridge | `hum import-git` | Import a git repo with all its history (section 12). In v0.1 the server fetches it itself, accepting only addresses the server can reach (https or a path on the server), with fetch credentials in the server's deployment config (see D22); with `--as-draft` it turns a branch's cumulative changes relative to mainline into one draft | `hum import-git https://github.com/airingursb/hum.git --to /hum/`<br>`hum import-git ./repo --branch feat/x --as-draft` | yes (import from a local directory and `--as-draft` later) |
| git bridge | `hum export-git` | Deterministically export a repo's mainline as git commits and push to the given remote; `--bundle` writes one git bundle file | `hum export-git /hum/ --push git@github.com:airingursb/hum.git` | yes (`--bundle` later) |
| git bridge | `hum git-shell` | Create or rebuild the local git shell in the workspace (10.7) | `hum git-shell init` | later |
| Other | `hum events` | Pull events by number, for debugging webhooks; `--follow` keeps waiting | `hum events --types changeset.merged --prefix /hum/ --follow` | yes |
| Other | `hum webhook add` / `list` / `rm` | Register, list, delete push URLs | `hum webhook add https://ci.example/hook --types changeset.merged` | yes |
| Other | `hum audit list` | Page forward through audit records by number (`GET /audit`, needs `admin`); `--jsonl` prints one per line and pages through everything itself | `hum audit list --action draft.merge -H` | yes |
| Other | `hum audit verify` | Recompute the audit hash chain from the start and report the first tampered record | `hum audit verify -H` | yes |
| Other | `hum help paths` | Print the path rules (10.4); it is the next command for `INVALID_PATH` | `hum help paths` | yes |
| MCP | `hum mcp` | Start a local MCP server (stdio); the tool list is in 9.9 | `hum mcp` | yes |

Output and exit code of `hum audit verify`: stdout is the `POST /audit:verify` report as is (the report already has `ok`, so none is added). Exit code 0 when the chain is intact. When something does not match, the report's `ok` is `false` and the CLI adds two fields: `next` (where to look next: for the audit chain, `hum audit list --after <seq-1> --limit 2 -H`; for a changeset chain, `hum show <line>@<seq>`; plus a line saying "check against the anchor outside the database and contact an admin", 13.10), and `record` (when the audit chain fails, that record as it is now in the database, read via `GET /audit`; omitted if it cannot be read); exit code 1. Errors from the API itself (no permission, cannot connect) follow the error object and exit codes in 9.10.

When `hum key create` gets neither `--ops` nor `--can-merge`, the ops are `read,write,merge` (only `--can-merge=false` removes `merge`, D6); `--ops` and `--can-merge` cannot be given together. The kind defaults to `person`, or `session` with `--session` (session keys must have `--ttl`). `--ttl` takes Go duration syntax plus whole days like `7d`, minimum 1 minute. With `--out`, the plaintext is written into this new file (mode 600; if the file already exists it refuses and does not overwrite), and stdout carries `secret_file` instead of `secret`. `--principal user:<name>|app:<name>` is who the key is for (default is the issuer; issuing for someone else needs `admin`). `--author-name` and `--author-email` are the author on changesets merged with this key and on exported git commits (default is the issuer's, even with `--principal`). When an admin issues a key for someone else, all three must be given, or that person's merges count as the admin's in audit records and exports.

`hum show`, `hum diff <draft>` and `hum diff <from> <to>` print only the file list without `--patch` (JSON is the API response as is plus `ok`; `-H` is a table). The API's `format=unified` is available on both `GET /diff` and `GET /drafts/{id}/diff` (9.2), so `hum diff <from> <to> --patch` and `hum diff <draft> --patch` include line-level diffs (each entry's `unified` in JSON; with `-H`, each file the API gave no line-level diff for gets a one-line note: only the mode changed, empty file, one side's content pruned by retention, binary, or over 1 MB, and the last one adds `hum cat <path> --ref <version>`). `hum show <line>@<seq> --patch` makes one more `GET /diff` call (`from=<line>@<seq-1>`, `to=<line>@<seq>`, `prefix` set to the deepest directory shared by the files in the changeset, `format=unified`): JSON is the changeset as is plus `ok`, plus a `diff` field whose value is that `GET /diff` response as is; `-H` prints the patch after the file table, with the same notes for files without line-level diffs. `hum show` with no line name assumes `main` (`hum show 1237` is `main@1237`).

`hum resolve-git` accepts both `hum resolve-git <repo> <commit>` and `hum resolve-git <commit>` (the commit id is 7 to 40 hex digits, optionally prefixed with `git:`). With no repo: if the namespace has only one repo it uses that; if it has several it reports `INVALID_ARGUMENT` with `hum repo list` as the next step.

`hum import-git` / `hum export-git` map to `POST /imports` and `POST /exports` and return a job (202). Without `--wait` they print the job and return at once. `--wait` reads `GET /imports/{job id}` every `--poll` (default 2 seconds) until success or failure, waiting at most `--timeout` (default 1 hour; on timeout it reports `UNAVAILABLE` and the job keeps running on the server). `--job <job id>` reads an existing job (can be combined with `--wait`) instead of starting a new one. When the job fails, the error object's `code`, `message` and `next` come from the job's own `error`, `details.job` is the whole job, and the exit code follows that error code. `hum export-git` with `--push <remote>` pushes to that remote, `--no-push` exports without pushing, and with neither it follows the repo's config.

`hum events` without `--follow` reads one page (`--jsonl` prints one per line). `--follow` keeps pulling with `wait=30`, each time continuing from the previous page's `next_after`, one event per line; Ctrl-C exits (exit code 0). The response of `hum webhook add` includes the signing secret, shown only this once. When `hum webhook rm` succeeds the API returns 204 and the CLI prints `{"ok":true,"hook_id":…,"deleted":true}`. `hum webhook create` / `delete` are aliases for `add` / `rm`.

`hum auth set` only writes the config file (default `~/.hum/config.yaml`, relocatable with `HUM_CONFIG`, mode 600), recording `server`, `key_file` and `output`. It never reads or stores the key itself. The file `--key-file` points to must already exist, and the path is stored as absolute. Other lines and comments in the original file are kept.

Until the workspace (`hum checkout`, `hum status`, `hum write` without paths) is built, when editing code locally in a git clone (a copy exported from hum), use `scripts/hum-write-changed.sh` in place of `hum write` without paths (#58 step one). Based on the clone's changes relative to `HEAD`, it runs `hum write <prefix><path> --from <file> --mode exec|file` for each changed or new file (including untracked ones, honoring `.gitignore`), `hum rm` for deleted ones, and splits renames into delete old + write new. The prefix comes from `--prefix` or `HUM_PREFIX`, the draft from `--draft` or `HUM_DRAFT`, and `--dry-run` only prints the commands. When the clone's `HEAD` may not be the version the draft was opened on, it writes nothing and exits with code 4: there are local commits not upstream, `HEAD` is not the same commit as `HUM_BASE_COMMIT`, or (when jq is installed) the draft's `base` differs from the version `hum resolve-git` gives for `HEAD`. Open the draft with `--base` on the version matching `HEAD`, so that the default `base_blob` (the content in the draft view) is the content before local edits.

The command set is deliberately kept to about twenty (counting subcommands). Lit claims 65+ commands and even its own docs disagree on the count; hum gets the core solid first.

## 10.2 Workspace metadata: what goes in the .hum/ directory

The workspace root has a `.hum/` directory. It holds two kinds of things that must be kept apart:

| Location | What it holds | Versioned or not |
|---|---|---|
| `.hum/local/state.db` | The client "index" (SQLite), the equivalent of git's `.git/index`: server address; which namespace prefix the workspace root maps to; the line and base version; the current draft id and rev; which prefixes are checked out (or which profile is used); one row per file (path, content sha256, mode, size, mtime); the list of unresolved conflicts; the number of the last event pulled | Not versioned. If lost it can be rebuilt from the base version (`hum checkout --repair`) |
| `.hum/local/lock` | Only one `hum` process may write a workspace at a time, so two agents cannot `hum write` in the same directory at once | Not versioned |
| `.hum/local/conflicts/` | When `hum sync` hits a binary conflict, both sides' content is stored here | Not versioned |
| `.hum/workspace.yaml` | Which dependencies this directory checks out together (10.6) | Versioned, moves with versions |
| `.hum/merge.yaml`, `.hum/review.yaml`, `.hum/policy.yaml` | Per-path merge strategies and retention, review rules, permission rules (sections 6, 7, 13, 14) | Versioned; changing them needs higher permissions (for example changing the retention section needs `admin`, see 9.4) |

Why local state goes in `.hum/local/` rather than a separate directory: the workspace root is some directory in the namespace, and that directory may already have a versioned `.hum/` (holding the config files above). With local state fixed in `.hum/local/`, the client never uploads it and the server rejects `.hum/local/` in any path as reserved (400 `INVALID_PATH`, `reason: reserved`), so the two never mix.

## 10.3 How local changes are found

1. Walk the checked-out directories, skipping ignored files: `.gitignore` files in the tree (same rules as git) plus `.humignore` (same syntax, for rules you do not want in `.gitignore`), and always `.git/` and `.hum/local/`. This keeps `node_modules` and build output from being written.
2. For each file, compare size and mtime first; if they match the index, treat it as unchanged.
3. For changed ones, compute sha256 and compare with the hash in the index; if equal, only update the mtime in the index (for example after `touch`).
4. In the index but not on disk counts as deleted; on disk, not in the index and not ignored counts as added.
5. For mode, only the executable bit matters; symlinks are read as their link target and not followed.

The first version has no resident process watching file changes. By estimate, one scan like this is fast enough up to two hundred thousand files. Beyond that, when checkout and change scanning get noticeably slow, add a resident process (FSEvents on macOS, inotify on Linux), and later consider a virtual folder (a file is downloaded only when opened, section 20).

mtime has a trap: two edits within the same second with the same size are missed by step 2. Handle it the way git does: if a file's mtime is in the same second as when the index was written, always recompute its hash next time.

## 10.4 Path rules

The client checks before writing (to fail early), and the server checks again (the server is authoritative). `hum help paths` prints this table.

| Rule | Why |
|---|---|
| Normalize to Unicode NFC | macOS file names are NFD; without normalizing you get "two files that look the same" |
| No two names in the same directory that differ only in case | macOS and Windows are case-insensitive by default, so they overwrite each other. Checked with Unicode case folding, not just ASCII. Checked again inside the transaction on write and merge (9.7 `CASE_COLLISION`) |
| A name cannot be both a file and a directory | One draft adds `bar`, another adds `bar/baz.ts`; each is valid alone but they break when merged. Checked at merge (9.7 `FILE_DIR_CONFLICT`) |
| No `..`, `.` segments, empty segments, control characters, or `\` | Prevents escaping the directory; `\` is the separator on Windows |
| At most 4,096 bytes in total and 255 bytes per segment | Common file system limits |
| Reserved paths: `.git/` and `.hum/local/` at any level | Local state, must not be versioned |
| Must fall under a registered repo (`/<repo>/…`) | A repo is the boundary for git import/export and `.hum/merge.yaml` (see D2) |
| Symlinks: content is the target; the client does not create symlinks pointing outside the workspace (unless `--allow-outside-symlinks`) | Prevents a commit from pointing a symlink at something like `~/.ssh` |
| Only two modes, regular and executable (same as git), plus two types: symlink and external submodule | Maps one-to-one onto git so tree hashes match on export |
| Line endings stored byte for byte, never converted | Keeps tree hashes consistent with git (section 12) |
| Large files: chunked upload above 100 MB; 2 GB limit per file | v0.1 has no chunking; a single upload is at most 100 MB |

## 10.5 Where the local cache lives

| What | Default location | Notes |
|---|---|---|
| Content cache | `~/.hum/cache/`, changeable with the `HUM_CACHE_DIR` environment variable | Stored by sha256, shared across workspaces, not re-downloaded when switching versions. Default limit 10 GB, least recently used evicted first. Content is stored by hash and never goes stale |
| Directory manifest cache | Same, under `manifests/` | Stored by "prefix + fixed version"; a fixed version's manifest never changes and never goes stale |
| Config | `~/.hum/config.yaml`, changeable with `HUM_CONFIG` | Server address, key file path, default output format |
| Keys | No fixed location; `~/.hum/keys/` suggested, file mode 600 | Can also use only the `HUM_KEY` environment variable; the config file records only the path, never the key |

**Machines where everyone shares one system account**: for example, several people sharing one dev machine and the same macOS or Linux account, where anyone can read `~/.hum`. When working under your own personal directory, point `HUM_CACHE_DIR` and `HUM_CONFIG` into it (an adopter's per-person startup script can set these). Content of restricted directories is only pulled to the machine for people with permission, but once on disk it is only protected by the machine's file permissions; this is an unavoidable limit of a local cache. Such directories can be configured as "not in the shared cache, workspace only" (later).

## 10.6 .hum/workspace.yaml: checking out with dependencies

The problem with on-demand checkout is that you take only the directories you will change and then the build is missing things. Each top-level directory has a `.hum/workspace.yaml` with a few common "profiles"; `hum checkout --profile <name>` checks out the directories to change and the directories they depend on in one go. It moves with versions, and changing it needs a merge just like changing code.

Below is a fictional example: a team's TypeScript monorepo (one repo holding several packages) under `/app/`, with an API service and a background worker that both depend on a shared types package.

```
# /app/.hum/workspace.yaml  (example: a team's TypeScript monorepo)
root: /app/                      # workspace root maps to this prefix
always:                          # checked out with every profile
  - package.json
  - pnpm-workspace.yaml
  - pnpm-lock.yaml
  - tsconfig*.json
  - .hum/
profiles:
  api:
    edit:                        # what you plan to change (becomes draft paths)
      - services/api/
    deps:                        # read-only deps needed to build and test
      - packages/shared-types/
  worker:
    edit: [services/worker/]
    deps: [packages/shared-types/, packages/queue-client/]
    includes: [api]              # profiles can include other profiles
exclude:
  - "**/node_modules/"
  - "**/dist/"
```

- Directories under `edit` automatically become the path scope declared when opening a draft (9.4); `deps` are only checked out and are not in scope.
- On checkout, the directory listing gives each file's hash first; files already in the local cache are not downloaded, only the missing ones.
- The dependencies above are only illustrative; each repo's real dependency list is written by its maintainers.
- Later, dependencies are inferred from files like pnpm workspace and `go.mod` instead of being written by hand (section 20).

## 10.7 Local git shell (for tools that expect .git)

Many tools expect `.git`: `git diff`, `git rev-parse`, `vitest --changed`, IDE change markers, and git calls in each repo's scripts (for example writing `gitHead` at release). Without `.git` they fail. The local git shell creates a local-only `.git` in the workspace so these tools work as usual. Not in v0.1.

| Item | How |
|---|---|
| What HEAD is | A deterministic export of the base version over "the prefixes in this checkout" (rules in section 12). The same base and the same set of prefixes give the same commit id on any machine; the commit message trailer has `Hum-Changeset: main@1234`. Note: when only some directories are checked out, this commit id differs from the server's whole-repo export (the tree differs); it only has meaning locally |
| Remote | None. No remote is configured, so `git push` has nowhere to go; `hum` warns if it finds someone added a remote |
| Local commits | You can `git commit` and create local branches as usual, as a local record of the draft. `hum write` ignores commits and looks only at the workspace's cumulative changes relative to the base |
| After `hum sync` | First confirm all local changes are written into the draft; then add a new commit after the old HEAD (the export of the new base), and leave the draft's changes in the workspace as uncommitted changes. Local branches do not move and can be deleted |
| History | Holds only the chain of base exports (one per `sync`), not the full mainline history; use `hum log` for history |
| What it cannot do | It cannot hand changes to hum (you must `hum write`); `git pull` and `git fetch` do nothing |
| To inventory later | git calls in consumers' repo scripts: read-only ones (`rev-parse`, `diff`) are covered by the shell; ones that write or need a remote (push, tag) must change to call hum |

## 10.8 How people used to git work

No more clone, push or merge requests. Other habits stay as close as possible: edit locally as usual, commit as usual (in the local git shell); only "push a branch, open a merge request" becomes "write into a draft, merge".

| In git | In hum | Difference |
|---|---|---|
| `git clone` | `hum checkout <prefix>` or `--profile` | Takes only the directories you need, no history |
| `git status` / `git diff` | `hum status` / `hum diff` | With the local git shell, `git status` and `git diff` also work as usual |
| `git checkout -b feat` | `hum draft new "…" --paths …` | Drafts expire, no need to delete; when you open one you already know whether others are changing these files |
| `git add` + `git commit` | `hum write -m "…"` | Each write creates a rev; review looks at revs |
| `git push` + open a merge request | `hum write` is already on the server; anything that needs a person's eyes goes through review (section 14) | No "pull before you push" |
| `git pull --rebase` | `hum sync` | Downloads only changed files; conflicts are given per file |
| Click the "Merge" button | `hum submit` | No queue, no repo lock; mainline stays a straight line after merge |
| `git add` after resolving | `hum resolve` | Can also resolve in one step with `--take draft` / `--take target`; the three sides are called `base`, `target`, `draft`, not git's ours / theirs whose meaning can flip |
| `git log` / `git blame` / `git show` | `hum log` / `hum blame` / `hum show` | Each entry carries the session id and ticket id |
| `git revert` | `hum revert main@N` | Creates a revert draft that merges as usual |
| `git stash` | Open a draft and write into it, then `hum draft abandon` later | The draft is on the server, still there on another computer |
| `git cherry-pick` | (later) "cherry-pick" a changeset when merging into a release line | Section 14 |
| `git tag` | (later) the platform records tags and creates same-named git tags on export | Section 14 |
| An existing string of local git commits | `hum import-git . --branch <branch> --as-draft` | Submits the branch's cumulative changes relative to mainline as one draft; once the local git shell exists this is purely local |

## 10.9 Hooking hum mcp into Claude Code and Codex

`hum mcp` talks to the agent over stdio. It reads the key from the `HUM_KEY` or `HUM_KEY_FILE` environment variable and the server address from `HUM_SERVER` (or `~/.hum/config.yaml`). Give the agent only as much key as it needs: for example only the directories it will change, and `--can-merge=false` (borrowing Lit's "one role card per agent").

**Claude Code**:

```
claude mcp add hum \
  -e HUM_SERVER=https://hum.example.com \
  -e HUM_KEY_FILE=$HOME/.hum/keys/agent-docs \
  -- hum mcp
```

Or put `.mcp.json` at the project root so it travels with the repo:

```
{
  "mcpServers": {
    "hum": {
      "command": "hum",
      "args": ["mcp"],
      "env": { "HUM_SERVER": "https://hum.example.com" }
    }
  }
}
```

**Codex**: write it into `~/.codex/config.toml` (on a shared machine, write it into your own Codex config, not the shared one):

```
[mcp_servers.hum]
command = "hum"
args = ["mcp"]
env = { HUM_SERVER = "https://hum.example.com", HUM_KEY_FILE = "/home/me/.hum/keys/agent" }
```

- Once hooked up, the agent has the `hum_*` tools from 9.9. Acceptance checklist item 15: Claude Code with `hum mcp` hooked up completes "read a file, open a draft, submit" on its own.
- One `hum mcp` process maps to one agent session: it remembers the "current draft" and "the hash last read for each file" in the process, so `hum_write` can omit `base_blob`. A process restart forgets them and the agent must read again.
- The hash a file was last "read" at also includes the version this session just wrote into the draft, and the version in the draft after `hum_sync` and `hum_resolve`, so two consecutive `hum_write` calls to the same file need no read in between. For files this session has never seen, `hum_write` writes them as new files.
- The Idempotency-Key is `mcp-<pid>-<ULID at process start>:<write call number>`. The ULID is there because pids get reused (in containers it is often 1): a new process that gets the same pid after a restart must not hit the old process's keys within 14 days and get old results back (9.6). The HTTP client's own retries within one tool call use the same key. If the agent sends the same tool call again, `hum mcp` sees a new call and uses a new key; then `expected_rev` and `base_blob` prevent it from taking effect twice (9.6 item 6).
- Session provenance (which person, which session, which model) is not self-reported by `hum mcp`; it comes from the key. To record it at session level, use a short-lived session key that the adapter issues for this session (sections 13 and 15).
