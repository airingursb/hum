# 14. Review, checks and release

**Review rules live in the repo and assign approvers by directory. The hum server makes the decision, and an approval is bound to one revision of a draft. Check results are attached to revisions as "attestations". Besides mainline, hum keeps a "green line" (the latest version that passed checks). When a post-merge check fails, hum bisects to find the bad changeset and reverts it automatically, per directory config.** hum does not borrow another code host's merge request page as its review UI. hum does review itself: v0.1 uses the CLI, and a web review page comes later.

Scope for v0.1: there is no review rules file. "Review" means a draft written with a key that lacks merge rights; a person with merge rights reads the change in the CLI and then merges it (14.5). Review rules, the approvals table, attestations, the green line, post-merge checks, release lines and tags all come after v0.1 (section 19; the matching tables `approvals`, `attestations` and `pointers` are not created in v0.1, see D25 in docs/DECISIONS.md).

## 14.1 Review rules file

Each top-level directory has one `.hum/review.yaml`, versioned with the content. Changing the file itself needs admin approval (13.3).

```yaml
# /app/.hum/review.yaml (example, group names are placeholders)
rules:
  - paths: ["services/api/**", "packages/core/**"]
    owners: ["group:backend"]
    min_approvals: 1
    require_attestations: ["ci:unit"]   # a passing check must be attached to this revision
  - paths: ["**/migrations/**"]
    owners: ["group:backend"]
    min_approvals: 2
    human_only: true                    # only people count, agent approvals do not
    allow_auto_merge: false             # any auto three-way merge sends it back to review
  - paths: ["docs/**", "**/*.md"]
    auto_approve: docs_only             # docs-only changes may pass without people
  - paths: ["**/*.ts", "**/*.go"]
    auto_approve: comments_only         # comment-only changes may pass (directives excluded)
pre_merge_checks:                       # optional: run before merge, on the merged result
  - paths: ["services/api/**"]
    check: "ci:api-integration"
post_merge:                             # what to do when a post-merge check fails
  - paths: ["services/**"]
    on_failure: revert                  # revert | notify
    revert_only_agent: true             # default: auto-revert only agent changesets
green_checks: ["ci:unit", "ci:build"]   # main-green advances when these pass
```

| Field | Meaning | When several rules match one file |
|---|---|---|
| `paths` | Path globs, relative to this top-level directory | — |
| `owners` | Whose approvals count: `group:` / `user:` / `app:` (review agents use an app identity) | Each rule must be satisfied on its own |
| `min_approvals` | Minimum number of valid approvals | Each satisfied on its own (same as taking the max) |
| `human_only` | Only approvals from people count, not agents | True if any rule is true |
| `auto_approve` | `docs_only` / `comments_only`: may pass without people if the condition holds | Passes automatically only if every matching rule allows it and the condition holds |
| `require_attestations` | Which passing checks must be attached to this revision (14.6) | Union |
| `allow_auto_merge` | Whether to send the draft back to review if the server auto-merged this file at merge time (14.4) | False if any rule is false; defaults to false for `human_only` rules |
| `pre_merge_checks` | Checks to run before merge, on the merged result (14.8) | Union |
| `post_merge` | Auto-revert or only notify when a post-merge check fails (14.9) | Only notify if any rule asks for `notify` |
| `green_checks` | Which checks must pass to advance the green line (14.7) | Computed per top-level directory |

**How the decision works, step by step** (`GET /drafts/{id}/review-status` returns the result of these steps):

1. Take every file F changed by the draft's current revision r.
2. Read `review.yaml` from the **latest mainline version**, not the copy in the draft. Reason: if a draft loosens the review rules on the side, the loosened rules must not be used to review the draft itself. Decide by the current rules, the same way permissions work (13.3).
3. For each F, find the matching rules and combine them into one "strictest" requirement using the table above.
4. F passes if and only if: the auto-pass condition holds (14.2), or there are enough valid approvals (14.3). A valid approval means: the approver is in `owners`; only people count under `human_only`; **the author's own approval does not count** (proposal); and the file content recorded at approval time matches the current content.
5. All attestations F requires are present and "pass" (14.6).
6. All files pass → the draft becomes "mergeable". Otherwise it stays "in review", and the response lists who still needs to approve, which files passed automatically, and which attestations are missing.
7. At merge time, the decision at that moment is written into `changesets.approvals` as an "approval snapshot" (not part of the changeset hash), so later audits can see "these files were let through by rules".

## 14.2 Detecting docs-only and comment-only changes

- **Docs only**: every changed file matches a path with `auto_approve: docs_only` in the rules.
- **Comments only**: for TS, Go, Python and so on, use tree-sitter (a general parsing library) to parse the before and after versions into syntax trees, drop comment nodes and compare. If they match, the change is comment-only. **If parsing fails, treat it as a logic change.**

**Directive comments do not count as "comments only"** (flaw no. 6 raised by another agent, judged a real bug). The items below live in comments but change compile, lint or codegen behavior. Adding, removing or changing them counts as a logic change:

| Language / tool | Examples | What they change |
|---|---|---|
| Go | `//go:build`, `// +build`, `//go:generate`, `//go:embed`, `//go:linkname` | Which files compile, generated code, embedded files |
| TypeScript | `@ts-ignore`, `@ts-expect-error`, `@ts-nocheck` (anything starting with `@ts-`) | Turns off type checking |
| Lint tools | `eslint-disable…`, `nolint` | Turns off lint checks |
| SQL codegen | sqlc's `-- name:` | Which function is generated |
| Various codegen markers | "Generated, do not edit" markers at the top of generated files, etc. | Whether tools treat the file as generated |

- This list lives in a separate file in the hum repo and can be extended per deployment. The rule is "the comment text starts with any prefix in the list".
- **Long natural-language instructions in comments do not auto-pass either**: comments can hide prompts aimed at agents (telling an agent that reads the code to do something else). Start with a simple test: if an added comment is longer than some limit, or contains imperative sentences, hand it to a person. The exact threshold is open.
- **`comments_only` is off by default for high-risk directories**: for paths whose rule sets `human_only`, `comments_only` has no effect even if configured.
- The auto-pass result is recorded in the approval snapshot, and the review page shows "these files were let through by rules, and by which rule".

## 14.3 Approvals are bound to revisions

Section 6.6 is authoritative for the table fields (`approvals`, not created in v0.1):

```sql
CREATE TABLE approvals (
  approval_id   text PRIMARY KEY,               -- 'ap_' + ULID
  draft_id      text     NOT NULL,
  rev           int      NOT NULL,              -- revision the reviewer looked at
  reviewer      text     NOT NULL,              -- 'user:..' / 'app:..'
  key_id        text     NOT NULL,
  reviewer_kind smallint NOT NULL,              -- 1 human 2 agent
  decision      smallint NOT NULL,              -- 1 approve 2 request changes
  files         jsonb    NOT NULL,              -- {path: "sha256:..."} at approval time
  comment       text,
  created_at    timestamptz NOT NULL
);
CREATE INDEX approvals_draft ON approvals (draft_id);
```

- At approval time, record the content hash of every file.
- When the draft gets a new revision: approvals stay valid for files the new revision did not touch; for files it did touch, those approvals are void and must be given again. How: compare the file hashes recorded in the approval with the draft's current content, and drop any that differ. There is no "approved, then quietly changed" case, and a new revision does not need to go back and update the approvals table.
- An agent can be a reviewer too (for example, an agent dedicated to code review). It approves with its own app identity, and its key needs the `review` op. But `human_only` rules only count people.
- "Request changes" is not cleared automatically by a new revision: after the author submits a new revision, the reviewer must state a position again (approve, or keep requesting changes) before it stops blocking the merge (proposal).

## 14.4 Content auto-merged at merge time needs another review

Flaw no. 2 raised by another agent (judged a real bug): when a draft is approved, the reviewer saw "the change on the draft's base". If mainline changed the same file in the meantime, the server does a three-way merge or an append-only merge at merge time. The merged content **has not been seen by anyone, scanned for secrets, or checked**. What to do:

1. Whenever a file is auto-merged at merge time, rescan the merged content for secrets (13.8) and run a syntax check (for languages that can be parsed).
2. If the rules matching this file have `allow_auto_merge: false` (the default for `human_only` and high-risk directories): do not merge directly. Write the merge result as a new revision of the draft (author recorded as the hum server, source "auto-merged at merge time"), and send the draft back to "in review". Approvals for files the new revision touches are void per 14.3, so reviewers see the merged result.
3. If this file has pre-merge checks configured: rerun them on the merge result (14.8).
4. Ordinary files with none of the above: merge as usual. The changeset's `auto_merged_files` records how many files were auto-merged (not part of the changeset hash, consistent with `migrations/0001_init.sql`), the approval snapshot records which files, and the review page shows "this was auto-merged".

## 14.5 Where review happens

| Stage | Where | What it can do |
|---|---|---|
| v0.1 | CLI | The `merge` op on a key (whether it can merge by itself) is the only review switch: give an agent `hum key create --paths docs/ --can-merge=false`, and the drafts it submits cannot merge (403 `MERGE_NOT_ALLOWED`, draft state unchanged, see D11 in docs/DECISIONS.md). A person with merge rights reads the draft's changes (diff per revision) and then merges through the same API. Section 10 is authoritative for command names |
| After v0.1 | CLI + API | `review.yaml` decisions, approve and request changes (`POST /drafts/{id}/approvals`), check who is still needed (`GET /drafts/{id}/review-status`), attestations. Without merge rights, submit moves the draft to "in review". Review agents call the API directly: read the draft diff, write approvals |
| Later | Web review page | Diff by draft and by revision (per file, per line); "what changed since my last approval"; line comments; list of who should approve, by directory; attestations and check results; a merge button |

Line comments will get their own table later (draft, revision, path, line range, content, author, resolved or not). Comments are bound to a revision. When the revision changes, comments move to new positions by line number, and those that cannot move are marked "outdated" (proposal).

Adopter example: if an adopter already has its own AI code review program, switch it to read draft diffs and write approvals through the hum API (with a service key that has the `review` op). Human review later uses hum's web review page. There is no need to export drafts as preview branches and open merge requests on another code host.

## 14.6 Attestations

Adopted from another agent's analysis: check results must be first-class data, bound to "which draft, which revision, on which base version", not just a "CI is green" flag.

Section 6.6 is authoritative for the table fields (`attestations`, not created in v0.1):

```sql
CREATE TABLE attestations (
  attestation_id text PRIMARY KEY,              -- 'at_' + ULID
  subject_kind   smallint NOT NULL,             -- 1 draft rev 2 ref version 3 merge result
  draft_id       text,                          -- set when subject_kind is 1 or 3
  draft_rev      int,
  ref_id         smallint NOT NULL,             -- line the base belongs to
  base_seq       bigint   NOT NULL,             -- 1: draft base; 2: checked version; 3: main version merged onto
  check_name     text     NOT NULL,             -- 'ci:unit', 'local:go-test'
  watch_prefixes text[]   NOT NULL,             -- paths this check cares about
  status         smallint NOT NULL,             -- 1 pass 2 fail 3 error 4 skipped
  view_hash      bytea,                         -- hash of the exact content checked
  reporter       text     NOT NULL,
  key_id         text     NOT NULL,             -- key must have the 'attest' op
  self_reported  boolean  NOT NULL,             -- true = agent ran it locally
  url            text,                          -- where the logs are
  summary        text,
  created_at     timestamptz NOT NULL
);
CREATE INDEX att_draft ON attestations (draft_id, draft_rev);
CREATE INDEX att_ref   ON attestations (check_name, ref_id, base_seq) WHERE subject_kind = 2;
```

- **Two sources**: checks an agent ran on its own machine are attached when it submits the change (`self_reported = true`, submitted with a session key). Checks run by a pipeline are submitted with a build key or service key (`self_reported = false`). By default `require_attestations` only accepts pipeline reports; rules can name the checks that accept self-reports.
- **Invalidation**: when the draft gets a new revision, or its base moves (synced to a new version), old attestations no longer count but are kept as records.
- **Snapshot hash**: an attestation carries a fingerprint of the content that was checked (`view_hash`: the sha256 of all (path, content hash) pairs under `watch_prefixes`, sorted by path). hum verifies it really equals this revision (or this mainline version), to stop "went green on other code" from passing.
- Post-merge check results also go in this table: a result on some mainline version is an attestation with `subject_kind = 2` (14.9). No separate table.

## 14.7 Green line

Adopted from another agent's analysis: separate "latest merged" from "verified version".

- The green line `main-green` is not a line. It stores no changesets of its own; it is just a pointer to a mainline version, stored in the `pointers` table (`kind = 1`, section 6.3), and **only moves forward**. Advancing uses compare-and-swap on that row, so two background jobs cannot move it at once.
- Advance rule: if on mainline version main@N all checks required by `green_checks` pass, and N is newer than the current green line, move the green line to N. It does not matter if some version before N failed: N already includes the later fixes. The exact algorithm (intersect each check's valid ranges) is in section 7.10.
- An agent can open a draft based on the green line instead of the latest mainline version: if someone turns mainline red, agents already at work are not affected. The cost is a slightly older base and somewhat more conflicts at merge time. **Whether the default base is the green line or mainline is decided when the green line is built.** v0.1 has no green line: opening a draft without a base uses the latest mainline version, and passing `main-green` returns `INVALID_ARGUMENT` (see D3 in docs/DECISIONS.md). High-risk directories run pre-merge checks on the merged result either way.
- When the green line advances, hum sends a `ref.green_advanced` event (section 15).
- v0.1 has no green line and does not create the `pointers` table (D25).

## 14.8 Pre-merge checks

1. Once the draft's current revision has all approvals, and it matches `pre_merge_checks`, hum sends a `check.requested` event. The event carries no key (section 15.2): the pipeline uses its own service key to get a read-only build key scoped to "this draft, this revision" (13.1).
2. The pipeline uses that key to fetch a snapshot (the snapshot bundle from section 8, or reads by path), runs the check, and attaches the result to this revision as an attestation (`POST /drafts/{id}/attestations`).
3. If these paths are auto-merged at merge time, write a new revision per 14.4 and rerun the checks on it (or run them on the merge result and record an attestation with `subject_kind = 3`).
4. If a check fails, the draft stays "in review", and hum sends an event to notify the author and the original agent session.

Directories without pre-merge checks wait for no checks: they can merge once approvals are complete, with post-merge checks and the green line as the safety net.

## 14.9 Post-merge checks, auto bisect, auto revert

**Post-merge checks**: a merge sends a `changeset.merged` event → a subscribed pipeline uses a build key to fetch the snapshot of main@N, builds and tests → the result is written back to hum as an attestation with `subject_kind = 2` and `base_seq = N` (14.6), and a `ci.result` event is sent.

**Auto bisect** (find the first changeset that turned a check red):

1. Check P fails on main@N and last passed on main@M (M < N).
2. Candidates = changesets between M and N that **touched paths P cares about** (from the check's config, i.e. `watch_prefixes` in the attestation), sorted by version. Skip changesets that did not touch those paths.
3. If only one candidate is left → that is it. Otherwise take the middle one, k, and run P on main@k with a build key.
4. Pass → M = k; fail → N = k. Go back to step 3.
5. Once the first bad changeset X is found, send a `bisect.found` event (with X's origin: person, session, ticket).

```mermaid
flowchart TD
  S["P fails on main@N, last passed on main@M"] --> C["Candidates: changesets between M and N that touched P's paths"]
  C --> Q{"Only one candidate left?"}
  Q -->|Yes| F["Found X, send bisect.found"]
  Q -->|No| K["Take the middle k, run P on main@k"]
  K -->|Pass| M2["M = k"]
  K -->|Fail| N2["N = k"]
  M2 --> C
  N2 --> C
```

Two things to watch: flaky checks (pass sometimes, fail sometimes) can mislead the bisect, so rerun once at each boundary before concluding. "Only look at changesets that touched P's paths" assumes changes elsewhere do not affect P; cross-directory dependencies get missed, and in that case fall back to running each one.

**Auto revert**: configured per directory (`post_merge.on_failure`):

- `revert`: hum calls `POST /revert` to create a revert draft (changeset kind "revert", content is the inverse of X), merges it through the review rules, and sends a `revert.created` event. By default this is on only for changesets written by agents (`revert_only_agent`); for changesets written by people it only notifies. If the revert draft cannot merge (someone changed the same spot later), fall back to notify.
- `notify`: only notify the author and the agent session that wrote it, so they fix it.
- Both send events. An adopter's adapter can subscribe and forward the message to the original session, or open a fix ticket in its own ticket system (section 15.5).

## 14.10 Release lines, tags and releases

**Release lines**: a version that needs long-term maintenance gets a `release/<name>` line (`refs.kind = 2`, reserved in v0.1), forked from some mainline version (`refs.fork_ref_id`, `fork_seq`). A release line stores only the changes after the fork; it does not copy mainline data.

Reading a release line (another agent said "release lines will break the index", judged an overstatement):

1. Read a file: first do a point lookup in the interval table on the release line. If found, use it (including records of "deleted on the release line", proposed as an interval row with empty content). If not found, look up the file on the parent line at `fork_seq`. Both are indexed point lookups.
2. List a directory: merge the release line's result for the directory with the parent line's result at the fork. The release line overrides the parent line, and deleted entries are removed.

**Cherry-pick** (bring a mainline fix into a release line): take the change from mainline changeset X and three-way merge it onto the current head of the release line (base = before X, one side = current release line, other side = after X). This creates a new changeset on the release line, kind "cherry-pick", recorded as coming from main@X. If it does not merge cleanly, it goes to "conflicted" like any ordinary draft.

**Tags**: a tag is a row in the `pointers` table with `kind = 2` (section 6.3), named `tag/<name>`. It is unique and cannot be moved once set. Who set it is recorded in `moved_by`, and the description goes in `reason`. Creating a tag sends a `tag.created` event. On export to git, a tag with the same name is set on the matching commit.

**Releases**: hum does not manage how releases are done. It only sends events. A program subscribed to `tag.created` builds and publishes.

Adopter example: a team that used several git repos and stitched them together for releases by "bumping submodule pointers" will, after moving to hum, have those repos as ordinary directories in one tree. No more submodule bumps; the release flow only sets a tag. Places in release scripts that record git commit hashes switch to recording changeset numbers (main@N).
