# Supply chain

ADR-0019 says agent images must be cosign-signed and design 07 §4 says the platform ships "as a cosign-signed OCI chart, all images pinned by digest, SBOM attached — **the same admission story agents get**." This page is how you check that assayd holds itself to the half that exists, without taking our word for anything.

**One correction before anything else, because it was the first sentence of this page.** It read: *"assayd's admission rejects agent images that are not cosign-signed (ADR-0019)"*. **Admission does no such thing.** What admission enforces is **digest-pinning** — a CEL rule on `spec.runtime.image` — and **nothing in this repository verifies any signature on an agent image or an agent card**. An Agent says so about its image on its own status — `ImageSignatureUnverified=True`, reason `SignatureVerificationNotBuilt` (design 02 A78) — and says whether a digest pins it. That condition speaks for assayd only: it does not detect a verifier you install beside it, so it reads `True` whether or not one exists. Signature verification arrives with the Sigstore policy-controller binding design 07 A2 chose, and digest-pinning is its precondition, because a signature is verified against a digest. The same false claim was corrected in the CRD comment and in the chart's `_helpers.tpl`; it survived here, in the opening line of the document about signatures, which is the worst place in the repository for it to survive.

So read what follows as a claim about **assayd's own released artifacts**, which are signed and verifiable, and not as a claim about what assayd enforces on yours.

## Verify a release

### Check the image signature and SBOM

Use cosign 3.1.5 to check the signing bundle and the separate software bill of materials (SBOM) attestation.

Set `TAG` to `v0.11.0-rc.2` and `RELEASE_COMMIT` to the full commit SHA at that tag. Set `IMAGE_DIGEST` to the operator image digest from the [exact GitHub release](https://github.com/Quinyte/assayd/releases/tag/v0.11.0-rc.2), not the chart digest. Stop if it differs from `operator.image.digest` in the [verified chart](install.md#8-verifying-artifacts).

<!-- assayd-release:image-verify -->
```bash
cosign verify-attestation --type https://sigstore.dev/cosign/sign/v1 --check-claims=true \
  --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/${TAG:?}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha "${RELEASE_COMMIT:?}" \
  "ghcr.io/quinyte/assayd-operator@${IMAGE_DIGEST:?}" &&
cosign verify-attestation --type spdxjson --check-claims=true \
  --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/${TAG:?}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha "${RELEASE_COMMIT:?}" \
  "ghcr.io/quinyte/assayd-operator@${IMAGE_DIGEST:?}"
```

The exact certificate identity names the release workflow at the tag's ref; the SHA flag separately binds the build commit. Neither check needs a registry login. If checking anonymously, use an isolated tool home and registry configuration with no credential helpers.

## Additional provenance checks

SLSA provenance is separate from the signing bundle and SBOM above. The bounded consumer recipe check does not cover either of these provenance commands. For releases with public provenance, you can check it separately:

```bash
cosign verify-attestation --type slsaprovenance1 "ghcr.io/quinyte/assayd-operator@${IMAGE_DIGEST:?}" \
  --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/${TAG:?}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Or, with an authenticated GitHub CLI (`gh auth status`), check the GitHub attestation:

```bash
gh attestation verify "oci://ghcr.io/quinyte/assayd-operator@${IMAGE_DIGEST:?}" --repo Quinyte/assayd \
  --cert-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/${TAG:?}"
```

## What is published, and where

| Artifact | Location | State, as verified from outside at v0.4.0 |
|---|---|---|
| Operator image | `ghcr.io/quinyte/assayd-operator` (amd64, arm64) | published, cosign-signed, SBOM attested, SLSA provenance attached — **provenance is conditional, see below** |
| Helm chart | `oci://ghcr.io/quinyte/charts/assayd` | published, cosign-signed, pinned to the image by digest |

**SLSA provenance is not unconditional.** The `SLSA provenance` upload step in `release.yml` runs only if GitHub reports the repository as public. The image job warns if it skips that step: uploading a signed image with an SBOM is not provenance verification. The table records what was measured at v0.4.0, not a guarantee for every tag.

Both are published by `.github/workflows/release.yml`. **Two things trigger it, not one**, and this page said "only … on a `v*` tag": a push of a `v*` tag, **and `workflow_dispatch` with a `tag` input**.

**A dispatch is NOT equivalent to a tag push, and treating it as one was the hazard.** On dispatch the requested version comes from the input, but neither publisher's checkout takes a `ref:`: both build `github.sha`, the commit of the ref the run was started from. Without a guard, dispatching `tag: v0.4.1` from `main` could publish, sign and attest `main`'s code as `0.4.1`.

**The guard.** Before either package push, the image job requires an exact `refs/tags/<tag>` ref and a supported tag (`vX.Y.Z` or `vX.Y.Z-rc.N`). On tag push it derives the tag from the ref; on dispatch the input must name that same tag. It also refuses to publish if the exact-tag GitHub Release already exists or cannot be checked (only HTTP 404 confirms absence). `make release-workflow` (`test/release/`), in `make test` and CI, exercises the actual guard and checks that dependent jobs do not bypass it. `v0.5.0` was the first release with the dispatch ref guard, not the first with the exact-Release check.

**A dispatch runs the `release.yml` on the ref it was started from**, not the one on `main`. So the guard covers a dispatch only when that ref's `release.yml` contains it. No tag up to and including `v0.4.1` does; `v0.5.0`'s does. For a run whose `release.yml` contains the guard, it refuses:

- a dispatch from a branch, with any tag input — `main` once `main` carries the guard;
- a dispatch from one tag that names another, such as `v0.5.0` dispatched as `v0.5.1`;
- a dispatch whose input is not the tag's exact name, such as `0.5.0` for `v0.5.0`. That one used to publish the right code; it is now refused too, because the rule is one string comparison and not a guess.

What the guard does **not** do:

- **It does not protect a run of an older `release.yml`.** A dispatch from any tag up to and including `v0.4.1`, or from any branch whose `release.yml` predates the guard, still builds that ref and publishes it under whatever name you type.
- **It changes nothing a verifier downstream sees.** The certificate still names the ref the run started from. A consumer cannot learn from the signature that the guard ran. Use the commands below to check what you pulled.

**The certificate can tell you, and the default verification command does not ask.** An earlier version of this paragraph said "nothing downstream can tell" and then told you to check the certificate's `Subject` for the commit. Both were wrong, and the second more dangerously: the **Subject (SAN) is the workflow identity, and it ends in a `ref`, not a commit** — `https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/v0.4.1` for a tag build, `…@refs/heads/main` for a dispatch from `main`. Someone following that instruction would read a ref and believe they had checked a commit. The **commit** lives in a different claim, which cosign exposes as its own flag.

Two claims, two flags — ask for the one you mean.

### Historical: v0.4.0 measurements (2026-09-23)

The block below was checked against v0.4.0 on 2026-09-23. For newer releases, use the parameterized recipe at the top of this page.

```bash
IMAGE=ghcr.io/quinyte/assayd-operator
DIGEST=sha256:232673c6ecbc0a497a6076cd0914e56286ae6f960ecc35ebffacb7bcf0241823   # v0.4.0

# Was it built from the TAG's ref? (a ref, not an event: a dispatch started from
# refs/tags/v0.4.0 passes this too. The trigger is its own claim, checked with
# --certificate-github-workflow-trigger.)
cosign verify "${IMAGE}@${DIGEST}" \
  --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/v0.4.0" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

# Was it built from a specific COMMIT? (the sha claim, not the Subject)
cosign verify "${IMAGE}@${DIGEST}" \
  --certificate-identity-regexp '^https://github.com/Quinyte/assayd/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-github-workflow-sha "$(git rev-parse v0.4.0^{commit})"
```

Both pass. The same identity with `…@refs/heads/main` fails, and so does the sha check with a wrong commit. The second command needs a clone that has the tag; `v0.4.0^{commit}` is `e061faca8863dabae4b475717a60db0175e9557d`. `--certificate-github-workflow-trigger push` also passes for v0.4.0, and `workflow_dispatch` fails.

**The workflow's own verification requires the exact tag identity** ([#184](https://github.com/Quinyte/assayd/issues/184)). Each of its `cosign verify` steps passes `--certificate-identity https://github.com/<owner>/<repo>/.github/workflows/release.yml@refs/tags/v<version>`, the identity this page tells you to verify, in place of the start-anchored regexp it used to pass. `make release-workflow` runs each verify step's own script against a stub `cosign`, for two versions. It fails if any call accepts another identity, or if any artifact's check changes subcommand, type or target. The `version` step checks the supported release-tag format before anything is published. It refuses `0.7.0`, which could never match the identity, and `vnext`, which is not a release. Before the change, the exact identity was checked by hand: it passes for the images that charts 0.6.0 and 0.5.0 pin, and fails for both with `…@refs/tags/v0.4.1`. These checks still run *after* the artifact is pushed and signed, so a wrong-ref run fails half-published, the v0.2.0 shape this page documents below. The guard above refuses the same wrong-ref case *before* anything is published, for runs of a workflow that contains it. The first release run with this check was the release-candidate tag `v0.7.0-rc.1` (release run 48852968728). It passed, and its results are recorded on [#184](https://github.com/Quinyte/assayd/issues/184).

**Before creating or pushing a stable tag, obtain separate, explicit owner authorization for that exact stable version.** Approval for a release candidate, or a successful candidate run, does not authorize the stable tag. A tag push starts the package publisher, so do not wait for the GitHub Release step to seek approval.

Before using the tag-triggered publisher, confirm that effective repository rules restrict **creation** of matching release tags to authorized actors, as well as preventing unauthorized updates and deletion. If effective tag protection cannot be guaranteed, require an explicit approval gate **before any package write**; do not use this publisher until that gate is in place. This runbook does not confirm which rules or bypasses are effective for the organization.

Once those prerequisites are met, **prefer a tag push.** If you must dispatch, start it from the tag itself (`refs/tags/<tag>` in "Use workflow from") on a tag whose `release.yml` has the guards above, and run the first command above against what was published.

**Check the prepared tag before pushing.** Run `go run -mod=readonly ./hack/release-pin prepare . <tag> <commit>` from the exact candidate checkout with its full commit SHA (for example `git rev-parse HEAD`). It compiles the consumer recipe with placeholder digests, requires the newest changelog section to be the requested tag, and checks the supported upgrade series and previous stable release. The publisher repeats this check before the image or chart can be pushed and requires the preparation receipt to name its exact tag and SHA. It is a static preparation check, not OCI, signature, provenance or cluster verification. The read-only verifier below is still required.

**Package publication is not a GitHub Release.** The image and chart jobs push, sign and check their own uploads; the image job also verifies its SPDX SBOM attestation. The `record` job binds both digests to the exact public tag commit and the publishing run. Tag identity comes from an anonymous HTTPS Git fetch of the exact ref into a private repository, with a 15-second hard fetch deadline and no more than four annotated tag objects before the commit. Published Release metadata is a separate anonymous GitHub REST read. It can be refused through no fault of the run: GitHub allows 60 anonymous reads an hour from one source address, and hosted runners share addresses. The two checks that read it, the exact-tag absence check and the published record lookup, ask again after a timeout, an HTTP 403 or 429, or a server error (5xx). They wait a minute, or longer when a used-up hourly limit resets later than that or GitHub's `Retry-After` asks for more seconds, and give up after the third attempt or when the waits would pass 65 minutes in all. Any other status or transport error, and an existing Release, is final on the first answer. A tag or digest mismatch is never retried. Creating the Release is never retried. `verify-release.yml` takes that same-run record with read-only permissions, checks the tagged instructions and artifacts, and requires a separate successful `below-floor`, `floor-smoke`, and `upgrade` job on native Linux/amd64. A manual verifier dispatch instead starts from an already published exact-tag Release; it does not publish anything. The historical `v0.7.0` dispatch is a negative diagnostic, not a substitute for any required row. On `main`, the manual `stale-doc-pin` and `wrong-digest` controls require a published `v0.8.0` or newer tag (including RCs). Each checks the exact published Release, changes one input in a private copy, and reruns the ordinary preflight checks. Both are expected to fail for their named mismatch and must not start cluster rows or emit a release verdict. Use `control: none` for the historical `v0.7.0` diagnostic.

**The Release gate requires public SLSA v1 provenance.** After checking the tagged instructions and OCI artifacts, the read-only verifier uses pinned Cosign 3.1.5 and the trusted provenance helper to check the operator image at the resolved image digest, bound to `release.yml` at the exact tag and commit. This is separate from the signing bundle and SBOM. Missing, invalid, or mismatched provenance stops the workflow before cluster setup; only the exact provenance-checked record and success of all required rows can yield `verified_record`. The historical `v0.7.0` check still stops at the untouched stale install pin, before OCI or provenance verification. Only `finalize` has permission to create the Release: it requires the identical verified record, rechecks Release absence, then checks the public tag and both GHCR tag mappings again, last because the absence check can wait. It creates once with the exact digest record in the notes. Stable tags require reviewed notes in `docs/release-notes/<tag>.md`; an RC may use generated notes and is never marked latest. There is no draft, edit, or separate latest-marking step.

**Artifact Hub.** The chart job adds two annotations to the packaged chart: the operator image by digest, so that [Artifact Hub](https://artifacthub.io) can list and scan it, and a prerelease mark on an RC. After `finalize`, the `listing` job pushes `charts/artifacthub-repo.yml` to the chart repository's `artifacthub.io` tag, where Artifact Hub looks for the owner's repository ID. The tag is not a chart, it is not signed, and a failed push there changes neither the Release nor its packages.

**Recovery.** Failed verification can leave the GHCR bytes without a Release. For a transient failure, retry failed verification jobs with the same producer record instead of repushing packages. The same goes for a public Release read that logged `giving up` in a verification job or in `finalize`; in the `image` job it stops before any push, so re-run that job. If create returns an ambiguous result, inspect the exact-tag Release before any recovery; do not edit it, move the tag, or repush over it. The public Git and registry checks are not an atomic transaction. Keep release tags immutable and do not run a competing publisher or create the Release out of band.

**GHCR creates a new package private, whatever the repository's visibility,** and GitHub offers no API to change it. Each package is made public by hand in its package settings. **Both existing packages were made public on 2026-09-11.** Without any credentials, `ghcr.io/quinyte/assayd-operator:0.2.1` and `ghcr.io/quinyte/charts/assayd:0.2.1` pull (HTTP 200), `helm show chart oci://ghcr.io/quinyte/charts/assayd --version 0.2.1` answers, and `cosign verify` of the image signature succeeds. The same holds for `0.3.0`, checked on 2026-09-14 with no credentials: the image and the chart manifests answer HTTP 200. Any **new** package a future release creates will still start private, and needs the same manual change before anyone outside the organization can pull it.

**Use v0.2.1, not v0.2.0.** On 2026-09-11 a history scrub re-pointed the `v0.2.0` tag, and that re-ran its release. The re-run moved the image tag `ghcr.io/quinyte/assayd-operator:0.2.0` to a newly built image. It signed that image, then failed before attaching an SBOM or provenance: the SBOM action tried to upload to the already-existing GitHub Release without write permission, and `release.yml` no longer does that. So:

- **The `0.2.0` chart is still sound.** It pins the original, fully attested image by digest.
- **The `0.2.0` image tag is not.** Pulled by tag, it gets the unattested image, and `cosign verify-attestation` against that tag fails.

v0.2.1 is a clean re-release. It was verified from outside: signature, SBOM attestation (verified by the release run's own step), SLSA provenance, and a chart pinned to exactly the image's digest.

**For the newest stable tag, see the [GitHub Releases page](https://github.com/Quinyte/assayd/releases).** From v0.6.0 on, each GitHub Release records that release's own check from outside CI. **This page has not re-verified v0.6.0, v0.5.0 or v0.4.1**, apart from one check by hand for #184: the image signatures that charts 0.6.0 and 0.5.0 pin verify under the exact tag identity. The paragraph below still describes v0.4.0, the last release this page records a full check of from outside. Nothing else here should be read as a statement about v0.4.1's, v0.5.0's or v0.6.0's published artifacts. v0.5.0's release notes report checks made after publishing (`cosign verify`, both `verify-attestation` types and `gh attestation verify`); this page has not repeated them and does not claim them, and no such check of v0.4.1 is recorded anywhere.

**The last full check from outside documented on this page is of v0.4.0**, made on 2026-09-15 by hand. The image `sha256:232673c6ecbc0a497a6076cd0914e56286ae6f960ecc35ebffacb7bcf0241823` passes `cosign verify` and both `verify-attestation` types, and the chart `0.4.0` pins exactly that digest and passes its own `cosign verify`. v0.3.0 remains published and verifiable; its image is `sha256:30449f7ea1348ec393158997439bb2a6fddc78cb0fbf149b04614251add8643d`.

**v0.1.x were published under the project's old name,** as `plume-operator` and `charts/plume`. v0.1.0 came from the repository's earlier home, and v0.1.1 from the Quinyte organization. Those packages were **deleted on 2026-09-11**, when the rename was finished, because nothing will be published under the old name again. Their tags remain, and so do their signatures' Rekor entries, which are immutable. The artifacts do not, so neither release can be installed or verified today. v0.2.0 is the first release under the assayd name.

## Signing is keyless, and that is the point

Signatures come from Fulcio and are logged in Rekor, using GitHub's OIDC token — **there is no private key**. Nothing to store, rotate, or leak, and no "someone with the key signed it" to reason about. The signature binds an artifact to *a workflow, in a repository, at a commit*, which is a stronger and more checkable claim.

The identity you verify against is a workflow, not a person. Use the exact `--certificate-identity` with the workflow path and the tag's ref; see [Verify a release](#verify-a-release) at the top of this page. A regexp match is weaker and kept only under historical headings.

## Read the SBOM before you run it

The SBOM is attached as a signed attestation rather than a release file, because an SBOM nobody can verify is documentation, not evidence. The [Verify a release](#verify-a-release) recipe checks it with the exact workflow identity.

**SLSA build provenance is attached to the registry from v0.2.0 on — while the repository stays public.** v0.1.x had none, because GitHub's attestation API refuses a user-owned private repository, and that is still a live condition rather than history: the step is guarded by `if: github.event.repository.visibility == 'public'`, so the image job can upload a signed, SBOM-attested image without provenance and warns when it skips the upload. Check, do not assume.

## Digests, not tags

The chart takes `operator.image.digest`, and **the digest wins over the tag when both are set** — the tag is dropped from the rendered reference rather than carried alongside it, because `repo:tag@digest` resolves by digest and the tag then reads as though it mattered.

A tag can be repointed at other content after it was signed. A digest names the content. The release workflow pins the published chart to the image digest it just published and verified. Follow the [published chart install](install.md#path-a-published-chart-0110-rc2-bring-your-own-gateway) to install from the verified chart archive without overriding that pin.

The chart **in the repository** carries an empty `digest`, because only a release knows it. Installing from a checkout therefore resolves by tag, unless you pass `--set operator.image.digest=sha256:...`.

## What is NOT yet true

Stated plainly, because a supply-chain page that overclaims is worse than none:

- **The chart in a checkout is not pinned.** Only the published chart carries the digest; see above.
- **No `.sig` verification at install time.** Nothing forces a cluster to reject an unsigned assayd chart; that is the Sigstore policy-controller's job (design 07 A2 chose it; A3 defines its enforcement contract) and assayd does not ship one for itself yet. It does not enforce this for agent images either: admission there checks digest-pinning only and verifies no signature, as the correction at the top of this page says.
- **A new package starts private.** GHCR sets visibility at creation, and GitHub has no API to change it. If a release ever publishes under a new package name, someone with admin rights on the organization has to make it public by hand. Until then, anyone outside the organization is refused with `403`. See above.
- **Public SLSA provenance is required by the hosted Release gate, not by the bounded consumer recipe.** If the producer skips the provenance upload, the signed image and SBOM alone cannot authorize a Release. The historical observations on this page were manual; they are not evidence of a hosted gate run.
- **This page trails the tags.** It is hand-maintained, nothing regenerates it, and `v0.4.1` and `v0.5.0` are tagged while this page's verified-from-outside record stops at `v0.4.0`. Read a version claim here as "last checked", never as "current".

## For reviewers

The bar this page claims to meet is the one assayd imposes on its users. If any item under "not yet true" would block adoption, say so — the gap is recorded here precisely so it is arguable rather than discovered.

## Running the loop locally

```bash
make e2e          # k3d: create, build, load, helm install, test
DISTRO=kind make e2e
```

A k3d run names its own cluster, so any number can run at once. A kind run does
not: it uses `kind-assayd-local` unless `CLUSTER` names another, so two kind runs
at the same time collide. Give each its own cluster, created first with
`kind create cluster --name`.

**On Colima, raise the inotify instance limit first.** The default is 128, and
every Kubernetes component wants watchers — with more than one k3d or kind
cluster resident, the k3s API server fails to start with `error creating
fsnotify watcher: too many open files`. The cluster is *created*, so the failure
presents as a missing load balancer or an unreachable API, which sends you
looking at the wrong thing:

```bash
colima ssh -- sudo sysctl -w fs.inotify.max_user_instances=8192
colima ssh -- sudo sh -c 'echo fs.inotify.max_user_instances=8192 > /etc/sysctl.d/99-inotify.conf'
```

Give the VM real resources too — `colima start --cpu 8 --memory 16`. This is not
assayd-specific; it affects any multi-cluster local Kubernetes work.
