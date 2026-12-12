// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"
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
	user, errMsg := finalStageUser(string(b))
	if errMsg != "" {
		t.Fatal(errMsg)
	}
	if user == "" {
		t.Fatal("the final stage declares no USER. runAsNonRoot is enforced by comparing " +
			"the image's user to root, and a missing USER defaults to root.")
	}
	uid := strings.Split(user, ":")[0]
	if strings.EqualFold(uid, "root") {
		t.Errorf("the final stage's USER is %q. runAsNonRoot will reject this image at admission.", uid)
	}
	n, err := strconv.ParseUint(uid, 10, 32)
	if err != nil {
		t.Errorf("the final stage's USER %q is not numeric. runAsNonRoot is enforced by "+
			"comparing the image's user to root, and a username the kubelet cannot resolve "+
			"to a UID fails at admission rather than at build.", uid)
	} else if n == 0 {
		t.Error("the final stage's USER is UID 0 (root). runAsNonRoot will reject this image at admission.")
	}
}

// finalStageUser parses a Dockerfile at instruction level and returns the
// effective USER of the final stage, or "" if none, or an error message if
// any stage uses heredoc syntax (which this parser does not handle). It drops
// comment and blank lines, as BuildKit does inside a continued instruction,
// refuses a BOM, \r, control characters and non-ASCII whitespace,
// joins a line ending in a single backslash to the next (as BuildKit does),
// refuses a `# escape=` directive, and treats keywords case-insensitively.
func finalStageUser(content string) (user string, errMsg string) {
	// Drop comment and blank lines BEFORE joining continuations: a comment
	// ending in \ is not continued, and BuildKit skips blank lines inside a
	// continued instruction, so `USER \`, a blank line, then `0:0` is USER 0:0.
	// This reader handles plain text with LF line endings. Characters that
	// BuildKit's lexer treats specially (a BOM, \r, other control characters,
	// Unicode whitespace beyond space and tab) are refused rather than
	// emulated. Other non-ASCII, such as an em dash in a comment, is fine.
	for i, r := range content {
		if r == '\t' || r == '\n' || r == ' ' {
			continue
		}
		if r == '\uFEFF' || unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", fmt.Sprintf("character %U at byte %d: this check reads only plain text "+
				"with LF line endings", r, i)
		}
	}
	// A parser directive can change the escape character; refuse rather than
	// guess what continues a line.
	if regexp.MustCompile(`(?im)^\s*#\s*escape\s*=`).MatchString(content) {
		return "", "`# escape=` directive found: this check assumes `\\` continues a line"
	}
	var instructions []string
	pending := ""
	for _, line := range strings.Split(content, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		// As BuildKit reads it: a line continues when it ends in a backslash
		// (ignoring trailing spaces, tabs and \r) that is NOT itself preceded
		// by a backslash, whatever the count; `\\` and `\\\` end the line.
		body := strings.TrimRight(line, " \t")
		if strings.HasSuffix(body, "\\") && !strings.HasSuffix(body, "\\\\") {
			pending += body[:len(body)-1]
			continue
		}
		instructions = append(instructions, pending+body)
		pending = ""
	}
	if pending != "" {
		instructions = append(instructions, pending)
	}
	joined := strings.Join(instructions, "\n")

	for _, line := range strings.Split(joined, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		kw := strings.ToUpper(fields[0])
		if kw == "FROM" {
			user = "" // each FROM starts a new stage; the last one is final
		} else if strings.Contains(line, "<<") {
			// A heredoc body is not instructions, and recognising every
			// delimiter form BuildKit accepts is a parser's job. None of our
			// Dockerfiles use one, so any `<<` in any stage is refused.
			return "", "`<<` (heredoc) found: this check does not parse heredocs, in any stage"
		}
		if kw == "USER" && len(fields) >= 2 {
			user = fields[1]
		}
	}
	return user, ""
}

// Every image this repository builds runs on the distroless `:nonroot` base,
// written as tag AND digest: the digest pins the bytes, and the tag is what
// Dependabot tracks. With a digest alone Dependabot resolved `:latest`, which
// runs as root, and proposed it for all three (#258–#260).
func TestRuntimeBasesTrackTheNonrootTag(t *testing.T) {
	want := regexp.MustCompile(`^gcr\.io/distroless/static-debian12:nonroot@sha256:[0-9a-f]{64}$`)
	from := regexp.MustCompile(`(?m)^FROM\s+(\S+)`)
	var digests []string
	for _, f := range []string{"../../Dockerfile", "../../test/responder/Dockerfile", "../../test/mcpserver/Dockerfile"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		matches := from.FindAllStringSubmatch(string(b), -1)
		if len(matches) == 0 {
			t.Fatalf("%s has no FROM line", f)
		}
		final := matches[len(matches)-1][1]
		if !want.MatchString(final) {
			t.Errorf("%s: the runtime base is %q, want gcr.io/distroless/static-debian12:nonroot@sha256:<digest>", f, final)
			continue
		}
		digests = append(digests, final)
	}
	for _, d := range digests[1:] {
		if d != digests[0] {
			t.Errorf("the three runtime bases differ (%v); bump them together", digests)
			break
		}
	}
}
