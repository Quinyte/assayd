// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-provenance checks the public SLSA v1 attestation of one expected
// assayd operator image. It does not resolve tags or choose expected inputs.
package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const (
	repository   = "https://github.com/Quinyte/assayd"
	workflowPath = ".github/workflows/release.yml"
	image        = "ghcr.io/quinyte/assayd-operator"
	issuer       = "https://token.actions.githubusercontent.com"
	cosignPin    = "v3.1.5"
	toolOutput   = 64 << 10
	probeLimit   = 2 * time.Second
)

var (
	tagPattern    = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.(0|[1-9][0-9]*))?$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type dsseEnvelope struct {
	PayloadType string `json:"payloadType"`
	Payload     []byte `json:"payload"`
	Signatures  []struct {
		KeyID string `json:"keyid"`
		Sig   []byte `json:"sig"`
	} `json:"signatures"`
}

type workflowSource struct {
	Repository string `json:"repository"`
	Path       string `json:"path"`
	Ref        string `json:"ref"`
}

// This is the shape emitted by actions/attest-build-provenance v4.2.2
// (actions/attest v4.2.1), not a policy for arbitrary SLSA producers.
type statement struct {
	Type    string `json:"_type"`
	Subject []struct {
		Name   string `json:"name"`
		Digest struct {
			SHA256 string `json:"sha256"`
		} `json:"digest"`
	} `json:"subject"`
	PredicateType string `json:"predicateType"`
	Predicate     struct {
		BuildDefinition struct {
			BuildType          string `json:"buildType"`
			ExternalParameters struct {
				Workflow workflowSource `json:"workflow"`
			} `json:"externalParameters"`
			InternalParameters struct {
				GitHub map[string]string `json:"github"`
			} `json:"internalParameters"`
			ResolvedDependencies []struct {
				URI    string `json:"uri"`
				Digest struct {
					Commit string `json:"gitCommit"`
				} `json:"digest"`
			} `json:"resolvedDependencies"`
		} `json:"buildDefinition"`
		RunDetails struct {
			Builder struct {
				ID string `json:"id"`
			} `json:"builder"`
			Metadata map[string]string `json:"metadata"`
		} `json:"runDetails"`
	} `json:"predicate"`
}

// Cosign 3.1.5 writes each verified DSSE envelope as a separate JSON value.
// Only read stdout from a successful typed verification; run bounds it to
// toolOutput bytes. JSON v2 rejects duplicate names, and the typed structs
// reject unknown members, including noncanonical case aliases.
func checkStatements(output []byte, ref, commit, digest, identity string) error {
	stream := jsontext.NewDecoder(bytes.NewReader(output))
	for i := 1; ; i++ {
		var envelope dsseEnvelope
		err := json.UnmarshalDecode(stream, &envelope, json.RejectUnknownMembers(true))
		if errors.Is(err, io.EOF) {
			if i == 1 {
				return errors.New("expected at least one verified DSSE envelope")
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("malformed verified DSSE envelope %d", i)
		}
		if err := checkStatement(envelope, ref, commit, digest, identity); err != nil {
			return fmt.Errorf("verified DSSE envelope %d: %w", i, err)
		}
	}
}

func checkStatement(envelope dsseEnvelope, ref, commit, digest, identity string) error {
	if envelope.PayloadType != "application/vnd.in-toto+json" || len(envelope.Payload) == 0 ||
		len(envelope.Signatures) != 1 || len(envelope.Signatures[0].Sig) == 0 {
		return errors.New("invalid DSSE payload or signature")
	}
	var att statement
	if err := json.Unmarshal(envelope.Payload, &att, json.RejectUnknownMembers(true)); err != nil {
		return errors.New("malformed GitHub provenance statement")
	}
	if att.Type != "https://in-toto.io/Statement/v1" || att.PredicateType != "https://slsa.dev/provenance/v1" {
		return errors.New("expected an in-toto SLSA v1 statement")
	}
	if len(att.Subject) != 1 || att.Subject[0].Name != image || att.Subject[0].Digest.SHA256 != strings.TrimPrefix(digest, "sha256:") {
		return errors.New("provenance subject does not match the expected operator image and digest")
	}
	build := att.Predicate.BuildDefinition
	if build.BuildType != "https://actions.github.io/buildtypes/workflow/v1" {
		return errors.New("unexpected provenance build type")
	}
	if build.ExternalParameters.Workflow != (workflowSource{Repository: repository, Path: workflowPath, Ref: ref}) {
		return errors.New("provenance workflow does not match the expected repository, path and ref")
	}
	deps := build.ResolvedDependencies
	if len(deps) != 1 || deps[0].URI != "git+"+repository+"@"+ref || deps[0].Digest.Commit != commit {
		return errors.New("provenance git dependency does not match the expected repository, ref and commit")
	}
	if att.Predicate.RunDetails.Builder.ID != identity {
		return errors.New("provenance builder does not match the expected workflow identity")
	}
	return nil
}

type anonymousTools struct {
	dir string
	env []string
}

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (o *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > toolOutput-o.buf.Len() {
		o.overflow = true
		return 0, errors.New("tool output limit exceeded")
	}
	return o.buf.Write(p)
}

func (t anonymousTools) run(ctx context.Context, tool string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Dir, cmd.Env = t.dir, t.env
	cmd.WaitDelay = time.Second
	// Do not expose raw registry or Cosign stderr, even on failure.
	var output boundedOutput
	cmd.Stdout = &output
	err := cmd.Run()
	if output.overflow {
		return nil, fmt.Errorf("output exceeds %d bytes", toolOutput)
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
				return nil, fmt.Errorf("terminated by signal %s", status.Signal())
			}
			return nil, fmt.Errorf("failed (exit %d)", exit.ExitCode())
		}
		return nil, errors.New("could not run tool or read its output")
	}
	return output.buf.Bytes(), nil
}

func toolPath(name string) string {
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	return path
}

func verify(tag, commit, digest string) (err error) {
	cosign := toolPath("cosign")
	if cosign == "" {
		return errors.New("expected a Cosign launcher executable on an absolute PATH")
	}
	deadline := toolPath("gtimeout")
	if deadline == "" {
		deadline = toolPath("timeout")
	}
	const deadlineError = "GNU coreutils timeout is required (gtimeout on macOS)"
	if deadline == "" {
		return errors.New(deadlineError)
	}
	parent, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || !filepath.IsAbs(parent) {
		return errors.New("could not resolve an absolute provenance scratch parent")
	}
	dir, err := os.MkdirTemp(parent, "assayd-provenance.")
	if err != nil {
		return fmt.Errorf("allocate private provenance scratch: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove private provenance scratch: %w", cleanupErr))
		}
	}()
	home, emptyPath := filepath.Join(dir, "home"), filepath.Join(dir, "no-helpers")
	for _, path := range []string{home, emptyPath} {
		if err := os.Mkdir(path, 0o700); err != nil {
			return fmt.Errorf("create isolated Cosign environment: %w", err)
		}
	}
	// Match verify_oci's anonymous environment. Resolve the tools before
	// giving them an empty helper PATH and fresh home/config/cache.
	tools := anonymousTools{dir: dir, env: []string{
		"PATH=" + emptyPath, "LC_ALL=C", "HOME=" + home, "TMPDIR=" + dir,
		"DOCKER_CONFIG=" + home + "/docker", "HELM_REGISTRY_CONFIG=" + home + "/helm-registry.json",
		"XDG_CONFIG_HOME=" + home + "/config", "XDG_CACHE_HOME=" + home + "/cache", "XDG_DATA_HOME=" + home + "/data",
		"KUBECONFIG=" + home + "/kubeconfig",
	}}
	// Do not rely on the as-yet unchecked timeout executable to bound this probe.
	ctx := context.Background()
	probeCtx, cancel := context.WithTimeout(ctx, probeLimit)
	version, err := tools.run(probeCtx, deadline, "--version")
	probeErr := probeCtx.Err()
	cancel()
	if errors.Is(probeErr, context.DeadlineExceeded) {
		return fmt.Errorf("GNU coreutils timeout version probe exceeded its %s deadline", probeLimit)
	}
	if err != nil {
		return fmt.Errorf("check GNU coreutils timeout version: %w", err)
	}
	if !bytes.Contains(version, []byte("(GNU coreutils)")) {
		return errors.New(deadlineError)
	}
	version, err = tools.run(ctx, deadline, "--signal=KILL", "90s", cosign, "version", "--json")
	if err != nil {
		return fmt.Errorf("check Cosign version: %w", err)
	}
	var metadata struct {
		Version string `json:"gitVersion"`
	}
	if json.Unmarshal(version, &metadata) != nil || metadata.Version != cosignPin {
		return fmt.Errorf("expected Cosign %s", cosignPin)
	}

	ref := "refs/tags/" + tag
	identity := repository + "/" + workflowPath + "@" + ref
	output, err := tools.run(ctx, deadline, "--signal=KILL", "90s", cosign, "verify-attestation",
		"--type", "slsaprovenance1", "--check-claims=true", "--certificate-identity", identity,
		"--certificate-oidc-issuer", issuer, "--certificate-github-workflow-sha", commit, image+"@"+digest)
	if err != nil {
		return fmt.Errorf("verify with Cosign: %w", err)
	}
	return checkStatements(output, ref, commit, digest, identity)
}

func main() {
	if len(os.Args) != 4 || !tagPattern.MatchString(os.Args[1]) ||
		!commitPattern.MatchString(os.Args[2]) || !digestPattern.MatchString(os.Args[3]) {
		fmt.Fprintln(os.Stderr, "release provenance: expected TAG COMMIT IMAGE_DIGEST (release tag, full lowercase commit, sha256 image digest)")
		os.Exit(2)
	}
	tag, commit, digest := os.Args[1], os.Args[2], os.Args[3]
	if err := verify(tag, commit, digest); err != nil {
		fmt.Fprintln(os.Stderr, "release provenance:", err)
		os.Exit(1)
	}
	fmt.Printf("PASS: public SLSA provenance (%s %s %s@%s)\n", tag, commit, image, digest)
}
