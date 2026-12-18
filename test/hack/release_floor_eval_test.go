// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalsuite"
	"github.com/Quinyte/assayd/internal/revision"
)

func TestPublishedFloorEvalRejectsInvalidHandoff(t *testing.T) {
	bin := t.TempDir()
	buildFloorTool(t, bin, "release-floor")
	buildFloorTool(t, bin, "release-pin")
	compiled := floorInstallRecipes(t, bin)
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing", nil},
		{"extra executable", func(m map[string]any) { m["argv"] = []string{"sh"} }},
		{"extra nested field", func(m map[string]any) { m["candidate"].(map[string]any)["namespace"] = "kube-system" }},
		{"path", func(m map[string]any) { m["candidate"].(map[string]any)["path"] = "examples/echo-agent.yaml" }},
		{"second Agent", func(m map[string]any) {
			c := m["candidate"].(map[string]any)
			c["manifest"] = strings.Replace(c["manifest"].(string), "name: echo\n", "name: decoy\n", 1)
		}},
		{"extra document", func(m map[string]any) {
			c := m["candidate"].(map[string]any)
			c["manifest"] = c["manifest"].(string) + "---\nkind: Pod\n"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, _ := floorInstallHandoff(t, fixture, "valid-install", func(m map[string]any) {
				m["path_a"], m["smoke_auth"] = compiled.PathA, compiled.SmokeAuth
				if tc.mutate != nil {
					var eval map[string]any
					if err := json.Unmarshal(compiled.EvalHold, &eval); err != nil {
						t.Fatal(err)
					}
					tc.mutate(eval)
					m["eval_hold"] = eval
				}
			})
			for _, tool := range []string{"helm", "kind", "kubectl", "docker", "release-operator"} {
				writeFloorFile(t, filepath.Join(fixture, tool), []byte("#!/bin/bash\n: > \"${0%/*}/called\"\nexit 99\n"), 0o700)
			}
			cmd := exec.Command(filepath.Join(bin, "release-floor"), "floor-eval", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture, "TMPDIR="+fixture)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "invalid eval_hold") || strings.Contains(string(out), "PASS a3:") {
				t.Fatalf("expected eval_hold rejection: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(fixture, "called")); !os.IsNotExist(err) {
				t.Fatalf("bad eval_hold reached a subprocess: %v", err)
			}
		})
	}
}

// Status is obtained from separate reads, not the write reply. On the green
// path the first post-apply read contains valid but stale baseline status.
const floorEvalCases = `  'kubectl '*' -n demo apply -f - -o json')
    /bin/cat > "$fixture/applied-candidate"
    : > "$fixture/candidate-applied"
    if [[ "$scenario" == apply-fails ]]; then printf 'unexpected-child-data\n' >&2; exit 11; fi
    /bin/cat "$fixture/apply-response.json" ;;
  'kubectl '*' -n demo get agents.assayd.dev echo -o json')
    if [[ ! -f "$fixture/candidate-applied" ]]; then
      /bin/cat "$fixture/baseline.json"
    elif [[ "$scenario" == cancel-eval ]]; then
      kill -TERM "$PPID"; exec /bin/sleep 5
    elif [[ "$scenario" == candidate-read-fails ]]; then
      printf 'unexpected-child-data\n' >&2; exit 5
    elif [[ "$scenario" == witness && ! -f "$fixture/observed-candidate" ]]; then
      : > "$fixture/observed-candidate"
      /bin/cat "$fixture/reconciling.json"
    elif [[ -f "$fixture/candidate-probed" ]]; then
      /bin/cat "$fixture/after-probe.json"
    else
      /bin/cat "$fixture/held.json"
    fi ;;
`

const floorEvalUID = "c43bdb48-f9e4-4a4a-ab8e-8896bac0aaf6"

// Compute the wire identities from the fixtures that will actually be applied,
// using the operator's digest and revision-name implementations.
func floorEvalAgents(t *testing.T, compiled compiledFloorRecipes) (baseline, held assaydv1alpha1.Agent, otherSuiteDigest string) {
	t.Helper()
	var auth struct{ Fixtures [2]struct{ Manifest string } }
	var hold struct{ Candidate struct{ Manifest string } }
	if err := json.Unmarshal(compiled.SmokeAuth, &auth); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(compiled.EvalHold, &hold); err != nil {
		t.Fatal(err)
	}
	var suite assaydv1alpha1.EvalSuite
	if err := yaml.UnmarshalStrict([]byte(auth.Fixtures[0].Manifest), &suite); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(auth.Fixtures[1].Manifest), &baseline); err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict([]byte(hold.Candidate.Manifest), &held); err != nil {
		t.Fatal(err)
	}
	// Model the suite as stored by the API server, with its default applied.
	suite.Spec.CaseTimeoutSeconds = evalsuite.DefaultCaseTimeoutSeconds
	suiteDigest, err := evalsuite.Digest(suite.Spec)
	if err != nil {
		t.Fatal(err)
	}
	caseID := suite.Spec.Dataset.Cases[0].ID
	other := suite.Spec.DeepCopy()
	other.Dataset.Cases[0].Expect.Contains = "echo: revised expectation"
	otherSuiteDigest, err = evalsuite.Digest(*other)
	if err != nil || otherSuiteDigest == suiteDigest {
		t.Fatalf("different suite spec must digest differently: %v", err)
	}

	baseline.Namespace, baseline.UID, baseline.Generation = "demo", floorEvalUID, 5
	active := &baseline.Status
	active.ObservedGeneration = baseline.Generation
	active.Phase = assaydv1alpha1.PhaseReady
	active.ActiveRevision, active.ActiveRevisionDigest = revision.MustHash(baseline.Spec), revision.MustDigest(baseline.Spec)
	active.Eval = &assaydv1alpha1.EvalStatus{
		Suite: suite.Name, SuiteDigest: suiteDigest, Revision: active.ActiveRevision, RevisionDigest: active.ActiveRevisionDigest,
		Verdict: assaydv1alpha1.EvalVerdictPassed, Cases: []assaydv1alpha1.EvalCaseRecord{{ID: caseID, Outcome: assaydv1alpha1.EvalCasePassed}},
	}
	active.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Available", ObservedGeneration: baseline.Generation},
		{Type: "GatesPassed", Status: metav1.ConditionTrue, Reason: "EvalPassed", ObservedGeneration: baseline.Generation},
	}

	held.Namespace, held.UID, held.Generation = baseline.Namespace, baseline.UID, baseline.Generation+1
	held.Status = *active.DeepCopy()
	st := &held.Status
	st.ObservedGeneration = held.Generation
	st.Phase = assaydv1alpha1.PhaseHeld
	st.CandidateRevision, st.CandidateRevisionDigest = revision.MustHash(held.Spec), revision.MustDigest(held.Spec)
	st.Eval.Revision, st.Eval.RevisionDigest = st.CandidateRevision, st.CandidateRevisionDigest
	st.Eval.Verdict, st.Eval.Cases[0].Outcome, st.Eval.Cases[0].Reason = assaydv1alpha1.EvalVerdictFailed, assaydv1alpha1.EvalCaseFailed, "Mismatch"
	st.Conditions[0].ObservedGeneration = held.Generation
	st.Conditions[1] = metav1.Condition{Type: "GatesPassed", Status: metav1.ConditionFalse, Reason: "EvalFailed", ObservedGeneration: held.Generation}
	return baseline, held, otherSuiteDigest
}

func TestPublishedFloorEvalRequiresBeforeAfterWitnesses(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"release-floor", "release-operator", "release-pin"} {
		buildFloorTool(t, bin, name)
	}
	compiled := floorInstallRecipes(t, bin)
	beforeSpec, heldSpec, otherSuiteDigest := floorEvalAgents(t, compiled)
	short := buildFloorOverlay(t, "eval.go", "floorEvalWindow = 3 * time.Minute", "floorEvalWindow = time.Second")
	for _, tc := range []struct {
		name, diagnostic     string
		point                string
		mutate               func(*assaydv1alpha1.Agent)
		applied, postAttempt bool
	}{
		{name: "witness", applied: true, postAttempt: true},
		{name: "wrong-runtime", diagnostic: "verify running operator identity"},
		{name: "wrong-group-open", diagnostic: "wrong_group: HTTP 200"},
		{name: "baseline-stale", diagnostic: "eval baseline: generation not observed", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.Status.ObservedGeneration-- }},
		{name: "baseline-uid", diagnostic: "eval baseline: invalid Agent identity", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.UID = "" }},
		{name: "baseline-active", diagnostic: "eval baseline: missing active revision", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.Status.ActiveRevisionDigest = "" }},
		{name: "baseline-prefixed-revision", diagnostic: "eval baseline: missing active revision", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.ActiveRevisionDigest = "sha256:" + a.Status.ActiveRevisionDigest
			a.Status.Eval.RevisionDigest = a.Status.ActiveRevisionDigest
		}},
		{name: "baseline-uppercase-revision", diagnostic: "eval baseline: missing active revision", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.ActiveRevisionDigest = strings.ToUpper(a.Status.ActiveRevisionDigest)
			a.Status.Eval.RevisionDigest = a.Status.ActiveRevisionDigest
		}},
		{name: "baseline-not-ready", diagnostic: "eval baseline: Agent not currently Ready", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Conditions[0].Status = metav1.ConditionFalse }},
		{name: "baseline-candidate", diagnostic: "eval baseline: unexpected candidate", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.CandidateRevisionDigest = heldSpec.Status.CandidateRevisionDigest
		}},
		{name: "baseline-stale-gate", diagnostic: "eval baseline: no passing eval", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Conditions[1].ObservedGeneration-- }},
		{name: "baseline-passed", diagnostic: "eval baseline: no passing eval", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.Verdict = assaydv1alpha1.EvalVerdictRunning }},
		{name: "both-verdicts-use-other-suite-digest", diagnostic: "eval baseline: no passing eval", point: "both", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.Eval.SuiteDigest = otherSuiteDigest
		}},
		{name: "baseline-wrong-suite-name", diagnostic: "eval baseline: no passing eval", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.Suite = "other-suite" }},
		{name: "baseline-prefixed-suite", diagnostic: "eval baseline: no passing eval", point: "baseline", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.Eval.SuiteDigest = "sha256:" + a.Status.Eval.SuiteDigest
		}},
		{name: "baseline-no-echo", diagnostic: "eval baseline echo: auth probe allowed: invalid completed A2A echo"},
		{name: "apply-fails", diagnostic: "apply eval candidate: exit 11", applied: true},
		{name: "apply-replacement", diagnostic: "eval candidate apply: Agent UID changed", point: "apply", mutate: func(a *assaydv1alpha1.Agent) { a.UID = "other" }, applied: true},
		{name: "apply-no-edit", diagnostic: "eval candidate apply: expected the next Agent generation", point: "apply", mutate: func(a *assaydv1alpha1.Agent) { a.Generation-- }, applied: true},
		{name: "cancel-eval", diagnostic: "eval candidate: context canceled", applied: true},
		{name: "candidate-read-fails", diagnostic: "eval candidate: exit 5", applied: true},
		{name: "replaced", diagnostic: "eval candidate: Agent UID changed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.UID = "other" }, applied: true},
		{name: "superseded", diagnostic: "eval candidate: Agent generation changed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Generation++ }, applied: true},
		{name: "changed-active", diagnostic: "eval candidate: active revision changed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.ActiveRevisionDigest = strings.Repeat("f", 64) }, applied: true},
		{name: "same-candidate", diagnostic: "eval candidate: no distinct candidate revision", point: "held", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.CandidateRevisionDigest = a.Status.ActiveRevisionDigest
			a.Status.Eval.RevisionDigest = a.Status.ActiveRevisionDigest
		}, applied: true},
		{name: "missing-candidate", diagnostic: "eval candidate: no distinct candidate revision", point: "held", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.CandidateRevisionDigest = ""
			a.Status.Eval.RevisionDigest = ""
		}, applied: true},
		{name: "candidate-prefixed-revision", diagnostic: "eval candidate: no distinct candidate revision", point: "held", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.CandidateRevisionDigest = "sha256:" + a.Status.CandidateRevisionDigest
			a.Status.Eval.RevisionDigest = a.Status.CandidateRevisionDigest
		}, applied: true},
		{name: "candidate-uppercase-revision", diagnostic: "eval candidate: no distinct candidate revision", point: "held", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.CandidateRevisionDigest = strings.ToUpper(a.Status.CandidateRevisionDigest)
			a.Status.Eval.RevisionDigest = a.Status.CandidateRevisionDigest
		}, applied: true},
		{name: "stale-status", diagnostic: "eval candidate: generation not observed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.ObservedGeneration-- }, applied: true},
		{name: "not-held", diagnostic: "eval candidate: not Held", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Phase = assaydv1alpha1.PhaseReady }, applied: true},
		{name: "wrong-condition-status", diagnostic: "eval candidate: no current GatesPassed=False/EvalFailed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Conditions[1].Status = metav1.ConditionTrue }, applied: true},
		{name: "wrong-condition-reason", diagnostic: "eval candidate: no current GatesPassed=False/EvalFailed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Conditions[1].Reason = "EvalHeldForAuth" }, applied: true},
		{name: "stale-condition", diagnostic: "eval candidate: no current GatesPassed=False/EvalFailed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Conditions[1].ObservedGeneration-- }, applied: true},
		{name: "missing-condition", diagnostic: "eval candidate: no current GatesPassed=False/EvalFailed", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Conditions = a.Status.Conditions[:1] }, applied: true},
		{name: "no-eval", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval = nil }, applied: true},
		{name: "wrong-verdict", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.Verdict = assaydv1alpha1.EvalVerdictPassed }, applied: true},
		{name: "verdict-for-other-revision", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.RevisionDigest = a.Status.ActiveRevisionDigest }, applied: true},
		{name: "verdict-for-other-suite", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.SuiteDigest = otherSuiteDigest }, applied: true},
		{name: "candidate-wrong-suite-name", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.Suite = "other-suite" }, applied: true},
		{name: "candidate-wrong-case", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.Cases[0].ID = "other-case" }, applied: true},
		{name: "post-wrong-suite-digest", diagnostic: "eval after retained echo: no failed eval", point: "after", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.Eval.SuiteDigest = otherSuiteDigest
		}, applied: true, postAttempt: true},
		{name: "eval-transport-error", diagnostic: "eval candidate: no failed eval", point: "held", mutate: func(a *assaydv1alpha1.Agent) { a.Status.Eval.Cases[0].Reason = "Transport" }, applied: true},
		{name: "post-wrong-echo", diagnostic: "eval retained echo: auth probe allowed: invalid completed A2A echo", applied: true, postAttempt: true},
		{name: "post-no-echo", diagnostic: "eval retained echo: auth probe allowed: invalid completed A2A echo", applied: true, postAttempt: true},
		{name: "post-no-trailer", diagnostic: "eval retained echo: auth probe allowed: invalid HTTP framing", applied: true, postAttempt: true},
		{name: "post-404", diagnostic: "eval retained echo: HTTP 404, want 200", applied: true, postAttempt: true},
		{name: "post-403", diagnostic: "eval retained echo: HTTP 403, want 200", applied: true, postAttempt: true},
		{name: "post-transport", diagnostic: "eval retained echo: auth probe allowed: exit 7", applied: true, postAttempt: true},
		{name: "post-stale", diagnostic: "eval after retained echo: generation not observed", point: "after", mutate: func(a *assaydv1alpha1.Agent) { a.Status.ObservedGeneration-- }, applied: true, postAttempt: true},
		{name: "post-drift", diagnostic: "eval after retained echo: candidate revision changed", point: "after", mutate: func(a *assaydv1alpha1.Agent) {
			a.Status.CandidateRevisionDigest = strings.Repeat("e", 64)
			a.Status.Eval.RevisionDigest = a.Status.CandidateRevisionDigest
		}, applied: true, postAttempt: true},
		{name: "cleanup-keys", diagnostic: "delete key set: exit 7", applied: true, postAttempt: true},
		{name: "proof-pod-unavailable", diagnostic: "prove client Pod deletion: exit 23", applied: true, postAttempt: true},
		{name: "delete-fail", diagnostic: "retaining private row directory", applied: true, postAttempt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir, archive := floorInstallHandoff(t, fixture, tc.name, func(m map[string]any) {
				m["path_a"], m["smoke_auth"], m["eval_hold"] = compiled.PathA, compiled.SmokeAuth, compiled.EvalHold
			})
			floorInstallStubs(t, fixture, tc.name)
			installFloorAuthStub(t, fixture, floorEvalCases, "600")
			baseline, held := beforeSpec.DeepCopy(), heldSpec.DeepCopy()
			applying := held.DeepCopy()
			applying.Status = *baseline.Status.DeepCopy() // a spec edit bumps generation, not status
			stale := applying.DeepCopy()
			after := held.DeepCopy()
			if tc.point == "both" {
				tc.mutate(baseline)
				tc.mutate(held)
				tc.mutate(after)
			} else if tc.mutate != nil {
				tc.mutate(map[string]*assaydv1alpha1.Agent{"baseline": baseline, "held": held, "apply": applying, "after": after}[tc.point])
			}
			for file, a := range map[string]*assaydv1alpha1.Agent{"baseline": baseline, "held": held, "apply-response": applying, "reconciling": stale, "after-probe": after} {
				body, err := json.Marshal(a)
				if err != nil {
					t.Fatal(err)
				}
				writeFloorFile(t, filepath.Join(fixture, file+".json"), body, 0o600)
			}
			scratch := filepath.Join(fixture, "row-scratch")
			if err := os.Mkdir(scratch, 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			tool := filepath.Join(bin, "release-floor")
			if tc.point == "held" {
				tool = short
			}
			cmd := exec.CommandContext(ctx, tool, "floor-eval", dir)
			cmd.Env = append(os.Environ(), "PATH="+fixture+string(os.PathListSeparator)+bin, "TMPDIR="+scratch, "DOCKER_HOST=unix:///fixture/docker.sock")
			out, err := cmd.CombinedOutput()
			log, readErr := os.ReadFile(filepath.Join(fixture, "calls"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			trace := string(log)
			output := string(out)
			revisions := "active=" + beforeSpec.Status.ActiveRevisionDigest + " candidate=" + heldSpec.Status.CandidateRevisionDigest
			// The known bare revision digests are evidence, not bearer values.
			// Exempt only this exact pair, not other hex in the output.
			checkFloorAuthPrivacy(t, fixture, trace, []byte(strings.Replace(output, revisions, "[expected revision digests]", 1)))
			if tc.diagnostic == "" {
				if err != nil || strings.Count(output, "PASS a3:") != 1 || !strings.HasSuffix(output, "PASS a3:floor-eval\n") ||
					!strings.Contains(output, `agent=demo/echo uid="`+floorEvalUID+`" generation=5->6`) ||
					!strings.Contains(output, revisions) ||
					!strings.Contains(output, "eval=Passed->Failed GatesPassed=False/EvalFailed phase=Held keyed=200->200 echo: hello") {
					t.Fatalf("expected only the eval slice witness: %v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(output, tc.diagnostic) || strings.Contains(output, "PASS a3:") || strings.Contains(output, "eval hold agent=") {
				t.Fatalf("expected %q without eval witness/PASS: %v\n%s", tc.diagnostic, err, out)
			}

			checkFloorAuthCalls(t, trace, archive, tc.name != "wrong-runtime", tc.name)
			readFloorEval := func(file string, want bool) []byte {
				t.Helper()
				body, err := os.ReadFile(filepath.Join(fixture, file))
				if (want && err != nil) || (!want && !os.IsNotExist(err)) {
					t.Fatalf("%s: want present=%t, got %v", file, want, err)
				}
				return body
			}
			candidate := readFloorEval("applied-candidate", tc.applied)
			readFloorEval("candidate-probed", tc.postAttempt)
			if tc.applied {
				var handoff struct{ Candidate struct{ Manifest string } }
				if err := json.Unmarshal(compiled.EvalHold, &handoff); err != nil || string(candidate) != handoff.Candidate.Manifest {
					t.Fatalf("apply did not use only the independently compiled candidate: %v", err)
				}
				before, after, _ := strings.Cut(trace, "\tapply\t-f\t-\t-o\tjson\t")
				if strings.Count(before, "\texec\t-i\t") != 4 || strings.Count(after, "\texec\t-i\t") != boolCount(tc.postAttempt) {
					t.Fatalf("expected true auth, a fresh keyed echo before apply and only the held probe after:\n%s", trace)
				}
			}
			if tc.diagnostic == "" {
				t.Logf("suite=%s digest=%s %s", baseline.Status.Eval.Suite, baseline.Status.Eval.SuiteDigest, revisions)
				checkFloorEvalOrder(t, trace)
				responses := strings.Join(strings.Fields(string(readFloorEval("auth-responses", true))), " ")
				if responses != "none:401 allowed:200 wrong_group:403 allowed:200 allowed:200" {
					t.Fatalf("wrong pre/post key or status sequence: %s", responses)
				}
			}
			entries, err := os.ReadDir(scratch)
			if err != nil || (len(entries) != 0) != (tc.name == "delete-fail") {
				t.Fatalf("wrong row custody: %v %v", entries, err)
			}
		})
	}
}

func checkFloorEvalOrder(t *testing.T, trace string) {
	t.Helper()
	const read = "\tget\tagents.assayd.dev\techo\t-o\tjson\t"
	remaining := trace
	for _, stage := range []string{read, "\texec\t-i\t", "\tapply\t-f\t-\t-o\tjson\t", read, read, "\texec\t-i\t", read,
		"\tdelete\tconfigmap/demo-api-keys\t", "\tdelete\tpod/assayd-auth-probe\t", "docker\tcontainer\trm\t"} {
		_, rest, ok := strings.Cut(remaining, stage)
		if !ok {
			t.Fatalf("missing ordered eval stage %q:\n%s", stage, trace)
		}
		remaining = rest
	}
}
