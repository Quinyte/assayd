// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

const (
	healthySibling    = "healthy"
	refusalAgents     = "/apis/assayd.dev/v1alpha1/namespaces/" + RefusalAgentNamespace + "/agents"
	refusalDeploys    = "/apis/apps/v1/namespaces/" + RefusalRunNamespace + "/deployments"
	refusalOperator   = "assayd-agent-operator"
	operatorDeployGet = "/apis/apps/v1/namespaces/" + operatorNS + "/deployments/" + refusalOperator
	operatorPodPath   = nsAPI + operatorNS + "/pods/"
)

var kindOperatorContainerID = regexp.MustCompile(`^containerd://[0-9a-f]{64}$`)

// OperatorContainerIdentity is private evidence from the same Pod read that
// release-operator used to verify the Ready operator's image ID.
type OperatorContainerIdentity struct {
	ID           string `json:"id"`
	StartedAt    string `json:"started_at"`
	RestartCount int32  `json:"restart_count"`
}

func (id OperatorContainerIdentity) Valid() bool {
	started, err := time.Parse(time.RFC3339, id.StartedAt)
	return kindOperatorContainerID.MatchString(id.ID) && id.RestartCount >= 0 && err == nil && !started.IsZero()
}

func ReadyOperatorContainer(c *corev1.ContainerStatus) (OperatorContainerIdentity, bool) {
	if c.Name != "operator" || !c.Ready || c.State.Running == nil || c.State.Terminated != nil || c.State.Waiting != nil {
		return OperatorContainerIdentity{}, false
	}
	id := OperatorContainerIdentity{c.ContainerID, c.State.Running.StartedAt.UTC().Format(time.RFC3339), c.RestartCount}
	return id, id.Valid()
}

// RefusalOperator is the original verified leader, not a selector for a new one.
type RefusalOperator struct {
	DeploymentUID, ReplicaSetUID, PodUID types.UID
	Generation                           int64
	Pod, Node, Image, ImageID            string
	Container                            OperatorContainerIdentity
}

func (op RefusalOperator) valid() bool {
	return op.DeploymentUID != "" && op.ReplicaSetUID != "" && op.PodUID != "" && op.Generation > 0 &&
		len(validation.IsDNS1123Subdomain(op.Pod)) == 0 && op.Node != "" && op.Image != "" && op.ImageID != "" && op.Container.Valid()
}

// CheckFloorOperator rechecks the original receipt at a floor-smoke stage
// boundary. It never selects another container or returns a fresh receipt.
func CheckFloorOperator(ctx context.Context, op RefusalOperator, request func(*http.Request) (*http.Response, error)) error {
	if !op.valid() {
		return fmt.Errorf("missing original Ready operator container identity")
	}
	a := refusalAdmission{clock: refusalClock{now: time.Now}, request: request}
	return a.currentOperator(ctx, op)
}

// ExerciseFloorAdmission composes the fixed fixtures and the refusal witness.
// The caller owns the pinned kind cluster and supplied its original verified
// operator and private mTLS transport. Cluster disposal remains with the caller.
func ExerciseFloorAdmission(ctx context.Context, op RefusalOperator,
	request func(*http.Request) (*http.Response, error),
) (WorkloadRefusalEvidence, error) {
	if !op.valid() {
		return WorkloadRefusalEvidence{}, fmt.Errorf("missing original Ready operator container identity")
	}
	a := refusalAdmission{clock: refusalClock{now: time.Now, wait: waitRefusalPoll}, request: request}
	if err := a.currentOperator(ctx, op); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	if err := a.createSourceNamespace(ctx); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	if _, err := a.namespace(ctx, "source Namespace", RefusalAgentNamespace, a.sourceUID); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	sibling, err := a.createFixtureAgent(ctx, healthySibling)
	if err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	nsBinding, err := a.waitHealthySibling(ctx, sibling)
	if err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	if err := a.currentOperator(ctx, op); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	lift, err := a.prepare(ctx, nsBinding)
	if err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	checkBinding := func(ctx context.Context) error {
		got, err := a.namespaceBinding(ctx)
		if err != nil {
			return err
		}
		if got != nsBinding {
			return fmt.Errorf("original run Namespace binding changed")
		}
		return nil
	}
	// Kubernetes PodLogOptions encodes sinceTime to whole RFC3339 seconds.
	// Reuse this lower bound for every read, never a tail or a rolling window.
	since := time.Now().UTC().Truncate(time.Second)
	if err := a.beforeRefusedCreate(ctx, op, since); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	if err := checkBinding(ctx); err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	refused, err := a.createFixtureAgent(ctx, RefusalAgentName)
	if err != nil {
		return WorkloadRefusalEvidence{}, err
	}
	read := func(ctx context.Context, log bool) (s WorkloadRefusalSample, err error) {
		if err := a.currentOperator(ctx, op); err != nil {
			return s, err
		}
		s.Agent, err = a.getJSON(ctx, refusalAgents+"/"+RefusalAgentName, "refused Agent")
		if err != nil {
			return s, err
		}
		s.Deployments, err = a.getJSON(ctx, refusalDeploys, "run Namespace Deployments")
		if err != nil {
			return s, err
		}
		if log {
			s.OperatorLog, err = a.operatorLogs(ctx, op, since)
			if err != nil {
				return s, err
			}
		}
		if err := checkBinding(ctx); err != nil {
			return s, err
		}
		return s, a.currentOperator(ctx, op)
	}
	return WitnessWorkloadRefusal(ctx, refused.UID, refused.Generation,
		func(ctx context.Context) (WorkloadRefusalSample, error) { return read(ctx, true) },
		func(ctx context.Context) error {
			if err := a.currentOperator(ctx, op); err != nil {
				return err
			}
			return lift(ctx)
		},
		func(ctx context.Context) (WorkloadRefusalSample, error) { return read(ctx, false) })
}

func (a *refusalAdmission) createSourceNamespace(ctx context.Context) error {
	var ns corev1.Namespace
	manifest := &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}, ObjectMeta: metav1.ObjectMeta{Name: RefusalAgentNamespace},
	}
	if err := a.createFixture(ctx, "/api/v1/namespaces", "source Namespace", manifest, &ns); err != nil {
		return err
	}
	if !activeFixtureNamespace(ns, RefusalAgentNamespace, ns.UID) {
		return fmt.Errorf("invalid source Namespace create identity")
	}
	a.sourceUID = ns.UID
	return nil
}

func activeFixtureNamespace(ns corev1.Namespace, name string, uid types.UID) bool {
	return ns.TypeMeta == (metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"}) &&
		refusalObjectIdentity(ns.ObjectMeta, "", name, uid) && ns.Status.Phase == corev1.NamespaceActive
}

func (a refusalAdmission) createFixtureAgent(ctx context.Context, name string) (assaydv1alpha1.Agent, error) {
	manifest := &assaydv1alpha1.Agent{
		TypeMeta:   metav1.TypeMeta{APIVersion: assaydv1alpha1.GroupVersion.String(), Kind: "Agent"},
		ObjectMeta: metav1.ObjectMeta{Namespace: RefusalAgentNamespace, Name: name},
		Spec: assaydv1alpha1.AgentSpec{
			Runtime: &assaydv1alpha1.AgentRuntime{Image: refusalFixtureImage, Env: []corev1.EnvVar{{Name: "AGENT_NAME", Value: name}}},
			// No key source, gate or tool configuration participates in this slice.
			// The implicit apikey mode would keep these fixtures from becoming Ready.
			Expose: &assaydv1alpha1.ExposeSpec{A2A: &assaydv1alpha1.ExposeProtocol{Auth: "none"}},
		},
	}
	var agent assaydv1alpha1.Agent
	if err := a.createFixture(ctx, refusalAgents, name+" Agent", manifest, &agent); err != nil {
		return agent, err
	}
	if agent.TypeMeta != manifest.TypeMeta || !refusalObjectIdentity(agent.ObjectMeta, RefusalAgentNamespace, name, agent.UID) ||
		agent.Generation != 1 || agent.Spec.Runtime == nil || agent.Spec.Runtime.Image != refusalFixtureImage ||
		len(agent.Spec.Runtime.Env) != 1 || agent.Spec.Runtime.Env[0] != manifest.Spec.Runtime.Env[0] ||
		agent.Spec.Expose == nil || agent.Spec.Expose.A2A == nil || agent.Spec.Expose.A2A.Auth != "none" {
		return agent, fmt.Errorf("invalid %s Agent create identity or fixture", name)
	}
	return agent, nil
}

func (a refusalAdmission) createFixture(ctx context.Context, path, stage string, manifest, dst any) error {
	body, err := json.Marshal(manifest, json.OmitZeroStructFields(true))
	if err != nil {
		return fmt.Errorf("encode %s fixture", stage)
	}
	out, err := a.exchange(ctx, http.MethodPost, path, body)
	if err != nil {
		return fmt.Errorf("create %s: %w", stage, err)
	}
	if out.code != http.StatusCreated || json.Unmarshal(out.body, dst) != nil {
		return fmt.Errorf("invalid %s create receipt", stage)
	}
	return a.clock.check(ctx)
}

func (a *refusalAdmission) waitHealthySibling(ctx context.Context, created assaydv1alpha1.Agent) (refusalNamespaceBinding, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	for {
		var live assaydv1alpha1.Agent
		if err := a.read(ctx, "healthy sibling", refusalAgents+"/"+healthySibling, &live); err != nil {
			return refusalNamespaceBinding{}, err
		}
		if live.TypeMeta != created.TypeMeta || !refusalObjectIdentity(live.ObjectMeta, RefusalAgentNamespace, healthySibling, created.UID) || live.Generation != created.Generation {
			return refusalNamespaceBinding{}, fmt.Errorf("healthy sibling identity or generation changed")
		}
		s := live.Status
		if s.Phase == assaydv1alpha1.PhaseReady && s.ObservedGeneration == live.Generation &&
			refusalCondition(s, live.Generation, "Ready", metav1.ConditionTrue, "Available", "") &&
			refusalRevision.MatchString(s.ActiveRevision) && refusalDigest.MatchString(s.ActiveRevisionDigest) {
			var run corev1.Namespace
			if err := a.read(ctx, "original run Namespace", nsAPI+RefusalRunNamespace, &run); err != nil {
				return refusalNamespaceBinding{}, err
			}
			if !activeFixtureNamespace(run, RefusalRunNamespace, run.UID) || run.UID == a.sourceUID {
				return refusalNamespaceBinding{}, fmt.Errorf("unexpected original run Namespace identity")
			}
			var workload appsv1.Deployment
			if err := a.read(ctx, "healthy sibling workload", refusalDeploys+"/"+healthySibling+"-"+s.ActiveRevision, &workload); err != nil {
				return refusalNamespaceBinding{}, err
			}
			if workload.Kind != "Deployment" || workload.APIVersion != "apps/v1" ||
				!refusalObjectIdentity(workload.ObjectMeta, RefusalRunNamespace, healthySibling+"-"+s.ActiveRevision, workload.UID) ||
				!availableFixtureDeployment(workload, healthySibling, created.UID, s.ActiveRevision, s.ActiveRevisionDigest) {
				return refusalNamespaceBinding{}, fmt.Errorf("no current Available healthy sibling workload")
			}
			a.runUID = run.UID
			return a.namespaceBinding(ctx)
		}
		if err := a.clock.pause(ctx); err != nil {
			return refusalNamespaceBinding{}, fmt.Errorf("wait for healthy sibling: %w", err)
		}
	}
}

func (a refusalAdmission) currentOperator(ctx context.Context, op RefusalOperator) error {
	var d appsv1.Deployment
	if err := a.read(ctx, "original operator Deployment", operatorDeployGet, &d); err != nil {
		return err
	}
	if d.Kind != "Deployment" || d.APIVersion != "apps/v1" || !refusalObjectIdentity(d.ObjectMeta, operatorNS, refusalOperator, op.DeploymentUID) ||
		d.Generation != op.Generation || d.Status.ObservedGeneration != op.Generation {
		return fmt.Errorf("original operator Deployment changed")
	}
	var pod corev1.Pod
	if err := a.read(ctx, "original operator Pod", operatorPodPath+op.Pod, &pod); err != nil {
		return err
	}
	if pod.Kind != "Pod" || pod.APIVersion != "v1" || !refusalObjectIdentity(pod.ObjectMeta, operatorNS, op.Pod, op.PodUID) ||
		pod.Spec.NodeName != op.Node || pod.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("original operator Pod changed")
	}
	owners, ready, spec, status := 0, 0, 0, 0
	for _, ref := range pod.OwnerReferences {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		owners++
		if ref.APIVersion != "apps/v1" || ref.Kind != "ReplicaSet" || ref.UID != op.ReplicaSetUID {
			return fmt.Errorf("original operator ReplicaSet ownership changed")
		}
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			ready++
			if cond.Status != corev1.ConditionTrue {
				return fmt.Errorf("original operator Pod is not Ready")
			}
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == "operator" {
			spec++
			if c.Image != op.Image {
				return fmt.Errorf("original operator image pin changed")
			}
		}
	}
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == "operator" {
			status++
			actual, ok := ReadyOperatorContainer(&c)
			if !ok || actual != op.Container || c.ImageID != op.ImageID {
				return fmt.Errorf("original operator container changed")
			}
		}
	}
	if owners != 1 || ready != 1 || spec != 1 || status != 1 {
		return fmt.Errorf("ambiguous or missing original operator identity")
	}
	return a.clock.check(ctx)
}

func (a refusalAdmission) beforeRefusedCreate(ctx context.Context, op RefusalOperator, since time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, refusalRead)
	defer cancel()
	if err := a.currentOperator(ctx, op); err != nil {
		return err
	}
	log, err := a.operatorLogs(ctx, op, since)
	if err != nil {
		return err
	}
	events, err := namedRefusalEvents(log)
	if err != nil {
		return err
	}
	if len(events) != 0 {
		return fmt.Errorf("named refusal already logged before the Agent create")
	}
	return a.currentOperator(ctx, op)
}

func (a refusalAdmission) operatorLogs(ctx context.Context, op RefusalOperator, since time.Time) ([]byte, error) {
	path := operatorPodPath + op.Pod + "/log?" + (url.Values{
		"container": {"operator"}, "sinceTime": {since.Format(time.RFC3339)},
	}).Encode()
	out, err := a.exchangeMedia(ctx, http.MethodGet, path, nil, "text/plain")
	if err != nil || out.code != http.StatusOK {
		return nil, fmt.Errorf("read current operator logs failed")
	}
	return out.body, nil
}

func (a refusalAdmission) getJSON(ctx context.Context, path, stage string) ([]byte, error) {
	out, err := a.exchange(ctx, http.MethodGet, path, nil)
	if err != nil || out.code != http.StatusOK {
		return nil, fmt.Errorf("read %s failed", stage)
	}
	return out.body, nil
}
