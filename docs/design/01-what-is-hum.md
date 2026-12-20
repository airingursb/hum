# 1. What hum is

> Note on the public version: the original section 1.8 only concerned the original internal background and is not included here.

## 1.1 In one sentence

**hum (Hosted Unified Mainline) is a versioned file store for agents that holds both code and docs: the content lives only on the server, nobody has to clone, people and many agents write to the same copy at once, and every change has a version number and can be traced to who made it.**

What is most urgent, and best suited to move into hum first, is often not a code repo but a repo like a knowledge base: requirement docs, discussion summaries, meeting notes, and state files that background programs rewrite over and over. It has many writers, frequent writes, and no build (section 2.7). Code repos come later, once the build can fetch code from hum. hum itself treats "code or docs" the same: everything is a path plus content, with merge and retention configured per path.

Comparing it with git and Anthropic's Scion is the easiest way to see what it is:

| Aspect | git | Scion (internal to Anthropic, not open source) | hum |
|---|---|---|---|
| What it holds | Any file, but the whole toolchain (merge, review, build) is designed around source code | Code: Anthropic's own huge monorepo | Both code and docs: source code, Markdown docs, JSON config, state files that background programs rewrite over and over. Merge mode configured per path (three-way merge / append-only / regenerate), retention configured per path (keep all / keep only the last few versions) |
| Where the content lives | Everyone has a full local copy, edits separately, and merges at the end | One authoritative copy on the server; clients keep only a limited cache | One copy on the server; the local machine is only a cache; everyone writes against the same copy |
| Designed for | People; often offline, coordinated by people | Anthropic's own huge monorepo and swarms of agents | Agents that are always online, run concurrently in swarms, and must be traceable, plus the people working with them |
| How much history is kept | Every version, forever; for a state file a background program rewrites every minute, history and storage keep growing | Not public | Every version by default; per path you can configure "keep only the last few versions", older content is reclaimed, and only a record "there were N changes here" stays (section 6.13) |
| How a change gets in | Local commit → pull latest, rebase → push | Commits happen directly on the server, there is no push; moving a branch pointer = a compare-and-swap on one database row | Changes go into a "draft" on the server; a merge does one CAS (compare-and-swap: write only if nobody else took the number first) on the mainline row |
| Self-hostable | Yes | No, not open source | Yes: one PG database + any S3-compatible object storage; `docker compose` brings it up |

Where the name comes from: three letters, one syllable, as easy to type as git. To hum is to sing without words: no sheet music to copy, no rehearsal, you just start. git needs a clone and repo setup first; with hum you open it and read and write. The naming process is in appendix A.

A few names: the repo is `github.com/airingursb/hum` (private now, open source later, proposal: Apache-2.0); the server is `humd`; the CLI is `hum`; `hum mcp` is a local MCP server (MCP: a common protocol for agents to call external tools) that agents like Claude Code can attach to and read and write through.

## 1.2 Goals

These are the goals of hum itself and hold for any deployment. The last column says what each means for a typical adopter. A "typical adopter" here means a team that has many agents and background programs writing to knowledge bases and code together; the rest of the design uses it as the running example.

| # | Goal | Why | For a typical adopter |
|---|---|---|---|
| 1 | Repos hosted on hum have hum as their single source of truth | Two sources of truth need syncing and reconciling, and when they diverge nobody can say which one wins | Repos move over one by one, **knowledge base repos first**, code repos later (section 2.7, section 20); the old git hosting platform is used only during migration and then frozen as a read-only archive, with no mirror kept |
| 2 | Agents no longer clone whole repos | An agent changes only a few files at a time; pulling a whole repo is slow, uses disk, and hits the hosting platform's rate limits | Read by path, fetch files on demand, submit changes as a draft; a large knowledge base repo takes several GiB even with on-demand cloning, and this step goes away |
| 3 | Every change can be traced to the person, agent session, model and account, and ticket | git author names are self-reported; you cannot tell whose identity a background program or agent committed under | Many background programs commit under one person's account, so in git it all looks like that person wrote it; with hum each writer has its own key and you can tell at a glance |
| 4 | Merges take no global lock; conflicts are decided per file | Someone changing other files should not slow you down; locking the whole repo is a bottleneck once agents come in swarms | Writing to the knowledge base repo used to take a repo-wide lock, so one slow background program could block everyone |
| 5 | Every operation has an API; the CLI outputs JSON by default and never prompts | The main users are agents, which must be able to proceed on their own from error codes and next commands | Agents use the `hum` command or `hum mcp`; cloud sandboxes without a CLI submit through the platform |
| 6 | Two-way interop with git | Old history must move in; build, IDE and cold backup still expect git | Import each repo's old history with every commit id unchanged; export to deterministic git commits (the same history exports to the same hashes every time) |
| 7 | Build fetches code from hum | With no other hosting platform kept as a mirror, the build can only fetch from hum | If the adopter's build platform only knows one git hosting platform, whether it can switch to fetching from hum is the biggest unknown for moving code repos (section 20); knowledge base repos have no build and are unaffected |
| 8 | Anyone can self-host | hum is an independent project and cannot run in only one environment | The adopter deploys a copy with its own PG and object storage, and keeps adopter-specific pieces in its own adapter (1.6) |
| 9 | Copies that background programs rewrite over and over do not make history and storage grow forever | Agent platforms have many program-generated copies of files (doc snapshots, sync results, generated descriptions) that change hundreds or thousands of times a day, and old versions are almost never read; keeping all of them forever makes history and storage grow with write volume; there are also many writes that "rewrite the whole file on schedule with no actual change" | In a knowledge base repo, most commits are often written by background programs. Proposal: handle them in three classes (section 15.11): copies and registry records whose originals live elsewhere go into the adopter's own database; summaries, timelines and minutes stay in hum, fully kept; hum provides two general capabilities: copies that must be read by agents as files get "keep only the last few versions" (section 6.13), and writes with unchanged content create no version (section 7.14) |

## 1.3 Out of scope for this version

"This version" here means the first complete version of the final design (up to the point the first adopter can switch over), not this weekend's v0.1. v0.1 does the core first: read, drafts, merge; the rest comes later. The scope is in section 19.

| Not doing | Why | How to add it later |
|---|---|---|
| Virtual file system, regional cache tier, multi-region deployment | Not needed at current volume; Scion only needed them at tens of thousands of merges a day | Leave room in the API, add them when volume calls for it (the scaling signals in section 16) |
| git server (`git clone` straight from hum) | A full git server is a lot of work; "export to any git remote" covers it for now | In v0.1, push to a remote like GitHub and clone from there; direct access later; a local git shell (a local-only `.git` on the machine) also later |
| Built-in search (neither code nor docs) | Not core to hum | A search service subscribes to merge events and updates its index incrementally; the adopter uses its own code index and retrieval tools |
| Database features for querying by field | hum stores "path + content + version" and does not understand fields inside files; it offers no query like "all requirements owned by X" | What is really a table to query (for example a materials registry) goes into the user's own database; for queries by file content, subscribe to merge events and build your own index; hum only guarantees files and versions are correct |
| Offline first | Users are always online anyway | The client is online by default; offline it can only read files already in the local cache |

## 1.4 Capacity targets

The "design target" matches the scale in Anthropic's public article (over 30,000 merges a day). Read volume and peak multiplier are assumptions, to be tuned against measurements after launch. Each deployment should re-estimate for its own volume.

| Metric | Design target | Notes |
|---|---|---|
| Merges per day (change sets) | 30,000 | Matches the "over 30,000 a day" scale in Anthropic's public article |
| Peak merges | 10 per second | 30,000/day averages 0.35 per second; headroom for a 30x peak (assumption) |
| Peak file reads | 500 per second | Assumes 1,000 agent sessions running at once, each reading about 1,800 files an hour |
| Open drafts at once | 5,000 | One draft per session, expired drafts cleaned up automatically |
| Files on trunk | 1 million | At most 10,000 entries per directory; above that, alert and suggest splitting the directory |
| History detail rows | About 55 million a year | 30,000/day × 5 files on average (assumption) × 365 days |
| File content storage | Under 1 TB | After content dedup and zstd compression |

> Reference: openscion (one community implementation) does about 23-25 durable merges per second on a single line, which shows that "compare-and-swap on one mainline row" is enough for the 10 per second target (section 4.7).

## 1.5 Constraints

| Constraint | How it holds |
|---|---|
| hum itself depends on no organization's internal packages or services | Dependencies may only point "adapter → hum", never the other way. If an organization's internal package name or internal domain appears in the hum repo, a guard test (an automatic boundary check) fails. Only open source libraries: Go standard library net/http, pgx, sqlc, goose, go-git and so on (section 4.5) |
| Only three external interfaces | The HTTP API, event push (webhook) and MCP. Adapters talk to hum only through these three and never read hum's database directly |
| The service must not keep state on local disk | The deployment may have ephemeral disks and multiple instances (many container platforms work this way). humd is stateless; all state is in PG and object storage; background job progress and leases also live in PG |
| Content can only be fetched by "path + version" | Fetching a file by content hash alone is not allowed, or directory permissions could be bypassed (section 8, section 13) |
| What is open source is the code, not the data | The hum repo holds only platform code, docs and tests with synthetic data. Content hosted in any deployment stays with that deployment |
| Write entry points get a security review before launch | hum itself: permissions, audit and idempotency are built into the platform (section 13). Each deployment: get a security review before launching a new write entry point; which accounts and which agents can read which directories is controlled by the adopter's adapter when it issues keys |

## 1.6 Two layers: hum itself and the adopter's adapter

hum itself is open source and anyone can deploy it. Adopter-specific pieces are built as an "adapter" that lives in the adopter's own repo and is maintained by the adopter. The two layers talk only through the HTTP API, event push and MCP.

```mermaid
flowchart TB
  subgraph adapter["Adopter adapter (maintained by the adopter)"]
    direction LR
    A1["Adopter login → hum key<br>people exchange their own system's login ticket for a hum access key"]
    A2["Issue short-lived keys for sessions<br>used when agent sessions write"]
    A3["Keys for background programs<br>exchanged for long-lived hum service keys"]
    A4["Notifications, triggering builds<br>subscribe to hum events, then send messages and trigger builds"]
    A5["Confidentiality level mapping<br>the adopter's own levels mapped to hum's generic levels"]
  end
  subgraph core["hum itself (open source)"]
    direction LR
    C1["Server humd<br>read, drafts, merge, changes numbered per line, directory permissions, audit log"]
    C2["CLI hum<br>JSON output by default; -H for humans"]
    C3["MCP server hum mcp<br>agents without a CLI can read and write too"]
    C4["git bridge<br>import git history, export to deterministic git commits"]
    C5["Login and keys<br>self-issued access keys; OIDC later"]
    C6["Event push<br>webhook: push out on merge, review and other events"]
  end
  subgraph base["Foundation (provided by whoever deploys)"]
    direction LR
    B1["PG database<br>hum ships its own schema migrations"]
    B2["Object storage<br>anything S3-compatible; local disk or MinIO for development"]
  end
  adapter -- "Only through the HTTP API, event push and MCP" --> core
  core --> base
```

A few notes:

- OIDC is the standard single sign-on protocol. When hum adds it, a deployment can plug in its own login system directly.
- S3 is Amazon's object storage API; MinIO and most cloud vendors' object storage are compatible with it.
- hum itself depends on nothing from the adopter. An adopter connects by swapping in its own adapter, and other teams can write their own adapters to connect.

The cost: making everything replaceable, and writing deployment docs for outsiders, is more work than building one internal service.

## 1.7 What is made replaceable

Everything in hum itself is general and replaceable; adopter-specific parts go into section 15 (adapter) and section 20 (how an adopter connects).

| What an internal service often hardcodes | What hum itself uses instead | How the adopter connects |
|---|---|---|
| Its own service and command names | `humd`, `hum` | Whether the adopter's CLI keeps a subcommand that forwards to `hum` is the adopter's call |
| The adopter's own login ticket | **Access keys**: with path scope, allowed ops, whether it can merge on its own, and expiry; OIDC single sign-on later | The adapter exchanges the adopter's login ticket for a hum key |
| Session write tickets (short-lived tickets agent sessions use to write) | Generic **short-lived session keys**: issued by the adapter on behalf of a session; the origin (person, session, model) is taken from the key, not trusted from request headers | The adapter checks the adopter's session registry that the session belongs to that person, then issues |
| Machine keys for background programs | Long-lived service keys (only the hash is stored) | Each of the adopter's background programs gets its own key, scoped by the adopter's rules |
| One cloud's object storage | Any S3-compatible object storage; local disk or MinIO for development | Configure your own object storage address at deploy time (confirm its S3-compatible API is sufficient) |
| A schema in a shared database | hum ships its own schema; the deployer provides a PG database | Shared database or dedicated instance is up to that deployment |
| Internal web framework, build and release platform | Go standard library net/http; one binary or one image | The adopter deploys hum with its own build and release platform |
| Instant message notifications, triggering builds | Only pushes events out (webhook) | The adapter subscribes to events, then sends notifications and triggers builds |
| Borrowing another hosting platform's merge requests for review | hum does its own review (v0.1 has no web UI; the review page comes later, section 14) | The adopter's AI review program switches to reading draft diffs and writing approvals through the API |
| The adopter's own confidentiality levels | Generic **directory confidentiality levels** (public / internal / restricted) | The adapter maps its own levels onto them |
| Deciding for users which data belongs in a database and which in files | hum only provides per-path **retention** (keep only the last few versions, section 6.13) and "unchanged content creates no version" (section 7.14) | How machine-written data is split is the adopter's call; proposal: three classes, with copies and registry records whose originals live elsewhere going into the adopter's database, and summaries, timelines and minutes staying in hum (section 15.11) |
| A space id hardcoded into every table | A tenant column within the deployment, managed by hum | An adopter usually uses one tenant |
| Keeping a mirror of the original hosting platform long term | No mirror needed; can export to any git remote | The original platform is used only during migration: import old history, shadow run (hum runs alongside the original platform and only reconciles), push back within a rollback window after cutover, then freeze as a read-only archive (sections 12.8-12.10) |
