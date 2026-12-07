// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
)

func makeTestAgent(name, namespace, uid string) *assaydv1alpha1.Agent {
	return &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID("agent-" + uid),
		},
	}
}

func makeTestConfigMap(name, agentUID, rev string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				MaterialAgentUIDLabel: agentUID,
				MaterialRevisionLabel: rev,
			},
			Annotations: map[string]string{
				MaterialDigestAnnotation: "sha256:abc123",
				MaterialSourceAnnotation: "ConfigMap.source",
			},
		},
	}
}

// Test matrix row: "ConfigMap-specific branch in GC predicate"
// Killing mutation: Reuse -env-N branch
func TestIsToolMaterial_RecognizesToolMaterialName(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	// Tool material: <agent>-<ns-hash>-<rev>-tools-0
	toolName := ToolMaterialName(agent.Name, agent.Namespace, rev)
	cm := makeTestConfigMap(toolName, string(agent.UID), rev)

	if !isToolMaterial(agent, cm) {
		t.Fatalf("isToolMaterial should recognize %q as tool material", toolName)
	}

	// Env material should NOT be recognized as tool material
	envName := MaterialName(agent.Name, rev, 0)
	cmEnv := makeTestConfigMap(envName, string(agent.UID), rev)

	if isToolMaterial(agent, cmEnv) {
		t.Fatalf("isToolMaterial should NOT recognize %q as tool material", envName)
	}
}

// Test: tool material requires correct UID label
func TestIsToolMaterial_RequiresUID(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	toolName := ToolMaterialName(agent.Name, agent.Namespace, rev)
	cm := makeTestConfigMap(toolName, "wrong-uid", rev)

	if isToolMaterial(agent, cm) {
		t.Fatal("isToolMaterial should require matching UID label")
	}
}

// Test: tool material requires revision label
func TestIsToolMaterial_RequiresRevisionLabel(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	toolName := ToolMaterialName(agent.Name, agent.Namespace, rev)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: toolName,
			Labels: map[string]string{
				MaterialAgentUIDLabel: string(agent.UID),
				// Missing MaterialRevisionLabel
			},
			Annotations: map[string]string{
				MaterialDigestAnnotation: "sha256:abc123",
			},
		},
	}

	if isToolMaterial(agent, cm) {
		t.Fatal("isToolMaterial should require revision label")
	}
}

// Test: tool material requires digest annotation
func TestIsToolMaterial_RequiresDigestAnnotation(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	toolName := ToolMaterialName(agent.Name, agent.Namespace, rev)
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: toolName,
			Labels: map[string]string{
				MaterialAgentUIDLabel: string(agent.UID),
				MaterialRevisionLabel: rev,
			},
			// Missing annotations
		},
	}

	if isToolMaterial(agent, cm) {
		t.Fatal("isToolMaterial should require digest annotation")
	}
}

// Test: env material should still be recognized by isRevisionMaterial
func TestIsRevisionMaterial_StillWorksForEnvMaterial(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	// Env material: <agent>-<rev>-env-N
	envName := MaterialName(agent.Name, rev, 0)
	cm := makeTestConfigMap(envName, string(agent.UID), rev)

	if !isRevisionMaterial(agent, cm) {
		t.Fatalf("isRevisionMaterial should recognize %q as env material", envName)
	}
}

// Test: env material is NOT recognized as tool material
func TestIsToolMaterial_RejectsEnvMaterial(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	envName := MaterialName(agent.Name, rev, 0)
	cm := makeTestConfigMap(envName, string(agent.UID), rev)

	if isToolMaterial(agent, cm) {
		t.Fatalf("isToolMaterial should NOT recognize %q as tool material", envName)
	}
}

// Test: tool material from wrong namespace is rejected
func TestIsToolMaterial_WrongNamespaceRejected(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	// Tool material with WRONG namespace hash (different namespace)
	wrongName := ToolMaterialName(agent.Name, "other-ns", rev)
	cm := makeTestConfigMap(wrongName, string(agent.UID), rev)

	if isToolMaterial(agent, cm) {
		t.Fatalf("isToolMaterial should reject tool material from wrong namespace")
	}
}

// Test: GC predicate recognizes both env and tool material
// This tests the combined predicate logic in collectRevisionMaterial
func TestGCPredicateRecognizesBothEnvAndToolMaterial(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")
	rev := "r1"

	envName := MaterialName(agent.Name, rev, 0)
	toolName := ToolMaterialName(agent.Name, agent.Namespace, rev)

	cmEnv := makeTestConfigMap(envName, string(agent.UID), rev)
	cmTool := makeTestConfigMap(toolName, string(agent.UID), rev)

	// Env material should be recognized by isRevisionMaterial only
	if !isRevisionMaterial(agent, cmEnv) {
		t.Fatal("env material should be recognized by isRevisionMaterial")
	}
	if isToolMaterial(agent, cmEnv) {
		t.Fatal("env material should NOT be recognized by isToolMaterial")
	}

	// Tool material should be recognized by isToolMaterial only
	if !isToolMaterial(agent, cmTool) {
		t.Fatal("tool material should be recognized by isToolMaterial")
	}
	if isRevisionMaterial(agent, cmTool) {
		t.Fatal("tool material should NOT be recognized by isRevisionMaterial")
	}

	// Combined predicate: both material types should pass the OR check
	// that collectRevisionMaterial uses
	combinedEnv := isRevisionMaterial(agent, cmEnv) || isToolMaterial(agent, cmEnv)
	combinedTool := isRevisionMaterial(agent, cmTool) || isToolMaterial(agent, cmTool)
	if !combinedEnv {
		t.Fatal("combined predicate should recognize env material")
	}
	if !combinedTool {
		t.Fatal("combined predicate should recognize tool material")
	}
}

// Test: a random ConfigMap is rejected by both predicates
func TestGCPredicateRejectsRandomConfigMap(t *testing.T) {
	agent := makeTestAgent("myagent", "myns", "123")

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name: "random-configmap",
			Labels: map[string]string{
				MaterialAgentUIDLabel: string(agent.UID),
				MaterialRevisionLabel: "r1",
			},
			Annotations: map[string]string{
				MaterialDigestAnnotation: "sha256:abc123",
				MaterialSourceAnnotation: "ConfigMap.source",
			},
		},
	}

	if isRevisionMaterial(agent, cm) || isToolMaterial(agent, cm) {
		t.Fatal("GC predicate should reject random ConfigMap names")
	}
}
