# AGENTS.md — assayd

**This file is the model-neutral source of truth for how to work on assayd.** Codex, Cursor, Copilot, Gemini and anything else that reads `AGENTS.md` starts here. `CLAUDE.md` carries the Claude-specific skill mechanics and defers to this file for everything else — so a rule lives in exactly one place and no model gets a different version of it.

assayd ("graphene" in early drafts) is a lightweight, Kubernetes-native agent platform. See the [README](README.md) for what assayd is, [`docs/roadmap/v0.6.md`](docs/roadmap/v0.6.md) for the active plan, and [ADR-0036](docs/decisions/0036-gate-and-policy-positioning-and-lightweight-design-track.md) for the decision behind it. Where the roadmap and ADR-0036 disagree, ADR-0036 wins.

**Phase: implementing P1, under the scope reset of ADR-0030.** The active plan is `docs/roadmap/v0.6.md`, v0.6.0, the first usable release, adopted by the owner on 2026-12-05; its tasks are the issues in milestone `v0.6.0`. See `docs/status.md` for the detailed status narrative.

## Rules this project learned the hard way

These are not style preferences. Each one is here because it was violated and something broke.

1. **Mutation-check every assertion.** Delete the rule a test claims to enforce; confirm the test fails. **Nine tests in this repo passed with their subject deleted** — that is the default outcome, not bad luck. A test asserting a *value* is usually weaker than one asserting a *transition*.
2. **Restore mutations from a backup copy** (`cp file file.bak`), **never `git checkout`** — it discards uncommitted work in the same file. This has cost real work.
3. **A mutation that does not compile proves nothing.** A build failure emits no `FAIL` line, so a naive runner reports "survived" for code that never built. Distinguish INVALID from SURVIVED.
4. **Self-review has never once caught what the independent pass caught.** Five rounds with one critic still left three blockers that a *fresh* critic found immediately — including an authorization bypass. Independence beats effort. Spawn a new critic when the current one nears its context limit.
5. **Defensive code no test can pin is a liability.** It reads as load-bearing and invites the next reader to trust it. Either pin it or delete it.
6. **Derivative comparison has a shape-specific hole.** apimachinery's `DeepDerivative` skips zero values for Slice, String, Map and Ptr kinds only. Drift hides in the **unset** fields of those kinds — injected `initContainers`, `Command`, capability lists. Own the fields, then compare exactly.
7. **Never state a bound the code does not enforce.** A flag's help text, a values file comment, a design table — each has shipped a promise nothing implemented. If it is not enforced, say so.
8. **Degraded paths are never silent** (NFR-8), and never *loud and wrong*: a condition must name the real cause, not a plausible one that was never checked.

## Doctrine and charter — these gate every change

- **Lightweight doctrine** (architecture §01): bind don't build · Postgres+NATS the only substrate, OpenObserve the only sink, SPIRE's CA keys the only key material (ADR-0035) · library over server · the reconcile loop is the product · ≤8 core pods (CI-enforced) · tiered install.
- **Pattern charter** (architecture §15): name the plane (slow=engine / fast=technique) and the socket. Five primitives only — Agent(A2A), Tool(MCP), Event(CloudEvents), Resource(CRD), Artifact(OCI). A sixth primitive or an engine change needs an RFC.
- **`docs/architecture.md` is canonical**; `docs/decisions/` holds the ADRs. Do not relitigate an ADR casually — propose a superseding one.
- **Code that diverges from an approved design is drift**, whatever it does. Amend the design first, as a numbered amendment, in the same change. Check the design's Status line first: approved ≠ settled. **Exception: designs 03 and 16 are frozen (ADR-0036 decision 3)** — they take no new amendments; new work in their areas gets its own one-page design on the lightweight track.

## Work ledger

**Open work is tracked as GitHub issues in this repo, on the org Project "assayd delivery" (`Quinyte` project 3).** These rules are kept by convention: no check enforces them. A new session, of any model, starts with `docs/roadmap/v0.6.md` and milestone `v0.6.0`, then the ledger itself: `gh project item-list 3 --owner Quinyte` and `gh issue list --label needs-human-decision`.

- **Every PR names its issue** (`Closes #N`, or `Refs #N` when it does not finish it). Work with no issue gets one before it starts; a typo fix may say `No issue` instead.
- **An issue points at the document that owns the item** — a design section, an ADR, a review record — and does not restate it. Where the two disagree, the document wins and the issue is the one to fix.
- **An owed item recorded in a design, ADR or review gets an issue in the same change**, labelled `follow-up`.
- **`needs-human-decision` marks what only the human can unblock.** No agent removes it; the human's answer is recorded in the owning document first.
- **Issues are public.** A `security-gap` issue names the gap and links the design; it never carries reproduction steps.

## Commands

```bash
make test          # fmt, vet, unit, envtest, chart — the pre-commit gate
make race          # anything touching shared state
make verify        # generated files are reproducible AND committed
make e2e           # k3d: create, build, load, helm install, test
DISTRO=kind make e2e
```

**Test layers, and what each can honestly claim.** unit (`api/`, `internal/`, `cmd/`) asserts against the *generated* artifact, never a fixture in the test file; `make unit` also runs the e2e fixtures' own tests, `test/responder/` and `test/mcpserver/` (#129). `test/docs` checks that every directory holding a test file, outside testdata, vendor, `_` and `.` directories and nested modules, is named by a package pattern of a `go test` line in the recipe of one of `test`'s direct prerequisites, and by one in the recipe of a target that a `make` line in ci.yml names (or in a hack/ script either recipe names), with `test/e2e` alone exempt from `make test` because it needs a cluster; that `make race` names what `make unit` names; and that no directory's tests are all excluded from a linux/amd64 build with cgo on, as CI builds them. It is a change detector over package lists, built on simple text rules, and not a shell or Make parser. Its rules: a `#` after the line's start, whitespace or a shell metacharacter ends a recipe, script or ci.yml `run` line; a recipe line that runs `go test` or a hack/ script with make's `-` prefix is refused; a `go test` line with no literal package pattern is refused; a target may have one tab-indented recipe under a `name:` line, and an inline `name: ; cmd` recipe, `name :` and a multi-target rule are not read. Shell and Make syntax beyond those rules (quoting, metacharacters, `cd`, `||`, pipes, variables, recursive make, transitive prerequisites, `.IGNORE`, make's flags), test flags, environment variables and CI conditions are not modelled; changes to the Makefile, ci.yml and hack/ scripts are reviewed by hand. `test/conformance`'s `cluster` files run only in `make conformance-cluster`, which CI does not run. envtest (`test/envtest/`) runs a real API server but **no kubelet**, so every availability assertion there is against a status the test itself wrote. e2e (`test/e2e/`) is the only layer that can claim a pod actually runs.

**On Colima, raise `fs.inotify.max_user_instances` before debugging a broken local cluster** — see `docs/supply-chain.md`. The default starves k3s and presents as something else entirely.

## Conventions

- Commits explain *why*, and state what is not done. Conventional prefixes for docs (`docs(designs):`).
- "assayd" is a codename (ADR-0001). Flag it before it reaches anything expensive to change — API groups, module paths.
- **The user decides, with reasoning shown.** Present options with trade-offs and a recommendation; never a silent choice, never a blank menu.

## If you are here to review

You are most likely a second opinion, deliberately from a different model. That is the point: a fresh reviewer of the *same* model found three blockers in code that had passed five rounds with a previous one, including an authorization bypass. A different model should be more orthogonal still.

Read `docs/architecture.md` (canonical), the design under review in `docs/designs/`, its ADRs, and prior reviews in `docs/designs/reviews/`. Then apply the rules above. Write findings as `BLOCKER` / `MAJOR` / `MINOR` with `file:line`, a concrete failure scenario, and a specific fix — then a verdict of `PASS` or `REVISE`.

**Disagreement with another model's review is signal, not noise.** Say so explicitly and argue it; do not defer.

Several agents run at once and can reach each other through `herdr`. Read **`docs/agent-protocol.md`** before messaging one: the channels are deliberately narrow, because two agents that talk freely converge, and a consensus reached between models is worth less than the disagreement it replaced. The short version — findings are files, clarification is a message, reviewers never reconcile with each other, and nobody asks a peer what they could determine by running something.

## Approval status

**Do not read "approved" as "settled."** An earlier version of this line said all 27 designs were approved and critique-passed. That was false, and it was the first thing every contributor read. Design 02's own header says it "is not approved and must not be cited as such"; design 03's approves only its first slice, which the human approved on 2026-09-12 after thirteen critiques, and says the rest "is not approved, and must not be implemented", even though its whole body was consolidated on 2026-09-10 — a consolidated document is not an approved one. Design 16 also approves only its first slice, which the human approved on 2026-09-14 after twelve critiques, and the rest of design 16 is not approved and must not be implemented. Design 03's amendments A84 and A85, both approved on 2026-09-23, A86, approved on 2026-09-24, and A89, approved on 2026-09-28, are the only other approvals the human has given. Design 16's amendments A20 and A21, which bring §1.1 level with build steps 1 to 7, were decided by the human on 2026-10-21, every item as recommended (PR #117), and folded into §1.1 (PR #124); its A22 and A23, which bring §1.1 level with build steps 8 to 10, were decided by the human on 2026-10-22, every item as recommended (PRs #128 and #132), and folded into §1.1 in turn; its A24, which writes the text of the changes the human decided for #122 and #123, was decided by the human on 2026-10-29, every item as recommended (PR #140), and was folded into §1.1 by the code PRs that built it: its A24.1 to A24.3, for #122 (PR #141), and the rest, for #123 (PR #142); its A25, which writes the text of the change the human decided for #133, was decided by the human on 2026-11-01, every open item as recommended (PR #146), its A25.5 on 2026-10-31, and was built and folded into §1.1 by the code PR for #133 (PR #148); its A26, which writes the text of the change the human decided for #135, was decided by the human on 2026-11-01, every item as recommended (PR #147), and was built and folded into §1.1 by the code PR for #135 (PR #149); its A27, which writes the text five follow-ups owe, for #137, #143, #151, #154 and #155, was decided by the human on 2026-11-03, every item as recommended (PR #156), and its A27.3 and A27.6 were folded into §1.1 by its decision record, and A27.1, A27.7 and A27.8 by the code PRs that built them, for #137 (PR #157), #154 (PR #158) and #155 (PR #160); and its A28, which writes the text of #144 and #145, was decided by the human on 2026-11-05, every item as recommended (PR #162), its A28.4 answered by keeping A26.2 (b), and was built and folded into §1.1 by the code PR for #144 (PR #163), together with design 02's A80, the requeue it depends on, which is recorded as decided in design 02 because design 02 has no approved part; and design 16's A29, which answers #139, was decided by the human on 2026-11-19, option (b), and was built and folded into §1.1 by the code PR for #139 (PR #165). All ten are recorded as decided, not as approved, in `humanDecidedParts` (`test/docs/approval_parts_test.go`), because design 16's Status line and README row name no approval of any of them. Every other design is not approved. Check the Status line of the design you are about to touch, and trust that over any summary — including this one. `docs/designs/README.md` carries the table; it summarises the Status lines and does not override them (ADR-0030 Amendment 1), and `make docs` fails when a Status line and its row disagree about approval.
