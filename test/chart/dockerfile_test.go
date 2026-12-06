// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The Dockerfile is supply chain too, and the rules it has to meet are the ones
// assayd imposes on the agent images it admits (ADR-0019).

func TestRuntimeBaseIsPinnedByDigest(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}

	from := regexp.MustCompile(`(?m)^FROM\s+(\S+)`)
	matches := from.FindAllStringSubmatch(string(b), -1)
	if len(matches) < 2 {
		t.Fatalf("expected a multi-stage build, found %d FROM lines", len(matches))
	}

	// The final stage is what ships, and it is the one that must be immutable:
	// a tag is rebuilt upstream, so the same source would produce different
	// bytes over time — the exact property assayd refuses to accept from agents.
	final := matches[len(matches)-1][1]
	if !strings.Contains(final, "@sha256:") {
		t.Errorf("the runtime base image %q is pinned by tag. It is rebuilt upstream, so "+
			"the same source can produce different bytes over time — which is precisely "+
			"what assayd's own admission rejects in an agent image.", final)
	}
	if strings.Contains(final, ":latest") {
		t.Errorf("the runtime base image %q floats", final)
	}
}

// The operator runs as a non-root UID and the chart asserts runAsNonRoot, so a
// base image without one would be rejected at admission — after a build that
// looked fine.
//
// This test checks the EFFECTIVE USER of the FINAL stage: the last USER
// instruction between the last FROM and EOF. UID 0 or the name `root` are
// rejected; a missing USER is rejected; and the UID must be numeric so the
// kubelet can compare it to 0.
func TestRuntimeImageRunsAsNonRoot(t *testing.T) {
	b, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	content := string(b)

	// Split by FROM to find stages. The final stage is after the last FROM.
	fromRe := regexp.MustCompile(`(?m)^FROM\s+`)
	locs := fromRe.FindAllStringIndex(content, -1)
	if len(locs) == 0 {
		t.Fatal("no FROM line found in Dockerfile")
	}
	// The final stage starts at the last FROM.
	finalStage := content[locs[len(locs)-1][0]:]

	// Find all USER instructions in the final stage. The effective user is
	// the LAST one.
	userRe := regexp.MustCompile(`(?m)^USER\s+(\S+)`)
	matches := userRe.FindAllStringSubmatch(finalStage, -1)
	if len(matches) == 0 {
		t.Fatal("the final stage declares no USER. runAsNonRoot is enforced by comparing " +
			"the image's user to root, and a missing USER defaults to root.")
	}

	// The effective user is the last USER instruction.
	effective := matches[len(matches)-1][1]

	// Extract UID (before any colon for group).
	uid := strings.Split(effective, ":")[0]

	// Reject the name "root" or UID 0.
	if uid == "root" {
		t.Error("the final stage's USER is 'root'. runAsNonRoot will reject this image at admission.")
	}
	if uid == "0" {
		t.Error("the final stage's USER is UID 0 (root). runAsNonRoot will reject this image at admission.")
	}

	// The UID should be numeric so the kubelet can verify it's not 0.
	if !regexp.MustCompile(`^\d+$`).MatchString(uid) {
		t.Errorf("the final stage's USER %q is not numeric. runAsNonRoot is enforced by "+
			"comparing the image's user to root, and a username the kubelet cannot resolve "+
			"to a UID fails at admission rather than at build.", uid)
	}
}
