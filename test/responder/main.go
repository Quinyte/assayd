// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

// Command responder is the smallest agent that is actually an agent: it serves
// an A2A Agent Card and completes one A2A task, over the binding its card
// declares.
//
// It exists because of a finding, not a feature request. Every e2e test in this
// repository ran `registry.k8s.io/pause` — a container that does nothing — so
// no test anywhere sent a request to an agent, and the platform's central claim
// that governance becomes real at the gateway had never been exercised. A card
// fetch, a route, a policy and a budget all need something on the other end
// before any of them can be measured.
//
// **This is a test fixture, not design 09's SDK template.** ADR-0030 narrowed
// the commitment to "the parts of 09 that slice needs", and what the slice
// needs is a real responder to point at. It deliberately does not implement the
// skills directory, the JetStream task store, Sigstore card signing, OTel spans
// or the typed-pending retry — each is design 09's and each would be a promise
// this repository cannot keep yet. What it does implement, it implements for
// real: the card is served by the container, which ADR-0019 makes the source of
// truth, rather than by a fixture the operator was handed.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// card is the A2A **v1.0** Agent Card, pinned to `a2aproject/A2A` @ `v1.0.1`
// (`specification/a2a.proto`) — see
// `docs/research/a2a-v1.0-card-and-transport-2026-09.md`.
//
// The first version of this fixture served a **v0.x** card: top-level `url` and
// `protocolVersion`, plus a `sharedTaskState` capability that has never existed
// in any version. It agreed with the operator because one hand wrote both, and
// the agreement was mistaken for verification. A conformant card puts the
// version inside `supportedInterfaces[]`, and `AgentCapabilities` has exactly
// four fields.
type card struct {
	Name                string           `json:"name"`
	Description         string           `json:"description"`
	Version             string           `json:"version"`
	SupportedInterfaces []agentInterface `json:"supportedInterfaces"`
	Capabilities        capsSpec         `json:"capabilities"`
	DefaultInputModes   []string         `json:"defaultInputModes"`
	DefaultOutputModes  []string         `json:"defaultOutputModes"`
	Skills              []skill          `json:"skills"`
}

// agentInterface is where the protocol version actually lives. protocolBinding
// is an open string; JSONRPC, GRPC and HTTP+JSON are the officially supported
// values. This fixture declares one of the first and third, HTTP+JSON unless
// A2A_BINDING says JSONRPC, and implements ONE of its methods, SendMessage —
// see the task handler for everything it does not.
type agentInterface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
}

type skill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// capsSpec is the whole of AgentCapabilities. `sharedTaskState` and
// `stateTransitionHistory` are NOT in it and never were in v1.0 — the first
// version of this fixture invented the first and carried the second from v0.x.
// Design 02 §3.2 keyed a condition off the invented one; A71 records that.
type capsSpec struct {
	Streaming         bool     `json:"streaming"`
	PushNotifications bool     `json:"pushNotifications"`
	ExtendedAgentCard bool     `json:"extendedAgentCard"`
	Extensions        []string `json:"extensions,omitempty"`
}

func main() {
	port := env("PORT", "8080")
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("responder listening on :%s", port)

	// SIGTERM, which the kubelet sends when design 02 §3.7's drain deletes the
	// Deployment (A88). By default the responder drains like an agent should:
	// it stops accepting and finishes what it already holds, so a held task
	// sent before the deletion still returns its whole answer. With
	// RESPONDER_IGNORE_SIGTERM=true it ignores the signal and keeps accepting
	// until the kubelet kills it at its grace, so an e2e can tell "the route
	// was withdrawn" from "the Pod stopped listening", and can make a drain
	// run to its deadline.
	stopSelfAfter(os.Getenv("RESPONDER_EXIT_AFTER"))
	var term chan os.Signal
	if os.Getenv("RESPONDER_IGNORE_SIGTERM") == "true" {
		signal.Ignore(syscall.SIGTERM)
		log.Printf("ignoring SIGTERM")
	} else {
		term = make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	if err := serve(srv, ln, term); err != nil {
		log.Fatalf("serve: %v", err)
	}
	log.Printf("drained")
}

// exit ends the process. A unit test replaces it.
var exit = os.Exit

// stopSelfAfter makes this an agent whose container keeps stopping: with
// RESPONDER_EXIT_AFTER=5s it answers for five seconds and then exits with an
// error, on every start (design 02 A94). A value that is not a duration stops
// the process at once, because an agent that kept running would pass a test
// that meant it to stop.
func stopSelfAfter(after string) {
	if after == "" {
		return
	}
	d, err := time.ParseDuration(after)
	if err != nil || d <= 0 {
		log.Printf("RESPONDER_EXIT_AFTER is %q, which is not a duration above zero", after)
		exit(2)
		return
	}
	time.AfterFunc(d, func() {
		log.Printf("exiting, as RESPONDER_EXIT_AFTER=%s asks", after)
		exit(1)
	})
}

// serve runs srv on ln until term delivers, then drains: Shutdown stops
// accepting and waits for every request in flight. A nil term never delivers,
// which is the ignore-SIGTERM mode. Separated from main so a unit test can
// send the signal.
func serve(srv *http.Server, ln net.Listener, term <-chan os.Signal) error {
	drained := make(chan error, 1)
	go func() {
		<-term
		log.Printf("SIGTERM: draining")
		drained <- srv.Shutdown(context.Background())
	}()
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	// Serve returns as soon as Shutdown starts; Shutdown itself waits for the
	// requests in flight. Return only once it has, or the process would exit
	// with them unanswered.
	return <-drained
}

// handler builds the mux. Separated from main so the contract can be tested
// without a container, a cluster or a port.
// holdTimerSlack delays the owner's own expiry timer past its deadline. It is
// zero except in a unit test that needs a release to land after the deadline
// but before the owner's cleanup, to prove /release judges the deadline itself.
var holdTimerSlack time.Duration

func handler() http.Handler {
	port := env("PORT", "8080")
	name := env("AGENT_NAME", "responder")
	cardPath := env("CARD_PATH", "/.well-known/agent-card.json")

	// ASSAYD_GATEWAY_URL is the operator's injected contract (design 02 §11,
	// A65). It is REPORTED, never dialled, so an e2e can prove injection reached
	// the container without this fixture needing a gateway to exist.
	gateway := os.Getenv("ASSAYD_GATEWAY_URL")

	// The two knobs design 16 §1.1 asks of this fixture, so that an e2e can
	// tell a revision that fails an EvalSuite from two that pass it, and the
	// two passing ones from each other, through the gateway. Each is in the
	// Agent's env, so changing either mints a revision.
	//
	// ANSWER_PREFIX replaces the "echo: " the answer opens with. It is read
	// verbatim, never trimmed, because the default's trailing space is part
	// of it, and an empty value is a prefix like any other; only an unset
	// variable keeps the default. ANSWER_MARKER, when set, is reported in the
	// task's metadata as `marker`, beside `agent`: it changes no answer text,
	// so a suite passes with or without it.
	prefix, ok := os.LookupEnv("ANSWER_PREFIX")
	if !ok {
		prefix = "echo: "
	}
	marker := os.Getenv("ANSWER_MARKER")

	// ANSWER_TOOL has this agent complete a message that names no tool by
	// calling that one, at the binding with the ANSWER_TOOL_HOST_PREFIX. A
	// message says which tool to call in its metadata, and an EvalSuite's case
	// has none, so without this no case could need a tool (design 39).
	//
	// ANSWER_TOOL_SENDS_TOKEN=false has every tool call go without the caller
	// token the operator mounted: an agent that was never written to send it.
	defaultTool, defaultPrefix := os.Getenv("ANSWER_TOOL"), os.Getenv("ANSWER_TOOL_HOST_PREFIX")
	sendsToken := os.Getenv("ANSWER_TOOL_SENDS_TOKEN") != "false"

	// A2A_BINDING is the one binding this agent speaks: HTTP+JSON, or JSONRPC
	// for an agent that answers no HTTP+JSON request at all (design 33). Any
	// other value stops the process: a typo that fell back to HTTP+JSON would
	// pass a test meant to prove the other binding.
	binding := env("A2A_BINDING", bindingHTTPJSON)
	interfacePath := "/"
	switch binding {
	case bindingHTTPJSON:
	case bindingJSONRPC:
		interfacePath = rpcPath
	default:
		log.Fatalf("A2A_BINDING is %q; this agent speaks %s or %s", binding, bindingHTTPJSON, bindingJSONRPC)
	}

	// Hold mechanism for e2e tests: when RESPONDER_HOLD=true, SendMessage
	// blocks until POST /release is called. GET /held returns 200 when a request
	// is waiting. This lets a test prove the gate held BEFORE the eval completed.
	//
	// Exactly ONE request may own the hold. The first SendMessage takes ownership
	// atomically; any concurrent or later SendMessage is never held. Cancelling
	// the owner releases ownership and clears /held; a non-owner never touches
	// the state. After release, no future request blocks (ONE-SHOT).
	holdEnabled := os.Getenv("RESPONDER_HOLD") == "true"
	// The hold ends on its own after holdMax, which leaves headroom inside the
	// operator's case timeout (at most 10s) for delivery and the response; it
	// is headroom, not a guarantee. POST /release answers 200 only if, under
	// holdMu, the owner's deadline has not passed.
	holdMax := 5 * time.Second
	if v := os.Getenv("RESPONDER_HOLD_MAX"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			holdMax = d
		}
	}
	var ownerCounter uint64 // atomic counter for owner IDs
	var (
		holdMu       sync.Mutex
		holdOwnerID  uint64        // non-zero when a request owns the hold
		holdReleased bool          // true after POST /release; never hold again
		holdRelease  chan struct{} // closed by POST /release to unblock
		holdDeadline time.Time     // when the current owner's hold expires
	)

	self := card{
		Name:        name,
		Description: "minimal HTTP responder — assayd e2e fixture",
		Version:     "0.1.0",
		SupportedInterfaces: []agentInterface{{
			URL:             fmt.Sprintf("http://%s:%s%s", name, port, interfacePath),
			ProtocolBinding: binding,
			ProtocolVersion: "1.0",
		}},
		Capabilities:       capsSpec{Streaming: false},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills: []skill{{
			ID: "echo", Name: "echo",
			Description: "returns the text it was sent",
			Tags:        []string{"test"},
		}, {
			ID: "call_tool", Name: "call_tool",
			Description: "calls the MCP tool named in message.metadata.tool, with the message " +
				"text as its `text` argument, through the gateway at ASSAYD_GATEWAY_URL",
			Tags: []string{"test", "mcp"},
		}},
	}

	mux := http.NewServeMux()

	// received counts every SendMessage that reached this process, refused or
	// not, and GET /received reports it. Design 02 §8's drain row 1 reads it
	// from the Pod after the route is withdrawn: a request through the Gateway
	// that reached the Pod anyway would raise it, whatever the client saw.
	var received atomic.Int64
	mux.HandleFunc("GET /received", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, received.Load())
	})

	mux.HandleFunc(cardPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Deterministic bytes: design 02 §3.4 digests the card and re-fetches on
		// drift, so a field whose value changed per request — a timestamp, a
		// counter — would look like drift on every reconcile.
		if err := json.NewEncoder(w).Encode(self); err != nil {
			log.Printf("encode card: %v", err)
		}
	})

	// SendMessage, written for the HTTP+JSON binding: `POST
	// /message:send`, a `SendMessageRequest` in and a `SendMessageResponse` out,
	// pinned to `a2aproject/A2A` @ `v1.0.1` (`specification/a2a.proto`, and
	// `docs/research/a2a-v1.0-card-and-transport-2026-09.md` §2).
	//
	// It replaced `/assayd-test/echo`, and the comment that stood here argued
	// against doing exactly this. That argument was right about one thing and is
	// kept for it: this fixture must not become the only thing in the repository
	// claiming to speak A2A, and the A2A CLIENT is design 08's (`assayd invoke`,
	// 08:22). What overrode the rest is ADR-0030's stop criterion, which is
	// literal — the slice is carried "until one agent completes one A2A task …
	// through the gateway". A request to a path no A2A binding has, answered with
	// a state no A2A version defines, is not one; every e2e that claimed "the
	// agent answered through the gateway" was measuring a bespoke echo.
	//
	// So ONE method is real, and nothing else is claimed. What is NOT
	// implemented: GetTask, ListTasks, CancelTask, streaming (the card says
	// `streaming: false`), push notifications, the extended card, `tenant`,
	// `configuration`, any version but 1.0, and the binding's error mapping — a refusal here is a
	// 400 with a plain JSON body, which a test may rely on for the status and not
	// for the shape. Every task this returns is already TASK_STATE_COMPLETED,
	// because echoing is synchronous; a caller asking GetTask for it gets a 404.
	send := func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		// Version negotiation, which the first version of this handler did not
		// do — so every request the e2e sent was, by the spec's own rule, a v0.3
		// request answered with v1.0 shapes. Spec §3.6: a client MUST send
		// `A2A-Version`, and an agent MUST read an empty value as 0.3 and MUST
		// answer an unsupported version with VersionNotSupportedError. This agent
		// speaks 1.0 only, so an absent header is refused along with a wrong one.
		if v := r.Header.Get("A2A-Version"); v != a2aVersion {
			if v == "" {
				v = "0.3 (no A2A-Version header, which the spec reads as 0.3)"
			}
			refuse(w, "VersionNotSupportedError: this agent speaks A2A "+a2aVersion+", not "+v)
			return
		}
		var req sendMessageRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			refuse(w, "the body is not a SendMessageRequest: "+err.Error())
			return
		}
		// The proto's REQUIRED fields, checked rather than defaulted. A fixture
		// that accepted the old echo body — `{"message":{"parts":[…]}}`, no
		// messageId and no role — would let a caller that is not speaking A2A
		// pass every assertion made against it.
		m := req.Message
		switch {
		case m == nil:
			refuse(w, "message is REQUIRED")
			return
		case m.MessageID == "":
			refuse(w, "message.messageId is REQUIRED")
			return
		// Stricter than the proto, whose REQUIRED means only "not the default";
		// the spec defines ROLE_USER as a message "from the client to the
		// server", and this fixture holds a client to it.
		case m.Role != "ROLE_USER":
			refuse(w, fmt.Sprintf("message.role is %q; a message a client sends is ROLE_USER", m.Role))
			return
		}
		var texts []string
		for _, p := range m.Parts {
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		if len(texts) == 0 {
			// Not a proto rule: `parts` is REQUIRED, and text-only is this agent's
			// own input mode (`defaultInputModes: [text/plain]`).
			refuse(w, "message.parts carries no text part, and text is the only mode this agent accepts")
			return
		}
		contextID := m.ContextID
		if contextID == "" {
			contextID = newID("ctx")
		}

		// Hold mechanism: block until POST /release when holding is enabled.
		// This lets the e2e test prove the gate held before the eval completed.
		// Exactly ONE request may own the hold. The first takes ownership atomically;
		// concurrent or later requests proceed without blocking. ONE-SHOT: after
		// release, no future request blocks.
		if holdEnabled {
			holdMu.Lock()
			if holdReleased || holdOwnerID != 0 {
				// Already released OR another request owns the hold; proceed.
				holdMu.Unlock()
			} else {
				// Take ownership atomically.
				ownerCounter++
				myID := ownerCounter
				holdOwnerID = myID
				holdDeadline = time.Now().Add(holdMax)
				if holdRelease == nil {
					holdRelease = make(chan struct{})
				}
				releaseCh := holdRelease
				holdMu.Unlock()
				log.Printf("SendMessage held (owner=%d); waiting for POST /release", myID)
				select {
				case <-releaseCh:
					log.Printf("SendMessage released (owner=%d)", myID)
				case <-time.After(holdMax + holdTimerSlack):
					log.Printf("SendMessage hold expired after %s (owner=%d)", holdMax, myID)
					holdMu.Lock()
					holdReleased = true
					holdMu.Unlock()
				case <-r.Context().Done():
					log.Printf("SendMessage cancelled while held (owner=%d)", myID)
					// Only the owner clears ownership.
					holdMu.Lock()
					if holdOwnerID == myID {
						holdOwnerID = 0
					}
					// Terminal: a cancelled hold is not re-armed by a later request.
					holdReleased = true
					holdMu.Unlock()
					return
				}
				holdMu.Lock()
				if holdOwnerID == myID {
					holdOwnerID = 0
				}
				holdMu.Unlock()
			}
		}

		// metadata.callAgent has this agent complete its task by calling another
		// one, as design 37 says it should: with nothing but what the operator
		// told it.
		if called, _ := m.Metadata["callAgent"].(string); called != "" {
			t := &task{ID: newID("task"), ContextID: contextID,
				Metadata: map[string]string{"agent": name, "called": called}}
			answer, err := callAgent(r.Context(), os.Getenv("ASSAYD_AGENT_GATEWAY_URL"),
				os.Getenv("ASSAYD_AGENT_TOKEN_DIR"), called, strings.Join(texts, " "))
			if err != nil {
				t.Status = taskStatus{State: "TASK_STATE_FAILED", Message: &message{
					MessageID: newID("msg"), Role: "ROLE_AGENT", Parts: []part{{Text: err.Error()}},
				}}
			} else {
				t.Status = taskStatus{State: "TASK_STATE_COMPLETED"}
				t.Artifacts = []artifact{{ArtifactID: newID("artifact"), Name: "agent-result",
					Parts: []part{{Text: answer}}}}
			}
			w.Header().Set("Content-Type", a2aContentType)
			if err := json.NewEncoder(w).Encode(sendMessageResponse{Task: t}); err != nil {
				log.Printf("encode task: %v", err)
			}
			return
		}

		// The call_tool skill: the agent completes this task BY making an MCP
		// tool call, through the gateway the operator told it about. That is
		// ADR-0030's clause with its subject — "one agent completes one A2A task
		// and one MCP tool call through the gateway" — where before the MCP call
		// came from a test Pod and no agent made one.
		tool, _ := m.Metadata["tool"].(string)
		hostPrefix, _ := m.Metadata["hostPrefix"].(string)
		if tool == "" {
			tool, hostPrefix = defaultTool, defaultPrefix
		}
		if tool != "" {
			// Design 30: use ASSAYD_TOOL_HOST (operator-injected) as the Host header.
			// Fall back to MCP_TOOL_HOST for backward compatibility in tests.
			toolHost, tokenFile := os.Getenv("ASSAYD_TOOL_HOST"), os.Getenv("ASSAYD_TOOL_TOKEN_FILE")
			if toolHost == "" {
				toolHost = os.Getenv("MCP_TOOL_HOST")
			}
			// Design 35: metadata.hostPrefix picks the binding with that prefix,
			// by the variables the operator gives it. There is no fallback.
			if hostPrefix != "" {
				suffix := "_" + strings.ToUpper(strings.ReplaceAll(hostPrefix, "-", "_"))
				toolHost, tokenFile = os.Getenv("ASSAYD_TOOL_HOST"+suffix), os.Getenv("ASSAYD_TOOL_TOKEN_FILE"+suffix)
				if toolHost == "" {
					refuse(w, "ASSAYD_TOOL_HOST"+suffix+" is not set")
					return
				}
			}
			if !sendsToken {
				tokenFile = ""
			}
			t := &task{ID: newID("task"), ContextID: contextID,
				Metadata: map[string]string{"agent": name, "gateway": gateway, "tool": tool}}
			if marker != "" {
				t.Metadata["marker"] = marker
			}
			result, err := callTool(r.Context(), gateway, toolHost, tokenFile, tool,
				strings.Join(texts, " "))
			if err != nil {
				// FAILED, not a 400: the request was a valid SendMessageRequest and
				// the task ran; what failed was the work, and the status message
				// says what the gateway or the tool answered.
				t.Status = taskStatus{State: "TASK_STATE_FAILED", Message: &message{
					MessageID: newID("msg"), Role: "ROLE_AGENT", Parts: []part{{Text: err.Error()}},
				}}
			} else {
				t.Status = taskStatus{State: "TASK_STATE_COMPLETED"}
				t.Artifacts = []artifact{{ArtifactID: newID("artifact"), Name: "tool-result",
					Parts: []part{{Text: "tool " + tool + ": " + result}}}}
			}
			w.Header().Set("Content-Type", a2aContentType)
			if err := json.NewEncoder(w).Encode(sendMessageResponse{Task: t}); err != nil {
				log.Printf("encode task: %v", err)
			}
			return
		}
		out := sendMessageResponse{Task: &task{
			ID:        newID("task"),
			ContextID: contextID,
			Status:    taskStatus{State: "TASK_STATE_COMPLETED"},
			Artifacts: []artifact{{
				ArtifactID: newID("artifact"),
				Name:       "echo",
				Parts:      []part{{Text: prefix + strings.Join(texts, " ")}},
			}},
			// Which agent answered, and what the operator injected, ride in the
			// task's own metadata — a `google.protobuf.Struct` the proto gives
			// every Task for exactly this — rather than in fields A2A does not
			// have. Naming the agent is what lets a rollout test prove WHICH
			// Agent answered, and the marker which of its revisions; the
			// gateway URL is REPORTED, never dialled.
			Metadata: map[string]string{"agent": name, "gateway": gateway},
		}}
		if marker != "" {
			out.Task.Metadata["marker"] = marker
		}
		// Whether the request still carried a credential when it got here, and
		// never the credential: design 37's rows require that it does not.
		out.Task.Metadata["authorization"] = strconv.FormatBool(r.Header.Get("Authorization") != "")
		// §11.1: the HTTP+JSON binding SHOULD answer as application/a2a+json.
		w.Header().Set("Content-Type", a2aContentType)
		if err := json.NewEncoder(w).Encode(out); err != nil {
			log.Printf("encode task: %v", err)
		}
	}
	// One binding, never both: a JSON-RPC agent has no /message:send, so a
	// client that ignored its card gets a 404 there and not an answer.
	if binding == bindingJSONRPC {
		mux.HandleFunc("POST "+rpcPath, overJSONRPC(send))
	} else {
		mux.HandleFunc("POST /message:send", send)
	}

	// Distinct from the card path on purpose. A readiness probe that fetched the
	// card would make "the card is servable" and "the agent is up" the same
	// signal, and design 02 §3.4 needs them separate: a candidate becomes Ready
	// FIRST and the card is fetched after.
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "ok")
	})

	// POST /exit stops the process with an error, so an e2e can choose when a
	// container stops. Registered only when RESPONDER_EXIT=true.
	if os.Getenv("RESPONDER_EXIT") == "true" {
		mux.HandleFunc("POST /exit", func(w http.ResponseWriter, _ *http.Request) {
			log.Printf("exiting, as POST /exit asks")
			exit(1)
		})
	}

	// Hold-mechanism endpoints for e2e tests. GET /held returns 200 when a
	// SendMessage is blocked; POST /release unblocks it. Registered only when
	// RESPONDER_HOLD=true, so CARD_PATH=/held does not conflict.
	if holdEnabled {
		mux.HandleFunc("/held", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			holdMu.Lock()
			hasOwner := holdOwnerID != 0
			holdMu.Unlock()
			if hasOwner {
				w.WriteHeader(http.StatusOK)
				fmt.Fprintln(w, "held")
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		})
		mux.HandleFunc("/release", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			holdMu.Lock()
			// Active means an owner exists, nothing ended its hold, and its
			// deadline has not passed, all read under holdMu, so an expiry that
			// has already happened is never reported as a live hold even before
			// the owner's own cleanup runs. A cancellation is not checked here: the
			// operator's 10s case timer starts before delivery and the hold's on
			// receipt, so a slow delivery could let cancellation come first. The
			// e2e therefore relies on the release AND a matching Passed verdict,
			// which a cancelled case cannot produce, not on the 200 alone.
			active := holdOwnerID != 0 && !holdReleased && time.Now().Before(holdDeadline)
			if holdRelease != nil {
				select {
				case <-holdRelease:
					// already closed
				default:
					close(holdRelease)
				}
			}
			// ONE-SHOT: mark as released and clear ownership.
			holdReleased = true
			holdOwnerID = 0
			holdMu.Unlock()
			if !active {
				// Nothing was held: the hold had expired, was cancelled, or
				// never started. The caller cannot claim it observed a hold.
				http.Error(w, "no active hold", http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusOK)
			fmt.Fprintln(w, "released")
		})
	}

	log.Printf("responder %q ready, card at %s, gateway=%q", name, cardPath, gateway)
	return mux
}

// The SendMessage request and response, as protojson renders a2a.proto: field
// names in lowerCamelCase, enums by their proto name. Only the fields this
// fixture reads or writes are declared; the rest of each message is optional.
type sendMessageRequest struct {
	Message *message `json:"message"`
}

type message struct {
	MessageID string         `json:"messageId"`
	ContextID string         `json:"contextId,omitempty"`
	Role      string         `json:"role"`
	Parts     []part         `json:"parts"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// part is a oneof over text, raw, url and data; this agent reads and writes text.
type part struct {
	Text string `json:"text,omitempty"`
}

// sendMessageResponse is a ONEOF of task and message — not a bare task. This
// fixture always answers with a task, so `message` is never set.
type sendMessageResponse struct {
	Task *task `json:"task,omitempty"`
}

type task struct {
	ID        string            `json:"id"`
	ContextID string            `json:"contextId,omitempty"`
	Status    taskStatus        `json:"status"`
	Artifacts []artifact        `json:"artifacts,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// taskStatus.state is SCREAMING_SNAKE on the wire. The echo endpoint this
// replaced answered "ok", which no A2A version defines.
type taskStatus struct {
	State   string   `json:"state"`
	Message *message `json:"message,omitempty"`
}

type artifact struct {
	ArtifactID string `json:"artifactId"`
	Name       string `json:"name,omitempty"`
	Parts      []part `json:"parts"`
}

// a2aVersion is the only A2A version this agent speaks, and a2aContentType the
// media type the HTTP+JSON binding answers in. rpcPath is where it serves the
// JSON-RPC binding, whose path is the agent's to choose.
const (
	a2aVersion      = "1.0"
	a2aContentType  = "application/a2a+json"
	bindingHTTPJSON = "HTTP+JSON"
	bindingJSONRPC  = "JSONRPC"
	rpcPath         = "/rpc"
)

// callTool makes one MCP tool call through the gateway: `initialize`,
// `notifications/initialized`, then `tools/call`, over Streamable HTTP at
// `<ASSAYD_GATEWAY_URL>/mcp`, with the Host set to the tool route's hostname.
//
// It goes NOWHERE but the gateway. There is no direct tool URL in this agent's
// configuration, so a call that succeeds went through the gateway, and a
// refusal the fixture MCP server would never give — it answers every tool it
// has — is the gateway's. An unset ASSAYD_GATEWAY_URL is an error, not a
// fallback.
//
// The reply may be JSON or Server-Sent Events and the caller cannot choose:
// agentgateway answers a successful MCP exchange as SSE even when the upstream
// answered JSON, and answers its own errors as bare JSON.
func callTool(ctx context.Context, gatewayURL, host, tokenFile, tool, text string) (string, error) {
	if gatewayURL == "" {
		return "", fmt.Errorf("ASSAYD_GATEWAY_URL is not set, and this agent sends tool calls " +
			"nowhere but the gateway")
	}
	endpoint := strings.TrimRight(gatewayURL, "/") + "/mcp"
	client := &http.Client{Timeout: 15 * time.Second}
	const offered = "2025-06-18"
	session, version := "", offered
	post := func(msg map[string]any) (map[string]any, http.Header, error) {
		body, _ := json.Marshal(msg)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, nil, err
		}
		if host != "" {
			req.Host = host
		}
		// Design 32: the kubelet replaces this file as the token nears its
		// expiry, so it is read for every request and never kept.
		if tokenFile != "" {
			token, err := os.ReadFile(tokenFile)
			if err != nil {
				return nil, nil, fmt.Errorf("read the tool token: %w", err)
			}
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if msg["method"] != "initialize" {
			req.Header.Set("MCP-Protocol-Version", version)
		}
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, nil, fmt.Errorf("the gateway at %s did not answer: %w", endpoint, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		id, isRequest := msg["id"]
		if !isRequest {
			// A notification takes no response, but it can still be refused,
			// and a refusal ignored here would surface later as something else.
			if resp.StatusCode/100 != 2 {
				return nil, nil, fmt.Errorf("the gateway refused %v with %s", msg["method"], resp.Status)
			}
			return nil, resp.Header, nil
		}
		// The response is the message whose id matches the request. On an SSE
		// stream a server may send requests, notifications or an empty priming
		// event first; taking the first `data:` line would read one of those
		// as the answer and complete the task with an empty artifact.
		candidates := [][]byte{raw}
		if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			candidates = nil
			for _, line := range strings.Split(string(raw), "\n") {
				if after, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
					if d := strings.TrimSpace(after); d != "" {
						candidates = append(candidates, []byte(d))
					}
				}
			}
		}
		for _, c := range candidates {
			var out map[string]any
			if json.Unmarshal(c, &out) == nil && fmt.Sprint(out["id"]) == fmt.Sprint(id) {
				return out, resp.Header, nil
			}
		}
		return nil, nil, fmt.Errorf("the gateway answered %s %q, which carries no JSON-RPC response "+
			"to request %v", resp.Status, strings.TrimSpace(string(raw)), id)
	}
	rpcErr := func(out map[string]any) error {
		if e, ok := out["error"].(map[string]any); ok {
			return fmt.Errorf("the MCP call was refused: %v (code %v)", e["message"], e["code"])
		}
		return nil
	}

	init, hdr, err := post(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": version, "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "assayd-e2e-responder", "version": "0.1.0"},
		}})
	if err != nil {
		return "", err
	}
	if err := rpcErr(init); err != nil {
		return "", err
	}
	if res, _ := init["result"].(map[string]any); res != nil {
		// A server answers with a version it supports; if that is not the one
		// this client offered, the client does not speak it and must stop.
		if v, _ := res["protocolVersion"].(string); v != "" && v != offered {
			return "", fmt.Errorf("the MCP server answered protocolVersion %s; this agent speaks %s only", v, offered)
		}
	}
	session = hdr.Get("Mcp-Session-Id")
	if _, _, err := post(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); err != nil {
		return "", err
	}
	out, _, err := post(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": map[string]any{"text": text}}})
	if err != nil {
		return "", err
	}
	if err := rpcErr(out); err != nil {
		return "", err
	}
	res, _ := out["result"].(map[string]any)
	content, _ := res["content"].([]any)
	var got string
	if len(content) > 0 {
		first, _ := content[0].(map[string]any)
		got, _ = first["text"].(string)
	}
	if isErr, _ := res["isError"].(bool); isErr {
		return "", fmt.Errorf("the tool %s reported an error: %s", tool, got)
	}
	return got, nil
}

// overJSONRPC serves send, the HTTP+JSON handler, over A2A's JSON-RPC 2.0
// binding (spec §9): the request's params are the SendMessageRequest send
// reads, and what send answers is the response's result, or its error when
// send refused. Every answer is status 200, as a2a-sdk's server gives one, so
// a client has to read the body to see an error. The error codes are the
// spec's (§5.4), told apart only as far as send tells them.
func overJSONRPC(send http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		reply := func(id json.RawMessage, member string, v any) {
			if len(id) == 0 {
				id = json.RawMessage("null")
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, member: v}); err != nil {
				log.Printf("encode response: %v", err)
			}
		}
		fail := func(id json.RawMessage, code int, why string) {
			reply(id, "error", map[string]any{"code": code, "message": why})
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			fail(nil, -32700, "the body is not a JSON-RPC request: "+err.Error())
			return
		}
		switch {
		case req.JSONRPC != "2.0" || len(req.ID) == 0:
			fail(req.ID, -32600, `a request needs "jsonrpc": "2.0" and an id`)
			return
		case req.Method != "SendMessage":
			fail(req.ID, -32601, fmt.Sprintf("this agent has no method %q", req.Method))
			return
		}
		inner := r.Clone(r.Context())
		inner.Body = io.NopCloser(bytes.NewReader(req.Params))
		got := &answer{header: http.Header{}, code: http.StatusOK}
		send(got, inner)
		if r.Context().Err() != nil {
			return // a held request its caller gave up on: send wrote nothing
		}
		if got.code != http.StatusOK {
			var why struct{ Error string }
			_ = json.Unmarshal(got.body.Bytes(), &why)
			code := -32602
			if strings.HasPrefix(why.Error, "VersionNotSupportedError") {
				code = -32009
			}
			fail(req.ID, code, why.Error)
			return
		}
		reply(req.ID, "result", json.RawMessage(got.body.Bytes()))
	}
}

// answer is a ResponseWriter that keeps what a handler wrote.
type answer struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (a *answer) Header() http.Header         { return a.header }
func (a *answer) WriteHeader(code int)        { a.code = code }
func (a *answer) Write(b []byte) (int, error) { return a.body.Write(b) }

func refuse(w http.ResponseWriter, why string) {
	w.Header().Set("Content-Type", a2aContentType)
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": why})
}

// newID is unique per call and carries no meaning. A task id is minted by the
// agent, never by the caller.
func newID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("read random: %v", err)
	}
	return prefix + "-" + hex.EncodeToString(b)
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// callAgent sends text to another Agent through the gateway (design 37) and
// returns that Agent's whole answer. The token directory has one file for each
// Agent this one may call: the file's name is the Host to send, and it begins
// with the Agent's name and a dot.
func callAgent(ctx context.Context, gatewayURL, tokenDir, called, text string) (string, error) {
	if gatewayURL == "" || tokenDir == "" {
		return "", fmt.Errorf("ASSAYD_AGENT_GATEWAY_URL or ASSAYD_AGENT_TOKEN_DIR is not set: this Agent has no spec.agents, or the gateway is disabled")
	}
	entries, err := os.ReadDir(tokenDir)
	if err != nil {
		return "", fmt.Errorf("read the token directory: %w", err)
	}
	host := ""
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), called+".") {
			host = e.Name()
		}
	}
	if host == "" {
		return "", fmt.Errorf("there is no token for Agent %q", called)
	}
	// Read for each request: the kubelet replaces the file.
	token, err := os.ReadFile(filepath.Join(tokenDir, host))
	if err != nil {
		return "", fmt.Errorf("read the token for %q: %w", called, err)
	}
	body, err := json.Marshal(map[string]any{"message": map[string]any{"messageId": newID("msg"),
		"role": "ROLE_USER", "parts": []any{map[string]any{"text": text}}}})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(gatewayURL, "/")+"/message:send", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Host = host
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("A2A-Version", a2aVersion)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("the gateway did not answer: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read the answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the call to Agent %q got %s: %.200s", called, resp.Status, raw)
	}
	return string(raw), nil
}
