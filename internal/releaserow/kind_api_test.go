// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const kindTestContext = "kind-a3-floor-fixture"

func TestKindAPIPrivateTarget(t *testing.T) {
	const addr = "127.0.0.1:30443"
	original := kindTestConfig(addr, []byte("ca"), []byte("cert"), []byte("key"))
	for _, tc := range []struct {
		name, old, new, binding string
		mode                    os.FileMode
	}{
		{name: "pinned", binding: addr, mode: 0o600},
		{name: "different port", binding: "127.0.0.1:30444", mode: 0o600},
		{name: "matching non-owned address", old: addr, new: "127.0.0.2:30443", binding: "127.0.0.2:30443", mode: 0o600},
		{name: "matching zero port", old: addr, new: "127.0.0.1:0", binding: "127.0.0.1:0", mode: 0o600},
		{name: "different protocol", old: "https://", new: "http://", binding: addr, mode: 0o600},
		{name: "ambiguous endpoint", old: addr, new: addr + "/", binding: addr, mode: 0o600},
		{name: "current context", old: "current-context: " + kindTestContext, new: "current-context: wrong", binding: addr, mode: 0o600},
		{name: "other user", old: "user: " + kindTestContext, new: "user: wrong", binding: addr, mode: 0o600},
		{name: "other cluster", old: "cluster: " + kindTestContext, new: "cluster: wrong", binding: addr, mode: 0o600},
		{name: "extra context", old: "users:", new: "- name: second\n  context: {}\nusers:", binding: addr, mode: 0o600},
		{name: "empty client material", old: "a2V5\n", new: "''\n", binding: addr, mode: 0o600},
		{name: "proxy", old: "    certificate-authority-data:", new: "    proxy-url: http://localhost:9999\n    certificate-authority-data:", binding: addr, mode: 0o600},
		{name: "insecure", old: "    certificate-authority-data:", new: "    insecure-skip-tls-verify: true\n    certificate-authority-data:", binding: addr, mode: 0o600},
		{name: "name override", old: "    certificate-authority-data:", new: "    tls-server-name: wrong\n    certificate-authority-data:", binding: addr, mode: 0o600},
		{name: "exec", old: "    client-key-data:", new: "    exec: {command: /bin/false}\n    client-key-data:", binding: addr, mode: 0o600},
		{name: "ambient token file", old: "    client-key-data:", new: "    tokenFile: /ambient\n    client-key-data:", binding: addr, mode: 0o600},
		{name: "document stream", old: "a2V5\n", new: "a2V5\n---\n{}\n", binding: addr, mode: 0o600},
		{name: "duplicate field", old: "kind: Config\n", new: "kind: Config\nkind: Config\n", binding: addr, mode: 0o600},
		{name: "large file", old: "a2V5\n", new: "a2V5" + strings.Repeat(" ", 64<<10) + "\n", binding: addr, mode: 0o600},
		{name: "world-readable", binding: addr, mode: 0o644},
		{name: "symlink", binding: addr, mode: 0o600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := original
			if tc.old != "" {
				if !strings.Contains(config, tc.old) {
					t.Fatal("fixture did not contain replaced field")
				}
				config = strings.Replace(config, tc.old, tc.new, 1)
			}
			path := writeKindTestConfig(t, config, tc.mode)
			if tc.name == "symlink" {
				link := filepath.Join(filepath.Dir(path), "link")
				if err := os.Symlink(path, link); err != nil {
					t.Fatal(err)
				}
				path = link
			}
			_, err := ReadKindAPITarget(path, kindTestContext, netip.MustParseAddrPort(tc.binding))
			if tc.name == "pinned" && err != nil || tc.name != "pinned" && err == nil {
				t.Fatalf("private kind target: %v", err)
			}
		})
	}
}

func TestKindAPITLSBridge(t *testing.T) {
	var reached atomic.Int32
	var redirected atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirected.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer trap.Close()
	t.Setenv("HTTPS_PROXY", trap.URL)
	t.Setenv("HTTP_PROXY", trap.URL)
	t.Setenv("KUBECONFIG", "/wrong/ambient/kubeconfig")
	server, ca, clientCert, key := kindTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		if len(r.TLS.PeerCertificates) != 1 || r.TLS.PeerCertificates[0].Subject.CommonName != "kind-fixture-admin" ||
			r.Host != r.Context().Value(http.LocalAddrContextKey).(net.Addr).String() || r.Header.Get("Authorization") != "" || r.Header.Get("Accept-Encoding") != "" {
			t.Error("connection did not use the exact private TLS identity and wire headers")
		}
		switch r.URL.Path {
		case "/apis/apps/v1/namespaces/assayd-run-a3-refusal/deployments":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "POST" || r.URL.RawQuery != "dryRun=All" || r.Header.Get("Content-Type") != "application/json" || string(body) != `{"kind":"Deployment"}` {
				t.Error("raw dry-run request changed")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"kind":"Status","code":403}`)
		case "/redirect":
			http.Redirect(w, r, trap.URL, http.StatusTemporaryRedirect)
		case "/large-headers":
			w.Header().Set("X-Padding", strings.Repeat("x", 32<<10))
			w.WriteHeader(http.StatusOK)
		case "/slow-body":
			_, _ = io.WriteString(w, "short")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			// Abort, never end the body. A handler that returns here writes the
			// final chunk, which can reach the client while its cancelled
			// connection is still closing and turn the stalled read into a
			// clean EOF.
			panic(http.ErrAbortHandler)
		default:
			t.Error("unexpected request")
		}
	}))
	addr := netip.MustParseAddrPort(strings.TrimPrefix(server.URL, "https://"))
	config := writeKindTestConfig(t, kindTestConfig(addr.String(), ca, clientCert, key), 0o600)
	target, err := ReadKindAPITarget(config, kindTestContext, addr)
	if err != nil {
		t.Fatal(err)
	}
	// Changing the file after validation must not select another identity.
	if err := os.WriteFile(config, []byte(kindTestConfig(addr.String(), ca, clientCert, []byte("replacement"))), 0o600); err != nil {
		t.Fatal(err)
	}
	api, err := target.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	// ProxyFromEnvironment also bypasses 127.0.0.1; a loopback request
	// alone cannot distinguish it from an explicitly proxy-free transport.
	if api.transport.Proxy != nil {
		t.Fatal("private API transport must have no proxy hook")
	}
	testCtx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	req, err := http.NewRequestWithContext(testCtx, "POST", dryPath, strings.NewReader(`{"kind":"Deployment"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := api.Request(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != 403 || response.Header.Get("Content-Type") != "application/json" || string(body) != `{"kind":"Status","code":403}` || req.URL.Host != "" {
		t.Fatal("bridge reinterpreted the response or mutated the request")
	}
	for _, tc := range []struct{ path, host string }{
		{trap.URL, ""}, {"https:/scheme-only", ""}, {"//" + addr.String() + "/authority", ""},
		{"/anything", "substituted"}, {"status", ""}, {"/anything#fragment", ""}, {"/anything%2Fother", ""},
	} {
		req, err := http.NewRequestWithContext(testCtx, "GET", tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = tc.host
		if resp, err := api.Request(req); err == nil || resp != nil {
			t.Fatalf("accepted target override %q", tc.path)
		}
	}
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/redirect", 307}, {"/slow-body", 200},
	} {
		ctx, cancel := context.WithCancel(testCtx)
		req, err := http.NewRequestWithContext(ctx, "GET", tc.path, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		resp, err := api.Request(req)
		cancel()
		if err != nil || resp.StatusCode != tc.status {
			t.Fatalf("%s: wrong status or transport error: %v", tc.path, err)
		}
		if _, err := io.ReadAll(resp.Body); tc.path == "/slow-body" && err == nil {
			t.Fatal("read a stalled response body after request cancellation")
		}
		_ = resp.Body.Close()
	}
	for _, tc := range []struct {
		path string
		ctx  context.Context
	}{
		{"/canceled", canceledKindContext(testCtx)},
		{"/expired", expiredKindContext{t.Context()}},
		{"/unbounded", t.Context()},
		{"/large-headers", testCtx},
	} {
		req, err := http.NewRequestWithContext(tc.ctx, "GET", tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := api.Request(req); err == nil || resp != nil {
			t.Fatalf("accepted %s", tc.path)
		}
	}
	if reached.Load() != 4 || redirected.Load() != 0 {
		t.Fatal("a rejected, redirected, or proxied request reached a server")
	}
}

func TestKindAPIHeaderBoundary(t *testing.T) {
	var reached atomic.Int32
	server, ca, cert, key := kindTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		if got := r.Header.Values("Accept"); len(got) != 1 || got[0] != "application/json" {
			t.Error("canonical Accept did not reach server intact")
		}
		if got := r.Header.Values("Content-Type"); len(got) != 1 || got[0] != "application/json" {
			t.Error("canonical Content-Type did not reach server intact")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	api := openKindTestAPI(t, server.Listener.Addr(), ca, cert, key)
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	for _, tc := range []struct {
		name            string
		header, trailer http.Header
	}{
		{name: "authorization", header: http.Header{"Authorization": {"Bearer private-trap"}}},
		{name: "authorization case variant", header: http.Header{"aUtHoRiZaTiOn": {"Bearer private-trap"}}},
		{name: "impersonation", header: http.Header{"Impersonate-User": {"tenant"}}},
		{name: "impersonation case variant", header: http.Header{"impersonate-group": {"tenant"}}},
		{name: "unexpected extra", header: http.Header{"X-Extra": {"private-trap"}}},
		{name: "accept case variant", header: http.Header{"accept": {"application/json"}}},
		{name: "content-type case variant", header: http.Header{"content-type": {"application/json"}}},
		{name: "duplicate Accept", header: http.Header{"Accept": {"application/json", "text/plain"}}},
		{name: "duplicate Content-Type", header: http.Header{"Content-Type": {"application/json", "text/plain"}}},
		{name: "ambiguous Content-Type", header: http.Header{"Content-Type": {"application/json, text/plain"}}},
		{name: "zero values", header: http.Header{"Accept": {}}},
		{name: "empty value", header: http.Header{"Accept": {" "}}},
		{name: "unsafe value", header: http.Header{"Content-Type": {"application/json; p=\"a\tb\""}}},
		{name: "injected value", header: http.Header{"Accept": {"application/json\r\nAuthorization: private-trap"}}},
		{name: "trailer", trailer: http.Header{"Impersonate-User": {"tenant"}}},
		{name: "canonical", header: http.Header{"Accept": {"application/json"}, "Content-Type": {"application/json"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use raw map keys: Header.Set canonicalizes before the bridge can see them.
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/header-proof", io.NopCloser(strings.NewReader("{}")))
			if err != nil {
				t.Fatal(err)
			}
			req.Header, req.Trailer = tc.header, tc.trailer
			before := reached.Load()
			resp, err := api.Request(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tc.name == "canonical" {
				if err != nil || resp == nil || resp.StatusCode != http.StatusNoContent || reached.Load() != before+1 {
					t.Fatalf("canonical header request failed: %v", err)
				}
				return
			}
			if err == nil || resp != nil || reached.Load() != before || err.Error() != "invalid private kind API request headers" {
				t.Fatalf("header rejection exposed data or sent HTTP: reached=%d, err=%v", reached.Load()-before, err)
			}
		})
	}
}

func TestKindAPIRequiresClientCertificateOnEveryHandshake(t *testing.T) {
	for _, version := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(version), func(t *testing.T) {
			const (
				requireClient = iota
				omitRequest
				requestWrongCA
			)
			var reached, handshakes, authMode atomic.Int32
			_, wrongCA, _, _ := kindTLSServerConfig(t, "kind-other-ca", nil, nil)
			server, ca, cert, key := kindTLSServerConfig(t, "kind-fixture-ca", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)
				if r.TLS.DidResume || len(r.TLS.PeerCertificates) != 1 || r.TLS.PeerCertificates[0].Subject.CommonName != "kind-fixture-admin" {
					t.Error("HTTP received without a full handshake using the captured certificate")
				}
				w.WriteHeader(http.StatusNoContent)
			}), func(config *tls.Config) {
				config.MinVersion, config.MaxVersion = version, version
				without := config.Clone()
				without.ClientAuth = tls.NoClientCert
				wrong := config.Clone()
				wrong.ClientAuth, wrong.ClientCAs = tls.RequestClientCert, x509.NewCertPool()
				if !wrong.ClientCAs.AppendCertsFromPEM(wrongCA) {
					t.Fatal("fixture CA was not recognized")
				}
				config.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
					handshakes.Add(1)
					switch authMode.Load() {
					case omitRequest:
						return without, nil
					case requestWrongCA:
						return wrong, nil
					default:
						return nil, nil
					}
				}
			})
			api := openKindTestAPI(t, server.Listener.Addr(), ca, cert, key)
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			for _, step := range []struct {
				name                     string
				mode                     int32
				wantHTTP, wantHandshakes int32
			}{
				{"first handshake succeeds", requireClient, 1, 1},
				{"verified connection reused", requireClient, 2, 1},
				{"same trusted server stops requesting certificate", omitRequest, 2, 2},
				{"same trusted server requests unsupported certificate", requestWrongCA, 2, 3},
				{"fresh mutual handshake succeeds", requireClient, 3, 4},
			} {
				if step.wantHandshakes > 1 {
					api.Close() // require a new handshake against the same serving certificate
				}
				authMode.Store(step.mode)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/version", nil)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := api.Request(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				if (step.mode != requireClient && (err == nil || resp != nil)) ||
					(step.mode == requireClient && (err != nil || resp == nil || resp.StatusCode != http.StatusNoContent)) ||
					reached.Load() != step.wantHTTP || handshakes.Load() != step.wantHandshakes {
					t.Fatalf("%s: HTTP=%d, handshakes=%d, error=%v", step.name, reached.Load(), handshakes.Load(), err)
				}
			}
		})
	}
}

func TestKindAPIHandshakeCancellationClosesConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	_, ca, cert, key := kindTLSServer(t, nil)
	api := openKindTestAPI(t, listener.Addr(), ca, cert, key)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/version", nil)
	if err != nil {
		t.Fatal(err)
	}
	requestDone := make(chan error, 1)
	go func() {
		resp, err := api.Request(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		requestDone <- err
	}()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	// Receive a ClientHello byte but send no handshake reply. The caller's
	// cancellation must close the socket, not just return from RoundTrip.
	var first [1]byte
	if _, err := io.ReadFull(conn, first[:]); err != nil || first[0] != 0x16 {
		t.Fatalf("expected TLS handshake record: %v", err)
	}
	cancel()
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatalf("client did not close its stalled TLS handshake: %v", err)
	}
	select {
	case err := <-requestDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want cancellation, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not return on cancellation")
	}
}

func TestKindAPIRejectsForeignDescriptor(t *testing.T) {
	path := writeKindTestConfig(t, "private", 0o600)
	// Parameterize the expected owner, not the inode: no chown privilege needed.
	if data, err := readPrivateKindConfig(path, uint32(os.Geteuid())^1); err == nil || data != nil {
		t.Fatal("read kubeconfig bytes without the expected inode owner")
	}
}

func TestKindAPIRejectsOversizedDescriptor(t *testing.T) {
	path := writeKindTestConfig(t, "", 0o600)
	if err := os.Truncate(path, (64<<10)+1); err != nil {
		t.Fatal(err)
	}
	_, err := ReadKindAPITarget(path, kindTestContext, netip.MustParseAddrPort("127.0.0.1:30443"))
	if err == nil || !strings.Contains(err.Error(), "expected a private regular kind kubeconfig") {
		t.Fatalf("expected oversized file to fail the descriptor check, got %v", err)
	}
}

func TestKindAPIRefusesUnopenedFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ReadKindAPITarget(path, kindTestContext, netip.MustParseAddrPort("127.0.0.1:30443"))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "expected a private regular kind kubeconfig") {
			t.Fatalf("expected rejection of FIFO at file identity check, got %v", err)
		}
	case <-time.After(time.Second):
		// Release a blocking open in a regression run without creating a persistent goroutine.
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err == nil {
			defer func() { _ = unix.Close(fd) }()
			select {
			case err := <-done:
				t.Logf("FIFO check returned after opening the rescue writer: %v", err)
			case <-time.After(time.Second):
			}
		}
		t.Fatal("kubeconfig open waited for a FIFO writer")
	}
}

func openKindTestAPI(t *testing.T, addr net.Addr, ca, cert, key []byte) *KindAPI {
	t.Helper()
	config := writeKindTestConfig(t, kindTestConfig(addr.String(), ca, cert, key), 0o600)
	target, err := ReadKindAPITarget(config, kindTestContext, netip.MustParseAddrPort(addr.String()))
	if err != nil {
		t.Fatal(err)
	}
	api, err := target.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	return api
}

func canceledKindContext(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	cancel()
	return ctx
}

// The deadline has passed but the cancellation signal has not been delivered.
type expiredKindContext struct{ context.Context }

func (expiredKindContext) Deadline() (time.Time, bool) { return time.Unix(1, 0), true }

func TestKindAPITLSRejectsWrongTrustAndIdentity(t *testing.T) {
	server, ca, cert, key := kindTLSServer(t, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("request reached server with unverified trust or client identity")
	}))
	_, wrongCA, wrongCert, wrongKey := kindTLSServer(t, nil)
	addr := netip.MustParseAddrPort(strings.TrimPrefix(server.URL, "https://"))
	for _, tc := range []struct {
		name          string
		ca, cert, key []byte
		open          bool
		badBase64     []byte
	}{
		{"wrong CA", wrongCA, cert, key, true, nil},
		{"different client", ca, wrongCert, wrongKey, true, nil},
		{"mismatched key", ca, cert, wrongKey, false, nil},
		{"malformed CA", []byte("never-replay-ca"), cert, key, false, nil},
		{"malformed certificate", ca, []byte("never-replay-cert"), key, false, nil},
		{"malformed key", ca, cert, []byte("never-replay-key"), false, nil},
		{"partial CA base64", ca, cert, key, false, ca},
		{"partial certificate base64", ca, cert, key, false, cert},
		{"partial key base64", ca, cert, key, false, key},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := kindTestConfig(addr.String(), tc.ca, tc.cert, tc.key)
			if tc.badBase64 != nil {
				encoded := base64.StdEncoding.EncodeToString(tc.badBase64)
				config = strings.Replace(config, encoded, encoded+"!never-replay", 1)
			}
			target, err := ReadKindAPITarget(writeKindTestConfig(t, config, 0o600), kindTestContext, addr)
			if err != nil {
				t.Fatal(err)
			}
			api, err := target.Open()
			if !tc.open {
				if err == nil || strings.Contains(err.Error(), "never-replay") {
					t.Fatalf("invalid credential material was accepted or replayed: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer api.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "GET", "/version", nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := api.Request(req); err == nil || resp != nil {
				t.Fatal("accepted TLS peer with wrong private trust or client identity")
			}
		})
	}
}

func kindTestConfig(addr string, ca, cert, key []byte) string {
	encode := base64.StdEncoding.EncodeToString
	return fmt.Sprintf(`apiVersion: v1
kind: Config
preferences: {}
current-context: %[1]s
clusters:
- name: %[1]s
  cluster:
    server: https://%[2]s
    certificate-authority-data: %[3]s
contexts:
- name: %[1]s
  context:
    cluster: %[1]s
    user: %[1]s
users:
- name: %[1]s
  user:
    client-certificate-data: %[4]s
    client-key-data: %[5]s
`, kindTestContext, addr, encode(ca), encode(cert), encode(key))
}

func writeKindTestConfig(t *testing.T, config string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(config), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func kindTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, []byte, []byte, []byte) {
	t.Helper()
	return kindTLSServerConfig(t, "kind-fixture-ca", handler, nil)
}

func kindTLSServerConfig(t *testing.T, caName string, handler http.Handler, configure func(*tls.Config)) (server *httptest.Server, ca, cert, key []byte) {
	t.Helper()
	root := kindTestCertificate(1, caName)
	root.IsCA, root.BasicConstraintsValid, root.KeyUsage = true, true, x509.KeyUsageCertSign
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	client := kindTestCertificate(2, "kind-fixture-admin")
	client.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	cert, key = kindTestSign(t, client, root, rootKey)
	serving := kindTestCertificate(3, "kind-fixture-api")
	serving.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	serving.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
	crt, priv := kindTestSign(t, serving, root, rootKey)
	pair, err := tls.X509KeyPair(crt, priv)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		t.Fatal("fixture CA was not recognized")
	}
	server = httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	if configure != nil {
		configure(server.TLS)
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, ca, cert, key
}

func kindTestCertificate(serial int64, name string) *x509.Certificate {
	return &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}
}

func kindTestSign(t *testing.T, leaf, root *x509.Certificate, rootKey *ecdsa.PrivateKey) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: priv})
}
