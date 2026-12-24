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

	"github.com/Quinyte/assayd/hack/release-operator/diagnostic"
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

func readConsumer(dir string) (consumer, diagnostic.Failure) {
	var c consumer
	info, err := os.Stat(dir)
	path := filepath.Join(dir, "consumer.json")
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !privateFile(path) {
		return c, diagnostic.ConsumerHandoff
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c, diagnostic.ConsumerHandoff
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, diagnostic.ConsumerHandoff
	}
	if c.Record.Tag == "" || c.Record.Commit == "" || c.ReleaseURL != releaseURL+c.Record.Tag ||
		!digest.MatchString(c.Record.ChartDigest) || !digest.MatchString(c.Record.ImageDigest) || !digest.MatchString(c.AMD64Digest) {
		return c, diagnostic.ConsumerHandoff
	}
	archive, err := filepath.EvalSymlinks(c.Archive)
	if err != nil || archive != c.Archive || filepath.Dir(archive) != filepath.Join(dir, "oci", "by-digest") ||
		filepath.Ext(archive) != ".tgz" || !privateFile(archive) {
		return c, diagnostic.ConsumerHandoff
	}
	return c, ""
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
		return err
	}
	return json.Unmarshal(data, dst)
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
func currentReplicaSet(d *appsv1.Deployment, sets []appsv1.ReplicaSet) (*appsv1.ReplicaSet, map[types.UID]string, diagnostic.Failure) {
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
			return nil, nil, diagnostic.CurrentReplicaSet
		}
		owned[rs.UID] = rs.Name
		candidate := rs.Spec.Template.DeepCopy()
		delete(candidate.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
		if !equality.Semantic.DeepEqual(template, candidate) {
			continue
		}
		if current != nil {
			return nil, nil, diagnostic.CurrentReplicaSet
		}
		if rs.DeletionTimestamp == nil {
			current = rs
		} else {
			return nil, nil, diagnostic.CurrentReplicaSet
		}
	}
	if current == nil {
		return nil, nil, diagnostic.CurrentReplicaSet
	}
	return current, owned, ""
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

func namedOperatorStatus(pod *corev1.Pod) (*corev1.ContainerStatus, diagnostic.Failure) {
	var status *corev1.ContainerStatus
	for i := range pod.Status.ContainerStatuses {
		c := &pod.Status.ContainerStatuses[i]
		if c.Name != "operator" {
			continue
		}
		if status != nil {
			return nil, diagnostic.ContainerStatus
		}
		status = c
	}
	return status, ""
}

func podReady(pod *corev1.Pod) (bool, diagnostic.Failure) {
	found, ready := false, false
	for _, c := range pod.Status.Conditions {
		if c.Type != corev1.PodReady {
			continue
		}
		if found {
			return false, diagnostic.PodReady
		}
		found, ready = true, c.Status == corev1.ConditionTrue
	}
	return ready, ""
}

func checkOperator(k cluster, c consumer, kubeContext, namespace string, trackContainer bool) (*evidence, diagnostic.Failure) {
	wantImage := operatorImage + c.Record.ImageDigest
	var dep appsv1.Deployment
	if err := k.get(&dep, deploymentType, operatorName); err != nil {
		return nil, diagnostic.DeploymentRead
	}
	if dep.Name != operatorName || dep.Namespace != namespace || dep.UID == "" || dep.ResourceVersion == "" ||
		dep.DeletionTimestamp != nil || dep.Generation <= 0 || dep.Generation != dep.Status.ObservedGeneration {
		return nil, diagnostic.DeploymentGeneration
	}
	if !exactOperatorSpec(dep.Spec.Template.Spec, wantImage) {
		return nil, diagnostic.DeploymentImage
	}
	if len(dep.Spec.Template.Spec.ImagePullSecrets) != 0 {
		return nil, diagnostic.PullSecret
	}
	selector, err := metav1.LabelSelectorAsSelector(dep.Spec.Selector)
	if err != nil || dep.Spec.Selector == nil || selector.Empty() || !selector.Matches(labels.Set(dep.Spec.Template.Labels)) {
		return nil, diagnostic.DeploymentSelector
	}
	var sets appsv1.ReplicaSetList
	if err := k.get(&sets, "replicasets.apps"); err != nil {
		return nil, diagnostic.ReplicaSetsRead
	}
	current, owned, failure := currentReplicaSet(&dep, sets.Items)
	if failure != "" {
		return nil, failure
	}
	rsSelector, err := metav1.LabelSelectorAsSelector(current.Spec.Selector)
	if err != nil || current.Spec.Selector == nil || rsSelector.Empty() {
		return nil, diagnostic.ReplicaSetSelector
	}
	// The Deployment controller adds this equality to the child selector.
	// Owner UID and Deployment-wide labels alone don't prove membership.
	hashKey := appsv1.DefaultDeploymentUniqueLabelKey
	hash := current.Spec.Template.Labels[hashKey]
	if hash == "" || current.Spec.Selector.MatchLabels[hashKey] != hash {
		return nil, diagnostic.ReplicaSetHash
	}
	if !rsSelector.Matches(labels.Set(current.Spec.Template.Labels)) {
		return nil, diagnostic.ReplicaSetSelector
	}
	var pods corev1.PodList
	if err := k.get(&pods, "pods"); err != nil {
		return nil, diagnostic.PodsRead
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
			return nil, diagnostic.PodMetadata
		}
		seen[pod.UID] = true
		if failure := checkPullSecrets(k, pod, accounts); failure != "" {
			return nil, failure
		}
		// Terminating old Pods are not evidence, but a surviving old Pod is
		// a failure even if it is Pending or happens to report the right ID.
		terminating := pod.DeletionTimestamp != nil
		if terminating && (!ownedPod || owner.UID != current.UID) {
			continue
		}
		if !ownedPod {
			return nil, diagnostic.PodOwner
		}
		if owner.UID != current.UID {
			return nil, diagnostic.StalePod
		}
		if !selected {
			return nil, diagnostic.PodSelector
		}
		if !rsSelector.Matches(labels.Set(pod.Labels)) {
			return nil, diagnostic.PodReplicaSetSelector
		}
		if !exactOperatorSpec(pod.Spec, wantImage) {
			return nil, diagnostic.PodImage
		}
		if failure := checkNode(k, pod, nodes); failure != "" {
			return nil, failure
		}
		status, failure := namedOperatorStatus(pod)
		if failure != "" {
			return nil, failure
		}
		if pod.Status.Phase != corev1.PodRunning {
			if status != nil && status.State.Running != nil {
				return nil, diagnostic.ContainerStatus
			}
			continue
		}
		if status == nil {
			return nil, diagnostic.ContainerStatus
		}
		running, waiting, terminated := status.State.Running != nil, status.State.Waiting != nil, status.State.Terminated != nil
		switch {
		case running && !waiting && !terminated:
		case !running && waiting != terminated:
			continue
		default:
			return nil, diagnostic.ContainerStatus
		}
		// The measured runtime reports repository@digest. The only permitted
		// digests are the signed index and its verified linux/amd64 manifest.
		if status.ImageID != wantImage && status.ImageID != operatorImage+c.AMD64Digest {
			return nil, diagnostic.ImageID
		}
		isReady, failure := podReady(pod)
		if failure != "" {
			return nil, failure
		}
		isReady = isReady && status.Ready
		ready = ready || (isReady && !terminating)
		observed := podEvidence{Name: pod.Name, UID: pod.UID, Node: pod.Spec.NodeName,
			ImageID: status.ImageID, Ready: isReady, Terminating: terminating}
		if trackContainer && isReady && !terminating {
			actual, ok := releaserow.ReadyOperatorContainer(status)
			if !ok {
				return nil, diagnostic.ContainerIdentity
			}
			observed.Container = &actual
		}
		result.Pods = append(result.Pods, observed)
	}
	if !ready {
		return nil, diagnostic.NoReadyOperator
	}
	// These API reads are not a cross-resource transaction. Reject a rollout
	// that changed the Deployment while we gathered the scoped evidence.
	var after appsv1.Deployment
	if err := k.get(&after, deploymentType, operatorName); err != nil {
		return nil, diagnostic.DeploymentRead
	}
	if after.UID != dep.UID || after.ResourceVersion != dep.ResourceVersion {
		return nil, diagnostic.DeploymentChanged
	}
	return result, ""
}

func checkPullSecrets(k cluster, pod *corev1.Pod, accounts map[string]bool) diagnostic.Failure {
	if len(pod.Spec.ImagePullSecrets) != 0 {
		return diagnostic.PullSecret
	}
	name := pod.Spec.ServiceAccountName
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return diagnostic.ServiceAccount
	}
	if accounts[name] {
		return ""
	}
	var account corev1.ServiceAccount
	if err := k.get(&account, "serviceaccounts", name); err != nil {
		return diagnostic.ServiceAccountRead
	}
	if account.Name != name || account.Namespace != pod.Namespace || account.UID == "" || account.DeletionTimestamp != nil {
		return diagnostic.ServiceAccount
	}
	if len(account.ImagePullSecrets) != 0 {
		return diagnostic.PullSecret
	}
	accounts[name] = true
	return ""
}

func checkNode(k cluster, pod *corev1.Pod, nodes map[string]bool) diagnostic.Failure {
	name := pod.Spec.NodeName
	if name == "" && pod.Status.Phase == corev1.PodPending {
		return ""
	}
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return diagnostic.Node
	}
	if nodes[name] {
		return ""
	}
	var node corev1.Node
	if err := k.get(&node, "nodes", name); err != nil {
		return diagnostic.NodeRead
	}
	if node.Name != name || node.UID == "" || node.DeletionTimestamp != nil {
		return diagnostic.Node
	}
	if node.Status.NodeInfo.OperatingSystem != "linux" || node.Status.NodeInfo.Architecture != "amd64" {
		return diagnostic.NodePlatform
	}
	nodes[name] = true
	return ""
}

// The positive floor runner owns and removes this directory even if it has
// to kill the checker and kubectl. Never reuse ambient or verified scratch.
func ownedKubeconfigDir(verified, kubeconfig string) (string, diagnostic.Failure) {
	scratch := filepath.Dir(kubeconfig)
	canonical, err := filepath.EvalSymlinks(scratch)
	info, statErr := os.Lstat(scratch)
	sep := string(filepath.Separator)
	if err != nil || statErr != nil || canonical != scratch || filepath.Clean(kubeconfig) != kubeconfig ||
		!info.IsDir() || info.Mode().Perm()&0o077 != 0 ||
		strings.HasPrefix(scratch+sep, verified+sep) || strings.HasPrefix(verified+sep, scratch+sep) {
		return "", diagnostic.Scratch
	}
	return scratch, ""
}

func run(dir, kubeconfig, kubeContext, namespace string, ownedScratch, trackContainer bool) diagnostic.Failure {
	if !filepath.IsAbs(dir) || !filepath.IsAbs(kubeconfig) || !privateFile(kubeconfig) ||
		strings.TrimSpace(kubeContext) == "" || len(validation.IsDNS1123Label(namespace)) != 0 {
		return diagnostic.Target
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return diagnostic.ConsumerHandoff
	}
	c, failure := readConsumer(dir)
	if failure != "" {
		return failure
	}
	scratch := dir
	if ownedScratch {
		scratch, failure = ownedKubeconfigDir(dir, kubeconfig)
		if failure != "" {
			return failure
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	home, err := os.MkdirTemp(scratch, "operator-kube.")
	if err != nil {
		return diagnostic.Scratch
	}
	defer func() { _ = os.RemoveAll(home) }()
	k := cluster{ctx: ctx, home: home, args: []string{"--kubeconfig=" + kubeconfig, "--context=" + kubeContext,
		"--namespace=" + namespace, "--request-timeout=10s", "--cache-dir=" + filepath.Join(home, "cache")}}
	result, failure := checkOperator(k, c, kubeContext, namespace, trackContainer)
	if failure != "" {
		return failure
	}
	if err := json.MarshalWrite(os.Stdout, result); err != nil {
		return diagnostic.EvidenceWrite
	}
	return ""
}

func main() {
	trackContainer := len(os.Args) == 7 && os.Args[5] == "--owned-kubeconfig-dir" && os.Args[6] == "--track-container"
	ownedScratch := trackContainer || len(os.Args) == 6 && os.Args[5] == "--owned-kubeconfig-dir"
	if len(os.Args) != 5 && !ownedScratch {
		fmt.Fprintln(os.Stderr, "usage: release-operator VERIFIED_DIR KUBECONFIG CONTEXT OPERATOR_NAMESPACE [--owned-kubeconfig-dir [--track-container]]")
		os.Exit(2)
	}
	if failure := run(os.Args[1], os.Args[2], os.Args[3], os.Args[4], ownedScratch, trackContainer); failure != "" {
		fmt.Fprintln(os.Stderr, diagnostic.Prefix+string(failure))
		os.Exit(1)
	}
}
