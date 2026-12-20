# 18. Open source

> Note on the public version: the original section 18.5 related only to the original internal background and is not in the public version.

**hum plans to be open source under Apache-2.0, in the repo `github.com/airingursb/hum` (currently private). From the start, the core depends on nothing internal to any particular organization. Each adopter's adapter belongs to the adopter, who decides whether to open-source it.** The spec, merge golden answers and test repos taken from CarterT27/scion keep their notices per Apache-2.0. Lit is AGPL-3.0: hum borrows only ideas from it, not a single line of code.

## 18.1 License: Apache-2.0 proposed

| Option | What it means for hum | Conclusion |
|---|---|---|
| Apache-2.0 | Same license as CarterT27/scion, so reusing its spec, golden answers and test repos is easiest: keep its copyright notice, credit it in the NOTICE file, and mark what changed in modified files. It includes a patent grant: contributors license related patents to all users, and the license ends automatically for anyone who starts patent litigation. Allows others to write closed-source adapters internally | Proposed |
| MIT | Shorter and more permissive, but no explicit patent grant. Reusing Apache-2.0 assets still requires keeping notices per Apache-2.0, and two licenses in one repo are harder to explain | Not chosen |
| AGPL-3.0 (used by Lit) | If a modified version is offered over a network, the source must be given to users. Adds a compliance concern for organizations that want to self-host and write internal adapters | Not chosen |

What Apache-2.0 requires:

- Put `LICENSE` (full text) and `NOTICE` (what was reused from CarterT27/scion and its copyright line) at the repo root.
- One license line at the top of every source file (SPDX form: `// SPDX-License-Identifier: Apache-2.0`), with CI checking for missing ones.
- Files taken from CarterT27/scion and modified carry a header saying "modified from file X of CarterT27/scion, and what changed".

**What was taken from other projects, and how it is credited**:

| Source | License | What | Where in hum | Credit |
|---|---|---|---|---|
| CarterT27/scion | Apache-2.0 | Spec `SPEC.md` (about 1,800 lines, language-neutral): write ordering and consistency, merge state machine, anti-probing, purge flow, failure classes | `docs/spec/`, adapted to hum's data model (interval tables, no stored directory objects) | NOTICE + file header naming the source |
| CarterT27/scion | Apache-2.0 | Text three-way merge rules `line-diff3-v1` and 90 golden answers | `testdata/golden/` | Keep the original license file and notice |
| CarterT27/scion | Apache-2.0 | Rules for exporting to git commits (`docs/git-gateway.md` section G4, design only) | Export rules doc | NOTICE + note in the doc |
| CarterT27/scion | Apache-2.0 | git edge-case repo `corpus/git/` (synthetic repo + 2 small real repos, each with its license) | `testdata/` | Keep each license |
| CarterT27/scion | Apache-2.0 | Load test scripts `benchmark-git.py`, `benchmark-scaling.py` | `scripts/bench/`, calls switched to `hum` | File header naming the source and what changed |
| openscion | MIT or Apache-2.0 | Failure soak test approach (method only); its append-only JSON-lines audit log format is a useful reference | Soak test in section 17 | Credit the idea in the design doc; no code copied |
| Lit (nervosys/Lit) | AGPL-3.0 + commercial license | Ideas only: CLI defaults to JSON, error codes with next-step commands, structured conflicts, built-in MCP, declaring scope when opening a draft, merge mode per path, ops log hash chain, keys like role cards | — | **Do not read its source to write hum**, only its docs; the design doc states which ideas it inspired (courtesy, not a license requirement) |

## 18.2 Repo layout and daily development

The repo directories are split by owner (section 19.3 has the full table): `api/openapi.yaml` (API definition), `cmd/humd/`, `cmd/hum/`, `internal/{core,merge,api,auth,events,store,gitbridge,audit}/`, `migrations/`, `deploy/` (docker compose), `testdata/golden/`, `tests/e2e/`. Before going public, add `docs/`, `scripts/bench/` and the files in 18.3.

| What | How |
|---|---|
| Time | All three people work only on weekends, on their own time |
| Machines and accounts | Each uses their own machine and personal GitHub account; commit author uses a personal email |
| Reference material | Public only: CarterT27/scion, openscion, Lit's docs, Anthropic's public articles |
| CI | The GitHub repo's built-in CI: build, `go vet`, unit tests, format check, license header check, dependency license check (the test layers in section 17) |
| "No internal names" check | The hum repo must not contain any deployer's internal package names or internal domains (section 1.5). The list itself may be a deployer's internal information, so it does not go in the public repo; it runs in each person's local pre-commit check (proposal). Guard tests in the public repo only check generic boundaries: hum core packages must not be reverse-depended on by adapters, and must not import private modules outside the repo |
| External contributions | After going public, every commit must carry `Signed-off-by` (DCO: the contributor declares they have the right to submit the code), lighter than signing a contributor license agreement (proposal) |
| Security vulnerabilities | Put `SECURITY.md` at the repo root, collect vulnerabilities through GitHub's private reporting, and disclose after the fix |
| Releases | Version numbers start at 0.x, following semantic versioning (major version change = incompatible changes); API paths carry `v1`, and within v1 changes are add-only; each release ships `humd` and `hum` binaries and container images, with release notes |
| Adopter adapters | Live in the adopter's own repo; they depend on released hum versions (Go module or image) and do not appear in the hum repo |

## 18.3 Public docs to write

| Doc | Content | Matching part of this design |
|---|---|---|
| README | What it is, how it relates to git, when not to use it (Anthropic's original article also says such systems are "by no means a suitable replacement for git in general"), a `docker compose` quick start; use made-up scenarios | Sections 1, 3 |
| Design docs | Data model, writes and merges, reads, git bridge, permissions and audit, review, events | This directory, mainly sections 4-9 and 12-15 |
| Spec | Based on CarterT27/scion's SPEC.md, adapted to hum's data model, with credit | Sections 6, 7 |
| API docs | Generated from `api/openapi.yaml`; error code table and next-step commands for each code | Section 9, `docs/errors.md` |
| Deployment and operations manual | How to configure PG, object storage, backups, restore drills, monitoring | Section 16 |
| Adapter guide | How to exchange keys, subscribe to events, verify signatures; with a made-up minimal adapter example | 15.4-15.7 |
| Contributing guide, code of conduct, `SECURITY.md` | How to open PRs, DCO, code style, how review works | — |
| `LICENSE`, `NOTICE`, source file license headers | See 18.1 | — |

**Public docs contain no real data from any deployer**: repo names, statistics, internal system details, people's names, ticket numbers, internal links, and security weaknesses like tokens are never written; examples are all made up. The README is factual, does not exaggerate, and does not put down other open-source projects.

## 18.4 What hum core uses, and what each adopter adds

From the first line of code, hum does not depend on any particular organization's internal infrastructure. When an organization plugs hum into its environment, common internal infrastructure maps to hum like this:

| Common inside an organization | hum core | Only in the adopter's adapter or deployment |
|---|---|---|
| Single sign-on (an identity service confirms who someone is and which groups they belong to) | Access keys issued by hum itself; OIDC later | The adapter exchanges an organization login ticket for a hum key (15.7) |
| Session write tickets, machine keys | Short-lived session keys, long-lived service keys | The adapter issues keys based on the organization's session registry; machine keys map to service keys |
| A particular cloud's object storage client | S3 API; a local directory or MinIO for development | Configure your own object storage address at deployment |
| Internal background job framework (advisory locks + leases) | A small built-in lease implementation, in PG | — |
| Internal transaction wrapper | Written directly with pgx | — |
| A schema in a shared business database | Built-in table creation (goose migrations); the deployer provides a PG database | The deployer decides between a shared database and a dedicated instance |
| App credentials for the original git host | Export to any git remote: plain git push, checking the remote branch head before pushing | Only during migration: import old history, shadow reconciliation, push back within the rollback window after cutover (sections 12, 20) |
| Message queue for "something changed in the database" wakeups | Outbox event table + webhooks + pull by cursor | The adapter subscribes to events |
| Borrowing the code host's merge requests as review UI | hum does review itself (CLI in v0.1, web later) | The adopter's AI review program switches to calling the hum API |
| Internal metrics and alerting platform | OpenTelemetry metrics, structured logs | The deployer converts to its own metrics format; alerts still go through its own platform |
| Encrypted config center | Environment variables, config files | The deployer keeps keys and connection strings in its own config center |
| Internal commit gates | The hum repo's own CI (18.2) | The adapter repo runs the deployer's own gates as usual |
| Internal API registry | The source of the API definition is `api/openapi.yaml` in the hum repo | The deployer decides whether to register a reference in its own registry |
| Internal web framework, codegen, service creation platform | Go standard library `net/http` | The deployer deploys hum with its own build and release platform |
| Instant message notifications, builds, session registry, task system | Only sends events | The adapter subscribes and sends notifications, triggers builds, resumes sessions, creates tickets (15.9) |
| The organization's own confidentiality levels | Generic directory confidentiality levels (public / internal / restricted) | The adapter maps its own levels onto them (15.10) |

## 18.6 Checklist before going public

| # | What to check |
|---|---|
| 1 | Clean commit history: no deployer's internal names, internal links, tokens or data. If not clean, squash into a single initial commit before going public |
| 2 | `LICENSE`, `NOTICE` and license headers on every source file are complete; CarterT27/scion asset notices are all present |
| 3 | All third-party dependency licenses are compatible with Apache-2.0 (checked in CI); not one line of code from Lit |
| 4 | The docs in 18.3 are complete, and an outsider can follow the README to get it running |
| 5 | Name: check domains (e.g. hum.dev, gethum.dev) and whether hum is registered as a software trademark in various regions; npm already has a small CLI hum-cli, and NuGet and the Rust package registry have small projects with the same name; check whether the command name collides (appendix A.3) |
| 6 | The local "no internal names" check has run once with zero hits |
| 7 | `SECURITY.md` and the private vulnerability reporting entry are set up |
