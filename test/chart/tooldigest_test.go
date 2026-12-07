// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"regexp"
	"strings"
	"testing"
)

// Design 30: tool admission digest tests.
// The chart computes a canonical digest of the tool admission policies and
// passes it to the operator via --tool-admission-digest. The operator verifies
// that the live policies match this digest.

// TestToolAdmissionDigestRendered verifies that the chart renders
// --tool-admission-digest when gateway.enabled is true.
func TestToolAdmissionDigestRendered(t *testing.T) {
	docs := render(t, "--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local")

	deployment := byName(docs, "Deployment")["assayd-agent-operator"]
	if deployment == nil {
		t.Fatal("no operator Deployment rendered")
	}

	// Find the operator container's args
	containers := toList(dig(deployment, "spec", "template", "spec")["containers"])
	var args []string
	for _, c := range containers {
		cm := dig2(c)
		if cm["name"] == "operator" {
			args = toStrings(cm["args"])
			break
		}
	}
	if len(args) == 0 {
		t.Fatal("operator container has no args")
	}

	// Check for --tool-admission-digest
	var digestArg string
	for _, arg := range args {
		if strings.HasPrefix(arg, "--tool-admission-digest=") {
			digestArg = arg
			break
		}
	}
	if digestArg == "" {
		t.Fatal("operator args do not include --tool-admission-digest")
	}

	// Verify it's a valid SHA-256 hex digest (64 hex chars)
	digest := strings.TrimPrefix(digestArg, "--tool-admission-digest=")
	if matched, _ := regexp.MatchString("^[0-9a-f]{64}$", digest); !matched {
		t.Errorf("--tool-admission-digest=%q is not a valid SHA-256 hex digest", digest)
	}
}

// TestToolAdmissionDigestNotRenderedWithoutGateway verifies that the flag
// is not rendered when gateway.enabled is false.
func TestToolAdmissionDigestNotRenderedWithoutGateway(t *testing.T) {
	docs := render(t) // gateway.enabled defaults to false

	deployment := byName(docs, "Deployment")["assayd-agent-operator"]
	if deployment == nil {
		t.Fatal("no operator Deployment rendered")
	}

	containers := toList(dig(deployment, "spec", "template", "spec")["containers"])
	var args []string
	for _, c := range containers {
		cm := dig2(c)
		if cm["name"] == "operator" {
			args = toStrings(cm["args"])
			break
		}
	}

	for _, arg := range args {
		if strings.HasPrefix(arg, "--tool-admission-digest=") {
			t.Errorf("--tool-admission-digest should not be rendered when gateway.enabled=false: %s", arg)
		}
	}
}

// TestToolAdmissionDigestChangesWithBackendWriters verifies that changing
// admission.backendWriters changes the digest.
// MUTATION: ignore backendWriters in digest → this FAILS
func TestToolAdmissionDigestChangesWithBackendWriters(t *testing.T) {
	base := []string{"--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local"}

	digestFor := func(args ...string) string {
		docs := render(t, append(base, args...)...)
		deployment := byName(docs, "Deployment")["assayd-agent-operator"]
		containers := toList(dig(deployment, "spec", "template", "spec")["containers"])
		for _, c := range containers {
			cm := dig2(c)
			if cm["name"] == "operator" {
				for _, arg := range toStrings(cm["args"]) {
					if strings.HasPrefix(arg, "--tool-admission-digest=") {
						return strings.TrimPrefix(arg, "--tool-admission-digest=")
					}
				}
			}
		}
		return ""
	}

	// Default digest
	defaultDigest := digestFor()
	if defaultDigest == "" {
		t.Fatal("no digest found with default settings")
	}

	// With a custom backendWriter user
	withUserDigest := digestFor("--set", "admission.backendWriters.users={custom-user}")
	if withUserDigest == "" {
		t.Fatal("no digest found with custom backendWriter user")
	}
	if withUserDigest == defaultDigest {
		t.Error("digest did not change when admission.backendWriters.users was added")
	}

	// With a custom backendWriter group
	withGroupDigest := digestFor("--set", "admission.backendWriters.groups={custom-group}")
	if withGroupDigest == "" {
		t.Fatal("no digest found with custom backendWriter group")
	}
	if withGroupDigest == defaultDigest {
		t.Error("digest did not change when admission.backendWriters.groups was added")
	}
}

// TestToolAdmissionDigestChangesWithGatewayNamespace verifies that changing
// gateway.namespace changes the digest (because it affects matchConstraints).
// MUTATION: ignore gateway namespace in digest → this FAILS
func TestToolAdmissionDigestChangesWithGatewayNamespace(t *testing.T) {
	base := []string{"--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local"}

	digestFor := func(args ...string) string {
		docs := render(t, append(base, args...)...)
		deployment := byName(docs, "Deployment")["assayd-agent-operator"]
		containers := toList(dig(deployment, "spec", "template", "spec")["containers"])
		for _, c := range containers {
			cm := dig2(c)
			if cm["name"] == "operator" {
				for _, arg := range toStrings(cm["args"]) {
					if strings.HasPrefix(arg, "--tool-admission-digest=") {
						return strings.TrimPrefix(arg, "--tool-admission-digest=")
					}
				}
			}
		}
		return ""
	}

	// Default gateway namespace (falls back to operator namespace)
	defaultDigest := digestFor()
	if defaultDigest == "" {
		t.Fatal("no digest found with default settings")
	}

	// With explicit gateway namespace
	withNSDigest := digestFor("--set", "gateway.namespace=custom-gateway-ns")
	if withNSDigest == "" {
		t.Fatal("no digest found with custom gateway namespace")
	}
	if withNSDigest == defaultDigest {
		t.Error("digest did not change when gateway.namespace was set")
	}
}

// TestToolAdmissionDigestChangesWithHostnameSuffix verifies that changing
// gateway.hostnameSuffix changes the digest (affects toolsSuffix variable).
// MUTATION: ignore hostnameSuffix in digest → this FAILS
func TestToolAdmissionDigestChangesWithHostnameSuffix(t *testing.T) {
	base := []string{"--set", "gateway.enabled=true",
		"--set", "gateway.name=test-gw",
		"--set", "gateway.servingUrl=http://test.local"}

	digestFor := func(args ...string) string {
		docs := render(t, append(base, args...)...)
		deployment := byName(docs, "Deployment")["assayd-agent-operator"]
		containers := toList(dig(deployment, "spec", "template", "spec")["containers"])
		for _, c := range containers {
			cm := dig2(c)
			if cm["name"] == "operator" {
				for _, arg := range toStrings(cm["args"]) {
					if strings.HasPrefix(arg, "--tool-admission-digest=") {
						return strings.TrimPrefix(arg, "--tool-admission-digest=")
					}
				}
			}
		}
		return ""
	}

	// Default hostname suffix
	defaultDigest := digestFor()
	if defaultDigest == "" {
		t.Fatal("no digest found with default settings")
	}

	// With custom hostname suffix
	withSuffixDigest := digestFor("--set", "gateway.hostnameSuffix=custom.local")
	if withSuffixDigest == "" {
		t.Fatal("no digest found with custom hostname suffix")
	}
	if withSuffixDigest == defaultDigest {
		t.Error("digest did not change when gateway.hostnameSuffix was set")
	}
}
