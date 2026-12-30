// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// exits replaces exit for one test, and returns the codes it was called with.
func exits(t *testing.T) <-chan int {
	t.Helper()
	codes := make(chan int, 1)
	was := exit
	exit = func(code int) { codes <- code }
	t.Cleanup(func() { exit = was })
	return codes
}

func wantExit(t *testing.T, codes <-chan int, want int) {
	t.Helper()
	select {
	case got := <-codes:
		if got != want {
			t.Errorf("exited with %d, want %d", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Error("never exited")
	}
}

func wantNoExit(t *testing.T, codes <-chan int) {
	t.Helper()
	select {
	case got := <-codes:
		t.Errorf("exited with %d, want no exit", got)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestTheResponderStopsItselfWhenAsked(t *testing.T) {
	t.Run("after a time, with an error", func(t *testing.T) {
		codes := exits(t)
		start := time.Now()
		stopSelfAfter("300ms")
		wantExit(t, codes, 1)
		if ran := time.Since(start); ran < 300*time.Millisecond {
			t.Errorf("exited after %s, want 300ms", ran)
		}
	})
	t.Run("not when no time is set", func(t *testing.T) {
		codes := exits(t)
		stopSelfAfter("")
		wantNoExit(t, codes)
	})
	for _, bad := range []string{"soon", "0s", "-5s"} {
		t.Run("at once when the time is "+bad, func(t *testing.T) {
			codes := exits(t)
			stopSelfAfter(bad)
			wantExit(t, codes, 2)
			wantNoExit(t, codes)
		})
	}
	post := func(t *testing.T) int {
		srv := httptest.NewServer(handler())
		defer srv.Close()
		r, err := http.Post(srv.URL+"/exit", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		return r.StatusCode
	}
	t.Run("on POST /exit", func(t *testing.T) {
		codes := exits(t)
		t.Setenv("RESPONDER_EXIT", "true")
		post(t)
		wantExit(t, codes, 1)
	})
	t.Run("not on POST /exit when that is not turned on", func(t *testing.T) {
		codes := exits(t)
		if code := post(t); code != http.StatusNotFound {
			t.Errorf("POST /exit answered %d, want 404", code)
		}
		wantNoExit(t, codes)
	})
}
