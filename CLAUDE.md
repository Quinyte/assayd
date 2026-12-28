# CLAUDE.md — assayd

assayd ("graphene" in early drafts) is a lightweight, Kubernetes-native agent platform. See the [README](README.md) for what assayd is, [`docs/roadmap/v0.10.md`](docs/roadmap/v0.10.md) for the v0.10.0 plan and its outcome (no v0.11 roadmap is adopted yet), and [ADR-0036](docs/decisions/0036-gate-and-policy-positioning-and-lightweight-design-track.md) for the decision behind it. Where the roadmap and ADR-0036 disagree, ADR-0036 wins.

**Phase: implementing P1, under the scope reset of ADR-0030.** v0.6.0, the first usable release, was published and verified on 2026-12-11 (`docs/roadmap/v0.6.md`). v0.7.0, a hardening release, was published and verified on 2026-12-13 (`docs/roadmap/v0.7.md`). v0.8.0 was published on 2026-12-24 (`docs/roadmap/v0.8.md`), and v0.9.0 on 2026-12-26 (`docs/release-notes/v0.9.0.md`; it had no roadmap file). The v0.10.0 plan in `docs/roadmap/v0.10.md` is built, and the roadmap records its outcome; milestone `v0.11.0` holds what moved on, and org Project 3 also tracks follow-ups outside the milestones. See `docs/status.md` for the detailed status narrative.

## Skills — use them, do not paraphrase them

Nine skills live in `.claude/skills/`. **A skill with a `paths:` key does not resolve until a matching file has been read in the session** — so `/implement-feature` returns "Unknown skill" on a cold start even in the right directory, and `/write-spec`, `/adr`, `/design-component` and `/audit-docs` behave the same way. That is a property of `paths`, not a broken session. `/verify-change`, `/review-code`, `/critique-design` and `/research-latest` carry no `paths` and always resolve.

| Skill | Use when |
|---|---|
| `implement-feature` | writing or changing any code under `api/ internal/ cmd/ test/ config/ charts/` |
| `review-code` | before merging a diff — forks its own context |
| `critique-design` | before approving a design or amending an approved one — forks its own context |
| `write-spec` | writing a design, an ADR, a CRD type, or any user-facing string |
| `research-latest` | any landscape, library or standard question — never answer from memory |
| `design-component` · `adr` · `audit-docs` | designing, recording a decision, checking doc consistency |
| `verify-change` | **after any amendment or fix** — the loop that closes it: gate → independent critique → cross-family critique → spike the unmeasured claim |

## Everything else lives in AGENTS.md

**Read `AGENTS.md`.** It carries the rules this project learned the hard way, the doctrine and charter gates, the commands, and what each test layer can honestly claim.

It is model-neutral on purpose: Codex, Cursor and Copilot read `AGENTS.md` and never see this file, so a rule duplicated here would drift into two versions and reviewers would be held to different standards depending on which model they happened to be.

## Approval status

**Do not read "approved" as "settled."** A design's own Status line is the source of truth; `docs/designs/README.md` carries the approval index and the table of every design. Check the Status line of the design you are about to touch, and trust that over any summary — including this one. `make docs` fails when a Status line and its row disagree about approval.
