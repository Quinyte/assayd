# Contributing to assayd

Thank you for considering it. This document is short on ceremony and specific about the two or three things this project is genuinely strict about, because those are the ones that will get a pull request sent back.

## Your first PR in 30 minutes

### Prerequisites

| Tool | Version | Check |
|------|---------|-------|
| Git | any recent | `git --version` |
| Go | 1.27.0+ (`go.mod`) | `go version` |
| GNU make and Bash | any recent | `make --version`, `bash --version` |
| A GitHub account | | |

That is all `make unit` needs. With no C compiler installed, run it as `CGO_ENABLED=0 make unit`. The full `make test` also needs Helm (for `make chart`) and downloads envtest binaries on first run.

### Fork, clone, verify

Fork `Quinyte/assayd` on GitHub, then clone **your fork**: copy its clone URL from the green **Code** button. Pushing over HTTPS needs a credential; see GitHub's [authenticating with the command line](https://docs.github.com/en/get-started/getting-started-with-git/about-remote-repositories#cloning-with-https-urls), or use the SSH URL.

```bash
git clone https://github.com/YOUR-USERNAME/assayd.git   # your fork's URL
cd assayd
make unit
```

This runs the unit tests only: no cluster, no Docker. It took about 23 s with a warm Go build cache and about 37 s with a cold one, plus the first module download.

### Pick an issue

Look for [`good first issue`](https://github.com/Quinyte/assayd/labels/good%20first%20issue). Each one carries acceptance criteria, in the issue or in a comment, with the files involved and how to verify. Read the document the issue points at first.

### Branch, commit, push

```bash
git config user.name  "Your Name"          # first time only
git config user.email "you@example.com"    # first time only
git checkout -b fix/short-description
# ... make your change ...
git add -- path/to/changed-file           # substitute the paths you changed
git commit -s -m "fix(component): short description"
git push origin fix/short-description       # origin is your fork
```

**Sign every commit** (`-s`, see below). Use [Conventional Commits](https://www.conventionalcommits.org/): `fix`, `feat`, `docs`, `test`, `refactor`. The body explains *why* and states what is *not* done.

### Open the PR

On GitHub, open a pull request from your branch to `Quinyte/assayd:main`. Put `Closes #N` in the description if the PR finishes issue N, or `Refs #N` if it does not.

### What happens next

CI runs, among other jobs, `make verify` (generated files match), `make vet`, `make unit`, `make race`, `make envtest`, `make chart`, `make conformance`, `make docs`, and two e2e lanes. Locally, `make test` is the pre-commit gate. A reviewer will check the diff against `AGENTS.md` rule 1: **if you add a test, break the thing it tests and show that the test fails.** A test that passes both ways measures nothing.

---

## Sign your commits (DCO)

assayd uses the [Developer Certificate of Origin](https://developercertificate.org/), not a CLA. Signing off certifies that you wrote the patch or otherwise have the right to submit it under the project's licence; it transfers nothing and takes one flag:

```
git commit -s -m "your message"
```

That appends `Signed-off-by: Your Name <your@email>`, which must match your commit author. `git commit -s --amend` fixes a commit you forgot it on; `git rebase --signoff main` fixes a branch.

**Why DCO and not a CLA**: a CLA's one real advantage is that it lets a project relicense later, and ADR-0015 has foresworn relicensing. Asking contributors to sign away rights for a power the project has promised not to use would be a cost with no purchase.

## Before you write code

**Read `AGENTS.md`.** It carries the rules this project learned the hard way, the commands, and — most usefully — what each test layer can honestly claim. It is model-neutral and is the single source; `CLAUDE.md` points at it rather than duplicating it.

**Check the design's Status line, and trust it over any summary.** "Approved" here does not mean "settled" or "buildable". Design 02's own header says it is not approved; design 03's says RE-OPENED, do not implement. `docs/designs/README.md` has the table. This matters more than it sounds: an earlier version of the front page told every new contributor that all 27 designs were approved and critique-passed, and that was false.

## The three rules that get a PR sent back

**1. Reproduce a finding before fixing it.** A fix for a bug nobody observed is a change with no evidence behind it. Show the failure first — a test that fails, a command whose output you paste, a cluster you can point at.

**2. Mutation-check every behavioural claim.** If you add a test, break the thing it tests and show the test fails. A test that passes both ways measures nothing, and this repository has shipped several. **A mutation that does not compile is INVALID, not survived** — so is a run that never reached the tests.

**3. "It was refused" is not evidence about *which* rule refused.** If you assert that a policy, an admission rule or a network rule denied something, prove it was that one. Several times here a denial has come from RBAC, a race, or an unreachable service while the test recorded it as the control working.

These are not stylistic. Each is written down because this project has been wrong in exactly that way and the record is in the amendment histories.

## Changing a design

Designs are not documentation of the code; the code is downstream of them. If your change contradicts a design, amend the design in the same pull request. Amendments are **numbered and kept** — never rewrite history to match a later decision, and never delete a line that argues against your change. Address it in the text instead.

**When an amendment claims something about another design, read that design first.** The most common defect in this repository's history is a confident claim about what a neighbouring document says. Quote it and cite the line.

## Testing

| Command | What it runs |
|---------|--------------|
| `make unit` | unit tests only — no cluster, no Docker |
| `make test` | unit, envtest, chart, docs, conformance — the pre-commit gate |
| `make e2e` | k3d: a real cluster, a real gateway, real agents |

`make e2e` builds and pushes the fixtures, installs Gateway API and agentgateway, and runs the suite. It needs Docker and k3d. Some tests **skip and report an axis unverified** rather than pass — NetworkPolicy enforcement is the CNI's, and on a CNI that does not implement it a policy is accepted and does nothing. A skip that says "unverified" is the honest result and is not a failure to fix by making it pass.

**On Colima, raise `fs.inotify.max_user_instances` before running clusters** — see `docs/supply-chain.md`. The default starves k3s and kind, and the failure presents as something else.

## Pull requests

Small and single-purpose. Explain what you observed, not only what you changed — the commit messages in this repository are long on purpose, and the good ones say what was measured and what is still not known. If something in your change is unproven, say so in the PR; an acknowledged gap is fine and a silent one is not.

By contributing you agree your work is licensed under Apache-2.0 and that you have signed off under the DCO.

## Reporting a vulnerability

Not here — see `SECURITY.md`. Please do not open a public issue or a fixing PR before disclosure.
