<!--
SPDX-FileCopyrightText: 2026 Quinyte
SPDX-License-Identifier: Apache-2.0
-->

# test/docs — documentation consistency tests

This package checks that every test directory is named in both a Makefile recipe and CI, that links resolve, that approval status is consistent across documents, and that the install guide's version pins follow the latest release.

| Test | Purpose |
|---|---|
| `releasepins_test.go` | Checks `--version X.Y.Z` and `--version=X.Y.Z` in `docs/install.md` against either the first released heading in `CHANGELOG.md` or the `AGW_VERSION` default in `hack/lib.sh`, catching stale agentgateway pins as well as stale assayd pins. `charts/assayd:X.Y.Z`, `refs/tags/vX.Y.Z`, and `releases/tag/vX.Y.Z` must match the assayd release only; tags on agentgateway chart URLs must match `AGW_VERSION`. All comparisons include prerelease and build suffixes. |
| `releasenotes_test.go` | Checks that every link in `docs/release-notes/v*.md` is a full `https://` URL, because the release workflow publishes that file as the GitHub Release body, where a relative link opens the wrong address. A link to a file in this repository must name the file's own tag. For the newest release in `CHANGELOG.md`, `links_test.go` also checks those links' paths and anchors against the checkout. Image sources and links to other sites are not checked. |

A published-chart command must carry a `--version` pin unless the chart reference already includes a tag or digest; put each reference without a tag or digest on its own logical line (including continuations). Every `--version` occurrence in `docs/install.md` must be followed by an exact version literal as one shell word. The value starts immediately after `=`, or follows a space or tab that remains after removing line continuations. Variables, escapes, trailing punctuation (including backticks), and bare mentions of the flag fail the check. In prose, describe the version in words or point to a command block instead of showing the flag. For chart tags, release links, and signature identities, the whole version token must match; an extra component or trailing period is not ignored. The test also fails if it finds no pins, if either source version is missing, or if the two source versions are equal.

The test does not infer which chart owns a flag. A flag using the other chart's current version passes, for example an assayd flag set to `AGW_VERSION`.

This guard catches stale pins accidentally left at release time; it does not try to reject every malformed shell spelling. It does not check the `CHART_DIGEST` value, digest-form OCI references, or YAML `version` and `appVersion` fields. Checking the published digest and verifying the release end to end belong to the post-release verification workflow ([#315](https://github.com/Quinyte/assayd/issues/315)).

## Test-discovery grammar

`whatruns_test.go` checks that every test directory is named in BOTH `make test`'s recipes (a `go test` line in a prerequisite of `test`) AND CI (a `go test` line in a target `.github/workflows/ci.yml` invokes, or in a hack/ script either recipe names). Only `test/e2e` is exempt from `make test` because it needs a cluster. It also checks that no directory's tests are all excluded from a linux/amd64 build with cgo on, as CI builds them (`test/docs/whatruns_test.go:~393-411`).

It is a change detector over package lists, built on simple text rules, and not a shell or Make parser. Its rules:

- A `#` after the line's start, whitespace or a shell metacharacter ends a recipe, script or ci.yml `run` line.
- A recipe line that runs `go test` or a hack/ script with make's `-` prefix is refused.
- A `go test` line with no literal package pattern is refused.
- A target may have one tab-indented recipe under a `name:` line, and an inline `name: ; cmd` recipe.
- `name :` and a multi-target rule are not read.

**Not modelled**: shell and Make syntax beyond those rules (quoting, metacharacters, `cd`, `||`, pipes, variables, recursive make, transitive prerequisites, `.IGNORE`, make's flags), test flags, environment variables and CI conditions. Changes to the Makefile, ci.yml and hack/ scripts are reviewed by hand.

## Approval-status tests

`approval_parts_test.go` holds the lists of human approvals and decisions. Any change to these tables records a human decision and must be accompanied by an ADR amendment.

- `humanApprovedParts` — parts the human approved (first slices and amendments).
- `humanDecidedParts` — amendments decided as recommended but not separately approved.

The tests check:
1. Each design's Status line agrees with its README row about approval.
2. The approval index (`docs/designs/README.md`) names every approved part.
3. AGENTS.md and CLAUDE.md point to the index (they do not carry duplicate lists).
4. No contributor doc (AGENTS.md, CLAUDE.md, README.md, docs/status.md) claims an amendment was approved or decided on a date the index does not record.
5. No document carries a stale list of approvals.
