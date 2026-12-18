// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const installRecipe = `helm --kube-context "${CONTEXT:?}" install assayd "${ASSAYD_CHART_FILE:?}" \
  -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" --timeout 5m`

const renderRecipe = `helm template assayd "${ASSAYD_CHART_FILE:?}" --is-upgrade \
  --kube-version "${KUBE_VERSION:?}" -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" > "${RENDERED_FILE:?}" &&
helm --kube-context "${CONTEXT:?}" get manifest assayd -n "${RELEASE_NS:?}" \
  --revision "${DEPLOYED_REVISION:?}" > "${STORED_MANIFEST:?}"`

const upgradeRecipe = `: "${OPERATOR_NS:?}" "${CONTEXT:?}" "${RELEASE_NS:?}" "${VALUES_FILE:?}" &&
helm show crds "${ASSAYD_CHART_FILE:?}" > "${CRDS_FILE:?}" &&
kubectl --context "${CONTEXT:?}" apply --server-side --force-conflicts -f "${CRDS_FILE:?}" &&
helm --kube-context "${CONTEXT:?}" upgrade assayd "${ASSAYD_CHART_FILE:?}" \
  --reset-values -n "${RELEASE_NS:?}" -f "${VALUES_FILE:?}" --timeout 5m`

const signatureArgs = `  --certificate-identity "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/${TAG:?}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com --certificate-github-workflow-sha "${RELEASE_COMMIT:?}" \
`

const chartRecipe = `cosign verify-attestation --type https://sigstore.dev/cosign/sign/v1 --check-claims=true \
` + signatureArgs + `  "ghcr.io/quinyte/charts/assayd@${CHART_DIGEST:?}" &&
helm pull "oci://ghcr.io/quinyte/charts/assayd@${CHART_DIGEST:?}"`

const imageRecipe = `cosign verify-attestation --type https://sigstore.dev/cosign/sign/v1 --check-claims=true \
` + signatureArgs + `  "ghcr.io/quinyte/assayd-operator@${IMAGE_DIGEST:?}" &&
cosign verify-attestation --type spdxjson --check-claims=true \
` + signatureArgs + `  "ghcr.io/quinyte/assayd-operator@${IMAGE_DIGEST:?}"`

const (
	installOpening      = "For the published chart, [prepare the Gateway and your values](#prepare-the-gateway-for-path-a) first. Use the same explicit `CONTEXT` here."
	pinHeading          = "#### Check the published version\n\n"
	installHeading      = "#### Install this version\n\n"
	renderHeading       = "#### Render and read the stored manifest\n\n"
	upgradeHeading      = "#### Compare Namespaces and upgrade\n\n"
	upgradeSection      = "\n## 6. Upgrading\n\n### Path A: Upgrading from the published chart\n\n"
	migrationSection    = "\n### Changing namespace settings on an existing release\n\nUse a reviewed migration procedure.\n"
	chartSection        = "\n## 8. Verifying artifacts\n\n### Verify and select the chart archive\n\n"
	imageSection        = "## Verify a release\n\n### Check the image signature and SBOM\n\n"
	releaseURL          = "https://github.com/Quinyte/assayd/releases/tag/v0.8.0-rc.1"
	pinInstructions     = "Pull the published version in an empty scratch directory. Stop unless Helm reports the chart OCI manifest digest from [Verifying artifacts](#8-verifying-artifacts). Do not install this tag-pulled archive."
	installInstructions = "Use the absolute `ASSAYD_CHART_FILE` selected in [Verifying artifacts](#8-verifying-artifacts). Do not use the archive from the version pull."
	renderInstructions  = "Use the absolute `ASSAYD_CHART_FILE` selected in [Verifying artifacts](#8-verifying-artifacts) for the target release and the same overrides for rendering and upgrading. Run `helm --kube-context \"${CONTEXT:?}\" history assayd -n \"${RELEASE_NS:?}\"` and set `DEPLOYED_REVISION` to the latest revision only if it is deployed. Stop if the history read fails, the revision is ambiguous, or the latest revision is not deployed."
	upgradeInstructions = "Before applying CRDs or upgrading, compare the Namespace names in `STORED_MANIFEST` and `RENDERED_FILE` from the preceding step. Stop if either manifest cannot be read or parsed, contains no objects, or if any stored Namespace is absent from the render. Resolve omissions using [Changing namespace settings](#changing-namespace-settings-on-an-existing-release) before using a separate, reviewed migration procedure."
	chartInstructions   = "Set `TAG` to `v0.8.0-rc.1` and `RELEASE_COMMIT` to the full commit SHA at that tag. Set `CHART_DIGEST` to the chart OCI manifest digest from the [exact GitHub release](" + releaseURL + "), not a tag lookup or an archive hash. Verify and pull by digest into a second empty scratch directory, separate from the version pull."
	archiveInstructions = "Stop if verification or the digest pull fails, Helm reports a different digest, or the second directory does not contain exactly one regular `.tgz` file. Set `ASSAYD_CHART_FILE` to the absolute path of that digest-pulled file, not the archive from the version pull. Use it unchanged for install, upgrade render, CRDs, and upgrade."
	imageInstructions   = "Set `TAG` to `v0.8.0-rc.1` and `RELEASE_COMMIT` to the full commit SHA at that tag. Set `IMAGE_DIGEST` to the operator image digest from the [exact GitHub release](" + releaseURL + "), not the chart digest. Stop if it differs from `operator.image.digest` in the [verified chart](install.md#8-verifying-artifacts)."
)

func markedRecipe(id, body string) string {
	return "<!-- assayd-release:" + id + " -->\n" + bashFence(body)
}

func ownedRecipe(heading, instruction, id, body string) string {
	return heading + instruction + "\n\n" + markedRecipe(id, body)
}

func completeInstallRecipes(t *testing.T) string {
	t.Helper()
	// Use the real prerequisite and fresh-readiness instructions, paired with
	// the independent RC consumer recipe fixtures below.
	source := readReleaseFixture(t, "../../docs", "install.md")
	_, prep, found := strings.Cut(source, "## 1. Install Gateway API CRDs\n")
	prep, _, ended := strings.Cut(prep, "### Path A: Published chart ")
	_, readiness, ready := strings.Cut(source, "### Check operator readiness for Path A\n")
	readiness, _, readyEnd := strings.Cut(readiness, "### Path B:")
	_, smoke, smokeFound := strings.Cut(source, smokeHeading)
	smoke, _, smokeEnd := strings.Cut(smoke, "## 6. Upgrading\n")
	_, backend, backendFound := strings.Cut(source, backendHeading)
	backend, _, backendEnd := strings.Cut(backend, "## 7. Uninstalling\n")
	if !found || !ended || !ready || !readyEnd || !smokeFound || !smokeEnd || !backendFound || !backendEnd {
		t.Fatal("cannot locate Path A prerequisites, smoke or Backend walkthrough in docs/install.md")
	}
	return "## 1. Install Gateway API CRDs\n" + prep + "### Path A: Published chart 0.8.0-rc.1 (bring-your-own Gateway)\n\n" +
		installOpening + "\n\n" +
		ownedRecipe(pinHeading, pinInstructions, "chart-pin", pinPull) + "\n" +
		ownedRecipe(installHeading, installInstructions, "install", installRecipe) + "\n### Check operator readiness for Path A\n" + readiness + pathB + "\n" + smokeHeading + smoke + upgradeSection +
		ownedRecipe(renderHeading, renderInstructions, "upgrade-render", renderRecipe) + "\n" +
		ownedRecipe(upgradeHeading, upgradeInstructions, "upgrade", upgradeRecipe) + migrationSection + "\n" + backendHeading + backend + chartSection +
		chartInstructions + "\n\n" + markedRecipe("chart-verify", chartRecipe) + "\n" + archiveInstructions + "\n"
}

func completeSupplyRecipes() string {
	return imageSection + imageInstructions + "\n\n" + markedRecipe("image-verify", imageRecipe)
}

func TestPublishedRecipeContract(t *testing.T) {
	install, supply := completeInstallRecipes(t), completeSupplyRecipes()
	const extraProse = "Helm stores the release record in the namespace you selected above.\n\n"
	nest := func(block string) string {
		return "> " + strings.ReplaceAll(strings.TrimSuffix(block, "\n"), "\n", "\n> ") + "\n"
	}
	for _, tc := range []struct{ name, old, replacement, diagnostic string }{
		{"valid", "", "", ""},
		{"stale install pull", pinPull, strings.Replace(pinPull, "0.8.0-rc.1", "0.6.0", 1), "stale-install-pin"},
		{"stale upgrade", upgradeRecipe, strings.Replace(upgradeRecipe, `upgrade assayd "${ASSAYD_CHART_FILE:?}"`, `upgrade assayd oci://ghcr.io/quinyte/charts/assayd --version 0.6.0`, 1), "upgrade: recipe differs"},
		{"omitted install", markedRecipe("install", installRecipe), "", "missing install recipe"},
		{"omitted upgrade render", markedRecipe("upgrade-render", renderRecipe), "", "missing upgrade-render recipe"},
		{"omitted upgrade", markedRecipe("upgrade", upgradeRecipe), "", "missing upgrade recipe"},
		{"omitted chart verify", markedRecipe("chart-verify", chartRecipe), "", "missing chart-verify recipe"},
		{"omitted image verify", markedRecipe("image-verify", imageRecipe), "", "missing image-verify recipe"},
		{"duplicate install in example", pathB, pathB + bashFence("<!-- assayd-release:install -->"), "duplicate install recipe"},
		{"duplicate marker across documents", bashFence(imageRecipe), bashFence(imageRecipe) + "\n<!-- assayd-release:chart-verify -->\n", "duplicate chart-verify recipe"},
		{"command substitution", "helm template assayd", "helm upgrade assayd", "upgrade-render: recipe differs"},
		{"flag substitution", "--reset-values", "--reuse-values", "upgrade: recipe differs"},
		{"CRDs from checkout", `show crds "${ASSAYD_CHART_FILE:?}"`, `show crds charts/assayd`, "upgrade: recipe differs"},
		{"install archive substitution", installRecipe, strings.Replace(installRecipe, `"${ASSAYD_CHART_FILE:?}"`, "./assayd-0.6.0.tgz", 1), "install: recipe differs"},
		{"chart digest omitted", chartRecipe, strings.Replace(chartRecipe, `@${CHART_DIGEST:?}`, "", 1), "chart-verify: recipe differs"},
		{"image digest replaced by tag", imageRecipe, strings.Replace(imageRecipe, `@${IMAGE_DIGEST:?}`, `:${TAG:?}`, 1), "image-verify: recipe differs"},
		{"weakened signature identity", "--certificate-identity ", "--certificate-identity-regexp ", "chart-verify: recipe differs"},
		{"nested install fence", markedRecipe("install", installRecipe), nest(markedRecipe("install", installRecipe)), "install: expected root-level recipe"},
		{"reference hides image fence", markedRecipe("image-verify", imageRecipe), "[check]: /verify\n\n" + nest(markedRecipe("image-verify", imageRecipe)), "image-verify: expected root-level recipe"},
		{"wrong upgrade section", upgradeSection, "\n## An example\n\n", "upgrade-render: expected root-level recipe"},
		{"image verification detached from heading", imageSection, "## Not the release procedure\n\n", "image-verify: expected root-level recipe"},
		{"duplicate verify section", imageSection, imageSection + "Misleading first section.\n\n" + imageSection, "image-verify: ambiguous recipe section"},
		{"duplicate upgrade Path A", upgradeSection, upgradeSection + "Misleading first section.\n\n### Path A: Upgrading from the published chart\n\n", "upgrade-render: ambiguous recipe section"},
		{"install before pin", ownedRecipe(pinHeading, pinInstructions, "chart-pin", pinPull) + "\n" + ownedRecipe(installHeading, installInstructions, "install", installRecipe),
			ownedRecipe(installHeading, installInstructions, "install", installRecipe) + "\n" + ownedRecipe(pinHeading, pinInstructions, "chart-pin", pinPull), "install: recipe is out of order"},
		{"upgrade before render", ownedRecipe(renderHeading, renderInstructions, "upgrade-render", renderRecipe) + "\n" + ownedRecipe(upgradeHeading, upgradeInstructions, "upgrade", upgradeRecipe),
			ownedRecipe(upgradeHeading, upgradeInstructions, "upgrade", upgradeRecipe) + "\n" + ownedRecipe(renderHeading, renderInstructions, "upgrade-render", renderRecipe), "upgrade: recipe is out of order"},
		{"reviewer shadow install", installHeading, installHeading + bashFence(strings.Replace(legacyInstall, "0.7.0", "0.6.0", 1)) + "\n#### Reference example (do not run)\n\n", "install: expected root-level recipe"},
		{"recipe under deeper reference heading", installHeading, installHeading + "##### Reference example (do not run)\n\n", "install: expected root-level recipe"},
		{"competing fence beside owned install", installHeading, "#### Different way to install\n\n" + nest(bashFence(legacyInstall)) + "\n" + installHeading, "competing code block"},
		{"competing indented upgrade", upgradeHeading, "    helm upgrade assayd stale.tgz\n\n" + upgradeHeading, "competing code block"},
		{"competing HTML command block", installHeading, "<pre><code>helm install assayd stale.tgz</code></pre>\n\n" + installHeading, "competing code block"},
		{"competing inline HTML code", installHeading, "Run <code>helm install assayd stale.tgz</code>.\n\n" + installHeading, "competing code block"},
		{"reviewer inline upgrade bypass", upgradeHeading, upgradeHeading + "Run `helm upgrade` now and compare Namespaces later.\n\n", "unapproved inline code"},
		{"competing inline command in a list", upgradeHeading, upgradeHeading + "- Run `helm upgrade assayd ./stale.tgz` first.\n\n", "unapproved inline code"},
		{"history command outside its owned paragraph", renderHeading, renderHeading + "Run `helm --kube-context \"${CONTEXT:?}\" history assayd -n \"${RELEASE_NS:?}\"` again here instead.\n\n", "unapproved inline code"},
		{"Path A prose after canonical opening", pinHeading, extraProse + pinHeading, ""},
		{"Path A opening missing", installOpening + "\n\n", "", "Path A setup link or context instructions differ"},
		{"Path A opening moved after prose", installOpening, extraProse + installOpening, "Path A setup link or context instructions differ"},
		{"Path A fence after canonical opening", pinHeading, bashFence("touch poisoned") + "\n" + pinHeading, "competing code block"},
		{"Path A shell span after canonical opening", pinHeading, "Run `$(touch poisoned)` before continuing.\n\n" + pinHeading, "unapproved inline code"},
		{"literal references remain allowed", installHeading, installHeading + "Keep `gateway.namespace` consistent with `parentRef`.\n\n", ""},
		{"reviewer cross-level chart fragment collision", pathB, pathB + "### 8. Verifying artifacts\n\nUse this old archive instead.\n\n", "ambiguous recipe fragment #8-verifying-artifacts"},
		{"reviewer entity NBSP steals chart fragment", "## 3. Install the chart\n\n", "## 3. Install the chart\n\n### 8&#160;. Verifying artifacts\n\nUse this old archive instead.\n\n", "ambiguous recipe fragment #8-verifying-artifacts"},
		{"ASCII space and NBSP produce different chart fragments", "## 3. Install the chart\n\n", "## 3. Install the chart\n\n### 8 . Verifying artifacts\n\nA heading with a distinct fragment.\n\n", ""},
		{"normalized nested chart fragment collision", pathB, pathB + "> ##### [8 **VERIFYING** artifacts](#reference)\n\n", "ambiguous recipe fragment #8-verifying-artifacts"},
		{"explicit HTML chart fragment collision", pathB, pathB + "<div id=\"8-verifying&#45;artifacts\"></div>\n\n", "ambiguous recipe fragment #8-verifying-artifacts"},
		{"inline HTML chart fragment collision", pathB, pathB + "See <a name=\"8-verifying-artifacts\"></a> old guidance.\n\n", "ambiguous recipe fragment #8-verifying-artifacts"},
		{"unrelated headings and anchors remain allowed", pathB, pathB + "### Old notes\n\n<a name=\"old-anchor\"></a>\n\n#### Old notes\n\n", ""},
		{"namespace fragment missing its primary heading", migrationSection, "\n#### Changing namespace settings on an existing release\n\nNot the migration procedure.\n", "misplaced recipe fragment #changing-namespace-settings-on-an-existing-release"},
		{"version check fragment collision outside Path A", pathB, pathB + "### Check the published version\n\nThis is not the version check.\n\n", "ambiguous recipe fragment #check-the-published-version"},
		{"image verification fragment collision", imageSection, "# Verify a release\n\nAn unrelated recipe.\n\n" + imageSection, "ambiguous recipe fragment #verify-a-release"},
		{"duplicate rendered upgrade section", upgradeSection, "\n## **6. Upgrading**\n\nMisleading first section.\n" + upgradeSection, "upgrade-render: ambiguous recipe section"},
		{"duplicate rendered procedure", installHeading, "#### [Install this version](#reference)\n\nMisleading first section.\n\n" + installHeading, "install: ambiguous recipe section"},
		{"duplicate rendered entity heading", upgradeSection, "\n## 6&#46; Upgrading\n\nMisleading first section.\n" + upgradeSection, "upgrade-render: ambiguous recipe section"},
		{"formatted owned headings", upgradeSection + renderHeading, "\n## [6. Upgrading](#upgrading)\n\n### **Path A: Upgrading from the published chart**\n\n#### *Render and read the stored manifest*\n\n", ""},
		{"formatted install section", "## 3. Install the chart", "## **3. Install the chart**", ""},
		{"formatted owned install parent", "### Path A: Published chart 0.8.0-rc.1 (bring-your-own Gateway)", "### *Path A: Published chart 0.8.0-rc.1 (bring-your-own Gateway)*", ""},
		{"wrong chart release link", chartInstructions, strings.Replace(chartInstructions, releaseURL, "https://github.com/Quinyte/assayd/releases/tag/v0.6.0", 1), "chart-verify: procedure instructions differ"},
		{"wrong image release link", imageInstructions, strings.Replace(imageInstructions, releaseURL, "https://github.com/Quinyte/assayd/releases/tag/v0.6.0", 1), "image-verify: procedure instructions differ"},
		{"use first pull archive", archiveInstructions, strings.Replace(archiveInstructions, "absolute path of that digest-pulled file", "absolute path of ./assayd-0.8.0-rc.1.tgz from the version pull", 1), "chart-verify: procedure instructions differ"},
		{"install instructions select first pull", installInstructions, "Set `ASSAYD_CHART_FILE` to `./assayd-0.8.0-rc.1.tgz` from the version pull.", "install: procedure instructions differ"},
		{"delete Namespace gate", upgradeInstructions + "\n\n", "", "upgrade: procedure instructions differ"},
		{"weaken Namespace refusal", "if any stored Namespace is absent", "only if all stored Namespaces are absent", "upgrade: procedure instructions differ"},
		{"omit stored manifest read", renderRecipe, strings.Split(renderRecipe, " &&\n")[0], "upgrade-render: recipe differs"},
		{"wrong stored manifest revision", `--revision "${DEPLOYED_REVISION:?}"`, "--revision 1", "upgrade-render: recipe differs"},
		{"omit explicit install context", installRecipe, strings.Replace(installRecipe, ` --kube-context "${CONTEXT:?}"`, "", 1), "install: recipe differs"},
		{"fence gap", "<!-- assayd-release:install -->\n", "<!-- assayd-release:install -->\n\n", "install: expected adjacent closed bash fence"},
		{"unclosed image fence", bashFence(imageRecipe), strings.TrimSuffix(bashFence(imageRecipe), "```\n"), "image-verify: expected adjacent closed bash fence"},
		{"shell injection", installRecipe, installRecipe + "\ntouch poisoned", "install: recipe differs"},
		{"input syntax injection", "${KUBE_VERSION:?}", "$(touch poisoned)", "upgrade-render: recipe differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeInstall, writeSupply := install, supply
			if tc.old != "" {
				switch {
				case strings.Contains(install, tc.old):
					writeInstall = strings.Replace(install, tc.old, tc.replacement, 1)
				case strings.Contains(supply, tc.old):
					writeSupply = strings.Replace(supply, tc.old, tc.replacement, 1)
				default:
					t.Fatal("fixture did not change any recipe data")
				}
			}
			dir := t.TempDir()
			writeSmokeTagTree(t, dir, writeInstall, writeSupply)
			got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_recipe_data "$PWD" "$TAG" "$COMMIT" "$CHART" "$IMAGE" > consumer.json`,
				"TAG="+modernTag, "COMMIT="+recordCommit, "CHART="+chartDigest, "IMAGE="+imageDigest)
			data := readReleaseFixture(t, dir, "consumer.json")
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(got, tc.diagnostic) || data != "" {
					t.Fatalf("wanted refusal %q with no data, got %v\n%s\n%s", tc.diagnostic, err, got, data)
				}
			} else {
				if err != nil {
					t.Fatalf("valid recipe refused: %v\n%s", err, got)
				}
				checkCompiledRecipes(t, data)
			}
			if _, err := os.Stat(filepath.Join(dir, "poisoned")); !os.IsNotExist(err) {
				t.Fatalf("tagged recipe was evaluated: %v", err)
			}
		})
	}
}

func checkCompiledRecipes(t *testing.T, data string) {
	t.Helper()
	type namespaceCheck struct {
		Stored, Rendered string
	}
	type revisionCheck struct {
		HistoryArgv []string `json:"history_argv"`
		Output      string
	}
	type step struct {
		Argv                   []string
		Stdout                 string
		NamespaceSubset        *namespaceCheck `json:"namespace_subset"`
		LatestDeployedRevision *revisionCheck  `json:"latest_deployed_revision"`
	}
	var plan struct {
		ReleaseURL string          `json:"release_url"`
		PathA      json.RawMessage `json:"path_a"`
		Recipes    map[string]struct {
			Steps    []step
			Requires []string
		}
	}
	if err := json.Unmarshal([]byte(data), &plan); err != nil {
		t.Fatalf("expected JSON recipe data: %v\n%s", err, data)
	}
	signature := func(kind, target string) step {
		return step{Argv: []string{"cosign", "verify-attestation", "--type", kind, "--check-claims=true",
			"--certificate-identity", "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/" + modernTag,
			"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", "--certificate-github-workflow-sha", recordCommit, target}}
	}
	checkPathAContract(t, plan.PathA)
	if plan.ReleaseURL != releaseURL {
		t.Errorf("release provenance = %q, want %q", plan.ReleaseURL, releaseURL)
	}
	revision := step{LatestDeployedRevision: &revisionCheck{
		HistoryArgv: []string{"helm", "--kube-context", "{CONTEXT}", "history", "assayd", "-n", "{RELEASE_NS}", "--max", "1", "-o", "json"},
		Output:      "DEPLOYED_REVISION",
	}}
	const signing = "https://sigstore.dev/cosign/sign/v1"
	chart := "ghcr.io/quinyte/charts/assayd@" + chartDigest
	image := "ghcr.io/quinyte/assayd-operator@" + imageDigest
	for id, want := range map[string][]step{
		"chart-pin":    {{Argv: []string{"helm", "pull", "oci://ghcr.io/quinyte/charts/assayd", "--version", "0.8.0-rc.1"}}},
		"chart-verify": {signature(signing, chart), {Argv: []string{"helm", "pull", "oci://" + chart}}},
		"image-verify": {signature(signing, image), signature("spdxjson", image)},
		"install": {{Argv: []string{"helm", "--kube-context", "{CONTEXT}", "install", "assayd", "{ASSAYD_CHART_FILE}",
			"-n", "{RELEASE_NS}", "-f", "{VALUES_FILE}", "--timeout", "5m"}}},
		"upgrade-render": {revision, {Argv: []string{"helm", "template", "assayd", "{ASSAYD_CHART_FILE}", "--is-upgrade",
			"--kube-version", "{KUBE_VERSION}", "-n", "{RELEASE_NS}", "-f", "{VALUES_FILE}"}, Stdout: "RENDERED_FILE"},
			{Argv: []string{"helm", "--kube-context", "{CONTEXT}", "get", "manifest", "assayd", "-n", "{RELEASE_NS}", "--revision", "{DEPLOYED_REVISION}"}, Stdout: "STORED_MANIFEST"}},
		"upgrade": {
			{NamespaceSubset: &namespaceCheck{Stored: "STORED_MANIFEST", Rendered: "RENDERED_FILE"}},
			{Argv: []string{"helm", "show", "crds", "{ASSAYD_CHART_FILE}"}, Stdout: "CRDS_FILE"},
			{Argv: []string{"kubectl", "--context", "{CONTEXT}", "apply", "--server-side", "--force-conflicts", "-f", "{CRDS_FILE}"}},
			{Argv: []string{"helm", "--kube-context", "{CONTEXT}", "upgrade", "assayd", "{ASSAYD_CHART_FILE}",
				"--reset-values", "-n", "{RELEASE_NS}", "-f", "{VALUES_FILE}", "--timeout", "5m"}},
		},
	} {
		if got := plan.Recipes[id].Steps; !reflect.DeepEqual(got, want) {
			t.Errorf("%s compiled to %#v, want %#v", id, got, want)
		}
	}
	if got, want := plan.Recipes["upgrade"].Requires, []string{"OPERATOR_NS", "CONTEXT", "RELEASE_NS", "VALUES_FILE"}; !reflect.DeepEqual(got, want) {
		t.Errorf("upgrade preconditions %v, want %v", got, want)
	}
}

func TestPublishedRecipeHandoffRequiresVerifiedOCI(t *testing.T) {
	install, supply := completeInstallRecipes(t), completeSupplyRecipes()
	for _, tc := range []struct{ name, fault, install, supply, diagnostic string }{
		{"verified archive binds to checked recipe", "success", install, supply, ""},
		{"changed tagged supply stops before OCI", "success", install, strings.Replace(supply, "--type spdxjson", "--type slsaprovenance1", 1), "image-verify: recipe differs"},
		{"changed tagged Gateway values stop before OCI", "success", strings.Replace(install, "svc.cluster.local:8081", "svc.cluster.local:8080", 1), supply, "gateway-values: recipe differs"},
		{"changed tagged Backend stops before OCI", "success", strings.Replace(install, "    sessionRouting: Stateless", "    sessionRouting: Stateful", 1), supply, "backend-create: recipe differs"},
		{"artifact refusal leaves no handoff", "wrong-record-chart", install, supply, "chart-digest-mismatch"},
		{"image verification refusal leaves digest pull untouched", "image-sbom", install, supply, "signature: image SPDX SBOM"},
		{"missing archive at normalization leaves no handoff", "normalization-missing", install, supply, "chart-archive-permissions"},
		{"nonregular archive at normalization leaves no handoff", "normalization-directory", install, supply, "chart-archive-permissions"},
		{"archive symlink substitution leaves no handoff", "normalization-symlink", install, supply, "chart-archive-permissions"},
		{"archive parent symlink substitution leaves no handoff", "normalization-parent-symlink", install, supply, "chart-archive-permissions"},
		{"different regular archive after proof leaves no handoff", "normalization-replacement", install, supply, "chart-archive-permissions: archive bytes differ from the verified pulls"},
		{"byte identical archive hard link leaves no handoff", "normalization-hardlink", install, supply, "chart-archive-permissions: digest-pulled archive must have exactly one hard link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, recordCommit, recordCommit, "file", tc.install)
			writeReleaseFixture(t, dir, "supply.doc", tc.supply)
			image, child := ociFixture(t, dir, tc.fault)
			record := strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1)
			if tc.fault == "wrong-record-chart" {
				record = strings.Replace(record, chartDigest, imageDigest, 1)
			}
			writeReleaseFixture(t, dir, "input.json", record)
			var sentinel string
			var sentinelBytes []byte
			var sentinelInfo os.FileInfo
			switch tc.fault {
			case "normalization-symlink", "normalization-parent-symlink", "normalization-replacement", "normalization-hardlink":
				// Link faults use verified bytes so they cannot be refused just by the checksum check.
				sentinelBytes = []byte(readReleaseFixture(t, dir, "built.tgz"))
				if tc.fault == "normalization-replacement" {
					changeGzipOS(sentinelBytes)
				}
			}
			if sentinelBytes != nil {
				sentinel = filepath.Join(dir, "normalize-target", "other name.tgz")
				if err := os.Mkdir(filepath.Dir(sentinel), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(sentinel, sentinelBytes, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(sentinel, 0o644); err != nil {
					t.Fatal(err)
				}
				var err error
				sentinelInfo, err = os.Lstat(sentinel)
				if err != nil {
					t.Fatal(err)
				}
			}
			scratch := t.TempDir()
			if err := os.Chmod(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			got, err := runVerifier(t, dir, `source "$VERIFIER"; _release_preflight_worker "$SCRATCH" "$TAG" input.json`, "TAG="+modernTag, "SCRATCH="+scratch)
			data, readErr := os.ReadFile(filepath.Join(scratch, "consumer.json"))
			if sentinel != "" {
				info, statErr := os.Lstat(sentinel)
				if statErr != nil || !os.SameFile(info, sentinelInfo) || info.Mode() != 0o644 {
					t.Errorf("outside archive inode or mode changed: %v, want original inode with mode 0644 (stat: %v)", info, statErr)
				}
				content, err := os.ReadFile(sentinel)
				if err != nil || !bytes.Equal(content, sentinelBytes) {
					t.Errorf("outside archive bytes changed: %v", err)
				}
			}
			if tc.fault == "image-sbom" || tc.fault == "normalization-replacement" {
				archive := filepath.Join(scratch, "oci", "by-digest", "other name.tgz")
				info, statErr := os.Lstat(archive)
				if statErr != nil || info.Mode() != 0o644 {
					t.Errorf("refused digest-pull archive must remain mode 0644: %v (stat: %v)", info, statErr)
				}
			}
			if tc.diagnostic != "" {
				if err == nil || !strings.Contains(got, tc.diagnostic) || !os.IsNotExist(readErr) {
					t.Fatalf("wanted refusal %q and no handoff, got %v\n%s\n%v", tc.diagnostic, err, got, readErr)
				}
				if tc.fault == "success" && readReleaseFixture(t, dir, "oci.calls") != "" {
					t.Fatal("invalid tagged recipe reached OCI")
				}
				return
			}
			if err != nil || readErr != nil {
				t.Fatalf("no checked handoff: %v\n%s\n%v", err, got, readErr)
			}
			var handoff struct {
				Archive    string          `json:"verified_chart"`
				ArchiveSHA string          `json:"archive_sha256"`
				ReleaseURL string          `json:"release_url"`
				AMD64      string          `json:"image_linux_amd64_digest"`
				PathA      json.RawMessage `json:"path_a"`
				Recipes    map[string]struct {
					Steps []struct {
						Argv            []string
						NamespaceSubset map[string]string `json:"namespace_subset"`
					}
				}
				Record json.RawMessage
			}
			if err := json.Unmarshal(data, &handoff); err != nil {
				t.Fatal(err)
			}
			realScratch, err := filepath.EvalSymlinks(scratch)
			if err != nil {
				t.Fatal(err)
			}
			wantPath := filepath.Join(realScratch, "oci", "by-digest", "other name.tgz")
			assertArchiveMode(t, wantPath, 0o600)
			archive, err := os.ReadFile(wantPath)
			if err != nil || !bytes.Equal(archive, []byte(readReleaseFixture(t, dir, "built.tgz"))) {
				t.Fatalf("normalizing the verified archive changed its bytes: %v", err)
			}
			if want := fmt.Sprintf("sha256:%x", sha256.Sum256(archive)); handoff.ArchiveSHA != want {
				t.Fatalf("private handoff archive SHA-256 = %q, want hash of exact tgz bytes %q", handoff.ArchiveSHA, want)
			}
			if handoff.Archive != wantPath || handoff.ReleaseURL != releaseURL || handoff.AMD64 != child || len(handoff.Recipes) != 6 {
				t.Fatalf("handoff did not bind recipe, verified linux/amd64 manifest and archive to the exact release: %s", data)
			}
			checkPathAContract(t, handoff.PathA)
			checkSmokeAuthHandoff(t, data)
			checkEvalHoldHandoff(t, data)
			checkBackendSetupHandoff(t, data)
			assertArchiveMode(t, filepath.Join(realScratch, "consumer.json"), 0o600)
			up := handoff.Recipes["upgrade"].Steps
			if len(up) == 0 || !reflect.DeepEqual(up[0].NamespaceSubset, map[string]string{"stored": "STORED_MANIFEST", "rendered": "RENDERED_FILE"}) {
				t.Fatalf("handoff allows upgrade without the Namespace subset check first: %s", data)
			}
			for _, recipe := range []struct {
				id        string
				step, arg int
			}{{"install", 0, 5}, {"upgrade-render", 1, 3}, {"upgrade", 1, 3}, {"upgrade", 3, 5}} {
				steps := handoff.Recipes[recipe.id].Steps
				if len(steps) <= recipe.step || len(steps[recipe.step].Argv) <= recipe.arg || steps[recipe.step].Argv[recipe.arg] != wantPath {
					t.Errorf("%s step %d did not bind a single verified archive argument: %+v", recipe.id, recipe.step, steps)
				}
			}
			var planned, expected map[string]any
			if err := json.Unmarshal(handoff.Record, &planned); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(record), &expected); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(planned, expected) {
				t.Errorf("handoff changed the expected record: got %v want %v", planned, expected)
			}
			fixtureDir, err := filepath.EvalSymlinks(dir)
			if err != nil {
				t.Fatal(err)
			}
			config := operatorKubectlFixture(t, fixtureDir, operatorObjects(image, child))
			got, err = runVerifier(t, dir, `source "$VERIFIER"; assert_operator_identity "$SCRATCH" "$CONFIG" kind-a3-private assayd-evidence`,
				"SCRATCH="+realScratch, "CONFIG="+config, "KUBECONFIG=/unused/ambient")
			if err != nil {
				t.Fatalf("checker refused its own OCI/recipe handoff: %v\n%s", err, got)
			}
			assertOperatorEvidence(t, []byte(got), image, child)
		})
	}
}

func assertArchiveMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != want {
		t.Fatalf("archive %q mode %v, want %v", path, info.Mode(), want)
	}
}
