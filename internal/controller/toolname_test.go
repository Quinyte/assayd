// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// Test matrix row: "Two Agents in the SAME namespace whose names differ only
// after character 46 get distinct managed names"
// Killing mutation: Hash `<namespace>/<truncated name>` instead of the full name
func TestToolManagedNameDistinguishesLongNames(t *testing.T) {
	ns := "default"
	// Two names that share the first 46 characters but differ after
	base := strings.Repeat("a", 46)
	name1 := base + "suffix1"
	name2 := base + "suffix2"

	managed1 := ToolManagedName(name1, ns)
	managed2 := ToolManagedName(name2, ns)

	if managed1 == managed2 {
		t.Fatalf("two agents with names %q and %q in namespace %q got the same managed name %q; "+
			"the hash must include the FULL name, not the truncated prefix",
			name1, name2, ns, managed1)
	}

	// Verify the hash is computed from the full name
	h1 := sha256.Sum256([]byte(ns + "/" + name1))
	h2 := sha256.Sum256([]byte(ns + "/" + name2))
	want1 := hex.EncodeToString(h1[:])[:toolManagedHashLen]
	want2 := hex.EncodeToString(h2[:])[:toolManagedHashLen]

	if !strings.Contains(managed1, want1) {
		t.Errorf("managed name %q does not contain expected hash %q for full name %s/%s",
			managed1, want1, ns, name1)
	}
	if !strings.Contains(managed2, want2) {
		t.Errorf("managed name %q does not contain expected hash %q for full name %s/%s",
			managed2, want2, ns, name2)
	}
}

// Test: managed name format is <prefix>-<hash>-tools with prefix truncated to 46
func TestToolManagedNameFormat(t *testing.T) {
	cases := []struct {
		name      string
		agentName string
		namespace string
		wantLen   int // expected total length
	}{
		{
			name:      "short name",
			agentName: "myagent",
			namespace: "default",
			wantLen:   7 + 1 + 10 + 6, // myagent-<10>-tools
		},
		{
			name:      "exactly 46 chars",
			agentName: strings.Repeat("a", 46),
			namespace: "ns",
			wantLen:   46 + 1 + 10 + 6, // 63 max
		},
		{
			name:      "over 46 chars is truncated",
			agentName: strings.Repeat("b", 60),
			namespace: "ns",
			wantLen:   46 + 1 + 10 + 6, // still 63
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ToolManagedName(tc.agentName, tc.namespace)
			if len(got) != tc.wantLen {
				t.Errorf("ToolManagedName(%q, %q) = %q (len %d), want len %d",
					tc.agentName, tc.namespace, got, len(got), tc.wantLen)
			}
			if !strings.HasSuffix(got, toolManagedNameSuffix) {
				t.Errorf("managed name %q does not end with %q", got, toolManagedNameSuffix)
			}
		})
	}
}

// Test: tool hostname format is <agent>.<namespace>.tools.<suffix>
func TestToolHostname(t *testing.T) {
	got := ToolHostname("myagent", "myns", "example.com")
	want := "myagent.myns.tools.example.com"
	if got != want {
		t.Errorf("ToolHostname = %q, want %q", got, want)
	}
}

// Test matrix row: "Tool hostname >253 chars → refused"
// Killing mutation: Allow any length
func TestToolHostnameTooLong(t *testing.T) {
	shortSuffix := "example.com"
	shortAgent := "agent"
	shortNS := "ns"

	// A hostname that fits
	host, tooLong := ToolHostnameTooLong(shortAgent, shortNS, shortSuffix)
	if tooLong {
		t.Errorf("hostname %q (len %d) reported as too long; 253 is the limit",
			host, len(host))
	}

	// A hostname that exceeds 253
	longSuffix := strings.Repeat("x", 240) + ".com"
	host, tooLong = ToolHostnameTooLong(shortAgent, shortNS, longSuffix)
	if !tooLong {
		t.Errorf("hostname %q (len %d) NOT reported as too long; 253 is the limit",
			host, len(host))
	}
	if len(host) <= maxHostnameLen {
		t.Errorf("test setup error: expected hostname >253, got %d", len(host))
	}
}

// Test: ToolNamespaceHash uses the namespace alone
// Design 30 "Material and GC": ns-hash is the first 10 hex of SHA-256(namespace)
func TestToolNamespaceHash(t *testing.T) {
	ns := "my-namespace"
	got := ToolNamespaceHash(ns)

	h := sha256.Sum256([]byte(ns))
	want := hex.EncodeToString(h[:])[:toolManagedHashLen]

	if got != want {
		t.Errorf("ToolNamespaceHash(%q) = %q, want %q", ns, got, want)
	}
	if len(got) != toolManagedHashLen {
		t.Errorf("hash length = %d, want %d", len(got), toolManagedHashLen)
	}
}

// Test: ToolMaterialName format is <agent>-<ns-hash>-<rev>-tools-0
func TestToolMaterialName(t *testing.T) {
	agent := "myagent"
	ns := "myns"
	rev := "r1"

	got := ToolMaterialName(agent, ns, rev)
	nsHash := ToolNamespaceHash(ns)
	want := agent + "-" + nsHash + "-" + rev + "-tools-0"

	if got != want {
		t.Errorf("ToolMaterialName(%q, %q, %q) = %q, want %q",
			agent, ns, rev, got, want)
	}
}

// Test: different namespaces produce different managed names
func TestToolManagedNameIncludesNamespace(t *testing.T) {
	agent := "myagent"
	ns1 := "namespace1"
	ns2 := "namespace2"

	name1 := ToolManagedName(agent, ns1)
	name2 := ToolManagedName(agent, ns2)

	if name1 == name2 {
		t.Errorf("same agent %q in namespaces %q and %q got the same managed name %q",
			agent, ns1, ns2, name1)
	}
}

// Test: ToolsListenerName constant value
func TestToolsListenerNameConstant(t *testing.T) {
	if ToolsListenerName != "tools" {
		t.Errorf("ToolsListenerName = %q, want %q", ToolsListenerName, "tools")
	}
}
