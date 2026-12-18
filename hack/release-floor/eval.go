// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"regexp"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalsuite"
)

const (
	floorEvalWindow = 3 * time.Minute
	floorEvalPoll   = 2 * time.Second
)

// Unlike OCI digests, revision.Digest writes bare lowercase hex to Agent status.
var agentRevisionDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type evalHold struct {
	Candidate smokeFixture `json:"candidate"`
}

type evalSuiteExpectation struct {
	name, digest, caseID string
}

// Use the same pinned projection that exerciseAuth will apply and the same
// canonicalization (including defaults) as the controller. Live status must
// agree with this expectation, not merely with a previous live observation.
func reviewedEvalSuite(fixture smokeFixture) (evalSuiteExpectation, error) {
	var suite assaydv1alpha1.EvalSuite
	if err := yaml.UnmarshalStrict([]byte(fixture.Manifest), &suite); err != nil {
		return evalSuiteExpectation{}, fmt.Errorf("decode reviewed EvalSuite: %w", err)
	}
	cases := suite.Spec.Dataset.Cases
	if suite.Kind != "EvalSuite" || suite.APIVersion != assaydv1alpha1.GroupVersion.String() || suite.Name == "" || len(cases) != 1 || cases[0].ID == "" {
		return evalSuiteExpectation{}, fmt.Errorf("expected a named, single-case reviewed EvalSuite")
	}
	canonical, err := evalsuite.Digest(suite.Spec)
	if err != nil {
		return evalSuiteExpectation{}, fmt.Errorf("digest reviewed EvalSuite: %w", err)
	}
	return evalSuiteExpectation{name: suite.Name, digest: canonical, caseID: cases[0].ID}, nil
}

// Compare the complete typed handoff to the compiled projection; never
// open the tagged path or use YAML received from consumer.json as input.
func (c consumer) readEvalHold() (smokeFixture, error) {
	want := evalHold{Candidate: smokeFixture{"examples/bad-revision.yaml", `apiVersion: assayd.dev/v1alpha1
kind: Agent
metadata:
  name: echo
spec:
  runtime:
    image: ghcr.io/quinyte/assayd-echo@sha256:b0f8940e33aa6fda891072c4e544c40487146a60d24bf232011e7ca195576f21
    env:
      - name: AGENT_NAME
        value: echo
      - name: ANSWER_PREFIX
        value: "wrong: "
  gates:
    - evalSuiteRef: echo-suite
`}}
	var got evalHold
	if err := json.Unmarshal(c.EvalHold, &got, json.RejectUnknownMembers(true)); err != nil || got != want {
		return smokeFixture{}, fmt.Errorf("invalid eval_hold: expected the exact reviewed candidate fixture")
	}
	return want.Candidate, nil
}

func runFloorEval(ctx context.Context, dir string, supervised bool) (string, error) {
	c, argv, err := readHandoff(dir)
	if err != nil {
		return "", err
	}
	path, err := c.readPathA()
	if err != nil {
		return "", err
	}
	auth, err := c.readSmokeAuth()
	if err != nil {
		return "", err
	}
	candidate, err := c.readEvalHold()
	if err != nil {
		return "", err
	}
	suite, err := reviewedEvalSuite(auth.Fixtures[0])
	if err != nil {
		return "", err
	}
	return runOnFloor(ctx, c, path, argv, supervised, floorInstallStages{afterInstall: func(r runner) (string, error) {
		return r.exerciseAuth(ctx, path.GatewayValues, auth, 2*time.Minute, func(probeAllowed func(context.Context) error) (string, error) {
			return r.exerciseEval(ctx, auth, candidate, suite, probeAllowed)
		})
	}})
}

func evalAgent(data []byte, stage string, a smokeAuth) (assaydv1alpha1.Agent, error) {
	var agent assaydv1alpha1.Agent
	if err := json.Unmarshal(data, &agent); err != nil || agent.Kind != "Agent" || agent.APIVersion != assaydv1alpha1.GroupVersion.String() ||
		agent.Name != a.Agent || agent.Namespace != a.Namespace || agent.UID == "" || agent.Generation <= 0 || agent.DeletionTimestamp != nil {
		return agent, fmt.Errorf("%s: invalid Agent identity", stage)
	}
	return agent, nil
}

func (r runner) readEvalAgent(ctx context.Context, stage string, a smokeAuth) (assaydv1alpha1.Agent, error) {
	data, err := r.authKube(ctx, stage, readTimeout, nil, "-n", a.Namespace, "get", "agents.assayd.dev", a.Agent, "-o", "json")
	if err != nil {
		return assaydv1alpha1.Agent{}, err
	}
	return evalAgent(data, stage, a)
}

func evalCondition(agent assaydv1alpha1.Agent, typ assaydv1alpha1.ConditionType, status metav1.ConditionStatus, reason string) bool {
	c := meta.FindStatusCondition(agent.Status.Conditions, string(typ))
	return c != nil && c.ObservedGeneration == agent.Generation && c.Status == status && c.Reason == reason
}

func (suite evalSuiteExpectation) matchesVerdict(e *assaydv1alpha1.EvalStatus, revision, revisionDigest string, verdict assaydv1alpha1.EvalVerdict, outcome assaydv1alpha1.EvalCaseOutcome) bool {
	return e != nil && e.Suite == suite.name && e.SuiteDigest == suite.digest && e.Revision == revision && e.RevisionDigest == revisionDigest &&
		e.Verdict == verdict && len(e.Cases) == 1 && e.Cases[0].ID == suite.caseID && e.Cases[0].Outcome == outcome
}

func evalBaseline(agent assaydv1alpha1.Agent, suite evalSuiteExpectation) error {
	st := agent.Status
	switch {
	case st.ObservedGeneration != agent.Generation:
		return fmt.Errorf("eval baseline: generation not observed")
	case st.ActiveRevision == "" || !agentRevisionDigest.MatchString(st.ActiveRevisionDigest):
		return fmt.Errorf("eval baseline: missing active revision")
	case st.Phase != assaydv1alpha1.PhaseReady || !evalCondition(agent, assaydv1alpha1.CondReady, metav1.ConditionTrue, "Available"):
		return fmt.Errorf("eval baseline: Agent not currently Ready")
	case st.CandidateRevision != "" || st.CandidateRevisionDigest != "":
		return fmt.Errorf("eval baseline: unexpected candidate")
	case !evalCondition(agent, assaydv1alpha1.CondGatesPassed, metav1.ConditionTrue, "EvalPassed") ||
		!suite.matchesVerdict(st.Eval, st.ActiveRevision, st.ActiveRevisionDigest, assaydv1alpha1.EvalVerdictPassed, assaydv1alpha1.EvalCasePassed):
		return fmt.Errorf("eval baseline: no passing eval for the active revision and reviewed suite")
	}
	return nil
}

// The apply reply binds the target UID/generation; it cannot be used as the
// gate observation. The Agent reconciler stamps the status and conditions with
// the generation, while the eval controller records a verdict for the pair.
func evalHeld(agent assaydv1alpha1.Agent, suite evalSuiteExpectation) string {
	st := agent.Status
	switch {
	case st.ObservedGeneration != agent.Generation:
		return "generation not observed"
	case st.Phase != assaydv1alpha1.PhaseHeld:
		return "not Held"
	case !evalCondition(agent, assaydv1alpha1.CondGatesPassed, metav1.ConditionFalse, "EvalFailed"):
		return "no current GatesPassed=False/EvalFailed"
	case st.CandidateRevision == "" || !agentRevisionDigest.MatchString(st.CandidateRevisionDigest) || st.CandidateRevisionDigest == st.ActiveRevisionDigest:
		return "no distinct candidate revision"
	case !suite.matchesVerdict(st.Eval, st.CandidateRevision, st.CandidateRevisionDigest, assaydv1alpha1.EvalVerdictFailed, assaydv1alpha1.EvalCaseFailed) ||
		st.Eval.Cases[0].Reason != "Mismatch":
		return "no failed eval with answer mismatch for the current candidate and reviewed suite"
	}
	return ""
}

func (r runner) readEvalCandidate(ctx context.Context, stage string, a smokeAuth, before, applied assaydv1alpha1.Agent) (assaydv1alpha1.Agent, error) {
	agent, err := r.readEvalAgent(ctx, stage, a)
	if err != nil {
		return agent, err
	}
	switch {
	case agent.UID != before.UID:
		return agent, fmt.Errorf("%s: Agent UID changed", stage)
	case agent.Generation != applied.Generation:
		return agent, fmt.Errorf("%s: Agent generation changed", stage)
	case agent.Status.ActiveRevisionDigest != before.Status.ActiveRevisionDigest || agent.Status.ActiveRevision != before.Status.ActiveRevision:
		return agent, fmt.Errorf("%s: active revision changed", stage)
	}
	return agent, nil
}

func (r runner) waitEvalHold(ctx context.Context, a smokeAuth, before, applied assaydv1alpha1.Agent, suite evalSuiteExpectation) (assaydv1alpha1.Agent, error) {
	const stage = "eval candidate"
	for {
		agent, err := r.readEvalCandidate(ctx, stage, a, before, applied)
		if err != nil {
			return agent, err
		}
		pending := evalHeld(agent, suite)
		if pending == "" {
			return agent, nil
		}
		select {
		case <-ctx.Done():
			return agent, fmt.Errorf("%s: %s: %w", stage, pending, ctx.Err())
		case <-time.After(floorEvalPoll):
		}
	}
}

func (r runner) exerciseEval(ctx context.Context, a smokeAuth, candidate smokeFixture, suite evalSuiteExpectation, probeAllowed func(context.Context) error) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, floorEvalWindow)
	defer cancel()
	before, err := r.readEvalAgent(ctx, "eval baseline", a)
	if err != nil {
		return "", err
	}
	if err := evalBaseline(before, suite); err != nil {
		return "", err
	}
	if err := probeAllowed(ctx); err != nil {
		return "", fmt.Errorf("eval baseline echo: %w", err)
	}

	data, err := r.authKube(ctx, "apply eval candidate", readTimeout, strings.NewReader(candidate.Manifest), "-n", a.Namespace, "apply", "-f", "-", "-o", "json")
	if err != nil {
		return "", err
	}
	applied, err := evalAgent(data, "eval candidate apply", a)
	if err != nil {
		return "", err
	}
	if applied.UID != before.UID {
		return "", fmt.Errorf("eval candidate apply: Agent UID changed")
	}
	if applied.Generation != before.Generation+1 {
		return "", fmt.Errorf("eval candidate apply: expected the next Agent generation")
	}
	held, err := r.waitEvalHold(ctx, a, before, applied, suite)
	if err != nil {
		return "", err
	}
	if err := probeAllowed(ctx); err != nil {
		return "", fmt.Errorf("eval retained echo: %w", err)
	}
	// Bracket the retained-route probe with separate live reads. A state
	// change across the probe is not evidence of traffic while Held.
	const afterStage = "eval after retained echo"
	after, err := r.readEvalCandidate(ctx, afterStage, a, before, applied)
	if err != nil {
		return "", err
	}
	if pending := evalHeld(after, suite); pending != "" {
		return "", fmt.Errorf("%s: %s", afterStage, pending)
	}
	if after.Status.CandidateRevisionDigest != held.Status.CandidateRevisionDigest {
		return "", fmt.Errorf("%s: candidate revision changed", afterStage)
	}
	return fmt.Sprintf("eval hold agent=%s/%s uid=%q generation=%d->%d active=%s candidate=%s eval=Passed->Failed GatesPassed=False/EvalFailed phase=Held keyed=200->200 %s\n",
		a.Namespace, a.Agent, before.UID, before.Generation, after.Generation, before.Status.ActiveRevisionDigest, held.Status.CandidateRevisionDigest, a.Expect[1].Echo), nil
}
