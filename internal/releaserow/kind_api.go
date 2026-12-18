// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package releaserow

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
)

// KindAPITarget is the private kubeconfig snapshot for one inspected node's API.
// It includes the client key and must never be printed.
type KindAPITarget struct {
	address       netip.AddrPort
	ca, cert, key string
}

// ReadKindAPITarget validates kind's single-context kubeconfig against the
// independently inspected loopback port. The caller owns the private directory
// and the Docker node; neither the file nor its context names confer ownership.
func ReadKindAPITarget(path, name string, addr netip.AddrPort) (KindAPITarget, error) {
	if addr.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) || addr.Port() == 0 {
		return KindAPITarget{}, fmt.Errorf("expected one loopback API port on the owned kind node")
	}
	data, err := readPrivateKindConfig(path, uint32(os.Geteuid()))
	if err != nil {
		return KindAPITarget{}, err
	}
	var config struct {
		APIVersion  string `yaml:"apiVersion"`
		Kind        string `yaml:"kind"`
		Current     string `yaml:"current-context"`
		Preferences struct{}
		Clusters    []struct {
			Name    string
			Cluster struct {
				Server string
				CA     string `yaml:"certificate-authority-data"`
			}
		}
		Contexts []struct {
			Name    string
			Context struct{ Cluster, User string }
		}
		Users []struct {
			Name string
			User struct {
				Cert string `yaml:"client-certificate-data"`
				Key  string `yaml:"client-key-data"`
			}
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var extra any
	invalid := fmt.Errorf("kind kubeconfig does not bind the one owned context, client identity and API endpoint")
	if err := dec.Decode(&config); err != nil || !errors.Is(dec.Decode(&extra), io.EOF) ||
		config.APIVersion != "v1" || config.Kind != "Config" || config.Current != name ||
		len(config.Clusters) != 1 || len(config.Contexts) != 1 || len(config.Users) != 1 {
		return KindAPITarget{}, invalid
	}
	cluster, selected, user := config.Clusters[0], config.Contexts[0], config.Users[0]
	if cluster.Name != name || cluster.Cluster.Server != "https://"+addr.String() || cluster.Cluster.CA == "" ||
		selected.Name != name || selected.Context.Cluster != name || selected.Context.User != name ||
		user.Name != name || user.User.Cert == "" || user.User.Key == "" {
		return KindAPITarget{}, invalid
	}
	return KindAPITarget{addr, cluster.Cluster.CA, user.User.Cert, user.User.Key}, nil
}

func readPrivateKindConfig(path string, owner uint32) ([]byte, error) {
	const maxConfig = 64 << 10
	// The caller owns the directory. Check and read the same open inode;
	// a symlink or FIFO substituted at the final component must not be read.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open private kind kubeconfig")
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Uid != owner || stat.Mode&0o077 != 0 || stat.Size > maxConfig {
		return nil, fmt.Errorf("expected a private regular kind kubeconfig owned by the runner within the size limit")
	}
	// Bound the read independently of the observed size in case it grows.
	data, err := io.ReadAll(io.LimitReader(file, maxConfig+1))
	if err != nil || len(data) > maxConfig {
		return nil, fmt.Errorf("read bounded private kind kubeconfig")
	}
	return data, nil
}

// KindAPI sends only relative requests to the original private TLS endpoint.
// Close releases idle connections when the owning stage has finished.
type KindAPI struct {
	authority string
	transport *http.Transport
}

// Open uses only the captured CA and client certificate/key. It never consults
// client-go loading rules, system roots, or an ambient HTTP transport.
func (target KindAPITarget) Open() (*KindAPI, error) {
	ca, caErr := base64.StdEncoding.DecodeString(target.ca)
	cert, certErr := base64.StdEncoding.DecodeString(target.cert)
	key, keyErr := base64.StdEncoding.DecodeString(target.key)
	roots := x509.NewCertPool()
	if caErr != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("invalid private kind API CA")
	}
	pair, pairErr := tls.X509KeyPair(cert, key)
	if certErr != nil || keyErr != nil || pairErr != nil {
		return nil, fmt.Errorf("invalid private kind client certificate or key")
	}
	authority := target.address.String()
	dialer := &net.Dialer{}
	return &KindAPI{authority: authority, transport: &http.Transport{
		Proxy: nil,
		DialTLSContext: func(transportCtx context.Context, _, _ string) (net.Conn, error) {
			// net/http detaches dials from request cancellation, retaining values.
			// Bind this handshake to the original request as well as the transport.
			requestCtx, ok := transportCtx.Value(kindAPIRequestContext{}).(context.Context)
			if !ok {
				return nil, fmt.Errorf("private kind TLS dial lacks a request context")
			}
			ctx, cancel := context.WithCancel(requestCtx)
			defer cancel()
			stop := context.AfterFunc(transportCtx, cancel)
			defer stop()
			raw, err := dialer.DialContext(ctx, "tcp", authority)
			if err != nil {
				return nil, err
			}
			selected := false
			conn := tls.Client(raw, &tls.Config{
				MinVersion:             tls.VersionTLS12,
				ServerName:             target.address.Addr().String(),
				RootCAs:                roots,
				SessionTicketsDisabled: true,
				GetClientCertificate: func(request *tls.CertificateRequestInfo) (*tls.Certificate, error) {
					if err := request.SupportsCertificate(&pair); err != nil {
						return nil, err
					}
					selected = true
					return &pair, nil
				},
			})
			if err := conn.HandshakeContext(ctx); err != nil {
				_ = raw.Close()
				return nil, err
			}
			if !selected {
				_ = raw.Close()
				return nil, fmt.Errorf("private kind API did not request the client certificate")
			}
			return conn, nil
		},
		DisableCompression:     true,
		MaxResponseHeaderBytes: 32 << 10,
	}}, nil
}

type kindAPIRequestContext struct{}

func (api *KindAPI) Close() { api.transport.CloseIdleConnections() }

// Request hands the full, unmodified HTTP response (including non-2xx) to
// the caller. The caller supplies a deadline and caps/closes the body.
func (api *KindAPI) Request(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, fmt.Errorf("private kind API request requires a deadline")
	}
	if !time.Now().Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	u := req.URL
	if u.Scheme != "" || u.Host != "" || u.Opaque != "" || u.User != nil || req.Host != "" ||
		u.Fragment != "" || u.RawPath != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") {
		return nil, fmt.Errorf("expected a relative private kind API request")
	}
	invalidHeaders := fmt.Errorf("invalid private kind API request headers")
	if len(req.Trailer) != 0 {
		return nil, invalidHeaders
	}
	for name, values := range req.Header {
		if (name != "Accept" && name != "Content-Type") || len(values) != 1 ||
			strings.ContainsFunc(values[0], func(r rune) bool { return r < ' ' || r >= 0x7f }) {
			return nil, invalidHeaders
		}
		if _, _, err := mime.ParseMediaType(values[0]); err != nil {
			return nil, invalidHeaders
		}
	}
	bound := req.Clone(context.WithValue(ctx, kindAPIRequestContext{}, ctx))
	bound.URL.Scheme, bound.URL.Host = "https", api.authority
	// RoundTrip, not Client.Do: return a redirect response without following it.
	resp, err := api.transport.RoundTrip(bound)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("private kind API transport failed")
	}
	return resp, nil
}
