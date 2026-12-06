// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package testkit provides shared test helpers for the assayd project.
// It consolidates duplicated test infrastructure without introducing a
// test framework.
package testkit

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// repoRoot returns the repository root by walking up from this file's location.
// This avoids relying on the caller's working directory.
func repoRoot() string {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		panic("testkit: cannot determine package location")
	}
	// thisFile is internal/testkit/crd.go; repo root is two levels up
	return filepath.Join(filepath.Dir(thisFile), "..", "..")
}

// GeneratedCRDPath returns the absolute path to a generated CRD file.
func GeneratedCRDPath(file string) string {
	return filepath.Join(repoRoot(), "config", "crd", file)
}

// GeneratedCRD reads a CRD that controller-gen wrote under config/crd.
// It fails the test if the file cannot be read or parsed. The error message
// suggests running `make manifests` when the file is missing.
func GeneratedCRD(t testing.TB, file string) *apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	b, err := os.ReadFile(GeneratedCRDPath(file))
	if err != nil {
		t.Fatalf("read generated CRD %s (run `make manifests`): %v", file, err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(b, &crd); err != nil {
		t.Fatalf("parse generated CRD %s: %v", file, err)
	}
	return &crd
}
