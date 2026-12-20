# hum design

hum (Hosted Unified Mainline) is a versioned file store for agents. It holds both code and docs. This directory is its design, one section per file. Start with the conclusions in [00-overview.md](00-overview.md).

Section and subsection numbers are fixed: `docs/DECISIONS.md`, `docs/errors.md`, `api/openapi.yaml` and comments in `internal/` refer to them as "section 6.13", "section 7.4", "section 19.7" and so on. A deleted subsection leaves its number empty; later numbers do not shift.

The design describes the end state and is larger than v0.1. For v0.1 the API, schema and error codes follow the contract files: `api/openapi.yaml`, `migrations/0001_init.sql`, `docs/errors.md`. Where sections disagree, see `docs/DECISIONS.md` for how it was settled.

## Contents

- [hum: the full design (conclusions)](00-overview.md)
- [1. What hum is](01-what-is-hum.md) (section 1.8 is not in the public version)
- [2. Why build it](02-why.md)
- [3. Compared with git](03-vs-git.md)
- [4. Overall architecture](04-architecture.md)
- [5. Core concepts and namespace](05-concepts.md)
- [6. Data model](06-data-model.md)
- [7. Write path: drafts and merges](07-write-path.md)
- [8. Read path and caching](08-read-path.md)
- [9. API v1](09-api-v1.md)
- [10. The hum client](10-cli.md)
- [11. User flows](11-user-flows.md)
- [12. Git bridge: import, export, moving from other platforms](12-git-bridge.md)
- [13. Identity, permissions, confidentiality levels and audit](13-auth-and-audit.md)
- [14. Review, checks and release](14-review-and-release.md)
- [15. Events and adapters](15-events-and-adapters.md)
- [16. Reliability and operations](16-operations.md)
- [17. Testing and acceptance](17-testing.md)
- [18. Open source](18-open-source.md) (section 18.5 is not in the public version)
- [19. This weekend: v0.1](19-v0.1-weekend.md)
- [20. Roadmap after v0.1 and adopter onboarding](20-roadmap.md) (section 20.4 is not in the public version)
- [21. Risks and mitigations](21-risks.md) (section 21.3 is not in the public version)
- [22. Another agent's analysis: point-by-point conclusions](22-critique.md)
- [23. Open questions](23-open-questions.md) (section 23.1, rows 1-3 and row 23 are not in the public version)
- [Appendix: naming, Lit, why Go, sources](24-appendix.md)

Subsections missing from the public version were only about the internal context in which this design was written. They are no use for developing hum, so they were removed.

## Conventions

- Adopters, repo names, paths and people in examples are made up (for example the knowledge-base repo `/kb/`, the code repo `/app/`, `user:alice`).
- An "adopter" is a team that deploys hum and moves its repos onto it. An "adapter" is a program the adopter writes to connect its login, notifications and builds to hum (section 1.6, section 15).
- Places marked "initial value", "proposal" or "open" are not final. Open questions are collected in section 23.
- Diagrams are drawn in mermaid and render directly on GitHub.
