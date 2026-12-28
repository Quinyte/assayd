# AGENTS.md — assayd

**This file is the model-neutral source of truth for how to work on assayd.** Codex, Cursor, Copilot, Gemini and anything else that reads `AGENTS.md` starts here. `CLAUDE.md` carries the Claude-specific skill mechanics and defers to this file for everything else — so a rule lives in exactly one place and no model gets a different version of it.

assayd ("graphene" in early drafts) is a lightweight, Kubernetes-native agent platform. See the [README](README.md) for what assayd is, [`docs/roadmap/v0.10.md`](docs/roadmap/v0.10.md) for the v0.10.0 plan and its outcome (no v0.11 roadmap is adopted yet), and [ADR-0036](docs/decisions/0036-gate-and-policy-positioning-and-lightweight-design-track.md) for the decision behind it. Where the roadmap and ADR-0036 disagree, ADR-0036 wins.

**Phase: implementing P1, under the scope reset of ADR-0030.** v0.6.0, the first usable release, was published and verified on 2026-12-11 (`docs/roadmap/v0.6.md`). v0.7.0, a hardening release, was published and verified on 2026-12-13 (`docs/roadmap/v0.7.md`). v0.8.0 was published on 2026-12-24 (`docs/roadmap/v0.8.md`), and v0.9.0 on 2026-12-26 (`docs/release-notes/v0.9.0.md`; it had no roadmap file). The v0.10.0 plan in `docs/roadmap/v0.10.md` is built, and the roadmap records its outcome; milestone `v0.11.0` holds what moved on, and org Project 3 also tracks follow-ups outside the milestones. See `docs/status.md` for the detailed status narrative.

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

**Open work is tracked as GitHub issues in this repo, on the org Project "assayd delivery" (`Quinyte` project 3).** These rules are kept by convention: no check enforces them. A new session, of any model, starts with milestone `v0.11.0` and the outcome in `docs/roadmap/v0.10.md` (no v0.11 roadmap is adopted yet), then the ledger itself: `gh project item-list 3 --owner Quinyte` and `gh issue list --label needs-human-decision`.

- **Every PR names its issue** (`Closes #N`, or `Refs #N` when it does not finish it). Work with no issue gets one before it starts; a typo fix may say `No issue` instead.
- **An issue points at the document that owns the item** — a design section, an ADR, a review record — and does not restate it. Where the two disagree, the document wins and the issue is the one to fix.
- **An owed item recorded in a design, ADR or review gets an issue in the same change**, labelled `follow-up`.
- **`needs-human-decision` marks what only the human can unblock.** The human's answer is recorded in the owning document first. Under the owner's standing instruction of 2026-12-07, an agent may then remove the label itself after checking the impact; the instruction is permission to remove the label, not a decision on any item: the decision must be explicit and recorded, and removing the label must not signal an approval that has not been given. The agent comments on the issue saying where the decision is recorded. An agent never removes it from an item the human has not decided.
- **Issues are public.** A `security-gap` issue names the gap and links the design; it never carries reproduction steps.

## Commands

```bash
make test          # fmt, vet, unit, envtest, chart — the pre-commit gate
make race          # anything touching shared state
make verify        # generated files are reproducible AND committed
make e2e           # k3d: create, build, load, helm install, test
DISTRO=kind make e2e
```

**Test layers, and what each can honestly claim.** unit (`api/`, `internal/`, `cmd/`) asserts against the *generated* artifact, never a fixture in the test file; `make unit` also runs the e2e fixtures' own tests, `test/responder/` and `test/mcpserver/` (#129). `test/docs` checks that every test directory is named in BOTH `make test`'s recipes AND CI (only `test/e2e` is exempt from `make test`), that `make race` names what `make unit` names, and that no directory's tests are all excluded from a linux/amd64 build with cgo on — it is a change detector, not a Make parser; see `test/docs/README.md` for the grammar. `test/conformance`'s `cluster` files run only in `make conformance-cluster`. CI runs it in its own workflow, `conformance-cluster.yml`: weekly, by hand, and on a pull request that changes the pin files that workflow names. It is not a required check (#179). envtest (`test/envtest/`) runs a real API server but **no kubelet**, so every availability assertion there is against a status the test itself wrote. e2e (`test/e2e/`) is the only layer that can claim a pod actually runs.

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

**Do not read "approved" as "settled."** A design's own Status line is the source of truth; `docs/designs/README.md` carries the approval index and the table of every design. Check the Status line of the design you are about to touch, and trust that over any summary — including this one. `make docs` fails when a Status line and its row disagree about approval.
