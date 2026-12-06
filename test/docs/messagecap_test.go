// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"
)

// Design 28: CRD XValidation messages are capped at 200 Unicode characters.
// The cap applies to the DECODED message field of every x-kubernetes-validations
// rule in both generated CRD sets. 200 characters is a readability choice.
const messageCapRunes = 200

// budgetMessageException is the one message that may exceed the cap. It is
// specified verbatim in frozen design 03 §3.1 (ADR-0036 froze designs 03 and
// 16), so it cannot be shortened without amending a frozen design.
const budgetMessageException = "spec.budget is not enforced yet: no gateway rate limit and no spend backstop " +
	"exist (ADR-0030 step 1). Remove spec.budget; it is accepted again when design 03's " +
	"-ratelimit and design 04's spend aggregation ship."

// TestXValidationMessagesAreWithinCap parses both CRD sets and fails on any
// x-kubernetes-validations message over 200 Unicode characters, except for
// the budget message which is verbatim in frozen design 03 §3.1.
func TestXValidationMessagesAreWithinCap(t *testing.T) {
	crdDirs := []string{
		filepath.Join(repoRoot, "config", "crd"),
		filepath.Join(repoRoot, "charts", "assayd", "crds"),
	}

	var violations []string
	exceptionMatched := false
	dirCounts := make(map[string]int)

	for _, dir := range crdDirs {
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), ".yaml") {
				continue
			}
			path := filepath.Join(dir, f.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}

			var doc yaml.Node
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}

			msgs := extractValidationMessages(&doc, "")
			dirCounts[dir] += len(msgs)
			for _, m := range msgs {
				runeCount := utf8.RuneCountInString(m.message)
				if runeCount > messageCapRunes {
					// Check if this is the excepted budget message.
					if m.message == budgetMessageException {
						exceptionMatched = true
						continue
					}
					violations = append(violations, m.path+": "+
						strings.TrimPrefix(path, repoRoot+"/")+
						" ("+strconv.Itoa(runeCount)+" chars)")
				}
			}
		}
	}

	// Per-directory vacuity guard: fail if no rules were found in either
	// directory, so a broken parser cannot pass.
	for _, dir := range crdDirs {
		if dirCounts[dir] == 0 {
			t.Fatalf("no x-kubernetes-validations rules found in %s; the walker is broken", dir)
		}
	}

	var total int
	for _, c := range dirCounts {
		total += c
	}
	t.Logf("checked %d x-kubernetes-validations messages across both CRD sets", total)

	// Stale exception guard: the exception must match at least one rule.
	if !exceptionMatched {
		t.Error("budgetMessageException matches no rule; the exception is stale and must be " +
			"removed or updated")
	}

	if len(violations) > 0 {
		t.Errorf("%d x-kubernetes-validations messages exceed %d chars (design 28):\n  %s",
			len(violations), messageCapRunes, strings.Join(violations, "\n  "))
	}
}

type validationMessage struct {
	path    string
	message string
}

// extractValidationMessages walks a YAML node tree and returns every
// x-kubernetes-validations[].message it finds.
func extractValidationMessages(node *yaml.Node, path string) []validationMessage {
	var out []validationMessage

	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			out = append(out, extractValidationMessages(child, path)...)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			val := node.Content[i+1]
			if key.Value == "x-kubernetes-validations" && val.Kind == yaml.SequenceNode {
				for j, rule := range val.Content {
					if rule.Kind == yaml.MappingNode {
						for k := 0; k+1 < len(rule.Content); k += 2 {
							if rule.Content[k].Value == "message" {
								msg := rule.Content[k+1].Value
								out = append(out, validationMessage{
									path:    path + ".x-kubernetes-validations[" + strconv.Itoa(j) + "]",
									message: msg,
								})
							}
						}
					}
				}
			}
			childPath := path
			if key.Value != "" {
				if childPath != "" {
					childPath += "."
				}
				childPath += key.Value
			}
			out = append(out, extractValidationMessages(val, childPath)...)
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			out = append(out, extractValidationMessages(child, path+"["+strconv.Itoa(i)+"]")...)
		}
	}
	return out
}
