// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Quinyte/assayd/internal/docanchor"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

const (
	installDoc = "install.md"
	supplyDoc  = "supply-chain.md"
	ociChart   = "ghcr.io/quinyte/charts/assayd"
	ociImage   = "ghcr.io/quinyte/assayd-operator"
	releaseURL = "https://github.com/Quinyte/assayd/releases/tag/"
	workflow   = "https://github.com/Quinyte/assayd/.github/workflows/release.yml@refs/tags/"
)

var (
	commitSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	ociDigest  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	recipeSlot = regexp.MustCompile(`\{([A-Z_]+)\}`)
)

// This is not a Bash parser. Trusted argv templates produce both the exact
// human-facing fence body and the data handoff. Braced words in argv describe
// whole-argument runtime inputs, not shell expressions; Stdout names an input
// slot for a file, never an argv element. Stdin selects compiled data, never
// a path or tagged bytes. Steps must stop on the first failure.
// The future executor must stop before any write if either manifest cannot
// be read/parsed into objects or a stored Namespace name is absent from the target render.
// These slots refer only to fresh output of this run's upgrade-render recipe.
type namespaceSubset struct {
	Stored   string `json:"stored"`
	Rendered string `json:"rendered"`
}

// The executor must require one history row with status deployed and a
// positive revision number before filling Output. A failed or pending latest
// revision is not a safe substitute for the deployed baseline.
type latestDeployedRevision struct {
	HistoryArgv []string `json:"history_argv"`
	Output      string   `json:"output"`
}

type recipeStep struct {
	Argv                   []string                `json:"argv,omitempty"`
	Stdin                  string                  `json:"stdin,omitempty"`
	Stdout                 string                  `json:"stdout,omitempty"`
	NamespaceSubset        *namespaceSubset        `json:"namespace_subset,omitempty"`
	LatestDeployedRevision *latestDeployedRevision `json:"latest_deployed_revision,omitempty"`
}

type recipeData struct {
	Steps    []recipeStep `json:"steps"`
	Requires []string     `json:"requires,omitempty"`
}

type recipeCommand struct {
	lines  [][]string
	stdout string
	stdin  string
}

// The three levels are H2, H3, and H4. Ownership is checked on the named
// leaf. The enclosing Path A or verification H2 is the bounded code scope.
type recipeLocation [3]string

func (location recipeLocation) scope() recipeLocation {
	if location[2] != "" {
		return recipeLocation{location[0], location[1]}
	}
	return recipeLocation{location[0]}
}

type recipeSpec struct {
	id, file       string
	location       recipeLocation
	before, after  string
	language, body string
	requires       []string
	revision       *latestDeployedRevision
	namespaces     *namespaceSubset
	commands       []recipeCommand
}

func (spec recipeSpec) render(record *strings.Replacer) (string, recipeData) {
	var shell []string
	data := recipeData{Requires: spec.requires}
	if spec.revision != nil {
		data.Steps = append(data.Steps, recipeStep{LatestDeployedRevision: spec.revision})
	}
	if spec.namespaces != nil {
		data.Steps = append(data.Steps, recipeStep{NamespaceSubset: spec.namespaces})
	}
	if len(spec.requires) != 0 {
		guard := []string{":"}
		for _, input := range spec.requires {
			guard = append(guard, `"${`+input+`:?}"`)
		}
		shell = append(shell, strings.Join(guard, " "))
	}
	for _, command := range spec.commands {
		var lines []string
		step := recipeStep{Stdout: command.stdout, Stdin: command.stdin}
		for _, words := range command.lines {
			var line []string
			for _, word := range words {
				step.Argv = append(step.Argv, record.Replace(word))
				if recipeSlot.MatchString(word) {
					word = `"` + recipeSlot.ReplaceAllString(word, `$${${1}:?}`) + `"`
				}
				line = append(line, word)
			}
			lines = append(lines, strings.Join(line, " "))
		}
		body := strings.Join(lines, " \\\n  ")
		if command.stdout != "" {
			body += ` > "${` + command.stdout + `:?}"`
		}
		shell = append(shell, body)
		data.Steps = append(data.Steps, step)
	}
	if spec.body != "" {
		return spec.body, data
	}
	return strings.Join(shell, " &&\n") + "\n", data
}

func consumerRecipes(version string, backend backendSetupData) []recipeSpec {
	signature := func(predicate, ref string) recipeCommand {
		return recipeCommand{lines: [][]string{
			{"cosign", "verify-attestation", "--type", predicate, "--check-claims=true"},
			{"--certificate-identity", workflow + "{TAG}"},
			{"--certificate-oidc-issuer", "https://token.actions.githubusercontent.com", "--certificate-github-workflow-sha", "{RELEASE_COMMIT}"},
			{ref},
		}}
	}
	const (
		install     = "3. Install the chart"
		upgrade     = "6. Upgrading"
		upgradePath = "Path A: Upgrading from the published chart"
		archive     = "{ASSAYD_CHART_FILE}"
		context     = "{CONTEXT}"
		namespace   = "{RELEASE_NS}"
		values      = "{VALUES_FILE}"
		signing     = "https://sigstore.dev/cosign/sign/v1"
		chartRef    = ociChart + "@{CHART_DIGEST}"
		imageRef    = ociImage + "@{IMAGE_DIGEST}"
	)
	installPath := publishedPath(version)
	tag := "v" + version
	provenance := "Set `TAG` to `" + tag + "` and `RELEASE_COMMIT` to the full commit SHA at that tag. "
	release := "[exact GitHub release](" + releaseURL + tag + ")"
	const archiveUse = "Use the absolute `ASSAYD_CHART_FILE` selected in [Verifying artifacts](#8-verifying-artifacts)"
	return slices.Concat(pathABootstrapRecipes(), []recipeSpec{
		{id: "chart-pin", file: installDoc, location: recipeLocation{install, installPath, "Check the published version"},
			before:   "Pull the published version in an empty scratch directory. Stop unless Helm reports the chart OCI manifest digest from [Verifying artifacts](#8-verifying-artifacts). Do not install this tag-pulled archive.",
			commands: []recipeCommand{{lines: [][]string{{"helm", "pull", "oci://" + ociChart, "--version", version}}}},
		},
		{id: "install", file: installDoc, location: recipeLocation{install, installPath, "Install this version"},
			before: archiveUse + ". Do not use the archive from the version pull.", commands: []recipeCommand{
				{lines: [][]string{{"helm", "--kube-context", context, "install", "assayd", archive}, {"-n", namespace, "-f", values, "--timeout", "5m"}}},
			}},
	}, pathAReadinessRecipes(), smokeAuthRecipes(), []recipeSpec{
		{id: "upgrade-render", file: installDoc, location: recipeLocation{upgrade, upgradePath, "Render and read the stored manifest"},
			before: archiveUse + " for the target release and the same overrides for rendering and upgrading. Run " +
				"`helm --kube-context \"${CONTEXT:?}\" history assayd -n \"${RELEASE_NS:?}\"` and set `DEPLOYED_REVISION` to the latest revision only if it is deployed. Stop if the history read fails, the revision is ambiguous, or the latest revision is not deployed.",
			revision: &latestDeployedRevision{
				HistoryArgv: []string{"helm", "--kube-context", context, "history", "assayd", "-n", namespace, "--max", "1", "-o", "json"},
				Output:      "DEPLOYED_REVISION",
			}, commands: []recipeCommand{
				{lines: [][]string{{"helm", "template", "assayd", archive, "--is-upgrade"},
					{"--kube-version", "{KUBE_VERSION}", "-n", namespace, "-f", values}}, stdout: "RENDERED_FILE"},
				{lines: [][]string{{"helm", "--kube-context", context, "get", "manifest", "assayd", "-n", namespace},
					{"--revision", "{DEPLOYED_REVISION}"}}, stdout: "STORED_MANIFEST"},
			}},
		{id: "upgrade", file: installDoc, location: recipeLocation{upgrade, upgradePath, "Compare Namespaces and upgrade"},
			before:     "Before applying CRDs or upgrading, compare the Namespace names in `STORED_MANIFEST` and `RENDERED_FILE` from the preceding step. Stop if either manifest cannot be read or parsed, contains no objects, or if any stored Namespace is absent from the render. Resolve omissions using [Changing namespace settings](#changing-namespace-settings-on-an-existing-release) before using a separate, reviewed migration procedure.",
			requires:   []string{"OPERATOR_NS", "CONTEXT", "RELEASE_NS", "VALUES_FILE"},
			namespaces: &namespaceSubset{Stored: "STORED_MANIFEST", Rendered: "RENDERED_FILE"}, commands: []recipeCommand{
				{lines: [][]string{{"helm", "show", "crds", archive}}, stdout: "CRDS_FILE"},
				{lines: [][]string{{"kubectl", "--context", context, "apply", "--server-side", "--force-conflicts", "-f", "{CRDS_FILE}"}}},
				{lines: [][]string{{"helm", "--kube-context", context, "upgrade", "assayd", archive}, {"--reset-values", "-n", namespace, "-f", values, "--timeout", "5m"}}},
			}},
	}, backend.recipes(), []recipeSpec{
		{id: "chart-verify", file: installDoc, location: recipeLocation{"8. Verifying artifacts", "Verify and select the chart archive"},
			before:   provenance + "Set `CHART_DIGEST` to the chart OCI manifest digest from the " + release + ", not a tag lookup or an archive hash. Verify and pull by digest into a second empty scratch directory, separate from the version pull.",
			after:    "Stop if verification or the digest pull fails, Helm reports a different digest, or the second directory does not contain exactly one regular `.tgz` file. Set `ASSAYD_CHART_FILE` to the absolute path of that digest-pulled file, not the archive from the version pull. Use it unchanged for install, upgrade render, CRDs, and upgrade.",
			commands: []recipeCommand{signature(signing, chartRef), {lines: [][]string{{"helm", "pull", "oci://" + chartRef}}}},
		},
		{id: "image-verify", file: supplyDoc, location: recipeLocation{"Verify a release", "Check the image signature and SBOM"},
			before:   provenance + "Set `IMAGE_DIGEST` to the operator image digest from the " + release + ", not the chart digest. Stop if it differs from `operator.image.digest` in the [verified chart](install.md#8-verifying-artifacts).",
			commands: []recipeCommand{signature(signing, imageRef), signature("spdxjson", imageRef)},
		},
	})
}

type recipeDoc struct {
	source   []byte
	root     ast.Node
	nodes    []recipeNode
	headings map[recipeLocation]int
}

type recipeNode struct {
	ast.Node
	location recipeLocation
	deeper   bool
}

// Normalize section labels and literal references for comparison. Fragment
// checks instead use docanchor.HeadingSlug, which preserves whitespace.
func inlineText(n ast.Node, source []byte) string {
	var plain strings.Builder
	var appendText func(ast.Node)
	appendText = func(node ast.Node) {
		switch node := node.(type) {
		case *ast.Text:
			value := node.Value(source)
			if _, code := node.Parent().(*ast.CodeSpan); !code {
				value = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(value)))
			}
			plain.Write(value)
			if node.SoftLineBreak() || node.HardLineBreak() {
				plain.WriteByte(' ')
			}
		case *ast.String:
			plain.Write(node.Value)
		case *ast.AutoLink:
			plain.Write(node.Label(source))
		default:
			for child := node.FirstChild(); child != nil; child = child.NextSibling() {
				appendText(child)
			}
		}
	}
	appendText(n)
	return strings.Join(strings.Fields(plain.String()), " ")
}

func readRecipeDoc(dir, file string) (recipeDoc, error) {
	source, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil {
		return recipeDoc{}, err
	}
	source = bytes.ReplaceAll(source, []byte("\r\n"), []byte("\n"))
	doc := recipeDoc{source: source, headings: make(map[recipeLocation]int)}
	var location recipeLocation
	var deeper bool
	doc.root = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser().Parse(text.NewReader(source))
	for n := doc.root.FirstChild(); n != nil; n = n.NextSibling() {
		if h, ok := n.(*ast.Heading); ok {
			deeper = h.Level > 4
			if h.Level == 1 {
				location = recipeLocation{}
			} else if depth := h.Level - 2; depth < len(location) {
				clear(location[depth:])
				location[depth] = inlineText(h, source)
				doc.headings[location]++
			}
		}
		doc.nodes = append(doc.nodes, recipeNode{Node: n, location: location, deeper: deeper})
	}
	return doc, nil
}

func publishedPath(version string) string {
	return "Path A: Published chart " + version + " (bring-your-own Gateway)"
}

// Only reserve fragments used by the consumer procedures. Refuse competing
// targets instead of trying to reproduce GitHub's duplicate suffix allocation.
func (doc recipeDoc) checkFragment(file, fragment string, level int, location recipeLocation) error {
	var target ast.Node
	for _, entry := range doc.nodes {
		if h, ok := entry.Node.(*ast.Heading); ok && h.Level == level && entry.location == location {
			target = h
		}
	}
	var headings int
	var hitTarget, explicit bool
	if err := ast.Walk(doc.root, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			switch n := node.(type) {
			case *ast.Heading:
				if docanchor.HeadingSlug(n, doc.source) == fragment {
					headings++
					hitTarget = hitTarget || n == target
				}
			case *ast.HTMLBlock:
				explicit = explicit || explicitFragment(n.Lines().Value(doc.source), fragment)
			case *ast.RawHTML:
				explicit = explicit || explicitFragment(n.Segments.Value(doc.source), fragment)
			}
		}
		return ast.WalkContinue, nil
	}); err != nil {
		return err
	}
	if explicit || headings > 1 {
		return fmt.Errorf("docs/%s: ambiguous recipe fragment #%s", file, fragment)
	}
	if !hitTarget {
		return fmt.Errorf("docs/%s: misplaced recipe fragment #%s", file, fragment)
	}
	return nil
}

func explicitFragment(source []byte, fragment string) bool {
	tokens := html.NewTokenizer(bytes.NewReader(source))
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return false
		case html.StartTagToken, html.SelfClosingTagToken:
			tag := tokens.Token()
			for _, attr := range tag.Attr {
				if (attr.Key == "id" || (tag.Data == "a" && attr.Key == "name")) && attr.Val == fragment {
					return true
				}
			}
		}
	}
}

func (doc recipeDoc) instruction(n ast.Node, want string) bool {
	if want == "" {
		return true
	}
	p, ok := n.(*ast.Paragraph)
	return ok && strings.TrimSuffix(string(p.Lines().Value(doc.source)), "\n") == want
}

func (doc recipeDoc) check(spec recipeSpec, mark, want, version string, line int) (ast.Node, ast.Node, error) {
	refuse := func(reason string, at int) (ast.Node, ast.Node, error) {
		return nil, nil, fmt.Errorf("docs/%s:%d: %s: %s", spec.file, at, spec.id, reason)
	}
	for depth, heading := range spec.location {
		if heading == "" {
			break
		}
		prefix := spec.location
		clear(prefix[depth+1:])
		if doc.headings[prefix] > 1 {
			return refuse("ambiguous recipe section", line)
		}
	}
	for _, entry := range doc.nodes {
		html, ok := entry.Node.(*ast.HTMLBlock)
		if !ok || entry.deeper || entry.location != spec.location || html.Lines().Len() != 1 || lineAt(doc.source, html.Lines().At(0).Start) != mark {
			continue
		}
		language := spec.language
		if language == "" {
			language = "bash"
		}
		block, ok := html.NextSibling().(*ast.FencedCodeBlock)
		if !ok || block.Info == nil || lineAt(doc.source, block.Info.Segment.Start) != "```"+language ||
			lineNumber(doc.source, block.Info.Segment.Start) != line+1 || !closed(block, doc.source) {
			return refuse("expected adjacent closed "+language+" fence", line)
		}
		body := string(block.Lines().Value(doc.source))
		if spec.id == "chart-pin" {
			args := modernPull.FindStringSubmatch(strings.TrimRight(body, "\n"))
			if args == nil || literalVersion(args[1]) == "" {
				return refuse("expected one literal assayd Helm pull in chart-pin", line+2)
			}
			if pin := literalVersion(args[1]); pin != version {
				return nil, nil, fmt.Errorf("docs/%s:%d: stale-install-pin: found %s, expected %s", spec.file, line+2, pin, version)
			}
		}
		if body != want {
			return refuse("recipe differs from the release contract", line+2)
		}
		if !doc.instruction(html.PreviousSibling(), spec.before) || !doc.instruction(block.NextSibling(), spec.after) {
			return refuse("procedure instructions differ from the release contract", line)
		}
		return html, block, nil
	}
	return refuse("expected root-level recipe under "+strings.Join(spec.location[:], " / "), line)
}

// The whole bounded parent scope, not merely the marker's subsection, owns
// its code. Exact instruction paragraphs have already been checked. Elsewhere
// only literal input or resource references are allowed as inline code.
func (doc recipeDoc) checkCompeting(file string, scopes map[recipeLocation]bool, owned map[ast.Node]bool) error {
	for _, entry := range doc.nodes {
		h2 := recipeLocation{entry.location[0]}
		h3 := recipeLocation{entry.location[0], entry.location[1]}
		if !scopes[h2] && !scopes[h3] {
			continue
		}
		if err := ast.Walk(entry.Node, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
			if !entering {
				return ast.WalkContinue, nil
			}
			if owned[node] {
				return ast.WalkSkipChildren, nil
			}
			switch n := node.(type) {
			case *ast.FencedCodeBlock, *ast.CodeBlock, *ast.HTMLBlock, *ast.RawHTML:
				return ast.WalkStop, fmt.Errorf("docs/%s: competing code block or raw HTML in %s / %s", file, h3[0], h3[1])
			case *ast.CodeSpan:
				switch inlineText(n, doc.source) {
				case "CONTEXT", "VALUES_FILE", "KUBE_VERSION", "RENDERED_FILE", "STORED_MANIFEST", "CRDS_FILE",
					"gateway.namespace", "parentRef", "gateway.managed: true", "operator.image.digest", "operator.image.tag",
					"--reset-values", "--reuse-values", "tools", "http", "demo-tools", "from: Same", "HTTPRoute",
					"gateway.url", "admission.backendWriters", "admission.toolRouteWriters", "assayd-release":
				default:
					return ast.WalkStop, fmt.Errorf("docs/%s: unapproved inline code in %s / %s", file, h3[0], h3[1])
				}
			}
			return ast.WalkContinue, nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func releaseRecipeData(root, tag, commit, chart, image string, output io.Writer) error {
	version, hasV := strings.CutPrefix(tag, "v")
	if !hasV || !validVersion.MatchString(version) || !commitSHA.MatchString(commit) || !ociDigest.MatchString(chart) || !ociDigest.MatchString(image) {
		return fmt.Errorf("invalid recipe input: expected exact tag, commit, chart digest and image digest")
	}
	dir := filepath.Join(root, "docs")
	install, err := readRecipeDoc(dir, installDoc)
	if err != nil {
		return err
	}
	supply, err := readRecipeDoc(dir, supplyDoc)
	if err != nil {
		return err
	}
	docs := map[string]recipeDoc{installDoc: install, supplyDoc: supply}
	record := strings.NewReplacer("{TAG}", tag, "{RELEASE_COMMIT}", commit, "{CHART_DIGEST}", chart, "{IMAGE_DIGEST}", image)
	plan := make(map[string]recipeData)
	pathA := newPathA()
	pathAScopes := make(map[recipeLocation]bool)
	lastLine := make(map[string]int)
	owned := make(map[ast.Node]bool)
	scopes := make(map[string]map[recipeLocation]bool)
	backend := newBackendSetup()
	for _, spec := range consumerRecipes(version, backend) {
		mark := "<!-- assayd-release:" + spec.id + " -->"
		doc := docs[spec.file]
		if bytes.Count(install.source, []byte(mark))+bytes.Count(supply.source, []byte(mark)) > 1 {
			return fmt.Errorf("docs/%s: duplicate %s recipe marker", spec.file, spec.id)
		}
		at := bytes.Index(doc.source, []byte(mark))
		if at < 0 {
			return fmt.Errorf("docs/%s: missing %s recipe marker", spec.file, spec.id)
		}
		line := lineNumber(doc.source, at)
		want, data := spec.render(record)
		marker, block, err := doc.check(spec, mark, want, version, line)
		if err != nil {
			return err
		}
		owned[marker], owned[block] = true, true
		if spec.before != "" {
			owned[marker.PreviousSibling()] = true
		}
		if spec.after != "" {
			owned[block.NextSibling()] = true
		}
		if scopes[spec.file] == nil {
			scopes[spec.file] = make(map[recipeLocation]bool)
		}
		if line <= lastLine[spec.file] {
			return fmt.Errorf("docs/%s:%d: %s: recipe is out of order", spec.file, line, spec.id)
		}
		lastLine[spec.file] = line
		scope := spec.location
		switch scope {
		case gatewayAPILocation, agentgatewayLocation, gatewayLocation:
			pathA.Setup = append(pathA.Setup, data.Steps...)
			pathAScopes[scope] = true
		case operatorReadyLocation:
			// Check the human procedure here; the separate readiness data
			// describes the post-install observation, not a setup command.
			pathAScopes[scope] = true
		case smokeLocation, backendLocation:
			// These fences are human instructions, not argv recipes.
			continue
		default:
			scope = scope.scope()
			plan[spec.id] = data
		}
		scopes[spec.file][scope] = true
	}
	for _, file := range []string{installDoc, supplyDoc} {
		if err := docs[file].checkCompeting(file, scopes[file], owned); err != nil {
			return err
		}
	}
	if err := install.checkPathA(version, pathAScopes, owned); err != nil {
		return err
	}
	if err := install.checkSmokeAuthScope(owned); err != nil {
		return err
	}
	if err := install.checkBackendScope(owned); err != nil {
		return err
	}
	for _, anchor := range []struct {
		file, fragment string
		level          int
		location       recipeLocation
	}{
		{installDoc, "1-install-gateway-api-crds", 2, gatewayAPILocation},
		{installDoc, "2-install-agentgateway", 2, agentgatewayLocation},
		{installDoc, "prepare-the-gateway-for-path-a", 3, gatewayLocation},
		{installDoc, docanchor.BaseSlug(publishedPath(version)), 3, recipeLocation{"3. Install the chart", publishedPath(version)}},
		{installDoc, "check-operator-readiness-for-path-a", 3, operatorReadyLocation},
		{installDoc, "5-first-agent-and-auth-smoke-test", 2, smokeLocation},
		{installDoc, "approving-a-tool-backend", 2, recipeLocation{backendLocation[0]}},
		{installDoc, "backend-approval-procedure", 3, backendLocation},
		{installDoc, "8-verifying-artifacts", 2, recipeLocation{"8. Verifying artifacts"}},
		{installDoc, "check-the-published-version", 4, recipeLocation{"3. Install the chart", publishedPath(version), "Check the published version"}},
		{installDoc, "install-this-version", 4, recipeLocation{"3. Install the chart", publishedPath(version), "Install this version"}},
		{installDoc, "changing-namespace-settings-on-an-existing-release", 3, recipeLocation{"6. Upgrading", "Changing namespace settings on an existing release"}},
		{supplyDoc, "verify-a-release", 2, recipeLocation{"Verify a release"}},
	} {
		if err := docs[anchor.file].checkFragment(anchor.file, anchor.fragment, anchor.level, anchor.location); err != nil {
			return err
		}
	}
	smoke, err := compileSmokeAuth(root)
	if err != nil {
		return err
	}
	evalHold, err := compileEvalHold(root)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(struct {
		ReleaseURL string                `json:"release_url"`
		Recipes    map[string]recipeData `json:"recipes"`
		PathA      pathAData             `json:"path_a"`
		SmokeAuth  smokeAuthData         `json:"smoke_auth"`
		EvalHold   evalHoldData          `json:"eval_hold"`
		Backend    backendSetupData      `json:"backend_setup"`
	}{ReleaseURL: releaseURL + tag, Recipes: plan, PathA: pathA, SmokeAuth: smoke, EvalHold: evalHold, Backend: backend})
}
