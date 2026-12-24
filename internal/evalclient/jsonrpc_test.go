// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package evalclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Design 33's unit rows: the eval over A2A's JSON-RPC binding.

func jsonRPC(u string) Interface {
	return Interface{URL: u, ProtocolBinding: "JSONRPC", ProtocolVersion: "1.0"}
}

// A card with no HTTP+JSON 1.0 entry falls to its first JSONRPC 1.0 one. An
// HTTP+JSON 1.0 entry anywhere is taken before it, and one that is refused is
// not passed over for it.
//
// Mutations: take the first entry on either binding in card order; pass a
// refused HTTP+JSON entry over; drop the version from the JSON-RPC match.
func TestJSONRPCIsTheFallbackBinding(t *testing.T) {
	grpc := Interface{URL: "http://x/grpc", ProtocolBinding: "GRPC", ProtocolVersion: "1.0"}
	old := func(b string) Interface {
		return Interface{URL: "http://x/old", ProtocolBinding: b, ProtocolVersion: "0.3"}
	}
	for name, tc := range map[string]struct {
		in   []Interface
		want string // "" is a refusal
	}{
		"JSON-RPC alone":                 {[]Interface{jsonRPC("http://x/rpc")}, "/rpc"},
		"after what the eval ignores":    {[]Interface{grpc, old("JSONRPC"), old("HTTP+JSON"), jsonRPC("http://x/rpc")}, "/rpc"},
		"the first of two":               {[]Interface{jsonRPC("http://x/first"), jsonRPC("http://x/second")}, "/first"},
		"HTTP+JSON after it":             {[]Interface{jsonRPC("http://x/rpc"), httpJSON("http://x/rest")}, "/rest/message:send"},
		"a refused HTTP+JSON after it":   {[]Interface{jsonRPC("http://x/rpc"), httpJSON("http://x/rest?q=1")}, ""},
		"a refused first, a good second": {[]Interface{jsonRPC("http://x/rpc?q=1"), jsonRPC("http://x/second")}, ""},
		"only an older JSON-RPC":         {[]Interface{old("JSONRPC")}, ""},
		"only gRPC":                      {[]Interface{grpc}, ""},
	} {
		got, err := EndpointPath(tc.in)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%s: EndpointPath = %q, %v; want %q", name, got, err, tc.want)
		}
	}
}

// The path is the card's, exactly: nothing is trimmed or appended, because an
// agent serving /sub-agent answers /sub-agent/ with a redirect the eval does
// not follow. An empty path is "/", the only change, which is what goes on the
// wire for it anyway.
//
// Mutation: trim the trailing "/", as the HTTP+JSON join does.
func TestAJSONRPCPathIsSentAsWritten(t *testing.T) {
	for in, want := range map[string]string{
		"http://x": "/", "http://x/": "/", "http://x/rpc": "/rpc", "http://x/rpc/": "/rpc/", "http://x//a/": "//a/",
		"http://x/message:send/": "/message:send/", "http://x/a-._~:@$&+,;=b": "/a-._~:@$&+,;=b",
		"http://x/message:sendx": "/message:sendx", "http://x/MESSAGE:SEND": "/MESSAGE:SEND",
	} {
		got, err := EndpointPath([]Interface{jsonRPC(in)})
		if err != nil || got != want {
			t.Errorf("EndpointPath(%q) = %q, %v; want %q", in, got, err, want)
			continue
		}
		if s := sentURI(t, got); s != want {
			t.Errorf("%q is recorded as %q and sent as %q", in, got, s)
		}
	}
}

// Every refusal of an HTTP+JSON entry is one of a JSON-RPC entry too, for its
// own cause and naming its own binding. Two more are JSON-RPC's alone: a path
// ending in /message:send, which the eval would later read as HTTP+JSON, and a
// url with no "//", whose path would otherwise be read as empty.
//
// Mutations: drop the suffix refusal; drop the opaque refusal.
func TestJSONRPCRefusals(t *testing.T) {
	const m = "marker.invalid/marker"
	tenanted := jsonRPC("http://" + m)
	tenanted.Tenant = "marker"
	for name, tc := range map[string]struct {
		in    Interface
		cause string
	}{
		"query":                 {jsonRPC("http://" + m + "?marker=1"), "query or a fragment"},
		"empty query":           {jsonRPC("http://" + m + "?"), "query or a fragment"},
		"empty fragment":        {jsonRPC("http://" + m + "#"), "query or a fragment"},
		"unparseable":           {jsonRPC("http://" + m + "/%zz"), "does not parse"},
		"an escape":             {jsonRPC("http://" + m + "/a%2Fb"), "is not one the eval admits"},
		"a byte not in the set": {jsonRPC("http://" + m + "/a!b"), "is not one the eval admits"},
		"a tenant":              {tenanted, "with a tenant"},
		"the HTTP+JSON suffix":  {jsonRPC("http://" + m + "/message:send"), `ends in "/message:send"`},
		"the suffix alone":      {jsonRPC("http://marker.invalid/message:send"), `ends in "/message:send"`},
		"no scheme":             {jsonRPC("marker.invalid:8080/marker"), "no path to read"},
		"a scheme and no //":    {jsonRPC("http:marker"), "no path to read"},
	} {
		got, err := EndpointPath([]Interface{tc.in, jsonRPC("http://x/good")})
		var be *BindingError
		if !errors.As(err, &be) {
			t.Errorf("%s: EndpointPath = %q, %v; want a *BindingError", name, got, err)
			continue
		}
		if msg := be.Error(); !strings.Contains(msg, tc.cause) || !strings.Contains(msg, "JSONRPC 1.0 at supportedInterfaces[0]") ||
			strings.Contains(msg, "marker") {
			t.Errorf("%s: %q; want cause %q, naming JSONRPC and no part of the url", name, msg, tc.cause)
		}
	}
}

// A run remembers its binding by its path alone, so for every path either
// binding admits, the path EndpointPath gives must read back as the binding it
// was taken from. The paths are every single allowed byte in three positions,
// and the ones closest to the suffix that tells the two apart.
//
// Mutations: tell the binding by strings.Contains; drop the suffix refusal.
func TestThePathTellsTheBinding(t *testing.T) {
	paths := []string{"", "/", "//", "/message:send", "/message:send/", "/a/message:send", "/message:send/b",
		"/amessage:send", "/message:sen", "/message:sendd"}
	for b := 0; b < 256; b++ {
		if c := string([]byte{byte(b)}); pathSendsAsWritten(c) {
			paths = append(paths, "/"+c, "/a"+c+"b", "/a/"+c)
		}
	}
	admitted := map[string]int{}
	for _, p := range paths {
		for _, in := range []Interface{httpJSON("http://x" + p), jsonRPC("http://x" + p)} {
			got, err := EndpointPath([]Interface{in})
			if err != nil {
				if in.ProtocolBinding != "JSONRPC" || !strings.HasSuffix(p, "/message:send") {
					t.Errorf("%s %q is refused: %v", in.ProtocolBinding, p, err)
				}
				continue
			}
			admitted[in.ProtocolBinding]++
			if b := BindingOf(got); b != in.ProtocolBinding {
				t.Errorf("%s %q gives %q, which reads back as %s", in.ProtocolBinding, p, got, b)
			}
		}
	}
	if admitted["HTTP+JSON"] != len(paths) || admitted["JSONRPC"] != len(paths)-2 {
		t.Errorf("of %d paths, %v were admitted; want all on HTTP+JSON, and all but the two ending in "+
			"/message:send on JSONRPC", len(paths), admitted)
	}
}

// rpcServer is a candidate that speaks only JSON-RPC: it answers a SendMessage
// call with the envelope answer builds around the request's id, and anything
// else as an agent with one POST route does. It records what it was sent.
type rpcServer struct {
	addr    string
	headers http.Header
	uri     string
	body    []byte
}

func newRPCServer(t *testing.T, answer func(id string) string) *rpcServer {
	t.Helper()
	s := &rpcServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.headers, s.uri = r.Header.Clone(), r.Method+" "+r.RequestURI
		s.body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		var call struct {
			JSONRPC, Method string
			ID              json.RawMessage
			Params          struct {
				Message struct{ Parts []struct{ Text string } }
			}
		}
		if err := json.Unmarshal(s.body, &call); err != nil || call.JSONRPC != "2.0" || call.Method != "SendMessage" ||
			len(call.Params.Message.Parts) != 1 {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`)
			return
		}
		_, _ = io.WriteString(w, answer(string(call.ID)))
	}))
	t.Cleanup(srv.Close)
	s.addr = hostOf(t, srv.URL)
	return s
}

func sendRPC(t *testing.T, s *rpcServer, expect string) Outcome {
	t.Helper()
	return sendOn(t, New(), context.Background(), Case{
		Address: s.addr, Path: "/rpc", Message: "What is 2 + 2?", Expect: contains(expect), TimeoutSeconds: 2,
	})
}

const rpcDone = `{"task":{"id":"t","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"text":"4"}]}]}}`

// The request: one POST to the path as written, the media type and version
// header the binding names, and an envelope of exactly jsonrpc, id, method and
// params, whose params are the very SendMessageRequest HTTP+JSON sends. The id
// is a fresh string for every send.
//
// Mutations: the method's 0.3 name, message/send; a constant id; the
// HTTP+JSON media type.
func TestTheJSONRPCRequest(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		s := newRPCServer(t, func(id string) string { return `{"jsonrpc":"2.0","id":` + id + `,"result":` + rpcDone + `}` })
		if got := sendRPC(t, s, "4"); got != pass {
			t.Fatalf("outcome %+v, want a pass", got)
		}
		if s.uri != "POST /rpc" {
			t.Errorf("the candidate was sent %q, want POST /rpc", s.uri)
		}
		if v, c := s.headers.Values("A2A-Version"), s.headers.Values("Content-Type"); !equal(v, []string{"1.0"}) ||
			!equal(c, []string{"application/json"}) || s.headers.Get("Authorization") != "" {
			t.Errorf("A2A-Version %q, Content-Type %q, Authorization %q; want 1.0, application/json and none",
				v, c, s.headers.Get("Authorization"))
		}
		var top, params, msg map[string]json.RawMessage
		var id, messageID string
		for _, err := range []error{json.Unmarshal(s.body, &top), json.Unmarshal(top["params"], &params),
			json.Unmarshal(params["message"], &msg), json.Unmarshal(top["id"], &id),
			json.Unmarshal(msg["messageId"], &messageID)} {
			if err != nil {
				t.Fatalf("the body %s: %v", s.body, err)
			}
		}
		if !equal(keys(top), []string{"id", "jsonrpc", "method", "params"}) || string(top["jsonrpc"]) != `"2.0"` ||
			string(top["method"]) != `"SendMessage"` {
			t.Errorf("the envelope is %s; want jsonrpc 2.0, id, method SendMessage and params, and nothing else", s.body)
		}
		if want := `{"message":{"messageId":"` + messageID + `","role":"ROLE_USER","parts":[{"text":"What is 2 + 2?"}]}}`; string(top["params"]) != want || messageID == "" {
			t.Errorf("params are %s, want the request HTTP+JSON sends, %s", top["params"], want)
		}
		if id == "" || seen[id] {
			t.Errorf("id %q is empty or was sent before; each send needs a fresh one", id)
		}
		seen[id] = true
	}
}

// What comes back. A result is scored by the same table as an HTTP+JSON body.
// Anything that is not the response to this call is ProtocolError, whatever
// answer it carries: every envelope below holds a completed task whose text
// satisfies the case, so an unwrapping that skipped its check would pass.
//
// Mutations: each condition of rpcResult dropped in turn.
func TestJSONRPCAnswers(t *testing.T) {
	const err = `{"code":-32603,"message":"Internal error"}`
	task := func(state string) string { return strings.Replace(rpcDone, "TASK_STATE_COMPLETED", state, 1) }
	for _, tc := range []struct {
		name, body string // ID stands for the id sent
		want       Outcome
	}{
		{"a good answer", `{"jsonrpc":"2.0","id":ID,"result":` + rpcDone + `}`, pass},
		{"a message", `{"jsonrpc":"2.0","id":ID,"result":{"message":{"parts":[{"text":"4"}]}}}`, pass},
		{"a null error beside the result", `{"jsonrpc":"2.0","id":ID,"result":` + rpcDone + `,"error":null}`, pass},
		{"a member the client does not read", `{"jsonrpc":"2.0","id":ID,"result":` + rpcDone + `,"x":1}`, pass},
		{"a bad answer", `{"jsonrpc":"2.0","id":ID,"result":` + strings.Replace(rpcDone, `"4"`, `"5"`, 1) + `}`, fail(ReasonMismatch)},
		{"a failed task", `{"jsonrpc":"2.0","id":ID,"result":` + task("TASK_STATE_FAILED") + `}`, fail(ReasonTaskNotCompleted)},
		{"a task not finished", `{"jsonrpc":"2.0","id":ID,"result":` + task("TASK_STATE_SUBMITTED") + `}`, fail(ReasonTaskNotCompleted)},
		{"an error, status 200", `{"jsonrpc":"2.0","id":ID,"error":` + err + `}`, fail(ReasonProtocolError)},
		{"an error beside a result", `{"jsonrpc":"2.0","id":ID,"result":` + rpcDone + `,"error":` + err + `}`, fail(ReasonProtocolError)},
		{"a null result beside an error", `{"jsonrpc":"2.0","id":ID,"result":null,"error":` + err + `}`, fail(ReasonProtocolError)},
		{"a null result", `{"jsonrpc":"2.0","id":ID,"result":null}`, fail(ReasonProtocolError)},
		{"no result and no error", `{"jsonrpc":"2.0","id":ID}`, fail(ReasonProtocolError)},
		{"another call's id", `{"jsonrpc":"2.0","id":"eval-0","result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"a numeric id", `{"jsonrpc":"2.0","id":1,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"a null id", `{"jsonrpc":"2.0","id":null,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"no id", `{"jsonrpc":"2.0","result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"no jsonrpc", `{"id":ID,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"another jsonrpc", `{"jsonrpc":"1.0","id":ID,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"a jsonrpc that is a number", `{"jsonrpc":2.0,"id":ID,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"keys in another case", `{"jsonrpc":"2.0","id":ID,"Result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"a duplicate result", `{"jsonrpc":"2.0","id":ID,"result":` + task("TASK_STATE_FAILED") + `,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"a duplicate error", `{"jsonrpc":"2.0","id":ID,"error":` + err + `,"error":null,"result":` + rpcDone + `}`, fail(ReasonProtocolError)},
		{"not UTF-8 beside the result", "{\"jsonrpc\":\"2.0\",\"id\":ID,\"result\":" + rpcDone + ",\"x\":\"\xff\"}", fail(ReasonProtocolError)},
		{"a batch", `[{"jsonrpc":"2.0","id":ID,"result":` + rpcDone + `}]`, fail(ReasonProtocolError)},
		{"a bare task, no envelope", rpcDone, fail(ReasonProtocolError)},
		{"a result that is the bare task", `{"jsonrpc":"2.0","id":ID,"result":{"id":"t","status":{"state":"TASK_STATE_COMPLETED"},"artifacts":[{"parts":[{"text":"4"}]}]}}`, fail(ReasonProtocolError)},
		{"a result that is a string", `{"jsonrpc":"2.0","id":ID,"result":"4"}`, fail(ReasonProtocolError)},
		{"a bare number", `4`, fail(ReasonProtocolError)},
		{"not JSON", `four`, fail(ReasonProtocolError)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRPCServer(t, func(id string) string { return strings.ReplaceAll(tc.body, "ID", id) })
			if got := sendRPC(t, s, "4"); got != tc.want {
				t.Errorf("outcome %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Any status but 200 is ProtocolError on this binding too, and a redirect is
// not followed: ADK answers 307 for its path with a trailing slash.
func TestAJSONRPCAnswerNeedsStatus200(t *testing.T) {
	for _, code := range []int{201, 307, 400, 500} {
		var hits int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			var call struct{ ID string }
			_ = json.NewDecoder(r.Body).Decode(&call)
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(code)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%q,"result":%s}`, call.ID, rpcDone)
		}))
		got := sendOn(t, New(), context.Background(), Case{Address: hostOf(t, srv.URL), Path: "/rpc", Message: "q",
			Expect: contains("4"), TimeoutSeconds: 2})
		srv.Close()
		if got != fail(ReasonProtocolError) || hits != 1 {
			t.Errorf("status %d: outcome %+v after %d requests, want ProtocolError after one", code, got, hits)
		}
	}
}

// The two bindings are not interchangeable, which is what makes a downgrade in
// the middle of a JSON-RPC run fail its cases and not pass them (design 33
// §3). The HTTP+JSON request, sent to an agent that speaks only JSON-RPC, gets
// an error; and a JSON-RPC answer, with the right text in it, is no
// SendMessageResponse to HTTP+JSON's scoring.
func TestHTTPJSONCannotPassAJSONRPCAgent(t *testing.T) {
	s := newRPCServer(t, func(id string) string { return `{"jsonrpc":"2.0","id":` + id + `,"result":` + rpcDone + `}` })
	got := sendOn(t, New(), context.Background(), Case{Address: s.addr, Path: "/rpc/message:send", Message: "q",
		Expect: contains("4"), TimeoutSeconds: 2})
	if got != fail(ReasonProtocolError) {
		t.Errorf("the HTTP+JSON request to a JSON-RPC agent: outcome %+v, want ProtocolError", got)
	}
	if got := score([]byte(`{"jsonrpc":"2.0","id":"x","result":`+rpcDone+`}`), contains("4")); got != fail(ReasonProtocolError) {
		t.Errorf("a JSON-RPC answer scored as HTTP+JSON's: %+v, want ProtocolError", got)
	}
}
