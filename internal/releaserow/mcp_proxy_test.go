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
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	proxyTestURL  = "http://assayd.assayd-gateway.svc.cluster.local:8081/mcp"
	proxyTestHost = "release-mcp.demo.tools.assayd.internal"
	proxyTestInit = `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"assayd-e2e-mcpserver","version":"0.1.0"}}`
	proxyTestTool = `{"name":"echo_text","title":"Echo","description":"returns the text it was given","inputSchema":{"type":"object","properties":{"text":{"type":"string","description":"the text to echo"}},"required":["text"]}}`
	proxyTestDeny = `"error":{"code":-32602,"message":"unknown resource"}`
	proxyTestNote = ":202:0:"
)

var proxyTestStages = [...]string{"initialize", "notifications/initialized", "tools/list", "echo_text", "delete_everything"}

type proxyExchange struct {
	body, trailer string
	execErr       error
}

// Model the pinned wire, not local policy enforcement: successful requests use
// one stateless SSE message (or bare JSON); gateway authorization errors use 400 JSON.
func mockProxiedMCP(t *testing.T, ctx context.Context, sse bool, change func(int, *proxyExchange)) (string, []string, int, error) {
	t.Helper()
	var private []string
	seen := 0
	addPrivate := func(value string) {
		t.Helper()
		if len(value) < 20 || slices.Contains(private, value) {
			t.Fatal("missing or reused fresh request value")
		}
		private = append(private, value)
	}
	evidence, err := ProxiedMCPFixtureWitness(ctx, func(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
		step := seen
		seen++
		if step >= len(proxyTestStages) {
			t.Fatal("unexpected extra request")
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 25*time.Second {
			t.Fatal("missing bounded exec deadline")
		}
		want := []string{"curl", "-q", "--config", "-", "--noproxy", "*", "-sS", "--max-time", "8", "--max-filesize", "16384",
			"-H", "Accept: application/json, text/event-stream", "-H", "Content-Type: application/json"}
		if step != 0 {
			want = append(want, "-H", "MCP-Protocol-Version: 2025-06-18")
		}
		want = append(want, "-H", "Host: "+proxyTestHost, "--data")
		if len(args) != len(want)+2 || !slices.Equal(args[:len(want)], want) || args[len(args)-1] != proxyTestURL {
			t.Fatal("not the bounded fixed tools-listener POST")
		}
		config, err := io.ReadAll(stdin)
		if err != nil {
			t.Fatal(err)
		}
		match := mcpTestConfig.FindStringSubmatch(string(config))
		if len(match) != 2 || strings.Contains(strings.Join(args, " "), match[1]) {
			t.Fatal("expected completion nonce only on stdin")
		}
		addPrivate(match[1])
		x := proxyExchange{trailer: "\nassayd-mcp:" + match[1] + ":200:0:application/json"}

		var req controlProbe
		var fields map[string]json.RawMessage
		raw := []byte(args[len(want)])
		if json.Unmarshal(raw, &req) != nil || json.Unmarshal(raw, &fields) != nil || string(fields["jsonrpc"]) != `"2.0"` {
			t.Fatal("not a JSON-RPC 2.0 request")
		}
		if step == 1 {
			if req.Method != "notifications/initialized" || len(fields) != 2 {
				t.Fatal("expected bare initialized notification, without params or ID")
			}
			x.trailer = "\nassayd-mcp:" + match[1] + proxyTestNote
		} else {
			if req.ID == nil || len(fields) != 3+btoi(req.Params != nil) {
				t.Fatal("expected a string RPC ID and no extra fields")
			}
			addPrivate(*req.ID)
			var member string
			switch step {
			case 0:
				want := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
					"clientInfo": map[string]any{"name": "assayd-release-floor", "version": "0"}}
				if req.Method != "initialize" || !reflect.DeepEqual(req.Params, want) {
					t.Fatal("wrong initialize request")
				}
				member = `"result":` + proxyTestInit
			case 2:
				if req.Method != "tools/list" || req.Params != nil {
					t.Fatal("expected unpaginated tools/list")
				}
				member = `"result":{"tools":[` + proxyTestTool + `]}`
			case 3, 4:
				arg, _ := req.Params["arguments"].(map[string]any)
				text, _ := arg["text"].(string)
				if req.Method != "tools/call" || len(req.Params) != 2 || req.Params["name"] != proxyTestStages[step] || len(arg) != 1 {
					t.Fatal("wrong fixture tool call")
				}
				addPrivate(text)
				member = `"result":` + fmt.Sprintf(mcpTestCall, "echo: "+text)
				if step == 4 {
					member = proxyTestDeny
					x.trailer = strings.Replace(x.trailer, ":200:", ":400:", 1)
				}
			}
			x.body = fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,%s}`, *req.ID, member)
			if sse && step != 4 {
				x.body = "event: message\ndata: " + x.body + "\n\n"
				x.trailer = strings.Replace(x.trailer, "application/json", "text/event-stream", 1)
			}
		}
		if change != nil {
			change(step, &x)
		}
		if _, err := io.WriteString(stdout, x.body+x.trailer); err != nil {
			return err
		}
		return x.execErr
	}, 15*time.Second, func(context.Context) error {
		t.Fatal("unexpected initialize retry")
		return nil
	})
	return evidence, private, seen, err
}

func TestProxiedMCPFixtureWitness(t *testing.T) {
	wanted := "proxied MCP fixture: initialize=200 initialized=202 tools/list=200 (echo_text) echo_text=200 (fresh echo) delete_everything=400 (JSON-RPC -32602 unknown resource)\n"
	var used []string
	for _, sse := range []bool{true, false} {
		evidence, private, seen, err := mockProxiedMCP(t, t.Context(), sse, nil)
		if seen != 5 || err != nil || evidence != wanted {
			t.Fatalf("SSE=%v: expected the five-stage proxy witness; stages=%d error=%v evidence=%q", sse, seen, err, evidence)
		}
		for _, value := range private {
			if slices.Contains(used, value) || strings.Contains(evidence, value) {
				t.Fatal("fresh request material was reused or published")
			}
		}
		used = append(used, private...)
	}
}

func TestProxiedMCPFixtureRejectsFalseWitness(t *testing.T) {
	bodyReplace := func(old, new string) func(*proxyExchange) {
		return func(x *proxyExchange) { x.body = replaceProxyTestValue(t, x.body, old, new) }
	}
	tailReplace := func(old, new string) func(*proxyExchange) {
		return func(x *proxyExchange) { x.trailer = replaceProxyTestValue(t, x.trailer, old, new) }
	}
	for _, tc := range []struct {
		name string
		step int
		edit func(*proxyExchange)
	}{
		{"init negotiated wrong version", 0, bodyReplace("2025-06-18", "2025-11-25")},
		{"init wrong server name", 0, bodyReplace("assayd-e2e-mcpserver", "other-server")},
		{"init wrong server version", 0, bodyReplace("0.1.0", "0.2.0")},
		{"init capability missing", 0, bodyReplace(`{"tools":{}}`, `{}`)},
		{"init capability null", 0, bodyReplace(`"tools":{}`, `"tools":null`)},
		{"init advertises changes", 0, bodyReplace(`"tools":{}`, `"tools":{"listChanged":true}`)},
		{"notification wrong HTTP status", 1, tailReplace(":202:0:", ":200:0:")},
		{"notification content type", 1, tailReplace(":202:0:", ":202:0:application/json")},
		{"notification body", 1, func(x *proxyExchange) { x.body = "\n" }},
		{"list leaks denied tool", 2, bodyReplace(proxyTestTool, proxyTestTool+`,{"name":"delete_everything","inputSchema":{"type":"object"}}`)},
		{"list duplicate name", 2, bodyReplace(proxyTestTool, proxyTestTool+","+proxyTestTool)},
		{"list no tools", 2, bodyReplace(proxyTestTool, "")},
		{"list substituted name", 2, bodyReplace("echo_text", "other_tool")},
		{"list paginated", 2, bodyReplace(`"tools":`, `"nextCursor":"next","tools":`)},
		{"list scalar schema", 2, bodyReplace(`"inputSchema":{"type":"object","properties":{"text":{"type":"string","description":"the text to echo"}},"required":["text"]}`, `"inputSchema":"object"`)},
		{"list wrong schema type", 2, bodyReplace(`"type":"object"`, `"type":"array"`)},
		{"echo stale text", 3, bodyReplace("echo: ", "echo: stale ")},
		{"echo tool error", 3, bodyReplace(`"isError":false`, `"isError":true`)},
		{"echo RPC error", 3, func(x *proxyExchange) { x.body = strings.Split(x.body, `"result":`)[0] + proxyTestDeny + "}\n\n" }},
		{"echo result and RPC error", 3, bodyReplace(`"result":`, proxyTestDeny+`,"result":`)},
		{"echo result and null error", 3, bodyReplace(`"result":`, `"error":null,"result":`)},
		{"echo unknown envelope member", 3, bodyReplace(`"result":`, `"method":"unexpected","result":`)},
		{"competing SSE response after", 3, func(x *proxyExchange) { x.body += x.body }},
		{"competing SSE error before", 3, func(x *proxyExchange) {
			x.body = `event: message` + "\n" + `data: {"jsonrpc":"2.0","id":"different","error":{"code":-32603,"message":"private-child-diagnostic-marker"}}` + "\n\n" + x.body
		}},
		{"SSE second data line in one frame", 3, bodyReplace("\n\n", "\ndata: {}\n\n")},
		{"SSE missing blank line", 3, bodyReplace("\n\n", "\n")},
		{"SSE trailing incomplete frame", 3, func(x *proxyExchange) { x.body += "event: message" }},
		{"SSE event not message", 3, bodyReplace("event: message", "event: endpoint")},
		{"SSE media type lies", 3, tailReplace("text/event-stream", "application/json")},
		{"SSE HTTP 503", 3, tailReplace(":200:", ":503:")},
		{"SSE oversize with valid trailer", 3, bodyReplace("data: ", "data: "+strings.Repeat(" ", 16<<10))},
		{"wrong refusal ID", 4, func(x *proxyExchange) {
			_, rest, _ := strings.Cut(x.body, `,"error":`)
			x.body = `{"jsonrpc":"2.0","id":"stale","error":` + rest
		}},
		{"wrong refusal version", 4, bodyReplace(`"2.0"`, `"1.0"`)},
		{"wrong refusal code", 4, bodyReplace("-32602", "-32603")},
		{"duplicate refusal code", 4, bodyReplace(`"code":`, `"code":-32603,"code":`)},
		{"wrong refusal message", 4, bodyReplace("unknown resource", mcpTestMark+": unknown resource")},
		{"non-pinned error data", 4, bodyReplace(`"message":`, `"data":null,"message":`)},
		{"upstream allowed denied tool", 4, bodyReplace(proxyTestDeny, `"result":`+fmt.Sprintf(mcpTestCall, "deleted nothing, as promised"))},
		{"denial isError result", 4, bodyReplace(proxyTestDeny, `"result":{"content":[{"type":"text","text":"unknown resource"}],"isError":true}`)},
		{"denial alongside null result", 4, bodyReplace(`"error":`, `"result":null,"error":`)},
		{"denial second JSON value", 4, func(x *proxyExchange) { x.body += `{}` }},
		{"denial bare HTTP 400", 4, func(x *proxyExchange) { x.body = "unknown resource" }},
		{"denial HTTP 200", 4, tailReplace(":400:", ":200:")},
		{"denial HTTP 403", 4, tailReplace(":400:", ":403:")},
		{"denial HTTP 503", 4, tailReplace(":400:", ":503:")},
		{"denial wrong media type", 4, tailReplace("application/json", "text/plain")},
		{"denial in non-pinned SSE form", 4, func(x *proxyExchange) {
			x.body = "event: message\ndata: " + x.body + "\n\n"
			x.trailer = strings.ReplaceAll(x.trailer, "application/json", "text/event-stream")
		}},
		{"denial no completion", 4, func(x *proxyExchange) { x.trailer = "" }},
		{"denial invalid completion nonce", 4, tailReplace("assayd-mcp:", "assayd-mcp:stale")},
		{"denial extra byte after trailer", 4, func(x *proxyExchange) { x.trailer += " " }},
		{"denial curl exit 18", 4, tailReplace(":400:0:", ":400:18:")},
		{"denial kubectl exit with complete output", 4, func(x *proxyExchange) { x.execErr = errors.New(mcpTestMark) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence, private, seen, err := mockProxiedMCP(t, t.Context(), true, func(step int, x *proxyExchange) {
				if step == tc.step {
					tc.edit(x)
				}
			})
			if err == nil || !strings.HasPrefix(err.Error(), "proxied MCP fixture "+proxyTestStages[tc.step]+":") || evidence != "" || seen != tc.step+1 {
				t.Fatalf("expected a redacted failure and no partial witness; stages=%d error=%v evidence=%q", seen, err, evidence)
			}
			for _, value := range append(private, mcpTestMark) {
				if strings.Contains(err.Error(), value) {
					t.Fatal("private request, response, or child diagnostic was published")
				}
			}
		})
	}
}

func replaceProxyTestValue(t *testing.T, wire, old, new string) string {
	t.Helper()
	out := strings.Replace(wire, old, new, 1)
	if out == wire {
		t.Fatalf("negative fixture failed to alter %q", old)
	}
	return out
}

func TestProxiedMCPFixtureCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	evidence, _, seen, err := mockProxiedMCP(t, ctx, true, func(step int, _ *proxyExchange) {
		if step == 4 {
			cancel() // Full denial and successful exec must not mask cancellation.
		}
	})
	if !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "proxied MCP fixture delete_everything:") || evidence != "" || seen != 5 {
		t.Fatalf("canceled denial produced evidence: stages=%d error=%v evidence=%q", seen, err, evidence)
	}
}

func TestProxiedMCPInitializeDeadline(t *testing.T) {
	for _, holdRecheck := range []bool{false, true} {
		t.Run(fmt.Sprintf("hold-recheck=%v", holdRecheck), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const window = 1250 * time.Millisecond
				start := time.Now()
				var sends, rechecks []time.Duration
				checkDeadline := func(ctx context.Context) {
					t.Helper()
					if d, ok := ctx.Deadline(); !ok || !d.Equal(start.Add(window)) {
						t.Fatal("initialize and rechecks must share the original deadline")
					}
				}
				execCurl := func(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
					checkDeadline(ctx)
					sends = append(sends, time.Since(start))
					if len(sends) > 3 {
						t.Fatal("sent an extra initialize attempt")
					}
					var req controlProbe
					if json.Unmarshal([]byte(args[len(args)-2]), &req) != nil || req.Method != "initialize" {
						t.Fatal("sent an operation other than initialize after a route miss")
					}
					config, err := io.ReadAll(stdin)
					if err != nil {
						t.Fatal(err)
					}
					match := mcpTestConfig.FindStringSubmatch(string(config))
					if len(match) != 2 {
						t.Fatal("missing completion nonce")
					}
					_, err = fmt.Fprintf(stdout, "route not found\nassayd-mcp:%s:404:0:text/plain", match[1])
					return err
				}
				evidence, err := ProxiedMCPFixtureWitness(t.Context(), execCurl, window, func(ctx context.Context) error {
					checkDeadline(ctx)
					rechecks = append(rechecks, time.Since(start))
					if holdRecheck {
						<-ctx.Done()
						return ctx.Err()
					}
					return nil
				})
				if !errors.Is(err, context.DeadlineExceeded) || evidence != "" || time.Since(start) != window {
					t.Fatalf("expected a terminal initialize deadline: %v after %v", err, time.Since(start))
				}
				wantSends, wantRechecks := []time.Duration{0, 500 * time.Millisecond, time.Second}, []time.Duration{500 * time.Millisecond, time.Second}
				if holdRecheck {
					wantSends, wantRechecks = wantSends[:1], wantRechecks[:1]
				}
				if !slices.Equal(sends, wantSends) || !slices.Equal(rechecks, wantRechecks) {
					t.Fatalf("wrong initialize attempts or rechecks: %v / %v", sends, rechecks)
				}
			})
		})
	}
}

func TestProxiedMCPInitializeDeadlineDoesNotBoundLaterOperations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		evidence, _, seen, err := mockProxiedMCP(t, t.Context(), true, func(step int, _ *proxyExchange) {
			if step == 0 {
				time.Sleep(8 * time.Second)
			}
			if step == 1 {
				time.Sleep(16 * time.Second)
			}
		})
		if seen != 5 || err != nil || evidence == "" {
			t.Fatalf("initialize deadline affected the completed witness: stages=%d error=%v", seen, err)
		}
	})
}
