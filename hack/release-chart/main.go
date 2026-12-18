// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// release-chart checks metadata and default values in a verified local Helm archive.
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

const (
	chartYAML       = "assayd/Chart.yaml"
	valuesYAML      = "assayd/values.yaml"
	maxCompressed   = 16 << 20
	maxUncompressed = 64 << 20
	maxYAML         = 1 << 20
	maxEntries      = 4096
)

func archiveBytes(file *os.File) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxCompressed {
		return nil, fmt.Errorf("chart archive must be a regular file of at most %d compressed bytes", maxCompressed)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxCompressed+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCompressed {
		return nil, fmt.Errorf("chart archive exceeds %d compressed bytes", maxCompressed)
	}
	return data, nil
}

func loadArchive(path string) (_ []byte, err error) {
	file, err := openArchive(path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return archiveBytes(file)
}

func archiveSHA(data []byte) string {
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

func readChartArchive(archive []byte) (_ map[string][]byte, err error) {
	compressed := bufio.NewReader(bytes.NewReader(archive))
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, gz.Close()) }()
	gz.Multistream(false)
	plain := &io.LimitedReader{R: gz, N: maxUncompressed + 1}
	tr := tar.NewReader(plain)
	seen := make(map[string]bool)
	docs := make(map[string][]byte, 2)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(seen) >= maxEntries {
			return nil, fmt.Errorf("chart archive exceeds %d entries", maxEntries)
		}
		name := header.Name
		if header.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		underRoot := strings.HasPrefix(name, "assayd/") || name == "assayd" && header.Typeflag == tar.TypeDir
		if !fs.ValidPath(name) || strings.Contains(name, `\`) || !underRoot ||
			strings.HasPrefix(name, chartYAML+"/") || strings.HasPrefix(name, valuesYAML+"/") {
			return nil, fmt.Errorf("noncanonical chart archive path %q", header.Name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate chart archive entry %q", name)
		}
		seen[name] = true
		// Helm 3.19.4 unmarshals this legacy sidecar into the top-level
		// chart metadata even when Chart.yaml declares apiVersion v2.
		if name == "assayd/requirements.yaml" {
			return nil, errors.New("chart archive contains Helm metadata sidecar assayd/requirements.yaml")
		}
		isYAML := name == chartYAML || name == valuesYAML
		if header.Typeflag != tar.TypeReg && (header.Typeflag != tar.TypeDir || isYAML) {
			return nil, fmt.Errorf("chart archive entry is not a regular file: %q", name)
		}
		if !isYAML {
			continue
		}
		if header.Size > maxYAML {
			return nil, fmt.Errorf("chart YAML entry exceeds %d bytes: %q", maxYAML, name)
		}
		docs[name], err = io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
	}
	// Read through the gzip checksum. Allow tar's zero padding, not a second
	// payload after the end of the archive or a concatenated gzip stream.
	var tail [4096]byte
	for {
		n, err := plain.Read(tail[:])
		for _, b := range tail[:n] {
			if b != 0 {
				return nil, errors.New("unexpected data after chart tar entries")
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if plain.N == 0 {
		return nil, fmt.Errorf("chart archive exceeds %d uncompressed bytes", maxUncompressed)
	}
	if _, err := compressed.Peek(1); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after chart gzip stream")
	}
	for _, name := range []string{chartYAML, valuesYAML} {
		if _, ok := docs[name]; !ok {
			return nil, fmt.Errorf("chart archive is missing %s", name)
		}
	}
	return docs, nil
}

func decodeYAML(name string, data []byte, into any, caseFoldedFields ...string) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var node yaml.Node
	if err := decoder.Decode(&node); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: expected one YAML document", name)
	}
	// Visit all mappings for duplicate keys, even fields outside our typed view.
	var fields map[string]any
	if err := node.Decode(&fields); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	// Helm decodes Chart.yaml into a struct via JSON v1, which folds field
	// names. It decodes values.yaml into a map, whose keys are case-sensitive.
	for field := range fields {
		for _, canonical := range caseFoldedFields {
			if field != canonical && strings.EqualFold(field, canonical) {
				return fmt.Errorf("noncanonical Chart.yaml field %q: use %q", field, canonical)
			}
		}
	}
	if err := node.Decode(into); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func checkChart(archive []byte, version, repository, digest string) error {
	docs, err := readChartArchive(archive)
	if err != nil {
		return fmt.Errorf("chart archive: %w", err)
	}
	var chart struct {
		Name        yaml.Node `yaml:"name"`
		Version     yaml.Node `yaml:"version"`
		AppVersion  yaml.Node `yaml:"appVersion"`
		KubeVersion yaml.Node `yaml:"kubeVersion"`
	}
	if err := decodeYAML(chartYAML, docs[chartYAML], &chart, "name", "version", "appVersion", "kubeVersion"); err != nil {
		return err
	}
	var values struct {
		Operator struct {
			Image struct {
				Repository yaml.Node `yaml:"repository"`
				Digest     yaml.Node `yaml:"digest"`
			} `yaml:"image"`
		} `yaml:"operator"`
	}
	if err := decodeYAML(valuesYAML, docs[valuesYAML], &values); err != nil {
		return err
	}
	for _, field := range []struct {
		diagnostic string
		node       yaml.Node
		want       string
	}{
		{"chart-metadata-mismatch: name", chart.Name, "assayd"},
		{"chart-metadata-mismatch: version", chart.Version, version},
		{"chart-metadata-mismatch: appVersion", chart.AppVersion, version},
		{"chart-metadata-mismatch: kubeVersion", chart.KubeVersion, ">=1.33.0-0"},
		{"chart-image-pin-mismatch: operator.image.repository", values.Operator.Image.Repository, repository},
		{"chart-image-pin-mismatch: operator.image.digest", values.Operator.Image.Digest, digest},
	} {
		if field.node.Kind != yaml.ScalarNode || field.node.ShortTag() != "!!str" || field.node.Value != field.want {
			return fmt.Errorf("%s: got %q, expected string %q", field.diagnostic, field.node.Value, field.want)
		}
	}
	return nil
}

// Compare, parse and hash these same captured bytes. The checksum is local
// evidence for the permission change, not the registry's OCI manifest digest.
func verifyArchives(byTag, byDigest, version, repository, imageDigest string) (string, error) {
	tag, err := loadArchive(byTag)
	if err != nil {
		return "", fmt.Errorf("chart archive (tag pull): %w", err)
	}
	pinned, err := loadArchive(byDigest)
	if err != nil {
		return "", fmt.Errorf("chart archive (digest pull): %w", err)
	}
	if !bytes.Equal(tag, pinned) {
		return "", errors.New("chart-archive-mismatch: tag and digest pulls did not produce equal bytes")
	}
	if err := checkChart(pinned, version, repository, imageDigest); err != nil {
		return "", err
	}
	return archiveSHA(pinned), nil
}

// The launcher supplies the canonical absolute path in its private OCI dir.
// Open each directory relative to its parent's fd so a substituted symlink
// cannot redirect the open, including when the by-digest directory is replaced.
func openArchive(path string) (*os.File, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("chart archive must have a canonical absolute path")
	}
	const noFollow = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	dir, err := unix.Open("/", noFollow|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dir) }()
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Dir(path), "/"), "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(dir, part, noFollow|unix.O_DIRECTORY, 0)
		if err != nil {
			return nil, fmt.Errorf("open archive directory %q: %w", part, err)
		}
		_ = unix.Close(dir)
		dir = next
	}
	fd, err := unix.Openat(dir, filepath.Base(path), noFollow|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open chart archive: %w", err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

func privatizeArchive(path, verifiedSHA string) (err error) {
	file, err := openArchive(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := archiveBytes(file)
	if err != nil {
		return err
	}
	if archiveSHA(data) != verifiedSHA {
		return errors.New("archive bytes differ from the verified pulls")
	}
	// Check the open inode before chmod. A byte-identical hard link could
	// otherwise change permissions outside the private run directory.
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return err
	}
	if stat.Nlink != 1 {
		return errors.New("digest-pulled archive must have exactly one hard link")
	}
	return file.Chmod(0o600)
}

func main() {
	if len(os.Args) == 4 && os.Args[1] == "private-archive" {
		if err := privatizeArchive(os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, "chart-archive-permissions:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "usage: release-chart TAG_ARCHIVE DIGEST_ARCHIVE VERSION IMAGE_REPOSITORY IMAGE_DIGEST | private-archive ARCHIVE VERIFIED_SHA")
		os.Exit(2)
	}
	checksum, err := verifyArchives(os.Args[1], os.Args[2], os.Args[3], os.Args[4], os.Args[5])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(checksum)
}
