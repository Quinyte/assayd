// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const refusalLog = `{"level":"info","ts":"2026-12-14T01:02:03Z","msg":"workload write refused by API server","kind":"Deployment","controller":"agent","controllerGroup":"assayd.dev","controllerKind":"Agent","Agent":{"name":"refused","namespace":"a3-refusal"},"namespace":"a3-refusal","name":"refused","reconcileID":"595f71b0-5656-4ec7-9f0f-577f9ba480d3","revision":"a13579bdf0","verb":"create","reason":"Forbidden","code":403,"error":"deployments.apps \"refused-a13579bdf0\" is forbidden: ValidatingAdmissionPolicy 'a3-workload-refusal' with binding 'a3-workload-refusal-binding' denied request: a3 fixture Deployment refusal"}` + "\n"

var refusalRetryLog = strings.NewReplacer("2026-12-14T01:02:03Z", "2026-12-14T01:03:03Z", "595f71b0-5656-4ec7-9f0f-577f9ba480d3", "157a36b1-b0a0-4e20-9a3c-21bfb3797d00").Replace(refusalLog)

const refusalStatus = `{"phase":"Degraded","observedGeneration":1,"conditions":[{"type":"Ready","status":"False","observedGeneration":1,"reason":"WorkloadRejected","message":"the Deployment create for revision a13579bdf0 was refused by the API server; the operator logs carry the error with its reason and HTTP code","lastTransitionTime":"2026-12-14T01:02:03Z"},{"type":"Degraded","status":"True","observedGeneration":1,"reason":"WorkloadRejected","message":"the Deployment create for revision a13579bdf0 was refused by the API server; the operator logs carry the error with its reason and HTTP code","lastTransitionTime":"2026-12-14T01:02:03Z"}],"futureStatus":{"value":9007199254740992,"list":[1,2],"decimal":1.0000000000000000001}}`

const recoveryStatus = `{"phase":"Ready","observedGeneration":1,"activeRevision":"a13579bdf0","activeRevisionDigest":"a13579bdf01234567890a13579bdf01234567890a13579bdf01234567890abcd","conditions":[{"type":"Ready","status":"True","observedGeneration":1,"reason":"Available","message":"revision a13579bdf0 is serving","lastTransitionTime":"2026-12-14T01:04:03Z"}]}`

const recoveryDeployment = `{"kind":"DeploymentList","apiVersion":"apps/v1","metadata":{"resourceVersion":"204"},"items":[{"metadata":{"name":"refused-a13579bdf0","namespace":"assayd-run-a3-refusal","uid":"deployment-uid","resourceVersion":"201","generation":2,"labels":{"assayd.dev/agent":"refused","assayd.dev/agent-uid":"agent-uid","assayd.dev/agent-namespace":"a3-refusal","assayd.dev/revision":"a13579bdf0"},"annotations":{"assayd.dev/revision-digest":"a13579bdf01234567890a13579bdf01234567890a13579bdf01234567890abcd"}},"status":{"observedGeneration":2,"availableReplicas":1,"conditions":[{"type":"Available","status":"True"}]}}]}`

func refusalAgent(rv, status string) []byte {
	return fmt.Appendf(nil, `{"kind":"Agent","apiVersion":"assayd.dev/v1alpha1","metadata":{"name":"refused","namespace":"a3-refusal","uid":"agent-uid","resourceVersion":%q,"generation":1},"status":%s}`, rv, status)
}

func emptyRefusalDeployments() []byte {
	// The run namespace need not be empty: the fixture's healthy sibling already runs here.
	return []byte(`{"kind":"DeploymentList","apiVersion":"apps/v1","metadata":{"resourceVersion":"198"},"items":[{"metadata":{"name":"healthy-0123456789","namespace":"assayd-run-a3-refusal","uid":"sibling-deployment-uid","labels":{"assayd.dev/agent":"healthy","assayd.dev/agent-uid":"sibling-uid"}}}]}`)
}

func TestPublishedAdmissionRequiresTransitionAndStableWindow(t *testing.T) {
	const secret = "private-attestation-token"
	for _, tc := range []struct {
		name, want     string
		change         func(*WorkloadRefusalSample)
		at             time.Duration
		baselineOnly   bool
		duringRecovery bool
		removeFails    bool
		failRead       bool
		cancelAt       time.Duration
	}{
		{name: "accept reordered status with retry before 90s", at: 4 * time.Second, change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.ReplaceAll(refusalStatus, `"value":9007199254740992,"list":[1,2]`, `"list": [1,2], "value":9007199254740992`))
		}},
		{name: "not enough duration", want: "stable refusal", cancelAt: 59 * time.Second},
		{name: "different opaque resource version", at: 4 * time.Second, want: "refused Agent changed", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("099", refusalStatus)
		}},
		{name: "full unknown status changed", at: 4 * time.Second, want: "refused Agent changed", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, "9007199254740992", "9007199254740993", 1))
		}},
		{name: "full status array order changed", at: 4 * time.Second, want: "refused Agent changed", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `[1,2]`, `[2,1]`, 1))
		}},
		{name: "full status decimal changed", at: 4 * time.Second, want: "refused Agent changed", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, "1.0000000000000000001", "1.0000000000000000002", 1))
		}},
		{name: "new UID", at: 4 * time.Second, want: "Agent identity or generation", change: func(s *WorkloadRefusalSample) {
			s.Agent = []byte(strings.Replace(string(s.Agent), "agent-uid", "another-uid", 1))
		}},
		{name: "changed generation", at: 4 * time.Second, want: "Agent identity or generation", change: func(s *WorkloadRefusalSample) {
			s.Agent = []byte(strings.Replace(string(s.Agent), `"generation":1`, `"generation":2`, 1))
		}},
		{name: "wrong ready condition", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `"status":"False"`, `"status":"Unknown"`, 1))
		}},
		{name: "wrong degraded reason", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `"type":"Degraded","status":"True","observedGeneration":1,"reason":"WorkloadRejected"`, `"type":"Degraded","status":"True","observedGeneration":1,"reason":"ImagePullFailed"`, 1))
		}},
		{name: "Degraded condition is false", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `"type":"Degraded","status":"True"`, `"type":"Degraded","status":"False"`, 1))
		}},
		{name: "status reports a different revision", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.ReplaceAll(refusalStatus, "a13579bdf0", "b13579bdf0"))
		}},
		{name: "wrong phase", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `"phase":"Degraded"`, `"phase":"Pending"`, 1))
		}},
		{name: "stale top-level status", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `"observedGeneration":1`, `"observedGeneration":0`, 1))
		}},
		{name: "stale condition", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", strings.Replace(refusalStatus, `"type":"Degraded","status":"True","observedGeneration":1`, `"type":"Degraded","status":"True","observedGeneration":0`, 1))
		}},
		{name: "workload already exists at baseline", want: "Deployment exists during refusal", baselineOnly: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(recoveryDeployment)
		}},
		{name: "workload already exists", at: 4 * time.Second, want: "Deployment exists during refusal", change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(recoveryDeployment)
		}},
		{name: "wrong policy", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), "'a3-workload-refusal'", "'foreign-policy'"))
		}},
		{name: "wrong binding", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), "'a3-workload-refusal-binding'", "'foreign-binding'"))
		}},
		{name: "wrong denial message", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), "a3 fixture Deployment refusal", secret))
		}},
		{name: "wrong reason code", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), `"code":403`, `"code":422`))
		}},
		{name: "wrong log reason", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), `"reason":"Forbidden"`, `"reason":"Invalid"`))
		}},
		{name: "not a create", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), `"verb":"create"`, `"verb":"update"`))
		}},
		{name: "refused workload is not a Deployment", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), `"kind":"Deployment"`, `"kind":"ServiceAccount"`))
		}},
		{name: "wrong Agent log", want: "refusal baseline", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.ReplaceAll(string(s.OperatorLog), `"namespace":"a3-refusal"`, `"namespace":"another"`))
		}},
		{name: "truncated log record", want: "refusal log", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(strings.TrimSuffix(refusalLog, "\n"))
		}},
		{name: "oversized log transcript", want: "refusal log", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalLog + strings.Repeat(secret+"\n", 16000))
		}},
		{name: "first denial disappears", at: 64 * time.Second, want: "first named refusal disappeared", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalRetryLog)
		}},
		{name: "second denial already visible at baseline", want: "stable refusal", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalLog + refusalRetryLog)
		}},
		{name: "same log seen twice", at: 64 * time.Second, want: "stable refusal", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalLog + refusalLog)
		}},
		{name: "same reconcile ID", at: 64 * time.Second, want: "refusal log", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalLog + strings.ReplaceAll(refusalRetryLog, "157a36b1-b0a0-4e20-9a3c-21bfb3797d00", "595f71b0-5656-4ec7-9f0f-577f9ba480d3"))
		}},
		{name: "only fast status-watch retry", at: 64 * time.Second, want: "stable refusal", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalLog + strings.ReplaceAll(refusalRetryLog, "2026-12-14T01:03:03Z", "2026-12-14T01:02:04Z"))
		}},
		{name: "retry denied by different policy", at: 64 * time.Second, want: "stable refusal", change: func(s *WorkloadRefusalSample) {
			s.OperatorLog = []byte(refusalLog + strings.ReplaceAll(refusalRetryLog, "'a3-workload-refusal'", "'foreign-policy'"))
		}},
		{name: "minute retry for a different revision", at: 64 * time.Second, want: "stable refusal", change: func(s *WorkloadRefusalSample) {
			// Change both the structured revision and the Deployment name in the error.
			s.OperatorLog = []byte(refusalLog + strings.ReplaceAll(refusalRetryLog, "a13579bdf0", "b13579bdf0"))
		}},
		{name: "invalid Deployment list", at: 4 * time.Second, want: "invalid Deployment list", change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(`{"kind":"DeploymentList","apiVersion":"apps/v1","items":null}`)
		}},
		{name: "private read failure", at: 4 * time.Second, want: "read refusal evidence", failRead: true},
		{name: "private cleanup failure", want: "remove refusal policy and binding", removeFails: true},
		{name: "Agent replaced on recovery", want: "Agent identity or generation", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Agent = []byte(strings.Replace(string(s.Agent), "agent-uid", "another-uid", 1))
		}},
		{name: "still refused after deletion", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", refusalStatus)
		}},
		{name: "Ready without a workload", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = emptyRefusalDeployments()
		}},
		{name: "Ready but workload is not Available", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(strings.ReplaceAll(recoveryDeployment, `"type":"Available","status":"True"`, `"type":"Available","status":"False"`))
		}},
		{name: "Available from stale Deployment generation", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(strings.ReplaceAll(recoveryDeployment, `"observedGeneration":2`, `"observedGeneration":1`))
		}},
		{name: "Available without replicas", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(strings.ReplaceAll(recoveryDeployment, `"availableReplicas":1`, `"availableReplicas":0`))
		}},
		{name: "Available with wrong provenance", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(strings.ReplaceAll(recoveryDeployment, `"assayd.dev/agent-uid":"agent-uid"`, `"assayd.dev/agent-uid":"foreign-uid"`))
		}},
		{name: "Available Deployment has a different digest", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(strings.ReplaceAll(recoveryDeployment, "90abcd", "90ffff"))
		}},
		{name: "Available Deployment is terminating", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Deployments = []byte(strings.ReplaceAll(recoveryDeployment, `"generation":2`, `"generation":2,"deletionTimestamp":"2026-12-14T01:04:04Z"`))
		}},
		{name: "Ready Agent names a different active revision", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			// Keep the active digest and the original Available Deployment unchanged.
			s.Agent = refusalAgent("200", strings.Replace(recoveryStatus, `"activeRevision":"a13579bdf0"`, `"activeRevision":"b13579bdf0"`, 1))
		}},
		{name: "Ready but not current", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("200", strings.Replace(recoveryStatus, `"observedGeneration":1`, `"observedGeneration":0`, 1))
		}},
		{name: "Ready condition with unchanged resourceVersion", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("100", recoveryStatus)
		}},
		{name: "Ready but still WorkloadRejected", want: "refusal recovery", duringRecovery: true, change: func(s *WorkloadRefusalSample) {
			s.Agent = refusalAgent("200", strings.Replace(recoveryStatus, `}]}`, `},{"type":"Degraded","status":"True","observedGeneration":1,"reason":"WorkloadRejected"}]}`, 1))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				if tc.cancelAt > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.cancelAt)
					defer cancel()
				}
				start := time.Now()
				var removed bool
				recoveryReads := 0
				read := func(_ context.Context) (WorkloadRefusalSample, error) {
					s := WorkloadRefusalSample{Agent: refusalAgent("100", refusalStatus), Deployments: emptyRefusalDeployments(), OperatorLog: []byte(refusalLog)}
					if time.Since(start) >= 64*time.Second || tc.cancelAt > 0 && time.Since(start) >= 4*time.Second {
						s.OperatorLog = []byte(refusalLog + refusalRetryLog)
					}
					elapsed := time.Since(start)
					if !tc.duringRecovery && elapsed >= tc.at && (!tc.baselineOnly || elapsed == 0) {
						if tc.failRead {
							return WorkloadRefusalSample{}, errors.New(secret)
						}
						if tc.change != nil {
							tc.change(&s)
						}
					}
					return s, nil
				}
				remove := func(_ context.Context) error {
					if time.Since(start) < 60*time.Second || removed {
						t.Fatal("removed policy before the stable window or removed it twice")
					}
					removed = true
					if tc.removeFails {
						return errors.New(secret)
					}
					return nil
				}
				recover := func(_ context.Context) (WorkloadRefusalSample, error) {
					if !removed || tc.removeFails {
						t.Fatal("recovery sampled without successful policy removal")
					}
					recoveryReads++
					if tc.want == "" && recoveryReads == 1 {
						return WorkloadRefusalSample{Agent: refusalAgent("100", refusalStatus), Deployments: emptyRefusalDeployments()}, nil
					}
					s := WorkloadRefusalSample{Agent: refusalAgent("200", recoveryStatus), Deployments: []byte(recoveryDeployment)}
					if tc.duringRecovery {
						tc.change(&s)
					}
					return s, nil
				}
				evidence, err := WitnessWorkloadRefusal(ctx, "agent-uid", 1, read, remove, recover)
				if tc.want == "" {
					if err != nil || !removed || evidence.StableFor != 64*time.Second || recoveryReads != 2 {
						t.Fatalf("refusal and recovery: got %+v, removed=%t, err=%v", evidence, removed, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), secret) || evidence != (WorkloadRefusalEvidence{}) || removed != (tc.duringRecovery || tc.removeFails) {
					t.Fatalf("wanted redacted %q and no evidence: got %+v, removed=%t, err=%v", tc.want, evidence, removed, err)
				}
			})
		})
	}
}

func TestPublishedAdmissionStageDeadlines(t *testing.T) {
	for _, tc := range []struct {
		stage string
		end   time.Duration
		want  string
	}{
		{"baseline", 45 * time.Second, "refusal baseline"},
		{"retry", 90 * time.Second, "stable refusal"},
		{"slow read", 9 * time.Second, "read refusal evidence"},
		{"slow boundary read", 90 * time.Second, "read refusal evidence"},
		{"remove", 94 * time.Second, "remove refusal policy and binding"},
		{"recovery", 304 * time.Second, "refusal recovery"},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				read := func(ctx context.Context) (WorkloadRefusalSample, error) {
					s := WorkloadRefusalSample{refusalAgent("100", refusalStatus), emptyRefusalDeployments(), []byte(refusalLog)}
					elapsed := time.Since(start)
					switch {
					case tc.stage == "baseline":
						s.Agent = refusalAgent("99", `{}`)
					case tc.stage == "slow read" && elapsed >= 4*time.Second,
						tc.stage == "slow boundary read" && elapsed >= 88*time.Second:
						<-ctx.Done()
						// Even complete evidence returned too late is not a witness.
						s.OperatorLog = []byte(refusalLog + refusalRetryLog)
					case tc.stage != "retry" && tc.stage != "slow boundary read" && elapsed >= 64*time.Second:
						s.OperatorLog = []byte(refusalLog + refusalRetryLog)
					}
					return s, nil
				}
				remove := func(ctx context.Context) error {
					if tc.stage == "remove" {
						<-ctx.Done()
					}
					return nil
				}
				recover := func(_ context.Context) (WorkloadRefusalSample, error) {
					if tc.stage != "recovery" {
						t.Fatal("reached recovery after a failed earlier stage")
					}
					return WorkloadRefusalSample{Agent: refusalAgent("100", refusalStatus), Deployments: emptyRefusalDeployments()}, nil
				}
				evidence, err := WitnessWorkloadRefusal(t.Context(), "agent-uid", 1, read, remove, recover)
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tc.want) || evidence != (WorkloadRefusalEvidence{}) || time.Since(start) != tc.end {
					t.Fatalf("expected %q at %v: elapsed=%v evidence=%+v err=%v", tc.want, tc.end, time.Since(start), evidence, err)
				}
			})
		})
	}
}

// A deadline can elapse just before its cancellation signal is delivered.
type pendingRefusalDeadline struct {
	context.Context
	at time.Time
}

func (p pendingRefusalDeadline) Deadline() (time.Time, bool) { return p.at, true }

func TestPublishedAdmissionPollStopsAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := pendingRefusalDeadline{t.Context(), time.Now().Add(2 * time.Second)}
		if err := (refusalClock{now: time.Now, wait: waitRefusalPoll}).pause(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("poll at the deadline must stop before cancellation delivery: %v", err)
		}
	})
}

// Move the observer's clock without advancing synctest's context timers. A
// callback can therefore finish past its Deadline while Err is still nil.
type lateRefusalClock struct {
	at              time.Time
	checksUntilJump int
	jumpTo          time.Time
}

func (c *lateRefusalClock) now() time.Time {
	if c.checksUntilJump > 0 {
		c.checksUntilJump--
		if c.checksUntilJump == 0 {
			c.at = c.jumpTo
		}
	}
	return c.at
}

func (c *lateRefusalClock) wait(_ context.Context, d time.Duration) { c.at = c.at.Add(d) }

func TestPublishedAdmissionRejectsLateValidCallbacks(t *testing.T) {
	const sec = time.Second
	for _, tc := range []struct {
		name, stage                 string
		start, cutoff, late, parent time.Duration
	}{
		{"baseline read exact", "baseline", 0, 5 * sec, 5 * sec, 0},
		{"baseline read late", "baseline", 0, 5 * sec, 6 * sec, 0},
		{"baseline stage exact", "baseline", 44 * sec, 45 * sec, 45 * sec, 0},
		{"stable read late", "stable", 62 * sec, 67 * sec, 68 * sec, 0},
		{"stable stage exact", "stable", 88 * sec, 90 * sec, 90 * sec, 0},
		{"reviewer parent deadline", "stable", 62 * sec, 63 * sec, 64 * sec, 63 * sec},
		{"removal exact", "remove", 64 * sec, 94 * sec, 94 * sec, 0},
		{"removal late", "remove", 64 * sec, 94 * sec, 95 * sec, 0},
		{"removal with parent deadline", "remove", 64 * sec, 65 * sec, 66 * sec, 65 * sec},
		{"recovery read late", "recovery", 64 * sec, 69 * sec, 70 * sec, 0},
		{"recovery stage exact", "recovery", 302 * sec, 304 * sec, 304 * sec, 0},
		{"recovery with parent deadline", "recovery", 64 * sec, 65 * sec, 66 * sec, 65 * sec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				fake := lateRefusalClock{at: start}
				clock := refusalClock{now: fake.now, wait: fake.wait}
				ctx := t.Context()
				if tc.parent > 0 {
					ctx = pendingRefusalDeadline{ctx, start.Add(tc.parent)}
				}
				var hit, removed bool
				late := func(ctx context.Context) {
					t.Helper()
					if hit || fake.at.Sub(start) != tc.start {
						t.Fatalf("wrong callback start: %v", fake.at.Sub(start))
					}
					if d, ok := ctx.Deadline(); !ok || !d.Equal(start.Add(tc.cutoff)) {
						t.Fatalf("callback deadline = %v, want %v", d.Sub(start), tc.cutoff)
					}
					hit = true
					fake.at = start.Add(tc.late)
					if ctx.Err() != nil {
						t.Fatalf("cancellation already delivered: %v", ctx.Err())
					}
				}
				read := func(ctx context.Context) (WorkloadRefusalSample, error) {
					s := WorkloadRefusalSample{refusalAgent("100", refusalStatus), emptyRefusalDeployments(), []byte(refusalLog)}
					elapsed := fake.at.Sub(start)
					if tc.stage == "baseline" {
						if elapsed == tc.start {
							late(ctx) // This is a valid baseline, except for the time of delivery.
						} else {
							s.Agent = refusalAgent("99", `{}`)
						}
					} else if tc.stage == "stable" {
						if elapsed == tc.start {
							late(ctx)
							s.OperatorLog = []byte(refusalLog + refusalRetryLog)
						}
					} else if elapsed >= 64*sec {
						s.OperatorLog = []byte(refusalLog + refusalRetryLog)
					}
					return s, nil
				}
				lift := func(ctx context.Context) error {
					if tc.stage == "baseline" || tc.stage == "stable" {
						t.Fatal("attempted policy removal after late refusal evidence")
					}
					removed = true
					if tc.stage == "remove" {
						late(ctx)
					}
					return nil
				}
				recover := func(ctx context.Context) (WorkloadRefusalSample, error) {
					if tc.stage != "recovery" || !removed {
						t.Fatal("attempted recovery without timely policy removal")
					}
					if fake.at.Sub(start) < tc.start {
						return WorkloadRefusalSample{Agent: refusalAgent("100", refusalStatus), Deployments: emptyRefusalDeployments()}, nil
					}
					late(ctx)
					return WorkloadRefusalSample{Agent: refusalAgent("200", recoveryStatus), Deployments: []byte(recoveryDeployment)}, nil
				}
				evidence, err := clock.witness(ctx, "agent-uid", 1, read, lift, recover)
				if !hit || !errors.Is(err, context.DeadlineExceeded) || evidence != (WorkloadRefusalEvidence{}) || fake.at.Sub(start) != tc.late {
					t.Fatalf("late %s callback = evidence %+v, error %v, elapsed %v, reached=%t", tc.stage, evidence, err, fake.at.Sub(start), hit)
				}
			})
		})
	}
}

func TestPublishedAdmissionChecksDeadlineAtAcceptance(t *testing.T) {
	const sec = time.Second
	for _, tc := range []struct {
		name, arm, want string
		checks          int
		at, parent      time.Duration
	}{
		// The callback and the first completion check are timely; parsing or
		// deciding whether to accept that result consumes the remaining budget.
		{"parsed sample", "baseline", "read refusal evidence", 2, 5 * sec, 0},
		{"baseline decision", "baseline", "wait for refusal baseline", 3, 45 * sec, 0},
		{"stable decision", "stable", "wait for stable refusal", 3, 65 * sec, 65 * sec},
		{"before removal", "stable", "remove refusal policy and binding", 4, 65 * sec, 65 * sec},
		{"before recovery", "remove", "read refusal recovery evidence", 2, 65 * sec, 65 * sec},
		{"recovery decision", "recovery", "wait for refusal recovery", 3, 304 * sec, 0},
		{"returning evidence", "recovery", "finish refusal recovery", 4, 65 * sec, 65 * sec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				fake := lateRefusalClock{at: start, jumpTo: start.Add(tc.at)}
				clock := refusalClock{now: fake.now, wait: fake.wait}
				ctx := t.Context()
				if tc.parent > 0 {
					ctx = pendingRefusalDeadline{ctx, start.Add(tc.parent)}
				}
				armed := false
				arm := func() {
					if armed {
						t.Fatal("evidence crossed an expired boundary")
					}
					armed = true
					fake.checksUntilJump = tc.checks
				}
				read := func(context.Context) (WorkloadRefusalSample, error) {
					s := WorkloadRefusalSample{refusalAgent("100", refusalStatus), emptyRefusalDeployments(), []byte(refusalLog)}
					if fake.at.Sub(start) >= 64*sec {
						s.OperatorLog = []byte(refusalLog + refusalRetryLog)
						if tc.arm == "stable" {
							arm()
						}
					} else if tc.arm == "baseline" {
						arm()
					}
					return s, nil
				}
				lift := func(context.Context) error {
					switch tc.arm {
					case "remove":
						arm()
					case "recovery":
					default:
						t.Fatal("attempted policy removal after expired refusal or removal boundary")
					}
					return nil
				}
				recover := func(context.Context) (WorkloadRefusalSample, error) {
					if tc.arm != "recovery" {
						t.Fatal("unexpected recovery before a timely refusal and removal")
					}
					arm()
					return WorkloadRefusalSample{Agent: refusalAgent("200", recoveryStatus), Deployments: []byte(recoveryDeployment)}, nil
				}
				evidence, err := clock.witness(ctx, "agent-uid", 1, read, lift, recover)
				if !armed || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tc.want) || ctx.Err() != nil || evidence != (WorkloadRefusalEvidence{}) || fake.at.Sub(start) != tc.at {
					t.Fatalf("want expired %s: got evidence %+v, error %v, parent error %v, elapsed %v", tc.want, evidence, err, ctx.Err(), fake.at.Sub(start))
				}
			})
		})
	}
}

func TestPublishedAdmissionDoesNotStartReadOrWaitAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Second)
		ctx := pendingRefusalDeadline{t.Context(), deadline}
		clock := refusalClock{
			now:  func() time.Time { return deadline },
			wait: func(context.Context, time.Duration) { t.Fatal("poll started at the deadline") },
		}
		if err := clock.pause(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("pause at its deadline: %v", err)
		}
		read := func(context.Context) (WorkloadRefusalSample, error) {
			t.Fatal("read started at the deadline")
			return WorkloadRefusalSample{}, nil
		}
		evidence, err := clock.witness(ctx, "agent-uid", 1, read, nil, nil)
		if !errors.Is(err, context.DeadlineExceeded) || evidence != (WorkloadRefusalEvidence{}) || ctx.Err() != nil {
			t.Fatalf("expired parent before read: evidence %+v, error %v, parent error %v", evidence, err, ctx.Err())
		}
	})
}

func TestPublishedAdmissionLateReadErrorStaysRedacted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const private = "private-attestation-token"
		start := time.Now()
		fake := lateRefusalClock{at: start}
		clock := refusalClock{now: fake.now, wait: fake.wait}
		read := func(ctx context.Context) (WorkloadRefusalSample, error) {
			fake.at = start.Add(6 * time.Second)
			if ctx.Err() != nil {
				t.Fatalf("cancellation already delivered: %v", ctx.Err())
			}
			return WorkloadRefusalSample{refusalAgent("100", refusalStatus), emptyRefusalDeployments(), []byte(refusalLog)}, errors.New(private)
		}
		evidence, err := clock.witness(t.Context(), "agent-uid", 1, read, nil, nil)
		if !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), private) || evidence != (WorkloadRefusalEvidence{}) {
			t.Fatalf("late read failure: evidence %+v, error %v", evidence, err)
		}
	})
}
