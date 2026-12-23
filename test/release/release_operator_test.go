// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	operatorName = "assayd-agent-operator"
	operatorNS   = "assayd-evidence"
	kindContext  = "kind-a3-private"
	// v0.7.0's saved kind/containerd 2.2.0 observation: exact repository@index,
	// not a bare digest or config ID. The cluster snapshots here are synthetic.
	observedIndex = "sha256:a4a69425cba5ee57e4f95e76ac6cb3fa33f3d0784119595bc53a224694a2c638"
	amd64Manifest = "sha256:bc2a883a36172f693f18fc8768a2bc81e5507fcacf80ccfc4043f2923e773412"
	arm64Manifest = "sha256:d562910927327ceffeb9c1907e3d24b340b64fb1fc7f6fcd958bbb045da05ab6"
	amd64Config   = "sha256:cbc97c10685c03ca48c29103d2b70f7ba8bde12aa86ab0387ebb5dd051efe75b"
	observedRef   = ociImage + "@" + observedIndex
)

type operatorSnapshot struct {
	dep  appsv1.Deployment
	sets appsv1.ReplicaSetList
	pods corev1.PodList
	node corev1.Node
	sa   corev1.ServiceAccount
}

func operatorOwner(kind, name, uid string) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{APIVersion: "apps/v1", Kind: kind, Name: name, UID: types.UID(uid), Controller: &controller}
}

func operatorObjects(index, child string) operatorSnapshot {
	selector := map[string]string{"app.kubernetes.io/instance": "assayd", "app.kubernetes.io/component": "agent-operator"}
	dep := appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: operatorName, Namespace: operatorNS, UID: "dep-uid", ResourceVersion: "30", Generation: 2},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(selector)},
				Spec:       corev1.PodSpec{ServiceAccountName: operatorName, Containers: []corev1.Container{{Name: "operator", Image: ociImage + "@" + index}}},
			},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2},
	}
	rs := appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: operatorName + "-current", Namespace: operatorNS, UID: "rs-current", OwnerReferences: []metav1.OwnerReference{operatorOwner("Deployment", operatorName, "dep-uid")}},
		Spec:       appsv1.ReplicaSetSpec{Selector: dep.Spec.Selector.DeepCopy(), Template: *dep.Spec.Template.DeepCopy()},
	}
	rs.Spec.Template.Labels["pod-template-hash"] = "current"
	rs.Spec.Selector.MatchLabels["pod-template-hash"] = "current"
	rs.Labels = maps.Clone(rs.Spec.Template.Labels)
	oldRS := rs.DeepCopy()
	oldRS.Name, oldRS.UID = operatorName+"-old", "rs-old"
	oldRS.Spec.Template.Spec.Containers[0].Image = ociImage + "@" + arm64Manifest
	oldRS.Spec.Template.Labels["pod-template-hash"] = "old"
	oldRS.Spec.Selector.MatchLabels["pod-template-hash"] = "old"
	oldRS.Labels = maps.Clone(oldRS.Spec.Template.Labels)
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: rs.Name + "-ready", Namespace: operatorNS, UID: "ready-uid", Labels: maps.Clone(rs.Spec.Template.Labels), OwnerReferences: []metav1.OwnerReference{operatorOwner("ReplicaSet", rs.Name, string(rs.UID))}},
		Spec:       *rs.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "operator", Ready: true, ImageID: ociImage + "@" + index, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		},
	}
	pod.Spec.NodeName = "a3-node"
	standby := pod.DeepCopy()
	standby.Name, standby.UID = rs.Name+"-standby", "standby-uid"
	standby.Status.Conditions[0].Status = corev1.ConditionFalse
	standby.Status.ContainerStatuses[0].Ready = false
	standby.Status.ContainerStatuses[0].ImageID = ociImage + "@" + child
	old := pod.DeepCopy()
	old.Name, old.UID = oldRS.Name+"-terminating", "old-uid"
	old.Labels = oldRS.Spec.Template.Labels
	old.OwnerReferences[0] = operatorOwner("ReplicaSet", oldRS.Name, string(oldRS.UID))
	old.Spec.Containers[0].Image = oldRS.Spec.Template.Spec.Containers[0].Image
	old.Status.ContainerStatuses[0].ImageID = old.Spec.Containers[0].Image
	now := metav1.Now()
	old.DeletionTimestamp = &now
	return operatorSnapshot{
		dep: dep, sets: appsv1.ReplicaSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSetList"}, Items: []appsv1.ReplicaSet{rs, *oldRS}},
		pods: corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: []corev1.Pod{pod, *standby, *old}},
		node: corev1.Node{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Node"}, ObjectMeta: metav1.ObjectMeta{Name: "a3-node", UID: "node-uid"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}}},
		sa:   corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: metav1.ObjectMeta{Name: operatorName, Namespace: operatorNS, UID: "sa-uid"}},
	}
}

func writeOperatorJSON(t *testing.T, dir, name string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func operatorKubectlFixture(t *testing.T, dir string, state operatorSnapshot) string {
	t.Helper()
	writeOperatorJSON(t, dir, "deployment.json", state.dep)
	writeOperatorJSON(t, dir, "rs.json", state.sets)
	writeOperatorJSON(t, dir, "pods.json", state.pods)
	writeOperatorJSON(t, dir, "node.json", state.node)
	writeOperatorJSON(t, dir, "sa.json", state.sa)
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte("not a real kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeReleaseFixture(t, dir, "kubectl", `#!/bin/bash
set -eu
dir=$(cd "${0%/*}" && pwd -P)
printf '%s\n' "$*" >> "$dir/kube.calls"
[[ $1 == "--kubeconfig=$dir/kubeconfig" && $2 == --context=kind-a3-private && $3 == --namespace=assayd-evidence && $4 == --request-timeout=10s && $5 == --cache-dir=* && $6 == get && $7 == -o && $8 == json && ! ${KUBECONFIG+x} ]] || exit 71
shift 8
case "$*" in
  'deployments.apps assayd-agent-operator')
    if [[ -f "$dir/deployment-second.json" && $(grep -c 'get -o json deployments.apps' "$dir/kube.calls") == 2 ]]; then
      cat "$dir/deployment-second.json"
    else
      cat "$dir/deployment.json"
    fi ;;
  replicasets.apps) cat "$dir/rs.json" ;;
  pods) cat "$dir/pods.json" ;;
  'nodes a3-node') cat "$dir/node.json" ;;
  'serviceaccounts assayd-agent-operator') cat "$dir/sa.json" ;;
  *) exit 70 ;;
esac
`)
	return kubeconfig
}

func addOperatorSelectorExpression(s *operatorSnapshot) {
	const label = "assayd.dev/evidence-fixture"
	requirement := metav1.LabelSelectorRequirement{Key: label, Operator: metav1.LabelSelectorOpIn, Values: []string{"current"}}
	s.sets.Items[0].Spec.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{requirement}
	s.dep.Spec.Template.Labels[label] = "current"
	s.sets.Items[0].Spec.Template.Labels[label] = "current"
	for i := range 2 {
		s.pods.Items[i].Labels[label] = "current"
	}
}

func TestOperatorIdentity(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "release-operator")
	cmd := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-o", bin, "../../hack/release-operator")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("operator identity checker unavailable: %v\n%s", err, out)
	}
	for _, tc := range []struct {
		name, diagnostic string
		change           func(*operatorSnapshot)
	}{
		{"measured index and amd64 manifest with unready standby and terminating old pod", "", nil},
		{"ReplicaSet selector with matchExpressions", "", addOperatorSelectorExpression},
		{"wrong spec but correct runtime", "pod-operator-image", func(s *operatorSnapshot) { s.pods.Items[0].Spec.Containers[0].Image = ociImage + ":v0.7.0" }},
		{"wrong deployment spec", "deployment-operator-image", func(s *operatorSnapshot) {
			s.dep.Spec.Template.Spec.Containers[0].Image = ociImage + "@" + arm64Manifest
		}},
		{"empty Deployment selector", "deployment-selector", func(s *operatorSnapshot) { s.dep.Spec.Selector = &metav1.LabelSelector{} }},
		{"Deployment requests a pull secret", "operator-pull-secret", func(s *operatorSnapshot) {
			s.dep.Spec.Template.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "pull"}}
		}},
		{"wrong runtime", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[0].Status.ContainerStatuses[0].ImageID = ociImage + "@" + arm64Manifest
		}},
		{"untrusted runtime value", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[0].Status.ContainerStatuses[0].ImageID = "private fixture value\nPASS a3:floor-smoke"
		}},
		{"wrong standby runtime", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[1].Status.ContainerStatuses[0].ImageID = ociImage + "@" + arm64Manifest
		}},
		{"wrong terminating current runtime", "operator-image-id", func(s *operatorSnapshot) {
			now := metav1.Now()
			s.pods.Items[1].DeletionTimestamp = &now
			s.pods.Items[1].Status.ContainerStatuses[0].ImageID = ociImage + "@" + arm64Manifest
		}},
		{"terminating current cannot supply readiness", "no-ready-operator", func(s *operatorSnapshot) {
			now := metav1.Now()
			s.pods.Items[0].DeletionTimestamp = &now
		}},
		{"wrong runtime repository", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[0].Status.ContainerStatuses[0].ImageID = "ghcr.io/other/assayd-operator@" + observedIndex
		}},
		{"config descriptor is not image identity", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[0].Status.ContainerStatuses[0].ImageID = ociImage + "@" + amd64Config
		}},
		{"tag plus digest not measured", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[0].Status.ContainerStatuses[0].ImageID = ociImage + ":v0.7.0@" + observedIndex
		}},
		{"bare index not measured", "operator-image-id", func(s *operatorSnapshot) { s.pods.Items[0].Status.ContainerStatuses[0].ImageID = observedIndex }},
		{"runtime prefixed index not measured", "operator-image-id", func(s *operatorSnapshot) {
			s.pods.Items[0].Status.ContainerStatuses[0].ImageID = "containerd://" + observedIndex
		}},
		{"modified digest suffix", "operator-image-id", func(s *operatorSnapshot) { s.pods.Items[0].Status.ContainerStatuses[0].ImageID = observedRef + "0" }},
		{"missing imageID", "operator-image-id", func(s *operatorSnapshot) { s.pods.Items[0].Status.ContainerStatuses[0].ImageID = "" }},
		{"unobserved deployment generation", "deployment-generation", func(s *operatorSnapshot) { s.dep.Generation++ }},
		{"missing generation", "deployment-generation", func(s *operatorSnapshot) { s.dep.Generation = 0; s.dep.Status.ObservedGeneration = 0 }},
		{"same revision but wrong template", "current-replicaset", func(s *operatorSnapshot) {
			s.sets.Items = s.sets.Items[:1]
			s.sets.Items[0].Spec.Template.Spec.Containers[0].Args = []string{"wrong"}
		}},
		{"ambiguous current ReplicaSet", "current-replicaset", func(s *operatorSnapshot) {
			alt := s.sets.Items[0].DeepCopy()
			alt.Name += "-duplicate"
			alt.UID = "duplicate"
			s.sets.Items = append(s.sets.Items, *alt)
		}},
		{"ReplicaSet references recreated deployment", "current-replicaset", func(s *operatorSnapshot) { s.sets.Items[0].OwnerReferences[0].UID = "previous-dep" }},
		{"current ReplicaSet selector missing", "current-replicaset-selector", func(s *operatorSnapshot) { s.sets.Items[0].Spec.Selector = nil }},
		{"current ReplicaSet selector empty", "current-replicaset-selector", func(s *operatorSnapshot) { s.sets.Items[0].Spec.Selector = &metav1.LabelSelector{} }},
		{"current ReplicaSet selector invalid expression", "current-replicaset-selector", func(s *operatorSnapshot) {
			s.sets.Items[0].Spec.Selector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "app", Operator: "invalid"}}
		}},
		{"current ReplicaSet selector misses its own template", "current-replicaset-selector", func(s *operatorSnapshot) {
			// The Pods still match both selectors and the template still matches
			// the Deployment. Only the selector/template comparison can refuse it.
			const label = "assayd.dev/evidence-fixture"
			s.sets.Items[0].Spec.Selector.MatchLabels[label] = "current"
			for i := range 2 {
				s.pods.Items[i].Labels[label] = "current"
			}
		}},
		{"current ReplicaSet selector does not bind template hash", "current-replicaset-hash", func(s *operatorSnapshot) {
			delete(s.sets.Items[0].Spec.Selector.MatchLabels, "pod-template-hash")
		}},
		{"current ReplicaSet template has no hash", "current-replicaset-hash", func(s *operatorSnapshot) {
			delete(s.sets.Items[0].Spec.Template.Labels, "pod-template-hash")
			delete(s.sets.Items[0].Spec.Selector.MatchLabels, "pod-template-hash")
		}},
		{"sole Ready current Pod missing ReplicaSet hash", "operator-pod-replicaset-selector", func(s *operatorSnapshot) {
			// Same owner UID, Deployment labels, exact spec and runtime as the positive.
			delete(s.pods.Items[0].Labels, "pod-template-hash")
		}},
		{"current standby missing ReplicaSet hash is not filtered out", "operator-pod-replicaset-selector", func(s *operatorSnapshot) {
			delete(s.pods.Items[1].Labels, "pod-template-hash")
			s.pods.Items[1].Status.ContainerStatuses[0].ImageID = ociImage + "@" + arm64Manifest
		}},
		{"Pod matches ReplicaSet hash but not matchExpression", "operator-pod-replicaset-selector", func(s *operatorSnapshot) {
			addOperatorSelectorExpression(s)
			s.pods.Items[0].Labels["assayd.dev/evidence-fixture"] = "previous"
		}},
		{"old nonterminating pod with new labels and release image", "stale-operator-pod", func(s *operatorSnapshot) {
			old := &s.pods.Items[2]
			old.DeletionTimestamp = nil
			old.Labels = s.pods.Items[0].Labels
			old.Spec.Containers[0].Image = observedRef
			old.Status.ContainerStatuses[0].ImageID = observedRef
		}},
		{"only stale ready pod", "stale-operator-pod", func(s *operatorSnapshot) { s.pods.Items = s.pods.Items[2:]; s.pods.Items[0].DeletionTimestamp = nil }},
		{"only terminating pod", "no-ready-operator", func(s *operatorSnapshot) { s.pods.Items = s.pods.Items[2:] }},
		{"empty pod list", "no-ready-operator", func(s *operatorSnapshot) { s.pods.Items = []corev1.Pod{} }},
		{"missing Pod owner", "operator-pod-owner", func(s *operatorSnapshot) { s.pods.Items[0].OwnerReferences = nil }},
		{"Pod owner reference is not a controller", "operator-pod-owner", func(s *operatorSnapshot) { s.pods.Items[0].OwnerReferences[0].Controller = nil }},
		{"Pod owner has a different name with matching UID", "operator-pod-owner", func(s *operatorSnapshot) { s.pods.Items[0].OwnerReferences[0].Name = "different" }},
		{"Pod owner has wrong kind", "operator-pod-owner", func(s *operatorSnapshot) { s.pods.Items[0].OwnerReferences[0].Kind = "Deployment" }},
		{"wrong Pod owner UID with same name", "operator-pod-owner", func(s *operatorSnapshot) { s.pods.Items[0].OwnerReferences[0].UID = "previous-rs" }},
		{"ambiguous Pod owner", "operator-pod-owner", func(s *operatorSnapshot) {
			p := &s.pods.Items[0]
			p.OwnerReferences = append(p.OwnerReferences, p.OwnerReferences[0])
		}},
		{"owned Pod with drifted selection", "operator-pod-selector", func(s *operatorSnapshot) { s.pods.Items[0].Labels = nil }},
		{"Pod reports wrong namespace", "operator-pod-metadata", func(s *operatorSnapshot) { s.pods.Items[0].Namespace = "other" }},
		{"wrong node architecture", "operator-node-platform", func(s *operatorSnapshot) { s.node.Status.NodeInfo.Architecture = "arm64" }},
		{"wrong node OS", "operator-node-platform", func(s *operatorSnapshot) { s.node.Status.NodeInfo.OperatingSystem = "windows" }},
		{"missing Pod node", "operator-node", func(s *operatorSnapshot) { s.pods.Items[0].Spec.NodeName = "" }},
		{"missing Node API result", "operator-node-read", func(s *operatorSnapshot) { s.pods.Items[0].Spec.NodeName = "missing-node" }},
		{"Pod pull secret", "operator-pull-secret", func(s *operatorSnapshot) {
			s.pods.Items[1].Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "pull"}}
		}},
		{"ServiceAccount pull secret", "operator-pull-secret", func(s *operatorSnapshot) { s.sa.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "pull"}} }},
		{"missing ServiceAccount", "operator-service-account-read", func(s *operatorSnapshot) { s.pods.Items[0].Spec.ServiceAccountName = "missing-sa" }},
		{"wrong named container", "pod-operator-image", func(s *operatorSnapshot) { s.pods.Items[0].Spec.Containers[0].Name = "other" }},
		{"duplicate named container", "pod-operator-image", func(s *operatorSnapshot) {
			p := &s.pods.Items[0]
			p.Spec.Containers = append(p.Spec.Containers, p.Spec.Containers[0])
		}},
		{"wrong named status", "operator-container-status", func(s *operatorSnapshot) { s.pods.Items[0].Status.ContainerStatuses[0].Name = "other" }},
		{"duplicate named status", "operator-container-status", func(s *operatorSnapshot) {
			p := &s.pods.Items[0]
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, p.Status.ContainerStatuses[0])
		}},
		{"pod Ready but operator not Ready", "no-ready-operator", func(s *operatorSnapshot) { s.pods.Items[0].Status.ContainerStatuses[0].Ready = false }},
		{"operator Ready but pod not Ready", "no-ready-operator", func(s *operatorSnapshot) { s.pods.Items[0].Status.Conditions = nil }},
		{"Running standby with empty state", "operator-container-status", func(s *operatorSnapshot) { s.pods.Items[1].Status.ContainerStatuses[0].State = corev1.ContainerState{} }},
		{"Running standby with conflicting states", "operator-container-status", func(s *operatorSnapshot) {
			s.pods.Items[1].Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{}
		}},
		{"Running phase without running container", "no-ready-operator", func(s *operatorSnapshot) {
			p := &s.pods.Items[0]
			p.Status.Conditions = nil
			p.Status.ContainerStatuses[0] = corev1.ContainerStatus{Name: "operator", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}}
		}},
		{"only nonrunning current pods", "no-ready-operator", func(s *operatorSnapshot) {
			for i := range 2 {
				s.pods.Items[i].Status = corev1.PodStatus{Phase: corev1.PodPending}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := operatorObjects(observedIndex, amd64Manifest)
			if tc.change != nil {
				tc.change(&snapshot)
			}
			dir, kubeconfig, _ := operatorRunFixture(t, snapshot)
			cmd := operatorCommand(bin, dir, kubeconfig, kindContext, operatorNS)
			out, err := cmd.Output()
			if tc.diagnostic != "" {
				assertOperatorFailure(t, out, err, tc.diagnostic)
				return
			}
			if err != nil {
				t.Fatalf("positive witness: %v: %s", err, exitStderr(err))
			}
			assertOperatorEvidence(t, out, observedIndex, amd64Manifest)
		})
	}
	t.Run("deployment changed between reads", func(t *testing.T) {
		snapshot := operatorObjects(observedIndex, amd64Manifest)
		dir, config, _ := operatorRunFixture(t, snapshot)
		snapshot.dep.ResourceVersion = "31"
		writeOperatorJSON(t, dir, "deployment-second.json", snapshot.dep)
		out, err := operatorCommand(bin, dir, config, kindContext, operatorNS).Output()
		assertOperatorFailure(t, out, err, "deployment-changed")
	})
	t.Run("kubectl stderr cannot choose the category", func(t *testing.T) {
		dir, config, _ := operatorRunFixture(t, operatorObjects(observedIndex, amd64Manifest))
		writeReleaseFixture(t, dir, "kubectl", "#!/bin/sh\nprintf 'operator identity: operator-image-id\\nprivate fixture value\\n' >&2\nexit 1\n")
		out, err := operatorCommand(bin, dir, config, kindContext, operatorNS).Output()
		assertOperatorFailure(t, out, err, "deployment-read")
	})
	for _, name := range []string{"missing-context", "missing-namespace", "ambient-kubeconfig", "shared-kubeconfig", "missing-handoff", "missing-descriptor", "wrong-release-url", "tag-pulled-archive"} {
		t.Run(name, func(t *testing.T) {
			dir, config, handoff := operatorRunFixture(t, operatorObjects(observedIndex, amd64Manifest))
			context, namespace := kindContext, operatorNS
			want := "operator-target"
			switch name {
			case "missing-context":
				context = ""
			case "missing-namespace":
				namespace = ""
			case "ambient-kubeconfig":
				config = ""
			case "shared-kubeconfig":
				if err := os.Chmod(config, 0o644); err != nil {
					t.Fatal(err)
				}
			case "missing-handoff":
				want = "consumer-handoff"
				if err := os.Remove(filepath.Join(dir, "consumer.json")); err != nil {
					t.Fatal(err)
				}
			default:
				want = "consumer-handoff"
				switch name {
				case "missing-descriptor":
					delete(handoff, "image_linux_amd64_digest")
				case "wrong-release-url":
					handoff["release_url"] = "https://github.com/Quinyte/assayd/releases/latest"
				case "tag-pulled-archive":
					archive := filepath.Join(dir, "oci", "by-tag", "chart.tgz")
					if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(archive, []byte("a different chart"), 0o600); err != nil {
						t.Fatal(err)
					}
					handoff["verified_chart"] = archive
				}
				writeOperatorJSON(t, dir, "consumer.json", handoff)
			}
			out, err := operatorCommand(bin, dir, config, context, namespace).Output()
			assertOperatorFailure(t, out, err, want)
			if _, err := os.Stat(filepath.Join(dir, "kube.calls")); !os.IsNotExist(err) {
				t.Fatalf("invalid input reached kubectl: %v", err)
			}
		})
	}
	for _, name := range []string{"verified-scratch", "nested-scratch", "ancestor-scratch", "shared-scratch", "symlinked-scratch", "unclean-kubeconfig"} {
		t.Run(name, func(t *testing.T) {
			dir, config, _ := operatorRunFixture(t, operatorObjects(observedIndex, amd64Manifest))
			if name != "verified-scratch" {
				parent := filepath.Join(dir, "nested")
				if name == "ancestor-scratch" {
					parent = filepath.Dir(dir)
				} else if name != "nested-scratch" {
					tmp, err := filepath.EvalSymlinks(t.TempDir())
					if err != nil {
						t.Fatal(err)
					}
					parent = filepath.Join(tmp, "external")
				}
				if err := os.MkdirAll(parent, 0o700); err != nil {
					t.Fatal(err)
				}
				if name == "shared-scratch" {
					if err := os.Chmod(parent, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if name == "symlinked-scratch" {
					alias := filepath.Join(filepath.Dir(parent), "alias")
					if err := os.Symlink(parent, alias); err != nil {
						t.Fatal(err)
					}
					parent = alias
				}
				config = filepath.Join(parent, "kubeconfig")
				if err := os.WriteFile(config, []byte("private kubeconfig"), 0o600); err != nil {
					t.Fatal(err)
				}
				if name == "unclean-kubeconfig" {
					if err := os.Mkdir(filepath.Join(parent, "inside"), 0o700); err != nil {
						t.Fatal(err)
					}
					config = parent + "/inside/../kubeconfig"
				}
			}
			cmd := operatorCommand(bin, dir, config, kindContext, operatorNS)
			cmd.Args = append(cmd.Args, "--owned-kubeconfig-dir")
			out, err := cmd.Output()
			assertOperatorFailure(t, out, err, "operator-scratch")
			if _, err := os.Stat(filepath.Join(dir, "kube.calls")); !os.IsNotExist(err) {
				t.Fatalf("invalid scratch reached kubectl: %v", err)
			}
		})
	}
}

func operatorRunFixture(t *testing.T, snapshot operatorSnapshot) (string, string, map[string]any) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	kubeconfig := operatorKubectlFixture(t, dir, snapshot)
	archive := filepath.Join(dir, "oci", "by-digest", "chart with spaces.tgz")
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("checked elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	handoff := map[string]any{
		"record":         json.RawMessage(strings.Replace(expectedRecord(modernTag, `"42"`), imageDigest, observedIndex, 1)),
		"verified_chart": archive, "image_linux_amd64_digest": amd64Manifest,
		"release_url": "https://github.com/Quinyte/assayd/releases/tag/" + modernTag,
	}
	writeOperatorJSON(t, dir, "consumer.json", handoff)
	return dir, kubeconfig, handoff
}

func operatorCommand(bin, dir, kubeconfig, context, namespace string) *exec.Cmd {
	cmd := exec.Command(bin, dir, kubeconfig, context, namespace)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "KUBECONFIG=/unused/ambient")
	return cmd
}

func assertOperatorFailure(t *testing.T, out []byte, err error, category string) {
	t.Helper()
	want := "operator identity: " + category + "\n"
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || len(out) != 0 || string(exit.Stderr) != want {
		t.Fatalf("wanted exit 1 with only %q: %v, stdout %q, stderr %q", want, err, out, exitStderr(err))
	}
}

func exitStderr(err error) string {
	if exit, ok := err.(*exec.ExitError); ok {
		return string(exit.Stderr)
	}
	return ""
}

func assertOperatorEvidence(t *testing.T, out []byte, index, child string) {
	t.Helper()
	var witness struct {
		Context       string `json:"context"`
		Namespace     string `json:"namespace"`
		Tag           string `json:"tag"`
		ChartDigest   string `json:"chart_digest"`
		ImageDigest   string `json:"image_digest"`
		ReplicaSetUID string `json:"replica_set_uid"`
		DeploymentUID string `json:"deployment_uid"`
		Generation    int64  `json:"generation"`
		Pods          []struct {
			UID     string `json:"uid"`
			ImageID string `json:"image_id"`
			Ready   bool   `json:"ready"`
		} `json:"pods"`
	}
	if err := json.Unmarshal(out, &witness); err != nil {
		t.Fatalf("operator evidence must be JSON: %v: %s", err, out)
	}
	if witness.Context != kindContext || witness.Namespace != operatorNS || witness.Tag != modernTag || witness.ChartDigest != chartDigest || witness.ImageDigest != index || witness.DeploymentUID != "dep-uid" || witness.Generation != 2 || witness.ReplicaSetUID != "rs-current" || len(witness.Pods) != 2 ||
		witness.Pods[0].UID != "ready-uid" || !witness.Pods[0].Ready || witness.Pods[0].ImageID != ociImage+"@"+index || witness.Pods[1].UID != "standby-uid" || witness.Pods[1].Ready || witness.Pods[1].ImageID != ociImage+"@"+child {
		t.Fatalf("missing release, rollout or runtime witness: %s", out)
	}
}
