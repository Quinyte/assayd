// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The card must satisfy what design 02 §3.4 validates, and the validation does
// not exist yet — so this pins the fixture's half of the contract now, and the
// operator's half can be written against something real rather than a guess.
func TestTheCardCarriesWhatTheOperatorValidates(t *testing.T) {
	t.Setenv("AGENT_NAME", "pa-reviewer")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatalf("fetch card: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("card status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("card content-type %q", ct)
	}

	var c card
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		t.Fatalf("the card is not parseable, which is the first thing §3.4 checks: %v", err)
	}
	if c.Name != "pa-reviewer" {
		t.Errorf("card name is %q; §3.4 fails registration when it does not match the CR, so "+
			"the fixture must take it from the environment the operator sets", c.Name)
	}
	// The version lives inside supportedInterfaces[], not at the top level. This
	// fixture served the v0.x shape and the operator parsed the same wrong shape,
	// so both agreed and neither was right (A71).
	if len(c.SupportedInterfaces) == 0 {
		t.Fatal("no supportedInterfaces: A2A v1.0 requires it, and a card without one is the " +
			"pre-1.0 shape this fixture used to serve")
	}
	if got := c.SupportedInterfaces[0].ProtocolVersion; got != "1.0" {
		t.Errorf("protocolVersion is %q, want 1.0", got)
	}
	if got := c.SupportedInterfaces[0].ProtocolBinding; got == "" {
		t.Error("protocolBinding is required")
	}
	for _, f := range []struct {
		name string
		ok   bool
	}{
		{"description", c.Description != ""},
		{"version", c.Version != ""},
		{"defaultInputModes", len(c.DefaultInputModes) > 0},
		{"defaultOutputModes", len(c.DefaultOutputModes) > 0},
	} {
		if !f.ok {
			t.Errorf("%s is required by A2A v1.0 and is empty", f.name)
		}
	}
	if len(c.Skills) == 0 {
		t.Error("no skills: §3.4 cross-checks advertised skills against the CR's grants, and a " +
			"card with none cannot exercise that check")
	}
	// There is no sharedTaskState capability in A2A — AgentCapabilities is four
	// fields and none of them is it (A71). The struct no longer has one, so this
	// asserts the shape rather than a value.
	if c.Capabilities.Streaming {
		t.Error("the fixture claims streaming and does not stream")
	}
}

// §3.4 digests the card and re-fetches on drift. A card whose bytes changed per
// request would read as drift on every reconcile.
func TestTheCardIsByteStableAcrossFetches(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	get := func() string {
		r, err := http.Get(srv.URL + "/.well-known/agent-card.json")
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		defer r.Body.Close()
		// io.ReadAll, not one Read: a single Read is correct for this card and
		// silently truncates a longer one, which would make two different cards
		// compare equal.
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return string(b)
	}
	if a, b := get(), get(); a != b {
		t.Errorf("the card changed between two fetches, which the operator reads as drift:\n%s\n%s", a, b)
	}
}

// The thing no test in this repository could do before: send an A2A task to an
// agent and have it completed — SendMessage on the HTTP+JSON binding.
func TestItCompletesASendMessageTask(t *testing.T) {
	t.Setenv("AGENT_NAME", "answerer")
	t.Setenv("ASSAYD_GATEWAY_URL", "http://gw.assayd:8080")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	resp := sendV1(t, srv.URL,
		`{"message":{"messageId":"m-1","contextId":"c-1","role":"ROLE_USER","parts":[{"text":"hello"}]}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("SendMessage answered %d: %s", resp.StatusCode, b)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/a2a+json" {
		t.Errorf("SendMessage answered as %q; the HTTP+JSON binding answers as application/a2a+json", ct)
	}

	var out struct {
		Task *struct {
			ID        string
			ContextID string
			Status    struct{ State string }
			Artifacts []struct {
				ArtifactID string
				Parts      []struct{ Text string }
			}
			Metadata map[string]string
		}
		Message json.RawMessage
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// SendMessageResponse is a ONEOF: exactly one of task and message.
	if out.Task == nil || out.Message != nil {
		t.Fatalf("the response is not a SendMessageResponse carrying a task: task=%v message=%s",
			out.Task, out.Message)
	}
	if out.Task.Status.State != "TASK_STATE_COMPLETED" {
		t.Errorf("task state %q; A2A v1.0 puts enums on the wire by proto name, so a completed "+
			"task is TASK_STATE_COMPLETED", out.Task.Status.State)
	}
	if out.Task.ID == "" {
		t.Error("task.id is REQUIRED and the agent mints it")
	}
	if out.Task.ContextID != "c-1" {
		t.Errorf("the caller's contextId was not kept: %q", out.Task.ContextID)
	}
	if len(out.Task.Artifacts) == 0 || out.Task.Artifacts[0].ArtifactID == "" ||
		len(out.Task.Artifacts[0].Parts) == 0 || out.Task.Artifacts[0].Parts[0].Text != "echo: hello" {
		t.Errorf("unexpected artifacts: %+v", out.Task.Artifacts)
	}
	// Naming the responder is what lets a rollout test prove WHICH revision
	// answered, which is the whole point of per-revision Services.
	if out.Task.Metadata["agent"] != "answerer" {
		t.Errorf("the task does not name the agent that completed it: %v", out.Task.Metadata)
	}
	// Reported, never dialled: an e2e can prove the operator's injected contract
	// reached the container without a gateway existing.
	if out.Task.Metadata["gateway"] != "http://gw.assayd:8080" {
		t.Errorf("ASSAYD_GATEWAY_URL was not reported back: %v", out.Task.Metadata)
	}
	// With neither knob set, the answer is the one it always was: no marker.
	if m, ok := out.Task.Metadata["marker"]; ok {
		t.Errorf("an unset ANSWER_MARKER reported a marker %q", m)
	}
}

// The e2e reads this to say whether the gateway passed a caller's token on.
func TestTheAnswerSaysWhetherACredentialArrived(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	for credential, want := range map[string]string{"": "false", "Bearer x": "true"} {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/message:send",
			strings.NewReader(`{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("A2A-Version", a2aVersion)
		if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out sendMessageResponse
		err = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if err != nil || out.Task == nil {
			t.Fatalf("not an answered task: %v %+v", err, out)
		}
		if got := out.Task.Metadata["authorization"]; got != want {
			t.Errorf("Authorization %q reported as %q, want %q", credential, got, want)
		}
	}
}

// The agent-to-agent e2e has this agent call another with only what the operator
// injects: the file's name is the host, its content the bearer token.
func TestItCallsAnotherAgentWithTheInjectedTokenAndHost(t *testing.T) {
	var host, credential string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, credential = r.Host, r.Header.Get("Authorization")
		handler().ServeHTTP(w, r)
	}))
	defer gw.Close()
	dir := t.TempDir()
	const billing = "billing.ns.agents.test"
	for name, token := range map[string]string{billing: "for-billing", "audit.ns.agents.test": "for-audit"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ASSAYD_AGENT_GATEWAY_URL", gw.URL)
	t.Setenv("ASSAYD_AGENT_TOKEN_DIR", dir)
	srv := httptest.NewServer(handler())
	defer srv.Close()
	ask := func(called string) *task {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/message:send", strings.NewReader(
			`{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}],"metadata":{"callAgent":"`+called+`"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("A2A-Version", a2aVersion)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out sendMessageResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Task == nil {
			t.Fatalf("not a task: %v", err)
		}
		return out.Task
	}
	if got := ask("billing"); got.Status.State != "TASK_STATE_COMPLETED" || !strings.Contains(got.Artifacts[0].Parts[0].Text, "echo: hello") {
		t.Errorf("the call did not carry the other agent's answer back: %+v", got)
	}
	if host != billing || credential != "Bearer for-billing" {
		t.Errorf("called host %q with %q", host, credential)
	}
	if got := ask("claims"); got.Status.State != "TASK_STATE_FAILED" {
		t.Errorf("a call to an agent there is no token for ended %s", got.Status.State)
	}
}

// The two knobs design 16 §1.1 asks of this fixture: ANSWER_PREFIX changes
// what the answer opens with, so a revision can fail an EvalSuite that expects
// "echo: ", and ANSWER_MARKER rides in the task's metadata, so two revisions
// that both pass can be told apart through the gateway.
func TestTheAnswerPrefixAndTheMarkerAreKnobs(t *testing.T) {
	body := `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`
	answer := func(t *testing.T) (text string, meta map[string]string) {
		t.Helper()
		srv := httptest.NewServer(handler())
		defer srv.Close()
		resp := sendV1(t, srv.URL, body)
		defer resp.Body.Close()
		var out struct {
			Task *struct {
				Artifacts []struct{ Parts []struct{ Text string } }
				Metadata  map[string]string
			}
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Task == nil ||
			len(out.Task.Artifacts) == 0 || len(out.Task.Artifacts[0].Parts) == 0 {
			t.Fatalf("not a SendMessageResponse carrying a task with an artifact: err=%v %+v", err, out)
		}
		return out.Task.Artifacts[0].Parts[0].Text, out.Task.Metadata
	}

	t.Run("a prefix replaces echo, verbatim", func(t *testing.T) {
		t.Setenv("ANSWER_PREFIX", "held: ")
		if text, _ := answer(t); text != "held: hello" {
			t.Errorf("ANSWER_PREFIX=%q answered %q, want %q", "held: ", text, "held: hello")
		}
	})
	t.Run("an empty prefix is a prefix", func(t *testing.T) {
		t.Setenv("ANSWER_PREFIX", "")
		if text, _ := answer(t); text != "hello" {
			t.Errorf("ANSWER_PREFIX set empty answered %q, want %q", text, "hello")
		}
	})
	t.Run("the marker is reported and changes no answer", func(t *testing.T) {
		t.Setenv("AGENT_NAME", "marked")
		t.Setenv("ANSWER_MARKER", "third")
		text, meta := answer(t)
		if meta["marker"] != "third" || meta["agent"] != "marked" {
			t.Errorf("ANSWER_MARKER=third reported metadata %v, want marker third beside agent marked", meta)
		}
		if text != "echo: hello" {
			t.Errorf("a marker changed the answer to %q", text)
		}
	})
}

// sendV1 posts a SendMessageRequest the way an A2A 1.0 client must: with
// `A2A-Version: 1.0`, without which the spec reads the request as 0.3.
func sendV1(t *testing.T, base, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/message:send", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", "1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send message: %v", err)
	}
	return resp
}

// decodeTask reads the task out of a SendMessageResponse.
func decodeTask(t *testing.T, resp *http.Response) (id, text string) {
	t.Helper()
	defer resp.Body.Close()
	var out struct {
		Task *struct {
			ID        string
			Artifacts []struct{ Parts []struct{ Text string } }
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Task == nil ||
		len(out.Task.Artifacts) == 0 || len(out.Task.Artifacts[0].Parts) == 0 {
		t.Fatalf("not a SendMessageResponse carrying a task with an artifact: err=%v %+v", err, out)
	}
	return out.Task.ID, out.Task.Artifacts[0].Parts[0].Text
}

// A task id is minted per task. Two tasks sharing one would make a later
// GetTask — or any receipt keyed on the id — answer for the wrong one.
func TestEachTaskGetsItsOwnID(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	body := `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"x"}]}}`
	a, _ := decodeTask(t, sendV1(t, srv.URL, body))
	b, _ := decodeTask(t, sendV1(t, srv.URL, body))
	if a == "" || a == b {
		t.Errorf("two tasks got ids %q and %q; each task's id must be its own", a, b)
	}
}

// Every text part is answered, not only the first.
func TestEveryTextPartIsEchoed(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	_, text := decodeTask(t, sendV1(t, srv.URL,
		`{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"one"},{"text":"two"}]}}`))
	if text != "echo: one two" {
		t.Errorf("a two-part message was answered %q, want %q", text, "echo: one two")
	}
}

// Version negotiation (spec §3.6): an agent reads an absent A2A-Version as 0.3
// and refuses a version it does not speak. This one speaks 1.0 only.
func TestItRefusesAnyVersionButOnePointZero(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	body := `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"x"}]}}`
	for _, v := range []string{"", "0.3", "9.9"} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/message:send", strings.NewReader(body))
		if v != "" {
			req.Header.Set("A2A-Version", v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "VersionNotSupportedError") {
			t.Errorf("A2A-Version %q was answered %d %s; want 400 VersionNotSupportedError", v, resp.StatusCode, b)
		}
	}
}

// What is not a SendMessageRequest is refused — including the body every e2e in
// this repository sent before the method was real. A fixture that accepted it
// would let a caller that is not speaking A2A pass every assertion made against
// it.
func TestItRefusesWhatIsNotASendMessageRequest(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	for _, tc := range []struct{ name, body string }{
		{"the old echo body", `{"message":{"parts":[{"text":"hello"}]}}`},
		{"no messageId", `{"message":{"role":"ROLE_USER","parts":[{"text":"hello"}]}}`},
		{"no role", `{"message":{"messageId":"m","parts":[{"text":"hello"}]}}`},
		{"the agent's role", `{"message":{"messageId":"m","role":"ROLE_AGENT","parts":[{"text":"hello"}]}}`},
		{"no text part", `{"message":{"messageId":"m","role":"ROLE_USER","parts":[]}}`},
		{"no message", `{}`},
		{"not JSON", `hello`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := sendV1(t, srv.URL, tc.body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s was answered %d, want 400", tc.name, resp.StatusCode)
			}
		})
	}

	// And the endpoint it replaced is gone, rather than left beside it as a
	// second, non-A2A way to get an answer.
	resp, err := http.Post(srv.URL+"/assayd-test/echo", "application/json",
		strings.NewReader(`{"message":{"parts":[{"text":"hello"}]}}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("the retired /assayd-test/echo answered %d, want 404", resp.StatusCode)
	}
	// SendMessage is a POST; anything else is not the method.
	g, err := http.Get(srv.URL + "/message:send")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	g.Body.Close()
	if g.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /message:send answered %d, want 405", g.StatusCode)
	}
}

// rpcAnswer is a JSON-RPC response as this agent sends one.
type rpcAnswer struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// sendRPC posts body to the JSON-RPC path, naming version, and requires the
// status 200 and the media type every answer on that binding has here.
func sendRPC(t *testing.T, base, version, body string) rpcAnswer {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+rpcPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || ct != "application/json" {
		t.Errorf("answered %d as %q, want 200 as application/json", resp.StatusCode, ct)
	}
	var out rpcAnswer
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("not a JSON-RPC response: %v", err)
	}
	if out.JSONRPC != "2.0" || (out.Error == nil) == (len(out.Result) == 0) {
		t.Errorf("not a JSON-RPC 2.0 response with one of result and error: %+v", out)
	}
	return out
}

// With A2A_BINDING=JSONRPC this agent speaks that binding alone (design 33):
// its card declares nothing else, and /message:send is not served, so a client
// that speaks only HTTP+JSON gets no answer from it.
func TestAJSONRPCAgentSpeaksNothingElse(t *testing.T) {
	t.Setenv("A2A_BINDING", "JSONRPC")
	t.Setenv("AGENT_NAME", "rpc")
	t.Setenv("ANSWER_PREFIX", "held: ")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/.well-known/agent-card.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var c card
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		t.Fatal(err)
	}
	want := agentInterface{URL: "http://rpc:8080/rpc", ProtocolBinding: "JSONRPC", ProtocolVersion: "1.0"}
	if len(c.SupportedInterfaces) != 1 || c.SupportedInterfaces[0] != want {
		t.Errorf("supportedInterfaces is %+v, want %+v alone", c.SupportedInterfaces, want)
	}

	const params = `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`
	h := sendV1(t, srv.URL, params)
	h.Body.Close()
	if h.StatusCode != http.StatusNotFound {
		t.Errorf("/message:send answered %d on a JSON-RPC agent, want 404", h.StatusCode)
	}

	out := sendRPC(t, srv.URL, "1.0", `{"jsonrpc":"2.0","id":"r-1","method":"SendMessage","params":`+params+`}`)
	if string(out.ID) != `"r-1"` {
		t.Errorf("the response's id is %s, want the request's", out.ID)
	}
	var res sendMessageResponse
	if err := json.Unmarshal(out.Result, &res); err != nil || res.Task == nil || len(res.Task.Artifacts) != 1 {
		t.Fatalf("the result is not a SendMessageResponse with a task: err=%v %s", err, out.Result)
	}
	if got := res.Task.Artifacts[0].Parts[0].Text; got != "held: hello" || res.Task.Status.State != "TASK_STATE_COMPLETED" {
		t.Errorf("answered %q, %s; want `held: hello`, completed", got, res.Task.Status.State)
	}

	for _, tc := range []struct {
		name, version, body, id string
		code                    int
	}{
		{"not JSON", "1.0", `hello`, `null`, -32700},
		{"no envelope", "1.0", params, `null`, -32600},
		{"no id", "1.0", `{"jsonrpc":"2.0","method":"SendMessage","params":` + params + `}`, `null`, -32600},
		{"another method", "1.0", `{"jsonrpc":"2.0","id":7,"method":"message/send","params":` + params + `}`, `7`, -32601},
		{"no params", "1.0", `{"jsonrpc":"2.0","id":"r","method":"SendMessage"}`, `"r"`, -32602},
		{"no message", "1.0", `{"jsonrpc":"2.0","id":"r","method":"SendMessage","params":{}}`, `"r"`, -32602},
		{"version 0.3", "0.3", `{"jsonrpc":"2.0","id":"r","method":"SendMessage","params":` + params + `}`, `"r"`, -32009},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sendRPC(t, srv.URL, tc.version, tc.body)
			if got.Error == nil || got.Error.Code != tc.code || got.Error.Message == "" || string(got.ID) != tc.id {
				t.Errorf("answered %+v (error %+v), want error %d to id %s", got, got.Error, tc.code, tc.id)
			}
		})
	}
}

func TestTheCardPathIsConfigurable(t *testing.T) {
	// spec.card.path is a real CRD field, so a fixture that hardcoded the default
	// could not exercise an Agent that moved it.
	t.Setenv("CARD_PATH", "/custom-card.json")
	srv := httptest.NewServer(handler())
	defer srv.Close()
	r, err := http.Get(srv.URL + "/custom-card.json")
	if err != nil || r.StatusCode != http.StatusOK {
		t.Fatalf("card not served at the configured path: err=%v status=%v", err, r)
	}
	r.Body.Close()
}

func TestMain(m *testing.M) { os.Exit(m.Run()) }

// fakeMCP stands in for the gateway's tools listener, and it is STRICT about
// the protocol, because a lenient fake pins nothing: an earlier one recorded
// only path, Host and method, and four mutations of the client — dropping
// MCP-Protocol-Version, narrowing Accept, dropping the session id, ignoring
// isError — all passed against it. This one issues a session id and refuses
// any later request that does not echo it, refuses a missing
// MCP-Protocol-Version or an Accept that does not name both types, and
// answers tools/call as SSE LEADING with an empty priming event and a
// notification before the response, as the spec allows a server to.
type fakeOpts struct {
	refuse       bool                // tools/call gets the JSON-RPC error agentgateway gives a refused tool
	toolError    bool                // tools/call answers a result with isError: true
	refuseNotify bool                // notifications/initialized gets a 400
	version      string              // initialize answers this protocolVersion (default 2025-06-18)
	onRequest    func(*http.Request) // sees each request before it is answered
}

func fakeMCP(t *testing.T, o fakeOpts) (*httptest.Server, *[]string) {
	t.Helper()
	const session = "sess-42"
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct{ Text string }
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		if o.onRequest != nil {
			o.onRequest(r)
		}
		seen = append(seen, r.URL.Path+" "+r.Host+" "+msg.Method)
		if a := r.Header.Get("Accept"); !strings.Contains(a, "application/json") ||
			!strings.Contains(a, "text/event-stream") {
			http.Error(w, "Accept must name application/json and text/event-stream", http.StatusNotAcceptable)
			return
		}
		if msg.Method != "initialize" {
			if r.Header.Get("MCP-Protocol-Version") == "" {
				http.Error(w, "MCP-Protocol-Version required after initialize", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Mcp-Session-Id") != session {
				http.Error(w, "unknown session", http.StatusNotFound)
				return
			}
		}
		switch msg.Method {
		case "initialize":
			v := o.version
			if v == "" {
				v = "2025-06-18"
			}
			w.Header().Set("Mcp-Session-Id", session)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"` + v + `"}}`))
		case "notifications/initialized":
			if o.refuseNotify {
				http.Error(w, "no", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			if o.refuse {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"Unknown tool: ` +
					msg.Params.Name + `"}}`))
				return
			}
			isErr := "false"
			if o.toolError {
				isErr = "true"
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("id: 0\ndata:\n\n" +
				`data: {"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"working"}}` + "\n\n" +
				`data: {"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"echo: ` +
				msg.Params.Arguments.Text + `"}],"isError":` + isErr + `}}` + "\n\n"))
		}
	}))
	return srv, &seen
}

type toolAnswer struct {
	Task *struct {
		Status struct {
			State   string
			Message *struct{ Parts []struct{ Text string } }
		}
		Artifacts []struct{ Parts []struct{ Text string } }
		Metadata  map[string]string
	}
}

func sendTool(t *testing.T, base, tool, text string) toolAnswer {
	t.Helper()
	resp := sendV1(t, base, `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"`+text+
		`"}],"metadata":{"tool":"`+tool+`"}}}`)
	defer resp.Body.Close()
	var out toolAnswer
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Task == nil {
		t.Fatalf("not a SendMessageResponse carrying a task: %v", err)
	}
	return out
}

// The agent completes the task BY calling the tool, through the gateway the
// operator injected, at the tool route's hostname — and returns the tool's
// answer as the task's artifact.
func TestItCompletesATaskByCallingATool(t *testing.T) {
	mcp, seen := fakeMCP(t, fakeOpts{})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	t.Setenv("MCP_TOOL_HOST", "mcp.assayd.test")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	out := sendTool(t, srv.URL, "echo_text", "from the agent")
	if out.Task.Status.State != "TASK_STATE_COMPLETED" {
		t.Fatalf("task state %q, want TASK_STATE_COMPLETED: %+v", out.Task.Status.State, out.Task)
	}
	if len(out.Task.Artifacts) == 0 || out.Task.Artifacts[0].Parts[0].Text != "tool echo_text: echo: from the agent" {
		t.Errorf("the artifact is not the tool's answer: %+v", out.Task.Artifacts)
	}
	if out.Task.Metadata["tool"] != "echo_text" {
		t.Errorf("the task does not say which tool completed it: %v", out.Task.Metadata)
	}
	// The MCP lifecycle, in order, on /mcp, at the tool route's host.
	want := []string{
		"/mcp mcp.assayd.test initialize",
		"/mcp mcp.assayd.test notifications/initialized",
		"/mcp mcp.assayd.test tools/call",
	}
	if strings.Join(*seen, "|") != strings.Join(want, "|") {
		t.Errorf("the MCP exchange was %v, want %v", *seen, want)
	}
}

// A tool the gateway refuses fails the TASK — TASK_STATE_FAILED with the
// gateway's answer in the status message — rather than the request.
func TestARefusedToolFailsTheTaskAndSaysWhy(t *testing.T) {
	mcp, _ := fakeMCP(t, fakeOpts{refuse: true})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	srv := httptest.NewServer(handler())
	defer srv.Close()

	out := sendTool(t, srv.URL, "delete_everything", "x")
	if out.Task.Status.State != "TASK_STATE_FAILED" {
		t.Fatalf("a refused tool left the task %q, want TASK_STATE_FAILED", out.Task.Status.State)
	}
	if m := out.Task.Status.Message; m == nil || len(m.Parts) == 0 ||
		!strings.Contains(m.Parts[0].Text, "Unknown tool: delete_everything") {
		t.Errorf("the failed task does not carry the gateway's refusal: %+v", out.Task.Status)
	}
	if len(out.Task.Artifacts) != 0 {
		t.Errorf("a failed task carries an artifact: %+v", out.Task.Artifacts)
	}
}

// With no gateway injected the agent calls nothing. There is no fallback
// address, so a success could only ever mean the gateway carried the call.
func TestWithNoGatewayTheToolCallFailsRatherThanGoingElsewhere(t *testing.T) {
	t.Setenv("ASSAYD_GATEWAY_URL", "")
	srv := httptest.NewServer(handler())
	defer srv.Close()
	out := sendTool(t, srv.URL, "echo_text", "x")
	if out.Task.Status.State != "TASK_STATE_FAILED" || out.Task.Status.Message == nil ||
		!strings.Contains(out.Task.Status.Message.Parts[0].Text, "ASSAYD_GATEWAY_URL") {
		t.Errorf("with no gateway the task is %+v; want FAILED naming ASSAYD_GATEWAY_URL", out.Task.Status)
	}
}

// Design 30: ASSAYD_TOOL_HOST (operator-injected) is used as the Host header.
// MCP_TOOL_HOST is the fallback for backward compatibility in tests.
func TestToolHostHeaderPriority(t *testing.T) {
	// Case 1: ASSAYD_TOOL_HOST is used when set (operator-injected)
	t.Run("ASSAYD_TOOL_HOST is used when set", func(t *testing.T) {
		mcp, seen := fakeMCP(t, fakeOpts{})
		defer mcp.Close()
		t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
		t.Setenv("ASSAYD_TOOL_HOST", "agent.demo.tools.assayd.internal")
		t.Setenv("MCP_TOOL_HOST", "legacy.assayd.test")
		srv := httptest.NewServer(handler())
		defer srv.Close()

		out := sendTool(t, srv.URL, "echo_text", "test")
		if out.Task.Status.State != "TASK_STATE_COMPLETED" {
			t.Fatalf("task state %q, want TASK_STATE_COMPLETED", out.Task.Status.State)
		}
		// The MCP exchange should use ASSAYD_TOOL_HOST, not MCP_TOOL_HOST
		want := "/mcp agent.demo.tools.assayd.internal initialize"
		if len(*seen) == 0 || (*seen)[0] != want {
			t.Errorf("the first MCP call was %v, want %v", *seen, want)
		}
	})

	// Case 2: Falls back to MCP_TOOL_HOST when ASSAYD_TOOL_HOST is not set
	t.Run("falls back to MCP_TOOL_HOST when ASSAYD_TOOL_HOST is unset", func(t *testing.T) {
		mcp, seen := fakeMCP(t, fakeOpts{})
		defer mcp.Close()
		t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
		t.Setenv("ASSAYD_TOOL_HOST", "") // explicitly unset
		t.Setenv("MCP_TOOL_HOST", "mcp.assayd.test")
		srv := httptest.NewServer(handler())
		defer srv.Close()

		out := sendTool(t, srv.URL, "echo_text", "test")
		if out.Task.Status.State != "TASK_STATE_COMPLETED" {
			t.Fatalf("task state %q, want TASK_STATE_COMPLETED", out.Task.Status.State)
		}
		want := "/mcp mcp.assayd.test initialize"
		if len(*seen) == 0 || (*seen)[0] != want {
			t.Errorf("the first MCP call was %v, want %v (should fall back to MCP_TOOL_HOST)", *seen, want)
		}
	})

	// Case 3: Neither set means no Host header override
	t.Run("no Host header when neither is set", func(t *testing.T) {
		mcp, seen := fakeMCP(t, fakeOpts{})
		defer mcp.Close()
		t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
		t.Setenv("ASSAYD_TOOL_HOST", "")
		t.Setenv("MCP_TOOL_HOST", "")
		srv := httptest.NewServer(handler())
		defer srv.Close()

		out := sendTool(t, srv.URL, "echo_text", "test")
		if out.Task.Status.State != "TASK_STATE_COMPLETED" {
			t.Fatalf("task state %q, want TASK_STATE_COMPLETED", out.Task.Status.State)
		}
		// With no host override, the Host header will be the server's address.
		// The first element should NOT contain a custom host.
		if len(*seen) == 0 {
			t.Fatal("no MCP calls were made")
		}
		// The host in the log will be the httptest server's address (127.0.0.1:...)
		// Just verify the call was made with no custom host.
		if strings.Contains((*seen)[0], "tools.assayd") {
			t.Errorf("expected no custom Host header, got %v", *seen)
		}
	})
}

// Design 39: a case of an EvalSuite is a message with no metadata, so an agent
// whose case needs a tool calls it without being told to. A message that names
// its own tool and binding still gets those.
func TestAMessageThatNamesNoToolGetsTheAgentsOwn(t *testing.T) {
	mcp, seen := fakeMCP(t, fakeOpts{})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	t.Setenv("ASSAYD_TOOL_HOST", "tools.assayd.test")
	t.Setenv("ASSAYD_TOOL_HOST_MORE_FILES", "more-files.assayd.test")
	t.Setenv("ANSWER_TOOL", "echo_text")
	t.Setenv("ANSWER_MARKER", "two")
	ask := func(prefix, metadata, wantHost string) {
		t.Helper()
		*seen = nil
		t.Setenv("ANSWER_TOOL_HOST_PREFIX", prefix)
		srv := httptest.NewServer(handler())
		defer srv.Close()
		resp := sendV1(t, srv.URL, `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]`+metadata+`}}`)
		defer resp.Body.Close()
		var out toolAnswer
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Task == nil {
			t.Fatalf("not a SendMessageResponse carrying a task: %v", err)
		}
		if out.Task.Status.State != "TASK_STATE_COMPLETED" || len(out.Task.Artifacts) == 0 ||
			out.Task.Artifacts[0].Parts[0].Text != "tool echo_text: echo: hello" || out.Task.Metadata["marker"] != "two" {
			t.Errorf("the tool did not answer the task under this revision's marker: %+v", out.Task)
		}
		if want := "/mcp " + wantHost + " tools/call"; len(*seen) == 0 || (*seen)[len(*seen)-1] != want {
			t.Errorf("the calls were %v, want the last to be %q", *seen, want)
		}
	}
	ask("", "", "tools.assayd.test")
	ask("more-files", "", "more-files.assayd.test")
	ask("more-files", `,"metadata":{"tool":"echo_text"}`, "tools.assayd.test")
}

// Design 39: an agent that was never written to send its caller token sends
// none, though the operator has mounted one.
func TestAnAgentCanLeaveItsToolTokenOut(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	mcp, _ := fakeMCP(t, fakeOpts{onRequest: func(r *http.Request) { got = append(got, r.Header.Get("Authorization")) }})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	t.Setenv("ASSAYD_TOOL_TOKEN_FILE", file)
	t.Setenv("ANSWER_TOOL_SENDS_TOKEN", "false")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	if out := sendTool(t, srv.URL, "echo_text", "x"); out.Task.Status.State != "TASK_STATE_COMPLETED" {
		t.Fatalf("task state %q, want TASK_STATE_COMPLETED", out.Task.Status.State)
	}
	if want := []string{"", "", ""}; !slices.Equal(got, want) {
		t.Errorf("the requests carried %q, want no token", got)
	}
}

// Design 32: the kubelet replaces the token file as the token nears its expiry,
// so every request reads it again. The fake replaces it between the requests of
// one tool call.
func TestTheToolTokenIsReadForEveryRequest(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	write := func(token string) {
		if err := os.WriteFile(file, []byte(token), 0o600); err != nil {
			t.Error(err)
		}
	}
	write("first\n")
	var got []string
	mcp, _ := fakeMCP(t, fakeOpts{onRequest: func(r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		write(fmt.Sprintf("token-%d", len(got)))
	}})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	t.Setenv("ASSAYD_TOOL_TOKEN_FILE", file)
	srv := httptest.NewServer(handler())
	defer srv.Close()

	if out := sendTool(t, srv.URL, "echo_text", "x"); out.Task.Status.State != "TASK_STATE_COMPLETED" {
		t.Fatalf("task state %q, want TASK_STATE_COMPLETED", out.Task.Status.State)
	}
	want := []string{"Bearer first", "Bearer token-1", "Bearer token-2"}
	if !slices.Equal(got, want) {
		t.Errorf("the requests carried %q, want %q", got, want)
	}

	// A file that cannot be read fails the task; no request goes without a token.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	out := sendTool(t, srv.URL, "echo_text", "x")
	if out.Task.Status.State != "TASK_STATE_FAILED" || !strings.Contains(out.Task.Status.Message.Parts[0].Text, "read the tool token") {
		t.Errorf("with no token file the task is %+v; want FAILED naming the token", out.Task.Status)
	}
	if len(got) != len(want) {
		t.Errorf("a request was sent without a token: %q", got[len(want):])
	}
}

// Without the variable nothing is sent: the header would reach the MCP server.
func TestNoTokenFileMeansNoAuthorizationHeader(t *testing.T) {
	var got []string
	mcp, _ := fakeMCP(t, fakeOpts{onRequest: func(r *http.Request) { got = append(got, r.Header.Values("Authorization")...) }})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	t.Setenv("ASSAYD_TOOL_TOKEN_FILE", "")
	srv := httptest.NewServer(handler())
	defer srv.Close()
	if out := sendTool(t, srv.URL, "echo_text", "x"); out.Task.Status.State != "TASK_STATE_COMPLETED" || len(got) != 0 {
		t.Errorf("task state %q, Authorization %q; want COMPLETED and none", out.Task.Status.State, got)
	}
}

// Design 35: metadata.hostPrefix picks a binding's own host and token. The other
// binding's are never used in their place.
func TestTheHostPrefixPicksTheBinding(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"plain", "docs"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"-token"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var auth []string
	mcp, seen := fakeMCP(t, fakeOpts{onRequest: func(r *http.Request) { auth = append(auth, r.Header.Get("Authorization")) }})
	defer mcp.Close()
	t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
	t.Setenv("ASSAYD_TOOL_HOST", "plain.test")
	t.Setenv("ASSAYD_TOOL_TOKEN_FILE", filepath.Join(dir, "plain"))
	t.Setenv("ASSAYD_TOOL_HOST_DOCS_V2", "docs.test")
	t.Setenv("ASSAYD_TOOL_TOKEN_FILE_DOCS_V2", filepath.Join(dir, "docs"))
	t.Setenv("ASSAYD_TOOL_HOST_OPEN", "open.test")
	srv := httptest.NewServer(handler())
	defer srv.Close()
	ask := func(prefix string) *http.Response {
		return sendV1(t, srv.URL, `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"x"}],`+
			`"metadata":{"tool":"echo_text","hostPrefix":"`+prefix+`"}}}`)
	}
	for prefix, want := range map[string][2]string{
		"docs-v2": {"docs.test", "Bearer docs-token"},
		"open":    {"open.test", ""},
	} {
		*seen, auth = nil, nil
		_ = ask(prefix).Body.Close()
		if len(*seen) != 3 || !strings.Contains((*seen)[0], want[0]) || auth[0] != want[1] {
			t.Errorf("hostPrefix %s: the requests were %v with %q; want host and token %q", prefix, *seen, auth, want)
		}
	}
	*seen = nil
	resp := ask("missing")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || len(*seen) != 0 {
		t.Errorf("a hostPrefix with no variable got %d and sent %v; want 400 and nothing", resp.StatusCode, *seen)
	}
}

// Each way the tool call can go wrong fails the TASK, with a message naming
// what went wrong — never a COMPLETED task with an empty or wrong artifact.
func TestEveryMCPFailureFailsTheTaskAndSaysWhy(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts fakeOpts
		want string
	}{
		{"the tool reports isError", fakeOpts{toolError: true}, "reported an error"},
		{"the notification is refused", fakeOpts{refuseNotify: true}, "notifications/initialized"},
		{"the server answers a version not offered", fakeOpts{version: "2099-01-01"}, "protocolVersion 2099-01-01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mcp, _ := fakeMCP(t, tc.opts)
			defer mcp.Close()
			t.Setenv("ASSAYD_GATEWAY_URL", mcp.URL)
			srv := httptest.NewServer(handler())
			defer srv.Close()
			out := sendTool(t, srv.URL, "echo_text", "x")
			if out.Task.Status.State != "TASK_STATE_FAILED" || out.Task.Status.Message == nil ||
				!strings.Contains(out.Task.Status.Message.Parts[0].Text, tc.want) {
				t.Errorf("%s: task is %+v, want FAILED naming %q", tc.name, out.Task.Status, tc.want)
			}
		})
	}
}

// The hold mechanism for e2e tests: when RESPONDER_HOLD=true, SendMessage
// blocks until POST /release. GET /held returns 200 when blocked, 204 otherwise.
func TestTheHoldMechanismBlocksUntilReleased(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	// Initially not held
	resp, err := http.Get(srv.URL + "/held")
	if err != nil {
		t.Fatalf("get /held: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("/held before any request: %d, want 204", resp.StatusCode)
	}

	// Start a SendMessage that will block
	done := make(chan struct{})
	var sendResp *http.Response
	go func() {
		defer close(done)
		sendResp = sendV1(t, srv.URL,
			`{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`)
	}()

	// Wait for the request to be held
	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		resp, err = http.Get(srv.URL + "/held")
		if err != nil {
			t.Fatalf("get /held: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			break
		}
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/held while request blocked: %d, want 200", resp.StatusCode)
	}

	// SendMessage should still be blocked
	select {
	case <-done:
		t.Fatal("SendMessage returned before /release")
	default:
	}

	// Release the held request
	resp, err = http.Post(srv.URL+"/release", "", nil)
	if err != nil {
		t.Fatalf("post /release: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/release: %d, want 200", resp.StatusCode)
	}

	// SendMessage should complete
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SendMessage did not complete after /release")
	}

	if sendResp == nil {
		t.Fatal("sendResp is nil")
	}
	defer sendResp.Body.Close()
	if sendResp.StatusCode != http.StatusOK {
		t.Errorf("SendMessage after release: %d, want 200", sendResp.StatusCode)
	}
}

// The hold is ONE-SHOT: only the first SendMessage blocks. After release,
// subsequent SendMessages proceed immediately without blocking.
func TestHoldIsOneShot(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	// First SendMessage blocks
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		resp := sendV1(t, srv.URL, `{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"first"}]}}`)
		_ = resp.Body.Close()
	}()

	// Wait for it to be held
	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		resp, _ := http.Get(srv.URL + "/held")
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			break
		}
	}

	// Release
	resp, err := http.Post(srv.URL+"/release", "", nil)
	if err != nil {
		t.Fatalf("post /release: %v", err)
	}
	resp.Body.Close()

	// Wait for first to complete
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("first SendMessage did not complete after release")
	}

	// Second SendMessage should complete immediately (ONE-SHOT: no blocking)
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		resp := sendV1(t, srv.URL, `{"message":{"messageId":"m2","role":"ROLE_USER","parts":[{"text":"second"}]}}`)
		_ = resp.Body.Close()
	}()

	select {
	case <-done2:
		// Good: completed immediately
	case <-time.After(500 * time.Millisecond):
		t.Fatal("second SendMessage blocked after release; hold should be one-shot")
	}

	// /held should return 204 (no one waiting) because the second didn't block
	resp, err = http.Get(srv.URL + "/held")
	if err != nil {
		t.Fatalf("get /held: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("/held after one-shot release: %d, want 204", resp.StatusCode)
	}
}

// If the held request is cancelled, /held must stop returning 200.
func TestCancellationClearsHeldState(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	// Start a cancellable SendMessage
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/message:send",
			strings.NewReader(`{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("A2A-Version", "1.0")
		_, _ = http.DefaultClient.Do(req)
	}()

	// Wait for it to be held
	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		resp, _ := http.Get(srv.URL + "/held")
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			break
		}
	}

	// Confirm it is held
	resp, _ := http.Get(srv.URL + "/held")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request not held: %d", resp.StatusCode)
	}

	// Cancel the request
	cancel()

	// Wait for the goroutine to exit
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("SendMessage did not exit after cancel")
	}

	// Poll /held for 204 with a deadline; cancellation may take a moment to clear.
	deadline := time.Now().Add(2 * time.Second)
	var lastStatus int
	cleared := false
	for time.Now().Before(deadline) {
		resp, _ := http.Get(srv.URL + "/held")
		lastStatus = resp.StatusCode
		resp.Body.Close()
		if lastStatus == http.StatusNoContent {
			cleared = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !cleared {
		t.Fatalf("/held after cancellation: %d, want 204", lastStatus)
	}

	// Cancellation is terminal: a later SendMessage is not held again.
	later := make(chan int, 1)
	go func() {
		resp := sendV1(t, srv.URL, `{"message":{"messageId":"m2","role":"ROLE_USER","parts":[{"text":"hello"}]}}`)
		resp.Body.Close()
		later <- resp.StatusCode
	}()
	select {
	case code := <-later:
		if code != http.StatusOK {
			t.Fatalf("SendMessage after a cancelled hold: %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		_, _ = http.Post(srv.URL+"/release", "", nil) // unblock it before failing
		t.Fatal("a SendMessage after a cancelled hold was held again; cancellation must be terminal")
	}
}

// Exactly ONE request may own the hold. Two concurrent requests: only one
// blocks, cancelling it clears held, and the other completes immediately.
func TestOnlyOneRequestOwnsTheHold(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	// Cancel both requests on every exit path so srv.Close() doesn't wait.
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()

	// Start first SendMessage
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		req, _ := http.NewRequestWithContext(ctx1, http.MethodPost, srv.URL+"/message:send",
			strings.NewReader(`{"message":{"messageId":"m1","role":"ROLE_USER","parts":[{"text":"first"}]}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("A2A-Version", "1.0")
		_, _ = http.DefaultClient.Do(req)
	}()

	// Poll /held until 200 to confirm first request owns the hold.
	heldDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(heldDeadline) {
		resp, _ := http.Get(srv.URL + "/held")
		status := resp.StatusCode
		resp.Body.Close()
		if status == http.StatusOK {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Confirm first is held before proceeding.
	resp, _ := http.Get(srv.URL + "/held")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first request not held: %d", resp.StatusCode)
	}

	// Second concurrent request should NOT block (ownership already taken)
	done2 := make(chan struct{})
	status2 := 0
	go func() {
		defer close(done2)
		req, _ := http.NewRequestWithContext(ctx2, http.MethodPost, srv.URL+"/message:send",
			strings.NewReader(`{"message":{"messageId":"m2","role":"ROLE_USER","parts":[{"text":"second"}]}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("A2A-Version", "1.0")
		resp, _ := http.DefaultClient.Do(req)
		if resp != nil {
			status2 = resp.StatusCode
			_ = resp.Body.Close()
		}
	}()

	// Second should complete immediately (not blocked)
	select {
	case <-done2:
		// Good: second request was not held
	case <-time.After(500 * time.Millisecond):
		t.Fatal("concurrent request blocked; only one request should own the hold")
	}
	if status2 != http.StatusOK {
		t.Fatalf("the non-owner's SendMessage returned %d, want 200", status2)
	}
	// The non-owner's completion must not have cleared the owner's hold.
	if r, err := http.Get(srv.URL + "/held"); err != nil || r.StatusCode != http.StatusOK {
		if r != nil {
			r.Body.Close()
		}
		t.Fatal("/held stopped reporting the owner's hold after a non-owner request completed")
	} else {
		r.Body.Close()
	}

	// First should still be blocked
	select {
	case <-done1:
		t.Fatal("first request completed without release")
	default:
	}

	// Cancel the first (owner) request
	cancel1()

	// Wait for first to exit
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("first SendMessage did not exit after cancel")
	}

	// Poll /held for 204 (ownership cleared)
	clearedDeadline := time.Now().Add(2 * time.Second)
	var lastStatus int
	for time.Now().Before(clearedDeadline) {
		resp, _ := http.Get(srv.URL + "/held")
		lastStatus = resp.StatusCode
		resp.Body.Close()
		if lastStatus == http.StatusNoContent {
			return // success
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("/held after owner cancelled: %d, want 204", lastStatus)
}

// /held and /release are registered only when RESPONDER_HOLD=true.
// With HOLD off, they return 404, so CARD_PATH=/held does not conflict.
func TestHoldEndpointsAbsentWhenDisabled(t *testing.T) {
	// RESPONDER_HOLD is not set (or empty), so hold is disabled
	t.Setenv("RESPONDER_HOLD", "")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/held")
	if err != nil {
		t.Fatalf("get /held: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/held with HOLD disabled: %d, want 404", resp.StatusCode)
	}

	resp, err = http.Post(srv.URL+"/release", "", nil)
	if err != nil {
		t.Fatalf("post /release: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("/release with HOLD disabled: %d, want 404", resp.StatusCode)
	}
}

// The hold ends on its own after RESPONDER_HOLD_MAX, so a slow test cannot
// make the operator's case time out; a /release after that answers 409, so
// the test cannot claim it observed a hold that had already ended.
func TestTheHoldExpiresAndALateReleaseIsRefused(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	t.Setenv("RESPONDER_HOLD_MAX", "300ms")
	srv := httptest.NewServer(handler())
	defer srv.Close()

	start := time.Now()
	resp := sendV1(t, srv.URL, `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SendMessage after the hold expired: %d, want 200", resp.StatusCode)
	}
	if took := time.Since(start); took < 250*time.Millisecond || took > 3*time.Second {
		t.Fatalf("the held SendMessage returned after %s; want about RESPONDER_HOLD_MAX (300ms)", took)
	}
	r, err := http.Post(srv.URL+"/release", "", nil)
	if err != nil {
		t.Fatalf("post /release: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("/release after the hold expired: %d, want 409", r.StatusCode)
	}
}

// A release after the hold's deadline is refused even when it arrives before
// the owner has run its own cleanup: activity is judged by the deadline under
// the mutex, not by flags the owner updates later.
func TestAReleaseAfterTheDeadlineIsRefusedBeforeOwnerCleanup(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	t.Setenv("RESPONDER_HOLD_MAX", "200ms")
	// Keep the owner's own timer from firing until well after the release,
	// so the release lands after the deadline but before the owner's cleanup.
	holdTimerSlack = 2 * time.Second
	t.Cleanup(func() { holdTimerSlack = 0 })
	srv := httptest.NewServer(handler())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/message:send",
			strings.NewReader(`{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"hello"}]}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("A2A-Version", "1.0")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r, err := http.Get(srv.URL + "/held")
		if err == nil {
			r.Body.Close()
			if r.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the request was never held")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Past the 200ms deadline; the owner's timer has not fired (slack).
	time.Sleep(250 * time.Millisecond)
	r, err := http.Post(srv.URL+"/release", "", nil)
	if err != nil {
		t.Fatalf("post /release: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusConflict {
		t.Fatalf("/release after the hold's deadline: %d, want 409", r.StatusCode)
	}
	cancel()
	<-done
}
