# 11. User flows

This section walks through "one change from start to production" and shows what each role does at each step and what the hum platform does behind the scenes. First the main swimlane diagram (11.1), then the branches (11.2), and finally a full example of a real change with commands and responses (11.3).

The roles are generic:

- **Person**: edits code in a terminal or editor, and also reviews and makes the calls.
- **Local agent**: Claude Code, Codex and the like, running on the person's computer and accessing hum through the `hum` CLI or `hum mcp` (which wraps hum reads and writes as MCP tools for agents).
- **Cloud agent**: runs in a sandbox with no key inside; the adopter's adapter (a small piece of glue code the adopter writes that exchanges keys and subscribes to events, see section 15) talks to hum on its behalf.
- **CI / build**: the pipelines for checks, builds and releases, subscribed to hum events.
- **hum platform**: the server humd, with data in PG (PostgreSQL) and file content in object storage.

Who these roles are at an adopter is written in the "adopter example" notes below.

## 11.1 Main swimlane diagram

"Green line" (`main-green`) means the latest mainline version that passed checks. Items marked "later" only exist after v0.1 (sections 19 and 20).

### One change by a local agent

The diagram below is the most common path: a person issues a key for their own agent; the agent opens a draft, reads, edits and writes; after merge an event is sent. The seven steps are separated by notes spanning the whole diagram.

```mermaid
sequenceDiagram
    actor H as Person
    participant A as Local agent
    participant C as hum CLI / hum mcp
    participant D as humd server
    participant PG as PG
    participant S3 as Object storage
    participant E as Event subscribers (CI / build, adapter)

    Note over H,E: Step 1 Start: open a draft, get a key
    H->>C: hum key create --paths … --can-merge=false (issue a just-enough key for your own agent)
    C->>D: POST /keys
    D->>PG: Write access_keys (stores only the key hash)
    A->>C: hum draft new --paths … (with this session key)
    C->>D: POST /drafts
    D->>PG: Verify key, check permissions on the path scope, record base (v0.1 defaults to latest mainline)
    D-->>A: Draft id + active-change hints active_changes
    Note over A: Decide whether to wait for the other side, stack on their draft, or edit other files first

    Note over H,E: Step 2 Read: fetch files on demand
    A->>C: hum_read by line range, or hum checkout --profile
    C->>D: GET /files (at a fixed version, can ask for only some lines)
    D->>PG: Check permission first, then look up the interval table by version
    D->>S3: Large files: sign a download URL valid for 5 minutes
    D-->>A: Content + hash, X-Hum-Seq response header, plus hints on which files other drafts are also changing
    Note over A: Note the version read

    Note over H,E: Step 3 Edit: change locally, run tests
    Note over A: Edit files, run tests (same if a person edits in their editor)

    Note over H,E: Step 4 Write: write into the draft, any number of times
    A->>C: hum write (each file carries its base hash base_blob)
    C->>D: POST /drafts/{id}/uploads:check, then upload missing content
    D->>S3: Uploaded content goes into this draft's staging area
    C->>D: POST /drafts/{id}/changes (with expected_rev and each file's base_blob)
    D->>PG: Check scope, rev, base hash and path rules; create a new rev, record provenance
    alt Base hash does not match
        D-->>A: 409 BASE_MISMATCH, read again and rewrite
    else Everything matches
        D-->>A: New rev
    end

    Note over H,E: Step 5 Before merge: review and checks
    opt Later
        E->>D: Use a read-only key to fetch this rev's snapshot and run checks; attach results as attestations
        H->>D: Look at the diff and attestations per rev; approve or request changes
    end
    Note over D: v0.1 only checks whether the key can merge on its own

    Note over H,E: Step 6 Merge: no queue, no repo lock
    A->>C: hum submit
    C->>D: POST /drafts/{id}/merge
    alt Key cannot merge on its own
        D-->>A: 403 MERGE_NOT_ALLOWED
        A->>H: Ask someone with merge permission to run hum submit draft --rev rev
        H->>D: hum submit draft --rev rev
    end
    D->>PG: Check case collisions and file/directory conflicts; three-way merge or append-only per file
    D->>PG: In the same transaction, compare-and-swap to main@N+1; write changeset, audit record, pending event
    alt Merge fails
        D-->>A: 409 MERGE_CONFLICT (structured conflict)
        Note over A: hum sync → hum resolve → hum submit again
    else Merge succeeds
        D-->>A: 200, seq = N+1
    end

    Note over H,E: Step 7 After merge: checks, release or roll back
    D->>E: Event changeset.merged (pushed by webhook, or pulled with GET /events)
    opt Later
        E->>D: Use a read-only key to fetch the snapshot of main@N, build and release; results flow back
        Note over D: Advance the green line when checks pass; on failure, auto-bisect and create a revert draft per config
        D-->>A: Conflict and failure events go back to the original session to fix
        D-->>H: Notifications of failed checks and reverts
    end
```

### One change by a cloud agent

The cloud agent's sandbox holds no key. The adapter opens drafts, writes and merges in the name of this session.

```mermaid
sequenceDiagram
    participant CA as Cloud agent (no key in the sandbox)
    participant AD as Adopter's adapter
    participant D as humd server
    participant S3 as Object storage
    participant CI as CI / build

    Note over CA,CI: Step 1 Start
    AD->>D: Open a draft in the name of this session (the adapter holds the session key)
    D-->>AD: Draft id + active-change hints
    Note over CA,CI: Step 2 Read
    D->>S3: Later: filter by session permissions, build a snapshot bundle
    AD->>CA: Hand it the snapshot bundle, or read on its behalf through the adapter
    Note over CA,CI: Step 3 Edit
    Note over CA: Edit code, run builds and tests
    Note over CA,CI: Step 4 Write
    CA-->>AD: Platform collects the changes and test results
    AD->>D: Write into the draft in the session's name
    Note over CA,CI: Step 5 Before merge
    AD->>D: Later: attach test results as attestations
    Note over CA,CI: Step 6 Merge
    AD->>D: Request the merge on its behalf
    D-->>AD: Send draft.conflict on conflict
    AD->>CA: Conflict message continues in the original session
    Note over CA,CI: Step 7 After merge
    D->>CI: changeset.merged, then the same as for a local agent
```

### What each role does at each step

The details of the two diagrams above are listed here step by step. A role not listed has nothing to do at that step.

**Step 1 Start: open a draft, get a key**

- Person: takes the task; issues a just-enough key for their own agent: `hum key create --paths … --can-merge=false`. To edit personally, `hum draft new`. Adopter example: take a task in the adopter's task system, and the adapter issues a key for this session.
- Local agent: `hum draft new --paths …` with the session key; reads the active-change hints and decides whether to wait for the other side, stack on their draft, or edit other files first.
- Cloud agent: no key in the sandbox; the platform (or the adapter) opens a draft in the name of this session. Adopter example: a sandbox session started by the adopter's own automated development pipeline.
- hum platform: verifies the key; records the base (v0.1 defaults to latest mainline, see D3 in docs/DECISIONS.md); checks permissions on the path scope; returns active-change hints.

**Step 2 Read: fetch files on demand**

- Person: `hum checkout --profile …` checks out the directories to change and their dependencies; opens the editor.
- Local agent: `hum_read` by line range, or `hum checkout --profile`; notes the version read.
- Cloud agent: gets the snapshot bundle the platform hands it (filtered by session permissions, later); or reads through the adapter.
- hum platform: checks permission before giving content; reads at a fixed version, with `X-Hum-Seq` in the response; also tells you which files other drafts are changing.

**Step 3 Edit: change locally, run tests**

- Person: edits in the editor, runs tests; with the local git shell, `git diff` and IDE change markers work as usual (later).
- Local agent: edits files, runs tests.
- Cloud agent: edits code, runs builds and tests.

**Step 4 Write: write into the draft, any number of times**

- Person: `hum write -m "…"`; to change more, edit and write again, creating a new rev.
- Local agent: `hum write`, each file with its base hash; on `BASE_MISMATCH`, read again and rewrite.
- Cloud agent: when done, the platform collects the changes and writes them into the draft in the session's name, together with test results.
- hum platform: checks scope, rev, base hash and path rules → creates a new rev, records provenance; old approvals on touched files are voided.

**Step 5 Before merge: review and checks**

- Person: reviews others' drafts: looks at the diff and attestations per rev, approves or requests changes (later).
- Local agent: attaches results of checks run locally to the rev as attestations (later).
- Cloud agent: attaches test results as attestations (later).
- CI / build: for directories with pre-merge checks, uses a read-only key to fetch this rev's snapshot (or the draft preview branch, section 12), runs checks, and attaches the results as attestations (later).
- hum platform: decides who must approve per `review.yaml`; directive comments do not count as "comment-only changes" (later). v0.1 only checks whether the key can merge on its own.

**Step 6 Merge: no queue, no repo lock**

- Person: `hum submit`. When an agent's key cannot merge on its own, the person merges for it: `hum submit <draft> --rev <rev>`.
- Local agent: `hum submit`; on `MERGE_CONFLICT`, `hum sync` → `hum resolve` → `hum submit` again.
- Cloud agent: the adapter requests the merge on its behalf; conflict messages continue in the original session.
- hum platform: case collision and file/directory conflict checks → three-way merge or append-only per file → rescan auto-merged content for secrets, send high-risk directories back to review (later) → compare-and-swap → `main@N+1`; write the audit record.

**Step 7 After merge: checks, release or roll back**

- Person: gets notified of failed checks or reverts and fixes them.
- Local agent: conflict and failure events go back to the original session to fix.
- Cloud agent: same as the local agent.
- CI / build: subscribes to merge events, uses a read-only key to fetch the snapshot of `main@N`, builds and releases; results flow back to the platform (later). Adopter example: the adopter's build and release pipeline; whether it can fetch code from a source other than git must be confirmed first (12.10).
- hum platform: sends events (written to the pending events table first, then pushed by webhook and available to pull from `/events`); advances the green line when checks pass; on failure auto-bisects and creates a revert draft per config (later).

> What works end to end in v0.1 is steps 1, 2, 3, 4, 6 and the "send events" part of step 7: open a draft (with active-change hints) → read → write → merge (three-way merge, append-only) → send events, push webhooks. Review and checks in step 5, build results flowing back in step 7, advancing the green line, auto-bisect and revert, and snapshot bundles for cloud sandboxes all come later (sections 19 and 20). In v0.1 the only form of "needs a person to review" is: issue the key so it cannot merge on its own, and have someone with merge permission run `hum submit`.

## 11.2 Branches: how each case goes

### 1. Conflicts: at write time and at merge time

**At write time** (`BASE_MISMATCH`): the base hash an agent sends when writing a file does not match the one in the draft's current view (it holds stale content).

1. The whole batch of writes is rejected and the current hashes are returned; nothing is half written.
2. The agent reads again with `hum cat <path> --ref draft/<draft>`, edits based on the new content, and runs `hum write` again.

**At merge time** (`MERGE_CONFLICT`): a change someone else merged first touched the same spot in the same file as this draft.

1. The draft goes into "conflicted", the platform sends a `draft.conflict` event and returns a structured conflict (which file, which lines, what it was, what each side changed it to, which resolutions are available) and the next command. Conflicts do not queue on the server; they go back to the session that wrote them.
2. If the session is still alive: the agent follows `next`: `hum sync` (move the base to the latest, merge what can be merged) → `hum resolve` (pick `--take draft` (keep the draft's) / `--take target` (keep mainline's) for each, or `--take file` to give resolved content; for the names of the three sides see D9 in docs/DECISIONS.md) → `hum submit`.
3. If the session has ended: the adapter handles it from the event. Adopter example: if the session is still alive, post a message continuing the original session; if it has ended, create a "fix conflict" task in the adopter's task system for the draft author.
4. Active-change hints at start avoid some of this up front: if you see someone else changing the same file, wait for them to merge or stack on top of them.

### 2. Not enough permission

1. **When opening a draft**: if the declared path scope includes paths the key does not cover, it fails at once with 403 `PATH_FORBIDDEN`, and `details` says which path, which op is missing, and which paths the key covers now. Better than finding out halfway through writing.
2. **When writing**: writing outside the draft scope gives 422 `OUT_OF_DRAFT_SCOPE`; inside the scope but not allowed by the key gives 403 `PATH_FORBIDDEN`. For the former, `hum draft scope --add` yourself (it rechecks permissions); for the latter, ask someone.
3. **When merging**: if the key cannot merge on its own, 403 `MERGE_NOT_ALLOWED`, and `next` says "ask someone with merge permission to run `hum submit <draft> --rev <rev>`". In v0.1 the draft state does not change (see D11 in docs/DECISIONS.md).
4. **When reading**: subdirectories you have no permission for simply do not appear in listings; files in restricted directories return 404, without revealing whether they exist.
5. Permissions are always judged by the **current** rules, not the rules when the draft was opened: if permissions are taken away after opening a draft, further writes and merges are rejected.

### 3. Base too old

1. A draft has been open a long time and mainline has moved far ahead (the limit is configured by number of versions or days); merge returns 409 `BASE_TOO_OLD`. Reasons: with a large gap, three-way merge is slow, more content is auto-merged, and what the reviewer saw is no longer what will be merged. In v0.1 this code is defined first with no threshold by default (effectively off); the threshold is set after seeing how far behind drafts really get (see D10 in docs/DECISIONS.md).
2. The agent runs `hum sync`: move the base to the latest (or the green line), merge what can be merged, and what cannot becomes a conflict (go to card 1).
3. sync creates a new rev; old approvals on touched files are voided and must be approved again (later).
4. Run `hum submit` again.

### 4. Checks failed (later)

**Pre-merge checks**: the directory is configured with "run checks before merge".

1. CI uses a read-only key to fetch a snapshot of the draft's current rev (or the draft preview branch) and runs checks.
2. Results are attached as attestations to (draft, rev, base version). If they failed or attestations are missing, merge returns 409 `CHECKS_REQUIRED`.
3. The agent fixes it and writes a new rev; old attestations no longer count (they are bound to the old rev), and checks run again.

**Post-merge checks**: mainline fails checks at `main@N`; the last success was `main@M`.

1. The green line stays at M and does not advance; newly opened drafts are still based on M by default and are not affected.
2. Auto-bisect: run at the midpoint only among changesets between M and N that touch paths this check cares about, and find the first bad one.
3. Per directory config: automatically create a revert draft and merge it (on by default only for changesets written by agents), or just notify the author and the original session to fix it.

### 5. Needs review by a person (later; v0.1 below)

1. Each file the draft touches looks up rules in `review.yaml`; when several match, the strictest wins. Doc-only and comment-only changes can pass automatically, but directive comments like `//go:generate`, `@ts-ignore` and `eslint-disable` count as logic changes and do not pass automatically.
2. If approvals are incomplete, merge returns 409 `REVIEW_REQUIRED`; `hum review status` shows who is still missing.
3. Reviewers look at the diff and attestations per rev and run `hum review approve --rev`. Approvals are bound to the rev and the file hashes at that time: any later write voids approvals on the files it touches, so nothing gets "approved and then quietly changed".
4. Directories marked `human_only` accept only approvals from people. For directories that need review by a person and high-risk directories, if any auto-merge happens at merge time, the draft goes back to review.
5. **v0.1**: there is no review API. For anything that needs a person's eyes, issue the agent's key so it cannot merge on its own; the person looks at the draft (`hum diff <draft>`) and runs `hum submit` themselves.

### 6. Rolling back

1. **Undo one change** (later): `hum revert main@N` creates a revert draft whose content reverses N's changes. It merges as usual, mainline gets one more changeset, and history is not rewritten. If someone changed the same spot after N, the revert draft will have a conflict; handle it per card 1.
2. **Automatic revert** (later): see the post-merge checks in card 4.
3. **Mainline is broken and writes must stop** (later): an admin freezes the line, and all writes return 423 `FROZEN`; unfreeze when it is dealt with.
4. **Move a whole repo back from hum to the original platform**: only possible in the rollback window after cutover; steps in section 12 (12.9).
5. v0.1: there is no `hum revert`; open a draft by hand, write the content back, and merge.

### 7. Large files

1. Up to 1 MB: content goes directly in the write request.
2. 1 MB to 100 MB: `hum write` first asks whether this draft's staging area is missing the content (`POST /drafts/{id}/uploads:check`, uploads hang off the draft, see D12 in docs/DECISIONS.md); if missing, it streams the upload (the server computes the hash as it receives, without holding the whole file in memory), then writes by referencing the hash. MCP's `hum_write` errors above 1 MB and tells the agent to use the CLI instead.
3. Above 100 MB (later): the platform signs a 5-minute chunked direct-upload URL; the upload goes directly into the object storage staging area, and the server reads it back to verify when done. v0.1 returns 413 `TOO_LARGE`.
4. 2 GB limit per file.
5. Reading large files: returns a download URL valid for 5 minutes instead of putting it in the response body; if the hash is already in the local cache, nothing is downloaded.
6. A binary file changed on both sides is always a conflict; no merge is attempted.

### 8. The agent dies midway

1. **Dies in the middle of a request**: writes and merges are each one transaction; they either happened or did not, with no half state. The agent (or its restarted self) resends with the same Idempotency-Key; if it succeeded, it gets the original result back, with no extra rev or version.
2. **Dies between requests**: the draft is on the server, and everything already written is there. The draft's owner is a person: the person uses their own key with `hum draft show` to see how far it got, then keeps writing or merges; or the adapter hands the draft to a new session to continue (the handover API is open).
3. **Nobody looks after it**: active-change hints stop appearing after they expire (initial value 2 hours) and do not block others (this is why hum uses no hard locks). A draft expires 14 days after its last change and can be restored within 30 days of expiring.
4. **Session ends**: short-lived session keys are revoked with the session (section 13); using one after that returns 401 (`UNAUTHENTICATED` if revoked, `KEY_EXPIRED` if expired).

### 9. Two agents change the same spot, split work, try two approaches

1. **Changing the same file at the same time**: whoever opens a draft later sees the hint when opening it (acceptance checklist item 12). Nothing is blocked; both write, and at merge time it auto-merges if it can (they did not change the same spot, or the path is configured append-only); if not, whoever merges later handles it.
2. **Stacked drafts**: A changes the API definition; B writes the backend and C the frontend, both stacked on A with `--on`. A writes a new rev → B's and C's bases follow A's latest rev automatically, and conflicts go back as usual. Until A merges, B and C cannot merge (409 `STACK_NOT_READY`); if A is abandoned, B and C rebase onto mainline.
3. **Split work among sub-agents** (later): each opens a child draft, and when done `hum submit` merges it into the parent draft; then the parent merges as a whole.
4. **Try two approaches** (later): `hum draft fork` a parallel draft from some rev; keep one, abandon the other.

### 10. Background programs write directly (later)

1. Call `POST /commit` with a long-lived service key: the server creates a temporary draft → writes → auto-approves if rules allow skipping review → merges at once, all in one request.
2. Precondition: the service key has write permission on these paths in the permission rules, and the rules allow it to skip review.
3. For writes on behalf of someone (for example writing back review results), the key records who it writes for, and the changeset provenance records both.
4. Adopter example: a knowledge-base repo written by several background programs and agents together. Filing records, design registration and review result write-backs go through this path; distilled content like chat summaries, timelines and meeting notes also goes through it and stays in hum with full history. Copies whose original lives elsewhere, like snapshots of external docs and fields synced from other systems, and material registry records are proposed to go into the adopter's own database; only copies that agents must read as files go through this path, configured with "keep only the latest 1 version" (proposal, to be confirmed; for the categories see section 15.11 and D34 in docs/DECISIONS.md).

### 11. Services that still read local files (later)

1. Some services' code reads a local directory directly and cannot be changed all at once. `hum follow <prefix> <dir>` checks out by version at start, then pulls events by cursor and downloads only changed files; after a disconnect it resumes from the last cursor.
2. The followed directory is read-only; to write, open a draft.
3. Adopter example: resident services and background jobs that used to `git pull` the knowledge-base repo every few minutes switch to the follower.

### 12. People used to git

1. `hum checkout`, and the workspace comes with a local git shell (later).
2. `git commit` and create local branches locally as usual.
3. `hum write`: write the cumulative changes relative to the base into the draft.
4. `hum sync` gets the latest version, and the local git shell's HEAD moves along.
5. For the mapping between git commands and hum commands see 10.8.

## 11.3 One agent change from start to merge: full example

Scenario: hum hosts its own code (after bootstrapping on Sunday afternoon). Airing asks the local Claude Code to fix a three-way merge bug: the trailing newline at the end of a file is lost after merge. Meanwhile, peer one's agent is building the "append-only" merge strategy in the same directory. Claude Code has `hum mcp` hooked up, with a key that only allows reading and writing `/hum/internal/merge/` and `/hum/testdata/` and cannot merge on its own. CLI syntax is used below; the MCP tools map one-to-one (9.9).

```mermaid
flowchart TD
    A["Open a draft<br>Declare path scope; record based on mainline version N; return active-change hints"] --> B["Read on demand, write into the draft when done<br>Fetch only the lines needed; every write carries the base hash; the platform records provenance"]
    B --> C["Before merge<br>v0.1: if the key cannot merge on its own, hand it to a person<br>Later: directory rules decide who must approve and whether attestations exist"]
    C --> D{"Merge<br>Conflicts judged per file; no global queue, no repo lock"}
    D -->|merges| E["Three-way merge per file → compare-and-swap moves mainline → write audit record → send event"]
    D -->|conflicts| F["First merge with the per-path strategy (append-only, regenerate)<br>If it still fails, return a structured conflict to the agent; nothing piles up"]
    E --> G["After merge (later)<br>Checks, advance the green line; one-click revert and auto-bisect when something breaks"]
```

| # | Who | Does what (command) | What the platform does | Result |
|---|---|---|---|---|
| 1 | Claude Code | `hum draft new "diff3: keep trailing newline" --paths /hum/internal/merge/ --paths /hum/testdata/golden/diff/` | Verifies the key: both paths are in scope; takes latest mainline as the base (v0.1 ignores the green line, see D3 in docs/DECISIONS.md) and records `base_seq=1234`; looks up in-progress drafts | Draft `d_01JFR2`, `rev=0`. Hint: peer one's draft `d_01JFQ8` ("append-only strategy") is also changing `diff3.go` |
| 2 | Claude Code | Sees the hint, judges that the two sides change different functions in the same file, does not wait, keeps going | — (hint only, no block) | — |
| 3 | Claude Code | `hum cat /hum/internal/merge/diff3.go --ref main@1234 --lines 1-80`, then reads the test file | Checks permission before giving content; reads at a fixed version | Gets the content and hash `sha256:9f2c…`; response header `X-Hum-Seq: 1234` |
| 4 | Claude Code | Edits `diff3.go` locally, adds a set of golden test cases, runs `go test ./internal/merge/...` | — | Local tests pass |
| 5 | Claude Code | `hum write /hum/internal/merge/diff3.go --from ./diff3.go --draft d_01JFR2`, and writes the test file the same way (two files in one request) | Uploads missing content; scope, `expected_rev=0` and `base_blob=sha256:9f2c…` all match; records provenance (person airing, session and model from the key) | `rev=1` |
| 6 | Peer one's agent | At this point runs `hum submit d_01JFQ8` (changed another function at the end of `diff3.go` and added one line to `CHANGELOG.md`) | Merges | Mainline reaches `main@1235` |
| 7 | Claude Code | `hum submit d_01JFR2` | The key has no `merge` op | 403 `MERGE_NOT_ALLOWED`, `next`: ask someone with merge permission to run `hum submit d_01JFR2 --rev 1`. The agent tells Airing |
| 8 | Airing | `hum diff d_01JFR2 -H` to look at the changes, all fine; `hum submit d_01JFR2 --rev 1` | Precheck: `rev` is correct; reads mainline head 1235 and records the line's version; `diff3.go`: mainline changed it after base 1234 → three-way merge (base, mainline, draft), the two sides changed different lines → merges; the test file is untouched on mainline → use the draft's directly; case and file/directory checks pass; compare-and-swap in the transaction: mainline is still 1235 → write 1236 | 200, `seq=1236`, `auto_merged` lists `diff3.go` (auto-merged with 1235), `attempts=1` |
| 9 | hum platform | — | In the same transaction: write the changeset (provenance: person airing, session, model, draft `d_01JFR2@r1`, merged by airing), close old intervals, write new intervals, mark the draft "merged", write the audit record (with the previous record's hash), write the pending event `changeset.merged` | After the transaction commits, the event is pushed to registered webhooks; failed pushes retry with backoff |
| 10 | Export (during bootstrap) | `hum export-git /hum/ --push git@github.com:airingursb/hum.git` | Deterministically exports 1236 as a git commit (parent is the export of 1235): author airing, time is the merge time, trailers `Hum-Changeset: main@1236` and `Hum-Draft: d_01JFR2@r1`; pushes with "expected old head" | One more commit on GitHub; exporting the same history again gives exactly the same commit ids (acceptance checklist item 13) |

If in step 6 peer one had changed the same spot (the same lines of the same function), step 8 would go like this:

| # | Who | Does what | Result |
|---|---|---|---|
| 8' | Airing | `hum submit d_01JFR2 --rev 1` | 409 `MERGE_CONFLICT`: `diff3.go` lines 31 to 33, with three versions: base (`base`), draft (`draft`) and mainline (`target`, 1235, peer one's session); options `draft` / `target` / `content` (see D9 in docs/DECISIONS.md); the draft goes into "conflicted"; the `draft.conflict` event is pushed back to Claude Code's session |
| 9' | Claude Code | `hum sync d_01JFR2` | Base moves to 1235; the test file has no conflict and is kept; `diff3.go` is written with conflict markers in the workspace; draft `rev=2`, still with one unresolved conflict |
| 10' | Claude Code | Reads both sides' changes, keeps both pieces of logic, runs tests; `hum resolve d_01JFR2 /hum/internal/merge/diff3.go --take file --from ./diff3.go` (use the content resolved locally; in the API this is `take: content`) | Conflict resolved, `rev=3` |
| 11' | Airing | `hum submit d_01JFR2 --rev 3` | Mainline reaches 1236. Mainline was never locked during the whole process, and peer one is unaffected |

If the request in step 8 times out on the network: the CLI resends with the same Idempotency-Key itself, the server returns the first result directly (`seq=1236`), and mainline does not get an extra 1237 (acceptance checklist item 9). Even if Airing runs it again by hand (new process, new Idempotency-Key), the draft is already "merged", so it returns 409 `DRAFT_CLOSED` saying it is at `main@1236` (`details.merged_seq`), and it still does not merge twice: merge itself also guards against duplicates by draft state, not only by Idempotency-Key.
