// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	crdv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

type upgradeStep struct {
	Argv     []string `json:"argv,omitempty"`
	Stdout   string   `json:"stdout,omitempty"`
	Revision *struct {
		HistoryArgv []string `json:"history_argv"`
		Output      string   `json:"output"`
	} `json:"latest_deployed_revision,omitempty"`
	Namespaces *struct {
		Stored   string `json:"stored"`
		Rendered string `json:"rendered"`
	} `json:"namespace_subset,omitempty"`
}

type upgradeRecipe struct {
	Steps    []upgradeStep `json:"steps"`
	Requires []string      `json:"requires,omitempty"`
}

type upgradeRecipes struct {
	history, template, stored, showCRDs, applyCRDs, upgrade []string
}

// Recognize the entire producer contract, then return the trusted argv. No
// program, argument, flag, or slot can be selected by tagged text at runtime.
func (c consumer) readUpgradeRecipes() (upgradeRecipes, error) {
	const (
		context   = "{CONTEXT}"
		namespace = "{RELEASE_NS}"
		values    = "{VALUES_FILE}"
	)
	commands := upgradeRecipes{
		history:   []string{"helm", "--kube-context", context, "history", "assayd", "-n", namespace, "--max", "1", "-o", "json"},
		template:  []string{"helm", "template", "assayd", c.Archive, "--is-upgrade", "--kube-version", "{KUBE_VERSION}", "-n", namespace, "-f", values},
		stored:    []string{"helm", "--kube-context", context, "get", "manifest", "assayd", "-n", namespace, "--revision", "{DEPLOYED_REVISION}"},
		showCRDs:  []string{"helm", "show", "crds", c.Archive},
		applyCRDs: []string{"kubectl", "--context", context, "apply", "--server-side", "--force-conflicts", "-f", "{CRDS_FILE}"},
		upgrade:   []string{"helm", "--kube-context", context, "upgrade", "assayd", c.Archive, "--reset-values", "-n", namespace, "-f", values, "--timeout", "5m"},
	}
	render := upgradeRecipe{Steps: []upgradeStep{
		{Revision: &struct {
			HistoryArgv []string `json:"history_argv"`
			Output      string   `json:"output"`
		}{commands.history, "DEPLOYED_REVISION"}},
		{Argv: commands.template, Stdout: "RENDERED_FILE"},
		{Argv: commands.stored, Stdout: "STORED_MANIFEST"},
	}}
	upgrade := upgradeRecipe{Requires: []string{"OPERATOR_NS", "CONTEXT", "RELEASE_NS", "VALUES_FILE"}, Steps: []upgradeStep{
		{Namespaces: &struct {
			Stored   string `json:"stored"`
			Rendered string `json:"rendered"`
		}{"STORED_MANIFEST", "RENDERED_FILE"}},
		{Argv: commands.showCRDs, Stdout: "CRDS_FILE"}, {Argv: commands.applyCRDs}, {Argv: commands.upgrade},
	}}
	var got upgradeRecipe
	if json.Unmarshal(c.Recipes.UpgradeRender, &got, json.RejectUnknownMembers(true)) != nil || !reflect.DeepEqual(got, render) {
		return upgradeRecipes{}, fmt.Errorf("invalid upgrade-render recipe: expected the exact trusted history, render and stored manifest steps")
	}
	got = upgradeRecipe{}
	if json.Unmarshal(c.Recipes.Upgrade, &got, json.RejectUnknownMembers(true)) != nil || !reflect.DeepEqual(got, upgrade) {
		return upgradeRecipes{}, fmt.Errorf("invalid upgrade recipe: expected the exact namespace gate, target CRD apply and normal upgrade steps")
	}
	return commands, nil
}

func (r runner) upgradeArgs(template []string, ns string, revision int) []string {
	bind := map[string]string{
		"{CONTEXT}": "kind-" + r.name, "{RELEASE_NS}": ns, "{KUBE_VERSION}": upgradeServer,
		"{DEPLOYED_REVISION}": strconv.Itoa(revision), "{VALUES_FILE}": filepath.Join(r.workdir, "values.yaml"),
		"{CRDS_FILE}": filepath.Join(r.workdir, "upgrade-crds.yaml"),
	}
	args := make([]string, 0, len(template)-1)
	for _, arg := range template[1:] {
		if value, ok := bind[arg]; ok {
			arg = value
		}
		args = append(args, arg)
	}
	return args
}

func (r runner) upgradeRevision(ctx context.Context, recipe upgradeRecipes, ns string, chart consumer, want int) (int, error) {
	data, err := r.mcpCommand(ctx, readTimeout, upgradeOutputLimit, nil, r.helm, r.upgradeArgs(recipe.history, ns, 0)...)
	if err != nil {
		return 0, fmt.Errorf("read upgrade Helm history: %w", err)
	}
	var rows []struct {
		Revision   int    `json:"revision"`
		Status     string `json:"status"`
		Chart      string `json:"chart"`
		AppVersion string `json:"app_version"`
	}
	version := strings.TrimPrefix(chart.Record.Tag, "v")
	if json.Unmarshal(data, &rows) != nil || len(rows) != 1 || rows[0].Status != "deployed" ||
		rows[0].Revision != want || rows[0].Chart != "assayd-"+version || rows[0].AppVersion != version {
		return 0, fmt.Errorf("expected one latest deployed assayd Helm revision %d for %s", want, chart.Record.Tag)
	}
	return rows[0].Revision, nil
}

func manifestObjects(data []byte) ([][]byte, error) {
	reader := k8syaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	var objects [][]byte
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read manifest documents: %w", err)
		}
		// Helm may emit comment-only documents for empty templates.
		if onlyManifestComments(doc) {
			continue
		}
		raw, err := yaml.YAMLToJSONStrict(doc)
		if err != nil || len(raw) == 0 || raw[0] != '{' {
			return nil, fmt.Errorf("invalid manifest object")
		}
		objects = append(objects, raw)
	}
	if len(objects) == 0 {
		return nil, fmt.Errorf("empty manifest")
	}
	return objects, nil
}

func onlyManifestComments(data []byte) bool {
	for line := range bytes.Lines(data) {
		line = bytes.TrimSpace(line)
		if len(line) != 0 && line[0] != '#' && !bytes.Equal(line, []byte("---")) {
			return false
		}
	}
	return true
}

func upgradeManifest(data []byte, operatorNS, image string) (map[string]bool, error) {
	objects, err := manifestObjects(data)
	if err != nil {
		return nil, err
	}
	namespaces := make(map[string]bool)
	var operators int
	for _, obj := range objects {
		var meta struct {
			metav1.TypeMeta
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if json.Unmarshal(obj, &meta) != nil || meta.APIVersion == "" || meta.Kind == "" || meta.Metadata.Name == "" {
			return nil, fmt.Errorf("manifest contains an object without API version, kind or name")
		}
		// Neither reviewed chart wraps resources in Lists. Reject them rather
		// than missing a nested Namespace and treating the subset as proved.
		if strings.HasSuffix(meta.Kind, "List") {
			return nil, fmt.Errorf("manifest contains an unsupported List")
		}
		if meta.Kind == "Namespace" {
			name := meta.Metadata.Name
			if meta.APIVersion != "v1" || meta.Metadata.Namespace != "" || len(validation.IsDNS1123Label(name)) != 0 || namespaces[name] {
				return nil, fmt.Errorf("manifest contains an invalid or duplicate Namespace")
			}
			namespaces[name] = true
		}
		if image != "" && meta.Kind == "Deployment" && meta.Metadata.Name == upgradeOperator {
			var deployment appsv1.Deployment
			if json.Unmarshal(obj, &deployment) != nil || deployment.APIVersion != "apps/v1" || deployment.Namespace != operatorNS {
				return nil, fmt.Errorf("unexpected rendered operator Deployment")
			}
			containers := deployment.Spec.Template.Spec.Containers
			if len(containers) != 1 || containers[0].Name != "operator" || containers[0].Image != image {
				return nil, fmt.Errorf("rendered operator does not pin the verified target image")
			}
			operators++
		}
	}
	if !namespaces[operatorNS] || (image != "" && operators != 1) {
		return nil, fmt.Errorf("manifest omits the owned operator Namespace or Deployment")
	}
	return namespaces, nil
}

func requireUpgradeNamespaces(old, next map[string]bool, source string) error {
	for ns := range old {
		if !next[ns] {
			return fmt.Errorf("namespace gate: %s omits stored Namespace %s", source, ns)
		}
	}
	return nil
}

// In Helm 3.19.4, action.Upgrade renders lastRelease.Version+1 and returns
// the server dry run before writing Helm storage, executing hooks or updating
// resources. It still builds and validates against the current API: a chart
// that cannot render against the baseline must fail before the CRD apply.
// The CLI's JSON status printer serializes the release, not just the manifest.
func (r runner) previewUpgrade(ctx context.Context, args []string, ns string, nextRevision int) ([]byte, error) {
	preview := append(slices.Clone(args), "--dry-run=server")
	data, err := r.mcpCommand(ctx, 6*time.Minute, upgradeOutputLimit, nil, r.helm, preview...)
	if err != nil {
		return nil, fmt.Errorf("preview next Helm upgrade revision: %w", err)
	}
	var release struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Version   int    `json:"version"`
		Manifest  string `json:"manifest"`
	}
	if json.Unmarshal(data, &release) != nil || release.Name != "assayd" || release.Namespace != ns || release.Version != nextRevision {
		return nil, fmt.Errorf("invalid next Helm revision dry-run receipt")
	}
	return []byte(release.Manifest), nil
}

func (install mcpFloorInstall) applyUpgrade(ctx context.Context, r runner, revision int) (string, error) {
	u, p := install.upgrade, install.path
	before, err := r.upgradeCRDs(ctx)
	if err != nil {
		return "", err
	}
	if err := install.consumer.checkArchive(); err != nil {
		return "", err
	}
	rendered, err := r.mcpCommand(ctx, readTimeout, upgradeOutputLimit, nil, r.helm, r.upgradeArgs(u.recipes.template, p.ReleaseNS, 0)...)
	if err != nil {
		return "", fmt.Errorf("render verified upgrade target: %w", err)
	}
	stored, err := r.mcpCommand(ctx, readTimeout, upgradeOutputLimit, nil, r.helm, r.upgradeArgs(u.recipes.stored, p.ReleaseNS, revision)...)
	if err != nil {
		return "", fmt.Errorf("read deployed Helm manifest: %w", err)
	}
	var image string
	if json.Unmarshal(install.consumer.Record.ImageDigest, &image) != nil || !digest.MatchString(image) {
		return "", fmt.Errorf("invalid verified target image digest")
	}
	next, err := upgradeManifest(rendered, p.OperatorReady.Namespace, upgradeImagePrefix+image)
	if err != nil {
		return "", fmt.Errorf("namespace gate target render: %w", err)
	}
	old, err := upgradeManifest(stored, p.OperatorReady.Namespace, "")
	if err != nil {
		return "", fmt.Errorf("namespace gate stored release: %w", err)
	}
	if err := requireUpgradeNamespaces(old, next, "target render"); err != nil {
		return "", err
	}
	if err := install.consumer.checkArchive(); err != nil {
		return "", err
	}
	// The documented template render is required, but --is-upgrade alone
	// does not set .Release.Revision to the next real Helm revision.
	// JSON output lets the dry run return its release manifest privately.
	// Keep the output format on both paths; only dry-run mode may differ.
	upgradeArgs := append(r.upgradeArgs(u.recipes.upgrade, p.ReleaseNS, 0), "-o", "json")
	preview, err := r.previewUpgrade(ctx, upgradeArgs, p.ReleaseNS, revision+1)
	if err != nil {
		return "", err
	}
	previewNS, err := upgradeManifest(preview, p.OperatorReady.Namespace, upgradeImagePrefix+image)
	if err != nil {
		return "", fmt.Errorf("namespace gate next revision: %w", err)
	}
	if err := requireUpgradeNamespaces(old, previewNS, "next revision"); err != nil {
		return "", err
	}
	if err := install.consumer.checkArchive(); err != nil {
		return "", err
	}
	crds, err := r.mcpCommand(ctx, readTimeout, upgradeOutputLimit, nil, r.helm, r.upgradeArgs(u.recipes.showCRDs, p.ReleaseNS, 0)...)
	if err != nil {
		return "", fmt.Errorf("extract target archive CRDs: %w", err)
	}
	want, err := upgradeCRDInventory(crds)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(r.workdir, "upgrade-crds.yaml"), crds, 0o600); err != nil {
		return "", fmt.Errorf("write verified upgrade CRDs: %w", err)
	}
	args := append(r.kubeArgs("90s"), r.upgradeArgs(u.recipes.applyCRDs, p.ReleaseNS, 0)[2:]...)
	if _, err := r.mcpCommand(ctx, 90*time.Second, upgradeOutputLimit, nil, r.kubectl, args...); err != nil {
		return "", fmt.Errorf("apply verified target CRDs: %w", err)
	}
	applied, err := r.upgradeCRDs(ctx)
	if err != nil {
		return "", err
	}
	if err := checkAppliedUpgradeCRDs(want, before, applied); err != nil {
		return "", err
	}
	if err := install.consumer.checkArchive(); err != nil {
		return "", err
	}
	if _, err := r.mcpCommand(ctx, 6*time.Minute, upgradeOutputLimit, nil, r.helm, upgradeArgs...); err != nil {
		return "", fmt.Errorf("upgrade to verified target chart: %w", err)
	}
	if _, err := r.authKube(ctx, "wait for target operator rollout", 310*time.Second, nil,
		"-n", p.OperatorReady.Namespace, "rollout", "status", "deployment/"+upgradeOperator, "--timeout=300s"); err != nil {
		return "", err
	}
	return "namespace gate: documented render and next revision dry run retained stored Namespaces and pinned the target operator\n" + upgradeCRDEvidence(before, applied), nil
}

const (
	upgradeOutputLimit = 2 << 20
	agentCRD           = "agents.assayd.dev"
	evalSuiteCRD       = "evalsuites.assayd.dev"
)

func upgradeCRDInventory(data []byte) (map[string]crdv1.CustomResourceDefinition, error) {
	objects, err := manifestObjects(data)
	if err != nil {
		return nil, fmt.Errorf("target archive CRDs: %w", err)
	}
	var crds []crdv1.CustomResourceDefinition
	for _, obj := range objects {
		var crd crdv1.CustomResourceDefinition
		if json.Unmarshal(obj, &crd, json.RejectUnknownMembers(true)) != nil {
			return nil, fmt.Errorf("invalid CRD in target archive")
		}
		// Compare with the representation served by the API, including the
		// default None conversion strategy (apiextensions v0.35.0 defaults.go).
		crdv1.SetDefaults_CustomResourceDefinitionSpec(&crd.Spec)
		crds = append(crds, crd)
	}
	return upgradeCRDMap(crds)
}

func upgradeCRDMap(crds []crdv1.CustomResourceDefinition) (map[string]crdv1.CustomResourceDefinition, error) {
	out := make(map[string]crdv1.CustomResourceDefinition, len(crds))
	for _, crd := range crds {
		if crd.APIVersion != "apiextensions.k8s.io/v1" || crd.Kind != "CustomResourceDefinition" || crd.Namespace != "" ||
			(crd.Name != agentCRD && crd.Name != evalSuiteCRD) || crd.Spec.Group != assaydGroup ||
			crd.Spec.Names.Plural+"."+assaydGroup != crd.Name || len(crd.Spec.Versions) == 0 || out[crd.Name].Name != "" {
			return nil, fmt.Errorf("unexpected or duplicate assayd upgrade CRD")
		}
		for _, version := range crd.Spec.Versions {
			if version.Schema == nil || version.Schema.OpenAPIV3Schema == nil {
				return nil, fmt.Errorf("missing schema in upgrade CRD %s", crd.Name)
			}
		}
		out[crd.Name] = crd
	}
	if len(out) != 2 {
		return nil, fmt.Errorf("expected the reviewed two-CRD upgrade inventory")
	}
	return out, nil
}

func (r runner) upgradeCRDs(ctx context.Context) (map[string]crdv1.CustomResourceDefinition, error) {
	args := append(r.kubeArgs("20s"), "get", "crd", agentCRD, evalSuiteCRD, "--show-managed-fields", "-o", "json")
	data, err := r.mcpCommand(ctx, readTimeout, upgradeOutputLimit, nil, r.kubectl, args...)
	if err != nil {
		return nil, fmt.Errorf("read live upgrade CRDs: %w", err)
	}
	var list crdv1.CustomResourceDefinitionList
	if json.Unmarshal(data, &list) != nil || (list.Kind != "List" && list.Kind != "CustomResourceDefinitionList") {
		return nil, fmt.Errorf("invalid live upgrade CRD inventory")
	}
	return upgradeCRDMap(list.Items)
}

func checkAppliedUpgradeCRDs(want, before, applied map[string]crdv1.CustomResourceDefinition) error {
	for _, name := range []string{agentCRD, evalSuiteCRD} {
		prior, live := before[name], applied[name]
		if prior.UID == "" || prior.UID != live.UID || prior.ResourceVersion == "" || live.ResourceVersion == "" ||
			prior.ResourceVersion == live.ResourceVersion || prior.DeletionTimestamp != nil || live.DeletionTimestamp != nil ||
			kubectlOwnsCRDSpec(prior) || !kubectlOwnsCRDSpec(live) {
			return fmt.Errorf("missing server-side apply transition for %s", name)
		}
		if !reflect.DeepEqual(live.Spec, want[name].Spec) {
			return fmt.Errorf("live CRD spec does not match the target archive for %s", name)
		}
	}
	return nil
}

func kubectlOwnsCRDSpec(crd crdv1.CustomResourceDefinition) bool {
	for _, entry := range crd.ManagedFields {
		if entry.Operation != metav1.ManagedFieldsOperationApply || entry.Manager != "kubectl" || entry.Subresource != "" ||
			entry.APIVersion != "apiextensions.k8s.io/v1" || entry.FieldsType != "FieldsV1" || entry.FieldsV1 == nil {
			continue
		}
		var fields map[string]map[string]any
		if json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) == nil && fields["f:spec"]["f:versions"] != nil {
			return true
		}
	}
	return false
}

func upgradeCRDEvidence(before, applied map[string]crdv1.CustomResourceDefinition) string {
	var out strings.Builder
	for _, name := range []string{agentCRD, evalSuiteCRD} {
		fmt.Fprintf(&out, "CRD %s: same UID, resourceVersion %s -> %s, kubectl Apply owns versions and live spec matches target archive\n",
			name, before[name].ResourceVersion, applied[name].ResourceVersion)
	}
	return out.String()
}
