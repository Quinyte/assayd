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

	// The parts of a prefixed binding's object name (design 35). It carries 26
	// hex digits of its hash, because a hostPrefix is free text and 10 digits
	// are few enough to search for one that takes another Agent's object name.
	// 28 + 1 + 16 + 1 + 10 + 6 = 62: a name without a hostPrefix is 63 long
	// whenever its Agent's name is cut, so the two cannot be equal then.
	toolPrefixedNameMaxAgent = 28
	toolPrefixedHashSplit    = 16
	toolPrefixedHashLen      = 26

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

// ToolBindingObjectName names the route and policy of one binding. Without a
// hostPrefix it is ToolManagedName. With one it is
// <agent, cut to 28>-<16 hex>-<10 hex>-tools, from the SHA-256 of
// <namespace>/<agent>/<hostPrefix>. The split keeps it inside the name pattern
// that the chart's admission policy reserves.
func ToolBindingObjectName(agentName, agentNamespace, hostPrefix string) string {
	if hostPrefix == "" {
		return ToolManagedName(agentName, agentNamespace)
	}
	sum := sha256.Sum256([]byte(agentNamespace + "/" + agentName + "/" + hostPrefix))
	hash := hex.EncodeToString(sum[:])
	return truncateName(agentName, toolPrefixedNameMaxAgent) + "-" + hash[:toolPrefixedHashSplit] + "-" +
		hash[toolPrefixedHashSplit:toolPrefixedHashLen] + toolManagedNameSuffix
}

// ToolBindingHostname is the host of one binding: ToolHostname, behind the
// binding's hostPrefix when it has one.
func ToolBindingHostname(agentName, agentNamespace, hostPrefix, suffix string) string {
	host := ToolHostname(agentName, agentNamespace, suffix)
	if hostPrefix == "" {
		return host
	}
	return hostPrefix + "." + host
}

// ToolHostnameTooLong reports whether a binding's hostname exceeds 253
// characters. Returns the hostname and true if it exceeds the limit.
func ToolHostnameTooLong(agentName, agentNamespace, hostPrefix, suffix string) (string, bool) {
	host := ToolBindingHostname(agentName, agentNamespace, hostPrefix, suffix)
	return host, len(host) > maxHostnameLen
}
