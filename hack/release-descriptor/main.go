// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-descriptor reads checked OCI manifests without rounding JSON sizes.
package main

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const (
	indexType    = "application/vnd.oci.image.index.v1+json"
	manifestType = "application/vnd.oci.image.manifest.v1+json"
	configType   = "application/vnd.oci.image.config.v1+json"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type ociPlatform struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
}

func (p *ociPlatform) UnmarshalJSON(data []byte) error {
	type exact ociPlatform
	return decodeOCIObject(data, (*exact)(p), "os", "architecture")
}

type ociDescriptor struct {
	Digest    string         `json:"digest"`
	MediaType string         `json:"mediaType"`
	Size      jsontext.Value `json:"size"`
	Platform  ociPlatform    `json:"platform"`
}

func (d *ociDescriptor) UnmarshalJSON(data []byte) error {
	type exact ociDescriptor
	return decodeOCIObject(data, (*exact)(d), "digest", "mediaType", "size", "platform")
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Manifests     []ociDescriptor `json:"manifests"`
	Config        ociDescriptor   `json:"config"`
}

// JSON v2 rejects exact duplicate names, but would ignore a differently
// cased alias that a JSON v1 OCI consumer can use to override the same field.
// Check only recognized fields in the objects we interpret, not annotations
// or other extension data.
func decodeOCIObject(data []byte, dst any, canonicalFields ...string) error {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name := range fields {
		for _, canonical := range canonicalFields {
			if name != canonical && strings.EqualFold(name, canonical) {
				return fmt.Errorf("noncanonical OCI field %q: use %q", name, canonical)
			}
		}
	}
	return json.Unmarshal(data, dst)
}

func inspect(kind, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var root ociManifest
	if err := decodeOCIObject(data, &root, "schemaVersion", "mediaType", "manifests", "config"); err != nil {
		return fmt.Errorf("invalid OCI manifest JSON: %w", err)
	}
	var desc *ociDescriptor
	var wantRoot, wantDesc, invalid, badSize string
	switch kind {
	case "amd64":
		wantRoot, wantDesc = indexType, manifestType
		invalid = "image-index: expected one valid linux/amd64 descriptor"
		badSize = "image-index: invalid linux/amd64 descriptor size"
		for i := range root.Manifests {
			entry := &root.Manifests[i]
			if entry.Platform.OS != "linux" || entry.Platform.Architecture != "amd64" {
				continue
			}
			if desc != nil {
				return errors.New(invalid)
			}
			desc = entry
		}
	case "config":
		desc = &root.Config
		wantRoot, wantDesc = manifestType, configType
		invalid = "image-manifest: invalid linux/amd64 config descriptor"
		badSize = "image-manifest: invalid linux/amd64 config descriptor size"
	default:
		return errors.New("descriptor must be amd64 or config")
	}
	if root.SchemaVersion != 2 || root.MediaType != wantRoot || desc == nil ||
		desc.MediaType != wantDesc || !digestPattern.MatchString(desc.Digest) {
		return errors.New(invalid)
	}
	// Never pass through a floating point representation: a non-integer can
	// round to a small valid byte count, and int64's upper bound is exact.
	var size int64
	if err := json.Unmarshal(desc.Size, &size); err != nil || size <= 0 {
		return errors.New(badSize)
	}
	fmt.Printf("%s %d\n", desc.Digest, size)
	return nil
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: release-descriptor {amd64|config} MANIFEST")
		os.Exit(2)
	}
	if err := inspect(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
