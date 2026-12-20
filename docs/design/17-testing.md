# 17. Testing and acceptance

**hum aims to be the single source of truth for code and docs. The edge cases git ran into over 20 years, hum has to run into again through its tests.** Testing has 12 layers, from unit tests to 12-hour failure soaks and load tests. The three most important: merge golden answers (CarterT27/scion's 90 cases), replay tests (import a repo's full history, export it again, and compare hashes commit by commit), and failure soaks (randomly kill processes during continuous merges; not one merge that returned success may be lost). This weekend's v0.1 acceptance is the 20-item list in section 19.7. This section is the overall test system; the 20-item list is its subset for v0.1.

## 17.1 Layers and pass criteria

| Layer | What it tests | How | Pass criteria | When it runs | v0.1 |
|---|---|---|---|---|---|
| ① Unit tests | Pure functions and small modules: path normalization (Unicode NFC, case folding, no `..`, length limit), how the Idempotency-Key is computed (key principal + method + route + key), key scope intersection, longest-prefix matching of permission rules, ops log hashing, error codes and next-step commands | Go's built-in tests with the race detector (`go test -race`) | All green, zero race reports | Every commit, CI | Yes |
| ② Merge golden answers | Rules of text three-way merge, down to how the diff algorithm breaks ties | CarterT27/scion's `docs/contracts/line-diff3-v1.md` and the 90 input and expected-output cases under `testdata/golden/diff/`, used directly as test cases; a separate set for the "append-only" mode (both sides append lines at the end, one side appends and one edits, with and without a trailing newline) | All 90 match byte for byte; all append-only cases pass | Every commit | Yes (list items 14, 11) |
| ③ Merge property tests | Randomly generate base, current mainline and draft versions, and verify merge properties | Properties: non-conflicting changes from both sides are all in the result; on conflict never silently pick one side; both sides change to the same thing = that result; one side unchanged = use the other side. Run a batch with a fixed seed every time, and a large batch with new seeds nightly | Zero violations; on violation print a reproducible seed | Every commit + nightly | Proposal: do the simplest version |
| ④ Deterministic export (golden tests) | The same history exports to the same git commit IDs every time | Export the same changeset twice, on different instances, and after restart, and compare commit IDs; a few fixed expected commit IDs live in `testdata`, so if export code changes a commit ID the test goes red | Commit IDs identical | Every commit | Yes (list item 13) |
| ⑤ Replay tests (most important) | Import then export is lossless | Import a repo's full history, export it commit by commit, and compare each commit's tree hash; also record import speed and memory. Repos used: hum's own repo, CarterT27/scion's synthetic edge-case repo (15 edge cases: various permission bits, symlinks, empty commits, a merge with 4 parents, executable bit toggled back and forth, submodule pointers, multiple root commits, merging unrelated histories) and the 2 small real repos it ships with | 100% tree hash match on every commit | Whenever import or export code changes; nightly | hum's own repo (list item 3); the edge-case repo later |
| ⑥ Concurrency tests | Many merges hitting the same line at once | N processes submit non-conflicting changes at once, then mix in some deliberately conflicting ones. Afterwards check: seq is contiguous, nothing lost, nothing duplicated, and none of the conflicting ones were silently merged. Following CarterT27/scion, add a linearizability check (all successful ops can be ordered in a sequence consistent with the result) | All satisfied | Every commit (small scale) | Yes (list item 8: 20 processes; item 20: write for 30 minutes in the style of a knowledge-base repo) |
| ⑦ Fault injection | No corruption or loss on errors | Kill the process mid-merge transaction; PG failover; object storage returns 5xx; named fault points in the code, enabled during tests (following CarterT27/scion); forced transaction commit failures; webhook receiver down | Writes that returned success are all there; writes that did not return success are either fully there or fully absent; retries with the same Idempotency-Key take effect only once | Every commit (fast ones) + nightly | Webhook down and recovered (list item 16); the rest later |
| ⑧ Failure soak | Long runs with repeated crashes, no loss | Following openscion: continuous merges for 12 hours, randomly killing the process a dozen or so times. Afterwards check "not one merge that returned success is lost, seq is contiguous", and watch read latency. openscion's own result: 11 process kills and 81,244 merges in 12 hours with zero loss | Zero loss, contiguous seq; read latency within service targets (16.1) | Before the first real adopter uses it; then every time the merge or storage layer changes | No |
| ⑨ Access count gates | Stop any op from degrading to cost proportional to repo size | Count storage layer calls (following CarterT27/scion): assert the maximum number of PG and object storage accesses for one merge, one read by path, and one directory listing; run on a small repo and a large repo, and the counts must not grow with the repo | Each op type stays within the limit set in the test | Every commit | Proposal: add from the start; list item 19 (thousands of flat directories without slowdown) is a version measured by time |
| ⑩ End to end | Real user paths | Scripts under `tests/e2e/`: `docker compose up` the whole stack, then walk through with `hum` commands and `hum mcp` | Scripts all green | Before merging to mainline; before release | Yes (list items 1-17) |
| ⑪ Security tests | Ways to bypass permissions | Guess hashes to fetch content; bypass permissions with `..`, NFD vs NFC, and paths that differ only in case; read a restricted directory with a session key tagged "personal account"; probe other groups' content with the dedup API inside a restricted directory (13.5); issue keys beyond scope; same Idempotency-Key with a different request body (should return 422 `IDEM_KEY_REUSED`); forge and replay webhook signatures; bypass secret scanning (split lines, encoding); check whether directory listings leak names of directories without permission; check whether events and history leak restricted paths | Every item is blocked, and errors leak no extra information | Every change to permission, upload or event code | Only the item 10 kind (writes outside path scope are rejected) |
| ⑫ Load tests | Run at the design-goal load | Simulate 1,000 agent sessions: 10 merges and 500 file reads per second for 1 hour (the numbers are hum's design goals). Scripts adapted from CarterT27/scion's `scripts/benchmark-git.py` and `scripts/benchmark-scaling.py`: they drive the CLI, so swap the calls for `hum`, compare side by side with git, record CPU, memory and read/write counts, plus a scenario with several concurrent CI jobs | Meet the service targets in 16.1 (read p99 under 300 ms, merge p99 under 3 s), no 5xx | Before the first real adopter uses it; after large storage layer changes | No |

Two more things are not "test code" but are held to test standards: **restore drills** (monthly, 16.3) and **production verify jobs** (16.4). The verify jobs and the invariant checks in tests are the same code.

## 17.2 Relation to the 20-item acceptance list in section 19

The 20-item list defines "100% done" for v0.1 this weekend, in section 19.7. How it maps to the layers above:

| Item | What it verifies | Layer |
|---|---|---|
| 1 | Can self-host | ⑩ End to end |
| 2 | Can issue keys and create repos | ⑩ |
| 3 | Import git history | Minimal version of ⑤ replay tests (hum's own repo) |
| 4 | Read (list directories, read by line range, view history, read by version) | ⑩ |
| 5 | Write and merge | ⑩ |
| 6 | Non-conflicting changes merge automatically | ② + ⑩ |
| 7 | Conflicts return structured results | ② + ⑩ |
| 8 | No loss under concurrency (20 processes) | ⑥ Concurrency tests |
| 9 | A replay takes effect only once | ① Idempotency-Key + ⑩ |
| 10 | Path scope is enforced | One item of ⑪ security tests |
| 11 | Append-only mode | ② |
| 12 | Active-change hints | ⑩ |
| 13 | Deterministic export (including not exporting paths configured to "keep only the last few versions") | ④ Golden tests |
| 14 | 90 merge golden answers | ② |
| 15 | Agents read and write through MCP | ⑩ |
| 16 | Event push; after a receiver goes down and recovers, missed events are delivered | One item of ⑦ fault injection |
| 17 | Ops log is tamper-evident | ⑪ (after changing the database, `hum audit verify` reports which entry) |
| 18 | Self-hosting: hum hosts its own code | Not a script; verified by people from Sunday afternoon |
| 19 | Writes and directory listings do not slow down under thousands of flat directories | Time-based version of ⑨, data from the generator script |
| 20 | Write for 30 minutes in the style of a knowledge-base repo: no loss, no backlog, contiguous versions | Long-running version of ⑥, generator script simulates several writers |

After v0.1, tests grow with features: release lines, purge, confidentiality levels, secret scanning, the green line, review rules, and the retention prune job each bring their own set of ① and ⑪ cases.

## 17.3 What each stage must pass

| Stage | Must pass |
|---|---|
| v0.1 (this weekend) | All 20 list items green (section 19) |
| hum hosts itself on hum long term | ①-⑦ and ⑨-⑪ in CI; replay tests cover CarterT27/scion's edge-case repo |
| Before the first real adopter uses it | Zero loss in the failure soak; load tests meet service targets; all security tests pass; one restore drill passes. Adopters usually have their own requirements too, such as replay tests on the history of their own repos, and a shadow run (hum runs alongside the original code host, reconciling only, not taking writes) with zero differences for a sustained period, see section 20.3 |

## 17.4 Test data and where tests run

- **Tests run in CI, not on shared dev machines.** The hum repo's CI uses what the code host (e.g. GitHub) provides. Heavy runs like the 12-hour soak and 1-hour load test run on your own machines or your own cloud account.
- **Tests in the hum repo use only synthetic data and public repos** (hum itself and CarterT27/scion's edge-case repo, each with its license). Names, paths and ticket numbers in examples are all made up.
- **Generator script `tools/genrepo/`** (for items 19 and 20): generates synthetic data "like a knowledge-base repo": thousands of flat subdirectories in one directory, many small file writes, files that only append lines at the end, several writers at once, some paths configured to "keep only the last few versions", and some writes whose content is identical to the current version (7.14). Directory count, file count, write rate and writer count are all parameters. The repo keeps only small defaults; to run at a specific adopter's real scale, pass the numbers as parameters at run time and do not commit them. Test data is always synthetic data from the generator script, never any adopter's real content.
- Replay tests and load tests on an adopter's own repo history run in the adopter's own CI. Neither the numbers nor the content leave it, and none of it goes into the hum repo.
- Cases taken from CarterT27/scion keep their Apache-2.0 notice, live in `testdata/golden/`, and are credited in the NOTICE file (section 18).
- Test methods follow section 19 of CarterT27/scion's `SPEC.md` and `docs/testing.md`: write a separate simplified reference implementation to check answers against; invariant checks; named fault injection; forced transaction failures; linearizability checks; counting storage layer calls.
