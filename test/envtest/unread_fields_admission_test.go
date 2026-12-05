// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package envtest

import (
	"strings"
	"testing"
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
		// An empty knowledge slice [] is normalized to null/absent by omitempty,
		// so has(self.knowledge) returns false and it is admitted — harmless,
		// since an empty list grants nothing.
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
}
