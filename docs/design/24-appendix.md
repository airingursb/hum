# Appendix A: How the name was chosen

## A.1 Following git's lead

### git's name

git has no official full name. In 2005 Linus Torvalds used the British slang "git" (an unpleasant or foolish person) and joked, "I name all my projects after myself, first Linux, now git". Its earliest README gave several explanations, one of which is: **a random three-letter combination that is pronounceable and not taken by any common Unix command**. The others are jokes, such as global information tracker when it works and a curse when it breaks.

So the naming criteria are: **three letters, pronounced as one word, no clash with commands that ship with the computer, no well-known developer tool with the same name, plus a full name that makes sense.**

## A.2 The decided name: hum = Hosted Unified Mainline

| Letter | Word | Meaning | Which aspect of the platform |
|---|---|---|---|
| H | Hosted | Hosted on the server | Code and docs live in one copy on the server; no cloning |
| U | Unified | One unified copy | People and many agents write into the same copy |
| M | Mainline | Mainline | Changes are recorded one by one, numbered along "lines" (mainline, release lines) |

- **Easy to say and remember**: one syllable (pronounced like the English word "hum"), three letters like git, typed in one go.
- **One sentence on how it differs from git**: you hum a tune without copying the score or rehearsing; you just start. git needs a clone and repo setup first; with hum you open it and read and write right away. hum also means "the hum of a machine running smoothly", matching a service that is always on with many agents writing into it at once.

## A.3 Names checked and ruled out

Every "clash" below was found by searching online this time, not from memory.

| Name | Idea | What we found | Verdict |
|---|---|---|---|
| Quire | Old spelling of choir / a gathering of book pages | The Getty Museum's open-source publishing tool; the commercial task manager quire.io | Clash |
| Folio | Page number / a large folio book | The well-known open-source library system FOLIO; also a PDF reader of the same name | Clash |
| Stave | The staff in music notation | A Go build tool of the same name (forked from mage); the commands would clash | Minor clash |
| Cantus | Latin for "song", from cantus firmus (fixed melody) | Only a database for chant research | No clash, but hard to remember |
| Lectern | A reading stand | Two very small projects | No clash, but too long |
| arc, cue, ink, air | — | arc is the command of the veteran code review tool Phabricator; cue is a configuration language; ink is a popular CLI UI library; air is a hot-reload tool common in the Go world | Clash |
| zed, fig, elm, hex, oak, yew | — | All well-known editors, languages or frameworks | Clash |
| jot | Jot something down | macOS ships a command of the same name | Clash |
| nib | Pen nib | A few small projects; Mac app developers will think of Apple's .nib interface files | Easily confused |
| vox | Latin for "voice" | A commercial CLI for voice agents is called vox, and there is a programming language of the same name | Clash |
| edo | Edit Directly Online | An existing CLI of the same name, also a code management tool (edo init / commit) | Clash |
| uma | Unified Mainline for Agents | No big project, but one letter away from umi, a frontend framework widely used in China | Easily confused |
| lar | Live Agent Repository (Roman household gods) | Common environments already have commands starting with lar, so typing lar and pressing Tab completes to something else | Not used |
| ore | One Repository for Everyone (ore) | Taken by a cryptocurrency mining tool | Clash |
| liv | Live Integrated Versioning | One letter away from the similar project Lit | Not used |
| hum | Hosted Unified Mainline | Only very small namesakes: a small .NET tool, a music notation language written in Rust, a small CLI hum-cli on npm | Decided |

**Not checked yet**: domains (whether hum.dev or gethum.dev are registered); whether hum is registered in the software class of the US and Chinese trademark databases; how active hum-cli on npm is (it also "watches the workspace and offers reviewable edit suggestions", which touches on AI coding).

# Appendix B: What Lit is and what to learn from it

## B.1 What Lit is

A version control tool written in Rust, repo at [nervosys/Lit](https://github.com/nervosys/Lit), package name litvc, latest version 1.6.0 (2026-08-06). It describes itself as "a complete git replacement designed for AI agents first, humans second". Everything below is what its own docs say; I have not run it and have not seen anyone using it.

> **The license is AGPL-3.0** (with a separate commercial license). This license requires that if you use its code, the whole project must be open-sourced under the same terms. So hum borrows ideas only and copies not a single line of code.

| Aspect | git | Lit | hum |
|---|---|---|---|
| Where code lives | A full copy on each person's machine | Still one local copy per person (the `.lit/` directory), with an optional server to sync | One copy on the server only, no cloning |
| Who it is for | People | Agents first, people second | Agents and people |
| CLI output | Text for people | JSON by default, `-H` for people | Plans to default to JSON (learned from it) |
| Conflicts | `<<<<<<<` conflict markers inserted into files | Structured data | Return a structured conflict when a merge is rejected (learned from it) |
| Several agents changing at once | Each changes separately, merge at the end | File "leases": one agent locks a file for a while | Only hint that "another draft is also changing this", never block |
| A unit of work | Branch → merge request → merge | "Intent": declare scope first, can nest, choose how to merge back | Draft; drafts can be stacked, child drafts merged into parents |
| Permissions | Whole-repo read/write only | One role card per agent, per-path permissions, trust levels | Per-directory permissions, access keys carry a path scope |
| git interop | — | Import and export | Import; export produces identical output for the same history every time |
| License | GPL-2.0 | AGPL-3.0 + commercial | Proposed Apache-2.0 |

## B.2 Six things worth learning

| # | What Lit does | How hum uses it |
|---|---|---|
| 1 | CLI outputs JSON by default; never prompts interactively (passwords read from environment variables or files); can take a batch of commands on standard input (one JSON per line) | hum's main users are agents, so it also defaults to JSON, with `-H` for people. Anything that would need confirmation or a password becomes a flag or environment variable |
| 2 | Errors carry a fixed error code (e.g. `MERGE_CONFLICT`), plus a "suggested fix" | Every error code comes with a next command you can copy. For example, when a merge is rejected, give the exact command to "pull the latest, then submit again" |
| 3 | Merge conflicts are structured data; choose a resolution with `resolve --strategy` | When a merge is rejected, return a conflict object: which file, which lines, what it was, and what each side changed it to. The agent resolves accordingly, then calls the "resolve with a given strategy" endpoint |
| 4 | Ships an MCP server (MCP is the common protocol agents use to call external tools) with 30 tools | The hum server provides MCP directly, so agents without a command line, like those in cloud sandboxes, can also read and write |
| 5 | An "intent" declares which paths it will change up front; intents can nest; when merging back, choose squash, rebase, or keep every step | hum also declares a path scope when opening a draft, so permissions can be checked from the start, "another draft is also changing this file" hints appear automatically, and conflicts can be predicted early. The design for merging child drafts into parents already exists; add a "squash on merge or not" option |
| 6 | Each content type has its own merge strategy: append only, whole-file replace, structural merge, etc. | Configuring merge strategies per path is much cheaper than syntax-tree merge (v0.8). For example, additions on both sides of `CHANGELOG.md` are both appended; lock file conflicts are not merged but regenerated from the dependency manifest; generated files are simply regenerated |

## B.3 Two things to pick up along the way

- **A tamper-evident audit log**: each entry carries the previous entry's hash, forming a chain, so a later change to any entry in the middle can be detected (Lit uses a keyed hash, HMAC-SHA256). hum already has an audit log table; one more column is enough.
- **One role card per agent**: states which paths it can read and write and whether it may self-merge. hum's access keys carry the path scope and allowed ops directly, so agents get only as much permission as they need.

## B.4 Three things not to copy

| What Lit does | Why not to copy it |
|---|---|
| File "leases" are hard locks, with expiry measured in seconds | If an agent dies midway, the lock blocks everyone else and nobody can touch the file until it expires. hum's decided "hint only, never block" is better; it borrows only the "hints expire" part |
| Very broad scope: claims 100 content types (CAD drawings, chip schematics, databases all count), post-quantum cryptography, decentralized identity, USB-drive transfer, data center sharding, 65+ commands | Its own docs give the command count as 67 in one place and 65+ in another; test subtotals add to 419 while the total says 424; only 43% of the API is documented. Built by one person over a weekend, hum keeps about a dozen commands and makes the core solid first |
| In encrypted mode, all branch names go into one encrypted file | It admits itself that two people changing different branches at the same time may overwrite each other |

# Appendix C: Why Go and not Rust

Below is the result of comparing with Rust: the conclusion is Go.

## C.1 Four reasons

**1. hum is mostly a server, and its time goes to waiting on the database and storage**

The main work is querying PG, reading and writing object storage, and handling HTTP requests; the CPU is mostly waiting for these to return. Merging text is compute work, but each merge touches only one or two files. Rust's speed advantage does not help here.

Code-hosting servers are mostly written in Go: GitLab's git service Gitaly, Gitea, Soft Serve.

**2. Fast compiles keep a weekend pace**

A Go change builds in seconds; a moderately large Rust project takes tens of seconds each time. Agents edit, build and test hundreds of times a day, and the gap keeps adding up.

**3. Reviewing agent-written code is easier for one person**

Go has few ways to write things and reads plainly, so mistakes are visible at a glance. Rust lifetimes (the compiler's rules for managing memory) and async code written by agents compile, but take much more effort for people to review. For code that must not be wrong, like the mainline row comparison or purge, being reviewable matters more than being fast to write.

**4. The libraries we need exist in both**

Nothing we need exists only in Rust; see the table below.

| What we need | Go | Rust |
|---|---|---|
| Import and export with git | go-git | gitoxide |
| Read and write PG | pgx | sqlx |
| Object storage client | Yes | Yes |
| Packaging and deployment | One binary | One binary |

## C.2 When Rust would be the right choice

- **If we decided to fork CarterT27/scion directly.** It is written in Rust under Apache-2.0. But it is about 129,000 lines generated by agents in one day, never run in production, with storage tied to CockroachDB. Reviewing it over a weekend is harder for one person than writing our own, so forking is still not recommended. Its spec (about 1,800 lines, language-agnostic) and 90 golden merge cases are still used as acceptance cases, which has nothing to do with the language.
- **If we later build a heavy local client.** For example, mounting the repo as a virtual folder that downloads a file only when it is opened (on-demand checkout). That part can be written in Rust on its own. Server and client talk only over the HTTP API, so they need not share a language.

As an aside: the community implementations modeled on Scion (CarterT27/scion, openscion, Lit, the archived mega) are all Rust. If we later want people from those circles to contribute, Rust is more attractive. This counts in Rust's favor, but does not outweigh the three points above.

## C.3 Open-source license

hum proposes **Apache-2.0**: we want to use CarterT27/scion's spec and test cases, which are Apache-2.0, so using the same license for hum is easiest; we just keep its copyright notice and note what we changed. Lit is AGPL, so whatever license hum uses, we can only borrow ideas from it.

# Appendix D: Sources

- [litvc 1.6.0 (docs.rs)](https://docs.rs/crate/litvc/latest), [nervosys/Lit](https://github.com/nervosys/Lit)
- [thegetty/quire](https://github.com/thegetty/quire), [quire.io](https://quire.io/apps/github)
- [FOLIO](https://en.wikipedia.org/wiki/FOLIO_(library_services_platform))
- [yaklabco/stave](https://github.com/yaklabco/stave)
- [CantusDB](https://github.com/DDMAL/CantusDB)
- [hum (NuGet)](https://www.nuget.org/packages/hum), [hum (Rust)](https://docs.rs/crate/hum/latest/source/src/bin.rs), [hum-cli (npm)](https://www.pkgstats.com/pkg:hum-cli)
- [@vox-ai/cli](https://unpkg.com/@vox-ai/cli-darwin-x64@0.1.0-beta.45/README.md), [nib](https://bbalduzz.github.io/nib/cli), [endevor-cli (edo)](https://github.com/dankox/endevor-cli), [umi](https://umijs.org/en-US/docs/api/commands), [ore-cli](https://github.com/HardhatChad/ore-cli)
- Anthropic engineering blog, "Redesigning source control at Anthropic" (2026-10-13), the public introduction to Scion
- [CarterT27/scion](https://github.com/CarterT27/scion), openscion, mega: public community implementations modeled on Scion
