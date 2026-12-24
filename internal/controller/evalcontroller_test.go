// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	assaydv1alpha1 "github.com/Quinyte/assayd/api/v1alpha1"
	"github.com/Quinyte/assayd/internal/evalclient"
	"github.com/Quinyte/assayd/internal/evalsuite"
	"github.com/Quinyte/assayd/internal/revision"
)

// candidateStub answers in the candidate's place: its card at the card path,
// and each SendMessage with "echo: <message>", completed. It counts the
// messages it was sent, by text.
type candidateStub struct {
	mu       sync.Mutex
	card     string
	hits     map[string]int
	sends    int
	cardGets int
	// refuse fails the card fetch at the connection.
	refuse bool
	// hang holds the card fetch, before its headers, until its request's
	// context ends, or for hangFor, after which the card is served: a fetch
	// with no bound of its own then starts a run rather than hanging the
	// test. stallBody holds it the same way after the headers, at the first
	// read of the body.
	hang, stallBody bool
	hangFor         time.Duration
	// cardBody, when set, is the card's body in place of card.
	cardBody io.Reader
	// deadline is the last card fetch's request deadline, and hasDeadline
	// whether it had one.
	deadline    time.Time
	hasDeadline bool
}

func newCandidateStub(card string) *candidateStub {
	return &candidateStub{card: card, hits: map[string]int{}}
}

func (s *candidateStub) Do(req *http.Request) (*http.Response, error) {
	answer := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)),
			Header: http.Header{}, Request: req}, nil
	}
	if req.Method == http.MethodGet {
		s.mu.Lock()
		s.cardGets++
		s.deadline, s.hasDeadline = req.Context().Deadline()
		refuse, hang, stall, hangFor, card, cardBody := s.refuse, s.hang, s.stallBody, s.hangFor, s.card, s.cardBody
		s.mu.Unlock()
		if refuse {
			return nil, errors.New("connection refused")
		}
		if hang {
			select {
			case <-req.Context().Done():
				return nil, req.Context().Err()
			case <-time.After(hangFor):
			}
		}
		if cardBody == nil {
			cardBody = strings.NewReader(card)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Request: req,
			Body: io.NopCloser(&contextBody{ctx: req.Context(), r: cardBody, stall: stall, stallFor: hangFor})}, nil
	}
	var m struct {
		Message struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"message"`
	}
	b, _ := io.ReadAll(req.Body)
	if err := json.Unmarshal(b, &m); err != nil || len(m.Message.Parts) != 1 {
		return answer(http.StatusBadRequest, "")
	}
	text := m.Message.Parts[0].Text
	s.mu.Lock()
	s.hits[text]++
	s.sends++
	s.mu.Unlock()
	out, _ := json.Marshal(map[string]any{"task": map[string]any{"id": "t",
		"status":    map[string]any{"state": "TASK_STATE_COMPLETED"},
		"artifacts": []any{map[string]any{"artifactId": "a", "parts": []any{map[string]any{"text": "echo: " + text}}}}}})
	return answer(http.StatusOK, string(out))
}

// contextBody is a card body read as net/http's transport reads one: tied to
// the request's context, so a read after that context ends fails with its
// error. stall holds the first read until the context ends or stallFor
// passes.
type contextBody struct {
	ctx      context.Context
	r        io.Reader
	stall    bool
	stallFor time.Duration
}

func (b *contextBody) Read(p []byte) (int, error) {
	if b.stall {
		b.stall = false
		select {
		case <-b.ctx.Done():
		case <-time.After(b.stallFor):
		}
	}
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.r.Read(p)
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

func (s *candidateStub) count(text string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[text]
}

func (s *candidateStub) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sends
}

const evalCard = `{"name":"gated","supportedInterfaces":[{"url":"http://agent.example/a2a/",` +
	`"protocolBinding":"HTTP+JSON","protocolVersion":"1.0"}]}`

// jsonrpcEvalCard is evalCard for a candidate that speaks only A2A's JSON-RPC
// binding.
const jsonrpcEvalCard = `{"name":"gated","supportedInterfaces":[{"url":"http://agent.example/rpc",` +
	`"protocolBinding":"JSONRPC","protocolVersion":"1.0"}]}`

func digestOfCard(card string) string {
	sum := sha256.Sum256([]byte(card))
	return hex.EncodeToString(sum[:])
}

// evalFixture is a gated Agent whose candidate is available, carded, and
// observed at its generation, beside its suite, in a fake API server. The
// candidate's digest is the one its spec mints, so the hold of a candidate the
// spec does not mint (design 16 A28.1) does not hold it.
type evalFixture struct {
	r      *EvalReconciler
	c      client.Client
	stub   *candidateStub
	key    types.NamespacedName
	suite  *assaydv1alpha1.EvalSuite
	sd     string
	digest string
}

// evalFixtureSpec is the fixture Agent's spec, on port.
func evalFixtureSpec(port int32) assaydv1alpha1.AgentSpec {
	return assaydv1alpha1.AgentSpec{Runtime: &assaydv1alpha1.AgentRuntime{Port: port},
		Gates: []assaydv1alpha1.GateRef{{EvalSuiteRef: "smoke"}}}
}

func newEvalFixture(t *testing.T, funcs *interceptor.Funcs, cases ...assaydv1alpha1.EvalCase) *evalFixture {
	t.Helper()
	return newEvalFixtureOnPort(t, 8080, funcs, cases...)
}

// newEvalFixtureOnPort is newEvalFixture with spec.runtime.port set to port,
// recording the digest that spec mints.
func newEvalFixtureOnPort(t *testing.T, port int32, funcs *interceptor.Funcs,
	cases ...assaydv1alpha1.EvalCase) *evalFixture {
	t.Helper()
	const ns, name, rev = "team", "gated", "cand000001"
	spec := evalFixtureSpec(port)
	digest := revision.MustDigest(spec)
	suite := &assaydv1alpha1.EvalSuite{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "smoke"},
		Spec: assaydv1alpha1.EvalSuiteSpec{Dataset: assaydv1alpha1.EvalDataset{Cases: cases},
			CaseTimeoutSeconds: 10}}
	sd, err := evalsuite.Digest(suite.Spec)
	if err != nil {
		t.Fatal(err)
	}
	agent := &assaydv1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: "agent-uid", Generation: 2},
		Spec:       spec,
		Status: assaydv1alpha1.AgentStatus{ObservedGeneration: 2, ActiveRevision: "active0001",
			ActiveRevisionDigest: "sha256:active", CandidateRevision: rev, CandidateRevisionDigest: digest,
			Cards: []assaydv1alpha1.CardStatus{{Revision: rev, RevisionDigest: digest, Digest: digestOfCard(evalCard)}}},
	}
	runNS := RunNamespaceName(ns)
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: runNS, Name: WorkloadName(name, rev),
		Annotations: map[string]string{RevisionDigestAnnotation: digest},
		Labels:      map[string]string{LabelAgentUID: "agent-uid"}},
		Status: appsv1.DeploymentStatus{AvailableReplicas: 1}}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: runNS, Name: WorkloadName(name, rev)},
		Spec: corev1.ServiceSpec{ClusterIP: "10.43.0.9"}}
	b := fake.NewClientBuilder().WithScheme(testScheme()).WithObjects(agent, deploy, svc, suite).
		WithStatusSubresource(&assaydv1alpha1.Agent{})
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	c := b.Build()
	r, err := NewEvalReconciler(c, c, func() bool { return true }, GatewayConfig{})
	if err != nil {
		t.Fatal(err)
	}
	stub := newCandidateStub(evalCard)
	r.A2A.HTTP = stub
	return &evalFixture{r: r, c: c, stub: stub, key: types.NamespacedName{Namespace: ns, Name: name},
		suite: suite, sd: sd, digest: digest}
}

func (f *evalFixture) pass(t *testing.T) (ctrl.Result, error) {
	t.Helper()
	return f.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: f.key})
}

func (f *evalFixture) agent(t *testing.T) *assaydv1alpha1.Agent {
	t.Helper()
	var a assaydv1alpha1.Agent
	if err := f.c.Get(context.Background(), f.key, &a); err != nil {
		t.Fatal(err)
	}
	return &a
}

func echoCase(id, msg string) assaydv1alpha1.EvalCase {
	return assaydv1alpha1.EvalCase{ID: id, Message: msg, Expect: assaydv1alpha1.EvalExpect{Contains: "echo: " + msg}}
}

// The run, end to end against the fake API server: a run start, one case per
// pass in id order, and the verdict in the last case's record.
func TestTheEvalControllerRunsTheSuiteToAVerdict(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("b-second", "two"), echoCase("a-first", "one"))
	res, err := f.pass(t)
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter != evalSendBackstop || res.Requeue { //nolint:staticcheck // Requeue is what must not be set
		t.Errorf("a pass that sent a case returned %+v, want RequeueAfter %v", res, evalSendBackstop)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Verdict != assaydv1alpha1.EvalVerdictRunning || e.EndpointPath != "/a2a/message:send" ||
		e.SuiteDigest != f.sd || e.CardDigest != digestOfCard(evalCard) {
		t.Fatalf("after the first pass status.eval is %+v", e)
	}
	if f.stub.count("one") != 1 || f.stub.count("two") != 0 {
		t.Fatalf("the first pass sent %v; want the first case by id, a-first, alone", f.stub.hits)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	e = f.agent(t).Status.Eval
	if e.Verdict != assaydv1alpha1.EvalVerdictPassed || e.Score != "2/2" || e.At == nil {
		t.Fatalf("after the last case status.eval is %+v", e)
	}
	if len(e.Cases) != 2 || e.Cases[0].ID != "a-first" || e.Cases[1].ID != "b-second" ||
		e.Cases[0].Outcome != assaydv1alpha1.EvalCasePassed {
		t.Errorf("cases[] is %+v; want both, sorted by id, Passed", e.Cases)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if f.stub.total() != 2 {
		t.Errorf("a pass after the verdict sent a case: %v", f.stub.hits)
	}
}

// T40: the requeue field. At its zero value each branch resolves to the
// constant §1.1 gives it; set, it replaces all of them.
func TestTheRequeueFieldResolvesEachBranch(t *testing.T) {
	r := &EvalReconciler{}
	for w, want := range map[evalWait]time.Duration{
		waitTransaction: AuthProbeInterval,
		waitFetchFailed: CardRetryInterval,
		waitPaused:      CardDriftInterval,
		waitRefused:     CardDriftInterval,
		waitHeld:        CardDriftInterval,
		waitReadBack:    CardDriftInterval,
		waitSent:        5 * time.Second,
	} {
		if got := r.requeueFor(w); got != want {
			t.Errorf("branch %d resolves to %v at the zero value, want %v", w, got, want)
		}
	}
	r.RequeueAfter = 2 * time.Second
	for _, w := range []evalWait{waitTransaction, waitFetchFailed, waitPaused, waitRefused, waitHeld,
		waitReadBack, waitSent} {
		if got := r.requeueFor(w); got != 2*time.Second {
			t.Errorf("branch %d ignores the field: %v", w, got)
		}
	}
}

// T40 through Reconcile: the branch a pass takes is the interval it returns.
func TestEachWaitingPassReturnsItsInterval(t *testing.T) {
	deadline := metav1.NewTime(time.Now().Add(time.Minute))
	for name, tc := range map[string]struct {
		edit func(*assaydv1alpha1.Agent, *evalFixture)
		card string
		want time.Duration
	}{
		"a recorded Create": {edit: func(a *assaydv1alpha1.Agent, _ *evalFixture) {
			a.Status.Auth = &assaydv1alpha1.AuthStatus{Transaction: &assaydv1alpha1.AuthTransaction{
				Kind: TxCreate, Stage: StagePreparingRoute, Deadline: &deadline}}
		}, want: AuthProbeInterval},
		"a failed run-start fetch": {edit: func(_ *assaydv1alpha1.Agent, f *evalFixture) {
			f.stub.refuse = true
		}, want: CardRetryInterval},
		// The recorded digest is this body's, so only a validity check made
		// before the digest compare tells it from a card that decodes badly.
		"a body that does not parse": {card: "not json", want: CardRetryInterval},
		"a refusal that read a card": {card: strings.Replace(evalCard, "HTTP+JSON", "GRPC", 1),
			want: CardDriftInterval},
		// A card that does not match the one status.cards[] records is a
		// refusal that read a card too, not a failed fetch.
		"a card whose digest is not the recorded one": {edit: func(a *assaydv1alpha1.Agent, _ *evalFixture) {
			a.Status.Cards[0].Digest = digestOfCard("another card")
		}, want: CardDriftInterval},
		"a final verdict": {edit: func(a *assaydv1alpha1.Agent, f *evalFixture) {
			a.Status.Eval = &assaydv1alpha1.EvalStatus{RevisionDigest: a.Status.CandidateRevisionDigest,
				SuiteDigest: f.sd, Verdict: assaydv1alpha1.EvalVerdictFailed}
		}, want: CardDriftInterval},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEvalFixture(t, nil, echoCase("a", "one"))
			if tc.card != "" {
				f.stub.card = tc.card
				// The recorded digest is the served card's, so a refusal is the
				// card's content, not a mismatch.
				a := f.agent(t)
				a.Status.Cards[0].Digest = digestOfCard(tc.card)
				if err := f.c.Status().Update(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			if tc.edit != nil {
				a := f.agent(t)
				tc.edit(a, f)
				if err := f.c.Status().Update(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			res, err := f.pass(t)
			if err != nil {
				t.Fatal(err)
			}
			if res.RequeueAfter != tc.want {
				t.Errorf("RequeueAfter %v, want %v", res.RequeueAfter, tc.want)
			}
			if f.stub.total() != 0 {
				t.Errorf("a waiting pass sent a case")
			}
		})
	}
	t.Run("a paused candidate", func(t *testing.T) {
		f := newEvalFixture(t, nil, echoCase("a", "one"))
		var d appsv1.Deployment
		key := types.NamespacedName{Namespace: RunNamespaceName("team"), Name: WorkloadName("gated", "cand000001")}
		if err := f.c.Get(context.Background(), key, &d); err != nil {
			t.Fatal(err)
		}
		d.Status.AvailableReplicas = 0
		if err := f.c.Status().Update(context.Background(), &d); err != nil {
			t.Fatal(err)
		}
		res, err := f.pass(t)
		if err != nil || res.RequeueAfter != CardDriftInterval || f.stub.total() != 0 {
			t.Errorf("a paused candidate: %+v %v, %d sends; want CardDriftInterval and none", res, err, f.stub.total())
		}
	})
}

// The constructor refuses a nil uncached reader, and the receiver it builds
// per pass for clause 5 carries that reader, not the cached client.
func TestTheEvalControllerRequiresAnUncachedReader(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme()).Build()
	if _, err := NewEvalReconciler(c, nil, func() bool { return true }, GatewayConfig{}); err == nil {
		t.Fatal("an eval controller was built with no uncached reader")
	}
	uncached := fake.NewClientBuilder().WithScheme(testScheme()).Build()
	r, err := NewEvalReconciler(c, uncached, func() bool { return true }, GatewayConfig{Name: "assayd"})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.policyReads().reader(); got != uncached {
		t.Errorf("policyReads reads through %v, not the uncached reader", got)
	}
	if r.policyReads().Gateway.Name != "assayd" {
		t.Error("policyReads does not carry the Gateway")
	}
	if r.A2A == nil || r.A2A.HTTP == nil {
		t.Error("the constructor built no eval client")
	}
}

// A Service with no usable ClusterIP is the operator's fault: the pass
// fetches no card and claims, sends and records nothing, and it returns the
// error (design 16 A24.20). It writes the fourth blocked reason, with
// blockedFor for the pair, which creates status.eval (A24.4).
func TestAnUnusableAddressClaimsNothing(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	breakCandidateService(t, f, "headless")
	if _, err := f.pass(t); err == nil {
		t.Error("a headless candidate Service gave no error")
	}
	if f.stub.total() != 0 || f.stub.cardGets != 0 {
		t.Errorf("an unusable address fetched the card %d times and sent %d", f.stub.cardGets, f.stub.total())
	}
	e := f.agent(t).Status.Eval
	if e == nil {
		t.Fatal("an unusable address wrote no status.eval; it writes the fourth blocked reason")
	}
	if len(e.Cases) != 0 || e.Verdict != "" || e.EndpointPath != "" || len(e.Failed) != 0 {
		t.Errorf("an unusable address recorded a case, a verdict or a run: %+v", e)
	}
	if e.Blocked == nil || e.Blocked.Reason != ReasonEvalCandidateUnaddressable {
		t.Errorf("blocked is %+v, want %s", e.Blocked, ReasonEvalCandidateUnaddressable)
	}
	if e.BlockedFor == nil || e.BlockedFor.RevisionDigest != f.digest || e.BlockedFor.SuiteDigest != f.sd {
		t.Errorf("blockedFor %+v does not name the pair", e.BlockedFor)
	}
}

// candidateServiceKey is newEvalFixture's candidate Service.
var candidateServiceKey = types.NamespacedName{Namespace: RunNamespaceName("team"),
	Name: WorkloadName("gated", "cand000001")}

// breakCandidateService makes the candidate's address underivable: "missing"
// deletes its Service, "headless" stores it with ClusterIP None, "zoned"
// stores it with a zoned IPv6 ClusterIP whose escaped zone no request can
// carry. The fake client validates none of these writes. A real API server
// refuses the in-place ClusterIP changes, so there the Service would have to
// be re-created to reach those states. A port no address can carry is a
// fixture built on it (newEvalFixtureOnPort): a real API server accepts it,
// since spec.runtime.port declares no bounds, and an edit to it bumps the
// generation, which the generation predicate holds first.
func breakCandidateService(t *testing.T, f *evalFixture, how string) {
	t.Helper()
	ctx := context.Background()
	var svc corev1.Service
	if err := f.c.Get(ctx, candidateServiceKey, &svc); err != nil {
		t.Fatal(err)
	}
	switch how {
	case "missing":
		if err := f.c.Delete(ctx, &svc); err != nil {
			t.Fatal(err)
		}
	case "headless", "zoned":
		svc.Spec.ClusterIP = corev1.ClusterIPNone
		if how == "zoned" {
			svc.Spec.ClusterIP = "fe80::1%a/b"
		}
		if err := f.c.Update(ctx, &svc); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("breakCandidateService: unknown %q", how)
	}
}

// Design 16 A24.4, A24.5 and A24.7: a pass that would start a run, or claim
// a case, and cannot derive the candidate's address writes
// EvalCandidateUnaddressable to blocked, with blockedFor for the pair, for a
// Service that is missing, headless or cannot be read, and for a port no
// address carries; its message names the fault by its class or the part
// refused, never by an error's text; and the gate branch reads it rather
// than EvalRunning. Every such pass still returns the error (A24.20).
//
// Mutations: skip the write (blocked stays empty or as the run start left
// it); write nothing on a read error that is not NotFound (the failing-read
// rows); drop the case from decideGate's switch (EvalRunning).
func TestAnUnaddressableCandidateIsNamed(t *testing.T) {
	for _, phase := range []string{"run start", "mid-run"} {
		for how, fault := range map[string]string{
			"missing":  `the candidate's Service ` + candidateServiceKey.String() + ` was not found`,
			"headless": `the candidate's Service ` + candidateServiceKey.String() + `: its ClusterIP "None" is not an IP address`,
			"unreadable": `the candidate's Service ` + candidateServiceKey.String() +
				` could not be read (a server error)`,
			"port": `the candidate's Service ` + candidateServiceKey.String() +
				`: spec.runtime.port 70000 is not from 1 to 65535`,
			// The request part: the path named is the card path at run
			// start and the recorded endpoint mid-run.
			"zoned": `the candidate's Service ` + candidateServiceKey.String() +
				`: no request can be built for the path `,
		} {
			if how == "zoned" {
				if phase == "run start" {
					fault += `"/.well-known/agent-card.json"`
				} else {
					fault += `"/a2a/message:send"`
				}
			}
			t.Run(phase+", "+how, func(t *testing.T) {
				var failRead bool
				funcs := &interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Service); ok && failRead {
						return apierrors.NewServiceUnavailable("injected: the raw text of a read error")
					}
					return c.Get(ctx, key, obj, opts...)
				}}
				cases := []assaydv1alpha1.EvalCase{echoCase("a", "one"), echoCase("b", "two")}
				var f *evalFixture
				if how == "port" {
					// The spec on port 70000 records the digest it mints, so
					// the pass is not held as a candidate the spec does not
					// mint (design 16 A28.1). Mid-run, the run is one pass
					// of a fixture on port 8080, keyed to the new digest.
					f = newEvalFixtureOnPort(t, 70000, funcs, cases...)
					if phase == "mid-run" {
						src := newEvalFixture(t, nil, cases...)
						if _, err := src.pass(t); err != nil {
							t.Fatal(err)
						}
						e := src.agent(t).Status.Eval.DeepCopy()
						if c := caseRecord(e.Cases, "a"); c == nil || !outcomeRecorded(c.Outcome) {
							t.Fatalf("setup: the first case was not recorded: %+v", e)
						}
						e.RevisionDigest = f.digest
						a := f.agent(t)
						a.Status.Eval = e
						if err := f.c.Status().Update(context.Background(), a); err != nil {
							t.Fatal(err)
						}
					}
				} else {
					f = newEvalFixture(t, funcs, cases...)
					if phase == "mid-run" {
						if _, err := f.pass(t); err != nil {
							t.Fatal(err)
						}
						if c := caseRecord(f.agent(t).Status.Eval.Cases, "a"); c == nil || !outcomeRecorded(c.Outcome) {
							t.Fatalf("setup: the first case was not recorded: %+v", f.agent(t).Status.Eval)
						}
					}
				}
				if how == "unreadable" {
					failRead = true
				} else if how != "port" {
					breakCandidateService(t, f, how)
				}
				cardGets := f.stub.cardGets
				if _, err := f.pass(t); err == nil {
					t.Error("the pass returned no error; an address fault is returned (A24.20)")
				}
				if f.stub.count("two") != 0 || f.stub.cardGets != cardGets {
					t.Errorf("the pass sent %d or fetched %d cards", f.stub.count("two"), f.stub.cardGets-cardGets)
				}
				a := f.agent(t)
				e := a.Status.Eval
				if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalCandidateUnaddressable {
					t.Fatalf("status.eval is %+v; want blocked %s", e, ReasonEvalCandidateUnaddressable)
				}
				if !strings.Contains(e.Blocked.Message, "cannot derive an address to send a case to: "+fault+".") {
					t.Errorf("the message does not name the fault %q: %s", fault, e.Blocked.Message)
				}
				if strings.Contains(e.Blocked.Message, "injected") {
					t.Errorf("the message carries an error's text: %s", e.Blocked.Message)
				}
				if e.BlockedFor == nil || e.BlockedFor.RevisionDigest != f.digest ||
					e.BlockedFor.SuiteDigest != f.sd || e.BlockedFor.LockDeadline != nil {
					t.Errorf("blockedFor %+v does not name the pair and no Lock", e.BlockedFor)
				}
				if c := caseRecord(e.Cases, "b"); c != nil {
					t.Errorf("a case was claimed or recorded: %+v", c)
				}
				d := decideGate(gateInput{desired: a.Status.CandidateRevision,
					desiredDigest: a.Status.CandidateRevisionDigest, suiteName: f.suite.Name, suiteDigest: f.sd,
					suite: f.suite, available: true, now: time.Now(), status: &a.Status, agent: a})
				if d.reason != ReasonEvalCandidateUnaddressable || d.readyReason != reasonAwaitingGates ||
					!strings.Contains(d.message, fault) {
					t.Errorf("the gate branch reads %s/%s: %s", d.reason, d.readyReason, d.message)
				}
			})
		}
	}
}

// The same, mid-run: the address is checked before every claim, not only at
// run start. A Service that loses its ClusterIP after the first case gets no
// claim and no send for the second.
func TestAnAddressThatBreaksMidRunClaimsNothing(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"), echoCase("b", "two"))
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	var svc corev1.Service
	key := types.NamespacedName{Namespace: RunNamespaceName("team"), Name: WorkloadName("gated", "cand000001")}
	if err := f.c.Get(context.Background(), key, &svc); err != nil {
		t.Fatal(err)
	}
	svc.Spec.ClusterIP = "None"
	if err := f.c.Update(context.Background(), &svc); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pass(t); err == nil {
		t.Error("a candidate Service that lost its address gave no error")
	}
	if c := caseRecord(f.agent(t).Status.Eval.Cases, "b"); c != nil || f.stub.count("two") != 0 {
		t.Errorf("a case was claimed (%+v) or sent (%d) to an unusable address", c, f.stub.count("two"))
	}
}

// #105 item 9: the endpoint path the eval would record and send to is
// refused at run start, under EvalBindingUnsupported, when it is too long or
// has no leading "/". A control character is refused before this, by
// evalclient.EndpointPath: an ASCII control byte written raw fails url.Parse,
// and any other control character, raw or escaped, is refused by its allowlist
// (TestAPathIsSentAsWrittenOrRefused).
func TestTheEndpointPathIsBounded(t *testing.T) {
	ok := "/" + strings.Repeat("a", MaxEndpointPathLength-1)
	if err := checkEndpointPath(ok); err != nil {
		t.Errorf("a path of exactly %d characters is refused: %v", MaxEndpointPathLength, err)
	}
	// Counted in characters, as the CRD's MaxLength counts them, not bytes.
	if err := checkEndpointPath("/" + strings.Repeat("é", MaxEndpointPathLength-1)); err != nil {
		t.Errorf("a path of %d two-byte characters is refused: %v", MaxEndpointPathLength, err)
	}
	for name, tc := range map[string]struct{ path, binding string }{
		"too long":                    {ok + "a", evalclient.BindingJSONRPC},
		"too long, HTTP+JSON":         {ok + "/message:send", evalclient.BindingHTTPJSON},
		"no leading slash":            {"rpc", evalclient.BindingJSONRPC},
		"no leading slash, HTTP+JSON": {"a2a/message:send", evalclient.BindingHTTPJSON},
	} {
		err := checkEndpointPath(tc.path)
		if err == nil {
			t.Errorf("%s: %q is admitted", name, tc.path)
			continue
		}
		// The refusal names the binding of the entry it refused, and not the
		// other one: a reader goes to that entry of the card.
		other := evalclient.BindingHTTPJSON
		if tc.binding == other {
			other = evalclient.BindingJSONRPC
		}
		if m := err.Error(); !strings.Contains(m, tc.binding+" 1.0 interface") || strings.Contains(m, other) {
			t.Errorf("%s: the refusal does not name the %s interface alone: %s", name, tc.binding, m)
		}
	}
}

// The run-start refusals through Reconcile: a tenanted interface (#108), a
// relative card URL whose path has no leading "/" (#105 item 9), a path that
// is too long, not UTF-8, or holds an escaped slash, and a wrongly typed
// interface field (#115 item 1) each write, and so does a JSON-RPC interface
// refused for its path (design 33 §2),
// EvalBindingUnsupported to blocked, start no run, and requeue at
// CardDriftInterval, as a run-start refusal that read a card does (§1.1,
// "What wakes the eval controller while it waits").
//
// Mutation (#115 item 1): requeue the wrongly typed interface field's refusal
// at CardRetryInterval, as a failed fetch.
func TestARunStartRefusalIsWrittenToBlocked(t *testing.T) {
	for name, card := range map[string]string{
		"a tenanted interface": strings.Replace(evalCard, `"protocolVersion":"1.0"`,
			`"protocolVersion":"1.0","tenant":"t1"`, 1),
		"a relative url": strings.Replace(evalCard, "http://agent.example/a2a/", "a2a", 1),
		"a long path": strings.Replace(evalCard, "http://agent.example/a2a/",
			"http://agent.example/"+strings.Repeat("p", MaxEndpointPathLength), 1),
		// %FF decodes to a byte that is not UTF-8, which status, being JSON,
		// would store as U+FFFD: a path the card never declared.
		"a path that is not UTF-8": strings.Replace(evalCard, "http://agent.example/a2a/",
			"http://agent.example/%FF/", 1),
		// A tenant that is a number: the card fetch's own type does not read
		// it, so the card is recorded, and it is a property of the card, not
		// a fetch to retry.
		"a wrongly typed interface field": strings.Replace(evalCard, `"protocolVersion":"1.0"`,
			`"protocolVersion":"1.0","tenant":5`, 1),
		// An escaped slash: Path decodes it, so the case would go to /a/b/,
		// a path the card never declared.
		"an escaped slash": strings.Replace(evalCard, "http://agent.example/a2a/",
			"http://agent.example/a%2Fb/", 1),
		"no binding the client speaks": strings.Replace(evalCard, "HTTP+JSON", "GRPC", 1),
		// Admitted by evalclient.EndpointPath, and refused by the controller's
		// own bound: a JSON-RPC path is held to it as an HTTP+JSON one is.
		"a long JSON-RPC path": strings.Replace(jsonrpcEvalCard, "/rpc",
			"/"+strings.Repeat("p", MaxEndpointPathLength), 1),
		// The recorded path is what tells the binding, so this one would be
		// read back as HTTP+JSON (design 33 §2).
		"a JSON-RPC path that reads as HTTP+JSON": strings.Replace(jsonrpcEvalCard, "/rpc",
			"/message:send", 1),
	} {
		t.Run(name, func(t *testing.T) {
			f := newEvalFixture(t, nil, echoCase("a", "one"))
			f.stub.card = card
			a := f.agent(t)
			a.Status.Cards[0].Digest = digestOfCard(card)
			if err := f.c.Status().Update(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			res, err := f.pass(t)
			if err != nil {
				t.Fatal(err)
			}
			e := f.agent(t).Status.Eval
			if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalBindingUnsupported {
				t.Fatalf("status.eval is %+v; want blocked EvalBindingUnsupported", e)
			}
			if res.RequeueAfter != CardDriftInterval {
				t.Errorf("a refusal that read a card requeued at %v, want CardDriftInterval", res.RequeueAfter)
			}
			if e.Verdict != "" || e.EndpointPath != "" || f.stub.total() != 0 {
				t.Errorf("a refused card started a run: %+v, %d sends", e, f.stub.total())
			}
			if e.BlockedFor == nil || e.BlockedFor.RevisionDigest != f.digest || e.BlockedFor.SuiteDigest != f.sd {
				t.Errorf("blockedFor %+v does not name the pair blocked was computed for", e.BlockedFor)
			}
		})
	}
}

// T32: a stale reader. The Agent reader returns a status from before case
// k's outcome was recorded; the claim made from it carries the old
// resourceVersion and is refused, so the candidate is sent case k once.
func TestAStaleReadNeverResendsARecordedCase(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"), echoCase("b", "two"))
	stale := f.agent(t) // before any run
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if f.stub.count("one") != 1 {
		t.Fatal("setup: case a was not sent")
	}
	// The run start and a's record: a's outcome is recorded now. A read that
	// returns the status from after the run start and before a's record:
	after := f.agent(t)
	afterStart := after.DeepCopy()
	afterStart.Status.Eval.Cases = nil
	afterStart.Status.Eval.Verdict = assaydv1alpha1.EvalVerdictRunning
	afterStart.ResourceVersion = stale.ResourceVersion
	f.r.uncached = &staleOnce{Client: f.c, agent: afterStart}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if n := f.stub.count("one"); n != 1 {
		t.Fatalf("case a, already recorded, was sent %d times after a stale read", n)
	}
	// The next pass reads live and goes on to b.
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if f.stub.count("two") != 1 || f.stub.count("one") != 1 {
		t.Errorf("after the stale pass the run sent %v", f.stub.hits)
	}
}

// staleOnce returns one stored Agent on its first Agent read, and reads
// through after that.
type staleOnce struct {
	client.Client
	agent *assaydv1alpha1.Agent
}

func (s *staleOnce) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if a, ok := obj.(*assaydv1alpha1.Agent); ok && s.agent != nil {
		s.agent.DeepCopyInto(a)
		s.agent = nil
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

// T37: an ambiguous claim. The claim patch is committed and its response is
// a 5xx: that pass sends nothing, and the next records Interrupted, never
// sending the case at all.
func TestAnAmbiguousClaimSendsNothing(t *testing.T) {
	// The first patch that writes a claim commits, and its response is lost.
	lost := false
	funcs := &interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string,
		obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		err := c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		if err != nil || lost {
			return err
		}
		if a, ok := obj.(*assaydv1alpha1.Agent); ok && a.Status.Eval != nil && len(a.Status.Eval.Cases) == 1 &&
			a.Status.Eval.Cases[0].Outcome == assaydv1alpha1.EvalCaseSending {
			lost = true
			return apierrors.NewInternalError(errors.New("the response was lost"))
		}
		return nil
	}}
	f := newEvalFixture(t, funcs, echoCase("a", "one"), echoCase("b", "two"))
	if _, err := f.pass(t); err == nil {
		t.Fatal("a claim whose response was lost gave no error")
	}
	if f.stub.total() != 0 {
		t.Fatalf("a claim whose response was lost was followed by a send: %v", f.stub.hits)
	}
	c := caseRecord(f.agent(t).Status.Eval.Cases, "a")
	if c == nil || c.Outcome != assaydv1alpha1.EvalCaseSending {
		t.Fatalf("setup: the claim was not committed: %+v", c)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	c = caseRecord(f.agent(t).Status.Eval.Cases, "a")
	if c == nil || c.Outcome != assaydv1alpha1.EvalCaseFailed || c.Reason != string(evalclient.ReasonInterrupted) {
		t.Fatalf("the next pass recorded %+v, want Failed/Interrupted", c)
	}
	for i := 0; i < 3; i++ {
		if _, err := f.pass(t); err != nil {
			t.Fatal(err)
		}
	}
	if f.stub.count("one") != 0 || f.stub.count("two") != 1 {
		t.Errorf("after the Interrupted record the run sent %v; want b once and a never", f.stub.hits)
	}
	if e := f.agent(t).Status.Eval; e.Verdict != assaydv1alpha1.EvalVerdictFailed || e.Score != "1/2" {
		t.Errorf("the verdict is %s %s; an Interrupted case counts against the threshold", e.Verdict, e.Score)
	}
}

// failed[] holds at most ten pairs, and evicts the oldest.
func TestFailedPairsEvictTheOldest(t *testing.T) {
	var failed []assaydv1alpha1.EvalPair
	for i := 0; i < 11; i++ {
		failed = appendFailed(failed, assaydv1alpha1.EvalPair{RevisionDigest: string(rune('a' + i)), SuiteDigest: "s"})
	}
	if len(failed) != 10 || failed[0].RevisionDigest != "b" || failed[9].RevisionDigest != "k" {
		t.Errorf("failed[] is %+v; want the ten newest, b to k", failed)
	}
}

// EvalRunning names the pair and N and never k, so an eval patch that only
// records a case leaves the Agent reconciler's status write a no-op (A5).
// EvalPaused names k of N.
func TestRunningNamesNAndPausedNamesKOfN(t *testing.T) {
	in := gateInput{desired: gRev, desiredDigest: gDigest, suiteDigest: gSuite, suite: twoCaseSuite(),
		available: true, now: time.Now(), status: &assaydv1alpha1.AgentStatus{Eval: &assaydv1alpha1.EvalStatus{
			RevisionDigest: gDigest, SuiteDigest: gSuite, Verdict: assaydv1alpha1.EvalVerdictRunning}}}
	withCard(in.status)
	before := decideGate(in)
	in.status.Eval.Cases = []assaydv1alpha1.EvalCaseRecord{{ID: "arithmetic", Outcome: assaydv1alpha1.EvalCasePassed}}
	after := decideGate(in)
	if before.reason != ReasonEvalRunning || after != before {
		t.Errorf("EvalRunning changed as a case recorded:\n%+v\n%+v", before, after)
	}
	if !strings.Contains(before.message, "2 cases") || !strings.Contains(before.message, gDigest) ||
		!strings.Contains(before.message, "status.eval.cases[]") {
		t.Errorf("EvalRunning does not name the pair, N and where progress is: %s", before.message)
	}
	// It claims nothing about sending: between a candidate's Service going
	// and the next eval pass, which writes EvalCandidateUnaddressable, this
	// row can be shown while nothing can be sent (design 16 A24.6).
	for _, claim := range []string{"is sent", "evaluating", "sending"} {
		if strings.Contains(before.message, claim) {
			t.Errorf("EvalRunning asserts progress (%q): %s", claim, before.message)
		}
	}
	in.available = false
	d := decideGate(in)
	if d.reason != ReasonEvalPaused || !strings.Contains(d.message, "1 of its 2 cases have an outcome") {
		t.Errorf("a paused run: %s %s", d.reason, d.message)
	}
	// A claim in flight is not an outcome.
	in.status.Eval.Cases = append(in.status.Eval.Cases,
		assaydv1alpha1.EvalCaseRecord{ID: "greeting", Outcome: assaydv1alpha1.EvalCaseSending})
	if d := decideGate(in); !strings.Contains(d.message, "1 of its 2 cases") {
		t.Errorf("a Sending entry counted as an outcome: %s", d.message)
	}
	in.status.Eval = nil
	if d := decideGate(in); d.reason != ReasonEvalPaused || !strings.Contains(d.message, "no run has started") {
		t.Errorf("an unavailable candidate with no run: %s %s", d.reason, d.message)
	}
}

// The verdict is the suite's threshold rule (step 7): 1 of 2 passes "0.5"
// and fails with no metric, whose threshold is 1.
func TestTheVerdictIsTheSuitesThresholdRule(t *testing.T) {
	for _, tc := range []struct {
		metrics []assaydv1alpha1.EvalMetric
		want    assaydv1alpha1.EvalVerdict
	}{
		{[]assaydv1alpha1.EvalMetric{{Name: "task_completion", Threshold: "0.5"}}, assaydv1alpha1.EvalVerdictPassed},
		{[]assaydv1alpha1.EvalMetric{{Name: "task_completion", Threshold: "0.501"}}, assaydv1alpha1.EvalVerdictFailed},
		{nil, assaydv1alpha1.EvalVerdictFailed},
	} {
		suite := &assaydv1alpha1.EvalSuite{Spec: assaydv1alpha1.EvalSuiteSpec{Metrics: tc.metrics,
			Dataset: assaydv1alpha1.EvalDataset{Cases: []assaydv1alpha1.EvalCase{{ID: "a"}, {ID: "b"}}}}}
		th, err := evalsuite.Threshold(suite.Spec)
		if err != nil {
			t.Fatal(err)
		}
		run := &evalRun{suite: suite, threshold: th, revisionDigest: "r", suiteDigest: "s"}
		e := run.withOutcome(&assaydv1alpha1.EvalStatus{}, "a", "n1", assaydv1alpha1.EvalCasePassed, "")
		if e.Verdict != "" {
			t.Fatalf("a verdict was written with one of two cases recorded: %+v", e)
		}
		e = run.withOutcome(e, "b", "n2", assaydv1alpha1.EvalCaseFailed, "Mismatch")
		if e.Verdict != tc.want || e.Score != "1/2" || e.At == nil {
			t.Errorf("threshold %v: verdict %s score %s, want %s 1/2", tc.metrics, e.Verdict, e.Score, tc.want)
		}
		if (tc.want == assaydv1alpha1.EvalVerdictFailed) != (len(e.Failed) == 1) {
			t.Errorf("threshold %v: failed[] is %+v", tc.metrics, e.Failed)
		}
	}
}

// cases[] is kept sorted by id, whatever order its entries are written in
// (A12).
func TestCasesStaySortedByID(t *testing.T) {
	cases := withCase(nil, assaydv1alpha1.EvalCaseRecord{ID: "b"})
	cases = withCase(cases, assaydv1alpha1.EvalCaseRecord{ID: "a"})
	if len(cases) != 2 || cases[0].ID != "a" {
		t.Fatalf("a claim of a, after b, left cases[] as %+v", cases)
	}
	cases = withCase(cases, assaydv1alpha1.EvalCaseRecord{ID: "b", Outcome: assaydv1alpha1.EvalCasePassed})
	if len(cases) != 2 || cases[0].ID != "a" || cases[1].ID != "b" || cases[1].Outcome != assaydv1alpha1.EvalCasePassed {
		t.Errorf("cases[] is %+v; want a then b, b replaced in place", cases)
	}
}

// A card body that does not parse is a run-start fetch that did not succeed,
// "where no digest was compared" (§1.1 step 2): EvalAwaitingCard naming the
// failure and no digest, retried at CardRetryInterval. A card that parses,
// matches and decodes badly is the card's own fault instead
// (EvalBindingUnsupported, in TestARunStartRefusalIsWrittenToBlocked). The
// two are told apart whatever the recorded digest says.
func TestABodyThatIsNotJSONIsAFailedFetch(t *testing.T) {
	for name, recorded := range map[string]bool{"recorded digest is this body's": true,
		"recorded digest is another card's": false} {
		t.Run(name, func(t *testing.T) {
			f := newEvalFixture(t, nil, echoCase("a", "one"))
			f.stub.card = "not json"
			if recorded {
				a := f.agent(t)
				a.Status.Cards[0].Digest = digestOfCard("not json")
				if err := f.c.Status().Update(context.Background(), a); err != nil {
					t.Fatal(err)
				}
			}
			res, err := f.pass(t)
			if err != nil {
				t.Fatal(err)
			}
			e := f.agent(t).Status.Eval
			if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
				!strings.Contains(e.Blocked.Message, "did not succeed") ||
				strings.Contains(e.Blocked.Message, "has digest") || res.RequeueAfter != CardRetryInterval {
				t.Errorf("a body that is not JSON: blocked %+v, requeue %v; want EvalAwaitingCard, a "+
					"failed fetch naming no digest, retried at CardRetryInterval", e, res.RequeueAfter)
			}
		})
	}
}

// T31's other half: a record whose first patch meets a Conflict, while the
// claim still stands and its outcome is still Sending, is re-read and
// re-applied, and the outcome the candidate gave is recorded, not left for
// the next pass to record Interrupted.
func TestARecordThatConflictsIsReapplied(t *testing.T) {
	conflicted := false
	funcs := &interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string,
		obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		raw, _ := patch.Data(obj)
		if !conflicted && strings.Contains(string(raw), `"Passed"`) && strings.Contains(string(raw), `"cases"`) {
			conflicted = true
			// A real write by another writer first, so the re-read finds a
			// newer object with the claim still standing.
			var live assaydv1alpha1.Agent
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &live); err != nil {
				return err
			}
			live.Status.Phase = assaydv1alpha1.PhaseHeld
			if err := c.Status().Update(ctx, &live); err != nil {
				return err
			}
			return apierrors.NewConflict(evalAgentGR, obj.GetName(), errors.New("injected"))
		}
		return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}}
	f := newEvalFixture(t, funcs, echoCase("a", "one"), echoCase("b", "two"))
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if !conflicted {
		t.Fatal("setup: the record never met the injected Conflict")
	}
	c := caseRecord(f.agent(t).Status.Eval.Cases, "a")
	if c == nil || c.Outcome != assaydv1alpha1.EvalCasePassed {
		t.Fatalf("after a Conflict on its record, case a is %+v; want Passed, re-applied", c)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if c := caseRecord(f.agent(t).Status.Eval.Cases, "a"); c.Reason == string(evalclient.ReasonInterrupted) {
		t.Errorf("case a was recorded Interrupted: %+v", c)
	}
	if f.stub.count("one") != 1 {
		t.Errorf("case a was sent %d times", f.stub.count("one"))
	}
}

var evalAgentGR = schema.GroupResource{Group: "assayd.dev", Resource: "agents"}

// staleAgents answers every Agent read with a snapshot, and every other
// read through the client: a cache that lags the API server.
type staleAgents struct {
	client.Client
	snapshot *assaydv1alpha1.Agent
}

func (s staleAgents) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if a, ok := obj.(*assaydv1alpha1.Agent); ok {
		s.snapshot.DeepCopyInto(a)
		return nil
	}
	return s.Client.Get(ctx, key, obj, opts...)
}

// The Agent is read through the uncached reader before every write, never
// through the cached client (design 16 §1.1, "The two controllers"). With a
// cache that lags — here, a snapshot from before the run — a pass still
// reads the live record and goes on to the next case; one that read the
// cache would build its writes on a stale object and lose every pass to the
// optimistic lock.
func TestTheAgentIsReadLiveNotFromTheCache(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"), echoCase("b", "two"))
	before := f.agent(t)
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	f.r.Client = staleAgents{Client: f.c, snapshot: before}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if f.stub.count("two") != 1 || f.stub.count("one") != 1 {
		t.Errorf("with a lagging cache the run sent %v; want b next, read live", f.stub.hits)
	}
}

// The record's claim-stands check reads the nonce: a live record whose entry
// carries another claim — a restart or a second claimant re-claimed the case
// — is not overwritten by this send's outcome, even with the pair the same
// and the outcome still Sending.
func TestARecordIsDroppedWhenAnotherClaimHoldsTheCase(t *testing.T) {
	swapped := false
	funcs := &interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string,
		obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
		raw, _ := patch.Data(obj)
		if !swapped && strings.Contains(string(raw), `"Passed"`) && strings.Contains(string(raw), `"cases"`) {
			swapped = true
			var live assaydv1alpha1.Agent
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &live); err != nil {
				return err
			}
			for i := range live.Status.Eval.Cases {
				if live.Status.Eval.Cases[i].ID == "a" {
					live.Status.Eval.Cases[i].Claim = "another-claimant"
				}
			}
			if err := c.Status().Update(ctx, &live); err != nil {
				return err
			}
			return apierrors.NewConflict(evalAgentGR, obj.GetName(), errors.New("injected"))
		}
		return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
	}}
	f := newEvalFixture(t, funcs, echoCase("a", "one"), echoCase("b", "two"))
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if !swapped {
		t.Fatal("setup: the record never met the re-claimed case")
	}
	c := caseRecord(f.agent(t).Status.Eval.Cases, "a")
	if c == nil || c.Claim != "another-claimant" || c.Outcome != assaydv1alpha1.EvalCaseSending {
		t.Errorf("a record overwrote a case another claim holds: %+v", c)
	}
}

// EvalPaused counts the outcomes of the current pair's run only: a record of
// another pair, Running with outcomes, is no run of this one.
func TestPausedCountsOnlyTheCurrentPairsRun(t *testing.T) {
	in := gateInput{desired: gRev, desiredDigest: gDigest, suiteDigest: gSuite, suite: twoCaseSuite(),
		now: time.Now(), status: &assaydv1alpha1.AgentStatus{Eval: &assaydv1alpha1.EvalStatus{
			RevisionDigest: "sha256:another", SuiteDigest: gSuite, Verdict: assaydv1alpha1.EvalVerdictRunning,
			Cases: []assaydv1alpha1.EvalCaseRecord{{ID: "arithmetic", Outcome: assaydv1alpha1.EvalCasePassed}}}}}
	withCard(in.status)
	d := decideGate(in)
	if d.reason != ReasonEvalPaused || !strings.Contains(d.message, "no run has started") ||
		strings.Contains(d.message, "1 of its 2") {
		t.Errorf("a paused candidate beside another revision's run: %s %s", d.reason, d.message)
	}
	// The same revision against a suite edited while the candidate was paused
	// mid-run: no run of the edited suite has started.
	in.status.Eval.RevisionDigest, in.status.Eval.SuiteDigest = gDigest, "sha256:the-suite-before-its-edit"
	d = decideGate(in)
	if d.reason != ReasonEvalPaused || !strings.Contains(d.message, "no run has started") ||
		strings.Contains(d.message, "1 of its 2") {
		t.Errorf("a paused candidate beside the run of its suite before an edit: %s %s", d.reason, d.message)
	}
}

// A run-start fetch that failed at the connection names that class, not
// "the body is not JSON": the validity check reads a body only when there is
// one.
func TestAFailedFetchNamesItsOwnClass(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	f.stub.refuse = true
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Blocked == nil || !strings.Contains(e.Blocked.Message, "refused or failed") ||
		strings.Contains(e.Blocked.Message, "not JSON") {
		t.Errorf("a refused run-start fetch: blocked %+v; want it to name the refused connection", e)
	}
}

// The run-start card fetch reads at most 1 MiB + 1 byte (§1.1 step 2): a card
// of exactly 1 MiB starts a run, and one a byte longer is a fetch that did not
// succeed, EvalAwaitingCard naming the bound, retried at CardRetryInterval.
// The recorded digest is the whole body's, so a fetch that read past the
// bound would match it and start the run. Of a 4 MiB body, at most 1 MiB + 1
// byte is read, as evalclient's TestTheBodyCap measures for an answer.
//
// Mutations (#115 item 2): delete the length check after the LimitReader;
// read the body with no LimitReader.
func TestTheRunStartCardFetchIsBoundedAtOneMiB(t *testing.T) {
	for name, tc := range map[string]struct {
		size   int
		starts bool
	}{
		"exactly 1 MiB":    {size: evalclient.MaxBodyBytes, starts: true},
		"1 MiB and a byte": {size: evalclient.MaxBodyBytes + 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEvalFixture(t, nil, echoCase("a", "one"), echoCase("b", "two"))
			// Trailing whitespace keeps the card JSON at any size.
			card := evalCard + strings.Repeat(" ", tc.size-len(evalCard))
			f.stub.card = card
			a := f.agent(t)
			a.Status.Cards[0].Digest = digestOfCard(card)
			if err := f.c.Status().Update(context.Background(), a); err != nil {
				t.Fatal(err)
			}
			res, err := f.pass(t)
			if err != nil {
				t.Fatal(err)
			}
			e := f.agent(t).Status.Eval
			if tc.starts {
				if e == nil || e.Verdict != assaydv1alpha1.EvalVerdictRunning || e.Blocked != nil {
					t.Errorf("a card of exactly 1 MiB: status.eval %+v; want a started run", e)
				}
				return
			}
			if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
				!strings.Contains(e.Blocked.Message, "the body is over 1 MiB") {
				t.Fatalf("a card over 1 MiB: status.eval %+v; want EvalAwaitingCard naming the bound", e)
			}
			if e.Verdict != "" || f.stub.total() != 0 || res.RequeueAfter != CardRetryInterval {
				t.Errorf("a card over 1 MiB: verdict %q, %d sends, requeue %v; want no run, no send, "+
					"CardRetryInterval", e.Verdict, f.stub.total(), res.RequeueAfter)
			}
		})
	}
	t.Run("4 MiB, of which at most 1 MiB + 1 byte is read", func(t *testing.T) {
		f := newEvalFixture(t, nil, echoCase("a", "one"))
		body := &countingReader{r: strings.NewReader(evalCard + strings.Repeat(" ", 4*evalclient.MaxBodyBytes))}
		f.stub.cardBody = body
		if _, err := f.pass(t); err != nil {
			t.Fatal(err)
		}
		if body.n > evalclient.MaxBodyBytes+1 {
			t.Errorf("%d bytes of the card were read; at most 1 MiB + 1 (%d) may be", body.n, evalclient.MaxBodyBytes+1)
		}
		if e := f.agent(t).Status.Eval; e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
			!strings.Contains(e.Blocked.Message, "the body is over 1 MiB") {
			t.Errorf("a 4 MiB card: status.eval %+v; want EvalAwaitingCard naming the bound", e)
		}
	})
}

// The run-start card fetch is bounded by CardFetchTimeout: a candidate that
// never answers is a fetch that did not succeed, naming the bound, retried at
// CardRetryInterval, and the pass returns once the bound is spent. The stub
// serves the card after hangFor, so a fetch with no bound starts a run.
//
// Mutation (#115 item 2): derive the fetch's context with WithCancel in place
// of WithTimeout.
func TestTheRunStartCardFetchTimesOut(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	f.r.CardFetchTimeout = 50 * time.Millisecond
	f.stub.hang, f.stub.hangFor = true, 3*time.Second
	start := time.Now()
	res, err := f.pass(t)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= f.stub.hangFor {
		t.Errorf("the pass took %v; the fetch was not bounded at 50ms", took)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
		!strings.Contains(e.Blocked.Message, "no answer within 50ms") {
		t.Fatalf("a candidate that never answers: status.eval %+v; want EvalAwaitingCard naming the bound", e)
	}
	if e.Verdict != "" || f.stub.total() != 0 || res.RequeueAfter != CardRetryInterval {
		t.Errorf("a timed-out fetch: verdict %q, %d sends, requeue %v; want no run, no send, "+
			"CardRetryInterval", e.Verdict, f.stub.total(), res.RequeueAfter)
	}
}

// The bound covers the body too: a candidate that sends its headers and then
// stalls the body ends the fetch within CardFetchTimeout, and the class names
// the bound, "the body was still arriving after 50ms", as step 6 counts a
// send's mid-body timeout as a timeout (design 16 A27.7). The body is tied to
// the request's context, as net/http's is, so a fetch that ends that context
// once the headers arrive reads no card at all: that mutation (cancel the
// context as soon as Do returns) is killed by every row whose pass reads the
// card, this one included.
//
// Mutations: derive the fetch's context with WithCancel in place of
// WithTimeout (#115 item 2); drop the deadline test on the body path (A27.7).
func TestTheRunStartCardFetchTimesOutMidBody(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	f.r.CardFetchTimeout = 50 * time.Millisecond
	f.stub.stallBody, f.stub.hangFor = true, 3*time.Second
	start := time.Now()
	res, err := f.pass(t)
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took >= f.stub.hangFor {
		t.Errorf("the pass took %v; the body read was not bounded at 50ms", took)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
		!strings.Contains(e.Blocked.Message, "the body was still arriving after 50ms") {
		t.Fatalf("a stalled body: status.eval %+v; want EvalAwaitingCard naming the bound", e)
	}
	if e.Verdict != "" || f.stub.total() != 0 || res.RequeueAfter != CardRetryInterval {
		t.Errorf("a stalled body: verdict %q, %d sends, requeue %v; want no run, no send, "+
			"CardRetryInterval", e.Verdict, f.stub.total(), res.RequeueAfter)
	}
}

// A body that breaks off before its deadline is "the body was cut short",
// not the bound: a candidate that declares a Content-Length longer than the
// body it sends and closes the connection ends the read with
// io.ErrUnexpectedEOF while the 5 s deadline is far off. The answer comes over
// a real connection, through net/http's client, as the eval client's does.
//
// Mutation (A27.7): report the bound on every body failure.
func TestTheRunStartCardFetchNamesABodyCutShort(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
					return
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"+
					"Content-Length: "+strconv.Itoa(len(evalCard)+100)+"\r\n\r\n"+evalCard)
			}()
		}
	}()
	f.r.A2A.HTTP = &http.Client{Transport: &http.Transport{Proxy: nil,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
		}}}
	res, err := f.pass(t)
	if err != nil {
		t.Fatal(err)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
		!strings.Contains(e.Blocked.Message, "the body was cut short") ||
		strings.Contains(e.Blocked.Message, "still arriving") {
		t.Fatalf("a body cut short: status.eval %+v; want EvalAwaitingCard, the body cut short", e)
	}
	if e.Verdict != "" || res.RequeueAfter != CardRetryInterval {
		t.Errorf("a body cut short: verdict %q, requeue %v; want no run, CardRetryInterval",
			e.Verdict, res.RequeueAfter)
	}
}

// Only the deadline names the bound on the body path: a pass whose own
// context is cancelled while the body stalls is "the body was cut short", as
// A27.7 tests fctx's deadline, not that its context ended. No stored status
// carries this on a cluster, since a cancelled pass's status write fails too;
// the fake client here ignores the cancellation, so the row reads the class.
//
// Mutation: test fctx.Err() != nil in place of its deadline.
func TestACancelledPassMidBodyIsNotNamedAsTheBound(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	f.r.CardFetchTimeout = 3 * time.Second
	f.stub.stallBody, f.stub.hangFor = true, 3*time.Second
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	defer cancel()
	if _, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: f.key}); err != nil {
		t.Fatal(err)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalAwaitingCard ||
		!strings.Contains(e.Blocked.Message, "the body was cut short") {
		t.Fatalf("a cancelled pass mid-body: status.eval %+v; want EvalAwaitingCard, the body cut short", e)
	}
}

// At its zero value CardFetchTimeout is 5 s, as §1.1 step 2 gives the
// run-start fetch: the request the candidate is sent carries a deadline 5 s
// after the pass began it.
//
// Mutation (#115 item 2): default the bound to another interval.
func TestTheRunStartCardFetchDefaultsToFiveSeconds(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"))
	before := time.Now()
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	if !f.stub.hasDeadline {
		t.Fatal("the run-start card fetch carried no deadline")
	}
	if d := f.stub.deadline; d.Before(before.Add(5*time.Second)) || d.After(after.Add(5*time.Second)) {
		t.Errorf("the fetch's deadline is %v after the pass began; want 5s", d.Sub(before))
	}
}

// The run-start patch writes blocked empty (A20.25, taken): a refusal stored
// by an earlier pass does not stand beside the run that starts once the card
// is repaired, and blockedFor names the run's pair, not the one stored, which
// is seeded with another suite digest.
//
// Mutations (#115 item 3): keep the stored blocked in the run-start patch,
// alone and with the read-back's blocked check removed; keep the stored
// blockedFor, alone and with the read-back's blockedFor check removed.
func TestARunStartWritesBlockedEmpty(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"), echoCase("b", "two"))
	tenanted := strings.Replace(evalCard, `"protocolVersion":"1.0"`, `"protocolVersion":"1.0","tenant":"t1"`, 1)
	f.stub.card = tenanted
	a := f.agent(t)
	a.Status.Cards[0].Digest = digestOfCard(tenanted)
	if err := f.c.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	if e := f.agent(t).Status.Eval; e == nil || e.Blocked == nil || e.Blocked.Reason != ReasonEvalBindingUnsupported {
		t.Fatalf("setup: the tenanted card was not refused: %+v", e)
	}
	f.stub.card = evalCard
	a = f.agent(t)
	a.Status.Cards[0].Digest = digestOfCard(evalCard)
	a.Status.Eval.BlockedFor.SuiteDigest = "another-suite-digest"
	if err := f.c.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	e := f.agent(t).Status.Eval
	if e == nil || e.Verdict != assaydv1alpha1.EvalVerdictRunning || e.Blocked != nil {
		t.Fatalf("the run-start pass left status.eval %+v; want a run started and blocked empty", e)
	}
	if e.BlockedFor == nil || e.BlockedFor.RevisionDigest != f.digest || e.BlockedFor.SuiteDigest != f.sd {
		t.Errorf("blockedFor %+v does not name the pair the run started for", e.BlockedFor)
	}
	if f.stub.count("one") != 1 {
		t.Errorf("the run-start pass sent %v; want its first case", f.stub.hits)
	}
}

// The message is A24.7's, whole: the fault, then what is not done and why,
// then the hedged repair.
func TestTheUnaddressableMessageIsTheDecidedOne(t *testing.T) {
	got := unaddressable("FAULT").Message
	want := "the eval controller cannot derive an address to send a case to: FAULT. Nothing is fetched, " +
		"claimed or sent, and no outcome is recorded, because the fault is not the candidate's. The Agent " +
		"reconciler re-creates a missing Service, and replaces a headless one it recorded, on a pass that " +
		"reaches its Service step; its own conditions say when it does not"
	if got != want {
		t.Errorf("the message is\n%s\nwant\n%s", got, want)
	}
}

// A24.4's table, "run start, address derived": a run-start pass whose Service
// read fails in nextCase, after the run-start patch, writes nothing more and
// returns the error; the next pass, a mid-run one, writes the fourth reason.
//
// Mutation: make nextCase write blocked on a run-start pass too (two writes).
func TestARunStartPassWritesNothingAfterItsPatch(t *testing.T) {
	svcGets := 0
	funcs := &interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
		obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Service); ok {
			svcGets++
			if svcGets >= 2 {
				return apierrors.NewServiceUnavailable("injected")
			}
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	f := newEvalFixture(t, funcs, echoCase("a", "one"))
	before, _ := strconv.Atoi(f.agent(t).ResourceVersion)
	if _, err := f.pass(t); err == nil {
		t.Error("the run-start pass returned no error")
	}
	after, _ := strconv.Atoi(f.agent(t).ResourceVersion)
	e := f.agent(t).Status.Eval
	if after-before != 1 || e == nil || e.Verdict != assaydv1alpha1.EvalVerdictRunning || e.Blocked != nil {
		t.Errorf("run-start pass: resourceVersion %d → %d, eval %+v; want the run-start patch alone",
			before, after, e)
	}
	if f.stub.total() != 0 {
		t.Errorf("the run-start pass sent %d cases", f.stub.total())
	}
	if _, err := f.pass(t); err == nil {
		t.Error("the next pass returned no error")
	}
	if e := f.agent(t).Status.Eval; e.Blocked == nil || e.Blocked.Reason != ReasonEvalCandidateUnaddressable {
		t.Errorf("the next pass did not write the fourth reason: %+v", e.Blocked)
	}
}

// A24.4's table, "mid-run, records Interrupted": beside an orphaned claim the
// pass derives no address, records Interrupted, returns no error, and clears
// a stored fourth reason once; the next pass, which has a case to claim,
// writes it again.
//
// Mutations: derive the address on the orphan's pass; skip the blocked write
// beside an orphan.
func TestAnOrphanedClaimIsRecordedBesideAnUnaddressableCandidate(t *testing.T) {
	svcGets := 0
	funcs := &interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
		obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Service); ok {
			svcGets++
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	f := newEvalFixture(t, funcs, echoCase("a", "one"), echoCase("b", "two"), echoCase("c", "three"))
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	a := f.agent(t)
	a.Status.Eval.Cases = append(a.Status.Eval.Cases, assaydv1alpha1.EvalCaseRecord{ID: "b",
		Outcome: assaydv1alpha1.EvalCaseSending, Claim: "orphan"})
	a.Status.Eval.Blocked = &assaydv1alpha1.EvalBlocked{Reason: ReasonEvalCandidateUnaddressable, Message: "stale"}
	if err := f.c.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	breakCandidateService(t, f, "headless")
	svcGets = 0
	_, err := f.pass(t)
	e := f.agent(t).Status.Eval
	if c := caseRecord(e.Cases, "b"); err != nil || c == nil || c.Reason != string(evalclient.ReasonInterrupted) {
		t.Errorf("the orphan's pass: error %v, case b %+v; want Interrupted recorded and no error", err, c)
	}
	if e.Blocked != nil {
		t.Errorf("the orphan's pass left blocked %+v; want it cleared", e.Blocked)
	}
	if svcGets != 0 {
		t.Errorf("the orphan's pass read the Service %d times; it derives no address", svcGets)
	}
	if _, err := f.pass(t); err == nil {
		t.Error("the next pass returned no error")
	}
	if e := f.agent(t).Status.Eval; e.Blocked == nil || e.Blocked.Reason != ReasonEvalCandidateUnaddressable {
		t.Errorf("the next pass did not write the fourth reason again: %+v", e.Blocked)
	}
}

// A24.20: a pass whose fourth-reason write is lost to Conflict still returns
// the address error, at run start and mid-run.
//
// Mutation: return no error when the mid-run write is lost to Conflict.
func TestALostWriteOfTheFourthReasonStillReturnsTheError(t *testing.T) {
	for _, phase := range []string{"run start", "mid-run"} {
		t.Run(phase, func(t *testing.T) {
			conflict := false
			funcs := &interceptor.Funcs{SubResourcePatch: func(ctx context.Context, c client.Client, sub string,
				obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				if conflict {
					return apierrors.NewConflict(schema.GroupResource{Group: "assayd.dev", Resource: "agents"},
						obj.GetName(), errors.New("injected"))
				}
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}}
			f := newEvalFixture(t, funcs, echoCase("a", "one"), echoCase("b", "two"))
			if phase == "mid-run" {
				if _, err := f.pass(t); err != nil {
					t.Fatal(err)
				}
			}
			breakCandidateService(t, f, "headless")
			conflict = true
			if _, err := f.pass(t); err == nil || apierrors.IsConflict(err) {
				t.Errorf("a pass whose write was lost returned %v; want the address error", err)
			}
		})
	}
}

// A24.4's table, "mid-run, a case to claim": once the address can be
// derived again, the mid-run pass writes blocked empty, clearing a stored
// EvalCandidateUnaddressable, before it claims the next case.
//
// Mutation: skip the mid-run write when the address derives (the reviewer's
// M12).
func TestARepairedAddressClearsTheFourthReasonBeforeTheClaim(t *testing.T) {
	f := newEvalFixture(t, nil, echoCase("a", "one"), echoCase("b", "two"))
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	breakCandidateService(t, f, "headless")
	if _, err := f.pass(t); err == nil {
		t.Fatal("setup: a pass to a headless Service returned no error")
	}
	if e := f.agent(t).Status.Eval; e.Blocked == nil || e.Blocked.Reason != ReasonEvalCandidateUnaddressable {
		t.Fatalf("setup: the fourth reason was not written: %+v", e.Blocked)
	}
	var svc corev1.Service
	if err := f.c.Get(context.Background(), candidateServiceKey, &svc); err != nil {
		t.Fatal(err)
	}
	svc.Spec.ClusterIP = "10.43.0.9"
	if err := f.c.Update(context.Background(), &svc); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pass(t); err != nil {
		t.Fatal(err)
	}
	e := f.agent(t).Status.Eval
	if e.Blocked != nil {
		t.Errorf("the fourth reason outlived the repair: %+v", e.Blocked)
	}
	if c := caseRecord(e.Cases, "b"); c == nil || !outcomeRecorded(c.Outcome) || f.stub.count("two") != 1 {
		t.Errorf("the repaired pass did not claim and send case b: %+v, %d sends", c, f.stub.count("two"))
	}
}
