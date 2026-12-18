// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/compiler"
	"github.com/Quinyte/assayd/internal/revision"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const badRevision = "examples/bad-revision.yaml"

func TestEvalHoldPreflightRequiresExactTaggedFixture(t *testing.T) {
	install := completeInstallRecipes(t)
	reviewed := readReleaseFixture(t, "../..", badRevision)
	for _, tc := range []struct{ name, tree, ref, fetched, blob, diagnostic string }{
		{"missing", "candidate-absent", recordCommit, recordCommit, reviewed, badRevision + " is not a regular tracked file"},
		{"tracked symlink", "candidate-symlink", recordCommit, recordCommit, reviewed, badRevision + " is not a regular tracked file"},
		{"moved tag", "file", otherCommit, recordCommit, reviewed, "tag-commit-mismatch"},
		{"wrong fetched commit", "file", recordCommit, otherCommit, reviewed, "fetched-commit-mismatch"},
		{"changed comments", "file", recordCommit, recordCommit, reviewed + "# changed\n", badRevision + ": differs from reviewed eval-hold fixture"},
		{"changed prefix", "file", recordCommit, recordCommit, strings.Replace(reviewed, `value: "wrong: "`, `value: "echo: "`, 1), badRevision + ": differs from reviewed eval-hold fixture"},
		{"malformed YAML", "file", recordCommit, recordCommit, reviewed + "[\n", badRevision + ": differs from reviewed eval-hold fixture"},
		{"trailing YAML document", "file", recordCommit, recordCommit, reviewed + "---\n{}\n", badRevision + ": differs from reviewed eval-hold fixture"},
		{"oversized fixture", "file", recordCommit, recordCommit, reviewed + "# " + strings.Repeat("x", 4096), badRevision + ": eval-hold fixture exceeds 4096 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := verifyGitFixture(t, modernTag, tc.ref, tc.fetched, tc.tree, install)
			writeReleaseFixture(t, dir, "bad-revision.doc", tc.blob)
			image, _ := ociFixture(t, dir, "success")
			writeReleaseFixture(t, dir, "input.json", strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, image, 1))
			scratch := t.TempDir()
			out, err := runVerifier(t, dir, `source "$VERIFIER"; _release_preflight_worker "$SCRATCH" "$TAG" input.json`,
				"SCRATCH="+scratch, "TAG="+modernTag)
			if err == nil || !strings.Contains(out, tc.diagnostic) {
				t.Errorf("want preflight refusal %q, got %v\n%s", tc.diagnostic, err, out)
			}
			if calls := readReleaseFixture(t, dir, "oci.calls"); calls != "" {
				t.Errorf("invalid tagged input reached OCI: %q", calls)
			}
			if _, err := os.Stat(filepath.Join(scratch, "consumer.json")); !os.IsNotExist(err) {
				t.Errorf("invalid tagged input left a handoff: %v", err)
			}
		})
	}
}

func TestEvalHoldCompilerRefusesLocalSymlink(t *testing.T) {
	dir := t.TempDir()
	writeSmokeTagTree(t, dir, completeInstallRecipes(t), completeSupplyRecipes())
	file := filepath.Join(dir, badRevision)
	target := filepath.Join(dir, "reviewed-candidate.yaml")
	if err := os.Rename(file, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, file); err != nil {
		t.Fatal(err)
	}
	out, err := runVerifier(t, dir, `source "$VERIFIER"; _release_recipe_data "$PWD" "$TAG" "$COMMIT" "$CHART" "$IMAGE" > consumer.json`,
		"TAG="+modernTag, "COMMIT="+recordCommit, "CHART="+chartDigest, "IMAGE="+imageDigest)
	if err == nil || !strings.Contains(out, badRevision+": expected a regular eval-hold fixture") || readReleaseFixture(t, dir, "consumer.json") != "" {
		t.Fatalf("want refusal of a byte-identical symlink with no data, got %v\n%s", err, out)
	}
}

func checkEvalHoldHandoff(t *testing.T, data []byte) {
	t.Helper()
	var handoff struct {
		EvalHold  map[string]map[string]string `json:"eval_hold"`
		SmokeAuth struct {
			Namespace string `json:"namespace"`
			Agent     string `json:"agent"`
			Fixtures  []struct{ Manifest string }
			KeySet    struct {
				Namespace    string
				AllowedGroup string `json:"allowed_group"`
			} `json:"key_set"`
		} `json:"smoke_auth"`
	}
	if err := json.Unmarshal(data, &handoff); err != nil {
		t.Fatal(err)
	}
	candidate := handoff.EvalHold["candidate"]
	if len(handoff.EvalHold) != 1 || len(candidate) != 2 || candidate["path"] != badRevision {
		t.Fatalf("expected only the eval-hold candidate fixture, got %+v", handoff.EvalHold)
	}
	// An API decoder alone can read the first object and miss a second one.
	if candidate["manifest"] != reviewedProjection(t, badRevision) {
		t.Fatal("candidate manifest stream differs from the exact reviewed projection")
	}

	smoke := handoff.SmokeAuth
	var suite assaydv1alpha1.EvalSuite
	var baseline, bad assaydv1alpha1.Agent
	if err := yaml.UnmarshalStrict([]byte(smoke.Fixtures[0].Manifest), &suite); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(smoke.Fixtures[1].Manifest), &baseline); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(candidate["manifest"]), &bad); err != nil {
		t.Fatal(err)
	}
	if baseline.Name != smoke.Agent || len(baseline.Spec.Gates) != 1 || baseline.Spec.Gates[0].EvalSuiteRef != suite.Name {
		t.Fatal("baseline does not bind the smoke Agent to the reviewed suite")
	}
	// Check the update against the whole typed Agent, not just selected fields.
	const prefix = "wrong: "
	want := baseline.DeepCopy()
	want.Spec.Runtime.Env = append(want.Spec.Runtime.Env, corev1.EnvVar{Name: "ANSWER_PREFIX", Value: prefix})
	if !reflect.DeepEqual(&bad, want) {
		t.Fatal("candidate must only add ANSWER_PREFIX to the same echo Agent, keeping its image, policy fields and gate")
	}
	if revision.MustDigest(baseline.Spec) == revision.MustDigest(bad.Spec) {
		t.Fatal("the prefix change did not mint a distinct revision identity")
	}
	cases := suite.Spec.Dataset.Cases
	if len(cases) != 1 || cases[0].Expect.Contains == "" ||
		!strings.Contains("echo: "+cases[0].Message, cases[0].Expect.Contains) ||
		strings.Contains(prefix+cases[0].Message, cases[0].Expect.Contains) {
		t.Fatal("the unchanged suite must distinguish the default echo from the candidate prefix")
	}

	// Bind both projections to the same modeled object in the smoke namespace.
	// This checks the compiler relationship, not a live UID, key or route.
	baseline.Namespace, bad.Namespace = smoke.Namespace, smoke.Namespace
	baseline.UID, bad.UID = "fixture-uid", "fixture-uid"
	before, err := compiler.CompileAuth(&baseline, smoke.KeySet.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	after, err := compiler.CompileAuth(&bad, smoke.KeySet.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode != compiler.AuthModeAPIKey || after.Mode != before.Mode || before.Digest == "" || after.Digest != before.Digest {
		t.Fatal("candidate must keep the baseline API-key policy")
	}
	groups, found, err := unstructured.NestedStringSlice(after.Policy.Object,
		"spec", "traffic", "authorization", "policy", "matchExpressions")
	if want := []string{`apiKey.group == "` + smoke.KeySet.AllowedGroup + `"`}; err != nil || !found || !reflect.DeepEqual(groups, want) {
		t.Fatalf("candidate authorization must select only the smoke key group: got %v, want %v (%v)", groups, want, err)
	}
}
