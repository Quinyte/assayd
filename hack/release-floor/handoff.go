// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	assaydGroup = "assayd.dev"
	floor       = ">=1.33.0-0"
	releaseURL  = "https://github.com/Quinyte/assayd/releases/tag/"
)

var (
	releaseTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.(0|[1-9][0-9]*))?$`)
	commitSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digest     = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	runID      = regexp.MustCompile(`^[0-9]+$`)
)

type consumer struct {
	dir    string
	Record struct {
		Schema      int            `json:"schema"`
		Repository  string         `json:"repository"`
		Tag         string         `json:"tag"`
		Commit      string         `json:"commit"`
		RunID       jsontext.Value `json:"run_id"`
		ChartDigest string         `json:"chart_digest"`
		ImageDigest jsontext.Value `json:"image_digest"`
	} `json:"record"`
	ReleaseURL   string         `json:"release_url"`
	Archive      string         `json:"verified_chart"`
	ArchiveSHA   string         `json:"archive_sha256"`
	AMD64Digest  jsontext.Value `json:"image_linux_amd64_digest"`
	PathA        jsontext.Value `json:"path_a"`
	SmokeAuth    jsontext.Value `json:"smoke_auth"`
	EvalHold     jsontext.Value `json:"eval_hold"`
	BackendSetup jsontext.Value `json:"backend_setup"`
	Recipes      struct {
		Install       jsontext.Value `json:"install"`
		UpgradeRender jsontext.Value `json:"upgrade-render"`
		Upgrade       jsontext.Value `json:"upgrade"`
	} `json:"recipes"`
}

func privateFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0
}

// The caller is the trusted launcher and still owns this private directory.
// These checks constrain what the executor can do; they do not authenticate a
// handoff supplied by someone who can write in the launcher's scratch space.
func readVerifiedArtifacts(dir string) (consumer, error) {
	var c consumer
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return c, fmt.Errorf("expected a private verified run directory")
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil || strings.ContainsFunc(dir, unicode.IsControl) {
		return c, fmt.Errorf("invalid verified run path")
	}
	c.dir = dir
	file := filepath.Join(dir, "consumer.json")
	if !privateFile(file) {
		return c, fmt.Errorf("expected private consumer.json")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return c, fmt.Errorf("read private consumer.json: %w", err)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("invalid consumer.json: %w", err)
	}
	r := c.Record
	// The verified v0.7.0 baseline has schema 1 but no recorded run ID.
	// release-record.sh emits explicit null for that legacy tag only. Keep
	// the raw value so a missing field cannot satisfy the exception.
	validRunID := r.Tag == upgradeBaselineTag && bytes.Equal(r.RunID, []byte("null"))
	if !validRunID {
		var id string
		validRunID = json.Unmarshal(r.RunID, &id) == nil && runID.MatchString(id)
	}
	if r.Schema != 1 || r.Repository != "Quinyte/assayd" || !releaseTag.MatchString(r.Tag) ||
		!commitSHA.MatchString(r.Commit) || !validRunID || !digest.MatchString(r.ChartDigest) || c.ReleaseURL != releaseURL+r.Tag {
		return c, fmt.Errorf("missing or invalid release provenance")
	}
	archive := c.Archive
	if filepath.Dir(archive) != filepath.Join(dir, "oci", "by-digest") || filepath.Ext(archive) != ".tgz" ||
		strings.ContainsFunc(archive, unicode.IsControl) {
		return c, fmt.Errorf("expected the private digest-pulled archive")
	}
	if !digest.MatchString(c.ArchiveSHA) {
		return c, fmt.Errorf("missing or invalid archive SHA-256 in private handoff")
	}
	if err := c.checkArchive(); err != nil {
		return c, err
	}
	return c, nil
}

func readHandoff(dir string) (consumer, []string, error) {
	c, err := readVerifiedArtifacts(dir)
	if err != nil {
		return c, nil, err
	}
	// The legacy tag is allowed as a verified upgrade baseline, never as a target.
	if c.Record.Tag == upgradeBaselineTag {
		return c, nil, fmt.Errorf("missing or invalid release provenance")
	}
	var recipe struct {
		Steps []struct {
			Argv []string `json:"argv"`
		} `json:"steps"`
	}
	want := normalInstall(c.Archive)
	if err := json.Unmarshal(c.Recipes.Install, &recipe, json.RejectUnknownMembers(true)); err != nil ||
		len(recipe.Steps) != 1 || !slices.Equal(recipe.Steps[0].Argv, want) {
		return c, nil, fmt.Errorf("install recipe must contain exactly the trusted normal Helm install step with the verified archive")
	}
	return c, recipe.Steps[0].Argv, nil
}

func normalInstall(archive string) []string {
	return []string{"helm", "--kube-context", "{CONTEXT}", "install", "assayd", archive,
		"-n", "{RELEASE_NS}", "-f", "{VALUES_FILE}", "--timeout", "5m"}
}

// These are point-in-time checks on the exact path passed to Helm. The
// launcher's private directory must still be protected from concurrent writers.
func (c consumer) checkArchive() error {
	const maxCompressed = 16 << 20 // same limit as the OCI archive verifier
	resolved, err := filepath.EvalSymlinks(c.Archive)
	if err != nil || resolved != c.Archive {
		return fmt.Errorf("expected the private digest-pulled archive")
	}
	fd, err := unix.Open(c.Archive, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("open private digest-pulled archive: %w", err)
	}
	file := os.NewFile(uintptr(fd), c.Archive)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 || info.Size() > maxCompressed {
		return fmt.Errorf("expected the private digest-pulled archive within the verified size limit")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, maxCompressed+1))
	if err != nil || n > maxCompressed {
		return fmt.Errorf("could not hash the digest-pulled archive within the verified size limit")
	}
	if fmt.Sprintf("sha256:%x", hash.Sum(nil)) != c.ArchiveSHA {
		return fmt.Errorf("archive SHA-256 mismatch: digest-pulled archive bytes differ from private handoff")
	}
	return nil
}

// Helm show crds uses the same archive inventory as install. Only exact,
// distinct assayd CRD names from that inventory can be new after the refusal.
func bundledCRDs(data []byte) (map[string]bool, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	names := make(map[string]bool)
	for {
		var doc struct {
			APIVersion string `yaml:"apiVersion"`
			Kind       string `yaml:"kind"`
			Metadata   struct{ Name string }
			Spec       struct {
				Group string
				Names struct{ Plural string }
			}
		}
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, fmt.Errorf("malformed bundled CRD inventory: %w", err)
		}
		name := doc.Metadata.Name
		if doc.APIVersion != "apiextensions.k8s.io/v1" || doc.Kind != "CustomResourceDefinition" ||
			doc.Spec.Group != assaydGroup || name != doc.Spec.Names.Plural+"."+assaydGroup ||
			len(validation.IsDNS1123Subdomain(name)) != 0 || names[name] {
			return nil, fmt.Errorf("unexpected or duplicate entry in bundled CRD inventory: %q", name)
		}
		names[name] = true
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("empty bundled CRD inventory")
	}
	return names, nil
}
