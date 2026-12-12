// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package chart

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestVendoredGatewaySchemaVersion verifies the vendored Gateway schema matches
// the Gateway API version hack/lib.sh installs (v1.6.3 STANDARD).
//
// The schema is vendored because online catalogs (datreeio/CRDs-catalog) track
// the latest Gateway API release, which may accept fields the installed version
// does not define. This test fails if:
//   - spec.defaultScope is present (exists in v1.6.3 EXPERIMENTAL, not STANDARD)
//   - a valid v1.6.3 STANDARD Gateway is rejected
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

	// The schema must NOT have spec.defaultScope: it is in the EXPERIMENTAL channel (v1.6.3 included), not in the v1.6.3 STANDARD CRD we install.
	// This is the structural check: if someone updates to a newer schema
	// that includes defaultScope, this fails.
	specProps, ok := navigateSchema(schema, "properties", "spec", "properties")
	if !ok {
		t.Fatal("schema missing spec.properties")
	}
	if _, hasDefaultScope := specProps["defaultScope"]; hasDefaultScope {
		t.Error("vendored schema has spec.defaultScope; it should be v1.6.3 STANDARD")
	}

	// The schema MUST have spec.gatewayClassName (required in v1.6.3).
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

	// Gateway with spec.defaultScope (exists in v1.6.3 EXPERIMENTAL, not v1.6.3 STANDARD).
	// Use "All" which is a valid enum value in experimental schemas.
	gatewayWithDefaultScope := `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test
  namespace: default
spec:
  gatewayClassName: test
  defaultScope: All
  listeners:
  - name: http
    port: 80
    protocol: HTTP
`

	// Valid v1.6.3 STANDARD Gateway (no defaultScope).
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

	// Gateway with a Hostname address (must be accepted; previous converter broke this).
	gatewayWithHostname := `
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: test
  namespace: default
spec:
  gatewayClassName: test
  addresses:
  - type: Hostname
    value: "example.com"
  listeners:
  - name: http
    port: 80
    protocol: HTTP
`

	// Use only our vendored schema location (no "default" which fetches from network).
	schemaLoc := schemaDir + "/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"

	t.Run("valid_gateway_accepted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "kubeconform", "-strict", "-schema-location", schemaLoc)
		cmd.Stdin = strings.NewReader(validGateway)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("valid Gateway rejected: %v\n%s", err, out)
		}
	})

	t.Run("hostname_address_accepted", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "kubeconform", "-strict", "-schema-location", schemaLoc)
		cmd.Stdin = strings.NewReader(gatewayWithHostname)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("Gateway with Hostname address rejected: %v\n%s", err, out)
		}
	})

	t.Run("defaultScope_rejected_as_additional_property", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "kubeconform", "-strict", "-schema-location", schemaLoc)
		cmd.Stdin = strings.NewReader(gatewayWithDefaultScope)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Error("Gateway with spec.defaultScope was accepted; vendored schema may not be v1.6.3 STANDARD")
			return
		}
		// Must be rejected specifically as an additional property, not for some other reason.
		outStr := string(out)
		if !strings.Contains(outStr, "additional properties") || !strings.Contains(outStr, "defaultScope") {
			t.Errorf("kubeconform failed but not as additional-property error: %v\n%s", err, out)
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
