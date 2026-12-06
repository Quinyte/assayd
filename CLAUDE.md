# CLAUDE.md — assayd

assayd ("graphene" in early drafts) is a lightweight, Kubernetes-native agent platform. See the [README](README.md) for what assayd is, `docs/roadmap/v0.6.md` for the active plan, and [ADR-0036](docs/decisions/0036-v060-plan.md) when it merges for the decision behind it.

**Phase: implementing P1, under the scope reset of ADR-0030.** The active plan is `docs/roadmap/v0.6.md`, v0.6.0, the first usable release. See `docs/status.md` for the detailed status narrative.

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

**Do not read "approved" as "settled."** An earlier version of this line said all 27 designs were approved and critique-passed. That was false, and it was the first thing every contributor read. Design 02's own header says it "is not approved and must not be cited as such"; design 03's approves only its first slice, which the human approved on 2026-09-12 after thirteen critiques, and says the rest "is not approved, and must not be implemented", even though its whole body was consolidated on 2026-09-10 — a consolidated document is not an approved one. Design 16 also approves only its first slice, which the human approved on 2026-09-14 after twelve critiques, and the rest of design 16 is not approved and must not be implemented. Design 03's amendments A84 and A85, both approved on 2026-09-23, A86, approved on 2026-09-24, and A89, approved on 2026-09-28, are the only other approvals the human has given. Design 16's amendments A20 and A21, which bring §1.1 level with build steps 1 to 7, were decided by the human on 2026-10-21, every item as recommended (PR #117), and folded into §1.1 (PR #124); its A22 and A23, which bring §1.1 level with build steps 8 to 10, were decided by the human on 2026-10-22, every item as recommended (PRs #128 and #132), and folded into §1.1 in turn; its A24, which writes the text of the changes the human decided for #122 and #123, was decided by the human on 2026-10-29, every item as recommended (PR #140), and was folded into §1.1 by the code PRs that built it: its A24.1 to A24.3, for #122 (PR #141), and the rest, for #123 (PR #142); its A25, which writes the text of the change the human decided for #133, was decided by the human on 2026-11-01, every open item as recommended (PR #146), its A25.5 on 2026-10-31, and was built and folded into §1.1 by the code PR for #133 (PR #148); its A26, which writes the text of the change the human decided for #135, was decided by the human on 2026-11-01, every item as recommended (PR #147), and was built and folded into §1.1 by the code PR for #135 (PR #149); its A27, which writes the text five follow-ups owe, for #137, #143, #151, #154 and #155, was decided by the human on 2026-11-03, every item as recommended (PR #156), and its A27.3 and A27.6 were folded into §1.1 by its decision record, and A27.1, A27.7 and A27.8 by the code PRs that built them, for #137 (PR #157), #154 (PR #158) and #155 (PR #160); and its A28, which writes the text of #144 and #145, was decided by the human on 2026-11-05, every item as recommended (PR #162), its A28.4 answered by keeping A26.2 (b), and was built and folded into §1.1 by the code PR for #144 (PR #163), together with design 02's A80, the requeue it depends on, which is recorded as decided in design 02 because design 02 has no approved part; and design 16's A29, which answers #139, was decided by the human on 2026-11-19, option (b), and was built and folded into §1.1 by the code PR for #139 (PR #165). All ten are recorded as decided, not as approved, in `humanDecidedParts` (`test/docs/approval_parts_test.go`), because design 16's Status line and README row name no approval of any of them. Every other design is not approved. Check the Status line of the design you are about to touch, and trust that over any summary — including this one. `docs/designs/README.md` carries the table; it summarises the Status lines and does not override them (ADR-0030 Amendment 1), and `make docs` fails when a Status line and its row disagree about approval.
