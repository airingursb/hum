# hum hosts hum itself: cutover runbook

Acceptance item 18 (issue #33): from Sunday afternoon on, the three people's agents change hum only through hum, and `airingursb/hum` on GitHub becomes a copy exported from hum. This runbook lists the steps to follow that afternoon, plus one rehearsal before the cutover. It is based on the generic migration steps in design section 12.8; the end of section 12.10 notes that v0.1 self-hosting is the simplest case: no shadow run, one cutover. Because hum keeps exporting to GitHub, you can go back at any time.

In the commands below, `$HUM` is the humd address (e.g. `https://hum.example.com`), and `admin.key` is the file holding the admin key (`chmod 600`). Keys are always read from a file via `HUM_KEY_FILE`, never written on the command line, so they do not end up in shell history.

## 0. What must be ready before the cutover

| What | Where |
|---|---|
| A machine all three people can reach, with docker installed | Airing decides who provides it and where it lives |
| humd can import and export (the real server wired to the git bridge) | PR #49 |
| One command starts the whole stack | `deploy/`, PR #45 |
| GitHub fine-grained token: only `airingursb/hum` selected, Contents read/write, with an expiry date | Airing generates it in GitHub settings and keeps it only in one file on that machine (step 1) |
| The CLI can create repos, import and export (`hum repo create` / `hum import-git` / `hum export-git`) | #43, #53 (issue #22) |

## 1. Start the server

On that machine:

```sh
git clone https://github.com/airingursb/hum.git && cd hum
cp deploy/.env.example deploy/.env
```

Edit `deploy/.env`:

- `HUM_PG_PASSWORD`, `HUM_S3_SECRET_KEY`: replace with random values.
- `HUM_MASTER_KEY`: the output of `openssl rand -hex 32`. If it is lost, registered webhook secrets can no longer be decrypted, so store a copy separately.
- `HUM_PUBLIC_URL`, `HUM_S3_PUBLIC_ENDPOINT`: the addresses the three people use from outside.
- `HUM_GIT_HOST=github.com`, `HUM_GIT_USERNAME=airingursb`: credentials are only ever sent to `github.com`; a request naming another remote address cannot get them.
- The token does not go in `.env`. Put it in its own file and point to it with `HUM_GIT_PASSWORD_FILE_HOST=./git_password`; compose mounts it as `/run/secrets/git_password` in the container, invisible to `docker inspect`. humd runs as uid 65532 in the container, so the file must be readable by it: `sudo chown 65532 deploy/git_password && chmod 400 deploy/git_password`. `deploy/.env` holds other secrets too, so `chmod 600` it as well. If you run humd directly without docker, use `HUM_GIT_PASSWORD_FILE=<file>` to the same effect.
- `HUM_GIT_COMMITTER_NAME` / `HUM_GIT_COMMITTER_EMAIL`: the committer of exported commits, e.g. `hum` / `hum@ursb.me`. **Do not change it after the cutover**: the committer is part of the commit ID, so after a change, re-exporting the same history gives different commit IDs.

```sh
docker compose -f deploy/docker-compose.yml up -d --wait
curl -fsS $HUM/readyz      # {"status":"ok",...,"pg":"ok","object_store":"ok"}
```

Before opening it up, put https in front (Caddy or nginx both work); humd itself only speaks http.

## 2. Admin key and repo

```sh
(umask 077; docker compose -f deploy/docker-compose.yml exec -T humd humd bootstrap \
  --principal user:airing --author-name Airing --author-email airing@ursb.me 2>/dev/null \
  | grep -oE 'hum_[A-Za-z0-9_-]{43}' > admin.key)
```

The key appears only this once, on bootstrap's standard output; logs go to standard error, so do not save both into the same file. It can do everything: keep another copy in a password manager and do not use it day to day.

```sh
docker compose -f deploy/docker-compose.yml exec -T -e HUM_KEY="$(cat admin.key)" humd \
  humd repo create hum --export-remote https://github.com/airingursb/hum.git
```

## 3. One key per person

One key per person, scoped to `/hum/`, able to read, write and merge (the default when `--ops` is not given). Agents use this key, and merges are recorded under this person.

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key hum key create --paths /hum/ --kind person --name siyao \
  --principal user:siyao --author-name <name on GitHub> --author-email <email on GitHub> --out siyao.key
```

`--principal` and both `--author-*` flags are required: without them the key is recorded under the issuer (the admin), so this person's merges count as the admin's in the ops log, and the author of commits exported to GitHub will also be the admin. Use an author email that GitHub recognizes for this person, so GitHub attributes the commits to them.

Hand the `.key` file to the person privately, then delete the admin's copy. Later, if anyone loses a key, `hum key revoke <key>`; nobody else is affected.

In v0.1 agents use the person's key directly. If you want each agent to use its own short-lived key (revoking one does not affect the person), add `--ops read,write,merge,issue` when issuing, and the person signs with their own key: `hum key create --paths /hum/ --kind session --session <session name> --ttl 12h --out agent.key`.

## 4. Import (at the moment of cutover)

Import requires the repo to still be empty, so **import at the moment of cutover**. That way every GitHub commit up to then is included and no catch-up sync is needed. Before importing, announce "GitHub is frozen for writes" in the group chat.

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key hum import-git https://github.com/airingursb/hum.git --to /hum/ --wait
```

`--wait` waits for the job to finish before printing the result. If the connection drops, keep watching with `hum import-git --job <job_id> --wait`; the job itself keeps running on the server.

Verify (item 3): `commits_imported` in the job result = `git rev-list --first-parent --count main`, and `tree_mismatches` is 0; `hum cat /hum/README.md` matches GitHub. After the import, hum records GitHub's head commit at that time, and all later exports build on it, so GitHub only fast-forwards and never needs a force push.

**Right after the import, merge a first change and export once**, then tell everyone to `git pull`. Reason: at import time, GitHub's head commit maps to the legacy history line in hum (`hum resolve-git hum <it>` returns `legacy/hum@N`), but opening a draft in step 5 needs a mainline version, and `--base legacy/hum@N` is rejected. Once the first merge is exported, GitHub's head commit maps to `main@2`, and everyone can pull and follow step 5. The first change can be anything, e.g. a line in the README saying "the source has moved to hum":

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key
export HUM_SERVER HUM_KEY_FILE
export HUM_DRAFT=$(hum draft new "docs: hum is now the source" --paths /hum/README.md | jq -r .draft_id)
hum cat /hum/README.md | jq -r .content > README.md   # hum cat prints JSON; the body is in .content
printf '\n> From the cutover on, the source is hum; GitHub holds a copy exported from hum, do not push here directly.\n' >> README.md
hum write /hum/README.md --from README.md && hum submit
hum export-git /hum/ --wait
```

## 5. Switch each person's agents to hum

On your own machine:

```sh
export HUM_SERVER=$HUM HUM_KEY_FILE=~/.hum/siyao.key
hum whoami
```

One round of writes with the CLI. **Open the draft on the version your local clone is at**: when `hum write` has no `--base-blob`, it uses the draft's current content as the base. If the draft is opened on the latest main but your local clone is behind, the write silently overwrites other people's changes the clone has not seen, with no merge and no conflict (#58). So `git pull` first, then turn the clone's HEAD into a hum seq as the draft's starting point:

```sh
git pull --ff-only
base=$(hum resolve-git hum "$(git rev-parse HEAD)" | jq -r '"\(.ref)@\(.seq)"')
export HUM_DRAFT=$(hum draft new "fix: ..." --paths /hum/internal/merge/ --base "$base" | jq -r .draft_id)
hum write /hum/internal/merge/diff3.go --from internal/merge/diff3.go
hum submit
```

This way, at merge time, files others changed after your clone go through three-way merge; if they do not merge cleanly you get a conflict, and nothing is lost.

Agents that use MCP (Claude Code, etc.) add a `hum mcp` server with the same environment variables:

```sh
claude mcp add hum -e HUM_SERVER=$HUM -e HUM_KEY_FILE=$HOME/.hum/siyao.key -- hum mcp
```

The same applies on the MCP side: pass `base: "main@N"` (the version matching the clone) to `hum_draft_open`, or pass `base_blob` to every `hum_write`.

From now on the local git clone is only for reading and running tests: `git pull` fetches the copy exported from hum. Do not push to GitHub any more. The clone only keeps up with the last export, so the more often you export, the less it falls behind as described above (step 6).

## 6. Export to GitHub after merges

Export once after every merge (clones rely on it to keep up, see step 5):

```sh
HUM_SERVER=$HUM HUM_KEY_FILE=admin.key hum export-git /hum/ --wait
```

Without `--push` it pushes to the remote registered when the repo was created. Export needs admin rights, so only the person holding the admin key does it.

Export is deterministic: whoever exports the same history, however many times, gets the same commit IDs. If someone bypasses hum and pushes directly to GitHub, export refuses to push and reports "the remote was changed by someone other than hum" (`ErrRemoteMoved`). Stop at that point and decide whether to import that commit into hum or overwrite it.

## 7. How to verify item 18

Sunday evening:

1. Every commit on GitHub after the cutover has `Hum-Changeset: main@N` at the end of its message, and the committer is the identity configured in step 1.
2. Pick a few at random: the `main@N` returned by `hum resolve-git hum <commit ID>` matches the trailer.
3. `git ls-remote https://github.com/airingursb/hum.git main` equals `head` in the result of the last export job.
4. `hum audit verify` passes.

## 8. Going back to GitHub

GitHub always has the full history up to the last export, so going back means: export once, say "back to GitHub" in the group chat, and everyone goes back to pushing to GitHub directly. Changes merged in hum after the last export reach GitHub with one export, so nothing is lost.

## Rehearsal (do once before the cutover)

Same machine, different repo name:

1. `humd repo create hum-rehearsal --export-remote <an empty private repo, or a bare repo on the server at /var/lib/hum/git/rehearsal.git>`.
2. Import `airingursb/hum` per step 4, but with `--to /hum-rehearsal/`.
3. One person changes a file and merges per step 5; export to the rehearsal remote per step 6.
4. Verify per step 7; export once more and confirm the commit IDs are unchanged and the remote has no new commits.
5. Delete the rehearsal remote. Leaving `hum-rehearsal` in hum does no harm.

In the early hours of 12-19 this runbook was rehearsed once on a local machine (humd from #49, CLI from `siyao/cli-patch`, source repo the 58-commit mainline history of `siyao/cli-patch`, GitHub replaced by a local bare repo): imported 58 commits and verified 11,342 files with no differences; the README read via `hum cat` matched git byte for byte; wrote and merged one change with a key issued per step 3; the export pushed as a fast-forward, with this person as author, hum as committer, and `Hum-Changeset: main@2` at the end of the message; exporting again produced no new commits; ops log verification passed. The three problems found in the rehearsal are fixed: import and export all failed when the `HUM_GIT_WORKDIR` directory did not exist (#49); `hum resolve-git` only accepted full 40-character commit IDs (#54); step 3 issued keys without `--principal` and author, so keys were recorded under the admin (this runbook).

At noon on 12-19 it was rehearsed again on the server to be used for the cutover, with a real private GitHub repo (imported into `/hum-rehearsal/`, exported to a local copy of GitHub main): fetched the private repo with the token, verified 4 commits and 105 files with no differences; after writing and merging one change, the export was a fast-forward, with hum as committer and the trailer at the end of the message; exporting again produced no new commits; `hum resolve-git` found commits by 7-character short ID; ops log verification passed. Pushing a temporary branch to GitHub with the token and deleting it was also tried.

`deploy/smoke.sh` runs a scaled-down version of this in containers on every CI run (create a small git repo, import, change one thing, export, verify it is a fast-forward). The rehearsal mainly verifies the GitHub part: credentials, network, private repo.
