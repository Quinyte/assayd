// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package docs

import (
	"os"
	"path/filepath"
	"regexp"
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

// budgetException defines the one rule that may exceed the cap. It is specified
// verbatim in frozen design 03 §3.1 (ADR-0036 froze designs 03 and 16), so it
// cannot be shortened without amending a frozen design. The exception is keyed
// on the Agent CRD's spec schema location, the CEL rule, and the exact message.
var budgetException = struct {
	crd     string         // CRD metadata.name
	path    *regexp.Regexp // the Agent spec's own rules; only the rule index may vary
	rule    string         // CEL rule
	message string         // exact message
}{
	crd:  "agents.assayd.dev",
	path: regexp.MustCompile(`^spec\.versions\[0\]\.schema\.openAPIV3Schema\.properties\.spec\.x-kubernetes-validations\[[0-9]+\]$`),
	rule: "!has(self.budget)",
	message: "spec.budget is not enforced yet: no gateway rate limit and no spend backstop " +
		"exist (ADR-0030 step 1). Remove spec.budget; it is accepted again when design 03's " +
		"-ratelimit and design 04's spend aggregation ship.",
}

// TestXValidationMessagesAreWithinCap parses both CRD sets and fails on any
// x-kubernetes-validations message over 200 Unicode characters, except for
// the budget message which is verbatim in frozen design 03 §3.1.
func TestXValidationMessagesAreWithinCap(t *testing.T) {
	crdDirs := []string{
		filepath.Join(repoRoot, "config", "crd"),
		filepath.Join(repoRoot, "charts", "assayd", "crds"),
	}

	var violations []string
	dirCounts := make(map[string]int)
	exceptionMatchesPerDir := make(map[string]int)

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

			var meta struct {
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
			}
			if err := yaml.Unmarshal(data, &meta); err != nil {
				t.Fatalf("parse metadata of %s: %v", path, err)
			}
			rules := extractValidationRules(&doc, "")
			dirCounts[dir] += len(rules)
			for _, r := range rules {
				runeCount := utf8.RuneCountInString(r.message)
				if runeCount > messageCapRunes {
					// Check if this is the excepted budget rule: path, rule, AND message must match.
					if meta.Metadata.Name == budgetException.crd &&
						budgetException.path.MatchString(r.path) &&
						r.rule == budgetException.rule &&
						r.message == budgetException.message {
						exceptionMatchesPerDir[dir]++
						continue
					}
					violations = append(violations, r.path+": "+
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
	t.Logf("checked %d x-kubernetes-validations rules across both CRD sets", total)

	// Exception guard: the exception must match exactly once per CRD set (two total).
	// Matching text alone would let the budget message on another rule pass.
	var totalExceptionMatches int
	for _, dir := range crdDirs {
		matches := exceptionMatchesPerDir[dir]
		totalExceptionMatches += matches
		if matches != 1 {
			t.Errorf("budgetException matched %d rules in %s; want exactly 1 "+
				"(keyed on path+rule+message)", matches, dir)
		}
	}
	if totalExceptionMatches == 0 {
		t.Error("budgetException matches no rule; the exception is stale")
	}

	if len(violations) > 0 {
		t.Errorf("%d x-kubernetes-validations messages exceed %d chars (design 28):\n  %s",
			len(violations), messageCapRunes, strings.Join(violations, "\n  "))
	}
}

type validationRule struct {
	path    string
	rule    string
	message string
}

// extractValidationRules walks a YAML node tree and returns every
// x-kubernetes-validations[] entry with its rule and message.
func extractValidationRules(node *yaml.Node, path string) []validationRule {
	var out []validationRule

	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			out = append(out, extractValidationRules(child, path)...)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			val := node.Content[i+1]
			if key.Value == "x-kubernetes-validations" && val.Kind == yaml.SequenceNode {
				for j, ruleNode := range val.Content {
					if ruleNode.Kind == yaml.MappingNode {
						var rule, msg string
						for k := 0; k+1 < len(ruleNode.Content); k += 2 {
							switch ruleNode.Content[k].Value {
							case "rule":
								rule = ruleNode.Content[k+1].Value
							case "message":
								msg = ruleNode.Content[k+1].Value
							}
						}
						out = append(out, validationRule{
							path:    path + ".x-kubernetes-validations[" + strconv.Itoa(j) + "]",
							rule:    rule,
							message: msg,
						})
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
			out = append(out, extractValidationRules(val, childPath)...)
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			out = append(out, extractValidationRules(child, path+"["+strconv.Itoa(i)+"]")...)
		}
	}
	return out
}
