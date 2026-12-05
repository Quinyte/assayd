// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// WS-4a: refuse spec.knowledge, spec.llm and spec.loop at admission. Each is
// classified as behaviour-surface (internal/revision/classification_test.go)
// and projects into the revision hash, but nothing beyond revision hashing
// reads them. Admitting them would let a developer believe the declaration is
// enforced while nothing applies it.
//
// The messages are LITERALS, not shared constants. They are user-facing text
// and a constant compared with itself would let a rewording pass at every
// layer at once.

const (
	knowledgeRefusedMessage = "spec.knowledge is not enforced yet: design 01's KnowledgeGraph " +
		"binding does not exist. Remove spec.knowledge."
	llmRefusedMessage = "spec.llm is not enforced yet: design 20's model routing and design " +
		"03's egress policy do not exist. Remove spec.llm."
	loopRefusedMessage = "spec.loop is not enforced yet: design 22's re-entry guard does not " +
		"exist. Remove spec.loop."
)

// TestKnowledgeLLMAndLoopAreRefusedWhileNothingEnforcesThem verifies that the
// three fields are refused at admission with the expected messages. Each is a
// no-op silent field: the developer believes the declaration does something
// and nothing applies it.
func TestKnowledgeLLMAndLoopAreRefusedWhileNothingEnforcesThem(t *testing.T) {
	for _, tc := range []struct {
		name    string
		field   string
		value   string
		message string
	}{
		{
			name:    "spec.knowledge with one binding",
			field:   "knowledge",
			value:   "[{name: policies, version: v12}]",
			message: knowledgeRefusedMessage,
		},
		{
			name:    "spec.llm with a provider",
			field:   "llm",
			value:   "{providers: [{arm: openai, model: gpt-4o}]}",
			message: llmRefusedMessage,
		},
		{
			name:    "spec.llm as an empty block",
			field:   "llm",
			value:   "{}",
			message: llmRefusedMessage,
		},
		{
			name:    "spec.loop with settings",
			field:   "loop",
			value:   "{allowReentry: true, maxVisits: 3}",
			message: loopRefusedMessage,
		},
		{
			name:    "spec.loop as an empty block",
			field:   "loop",
			value:   "{}",
			message: loopRefusedMessage,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := applyYAML(t, newNamespace(t), admissionAgent("refused", tc.field, tc.value))
			if err == nil {
				t.Fatalf("%s was admitted. Nothing enforces it — no gateway policy is compiled, "+
					"no enforcement runs — so an admitted value is a declaration the developer "+
					"believes in and nothing applies.", tc.field)
			}
			if !strings.Contains(err.Error(), tc.message) {
				t.Errorf("refused, but not with the message that names the fix.\n got: %v\nwant: %q",
					err, tc.message)
			}
		})
	}

	// Positive control: an Agent with none of these fields is admitted.
	t.Run("admitted/no refused fields", func(t *testing.T) {
		ns := newNamespace(t)
		if _, err := applyYAML(t, ns, admissionAgent("plain", "", "")); err != nil {
			t.Fatalf("an Agent with no refused fields must be admitted: %v", err)
		}
	})

	// An explicit empty slice knowledge: [] IS refused over the wire. It is not
	// normalized to null by omitempty because the unstructured object carries
	// the field explicitly. Test with unstructured to prove this.
	t.Run("spec.knowledge as empty slice (unstructured)", func(t *testing.T) {
		ns := newNamespace(t)
		agent := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "assayd.dev/v1alpha1",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": "empty-knowledge", "namespace": ns},
			"spec": map[string]any{
				"runtime":   map[string]any{"image": admissionImage},
				"knowledge": []any{}, // Explicit empty slice
			},
		}}
		err := k8s.Create(context.Background(), agent)
		if err == nil {
			t.Fatal("an explicit empty knowledge: [] was admitted; the transition rule should refuse it")
		}
		if !strings.Contains(err.Error(), knowledgeRefusedMessage) {
			t.Errorf("refused, but not with the refusal message.\n got: %v\nwant substring: %s", err, knowledgeRefusedMessage)
		}
	})
}
