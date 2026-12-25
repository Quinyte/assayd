// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

const (
	RefusalAgentNamespace = "a3-refusal"
	RefusalAgentName      = "refused"
	RefusalRunNamespace   = "assayd-run-a3-refusal"
	RefusalPolicyName     = "a3-workload-refusal"
	RefusalBindingName    = "a3-workload-refusal-binding"
	RefusalPolicyMessage  = "a3 fixture Deployment refusal"

	refusalReason = "WorkloadRejected"
	refusalPoll   = 2 * time.Second
	refusalStable = 60 * time.Second
	refusalWindow = 90 * time.Second
	refusalRead   = 5 * time.Second
	refusalLogMax = 256 << 10
)

var refusalRevision = regexp.MustCompile(`^[0-9a-f]{10}$`)
var refusalDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

// WorkloadRefusalSample contains the raw Agent GET and complete, unfiltered
// apps/v1 DeploymentList in the fixture's run namespace. During refusal only,
// OperatorLog contains bounded, overlapping current-container log reads from
// the verified operator, covering the named Agent since before its creation.
// None of these inputs or their transport diagnostics are reported.
type WorkloadRefusalSample struct{ Agent, Deployments, OperatorLog []byte }

type WorkloadRefusalEvidence struct{ StableFor time.Duration }

// WitnessWorkloadRefusal checks the transition after the owned runner has
// proved the named server-side dry-run denial and its nonmatching control, and
// created the refused Agent. Reads must honor the supplied deadlines, report
// any partial read as a failure, and not change the Agent or operator. Lift
// must remove both owned admission objects and prove their absence; it is
// called only after the refusal witness, never as failure cleanup. Cluster
// custody and operator continuity are the caller's responsibility. Results at
// or after the effective deadline are rejected even if cancellation has not
// arrived; callbacks are still responsible for stopping their own I/O.
func WitnessWorkloadRefusal(ctx context.Context, uid types.UID, generation int64,
	readRefused func(context.Context) (WorkloadRefusalSample, error), lift func(context.Context) error,
	readRecovery func(context.Context) (WorkloadRefusalSample, error),
) (WorkloadRefusalEvidence, error) {
	return (refusalClock{now: time.Now, wait: waitRefusalPoll}).witness(ctx, uid, generation, readRefused, lift, readRecovery)
}

type refusalClock struct {
	now  func() time.Time
	wait func(context.Context, time.Duration)
}

func (clock refusalClock) witness(ctx context.Context, uid types.UID, generation int64,
	readRefused func(context.Context) (WorkloadRefusalSample, error), lift func(context.Context) error,
	readRecovery func(context.Context) (WorkloadRefusalSample, error),
) (WorkloadRefusalEvidence, error) {
	base, err := clock.waitRefusalBaseline(ctx, uid, generation, readRefused)
	if err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	stable, err := clock.watchStableRefusal(ctx, uid, generation, base, readRefused)
	if err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	removeCtx, cancel := context.WithDeadline(ctx, clock.now().Add(30*time.Second))
	defer cancel()
	if err := clock.check(removeCtx); err != nil {
		return WorkloadRefusalEvidence{}, fmt.Errorf("remove refusal policy and binding: %w", err)
	}
	liftErr := lift(removeCtx)
	if err := clock.check(removeCtx); err != nil {
		return WorkloadRefusalEvidence{}, fmt.Errorf("remove refusal policy and binding: %w", err)
	}
	if liftErr != nil {
		return WorkloadRefusalEvidence{}, fmt.Errorf("remove refusal policy and binding failed")
	}
	if err := clock.waitRefusalRecovery(ctx, uid, generation, base.agent.rv, base.first.revision, readRecovery); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	if err := clock.check(ctx); err != nil {
		return WorkloadRefusalEvidence{}, fmt.Errorf("finish refusal recovery: %w", err)
	}
	return WorkloadRefusalEvidence{StableFor: stable}, nil
}

type refusalAgentSnapshot struct {
	rv     string
	full   jsontext.Value
	status assaydv1alpha1.AgentStatus
}

func (clock refusalClock) readRefusalSample(ctx context.Context, uid types.UID, generation int64,
	read func(context.Context) (WorkloadRefusalSample, error), stage string,
) (agent refusalAgentSnapshot, deployments []appsv1.Deployment, logs []byte, err error) {
	ctx, cancel := context.WithDeadline(ctx, clock.now().Add(refusalRead))
	defer cancel()
	if err := clock.check(ctx); err != nil {
		return agent, nil, nil, fmt.Errorf("%s: %w", stage, err)
	}
	s, readErr := read(ctx)
	if err := clock.check(ctx); err != nil {
		return agent, nil, nil, fmt.Errorf("%s: %w", stage, err)
	}
	if readErr != nil {
		return agent, nil, nil, fmt.Errorf("%s failed", stage)
	}
	var wire struct {
		metav1.TypeMeta `json:",inline"`
		Metadata        metav1.ObjectMeta `json:"metadata"`
		Status          jsontext.Value    `json:"status"`
	}
	if err := json.Unmarshal(s.Agent, &wire); err != nil {
		return agent, nil, nil, fmt.Errorf("invalid Agent response")
	}
	m := wire.Metadata
	if wire.Kind != "Agent" || wire.APIVersion != "assayd.dev/v1alpha1" || m.Namespace != RefusalAgentNamespace ||
		m.Name != RefusalAgentName || uid == "" || m.UID != uid || generation <= 0 || m.Generation != generation ||
		m.ResourceVersion == "" || m.DeletionTimestamp != nil {
		return agent, nil, nil, fmt.Errorf("unexpected Agent identity or generation")
	}
	agent.rv, agent.full = m.ResourceVersion, wire.Status
	if len(agent.full) != 0 {
		// Keep unrecognized fields and array order, and do not round large integers.
		if agent.full.Kind() != '{' || agent.full.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)) != nil ||
			json.Unmarshal(agent.full, &agent.status) != nil {
			return agent, nil, nil, fmt.Errorf("invalid Agent status")
		}
	}
	var list appsv1.DeploymentList
	if err := json.Unmarshal(s.Deployments, &list); err != nil || list.Kind != "DeploymentList" ||
		list.APIVersion != "apps/v1" || list.Items == nil || list.Continue != "" {
		return agent, nil, nil, fmt.Errorf("invalid Deployment list")
	}
	for _, d := range list.Items {
		if d.Namespace != RefusalRunNamespace || d.Name == "" || d.UID == "" {
			return agent, nil, nil, fmt.Errorf("invalid Deployment list entry")
		}
		if d.Labels["assayd.dev/agent-uid"] == string(uid) || d.Labels["assayd.dev/agent"] == RefusalAgentName ||
			strings.HasPrefix(d.Name, RefusalAgentName+"-") {
			deployments = append(deployments, d)
		}
	}
	if err := clock.check(ctx); err != nil {
		return agent, nil, nil, fmt.Errorf("%s: %w", stage, err)
	}
	return agent, deployments, s.OperatorLog, nil
}

// This message is Kubernetes v1.33.7's validating dispatcher followed by
// apierrors.NewForbidden. An omitted validation reason would be Invalid, not
// Forbidden, and would not exercise the operator's one-minute retry branch.
func namedDeploymentRefusal(name string) string {
	return fmt.Sprintf("deployments.apps %q is forbidden: %s", name, namedRefusalCause())
}

func namedRefusalCause() string {
	return fmt.Sprintf("ValidatingAdmissionPolicy '%s' with binding '%s' denied request: %s",
		RefusalPolicyName, RefusalBindingName, RefusalPolicyMessage)
}

type refusalEvent struct {
	id       string
	revision string
	at       time.Time
}

func namedRefusalEvents(data []byte) ([]refusalEvent, error) {
	if len(data) > refusalLogMax || len(data) > 0 && data[len(data)-1] != '\n' {
		return nil, fmt.Errorf("refusal log exceeds the limit or is incomplete")
	}
	var events []refusalEvent
	seen := make(map[string]refusalEvent)
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var log struct {
			Message   string    `json:"msg"`
			Workload  string    `json:"kind"`
			Group     string    `json:"controllerGroup"`
			Kind      string    `json:"controllerKind"`
			Namespace string    `json:"namespace"`
			Name      string    `json:"name"`
			ID        string    `json:"reconcileID"`
			Revision  string    `json:"revision"`
			Verb      string    `json:"verb"`
			Reason    string    `json:"reason"`
			Code      int       `json:"code"`
			Error     string    `json:"error"`
			Time      time.Time `json:"ts"`
		}
		if json.Unmarshal(line, &log) != nil || log.Message != "workload write refused by API server" || log.Workload != "Deployment" ||
			log.Group != "assayd.dev" || log.Kind != "Agent" || log.Namespace != RefusalAgentNamespace || log.Name != RefusalAgentName ||
			log.Verb != "create" || log.Reason != "Forbidden" || log.Code != 403 || log.ID == "" || log.Time.IsZero() ||
			!refusalRevision.MatchString(log.Revision) || log.Error != namedDeploymentRefusal(RefusalAgentName+"-"+log.Revision) {
			continue
		}
		event := refusalEvent{log.ID, log.Revision, log.Time}
		if previous, ok := seen[log.ID]; ok {
			if previous != event {
				return nil, fmt.Errorf("conflicting refusal log entries for a reconcile")
			}
			continue
		}
		seen[log.ID] = event
		events = append(events, event)
	}
	return events, nil
}

func refusalCondition(status assaydv1alpha1.AgentStatus, generation int64, typ string, state metav1.ConditionStatus, reason, message string) bool {
	i := slices.IndexFunc(status.Conditions, func(c metav1.Condition) bool { return c.Type == typ })
	if i < 0 {
		return false
	}
	c := status.Conditions[i]
	return c.ObservedGeneration == generation && c.Status == state && c.Reason == reason && (message == "" || c.Message == message)
}

type refusalBaseline struct {
	agent refusalAgentSnapshot
	first refusalEvent
	seen  []refusalEvent
}

func (clock refusalClock) waitRefusalBaseline(ctx context.Context, uid types.UID, gen int64, read func(context.Context) (WorkloadRefusalSample, error)) (refusalBaseline, error) {
	ctx, cancel := context.WithDeadline(ctx, clock.now().Add(45*time.Second))
	defer cancel()
	for {
		a, deployments, log, err := clock.readRefusalSample(ctx, uid, gen, read, "read refusal evidence")
		if err != nil {
			return refusalBaseline{}, err
		}
		if len(deployments) != 0 {
			return refusalBaseline{}, fmt.Errorf("fixture Deployment exists during refusal")
		}
		events, err := namedRefusalEvents(log)
		if err != nil {
			return refusalBaseline{}, err
		}
		if a.status.ObservedGeneration == gen && a.status.Phase == assaydv1alpha1.PhaseDegraded {
			for _, first := range events {
				message := fmt.Sprintf("the Deployment create for revision %s was refused by the API server; the operator logs carry the error with its reason and HTTP code", first.revision)
				if refusalCondition(a.status, gen, "Ready", metav1.ConditionFalse, refusalReason, message) &&
					refusalCondition(a.status, gen, "Degraded", metav1.ConditionTrue, refusalReason, message) {
					if err := clock.check(ctx); err != nil {
						return refusalBaseline{}, fmt.Errorf("wait for refusal baseline: %w", err)
					}
					return refusalBaseline{a, first, events}, nil
				}
			}
		}
		if err := clock.pause(ctx); err != nil {
			return refusalBaseline{}, fmt.Errorf("wait for refusal baseline: %w", err)
		}
	}
}

func (clock refusalClock) watchStableRefusal(ctx context.Context, uid types.UID, gen int64, base refusalBaseline,
	read func(context.Context) (WorkloadRefusalSample, error),
) (time.Duration, error) {
	// Start after baseline reads; measure to the start of the last poll, so
	// slow replies themselves cannot extend the claimed observation window.
	baseline := clock.now()
	ctx, cancel := context.WithDeadline(ctx, baseline.Add(refusalWindow))
	defer cancel()
	for {
		if err := clock.pause(ctx); err != nil {
			return 0, fmt.Errorf("wait for stable refusal and a named retry: %w", err)
		}
		elapsed := clock.now().Sub(baseline)
		a, deployments, log, err := clock.readRefusalSample(ctx, uid, gen, read, "read refusal evidence")
		if err != nil {
			return 0, err
		}
		if len(deployments) != 0 {
			return 0, fmt.Errorf("fixture Deployment exists during refusal")
		}
		if a.rv != base.agent.rv || !bytes.Equal(a.full, base.agent.full) {
			return 0, fmt.Errorf("refused Agent changed during observation")
		}
		events, err := namedRefusalEvents(log)
		if err != nil {
			return 0, err
		}
		if !slices.Contains(events, base.first) {
			return 0, fmt.Errorf("first named refusal disappeared from the operator log")
		}
		// A watch of the initial status write can trigger an immediate second
		// reconcile. Do not confuse it with the minute-scale retry.
		retried := slices.ContainsFunc(events, func(e refusalEvent) bool {
			return e.revision == base.first.revision && e.at.Sub(base.first.at) >= refusalStable &&
				!slices.ContainsFunc(base.seen, func(before refusalEvent) bool { return before.id == e.id })
		})
		if elapsed >= refusalStable && retried {
			if err := clock.check(ctx); err != nil {
				return 0, fmt.Errorf("wait for stable refusal and a named retry: %w", err)
			}
			return elapsed, nil
		}
	}
}

func (clock refusalClock) waitRefusalRecovery(ctx context.Context, uid types.UID, gen int64, refusedRV, revision string,
	read func(context.Context) (WorkloadRefusalSample, error),
) error {
	ctx, cancel := context.WithDeadline(ctx, clock.now().Add(4*time.Minute))
	defer cancel()
	for {
		a, deployments, _, err := clock.readRefusalSample(ctx, uid, gen, read, "read refusal recovery evidence")
		if err != nil {
			return err
		}
		if a.rv != refusedRV && a.status.Phase == assaydv1alpha1.PhaseReady && a.status.ObservedGeneration == gen &&
			refusalCondition(a.status, gen, "Ready", metav1.ConditionTrue, "Available", "") &&
			!slices.ContainsFunc(a.status.Conditions, func(c metav1.Condition) bool { return c.Reason == refusalReason }) &&
			a.status.ActiveRevision == revision && availableRefusalDeployment(deployments, uid, revision, a.status.ActiveRevisionDigest) {
			if err := clock.check(ctx); err != nil {
				return fmt.Errorf("wait for refusal recovery: %w", err)
			}
			return nil
		}
		if err := clock.pause(ctx); err != nil {
			return fmt.Errorf("wait for refusal recovery: %w", err)
		}
	}
}

func availableRefusalDeployment(deployments []appsv1.Deployment, uid types.UID, revision, digest string) bool {
	return len(deployments) == 1 && availableFixtureDeployment(deployments[0], RefusalAgentName, uid, revision, digest)
}

func availableFixtureDeployment(d appsv1.Deployment, name string, uid types.UID, revision, digest string) bool {
	return refusalDigest.MatchString(digest) && strings.HasPrefix(digest, revision) &&
		d.Name == name+"-"+revision && d.Labels["assayd.dev/agent"] == name &&
		d.Labels["assayd.dev/agent-uid"] == string(uid) && d.Labels["assayd.dev/agent-namespace"] == RefusalAgentNamespace &&
		d.Labels["assayd.dev/revision"] == revision && d.Annotations["assayd.dev/revision-digest"] == digest &&
		d.DeletionTimestamp == nil && d.Generation > 0 && d.Status.ObservedGeneration == d.Generation && d.Status.AvailableReplicas > 0 &&
		slices.ContainsFunc(d.Status.Conditions, func(c appsv1.DeploymentCondition) bool {
			return c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue
		})
}

func waitRefusalPoll(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (clock refusalClock) pause(ctx context.Context) error {
	if err := clock.check(ctx); err != nil {
		return err
	}
	clock.wait(ctx, refusalPoll)
	return clock.check(ctx)
}

// Deadline is the effective deadline inherited from the parent or set for
// this step. Cancellation can be delivered later than that instant.
func (clock refusalClock) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !clock.now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}
