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

// TestXValidationMessagesAreWithinCap parses both CRD sets and fails on any
// x-kubernetes-validations message over 200 Unicode characters.
func TestXValidationMessagesAreWithinCap(t *testing.T) {
	crdDirs := []string{
		filepath.Join(repoRoot, "config", "crd"),
		filepath.Join(repoRoot, "charts", "assayd", "crds"),
	}

	var total int
	var violations []string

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
			total += len(msgs)
			for _, m := range msgs {
				runeCount := utf8.RuneCountInString(m.message)
				if runeCount > messageCapRunes {
					violations = append(violations, m.path+": "+
						strings.TrimPrefix(path, repoRoot+"/")+
						" ("+strconv.Itoa(runeCount)+" chars)")
				}
			}
		}
	}

	// Vacuity guard: fail if no rules were found, so a broken parser cannot pass.
	if total == 0 {
		t.Fatal("no x-kubernetes-validations rules found in any CRD; the walker is broken")
	}
	t.Logf("checked %d x-kubernetes-validations messages across both CRD sets", total)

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
