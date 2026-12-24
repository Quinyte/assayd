// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// MCP 2026-07-28 (design 30 A2). It has no `initialize`: every request names its
// version, its method and, for a call, its tool in headers as well as in the
// body. The rest of this package's MCP calls use the 2025 versions.
const modernMCP = "2026-07-28"

// shell runs one command from a source of its own, as probePod.exec does.
type shell func(ctx context.Context, cmd string) (string, error)

// modernTry sends one 2026-07-28 request and returns its HTTP status and body.
// headerTool is what `Mcp-Name` says; an empty one sends no such header.
func modernTry(ctx context.Context, run shell, url, host, method, headerTool string, params map[string]any) (string, map[string]any, error) {
	p := map[string]any{"_meta": map[string]any{
		"io.modelcontextprotocol/protocolVersion":    modernMCP,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "assayd-e2e", "version": "0"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}}
	for k, v := range params {
		p[k] = v
	}
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": p})
	if err != nil {
		return "", nil, fmt.Errorf("marshal %s: %w", method, err)
	}
	name := ""
	if headerTool != "" {
		name = fmt.Sprintf("-H 'Mcp-Name: %s' ", headerTool)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	reply, err := run(ctx, fmt.Sprintf(
		"curl -sS --max-time 20 -H 'Host: %s' -H 'Content-Type: application/json' "+
			"-H 'Accept: application/json, text/event-stream' -H 'MCP-Protocol-Version: %s' "+
			"-H 'Mcp-Method: %s' %s--data '%s' -w '\\n%%{http_code}' '%s'",
		host, modernMCP, method, name, raw, url))
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", method, err)
	}
	sep := strings.LastIndexByte(reply, '\n')
	if sep < 0 {
		return "", nil, fmt.Errorf("%s: no HTTP status in %q", method, reply)
	}
	return reply[sep+1:], decodeMCPReply(reply[:sep]), nil
}

func modernCall(t *testing.T, ctx context.Context, run shell, url, host, method, headerTool string, params map[string]any) (string, map[string]any) {
	t.Helper()
	status, out, err := modernTry(ctx, run, url, host, method, headerTool, params)
	if err != nil {
		t.Fatal(err)
	}
	return status, out
}

func modernToolCall(t *testing.T, ctx context.Context, run shell, url, host, headerTool, bodyTool, text string) (string, map[string]any) {
	t.Helper()
	return modernCall(t, ctx, run, url, host, "tools/call", headerTool, map[string]any{
		"name": bodyTool, "arguments": map[string]any{"text": text}})
}

// answeredModern says whether the tool server's own 2026-07-28 path answered.
// agentgateway forwards a 2026-07-28 call unchanged even to a server that does
// not know the version, and a server that ignores the header still answers, so
// an answer alone does not show it. Only that path of the fixture writes
// serverInfo into a result's `_meta`.
func answeredModern(out map[string]any) bool {
	res, _ := out["result"].(map[string]any)
	meta, _ := res["_meta"].(map[string]any)
	info, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	return info["name"] == "assayd-e2e-mcpserver"
}

// waitModernMCP waits until the route answers `server/discover` with 2026-07-28.
func waitModernMCP(t *testing.T, ctx context.Context, run shell, url, host string) {
	t.Helper()
	var status string
	var out map[string]any
	var err error
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		status, out, err = modernTry(ctx, run, url, host, "server/discover", "", nil)
		if err != nil || status != "200" {
			continue
		}
		res, _ := out["result"].(map[string]any)
		versions, _ := res["supportedVersions"].([]any)
		for _, v := range versions {
			if v == modernMCP {
				return
			}
		}
	}
	t.Fatalf("server/discover never offered %s through the gateway: HTTP %s, %+v, %v", modernMCP, status, out, err)
}

func modernToolNames(t *testing.T, ctx context.Context, run shell, url, host string) map[string]bool {
	t.Helper()
	status, out := modernCall(t, ctx, run, url, host, "tools/list", "", nil)
	if status != "200" {
		t.Fatalf("%s tools/list: HTTP %s, %+v", modernMCP, status, out)
	}
	res, _ := out["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	names := map[string]bool{}
	for _, item := range list {
		m, _ := item.(map[string]any)
		n, _ := m["name"].(string)
		names[n] = true
	}
	return names
}

func rpcErrorOf(out map[string]any) (int, string) {
	e, _ := out["error"].(map[string]any)
	code, _ := e["code"].(float64)
	msg, _ := e["message"].(string)
	return int(code), msg
}

// assertModernToolPolicy checks that a policy allowing only echo_text, five
// calls a minute, holds for a 2026-07-28 client. limited and other must be
// separate sources: the limiter counts per source address, and a refused call
// spends the allowance too.
//
// assertModernWithoutPolicy is its control: a route with no policy lists both
// tools and answers the call this one refuses.
func assertModernToolPolicy(t *testing.T, ctx context.Context, limited, other shell, url, host string) {
	t.Helper()
	waitModernMCP(t, ctx, other, url, host)

	if names := modernToolNames(t, ctx, other, url, host); len(names) != 1 || !names["echo_text"] {
		t.Errorf("%s tools/list shows %v; allowedTools is [echo_text]", modernMCP, names)
	}

	status, out := modernToolCall(t, ctx, other, url, host, "delete_everything", "delete_everything", "x")
	if code, msg := rpcErrorOf(out); status != "400" || code != -32602 || !strings.Contains(msg, "unknown resource") {
		t.Errorf("%s call of a tool outside allowedTools: HTTP %s, %+v; want 400 and -32602 `unknown resource`",
			modernMCP, status, out)
	}

	// The header names the allowed tool and the body the refused one. The two
	// must agree, and a gateway that believed the header would let this through.
	// This is the gateway's own check, made with or without a policy.
	status, out = modernToolCall(t, ctx, other, url, host, "echo_text", "delete_everything", "x")
	if code, _ := rpcErrorOf(out); status != "400" || code != -32020 {
		t.Errorf("%s call whose Mcp-Name differs from its body: HTTP %s, %+v; want 400 and -32020",
			modernMCP, status, out)
	}

	burst, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for i := 1; i <= 6; i++ {
		text := fmt.Sprintf("modern call %d", i)
		status, out := modernToolCall(t, burst, limited, url, host, "echo_text", "echo_text", text)
		res, _ := out["result"].(map[string]any)
		isError, _ := res["isError"].(bool)
		got := mcpText(t, out)
		if status != "200" {
			t.Fatalf("%s limiter call %d: HTTP %s, %+v", modernMCP, i, status, out)
		}
		if i < 6 {
			if isError || got != "echo: "+text || !answeredModern(out) {
				t.Fatalf("%s limiter call %d should be answered by the tool server's own %s path: %+v",
					modernMCP, i, modernMCP, out)
			}
		} else if !isError || !strings.Contains(got, "rate limit exceeded") {
			t.Fatalf("%s sixth call must return the MCP throttle response: %+v", modernMCP, out)
		}
	}
}

func assertModernWithoutPolicy(t *testing.T, ctx context.Context, run shell, url, host string) {
	t.Helper()
	waitModernMCP(t, ctx, run, url, host)
	if names := modernToolNames(t, ctx, run, url, host); !names["echo_text"] || !names["delete_everything"] {
		t.Fatalf("without policy, %s tools/list should show both tools: %v", modernMCP, names)
	}
	status, out := modernToolCall(t, ctx, run, url, host, "delete_everything", "delete_everything", "x")
	if got := mcpText(t, out); status != "200" || got != "deleted nothing, as promised" || !answeredModern(out) {
		t.Fatalf("without policy, a %s call of delete_everything should be answered by the tool server: HTTP %s, %+v",
			modernMCP, status, out)
	}
}
