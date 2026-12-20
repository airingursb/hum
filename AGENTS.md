# AGENTS.md

Rules for agents (Claude Code, Codex, etc.) and people working in this repo. `CLAUDE.md` is a symlink to this file; edit only this one.

## What hum is

A versioned file store for agents, for both code and docs: content is stored once on the server, people and many agents write to it at the same time, and every change is versioned. Server `humd`, CLI `hum`, written in Go. See [README.md](./README.md) for the layout and how to run it.

## Read before you start

1. [README.md](./README.md): layout, how to build.
2. [docs/design/](./docs/design/): the design doc; read the section for whatever part you are changing.
3. [docs/DECISIONS.md](./docs/DECISIONS.md): decided and open trade-offs. When it conflicts with the design doc, the decided DECISIONS entries win.

## Change rules

- **Change the API definition first**: to change the API, change `api/openapi.yaml` first, then the code.
- **Schema changes only add new migrations**: do not edit files in `migrations/` that are already merged into main. To change tables, add a file with the next number, with both Up and Down.
- **Error codes agree in three places**: `internal/apierr/codes.go`, `ErrorCode` in `api/openapi.yaml`, and `docs/errors.md`. A new code goes in all three.
- **Change the design, change the docs**: if behavior no longer matches the design doc, update the matching section of `docs/design/` in the same commit, or add an entry to `docs/DECISIONS.md`.
- **Run before committing**:
  ```sh
  gofmt -l .          # should print nothing
  go vet ./...
  go build ./...
  go test ./...
  ```
  If you changed `api/openapi.yaml`, also run `npx @redocly/cli lint api/openapi.yaml`.

## Commit messages: Conventional Commits

Format:

```
<type>(<scope>): <one line saying what was done>

<body: why the change was made, optional>

<footer: references, breaking change notes, Co-Authored-By, optional>
```

- **Types**: use only these:

  | Type | Use for |
  |---|---|
  | `feat` | New feature |
  | `fix` | Bug fix |
  | `docs` | Docs only |
  | `refactor` | Refactoring with no behavior change |
  | `test` | Adding or changing tests only |
  | `perf` | Performance |
  | `build` | Build, dependencies, `go.mod` |
  | `ci` | CI config |
  | `chore` | Other chores |

- **Scope** says which part changed, using the directory name: `api`, `core`, `merge`, `store`, `gitbridge`, `audit`, `events`, `auth`, `cli`, `humd`, `migrations`, `deploy`, `design`. If the change spans several parts, omit the scope.
- **Subject** in English, lowercase first letter, imperative mood (`add`, not `added`), no trailing period, at most 72 characters.
- **One commit does one thing**. If you changed an API and also fixed an unrelated bug on the side, split it into two commits.
- **Breaking changes** add `!` after the type and a footer `BREAKING CHANGE: <what changed, how to migrate>`.
- Commits written by an agent end with a `Co-Authored-By:` line naming the model.

Examples:

```
feat(core): reject merges whose base is older than the retention window
fix(store): keep path_versions intervals closed on rename
docs(design): describe retention reclaim in 6.13
build: pin goose to v3.22.1
feat(api)!: rename BASE_TOO_OLD to BASE_EXPIRED

BREAKING CHANGE: clients matching on BASE_TOO_OLD must switch to BASE_EXPIRED.
```

## Splitting work with issues

Several people, each with their own agents, write this repo at the same time. The most likely accident is two sides doing the same thing, or changing the same directory. The rules below prevent that.

### One issue per task

- Every task starts with an issue that says what to do, which design section it maps to, and what counts as done. Small things that take minutes, like typos and formatting, can skip this.
- Issues use labels for ownership, matching the directory ownership in design 19.3:

  | Label | Owner | Directories |
  |---|---|---|
  | `core` | Server core | `cmd/humd/`, `internal/core/`, `internal/merge/` |
  | `access` | Access layer and client | `cmd/hum/`, `internal/api/`, `internal/auth/`, `internal/events/`, `internal/client/`, `internal/mcpserver/` |
  | `storage` | git bridge, storage, deployment, testing | `internal/store/`, `internal/gitbridge/`, `internal/audit/`, `migrations/`, `deploy/`, `tests/e2e/`, `testdata/`, `tools/` |
  | `contract` | All three together | `api/openapi.yaml`, `migrations/0001_init.sql`, the interfaces in `internal/core/*.go`, `docs/errors.md`, this file |

- All issues for a version hang under a milestone of the same name (e.g. `v0.1`). Large issues split into sub-issues under the parent issue.

### Check three places before you start

Same for people and agents; run this before starting:

```sh
gh issue view <number>              # is anyone assigned, does any comment say someone is on it
gh pr list --state open             # is any PR working on the same part, including draft PRs
git fetch && git branch -r          # is any branch working on the same part (branch names include the issue number)
```

Claim it only if nobody is working on it in any of the three places. **If you find someone has already done part of it, stop and say so in the issue; do not write another version.** In that situation an agent must stop and tell a person, and must not decide on its own to rewrite, merge or discard someone else's code.

### Claiming and letting go

- Claim: set yourself as assignee (`gh issue edit <number> --add-assignee @me`), and leave a note in the issue: "Starting on this, branch `<branch name>`".
- Once started, push the branch and open a draft PR early (`gh pr create --draft`), with `Closes #<number>` in the body. Others can see from the PR list who is doing what and how far along it is.
- If you stop halfway: say in the issue how far you got and whether the branch stays, then remove yourself as assignee.
- Do not claim too many issues at once: keep one or two in progress and leave the rest for others.

### Work owned by others

- Do not do an issue someone else has claimed. If you want to help, ask in that issue first and start only after they agree.
- Unclaimed issues labeled for someone else: say so in the issue first and wait for their reply. When weekend time is tight, if they have not replied in 2 hours you may start, and say so in the issue.
- Temporary stand-ins for someone else's part needed for integration (e.g. a fake server, stub code) go in your own directory or test files; do not write real implementations in their directory.
- If you find you need to change someone else's directory: @ them in the relevant issue, say what you want to change and why, and change it only after they agree, or ask them to change it.

### Changing the shared contract

The `contract` files (API definition, schema, core interfaces, error codes, this file) are used by all three people:

- A separate PR, not mixed with feature code, with the `contract` label.
- It can merge only after both other people approve.
- Merge into `main` first, then rebase your branches onto it. Do not change the contract on the side in a feature branch.

## Branches and merging

- **`main` only takes changes through PRs**: no direct pushes, no force pushes. Before merging, CI must be green and at least one other person must approve (contract changes need both other people).
- **Branch names** are `<person>/<issue number>-<what>`, e.g. `airing/12-merge-config`, `siyao/20-api-idem`. One branch and one PR per issue; a PR closes only its own issue.
- **Branch from the latest `main`**. To stack on someone else's unmerged PR, set your PR's target branch to that branch and say "stacked on #<number>" in the body; once that PR merges into `main`, change the target back to `main`.
- **Merge with Squash and merge**: a PR becomes one commit on `main`, and the commit subject is the PR title. So PR titles also follow Conventional Commits, ending with `(#<PR number>)`.
- **Your own branches** can be rebased and `git push --force-with-lease`d; **do not push to other people's branches**. Comment on the PR if you disagree, or open your own branch.
- **Delete branches once merged**. For draft PRs untouched for several days, ask in the PR whether they are still wanted.
- **Integration branches** (e.g. `<person>/integration`) are only for combining several unmerged PRs to try them together. Do not add new code to them, and do not merge them into `main`.

## Never put in the repo

- Secrets, tokens, keys, `.env`.
- Any company's or employer's internal data: internal system names, internal domains, statistics, coworkers' names, original text of internal documents. Data generator scripts contain only generic generation logic, with scale parameters passed on the command line.
- Code copied from other projects. You may borrow ideas, but do not copy code. Third-party test data used as-is must keep its license notice (e.g. the Apache-2.0 cases in `testdata/golden/`).
