// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-operator reads running image evidence for a trusted A3 consumer run.
package main

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Quinyte/assayd/internal/releaserow"
)

const (
	operatorName   = "assayd-agent-operator"
	operatorImage  = "ghcr.io/quinyte/assayd-operator@"
	releaseURL     = "https://github.com/Quinyte/assayd/releases/tag/"
	deploymentType = "deployments.apps"
)

var digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type releaseRecord struct {
	Tag         string `json:"tag"`
	Commit      string `json:"commit"`
	ChartDigest string `json:"chart_digest"`
	ImageDigest string `json:"image_digest"`
}

// Read only the artifact evidence within consumer.json. Recipes are argv data
// for a different consumer; this command neither interprets nor executes them.
// The producer and private run directory are trusted, not an uploaded fixture.
type consumer struct {
	Record      releaseRecord `json:"record"`
	ReleaseURL  string        `json:"release_url"`
	Archive     string        `json:"verified_chart"`
	AMD64Digest string        `json:"image_linux_amd64_digest"`
}

type podEvidence struct {
	Name        string                                `json:"name"`
	UID         types.UID                             `json:"uid"`
	Node        string                                `json:"node"`
	ImageID     string                                `json:"image_id"`
	Ready       bool                                  `json:"ready"`
	Terminating bool                                  `json:"terminating"`
	Container   *releaserow.OperatorContainerIdentity `json:"container,omitempty"`
}

type evidence struct {
	releaseRecord
	Context       string        `json:"context"`
	Namespace     string        `json:"namespace"`
	DeploymentUID types.UID     `json:"deployment_uid"`
	Generation    int64         `json:"generation"`
	ReplicaSetUID types.UID     `json:"replica_set_uid"`
	Pods          []podEvidence `json:"pods"`
}

func privateFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0
}

func readConsumer(dir string) (consumer, error) {
	var c consumer
	info, err := os.Stat(dir)
	path := filepath.Join(dir, "consumer.json")
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !privateFile(path) {
		return c, fmt.Errorf("consumer-handoff: missing private verified consumer.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("consumer-handoff: read verified consumer.json: %w", err)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("consumer-handoff: invalid JSON: %w", err)
	}
	if c.Record.Tag == "" || c.Record.Commit == "" || c.ReleaseURL != releaseURL+c.Record.Tag ||
		!digest.MatchString(c.Record.ChartDigest) || !digest.MatchString(c.Record.ImageDigest) || !digest.MatchString(c.AMD64Digest) {
		return c, fmt.Errorf("consumer-handoff: missing verified release provenance or image descriptors")
	}
	archive, err := filepath.EvalSymlinks(c.Archive)
	if err != nil || archive != c.Archive || filepath.Dir(archive) != filepath.Join(dir, "oci", "by-digest") ||
		filepath.Ext(archive) != ".tgz" || !privateFile(archive) {
		return c, fmt.Errorf("consumer-handoff: missing verified digest-pulled archive")
	}
	return c, nil
}

type cluster struct {
	ctx  context.Context
	args []string
	home string
}

func (k cluster) get(dst any, resource string, names ...string) error {
	args := append(append([]string(nil), k.args...), "get", "-o", "json", resource)
	cmd := exec.CommandContext(k.ctx, "kubectl", append(args, names...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + k.home, "KUBECTL_KUBERC=false", "LC_ALL=C"}
	data, err := cmd.Output()
	if err != nil {
		// Do not echo stderr from cluster tooling; it can include credentials.
		if k.ctx.Err() != nil {
			err = k.ctx.Err()
		}
		return fmt.Errorf("get %s %q: %w", resource, strings.Join(names, " "), err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("get %s %q: invalid Kubernetes JSON: %w", resource, strings.Join(names, " "), err)
	}
	return nil
}

func controller(refs []metav1.OwnerReference) (metav1.OwnerReference, bool) {
	var owner metav1.OwnerReference
	found := false
	for _, ref := range refs {
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		if found {
			return metav1.OwnerReference{}, false
		}
		owner, found = ref, true
	}
	return owner, found && owner.APIVersion == "apps/v1" && owner.Name != "" && owner.UID != ""
}

// Match templates as the Deployment controller does, ignoring only the hash
// it adds. Revision annotations alone can lag an observed generation.
func currentReplicaSet(d *appsv1.Deployment, sets []appsv1.ReplicaSet) (*appsv1.ReplicaSet, map[types.UID]string, error) {
	template := d.Spec.Template.DeepCopy()
	delete(template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	owned := make(map[types.UID]string)
	var current *appsv1.ReplicaSet
	for i := range sets {
		rs := &sets[i]
		owner, ok := controller(rs.OwnerReferences)
		if !ok || owner.Kind != "Deployment" || owner.Name != d.Name || owner.UID != d.UID {
			continue
		}
		if rs.Namespace != d.Namespace || rs.UID == "" || rs.Name == "" || owned[rs.UID] != "" {
			return nil, nil, fmt.Errorf("current-replicaset: invalid owned ReplicaSet metadata")
		}
		owned[rs.UID] = rs.Name
		candidate := rs.Spec.Template.DeepCopy()
		delete(candidate.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
		if !equality.Semantic.DeepEqual(template, candidate) {
			continue
		}
		if current != nil {
			return nil, nil, fmt.Errorf("current-replicaset: ambiguous matching Pod templates")
		}
		if rs.DeletionTimestamp == nil {
			current = rs
		} else {
			return nil, nil, fmt.Errorf("current-replicaset: matching ReplicaSet is terminating")
		}
	}
	if current == nil {
		return nil, nil, fmt.Errorf("current-replicaset: no owned ReplicaSet matches the observed Deployment template")
	}
	return current, owned, nil
}

func exactOperatorSpec(spec corev1.PodSpec, image string) bool {
	count := 0
	for _, c := range spec.Containers {
		if c.Name == "operator" {
			if c.Image != image {
				return false
			}
			count++
		}
	}
	return count == 1
}

func namedOperatorStatus(pod *corev1.Pod) (*corev1.ContainerStatus, error) {
	var status *corev1.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		c := &pod.Status.ContainerStatuses[i]
		if c.Name != "operator" {
			continue
		}
		if status != nil {
			return nil, fmt.Errorf("operator-container-status: ambiguous named status in Pod %q", pod.Name)
		}
		status = c
	}
	return status, nil
}

func podReady(pod *corev1.Pod) (bool, error) {
	found, ready := false, false
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.PodReady {
			continue
		}
		if found {
			return false, fmt.Errorf("operator-pod-ready: ambiguous Ready conditions in Pod %q", pod.Name)
		}
		found, ready = true, c.Status == corev1.ConditionTrue
	}
	return ready, nil
}

func checkOperator(k cluster, c consumer, kubeContext, namespace string, trackContainer bool) (*evidence, error) {
	wantImage := operatorImage + c.Record.ImageDigest
	var dep appsv1.Deployment
	if err := k.get(&dep, deploymentType, operatorName); err != nil {
		return nil, err
	}
	if dep.Name != operatorName || dep.Namespace != namespace || dep.UID == "" || dep.ResourceVersion == "" ||
		dep.DeletionTimestamp != nil || dep.Generation <= 0 || dep.Generation != dep.Status.ObservedGeneration {
		return nil, fmt.Errorf("deployment-generation: no live operator Deployment with observed current generation")
	}
	if !exactOperatorSpec(dep.Spec.Template.Spec, wantImage) {
		return nil, fmt.Errorf("deployment-operator-image: expected one named operator pinned to %s", wantImage)
	}
	if len(dep.Spec.Template.Spec.ImagePullSecrets) != 0 {
		return nil, fmt.Errorf("operator-pull-secret: Deployment template requests imagePullSecrets")
	}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil || dep.Spec.Selector == nil || selector.Empty() || !selector.Matches(labels.Set(dep.Spec.Template.Labels)) {
		return nil, fmt.Errorf("deployment-selector: missing, empty or invalid operator selector")
	}
	var sets appsv1.ReplicaSetList
	if err := k.get(&sets, "replicasets.apps"); err != nil {
		return nil, err
	}
	current, owned, err := currentReplicaSet(&dep, sets.Items)
	if err != nil {
		return nil, err
	}
	rsSelector, err := metav1.LabelSelectorAsSelector(current.Spec.Selector)
	if err != nil || current.Spec.Selector == nil || rsSelector.Empty() {
		return nil, fmt.Errorf("current-replicaset-selector: missing, empty or invalid selector in ReplicaSet %q", current.Name)
	}
	// The Deployment controller adds this equality to the child selector.
	// Owner UID and Deployment-wide labels alone don't prove membership.
	hashKey := appsv1.DefaultDeploymentUniqueLabelKey
	hash := current.Spec.Template.Labels[hashKey]
	if hash == "" || current.Spec.Selector.MatchLabels[hashKey] != hash {
		return nil, fmt.Errorf("current-replicaset-hash: ReplicaSet %q selector must bind its template's pod-template-hash", current.Name)
	}
	if !rsSelector.Matches(labels.Set(current.Spec.Template.Labels)) {
		return nil, fmt.Errorf("current-replicaset-selector: selector in ReplicaSet %q does not match its template", current.Name)
	}
	var pods corev1.PodList
	if err := k.get(&pods, "pods"); err != nil {
		return nil, err
	}
	result := &evidence{releaseRecord: c.Record, Context: kubeContext, Namespace: namespace,
		DeploymentUID: dep.UID, Generation: dep.Generation, ReplicaSetUID: current.UID}
	accounts := make(map[string]bool)
	nodes := make(map[string]bool)
	seen := make(map[types.UID]bool)
	ready := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner, hasOwner := controller(pod.OwnerReferences)
		selected := selector.Matches(labels.Set(pod.Labels))
		// Also examine Pods under the Deployment's ReplicaSets that have lost
		// selector labels. Drift must not hide a second running operator.
		ownedPod := hasOwner && owner.Kind == "ReplicaSet" && owned[owner.UID] == owner.Name
		if !selected && !ownedPod {
			continue
		}
		if pod.Namespace != namespace || pod.UID == "" || pod.Name == "" || seen[pod.UID] {
			return nil, fmt.Errorf("operator-pod-metadata: missing or ambiguous namespace, name or UID")
		}
		seen[pod.UID] = true
		if err := checkPullSecrets(k, pod, accounts); err != nil {
			return nil, err
		}
		// Terminating old Pods are not evidence, but a surviving old Pod is
		// a failure even if it is Pending or happens to report the right ID.
		terminating := pod.DeletionTimestamp != nil
		if terminating && (!ownedPod || owner.UID != current.UID) {
			continue
		}
		if !ownedPod {
			return nil, fmt.Errorf("operator-pod-owner: Pod %q has no unambiguous controller ReplicaSet UID in this Deployment", pod.Name)
		}
		if owner.UID != current.UID {
			return nil, fmt.Errorf("stale-operator-pod: Pod %q still belongs to ReplicaSet %q (%s)", pod.Name, owner.Name, owner.UID)
		}
		if !selected {
			return nil, fmt.Errorf("operator-pod-selector: current Pod %q does not match the Deployment selector", pod.Name)
		}
		if !rsSelector.Matches(labels.Set(pod.Labels)) {
			return nil, fmt.Errorf("operator-pod-selector: current Pod %q does not match the current ReplicaSet selector", pod.Name)
		}
		if !exactOperatorSpec(pod.Spec, wantImage) {
			return nil, fmt.Errorf("pod-operator-image: Pod %q must have one named operator pinned to %s", pod.Name, wantImage)
		}
		if err := checkNode(k, pod, nodes); err != nil {
			return nil, err
		}
		status, err := namedOperatorStatus(pod)
		if err != nil {
			return nil, err
		}
		if pod.Status.Phase != corev1.PodRunning {
			if status != nil && status.State.Running != nil {
				return nil, fmt.Errorf("operator-container-status: non-Running Pod %q reports a running operator", pod.Name)
			}
			continue
		}
		if status == nil {
			return nil, fmt.Errorf("operator-container-status: missing named status in Running Pod %q", pod.Name)
		}
		running, waiting, terminated := status.State.Running != nil, status.State.Waiting != nil, status.State.Terminated != nil
		switch {
		case running && !waiting && !terminated:
		case !running && waiting != terminated:
			continue
		default:
			return nil, fmt.Errorf("operator-container-status: missing or ambiguous operator state in Running Pod %q", pod.Name)
		}
		// The measured runtime reports repository@digest. The only permitted
		// digests are the signed index and its verified linux/amd64 manifest.
		if status.ImageID != wantImage && status.ImageID != operatorImage+c.AMD64Digest {
			return nil, fmt.Errorf("operator-image-id: Pod %q reports %q, expected %s or %s", pod.Name, status.ImageID, wantImage, operatorImage+c.AMD64Digest)
		}
		isReady, err := podReady(pod)
		if err != nil {
			return nil, err
		}
		isReady = isReady && status.Ready
		ready = ready || (isReady && !terminating)
		observed := podEvidence{Name: pod.Name, UID: pod.UID, Node: pod.Spec.NodeName,
			ImageID: status.ImageID, Ready: isReady, Terminating: terminating}
		if trackContainer && isReady && !terminating {
			actual, ok := releaserow.ReadyOperatorContainer(status)
			if !ok {
				return nil, fmt.Errorf("operator-container-identity: missing current container instance")
			}
			observed.Container = &actual
		}
		result.Pods = append(result.Pods, observed)
	}
	if !ready {
		return nil, fmt.Errorf("no-ready-operator: expected a nonterminating current Running Pod with a Ready running operator")
	}
	// These API reads are not a cross-resource transaction. Reject a rollout
	// that changed the Deployment while we gathered the scoped evidence.
	var after appsv1.Deployment
	if err := k.get(&after, deploymentType, operatorName); err != nil {
		return nil, err
	}
	if after.UID != dep.UID || after.ResourceVersion != dep.ResourceVersion {
		return nil, fmt.Errorf("deployment-changed: Deployment changed during operator identity observation")
	}
	return result, nil
}

func checkPullSecrets(k cluster, pod *corev1.Pod, accounts map[string]bool) error {
	if len(pod.Spec.ImagePullSecrets) != 0 {
		return fmt.Errorf("operator-pull-secret: Pod %q uses imagePullSecrets", pod.Name)
	}
	name := pod.Spec.ServiceAccountName
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return fmt.Errorf("operator-service-account: missing or invalid ServiceAccount in Pod %q", pod.Name)
	}
	if accounts[name] {
		return nil
	}
	var account corev1.ServiceAccount
	if err := k.get(&account, "serviceaccounts", name); err != nil {
		return err
	}
	if account.Name != name || account.Namespace != pod.Namespace || account.UID == "" || account.DeletionTimestamp != nil {
		return fmt.Errorf("operator-service-account: no live ServiceAccount %q for Pod %q", name, pod.Name)
	}
	if len(account.ImagePullSecrets) != 0 {
		return fmt.Errorf("operator-pull-secret: ServiceAccount %q uses imagePullSecrets", name)
	}
	accounts[name] = true
	return nil
}

func checkNode(k cluster, pod *corev1.Pod, nodes map[string]bool) error {
	name := pod.Spec.NodeName
	if name == "" && pod.Status.Phase == corev1.PodPending {
		return nil
	}
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return fmt.Errorf("operator-node: missing or invalid node for Pod %q", pod.Name)
	}
	if nodes[name] {
		return nil
	}
	var node corev1.Node
	if err := k.get(&node, "nodes", name); err != nil {
		return err
	}
	if node.Name != name || node.UID == "" || node.DeletionTimestamp != nil {
		return fmt.Errorf("operator-node: no live node %q for Pod %q", name, pod.Name)
	}
	if node.Status.NodeInfo.OperatingSystem != "linux" || node.Status.NodeInfo.Architecture != "amd64" {
		return fmt.Errorf("operator-node-platform: node %q reports %q/%q, expected linux/amd64", name, node.Status.NodeInfo.OperatingSystem, node.Status.NodeInfo.Architecture)
	}
	nodes[name] = true
	return nil
}

// The positive floor runner owns and removes this directory even if it has
// to kill the checker and kubectl. Never reuse ambient or verified scratch.
func ownedKubeconfigDir(verified, kubeconfig string) (string, error) {
	scratch := filepath.Dir(kubeconfig)
	canonical, err := filepath.EvalSymlinks(scratch)
	info, statErr := os.Lstat(scratch)
	sep := string(filepath.Separator)
	if err != nil || statErr != nil || canonical != scratch || filepath.Clean(kubeconfig) != kubeconfig ||
		!info.IsDir() || info.Mode().Perm()&0o077 != 0 ||
		strings.HasPrefix(scratch+sep, verified+sep) || strings.HasPrefix(verified+sep, scratch+sep) {
		return "", fmt.Errorf("operator-scratch: require a private canonical kubeconfig directory separate from verified inputs")
	}
	return scratch, nil
}

func run(dir, kubeconfig, kubeContext, namespace string, ownedScratch, trackContainer bool) error {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(kubeconfig) || !privateFile(kubeconfig) ||
		strings.TrimSpace(kubeContext) == "" || len(validation.IsDNS1123Label(namespace)) != 0 {
		return fmt.Errorf("operator-target: require a private kubeconfig, explicit context and valid namespace")
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("consumer-handoff: resolve private run directory: %w", err)
	}
	c, err := readConsumer(dir)
	if err != nil {
		return err
	}
	scratch := dir
	if ownedScratch {
		scratch, err = ownedKubeconfigDir(dir, kubeconfig)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	home, err := os.MkdirTemp(scratch, "operator-kube.")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(home) }()
	k := cluster{ctx: ctx, home: home, args: []string{"--kubeconfig=" + kubeconfig, "--context=" + kubeContext,
		"--namespace=" + namespace, "--request-timeout=10s", "--cache-dir=" + filepath.Join(home, "cache")}}
	result, err := checkOperator(k, c, kubeContext, namespace, trackContainer)
	if err != nil {
		return err
	}
	return json.MarshalWrite(os.Stdout, result)
}

func main() {
	trackContainer := len(os.Args) == 7 && os.Args[5] == "--owned-kubeconfig-dir" && os.Args[6] == "--track-container"
	ownedScratch := trackContainer || len(os.Args) == 6 && os.Args[5] == "--owned-kubeconfig-dir"
	if len(os.Args) != 5 && !ownedScratch {
		fmt.Fprintln(os.Stderr, "usage: release-operator VERIFIED_DIR KUBECONFIG CONTEXT OPERATOR_NAMESPACE [--owned-kubeconfig-dir [--track-container]]")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3], os.Args[4], ownedScratch, trackContainer); err != nil {
		fmt.Fprintln(os.Stderr, "operator identity:", err)
		os.Exit(1)
	}
}
