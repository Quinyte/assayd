// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	directMCPURL   = "http://mcpserver.assayd-gateway.svc.cluster.local:8080/mcp"
	proxiedMCPURL  = "http://assayd.assayd-gateway.svc.cluster.local:8081/mcp"
	proxiedMCPHost = "release-mcp.demo.tools.assayd.internal"
	mcpVersion     = "2025-06-18"
	mcpEchoTool    = "echo_text"
	mcpOtherTool   = "delete_everything"
	mcpOtherResult = "deleted nothing, as promised"
	maxMCPBody     = 16 << 10
	maxMCPReply    = maxMCPBody + 128 // Body plus one local write-out trailer.
)

// DirectMCPControl witnesses the unfiltered checkout MCP fixture, not the
// Gateway or ToolPolicy. The caller must first provision and verify the fixture
// in its owned cluster. execCurl must run the given argv without a shell in an
// owned client, forward stdin and only stdout, and wait for exec to finish or
// abort on ctx. No response or child diagnostic is returned as evidence.
func DirectMCPControl(ctx context.Context, execCurl func(context.Context, []string, io.Reader, io.Writer) error) (string, error) {
	if err := runMCPFixture(ctx, execCurl, nil); err != nil {
		return "", err
	}
	return "direct MCP " + directMCPURL + ": initialize=200 initialized=202 tools/list=200 (echo_text, delete_everything) echo_text=200 (fresh echo) delete_everything=200 (deleted nothing, as promised)\n", nil
}

// ProxiedMCPFixtureWitness observes the filtered wire behavior for the fixed
// release MCP fixture on Path A's tools listener. Before calling it, the caller
// must prove this listener and Host bind to the owned Gateway and the separate
// gated Agent's operator-generated route and ToolPolicy for the attested Backend.
// It uses the same execCurl contract as DirectMCPControl. The initialize window
// also bounds rechecks of the original binding before each route-miss retry.
func ProxiedMCPFixtureWitness(ctx context.Context, execCurl func(context.Context, []string, io.Reader, io.Writer) error,
	initializeWindow time.Duration, recheck func(context.Context) error,
) (string, error) {
	if err := runMCPFixture(ctx, execCurl, &mcpProxyNegotiation{initializeWindow, recheck}); err != nil {
		return "", err
	}
	return "proxied MCP fixture: initialize=200 initialized=202 tools/list=200 (echo_text) echo_text=200 (fresh echo) delete_everything=400 (JSON-RPC -32602 unknown resource)\n", nil
}

type mcpFixtureReply int

const (
	mcpDirectResult mcpFixtureReply = iota
	mcpProxiedResult
	mcpNotification
	mcpProxiedDenial
)

// A route miss is not a successful initialize. Only the pinned completed
// response (checked by mcpFixtureTransfer) can produce this error.
type mcpRouteMiss struct{}

func (mcpRouteMiss) Error() string { return "MCP proxy route not found" }

type mcpProxyNegotiation struct {
	window  time.Duration
	recheck func(context.Context) error
}

func (p mcpProxyNegotiation) initialize(ctx context.Context, send func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, p.window)
	defer cancel()
	for {
		err := send(ctx)
		if _, retry := err.(mcpRouteMiss); !retry {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("await MCP proxy route: %w", ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
		if err := p.recheck(ctx); err != nil {
			return err
		}
	}
}

func runMCPFixture(ctx context.Context, execCurl func(context.Context, []string, io.Reader, io.Writer) error, proxy *mcpProxyNegotiation) error {
	proxied := proxy != nil
	label, url, host := "direct MCP", directMCPURL, ""
	result, other := mcpDirectResult, mcpDirectResult
	checkOther := func(result jsontext.Value) bool { return mcpFixtureText(result, mcpOtherResult) }
	if proxied {
		label, url, host = "proxied MCP fixture", proxiedMCPURL, proxiedMCPHost
		result, other = mcpProxiedResult, mcpProxiedDenial
		checkOther = mcpFixtureDenial
	}
	echo := rand.Text()
	for _, step := range []struct {
		stage, method string
		params        map[string]any
		want          mcpFixtureReply
		check         func(jsontext.Value) bool // nil only for the ID-less notification
	}{
		{"initialize", "initialize", map[string]any{
			"protocolVersion": mcpVersion, "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "assayd-release-floor", "version": "0"},
		}, result, func(body jsontext.Value) bool { return mcpFixtureInitialize(body, proxied) }},
		{"notifications/initialized", "notifications/initialized", nil, mcpNotification, nil},
		{"tools/list", "tools/list", nil, result, func(body jsontext.Value) bool { return mcpFixtureTools(body, proxied) }},
		{mcpEchoTool, "tools/call", mcpCallParams(mcpEchoTool, echo), result, func(body jsontext.Value) bool {
			return mcpFixtureText(body, "echo: "+echo)
		}},
		{mcpOtherTool, "tools/call", mcpCallParams(mcpOtherTool, rand.Text()), other, checkOther},
	} {
		initialize := step.method == "initialize"
		send := func(ctx context.Context) error {
			request := map[string]any{"jsonrpc": "2.0", "method": step.method}
			if step.params != nil {
				request["params"] = step.params
			}
			var id string
			if step.want != mcpNotification {
				id = rand.Text()
				request["id"] = id
			}
			payload, err := json.Marshal(request)
			if err != nil {
				return fmt.Errorf("encode request")
			}
			body, err := mcpFixtureTransfer(ctx, execCurl, url, host, payload, initialize, step.want)
			if err != nil {
				return err
			}
			if step.want != mcpNotification && !mcpCheckFixtureReply(body, id, step.want, step.check) {
				return fmt.Errorf("invalid JSON-RPC response")
			}
			return nil
		}
		var err error
		if proxied && initialize {
			err = proxy.initialize(ctx, send)
		} else {
			err = send(ctx)
		}
		if err != nil {
			return fmt.Errorf("%s %s: %w", label, step.stage, err)
		}
	}
	return nil
}

func mcpCheckFixtureReply(body []byte, id string, want mcpFixtureReply, check func(jsontext.Value) bool) bool {
	var reply struct {
		Version string         `json:"jsonrpc"`
		ID      string         `json:"id"`
		Result  jsontext.Value `json:"result"`
		Error   jsontext.Value `json:"error"`
	}
	if json.Unmarshal(body, &reply, json.RejectUnknownMembers(true)) != nil || reply.Version != "2.0" || reply.ID != id {
		return false
	}
	if want == mcpProxiedDenial {
		return reply.Result == nil && check(reply.Error)
	}
	return reply.Error == nil && check(reply.Result)
}

func mcpCallParams(name, text string) map[string]any {
	return map[string]any{"name": name, "arguments": map[string]string{"text": text}}
}

type boundedMCPReply struct{ data []byte }

func (b *boundedMCPReply) Write(p []byte) (int, error) {
	// Drain rather than break the exec stream. Keep one excess byte so a
	// full buffer can never turn a truncated prefix into valid evidence.
	b.data = append(b.data, p[:min(len(p), maxMCPReply+1-len(b.data))]...)
	return len(p), nil
}

func mcpFixtureTransfer(ctx context.Context, execCurl func(context.Context, []string, io.Reader, io.Writer) error,
	url, host string, payload []byte, initialize bool, want mcpFixtureReply,
) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := []string{"curl", "-q", "--config", "-", "--noproxy", "*", "-sS", "--max-time", "8", "--max-filesize", strconv.Itoa(maxMCPBody),
		"-H", "Accept: application/json, text/event-stream", "-H", "Content-Type: application/json"}
	if !initialize {
		args = append(args, "-H", "MCP-Protocol-Version: "+mcpVersion)
	}
	if host != "" {
		args = append(args, "-H", "Host: "+host)
	}
	args = append(args, "--data", string(payload), url)
	// The server cannot fabricate completion if exec delivers the body but
	// loses curl's exit status. This nonce never enters the request or argv.
	marker := "assayd-mcp:" + rand.Text() + ":"
	config := "write-out = " + strconv.Quote(`\n`+marker+`%{http_code}:%{exitcode}:%{content_type}`) + "\n"
	var out boundedMCPReply
	execErr := execCurl(ctx, args, strings.NewReader(config), &out)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if execErr != nil {
		return nil, fmt.Errorf("curl exec failed")
	}
	raw := out.data
	at := bytes.LastIndexByte(raw, '\n')
	if len(raw) > maxMCPReply || at < 0 || at > maxMCPBody {
		return nil, fmt.Errorf("missing or oversized HTTP transfer framing")
	}
	tail := string(raw[at+1:])
	body := raw[:at]
	switch want {
	case mcpNotification:
		if at != 0 || tail != marker+"202:0:" {
			return nil, fmt.Errorf("expected completed empty HTTP 202")
		}
	case mcpProxiedDenial:
		// The gateway serializes its authorization error as JSON at HTTP 400.
		// The matching JSON-RPC error is checked separately from the transfer.
		if tail != marker+"400:0:application/json" {
			return nil, fmt.Errorf("expected completed HTTP 400 application/json")
		}
	case mcpProxiedResult:
		// agentgateway 1.8.1's non-gRPC RouteNotFound response, not an
		// upstream JSON-RPC error or another HTTP 404.
		if initialize && tail == marker+"404:0:text/plain" && bytes.Equal(body, []byte("route not found")) {
			return nil, mcpRouteMiss{}
		}
		if tail == marker+"200:0:text/event-stream" {
			return mcpStatelessEvent(body)
		}
		if tail != marker+"200:0:application/json" {
			return nil, fmt.Errorf("expected completed HTTP 200 MCP response")
		}
	default: // Direct RPCs do not accept SSE.
		if tail != marker+"200:0:application/json" {
			return nil, fmt.Errorf("expected completed HTTP 200 application/json")
		}
	}
	return body, nil
}

func mcpStatelessEvent(body []byte) ([]byte, error) {
	// agentgateway 1.8.1 uses a compact JSON data line, event "message" and
	// no event ID for this stateless target. sse-stream terminates it with LF LF.
	// Do not scan past unexpected events or trim away an incomplete frame.
	data, prefix := bytes.CutPrefix(body, []byte("event: message\ndata: "))
	data, suffix := bytes.CutSuffix(data, []byte("\n\n"))
	if !prefix || !suffix || bytes.ContainsAny(data, "\r\n") {
		return nil, fmt.Errorf("expected one complete stateless MCP event")
	}
	return data, nil
}

func mcpFixtureInitialize(result jsontext.Value, proxied bool) bool {
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools *struct {
				ListChanged jsontext.Value `json:"listChanged"`
			} `json:"tools"`
		} `json:"capabilities"`
		ServerInfo struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if json.Unmarshal(result, &init, json.RejectUnknownMembers(true)) != nil ||
		init.ProtocolVersion != mcpVersion || init.ServerInfo.Name != "assayd-e2e-mcpserver" || init.ServerInfo.Version != "0.1.0" ||
		init.Capabilities.Tools == nil {
		return false
	}
	// With one stateless target the gateway preserves fixture identity but
	// removes listChanged, since there is no GET stream for notifications.
	if proxied {
		return init.Capabilities.Tools.ListChanged == nil
	}
	var listChanged *bool
	return json.Unmarshal(init.Capabilities.Tools.ListChanged, &listChanged) == nil && listChanged != nil && !*listChanged
}

func mcpFixtureTools(result jsontext.Value, proxied bool) bool {
	var list struct {
		Tools []struct {
			Name        string                    `json:"name"`
			Title       string                    `json:"title"`
			Description string                    `json:"description"`
			InputSchema map[string]jsontext.Value `json:"inputSchema"`
		} `json:"tools"`
	}
	if json.Unmarshal(result, &list, json.RejectUnknownMembers(true)) != nil {
		return false
	}
	if proxied {
		return len(list.Tools) == 1 && list.Tools[0].Name == mcpEchoTool && mcpObjectSchema(list.Tools[0].InputSchema)
	}
	if len(list.Tools) != 2 {
		return false
	}
	first, second := list.Tools[0], list.Tools[1]
	return mcpObjectSchema(first.InputSchema) && mcpObjectSchema(second.InputSchema) &&
		((first.Name == mcpEchoTool && second.Name == mcpOtherTool) || (first.Name == mcpOtherTool && second.Name == mcpEchoTool))
}

func mcpObjectSchema(schema map[string]jsontext.Value) bool {
	var typ string
	return json.Unmarshal(schema["type"], &typ) == nil && typ == "object"
}

func mcpFixtureDenial(rpcError jsontext.Value) bool {
	var denied struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	return json.Unmarshal(rpcError, &denied, json.RejectUnknownMembers(true)) == nil &&
		denied.Code == -32602 && denied.Message == "unknown resource"
}

func mcpFixtureText(result jsontext.Value, want string) bool {
	var call struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError *bool `json:"isError"`
	}
	return json.Unmarshal(result, &call, json.RejectUnknownMembers(true)) == nil &&
		call.IsError != nil && !*call.IsError && len(call.Content) == 1 && call.Content[0].Type == "text" && call.Content[0].Text == want
}
