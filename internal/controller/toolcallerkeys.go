// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Design 32 "Public keys": the cluster's token issuer and public keys, read
// from the API server once per install.

const (
	// The two API server paths, the same on every cluster.
	issuerDiscoveryPath = "/.well-known/openid-configuration"
	clusterJWKSPath     = "/openid/v1/jwks"

	// ToolCallerKeysInterval is how often the keys are read again. It bounds how
	// long after a rotation a token signed by the new key is refused, while the
	// operator runs and can read them.
	ToolCallerKeysInterval = 60 * time.Second

	// toolCallerKeysTimeout bounds one read of both paths.
	toolCallerKeysTimeout = 15 * time.Second

	// The gateway policy's own limits on an issuer and an inline key set.
	maxIssuerLength = 256
	maxInlineJWKS   = 65536
)

// ToolCallerKeySet is a token issuer and its public keys. The zero value means
// none have been read.
type ToolCallerKeySet struct {
	Issuer string
	// JWKS is the key set as canonical JSON, so an unchanged set always renders
	// to the same policy.
	JWKS string
}

// ToolCallerKeys serves the cluster's token issuer and keys.
type ToolCallerKeys interface {
	// Current returns the last keys read, the zero value if none ever were, and
	// whether the latest read succeeded.
	Current() (keys ToolCallerKeySet, current bool)
}

// ToolCallerKeyReader reads the keys on an interval and says when they change.
type ToolCallerKeyReader struct {
	// Get fetches one API server path.
	Get func(ctx context.Context, path string) ([]byte, error)
	// Interval overrides ToolCallerKeysInterval. Only tests set it.
	Interval time.Duration

	mu      sync.Mutex
	keys    ToolCallerKeySet
	current bool
	changed chan event.GenericEvent
}

// NewToolCallerKeyReader returns a reader that has read nothing yet.
func NewToolCallerKeyReader(get func(ctx context.Context, path string) ([]byte, error)) *ToolCallerKeyReader {
	return &ToolCallerKeyReader{Get: get, changed: make(chan event.GenericEvent, 1)}
}

// Current implements ToolCallerKeys.
func (k *ToolCallerKeyReader) Current() (ToolCallerKeySet, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.keys, k.current
}

// Changed receives one event after any number of changes to what Current
// answers. The event names nothing: its reader looks at every tool Agent.
func (k *ToolCallerKeyReader) Changed() <-chan event.GenericEvent { return k.changed }

// Start implements manager.Runnable.
func (k *ToolCallerKeyReader) Start(ctx context.Context) error {
	interval := k.Interval
	if interval == 0 {
		interval = ToolCallerKeysInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		k.Refresh(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Refresh reads the keys once. A failed read keeps the last good keys.
func (k *ToolCallerKeyReader) Refresh(ctx context.Context) {
	readCtx, cancel := context.WithTimeout(ctx, toolCallerKeysTimeout)
	defer cancel()
	keys, err := k.read(readCtx)
	if err != nil {
		log.FromContext(ctx).WithName("tool-caller-keys").Error(err, "cannot read the cluster's token issuer and keys")
	}

	k.mu.Lock()
	before, wasCurrent := k.keys, k.current
	k.current = err == nil
	if err == nil {
		k.keys = keys
	}
	changed := k.keys != before || k.current != wasCurrent
	k.mu.Unlock()

	if changed {
		// One waiting event is enough: whoever receives it reads Current then.
		select {
		case k.changed <- event.GenericEvent{}:
		default:
		}
	}
}

func (k *ToolCallerKeyReader) read(ctx context.Context) (ToolCallerKeySet, error) {
	raw, err := k.Get(ctx, issuerDiscoveryPath)
	if err != nil {
		return ToolCallerKeySet{}, fmt.Errorf("read %s: %w", issuerDiscoveryPath, err)
	}
	var discovery struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(raw, &discovery); err != nil {
		return ToolCallerKeySet{}, fmt.Errorf("decode %s: %w", issuerDiscoveryPath, err)
	}
	if discovery.Issuer == "" || len(discovery.Issuer) > maxIssuerLength {
		return ToolCallerKeySet{}, fmt.Errorf("%s names an issuer of %d characters; want 1 to %d",
			issuerDiscoveryPath, len(discovery.Issuer), maxIssuerLength)
	}
	raw, err = k.Get(ctx, clusterJWKSPath)
	if err != nil {
		return ToolCallerKeySet{}, fmt.Errorf("read %s: %w", clusterJWKSPath, err)
	}
	jwks, err := canonicalJWKS(raw)
	if err != nil {
		return ToolCallerKeySet{}, fmt.Errorf("%s: %w", clusterJWKSPath, err)
	}
	return ToolCallerKeySet{Issuer: discovery.Issuer, JWKS: jwks}, nil
}

// publicJWK is the public half of an RSA or elliptic curve key. A field that is
// not listed is dropped, so nothing else in the document reaches a policy.
type publicJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
	N   string `json:"n,omitempty"`
	E   string `json:"e,omitempty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
}

// canonicalJWKS checks a key set and renders it in one fixed order. One key it
// cannot use refuses the set: dropping it would quietly refuse every token
// signed by it. A symmetric key is refused among the rest, because its public
// form is the secret that signs.
func canonicalJWKS(raw []byte) (string, error) {
	var set struct {
		Keys []publicJWK `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return "", fmt.Errorf("decode key set: %w", err)
	}
	if len(set.Keys) == 0 {
		return "", errors.New("the key set is empty")
	}
	for _, key := range set.Keys {
		if key.Kty != "RSA" && key.Kty != "EC" {
			return "", fmt.Errorf("key %q has type %q; want RSA or EC", key.Kid, key.Kty)
		}
		if key.Kid == "" {
			return "", errors.New("a key has no kid, which the gateway needs to match a token to it")
		}
	}
	slices.SortFunc(set.Keys, func(a, b publicJWK) int {
		return cmp.Or(cmp.Compare(a.Kid, b.Kid), cmp.Compare(a.N, b.N), cmp.Compare(a.X, b.X))
	})
	out, err := json.Marshal(set)
	if err != nil {
		return "", err
	}
	if len(out) > maxInlineJWKS {
		return "", fmt.Errorf("the key set is %d bytes; a gateway policy holds at most %d", len(out), maxInlineJWKS)
	}
	return string(out), nil
}
