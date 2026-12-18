// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	mcpTestInit = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{"listChanged":false}},"serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}}`
	mcpTestList = `{"tools":[{"name":"delete_everything","inputSchema":{"type":"object"}},{"name":"echo_text","inputSchema":{"type":"object"}}]}`
	mcpTestCall = `{"content":[{"type":"text","text":%q}],"isError":false}`
	mcpTestURL  = "http://mcpserver.assayd-gateway.svc.cluster.local:8080/mcp"
	mcpTestMark = "private-child-diagnostic-marker"
)

var mcpTestConfig = regexp.MustCompile(`\Awrite-out = "\\\\nassayd-mcp:([A-Z2-7]{26}):%\{http_code\}:%\{exitcode\}:%\{content_type\}"\n\z`)

type controlProbe struct {
	ID     *string
	Method string
	Params map[string]any
}

func mockDirectMCP(t *testing.T, ctx context.Context, fault func(int, *string, *string) error) (string, []controlProbe, error) {
	t.Helper()
	var seen []controlProbe
	nonces := make(map[string]bool)
	ids := make(map[string]bool)
	evidence, err := DirectMCPControl(ctx, func(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
		step := len(seen)
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 25*time.Second {
			t.Fatal("missing bounded curl exec deadline")
		}
		version := []string{"-H", "MCP-Protocol-Version: 2025-06-18"}
		want := []string{"curl", "-q", "--config", "-", "--noproxy", "*", "-sS", "--max-time", "8", "--max-filesize", "16384",
			"-H", "Accept: application/json, text/event-stream", "-H", "Content-Type: application/json"}
		if step > 0 {
			want = append(want, version...)
		}
		want = append(want, "--data")
		if len(args) != len(want)+2 || !slices.Equal(args[:len(want)], want) || args[len(args)-1] != mcpTestURL {
			t.Fatalf("step %d: not the bounded direct Service POST: %q", step, args)
		}
		config, err := io.ReadAll(stdin)
		if err != nil {
			t.Fatal(err)
		}
		match := mcpTestConfig.FindStringSubmatch(string(config))
		if len(match) != 2 || nonces[match[1]] || strings.Contains(strings.Join(args, " "), match[1]) {
			t.Fatal("expected a fresh transfer nonce only on stdin")
		}
		nonce := match[1]
		nonces[nonce] = true

		var req controlProbe
		var fields map[string]json.RawMessage
		raw := []byte(args[len(want)])
		if json.Unmarshal(raw, &req) != nil || json.Unmarshal(raw, &fields) != nil || string(fields["jsonrpc"]) != `"2.0"` {
			t.Fatal("not a JSON-RPC 2.0 request")
		}
		seen = append(seen, req)
		if req.ID == nil {
			if _, present := fields["id"]; present || req.Method != "notifications/initialized" || len(fields) != 2 || step != 1 {
				t.Fatal("expected exactly one ID-less initialized notification")
			}
		} else {
			if len(*req.ID) < 20 || ids[*req.ID] || len(fields) != 3+btoi(req.Params != nil) {
				t.Fatal("expected a fresh RPC ID and no other fields")
			}
			ids[*req.ID] = true
		}
		body, trailer := "", "\nassayd-mcp:"+nonce+":200:0:application/json"
		var result string
		switch step {
		case 0:
			want := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
				"clientInfo": map[string]any{"name": "assayd-release-floor", "version": "0"}}
			if req.Method != "initialize" || !reflect.DeepEqual(req.Params, want) {
				t.Fatal("initialize request drifted")
			}
			result = mcpTestInit
		case 1:
			trailer = "\nassayd-mcp:" + nonce + ":202:0:"
		case 2:
			if req.Method != "tools/list" || req.Params != nil {
				t.Fatal("expected one unpaginated list request")
			}
			result = mcpTestList
		case 3, 4:
			tool := []string{"echo_text", "delete_everything"}[step-3]
			arg, _ := req.Params["arguments"].(map[string]any)
			text, _ := arg["text"].(string)
			if req.Method != "tools/call" || len(req.Params) != 2 || req.Params["name"] != tool || len(arg) != 1 || len(text) < 20 {
				t.Fatalf("expected the exact %s request with fresh text", tool)
			}
			reply := "echo: " + text
			if step == 4 {
				reply = "deleted nothing, as promised"
			}
			result = fmt.Sprintf(mcpTestCall, reply)
		default:
			t.Fatal("extra request")
		}
		if req.ID != nil {
			body = fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"result":%s}`, *req.ID, result) + "\n"
		}
		var probeErr error
		if fault != nil {
			probeErr = fault(step, &body, &trailer)
		}
		if _, err := io.WriteString(stdout, body+trailer); err != nil {
			return err
		}
		return probeErr
	})
	return evidence, seen, err
}

func btoi(v bool) int {
	if v {
		return 1
	}
	return 0
}

func TestDirectMCPControlWitness(t *testing.T) {
	first, seen, err := mockDirectMCP(t, t.Context(), nil)
	if err != nil || len(seen) != 5 || first != "direct MCP "+mcpTestURL+": initialize=200 initialized=202 tools/list=200 (echo_text, delete_everything) echo_text=200 (fresh echo) delete_everything=200 (deleted nothing, as promised)\n" {
		t.Fatalf("expected one complete five-stage direct witness; stages=%d error=%v evidence=%q", len(seen), err, first)
	}
	second, next, err := mockDirectMCP(t, t.Context(), nil)
	if err != nil || len(next) != 5 || first != second || reflect.DeepEqual(seen[3].Params, next[3].Params) {
		t.Fatalf("expected fresh echo text on repeat, with stable redacted evidence; error=%v evidence=%q", err, second)
	}
	for i, req := range seen {
		if req.ID != nil && (next[i].ID == nil || *req.ID == *next[i].ID || strings.Contains(first, *req.ID)) {
			t.Fatal("RPC ID was reused or published")
		}
	}
}

func TestDirectMCPControlRejectsPartialOrWrongWitness(t *testing.T) {
	replace := func(from, to string) func(*string, *string) error {
		return func(body, _ *string) error {
			old := *body
			*body = strings.Replace(old, from, to, 1)
			if *body == old {
				t.Fatalf("negative fixture did not alter body: %q", from)
			}
			return nil
		}
	}
	bodyIs := func(text string) func(*string, *string) error {
		return func(body, _ *string) error { *body = text; return nil }
	}
	trailerReplace := func(from, to string) func(*string, *string) error {
		return func(_, trailer *string) error { *trailer = strings.Replace(*trailer, from, to, 1); return nil }
	}
	for _, tc := range []struct {
		name  string
		step  int
		fault func(*string, *string) error
	}{
		{"exec failure with full output", 0, func(_, _ *string) error { return errors.New(mcpTestMark) }},
		{"no curl trailer", 0, func(_, tail *string) error { *tail = ""; return nil }},
		{"other transfer marker", 0, trailerReplace("assayd-mcp:", "assayd-mcp:OTHER")},
		{"remote exit lost", 0, trailerReplace(":200:0:", ":200:18:")},
		{"write-out exitcode omitted", 0, trailerReplace(":200:0:", ":200::")},
		{"HTTP failure", 0, trailerReplace(":200:0:", ":503:0:")},
		{"wrong media type", 0, trailerReplace("application/json", "text/event-stream")},
		{"status but no RPC body", 0, bodyIs("")},
		{"oversize despite good trailer", 0, func(body, _ *string) error { *body += strings.Repeat(" ", (16<<10)+1-len(*body)); return nil }},
		{"invalid UTF-8", 0, replace("assayd-e2e-mcpserver", "assayd-\xff-mcpserver")},
		{"trailing value", 0, func(body, _ *string) error { *body += "{}"; return nil }},
		{"batch response", 0, func(body, _ *string) error { *body = "[" + *body + "]"; return nil }},
		{"non-object result", 0, replace(mcpTestInit, "null")},
		{"RPC error alongside result", 0, replace(`"result":`, `"error":{"code":-32603,"message":"`+mcpTestMark+`"},"result":`)},
		{"wrong RPC version", 0, replace(`"2.0"`, `"1.0"`)},
		{"wrong RPC ID", 0, func(body, _ *string) error {
			*body = regexp.MustCompile(`"id":"[^"]+"`).ReplaceAllString(*body, `"id":"stale"`)
			return nil
		}},
		{"duplicate RPC ID", 0, replace(`"id":`, `"id":"stale","id":`)},
		{"wrong protocol", 0, replace("2025-06-18", "2025-11-25")},
		{"no tools capability", 0, replace(`"tools":{"listChanged":false}`, ``)},
		{"wrong tools capability", 0, replace(`"listChanged":false`, `"listChanged":true`)},
		{"wrong fixture name", 0, replace("assayd-e2e-mcpserver", "other-mcp-server")},
		{"wrong fixture version", 0, replace("0.1.0", "0.2.0")},
		{"notification HTTP 200", 1, trailerReplace(":202:0:", ":200:0:")},
		{"notification whitespace body", 1, bodyIs("\n")},
		{"unfiltered tool missing", 2, replace(`{"name":"delete_everything","inputSchema":{"type":"object"}},`, ``)},
		{"extra tool after both expected", 2, replace(`]}`, `,{"name":"other","inputSchema":{}}]}`)},
		{"duplicate tool name", 2, replace("delete_everything", "echo_text")},
		{"substituted tool", 2, replace("echo_text", "other_tool")},
		{"no first tool input schema", 2, replace(`,"inputSchema":{"type":"object"}`, ``)},
		{"no second tool input schema", 2, replace(`"echo_text","inputSchema":{"type":"object"}`, `"echo_text"`)},
		{"first schema missing type", 2, replace(`"delete_everything","inputSchema":{"type":"object"}`, `"delete_everything","inputSchema":{}`)},
		{"second schema missing type", 2, replace(`"echo_text","inputSchema":{"type":"object"}`, `"echo_text","inputSchema":{"properties":{}}`)},
		{"first schema empty type", 2, replace(`"delete_everything","inputSchema":{"type":"object"}`, `"delete_everything","inputSchema":{"type":""}`)},
		{"second schema empty type", 2, replace(`"echo_text","inputSchema":{"type":"object"}`, `"echo_text","inputSchema":{"type":""}`)},
		{"first schema wrong type", 2, replace(`"delete_everything","inputSchema":{"type":"object"}`, `"delete_everything","inputSchema":{"type":"array"}`)},
		{"second schema wrong type", 2, replace(`"echo_text","inputSchema":{"type":"object"}`, `"echo_text","inputSchema":{"type":"Object"}`)},
		{"second schema nonstring type", 2, replace(`"echo_text","inputSchema":{"type":"object"}`, `"echo_text","inputSchema":{"type":["object"]}`)},
		{"second schema null type", 2, replace(`"echo_text","inputSchema":{"type":"object"}`, `"echo_text","inputSchema":{"type":null}`)},
		{"list not final", 2, replace(`"tools":`, `"nextCursor":"next","tools":`)},
		{"echo tool error", 3, replace(`"isError":false`, `"isError":true`)},
		{"echo tool flag missing", 3, replace(`,"isError":false`, ``)},
		{"echo result null flag", 3, replace(`"isError":false`, `"isError":null`)},
		{"echo wrong content type", 3, replace(`"type":"text"`, `"type":"resource"`)},
		{"echo second content item", 3, replace(`}],"isError"`, `},{"type":"text","text":"other"}],"isError"`)},
		{"echo wrong fresh text", 3, replace("echo: ", "echo: stale ")},
		{"second tool wrong text", 4, replace("deleted nothing, as promised", "deleted something")},
		{"second tool is error", 4, replace(`"isError":false`, `"isError":true`)},
		{"second tool RPC refusal", 4, bodyIs(`{"jsonrpc":"2.0","id":null,"error":{"code":-32602,"message":"` + mcpTestMark + `"}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence, seen, err := mockDirectMCP(t, t.Context(), func(step int, body, trailer *string) error {
				if step == tc.step {
					return tc.fault(body, trailer)
				}
				return nil
			})
			stage := []string{"initialize", "notifications/initialized", "tools/list", "echo_text", "delete_everything"}[tc.step]
			if err == nil || !strings.Contains(err.Error(), stage) || strings.Contains(err.Error(), mcpTestMark) || evidence != "" || len(seen) != tc.step+1 {
				t.Fatalf("must stop on red stage %s with no partial evidence: stages=%d error=%v evidence=%q", stage, len(seen), err, evidence)
			}
		})
	}
}

func TestDirectMCPControlCaptureLimit(t *testing.T) {
	// Near the cap, a valid body must still have room for the full trailer.
	evidence, seen, err := mockDirectMCP(t, t.Context(), func(_ int, body, _ *string) error {
		if *body != "" {
			*body += strings.Repeat(" ", (16<<10)-len(*body))
		}
		return nil
	})
	if err != nil || len(seen) != 5 || evidence == "" {
		t.Fatalf("body at the limit lost its trailer: %v", err)
	}
	// The underlying exec may still produce more stdout than curl's body
	// limit. Measure actual bytes kept across successive oversized writes.
	var out boundedMCPReply
	for range 3 {
		chunk := strings.Repeat("x", 16<<10)
		if n, err := io.WriteString(&out, chunk); n != len(chunk) || err != nil {
			t.Fatalf("capture must drain the full write: %d, %v", n, err)
		}
	}
	if len(out.data) != (16<<10)+129 {
		t.Fatalf("capture retained %d bytes, want the cap plus one excess byte", len(out.data))
	}
}

func TestDirectMCPControlCancellation(t *testing.T) {
	for _, before := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		if before {
			cancel()
		}
		evidence, seen, err := mockDirectMCP(t, ctx, func(_ int, _, _ *string) error {
			cancel()
			return nil // The executor could report success during cancellation.
		})
		cancel()
		if !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "direct MCP initialize:") || evidence != "" || len(seen) != btoi(!before) {
			t.Fatalf("canceled attempt before=%v: stages=%d error=%v evidence=%q", before, len(seen), err, evidence)
		}
	}
}
