// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

// The callers list by the UID and tool labels already; this function decides
// what may be deleted, so it holds without them.
func TestIsToolMaterialNeedsEveryLabelAndTheName(t *testing.T) {
	agent := &assaydv1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid"}}
	for name, tc := range map[string]struct {
		change func(*corev1.ConfigMap)
		want   bool
	}{
		"its own":           {func(*corev1.ConfigMap) {}, true},
		"another UID":       {func(cm *corev1.ConfigMap) { cm.Labels[MaterialAgentUIDLabel] = "other" }, false},
		"no tool label":     {func(cm *corev1.ConfigMap) { delete(cm.Labels, ToolMaterialLabel) }, false},
		"another revision":  {func(cm *corev1.ConfigMap) { cm.Labels[MaterialRevisionLabel] = "rev2" }, false},
		"another name":      {func(cm *corev1.ConfigMap) { cm.Name = "victim" }, false},
		"another namespace": {func(cm *corev1.ConfigMap) { cm.Name = ToolMaterialName("a", "ns2", "rev1") }, false},
	} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ToolMaterialName("a", "ns", "rev1"), Labels: map[string]string{
			MaterialAgentUIDLabel: "uid", MaterialRevisionLabel: "rev1", ToolMaterialLabel: "true"}}}
		tc.change(cm)
		if got := isToolMaterial(agent, cm); got != tc.want {
			t.Errorf("%s: isToolMaterial = %v, want %v", name, got, tc.want)
		}
	}
}
