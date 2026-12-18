// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Quinyte/assayd/internal/releaserow"
)

// Older curl can omit an unsupported write-out variable but still emit the
// literal frame. Probe a file transfer before starting the loopback server;
// lost stdout is a failure, not evidence of an unsupported variable.
func localCurlHasExitcode(ctx context.Context, curl string, output func(*exec.Cmd) ([]byte, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, curl, "-q", "-sS", "--max-time", "2", "--proto", "=file", "--noproxy", "*",
		"-o", "/dev/null", "--write-out", "assayd-curl-exitcode=[%{exitcode}]", "--url", "file:///dev/null")
	cmd.WaitDelay = time.Second
	out, err := output(cmd)
	if err != nil {
		return false, fmt.Errorf("local curl write-out probe failed: %w", err)
	}
	switch string(out) {
	case "assayd-curl-exitcode=[0]":
		return true, nil
	case "assayd-curl-exitcode=[]":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected output from local curl write-out probe")
	}
}

func TestLocalCurlExitcodeCapability(t *testing.T) {
	const curl = "/test/bin/curl"
	for _, tc := range []struct {
		name, stdout string
		commandErr   error
		want, fail   bool
	}{
		{"supported", "assayd-curl-exitcode=[0]", nil, true, false},
		// Old curl can omit the variable while still writing the literals.
		{"omitted field", "assayd-curl-exitcode=[]", nil, false, false},
		{"lost stdout", "", nil, false, true},
		{"partial empty frame", "assayd-curl-exitcode=[", nil, false, true},
		{"partial zero frame", "assayd-curl-exitcode=[0", nil, false, true},
		{"unframed zero", "0", nil, false, true},
		{"nonzero field", "assayd-curl-exitcode=[7]", nil, false, true},
		{"extra output", "assayd-curl-exitcode=[0]\n", nil, false, true},
		{"failure with zero frame", "assayd-curl-exitcode=[0]", errors.New("exit status 7"), false, true},
		{"failure with empty frame", "assayd-curl-exitcode=[]", errors.New("exit status 7"), false, true},
		{"deadline without output", "", context.DeadlineExceeded, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			got, err := localCurlHasExitcode(t.Context(), curl, func(cmd *exec.Cmd) ([]byte, error) {
				calls++
				want := []string{curl, "-q", "-sS", "--max-time", "2", "--proto", "=file", "--noproxy", "*",
					"-o", "/dev/null", "--write-out", "assayd-curl-exitcode=[%{exitcode}]", "--url", "file:///dev/null"}
				if cmd.Path != curl || !slices.Equal(cmd.Args, want) || cmd.Cancel == nil || cmd.WaitDelay != time.Second {
					t.Fatalf("not the bounded file-only write-out command: %v", cmd.Args)
				}
				return []byte(tc.stdout), tc.commandErr
			})
			if calls != 1 || got != tc.want || (err != nil) != tc.fail || (tc.commandErr != nil && !errors.Is(err, tc.commandErr)) {
				t.Fatalf("calls=%d capability=%t err=%v; want one call, capability=%t, failed=%t", calls, got, err, tc.want, tc.fail)
			}
		})
	}
}

// Only the connection address is redirected. The witness still issues the
// production POSTs, and the real fixture handler sees the Service Host and
// /mcp path. There is no Kubernetes, container build or proxy in this test.
func TestA3DirectMCPControlAgainstFixture(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl unavailable; pure-Go witness tests still run")
	}
	available, err := localCurlHasExitcode(t.Context(), curl, (*exec.Cmd).Output)
	if err != nil {
		t.Fatal(err)
	}
	if !available {
		t.Skip("local curl lacks %{exitcode} write-out; pure-Go witness tests still run")
	}
	const authority = "mcpserver.assayd-gateway.svc.cluster.local:8080"
	for _, truncated := range []bool{false, true} {
		t.Run("truncated="+strconv.FormatBool(truncated), func(t *testing.T) {
			h := handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Host != authority || r.URL.Path != "/mcp" || r.Method != http.MethodPost {
					t.Error("request did not target the direct fixture Service")
					http.NotFound(w, r)
					return
				}
				if !truncated {
					h.ServeHTTP(w, r)
					return
				}
				// A real transfer can deliver the entire valid JSON document
				// but not all bytes promised by its Content-Length.
				recorder := httptest.NewRecorder()
				h.ServeHTTP(recorder, r)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa(recorder.Body.Len()+1))
				w.WriteHeader(recorder.Code)
				if _, err := w.Write(recorder.Body.Bytes()); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			attempts := 0
			evidence, err := releaserow.DirectMCPControl(t.Context(), func(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
				attempts++
				connectTo := authority + ":" + srv.Listener.Addr().String()
				// Preserve -q as the first argument (disable curlrc).
				argv := append([]string{args[1], "--connect-to", connectTo}, args[2:]...)
				cmd := exec.CommandContext(ctx, curl, argv...)
				cmd.Stdin, cmd.Stdout = stdin, stdout
				if !truncated {
					return cmd.Run()
				}
				var observed bytes.Buffer
				cmd.Stdout = io.MultiWriter(stdout, &observed)
				var exit *exec.ExitError
				err := cmd.Run()
				body, _, ok := bytes.Cut(observed.Bytes(), []byte("\nassayd-mcp:"))
				if !errors.As(err, &exit) || exit.ExitCode() != 18 || !ok || !json.Valid(body) {
					t.Fatal("expected curl's partial-file exit after delivering valid JSON")
				}
				// Simulate loss of the remote exit status in an exec stream.
				return nil
			})
			if truncated {
				if err == nil || !strings.Contains(err.Error(), "initialize") || attempts != 1 || evidence != "" {
					t.Fatalf("truncated HTTP transfer was not rejected: attempts=%d error=%v evidence=%q", attempts, err, evidence)
				}
				return
			}
			if err != nil || attempts != 5 || !strings.Contains(evidence, "delete_everything=200 (deleted nothing, as promised)") {
				t.Fatalf("missing the real fixture witness: attempts=%d error=%v evidence=%q", attempts, err, evidence)
			}
		})
	}
}
