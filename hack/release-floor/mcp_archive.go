// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	json "encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"
)

const (
	mcpOCIIndex    = "application/vnd.oci.image.index.v1+json"
	mcpOCIManifest = "application/vnd.oci.image.manifest.v1+json"
	mcpOCIConfig   = "application/vnd.oci.image.config.v1+json"
	mcpOCILayer    = "application/vnd.oci.image.layer.v1.tar"
	mcpBlobPrefix  = "blobs/sha256/"
)

type mcpPlatformSpec struct {
	OS      string `json:"os"`
	Arch    string `json:"architecture"`
	Variant string `json:"variant"`
}

func (p mcpPlatformSpec) amd64() bool {
	return p.OS == "linux" && p.Arch == "amd64" && (p.Variant == "" || p.Variant == "v1")
}

type mcpDescriptor struct {
	Type        string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations"`
	Platform    *mcpPlatformSpec  `json:"platform"`
	URLs        []string          `json:"urls"`
	Data        []byte            `json:"data"`
}

type mcpArchiveIdentity struct{ manifest, config string }

// Validate one complete named OCI image, not a Docker save archive, arbitrary
// tag map, image index with extra platforms, or attestation bundle. No entry
// is extracted. The validated archive itself is the input to the node import.
func inspectMCPArchive(archive []byte, ref, run string) (mcpArchiveIdentity, error) {
	var identity mcpArchiveIdentity
	entries, err := mcpArchiveEntries(archive)
	if err != nil {
		return identity, err
	}
	var layout struct {
		Version string `json:"imageLayoutVersion"`
	}
	if err := json.Unmarshal(entries["oci-layout"], &layout); err != nil || layout.Version != "1.0.0" {
		return identity, fmt.Errorf("invalid MCP fixture OCI layout version")
	}
	var index struct {
		Version   int             `json:"schemaVersion"`
		Type      string          `json:"mediaType"`
		Manifests []mcpDescriptor `json:"manifests"`
		Subject   *mcpDescriptor  `json:"subject"`
	}
	if err := json.Unmarshal(entries["index.json"], &index); err != nil || index.Version != 2 || index.Type != mcpOCIIndex ||
		index.Subject != nil || len(index.Manifests) != 1 {
		return identity, fmt.Errorf("invalid MCP fixture index reference")
	}
	desc := index.Manifests[0]
	if desc.Type != mcpOCIManifest || desc.Annotations["io.containerd.image.name"] != ref ||
		desc.Annotations["org.opencontainers.image.ref.name"] != run || (desc.Platform != nil && !desc.Platform.amd64()) {
		return identity, fmt.Errorf("invalid MCP fixture index reference")
	}
	used := map[string]bool{"index.json": true, "oci-layout": true}
	blob := func(d mcpDescriptor) ([]byte, error) {
		path := mcpBlobPrefix + strings.TrimPrefix(d.Digest, "sha256:")
		data := entries[path]
		if !digest.MatchString(d.Digest) || d.Size <= 0 || int64(len(data)) != d.Size || len(d.URLs) != 0 || len(d.Data) != 0 || mcpDigest(data) != d.Digest {
			return nil, fmt.Errorf("invalid MCP fixture blob digest or descriptor")
		}
		used[path] = true
		return data, nil
	}
	manifestData, err := blob(desc)
	if err != nil {
		return identity, err
	}
	var manifest struct {
		Type    string          `json:"mediaType"`
		Version int             `json:"schemaVersion"`
		Config  mcpDescriptor   `json:"config"`
		Layers  []mcpDescriptor `json:"layers"`
		Subject *mcpDescriptor  `json:"subject"`
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil || manifest.Type != mcpOCIManifest || manifest.Version != 2 ||
		manifest.Config.Type != mcpOCIConfig || manifest.Subject != nil || len(manifest.Layers) == 0 {
		return identity, fmt.Errorf("invalid MCP fixture manifest")
	}
	configData, err := blob(manifest.Config)
	if err != nil {
		return identity, err
	}
	var image struct {
		mcpPlatformSpec
		Config struct {
			User       string            `json:"User"`
			Entrypoint []string          `json:"Entrypoint"`
			Labels     map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := json.Unmarshal(configData, &image); err != nil || !image.amd64() || image.Config.User != "65532:65532" ||
		!slices.Equal(image.Config.Entrypoint, []string{"/mcpserver"}) || image.Config.Labels[mcpRunLabel] != run {
		return identity, fmt.Errorf("unexpected MCP fixture image config")
	}
	for _, layer := range manifest.Layers {
		if layer.Type != mcpOCILayer && layer.Type != mcpOCILayer+"+gzip" && layer.Type != mcpOCILayer+"+zstd" {
			return identity, fmt.Errorf("unsupported MCP fixture layer type")
		}
		if _, err := blob(layer); err != nil {
			return identity, err
		}
	}
	if len(used) != len(entries) {
		return identity, fmt.Errorf("unreferenced MCP fixture archive entries")
	}
	return mcpArchiveIdentity{manifest: desc.Digest, config: manifest.Config.Digest}, nil
}

func mcpArchiveEntries(archive []byte) (map[string][]byte, error) {
	const block = 512
	if len(archive) > mcpArchiveLimit {
		return nil, fmt.Errorf("unexpected MCP fixture archive size")
	}
	input := bytes.NewReader(archive)
	tr := tar.NewReader(input)
	entries := make(map[string][]byte)
	seen := make(map[string]bool)
	paddedEnd := 0
	for {
		// tar.Reader treats a missing or one-block trailer as EOF. Start at
		// the preceding entry's padded end, never inside its zero-filled data.
		tail := archive[paddedEnd:]
		if len(tail) < block || allZeroMCP(tail[:block]) {
			if len(tail) != 2*block || !allZeroMCP(tail) {
				return nil, fmt.Errorf("unexpected MCP fixture archive trailer")
			}
			return entries, nil
		}
		h, err := tr.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("unexpected MCP fixture archive trailer")
		}
		if err != nil {
			return nil, fmt.Errorf("read MCP fixture archive: %w", err)
		}
		// The exporter writes one header per short name, without PAX or
		// GNU extension entries (some of which Next silently consumes).
		dataStart := len(archive) - input.Len()
		if dataStart != paddedEnd+block || seen[h.Name] || len(seen) == 64 || h.Linkname != "" {
			return nil, fmt.Errorf("unexpected MCP fixture archive entry")
		}
		seen[h.Name] = true
		paddedEnd = dataStart
		if h.Typeflag == tar.TypeDir && h.Size == 0 && (h.Name == "blobs/" || h.Name == mcpBlobPrefix) {
			continue
		}
		blobPath, isBlob := strings.CutPrefix(h.Name, mcpBlobPrefix)
		if h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > int64(input.Len()) ||
			(h.Name != "oci-layout" && h.Name != "index.json" && (!isBlob || !digest.MatchString("sha256:"+blobPath))) {
			return nil, fmt.Errorf("unexpected MCP fixture archive entry")
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, fmt.Errorf("read MCP fixture archive entry: %w", err)
		}
		paddedEnd += (len(data) + block - 1) / block * block
		if paddedEnd > len(archive) {
			return nil, fmt.Errorf("unexpected MCP fixture archive trailer")
		}
		entries[h.Name] = data
	}
}

func allZeroMCP(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}
