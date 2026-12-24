// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The fixture's half of the contract, pinned here so the gateway e2e is testing
// agentgateway's allowlist rather than a server that never worked.

func post(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted {
		return resp.StatusCode, nil
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.StatusCode, out
}

func TestInitializeNegotiatesAVersionItActuallySupports(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()

	_, out := post(t, srv.URL+"/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	res, _ := out["result"].(map[string]any)
	if res == nil {
		t.Fatalf("initialize returned no result: %+v", out)
	}
	if got := res["protocolVersion"]; got != "2025-06-18" {
		t.Errorf("protocolVersion %v; a supported version the client asked for should be "+
			"agreed to, not overridden", got)
	}
	// The mismatch case is the one that matters: agreeing to anything would make
	// the negotiation decorative.
	_, out = post(t, srv.URL+"/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	res, _ = out["result"].(map[string]any)
	if got := res["protocolVersion"]; got != preferred {
		t.Errorf("protocolVersion %v for an unsupported request; want this server's own %q",
			got, preferred)
	}
	caps, _ := res["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Error("no tools capability, so a client has no reason to call tools/list")
	}
	for _, unimplemented := range []string{"resources", "prompts", "logging", "tasks"} {
		if _, ok := caps[unimplemented]; ok {
			t.Errorf("declares %q and does not implement it", unimplemented)
		}
	}
}

func TestBothToolsAreListedAndCallable(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()

	_, out := post(t, srv.URL+"/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	res, _ := out["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	names := map[string]bool{}
	for _, item := range list {
		m, _ := item.(map[string]any)
		name, _ := m["name"].(string)
		names[name] = true
		if _, ok := m["inputSchema"]; !ok {
			t.Errorf("tool %q has no inputSchema, which the spec requires", name)
		}
	}
	// BOTH, unfiltered. The gateway allowlist is what removes one, and if this
	// server only ever served one the e2e could not tell filtering from absence.
	for _, want := range []string{"echo_text", "delete_everything"} {
		if !names[want] {
			t.Errorf("tools/list omits %q; the allowlist test needs both to exist here", want)
		}
	}

	_, out = post(t, srv.URL+"/mcp",
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"echo_text","arguments":{"text":"hi"}}}`)
	if got := textOf(t, out); got != "echo: hi" {
		t.Errorf("echo_text returned %q", got)
	}

	// The refusable tool must SUCCEED here. A server that refused it on its own
	// would make the gateway's refusal unattributable.
	_, out = post(t, srv.URL+"/mcp",
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"delete_everything","arguments":{}}}`)
	res, _ = out["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); isErr {
		t.Error("delete_everything refuses itself, so a gateway allowlist could not be " +
			"distinguished from the server's own refusal")
	}
}

func TestAnUnknownToolIsAResultNotAProtocolError(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	_, out := post(t, srv.URL+"/mcp",
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"nope"}}`)
	if _, isRPCErr := out["error"]; isRPCErr {
		t.Error("an unknown tool came back as a JSON-RPC error; the spec makes tool " +
			"failures a result with isError, and clients treat the two differently")
	}
	res, _ := out["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Error("an unknown tool did not set isError")
	}
}

// Stateless: no session to resume, so no stream to offer. FastMCP drops GET for
// the same reason under stateless_http=True.
func TestGetIsRefusedBecauseThereIsNoStream(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/mcp")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /mcp returned %d, want 405 — a stateless server with no "+
			"server-initiated stream must refuse rather than hang", resp.StatusCode)
	}
}

func TestANotificationGetsNoResponseBody(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	code, out := post(t, srv.URL+"/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if code != http.StatusAccepted {
		t.Errorf("a notification got %d, want 202", code)
	}
	if out != nil {
		t.Errorf("a notification was answered with a body: %+v", out)
	}
}

// postVersion sends one request with the version header, as every 2026-07-28
// request must.
func postVersion(t *testing.T, url, version, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set(headerVersion, version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp.StatusCode, out
}

func modernBody(method, params string) string {
	return `{"jsonrpc":"2.0","id":7,"method":"` + method + `","params":{` + params +
		`"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
}

func errorCode(out map[string]any) float64 {
	e, _ := out["error"].(map[string]any)
	code, _ := e["code"].(float64)
	return code
}

// Each result must say it came from the 2026-07-28 path. The e2e reads that mark,
// because the 2025 path also answers a tools/call that ignores the version.
func TestTheModernVersionListsAndCallsBothToolsWithoutAHandshake(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()

	ask := func(method, params string) map[string]any {
		t.Helper()
		code, out := postVersion(t, srv.URL+"/mcp", modern, modernBody(method, params))
		res, _ := out["result"].(map[string]any)
		if code != http.StatusOK || res == nil {
			t.Fatalf("%s: HTTP %d, %+v", method, code, out)
		}
		if res["resultType"] != "complete" {
			t.Errorf("%s: resultType %v, which this version requires", method, res["resultType"])
		}
		meta, _ := res["_meta"].(map[string]any)
		info, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
		if info["name"] != "assayd-e2e-mcpserver" {
			t.Errorf("%s: no serverInfo in _meta: %+v", method, res)
		}
		return out
	}

	res, _ := ask("server/discover", "")["result"].(map[string]any)
	if v, _ := res["supportedVersions"].([]any); len(v) != 1 || v[0] != modern {
		t.Errorf("server/discover offers %v, want only %s", res["supportedVersions"], modern)
	}

	res, _ = ask("tools/list", "")["result"].(map[string]any)
	names := map[any]bool{}
	list, _ := res["tools"].([]any)
	for _, item := range list {
		m, _ := item.(map[string]any)
		names[m["name"]] = true
	}
	if !names["echo_text"] || !names["delete_everything"] {
		t.Errorf("tools/list shows %v; the allowlist test needs both to exist here", names)
	}

	if got := textOf(t, ask("tools/call", `"name":"echo_text","arguments":{"text":"hi"},`)); got != "echo: hi" {
		t.Errorf("echo_text returned %q", got)
	}
	// As on the 2025 path, the refusable tool must SUCCEED here.
	out := ask("tools/call", `"name":"delete_everything","arguments":{},`)
	res, _ = out["result"].(map[string]any)
	if isErr, _ := res["isError"].(bool); isErr || textOf(t, out) != "deleted nothing, as promised" {
		t.Errorf("delete_everything refuses itself: %+v", out)
	}
}

func TestTheModernVersionRefusesAHandshakeAndABodyThatNamesNoVersion(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()

	for _, tc := range []struct {
		name, body string
		status     int
		code       float64
	}{
		{"initialize was removed", modernBody("initialize", ""), http.StatusNotFound, -32601},
		{"the body names no version", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`, http.StatusBadRequest, -32602},
	} {
		status, out := postVersion(t, srv.URL+"/mcp", modern, tc.body)
		if status != tc.status || errorCode(out) != tc.code {
			t.Errorf("%s: HTTP %d, %+v; want %d and %v", tc.name, status, out, tc.status, tc.code)
		}
	}
}

// The header selects the protocol, so a 2025 version must still get the 2025
// answers, with nothing in them that says 2026-07-28.
func TestA2025HeaderKeepsThe2025Answers(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	for version := range supported {
		code, out := postVersion(t, srv.URL+"/mcp", version, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		res, _ := out["result"].(map[string]any)
		if list, _ := res["tools"].([]any); code != http.StatusOK || len(list) != 2 {
			t.Errorf("%s: HTTP %d, %+v; want both tools", version, code, out)
		}
		if _, ok := res["_meta"]; ok {
			t.Errorf("%s: the result carries the 2026-07-28 mark, so the e2e could not tell them apart: %+v", version, res)
		}
	}
}

func textOf(t *testing.T, out map[string]any) string {
	t.Helper()
	res, _ := out["result"].(map[string]any)
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("no content in %+v", out)
	}
	first, _ := content[0].(map[string]any)
	s, _ := first["text"].(string)
	return s
}
