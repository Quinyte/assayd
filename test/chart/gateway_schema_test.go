// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestVendoredGatewaySchemaVersion verifies the vendored Gateway schema matches
// the Gateway API version hack/lib.sh installs (v1.6.0 standard).
//
// The schema is vendored because online catalogs (datreeio/CRDs-catalog) track
// the latest Gateway API release, which may accept fields the installed version
// does not define. This test fails if:
//   - spec.defaultScope is accepted (v1.7.0+ EXPERIMENTAL only)
//   - a valid v1.6.0 Gateway is rejected
//
// See test/chart/testdata/schemas/README.md for regeneration instructions.
func TestVendoredGatewaySchemaVersion(t *testing.T) {
	schemaPath := filepath.Join("testdata", "schemas", "gateway.networking.k8s.io", "gateway_v1.json")

	// Read the schema to verify it's valid JSON.
	data, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}

	var schema map[string]any
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("parse schema: %v", err)
	}

	// The schema must NOT have spec.defaultScope (v1.7.0+ EXPERIMENTAL).
	// This is the structural check: if someone updates to a newer schema
	// that includes defaultScope, this fails.
	specProps, ok := navigateSchema(schema, "properties", "spec", "properties")
	if !ok {
		t.Fatal("schema missing spec.properties")
	}
	if _, hasDefaultScope := specProps["defaultScope"]; hasDefaultScope {
		t.Error("vendored schema has spec.defaultScope; it should be v1.6.0 standard, not v1.7.0+ experimental")
	}

	// The schema MUST have spec.gatewayClassName (required in v1.6.0).
	if _, hasGatewayClassName := specProps["gatewayClassName"]; !hasGatewayClassName {
		t.Error("vendored schema missing spec.gatewayClassName; schema is incomplete")
	}
}

// TestVendoredGatewaySchemaRejectsDefaultScope runs kubeconform (if on PATH) to
// verify the vendored schema rejects a Gateway with spec.defaultScope.
//
// This is a mutation-check: deleting the schema or replacing it with one that
// accepts defaultScope causes this test to fail.
func TestVendoredGatewaySchemaRejectsDefaultScope(t *testing.T) {
	if _, err := exec.LookPath("kubeconform"); err != nil {
		t.Skip("kubeconform not on PATH; skipping validation test")
	}

	schemaDir := filepath.Join("testdata", "schemas")

	// Gateway with spec.defaultScope (v1.7.0+ EXPERIMENTAL only).
	gatewayWithDefaultScope := `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test
  namespace: default
spec:
  gatewayClassName: test
  defaultScope: Namespace
  listeners:
  - name: http
    port: 80
    protocol: HTTP
`

	// Valid v1.6.0 Gateway (no defaultScope).
	validGateway := `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test
  namespace: default
spec:
  gatewayClassName: test
  listeners:
  - name: http
    port: 80
    protocol: HTTP
`

	t.Run("valid_gateway_accepted", func(t *testing.T) {
		cmd := exec.Command("kubeconform",
			"-strict",
			"-schema-location", "default",
			"-schema-location", schemaDir+"/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json",
		)
		cmd.Stdin = strings.NewReader(validGateway)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("valid Gateway rejected: %v\n%s", err, out)
		}
	})

	t.Run("defaultScope_rejected", func(t *testing.T) {
		cmd := exec.Command("kubeconform",
			"-strict",
			"-schema-location", "default",
			"-schema-location", schemaDir+"/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json",
		)
		cmd.Stdin = strings.NewReader(gatewayWithDefaultScope)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Error("Gateway with spec.defaultScope was accepted; vendored schema may be v1.7.0+ instead of v1.6.0")
		} else if !strings.Contains(string(out), "defaultScope") {
			// kubeconform failed, but not because of defaultScope.
			t.Errorf("kubeconform failed for unexpected reason: %v\n%s", err, out)
		}
	})
}

// navigateSchema walks a JSON schema structure by keys.
func navigateSchema(schema map[string]any, keys ...string) (map[string]any, bool) {
	current := schema
	for _, key := range keys {
		val, ok := current[key]
		if !ok {
			return nil, false
		}
		next, ok := val.(map[string]any)
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}
