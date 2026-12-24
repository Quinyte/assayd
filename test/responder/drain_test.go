// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// GET /received counts every SendMessage that reached the process, refused or
// not. Design 02 §8's drain row 1 reads it after the route is withdrawn.
func TestTheResponderCountsWhatReachedIt(t *testing.T) {
	srv := httptest.NewServer(handler())
	defer srv.Close()
	count := func() string {
		r, err := http.Get(srv.URL + "/received")
		if err != nil {
			t.Fatalf("get /received: %v", err)
		}
		defer func() { _ = r.Body.Close() }()
		b, _ := io.ReadAll(r.Body)
		return strings.TrimSpace(string(b))
	}
	if got := count(); got != "0" {
		t.Fatalf("/received before any request = %q, want 0", got)
	}
	body := `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"x"}]}}`
	_ = sendV1(t, srv.URL, body).Body.Close()
	_ = sendV1(t, srv.URL, "not json").Body.Close()
	if got := count(); got != "2" {
		t.Fatalf("/received after one task and one refusal = %q, want 2", got)
	}
}

// On SIGTERM the responder stops accepting and finishes what it holds: a held
// task sent before the signal returns its whole answer, and serve returns only
// after it has (design 02 §3.7 step 4, A88).
//
// Mutation: return from serve as soon as Serve does, without waiting for
// Shutdown. The held answer is then cut, or serve returns before it lands.
func TestOnSIGTERMTheResponderFinishesWhatItHolds(t *testing.T) {
	t.Setenv("RESPONDER_HOLD", "true")
	t.Setenv("RESPONDER_HOLD_MAX", "1s")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	base := "http://" + ln.Addr().String()
	srv := &http.Server{Handler: handler(), ReadHeaderTimeout: 5 * time.Second}
	term := make(chan os.Signal, 1)
	served := make(chan error, 1)
	go func() { served <- serve(srv, ln, term) }()

	answered := make(chan string, 1)
	go func() {
		resp := sendV1(t, base, `{"message":{"messageId":"m","role":"ROLE_USER","parts":[{"text":"held"}]}}`)
		_, text := decodeTask(t, resp)
		answered <- text
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		r, err := http.Get(base + "/held")
		if err == nil {
			_ = r.Body.Close()
			if r.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the request was never held")
		}
		time.Sleep(20 * time.Millisecond)
	}

	term <- syscall.SIGTERM
	select {
	case err := <-served:
		t.Fatalf("serve returned (%v) while a task was still held", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		t.Error("the responder still accepts connections after SIGTERM")
	}
	select {
	case text := <-answered:
		if !strings.Contains(text, "held") {
			t.Fatalf("the held task answered %q, want its echo", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held task never answered")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after the held task finished")
	}
}
