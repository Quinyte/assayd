// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Package testkit provides shared test helpers for the assayd project.
// It consolidates duplicated test infrastructure without introducing a
// test framework.
package testkit

import (
	"os"
	"path/filepath"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// repoRoot returns the repository root: the directory holding go.mod, found
// by walking up from the test's working directory (go test runs each test in
// its package directory). The source path from runtime.Caller is not used,
// because -trimpath makes it module-relative.
func repoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		panic("testkit: cannot determine the working directory: " + err.Error())
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			panic("testkit: no go.mod above the working directory")
		}
		dir = parent
	}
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
