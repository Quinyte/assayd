// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"crypto/sha256"
	"encoding/hex"
)

// Design 30: naming conventions for the managed tool policy route and policy.
//
// Collision-safe naming: `<prefix>-<hash>-tools`, where the prefix is the
// Agent name truncated to 46 characters and the hash is the first 10 hex
// characters of the SHA-256 of the full `<namespace>/<name>`. This makes a
// collision unlikely, not impossible (46 + 1 + 10 + 6 = 63).

const (
	// toolManagedNameMaxPrefix is the maximum length of the Agent name prefix
	// in the managed name. 63 - 1 (hyphen) - 10 (hash) - 6 ("-tools") = 46.
	toolManagedNameMaxPrefix = 46

	// toolManagedNameSuffix is the suffix appended to all tool policy objects.
	toolManagedNameSuffix = "-tools"

	// toolManagedHashLen is the length of the hash portion in the managed name.
	toolManagedHashLen = 10

	// ToolsListenerName is the listener a tool policy route attaches to.
	// Distinct from GatewayListenerName (the serving listener).
	ToolsListenerName = "tools"

	// maxHostnameLen is the DNS maximum: 253 characters.
	maxHostnameLen = 253
)

// ToolManagedName returns the collision-safe name for tool policy objects.
// Format: <prefix>-<hash>-tools, where prefix is Agent name truncated to 46
// and hash is the first 10 hex of SHA-256(<namespace>/<name>).
func ToolManagedName(agentName, agentNamespace string) string {
	prefix := agentName
	if len(prefix) > toolManagedNameMaxPrefix {
		prefix = prefix[:toolManagedNameMaxPrefix]
	}
	hash := toolNameHash(agentNamespace, agentName)
	return prefix + "-" + hash + toolManagedNameSuffix
}

// toolNameHash returns the first 10 hex characters of SHA-256(<namespace>/<name>).
func toolNameHash(namespace, name string) string {
	h := sha256.Sum256([]byte(namespace + "/" + name))
	return hex.EncodeToString(h[:])[:toolManagedHashLen]
}

// ToolHostname returns the hostname for the tool policy route:
// <agent>.<namespace>.tools.<suffix>. The suffix comes from GatewayConfig.
func ToolHostname(agentName, agentNamespace, suffix string) string {
	return agentName + "." + agentNamespace + ".tools." + suffix
}

// ToolHostnameTooLong reports whether the tool hostname exceeds 253 characters.
// Returns the hostname and true if it exceeds the limit.
func ToolHostnameTooLong(agentName, agentNamespace, suffix string) (string, bool) {
	host := ToolHostname(agentName, agentNamespace, suffix)
	return host, len(host) > maxHostnameLen
}

// ToolNamespaceHash returns the first 10 hex characters of SHA-256(namespace).
// Used in tool material ConfigMap names (design 30, "Material and GC"):
// <agent>-<ns-hash>-<rev>-tools-0.
func ToolNamespaceHash(namespace string) string {
	h := sha256.Sum256([]byte(namespace))
	return hex.EncodeToString(h[:])[:toolManagedHashLen]
}

// ToolMaterialName returns the name for a tool policy ConfigMap:
// <agent>-<ns-hash>-<rev>-tools-0, where ns-hash is the first 10 hex of
// SHA-256(namespace). The index is always 0 for v0.6 (one ConfigMap per
// revision's tool intent).
func ToolMaterialName(agentName, agentNamespace, rev string) string {
	nsHash := ToolNamespaceHash(agentNamespace)
	return agentName + "-" + nsHash + "-" + rev + "-tools-0"
}
